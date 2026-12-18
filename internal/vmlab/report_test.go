package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEvidenceLinksAreRelativeAndTrackAvailability(t *testing.T) {
	root := t.TempDir()
	projectDir := filepath.Join(root, "projects", "vmlab-test")
	series, run, attempt := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "33333333-3333-4333-8333-333333333333"
	rel := filepath.ToSlash(filepath.Join("series", series, "runs", run, "attempts", attempt))
	attemptDir := filepath.Join(projectDir, filepath.FromSlash(rel))
	if err := os.MkdirAll(attemptDir, 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"manifest.json", "left.pcap"} {
		if err := os.WriteFile(filepath.Join(attemptDir, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	target := filepath.Join(projectDir, "reports", series, "snapshot")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	snapshot := SeriesSnapshot{Version: 3, Runs: []RunResult{{Repeat: 1, Attempt: attempt, Path: rel}}}
	table := snapshot.evidenceTable(projectDir, target)
	status := make(map[string]reportCell)
	for _, row := range table.Rows {
		status[row[2].Value] = row[3]
	}
	if cell := status["manifest.json"]; cell.Value != "доступен" || cell.Link == "" {
		t.Fatalf("manifest evidence: %+v", cell)
	}
	if cell := status["manifest.json"]; filepath.IsAbs(cell.Link) || filepath.VolumeName(cell.Link) != "" {
		t.Fatalf("evidence link must be relative: %q", cell.Link)
	}
	if cell := status["quality.json"]; cell.Value != "недоступен" || cell.Link != "" {
		t.Fatalf("a missing file must not get a link: %+v", cell)
	}
	if err := htmlReport(filepath.Join(target, "report.html"), "проверка", table); err != nil {
		t.Fatal(err)
	}
	html, err := os.ReadFile(filepath.Join(target, "report.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(html), root) {
		t.Fatal("the report exposes an absolute user path")
	}
	if !strings.Contains(string(html), "../../../"+rel+"/manifest.json") {
		t.Fatalf("the report has no direct relative evidence link:\n%s", html)
	}
}

func writeSnapshot(t *testing.T, dir string, snapshot SeriesSnapshot) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(filepath.Join(dir, "snapshot.json"), snapshot); err != nil {
		t.Fatal(err)
	}
	artifact, err := localArtifact(dir, "snapshot.json")
	if err != nil {
		t.Fatal(err)
	}
	return artifact.SHA256
}

func TestHistoricalSnapshotVersionsRemainComparable(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := openProject(ctx, root, "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	series := "11111111-1111-4111-8111-111111111111"
	plan := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	ids := map[int]string{
		1: "10000000-0000-4000-8000-000000000001",
		2: "10000000-0000-4000-8000-000000000002",
		3: "10000000-0000-4000-8000-000000000003",
	}
	for _, version := range []int{1, 2, 3} {
		id := ids[version]
		digest := writeSnapshot(t, filepath.Join(s.dir, "reports", series, id),
			SeriesSnapshot{Version: version, ID: id, Series: series, Plan: plan})
		if _, err := s.db.Exec("INSERT INTO report_snapshot(id,series_id,digest) VALUES (?,?,?)", id, series, digest); err != nil {
			t.Fatal(err)
		}
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	var first []byte
	for _, pair := range [][2]string{{ids[1], ids[2]}, {ids[2], ids[3]}, {ids[1], ids[3]}} {
		result, err := core.CompareSnapshots(ctx, pair[0], pair[1])
		if err != nil {
			t.Fatalf("comparing %s with %s failed: %v", pair[0], pair[1], err)
		}
		data, err := os.ReadFile(filepath.Join(result.Path, "compare.csv"))
		if err != nil {
			t.Fatal(err)
		}
		if pair == [2]string{ids[2], ids[3]} {
			first = data
		}
	}
	if first == nil {
		t.Fatal("the v2/v3 comparison was not produced")
	}
	again, err := core.CompareSnapshots(ctx, ids[2], ids[3])
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(filepath.Join(again.Path, "compare.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatal("repeated comparison of the same snapshots changed its content")
	}
}

func TestReportUsesVersionThreeAndKeepsEvidenceIndex(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := inventoryConfig()
	s, err := openProject(ctx, root, cfg.Name, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	plan := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	series, err := s.createSeries(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	first, err := core.Report(ctx, cfg.Name, series, "")
	if err != nil {
		t.Fatal(err)
	}
	second, err := core.Report(ctx, cfg.Name, series, "")
	if err != nil {
		t.Fatal(err)
	}
	if first.Snapshot == second.Snapshot {
		t.Fatal("a repeated report must create its own snapshot")
	}
	var snapshot SeriesSnapshot
	data, err := os.ReadFile(filepath.Join(first.Path, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Version != 3 {
		t.Fatalf("new report snapshot version=%d", snapshot.Version)
	}
	evidence, err := os.ReadFile(filepath.Join(first.Path, "evidence.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(evidence), "файл") || strings.Count(string(evidence), "\n") != 1 {
		t.Fatalf("an empty sample must still get an evidence index header:\n%s", evidence)
	}
	html, err := os.ReadFile(filepath.Join(first.Path, "report.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(html), filepath.ToSlash(root)) || strings.Contains(string(html), root) {
		t.Fatal("the report exposes an absolute data path")
	}
}

func TestReportFiguresHandleEmptySingleAndRepeatedSamples(t *testing.T) {
	empty := SeriesSnapshot{}
	if valid, _, _, single := empty.figures(); valid != 0 || single != "" {
		t.Fatalf("empty sample: valid=%d single=%q", valid, single)
	}
	one := SeriesSnapshot{Runs: []RunResult{{Attempt: "a", Metrics: Measurements{Time: 8, Goodput: 9}}}}
	if valid, _, _, single := one.figures(); valid != 1 || single != "одиночное измерение" {
		t.Fatalf("single sample: valid=%d single=%q", valid, single)
	}
	two := SeriesSnapshot{Runs: []RunResult{
		{Attempt: "a", Metrics: Measurements{Time: 8, Goodput: 10}},
		{Attempt: "b", Metrics: Measurements{Time: 10, Goodput: 8}},
	}}
	valid, time, goodput, single := two.figures()
	if valid != 2 || time != "9.000000" || goodput != "9.000000" || single != "" {
		t.Fatalf("two samples: %d %s %s %q", valid, time, goodput, single)
	}
}

func TestSnapshotIntegrityIsCheckedBeforeComparison(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := openProject(ctx, root, "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	series := "11111111-1111-4111-8111-111111111111"
	id := "10000000-0000-4000-8000-000000000001"
	dir := filepath.Join(s.dir, "reports", series, id)
	digest := writeSnapshot(t, dir, SeriesSnapshot{Version: 3, ID: id, Series: series})
	if _, err := s.db.Exec("INSERT INTO report_snapshot(id,series_id,digest) VALUES (?,?,?)", id, series, digest); err != nil {
		t.Fatal(err)
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "snapshot.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "snapshot.json"), []byte(`{"Version":3}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := core.CompareSnapshots(ctx, id, id); err == nil || !strings.Contains(err.Error(), "hash differs") {
		t.Fatalf("a changed snapshot must be rejected, got %v", err)
	}
}
