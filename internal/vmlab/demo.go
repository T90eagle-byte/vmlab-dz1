package vmlab

import (
	"context"
	"errors"
	"fmt"
)

// DemoInput names the project and the approved plans of the demonstration.
type DemoInput struct {
	Project     string
	ControlPlan string
	SeriesAPlan string
	SeriesBPlan string
	RTTPath     string
}

// DemoSeries reports one executed series of the demonstration.
type DemoSeries struct {
	Series        string
	Snapshot      string
	Path          string
	Valid         int
	Planned       int
	MedianTime    float64
	MedianGoodput float64
}

// DemoResult is the structured outcome of the demonstration.
type DemoResult struct {
	Project    string
	Control    DemoSeries
	A          DemoSeries
	B          DemoSeries
	Comparison CompareResult
	Conditions string
	Status     string
}

// DemoError reports the stage where the demonstration stopped.
type DemoError struct {
	Stage    string
	Series   string
	Attempt  string
	Recovery string
	Err      error
}

func (e *DemoError) Error() string {
	message := fmt.Sprintf("demo stopped at %s: %v", e.Stage, e.Err)
	if e.Series != "" {
		message += fmt.Sprintf(" (series %s", e.Series)
		if e.Attempt != "" {
			message += ", attempt " + e.Attempt
		}
		message += ")"
	}
	if e.Recovery != "" {
		message += "; continuation: " + e.Recovery
	}
	return message
}

func (e *DemoError) Unwrap() error { return e.Err }

func demoPlan(path, label string, delay, repeats int) (ExperimentPlan, error) {
	var plan ExperimentPlan
	if path == "" {
		return plan, fmt.Errorf("%s plan is required", label)
	}
	if err := readJSON(path, &plan); err != nil {
		return plan, fmt.Errorf("%s plan: %w", label, err)
	}
	if err := plan.validate(); err != nil {
		return plan, fmt.Errorf("%s plan: %w", label, err)
	}
	if err := plan.executable(); err != nil {
		return plan, fmt.Errorf("%s plan: %w", label, err)
	}
	if len(plan.Delay) != 1 || plan.Delay[0] != delay || plan.Repeats != repeats {
		return plan, fmt.Errorf("%s plan does not match the demonstration method", label)
	}
	return plan, nil
}

// Demo runs the standard demonstration: control attempt, series A, series B and
// an explicit comparison of the snapshots produced in this run. The project is
// opened once and stays locked, so another manager cannot intervene between the
// steps, while status and stop remain available through separate connections.
func (c *Core) Demo(ctx context.Context, in DemoInput) (result DemoResult, ret error) {
	result.Project = in.Project
	result.Status = "failed"
	if in.Project == "" {
		return result, errors.New("--project is required")
	}
	control, err := demoPlan(in.ControlPlan, "control", 0, 1)
	if err != nil {
		return result, err
	}
	a, err := demoPlan(in.SeriesAPlan, "series A", 0, 2)
	if err != nil {
		return result, err
	}
	b, err := demoPlan(in.SeriesBPlan, "series B", 25, 2)
	if err != nil {
		return result, err
	}
	s, err := openProject(ctx, c.root, in.Project, false)
	if err != nil {
		return result, err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return result, err
	}
	cfg, err := s.configuration(ctx, in.Project)
	if err != nil {
		return result, err
	}
	fail := func(stage string, series DemoSeries, err error) (DemoResult, error) {
		result.Status = "failed"
		attempt := ""
		if series.Series != "" {
			attempt = latestAttempt(ctx, s, series.Series)
		}
		recovery := ""
		if series.Series != "" {
			recovery = fmt.Sprintf("vmlab status --series %s; vmlab resume --series %s", series.Series, series.Series)
		}
		return result, &DemoError{Stage: stage, Series: series.Series, Attempt: attempt, Recovery: recovery, Err: err}
	}
	c.emit("demo", "demo %s: checking the stand", in.Project)
	if _, err := inspect(ctx, s, c.box, cfg); err != nil {
		return fail("readiness", DemoSeries{}, err)
	}

	run := c.demoSeries
	if run == nil {
		run = c.executeDemoSeries
	}
	reportSeries := func(stage string, series DemoSeries) (DemoSeries, error) {
		report, err := report(ctx, s, series.Series, in.RTTPath)
		if err != nil {
			return series, err
		}
		series.Snapshot, series.Path = report.Snapshot, report.Path
		return series, nil
	}

	steps := []struct {
		stage string
		plan  ExperimentPlan
		into  *DemoSeries
	}{
		{"control", control, &result.Control},
		{"series-a", a, &result.A},
		{"series-b", b, &result.B},
	}
	for _, step := range steps {
		c.emit("demo", "demo %s: %s", in.Project, step.stage)
		series, err := run(ctx, s, cfg, step.plan)
		*step.into = series
		if err != nil {
			return fail(step.stage, series, err)
		}
		series, err = reportSeries(step.stage, series)
		if err != nil {
			return fail(step.stage+"-report", series, err)
		}
		*step.into = series
	}

	base, err := loadSnapshot(ctx, c.root, result.A.Snapshot, true)
	if err != nil {
		return fail("compare", result.A, err)
	}
	candidate, err := loadSnapshot(ctx, c.root, result.B.Snapshot, true)
	if err != nil {
		return fail("compare", result.B, err)
	}
	comparison, err := compareReports(base, candidate)
	if err != nil {
		return fail("compare", result.B, err)
	}
	result.Comparison = comparison
	result.Conditions = conditionsVerdict(compareConditions(base.Profile, candidate.Profile))
	result.Status = "succeeded"
	c.emit("demo", "demo %s: succeeded", in.Project)
	return result, nil
}

// executeDemoSeries is the production run of one demonstration series: the
// existing core execution followed by a check that every planned repeat was
// accepted.
func (c *Core) executeDemoSeries(ctx context.Context, s *projectStore, cfg labConfig, plan ExperimentPlan) (DemoSeries, error) {
	series, runErr := executeSeriesPlan(ctx, c.box, s, cfg, plan, "", false)
	var out DemoSeries
	out.Series = series
	if series == "" {
		if runErr == nil {
			runErr = errors.New("series ID was not produced")
		}
		return out, runErr
	}
	snapshot, err := s.seriesResults(ctx, series)
	if err != nil {
		return out, err
	}
	out.Planned = snapshot.Plan.Repeats
	out.Valid, out.MedianTime, out.MedianGoodput = snapshot.numbers()
	if runErr != nil {
		return out, runErr
	}
	if out.Valid != out.Planned {
		return out, fmt.Errorf("series accepted %d of %d repeats", out.Valid, out.Planned)
	}
	return out, nil
}

func latestAttempt(ctx context.Context, s *projectStore, series string) string {
	var id string
	row := s.db.QueryRowContext(ctx, `SELECT coalesce(a.id,'') FROM attempt a JOIN run r ON r.id=a.run_id
		WHERE r.series_id=? ORDER BY a.rowid DESC LIMIT 1`, series)
	if err := row.Scan(&id); err != nil {
		return ""
	}
	return id
}
