package vmlab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

var errStopRequested = errors.New("STOP_REQUESTED")
var errCollectionIncomplete = errors.New("COLLECTION_INCOMPLETE")
var errGuestTimeout = errors.New("GUEST_TIMEOUT")
var errGuestStateUnconfirmed = errors.New("guest job completion is not confirmed")

type guestJob struct{ role, label string }

var attemptJobs = []guestJob{
	{"client", "curl"}, {"client", "warmup"}, {"network", "right"}, {"network", "left"}, {"network", "model"}, {"server", "server"},
}

func (s *projectStore) requestStop(ctx context.Context, series string) error {
	if !uuidRE.MatchString(series) {
		return errors.New("invalid or missing --series ID")
	}
	row, err := s.db.ExecContext(ctx, `
  INSERT INTO stop_request(attempt_id)
  SELECT a.id FROM attempt a JOIN run r ON r.id=a.run_id
  WHERE r.series_id=? AND a.status IN ('preparing','running')
  ORDER BY a.rowid DESC LIMIT 1
  ON CONFLICT(attempt_id) DO NOTHING`, series)
	if err != nil {
		return err
	}
	n, err := row.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM stop_request q JOIN attempt a ON a.id=q.attempt_id JOIN run r ON r.id=a.run_id
  WHERE r.series_id=? AND a.status IN ('preparing','running')`, series).Scan(&exists); err != nil {
			return err
		}
		if exists == 0 {
			return errors.New("series has no active attempt accepting stop")
		}
	}
	s.emit("stop", "stop requested %s", series)
	return nil
}

func (s *projectStore) stopRequested(ctx context.Context, id string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM stop_request WHERE attempt_id=?)", id).Scan(&found)
	return found != 0, err
}

func waitWorkload(ctx context.Context, s *projectStore, g *ssh.Client, ids runIDs, label string, limit int) error {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(limit+8)*time.Second)
	defer cancel()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	path := shellQuote("/var/tmp/vmlab-" + ids.Attempt + "/" + label + ".exit")
	for {
		requested, err := s.stopRequested(ctx, ids.Attempt)
		if err != nil {
			return err
		}
		if requested {
			return errStopRequested
		}
		var code strings.Builder
		if err := rootCommand(ctx, g, "if test -s "+path+"; then cat "+path+"; fi", &code); err != nil {
			return err
		}
		if rc := strings.TrimSpace(code.String()); rc != "" {
			if rc == "28" {
				return errGuestTimeout
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s: %w", label, ctx.Err())
		case <-ticker.C:
		}
	}
}

func settleJob(ctx context.Context, g *ssh.Client, remote, id, label string) error {
	unit := shellQuote("vmlab-" + id + "-" + label + ".service")
	active := func() (bool, error) {
		var out strings.Builder
		err := rootCommand(ctx, g, "systemctl list-units --all --state=active,activating,reloading,deactivating --full --plain --no-legend "+unit, &out)
		return strings.TrimSpace(out.String()) != "", err
	}
	running, err := active()
	if err != nil || !running {
		return err
	}
	// Signal the recorded child first so its wrapper can record the exit code and tcpdump can flush.
	_ = stopJob(ctx, g, remote, id, label)
	running, err = active()
	if err != nil || !running {
		return err
	}
	if err := rootCommand(ctx, g, "systemctl stop "+unit, io.Discard); err != nil {
		return err
	}
	running, err = active()
	if err == nil && running {
		err = errors.New("guest unit is still active")
	}
	return err
}

func reconcile(ctx context.Context, v virtualBox, s *projectStore, c labConfig, plan ExperimentPlan, series string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT a.id,r.id,r.repeat_no
 FROM attempt a JOIN run r ON r.id=a.run_id
 WHERE r.series_id=? AND (a.status IN ('preparing','running','collecting')
   OR (a.status='interrupted' AND NOT EXISTS (SELECT 1 FROM reconciled WHERE attempt_id=a.id)))
 ORDER BY a.rowid`, series)
	if err != nil {
		return err
	}
	var pending []runIDs
	for rows.Next() {
		id := runIDs{Project: c.Name, Series: series}
		if err := rows.Scan(&id.Attempt, &id.Run, &id.Repeat); err != nil {
			rows.Close()
			return err
		}
		pending = append(pending, id)
	}
	err = rows.Err()
	rows.Close()
	if err != nil || len(pending) == 0 {
		return err
	}
	signer, err := identity()
	if err != nil {
		return err
	}
	// A guest that cannot be reached must not stop the evidence that the other
	// guests can still provide; it only keeps the next launch blocked below.
	guests := make(map[string]*ssh.Client)
	machines, err := s.machines(ctx)
	if err != nil {
		return err
	}
	for _, m := range machines {
		role := m.Role
		if err := checkGuestBinding(ctx, v, s, m, c); err != nil {
			s.emit("warning", "reconciliation: %s binding unavailable: %v", role, err)
			continue
		}
		g, err := guest(ctx, c.Roles[role], signer)
		if err != nil {
			s.emit("warning", "reconciliation: %s is unavailable: %v", role, err)
			guests[role] = nil
			continue
		}
		guests[role] = g
		defer g.Close()
	}
	var failures error
	for _, id := range pending {
		if err := reconcileAttempt(ctx, s, guests, id, c, plan); err != nil {
			failures = errors.Join(failures, err)
		}
	}
	if failures != nil {
		return fmt.Errorf("reconciliation blocked: %w", failures)
	}
	return nil
}

func reconcileAttempt(ctx context.Context, s *projectStore, guests map[string]*ssh.Client, id runIDs, c labConfig, plan ExperimentPlan) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	remote := "/var/tmp/vmlab-" + id.Attempt
	var unconfirmed error
	for _, job := range attemptJobs {
		if guests[job.role] == nil {
			unconfirmed = errors.Join(unconfirmed, fmt.Errorf("%s is unavailable", job.role))
			continue
		}
		if err := settleJob(ctx, guests[job.role], remote, id.Attempt, job.label); err != nil {
			unconfirmed = errors.Join(unconfirmed, fmt.Errorf("%s/%s: %w", job.role, job.label, err))
		}
	}
	r := RunResult{Run: id.Run, Attempt: id.Attempt, Repeat: id.Repeat, Path: filepath.ToSlash(filepath.Join("series", id.Series, "runs", id.Run, "attempts", id.Attempt))}
	dir := localPath(s.dir, r.Path)
	warmup, err := s.warmupRequired(ctx, id.Series, id.Attempt)
	if err != nil {
		return err
	}
	expected := resultExpectation{Project: c.Name, Series: id.Series, Run: id.Run, Attempt: id.Attempt, Repeat: id.Repeat, Warmup: warmup, Plan: plan, Config: c}
	if err := promoteIncoming(dir); err != nil {
		return err
	}
	status, reason, digest := "interrupted", "COLLECTION_INCOMPLETE", ""
	manifest, manifestErr := localArtifact(dir, "manifest.json")
	switch {
	case manifestErr == nil && s.verifyRecoveredResult(ctx, &r, expected) == nil:
		status, reason, digest = "succeeded", "reconciled verified published artifacts", manifest.SHA256
	case manifestErr == nil:
		// A published set that does not verify stays exactly as it was written;
		// recomputing derived files would replace the evidence of the failure.
		status, reason, digest = "interrupted", "PUBLISHED_ATTEMPT_REJECTED", manifest.SHA256
	default:
		requested, err := s.stopRequested(ctx, id.Attempt)
		if err != nil {
			return err
		}
		if requested {
			status, reason = "cancelled", "STOP_REQUESTED"
		}
		missing, err := preserveRecoveredEvidence(ctx, s, guests, remote, dir, id, c, plan, warmup)
		if err != nil {
			return err
		}
		if status == "interrupted" && missing > 0 {
			reason = fmt.Sprintf("COLLECTION_INCOMPLETE: %d files unavailable", missing)
		}
	}
	if unconfirmed != nil {
		// Evidence is preserved, but the next launch stays blocked until every
		// guest confirms that the previous jobs are finished.
		return fmt.Errorf("reconciliation blocked on %s: %w", id.Attempt, unconfirmed)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := finishReconciliation(ctx, tx, id.Attempt, status, reason, digest); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit("reconciled", "reconciled %s %s %s", id.Attempt, status, reason)
	return nil
}

func finishReconciliation(ctx context.Context, tx *sql.Tx, id, status, reason, digest string) error {
	if _, err := tx.ExecContext(ctx, "UPDATE attempt SET status=?,manifest_sha256=NULLIF(?,'') WHERE id=?", status, digest, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?,?,?)", id, status, reason); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO reconciled(attempt_id) VALUES (?)", id)
	return err
}

// promoteIncoming returns a staging directory left by an interrupted
// collection to the final attempt directory.
func promoteIncoming(dir string) error {
	if _, err := os.Stat(dir); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	incoming := dir + ".incoming"
	if _, err := os.Stat(incoming); err == nil {
		return os.Rename(incoming, dir)
	} else if !os.IsNotExist(err) {
		return err
	}
	return os.MkdirAll(dir, 0700)
}

// preserveRecoveredEvidence copies the artifacts that the guests still hold into
// the attempt directory, keeping files that were already saved. Missing files
// are recorded with their reasons but do not fail the reconciliation: the
// attempt is simply incomplete and is reported as interrupted.
func preserveRecoveredEvidence(ctx context.Context, s *projectStore, guests map[string]*ssh.Client, remote, dir string, id runIDs, c labConfig, plan ExperimentPlan, warmup bool) (int, error) {
	warmed, err := s.attemptWarmup(ctx, id.Attempt)
	if err != nil {
		return 0, err
	}
	files := evidenceFiles(warmed)
	entries := make([]collectionEntry, 0, len(files))
	missing := 0
	for _, f := range files {
		entry := collectionEntry{Role: f.role, Target: f.target}
		if _, err := os.Stat(localPath(dir, f.target)); err == nil {
			entry.Present = true
			entries = append(entries, entry)
			continue
		}
		missing++
		if guests[f.role] == nil {
			entry.Error = "guest is unavailable"
		} else if _, err := collectFile(ctx, guests[f.role], guestPath(remote, f), dir, f.target); err != nil {
			entry.Error = err.Error()
		} else {
			entry.Present, missing = true, missing-1
		}
		entries = append(entries, entry)
	}
	if _, err := assessQuality(ctx, dir, id, c, plan, false, warmup); err != nil {
		return missing, fmt.Errorf("save quality of recovered attempt %s: %w", id.Attempt, err)
	}
	exists := func(path string) bool {
		_, err := os.Stat(localPath(dir, path))
		return err == nil
	}
	record := collectionRecord{
		Attempt: id.Attempt, WarmupStarted: warmed,
		MeasurementStarted: exists("workload/curl.json") || exists("workload/curl.exit"),
		Complete:           missing == 0, Files: entries,
	}
	if err := writeJSON(localPath(dir, "collection.json"), record); err != nil {
		return missing, err
	}
	return missing, nil
}
