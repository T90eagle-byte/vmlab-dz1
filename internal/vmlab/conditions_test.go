package vmlab

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCollectConditionsReadsSavedPassport(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"passport/windows.txt":       "Microsoft Windows [Version 10.0.26300.10251]",
		"passport/virtualbox.txt":    "7.2.6r172322\n",
		"passport/tshark.txt":        "TShark (Wireshark) 4.6.10 (v4.6.10).\n",
		"passport/client-guest.txt":  "PRETTY_NAME=\"ALT Server 11.1\"\n$ uname -r\n6.12.74-6.12-alt1\n$ curl --version\ncurl 8.19.0 (x86_64)\n",
		"passport/server-guest.txt":  "PRETTY_NAME=\"ALT Server 11.1\"\n$ uname -r\n6.12.74-6.12-alt1\n$ /usr/sbin/nginx -v\nnginx version: nginx/1.26.1\n",
		"passport/network-guest.txt": "PRETTY_NAME=\"ALT Server 11.1\"\n$ uname -r\n6.12.74-6.12-alt1\n3: enp0s8: <BROADCAST,MULTICAST,PROMISC,UP,LOWER_UP> mtu 1500 qdisc fq_codel\n    link/ether 08:00:27:01:3a:c9 brd ff:ff:ff:ff:ff:ff\n4: enp0s9: <BROADCAST,MULTICAST,PROMISC,UP,LOWER_UP> mtu 1500 qdisc fq_codel\n    link/ether 08:00:27:4a:fa:f8 brd ff:ff:ff:ff:ff:ff\nrx-checksumming: off\ntcp-segmentation-offload: off\ntcpdump version 4.99.4\n",
		"passport/capture.txt":       "tcpdump -i enp0s8 -s 0 -w left.pcap 'tcp port 443'\nBuffer: libpcap default (no -B argument).\n",
	}
	for name, data := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	conditions := map[string]string{"delay_ms": "0", "rate_bps": "10000000"}
	collectConditions(dir, conditions)
	for field, want := range map[string]string{
		"windows": "10.0.26300.10251", "virtualbox": "7.2.6r172322",
		"client_os": "ALT Server 11.1", "network_kernel": "6.12.74-6.12-alt1",
		"curl_version": "8.19.0", "nginx_version": "1.26.1", "tcpdump_version": "4.99.4",
	} {
		if conditions[field] != want {
			t.Errorf("%s=%q, want %q", field, conditions[field], want)
		}
	}
	if !strings.Contains(conditions["interface_enp0s8"], "mac=08:00:27:01:3a:c9") ||
		!strings.Contains(conditions["interface_enp0s8"], "mtu=1500") {
		t.Fatalf("interface evidence: %q", conditions["interface_enp0s8"])
	}
	if !strings.Contains(conditions["offload"], "rx-checksumming=off") {
		t.Fatalf("offload evidence: %q", conditions["offload"])
	}
	if conditions["delay_ms"] != "0" || conditions["rate_bps"] != "10000000" {
		t.Fatal("model conditions were lost")
	}
}

func TestProfileDistinguishesSameMissingAndHeterogeneous(t *testing.T) {
	runs := []RunResult{
		{Attempt: "a", Conditions: map[string]string{"delay_ms": "0", "windows": "10.0.1"}},
		{Attempt: "b", Conditions: map[string]string{"delay_ms": "0"}},
	}
	profile := profileMap(buildProfile(runs))
	if field := profile["delay_ms"]; field.State != conditionSame {
		t.Fatalf("delay_ms state=%s", field.State)
	}
	if field := profile["windows"]; field.State != conditionHeterogeneous {
		t.Fatalf("a value known for only one attempt is not a confirmed match: %s", field.State)
	}
	if field := profile["nginx_version"]; field.State != conditionMissing {
		t.Fatalf("an absent field must be missing, got %s", field.State)
	}
	runs[1].Conditions["windows"] = "10.0.2"
	profile = profileMap(buildProfile(runs))
	if field := profile["windows"]; field.State != conditionHeterogeneous {
		t.Fatalf("windows state=%s", field.State)
	}
}

func conditionsFor(delay string) map[string]string {
	conditions := map[string]string{}
	for _, field := range conditionFields {
		if field != "warmup" {
			conditions[field] = "fixed-" + field
		}
	}
	conditions["delay_ms"] = delay
	conditions["warmup_verified"] = "yes"
	return conditions
}

func TestCompareConditionsNeverClaimsUnknownOrSingleCause(t *testing.T) {
	leftRuns := []RunResult{{Attempt: "a", Conditions: conditionsFor("0")}}
	rightRuns := []RunResult{{Attempt: "b", Conditions: conditionsFor("25")}}
	left := withWarmup(buildProfile(leftRuns), leftRuns)
	right := withWarmup(buildProfile(rightRuns), rightRuns)
	verdict := conditionsVerdict(compareConditions(left, right))
	if verdict != "различается только delay_ms" {
		t.Fatalf("verdict=%q", verdict)
	}
	// A field that both series lack must not be treated as equal evidence.
	rightRuns = []RunResult{{Attempt: "b", Conditions: conditionsFor("25")}}
	delete(rightRuns[0].Conditions, "nginx_version")
	right = withWarmup(buildProfile(rightRuns), rightRuns)
	verdict = conditionsVerdict(compareConditions(left, right))
	if strings.Contains(verdict, "только delay_ms") {
		t.Fatalf("a missing parameter was ignored: %q", verdict)
	}
	if !strings.Contains(verdict, "нет сведений") {
		t.Fatalf("missing evidence must be reported: %q", verdict)
	}
	// A heterogeneous series cannot confirm any comparison of that field.
	rightRuns[0].Conditions["delay_ms"] = "0"
	rightRuns = append(rightRuns, RunResult{Attempt: "c", Conditions: conditionsFor("25")})
	right = withWarmup(buildProfile(rightRuns), rightRuns)
	comparisons := compareConditions(left, right)
	found := false
	for _, comparison := range comparisons {
		if comparison.Field == "delay_ms" && comparison.Verdict == verdictHeterogeneous {
			found = true
		}
	}
	if !found {
		t.Fatal("heterogeneous delay was not reported as such")
	}
}

func TestWarmupConditionsDoNotInventEvidence(t *testing.T) {
	for _, tc := range []struct {
		name                              string
		required, verified, fileSeen      bool
		state, requiredWord, verifiedWord string
	}{
		{"required and verified", true, true, true, "verified", "yes", "yes"},
		{"required with collected file", true, false, true, "missing", "yes", "no"},
		{"required without evidence", true, false, false, "missing", "yes", "no"},
		{"later repeat without warmup", false, false, false, "", "no", "no"},
		{"resumed warmup", true, true, false, "missing", "yes", "no"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, requiredWord, verifiedWord := warmupConditions(tc.required, tc.verified, tc.fileSeen)
			if state != tc.state || requiredWord != tc.requiredWord || verifiedWord != tc.verifiedWord {
				t.Fatalf("got (%q,%q,%q)", state, requiredWord, verifiedWord)
			}
		})
	}
}

func validRTTPath(t *testing.T) string {
	t.Helper()
	var data strings.Builder
	data.WriteString("pair,delay_ms,reply_order,icmp_seq,rtt_ms\n")
	for index := 0; index < 10; index++ {
		fmt.Fprintf(&data, "1,0,%d,%d,%.3f\n", index+1, index+1, 1.0+float64(index))
	}
	for index := 0; index < 10; index++ {
		fmt.Fprintf(&data, "1,25,%d,%d,%.3f\n", index+1, index+1, 51.0+float64(index))
	}
	path := filepath.Join(t.TempDir(), "acceptance.csv")
	if err := os.WriteFile(path, []byte(data.String()), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReportStoresProfileAndRTTProvenance(t *testing.T) {
	t.Chdir(t.TempDir())
	ctx := context.Background()
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cfg := inventoryConfig()
	s, err := openProject(ctx, root, cfg.Name, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.saveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	plan := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	series, err := s.createSeries(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	s.close()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	result, err := core.Report(ctx, cfg.Name, series, validRTTPath(t))
	if err != nil {
		t.Fatal(err)
	}
	var snapshot SeriesSnapshot
	data, err := os.ReadFile(filepath.Join(result.Path, "snapshot.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.RTTValues == nil || !strings.Contains(snapshot.RTTValues.Provenance, "не подтверждено") {
		t.Fatalf("RTT provenance was not recorded: %+v", snapshot.RTTValues)
	}
	if len(snapshot.Profile) != len(conditionFields) {
		t.Fatalf("profile fields=%d", len(snapshot.Profile))
	}
	for _, field := range snapshot.Profile {
		if field.State != conditionMissing {
			t.Fatalf("an empty series must have no confirmed conditions: %s=%s", field.Name, field.State)
		}
	}
	html, err := os.ReadFile(filepath.Join(result.Path, "report.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(html), "не подтверждено") {
		t.Fatal("the report does not disclose the RTT provenance limitation")
	}
	if _, err := os.Stat(filepath.Join(result.Path, "conditions.csv")); err != nil {
		t.Fatal(err)
	}
}

func TestCompareReportsIsDeterministicAndCautious(t *testing.T) {
	root := t.TempDir()
	plan := ExperimentPlan{Version: 1, Delay: []int{0}, Rate: []int{10}, Loss: []float64{0}, Repeats: 1, Seed: 100, Timeout: 120, Parallelism: 1, Quality: "validated-local-v1"}
	base := savedReport{
		SeriesSnapshot: SeriesSnapshot{Version: 2, ID: "10000000-0000-4000-8000-000000000001", Series: "a", Plan: plan,
			Runs: []RunResult{{Repeat: 1, Run: "run-a", Attempt: "attempt-a", Conditions: conditionsFor("0"), Metrics: Measurements{Time: 8, Goodput: 9}}}},
		digest: strings.Repeat("a", 64), project: "vmlab-test", root: root,
	}
	candidate := savedReport{
		SeriesSnapshot: SeriesSnapshot{Version: 2, ID: "20000000-0000-4000-8000-000000000002", Series: "b", Plan: plan,
			Runs: []RunResult{{Repeat: 1, Run: "run-b", Attempt: "attempt-b", Conditions: conditionsFor("25"), Metrics: Measurements{Time: 9, Goodput: 8}}}},
		digest: strings.Repeat("b", 64), project: "vmlab-test", root: root,
	}
	base.Profile, candidate.Profile = withWarmup(buildProfile(base.Runs), base.Runs), withWarmup(buildProfile(candidate.Runs), candidate.Runs)
	first, err := compareReports(base, candidate)
	if err != nil {
		t.Fatal(err)
	}
	firstCSV, err := os.ReadFile(filepath.Join(first.Path, "compare.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(firstCSV), "различается только delay_ms") {
		t.Fatalf("comparison did not identify the single confirmed difference:\n%s", firstCSV)
	}
	second, err := compareReports(base, candidate)
	if err != nil {
		t.Fatal(err)
	}
	secondCSV, err := os.ReadFile(filepath.Join(second.Path, "compare.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if string(firstCSV) != string(secondCSV) {
		t.Fatal("repeated comparison changed its content")
	}
	// Removing one parameter from both snapshots must stop the single-cause claim.
	candidate.Runs[0].Conditions = map[string]string{}
	for field, value := range conditionsFor("25") {
		if field != "nginx_version" {
			candidate.Runs[0].Conditions[field] = value
		}
	}
	candidate.Profile = withWarmup(buildProfile(candidate.Runs), candidate.Runs)
	third, err := compareReports(base, candidate)
	if err != nil {
		t.Fatal(err)
	}
	thirdCSV, err := os.ReadFile(filepath.Join(third.Path, "compare.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(thirdCSV), "различается только") {
		t.Fatalf("a missing parameter must prevent the single-cause claim:\n%s", thirdCSV)
	}
}
