package gui

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"vmlab/internal/vmlab"
)

func newTestAdapter(t *testing.T) (*Adapter, string) {
	t.Helper()
	root := t.TempDir()
	plans := t.TempDir()
	return newAdapterAt(t, root, plans), plans
}

func newAdapterAt(t *testing.T, root, plans string) *Adapter {
	t.Helper()
	adapter, err := New(root, plans, filepath.Join(plans, "lab.json"), filepath.Join("stand", "build-model.sh"), filepath.Join("stand", "vmlab-gateway.cc"), nil)
	if err != nil {
		t.Fatal(err)
	}
	adapter.SetContext(context.Background())
	return adapter
}

func TestAdapterRootAndDefaults(t *testing.T) {
	adapter, plans := newTestAdapter(t)
	if !filepath.IsAbs(adapter.Root()) {
		t.Fatalf("root is not absolute: %s", adapter.Root())
	}
	defaults := adapter.Defaults()
	if defaults.Root != adapter.Root() || defaults.PlansDir != plans || defaults.SeriesAPlan != filepath.Join(plans, "series-a.json") {
		t.Fatalf("defaults: %+v", defaults)
	}
	projects, err := adapter.Projects()
	if err != nil || len(projects) != 0 {
		t.Fatalf("empty root must have no projects: %v, %v", projects, err)
	}
	t.Chdir(t.TempDir())
	if projects, err := adapter.Projects(); err != nil || len(projects) != 0 {
		t.Fatalf("the explicit root must work from another directory: %v, %v", projects, err)
	}
}

func TestAdapterResolvesRelativeInputsFromRoot(t *testing.T) {
	root := t.TempDir()
	t.Chdir(t.TempDir())
	adapter, err := New(root, "examples", "lab.json", "stand/build-model.sh", "stand/vmlab-gateway.cc", nil)
	if err != nil {
		t.Fatal(err)
	}
	defaults := adapter.Defaults()
	if defaults.Config != filepath.Join(root, "lab.json") || defaults.SeriesAPlan != filepath.Join(root, "examples", "series-a.json") {
		t.Fatalf("defaults: %+v", defaults)
	}
}

func TestAdapterListsPlansAndValidatesForm(t *testing.T) {
	adapter, plans := newTestAdapter(t)
	valid := filepath.Join(plans, "series-a.json")
	if err := os.WriteFile(valid, []byte(`{"schema_version":1,"channel_delay_one_way_ms":[0],"channel_rate_mbps":[10],"loss_per_direction_pct":[0],"repeats":2,"random_seed":100,"run_timeout_s":120,"parallelism":1,"quality_profile":"validated-local-v1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	invalid := filepath.Join(plans, "bad.json")
	if err := os.WriteFile(invalid, []byte(`{"schema_version":1,"channel_delay_one_way_ms":[1],"channel_rate_mbps":[10],"loss_per_direction_pct":[0],"repeats":2,"random_seed":100,"run_timeout_s":120,"parallelism":1,"quality_profile":"validated-local-v1"}`), 0600); err != nil {
		t.Fatal(err)
	}
	views, err := adapter.Plans()
	if err != nil || len(views) != 2 {
		t.Fatalf("plans: %+v, %v", views, err)
	}
	for _, view := range views {
		if view.Name == "bad.json" && view.Error == "" {
			t.Fatal("an invalid plan must carry its error")
		}
		if view.Name == "series-a.json" && view.Plan.Repeats != 2 {
			t.Fatalf("valid plan was not parsed: %+v", view)
		}
	}
	if message := adapter.ValidatePlan(vmlab.DefaultPlanForm()); message != "" {
		t.Fatalf("default form rejected: %s", message)
	}
	form := vmlab.DefaultPlanForm()
	form.DelayMS = 1
	if message := adapter.ValidatePlan(form); !strings.Contains(message, "validated-local-v1") {
		t.Fatalf("unapproved delay must be rejected: %q", message)
	}
}

func TestAdapterRejectsFilesOutsideRoot(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	if err := os.MkdirAll(filepath.Join(adapter.Root(), "projects", "vmlab-test"), 0700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := adapter.OpenPath("vmlab-test", outside); err == nil || !strings.Contains(err.Error(), "вне выбранного проекта") {
		t.Fatalf("a file outside the data root must be rejected, got %v", err)
	}
	foreign := filepath.Join(adapter.Root(), "projects", "other", "report.html")
	if err := os.MkdirAll(filepath.Dir(foreign), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := adapter.OpenPath("vmlab-test", foreign); err == nil || !strings.Contains(err.Error(), "вне выбранного проекта") {
		t.Fatalf("a file of another project must be rejected, got %v", err)
	}
	report := filepath.Join(adapter.Root(), "projects", "vmlab-test", "reports", "with spaces & a marker.html")
	if err := os.MkdirAll(filepath.Dir(report), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(report, []byte("report"), 0600); err != nil {
		t.Fatal(err)
	}
	if validated, err := adapter.materialPath("vmlab-test", report); err != nil || !strings.EqualFold(validated, report) {
		t.Fatalf("the selected report must resolve as one path, got %s, %v", validated, err)
	}
}

func TestAdapterRejectsConcurrentOperation(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	adapter.mu.Lock()
	adapter.current = "Подготовка стенда"
	adapter.mu.Unlock()
	if _, err := adapter.Environment("missing.json", "missing.sh", "missing.cc"); err == nil || !strings.Contains(err.Error(), "уже выполняется") {
		t.Fatalf("a second operation must be refused, got %v", err)
	}
}

func TestAdapterCancelWithoutOperation(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	if adapter.Cancel() {
		t.Fatal("cancel without a running operation must return false")
	}
}

func TestBindingNamespaceMatchesFrontend(t *testing.T) {
	typ := reflect.TypeOf(&Adapter{})
	name := typ.Elem().Name()
	namespace := strings.TrimSuffix(typ.Elem().String(), "."+name)
	if namespace != "gui" || name != "Adapter" {
		t.Fatalf("Wails binding namespace is %q.%s; frontend expects window.go.gui.Adapter", namespace, name)
	}
}
