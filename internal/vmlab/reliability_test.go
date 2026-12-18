package vmlab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestSecondManagerIsRefusedAndRetrySucceeds(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	first, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	seedProject(t, first.db)
	if _, err := first.db.Exec(`INSERT INTO series VALUES ('11111111-1111-4111-8111-111111111111','{}')`); err != nil {
		t.Fatal(err)
	}
	if _, err := openProject(ctx, ".", "vmlab-test", false); err == nil || !strings.Contains(err.Error(), "cannot acquire project lock") {
		t.Fatalf("a concurrent manager must be refused, got %v", err)
	}
	first.close()
	again, err := openProject(ctx, ".", "vmlab-test", false)
	if err != nil {
		t.Fatalf("the lock must be released when the manager exits: %v", err)
	}
	defer again.close()
	var series int
	if err := again.db.QueryRow("SELECT count(*) FROM series").Scan(&series); err != nil {
		t.Fatal(err)
	}
	if series != 1 {
		t.Fatalf("series=%d after a refused lock attempt", series)
	}
}

func TestStatusAndStopWorkWhileManagerHoldsTheProject(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	s, err := openProject(ctx, root, "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	series, run := "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	plan := `{"schema_version":1,"channel_delay_one_way_ms":[0],"channel_rate_mbps":[10],"loss_per_direction_pct":[0],"repeats":1,"random_seed":100,"run_timeout_s":120,"parallelism":1,"quality_profile":"validated-local-v1"}`
	for _, statement := range []string{
		`INSERT INTO project(name,config) VALUES ('vmlab-test','{}')`,
		`INSERT INTO machine VALUES ('client','c','vmlab-test-client')`,
		`INSERT INTO machine VALUES ('network','n','vmlab-test-network')`,
		`INSERT INTO machine VALUES ('server','s','vmlab-test-server')`,
		`INSERT INTO series VALUES ('` + series + `','` + plan + `')`,
		`INSERT INTO run VALUES ('` + run + `','` + series + `',1)`,
		`INSERT INTO attempt(id,run_id,status) VALUES ('33333333-3333-4333-8333-333333333333','` + run + `','running')`,
	} {
		if _, err := s.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	// A writer transaction is open while status reads the database.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO event(attempt_id,status,detail) VALUES ('33333333-3333-4333-8333-333333333333','running','pending commit')`); err != nil {
		t.Fatal(err)
	}
	snapshot, err := core.Status(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatalf("status must read while a writer holds the project: %v", err)
	}
	if len(snapshot.Runs) != 1 || snapshot.Runs[0].Status != "running" {
		t.Fatalf("unexpected snapshot: %+v", snapshot.Runs)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := core.Stop(ctx, "vmlab-test", series); err != nil {
		t.Fatalf("stop must work while the executor holds the project lock: %v", err)
	}
	var stop int
	if err := s.db.QueryRow("SELECT count(*) FROM stop_request").Scan(&stop); err != nil {
		t.Fatal(err)
	}
	if stop != 1 {
		t.Fatalf("stop requests=%d", stop)
	}
	snapshot, err = core.Status(ctx, "vmlab-test", series)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.History) != 1 || snapshot.History[0].Detail != "pending commit" {
		t.Fatalf("status did not see committed history: %+v", snapshot.History)
	}
}

func TestSSHHandshakeIsBounded(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.Copy(io.Discard, conn)
			}()
		}
	}()
	role := roleConfig{Port: listener.Addr().(*net.TCPAddr).Port, Fingerprint: "SHA256:" + strings.Repeat("A", 43)}
	signer, err := newTestSigner(t)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	started := time.Now()
	if _, err := guest(ctx, role, signer); err == nil {
		t.Fatal("a silent peer must not complete an SSH handshake")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("handshake took %s", elapsed)
	}
}

func TestVBoxCommandTimeout(t *testing.T) {
	v := virtualBox{
		run: func(ctx context.Context, args ...string) (string, error) {
			<-ctx.Done()
			return "", ctx.Err()
		},
		timeout: func(string) time.Duration { return 50 * time.Millisecond },
	}
	started := time.Now()
	_, err := v.command(context.Background(), "list", "vms")
	if err == nil || !strings.Contains(err.Error(), "deadline exceeded") {
		t.Fatalf("expected a deadline diagnostic, got %v", err)
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("bounded command took %s", elapsed)
	}
}

func TestTSharkDiagnosticsAreReported(t *testing.T) {
	vmlabTshark(t)
	_, err := analyzePCAP(context.Background(), filepath.Join(t.TempDir(), "missing.pcap"), "tcp")
	if err == nil || !strings.Contains(err.Error(), "tshark:") {
		t.Fatalf("tshark failure must keep its diagnostic, got %v", err)
	}
}

func TestTSharkReadsDeepPathThroughVerifiedCopy(t *testing.T) {
	vmlabTshark(t)
	dir := t.TempDir()
	for i := 0; i < 12; i++ {
		dir = filepath.Join(dir, "segment-"+strings.Repeat("x", 18))
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "left.pcap")
	if len(path) < 260 {
		t.Fatalf("test path is only %d characters", len(path))
	}
	// A minimal pcap header is a valid empty capture.
	header := []byte{0xd4, 0xc3, 0xb2, 0xa1, 0x02, 0x00, 0x04, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0, 0, 0x01, 0, 0, 0}
	if err := os.WriteFile(path, header, 0600); err != nil {
		t.Fatal(err)
	}
	before, err := localArtifact("", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := analyzePCAP(context.Background(), path, "tcp"); err != nil {
		t.Fatalf("a deep capture path must be analysed through a copy: %v", err)
	}
	after, err := localArtifact("", path)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("the original capture was modified")
	}
}

func vmlabTshark(t *testing.T) {
	t.Helper()
	if _, err := os.Stat(tsharkPath()); err != nil {
		t.Skip("tshark is not available")
	}
}

func newTestSigner(t *testing.T) (ssh.Signer, error) {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return ssh.NewSignerFromKey(private)
}
