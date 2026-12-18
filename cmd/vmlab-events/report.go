package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"
)

type config struct {
	workers, inflight, maxLine, maxState int
	window, lateness, timeout            time.Duration
	maxOutput                            int
}

func defaults() config {
	return config{workers: 1, inflight: 32, maxLine: 16384, maxState: 8192,
		window: 30 * time.Second, lateness: 5 * time.Second, timeout: 2 * time.Second, maxOutput: 1024}
}

type summary struct {
	Kind             string            `json:"kind"`
	Status           string            `json:"status"`
	Reason           string            `json:"reason,omitempty"`
	Accepted         map[string]uint64 `json:"accepted"`
	Rejected         map[string]uint64 `json:"rejected"`
	Findings         map[string]uint64 `json:"findings"`
	DiagnosticErrors map[string]uint64 `json:"diagnostic_errors"`
}

type reportError struct{ error }

func analyze(ctx context.Context, input io.ReadCloser, output io.Writer, cfg config,
	hash func(context.Context, string) (string, string), beforeSummary func()) (int, error) {
	defer input.Close()
	enc := json.NewEncoder(output)
	emit := func(row any) error {
		if err := enc.Encode(row); err != nil {
			return &reportError{err}
		}
		return nil
	}
	header := struct {
		Kind    string `json:"kind"`
		Version int    `json:"schema_version"`
	}{Kind: "header", Version: 1}
	if err := emit(header); err != nil {
		return 4, err
	}

	a := analyzer{cfg: cfg, emit: emit, hash: hash, seen: make(map[key]struct{}),
		candidates: make(map[string]map[key]event), summary: summary{
			Kind: "summary", Status: "complete", Accepted: make(map[string]uint64),
			Rejected: make(map[string]uint64), Findings: make(map[string]uint64),
			DiagnosticErrors: make(map[string]uint64),
		}}
	err := pipeline(ctx, input, cfg, func(rec record) error { return a.accept(ctx, rec) })
	code := 0
	var writeErr *reportError
	var readErr *inputError
	switch {
	case errors.As(err, &writeErr):
		return 4, err
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		code, a.summary.Reason = 130, "cancelled"
	case errors.As(err, &readErr):
		code, a.summary.Reason = 3, "input_error"
	case errors.Is(err, errStateLimit):
		code, a.summary.Reason = 5, "state_limit"
	case len(a.summary.DiagnosticErrors) > 0:
		code, a.summary.Reason = 5, "diagnostic_error"
	}
	if code != 0 {
		a.summary.Status = "partial"
	}
	beforeSummary()
	if writeErr := emit(a.summary); writeErr != nil {
		return 4, writeErr
	}
	return code, err
}
