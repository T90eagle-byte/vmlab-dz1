package vmlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/ssh"
)

func (s *projectStore) checkPending(ctx context.Context) error {
	var pending int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM attempt a
		WHERE a.status IN ('preparing','running','collecting')
		   OR (a.status='interrupted' AND NOT EXISTS (SELECT 1 FROM reconciled WHERE attempt_id=a.id))`).Scan(&pending); err != nil {
		return err
	}
	if pending != 0 {
		return errors.New("unfinished guest jobs must be reconciled before another operation")
	}
	return nil
}

func (s *projectStore) createSeries(ctx context.Context, plan ExperimentPlan) (string, error) {
	id, err := newID()
	if err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	data, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO series VALUES (?,?)", id, string(data)); err != nil {
		return "", err
	}
	for repeat := 1; repeat <= plan.Repeats; repeat++ {
		run, err := newID()
		if err != nil {
			return "", err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO run VALUES (?,?,?)", run, id, repeat); err != nil {
			return "", err
		}
	}
	return id, tx.Commit()
}

func (s *projectStore) startAttempt(ctx context.Context, ids *runIDs, warmup bool) error {
	id, err := newID()
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "INSERT INTO attempt(id,run_id,status) VALUES (?,?,'preparing')", id, ids.Run); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?,'preparing',?)", id, "guest directory /var/tmp/vmlab-"+id+"; jobs model,left,right"); err != nil {
		return err
	}
	if warmup {
		if _, err := tx.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?, 'warmup_required', 'new measurement block')", id); err != nil {
			return err
		}
	}
	ids.Attempt = id
	return tx.Commit()
}

func (s *projectStore) seriesPlan(ctx context.Context, id string) (ExperimentPlan, error) {
	var plan ExperimentPlan
	if !uuidRE.MatchString(id) {
		return plan, errors.New("invalid or missing --series ID")
	}
	var data string
	if err := s.db.QueryRowContext(ctx, "SELECT plan FROM series WHERE id=?", id).Scan(&data); err != nil {
		return plan, err
	}
	err := json.Unmarshal([]byte(data), &plan)
	return plan, err
}

func executeSeries(ctx context.Context, v virtualBox, s *projectStore, c labConfig, planPath, id string, haltCollection bool) (string, error) {
	var p ExperimentPlan
	var err error
	if id == "" {
		err = readJSON(planPath, &p)
	} else {
		p, err = s.seriesPlan(ctx, id)
	}
	if err != nil {
		return id, err
	}
	return executeSeriesPlan(ctx, v, s, c, p, id, haltCollection)
}

func executeSeriesPlan(ctx context.Context, v virtualBox, s *projectStore, c labConfig, p ExperimentPlan, id string, haltCollection bool) (string, error) {
	if err := p.validate(); err != nil {
		return id, err
	}
	if err := p.executable(); err != nil {
		return id, err
	}
	if id != "" {
		if err := reconcile(ctx, v, s, c, p, id); err != nil {
			return id, err
		}
	}
	if err := s.checkPending(ctx); err != nil {
		return id, err
	}
	if id == "" {
		created, err := s.createSeries(ctx, p)
		if err != nil {
			return "", err
		}
		id = created
	}
	s.core.publish(Event{Kind: "series", Message: "series " + id, Project: c.Name, Series: id})
	results, err := s.seriesResults(ctx, id)
	if err != nil {
		return id, err
	}
	var pending []RunResult
	for _, row := range results.Runs {
		if row.Attempt == "" {
			pending = append(pending, row)
		}
	}
	if len(pending) == 0 {
		s.emit("complete", "all planned repeats already have valid results")
		return id, nil
	}
	if _, err := inspect(ctx, s, v, c); err != nil {
		return id, err
	}
	signer, err := identity()
	if err != nil {
		return id, err
	}
	guests := make(map[string]*ssh.Client)
	for _, role := range roles {
		g, err := guest(ctx, c.Roles[role], signer)
		if err != nil {
			return id, fmt.Errorf("%s: %w", role, err)
		}
		guests[role] = g
		defer g.Close()
	}
	// run and resume may follow a fresh boot without prepare.
	if err := waitNetworkClock(ctx, guests["network"], io.Discard); err != nil {
		return id, err
	}
	var failures error
	warmup := true
	for _, row := range pending {
		if err := ctx.Err(); err != nil {
			return id, errors.Join(failures, err)
		}
		if err := s.checkPending(ctx); err != nil {
			return id, errors.Join(failures, err)
		}
		ids := runIDs{Project: c.Name, Series: id, Run: row.Run, Repeat: row.Repeat}
		if err := s.startAttempt(ctx, &ids, warmup); err != nil {
			return id, errors.Join(failures, err)
		}
		if err := runAttempt(ctx, v, s, c, p, guests, ids, &warmup, haltCollection); err != nil {
			if errors.Is(err, errStopRequested) || errors.Is(err, errGuestStateUnconfirmed) {
				return id, errors.Join(failures, err)
			}
			failures = errors.Join(failures, fmt.Errorf("repeat %d: %w", row.Repeat, err))
		}
	}
	return id, failures
}
