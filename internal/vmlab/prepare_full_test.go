package vmlab

import (
	"context"
	"os"
	"strings"
	"testing"
)

func runPrepare(t *testing.T, fixture *automationFixture) PrepareResult {
	t.Helper()
	result, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestPrepareCompletesStandAndWorkload(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	result := runPrepare(t, fixture)
	if result.Project != fixture.cfg.Name || len(result.Machines) != 3 || len(result.Ports) != 3 {
		t.Fatalf("unexpected prepare result: %+v", result)
	}
	if result.Model.Version != "3.44" || result.Model.BuildType != "release" || result.Model.ScenarioSHA256 == "" || result.Model.ExecutableSHA256 == "" {
		t.Fatalf("model was not verified: %+v", result.Model)
	}
	if !result.CA.Match || result.CA.ClientSHA256 == "" || result.CA.ClientSHA256 != result.CA.ServerSHA256 {
		t.Fatalf("CA was not verified: %+v", result.CA)
	}
	if !result.Payload.Match || result.Payload.Size != int64(payloadSize) || result.Payload.SHA256 != fixture.cfg.PayloadSHA {
		t.Fatalf("payload was not verified: %+v", result.Payload)
	}
	log, err := os.ReadFile(result.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), "model:") || !strings.Contains(string(log), "ca=") {
		t.Fatalf("prepare log is incomplete:\n%s", log)
	}
	if calls := fixture.box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("clonevm calls: %v", calls)
	}
}

func TestPrepareRejectsUnsyncedNetworkClock(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.guests["network"].clockFailed = true
	_, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err == nil || !strings.Contains(err.Error(), "chronyc tracking") {
		t.Fatalf("expected a Network clock error, got %v", err)
	}
}

func TestPrepareReusesClonesAndModel(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	first := runPrepare(t, fixture)
	second := runPrepare(t, fixture)
	if calls := fixture.box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("repeated prepare cloned again: %v", calls)
	}
	if fixture.guests["network"].buildCount() != 1 {
		t.Fatalf("the model was rebuilt: %d", fixture.guests["network"].buildCount())
	}
	for index := range first.Machines {
		if second.Machines[index].UUID != first.Machines[index].UUID {
			t.Fatalf("UUID changed on repeat: %+v -> %+v", first.Machines[index], second.Machines[index])
		}
	}
}

func TestPrepareRejectsCAMismatch(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.guests["server"].put("/home/vmlab/vmlab-stage1/https/CA.pem", []byte("another authority"))
	_, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err == nil || !strings.Contains(err.Error(), "CA certificates differ") {
		t.Fatalf("a CA mismatch must stop preparation, got %v", err)
	}
}

func TestPrepareRejectsMissingCA(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.guests["client"].mu.Lock()
	delete(fixture.guests["client"].files, "/home/vmlab/vmlab-stage1/CA.pem")
	fixture.guests["client"].mu.Unlock()
	_, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err == nil || !strings.Contains(err.Error(), "missing on Client") {
		t.Fatalf("a missing CA must be reported, got %v", err)
	}
}

func TestPrepareRejectsWrongPayload(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*automationFixture) []byte
		want   string
	}{
		{"wrong size", func(f *automationFixture) []byte { return f.payload[:100] }, "size is 100 bytes"},
		{"wrong hash", func(f *automationFixture) []byte {
			copied := append([]byte(nil), f.payload...)
			copied[0] ^= 0xff
			return copied
		}, "SHA-256 is"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newAutomationFixture(t)
			defer fixture.stop()
			fixture.guests["server"].put("/home/vmlab/vmlab-stage1/https/www/payload.bin", tc.mutate(fixture))
			_, err := fixture.core.Prepare(context.Background(), PrepareInput{
				Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("bad payload must be rejected with %q, got %v", tc.want, err)
			}
		})
	}
}

func TestPrepareStopsAfterModelFailure(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	fixture.guests["network"].buildFailed = true
	_, err := fixture.core.Prepare(context.Background(), PrepareInput{
		Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile,
	})
	if err == nil || !strings.Contains(err.Error(), "model:") {
		t.Fatalf("a model failure must stop preparation, got %v", err)
	}
	if fixture.guests["network"].buildCount() != 1 {
		t.Fatal("the model build was not attempted")
	}
}

func TestPrepareKeepsPreviousFailureDiagnostics(t *testing.T) {
	fixture := newAutomationFixture(t)
	defer fixture.stop()
	input := PrepareInput{Config: fixture.input.Config, BuildScript: fixture.input.BuildScript, ScenarioFile: fixture.input.ScenarioFile}
	fixture.guests["network"].buildFailed = true
	first, err := fixture.core.Prepare(context.Background(), input)
	if err == nil {
		t.Fatal("the failing build must stop preparation")
	}
	firstLog, err := os.ReadFile(first.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	fixture.guests["network"].mu.Lock()
	fixture.guests["network"].buildFailed = false
	fixture.guests["network"].mu.Unlock()
	second, err := fixture.core.Prepare(context.Background(), input)
	if err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(second.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(firstLog), "build failed") || !strings.Contains(string(log), "build failed") {
		t.Fatalf("the failed build diagnostics were lost:\n%s", log)
	}
	if !strings.Contains(string(log), "model: built") {
		t.Fatalf("the successful build is not in the appended log:\n%s", log)
	}
	if len(log) <= len(firstLog) {
		t.Fatal("the previous preparation log was overwritten")
	}
}
