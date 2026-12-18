package vmlab

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// portSearchAttempts bounds automatic SSH port selection. The search starts at
// the configured port and only moves upward.
const portSearchAttempts = 50

// EnvironmentInput names the configuration and the stand sources that must be
// present before automation starts.
type EnvironmentInput struct {
	Config       string
	Plan         string
	BuildScript  string
	ScenarioFile string
}

// TemplateStatus reports one prepared template and its snapshot.
type TemplateStatus struct {
	Role     string
	Template string
	Snapshot string
	UUID     string
}

// EnvironmentStatus is the structured result of the readiness check.
type EnvironmentStatus struct {
	Project         string
	VBoxManage      string
	TShark          string
	SSHKey          string
	Templates       []TemplateStatus
	BuildScript     string
	BuildScriptSHA  string
	ScenarioFile    string
	ScenarioSHA     string
	DataRoot        string
	ExistingProject bool
	PendingAttempts int
	Ports           map[string]int
	Warnings        []string
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}

func sshKeyPath() (string, error) {
	if path := os.Getenv("VMLAB_SSH_KEY"); path != "" {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".ssh", "vmlab_ed25519"), nil
}

func (c *Core) tsharkVersion(ctx context.Context) (string, error) {
	probe, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, tsharkPath(), "--version").Output()
	if err != nil {
		if cause := probe.Err(); cause != nil {
			return "", fmt.Errorf("TShark version check: %w", cause)
		}
		return "", fmt.Errorf("TShark is unavailable at %s: %w", tsharkPath(), err)
	}
	first, _, _ := strings.Cut(string(out), "\n")
	return strings.TrimSpace(first), nil
}

// CheckEnvironment verifies the host tools, templates, sources, data root and
// the project state without creating or changing stand resources.
func (c *Core) CheckEnvironment(ctx context.Context, in EnvironmentInput) (EnvironmentStatus, error) {
	_, status, err := c.checkEnvironment(ctx, in)
	return status, err
}

// checkEnvironment is the internal form that also returns the configuration
// with the ports selected for this run.
func (c *Core) checkEnvironment(ctx context.Context, in EnvironmentInput) (labConfig, EnvironmentStatus, error) {
	var status EnvironmentStatus
	cfg, _, err := loadLab(in.Config, in.Plan)
	if err != nil {
		return cfg, status, err
	}
	status.Project = cfg.Name
	status.DataRoot = c.root

	box, err := c.box.command(ctx, "--version")
	if err != nil {
		return cfg, status, fmt.Errorf("VBoxManage: %w", err)
	}
	status.VBoxManage = strings.TrimSpace(box)
	shark, err := c.tsharkVersion(ctx)
	if err != nil {
		return cfg, status, err
	}
	status.TShark = shark
	key, err := sshKeyPath()
	if err != nil {
		return cfg, status, err
	}
	if info, err := os.Stat(key); err != nil || info.IsDir() {
		return cfg, status, fmt.Errorf("SSH key %s is not readable", key)
	}
	status.SSHKey = key
	if err := c.box.templates(ctx, cfg); err != nil {
		return cfg, status, err
	}
	for _, role := range roles {
		r := cfg.Roles[role]
		info, err := c.box.info(ctx, r.Template)
		if err != nil {
			return cfg, status, err
		}
		status.Templates = append(status.Templates, TemplateStatus{Role: role, Template: r.Template, Snapshot: r.Snapshot, UUID: info["UUID"]})
	}
	for _, source := range []struct {
		path   string
		label  string
		target *string
		hash   *string
	}{
		{in.BuildScript, "build-model.sh", &status.BuildScript, &status.BuildScriptSHA},
		{in.ScenarioFile, "vmlab-gateway.cc", &status.ScenarioFile, &status.ScenarioSHA},
	} {
		if source.path == "" {
			return cfg, status, fmt.Errorf("%s path is required", source.label)
		}
		digest, size, err := fileSHA256(source.path)
		if err != nil {
			return cfg, status, fmt.Errorf("%s: %w", source.label, err)
		}
		if size == 0 {
			return cfg, status, fmt.Errorf("%s is empty", source.label)
		}
		*source.target, *source.hash = source.path, digest
	}
	if err := os.MkdirAll(c.root, 0700); err != nil {
		return cfg, status, fmt.Errorf("data root: %w", err)
	}
	probe, err := os.CreateTemp(c.root, ".vmlab-check-*")
	if err != nil {
		return cfg, status, fmt.Errorf("data root is not writable: %w", err)
	}
	probe.Close()
	os.Remove(probe.Name())

	return c.resolvePorts(ctx, cfg, status)
}

func (c *Core) resolvePorts(ctx context.Context, cfg labConfig, status EnvironmentStatus) (labConfig, EnvironmentStatus, error) {
	stored, exists, pending, err := c.projectState(ctx, cfg.Name)
	if err != nil {
		return cfg, status, err
	}
	status.ExistingProject, status.PendingAttempts = exists, pending
	if exists {
		if err := sameConfigExceptPorts(stored, cfg); err != nil {
			return cfg, status, fmt.Errorf("project %s: %w", cfg.Name, err)
		}
	}
	final, ports, warnings, err := c.choosePorts(ctx, cfg, stored, exists)
	if err != nil {
		return cfg, status, err
	}
	status.Ports, status.Warnings = ports, warnings
	return final, status, nil
}

// projectState reports the stored configuration and unfinished attempts of an
// existing project. It is read-only.
func (c *Core) projectState(ctx context.Context, name string) (labConfig, bool, int, error) {
	var cfg labConfig
	s, err := openProjectReadOnly(ctx, c.root, name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, false, 0, nil
		}
		return cfg, false, 0, err
	}
	defer s.close()
	cfg, err = s.configuration(ctx, name)
	if err != nil {
		return cfg, true, 0, err
	}
	var pending int
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM attempt a
		WHERE a.status IN ('preparing','running','collecting')
		   OR (a.status='interrupted' AND NOT EXISTS (SELECT 1 FROM reconciled WHERE attempt_id=a.id))`).Scan(&pending)
	return cfg, true, pending, err
}

// sameConfigExceptPorts checks that the operator kept every project parameter
// except the SSH ports, which may legitimately differ after automatic selection.
func sameConfigExceptPorts(stored, requested labConfig) error {
	if stored.Version != requested.Version || stored.Name != requested.Name ||
		stored.Provider != requested.Provider || stored.Topology != requested.Topology ||
		stored.Workload != requested.Workload || stored.PayloadSHA != requested.PayloadSHA {
		return errors.New("configuration differs from the recorded project")
	}
	for _, role := range roles {
		a, b := stored.Roles[role], requested.Roles[role]
		if a.Template != b.Template || a.Snapshot != b.Snapshot || a.CPU != b.CPU ||
			a.Memory != b.Memory || a.Fingerprint != b.Fingerprint {
			return fmt.Errorf("%s configuration differs from the recorded project", role)
		}
	}
	return nil
}

type portOwner struct {
	description string
	uuid        string
	running     bool
}

// natInventory lists host TCP ports already forwarded by any registered VM,
// including powered-off machines. Every rule is kept, so two VMs sharing a host
// port cannot hide each other behind a map overwrite.
func (c *Core) natInventory(ctx context.Context) (map[int][]portOwner, error) {
	registered, err := c.box.registered(ctx)
	if err != nil {
		return nil, err
	}
	ports := make(map[int][]portOwner)
	for uuid, name := range registered {
		info, err := c.box.info(ctx, uuid)
		if err != nil {
			return nil, fmt.Errorf("VirtualBox inventory for %s: %w", name, err)
		}
		running := info["VMState"] == "running"
		for key, value := range info {
			if !strings.HasPrefix(key, "Forwarding(") {
				continue
			}
			fields := strings.Split(value, ",")
			if len(fields) < 6 || !strings.EqualFold(fields[1], "tcp") {
				continue
			}
			// A host port on the loopback or wildcard address conflicts with
			// the project's SSH forward regardless of the guest destination.
			switch fields[2] {
			case "", "127.0.0.1", "0.0.0.0", "::1", "::":
			default:
				continue
			}
			port, err := strconv.Atoi(fields[3])
			if err != nil || port < 1 || port > 65535 {
				continue
			}
			ports[port] = append(ports[port], portOwner{description: uuid + " (" + name + ")", uuid: uuid, running: running})
		}
	}
	return ports, nil
}

// localPortFree reports whether a TCP listener can be opened on the loopback
// interface. Any error is treated as "occupied" so an unknown state never looks
// free.
func localPortFree(port int) bool {
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return false
	}
	listener.Close()
	return true
}

// choosePorts keeps the recorded ports of an existing project and selects free
// ports for a new one. A conflict inside an existing project is an error, not a
// silent reassignment.
func (c *Core) choosePorts(ctx context.Context, requested, stored labConfig, exists bool) (labConfig, map[string]int, []string, error) {
	busy, err := c.natInventory(ctx)
	if err != nil {
		return labConfig{}, nil, nil, err
	}
	result := requested
	result.Roles = make(map[string]roleConfig, len(requested.Roles))
	for role, value := range requested.Roles {
		result.Roles[role] = value
	}
	ports := make(map[string]int, len(roles))
	var warnings []string
	if exists {
		machines, err := c.projectMachines(ctx, requested.Name)
		if err != nil {
			return result, nil, nil, err
		}
		for _, role := range roles {
			port := stored.Roles[role].Port
			ports[role] = port
			result.Roles[role] = roleWithPort(result.Roles[role], port)
			owners := busy[port]
			if len(owners) > 0 {
				allOwn, allRunning := true, true
				for _, owner := range owners {
					if owner.uuid != machines[role] {
						allOwn = false
					}
					if !owner.running {
						allRunning = false
					}
				}
				if !allOwn {
					return result, nil, nil, fmt.Errorf("%s: recorded SSH port %d is occupied by %s", role, port, owners[0].description)
				}
				if allRunning {
					// The running clone itself owns the loopback listener.
					continue
				}
			}
			if !localPortFree(port) {
				return result, nil, nil, fmt.Errorf("%s: recorded SSH port %d is occupied by a local process", role, port)
			}
		}
		return result, ports, warnings, nil
	}
	reserved := make(map[int]bool)
	for _, role := range roles {
		selected, changed, err := selectPort(requested.Roles[role].Port, reserved, busy)
		if err != nil {
			return result, nil, nil, fmt.Errorf("%s: %w", role, err)
		}
		if changed {
			warnings = append(warnings, fmt.Sprintf("%s: port %d is occupied, using %d", role, requested.Roles[role].Port, selected))
		}
		reserved[selected] = true
		ports[role] = selected
		result.Roles[role] = roleWithPort(result.Roles[role], selected)
	}
	return result, ports, warnings, nil
}

func roleWithPort(role roleConfig, port int) roleConfig {
	role.Port = port
	return role
}

func selectPort(requested int, reserved map[int]bool, busy map[int][]portOwner) (int, bool, error) {
	if requested < 1024 || requested > 65535 {
		return 0, false, fmt.Errorf("ssh port %d is outside 1024..65535", requested)
	}
	for offset := 0; offset < portSearchAttempts; offset++ {
		candidate := requested + offset
		if candidate > 65535 {
			break
		}
		if reserved[candidate] {
			continue
		}
		if len(busy[candidate]) > 0 {
			continue
		}
		if !localPortFree(candidate) {
			continue
		}
		return candidate, offset != 0, nil
	}
	return 0, false, fmt.Errorf("no free SSH port in %d..%d", requested, requested+portSearchAttempts-1)
}

// projectMachines returns the role to UUID mapping of an existing project.
func (c *Core) projectMachines(ctx context.Context, name string) (map[string]string, error) {
	s, err := openProjectReadOnly(ctx, c.root, name)
	if err != nil {
		return nil, err
	}
	defer s.close()
	machines, err := s.machines(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(machines))
	for _, m := range machines {
		out[m.Role] = m.UUID
	}
	return out, nil
}

// portWarningsText renders the selection notes for a log.
func portWarningsText(warnings []string) string {
	if len(warnings) == 0 {
		return ""
	}
	sorted := append([]string(nil), warnings...)
	sort.Strings(sorted)
	return strings.Join(sorted, "; ")
}
