package vmlab

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func (v virtualBox) capacity(ctx context.Context, c labConfig, requested []string) error {
	if len(requested) == 0 {
		return nil
	}
	out, err := v.command(ctx, "list", "hostinfo")
	if err != nil {
		return err
	}
	mem, cpus := 0, 0
	for _, line := range strings.Split(out, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(value)
		if len(fields) == 0 {
			continue
		}
		switch key {
		case "Memory available":
			mem, _ = strconv.Atoi(fields[0])
		case "Processor count":
			cpus, _ = strconv.Atoi(fields[0])
		}
	}
	total := 0
	for _, role := range requested {
		if c.Roles[role].CPU > cpus {
			return fmt.Errorf("%s: requested CPUs exceed host capacity", role)
		}
		total += c.Roles[role].Memory
	}
	if total > mem {
		return fmt.Errorf("insufficient free RAM: %d MiB requested, %d MiB available", total, mem)
	}
	return nil
}

// A pending binding is written before clonevm. Legacy projects have no
// binding and can adopt only a fully configured clone in the project group.
func ownership(ctx context.Context, s *projectStore, m Machine, info map[string]string, c labConfig) error {
	if info["name"] != m.Name || info["UUID"] != m.UUID {
		return fmt.Errorf("%s: expected %s (%s), found %s (%s)", m.Role, m.Name, m.UUID, info["name"], info["UUID"])
	}
	var group, file string
	var configured bool
	err := s.db.QueryRowContext(ctx, "SELECT vm_group,config_path,configured FROM machine_binding WHERE uuid=?", m.UUID).Scan(&group, &file, &configured)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	actual := filepath.Clean(info["CfgFile"])
	if err == nil && configured {
		if group != info["groups"] || !strings.EqualFold(actual, file) {
			return fmt.Errorf("%s: expected group %q and path %q, found %q and %q", m.Role, group, file, info["groups"], actual)
		}
	}
	if err == nil && !configured && ownershipRegistered(info, c) && info["groups"] == group && strings.EqualFold(actual, file) {
		return nil
	}
	base := filepath.Join(s.dir, "machines", c.Name)
	for _, parent := range []string{base, filepath.Join(base, c.Name)} {
		if info["groups"] == "/"+c.Name && strings.EqualFold(actual, filepath.Join(parent, m.Name, m.Name+".vbox")) {
			return nil
		}
	}
	return fmt.Errorf("%s: unexpected group %q or configuration %q", m.Role, info["groups"], actual)
}

func (s *projectStore) bindClone(ctx context.Context, m Machine, group, file string, configured bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO machine_binding(uuid,vm_group,config_path,configured) VALUES (?,?,?,?)
 ON CONFLICT(uuid) DO UPDATE SET vm_group=excluded.vm_group,config_path=excluded.config_path,configured=excluded.configured`, m.UUID, group, filepath.Clean(file), configured)
	return err
}

func projectConfigured(info map[string]string, c labConfig) bool {
	for key, value := range info {
		if strings.HasPrefix(key, "Forwarding(") && strings.Contains(value, "vmlab-ssh") {
			return true
		}
		if strings.HasPrefix(key, "intnet") && (value == c.Name+"-data-left" || value == c.Name+"-data-right") {
			return true
		}
	}
	return false
}

func deploy(ctx context.Context, s *projectStore, v virtualBox, c labConfig, halt bool) error {
	if err := s.saveConfig(ctx, c); err != nil {
		return err
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return err
	}
	registered, err := v.registered(ctx)
	if err != nil {
		return err
	}
	var capacity []string
	for _, m := range machines {
		if _, found := registered[m.UUID]; !found {
			capacity = append(capacity, m.Role)
			for _, name := range registered {
				if strings.EqualFold(name, m.Name) {
					return fmt.Errorf("name %q already belongs to another VM", m.Name)
				}
			}
			for _, group := range []string{"", c.Name, filepath.Join(c.Name, c.Name)} {
				path := filepath.Join(s.dir, "machines", group, m.Name, m.Name+".vbox")
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					return fmt.Errorf("unregistered or inaccessible VM configuration at %s", path)
				}
			}
		} else {
			info, err := v.info(ctx, m.UUID)
			if err != nil {
				return err
			}
			if err := ownership(ctx, s, m, info, c); err != nil {
				return err
			}
			if !ownershipRegistered(info, c) {
				if err := topology(s, m, c, info); err != nil {
					return err
				}
			}
			if info["VMState"] != "running" {
				capacity = append(capacity, m.Role)
			}
		}
	}
	if err := v.capacity(ctx, c, capacity); err != nil {
		return err
	}
	base := filepath.Join(s.dir, "machines")
	if err := os.MkdirAll(base, 0700); err != nil {
		return err
	}
	s.core.emit("project", "project %s", c.Name)
	for _, m := range machines {
		r := c.Roles[m.Role]
		if _, found := registered[m.UUID]; !found {
			if err := s.bindClone(ctx, m, "/", filepath.Join(base, m.Name, m.Name+".vbox"), false); err != nil {
				return err
			}
			if _, err := v.command(ctx, "clonevm", r.Template, "--snapshot="+r.Snapshot, "--basefolder="+base,
				"--name="+m.Name, "--uuid="+m.UUID, "--mode=machine", "--register"); err != nil {
				return err
			}
			s.core.emit("registered", "registered %s %s", m.Role, m.UUID)
			if halt {
				return errors.New("requested P2 interruption after registration")
			}
		}
		info, err := v.info(ctx, m.UUID)
		if err != nil {
			return err
		}
		if err := ownership(ctx, s, m, info, c); err != nil {
			return err
		}
		if ownershipRegistered(info, c) {
			if err := v.configure(ctx, c, m, info); err != nil {
				return err
			}
			info, err = v.info(ctx, m.UUID)
			if err != nil {
				return err
			}
		}
		if err := ownership(ctx, s, m, info, c); err != nil {
			return err
		}
		if err := topology(s, m, c, info); err != nil {
			return err
		}
		if err := s.bindClone(ctx, m, info["groups"], info["CfgFile"], true); err != nil {
			return err
		}
		switch info["VMState"] {
		case "poweroff":
			if _, err := v.command(ctx, "startvm", m.UUID, "--type", "headless"); err != nil {
				return err
			}
		case "running":
		default:
			return fmt.Errorf("%s: unsupported VM state %s", m.Role, info["VMState"])
		}
		s.core.emit("machine", "%s %s", m.Role, m.UUID)
	}
	return nil
}

func ownershipRegistered(info map[string]string, c labConfig) bool {
	return info["groups"] == "/" && info["VMState"] == "poweroff" && !projectConfigured(info, c)
}

func inspect(ctx context.Context, s *projectStore, v virtualBox, c labConfig) ([]GuestStatus, error) {
	ms, err := s.machines(ctx)
	if err != nil {
		return nil, err
	}
	signer, err := identity()
	if err != nil {
		return nil, err
	}
	var guests []GuestStatus
	for _, m := range ms {
		if err := checkGuestBinding(ctx, v, s, m, c); err != nil {
			return nil, err
		}
		r := c.Roles[m.Role]
		g, err := guest(ctx, r, signer)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", m.Role, err)
		}
		probe, cancel := context.WithTimeout(ctx, 6*time.Second)
		var host strings.Builder
		stderr, err := executeGuest(probe, g, "hostname; sudo -n true\n", &host)
		cancel()
		g.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w: %s", m.Role, err, stderr)
		}
		guests = append(guests, GuestStatus{
			Role: m.Role, UUID: m.UUID, SSHPort: c.Roles[m.Role].Port,
			Hostname: strings.TrimSpace(host.String()), SSH: "ready",
		})
	}
	return guests, nil
}

func checkGuestBinding(ctx context.Context, v virtualBox, s *projectStore, m Machine, c labConfig) error {
	info, err := v.info(ctx, m.UUID)
	if err != nil {
		return err
	}
	if err := ownership(ctx, s, m, info, c); err != nil {
		return err
	}
	if info["VMState"] != "running" {
		return fmt.Errorf("%s is not running", m.Role)
	}
	return topology(s, m, c, info)
}

// VBoxManage also quotes device attributes such as SATA-discard-0-0.
// Only controller-port-device keys without an attribute identify media.
var mediumSlot = regexp.MustCompile(`^"([^"]+)-[0-9]+-[0-9]+"$`)

func storageSlot(key string, info map[string]string) bool {
	parts := mediumSlot.FindStringSubmatch(key)
	if parts == nil {
		return false
	}
	for k, v := range info {
		if strings.HasPrefix(k, "storagecontrollername") && v == parts[1] {
			return true
		}
	}
	return !strings.Contains(parts[1], "-")
}

// topology verifies the adapter slots, internal networks, NAT rule and own disk
// of a configured clone against the project configuration.
func topology(s *projectStore, m Machine, c labConfig, info map[string]string) error {
	role := c.Roles[m.Role]
	expected := map[string]string{
		"nic1": "nat", "nic2": "intnet", "intnet2": c.Name + "-data-left",
	}
	switch m.Role {
	case "client":
		expected["intnet2"] = c.Name + "-data-left"
	case "server":
		expected["intnet2"] = c.Name + "-data-right"
	case "network":
		expected["nic3"], expected["intnet3"] = "intnet", c.Name+"-data-right"
	}
	compare := func(key, want string) error {
		if got := info[key]; got != want {
			return fmt.Errorf("%s: %s is %q, expected %q", m.Role, key, got, want)
		}
		return nil
	}
	for slot := 1; slot <= 8; slot++ {
		key := fmt.Sprintf("nic%d", slot)
		want := "none"
		if value, ok := expected[key]; ok {
			want = value
		}
		if err := compare(key, want); err != nil {
			return err
		}
		if want != "none" {
			if err := compare(fmt.Sprintf("cableconnected%d", slot), "on"); err != nil {
				return err
			}
		}
		if want == "intnet" {
			if err := compare(fmt.Sprintf("intnet%d", slot), expected[fmt.Sprintf("intnet%d", slot)]); err != nil {
				return err
			}
		}
	}
	wantForward := fmt.Sprintf("vmlab-ssh,tcp,127.0.0.1,%d,,22", role.Port)
	if err := compare("Forwarding(0)", wantForward); err != nil {
		return err
	}
	for key := range info {
		if strings.HasPrefix(key, "Forwarding(") && key != "Forwarding(0)" {
			return fmt.Errorf("%s: unexpected NAT rule %s", m.Role, key)
		}
	}
	dir := filepath.Dir(filepath.Clean(info["CfgFile"]))
	for _, key := range []string{"SnapFldr", "LogFldr", "NvramFile"} {
		if path := info[key]; path != "" && !strings.EqualFold(filepath.Dir(filepath.Clean(path)), dir) {
			return fmt.Errorf("%s: %s points outside the clone directory", m.Role, key)
		}
	}
	var disks []string
	for key, value := range info {
		if !storageSlot(key, info) {
			continue
		}
		path := filepath.Clean(value)
		if strings.EqualFold(filepath.Ext(path), ".iso") || value == "none" || value == "emptydrive" {
			continue
		}
		if !strings.EqualFold(filepath.Ext(path), ".vdi") || !ownedFile(dir, path) {
			return fmt.Errorf("%s: unexpected storage attachment %s", m.Role, path)
		}
		disks = append(disks, path)
	}
	if len(disks) != 1 {
		return fmt.Errorf("%s: expected one own VDI, found %d", m.Role, len(disks))
	}
	return nil
}
