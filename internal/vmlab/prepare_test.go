package vmlab

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPrepareClonesDeploysAndWaitsForSSH(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	ctx := context.Background()
	fixture.guests["client"].readyAt = time.Now().Add(1500 * time.Millisecond)
	fixture.guests["server"].rejectFirst = 1
	result, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err != nil {
		t.Fatal(err)
	}
	if result.Project != fixture.cfg.Name || len(result.Machines) != 3 || len(result.Guests) != 3 {
		t.Fatalf("unexpected result: %+v", result)
	}
	for _, guest := range result.Guests {
		if guest.SSH != "ready" || guest.SSHPort != fixture.cfg.Roles[guest.Role].Port {
			t.Fatalf("guest not ready: %+v", guest)
		}
		if guest.Hostname != fixture.guests[guest.Role].hostname {
			t.Fatalf("hostname=%q", guest.Hostname)
		}
	}
	if calls := fixture.box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("clonevm calls: %v", calls)
	}
}

func TestPrepareClonesReusesExistingProject(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	ctx := context.Background()
	first, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err != nil {
		t.Fatal(err)
	}
	second, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err != nil {
		t.Fatal(err)
	}
	if calls := fixture.box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("repeated prepare cloned again: %v", calls)
	}
	for index, machine := range first.Machines {
		if second.Machines[index].UUID != machine.UUID || second.Machines[index].Name != machine.Name {
			t.Fatalf("machine identity changed: %+v -> %+v", machine, second.Machines[index])
		}
	}
}

func TestPrepareClonesTimesOut(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.core.sshReady = 600 * time.Millisecond
	skip := fixture.box.onStart
	fixture.box.onStart = func(uuid string, info map[string]string) {
		if info["name"] == fixture.cfg.Name+"-server" {
			return
		}
		skip(uuid, info)
	}
	ctx := context.Background()
	_, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err == nil || !strings.Contains(err.Error(), "did not become ready") {
		t.Fatalf("expected a readiness timeout, got %v", err)
	}
}

func TestPrepareClonesRejectsWrongFingerprint(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	cfg := fixture.cfg
	cfg.Roles = map[string]roleConfig{}
	for role, value := range fixture.cfg.Roles {
		cfg.Roles[role] = value
	}
	client := cfg.Roles["client"]
	client.Fingerprint = "SHA256:" + strings.Repeat("A", 43)
	cfg.Roles["client"] = client
	fixture.input.Config = writeConfig(t, cfg)
	_, err := fixture.core.PrepareClones(context.Background(), fixture.input)
	if err == nil || !strings.Contains(err.Error(), "trusted template fingerprint") {
		t.Fatalf("a wrong host key must stop preparation, got %v", err)
	}
}

func TestPrepareClonesStopsOnCancellation(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.box.onStart = func(string, map[string]string) {}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	_, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
}

func TestPrepareClonesStopsOnPermanentSudoError(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.guests["network"].sudoFailed = true
	_, err := fixture.core.PrepareClones(context.Background(), fixture.input)
	if err == nil || !strings.Contains(err.Error(), "sudo") {
		t.Fatalf("a permanent sudo failure must stop preparation, got %v", err)
	}
}

func TestPrepareClonesRejectsChangedTopology(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	ctx := context.Background()
	result, err := fixture.core.PrepareClones(ctx, fixture.input)
	if err != nil {
		t.Fatal(err)
	}
	network := result.Machines[1]
	info := fixture.box.info[network.UUID]
	info["intnet2"], info["intnet3"] = info["intnet3"], info["intnet2"]
	_, err = fixture.core.PrepareClones(ctx, fixture.input)
	if err == nil || !strings.Contains(err.Error(), "intnet2") {
		t.Fatalf("changed topology must be rejected, got %v", err)
	}
}
