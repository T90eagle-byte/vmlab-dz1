package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestArtifactRoot(t *testing.T) {
	dir := t.TempDir()
	rootDir := filepath.Join(dir, "root")
	if err := os.Mkdir(rootDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"root/payload.bin", "outside"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("abc"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../outside", filepath.Join(rootDir, "link")); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	hash := artifactDigest(root, defaults())
	if actual, reason := hash(t.Context(), "payload.bin"); reason != "" ||
		actual != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatalf("digest=%q reason=%q", actual, reason)
	}
	for path, want := range map[string]string{
		"../outside": "invalid_path", "link": "file_unavailable", "--help": "invalid_path",
		filepath.Join(dir, "outside"): "invalid_path",
	} {
		if actual, reason := hash(t.Context(), path); actual != "" || reason != want {
			t.Fatalf("path %q: digest=%q reason=%q", path, actual, reason)
		}
	}
}

func TestCancellationWithFullQueueAndChild(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := defaults()
	cfg.workers, cfg.inflight = 1, 3
	input := &countingInput{line: artifactLine(0, "hash", "A", "payload.bin"), reads: make(chan int, 4), closed: make(chan struct{})}
	marker := filepath.Join(t.TempDir(), "pid")
	command := helperCommand(t, "sleep", marker)
	var out bytes.Buffer
	done := make(chan int, 1)
	var child *exec.Cmd
	go func() {
		code, _ := analyze(ctx, input, &out, cfg, func(ctx context.Context, _ string) (string, string) {
			return runDigest(ctx, time.Minute, 128, nil, func(ctx context.Context) *exec.Cmd {
				child = command(ctx)
				return child
			})
		}, func() {})
		done <- code
	}()
	for i := 1; i <= cfg.inflight; i++ {
		select {
		case n := <-input.reads:
			if n != i {
				t.Fatalf("read count %d want %d", n, i)
			}
		case <-ctx.Done():
			t.Fatal("queue did not fill")
		}
	}
	var pid int
	for pid == 0 {
		raw, err := os.ReadFile(marker)
		if err == nil {
			pid, _ = strconv.Atoi(string(raw))
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		select {
		case n := <-input.reads:
			t.Fatalf("read %d crossed the in-flight limit", n)
		case <-ctx.Done():
			t.Fatal("diagnostic did not start")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("cancel exit code %d", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("workers did not exit after cancellation")
	}
	if child == nil || child.ProcessState == nil || !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		t.Fatal("diagnostic child was not stopped and reaped")
	}
	_, end := decodeReport(t, out.Bytes())
	if end.Status != "partial" || end.Reason != "cancelled" {
		t.Fatalf("summary=%+v", end)
	}
}
