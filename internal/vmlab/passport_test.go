package vmlab

import (
	"strings"
	"testing"
)

func TestNS3BuildSourceFingerprint(t *testing.T) {
	scenario := strings.Repeat("a", 64)
	executable := strings.Repeat("b", 64)
	observedOutput := "version=3.44\ncompiler=13.2.1 (ALT)\ncmake_build_type=Release\n" +
		"source_sha256=" + scenario + "\nexecutable_sha256=" + executable + "\n"
	build, err := parseNS3Build(observedOutput + "source_on_disk_sha256=" + scenario + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if build.ScenarioSHA256 != scenario || build.ExecutableSHA256 != executable || build.Compiler != "13.2.1 (ALT)" {
		t.Fatalf("unexpected build metadata: %+v", build)
	}
	if _, err := parseNS3Build(observedOutput + "source_on_disk_sha256=" + strings.Repeat("c", 64) + "\n"); err == nil {
		t.Fatal("a scenario changed since compilation must be rejected")
	}
	if _, err := parseNS3Build(strings.Replace(observedOutput, scenario, "unknown", 1)); err == nil {
		t.Fatal("an executable without an embedded fingerprint must be rejected")
	}
}
