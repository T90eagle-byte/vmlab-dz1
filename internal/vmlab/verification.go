package vmlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
)

const manifestFormatVersion = 2

type resultExpectation struct {
	Project, Series, Run, Attempt string
	Repeat                        int
	// Warmup marks the attempt that must carry the series warm-up download.
	Warmup bool
	Plan   ExperimentPlan
	Config labConfig
}

const (
	payloadSize = 10485760
	labURL      = "https://lab.test/payload.bin"
)

type manifestQuality struct {
	Checks []check        `json:"checks"`
	Frames map[string]int `json:"initial_syn_frames"`
}

type workloadResult struct {
	Curl           curlResult `json:"curl"`
	Payload        Artifact   `json:"payload"`
	ExpectedSHA256 string     `json:"expected_sha256"`
}

type readyFile struct {
	Attempt string            `json:"attempt_id"`
	Actual  map[string]string `json:"actual"`
}

type effectiveFile struct {
	Attempt    string            `json:"attempt_id"`
	Actual     map[string]string `json:"actual"`
	Scheduler  string            `json:"scheduler"`
	Simulation string            `json:"simulation"`
}

var manifestCoreArtifacts = []string{
	"ready.json",
	"logs/model.stdout.log",
	"logs/model.stderr.log",
	"logs/model.exit",
	"logs/capture-left.exit",
	"logs/capture-right.exit",
	"logs/capture-left.stderr.log",
	"logs/capture-right.stderr.log",
	"left.pcap",
	"right.pcap",
	"workload/curl.exit",
	"workload/curl.json",
	"logs/curl.stderr.log",
	"workload/payload.bin",
	"workload/server.json",
	"workload/server.exit",
	"logs/nginx-access.log",
	"capture-stats.json",
	"effective.json",
	"syn.tsv",
	"quality.json",
	"workload/result.json",
	"metrics.json",
}

var manifestPassportArtifacts = []string{
	"passport/virtualbox.txt",
	"passport/tshark.txt",
	"passport/windows.txt",
	"passport/client-virtualbox.txt",
	"passport/client-guest.txt",
	"passport/network-virtualbox.txt",
	"passport/network-guest.txt",
	"passport/server-virtualbox.txt",
	"passport/server-guest.txt",
	"passport/ns3-build.txt",
	"passport/capture.txt",
}

var manifestChecksV1 = []string{
	"remote_inventory",
	"https",
	"payload",
	"metric",
	"tuple",
	"drop_count_left",
	"capture_exit_left",
	"syn_left",
	"drop_count_right",
	"capture_exit_right",
	"syn_right",
	"same_syn",
	"readiness",
	"effective_conditions",
	"model_exit",
}

var manifestChecksV2 = []string{
	"remote_inventory",
	"https",
	"payload",
	"metric",
	"tuple",
	"drop_count_left",
	"capture_exit_left",
	"syn_left",
	"complete_left",
	"drop_count_right",
	"capture_exit_right",
	"syn_right",
	"complete_right",
	"same_syn",
	"same_stream",
	"readiness",
	"effective_conditions",
	"model_exit",
}

func (s *projectStore) verifyResult(ctx context.Context, r *RunResult, digest string, expected resultExpectation) error {
	if digest == "" {
		return errors.New("missing trusted manifest hash")
	}
	return s.verifyPublished(ctx, r, expected, digest)
}

func (s *projectStore) verifyRecoveredResult(ctx context.Context, r *RunResult, expected resultExpectation) error {
	warmup, err := s.resolveWarmup(ctx, expected)
	if err != nil {
		return err
	}
	expected.Warmup = warmup
	if err := s.verifyPublished(ctx, r, expected, ""); err != nil {
		return err
	}
	return s.recheckRecoveredResult(ctx, r, expected)
}

// resolveWarmup establishes the warm-up obligation of a recovered attempt. The
// series event log decides it; without that log the evidence cannot prove that
// the repeated warm-up was optional, so the conservative answer is required.
func (s *projectStore) resolveWarmup(ctx context.Context, expected resultExpectation) (bool, error) {
	if s.db == nil {
		return true, nil
	}
	return s.warmupRequired(ctx, expected.Series, expected.Attempt)
}

func (s *projectStore) verifyPublished(_ context.Context, r *RunResult, expected resultExpectation, trustedDigest string) error {
	if err := validateExpectation(expected); err != nil {
		return err
	}
	wantPath := filepath.ToSlash(filepath.Join("series", expected.Series, "runs", expected.Run, "attempts", expected.Attempt))
	if filepath.ToSlash(r.Path) != wantPath {
		return fmt.Errorf("attempt path %q does not match expected %q", r.Path, wantPath)
	}
	dir := localPath(s.dir, r.Path)
	manifestArtifact, err := localArtifact(dir, "manifest.json")
	if err != nil {
		return err
	}
	if trustedDigest != "" && manifestArtifact.SHA256 != trustedDigest {
		return errors.New("manifest hash differs from SQLite")
	}
	var manifest manifestFile
	if err := readJSON(localPath(dir, "manifest.json"), &manifest); err != nil {
		return err
	}
	var quality manifestQuality
	if err := readJSON(localPath(dir, "quality.json"), &quality); err != nil {
		return err
	}
	checks, err := qualityChecks(quality.Checks)
	if err != nil {
		return err
	}
	version, err := manifestVersion(&manifest, checks)
	if err != nil {
		return err
	}
	if err := validateManifestMetadata(manifest, expected, version); err != nil {
		return err
	}
	files, err := manifestArtifacts(dir, manifest.Files, version, expected.Warmup)
	if err != nil {
		return err
	}
	if err := validateQuality(quality, checks, version, files); err != nil {
		return err
	}
	payload, ok := files["workload/payload.bin"]
	if !ok || payload.Size != 10485760 || payload.SHA256 != expected.Config.PayloadSHA {
		return errors.New("payload artifact is missing or has the wrong size or hash")
	}
	_, rawCurl, err := verifyWorkload(dir, payload, expected.Config.PayloadSHA)
	if err != nil {
		return err
	}
	if err := verifyDownloads(dir, expected, version, files); err != nil {
		return err
	}
	if err := verifySyn(dir, quality.Frames, rawCurl); err != nil {
		return err
	}
	if err := verifyCaptureEvidence(dir, files); err != nil {
		return err
	}
	metrics, err := verifyMetrics(dir, rawCurl, payload)
	if err != nil {
		return err
	}
	effective, err := verifyModelEvidence(dir, expected, version)
	if err != nil {
		return err
	}
	var counts CaptureDrops
	if err := readJSON(localPath(dir, "capture-stats.json"), &counts); err != nil {
		return err
	}
	r.CaptureDrops = &counts
	r.Metrics = metrics
	r.Conditions = effective.Actual
	delete(r.Conditions, "run")
	r.Conditions["payload_sha256"] = payload.SHA256
	r.Conditions["scheduler"], r.Conditions["simulation"] = effective.Scheduler, effective.Simulation
	for key, value := range manifest.Versions {
		r.Conditions["version_"+key] = value
	}
	if build := manifest.NS3Build; build != nil {
		r.Conditions["ns3_version"] = build.Version
		r.Conditions["ns3_compiler"] = build.Compiler
		r.Conditions["ns3_build_type"] = build.BuildType
		r.Conditions["ns3_scenario_sha256"] = build.ScenarioSHA256
		r.Conditions["ns3_executable_sha256"] = build.ExecutableSHA256
	}
	return nil
}
func validateExpectation(expected resultExpectation) error {
	if !nameRE.MatchString(expected.Project) || !uuidRE.MatchString(expected.Series) ||
		!uuidRE.MatchString(expected.Run) || !uuidRE.MatchString(expected.Attempt) ||
		expected.Repeat < 1 || expected.Config.Name != expected.Project || !shaRE.MatchString(expected.Config.PayloadSHA) {
		return errors.New("invalid expected attempt identity")
	}
	return expected.Plan.validate()
}

// curlEvidence keeps the raw curl %{json} fields next to the decoded result so a
// missing or null value is never mistaken for a successful zero.
type curlEvidence struct {
	fields map[string]json.RawMessage
	curl   curlResult
}

func readCurlEvidence(dir, rel string) (curlEvidence, error) {
	var evidence curlEvidence
	data, err := os.ReadFile(localPath(dir, rel))
	if err != nil {
		return evidence, err
	}
	if err := json.Unmarshal(data, &evidence.fields); err != nil {
		return evidence, fmt.Errorf("%s: %w", rel, err)
	}
	if err := json.Unmarshal(data, &evidence.curl); err != nil {
		return evidence, fmt.Errorf("%s: %w", rel, err)
	}
	return evidence, nil
}

func (e curlEvidence) value(name string) (json.RawMessage, error) {
	raw, ok := e.fields[name]
	if !ok || string(raw) == "null" {
		return nil, fmt.Errorf("required field %q is missing", name)
	}
	return raw, nil
}

func (e curlEvidence) integer(name string) (int64, error) {
	raw, err := e.value(name)
	if err != nil {
		return 0, err
	}
	var value int64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, fmt.Errorf("field %q is not an integer", name)
	}
	return value, nil
}

func (e curlEvidence) number(name string) (float64, error) {
	raw, err := e.value(name)
	if err != nil {
		return 0, err
	}
	var value float64
	if err := json.Unmarshal(raw, &value); err != nil {
		return 0, fmt.Errorf("field %q is not a number", name)
	}
	return value, nil
}

func (e curlEvidence) text(name string) (string, error) {
	raw, err := e.value(name)
	if err != nil {
		return "", err
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("field %q is not a string", name)
	}
	return value, nil
}

// downloadSpec names one HTTPS download of the approved workload and the
// evidence that must prove it.
type downloadSpec struct {
	label      string
	jsonPath   string
	exitPath   string
	localIP    string
	remoteIP   string
	remotePort int
}

func serverDownload() downloadSpec {
	return downloadSpec{"server control download", "workload/server.json", "workload/server.exit",
		"10.20.20.20", "10.20.20.20", 443}
}

func warmupDownload() downloadSpec {
	return downloadSpec{"client warm-up download", "workload/warmup.json", "",
		"10.10.10.10", "10.20.20.20", 443}
}

func measuredDownload() downloadSpec {
	return downloadSpec{"measured client download", "workload/curl.json", "workload/curl.exit",
		"10.10.10.10", "10.20.20.20", 443}
}

func (spec downloadSpec) check(dir string) error {
	if spec.exitPath != "" && textFile(dir, spec.exitPath) != "0" {
		return fmt.Errorf("%s did not report exit code 0", spec.exitPath)
	}
	return spec.checkJSON(dir)
}

func (spec downloadSpec) checkJSON(dir string) error {
	fail := func(format string, args ...any) error {
		return fmt.Errorf("%s: "+format, append([]any{spec.label}, args...)...)
	}
	evidence, err := readCurlEvidence(dir, spec.jsonPath)
	if err != nil {
		return fail("%w", err)
	}
	if status, err := evidence.integer("http_code"); err != nil || status != 200 {
		return fail("HTTP status is not 200")
	}
	if verified, err := evidence.integer("ssl_verify_result"); err != nil || verified != 0 {
		return fail("TLS verification result is missing or nonzero")
	}
	if size, err := evidence.integer("size_download"); err != nil || size != payloadSize {
		return fail("downloaded size is not %d bytes", payloadSize)
	}
	total, err := evidence.number("time_total")
	if err != nil || total <= 0 || math.IsNaN(total) || math.IsInf(total, 0) {
		return fail("time_total is invalid")
	}
	if url, err := evidence.text("url"); err != nil || url != labURL {
		return fail("target URL is not %s", labURL)
	}
	if scheme, err := evidence.text("scheme"); err != nil || scheme != "https" {
		return fail("target scheme is not https")
	}
	if protocol, err := evidence.text("http_version"); err != nil || protocol != "1.1" {
		return fail("HTTP version is not 1.1")
	}
	if redirects, err := evidence.integer("num_redirects"); err != nil || redirects != 0 {
		return fail("the workload must not follow redirects")
	}
	if code, err := evidence.integer("exitcode"); err != nil || code != 0 {
		return fail("curl reported a nonzero exit code")
	}
	if ip, err := evidence.text("local_ip"); err != nil || ip != spec.localIP {
		return fail("local address is not %s", spec.localIP)
	}
	if port, err := evidence.integer("local_port"); err != nil || port < 1 || port > 65535 {
		return fail("local port is invalid")
	}
	if ip, err := evidence.text("remote_ip"); err != nil || ip != spec.remoteIP {
		return fail("remote address is not %s", spec.remoteIP)
	}
	if port, err := evidence.integer("remote_port"); err != nil || port != int64(spec.remotePort) {
		return fail("remote port is not %d", spec.remotePort)
	}
	return nil
}

// verifyDownloads applies the destination-specific success criteria to the
// server control and, when the design requires it, the client warm-up. The
// measured client download is checked by verifyWorkload.
func verifyDownloads(dir string, expected resultExpectation, version int, files map[string]Artifact) error {
	if err := serverDownload().check(dir); err != nil {
		return err
	}
	_, warmupPresent := files["workload/warmup.json"]
	if version == 1 || !expected.Warmup {
		if warmupPresent {
			return warmupDownload().check(dir)
		}
		return nil
	}
	if !warmupPresent {
		return errors.New("required warm-up download is missing from manifest")
	}
	return warmupDownload().check(dir)
}

func qualityChecks(checks []check) (map[string]bool, error) {
	found := make(map[string]bool)
	for _, item := range checks {
		if item.Name == "" || found[item.Name] {
			return nil, fmt.Errorf("duplicate or empty quality check %q", item.Name)
		}
		found[item.Name] = true
	}
	return found, nil
}

func manifestVersion(manifest *manifestFile, checks map[string]bool) (int, error) {
	version := manifest.FormatVersion
	if version == 0 {
		if checks["complete_left"] && checks["same_stream"] {
			version = 2
		} else {
			version = 1
		}
	}
	if version != 1 && version != 2 {
		return 0, fmt.Errorf("unsupported manifest format version %d", version)
	}
	return version, nil
}

func requiredChecks(version int) []string {
	if version == 2 {
		return manifestChecksV2
	}
	return manifestChecksV1
}

func requiredArtifacts(version int, warmup bool) []string {
	if version == 1 {
		return manifestCoreArtifacts
	}
	all := make([]string, 0, len(manifestCoreArtifacts)+len(manifestPassportArtifacts))
	all = append(all, manifestCoreArtifacts...)
	all = append(all, manifestPassportArtifacts...)
	if warmup {
		all = append(all, "workload/warmup.json")
	}
	return all
}

func validateManifestMetadata(manifest manifestFile, expected resultExpectation, version int) error {
	// Manifests written before format versioning did not record the repeat number.
	if manifest.IDs.Project != expected.Project || manifest.IDs.Series != expected.Series ||
		manifest.IDs.Run != expected.Run || manifest.IDs.Attempt != expected.Attempt ||
		(manifest.IDs.Repeat != expected.Repeat && !(version == 1 && manifest.IDs.Repeat == 0)) {
		return errors.New("manifest identity does not match expected project, series, run, attempt or repeat")
	}
	if !reflect.DeepEqual(manifest.Plan, expected.Plan) {
		return errors.New("manifest plan differs from the expected series plan")
	}
	if manifest.Plan.Quality != "validated-local-v1" {
		return errors.New("manifest quality profile is not validated-local-v1")
	}
	if version == 2 {
		if manifest.NS3Build == nil {
			return errors.New("manifest has no ns-3 build information")
		}
		if err := validateNS3Build(*manifest.NS3Build); err != nil {
			return err
		}
		for _, key := range []string{"go", "virtualbox", "tshark", "client", "network", "server"} {
			if strings.TrimSpace(manifest.Versions[key]) == "" {
				return fmt.Errorf("manifest version %q is missing", key)
			}
		}
	} else if manifest.NS3Build != nil {
		if err := validateNS3Build(*manifest.NS3Build); err != nil {
			return err
		}
	}
	return nil
}

func validateNS3Build(build ns3Build) error {
	if build.Version == "" || build.Compiler == "" || build.BuildType != "release" ||
		!shaRE.MatchString(build.ScenarioSHA256) || !shaRE.MatchString(build.ExecutableSHA256) {
		return errors.New("invalid ns-3 build information in manifest")
	}
	return nil
}

func validArtifactPath(value string) bool {
	if value == "" || value == "manifest.json" || value != strings.ToLower(value) || strings.Contains(value, "\\") {
		return false
	}
	if path.Clean(value) != value {
		return false
	}
	return filepath.IsLocal(filepath.FromSlash(value))
}

func manifestArtifacts(dir string, entries []Artifact, version int, warmup bool) (map[string]Artifact, error) {
	files := make(map[string]Artifact)
	for _, entry := range entries {
		if !validArtifactPath(entry.Path) {
			return nil, fmt.Errorf("invalid artifact path %q in manifest", entry.Path)
		}
		if entry.Size < 0 || !shaRE.MatchString(entry.SHA256) {
			return nil, fmt.Errorf("invalid artifact metadata for %q", entry.Path)
		}
		if _, duplicate := files[entry.Path]; duplicate {
			return nil, fmt.Errorf("duplicate artifact path %q in manifest", entry.Path)
		}
		got, err := localArtifact(dir, entry.Path)
		if err != nil || got != entry {
			return nil, fmt.Errorf("artifact %q differs from manifest", entry.Path)
		}
		files[entry.Path] = entry
	}
	for _, name := range requiredArtifacts(version, warmup) {
		if _, ok := files[name]; !ok {
			return nil, fmt.Errorf("required artifact %q is missing from manifest", name)
		}
	}
	return files, nil
}

func validateQuality(quality manifestQuality, checks map[string]bool, version int, files map[string]Artifact) error {
	required := requiredChecks(version)
	if len(quality.Checks) != len(required) {
		return fmt.Errorf("quality check count %d does not match format %d", len(quality.Checks), version)
	}
	for _, name := range required {
		if !checks[name] {
			return fmt.Errorf("required quality check %q is missing", name)
		}
	}
	for name := range checks {
		found := false
		for _, want := range required {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("unexpected quality check %q", name)
		}
	}
	for _, item := range quality.Checks {
		if item.Result != "pass" {
			return fmt.Errorf("quality check %q did not pass", item.Name)
		}
		if len(item.Evidence) == 0 {
			return fmt.Errorf("quality check %q has no evidence", item.Name)
		}
		for _, evidence := range item.Evidence {
			if evidence == "manifest.json" {
				continue
			}
			if !validArtifactPath(evidence) {
				return fmt.Errorf("invalid evidence path %q in quality check %q", evidence, item.Name)
			}
			if _, ok := files[evidence]; !ok {
				return fmt.Errorf("evidence %q of quality check %q is outside the manifest", evidence, item.Name)
			}
		}
	}
	if len(quality.Frames) != 2 || quality.Frames["left"] <= 0 || quality.Frames["right"] <= 0 {
		return errors.New("invalid initial SYN frame numbers")
	}
	return nil
}

func verifyWorkload(dir string, payload Artifact, expectedSHA string) (workloadResult, curlResult, error) {
	var result workloadResult
	var raw curlResult
	if err := measuredDownload().check(dir); err != nil {
		return result, raw, err
	}
	data, err := os.ReadFile(localPath(dir, "workload/curl.json"))
	if err != nil {
		return result, raw, err
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return result, raw, err
	}
	if err := readJSON(localPath(dir, "workload/result.json"), &result); err != nil {
		return result, raw, err
	}
	if result.Curl != raw {
		return result, raw, errors.New("workload result does not match raw curl output")
	}
	if result.Payload != payload || result.ExpectedSHA256 != expectedSHA {
		return result, raw, errors.New("workload result does not match the payload manifest")
	}
	return result, raw, nil
}

func verifySyn(dir string, frames map[string]int, curl curlResult) error {
	data, err := os.ReadFile(localPath(dir, "syn.tsv"))
	if err != nil {
		return err
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 {
		return errors.New("syn.tsv does not contain exactly two capture points")
	}
	lines[0] = strings.TrimSuffix(lines[0], "\r")
	if lines[0] != "point\tframe.number\tip.src\ttcp.srcport\tip.dst\ttcp.dstport\ttcp.seq_raw" {
		return errors.New("syn.tsv has an unexpected header")
	}
	seen := make(map[string]bool)
	var sequence string
	for _, line := range lines[1:] {
		line = strings.TrimSuffix(line, "\r")
		fields := strings.Split(line, "\t")
		if len(fields) != 7 {
			return errors.New("syn.tsv row has an unexpected shape")
		}
		point := fields[0]
		if point != "left" && point != "right" || seen[point] {
			return errors.New("syn.tsv does not contain unique left and right points")
		}
		seen[point] = true
		frame, err := strconv.Atoi(fields[1])
		if err != nil || frame <= 0 || frame != frames[point] {
			return errors.New("syn.tsv frame number does not match quality.json")
		}
		if fields[2] != curl.LocalIP || fields[3] != strconv.Itoa(curl.LocalPort) ||
			fields[4] != curl.RemoteIP || fields[5] != "443" {
			return errors.New("syn.tsv TCP tuple does not match curl")
		}
		if sequence == "" {
			sequence = fields[6]
		} else if sequence != fields[6] {
			return errors.New("syn.tsv initial sequence numbers differ between captures")
		}
	}
	return nil
}

func verifyCaptureEvidence(dir string, files map[string]Artifact) error {
	var counts CaptureDrops
	if err := readJSON(localPath(dir, "capture-stats.json"), &counts); err != nil {
		return err
	}
	if counts.Left == nil || counts.Right == nil || *counts.Left != 0 || *counts.Right != 0 {
		return errors.New("capture statistics show missing or dropped packets")
	}
	for _, point := range []string{"left", "right"} {
		if textFile(dir, "logs/capture-"+point+".exit") != "0" {
			return fmt.Errorf("%s capture did not exit successfully", point)
		}
		match := droppedRE.FindStringSubmatch(textFile(dir, "logs/capture-"+point+".stderr.log"))
		if len(match) != 2 || match[1] != "0" {
			return fmt.Errorf("%s capture does not report zero dropped packets", point)
		}
		if _, ok := files[point+".pcap"]; !ok {
			return fmt.Errorf("%s PCAP is missing from manifest", point)
		}
	}
	return nil
}

func verifyMetrics(dir string, curl curlResult, payload Artifact) (Measurements, error) {
	var metrics Measurements
	if err := readJSON(localPath(dir, "metrics.json"), &metrics); err != nil {
		return metrics, err
	}
	if metrics.Time <= 0 || metrics.Goodput <= 0 || math.IsNaN(metrics.Time) || math.IsNaN(metrics.Goodput) ||
		math.IsInf(metrics.Time, 0) || math.IsInf(metrics.Goodput, 0) {
		return metrics, errors.New("invalid attempt metrics")
	}
	if math.Abs(metrics.Time-curl.Time) > 1e-9 {
		return metrics, errors.New("time_total does not match the raw curl result")
	}
	goodput := float64(payload.Size) * 8 / curl.Time / 1000000
	if math.Abs(metrics.Goodput-goodput) > 1e-6 {
		return metrics, errors.New("goodput does not match the payload and time_total")
	}
	if !reflect.DeepEqual(metrics.Sources, []string{"workload/curl.json", "workload/payload.bin"}) {
		return metrics, errors.New("metrics sources do not identify the primary files")
	}
	return metrics, nil
}

func verifyModelEvidence(dir string, expected resultExpectation, version int) (effectiveFile, error) {
	var ready readyFile
	var effective effectiveFile
	if err := readJSON(localPath(dir, "ready.json"), &ready); err != nil {
		return effective, err
	}
	if err := readJSON(localPath(dir, "effective.json"), &effective); err != nil {
		return effective, err
	}
	if ready.Attempt != expected.Attempt || effective.Attempt != expected.Attempt ||
		ready.Actual == nil || effective.Actual == nil || !maps.Equal(ready.Actual, effective.Actual) {
		return effective, errors.New("ready and effective model metadata do not match the expected attempt")
	}
	if effective.Scheduler != "SCHED_RR 5" || effective.Simulation != "RealtimeSimulatorImpl/HardLimit" {
		return effective, errors.New("actual model scheduler or synchronization is not validated")
	}
	if textFile(dir, "logs/model.exit") != "0" {
		return effective, errors.New("model did not exit successfully")
	}
	log := textFile(dir, "logs/model.stdout.log")
	if !strings.Contains(log, "ready ") || !strings.Contains(log, "stopped reason=signal") {
		return effective, errors.New("model log does not contain readiness and a clean stop")
	}
	conditions := modelConditions(expected.Plan, expected.Repeat)
	if version == 1 {
		conditions = legacyConditions(expected.Plan, expected.Repeat)
	}
	for key, want := range conditions {
		if ready.Actual[key] != want {
			return effective, fmt.Errorf("model condition %q is %q, want %q", key, ready.Actual[key], want)
		}
	}
	return effective, nil
}

func legacyConditions(plan ExperimentPlan, repeat int) map[string]string {
	return map[string]string{
		"left": "enp0s8", "right": "enp0s9", "rate_bps": strconv.Itoa(plan.Rate[0] * 1000000),
		"delay_ms": strconv.Itoa(plan.Delay[0]), "loss_percent": strconv.FormatFloat(plan.Loss[0], 'f', -1, 64),
		"seed": strconv.Itoa(plan.Seed), "run": strconv.Itoa(repeat),
		"queue_packets": "100", "fd_queue_packets": "1000", "hard_limit_ms": "1000",
	}
}

func (s *projectStore) recheckRecoveredResult(ctx context.Context, r *RunResult, expected resultExpectation) error {
	source := localPath(s.dir, r.Path)
	temp, err := os.MkdirTemp("", "vmlab-recovery-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(temp)
	if err := os.CopyFS(temp, os.DirFS(source)); err != nil {
		return err
	}
	ids := runIDs{
		Project: expected.Project, Series: expected.Series, Run: expected.Run,
		Attempt: expected.Attempt, Repeat: expected.Repeat,
	}
	assessment, err := assessQuality(ctx, temp, ids, expected.Config, expected.Plan, true, expected.Warmup)
	if err != nil {
		return err
	}
	for _, item := range assessment.checks {
		if item.Result != "pass" {
			return fmt.Errorf("recovered attempt rejected: %s (%s)", item.Name, item.Reason)
		}
	}
	var saved, calculated manifestQuality
	if err := readJSON(localPath(source, "quality.json"), &saved); err != nil {
		return err
	}
	if err := readJSON(localPath(temp, "quality.json"), &calculated); err != nil {
		return err
	}
	var manifest manifestFile
	if err := readJSON(localPath(source, "manifest.json"), &manifest); err != nil {
		return err
	}
	// Unversioned attempts recorded only the measured curl files for HTTPS.
	if manifest.FormatVersion == 0 {
		for i, item := range calculated.Checks {
			if item.Name == "https" {
				calculated.Checks[i].Evidence = []string{"workload/curl.json", "workload/curl.exit"}
			}
		}
	}
	if !reflect.DeepEqual(saved, calculated) {
		return errors.New("quality.json differs from the primary evidence")
	}
	for _, name := range []string{"metrics.json", "effective.json", "workload/result.json", "capture-stats.json", "syn.tsv"} {
		got, err := localArtifact(temp, name)
		if err != nil {
			return err
		}
		want, err := localArtifact(source, name)
		if err != nil {
			return err
		}
		if got.Size != want.Size || got.SHA256 != want.SHA256 {
			return fmt.Errorf("recovered %s differs from the primary data", name)
		}
	}
	return nil
}
