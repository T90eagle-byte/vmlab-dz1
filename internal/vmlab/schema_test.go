package vmlab

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var legacySchemaDDL = []string{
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

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func seedProject(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO project(name,config) VALUES ('vmlab-test','{}')`); err != nil {
		t.Fatal(err)
	}
	for _, role := range roles {
		if _, err := db.Exec("INSERT INTO machine VALUES (?,?,?)", role, role+"-uuid", "vmlab-test-"+role); err != nil {
			t.Fatal(err)
		}
	}
}

func legacyDatabase(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "vmlab-test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "state.sqlite")
	db := openRaw(t, path)
	for _, statement := range legacySchemaDDL {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	seedProject(t, db)
	series := "11111111-1111-4111-8111-111111111111"
	for _, statement := range []string{
		`INSERT INTO series VALUES ('` + series + `','{}')`,
		`INSERT INTO run VALUES ('22222222-2222-4222-8222-222222222222','` + series + `',1)`,
		`INSERT INTO attempt(id,run_id,status) VALUES ('33333333-3333-4333-8333-333333333333','22222222-2222-4222-8222-222222222222','succeeded')`,
		`INSERT INTO event(attempt_id,status,detail) VALUES ('33333333-3333-4333-8333-333333333333','succeeded','kept')`,
		`INSERT INTO report_snapshot(id,series_id,digest) VALUES ('44444444-4444-4444-8444-444444444444','` + series + `','` + strings.Repeat("a", 64) + `')`,
	} {
		if _, err := db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	return root, path
}

func TestSchemaCreatesCurrentVersion(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version=%d, want %d", version, schemaVersion)
	}
	if err := validateSchema(ctx, s.db); err != nil {
		t.Fatal(err)
	}
}

func TestSchemaMigratesSupportedLegacyDatabase(t *testing.T) {
	root, _ := legacyDatabase(t)
	ctx := context.Background()
	s, err := openProject(ctx, root, "vmlab-test", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	var version int
	if err := s.db.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion {
		t.Fatalf("user_version=%d, want %d", version, schemaVersion)
	}
	var events, snapshots int
	if err := s.db.QueryRow("SELECT count(*) FROM event").Scan(&events); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM report_snapshot").Scan(&snapshots); err != nil {
		t.Fatal(err)
	}
	if events != 1 || snapshots != 1 {
		t.Fatalf("events=%d snapshots=%d after migration", events, snapshots)
	}
	// Reopening a migrated database must not change it again.
	s.close()
	s2, err := openProject(ctx, root, "vmlab-test", false)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.close()
	var again int
	if err := s2.db.QueryRow("PRAGMA user_version").Scan(&again); err != nil {
		t.Fatal(err)
	}
	if again != schemaVersion {
		t.Fatalf("user_version=%d after reopening", again)
	}
}

func TestSchemaRejectsForeignDatabase(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "vmlab-test")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	db := openRaw(t, filepath.Join(dir, "state.sqlite"))
	if _, err := db.Exec("CREATE TABLE notes (body TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err := openProject(context.Background(), root, "vmlab-test", false); err == nil ||
		!strings.Contains(err.Error(), "unrecognized project database") {
		t.Fatalf("a foreign database must be rejected, got %v", err)
	}
}

func TestSchemaRejectsNewerVersion(t *testing.T) {
	root, path := legacyDatabase(t)
	db := openRaw(t, path)
	if _, err := db.Exec("PRAGMA user_version=99"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	_, err := openProject(context.Background(), root, "vmlab-test", false)
	if err == nil || !strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("a newer schema must be rejected, got %v", err)
	}
}

func TestReadOnlyOpenDoesNotMigrateLegacyDatabase(t *testing.T) {
	root, path := legacyDatabase(t)
	s, err := openActivity(context.Background(), root, "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.db.Close()
	check := openRaw(t, path)
	defer check.Close()
	var version int
	if err := check.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 0 {
		t.Fatalf("a read-only open migrated the database to version %d", version)
	}
}

func TestRelationsRejectDanglingRecords(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	seedProject(t, s.db)
	if _, err := s.db.Exec(`INSERT INTO attempt(id,run_id,status) VALUES ('a','missing-run','failed')`); err != nil {
		t.Fatal(err)
	}
	if err := validateRelations(ctx, s.db); err == nil || !strings.Contains(err.Error(), "missing run") {
		t.Fatalf("a dangling attempt must be rejected, got %v", err)
	}
}

func TestCoreReadsProjectFromExplicitRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	root := t.TempDir()
	series := "11111111-1111-4111-8111-111111111111"
	s, err := openProject(ctx, root, "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`INSERT INTO project(name,config) VALUES ('vmlab-test','{}')`,
		`INSERT INTO machine VALUES ('client','c','vmlab-test-client')`,
		`INSERT INTO machine VALUES ('network','n','vmlab-test-network')`,
		`INSERT INTO machine VALUES ('server','s','vmlab-test-server')`,
		`INSERT INTO series VALUES ('` + series + `','{"schema_version":1,"channel_delay_one_way_ms":[0],"channel_rate_mbps":[10],"loss_per_direction_pct":[0],"repeats":1,"random_seed":100,"run_timeout_s":120,"parallelism":1,"quality_profile":"validated-local-v1"}')`,
		`INSERT INTO run VALUES ('22222222-2222-4222-8222-222222222222','` + series + `',1)`,
		`INSERT INTO attempt(id,run_id,status) VALUES ('33333333-3333-4333-8333-333333333333','22222222-2222-4222-8222-222222222222','failed')`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := core.Status(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Runs) != 1 || snapshot.Runs[0].Status != "failed" {
		t.Fatalf("unexpected snapshot: %+v", snapshot.Runs)
	}
}
