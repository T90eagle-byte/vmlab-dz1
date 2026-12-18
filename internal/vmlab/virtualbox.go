package vmlab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var uuidRE = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
var vmRE = regexp.MustCompile(`^"(.+)" \{([a-f0-9-]+)\}$`)

// virtualBox wraps the VBoxManage command. The optional run and timeout fields
// are test seams for command execution and per-operation deadlines.
type virtualBox struct {
	executable string
	run        func(ctx context.Context, args ...string) (string, error)
	timeout    func(subcommand string) time.Duration
}

func newVirtualBox() virtualBox {
	path := os.Getenv("VMLAB_VBOXMANAGE")
	if path == "" {
		path = filepath.Join(os.Getenv("ProgramFiles"), "Oracle", "VirtualBox", "VBoxManage.exe")
	}
	return virtualBox{executable: path}
}

func down(ctx context.Context, v virtualBox, s *projectStore, c labConfig) error {
	if err := s.checkPending(ctx); err != nil {
		return err
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return err
	}
	var running []Machine
	for _, m := range machines {
		info, err := v.info(ctx, m.UUID)
		if err != nil {
			return err
		}
		if err := ownership(ctx, s, m, info, c); err != nil {
			return err
		}
		switch info["VMState"] {
		case "running":
			running = append(running, m)
		case "poweroff":
		default:
			return fmt.Errorf("%s: unsupported VM state %s", m.Role, info["VMState"])
		}
	}
	for _, m := range running {
		if _, err := v.command(ctx, "controlvm", m.UUID, "acpipowerbutton"); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for len(running) != 0 {
		remaining := running[:0]
		var unavailable error
		for _, m := range running {
			info, err := v.info(ctx, m.UUID)
			if err != nil {
				// VirtualBox can release the console while showvminfo is still reading it.
				unavailable = errors.Join(unavailable, fmt.Errorf("%s: %w", m.Role, err))
				remaining = append(remaining, m)
				continue
			}
			if info["VMState"] == "poweroff" {
				s.emit("poweroff", "%s %s poweroff", m.Role, m.UUID)
			} else {
				remaining = append(remaining, m)
			}
		}
		running = remaining
		if len(running) > 0 {
			select {
			case <-ctx.Done():
				return fmt.Errorf("graceful shutdown not confirmed: %w", errors.Join(ctx.Err(), unavailable))
			case <-ticker.C:
			}
		}
	}
	return nil
}

// commandTimeout returns a deadline appropriate for one VBoxManage operation:
// cloning and deletion are long, inspection is short.
func commandTimeout(subcommand string) time.Duration {
	switch subcommand {
	case "clonevm":
		return 30 * time.Minute
	case "unregistervm":
		return 10 * time.Minute
	case "startvm", "controlvm", "modifyvm":
		return 2 * time.Minute
	case "showvminfo", "showmediuminfo", "snapshot":
		return 60 * time.Second
	case "list":
		return 30 * time.Second
	default:
		return 60 * time.Second
	}
}

func (v virtualBox) command(ctx context.Context, args ...string) (string, error) {
	timeout := commandTimeout(args[0])
	if v.timeout != nil {
		timeout = v.timeout(args[0])
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if v.run != nil {
		return v.run(ctx, args...)
	}
	out, err := exec.CommandContext(ctx, v.executable, args...).CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return string(out), fmt.Errorf("VBoxManage %s: %w after %s: %s", args[0], ctx.Err(), timeout, strings.TrimSpace(string(out)))
		}
		return string(out), fmt.Errorf("VBoxManage %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
	}
	return string(out), nil
}

func properties(out string) map[string]string {
	values := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		if decoded, err := strconv.Unquote(value); err == nil {
			value = decoded
		}
		values[key] = value
	}
	return values
}

func (v virtualBox) info(ctx context.Context, vm string) (map[string]string, error) {
	out, err := v.command(ctx, "showvminfo", vm, "--machinereadable")
	return properties(out), err
}

func (v virtualBox) templates(ctx context.Context, c labConfig) error {
	ids := make(map[string]bool)
	for _, role := range roles {
		r := c.Roles[role]
		if strings.HasPrefix(r.Template, "-") {
			return fmt.Errorf("%s: invalid template name", role)
		}
		info, err := v.info(ctx, r.Template)
		if err != nil {
			return fmt.Errorf("%s: template %q: %w", role, r.Template, err)
		}
		id := info["UUID"]
		if !uuidRE.MatchString(id) || ids[id] || strings.HasPrefix(info["groups"], "/"+c.Name) {
			return fmt.Errorf("%s: template must identify a distinct source VM", role)
		}
		ids[id] = true
		list, err := v.command(ctx, "snapshot", id, "list", "--machinereadable")
		if err != nil {
			return fmt.Errorf("%s: %w", role, err)
		}
		found := false
		for key, value := range properties(list) {
			if strings.HasPrefix(key, "SnapshotUUID") && value == r.Snapshot {
				found = true
			}
		}
		if !found {
			return fmt.Errorf("%s: template snapshot %s does not exist", role, r.Snapshot)
		}
	}
	return nil
}

func (v virtualBox) registered(ctx context.Context) (map[string]string, error) {
	out, err := v.command(ctx, "list", "vms")
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		if pieces := vmRE.FindStringSubmatch(strings.TrimSpace(line)); pieces != nil {
			ids[pieces[2]] = pieces[1]
		}
	}
	return ids, nil
}

func (v virtualBox) configure(ctx context.Context, c labConfig, m Machine, info map[string]string) error {
	r := c.Roles[m.Role]
	args := []string{"modifyvm", m.UUID, "--groups", "/" + c.Name, "--cpus", strconv.Itoa(r.CPU), "--memory", strconv.Itoa(r.Memory)}
	args = append(args, "--nic1", "nat", "--nic2", "intnet", "--cableconnected1", "on", "--cableconnected2", "on")
	switch m.Role {
	case "client":
		args = append(args, "--intnet2", c.Name+"-data-left", "--nic3", "none")
	case "server":
		args = append(args, "--intnet2", c.Name+"-data-right", "--nic3", "none")
	case "network":
		args = append(args, "--intnet2", c.Name+"-data-left", "--nic3", "intnet", "--intnet3", c.Name+"-data-right",
			"--cableconnected3", "on", "--nicpromisc2", "allow-vms", "--nicpromisc3", "allow-vms")
	}
	for key, value := range info {
		if strings.HasPrefix(key, "Forwarding(") {
			name, _, _ := strings.Cut(value, ",")
			if _, err := v.command(ctx, "modifyvm", m.UUID, "--natpf1", "delete", name); err != nil {
				return err
			}
		}
	}
	args = append(args, "--natpf1", fmt.Sprintf("vmlab-ssh,tcp,127.0.0.1,%d,,22", r.Port))
	_, err := v.command(ctx, args...)
	return err
}
