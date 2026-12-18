package vmlab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

// Event is a progress message emitted by a long-running operation. Kind is a
// stable machine-readable label; Message is the human-readable line the CLI
// prints and a GUI may display as-is.
type Event struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
	Project string `json:"project,omitempty"`
	Series  string `json:"series,omitempty"`
	Attempt string `json:"attempt,omitempty"`
}

// Options configures a Core instance.
type Options struct {
	// Root is the data root that contains the projects directory. An empty
	// value means the current working directory, which keeps the historical
	// behavior of running the CLI from the repository root.
	Root string
	// Events receives progress messages. A nil handler discards them.
	Events func(Event)
	// Halt reproduces the P7 collection interruption. It must terminate the
	// process without running deferred cleanup, like the historical os.Exit(73).
	Halt func(code int)
	// VBoxExecutable overrides the VirtualBox command used by the instance.
	VBoxExecutable string
}

// Core exposes the stand and experiment operations without a command-line
// parser, console formatting, stdin or process exit calls. The CLI and a future
// local GUI use the same methods.
type Core struct {
	root       string
	events     func(Event)
	halt       func(int)
	box        virtualBox
	sshReady   time.Duration
	modelBuild time.Duration
	modelWait  time.Duration
	demoSeries func(context.Context, *projectStore, labConfig, ExperimentPlan) (DemoSeries, error)
}

// New creates a Core for the given data root.
func New(opts Options) (*Core, error) {
	root := opts.Root
	if root == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		root = wd
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	box := newVirtualBox()
	if opts.VBoxExecutable != "" {
		box = virtualBox{executable: opts.VBoxExecutable}
	}
	return &Core{root: abs, events: opts.Events, halt: opts.Halt, box: box}, nil
}

// Root returns the absolute data root of this instance.
func (c *Core) Root() string { return c.root }

func (c *Core) emit(kind, format string, args ...any) {
	c.publish(Event{Kind: kind, Message: fmt.Sprintf(format, args...)})
}

func (c *Core) publish(event Event) {
	if c == nil || c.events == nil {
		return
	}
	c.events(event)
}

func (c *Core) haltCollection() {
	if c == nil || c.halt == nil {
		panic("vmlab: collection interruption requested without a halt handler")
	}
	c.halt(73)
}

// ValidateResult reports the checked project.
type ValidateResult struct {
	Project string
}

// ConfigInput names the configuration and the optional experiment plan.
type ConfigInput struct {
	Config string
	Plan   string
}

// UpInput describes one deployment request.
type UpInput struct {
	Config              string
	Plan                string
	HaltAfterFirstClone bool
}

// UpResult reports the project and the three role clones after deployment.
type UpResult struct {
	Project  string
	Machines []Machine
}

// GuestStatus is the readiness result of one guest.
type GuestStatus struct {
	Role     string `json:"role"`
	UUID     string `json:"uuid"`
	SSHPort  int    `json:"ssh_port"`
	Hostname string `json:"hostname"`
	SSH      string `json:"ssh"`
}

// RunInput describes a new series or, when Series is set, a resume.
type RunInput struct {
	Project              string
	Plan                 string
	Series               string
	HaltDuringCollection bool
}

// SeriesResult reports the series that was executed or resumed.
type SeriesResult struct {
	Series string
}

// ReportResult reports the stored snapshot and its directory.
type ReportResult struct {
	Snapshot string
	Path     string
}

// CompareResult reports the two snapshots and the comparison directory.
type CompareResult struct {
	BaseSnapshot      string
	CandidateSnapshot string
	Path              string
}

// DestroyPlan is the confirmed set of resources of one project.
type DestroyPlan struct {
	Project string
	Devices []Deletion
}

// Empty reports whether the project has no registered clones.
func (p DestroyPlan) Empty() bool { return len(p.Devices) == 0 }

// ErrDestroyCancelled is returned when the confirmation does not match the plan.
var ErrDestroyCancelled = errors.New("destroy cancelled")

func loadLab(configPath, planPath string) (labConfig, *ExperimentPlan, error) {
	var c labConfig
	if err := readJSON(configPath, &c); err != nil {
		return c, nil, err
	}
	if err := c.validate(); err != nil {
		return c, nil, err
	}
	if planPath == "" {
		return c, nil, nil
	}
	var p ExperimentPlan
	if err := readJSON(planPath, &p); err != nil {
		return c, nil, err
	}
	if err := p.validate(); err != nil {
		return c, nil, err
	}
	if err := p.executable(); err != nil {
		return c, nil, err
	}
	return c, &p, nil
}

func (c *Core) project(ctx context.Context, project, series string, snapshot bool) (string, error) {
	if project != "" {
		return project, nil
	}
	return projectForRecord(ctx, c.root, series, snapshot)
}

// Validate checks the configuration, the templates and the optional plan
// without creating or changing stand resources.
func (c *Core) Validate(ctx context.Context, in ConfigInput) (ValidateResult, error) {
	var result ValidateResult
	cfg, _, err := loadLab(in.Config, in.Plan)
	if err != nil {
		return result, err
	}
	if err := c.box.templates(ctx, cfg); err != nil {
		return result, err
	}
	if err := c.box.capacity(ctx, cfg, roles); err != nil {
		return result, err
	}
	return ValidateResult{Project: cfg.Name}, nil
}

// Up deploys the project clones, reusing the ones already registered.
func (c *Core) Up(ctx context.Context, in UpInput) (UpResult, error) {
	var result UpResult
	cfg, _, err := loadLab(in.Config, in.Plan)
	if err != nil {
		return result, err
	}
	if err := c.box.templates(ctx, cfg); err != nil {
		return result, err
	}
	cfg, _, err = c.resolvePorts(ctx, cfg, EnvironmentStatus{})
	if err != nil {
		return result, err
	}
	s, err := openProject(ctx, c.root, cfg.Name, true)
	if err != nil {
		return result, err
	}
	s.core = c
	defer s.close()
	if err := deploy(ctx, s, c.box, cfg, in.HaltAfterFirstClone); err != nil {
		return result, err
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return result, err
	}
	return UpResult{Project: cfg.Name, Machines: machines}, nil
}

// Inspect verifies the clones and the SSH access of every role.
func (c *Core) Inspect(ctx context.Context, project string) ([]GuestStatus, error) {
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return nil, err
	}
	s.core = c
	defer s.close()
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return nil, err
	}
	return inspect(ctx, s, c.box, cfg)
}

// Run starts a new series from the given plan.
func (c *Core) Run(ctx context.Context, in RunInput) (SeriesResult, error) {
	if in.Project == "" {
		return SeriesResult{}, errors.New("--project is required")
	}
	return c.execute(ctx, in.Project, in.Plan, "", in.HaltDuringCollection)
}

// Resume reconciles unfinished attempts of the series and repeats the missing
// runs under the stored plan.
func (c *Core) Resume(ctx context.Context, in RunInput) (SeriesResult, error) {
	if in.Series == "" {
		return SeriesResult{}, errors.New("--series is required")
	}
	project, err := c.project(ctx, in.Project, in.Series, false)
	if err != nil {
		return SeriesResult{}, err
	}
	return c.execute(ctx, project, "", in.Series, false)
}

func (c *Core) execute(ctx context.Context, project, planPath, series string, halt bool) (SeriesResult, error) {
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return SeriesResult{}, err
	}
	s.core = c
	defer s.close()
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return SeriesResult{}, err
	}
	id, err := executeSeries(ctx, c.box, s, cfg, planPath, series, halt)
	return SeriesResult{Series: id}, err
}

// Status returns the stored results of the series.
func (c *Core) Status(ctx context.Context, project, series string) (SeriesSnapshot, error) {
	project, err := c.project(ctx, project, series, false)
	if err != nil {
		return SeriesSnapshot{}, err
	}
	s, err := openActivity(ctx, c.root, project, true)
	if err != nil {
		return SeriesSnapshot{}, err
	}
	s.core = c
	defer s.db.Close()
	return s.seriesResults(ctx, series)
}

// Stop requests the active attempt of the series to stop.
func (c *Core) Stop(ctx context.Context, project, series string) error {
	project, err := c.project(ctx, project, series, false)
	if err != nil {
		return err
	}
	s, err := openActivity(ctx, c.root, project, false)
	if err != nil {
		return err
	}
	s.core = c
	defer s.db.Close()
	return s.requestStop(ctx, series)
}

// Report stores an immutable snapshot of the series and writes HTML and CSV.
func (c *Core) Report(ctx context.Context, project, series, rttPath string) (ReportResult, error) {
	project, err := c.project(ctx, project, series, false)
	if err != nil {
		return ReportResult{}, err
	}
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return ReportResult{}, err
	}
	s.core = c
	defer s.close()
	return report(ctx, s, series, rttPath)
}

// CompareSeries compares the latest snapshots of two series.
func (c *Core) CompareSeries(ctx context.Context, base, candidate string) (CompareResult, error) {
	return c.compare(ctx, base, candidate, false)
}

// CompareSnapshots compares two explicitly named stored snapshots.
func (c *Core) CompareSnapshots(ctx context.Context, base, candidate string) (CompareResult, error) {
	return c.compare(ctx, base, candidate, true)
}

func (c *Core) compare(ctx context.Context, base, candidate string, explicit bool) (CompareResult, error) {
	a, err := loadSnapshot(ctx, c.root, base, explicit)
	if err != nil {
		return CompareResult{}, err
	}
	b, err := loadSnapshot(ctx, c.root, candidate, explicit)
	if err != nil {
		return CompareResult{}, err
	}
	return compareReports(a, b)
}

// Down stops the project clones gracefully.
func (c *Core) Down(ctx context.Context, project string) error {
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return err
	}
	s.core = c
	defer s.close()
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return err
	}
	return down(ctx, c.box, s, cfg)
}

// PlanDestroy builds the list of project resources that would be removed.
func (c *Core) PlanDestroy(ctx context.Context, project string) (DestroyPlan, error) {
	var plan DestroyPlan
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return plan, err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return plan, err
	}
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return plan, err
	}
	devices, err := destructionPlan(ctx, c.box, s, cfg)
	if err != nil {
		return plan, err
	}
	return DestroyPlan{Project: project, Devices: devices}, nil
}

// Destroy removes the resources of a plan after the caller supplied the project
// identifier as confirmation. The plan is rebuilt and compared before the first
// destructive command.
func (c *Core) Destroy(ctx context.Context, plan DestroyPlan, confirmation string) error {
	if confirmation != plan.Project {
		return ErrDestroyCancelled
	}
	s, err := openProject(ctx, c.root, plan.Project, false)
	if err != nil {
		return err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return err
	}
	cfg, err := s.configuration(ctx, plan.Project)
	if err != nil {
		return err
	}
	verified, err := destructionPlan(ctx, c.box, s, cfg)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(verified, plan.Devices) {
		return errors.New("destruction plan changed after confirmation")
	}
	for _, device := range plan.Devices {
		info, err := c.box.info(ctx, device.VM.UUID)
		if err != nil {
			return err
		}
		if info["UUID"] != device.VM.UUID || info["name"] != device.VM.Name ||
			!strings.EqualFold(filepath.Clean(info["CfgFile"]), device.Config) || info["VMState"] != "poweroff" {
			return fmt.Errorf("resource %s changed after confirmation", device.VM.UUID)
		}
		if _, err := os.Stat(device.Disk); err != nil {
			return fmt.Errorf("disk %s is unavailable before removal: %w", device.Disk, err)
		}
		if _, err := c.box.command(ctx, "unregistervm", device.VM.UUID, "--delete"); err != nil {
			return err
		}
		if _, err := os.Stat(device.Disk); !os.IsNotExist(err) {
			return fmt.Errorf("deletion of disk not verified: %s", device.Disk)
		}
		s.emit("removed", "removed %s %s", device.VM.Role, device.VM.UUID)
	}
	return nil
}
