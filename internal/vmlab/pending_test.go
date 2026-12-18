package vmlab

import (
	"context"
	"strings"
	"testing"
)

func insertPendingAttempt(t *testing.T, fixture *automationFixture) {
	t.Helper()
	ctx := context.Background()
	s, err := openProject(ctx, fixture.core.root, fixture.cfg.Name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	plan := fixturePlan()
	series, err := s.createSeries(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	var run string
	if err := s.db.QueryRow("SELECT id FROM run WHERE series_id=? ORDER BY rowid LIMIT 1", series).Scan(&run); err != nil {
		t.Fatal(err)
	}
	ids := runIDs{Project: fixture.cfg.Name, Series: series, Run: run, Repeat: 1}
	if err := s.startAttempt(ctx, &ids, true); err != nil {
		t.Fatal(err)
	}
	if err := s.checkPending(ctx); err == nil {
		t.Fatal("the fixture is not pending")
	}
}

func TestPrepareRejectsPendingAttemptBeforeChanges(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	if _, err := fixture.core.PrepareClones(context.Background(), fixture.input); err != nil {
		t.Fatal(err)
	}
	insertPendingAttempt(t, fixture)
	cloneCalls := len(fixture.box.commands("clonevm"))
	_, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err == nil || !strings.Contains(err.Error(), "reconciled") || !strings.Contains(err.Error(), "resume") {
		t.Fatalf("prepare must stop for a pending attempt, got %v", err)
	}
	if calls := len(fixture.box.commands("clonevm")); calls != cloneCalls {
		t.Fatalf("deployment started with a pending attempt: %d -> %d", cloneCalls, calls)
	}
	if calls := fixture.guests["network"].buildCount(); calls != 0 {
		t.Fatalf("the model build started with a pending attempt: %d", calls)
	}
}

func TestPrepareClonesAndModelRejectPendingAttempt(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	if _, err := fixture.core.PrepareClones(context.Background(), fixture.input); err != nil {
		t.Fatal(err)
	}
	insertPendingAttempt(t, fixture)
	cloneCalls := len(fixture.box.commands("clonevm"))
	if _, err := fixture.core.PrepareClones(context.Background(), fixture.input); err == nil || !strings.Contains(err.Error(), "reconciled") {
		t.Fatalf("PrepareClones must reject a pending attempt, got %v", err)
	}
	if calls := len(fixture.box.commands("clonevm")); calls != cloneCalls {
		t.Fatal("PrepareClones changed the stand")
	}
	if _, err := fixture.core.PrepareModel(context.Background(), ModelInput{
		Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	}); err == nil || !strings.Contains(err.Error(), "reconciled") {
		t.Fatalf("PrepareModel must reject a pending attempt, got %v", err)
	}
	if calls := fixture.guests["network"].buildCount(); calls != 0 {
		t.Fatal("PrepareModel started a build with a pending attempt")
	}
}
