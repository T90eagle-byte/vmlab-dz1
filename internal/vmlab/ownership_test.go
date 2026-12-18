package vmlab

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func coreWithFake(t *testing.T, root string, box *fakeVBox) *Core {
	t.Helper()
	core, err := New(Options{Root: root})
	if err != nil {
		t.Fatal(err)
	}
	core.box = virtualBox{run: box.run}
	return core
}

func writeConfig(t *testing.T, cfg labConfig) string {
	t.Helper()
	data, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lab.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func addTemplates(box *fakeVBox, cfg labConfig) {
	for i, role := range roles {
		r := cfg.Roles[role]
		uuid := "aaaaaaaa-0000-4000-8000-00000000000" + string(rune('0'+i))
		box.info[r.Template] = map[string]string{"UUID": uuid, "name": r.Template, "groups": "/"}
		box.snapshots[uuid] = "SnapshotUUID=" + `"` + r.Snapshot + `"` + "\nSnapshotName=\"ready\"\n"
	}
}

func TestDestroyPlanAndDestroyOwnedInventory(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)

	plan, err := core.PlanDestroy(ctx, cfg.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Devices) != 3 {
		t.Fatalf("devices=%d", len(plan.Devices))
	}
	byRole := map[string]Deletion{}
	for _, device := range plan.Devices {
		byRole[device.VM.Role] = device
	}
	if got := byRole["client"].Networks; len(got) != 1 || got[0] != cfg.Name+"-data-left" {
		t.Fatalf("client networks: %v", got)
	}
	if got := byRole["network"].Networks; len(got) != 2 || got[0] != cfg.Name+"-data-left" || got[1] != cfg.Name+"-data-right" {
		t.Fatalf("network networks: %v", got)
	}
	if got := byRole["server"].Forward; got != "vmlab-ssh,tcp,127.0.0.1,2203,,22" {
		t.Fatalf("server NAT: %v", got)
	}
	if err := core.Destroy(ctx, plan, cfg.Name); err != nil {
		t.Fatal(err)
	}
	if calls := box.commands("unregistervm"); len(calls) != 3 {
		t.Fatalf("unregistervm calls: %v", calls)
	}
	for _, device := range plan.Devices {
		if _, err := os.Stat(device.Disk); !os.IsNotExist(err) {
			t.Fatalf("disk %s still exists", device.Disk)
		}
	}
}

func TestDestroyPlanRejectsSwappedNetworks(t *testing.T) {
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	network := machines[1]
	info := box.info[network.UUID]
	info["intnet2"], info["intnet3"] = info["intnet3"], info["intnet2"]
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	_, err := core.PlanDestroy(context.Background(), cfg.Name)
	if err == nil || !strings.Contains(err.Error(), "intnet2") {
		t.Fatalf("swapped networks must be reported, got %v", err)
	}
	if calls := box.commands("unregistervm"); len(calls) != 0 {
		t.Fatalf("no removal may be attempted: %v", calls)
	}
}

func TestDestroyPlanRejectsMissingAdapter(t *testing.T) {
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	box.info[machines[0].UUID]["nic2"] = "none"
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	if _, err := core.PlanDestroy(context.Background(), cfg.Name); err == nil || !strings.Contains(err.Error(), "nic2") {
		t.Fatalf("a missing adapter must be reported, got %v", err)
	}
}

func TestDestroyPlanRejectsExtraDisk(t *testing.T) {
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	extra := filepath.Join(filepath.Dir(box.disks[machines[0].UUID]), "extra.vdi")
	if err := os.WriteFile(extra, []byte("vdi"), 0600); err != nil {
		t.Fatal(err)
	}
	box.info[machines[0].UUID][`"SATA-0-1"`] = extra
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	if _, err := core.PlanDestroy(context.Background(), cfg.Name); err == nil {
		t.Fatal("an additional disk must be rejected")
	}
}

func TestDestroyPlanRejectsSnapshot(t *testing.T) {
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	box.snapshots[machines[2].UUID] = "SnapshotUUID=\"x\"\nSnapshotName=\"saved\"\n"
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	if _, err := core.PlanDestroy(context.Background(), cfg.Name); err == nil || !strings.Contains(err.Error(), "snapshot") {
		t.Fatalf("a snapshot must block destroy, got %v", err)
	}
}

func TestDestroyRejectsPlanChangedAfterConfirmation(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	plan, err := core.PlanDestroy(ctx, cfg.Name)
	if err != nil {
		t.Fatal(err)
	}
	// Another operator changes the SSH port after the plan was shown.
	changed := cfg
	changed.Roles = map[string]roleConfig{}
	for role, value := range cfg.Roles {
		changed.Roles[role] = value
	}
	client := changed.Roles["client"]
	client.Port = 2299
	changed.Roles["client"] = client
	config, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := openProject(ctx, root, cfg.Name, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.db.Exec("UPDATE project SET config=?", string(config)); err != nil {
		t.Fatal(err)
	}
	s2.close()
	box.info[machines[0].UUID]["Forwarding(0)"] = "vmlab-ssh,tcp,127.0.0.1,2299,,22"
	err = core.Destroy(ctx, plan, cfg.Name)
	if err == nil || !strings.Contains(err.Error(), "changed after confirmation") {
		t.Fatalf("a changed plan must stop destroy, got %v", err)
	}
	if calls := box.commands("unregistervm"); len(calls) != 0 {
		t.Fatalf("no removal may be attempted: %v", calls)
	}
}

func TestUpRejectsRunningCloneWithWrongTopology(t *testing.T) {
	root := t.TempDir()
	cfg := inventoryConfig()
	box, machines := configuredInventory(t, root, cfg)
	addTemplates(box, cfg)
	box.info[machines[0].UUID]["VMState"] = "running"
	box.info[machines[0].UUID]["intnet2"] = cfg.Name + "-data-right"
	s := inventoryProject(t, root, cfg, machines)
	s.close()
	core := coreWithFake(t, root, box)
	_, err := core.Up(context.Background(), UpInput{Config: writeConfig(t, cfg)})
	if err == nil || !strings.Contains(err.Error(), "intnet2") {
		t.Fatalf("a running clone with a foreign network must be rejected, got %v", err)
	}
	if calls := append(box.commands("clonevm"), box.commands("startvm")...); len(calls) != 0 {
		t.Fatalf("provisioning must not continue: %v", calls)
	}
}

func TestUpConfiguresFreshRegistration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	core := coreWithFake(t, root, box)
	result, err := core.Up(ctx, UpInput{Config: writeConfig(t, cfg)})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Machines) != 3 {
		t.Fatalf("machines=%d", len(result.Machines))
	}
	if calls := box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("clonevm calls: %v", calls)
	}
	if calls := box.commands("startvm"); len(calls) != 3 {
		t.Fatalf("startvm calls: %v", calls)
	}
	for _, machine := range result.Machines {
		info := box.info[machine.UUID]
		if info["groups"] != "/"+cfg.Name || info["VMState"] != "running" {
			t.Fatalf("%s was not configured: groups=%q state=%q", machine.Role, info["groups"], info["VMState"])
		}
		if err := topology(&projectStore{dir: filepath.Join(root, "projects", cfg.Name)}, machine, cfg, info); err != nil {
			t.Fatalf("%s topology after configure: %v", machine.Role, err)
		}
	}
}

func TestUpResumesAfterInterruptedRegistration(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	cfg := inventoryConfig()
	box := newFakeVBox()
	addTemplates(box, cfg)
	core := coreWithFake(t, root, box)
	configPath := writeConfig(t, cfg)
	if _, err := core.Up(ctx, UpInput{Config: configPath, HaltAfterFirstClone: true}); err == nil {
		t.Fatal("the P2 interruption must stop after the first registration")
	}
	if calls := box.commands("clonevm"); len(calls) != 1 {
		t.Fatalf("clonevm calls after interruption: %v", calls)
	}
	result, err := core.Up(ctx, UpInput{Config: configPath})
	if err != nil {
		t.Fatalf("repeating up must finish the interrupted deployment: %v", err)
	}
	if calls := box.commands("clonevm"); len(calls) != 3 {
		t.Fatalf("clonevm calls after the repeat: %v", calls)
	}
	if len(result.Machines) != 3 {
		t.Fatalf("machines=%d", len(result.Machines))
	}
	first := result.Machines[0]
	if box.info[first.UUID]["groups"] != "/"+cfg.Name || box.info[first.UUID]["VMState"] != "running" {
		t.Fatalf("the clone registered before the interruption was not finished")
	}
}
