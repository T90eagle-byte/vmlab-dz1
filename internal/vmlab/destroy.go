package vmlab

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Deletion describes one clone and its own resources in a destruction plan.
type Deletion struct {
	VM           Machine
	Config       string
	Disk, DiskID string
	Networks     []string
	Forward      string
}

var attachmentRE = regexp.MustCompile(`^(.+)-ImageUUID-([0-9]+-[0-9]+)$`)

func ownedFile(dir, path string) bool {
	clean := filepath.Clean(path)
	resolved, err := filepath.EvalSymlinks(clean)
	return err == nil && strings.EqualFold(resolved, clean) && strings.EqualFold(filepath.Dir(resolved), dir)
}

func destructionPlan(ctx context.Context, v virtualBox, s *projectStore, c labConfig) ([]Deletion, error) {
	machines, err := s.machines(ctx)
	if err != nil {
		return nil, err
	}
	registered, err := v.registered(ctx)
	if err != nil {
		return nil, err
	}
	var plan []Deletion
	for _, m := range machines {
		if _, exists := registered[m.UUID]; !exists {
			for _, name := range registered {
				if strings.EqualFold(name, m.Name) {
					return nil, fmt.Errorf("%s: VM name is registered to another UUID", m.Role)
				}
			}
			for _, group := range []string{"", c.Name, filepath.Join(c.Name, c.Name)} {
				dir := filepath.Join(s.dir, "machines", group, m.Name)
				items, err := os.ReadDir(dir)
				if err != nil && !os.IsNotExist(err) || len(items) != 0 {
					return nil, fmt.Errorf("%s: unregistered clone directory needs inspection: %s", m.Role, dir)
				}
			}
			continue
		}
		info, err := v.info(ctx, m.UUID)
		if err != nil {
			return nil, err
		}
		if err := ownership(ctx, s, m, info, c); err != nil {
			return nil, err
		}
		if info["VMState"] != "poweroff" {
			return nil, fmt.Errorf("%s must be powered off before destroy", m.Role)
		}
		if err := topology(s, m, c, info); err != nil {
			return nil, err
		}
		p := Deletion{VM: m, Config: filepath.Clean(info["CfgFile"])}
		dir := filepath.Dir(p.Config)
		if !ownedFile(dir, p.Config) {
			return nil, fmt.Errorf("%s: VM configuration path resolves outside its directory", m.Role)
		}
		for _, key := range []string{"SnapFldr", "LogFldr", "NvramFile"} {
			if path := info[key]; path != "" && !strings.EqualFold(filepath.Dir(filepath.Clean(path)), dir) {
				return nil, fmt.Errorf("%s: unexpected %s path", m.Role, key)
			}
		}
		if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("linked VM resource %s", path)
			}
			if entry.IsDir() {
				real, err := filepath.EvalSymlinks(path)
				if err != nil {
					return err
				}
				if !strings.EqualFold(real, path) {
					return fmt.Errorf("redirected VM directory %s", path)
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
		snapshots, err := v.command(ctx, "snapshot", m.UUID, "list", "--machinereadable")
		if strings.TrimSpace(snapshots) != "This machine does not have any snapshots" {
			if err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("%s: destroy requires a clone without snapshots", m.Role)
		}
		for key, id := range info {
			parts := attachmentRE.FindStringSubmatch(strings.Trim(key, "\""))
			if parts == nil {
				continue
			}
			path := info["\""+parts[1]+"-"+parts[2]+"\""]
			if strings.EqualFold(filepath.Ext(path), ".iso") {
				continue
			}
			if !strings.EqualFold(filepath.Ext(path), ".vdi") || p.DiskID != "" || !uuidRE.MatchString(id) || !ownedFile(dir, path) {
				return nil, fmt.Errorf("%s: unsupported or shared storage attachment", m.Role)
			}
			p.Disk, p.DiskID = filepath.Clean(path), id
		}
		if p.DiskID == "" {
			return nil, fmt.Errorf("%s: no verified own VDI", m.Role)
		}
		medium, err := v.command(ctx, "showmediuminfo", "disk", p.DiskID)
		if err != nil {
			return nil, err
		}
		fields := make(map[string]string)
		for _, line := range strings.Split(medium, "\n") {
			if key, value, ok := strings.Cut(strings.TrimSpace(line), ":"); ok {
				if _, present := fields[key]; present {
					return nil, fmt.Errorf("%s: ambiguous disk inventory", m.Role)
				}
				fields[key] = strings.TrimSpace(value)
			} else if strings.TrimSpace(line) != "" {
				return nil, fmt.Errorf("%s: extra disk owner", m.Role)
			}
		}
		if fields["UUID"] != p.DiskID || fields["Parent UUID"] != "base" || fields["Type"] != "normal (base)" ||
			!strings.EqualFold(fields["Location"], p.Disk) || fields["In use by VMs"] != fmt.Sprintf("%s (UUID: %s)", m.Name, m.UUID) || fields["Child UUIDs"] != "" {
			return nil, fmt.Errorf("%s: disk ownership could not be verified", m.Role)
		}
		for _, key := range []string{"intnet2", "intnet3"} {
			if net := info[key]; net != "" {
				p.Networks = append(p.Networks, net)
			}
		}
		p.Forward = fmt.Sprintf("vmlab-ssh,tcp,127.0.0.1,%d,,22", c.Roles[m.Role].Port)
		plan = append(plan, p)
	}
	return plan, nil
}
