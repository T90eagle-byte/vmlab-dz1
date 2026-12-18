//go:build integration

package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveredPublishedAttemptIsAcceptedOnce(t *testing.T) {
	source := os.Getenv("VMLAB_ATTEMPT")
	if !filepath.IsAbs(source) {
		t.Fatal("set VMLAB_ATTEMPT to the absolute directory of a successful control attempt")
	}
	var m manifestFile
	if err := readJSON(filepath.Join(source, "manifest.json"), &m); err != nil {
		t.Fatal(err)
	}
	var result workloadResult
	if err := readJSON(filepath.Join(source, "workload", "result.json"), &result); err != nil {
		t.Fatal(err)
	}
	ids, plan := m.IDs, m.Plan
	config := labConfig{Name: ids.Project, PayloadSHA: result.ExpectedSHA256}
	expected := resultExpectation{Project: ids.Project, Series: ids.Series, Run: ids.Run, Attempt: ids.Attempt, Repeat: ids.Repeat, Plan: plan, Config: config}
	if err := validateExpectation(expected); err != nil {
		t.Fatal(err)
	}
	if ids.Repeat != 1 || plan.Repeats != 1 {
		t.Fatal("expected a single control attempt")
	}
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", ids.Project, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	planJSON, _ := json.Marshal(plan)
	configJSON, _ := json.Marshal(config)
	if _, err := s.db.ExecContext(ctx, "INSERT INTO project(name,config) VALUES (?,?)", config.Name, string(configJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO series VALUES (?,?)", ids.Series, string(planJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO run VALUES (?,?,?)", ids.Run, ids.Series, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO attempt(id,run_id,status) VALUES (?,?,'collecting')", ids.Attempt, ids.Run); err != nil {
		t.Fatal(err)
	}
	rel := filepath.ToSlash(filepath.Join("series", ids.Series, "runs", ids.Run, "attempts", ids.Attempt))
	copyFixtureTree(t, source, localPath(s.dir, rel))
	r := RunResult{Run: ids.Run, Attempt: ids.Attempt, Repeat: 1, Path: rel}
	warmup, err := s.warmupRequired(ctx, ids.Series, r.Attempt)
	if err != nil {
		t.Fatal(err)
	}
	expected.Warmup = warmup
	if err := s.verifyRecoveredResult(ctx, &r, expected); err != nil {
		t.Fatal(err)
	}
	manifest, err := localArtifact(localPath(s.dir, rel), "manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishReconciliation(ctx, tx, r.Attempt, "succeeded", "reconciled verified published artifacts", manifest.SHA256); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.checkPending(ctx); err != nil {
		t.Fatal(err)
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := finishReconciliation(ctx, tx, r.Attempt, "succeeded", "reconciled verified published artifacts", manifest.SHA256); err == nil {
		t.Fatal("a repeated reconciliation must not be accepted")
	}
	tx.Rollback()
	var events int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM event WHERE attempt_id=?", r.Attempt).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("got %d events, want one succeeded event", events)
	}
	results, err := s.seriesResults(ctx, expected.Series)
	if err != nil {
		t.Fatal(err)
	}
	if len(results.Runs) != 1 || results.Runs[0].Attempt != r.Attempt || results.Runs[0].Status != "succeeded" {
		t.Fatalf("recovered attempt was not counted exactly once: %+v", results.Runs)
	}
}
