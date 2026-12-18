package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestCLIReportsMissingCommand(t *testing.T) {
	code, _, stderr := runCLI(t)
	if code != 1 || !strings.Contains(stderr, "usage: vmlab") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLIRejectsUnknownCommand(t *testing.T) {
	code, _, stderr := runCLI(t, "frobnicate")
	if code != 1 || !strings.Contains(stderr, `unknown command "frobnicate"`) {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLIRejectsUnapprovedPlanBeforeStand(t *testing.T) {
	t.Chdir(t.TempDir())
	config := map[string]any{
		"schema_version": 1, "name": "vmlab-test", "provider": "virtualbox",
		"topology": "three-vm-ns3-gateway-v1", "workload": "https-file-v1",
		"payload_sha256": strings.Repeat("a", 64),
		"roles": map[string]any{
			"client":  map[string]any{"template": "c", "snapshot": "11111111-1111-4111-8111-111111111111", "cpu": 1, "memory_mib": 512, "ssh_port": 2201, "ssh_fingerprint": "SHA256:" + strings.Repeat("A", 43)},
			"network": map[string]any{"template": "n", "snapshot": "22222222-2222-4222-8222-222222222222", "cpu": 1, "memory_mib": 512, "ssh_port": 2202, "ssh_fingerprint": "SHA256:" + strings.Repeat("B", 43)},
			"server":  map[string]any{"template": "s", "snapshot": "33333333-3333-4333-8333-333333333333", "cpu": 1, "memory_mib": 512, "ssh_port": 2203, "ssh_fingerprint": "SHA256:" + strings.Repeat("C", 43)},
		},
	}
	plan := map[string]any{
		"schema_version": 1, "channel_delay_one_way_ms": []int{1}, "channel_rate_mbps": []int{10},
		"loss_per_direction_pct": []float64{0}, "repeats": 2, "random_seed": 100,
		"run_timeout_s": 120, "parallelism": 1, "quality_profile": "validated-local-v1",
	}
	configPath, planPath := filepath.Join(t.TempDir(), "lab.json"), filepath.Join(t.TempDir(), "plan.json")
	for path, value := range map[string]any{configPath: config, planPath: plan} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, _, stderr := runCLI(t, "validate", "--config", configPath, "--plan", planPath)
	if code != 1 || !strings.Contains(stderr, "channel_delay_one_way_ms") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLIStatusRejectsUnknownSeries(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("projects", 0700); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := runCLI(t, "status", "--series", "00000000-0000-4000-8000-000000000000")
	if code != 1 || !strings.Contains(stderr, "unknown series") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLIPrepareRequiresConfig(t *testing.T) {
	t.Chdir(t.TempDir())
	code, _, stderr := runCLI(t, "prepare")
	if code != 1 || !strings.Contains(stderr, "--config is required") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}

func TestCLIDemoRequiresProject(t *testing.T) {
	t.Chdir(t.TempDir())
	code, _, stderr := runCLI(t, "demo")
	if code != 1 || !strings.Contains(stderr, "--project is required") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
}
