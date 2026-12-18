package vmlab

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

func readOnlyDSN(path string) string {
	return "file:" + (&url.URL{Path: filepath.ToSlash(path)}).EscapedPath() + "?mode=ro"
}

type Machine struct {
	Role string `json:"role"`
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

func newID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]), nil
}

type projectStore struct {
	root string
	dir  string
	db   *sql.DB
	lock *sql.DB
	core *Core
}

// projectDir resolves the directory of one project under the data root.
func projectDir(root, name string) (string, error) {
	if !nameRE.MatchString(name) {
		return "", errors.New("invalid project ID")
	}
	if root == "" {
		root = "."
	}
	return filepath.Abs(filepath.Join(root, "projects", name))
}

func openProject(ctx context.Context, root, name string, create bool) (*projectStore, error) {
	dir, err := projectDir(root, name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "state.sqlite")
	if create {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
	} else if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	lock, err := sql.Open("sqlite", filepath.Join(dir, "lock.sqlite"))
	if err != nil {
		return nil, err
	}
	lock.SetMaxOpenConns(1)
	if _, err = lock.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		lock.Close()
		return nil, fmt.Errorf("cannot acquire project lock: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		lock.Close()
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=5000"); err != nil {
		db.Close()
		lock.Exec("ROLLBACK")
		lock.Close()
		return nil, err
	}
	s := &projectStore{root: absRoot(root), dir: dir, db: db, lock: lock}
	if err := ensureSchema(ctx, db); err != nil {
		s.close()
		return nil, err
	}
	if err := validateRelations(ctx, db); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

// Activity queries and stop requests use the state database while the executor holds the project lock.
func openActivity(ctx context.Context, root, name string, readOnly bool) (*projectStore, error) {
	dir, err := projectDir(root, name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "state.sqlite")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	dsn := path
	if readOnly {
		dsn = readOnlyDSN(path)
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=3000"); err != nil {
		db.Close()
		return nil, err
	}
	if err := checkSchemaVersion(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &projectStore{root: absRoot(root), dir: dir, db: db}, nil
}

// openProjectReadOnly reads a stored project without the project lock and
// without any schema change, so status, reports and comparisons can run while
// another process executes the project.
func openProjectReadOnly(ctx context.Context, root, name string) (*projectStore, error) {
	dir, err := projectDir(root, name)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "state.sqlite")
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=3000"); err != nil {
		db.Close()
		return nil, err
	}
	if err := checkSchemaVersion(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	return &projectStore{root: absRoot(root), dir: dir, db: db}, nil
}

func absRoot(root string) string {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return root
	}
	return abs
}

func (s *projectStore) close() {
	if s.db != nil {
		s.db.Close()
	}
	if s.lock != nil {
		s.lock.Exec("ROLLBACK")
		s.lock.Close()
	}
}

func (s *projectStore) emit(kind, format string, args ...any) {
	s.core.emit(kind, format, args...)
}

func (s *projectStore) saveConfig(ctx context.Context, c labConfig) error {
	config, _ := json.Marshal(c)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var previous string
	err = tx.QueryRowContext(ctx, "SELECT config FROM project WHERE name=?", c.Name).Scan(&previous)
	if err == nil {
		if previous != string(config) {
			return errors.New("configuration differs from recorded project")
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO project VALUES (?,?)", c.Name, string(config)); err != nil {
		return err
	}
	for _, role := range roles {
		id, err := newID()
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO machine VALUES (?,?,?)", role, id, c.Name+"-"+role); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *projectStore) configuration(ctx context.Context, name string) (labConfig, error) {
	var raw string
	var c labConfig
	if err := s.db.QueryRowContext(ctx, "SELECT config FROM project WHERE name=?", name).Scan(&raw); err != nil {
		return c, err
	}
	err := json.Unmarshal([]byte(raw), &c)
	return c, err
}

func (s *projectStore) machines(ctx context.Context) ([]Machine, error) {
	var all []Machine
	for _, role := range roles {
		m := Machine{Role: role}
		if err := s.db.QueryRowContext(ctx, "SELECT uuid,name FROM machine WHERE role=?", role).Scan(&m.UUID, &m.Name); err != nil {
			return nil, err
		}
		all = append(all, m)
	}
	return all, nil
}

// warmupRequirements reports, for every attempt of the series in start order,
// whether it opens a measurement block that has not been warmed up yet. The
// design requires one verified download before the measured repeats of a series
// and again before Measurements resume after a break. The warmup event is
// written only after the guest confirmed exit code, size and SHA-256, so it
// covers the attempts that follow it in the block.
func (s *projectStore) warmupRequirements(ctx context.Context, series string) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `
  SELECT a.id, EXISTS(SELECT 1 FROM event e WHERE e.attempt_id=a.id AND e.status='warmup'),
  EXISTS(SELECT 1 FROM event e WHERE e.attempt_id=a.id AND e.status='warmup_required')
  FROM attempt a JOIN run r ON r.id=a.run_id
  WHERE r.series_id=? ORDER BY a.rowid`, series)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	required := make(map[string]bool)
	covered := false
	for rows.Next() {
		var attempt string
		var warmed, restart bool
		if err := rows.Scan(&attempt, &warmed, &restart); err != nil {
			return nil, err
		}
		// An attempt that performed the warm-up must carry its evidence; any
		// attempt that opens an unwarmed block must do the same.
		if restart {
			covered = false
		}
		required[attempt] = !covered || warmed
		covered = covered || warmed
	}
	return required, rows.Err()
}

func (s *projectStore) warmupRequired(ctx context.Context, series, attempt string) (bool, error) {
	required, err := s.warmupRequirements(ctx, series)
	if err != nil {
		return false, err
	}
	return required[attempt], nil
}

// attemptWarmup reports whether this attempt performed the client warm-up. The
// event is written only after the guest verified exit code, size and SHA-256.
func (s *projectStore) attemptWarmup(ctx context.Context, attempt string) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM event WHERE attempt_id=? AND status='warmup')", attempt).Scan(&found)
	return found != 0, err
}
