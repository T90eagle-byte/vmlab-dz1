package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const sampleDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func eventLine(second int, source, id, attempt, kind, extra string) string {
	return fmt.Sprintf(
		"{\"timestamp\":\"2026-01-01T00:00:%02dZ\",\"source\":%q,\"event_id\":%q,\"attempt_id\":%q,\"type\":%q%s}\n",
		second, source, id, attempt, kind, extra)
}

func curlLine(second int, id, attempt string) string {
	return eventLine(second, "curl", id, attempt, "download_result",
		",\"exit_code\":0,\"http_code\":200,\"ssl_verify_result\":0,\"size_download\":10485760")
}

func captureLine(second int, id, attempt string) string {
	return eventLine(second, "quality", id, attempt, "capture_incomplete", ",\"point\":\"left\"")
}

func artifactLine(second int, id, attempt, path string) string {
	return eventLine(second, "manifest", id, attempt, "artifact_expected",
		fmt.Sprintf(",\"path\":%q,\"expected_sha256\":%q", path, sampleDigest))
}

func sampleHash(context.Context, string) (string, string) { return strings.Repeat("0", 64), "" }

func decodeReport(t *testing.T, data []byte) ([]finding, summary) {
	t.Helper()
	var findings []finding
	var end summary
	for line := range bytes.SplitSeq(bytes.TrimSpace(data), []byte("\n")) {
		var row struct{ Kind string }
		if err := json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		switch row.Kind {
		case "finding":
			var hit finding
			if err := json.Unmarshal(line, &hit); err != nil {
				t.Fatal(err)
			}
			findings = append(findings, hit)
		case "summary":
			if err := json.Unmarshal(line, &end); err != nil {
				t.Fatal(err)
			}
		}
	}
	if end.Kind != "summary" {
		t.Fatalf("summary missing: %s", data)
	}
	return findings, end
}

func TestRulesAndRepeatability(t *testing.T) {
	cfg := defaults()
	cfg.maxLine = 512
	input := artifactLine(0, "sha", "A", "payload.bin") +
		curlLine(1, "curl-good", "A") + curlLine(1, "curl-good", "A") +
		captureLine(2, "other-attempt", "B") +
		captureLine(32, "outside-window", "A") + curlLine(30, "other-curl", "C") +
		captureLine(27, "at-lateness-boundary", "C") + captureLine(26, "too-late", "C") +
		"{oops}\n" + strings.Repeat("x", 513) + "\n" +
		curlLine(33, "window-exactly", "D") + captureLine(3, "late-even-if-within-window", "D") +
		artifactLine(34, "bad-path", "D", "../outside") + captureLine(35, "at-eof", "E")
	input = strings.TrimSuffix(input, "\n")
	var first []byte
	for _, workers := range []int{1, 4} {
		cfg.workers = workers
		var out bytes.Buffer
		code, err := analyze(t.Context(), io.NopCloser(strings.NewReader(input)), &out, cfg, sampleHash, func() {})
		if code != 0 || err != nil {
			t.Fatalf("code=%d error=%v", code, err)
		}
		hits, end := decodeReport(t, out.Bytes())
		if len(hits) != 2 || hits[0].Rule != integrityRule || hits[0].Evidence[0].ID != "sha" ||
			hits[1].Rule != captureRule || hits[1].Evidence[0].ID != "other-curl" ||
			hits[1].Evidence[1].ID != "at-lateness-boundary" {
			t.Fatalf("unexpected findings: %+v", hits)
		}
		if end.Rejected["duplicate"] != 1 || end.Rejected["late"] != 2 ||
			end.Rejected["invalid_json"] != 1 || end.Rejected["line_too_large"] != 1 ||
			end.Rejected["invalid_path"] != 1 || end.Accepted["quality"] != 4 ||
			end.Accepted["curl"] != 3 || end.Accepted["manifest"] != 1 {
			t.Fatalf("unexpected counts: %+v", end)
		}
		if first == nil {
			first = bytes.Clone(out.Bytes())
		} else if !bytes.Equal(first, out.Bytes()) {
			t.Fatal("parallel reports differ")
		}
	}
}

func TestWindowBoundary(t *testing.T) {
	var out bytes.Buffer
	input := captureLine(0, "capture", "A") + curlLine(30, "download", "A") +
		strings.Replace(curlLine(31, "failed", "A"), "10485760", "1", 1)
	code, err := analyze(t.Context(), io.NopCloser(strings.NewReader(input)), &out, defaults(), sampleHash, func() {})
	hits, _ := decodeReport(t, out.Bytes())
	if code != 0 || err != nil || len(hits) != 1 || hits[0].Evidence[0].ID != "download" {
		t.Fatalf("code=%d error=%v hits=%+v", code, err, hits)
	}
}

var errTestIO = errors.New("injected I/O error")

type badIO struct{}

func (badIO) Read([]byte) (int, error)  { return 0, errTestIO }
func (badIO) Write([]byte) (int, error) { return 0, errTestIO }

type brokenReport struct{ writes int }

func (w *brokenReport) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 1 {
		return len(p), nil
	}
	return 0, errTestIO
}

func TestPartialReport(t *testing.T) {
	cfg := defaults()
	cfg.maxState = 1
	for _, tc := range []struct {
		reader io.Reader
		reason string
		code   int
	}{
		{io.MultiReader(strings.NewReader(curlLine(0, "prefix", "A")+"{\"partial\":"), badIO{}), "input_error", 3},
		{strings.NewReader(curlLine(0, "prefix", "A") + captureLine(0, "full", "A")), "state_limit", 5},
	} {
		var out bytes.Buffer
		code, err := analyze(t.Context(), io.NopCloser(tc.reader), &out, cfg, sampleHash, func() {})
		_, end := decodeReport(t, out.Bytes())
		if code != tc.code || err == nil || end.Status != "partial" || end.Reason != tc.reason || end.Accepted["curl"] != 1 {
			t.Fatalf("code=%d error=%v summary=%+v", code, err, end)
		}
	}
	out := new(brokenReport)
	input := artifactLine(0, "sha", "A", "payload.bin") + curlLine(1, "unprocessed", "B")
	if code, err := analyze(t.Context(), io.NopCloser(strings.NewReader(input)), out, cfg, sampleHash, func() {}); code != 4 || err == nil || out.writes != 2 {
		t.Fatalf("output failure code=%d error=%v", code, err)
	}
}

func TestDiagnosticProcess(t *testing.T) {
	switch os.Getenv("VMLAB_DZ1_TEST_PROCESS") {
	case "overflow":
		_, _ = fmt.Print(strings.Repeat("x", 4096))
	case "sleep":
		if marker := os.Getenv("VMLAB_DZ1_TEST_MARKER"); marker != "" {
			if err := os.WriteFile(marker, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
				os.Exit(1)
			}
		}
		time.Sleep(time.Minute)
	default:
		return
	}
	os.Exit(0)
}

func helperCommand(t *testing.T, mode, marker string) func(context.Context) *exec.Cmd {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context) *exec.Cmd {
		cmd := exec.CommandContext(ctx, executable, "-test.run=^TestDiagnosticProcess$")
		cmd.Env = append(os.Environ(), "VMLAB_DZ1_TEST_PROCESS="+mode, "VMLAB_DZ1_TEST_MARKER="+marker)
		return cmd
	}
}

func TestDiagnosticLimits(t *testing.T) {
	for _, tc := range []struct {
		mode, reason string
		timeout      time.Duration
	}{
		{"overflow", "output_limit", 5 * time.Second},
		{"sleep", "timeout", 250 * time.Millisecond},
	} {
		_, reason := runDigest(t.Context(), tc.timeout, 64, nil, helperCommand(t, tc.mode, ""))
		if reason != tc.reason {
			t.Fatalf("%s: got %q", tc.mode, reason)
		}
	}
}

// Returns exactly one line per read so the number of reads proves backpressure.
type countingInput struct {
	line   string
	reads  chan int
	closed chan struct{}
	count  int
	once   sync.Once
}

func (r *countingInput) Read(p []byte) (int, error) {
	r.count++
	select {
	case r.reads <- r.count:
		return copy(p, r.line), nil
	case <-r.closed:
		return 0, io.ErrClosedPipe
	}
}

func (r *countingInput) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}
