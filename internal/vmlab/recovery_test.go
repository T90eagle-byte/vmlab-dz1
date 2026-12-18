package vmlab

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestReconciliationClearsOnlyVerifiedAttempt(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	for _, id := range []string{"verified", "unverified"} {
		if _, err := s.db.ExecContext(ctx, "INSERT INTO attempt(id,run_id,status) VALUES (?, 'run', 'collecting')", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.checkPending(ctx); err == nil {
		t.Fatal("collection interruption must block a subsequent launch")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := finishReconciliation(ctx, tx, "verified", "interrupted", "COLLECTION_INCOMPLETE", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.checkPending(ctx); err == nil {
		t.Fatal("another attempt still requires reconciliation")
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE attempt SET status='cancelled' WHERE id='unverified'"); err != nil {
		t.Fatal(err)
	}
	if err := s.checkPending(ctx); err != nil {
		t.Fatal(err)
	}
	var status, detail string
	if err := s.db.QueryRowContext(ctx, "SELECT status,detail FROM event WHERE attempt_id='verified'").Scan(&status, &detail); err != nil {
		t.Fatal(err)
	}
	if status != "interrupted" || detail != "COLLECTION_INCOMPLETE" {
		t.Fatalf("got %s with detail %s", status, detail)
	}
}

func TestOwnedFileRejectsDiskOutsideClone(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "clone")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "clone.vdi")
	sibling := filepath.Join(filepath.Dir(dir), "template.vdi")
	for _, path := range []string{disk, sibling} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if !ownedFile(dir, disk) || ownedFile(dir, sibling) {
		t.Fatal("disk ownership must be limited to the clone directory")
	}
	link := filepath.Join(dir, "outside.vdi")
	if err := os.Symlink(sibling, link); err != nil {
		if !errors.Is(err, os.ErrPermission) {
			t.Logf("creating a symlink is unavailable: %v", err)
		}
		return
	}
	if ownedFile(dir, link) {
		t.Fatal("symlink to a template must be rejected")
	}
}

// unavailableGuests models a host that cannot reach any guest, which must still
// preserve the evidence it already transferred.
func unavailableGuests() map[string]*ssh.Client {
	return map[string]*ssh.Client{"client": nil, "network": nil, "server": nil}
}

func TestReconciliationPreservesEvidenceWhileGuestsAreUnavailable(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	series, run, attempt := fixtureSeries, fixtureRun, "77777777-7777-4777-8777-777777777777"
	for _, statement := range []string{
		"INSERT INTO series VALUES ('" + series + "','{}')",
		"INSERT INTO run VALUES ('" + run + "','" + series + "',1)",
		"INSERT INTO attempt(id,run_id,status) VALUES ('" + attempt + "','" + run + "','collecting')",
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	rel := filepath.ToSlash(filepath.Join("series", series, "runs", run, "attempts", attempt))
	incoming := localPath(s.dir, rel) + ".incoming"
	if err := os.MkdirAll(localPath(incoming, "workload"), 0700); err != nil {
		t.Fatal(err)
	}
	fixtureWrite(t, incoming, "workload/curl.exit", []byte("28\n"))
	ids := runIDs{Project: "vmlab-test", Series: series, Run: run, Attempt: attempt, Repeat: 1}
	if err := reconcileAttempt(ctx, s, unavailableGuests(), ids, labConfig{}, fixturePlan()); err == nil {
		t.Fatal("unconfirmed guest jobs must keep the reconciliation blocked")
	}
	dir := localPath(s.dir, rel)
	for _, name := range []string{"workload/curl.exit", "quality.json", "collection.json", "syn.tsv"} {
		if _, err := os.Stat(localPath(dir, name)); err != nil {
			t.Fatalf("evidence %s was not preserved: %v", name, err)
		}
	}
	if _, err := os.Stat(incoming); !os.IsNotExist(err) {
		t.Fatal("the staging directory must be promoted to the attempt directory")
	}
	if err := s.checkPending(ctx); err == nil {
		t.Fatal("an unreconciled attempt must block the next launch")
	}
	var record collectionRecord
	if err := readJSON(localPath(dir, "collection.json"), &record); err != nil {
		t.Fatal(err)
	}
	if record.Complete || len(record.Files) == 0 {
		t.Fatalf("unavailable files must be recorded, got %+v", record)
	}
	for _, entry := range record.Files {
		if entry.Target == "workload/curl.exit" && !entry.Present {
			t.Fatal("the already transferred curl exit code must be reported as present")
		}
	}

	before, err := os.ReadFile(localPath(dir, "quality.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := reconcileAttempt(ctx, s, unavailableGuests(), ids, labConfig{}, fixturePlan()); err == nil {
		t.Fatal("a repeated reconciliation must still be blocked")
	}
	after, err := os.ReadFile(localPath(dir, "quality.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("a repeated reconciliation must not change the saved quality record")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := finishReconciliation(ctx, tx, attempt, "interrupted", "COLLECTION_INCOMPLETE", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := s.checkPending(ctx); err != nil {
		t.Fatalf("a reconciled attempt must release the launch: %v", err)
	}
}

func TestReconciliationReportsCancelledAfterStop(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	series, run, attempt := fixtureSeries, fixtureRun, "88888888-8888-4888-8888-888888888888"
	for _, statement := range []string{
		"INSERT INTO series VALUES ('" + series + "','{}')",
		"INSERT INTO run VALUES ('" + run + "','" + series + "',1)",
		"INSERT INTO attempt(id,run_id,status) VALUES ('" + attempt + "','" + run + "','running')",
		"INSERT INTO stop_request(attempt_id) VALUES ('" + attempt + "')",
	} {
		if _, err := s.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	ids := runIDs{Project: "vmlab-test", Series: series, Run: run, Attempt: attempt, Repeat: 1}
	if err := reconcileAttempt(ctx, s, unavailableGuests(), ids, labConfig{}, fixturePlan()); err == nil {
		t.Fatal("unconfirmed guest jobs must keep the reconciliation blocked")
	}
	var status string
	if err := s.db.QueryRowContext(ctx, "SELECT status FROM attempt WHERE id=?", attempt).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "running" {
		t.Fatalf("an unconfirmed attempt must keep its state, got %s", status)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := finishReconciliation(ctx, tx, attempt, "cancelled", "STOP_REQUESTED", ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var detail string
	if err := s.db.QueryRowContext(ctx, "SELECT detail FROM event WHERE attempt_id=? AND status='cancelled'", attempt).Scan(&detail); err != nil {
		t.Fatal(err)
	}
	if detail != "STOP_REQUESTED" {
		t.Fatalf("got %q", detail)
	}
}
