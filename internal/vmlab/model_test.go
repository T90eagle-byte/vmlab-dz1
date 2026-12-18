package vmlab

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

func preparedModelFixture(t *testing.T) *automationFixture {
	t.Helper()
	fixture := newAutomationFixture(t)
	if _, err := fixture.core.PrepareClones(context.Background(), fixture.input); err != nil {
		fixture.stop()
		t.Fatal(err)
	}
	t.Cleanup(fixture.stop)
	return fixture
}

func TestModelStatusAcceptsRealBuildInfoFields(t *testing.T) {
	scenario := strings.Repeat("a", 64)
	executable := strings.Repeat("b", 64)
	output := fmt.Sprintf("build_info_begin\nversion=3.44\ncompiler=13.2.1\nsource_sha256=%s\nexecutable_sha256=%s\nsource_on_disk_sha256=%s\ncmake_build_type=release\nbuild_info_end\nsource_sha=%s\nbinary_present=true\nbinary_sha=%s\n",
		scenario, executable, scenario, scenario, executable)
	status := parseModelStatus(output)
	if !status.current(scenario) {
		t.Fatalf("a valid binary was rejected: %+v", status)
	}
	changed := strings.Replace(output, "source_on_disk_sha256="+scenario, "source_on_disk_sha256="+strings.Repeat("c", 64), 1)
	if status := parseModelStatus(changed); status.current(scenario) {
		t.Fatal("a source mismatch must not be reusable")
	}
}

func TestPrepareModelBuildsAndReusesCurrentBinary(t *testing.T) {
	fixture := preparedModelFixture(t)
	ctx := context.Background()
	scenarioSHA, _, err := fileSHA256(fixture.input.ScenarioFile)
	if err != nil {
		t.Fatal(err)
	}
	info, err := fixture.core.PrepareModel(ctx, ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
	if err != nil {
		t.Fatal(err)
	}
	if info.Reused || info.Version != "3.44" || info.BuildType != "release" || info.ScenarioSHA256 != scenarioSHA || info.ExecutableSHA256 == "" || info.BuildID == "" {
		t.Fatalf("unexpected model info: %+v", info)
	}
	if _, err := os.Stat(info.LogPath); err != nil {
		t.Fatalf("model log: %v", err)
	}
	network := fixture.guests["network"]
	network.mu.Lock()
	launch := network.lastLaunch
	fragment := network.buildInfo
	guestBuildID := network.buildID
	network.mu.Unlock()
	for _, required := range []string{
		"sudo -n", "systemd-run",
		"install -o vmlab -g vmlab -m 0644",
		"runuser -u vmlab -- env USER=vmlab LOGNAME=vmlab",
	} {
		if !strings.Contains(launch, required) {
			t.Fatalf("build launch lost %q:\n%s", required, launch)
		}
	}
	if strings.Contains(fragment, "version=") || strings.Contains(fragment, "executable_sha256=") || strings.Contains(fragment, "cmake_build_type=") {
		t.Fatalf("the simulated binary must print only its own build-info fields: %q", fragment)
	}
	if guestBuildID != info.BuildID {
		t.Fatalf("build identity differs: guest %q, host %q", guestBuildID, info.BuildID)
	}
	again, err := fixture.core.PrepareModel(ctx, ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
	if err != nil {
		t.Fatal(err)
	}
	if !again.Reused {
		t.Fatalf("a matching build must be reused: %+v", again)
	}
	if calls := network.buildCount(); calls != 1 {
		t.Fatalf("build calls=%d, want 1", calls)
	}
}

func TestPrepareModelRebuildsStaleBinary(t *testing.T) {
	fixture := preparedModelFixture(t)
	ctx := context.Background()
	network := fixture.guests["network"]
	if _, err := fixture.core.PrepareModel(ctx, ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile}); err != nil {
		t.Fatal(err)
	}
	network.mu.Lock()
	network.buildInfo = "compiler=13.2.1\nsource_sha256=" + strings.Repeat("a", 64)
	network.mu.Unlock()
	info, err := fixture.core.PrepareModel(ctx, ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
	if err != nil {
		t.Fatal(err)
	}
	if info.Reused {
		t.Fatal("a stale binary must be rebuilt")
	}
	if calls := network.buildCount(); calls != 2 {
		t.Fatalf("build calls=%d, want 2", calls)
	}
}

func TestPrepareModelRejectsDamagedTransfer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(*fakeGuest)
	}{
		{"corrupted", func(g *fakeGuest) { g.corrupt = true }},
		{"truncated", func(g *fakeGuest) { g.truncate = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := preparedModelFixture(t)
			tc.damage(fixture.guests["network"])
			_, err := fixture.core.PrepareModel(context.Background(), ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
			if err == nil || !strings.Contains(err.Error(), "do not match") {
				t.Fatalf("damaged transfer must be rejected, got %v", err)
			}
			if calls := fixture.guests["network"].buildCount(); calls != 0 {
				t.Fatalf("the build must not start, calls=%d", calls)
			}
		})
	}
}

func TestPrepareModelReportsBuildFailure(t *testing.T) {
	fixture := preparedModelFixture(t)
	fixture.guests["network"].buildFailed = true
	_, err := fixture.core.PrepareModel(context.Background(), ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
	if err == nil || !strings.Contains(err.Error(), "ns-3 build failed") {
		t.Fatalf("a failed build must be reported, got %v", err)
	}
}

func TestPrepareModelBlocksWhilePreviousBuildRuns(t *testing.T) {
	fixture := preparedModelFixture(t)
	fixture.core.modelBuild = 300 * time.Millisecond
	fixture.core.modelWait = 250 * time.Millisecond
	network := fixture.guests["network"]
	network.mu.Lock()
	network.buildDelay = 2 * time.Second
	network.mu.Unlock()
	input := ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile}
	if _, err := fixture.core.PrepareModel(context.Background(), input); err == nil || !strings.Contains(err.Error(), "not confirmed finished") {
		t.Fatalf("a hanging build must be reported, got %v", err)
	}
	if _, err := fixture.core.PrepareModel(context.Background(), input); err == nil || !strings.Contains(err.Error(), "still running") {
		t.Fatalf("the next prepare must wait for the active build, got %v", err)
	}
	waitForGuestBuild(t, network, 6*time.Second)
	info, err := fixture.core.PrepareModel(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Reused {
		t.Fatalf("the completed build must be reused: %+v", info)
	}
	if calls := network.buildCount(); calls != 1 {
		t.Fatalf("build calls=%d, want 1", calls)
	}
}

func TestPrepareModelBlocksOnUnknownPreviousState(t *testing.T) {
	fixture := preparedModelFixture(t)
	network := fixture.guests["network"]
	for _, unit := range []struct {
		name   string
		loaded bool
	}{{"inactive", true}, {"collected", false}} {
		t.Run(unit.name, func(t *testing.T) {
			network.mu.Lock()
			network.unitLoaded = unit.loaded
			network.unitActive = false
			network.buildID = "stale-build"
			network.buildExit = ""
			network.mu.Unlock()
			_, err := fixture.core.PrepareModel(context.Background(), ModelInput{Project: fixture.cfg.Name, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile})
			if err == nil || !strings.Contains(err.Error(), "cannot confirm completion") {
				t.Fatalf("a missing completion marker must stop preparation, got %v", err)
			}
			if calls := network.buildCount(); calls != 0 {
				t.Fatalf("the build must not start, calls=%d", calls)
			}
			for _, command := range network.commandList() {
				if strings.Contains(command, "cat >") {
					t.Fatal("sources were uploaded before the previous build was confirmed finished")
				}
			}
		})
	}
}

func waitForGuestBuild(t *testing.T, guest *fakeGuest, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		guest.mu.Lock()
		exit := guest.buildExit
		guest.mu.Unlock()
		if exit != "" {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("the simulated build did not finish")
}
