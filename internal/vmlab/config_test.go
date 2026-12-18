package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanBounds(t *testing.T) {
	base := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	for _, tc := range []struct {
		name    string
		delay   int
		loss    float64
		failure string
	}{
		{"control", 0, 0, ""},
		{"negative delay", -1, 0, "nonnegative"},
		{"maximum permitted loss", 0, 100, ""},
		{"excessive loss", 0, 101, "0..100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Delay, p.Loss = []int{tc.delay}, []float64{tc.loss}
			err := p.validate()
			if tc.failure == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.failure) {
				t.Fatalf("expected %q, got %v", tc.failure, err)
			}
		})
	}
}

func TestCloneOwnership(t *testing.T) {
	dir := t.TempDir()
	s, err := openProject(context.Background(), dir, "vmlab-control", true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	dir = s.dir
	cfg := labConfig{Name: "vmlab-control"}
	m := Machine{Role: "client", Name: "vmlab-control-client", UUID: "10000000-0000-4000-8000-000000000001"}
	flat := filepath.Join(dir, "machines", m.Name, m.Name+".vbox")
	group := filepath.Join(dir, "machines", cfg.Name, m.Name, m.Name+".vbox")
	for _, tc := range []struct {
		name, path, group, state, id string
		accepted                     bool
	}{
		{"just registered", flat, "/", "poweroff", m.UUID, true},
		{"configured", group, "/" + cfg.Name, "running", m.UUID, true},
		{"unowned path", filepath.Join(dir, m.Name+".vbox"), "/" + cfg.Name, "running", m.UUID, false},
		{"different UUID", group, "/" + cfg.Name, "running", "another", false},
		{"unconfigured but running", flat, "/", "running", m.UUID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := s.bindClone(context.Background(), m, "/", flat, false); err != nil {
				t.Fatal(err)
			}
			err := ownership(context.Background(), s, m, map[string]string{"name": m.Name, "UUID": tc.id, "groups": tc.group, "VMState": tc.state, "CfgFile": tc.path}, cfg)
			if (err == nil) != tc.accepted {
				t.Fatalf("accepted=%v, error=%v", tc.accepted, err)
			}
		})
	}
}

func TestPlanExecutableProfile(t *testing.T) {
	base := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	for _, tc := range []struct {
		name    string
		mutate  func(*ExperimentPlan)
		failure string
	}{
		{"series A", func(*ExperimentPlan) {}, ""},
		{"series B", func(p *ExperimentPlan) { p.Delay = []int{25} }, ""},
		{"control", func(p *ExperimentPlan) { p.Repeats = 1 }, ""},
		{"unapproved delay", func(p *ExperimentPlan) { p.Delay = []int{1} }, "channel_delay_one_way_ms"},
		{"unapproved rate", func(p *ExperimentPlan) { p.Rate = []int{1} }, "channel_rate_mbps"},
		{"unapproved loss", func(p *ExperimentPlan) { p.Loss = []float64{100} }, "loss_per_direction_pct"},
		{"too many repeats", func(p *ExperimentPlan) { p.Repeats = 3 }, "repeats"},
		{"unapproved seed", func(p *ExperimentPlan) { p.Seed = 101 }, "random_seed"},
		{"unapproved timeout", func(p *ExperimentPlan) { p.Timeout = 60 }, "run_timeout_s"},
		{"several points", func(p *ExperimentPlan) { p.Delay = []int{0, 25} }, "one experiment point"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := base
			p.Delay, p.Rate, p.Loss = []int{0}, []int{10}, []float64{0}
			tc.mutate(&p)
			if err := p.validate(); err != nil {
				t.Fatalf("the schema must accept the plan for the capability check to decide: %v", err)
			}
			err := p.executable()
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

func TestValidateRejectsUnapprovedPlanBeforeStand(t *testing.T) {
	dir := t.TempDir()
	config := labConfig{
		Version: 1, Name: "vmlab-test", Provider: "virtualbox",
		Topology: "three-vm-ns3-gateway-v1", Workload: "https-file-v1",
		PayloadSHA: strings.Repeat("a", 64),
		Roles: map[string]roleConfig{
			"client":  {Template: "vmlab-client", Snapshot: "11111111-1111-4111-8111-111111111111", CPU: 1, Memory: 512, Port: 2201, Fingerprint: "SHA256:" + strings.Repeat("A", 43)},
			"network": {Template: "vmlab-network", Snapshot: "22222222-2222-4222-8222-222222222222", CPU: 1, Memory: 512, Port: 2202, Fingerprint: "SHA256:" + strings.Repeat("B", 43)},
			"server":  {Template: "vmlab-server", Snapshot: "33333333-3333-4333-8333-333333333333", CPU: 1, Memory: 512, Port: 2203, Fingerprint: "SHA256:" + strings.Repeat("C", 43)},
		},
	}
	plan := ExperimentPlan{Version: 1, Delay: []int{1}, Rate: []int{10}, Loss: []float64{0}, Repeats: 2, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	configPath, planPath := filepath.Join(dir, "lab.json"), filepath.Join(dir, "plan.json")
	for path, value := range map[string]any{configPath: config, planPath: plan} {
		data, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	core, err := New(Options{Root: dir, VBoxExecutable: filepath.Join(dir, "missing-vbox.exe")})
	if err != nil {
		t.Fatal(err)
	}
	_, err = core.Validate(context.Background(), ConfigInput{Config: configPath, Plan: planPath})
	if err == nil || !strings.Contains(err.Error(), "channel_delay_one_way_ms") {
		t.Fatalf("validate must reject an unapproved plan before touching the stand, got %v", err)
	}
}
