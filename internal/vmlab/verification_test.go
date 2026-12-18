package vmlab

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	fixtureProject = "vmlab-test"
	fixtureSeries  = "11111111-1111-4111-8111-111111111111"
	fixtureRun     = "22222222-2222-4222-8222-222222222222"
	fixtureAttempt = "33333333-3333-4333-8333-333333333333"
)

type verificationFixture struct {
	dir      string
	run      RunResult
	expected resultExpectation
	digest   string
}

func fixturePlan() ExperimentPlan {
	return ExperimentPlan{
		Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0},
		Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1",
	}
}

func fixtureCurl() curlResult {
	return curlResult{
		HTTP: 200, TLSVerify: 0, Bytes: 10485760, Time: 8,
		LocalIP: "10.10.10.10", LocalPort: 40000, RemoteIP: "10.20.20.20", RemotePort: 443,
	}
}

// fixtureCurlJSON renders curl's %{json} output, including every field the
// acceptance checks require, as one JSON object.
func fixtureCurlJSON(t *testing.T, value curlResult, url string) []byte {
	t.Helper()
	data, err := json.Marshal(map[string]any{
		"http_code": value.HTTP, "ssl_verify_result": value.TLSVerify, "size_download": value.Bytes,
		"time_total": value.Time, "local_ip": value.LocalIP, "local_port": value.LocalPort,
		"remote_ip": value.RemoteIP, "remote_port": value.RemotePort,
		"url": url, "url_effective": url, "scheme": "https", "http_version": "1.1",
		"exitcode": 0, "num_redirects": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func fixtureQuality(version int) manifestQuality {
	evidence := map[string][]string{
		"remote_inventory":     {"manifest.json"},
		"https":                {"workload/curl.json", "workload/curl.exit"},
		"payload":              {"workload/payload.bin", "workload/curl.json"},
		"metric":               {"workload/curl.json"},
		"tuple":                {"workload/curl.json"},
		"drop_count_left":      {"logs/capture-left.stderr.log"},
		"capture_exit_left":    {"logs/capture-left.exit"},
		"syn_left":             {"left.pcap", "syn.tsv"},
		"complete_left":        {"left.pcap", "workload/curl.json"},
		"drop_count_right":     {"logs/capture-right.stderr.log"},
		"capture_exit_right":   {"logs/capture-right.exit"},
		"syn_right":            {"right.pcap", "syn.tsv"},
		"complete_right":       {"right.pcap", "workload/curl.json"},
		"same_syn":             {"syn.tsv"},
		"same_stream":          {"left.pcap", "right.pcap"},
		"readiness":            {"ready.json", "logs/model.stdout.log"},
		"effective_conditions": {"logs/model.stdout.log"},
		"model_exit":           {"logs/model.exit", "logs/model.stdout.log"},
	}
	if version == 2 {
		evidence["syn_left"] = []string{"left.pcap", "workload/curl.json"}
		evidence["syn_right"] = []string{"right.pcap", "workload/curl.json"}
	}
	var checks []check
	for _, name := range requiredChecks(version) {
		checks = append(checks, check{Name: name, Result: "pass", Evidence: evidence[name]})
	}
	return manifestQuality{Checks: checks, Frames: map[string]int{"left": 1, "right": 1}}
}

func fixtureWrite(t *testing.T, dir, rel string, data []byte) {
	t.Helper()
	path := localPath(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func fixtureJSON(t *testing.T, dir, rel string, value any) {
	t.Helper()
	path := localPath(dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSON(path, value); err != nil {
		t.Fatal(err)
	}
}

func fixtureArtifact(t *testing.T, dir, rel string) Artifact {
	t.Helper()
	item, err := localArtifact(dir, rel)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

func newVerificationFixture(t *testing.T, version int) verificationFixture {
	t.Helper()
	projectDir := t.TempDir()
	runPath := filepath.ToSlash(filepath.Join("series", fixtureSeries, "runs", fixtureRun, "attempts", fixtureAttempt))
	dir := localPath(projectDir, runPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	plan := fixturePlan()
	curl := fixtureCurl()
	payload := bytes.Repeat([]byte{0}, 10485760)
	fixtureWrite(t, dir, "workload/payload.bin", payload)
	payloadHash := sha256.Sum256(payload)
	payloadSHA := hex.EncodeToString(payloadHash[:])
	payloadArtifact := Artifact{Path: "workload/payload.bin", Size: int64(len(payload)), SHA256: payloadSHA}

	serverCurl := curl
	serverCurl.LocalIP = "10.20.20.20"
	serverCurl.RemoteIP = "10.20.20.20"
	fixtureWrite(t, dir, "workload/curl.json", fixtureCurlJSON(t, curl, labURL))
	fixtureJSON(t, dir, "workload/result.json", workloadResult{Curl: curl, Payload: payloadArtifact, ExpectedSHA256: payloadSHA})
	fixtureJSON(t, dir, "metrics.json", Measurements{Time: curl.Time, Goodput: float64(curl.Bytes) * 8 / curl.Time / 1000000, Sources: []string{"workload/curl.json", "workload/payload.bin"}})
	fixtureJSON(t, dir, "capture-stats.json", CaptureDrops{Left: new(int), Right: new(int)})
	fixtureWrite(t, dir, "workload/server.json", fixtureCurlJSON(t, serverCurl, labURL))
	fixtureWrite(t, dir, "workload/warmup.json", fixtureCurlJSON(t, curl, labURL))
	fixtureWrite(t, dir, "workload/curl.exit", []byte("0\n"))
	fixtureWrite(t, dir, "workload/server.exit", []byte("0\n"))
	fixtureWrite(t, dir, "logs/model.exit", []byte("0\n"))
	fixtureWrite(t, dir, "logs/model.stderr.log", nil)
	fixtureWrite(t, dir, "logs/curl.stderr.log", nil)
	fixtureWrite(t, dir, "logs/nginx-access.log", []byte("GET /payload.bin 200\n"))
	fixtureWrite(t, dir, "logs/model.stdout.log", []byte("ready attempt_id="+fixtureAttempt+"\nstopped reason=signal\n"))
	for _, point := range []string{"left", "right"} {
		fixtureWrite(t, dir, "logs/capture-"+point+".exit", []byte("0\n"))
		fixtureWrite(t, dir, "logs/capture-"+point+".stderr.log", []byte("tcpdump: listening\n0 packets dropped by kernel\n"))
		fixtureWrite(t, dir, point+".pcap", []byte("pcap-"+point))
	}
	fixtureWrite(t, dir, "syn.tsv", []byte("point\tframe.number\tip.src\ttcp.srcport\tip.dst\ttcp.dstport\ttcp.seq_raw\n"+
		"left\t1\t10.10.10.10\t40000\t10.20.20.20\t443\t12345\n"+
		"right\t1\t10.10.10.10\t40000\t10.20.20.20\t443\t12345\n"))
	for _, name := range passportArtifacts() {
		fixtureWrite(t, dir, name, []byte(name+"\n"))
	}
	actual := modelConditions(plan, 1)
	if version == 1 {
		actual = legacyConditions(plan, 1)
	}
	fixtureJSON(t, dir, "ready.json", readyFile{Attempt: fixtureAttempt, Actual: actual})
	fixtureJSON(t, dir, "effective.json", effectiveFile{Attempt: fixtureAttempt, Actual: actual, Scheduler: "SCHED_RR 5", Simulation: "RealtimeSimulatorImpl/HardLimit"})
	fixtureJSON(t, dir, "quality.json", fixtureQuality(version))

	manifest := manifestFile{
		IDs:   runIDs{Project: fixtureProject, Series: fixtureSeries, Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1},
		Plan:  plan,
		Files: nil,
	}
	if version == 2 {
		manifest.FormatVersion = 2
		manifest.Versions = map[string]string{"go": "go1.27.5", "virtualbox": "7.2.6", "tshark": "4.6.10", "client": "c", "network": "n", "server": "s"}
		manifest.NS3Build = &ns3Build{Version: "3.44", Compiler: "gcc", BuildType: "release", ScenarioSHA256: strings.Repeat("a", 64), ExecutableSHA256: strings.Repeat("b", 64)}
	}
	warmup := version == 2
	for _, name := range requiredArtifacts(version, warmup) {
		manifest.Files = append(manifest.Files, fixtureArtifact(t, dir, name))
	}
	fixtureJSON(t, dir, "manifest.json", manifest)
	digest := fixtureArtifact(t, dir, "manifest.json").SHA256
	return verificationFixture{
		dir:      projectDir,
		run:      RunResult{Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1, Path: runPath},
		expected: resultExpectation{Project: fixtureProject, Series: fixtureSeries, Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1, Warmup: warmup, Plan: plan, Config: labConfig{Name: fixtureProject, PayloadSHA: payloadSHA}},
		digest:   digest,
	}
}

func passportArtifacts() []string {
	all := make([]string, 0, len(manifestPassportArtifacts))
	all = append(all, manifestPassportArtifacts...)
	return all
}

func (f verificationFixture) attemptDir() string {
	return localPath(f.dir, f.run.Path)
}

func (f verificationFixture) verify(t *testing.T) error {
	t.Helper()
	s := &projectStore{dir: f.dir}
	r := f.run
	return s.verifyResult(context.Background(), &r, f.digest, f.expected)
}

func (f verificationFixture) rewriteManifest(t *testing.T, mutate func(*manifestFile)) string {
	t.Helper()
	dir := f.attemptDir()
	var manifest manifestFile
	if err := readJSON(localPath(dir, "manifest.json"), &manifest); err != nil {
		t.Fatal(err)
	}
	mutate(&manifest)
	fixtureJSON(t, dir, "manifest.json", manifest)
	return fixtureArtifact(t, dir, "manifest.json").SHA256
}

func (f verificationFixture) verifyWithDigest(t *testing.T, digest string) error {
	t.Helper()
	s := &projectStore{dir: f.dir}
	r := f.run
	return s.verifyResult(context.Background(), &r, digest, f.expected)
}

func TestVerifyPublishedAcceptsCurrentFormat(t *testing.T) {
	f := newVerificationFixture(t, 2)
	if err := f.verify(t); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyPublishedAcceptsLegacyFormat(t *testing.T) {
	f := newVerificationFixture(t, 1)
	if err := f.verify(t); err != nil {
		t.Fatal(err)
	}
}

func TestVerifyPublishedRejectsMissingPCAP(t *testing.T) {
	f := newVerificationFixture(t, 2)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		var files []Artifact
		for _, item := range m.Files {
			if item.Path != "right.pcap" {
				files = append(files, item)
			}
		}
		m.Files = files
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a manifest without the right PCAP must be rejected")
	}
}

func TestVerifyPublishedRejectsDuplicateManifestPath(t *testing.T) {
	f := newVerificationFixture(t, 2)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.Files = append(m.Files, m.Files[0])
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a duplicate manifest entry must be rejected")
	}
}

func TestVerifyPublishedRejectsDuplicateCheck(t *testing.T) {
	f := newVerificationFixture(t, 2)
	var quality manifestQuality
	if err := readJSON(localPath(f.attemptDir(), "quality.json"), &quality); err != nil {
		t.Fatal(err)
	}
	quality.Checks = append(quality.Checks, quality.Checks[0])
	fixtureJSON(t, f.attemptDir(), "quality.json", quality)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.Files = replaceFixtureArtifact(t, f.attemptDir(), m.Files, "quality.json")
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a duplicate quality check must be rejected")
	}
}

func TestVerifyPublishedRejectsForeignIdentity(t *testing.T) {
	f := newVerificationFixture(t, 2)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.IDs.Series = "44444444-4444-4444-8444-444444444444"
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a foreign series identity must be rejected")
	}
}

func TestVerifyPublishedRejectsForeignPlan(t *testing.T) {
	f := newVerificationFixture(t, 2)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.Plan.Delay = []int{25}
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a foreign plan must be rejected")
	}
}

func TestVerifyPublishedRejectsSubstitutedMetrics(t *testing.T) {
	f := newVerificationFixture(t, 2)
	if err := writeJSON(localPath(f.attemptDir(), "metrics.json"), Measurements{Time: 1, Goodput: 1, Sources: []string{"workload/curl.json", "workload/payload.bin"}}); err != nil {
		t.Fatal(err)
	}
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.Files = replaceFixtureArtifact(t, f.attemptDir(), m.Files, "metrics.json")
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("substituted metrics must be rejected")
	}
}

func TestVerifyPublishedRejectsMissingRequiredJSON(t *testing.T) {
	f := newVerificationFixture(t, 2)
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		var files []Artifact
		for _, item := range m.Files {
			if item.Path != "effective.json" {
				files = append(files, item)
			}
		}
		m.Files = files
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a manifest without effective.json must be rejected")
	}
}

func TestVerifyPublishedRejectsFakeSingleEntryManifest(t *testing.T) {
	dir := t.TempDir()
	runPath := filepath.ToSlash(filepath.Join("series", fixtureSeries, "runs", fixtureRun, "attempts", fixtureAttempt))
	attemptDir := localPath(dir, runPath)
	fixtureWrite(t, attemptDir, "payload.bin", []byte("x"))
	fixtureWrite(t, attemptDir, "quality.json", []byte(`{"checks":[{"name":"https","result":"pass","evidence":["payload.bin"]}],"initial_syn_frames":{"left":1,"right":1}}`))
	manifest := manifestFile{
		FormatVersion: 2,
		IDs:           runIDs{Project: fixtureProject, Series: fixtureSeries, Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1},
		Plan:          fixturePlan(),
		Files:         []Artifact{{Path: "payload.bin", Size: 1, SHA256: strings.Repeat("a", 64)}},
	}
	fixtureJSON(t, attemptDir, "manifest.json", manifest)
	digest := fixtureArtifact(t, attemptDir, "manifest.json").SHA256
	s := &projectStore{dir: dir}
	if err := s.verifyResult(context.Background(), &RunResult{Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1, Path: runPath}, digest, resultExpectation{Project: fixtureProject, Series: fixtureSeries, Run: fixtureRun, Attempt: fixtureAttempt, Repeat: 1, Plan: fixturePlan(), Config: labConfig{Name: fixtureProject, PayloadSHA: strings.Repeat("a", 64)}}); err == nil {
		t.Fatal("a one-file, one-check manifest must be rejected")
	}
}

func replaceFixtureArtifact(t *testing.T, dir string, files []Artifact, name string) []Artifact {
	t.Helper()
	for i := range files {
		if files[i].Path == name {
			files[i] = fixtureArtifact(t, dir, name)
			return files
		}
	}
	t.Fatalf("fixture artifact %s is missing", name)
	return nil
}

func copyFixtureTree(t *testing.T, source, target string) {
	t.Helper()
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(target, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
}

func TestRecoveredRejectsMissingPCAP(t *testing.T) {
	f := newVerificationFixture(t, 2)
	f.rewriteManifest(t, func(m *manifestFile) {
		var files []Artifact
		for _, item := range m.Files {
			if item.Path != "right.pcap" {
				files = append(files, item)
			}
		}
		m.Files = files
	})
	s := &projectStore{dir: f.dir}
	r := f.run
	if err := s.verifyRecoveredResult(context.Background(), &r, f.expected); err == nil {
		t.Fatal("recovery must reject a manifest without the right PCAP")
	}
}

func TestRecoveredRejectsFailedServerControl(t *testing.T) {
	f := newVerificationFixture(t, 2)
	fixtureWrite(t, f.attemptDir(), "workload/server.exit", []byte("28\n"))
	f.rewriteManifest(t, func(m *manifestFile) {
		m.Files = replaceFixtureArtifact(t, f.attemptDir(), m.Files, "workload/server.exit")
	})
	s := &projectStore{dir: f.dir}
	r := f.run
	if err := s.verifyRecoveredResult(context.Background(), &r, f.expected); err == nil {
		t.Fatal("a timed-out server control download must be rejected")
	}
}

func TestRecoveredRejectsMissingRequiredWarmup(t *testing.T) {
	f := newVerificationFixture(t, 2)
	if err := os.Remove(localPath(f.attemptDir(), "workload/warmup.json")); err != nil {
		t.Fatal(err)
	}
	f.rewriteManifest(t, func(m *manifestFile) {
		var files []Artifact
		for _, item := range m.Files {
			if item.Path != "workload/warmup.json" {
				files = append(files, item)
			}
		}
		m.Files = files
	})
	s := &projectStore{dir: f.dir}
	r := f.run
	if err := s.verifyRecoveredResult(context.Background(), &r, f.expected); err == nil {
		t.Fatal("recovery must reject an attempt without the required warm-up")
	}
}

func TestRecoveredRejectsBrokenWarmup(t *testing.T) {
	f := newVerificationFixture(t, 2)
	warmup := fixtureCurl()
	warmup.HTTP = 502
	fixtureWrite(t, f.attemptDir(), "workload/warmup.json", fixtureCurlJSON(t, warmup, labURL))
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		m.Files = replaceFixtureArtifact(t, f.attemptDir(), m.Files, "workload/warmup.json")
	})
	if err := f.verifyWithDigest(t, digest); err == nil {
		t.Fatal("a warm-up download without HTTP 200 must be rejected")
	}
}

func TestVerifyPublishedAcceptsMissingOptionalWarmup(t *testing.T) {
	f := newVerificationFixture(t, 2)
	f.expected.Warmup = false
	if err := os.Remove(localPath(f.attemptDir(), "workload/warmup.json")); err != nil {
		t.Fatal(err)
	}
	digest := f.rewriteManifest(t, func(m *manifestFile) {
		var files []Artifact
		for _, item := range m.Files {
			if item.Path != "workload/warmup.json" {
				files = append(files, item)
			}
		}
		m.Files = files
	})
	if err := f.verifyWithDigest(t, digest); err != nil {
		t.Fatalf("a later attempt of the series may omit the repeated warm-up: %v", err)
	}
}

func TestWarmupRequiredFollowsRecordedEvents(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	s, err := openProject(ctx, ".", "vmlab-test", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO series VALUES (?,?)", fixtureSeries, "{}"); err != nil {
		t.Fatal(err)
	}
	first, second := "44444444-4444-4444-8444-444444444444", "55555555-5555-4555-8555-555555555555"
	for repeat, run := range []string{fixtureRun, "66666666-6666-4666-8666-666666666666"} {
		if _, err := s.db.ExecContext(ctx, "INSERT INTO run VALUES (?,?,?)", run, fixtureSeries, repeat+1); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct{ attempt, run string }{{first, fixtureRun}, {second, "66666666-6666-4666-8666-666666666666"}} {
		if _, err := s.db.ExecContext(ctx, "INSERT INTO attempt(id,run_id,status) VALUES (?,?,'succeeded')", item.attempt, item.run); err != nil {
			t.Fatal(err)
		}
	}
	if required, err := s.warmupRequired(ctx, fixtureSeries, first); err != nil || !required {
		t.Fatalf("the first attempt must be warmed up: required=%v, error=%v", required, err)
	}
	if _, err := s.db.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?,'warmup','verified')", first); err != nil {
		t.Fatal(err)
	}
	if required, err := s.warmupRequired(ctx, fixtureSeries, second); err != nil || required {
		t.Fatalf("a following attempt of the same block needs no repeated warm-up: required=%v, error=%v", required, err)
	}
	ids := runIDs{Run: "66666666-6666-4666-8666-666666666666"}
	if err := s.startAttempt(ctx, &ids, true); err != nil {
		t.Fatal(err)
	}
	if required, err := s.warmupRequired(ctx, fixtureSeries, ids.Attempt); err != nil || !required {
		t.Fatal("resume must open a new measurement block")
	}
	if required, err := s.warmupRequired(ctx, fixtureSeries, first); err != nil || !required {
		t.Fatalf("the attempt that carries the warm-up must still be checked: required=%v, error=%v", required, err)
	}
}

func TestMeasuredDownloadRequiresEveryField(t *testing.T) {
	base := func(t *testing.T) map[string]any {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal(fixtureCurlJSON(t, fixtureCurl(), labURL), &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	for _, tc := range []struct {
		name    string
		mutate  func(map[string]any)
		exit    string
		failure string
	}{
		{"valid", func(map[string]any) {}, "0", ""},
		{"missing TLS result", func(m map[string]any) { delete(m, "ssl_verify_result") }, "0", "TLS"},
		{"null TLS result", func(m map[string]any) { m["ssl_verify_result"] = nil }, "0", "TLS"},
		{"nonzero TLS result", func(m map[string]any) { m["ssl_verify_result"] = 1 }, "0", "TLS"},
		{"failed HTTP status", func(m map[string]any) { m["http_code"] = 503 }, "0", "HTTP"},
		{"wrong target URL", func(m map[string]any) { m["url"] = "https://other.test/payload.bin" }, "0", "URL"},
		{"missing time_total", func(m map[string]any) { delete(m, "time_total") }, "0", "time_total"},
		{"missing HTTP status", func(m map[string]any) { delete(m, "http_code") }, "0", "HTTP"},
		{"redirect", func(m map[string]any) { m["num_redirects"] = 1 }, "0", "redirect"},
		{"failing curl exit", func(m map[string]any) { m["exitcode"] = 28 }, "28", "exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fields := base(t)
			tc.mutate(fields)
			data, err := json.Marshal(fields)
			if err != nil {
				t.Fatal(err)
			}
			fixtureWrite(t, dir, "workload/curl.json", data)
			fixtureWrite(t, dir, "workload/curl.exit", []byte(tc.exit+"\n"))
			err = measuredDownload().check(dir)
			if tc.failure == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.failure) {
				t.Fatalf("expected an error naming %q, got %v", tc.failure, err)
			}
		})
	}
}
