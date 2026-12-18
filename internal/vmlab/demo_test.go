package vmlab

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type demoHarness struct {
	fixture   *automationFixture
	plans     map[string]ExperimentPlan
	ids       map[string]string
	failAt    string
	reportAt  string
	emptyID   bool
	calls     []string
	lockErr   error
	statusErr error
}

func newDemoHarness(t *testing.T) *demoHarness {
	t.Helper()
	fixture := newAutomationFixture(t)
	t.Cleanup(fixture.stop)
	cfg := fixture.cfg
	otherBox, machines := configuredInventory(t, fixture.root, cfg)
	for uuid, info := range otherBox.info {
		fixture.box.info[uuid] = info
	}
	fixture.box.registered = append(fixture.box.registered, otherBox.registered...)
	fixture.box.disks = otherBox.disks
	for _, machine := range machines {
		info := fixture.box.info[machine.UUID]
		info["VMState"] = "running"
		if err := fixture.guests[machine.Role].start(cfg.Roles[machine.Role].Port); err != nil {
			t.Fatal(err)
		}
	}
	store := inventoryProject(t, fixture.root, cfg, machines)
	store.close()
	plans := map[string]ExperimentPlan{
		"control": {Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"},
		"a":       {Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"},
		"b":       {Version: 1, Delay: []int{25}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"},
	}
	ids := map[string]string{
		"control": "11111111-1111-4111-8111-111111111111",
		"a":       "22222222-2222-4222-8222-222222222222",
		"b":       "33333333-3333-4333-8333-333333333333",
	}
	return &demoHarness{fixture: fixture, plans: plans, ids: ids}
}

func (h *demoHarness) planPaths(t *testing.T) DemoInput {
	t.Helper()
	dir := t.TempDir()
	paths := map[string]string{}
	for label, plan := range h.plans {
		path := filepath.Join(dir, label+".json")
		if err := writeJSON(path, plan); err != nil {
			t.Fatal(err)
		}
		paths[label] = path
	}
	return DemoInput{Project: h.fixture.cfg.Name, ControlPlan: paths["control"], SeriesAPlan: paths["a"], SeriesBPlan: paths["b"]}
}

func (h *demoHarness) run(ctx context.Context, s *projectStore, cfg labConfig, plan ExperimentPlan) (DemoSeries, error) {
	label := ""
	for name, candidate := range h.plans {
		if candidate.Delay[0] == plan.Delay[0] && candidate.Repeats == plan.Repeats {
			label = name
			break
		}
	}
	h.calls = append(h.calls, label)
	series := DemoSeries{Series: h.ids[label], Planned: h.plans[label].Repeats, Valid: h.plans[label].Repeats,
		MedianTime: 8.5, MedianGoodput: 9.4}
	if label == "control" {
		series.Planned, series.Valid, series.MedianTime = 1, 1, 8.5
	}
	if h.emptyID && label == "control" {
		return DemoSeries{}, nil
	}
	if h.failAt == label {
		return series, errors.New("simulated failure")
	}
	if h.reportAt == label {
		series.Series = "99999999-9999-4999-8999-999999999999"
		return series, nil
	}

	planJSON, _ := json.Marshal(plan)
	if _, err := s.db.Exec("INSERT INTO series VALUES (?,?)", series.Series, string(planJSON)); err != nil {
		return series, err
	}
	for repeat := 1; repeat <= plan.Repeats; repeat++ {
		run := strings.Replace(series.Series, "-1111-", "-2222-", 1)
		if _, err := s.db.Exec("INSERT INTO run VALUES (?,?,?)", run+"-"+string(rune('0'+repeat)), series.Series, repeat); err != nil {
			return series, err
		}
	}
	return series, nil
}

func (h *demoHarness) install() {
	h.fixture.core.demoSeries = h.run
}

func TestDemoRunsControlAndBothSeries(t *testing.T) {
	h := newDemoHarness(t)
	h.install()
	result, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(h.calls, ",") != "control,a,b" {
		t.Fatalf("series order: %v", h.calls)
	}
	if result.Status != "succeeded" {
		t.Fatalf("status=%s", result.Status)
	}
	for _, series := range []DemoSeries{result.Control, result.A, result.B} {
		if series.Snapshot == "" || series.Path == "" {
			t.Fatalf("report was not stored: %+v", series)
		}
		if _, err := os.Stat(filepath.Join(series.Path, "report.html")); err != nil {
			t.Fatalf("report file: %v", err)
		}
	}
	if result.Comparison.Path == "" || result.Comparison.BaseSnapshot != result.A.Snapshot ||
		result.Comparison.CandidateSnapshot != result.B.Snapshot {
		t.Fatalf("comparison did not use the produced snapshots: %+v", result.Comparison)
	}
	if result.A.MedianTime != 8.5 || result.B.MedianGoodput != 9.4 {
		t.Fatalf("medians were not reported: %+v", result)
	}
}

func TestDemoStopsWhenControlFails(t *testing.T) {
	h := newDemoHarness(t)
	h.failAt = "control"
	h.install()
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	var demoErr *DemoError
	if !errors.As(err, &demoErr) || demoErr.Stage != "control" {
		t.Fatalf("expected a control failure, got %v", err)
	}
	if strings.Join(h.calls, ",") != "control" {
		t.Fatalf("series A must not start: %v", h.calls)
	}
	if demoErr.Recovery == "" {
		t.Fatal("no recovery instruction was returned")
	}
}

func TestDemoRejectsMissingSeriesID(t *testing.T) {
	h := newDemoHarness(t)
	h.emptyID = true
	h.install()
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	if err == nil || !strings.Contains(err.Error(), "series ID") {
		t.Fatalf("a missing series ID must be an error, got %v", err)
	}
}

func TestDemoStopsWhenSeriesAIsIncomplete(t *testing.T) {
	h := newDemoHarness(t)
	h.failAt = "a"
	h.install()
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	var demoErr *DemoError
	if !errors.As(err, &demoErr) || demoErr.Stage != "series-a" || demoErr.Series != h.ids["a"] {
		t.Fatalf("expected series A failure, got %v", err)
	}
	if strings.Join(h.calls, ",") != "control,a" {
		t.Fatalf("series B must not start: %v", h.calls)
	}
}

func TestDemoStopsWhenSeriesBIsIncomplete(t *testing.T) {
	h := newDemoHarness(t)
	h.failAt = "b"
	h.install()
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	var demoErr *DemoError
	if !errors.As(err, &demoErr) || demoErr.Stage != "series-b" {
		t.Fatalf("expected series B failure, got %v", err)
	}
}

func TestDemoStopsOnReportFailure(t *testing.T) {
	h := newDemoHarness(t)
	h.reportAt = "a"
	h.install()
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	var demoErr *DemoError
	if !errors.As(err, &demoErr) || demoErr.Stage != "series-a-report" {
		t.Fatalf("expected a report failure, got %v", err)
	}
}

func TestDemoKeepsProjectLockedAndStatusAvailable(t *testing.T) {
	h := newDemoHarness(t)
	original := h.run
	h.fixture.core.demoSeries = func(ctx context.Context, s *projectStore, cfg labConfig, plan ExperimentPlan) (DemoSeries, error) {
		if _, err := openProject(ctx, h.fixture.root, cfg.Name, false); err == nil {
			h.lockErr = errors.New("the project lock was not held")
		} else if !strings.Contains(err.Error(), "cannot acquire project lock") {
			h.lockErr = err
		}
		if plan.Delay[0] == 25 {
			if _, err := h.fixture.core.Status(ctx, cfg.Name, h.ids["a"]); err != nil {
				h.statusErr = err
			}
		}
		return original(ctx, s, cfg, plan)
	}
	_, err := h.fixture.core.Demo(context.Background(), h.planPaths(t))
	if h.lockErr != nil {
		t.Fatalf("the project lock was not held: %v", h.lockErr)
	}
	if h.statusErr != nil {
		t.Fatalf("status must work during the demonstration: %v", h.statusErr)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestDemoRejectsPlanThatBreaksTheMethod(t *testing.T) {
	h := newDemoHarness(t)
	input := h.planPaths(t)
	if err := writeJSON(input.SeriesBPlan, ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.fixture.core.Demo(context.Background(), input); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("an invalid plan must be rejected before the experiment, got %v", err)
	}
}

func TestDemoFreezesPlansBeforeControl(t *testing.T) {
	h := newDemoHarness(t)
	in := h.planPaths(t)
	h.fixture.core.demoSeries = func(ctx context.Context, s *projectStore, cfg labConfig, plan ExperimentPlan) (DemoSeries, error) {
		if len(h.calls) == 0 {
			if err := writeJSON(in.SeriesBPlan, h.plans["a"]); err != nil {
				t.Fatal(err)
			}
		}
		return h.run(ctx, s, cfg, plan)
	}
	if _, err := h.fixture.core.Demo(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	if strings.Join(h.calls, ",") != "control,a,b" {
		t.Fatalf("plans changed during demo: %v", h.calls)
	}
}
