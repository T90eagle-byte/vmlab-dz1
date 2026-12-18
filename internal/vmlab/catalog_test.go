package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func catalogFixture(t *testing.T) (*Core, string, string, []Machine) {
	t.Helper()
	root := t.TempDir()
	cfg := inventoryConfig()
	machines := []Machine{
		{Role: "client", UUID: "00000000-0000-4000-8000-000000000001", Name: cfg.Name + "-client"},
		{Role: "network", UUID: "00000000-0000-4000-8000-000000000002", Name: cfg.Name + "-network"},
		{Role: "server", UUID: "00000000-0000-4000-8000-000000000003", Name: cfg.Name + "-server"},
	}
	s := inventoryProject(t, root, cfg, machines)
	plan := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	raw, _ := json.Marshal(plan)
	series := "11111111-1111-4111-8111-111111111111"
	if _, err := s.db.Exec("INSERT INTO series VALUES (?,?)", series, string(raw)); err != nil {
		t.Fatal(err)
	}
	run := "22222222-2222-4222-8222-222222222222"
	if _, err := s.db.Exec("INSERT INTO run VALUES (?,?,1)", run, series); err != nil {
		t.Fatal(err)
	}
	for index, status := range []string{"failed", "cancelled"} {
		attempt := "33333333-3333-4333-8333-33333333333" + string(rune('0'+index))
		if _, err := s.db.Exec("INSERT INTO attempt(id,run_id,status) VALUES (?,?,?)", attempt, run, status); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("INSERT INTO event(attempt_id,status,detail) VALUES (?,?,?)", attempt, status, "reason "+status); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(s.dir, "series", series, "runs", run, "attempts", attempt), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.dir, "series", series, "runs", run, "attempts", attempt, "left.pcap"), []byte("pcap"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for index, id := range []string{"44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"} {
		dir := filepath.Join(s.dir, "reports", series, id)
		digest := writeSnapshot(t, dir, SeriesSnapshot{Version: 3, ID: id, Series: series, Plan: plan})
		if _, err := s.db.Exec("INSERT INTO report_snapshot(id,series_id,digest) VALUES (?,?,?)", id, series, digest); err != nil {
			t.Fatal(err)
		}
		if index == 0 {
			if err := os.WriteFile(filepath.Join(dir, "report.html"), []byte("<html></html>"), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	return core, series, run, machines
}

func TestCatalogListsProjectsSeriesAndAttempts(t *testing.T) {
	core, series, _, _ := catalogFixture(t)
	ctx := context.Background()
	projects, err := core.Projects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].Name != "vmlab-test" || projects[0].Series != 1 || len(projects[0].Machines) != 3 {
		t.Fatalf("projects: %+v", projects)
	}
	seriesList, err := core.Series(ctx, "vmlab-test")
	if err != nil {
		t.Fatal(err)
	}
	if len(seriesList) != 1 || seriesList[0].ID != series || seriesList[0].Runs != 1 {
		t.Fatalf("series: %+v", seriesList)
	}
	detail, err := core.SeriesDetail(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	if len(detail.Attempts) != 2 || detail.Attempts[0].Reason != "reason failed" || detail.Attempts[1].Reason != "reason cancelled" {
		t.Fatalf("attempts: %+v", detail.Attempts)
	}
	if len(detail.Reports) != 2 {
		t.Fatalf("reports: %+v", detail.Reports)
	}
}

func TestCatalogAttemptAndReportFiles(t *testing.T) {
	core, series, run, _ := catalogFixture(t)
	ctx := context.Background()
	detail, err := core.SeriesDetail(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	attempt := detail.Attempts[0].ID
	files, err := core.AttemptFiles(ctx, "vmlab-test", attempt)
	if err != nil {
		t.Fatal(err)
	}
	available := map[string]bool{}
	for _, file := range files {
		available[file.Name] = file.Available
	}
	if !available["left.pcap"] || available["right.pcap"] || available["manifest.json"] {
		t.Fatalf("attempt availability: %+v", available)
	}
	_ = run
	if _, err := core.AttemptFiles(ctx, "vmlab-test", "66666666-6666-4666-8666-666666666666"); err == nil {
		t.Fatal("a foreign attempt ID must be rejected")
	}
	reports, err := core.Snapshots(ctx, "vmlab-test")
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 2 || reports[0].Version != 3 {
		t.Fatalf("snapshots: %+v", reports)
	}
	reportFiles, err := core.ReportFiles(ctx, "vmlab-test", reports[1].ID)
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]bool{}
	for _, file := range reportFiles {
		status[file.Name] = file.Available
	}
	if !status["report.html"] || !status["snapshot.json"] || status["report.csv"] {
		t.Fatalf("report availability: %+v", status)
	}
}

func TestCatalogCompareUsesExplicitSnapshots(t *testing.T) {
	core, _, _, _ := catalogFixture(t)
	ctx := context.Background()
	reports, err := core.Snapshots(ctx, "vmlab-test")
	if err != nil {
		t.Fatal(err)
	}
	details, err := core.CompareSnapshotDetails(ctx, reports[1].ID, reports[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if details.Result.BaseSnapshot != reports[1].ID || details.Result.CandidateSnapshot != reports[0].ID {
		t.Fatalf("wrong snapshots compared: %+v", details)
	}
	if details.Verdict == "" || len(details.Conditions) == 0 {
		t.Fatalf("conditions were not compared: %+v", details)
	}
	if _, err := os.Stat(details.HTML); err != nil {
		t.Fatalf("comparison HTML: %v", err)
	}
}

func TestPlanFormFollowsApprovedLimits(t *testing.T) {
	if err := ValidatePlanForm(DefaultPlanForm()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*PlanForm)
	}{
		{"delay", func(f *PlanForm) { f.DelayMS = 1 }},
		{"rate", func(f *PlanForm) { f.RateMbps = 1 }},
		{"loss", func(f *PlanForm) { f.LossPct = 100 }},
		{"repeats", func(f *PlanForm) { f.Repeats = 3 }},
		{"seed", func(f *PlanForm) { f.Seed = 101 }},
		{"timeout", func(f *PlanForm) { f.TimeoutS = 60 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := DefaultPlanForm()
			tc.mutate(&form)
			if err := ValidatePlanForm(form); err == nil || !strings.Contains(err.Error(), "validated-local-v1") {
				t.Fatalf("expected a profile rejection, got %v", err)
			}
		})
	}
}

func TestCatalogUsesExplicitRootFromAnotherDirectory(t *testing.T) {
	core, _, _, _ := catalogFixture(t)
	t.Chdir(t.TempDir())
	projects, err := core.Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(projects) != 1 || projects[0].Name != "vmlab-test" {
		t.Fatalf("projects from another cwd: %+v", projects)
	}
}

func TestStatusAndCatalogOpenTheSameResults(t *testing.T) {
	core, series, _, _ := catalogFixture(t)
	ctx := context.Background()
	status, err := core.Status(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	detail, err := core.SeriesDetail(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	if status.Version != detail.Snapshot.Version || len(status.Runs) != len(detail.Snapshot.Runs) {
		t.Fatalf("status and history disagree: %+v vs %+v", status, detail.Snapshot)
	}
	for index := range status.Runs {
		if status.Runs[index].Run != detail.Snapshot.Runs[index].Run || status.Runs[index].Status != detail.Snapshot.Runs[index].Status {
			t.Fatalf("run %d differs between CLI view and GUI view", index)
		}
	}
	if len(detail.Attempts) == 0 || len(detail.Reports) != 2 {
		t.Fatalf("history is incomplete: %+v", detail)
	}
}

func TestStopTargetsOnlyTheSelectedSeries(t *testing.T) {
	core, series, run, _ := catalogFixture(t)
	ctx := context.Background()
	s, err := openProject(ctx, core.root, "vmlab-test", false)
	if err != nil {
		t.Fatal(err)
	}
	other := "77777777-7777-4777-8777-777777777777"
	otherRun := "88888888-8888-4888-8888-888888888888"
	attempt := "99999999-9999-4999-8999-999999999999"
	plan, _ := json.Marshal(ExperimentPlan{Version: 1, Delay: []int{25}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"})
	for _, statement := range []string{
		"INSERT INTO series VALUES ('" + other + "','" + string(plan) + "')",
		"INSERT INTO run VALUES ('" + otherRun + "','" + other + "',1)",
		"INSERT INTO attempt(id,run_id,status) VALUES ('" + attempt + "','" + otherRun + "','running')",
		"INSERT INTO attempt(id,run_id,status) VALUES ('aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa','" + run + "','running')",
	} {
		if _, err := s.db.Exec(statement); err != nil {
			s.close()
			t.Fatal(err)
		}
	}
	s.close()
	if err := core.Stop(ctx, "vmlab-test", other); err != nil {
		t.Fatal(err)
	}
	s, err = openProjectReadOnly(ctx, core.root, "vmlab-test")
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var stopped string
	if err := s.db.QueryRow("SELECT attempt_id FROM stop_request").Scan(&stopped); err != nil {
		t.Fatal(err)
	}
	if stopped != attempt {
		t.Fatalf("stop addressed %s, want %s", stopped, attempt)
	}
	if series == "" {
		t.Fatal("empty fixture series")
	}
}

func TestRunPlanRejectsInvalidFormBeforeProjectLookup(t *testing.T) {
	core, err := New(Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	form := DefaultPlanForm()
	form.DelayMS = 1
	_, err = core.RunPlan(context.Background(), "missing-project", form)
	if err == nil || !strings.Contains(err.Error(), "validated-local-v1") {
		t.Fatalf("an invalid plan must be rejected before the project is opened, got %v", err)
	}
}
