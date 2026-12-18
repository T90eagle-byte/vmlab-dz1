package vmlab

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// fakeVBox is a scripted VBoxManage inventory for ownership tests. It never
// touches VirtualBox; every command is recorded so tests can assert that no
// destructive or provisioning call happened.
type fakeVBox struct {
	info       map[string]map[string]string
	snapshots  map[string]string
	media      map[string]string
	registered []string
	disks      map[string]string
	calls      []string
	onStart    func(uuid string, info map[string]string)
}

func newFakeVBox() *fakeVBox {
	return &fakeVBox{
		info:      make(map[string]map[string]string),
		snapshots: make(map[string]string),
		media:     make(map[string]string),
		disks:     make(map[string]string),
	}
}

func (f *fakeVBox) commands(kind string) []string {
	var out []string
	for _, call := range f.calls {
		if strings.HasPrefix(call, kind+" ") || call == kind {
			out = append(out, call)
		}
	}
	return out
}

func (f *fakeVBox) put(uuid string, values map[string]string) {
	f.info[uuid] = values
}

func (f *fakeVBox) run(_ context.Context, args ...string) (string, error) {
	command := strings.Join(args, " ")
	f.calls = append(f.calls, command)
	switch args[0] {
	case "--version":
		return "7.2.6r172322", nil
	case "list":
		switch args[1] {
		case "vms":
			var lines []string
			for _, entry := range f.registered {
				parts := strings.SplitN(entry, " ", 2)
				lines = append(lines, fmt.Sprintf("%q {%s}", parts[0], parts[1]))
			}
			return strings.Join(lines, "\n"), nil
		case "hostinfo":
			return "Memory available: 32768\nProcessor count: 8\n", nil
		}
	case "showvminfo":
		values, ok := f.info[args[1]]
		if !ok {
			return "", fmt.Errorf("VBoxManage showvminfo: machine %s not found", args[1])
		}
		keys := make([]string, 0, len(values))
		for key := range values {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		var out strings.Builder
		for _, key := range keys {
			fmt.Fprintf(&out, "%s=%q\n", key, values[key])
		}
		return out.String(), nil
	case "snapshot":
		if text, ok := f.snapshots[args[1]]; ok {
			return text, nil
		}
		return "This machine does not have any snapshots", nil
	case "showmediuminfo":
		if text, ok := f.media[args[2]]; ok {
			return text, nil
		}
		return "", fmt.Errorf("medium %s not found", args[2])
	case "clonevm":
		return f.clone(args)
	case "modifyvm":
		return f.modify(args)
	case "startvm":
		f.info[args[1]]["VMState"] = "running"
		if f.onStart != nil {
			f.onStart(args[1], f.info[args[1]])
		}
		return "", nil
	case "controlvm":
		f.info[args[1]]["VMState"] = "poweroff"
		return "", nil
	case "unregistervm":
		uuid := args[1]
		if disk, ok := f.disks[uuid]; ok {
			os.Remove(disk)
		}
		delete(f.info, uuid)
		var kept []string
		for _, entry := range f.registered {
			if !strings.HasSuffix(entry, uuid) {
				kept = append(kept, entry)
			}
		}
		f.registered = kept
		return "", nil
	}
	return "", fmt.Errorf("unexpected VBoxManage command %q", command)
}

func (f *fakeVBox) clone(args []string) (string, error) {
	values := map[string]string{"VMState": "poweroff", "groups": "/"}
	for _, arg := range args[2:] {
		switch {
		case strings.HasPrefix(arg, "--name="):
			values["name"] = strings.TrimPrefix(arg, "--name=")
		case strings.HasPrefix(arg, "--uuid="):
			values["UUID"] = strings.TrimPrefix(arg, "--uuid=")
		case strings.HasPrefix(arg, "--basefolder="):
			values["basefolder"] = strings.TrimPrefix(arg, "--basefolder=")
		}
	}
	name, uuid := values["name"], values["UUID"]
	dir := filepath.Join(values["basefolder"], name)
	values["CfgFile"] = filepath.Join(dir, name+".vbox")
	values["SnapFldr"] = filepath.Join(dir, "Snapshots")
	values["LogFldr"] = filepath.Join(dir, "Logs")
	values["NvramFile"] = filepath.Join(dir, name+".nvram")
	values["nic1"] = "nat"
	values["cableconnected1"] = "on"
	for slot := 2; slot <= 8; slot++ {
		values[fmt.Sprintf("nic%d", slot)] = "none"
	}
	disk := filepath.Join(dir, name+".vdi")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	if err := os.WriteFile(values["CfgFile"], []byte("<vbox/>"), 0600); err != nil {
		return "", err
	}
	if err := os.WriteFile(disk, []byte("vdi"), 0600); err != nil {
		return "", err
	}
	values[`"SATA-0-0"`] = disk
	values[`"SATA-ImageUUID-0-0"`] = imageID(uuid)
	f.info[uuid] = values
	f.disks[uuid] = disk
	f.registered = append(f.registered, name+" "+uuid)
	return "", nil
}

func (f *fakeVBox) modify(args []string) (string, error) {
	values, ok := f.info[args[1]]
	if !ok {
		return "", fmt.Errorf("machine %s not found", args[1])
	}
	for i := 2; i < len(args); i++ {
		key := args[i]
		if key == "--natpf1" && i+1 < len(args) {
			rule := args[i+1]
			i++
			if rule == "delete" && i+1 < len(args) {
				name := args[i+1]
				i++
				for field, value := range values {
					if strings.HasPrefix(field, "Forwarding(") && strings.HasPrefix(value, name+",") {
						delete(values, field)
					}
				}
				continue
			}
			values["Forwarding(0)"] = rule
			continue
		}
		if i+1 >= len(args) {
			continue
		}
		value := args[i+1]
		i++
		switch key {
		case "--groups":
			if value != values["groups"] && value != "/" {
				if err := f.relocate(values, value); err != nil {
					return "", err
				}
			}
			values["groups"] = value
		case "--intnet2", "--intnet3":
			values[strings.TrimPrefix(key, "--")] = value
		case "--nic1", "--nic2", "--nic3", "--nic4", "--nic5", "--nic6", "--nic7", "--nic8":
			values[strings.TrimPrefix(key, "--")] = value
		case "--cableconnected1", "--cableconnected2", "--cableconnected3":
			values[strings.TrimPrefix(key, "--")] = value
		}
	}
	return "", nil
}

// relocate mimics VirtualBox moving a clone into its group directory.
func (f *fakeVBox) relocate(values map[string]string, group string) error {
	name := values["name"]
	dir := filepath.Join(values["basefolder"], strings.TrimPrefix(group, "/"), name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	disk := values[`"SATA-0-0"`]
	newDisk := filepath.Join(dir, name+".vdi")
	if disk != "" {
		if err := os.Rename(disk, newDisk); err != nil {
			return err
		}
		values[`"SATA-0-0"`] = newDisk
		for uuid, path := range f.disks {
			if path == disk {
				f.disks[uuid] = newDisk
			}
		}
	}
	oldConfig := values["CfgFile"]
	if err := os.Rename(oldConfig, filepath.Join(dir, name+".vbox")); err != nil && !os.IsNotExist(err) {
		return err
	}
	values["CfgFile"] = filepath.Join(dir, name+".vbox")
	values["SnapFldr"] = filepath.Join(dir, "Snapshots")
	values["LogFldr"] = filepath.Join(dir, "Logs")
	values["NvramFile"] = filepath.Join(dir, name+".nvram")
	return nil
}

func imageID(uuid string) string {
	if len(uuid) != len("00000000-0000-4000-8000-000000000000") {
		return "bbbbbbbb-0000-4000-8000-000000000000"
	}
	return "bbbbbbbb" + uuid[8:]
}

// inventoryConfig returns a valid configuration for ownership tests.
func inventoryConfig() labConfig {
	return labConfig{
		Version: 1, Name: "vmlab-test", Provider: "virtualbox",
		Topology: "three-vm-ns3-gateway-v1", Workload: "https-file-v1",
		PayloadSHA: strings.Repeat("a", 64),
		Roles: map[string]roleConfig{
			"client":  {Template: "vmlab-client", Snapshot: "11111111-1111-4111-8111-111111111111", CPU: 1, Memory: 512, Port: 2201, Fingerprint: "SHA256:" + strings.Repeat("A", 43)},
			"network": {Template: "vmlab-network", Snapshot: "22222222-2222-4222-8222-222222222222", CPU: 1, Memory: 512, Port: 2202, Fingerprint: "SHA256:" + strings.Repeat("B", 43)},
			"server":  {Template: "vmlab-server", Snapshot: "33333333-3333-4333-8333-333333333333", CPU: 1, Memory: 512, Port: 2203, Fingerprint: "SHA256:" + strings.Repeat("C", 43)},
		},
	}
}

// configuredInventory creates three owned, powered-off clones with complete
// topology and on-disk resources.
func configuredInventory(t *testing.T, root string, cfg labConfig) (*fakeVBox, []Machine) {
	t.Helper()
	box := newFakeVBox()
	var machines []Machine
	for _, role := range roles {
		uuid := fmt.Sprintf("00000000-0000-4000-8000-0000000000%02d", len(machines)+1)
		m := Machine{Role: role, UUID: uuid, Name: cfg.Name + "-" + role}
		dir := filepath.Join(root, "projects", cfg.Name, "machines", cfg.Name, m.Name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		disk := filepath.Join(dir, m.Name+".vdi")
		if err := os.WriteFile(filepath.Join(dir, m.Name+".vbox"), []byte("<vbox/>"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(disk, []byte("vdi"), 0600); err != nil {
			t.Fatal(err)
		}
		values := map[string]string{
			"name": m.Name, "UUID": uuid, "groups": "/" + cfg.Name, "VMState": "poweroff",
			"CfgFile":  filepath.Join(dir, m.Name+".vbox"),
			"SnapFldr": filepath.Join(dir, "Snapshots"), "LogFldr": filepath.Join(dir, "Logs"),
			"NvramFile": filepath.Join(dir, m.Name+".nvram"),
			"nic1":      "nat", "nic2": "intnet",
			"cableconnected1": "on", "cableconnected2": "on",
			"Forwarding(0)": fmt.Sprintf("vmlab-ssh,tcp,127.0.0.1,%d,,22", cfg.Roles[role].Port),
			`"IDE-0-0"`:     "emptydrive", `"SATA-discard-0-0"`: "off", `"IDE-tempeject-0-0"`: "off", "storagecontrollername0": "SATA",
			`"SATA-0-0"`: disk, `"SATA-ImageUUID-0-0"`: imageID(uuid),
		}
		for slot := 3; slot <= 8; slot++ {
			values[fmt.Sprintf("nic%d", slot)] = "none"
		}
		switch role {
		case "client":
			values["intnet2"] = cfg.Name + "-data-left"
		case "server":
			values["intnet2"] = cfg.Name + "-data-right"
		case "network":
			values["intnet2"] = cfg.Name + "-data-left"
			values["nic3"] = "intnet"
			values["intnet3"] = cfg.Name + "-data-right"
			values["cableconnected3"] = "on"
		}
		box.put(uuid, values)
		box.registered = append(box.registered, m.Name+" "+uuid)
		box.disks[uuid] = disk
		box.media[imageID(uuid)] = fmt.Sprintf("UUID: %s\nParent UUID: base\nType: normal (base)\nLocation: %s\nIn use by VMs: %s (UUID: %s)\nChild UUIDs: \n",
			imageID(uuid), disk, m.Name, uuid)
		machines = append(machines, m)
	}
	return box, machines
}

// inventoryProject records the configuration and machines in a temporary
// project database so the core can open it.
func inventoryProject(t *testing.T, root string, cfg labConfig, machines []Machine) *projectStore {
	t.Helper()
	ctx := context.Background()
	s, err := openProject(ctx, root, cfg.Name, true)
	if err != nil {
		t.Fatal(err)
	}
	config, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("INSERT INTO project(name,config) VALUES (?,?)", cfg.Name, string(config)); err != nil {
		t.Fatal(err)
	}
	for _, m := range machines {
		if _, err := s.db.Exec("INSERT INTO machine VALUES (?,?,?)", m.Role, m.UUID, m.Name); err != nil {
			t.Fatal(err)
		}
	}
	return s
}
