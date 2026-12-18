package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	os.Exit(run())
}

func run() int {
	cfg := defaults()
	inputPath := flag.String("input", "-", "JSONL file, or - for stdin")
	rootPath := flag.String("root", "", "root directory for related artifact files (required)")
	flag.IntVar(&cfg.workers, "workers", cfg.workers, "number of parsing workers")
	flag.IntVar(&cfg.inflight, "inflight", cfg.inflight, "maximum number of in-flight records")
	flag.IntVar(&cfg.maxLine, "max-line", cfg.maxLine, "maximum bytes per input line excluding LF")
	flag.IntVar(&cfg.maxState, "max-state", cfg.maxState, "maximum number of retained event IDs")
	flag.DurationVar(&cfg.window, "window", cfg.window, "event-time correlation window")
	flag.DurationVar(&cfg.lateness, "lateness", cfg.lateness, "event-time lateness allowance")
	flag.DurationVar(&cfg.timeout, "diagnostic-timeout", cfg.timeout, "per-file checksum deadline")
	flag.IntVar(&cfg.maxOutput, "diagnostic-output", cfg.maxOutput, "combined stdout and stderr byte limit")
	flag.Parse()
	if flag.NArg() != 0 || *rootPath == "" ||
		cfg.workers < 1 || cfg.workers > 64 || cfg.inflight < 1 || cfg.inflight > 256 ||
		cfg.maxLine < 128 || cfg.maxLine > 65536 || cfg.maxState < 1 || cfg.maxState > 65536 ||
		cfg.window < time.Millisecond || cfg.window > time.Hour ||
		cfg.lateness < 0 || cfg.lateness > time.Hour ||
		cfg.timeout < time.Millisecond || cfg.timeout > time.Minute ||
		cfg.maxOutput < 1 || cfg.maxOutput > 65536 {
		fmt.Fprintln(os.Stderr, "invalid arguments (see -h)")
		return 2
	}
	root, err := os.OpenRoot(*rootPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	defer root.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	name := *inputPath
	if name == "-" {
		name = "/proc/self/fd/0"
	}
	input, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	defer input.Close()
	output, err := os.OpenFile("/proc/self/fd/1", os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	defer output.Close()
	outputIdle := make(chan struct{})
	stopOutput := context.AfterFunc(ctx, func() {
		defer close(outputIdle)
		_ = output.SetWriteDeadline(time.Now())
	})
	defer stopOutput()
	beforeSummary := func() {
		if !stopOutput() {
			<-outputIdle
		}
		_ = output.SetWriteDeadline(time.Now().Add(time.Second))
	}
	code, err := analyze(ctx, input, output, cfg, artifactDigest(root, cfg), beforeSummary)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	return code
}

func artifactDigest(root *os.Root, cfg config) func(context.Context, string) (string, string) {
	return func(ctx context.Context, path string) (string, string) {
		if !validPath(path) {
			return "", "invalid_path"
		}
		f, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
		if err != nil {
			return "", "file_unavailable"
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return "", "not_regular_file"
		}
		return runDigest(ctx, cfg.timeout, cfg.maxOutput, f, func(ctx context.Context) *exec.Cmd {
			cmd := exec.CommandContext(ctx, "/usr/bin/sha256sum")
			cmd.Env = []string{"LC_ALL=C"}
			return cmd
		})
	}
}
