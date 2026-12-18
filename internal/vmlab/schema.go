package vmlab

import (
	"context"
	"database/sql"
	"fmt"
)

const schemaVersion = 2
const bindingDDL = `CREATE TABLE machine_binding (uuid TEXT PRIMARY KEY, vm_group TEXT NOT NULL, config_path TEXT NOT NULL, configured INTEGER NOT NULL CHECK(configured IN (0,1)))`

type schemaReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type tableSpec struct {
	name    string
	columns []string
}

var stateSchema = []tableSpec{
	{"project", []string{"name", "config"}},
	{"machine", []string{"role", "uuid", "name"}},
	{"series", []string{"id", "plan"}},
	{"run", []string{"id", "series_id", "repeat_no"}},
	{"attempt", []string{"id", "run_id", "status", "started_at", "manifest_sha256"}},
	{"event", []string{"id", "attempt_id", "status", "detail", "at"}},
	{"report_snapshot", []string{"seq", "id", "series_id", "digest"}},
	{"stop_request", []string{"attempt_id", "requested_at"}},
	{"reconciled", []string{"attempt_id"}},
}

var schemaDDL = []string{
	bindingDDL,
	`CREATE TABLE project (name TEXT PRIMARY KEY, config TEXT NOT NULL)`,
	`CREATE TABLE machine (role TEXT PRIMARY KEY, uuid TEXT UNIQUE NOT NULL, name TEXT UNIQUE NOT NULL)`,
	`CREATE TABLE series (id TEXT PRIMARY KEY, plan TEXT NOT NULL)`,
	`CREATE TABLE run (id TEXT PRIMARY KEY, series_id TEXT NOT NULL, repeat_no INTEGER NOT NULL)`,
	`CREATE TABLE attempt (id TEXT PRIMARY KEY, run_id TEXT NOT NULL, status TEXT NOT NULL, started_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')), manifest_sha256 TEXT)`,
	`CREATE TABLE event (id INTEGER PRIMARY KEY, attempt_id TEXT NOT NULL, status TEXT NOT NULL, detail TEXT NOT NULL, at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')))`,
	`CREATE TABLE report_snapshot (seq INTEGER PRIMARY KEY, id TEXT UNIQUE NOT NULL, series_id TEXT NOT NULL, digest TEXT NOT NULL)`,
	`CREATE TABLE stop_request (attempt_id TEXT PRIMARY KEY, requested_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')))`,
	`CREATE TABLE reconciled (attempt_id TEXT PRIMARY KEY)`,
}

func schemaVersionOf(ctx context.Context, db schemaReader) (int, error) {
	var version int
	err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	return version, err
}

func tableNames(ctx context.Context, db schemaReader) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names[name] = true
	}
	return names, rows.Err()
}

// validateSchema verifies that every required table and column exists. It does
// not change the database.
func validateSchema(ctx context.Context, db schemaReader) error {
	names, err := tableNames(ctx, db)
	if err != nil {
		return err
	}
	version, err := schemaVersionOf(ctx, db)
	if err != nil {
		return err
	}
	tables := stateSchema
	if version == schemaVersion {
		tables = append(tables, tableSpec{"machine_binding", []string{"uuid", "vm_group", "config_path", "configured"}})
	}
	for _, table := range tables {
		if !names[table.name] {
			return fmt.Errorf("unrecognized project database: table %q is missing", table.name)
		}
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table.name+")")
		if err != nil {
			return err
		}
		columns := make(map[string]bool)
		for rows.Next() {
			var cid int
			var name, kind string
			var notNull, primary int
			var fallback any
			if err := rows.Scan(&cid, &name, &kind, &notNull, &fallback, &primary); err != nil {
				rows.Close()
				return err
			}
			if (name == table.columns[0]) != (primary == 1) {
				rows.Close()
				return fmt.Errorf("invalid primary key on %s.%s", table.name, name)
			}
			columns[name] = true
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, column := range table.columns {
			if !columns[column] {
				return fmt.Errorf("unrecognized project database: column %s.%s is missing", table.name, column)
			}
		}
	}
	return nil
}

// createSchema writes the current schema into a database with no tables and
// records its version in the same transaction.
func createSchema(ctx context.Context, db *sql.DB) error {
	names, err := tableNames(ctx, db)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return fmt.Errorf("project database is not empty and has no recognized schema")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, statement := range schemaDDL {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// Legacy clones are bound only after checking their actual VirtualBox inventory.
func migrateSchema(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := validateSchema(ctx, tx); err != nil {
		return err
	}
	if err := validateRelations(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, bindingDDL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", schemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

// ensureSchema prepares a writable connection: it creates a new database,
// recognizes a supported legacy one, or reports a version it cannot handle. The
// schema is never rewritten when the version already matches.
func ensureSchema(ctx context.Context, db *sql.DB) error {
	version, err := schemaVersionOf(ctx, db)
	if err != nil {
		return err
	}
	switch {
	case version == schemaVersion:
		return validateSchema(ctx, db)
	case version == 0 || version == 1:
		names, err := tableNames(ctx, db)
		if err != nil {
			return err
		}
		if len(names) == 0 && version == 0 {
			return createSchema(ctx, db)
		}
		return migrateSchema(ctx, db)
	default:
		return fmt.Errorf("project database schema version %d is newer than supported version %d", version, schemaVersion)
	}
}

// checkSchemaVersion accepts only versions this build can read.
func checkSchemaVersion(ctx context.Context, db *sql.DB) error {
	version, err := schemaVersionOf(ctx, db)
	if err != nil {
		return err
	}
	if version > schemaVersion {
		return fmt.Errorf("project database schema version %d is newer than supported version %d", version, schemaVersion)
	}
	if version < 0 {
		return fmt.Errorf("project database schema version %d is invalid", version)
	}
	return validateSchema(ctx, db)
}

// validateRelations rejects a database whose records point at missing parents.
// A database without a project row is an empty workspace and is accepted.
func validateRelations(ctx context.Context, db schemaReader) error {
	var projects int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM project").Scan(&projects); err != nil {
		return err
	}
	if projects == 0 {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM machine)+(SELECT count(*) FROM series)").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("project database has records without a project")
		}
		return nil
	}
	if projects != 1 {
		return fmt.Errorf("project database contains %d project records", projects)
	}
	for _, check := range []struct {
		problem string
		query   string
	}{
		{"attempt references a missing run", "SELECT count(*) FROM attempt a LEFT JOIN run r ON r.id=a.run_id WHERE r.id IS NULL"},
		{"run references a missing series", "SELECT count(*) FROM run r LEFT JOIN series s ON s.id=r.series_id WHERE s.id IS NULL"},
		{"event references a missing attempt", "SELECT count(*) FROM event e LEFT JOIN attempt a ON a.id=e.attempt_id WHERE a.id IS NULL"},
		{"snapshot references a missing series", "SELECT count(*) FROM report_snapshot p LEFT JOIN series s ON s.id=p.series_id WHERE s.id IS NULL"},
		{"stop request references a missing attempt", "SELECT count(*) FROM stop_request q LEFT JOIN attempt a ON a.id=q.attempt_id WHERE a.id IS NULL"},
		{"reconciled marker references a missing attempt", "SELECT count(*) FROM reconciled x LEFT JOIN attempt a ON a.id=x.attempt_id WHERE a.id IS NULL"},
	} {
		var count int
		if err := db.QueryRowContext(ctx, check.query).Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return fmt.Errorf("project database is inconsistent: %s (%d records)", check.problem, count)
		}
	}
	var roleCount int
	if err := db.QueryRowContext(ctx, "SELECT count(DISTINCT role) FROM machine").Scan(&roleCount); err != nil {
		return err
	}
	if roleCount != len(roles) {
		return fmt.Errorf("project database contains %d machine roles, expected %d", roleCount, len(roles))
	}
	return nil
}
