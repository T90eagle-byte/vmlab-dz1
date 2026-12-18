// Package gui adapts the shared vmlab core for the local Wails application.
// It contains no experiment logic: every operation is a thin, structured call
// into internal/vmlab, so the CLI and the window use the same database, locks
// and acceptance rules.
package gui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"vmlab/internal/vmlab"
)

var projectNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)

// Adapter is bound to Wails and exposes the operations of the window.
type Adapter struct {
	core          *vmlab.Core
	root          string
	plansDir      string
	defaultConfig string
	buildScript   string
	scenarioFile  string
	events        func(string, any)

	mu      sync.Mutex
	ctx     context.Context
	cancel  context.CancelFunc
	current string
}

// Defaults are the paths shown by the window on first start.
type Defaults struct {
	Root        string
	Config      string
	BuildScript string
	Scenario    string
	ControlPlan string
	SeriesAPlan string
	SeriesBPlan string
	PlansDir    string
}

// PlanView is one plan file available for selection.
type PlanView struct {
	Name  string
	Path  string
	Plan  vmlab.ExperimentPlan
	Error string
}

// New creates the adapter for one explicit data root.
func New(root, plansDir, defaultConfig, buildScript, scenarioFile string, events func(string, any)) (*Adapter, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	a := &Adapter{root: abs, events: events}
	a.plansDir, a.defaultConfig = a.resolve(plansDir), a.resolve(defaultConfig)
	a.buildScript, a.scenarioFile = a.resolve(buildScript), a.resolve(scenarioFile)
	core, err := vmlab.New(vmlab.Options{
		Root: abs,
		Events: func(event vmlab.Event) {
			a.emit("core-event", event)
		},
		Halt: func(int) {},
	})
	if err != nil {
		return nil, err
	}
	a.core = core
	return a, nil
}

func (a *Adapter) resolve(name string) string {
	if name == "" || filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(a.root, name)
}

// SetContext installs the Wails runtime context used for events and contexts.
func (a *Adapter) SetContext(ctx context.Context) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ctx = ctx
}

func (a *Adapter) emit(name string, data any) {
	a.mu.Lock()
	handler := a.events
	a.mu.Unlock()
	if handler != nil {
		handler(name, data)
	}
}

// Root reports the selected data root.
func (a *Adapter) Root() string { return a.root }

// Defaults reports the configured paths of the window.
func (a *Adapter) Defaults() Defaults {
	return Defaults{
		Root: a.root, Config: a.defaultConfig, BuildScript: a.buildScript, Scenario: a.scenarioFile,
		ControlPlan: filepath.Join(a.plansDir, "control-a.json"), SeriesAPlan: filepath.Join(a.plansDir, "series-a.json"),
		SeriesBPlan: filepath.Join(a.plansDir, "series-b.json"), PlansDir: a.plansDir,
	}
}

// Plans lists the plan files of the configured directory.
func (a *Adapter) Plans() ([]PlanView, error) {
	entries, err := os.ReadDir(a.plansDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []PlanView{}, nil
		}
		return nil, err
	}
	var out []PlanView
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		path := filepath.Join(a.plansDir, entry.Name())
		view := PlanView{Name: entry.Name(), Path: path}
		plan, err := vmlab.LoadPlan(path)
		if err != nil {
			view.Error = err.Error()
		} else {
			view.Plan = plan
		}
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Projects lists the projects under the selected root.
func (a *Adapter) Projects() ([]vmlab.ProjectInfo, error) {
	return a.core.Projects(a.context())
}

// Series lists the series of a project.
func (a *Adapter) Series(project string) ([]vmlab.SeriesInfo, error) {
	return a.core.Series(a.context(), project)
}

// SeriesDetail reports attempts, verification and stored snapshots.
func (a *Adapter) SeriesDetail(project, series string) (vmlab.SeriesDetail, error) {
	return a.core.SeriesDetail(a.context(), project, series)
}

// Snapshots lists the stored report snapshots of a project.
func (a *Adapter) Snapshots(project string) ([]vmlab.SnapshotInfo, error) {
	return a.core.Snapshots(a.context(), project)
}

// Environment checks the stand without changing it.
func (a *Adapter) Environment(configPath, buildScript, scenario string) (vmlab.EnvironmentStatus, error) {
	var status vmlab.EnvironmentStatus
	err := a.operation("Проверка окружения", func(ctx context.Context) error {
		var err error
		status, err = a.core.CheckEnvironment(ctx, vmlab.EnvironmentInput{Config: a.resolve(configPath), BuildScript: a.resolve(buildScript), ScenarioFile: a.resolve(scenario)})
		return err
	})
	return status, err
}

// Prepare performs the full stand preparation.
func (a *Adapter) Prepare(configPath, buildScript, scenario string) (vmlab.PrepareResult, error) {
	var result vmlab.PrepareResult
	err := a.operation("Подготовка стенда", func(ctx context.Context) error {
		var err error
		result, err = a.core.Prepare(ctx, vmlab.PrepareInput{Config: a.resolve(configPath), BuildScript: a.resolve(buildScript), ScenarioFile: a.resolve(scenario)})
		return err
	})
	return result, err
}

// Inspect verifies SSH and the stand roles.
func (a *Adapter) Inspect(project string) ([]vmlab.GuestStatus, error) {
	return a.core.Inspect(a.context(), project)
}

// Down stops the project clones.
func (a *Adapter) Down(project string) error {
	return a.operation("Выключение стенда", func(ctx context.Context) error {
		return a.core.Down(ctx, project)
	})
}

// Demo runs the approved control → A → B demonstration.
func (a *Adapter) Demo(project, controlPlan, seriesAPlan, seriesBPlan, rtt string) (vmlab.DemoResult, error) {
	var result vmlab.DemoResult
	err := a.operation("Демонстрация", func(ctx context.Context) error {
		var err error
		result, err = a.core.Demo(ctx, vmlab.DemoInput{Project: project, ControlPlan: a.resolve(controlPlan), SeriesAPlan: a.resolve(seriesAPlan), SeriesBPlan: a.resolve(seriesBPlan), RTTPath: a.resolve(rtt)})
		return err
	})
	return result, err
}

// ValidatePlan checks the form with the same limits as the CLI.
func (a *Adapter) ValidatePlan(form vmlab.PlanForm) string {
	if err := vmlab.ValidatePlanForm(form); err != nil {
		return err.Error()
	}
	return ""
}

// Run executes a custom plan of the approved profile.
func (a *Adapter) Run(project string, form vmlab.PlanForm) (vmlab.SeriesResult, error) {
	var result vmlab.SeriesResult
	err := a.operation("Пользовательский эксперимент", func(ctx context.Context) error {
		var err error
		result, err = a.core.RunPlan(ctx, project, form)
		return err
	})
	return result, err
}

// Status reads the series without taking the project lock.
func (a *Adapter) Status(project, series string) (vmlab.SeriesSnapshot, error) {
	return a.core.Status(a.context(), project, series)
}

// Stop requests the active attempt of the series to stop.
func (a *Adapter) Stop(project, series string) error {
	return a.core.Stop(a.context(), project, series)
}

// Resume reconciles unfinished attempts and repeats missing runs.
func (a *Adapter) Resume(project, series string) (vmlab.SeriesResult, error) {
	var result vmlab.SeriesResult
	err := a.operation("Возобновление серии", func(ctx context.Context) error {
		var err error
		result, err = a.core.Resume(ctx, vmlab.RunInput{Project: project, Series: series})
		return err
	})
	return result, err
}

// Report stores and renders a new snapshot of the series.
func (a *Adapter) Report(project, series, rtt string) (vmlab.ReportResult, error) {
	var result vmlab.ReportResult
	err := a.operation("Формирование отчёта", func(ctx context.Context) error {
		var err error
		result, err = a.core.Report(ctx, project, series, a.resolve(rtt))
		return err
	})
	return result, err
}

// CompareSnapshots compares exactly the two chosen snapshots.
func (a *Adapter) CompareSnapshots(base, candidate string) (vmlab.ComparisonDetails, error) {
	var details vmlab.ComparisonDetails
	err := a.operation("Сравнение снимков", func(ctx context.Context) error {
		var err error
		details, err = a.core.CompareSnapshotDetails(ctx, base, candidate)
		return err
	})
	return details, err
}

// AttemptFiles lists the primary materials of one attempt.
func (a *Adapter) AttemptFiles(project, attempt string) ([]vmlab.AttemptFile, error) {
	return a.core.AttemptFiles(a.context(), project, attempt)
}

// ReportFiles lists the rendered files of one snapshot.
func (a *Adapter) ReportFiles(project, snapshot string) ([]vmlab.AttemptFile, error) {
	return a.core.ReportFiles(a.context(), project, snapshot)
}

// OpenPath opens a report or artefact that belongs to the selected project.
// The path is resolved inside projects/<project>, so a window cannot open
// materials of another project through a manipulated path.
func (a *Adapter) OpenPath(project, path string) error {
	file, err := a.materialPath(project, path)
	if err != nil {
		return err
	}
	return openMaterial(file)
}

func (a *Adapter) materialPath(project, path string) (string, error) {
	if !projectNameRE.MatchString(project) {
		return "", errors.New("недопустимый идентификатор проекта")
	}
	abs, err := filepath.EvalSymlinks(a.resolve(path))
	if err != nil {
		return "", fmt.Errorf("файл недоступен: %w", err)
	}
	root, err := filepath.EvalSymlinks(a.root)
	if err != nil {
		return "", err
	}
	base := filepath.Join(root, "projects", project)
	relative, err := filepath.Rel(base, abs)
	if err != nil || (!strings.HasPrefix(relative, "reports"+string(filepath.Separator)) &&
		!strings.HasPrefix(relative, "series"+string(filepath.Separator))) {
		return "", errors.New("файл находится вне выбранного проекта или его материалов")
	}
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".html", ".csv", ".json", ".log", ".pcap", ".txt", ".tsv", ".exit", ".bin":
	default:
		return "", errors.New("формат файла не поддерживается")
	}
	info, err := os.Stat(abs)
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("материал недоступен")
	}
	return abs, nil
}

// Cancel asks the running operation to stop. It does not claim that guest jobs
// have finished; the operation reports the confirmed state itself.
func (a *Adapter) Cancel() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.cancel == nil {
		return false
	}
	a.cancel()
	return true
}

// CurrentOperation reports the operation holding the GUI's operation slot.
func (a *Adapter) CurrentOperation() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current
}

func (a *Adapter) context() context.Context {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ctx != nil {
		return a.ctx
	}
	return context.Background()
}

func (a *Adapter) operation(name string, fn func(context.Context) error) error {
	a.mu.Lock()
	if a.current != "" {
		current := a.current
		a.mu.Unlock()
		return fmt.Errorf("уже выполняется операция: %s", current)
	}
	base := a.ctx
	if base == nil {
		base = context.Background()
	}
	ctx, cancel := context.WithCancel(base)
	a.cancel, a.current = cancel, name
	a.mu.Unlock()
	a.emit("operation", map[string]any{"op": name, "state": "started"})
	err := fn(ctx)
	a.mu.Lock()
	a.cancel = nil
	a.current = ""
	a.mu.Unlock()
	state := "finished"
	if err != nil {
		state = "error"
	}
	a.emit("operation", map[string]any{"op": name, "state": state, "error": errorText(err)})
	cancel()
	return err
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
