// Command vmlab is the command-line interface of the VM NS3 Lab orchestrator.
// It parses arguments, prints progress and results, and exits with the
// documented status codes; all stand and experiment logic lives in the shared
// core package.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"vmlab/internal/vmlab"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if err := cli(ctx, args, stdin, stdout, stderr); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func cli(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: vmlab prepare|demo|validate|up|inspect|run|stop|resume|status|report|compare|down|destroy")
	}
	core, err := vmlab.New(vmlab.Options{
		Events: func(event vmlab.Event) {
			if event.Kind == "warning" {
				fmt.Fprintln(stderr, event.Message)
				return
			}
			fmt.Fprintln(stdout, event.Message)
		},
		Halt: func(code int) { os.Exit(code) },
	})
	if err != nil {
		return err
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	switch args[0] {
	case "demo":
		project := flags.String("project", "", "project ID")
		control := flags.String("control-plan", filepath.Join("examples", "control-a.json"), "control attempt plan")
		seriesA := flags.String("a-plan", filepath.Join("examples", "series-a.json"), "series A plan")
		seriesB := flags.String("b-plan", filepath.Join("examples", "series-b.json"), "series B plan")
		rtt := flags.String("rtt", "", "validated P4 RTT CSV to include with the reports")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *project == "" {
			return errors.New("--project is required")
		}
		result, err := core.Demo(ctx, vmlab.DemoInput{Project: *project, ControlPlan: *control, SeriesAPlan: *seriesA, SeriesBPlan: *seriesB, RTTPath: *rtt})
		if err != nil {
			return err
		}
		return printDemo(stdout, result)
	case "prepare":
		cfg := flags.String("config", "", "path to lab.json")
		plan := flags.String("plan", "", "optional plan checked before provisioning")
		script := flags.String("script", filepath.Join("stand", "build-model.sh"), "ns-3 build script")
		scenario := flags.String("scenario", filepath.Join("stand", "vmlab-gateway.cc"), "ns-3 scenario source")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *cfg == "" {
			return errors.New("--config is required")
		}
		result, err := core.Prepare(ctx, vmlab.PrepareInput{Config: *cfg, Plan: *plan, BuildScript: *script, ScenarioFile: *scenario})
		if err != nil {
			return err
		}
		return printPrepare(stdout, result)
	case "validate", "up":
		cfg := flags.String("config", "", "path to lab.json")
		plan := flags.String("plan", "", "optional plan checked before provisioning")
		halt := flags.Bool("halt-after-first-clone", false, "stop after registering the first clone for P2")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 || *cfg == "" {
			return errors.New("--config is required")
		}
		if args[0] == "validate" {
			result, err := core.Validate(ctx, vmlab.ConfigInput{Config: *cfg, Plan: *plan})
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "configuration valid: %s\n", result.Project)
			return nil
		}
		_, err := core.Up(ctx, vmlab.UpInput{Config: *cfg, Plan: *plan, HaltAfterFirstClone: *halt})
		return err
	case "compare":
		return compareCLI(ctx, core, flags, args[1:], stdout)
	case "inspect", "run", "stop", "resume", "status", "report", "down", "destroy":
		project := flags.String("project", "", "project ID")
		plan := flags.String("plan", "", "path to the experiment plan")
		series := flags.String("series", "", "series ID")
		rtt := flags.String("rtt", "", "validated P4 RTT CSV to include with the report")
		var haltCollection bool
		if args[0] == "run" {
			flags.BoolVar(&haltCollection, "halt-during-collection", false, "interrupt after copying the first artifact for P7")
		}
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if flags.NArg() != 0 {
			return errors.New("unexpected positional argument")
		}
		switch args[0] {
		case "inspect":
			guests, err := core.Inspect(ctx, *project)
			if err != nil {
				return err
			}
			for _, guest := range guests {
				line, err := json.Marshal(guest)
				if err != nil {
					return err
				}
				fmt.Fprintln(stdout, string(line))
			}
			return nil
		case "run":
			_, err := core.Run(ctx, vmlab.RunInput{Project: *project, Plan: *plan, HaltDuringCollection: haltCollection})
			return err
		case "resume":
			_, err := core.Resume(ctx, vmlab.RunInput{Project: *project, Series: *series})
			return err
		case "status":
			result, err := core.Status(ctx, *project, *series)
			if err != nil {
				return err
			}
			return json.NewEncoder(stdout).Encode(result)
		case "stop":
			return core.Stop(ctx, *project, *series)
		case "report":
			result, err := core.Report(ctx, *project, *series, *rtt)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "snapshot %s\n%s\n", result.Snapshot, strings.TrimSpace(result.Path))
			return nil
		case "down":
			return core.Down(ctx, *project)
		default:
			return destroyCLI(ctx, core, *project, stdin, stdout)
		}
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func compareCLI(ctx context.Context, core *vmlab.Core, flags *flag.FlagSet, args []string, stdout io.Writer) error {
	base := flags.String("base", "", "base series ID")
	candidate := flags.String("candidate", "", "candidate series ID")
	baseSnap := flags.String("base-snapshot", "", "base snapshot ID")
	candidateSnap := flags.String("candidate-snapshot", "", "candidate snapshot ID")
	if err := flags.Parse(args); err != nil {
		return err
	}
	explicit := *baseSnap != "" || *candidateSnap != ""
	if flags.NArg() != 0 || (explicit && (*base != "" || *candidate != "" || *baseSnap == "" || *candidateSnap == "")) ||
		(!explicit && (*base == "" || *candidate == "")) {
		return errors.New("pass two series IDs or two snapshot IDs")
	}
	var result vmlab.CompareResult
	var err error
	if explicit {
		result, err = core.CompareSnapshots(ctx, *baseSnap, *candidateSnap)
	} else {
		result, err = core.CompareSeries(ctx, *base, *candidate)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "base snapshot %s\ncandidate snapshot %s\ncomparison %s\n", result.BaseSnapshot, result.CandidateSnapshot, result.Path)
	return nil
}

func printPrepare(stdout io.Writer, result vmlab.PrepareResult) error {
	fmt.Fprintf(stdout, "project %s\n", result.Project)
	for _, guest := range result.Guests {
		fmt.Fprintf(stdout, "role %s %s ssh 127.0.0.1:%d %s\n", guest.Role, guest.UUID, guest.SSHPort, guest.Hostname)
	}
	reused := ""
	if result.Model.Reused {
		reused = " reused"
	}
	fmt.Fprintf(stdout, "model %s %s scenario %s executable %s%s\n",
		result.Model.Version, result.Model.BuildType, result.Model.ScenarioSHA256, result.Model.ExecutableSHA256, reused)
	fmt.Fprintf(stdout, "ca %s matched\n", result.CA.ClientSHA256)
	fmt.Fprintf(stdout, "payload %d %s matched\n", result.Payload.Size, result.Payload.SHA256)
	fmt.Fprintf(stdout, "prepare log %s\n", result.LogPath)
	fmt.Fprintf(stdout, "prepared %s\n", result.Project)
	return nil
}

func printDemo(stdout io.Writer, result vmlab.DemoResult) error {
	fmt.Fprintf(stdout, "project %s\n", result.Project)
	line := func(label string, series vmlab.DemoSeries) {
		fmt.Fprintf(stdout, "%s %s snapshot %s %d/%d median_time_total_s %.6f median_goodput_mbps %.6f\n",
			label, series.Series, series.Snapshot, series.Valid, series.Planned, series.MedianTime, series.MedianGoodput)
	}
	line("control", result.Control)
	line("a", result.A)
	line("b", result.B)
	fmt.Fprintf(stdout, "conditions %s\n", result.Conditions)
	fmt.Fprintf(stdout, "comparison %s\n", result.Comparison.Path)
	fmt.Fprintf(stdout, "reports %s %s %s\n", result.Control.Path, result.A.Path, result.B.Path)
	fmt.Fprintf(stdout, "demo %s\n", result.Status)
	return nil
}

func destroyCLI(ctx context.Context, core *vmlab.Core, project string, stdin io.Reader, stdout io.Writer) error {
	plan, err := core.PlanDestroy(ctx, project)
	if err != nil {
		return err
	}
	if plan.Empty() {
		fmt.Fprintln(stdout, "no registered project clones")
		return nil
	}
	fmt.Fprintln(stdout, "project", plan.Project)
	for _, device := range plan.Devices {
		fmt.Fprintf(stdout, "%s %s %s\n  disk %s %s\n  networks %s\n  NAT %s\n",
			device.VM.Role, device.VM.Name, device.VM.UUID, device.DiskID, device.Disk,
			strings.Join(device.Networks, ", "), device.Forward)
	}
	fmt.Fprintln(stdout, "Type the project ID to confirm removal:")
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	err = core.Destroy(ctx, plan, strings.TrimRight(line, "\r\n"))
	if errors.Is(err, vmlab.ErrDestroyCancelled) {
		fmt.Fprintln(stdout, "destroy cancelled")
		return nil
	}
	return err
}
