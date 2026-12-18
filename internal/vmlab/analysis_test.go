package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIncompleteCollectionRecordsWhichChecksCouldRun(t *testing.T) {
	dir := t.TempDir()
	sources := map[string]string{
		"workload/curl.exit":           "143\n",
		"logs/capture-left.stderr.log": "2 packets dropped by kernel\n",
		"logs/capture-left.exit":       "0\n",
	}
	for path, data := range sources {
		dest := localPath(dir, path)
		if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dest, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	plan := ExperimentPlan{Rate: []int{10}, Delay: []int{0}, Loss: []float64{0}}
	err := assess(context.Background(), dir, runIDs{Repeat: 1}, labConfig{}, plan, false, false)
	if err == nil {
		t.Fatal("an incomplete collection cannot be accepted")
	}
	var result struct {
		Checks []check
		Frames map[string]int `json:"initial_syn_frames"`
	}
	if err := readJSON(localPath(dir, "quality.json"), &result); err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{
		"remote_inventory": "not_run", "https": "fail", "payload": "not_run", "metric": "not_run",
		"tuple": "not_run", "drop_count_left": "fail", "capture_exit_left": "pass", "syn_left": "not_run",
		"drop_count_right": "not_run", "capture_exit_right": "not_run", "syn_right": "not_run",
		"complete_left": "not_run", "complete_right": "not_run", "same_stream": "not_run",
		"same_syn": "not_run", "readiness": "not_run", "effective_conditions": "not_run", "model_exit": "not_run",
	}
	if len(expected) != len(result.Checks) {
		t.Fatalf("got %d checks, want %d", len(result.Checks), len(expected))
	}
	for _, check := range result.Checks {
		if check.Result != expected[check.Name] {
			t.Errorf("%s: got %s, want %s", check.Name, check.Result, expected[check.Name])
		}
		for _, path := range check.Evidence {
			if _, err := os.Stat(localPath(dir, path)); err != nil {
				t.Errorf("unavailable evidence %s: %v", path, err)
			}
		}
	}
	var counts CaptureDrops
	if err := readJSON(localPath(dir, "capture-stats.json"), &counts); err != nil {
		t.Fatal(err)
	}
	if counts.Left == nil || *counts.Left != 2 || counts.Right != nil {
		t.Fatalf("unexpected capture counters: %+v", counts)
	}
	if _, err := os.Stat(localPath(dir, "metrics.json")); !os.IsNotExist(err) {
		t.Fatal("an incomplete attempt cannot publish metrics")
	}
}

func TestAssessRejectsBrokenHTTPSDownload(t *testing.T) {
	plan := fixturePlan()
	curl := fixtureCurl()
	server := curl
	server.LocalIP, server.RemoteIP = "10.20.20.20", "10.20.20.20"
	warmup := curl
	for _, tc := range []struct {
		name   string
		target string
		mutate func(map[string]any)
		warmup bool
		want   string
	}{
		{"second repeat", "", func(map[string]any) {}, false, "pass"},
		{"missing exit", "workload/curl.exit", func(map[string]any) {}, false, "not_run"},
		{"valid measured download", "workload/curl.json", func(map[string]any) {}, false, "pass"},
		{"measured download without TLS result", "workload/curl.json", func(m map[string]any) { delete(m, "ssl_verify_result") }, false, "fail"},
		{"server control without HTTP status", "workload/server.json", func(m map[string]any) { delete(m, "http_code") }, false, "fail"},
		{"warm-up rejected by the server", "workload/warmup.json", func(m map[string]any) { m["http_code"] = 502 }, true, "fail"},
		{"valid optional warm-up is verified", "workload/warmup.json", func(map[string]any) {}, false, "pass"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for path, value := range map[string]curlResult{
				"workload/curl.json": curl, "workload/server.json": server, "workload/warmup.json": warmup,
			} {
				if tc.target == "" && path == "workload/warmup.json" {
					continue
				}
				fields := map[string]any{}
				if err := json.Unmarshal(fixtureCurlJSON(t, value, labURL), &fields); err != nil {
					t.Fatal(err)
				}
				if path == tc.target {
					tc.mutate(fields)
				}
				data, err := json.Marshal(fields)
				if err != nil {
					t.Fatal(err)
				}
				fixtureWrite(t, dir, path, data)
			}
			if tc.target != "workload/curl.exit" {
				fixtureWrite(t, dir, "workload/curl.exit", []byte("0\n"))
			}
			fixtureWrite(t, dir, "workload/server.exit", []byte("0\n"))
			_ = assess(context.Background(), dir, runIDs{Attempt: fixtureAttempt, Repeat: 1}, labConfig{}, plan, false, tc.warmup)
			var result manifestQuality
			if err := readJSON(localPath(dir, "quality.json"), &result); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, item := range result.Checks {
				if item.Name == "https" {
					found = true
					if item.Result != tc.want {
						t.Fatalf("https check is %s, want %s (%s)", item.Result, tc.want, item.Reason)
					}
				}
			}
			if !found {
				t.Fatal("the https check is missing from quality.json")
			}
		})
	}
}

func TestEarlyFailureDoesNotFabricateEvidence(t *testing.T) {
	dir := t.TempDir()
	plan := fixturePlan()
	err := assess(context.Background(), dir, runIDs{Attempt: fixtureAttempt, Repeat: 1},
		labConfig{PayloadSHA: strings.Repeat("a", 64)}, plan, false, false)
	if err == nil {
		t.Fatal("an attempt without any evidence cannot be accepted")
	}
	for _, name := range []string{"workload/result.json", "effective.json", "metrics.json"} {
		if _, err := os.Stat(localPath(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s must not be fabricated from missing evidence", name)
		}
	}
	var quality manifestQuality
	if err := readJSON(localPath(dir, "quality.json"), &quality); err != nil {
		t.Fatal(err)
	}
	if len(quality.Checks) != len(manifestChecksV2) {
		t.Fatalf("got %d checks, want %d", len(quality.Checks), len(manifestChecksV2))
	}
	for _, item := range quality.Checks {
		if (item.Name == "https" || item.Name == "payload") && item.Result != "not_run" {
			t.Fatalf("%s must be not_run without evidence, got %s", item.Name, item.Result)
		}
	}
	// A quality record must still be available for an early failure.
	if _, err := os.Stat(localPath(dir, "syn.tsv")); err != nil {
		t.Fatal(err)
	}
}
