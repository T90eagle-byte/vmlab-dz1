package main

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"os/exec"
	"strings"
	"time"
)

type outputCap struct {
	buf      []byte
	overflow bool
	cancel   context.CancelFunc
}

func (b *outputCap) Write(p []byte) (int, error) {
	if len(p) > cap(b.buf)-len(b.buf) {
		b.overflow = true
		b.cancel()
		return 0, errors.New("diagnostic output limit exceeded")
	}
	b.buf = append(b.buf, p...)
	return len(p), nil
}

func runDigest(parent context.Context, timeout time.Duration, limit int, file io.Reader,
	command func(context.Context) *exec.Cmd) (string, string) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	out := &outputCap{buf: make([]byte, 0, limit), cancel: cancel}
	cmd := command(ctx)
	cmd.Stdin = file
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	switch {
	case out.overflow:
		return "", "output_limit"
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", "timeout"
	case err != nil:
		return "", "diagnostic_failed"
	}
	digest, ok := strings.CutSuffix(string(out.buf), "  -\n")
	raw, decodeErr := hex.DecodeString(digest)
	if !ok || decodeErr != nil || len(raw) != 32 {
		return "", "invalid_diagnostic_output"
	}
	return strings.ToLower(digest), ""
}
