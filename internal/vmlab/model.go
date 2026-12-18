package vmlab

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	modelStageDir     = "/home/vmlab/vmlab-stage1"
	modelStageScript  = modelStageDir + "/build-model.sh"
	modelStageSource  = modelStageDir + "/vmlab-gateway.cc"
	modelBuildTimeout = 20 * time.Minute
	modelStatusLimit  = 2 * time.Minute
	modelUploadLimit  = 60 * time.Second
	modelWaitSlack    = 90 * time.Second
)

// ModelInput names the project and the two sources installed on Network.
type ModelInput struct {
	Project      string
	BuildScript  string
	ScenarioFile string
}

// ModelInfo reports the verified ns-3 build deployed on Network.
type ModelInfo struct {
	Version          string
	Compiler         string
	BuildType        string
	ScenarioSHA256   string
	ExecutableSHA256 string
	BuildID          string
	Reused           bool
	LogPath          string
}

type modelStatus struct {
	build    ns3Build
	source   string
	binary   string
	present  bool
	parseErr error
}

func (c *Core) modelBuildTimeout() time.Duration {
	if c.modelBuild > 0 {
		return c.modelBuild
	}
	return modelBuildTimeout
}

func (c *Core) modelWaitSlack() time.Duration {
	if c.modelWait > 0 {
		return c.modelWait
	}
	return modelWaitSlack
}

// parseModelStatus reads the combined evidence: the binary itself reports only
// compiler and source_sha256, while version, build profile and the file hashes
// are added by the shared evidence script.
func parseModelStatus(output string) modelStatus {
	var status modelStatus
	begin := strings.Index(output, "build_info_begin")
	end := strings.Index(output, "build_info_end")
	if begin >= 0 && end > begin {
		info := output[begin+len("build_info_begin") : end]
		build, err := parseNS3Build(info)
		status.build, status.parseErr = build, err
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "source_sha="):
			status.source = strings.TrimPrefix(line, "source_sha=")
		case strings.HasPrefix(line, "binary_sha="):
			status.binary = strings.TrimPrefix(line, "binary_sha=")
		case strings.HasPrefix(line, "binary_present="):
			status.present = strings.TrimPrefix(line, "binary_present=") == "true"
		}
	}
	return status
}

func (s modelStatus) current(scenarioSHA string) bool {
	if s.parseErr != nil || !s.present || s.source != scenarioSHA {
		return false
	}
	return s.build.ScenarioSHA256 == scenarioSHA && s.build.ExecutableSHA256 == s.binary &&
		s.build.BuildType == "release"
}

// sudoShell runs one root command through the documented passwordless sudo of
// the vmlab-agent account. Installing files and building ns-3 need root only for
// the transition to vmlab and for the fixed ownership checks.
func sudoShell(command string) string {
	return "sudo -n /bin/sh -c " + shellQuote(command)
}

// modelStatusScript renders the read-only build check used before and after a
// compilation. It runs under sudo because the ns-3 tree belongs to vmlab.
func modelStatusScript() string {
	inner := `set -u
cd ` + shellQuote(ns3Root) + `
printf 'build_info_begin\n'
if test -f ` + shellQuote(ns3Binary) + `; then
` + ns3EvidenceScript() + `fi
printf 'build_info_end\n'
if test -f scratch/vmlab-gateway.cc; then
    printf 'source_sha='; sha256sum scratch/vmlab-gateway.cc | cut -d ' ' -f 1
else
    printf 'source_sha=\n'
fi
if test -f ` + shellQuote(ns3Binary) + `; then
    printf 'binary_present=true\n'
    printf 'binary_sha='; sha256sum ` + shellQuote(ns3Binary) + ` | cut -d ' ' -f 1
else
    printf 'binary_present=false\nbinary_sha=\n'
fi
`
	return "# vmlab:model-status\n" + sudoShell(inner)
}

type modelBuildState struct {
	active bool
	loaded bool
	id     string
	exit   string
}

func parseModelBuildState(output string) (modelBuildState, error) {
	values := markerValues(output)
	active, loaded := values["active"], values["loaded"]
	if (active != "yes" && active != "no") || (loaded != "yes" && loaded != "no") ||
		(active == "yes" && loaded == "no") {
		return modelBuildState{}, fmt.Errorf("incomplete or inconsistent systemd unit state")
	}
	id, hasID := values["id"]
	exit, hasExit := values["exit"]
	if hasExit {
		code, err := strconv.Atoi(exit)
		if err != nil || code < 0 || code > 255 || id == "" {
			return modelBuildState{}, fmt.Errorf("invalid previous build completion marker")
		}
	}
	if hasID && id == "" {
		return modelBuildState{}, fmt.Errorf("empty previous build identifier")
	}
	return modelBuildState{active: active == "yes", loaded: loaded == "yes", id: id, exit: exit}, nil
}

func modelBuildUnit(project string) string {
	return "vmlab-prepare-build-" + project
}

func modelBuildStateScript(project string) string {
	dir := remoteDir(project)
	unit := modelBuildUnit(project)
	inner := `set -euf
dir=` + shellQuote(dir) + `
unit=` + shellQuote(unit+".service") + `
state=$(systemctl list-units --all --full --plain --no-legend "$unit")
if test -z "$state"; then
    printf 'active=no\nloaded=no\n'
else
    set -- $state
    test "$#" -ge 4 && test "$1" = "$unit" || exit 1
    case "$3" in
        inactive|failed) printf 'active=no\nloaded=yes\n' ;;
        *) printf 'active=yes\nloaded=yes\n' ;;
    esac
fi
if test -e "$dir/build.id"; then printf 'id='; cat "$dir/build.id"; fi
if test -e "$dir/build.exit"; then printf 'exit='; cat "$dir/build.exit"; fi
`
	return "# vmlab:model-state\n" + sudoShell(inner)
}

// modelLaunchScript installs the verified sources with the documented owner and
// starts the compilation in a dedicated systemd unit. The unit keeps running if
// the SSH connection drops, so its state remains observable on the next prepare.
func modelLaunchScript(project, buildID string, timeout time.Duration) string {
	dir := remoteDir(project)
	unit := modelBuildUnit(project)
	install := `set -eu
stage=` + shellQuote(modelStageDir) + `
ns3=` + shellQuote(ns3Root) + `
tmp=` + shellQuote(dir) + `
install -o vmlab -g vmlab -m 0644 "$tmp/build-model.sh" ` + shellQuote(modelStageScript) + `
install -o vmlab -g vmlab -m 0644 "$tmp/vmlab-gateway.cc" ` + shellQuote(modelStageSource) + `
for f in "$ns3/scratch/vmlab-gateway.cc" "$ns3/scratch/vmlab-build-source.h"; do
    if test -e "$f"; then
        owner=$(stat -c '%U:%G' "$f")
        if test "$owner" != vmlab:vmlab; then
            chown vmlab:vmlab "$f"
        fi
    fi
done
owner=$(stat -c '%U:%G' "$ns3/scratch")
if test "$owner" != vmlab:vmlab; then
    printf 'scratch directory is owned by %s\n' "$owner" >&2
    exit 1
fi
`
	compile := `set +e
cd ` + shellQuote(ns3Root) + `
runuser -u vmlab -- env USER=vmlab LOGNAME=vmlab sh ` + shellQuote(modelStageScript) + ` ` + shellQuote(modelStageSource) + ` ` + shellQuote(ns3Root) + ` > ` + shellQuote(dir+"/build.log") + ` 2>&1
code=$?
printf '%s\n' "$code" > ` + shellQuote(dir+"/build.exit") + `
exit "$code"
`
	return `# vmlab:model-build-launch
set -eu
dir=` + shellQuote(dir) + `
rm -f "$dir/build.exit" "$dir/build.log"
printf '%s\n' ` + shellQuote(buildID) + ` > "$dir/build.id"
` + sudoShell(install) + `
sudo -n systemctl reset-failed ` + shellQuote(unit) + ` 2>/dev/null || true
sudo -n systemd-run --quiet --collect --unit=` + shellQuote(unit) + ` --property=RuntimeMaxSec=` + strconv.Itoa(int(timeout.Seconds())+120) + ` /bin/sh -c ` + shellQuote(compile) + `
`
}

func modelWaitScript(project string, limit time.Duration) string {
	dir := remoteDir(project)
	unit := modelBuildUnit(project)
	iterations := int(limit.Seconds()/2) + 1
	return `# vmlab:model-build-wait
set -u
dir=` + shellQuote(dir) + `
unit=` + shellQuote(unit) + `
report() {
    printf 'exit='; cat "$dir/build.exit"
    printf 'log_begin\n'; cat "$dir/build.log" 2>/dev/null || true; printf '\nlog_end\n'
}
for i in $(seq 1 ` + strconv.Itoa(iterations) + `); do
    if test -s "$dir/build.exit"; then report; exit 0; fi
    if ! sudo -n systemctl is-active --quiet "$unit"; then
        if test -s "$dir/build.exit"; then report; exit 0; fi
        printf 'error=unit stopped without a completion marker\n'
        exit 1
    fi
    sleep 2
done
printf 'error=build still running\n'
exit 2
`
}

func uploadVerifyScript(tmp string) string {
	return `# vmlab:upload-verify
set -eu
printf 'script_sha='; sha256sum ` + shellQuote(tmp+"/build-model.sh") + ` | cut -d ' ' -f 1
printf 'scenario_sha='; sha256sum ` + shellQuote(tmp+"/vmlab-gateway.cc") + ` | cut -d ' ' -f 1
`
}

func uploadValues(output string) (string, string) {
	var script, scenario string
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "script_sha="):
			script = strings.TrimPrefix(line, "script_sha=")
		case strings.HasPrefix(line, "scenario_sha="):
			scenario = strings.TrimPrefix(line, "scenario_sha=")
		}
	}
	return script, scenario
}

// uploadGuestFile writes one file into the guest through an SSH session. It
// avoids external scp while keeping a size and hash check after the transfer.
func uploadGuestFile(ctx context.Context, client *ssh.Client, path string, data []byte) error {
	command := "sh -c " + shellQuote("umask 077; cat > "+shellQuote(path))
	_, err := runGuestSession(ctx, client, command, bytes.NewReader(data), io.Discard, modelUploadLimit)
	return err
}

func remoteDir(project string) string {
	return "/tmp/vmlab-prepare-" + project
}

type modelBuildResult struct {
	exit int
	log  string
}

func modelResultValues(output string) (modelBuildResult, bool) {
	var result modelBuildResult
	var exit, log, stateError string
	begin := strings.Index(output, "log_begin")
	end := strings.Index(output, "log_end")
	if begin >= 0 && end > begin {
		log = output[begin+len("log_begin") : end]
	}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "exit="):
			exit = strings.TrimPrefix(line, "exit=")
		case strings.HasPrefix(line, "error="):
			stateError = strings.TrimPrefix(line, "error=")
		}
	}
	if stateError != "" || exit == "" {
		return result, false
	}
	code, err := strconv.Atoi(exit)
	if err != nil {
		return result, false
	}
	result.exit, result.log = code, log
	return result, true
}

// prepareModel transfers the scenario and the build script to Network, verifies
// them, and builds or reuses an ns-3 executable. A previous build is allowed to
// start only after its systemd unit is inactive and its completion marker is
// readable; otherwise the operation stops with a diagnostic.
func prepareModel(ctx context.Context, cfg labConfig, client *ssh.Client, scriptPath, scenarioPath string, log io.Writer, buildTimeout, waitSlack time.Duration) (ModelInfo, error) {
	var info ModelInfo
	scriptSHA, _, err := fileSHA256(scriptPath)
	if err != nil {
		return info, fmt.Errorf("build script: %w", err)
	}
	scenarioSHA, scenarioSize, err := fileSHA256(scenarioPath)
	if err != nil {
		return info, fmt.Errorf("scenario: %w", err)
	}
	logf := func(format string, args ...any) {
		if log != nil {
			fmt.Fprintf(log, format+"\n", args...)
		}
	}
	logf("model: host scenario sha256=%s size=%d", scenarioSHA, scenarioSize)

	var stateOutput lockedBuffer
	stderr, err := executeGuestTimeout(ctx, client, modelBuildStateScript(cfg.Name), &stateOutput, modelStatusLimit)
	if err != nil {
		return info, fmt.Errorf("previous build state: %w: %s", err, strings.TrimSpace(stderr))
	}
	state, err := parseModelBuildState(stateOutput.String())
	if err != nil {
		return info, fmt.Errorf("previous build state: %w", err)
	}
	if state.active {
		return info, fmt.Errorf("previous ns-3 build is still running in %s; rerun prepare after it finishes", modelBuildUnit(cfg.Name))
	}
	if (state.loaded || state.id != "") && state.exit == "" {
		return info, fmt.Errorf("cannot confirm completion of previous ns-3 build in %s; completion marker is missing", modelBuildUnit(cfg.Name))
	}
	if state.exit != "" && state.exit != "0" {
		logf("model: previous build %s finished with exit %s", state.id, state.exit)
	}

	tmp := remoteDir(cfg.Name)
	if _, err := executeGuest(ctx, client, "umask 077\nmkdir -p "+shellQuote(tmp)+"\n", io.Discard); err != nil {
		return info, fmt.Errorf("prepare remote directory: %w", err)
	}
	cleanup := func() {
		_, _ = executeGuest(context.Background(), client, "rm -rf "+shellQuote(tmp)+"\n", io.Discard)
	}
	for _, file := range []struct {
		name string
		path string
		src  string
	}{
		{"build-model.sh", tmp + "/build-model.sh", scriptPath},
		{"vmlab-gateway.cc", tmp + "/vmlab-gateway.cc", scenarioPath},
	} {
		data, err := os.ReadFile(file.src)
		if err != nil {
			return info, err
		}
		if err := uploadGuestFile(ctx, client, file.path, data); err != nil {
			return info, fmt.Errorf("upload %s: %w", file.name, err)
		}
		logf("model: uploaded %s (%d bytes)", file.name, len(data))
	}
	var uploadOutput lockedBuffer
	if _, err := executeGuest(ctx, client, uploadVerifyScript(tmp), &uploadOutput); err != nil {
		return info, fmt.Errorf("verify uploaded files: %w", err)
	}
	gotScript, gotScenario := uploadValues(uploadOutput.String())
	if gotScript != scriptSHA || gotScenario != scenarioSHA {
		return info, fmt.Errorf("uploaded sources do not match the host hashes")
	}

	var statusOutput lockedBuffer
	if _, err := executeGuestTimeout(ctx, client, modelStatusScript(), &statusOutput, modelStatusLimit); err != nil {
		return info, fmt.Errorf("model status: %w", err)
	}
	status := parseModelStatus(statusOutput.String())
	reusable := status.current(scenarioSHA) && (state.exit == "" || state.exit == "0")
	info = ModelInfo{Version: status.build.Version, Compiler: status.build.Compiler, BuildType: status.build.BuildType,
		ScenarioSHA256: status.build.ScenarioSHA256, ExecutableSHA256: status.build.ExecutableSHA256, BuildID: state.id, Reused: reusable}
	if reusable {
		logf("model: reusing verified build %s", info.ExecutableSHA256)
		cleanup()
		return info, nil
	}

	buildID, err := newID()
	if err != nil {
		return info, err
	}
	logf("model: building ns-3 as vmlab, build %s", buildID)
	if _, err := executeGuestTimeout(ctx, client, modelLaunchScript(cfg.Name, buildID, buildTimeout), io.Discard, modelStatusLimit); err != nil {
		return info, fmt.Errorf("ns-3 build could not be started: %w", err)
	}
	var waitOutput lockedBuffer
	waitLimit := buildTimeout + waitSlack
	_, waitErr := executeGuestTimeout(ctx, client, modelWaitScript(cfg.Name, waitLimit), &waitOutput, waitLimit)
	result, completed := modelResultValues(waitOutput.String())
	if !completed || waitErr != nil {
		return info, fmt.Errorf("ns-3 build is not confirmed finished (unit %s); rerun prepare after it finishes", modelBuildUnit(cfg.Name))
	}
	if log != nil && result.log != "" {
		log.Write([]byte(result.log))
	}
	if result.exit != 0 {
		return info, fmt.Errorf("ns-3 build failed with exit code %d", result.exit)
	}

	var rebuiltOutput lockedBuffer
	if _, err := executeGuestTimeout(ctx, client, modelStatusScript(), &rebuiltOutput, modelStatusLimit); err != nil {
		return info, fmt.Errorf("model status after build: %w", err)
	}
	status = parseModelStatus(rebuiltOutput.String())
	if status.parseErr != nil {
		return info, fmt.Errorf("built ns-3 reports no valid build information: %w", status.parseErr)
	}
	if status.source != scenarioSHA || status.build.ScenarioSHA256 != scenarioSHA {
		return info, fmt.Errorf("built ns-3 does not match the current scenario")
	}
	if !status.present || status.build.ExecutableSHA256 != status.binary {
		return info, fmt.Errorf("built ns-3 executable does not match its build information")
	}
	if status.build.BuildType != "release" {
		return info, fmt.Errorf("ns-3 build profile is %q, expected release", status.build.BuildType)
	}
	info = ModelInfo{Version: status.build.Version, Compiler: status.build.Compiler, BuildType: status.build.BuildType,
		ScenarioSHA256: status.build.ScenarioSHA256, ExecutableSHA256: status.build.ExecutableSHA256, BuildID: buildID}
	logf("model: built %s (%s) executable sha256=%s", info.Version, info.Compiler, info.ExecutableSHA256)
	cleanup()
	return info, nil
}

// PrepareModel prepares the Network model for an existing project. It holds the
// project lock for the whole transfer and build, so two preparations cannot
// compile the same tree at once.
func (c *Core) PrepareModel(ctx context.Context, in ModelInput) (ModelInfo, error) {
	s, err := openProject(ctx, c.root, in.Project, false)
	if err != nil {
		return ModelInfo{}, err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return ModelInfo{}, err
	}
	cfg, err := s.configuration(ctx, in.Project)
	if err != nil {
		return ModelInfo{}, err
	}
	signer, err := identity()
	if err != nil {
		return ModelInfo{}, err
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return ModelInfo{}, err
	}
	var network Machine
	for _, machine := range machines {
		if machine.Role == "network" {
			network = machine
		}
	}
	if err := checkGuestBinding(ctx, c.box, s, network, cfg); err != nil {
		return ModelInfo{}, err
	}
	client, err := guest(ctx, cfg.Roles["network"], signer)
	if err != nil {
		return ModelInfo{}, fmt.Errorf("network: %w", err)
	}
	defer client.Close()
	logDir := filepath.Join(s.dir, "prepare")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return ModelInfo{}, err
	}
	logPath := filepath.Join(logDir, "model.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		return ModelInfo{}, err
	}
	defer logFile.Close()
	info, err := prepareModel(ctx, cfg, client, in.BuildScript, in.ScenarioFile, logFile, c.modelBuildTimeout(), c.modelWaitSlack())
	info.LogPath = logPath
	return info, err
}
