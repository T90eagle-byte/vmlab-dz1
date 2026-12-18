package vmlab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type curlResult struct {
	HTTP       int     `json:"http_code"`
	TLSVerify  int     `json:"ssl_verify_result"`
	Bytes      int64   `json:"size_download"`
	Time       float64 `json:"time_total"`
	LocalIP    string  `json:"local_ip"`
	LocalPort  int     `json:"local_port"`
	RemoteIP   string  `json:"remote_ip"`
	RemotePort int     `json:"remote_port"`
}

type Measurements struct {
	Time    float64  `json:"time_total_s"`
	Goodput float64  `json:"goodput_mbps"`
	Sources []string `json:"sources"`
}

type check struct {
	Name     string   `json:"name"`
	Result   string   `json:"result"`
	Reason   string   `json:"reason,omitempty"`
	Evidence []string `json:"evidence"`
}

type manifestFile struct {
	FormatVersion int               `json:"format_version,omitempty"`
	IDs           runIDs            `json:"ids"`
	Plan          ExperimentPlan    `json:"plan"`
	Versions      map[string]string `json:"versions"`
	NS3Build      *ns3Build         `json:"ns3_build,omitempty"`
	Files         []Artifact        `json:"files"`
}

func localPath(base, relative string) string {
	return filepath.Join(base, filepath.FromSlash(relative))
}

func localArtifact(dir, rel string) (Artifact, error) {
	a := Artifact{Path: rel}
	f, err := os.Open(localPath(dir, rel))
	if err != nil {
		return a, err
	}
	defer f.Close()
	h := sha256.New()
	a.Size, err = io.Copy(h, f)
	a.SHA256 = hex.EncodeToString(h.Sum(nil))
	return a, err
}

func textFile(dir, relative string) string {
	data, _ := os.ReadFile(localPath(dir, relative))
	return strings.TrimSpace(string(data))
}

func tsharkPath() string {
	if path := os.Getenv("VMLAB_TSHARK"); path != "" {
		return path
	}
	return filepath.Join(os.Getenv("ProgramFiles"), "Wireshark", "tshark.exe")
}

var droppedRE = regexp.MustCompile(`(?m)^([0-9]+) packets dropped by kernel\r?$`)

func assess(ctx context.Context, dir string, ids runIDs, c labConfig, p ExperimentPlan, complete, warmup bool) error {
	write, err := assessQuality(ctx, dir, ids, c, p, complete, warmup)
	if err != nil {
		return err
	}
	for _, chk := range write.checks {
		if chk.Result != "pass" {
			return fmt.Errorf("attempt rejected: %s (%s)", chk.Name, chk.Reason)
		}
	}
	return writeJSON(localPath(dir, "metrics.json"), write.metrics)
}

type qualityAssessment struct {
	checks  []check
	metrics Measurements
}

func assessQuality(ctx context.Context, dir string, ids runIDs, c labConfig, p ExperimentPlan, complete, warmup bool) (qualityAssessment, error) {
	var assessment qualityAssessment
	if err := os.MkdirAll(localPath(dir, "workload"), 0700); err != nil {
		return assessment, err
	}
	exists := func(path string) bool {
		_, err := os.Stat(localPath(dir, path))
		return err == nil
	}
	record := func(name, result, reason string, paths ...string) {
		var evidence []string
		for _, path := range paths {
			if exists(path) {
				evidence = append(evidence, path)
			}
		}
		assessment.checks = append(assessment.checks, check{name, result, reason, evidence})
	}
	add := func(name string, ok bool, reason string, evidence ...string) {
		if ok {
			record(name, "pass", "", evidence...)
		} else {
			record(name, "fail", reason, evidence...)
		}
	}
	withEvidence := func(name string, ok bool, reason string, evidence ...string) {
		for _, path := range evidence {
			if !exists(path) {
				record(name, "not_run", "EVIDENCE_MISSING", evidence...)
				return
			}
		}
		add(name, ok, reason, evidence...)
	}

	if complete {
		// The manifest is written after quality checks complete.
		assessment.checks = append(assessment.checks, check{"remote_inventory", "pass", "", []string{"manifest.json"}})
	} else {
		record("remote_inventory", "not_run", "COLLECTION_INCOMPLETE")
	}
	const curlPath = "workload/curl.json"
	const payloadPath = "workload/payload.bin"
	var curl curlResult
	data, readErr := os.ReadFile(localPath(dir, curlPath))
	curlOK := readErr == nil && json.Unmarshal(data, &curl) == nil
	httpsResult, httpsReason, httpsEvidence := httpsOutcome(dir, warmup, complete)
	record("https", httpsResult, httpsReason, httpsEvidence...)
	measured, err := localArtifact(dir, payloadPath)
	payloadOK := err == nil
	if err == nil && (measured.Size != 10485760 || measured.SHA256 != c.PayloadSHA) {
		add("payload", false, "PAYLOAD_MISMATCH", payloadPath, curlPath)
	} else if err != nil || !curlOK {
		record("payload", "not_run", "EVIDENCE_UNAVAILABLE", payloadPath, curlPath)
	} else {
		add("payload", curl.Bytes == 10485760, "PAYLOAD_MISMATCH", payloadPath, curlPath)
	}
	timeOK := curl.Time > 0 && !math.IsNaN(curl.Time) && !math.IsInf(curl.Time, 0)
	tupleOK := curlOK && curl.LocalIP == "10.10.10.10" && curl.RemoteIP == "10.20.20.20" &&
		curl.LocalPort > 0 && curl.LocalPort <= 65535 && curl.RemotePort == 443
	if curlOK {
		add("metric", timeOK, "TIME_TOTAL_INVALID", curlPath)
		add("tuple", tupleOK, "TCP_TUPLE_INVALID", curlPath)
	} else {
		record("metric", "not_run", "CURL_RESULT_UNAVAILABLE", curlPath)
		record("tuple", "not_run", "CURL_RESULT_UNAVAILABLE", curlPath)
	}
	stats := make(map[string]*int)
	frames := make(map[string]int)
	flows := make(map[string]capturedFlow)
	bothComplete := true
	synRows := []string{"point\tframe.number\tip.src\ttcp.srcport\tip.dst\ttcp.dstport\ttcp.seq_raw"}
	for _, point := range []string{"left", "right"} {
		evidence := "logs/capture-" + point + ".stderr.log"
		match := droppedRE.FindStringSubmatch(textFile(dir, evidence))
		reason := "CAPTURE_STATS_MISSING"
		if len(match) == 2 {
			if n, err := strconv.Atoi(match[1]); err == nil {
				stats[point] = &n
				reason = "CAPTURE_DROPS"
			}
		}
		if _, ok := stats[point]; !ok {
			stats[point] = nil
		}
		if !exists(evidence) {
			record("drop_count_"+point, "not_run", "CAPTURE_STATS_MISSING")
		} else {
			add("drop_count_"+point, stats[point] != nil && *stats[point] == 0, reason, evidence)
		}
		exitPath := "logs/capture-" + point + ".exit"
		withEvidence("capture_exit_"+point, textFile(dir, exitPath) == "0", "CAPTURE_EXIT", exitPath)
		pcap := point + ".pcap"
		if !tupleOK || !exists(pcap) {
			record("syn_"+point, "not_run", "EVIDENCE_UNAVAILABLE", pcap, curlPath)
			record("complete_"+point, "not_run", "EVIDENCE_UNAVAILABLE", pcap, curlPath)
			continue
		}
		flow, err := readFlow(ctx, dir, point, curl.LocalPort)
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) || ctx.Err() != nil {
			record("syn_"+point, "not_run", "TSHARK_UNAVAILABLE", pcap, curlPath)
			record("complete_"+point, "not_run", "TSHARK_UNAVAILABLE", pcap, curlPath)
			continue
		}
		if err != nil {
			add("syn_"+point, false, "CAPTURE_ANALYSIS_FAILED", pcap, curlPath)
			add("complete_"+point, false, "CAPTURE_ANALYSIS_FAILED", pcap, curlPath)
			continue
		}
		add("syn_"+point, flow.synFrame > 0, "TCP_SYN_MISSING", pcap, curlPath)
		full := flow.synFrame > 0 && flow.client.complete() && flow.server.complete() && int64(flow.server.fin) >= curl.Bytes
		add("complete_"+point, full, "CAPTURE_INCOMPLETE", pcap, curlPath)
		bothComplete = bothComplete && full
		if flow.synFrame > 0 {
			frames[point] = flow.synFrame
			flows[point] = flow
			synRows = append(synRows, point+"\t"+flow.synRow)
		}
	}
	if err := os.WriteFile(localPath(dir, "syn.tsv"), []byte(strings.Join(synRows, "\n")+"\n"), 0600); err != nil {
		return assessment, err
	}
	if len(flows) == 2 {
		left, right := flows["left"], flows["right"]
		add("same_syn", left.client.isn == right.client.isn, "TCP_SEQUENCE_MISMATCH", "syn.tsv")
	} else {
		record("same_syn", "not_run", "SYN_UNAVAILABLE", "syn.tsv")
	}
	if len(flows) == 2 && bothComplete {
		left, right := flows["left"], flows["right"]
		same := left.client.isn == right.client.isn && left.server.isn == right.server.isn &&
			left.client.fin == right.client.fin && left.server.fin == right.server.fin
		add("same_stream", same, "TCP_STREAM_MISMATCH", "left.pcap", "right.pcap")
	} else {
		record("same_stream", "not_run", "CAPTURE_UNAVAILABLE", "left.pcap", "right.pcap")
	}

	log := textFile(dir, "logs/model.stdout.log")
	ready := make(map[string]string)
	modelAttempt := ""
	for _, line := range strings.Split(log, "\n") {
		if !strings.HasPrefix(line, "ready ") {
			continue
		}
		for _, field := range strings.Fields(line)[1:] {
			if k, v, ok := strings.Cut(field, "="); ok {
				if k == "attempt_id" {
					modelAttempt = v
				} else {
					ready[k] = v
				}
			}
		}
	}
	expected := modelConditions(p, ids.Repeat)
	matched := true
	for k, v := range expected {
		matched = matched && ready[k] == v
	}
	var readyFile struct {
		Attempt string            `json:"attempt_id"`
		Actual  map[string]string `json:"actual"`
	}
	readyErr := readJSON(localPath(dir, "ready.json"), &readyFile)
	withEvidence("readiness", readyErr == nil && modelAttempt == ids.Attempt && readyFile.Attempt == modelAttempt && maps.Equal(readyFile.Actual, ready),
		"MODEL_READY_MISMATCH", "ready.json", "logs/model.stdout.log")
	if modelAttempt == "" && !complete {
		record("effective_conditions", "not_run", "MODEL_READY_UNAVAILABLE", "logs/model.stdout.log")
	} else {
		withEvidence("effective_conditions", matched, "MODEL_PARAMETERS_MISMATCH", "logs/model.stdout.log")
	}
	withEvidence("model_exit", textFile(dir, "logs/model.exit") == "0" && strings.Contains(log, "stopped reason=signal"), "MODEL_UNCLEAN_EXIT", "logs/model.exit", "logs/model.stdout.log")
	type derivedFile struct {
		name  string
		value any
	}
	files := []derivedFile{
		{"capture-stats.json", stats},
		{"quality.json", map[string]any{"checks": assessment.checks, "initial_syn_frames": frames}},
	}
	// Derived files are written only from evidence that actually exists; an
	// unavailable curl result or payload must not be replaced by zero values.
	if modelAttempt != "" {
		files = append(files, derivedFile{"effective.json", map[string]any{
			"attempt_id": modelAttempt, "actual": ready,
			"scheduler":  strings.TrimSpace(ready["scheduler"] + " " + ready["scheduler_priority"]),
			"simulation": strings.TrimPrefix(ready["simulator"], "ns3::") + "/" + ready["synchronization"],
		}})
	}
	if curlOK && payloadOK {
		files = append(files, derivedFile{"workload/result.json", map[string]any{"curl": curl, "payload": measured, "expected_sha256": c.PayloadSHA}})
	}
	for _, f := range files {
		if err := writeJSON(localPath(dir, f.name), f.value); err != nil {
			return assessment, err
		}
	}
	if timeOK {
		assessment.metrics = Measurements{curl.Time, float64(curl.Bytes) * 8 / curl.Time / 1000000,
			[]string{curlPath, payloadPath}}
	}
	return assessment, nil
}

func modelConditions(p ExperimentPlan, repeat int) map[string]string {
	rate := strconv.Itoa(p.Rate[0] * 1000000)
	loss := strconv.FormatFloat(p.Loss[0], 'f', -1, 64)
	return map[string]string{
		"left": "enp0s8", "right": "enp0s9", "rate_bps": rate, "reverse_rate_bps": rate,
		"delay_ms": strconv.Itoa(p.Delay[0]), "loss_percent": loss, "reverse_loss_percent": loss,
		"seed": strconv.Itoa(p.Seed), "run": strconv.Itoa(repeat),
		"queue_packets": "100", "reverse_queue_packets": "100",
		"fd_queue_packets": "1000", "right_fd_queue_packets": "1000",
		"simulator": "ns3::RealtimeSimulatorImpl", "synchronization": "HardLimit", "hard_limit_ms": "1000",
		"scheduler": "SCHED_RR", "scheduler_priority": "5",
	}
}

// httpsOutcome evaluates every HTTPS download the attempt was expected to make
// and reports a quality check: a failing download gives fail, missing evidence
// that could not exist yet gives not_run, and the optional repeated warm-up is
// only verified when it was actually collected.
func httpsOutcome(dir string, warmupRequired, complete bool) (string, string, []string) {
	exists := func(path string) bool {
		_, err := os.Stat(localPath(dir, path))
		return err == nil
	}
	type item struct {
		spec     downloadSpec
		required bool
	}
	items := []item{{serverDownload(), true}, {warmupDownload(), warmupRequired}, {measuredDownload(), true}}
	result, reason := "pass", ""
	var evidence []string
	for _, it := range items {
		spec := it.spec
		hasJSON := exists(spec.jsonPath)
		if !it.required && !hasJSON {
			continue
		}
		hasExit := spec.exitPath == "" || exists(spec.exitPath)
		if hasJSON {
			evidence = append(evidence, spec.jsonPath)
		}
		if spec.exitPath != "" && hasExit {
			evidence = append(evidence, spec.exitPath)
			if textFile(dir, spec.exitPath) != "0" {
				result, reason = "fail", "HTTPS_FAILED"
				continue
			}
		}
		if !hasJSON || !hasExit {
			if result != "fail" {
				result, reason = "not_run", "EVIDENCE_MISSING"
				if complete {
					result = "fail"
				}
			}
			if !hasJSON {
				continue
			}
		}
		if err := spec.checkJSON(dir); err != nil {
			result, reason = "fail", "HTTPS_FAILED"
		}
	}
	return result, reason, evidence
}

func writeManifest(dir string, ids runIDs, p ExperimentPlan, versions map[string]string, build ns3Build, entries []Artifact) (string, error) {
	for _, name := range []string{"capture-stats.json", "effective.json", "syn.tsv", "quality.json", "workload/result.json", "metrics.json"} {
		item, err := localArtifact(dir, name)
		if err != nil {
			return "", err
		}
		entries = append(entries, item)
	}
	manifestData := manifestFile{FormatVersion: manifestFormatVersion, IDs: ids, Plan: p, Versions: versions, NS3Build: &build, Files: entries}
	if err := writeJSON(localPath(dir, "manifest.json"), manifestData); err != nil {
		return "", err
	}
	manifest, err := localArtifact(dir, "manifest.json")
	return manifest.SHA256, err
}
