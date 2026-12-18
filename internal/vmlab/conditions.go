package vmlab

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// Condition states describe how a comparable field looks inside one series and
// between two series.
const (
	conditionSame          = "same"
	conditionDifferent     = "different"
	conditionMissing       = "missing"
	conditionHeterogeneous = "heterogeneous"
)

// ConditionField is one comparable condition of a series. Values contains the
// distinct observed values of the accepted attempts; more than one value means
// the series itself is heterogeneous.
type ConditionField struct {
	Name   string   `json:"name"`
	State  string   `json:"state"`
	Values []string `json:"values,omitempty"`
}

// conditionFields fixes the order and the set of compared observations. They
// come from the saved passport, the manifest and the actual model conditions;
// dynamic values such as ephemeral TCP ports are deliberately excluded.
var conditionFields = []string{
	"windows", "virtualbox", "tshark",
	"ns3_version", "ns3_compiler", "ns3_build_type", "ns3_scenario_sha256", "ns3_executable_sha256",
	"client_os", "client_kernel", "network_os", "network_kernel", "server_os", "server_kernel",
	"curl_version", "nginx_version", "tcpdump_version",
	"interface_enp0s8", "interface_enp0s9", "offload", "capture", "capture_buffer", "client_nic2", "network_nic2", "network_nic3", "server_nic2",
	"delay_ms", "rate_bps", "loss_percent", "queue_packets", "fd_queue_packets",
	"hard_limit_ms", "scheduler", "simulator", "synchronization", "seed",
	"payload_sha256", "quality_profile", "warmup",
}

var (
	windowsVersionRE = regexp.MustCompile(`Version ([0-9][0-9.]*)`)
	prettyNameRE     = regexp.MustCompile(`PRETTY_NAME="([^"]+)"`)
	kernelRE         = regexp.MustCompile(`(?m)^\$ uname -r\r?\n(\S+)`)
	curlVersionRE    = regexp.MustCompile(`(?m)^curl ([0-9][^\s]*)`)
	nginxVersionRE   = regexp.MustCompile(`nginx/([0-9][0-9.]*)`)
	tcpdumpRE        = regexp.MustCompile(`tcpdump version ([0-9][^\s,]*)`)
	interfaceRE      = regexp.MustCompile(`(?ms)^\d+: (enp0s8|enp0s9): <([^>]*)> mtu (\d+)[^\n]*\n\s+link/ether ([0-9a-f:]{17})`)
	offloadRE        = regexp.MustCompile(`(?m)^([a-z0-9-]+): (on|off|\[fixed\])$`)
)

func firstGroup(re *regexp.Regexp, text string) string {
	if match := re.FindStringSubmatch(text); len(match) > 1 {
		return strings.TrimSpace(match[1])
	}
	return ""
}

func readText(dir, rel string) string {
	data, err := os.ReadFile(filepath.Clean(filepath.Join(dir, filepath.FromSlash(rel))))
	if err != nil {
		return ""
	}
	return string(data)
}

// collectConditions reads the comparable evidence of one published attempt and
// merges it into the attempt conditions map.
func collectConditions(dir string, attempt map[string]string) {
	read := func(role string) string { return readText(dir, "passport/"+role+"-guest.txt") }
	if windows := strings.TrimSpace(readText(dir, "passport/windows.txt")); windows != "" {
		if version := firstGroup(windowsVersionRE, windows); version != "" {
			attempt["windows"] = version
		} else {
			attempt["windows"] = windows
		}
	}
	if box := strings.TrimSpace(readText(dir, "passport/virtualbox.txt")); box != "" {
		attempt["virtualbox"] = box
	}
	if shark := strings.TrimSpace(readText(dir, "passport/tshark.txt")); shark != "" {
		attempt["tshark"] = strings.SplitN(shark, "\n", 2)[0]
	}
	for _, role := range roles {
		text := read(role)
		if text == "" {
			continue
		}
		box := properties(readText(dir, "passport/"+role+"-virtualbox.txt"))
		for _, slot := range []string{"2", "3"} {
			if slot == "3" && role != "network" {
				continue
			}
			mac := box["macaddress"+slot]
			net := box["intnet"+slot]
			if mac == "" || net == "" || box["nic"+slot] != "intnet" {
				continue
			}
			for _, match := range interfaceRE.FindAllStringSubmatch(text, -1) {
				if strings.EqualFold(strings.ReplaceAll(match[4], ":", ""), mac) {
					attempt[role+"_nic"+slot] = net + " " + match[1] + " mtu=" + match[3] + " mac=" + mac
				}
			}
		}
		if osName := firstGroup(prettyNameRE, text); osName != "" {
			attempt[role+"_os"] = osName
		}
		if kernel := firstGroup(kernelRE, text); kernel != "" {
			attempt[role+"_kernel"] = kernel
		}
	}
	if text := read("client"); text != "" {
		if version := firstGroup(curlVersionRE, text); version != "" {
			attempt["curl_version"] = version
		}
	}
	if text := read("server"); text != "" {
		if version := firstGroup(nginxVersionRE, text); version != "" {
			attempt["nginx_version"] = version
		}
	}
	network := read("network")
	if network != "" {
		if version := firstGroup(tcpdumpRE, network); version != "" {
			attempt["tcpdump_version"] = version
		}
		for _, match := range interfaceRE.FindAllStringSubmatch(network, -1) {
			attempt["interface_"+match[1]] = match[2] + " mtu=" + match[3] + " mac=" + match[4]
		}
		var features []string
		for _, match := range offloadRE.FindAllStringSubmatch(network, -1) {
			features = append(features, match[1]+"="+match[2])
		}
		if len(features) > 0 {
			attempt["offload"] = strings.Join(features, "; ")
		}
	}
	if capture := strings.TrimSpace(readText(dir, "passport/capture.txt")); capture != "" {
		for _, line := range strings.Split(capture, "\n") {
			if v, ok := strings.CutPrefix(line, "Buffer:"); ok {
				attempt["capture_buffer"] = strings.TrimSpace(v)
			}
		}
		attempt["capture"] = strings.Join(strings.Fields(capture), " ")
	}
}

// buildProfile summarizes the accepted attempts of one series. A value that is
// absent everywhere is missing; two distinct values mean the series itself is
// not homogeneous.
func buildProfile(runs []RunResult) []ConditionField {
	values := make(map[string]map[string]bool)
	counts := make(map[string]int)
	for _, field := range conditionFields {
		values[field] = make(map[string]bool)
	}
	attempts := 0
	for _, run := range runs {
		if run.Attempt == "" {
			continue
		}
		attempts++
		for _, field := range conditionFields {
			if field == "warmup" {
				continue
			}
			if value := strings.TrimSpace(run.Conditions[field]); value != "" {
				values[field][value] = true
				counts[field]++
			}
		}
	}
	profile := make([]ConditionField, 0, len(conditionFields))
	for _, field := range conditionFields {
		fieldValues := make([]string, 0, len(values[field]))
		for value := range values[field] {
			fieldValues = append(fieldValues, value)
		}
		sort.Strings(fieldValues)
		state := conditionSame
		switch {
		case len(fieldValues) == 0:
			state = conditionMissing
		case counts[field] != attempts || len(fieldValues) > 1:
			state = conditionHeterogeneous
		default:
			state = conditionSame
		}
		profile = append(profile, ConditionField{Name: field, State: state, Values: fieldValues})
	}
	return profile
}

// seriesWarmup reports the warm-up coverage of a series from the recorded
// events. Historical snapshots did not store verified warm-up markers, so they
// remain "нет сведений" instead of inheriting a textual claim.
func seriesWarmup(runs []RunResult) ConditionField {
	verified := false
	for _, run := range runs {
		if run.Attempt == "" {
			continue
		}
		if run.Conditions["warmup_verified"] == "yes" {
			verified = true
		} else if run.Conditions["warmup_required"] == "yes" || !verified {
			return ConditionField{Name: "warmup", State: conditionMissing}
		}
	}
	if verified {
		return ConditionField{Name: "warmup", State: conditionSame, Values: []string{"verified"}}
	}
	return ConditionField{Name: "warmup", State: conditionMissing}
}

func withWarmup(profile []ConditionField, runs []RunResult) []ConditionField {
	warmup := seriesWarmup(runs)
	for index, field := range profile {
		if field.Name == "warmup" {
			profile[index] = warmup
			return profile
		}
	}
	return append(profile, warmup)
}

func profileMap(profile []ConditionField) map[string]ConditionField {
	out := make(map[string]ConditionField, len(profile))
	for _, field := range profile {
		out[field.Name] = field
	}
	return out
}

const (
	verdictSame          = "совпадает"
	verdictDifferent     = "различается"
	verdictMissing       = "нет сведений"
	verdictHeterogeneous = "неоднородно"
)

// ProfileComparison compares one condition across two series.
type ProfileComparison struct {
	Field     string `json:"field"`
	Base      string `json:"base"`
	Candidate string `json:"candidate"`
	Verdict   string `json:"verdict"`
}

// compareConditions compares the series profiles field by field. Absent data is
// never reported as a match, and a heterogeneous series is not reported as a
// confirmed difference of its conditions.
func compareConditions(base, candidate []ConditionField) []ProfileComparison {
	left, right := profileMap(base), profileMap(candidate)
	var out []ProfileComparison
	for _, field := range conditionFields {
		a, b := left[field], right[field]
		comparison := ProfileComparison{Field: field}
		verdict := verdictSame
		switch {
		case a.State == conditionHeterogeneous || b.State == conditionHeterogeneous:
			verdict = verdictHeterogeneous
		case a.State == conditionMissing || b.State == conditionMissing || len(a.Values) == 0 || len(b.Values) == 0:
			verdict = verdictMissing
		case strings.Join(a.Values, "|") != strings.Join(b.Values, "|"):
			verdict = verdictDifferent
		}
		comparison.Base = strings.Join(a.Values, " | ")
		comparison.Candidate = strings.Join(b.Values, " | ")
		comparison.Verdict = verdict
		out = append(out, comparison)
	}
	return out
}

// conditionsVerdict summarizes a comparison without claiming a single cause
// when other significant parameters are unknown or different.
func conditionsVerdict(comparisons []ProfileComparison) string {
	var different, missing, heterogeneous []string
	for _, comparison := range comparisons {
		switch comparison.Verdict {
		case verdictDifferent:
			different = append(different, comparison.Field)
		case verdictMissing:
			missing = append(missing, comparison.Field)
		case verdictHeterogeneous:
			heterogeneous = append(heterogeneous, comparison.Field)
		}
	}
	switch {
	case len(different) == 0 && len(missing) == 0 && len(heterogeneous) == 0:
		return "условия сопоставимы"
	case len(different) == 1 && len(missing) == 0 && len(heterogeneous) == 0:
		return "различается только " + different[0]
	default:
		verdict := "различий: " + strconv.Itoa(len(different)) + "; нет сведений: " + strconv.Itoa(len(missing)) + "; неоднородно: " + strconv.Itoa(len(heterogeneous))
		return verdict
	}
}

// warmupConditions maps the recorded warm-up events and the collected evidence
// to report fields. A failed required warm-up is missing, never "verified"; a
// later attempt of the same block may legitimately have no repeated warm-up.
func warmupConditions(required, verified, filePresent bool) (state, requiredWord, verifiedWord string) {
	requiredWord = "no"
	if required {
		requiredWord = "yes"
	}
	verifiedWord = "no"
	verified = verified && filePresent
	switch {
	case verified:
		verifiedWord = "yes"
		return "verified", requiredWord, verifiedWord
	case required:
		return "missing", requiredWord, verifiedWord
	default:
		return "", requiredWord, verifiedWord
	}
}
