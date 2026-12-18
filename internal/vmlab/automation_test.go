package vmlab

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func environmentInput(t *testing.T, cfg labConfig) EnvironmentInput {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "build-model.sh")
	scenario := filepath.Join(dir, "vmlab-gateway.cc")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scenario, []byte("int main() { return 0; }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(dir, "vmlab_ed25519")
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(block), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("VMLAB_SSH_KEY", key)
	return EnvironmentInput{Config: writeConfig(t, cfg), BuildScript: script, ScenarioFile: scenario}
}

func TestEnvironmentKeepsFreeConfiguredPorts(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	core := coreWithFake(t, root, box)
	status, err := core.CheckEnvironment(context.Background(), environmentInput(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]int{"client": 2201, "network": 2202, "server": 2203} {
		if status.Ports[role] != want {
			t.Fatalf("%s port=%d", role, status.Ports[role])
		}
	}
	if len(status.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", status.Warnings)
	}
}

func TestEnvironmentAvoidsLocalListenerAndPoweredOffNAT(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	// A foreign powered-off VM holds 2201 in its NAT rules.
	box.info["99999999-9999-4999-8999-999999999999"] = map[string]string{
		"name": "other", "UUID": "99999999-9999-4999-8999-999999999999", "groups": "/",
		"VMState": "poweroff", "Forwarding(0)": "x,tcp,127.0.0.1,2201,,22",
	}
	box.registered = append(box.registered, "other 99999999-9999-4999-8999-999999999999")
	listener, err := net.Listen("tcp4", "127.0.0.1:2202")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	core := coreWithFake(t, root, box)
	status, err := core.CheckEnvironment(context.Background(), environmentInput(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	if status.Ports["client"] <= 2201 || status.Ports["network"] <= 2202 {
		t.Fatalf("busy ports were reused: %v", status.Ports)
	}
	seen := map[int]bool{}
	for _, port := range status.Ports {
		if seen[port] {
			t.Fatalf("duplicate port %d", port)
		}
		seen[port] = true
	}
	if len(status.Warnings) != 3 {
		t.Fatalf("expected three selection warnings, got %v", status.Warnings)
	}
}

func TestEnvironmentKeepsRecordedProjectPorts(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	addTemplates(box, cfg)
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	input := environmentInput(t, cfg)
	status, err := core.CheckEnvironment(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if !status.ExistingProject || status.Ports["client"] != 2201 || status.Ports["server"] != 2203 {
		t.Fatalf("recorded ports were not kept: %+v", status)
	}
}

func TestEnvironmentRejectsForeignConflictForExistingProject(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	addTemplates(box, cfg)
	listener, err := net.Listen("tcp4", "127.0.0.1:2201")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	input := environmentInput(t, cfg)
	_, err = core.CheckEnvironment(context.Background(), input)
	if err == nil || !strings.Contains(err.Error(), "occupied") {
		t.Fatalf("a foreign owner must be reported, got %v", err)
	}
}

func TestEnvironmentRejectsExhaustedPortRange(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	client := cfg.Roles["client"]
	client.Port = 65535
	cfg.Roles["client"] = client
	box := newFakeVBox()
	addTemplates(box, cfg)
	box.info["99999999-9999-4999-8999-999999999999"] = map[string]string{
		"name": "other", "UUID": "99999999-9999-4999-8999-999999999999", "groups": "/",
		"VMState": "poweroff", "Forwarding(0)": "x,tcp,127.0.0.1,65535,,22",
	}
	box.registered = append(box.registered, "other 99999999-9999-4999-8999-999999999999")
	core := coreWithFake(t, root, box)
	input := environmentInput(t, cfg)
	_, err := core.CheckEnvironment(context.Background(), input)
	if err == nil || !strings.Contains(err.Error(), "no free SSH port") {
		t.Fatalf("expected range exhaustion, got %v", err)
	}
}

func TestEnvironmentDoesNotChangeSourceConfiguration(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	listener, err := net.Listen("tcp4", "127.0.0.1:2201")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	core := coreWithFake(t, root, box)
	input := environmentInput(t, cfg)
	before, err := os.ReadFile(input.Config)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.CheckEnvironment(context.Background(), input); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(input.Config)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatal("the user configuration file was modified")
	}
	var stored labConfig
	if err := json.Unmarshal(after, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Roles["client"].Port != 2201 {
		t.Fatalf("source port changed to %d", stored.Roles["client"].Port)
	}
}

func TestEnvironmentRejectsUnreadableInventory(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	box.registered = append(box.registered, "orphan 88888888-8888-4888-8888-888888888888")
	core := coreWithFake(t, root, box)
	input := environmentInput(t, cfg)
	if _, err := core.CheckEnvironment(context.Background(), input); err == nil {
		t.Fatal("an incomplete inventory must not be treated as free ports")
	}
}

func TestEnvironmentRejectsModifiedProjectConfiguration(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	addTemplates(box, cfg)
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	changed := cfg
	changed.Roles = map[string]roleConfig{}
	for role, value := range cfg.Roles {
		changed.Roles[role] = value
	}
	client := changed.Roles["client"]
	client.Memory = 1024
	changed.Roles["client"] = client
	core := coreWithFake(t, root, box)
	input := environmentInput(t, changed)
	_, err := core.CheckEnvironment(context.Background(), input)
	if err == nil || !strings.Contains(err.Error(), "differs from the recorded project") {
		t.Fatalf("a changed project configuration must be rejected, got %v", err)
	}
}

func TestEnvironmentRejectsForwardForAnyGuestPort(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	uid := "99999999-9999-4999-8999-999999999999"
	box.info[uid] = map[string]string{"name": "other", "UUID": uid, "VMState": "poweroff",
		"Forwarding(0)": "web,tcp,127.0.0.1,2201,,443"}
	box.registered = append(box.registered, "other "+uid)
	core := coreWithFake(t, root, box)
	status, err := core.CheckEnvironment(context.Background(), environmentInput(t, cfg))
	if err != nil {
		t.Fatal(err)
	}
	if status.Ports["client"] == 2201 {
		t.Fatalf("a host port forwarded to port 443 must stay reserved: %v", status.Ports)
	}
}

func TestEnvironmentReportsDuplicateForwardOwners(t *testing.T) {
	vmlabTshark(t)
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	addTemplates(box, cfg)
	uid := "99999999-9999-4999-8999-999999999999"
	box.info[uid] = map[string]string{"name": "other", "UUID": uid, "VMState": "poweroff",
		"Forwarding(0)": "web,tcp,127.0.0.1,2201,,443"}
	box.registered = append(box.registered, "other "+uid)
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	_, err := core.CheckEnvironment(context.Background(), environmentInput(t, cfg))
	if err == nil || !strings.Contains(err.Error(), "occupied by") {
		t.Fatalf("a duplicate host port with a foreign owner must be reported, got %v", err)
	}
}
