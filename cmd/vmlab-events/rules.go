package main

import (
	"container/heap"
	"context"
	"errors"
	"slices"
	"time"
)

const (
	integrityRule = "ARTIFACT_SHA256_MISMATCH"
	captureRule   = "DOWNLOAD_WITH_INCOMPLETE_CAPTURE"
)

var errStateLimit = errors.New("analysis state limit reached")

type key struct{ source, id string }

func (e event) key() key { return key{e.Source, e.ID} }

type expiry []event

func (q expiry) Len() int           { return len(q) }
func (q expiry) Less(i, j int) bool { return q[i].Time.Before(q[j].Time) }
func (q expiry) Swap(i, j int)      { q[i], q[j] = q[j], q[i] }
func (q *expiry) Push(x any)        { *q = append(*q, x.(event)) }
func (q *expiry) Pop() any {
	last := len(*q) - 1
	e := (*q)[last]
	(*q)[last] = event{}
	*q = (*q)[:last]
	return e
}

type finding struct {
	Kind     string     `json:"kind"`
	Rule     string     `json:"rule"`
	Attempt  string     `json:"attempt_id"`
	Context  any        `json:"context"`
	Evidence []evidence `json:"evidence"`
}

type digestContext struct {
	Path     string `json:"path"`
	Expected string `json:"expected_sha256"`
	Actual   string `json:"actual_sha256"`
}

type captureContext struct {
	Point    string `json:"point"`
	Size     int64  `json:"size_download"`
	DeltaMS  int64  `json:"delta_ms"`
	WindowMS int64  `json:"window_ms"`
}

type diagnosticRecord struct {
	Kind     string   `json:"kind"`
	Attempt  string   `json:"attempt_id"`
	Path     string   `json:"path"`
	Reason   string   `json:"reason"`
	Evidence evidence `json:"evidence"`
}

type analyzer struct {
	cfg        config
	emit       func(any) error
	hash       func(context.Context, string) (string, string)
	summary    summary
	watermark  time.Time
	expiry     expiry
	seen       map[key]struct{}
	candidates map[string]map[key]event
}

func (a *analyzer) prune(before time.Time) {
	for len(a.expiry) > 0 && a.expiry[0].Time.Before(before) {
		old := heap.Pop(&a.expiry).(event)
		delete(a.seen, old.key())
		if group := a.candidates[old.Attempt]; group != nil {
			delete(group, old.key())
			if len(group) == 0 {
				delete(a.candidates, old.Attempt)
			}
		}
	}
}

func (a *analyzer) accept(ctx context.Context, rec record) error {
	if rec.reject != "" {
		a.summary.Rejected[rec.reject]++
		return nil
	}
	e := rec.event
	if e.Time.Before(a.watermark.Add(-a.cfg.lateness)) {
		a.summary.Rejected["late"]++
		return nil
	}
	if _, found := a.seen[e.key()]; found {
		a.summary.Rejected["duplicate"]++
		return nil
	}
	if e.Time.After(a.watermark) {
		a.watermark = e.Time
	}
	a.prune(a.watermark.Add(-a.cfg.lateness - a.cfg.window))
	if len(a.seen) == a.cfg.maxState {
		a.summary.Rejected["state_limit"]++
		return errStateLimit
	}
	a.seen[e.key()] = struct{}{}
	heap.Push(&a.expiry, event{evidence: e.evidence, Attempt: e.Attempt})
	a.summary.Accepted[e.Source]++
	switch {
	case e.Type == "artifact_expected":
		actual, reason := a.hash(ctx, e.Path)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if reason != "" {
			a.summary.DiagnosticErrors[reason]++
			return a.emit(diagnosticRecord{"diagnostic_error", e.Attempt, e.Path, reason, e.evidence})
		}
		if actual != e.SHA {
			return a.find(integrityRule, e.Attempt, digestContext{e.Path, e.SHA, actual}, e.evidence)
		}
	case e.Type == "capture_incomplete" || e.successfulDownload():
		return a.correlate(ctx, e)
	}
	return nil
}

func (a *analyzer) find(rule, attempt string, details any, sources ...evidence) error {
	a.summary.Findings[rule]++
	return a.emit(finding{"finding", rule, attempt, details, sources})
}

func (a *analyzer) correlate(ctx context.Context, e event) error {
	group := a.candidates[e.Attempt]
	if group == nil {
		group = make(map[key]event)
		a.candidates[e.Attempt] = group
	}
	var matches []event
	for _, other := range group {
		if other.Type != e.Type && e.Time.Sub(other.Time).Abs() <= a.cfg.window {
			matches = append(matches, other)
		}
	}
	slices.SortFunc(matches, func(x, y event) int {
		if x.Line < y.Line {
			return -1
		}
		if x.Line > y.Line {
			return 1
		}
		return 0
	})
	for _, other := range matches {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		download, capture := e, other
		if e.Type == "capture_incomplete" {
			download, capture = other, e
		}
		details := captureContext{capture.Point, *download.Bytes,
			capture.Time.Sub(download.Time).Milliseconds(), a.cfg.window.Milliseconds()}
		if err := a.find(captureRule, e.Attempt, details, download.evidence, capture.evidence); err != nil {
			return err
		}
	}
	group[e.key()] = e
	return nil
}
