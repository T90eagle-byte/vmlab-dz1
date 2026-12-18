package vmlab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ProjectInfo summarizes one project under the data root.
type ProjectInfo struct {
	Name     string
	Machines []Machine
	Ports    map[string]int
	Series   int
}

// SeriesInfo summarizes one stored series.
type SeriesInfo struct {
	ID        string
	Plan      ExperimentPlan
	Runs      int
	Valid     int
	CreatedAt string
}

// AttemptInfo reports one attempt recorded in the project database.
type AttemptInfo struct {
	ID          string
	Run         string
	Repeat      int
	Status      string
	StartedAt   string
	ManifestSHA string
	Reason      string
	Path        string
}

// SnapshotInfo describes one stored report snapshot.
type SnapshotInfo struct {
	ID      string
	Series  string
	Seq     int
	Digest  string
	Version int
	Path    string
	Plan    ExperimentPlan
}

// SeriesDetail combines the verified series view with raw attempt history.
type SeriesDetail struct {
	Series   string
	Plan     ExperimentPlan
	Snapshot SeriesSnapshot
	Attempts []AttemptInfo
	Reports  []SnapshotInfo
}

// SnapshotSummary is the numeric part of a stored snapshot.
type SnapshotSummary struct {
	Snapshot      string
	Series        string
	Path          string
	Planned       int
	Valid         int
	MedianTime    float64
	MedianGoodput float64
}

// ComparisonDetails reports the result of an explicit snapshot comparison.
type ComparisonDetails struct {
	Result     CompareResult
	Base       SnapshotSummary
	Candidate  SnapshotSummary
	Conditions []ProfileComparison
	Verdict    string
	HTML       string
	CSV        string
}

// PlanForm is the editable experiment description of the GUI.
type PlanForm struct {
	DelayMS     int     `json:"delay_ms"`
	RateMbps    int     `json:"rate_mbps"`
	LossPct     float64 `json:"loss_pct"`
	Repeats     int     `json:"repeats"`
	Seed        int     `json:"random_seed"`
	TimeoutS    int     `json:"run_timeout_s"`
	Parallelism int     `json:"parallelism"`
	Quality     string  `json:"quality_profile"`
}

// DefaultPlanForm returns the approved parameters of validated-local-v1.
func DefaultPlanForm() PlanForm {
	return PlanForm{DelayMS: 0, RateMbps: 10, LossPct: 0, Repeats: 2, Seed: 100, TimeoutS: 120, Parallelism: 1, Quality: "validated-local-v1"}
}

// ExperimentPlan converts the form into the core plan.
func (f PlanForm) ExperimentPlan() ExperimentPlan {
	if f.Quality == "" {
		f.Quality = "validated-local-v1"
	}
	return ExperimentPlan{
		Version: 1, Delay: []int{f.DelayMS}, Rate: []int{f.RateMbps}, Loss: []float64{f.LossPct},
		Repeats: f.Repeats, Seed: f.Seed, Timeout: f.TimeoutS, Parallelism: f.Parallelism, Quality: f.Quality,
	}
}

// LoadPlan reads and validates one plan file with the same rules as the CLI.
func LoadPlan(path string) (ExperimentPlan, error) {
	var plan ExperimentPlan
	if err := readJSON(path, &plan); err != nil {
		return plan, err
	}
	if err := plan.validate(); err != nil {
		return plan, err
	}
	if err := plan.executable(); err != nil {
		return plan, err
	}
	return plan, nil
}

// ValidatePlanForm applies the schema and profile limits that the CLI uses.
func ValidatePlanForm(form PlanForm) error {
	plan := form.ExperimentPlan()
	if err := plan.validate(); err != nil {
		return err
	}
	return plan.executable()
}

// Projects lists the projects available under the configured data root.
func (c *Core) Projects(ctx context.Context) ([]ProjectInfo, error) {
	entries, err := os.ReadDir(filepath.Join(c.root, "projects"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []ProjectInfo{}, nil
		}
		return nil, err
	}
	var projects []ProjectInfo
	for _, entry := range entries {
		if !entry.IsDir() || !nameRE.MatchString(entry.Name()) {
			continue
		}
		if _, err := os.Stat(filepath.Join(c.root, "projects", entry.Name(), "state.sqlite")); err != nil {
			continue
		}
		s, err := openProjectReadOnly(ctx, c.root, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("project %s: %w", entry.Name(), err)
		}
		cfg, err := s.configuration(ctx, entry.Name())
		if err != nil {
			s.close()
			return nil, err
		}
		machines, err := s.machines(ctx)
		if err != nil {
			s.close()
			return nil, err
		}
		var series int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM series").Scan(&series); err != nil {
			s.close()
			return nil, err
		}
		info := ProjectInfo{Name: entry.Name(), Machines: machines, Ports: map[string]int{}, Series: series}
		for role, value := range cfg.Roles {
			info.Ports[role] = value.Port
		}
		projects = append(projects, info)
		s.close()
	}
	sort.Slice(projects, func(i, j int) bool { return projects[i].Name < projects[j].Name })
	return projects, nil
}

// Series lists the series of one project in reverse creation order.
func (c *Core) Series(ctx context.Context, project string) ([]SeriesInfo, error) {
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return nil, err
	}
	defer s.close()
	rows, err := s.db.QueryContext(ctx, `
SELECT s.id,s.plan,
 (SELECT count(*) FROM run r WHERE r.series_id=s.id),
 (SELECT count(DISTINCT r.id) FROM run r JOIN attempt a ON a.run_id=r.id WHERE r.series_id=s.id AND a.status='succeeded'),
 coalesce((SELECT min(e.at) FROM event e JOIN attempt a ON a.id=e.attempt_id JOIN run r ON r.id=a.run_id WHERE r.series_id=s.id),'')
FROM series s ORDER BY s.rowid DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SeriesInfo
	for rows.Next() {
		var item SeriesInfo
		var raw string
		if err := rows.Scan(&item.ID, &raw, &item.Runs, &item.Valid, &item.CreatedAt); err != nil {
			return nil, err
		}
		if err := jsonUnmarshalPlan(raw, &item.Plan); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// SeriesDetail reads the verified series view, raw attempts and stored reports.
func (c *Core) SeriesDetail(ctx context.Context, project, series string) (SeriesDetail, error) {
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return SeriesDetail{}, err
	}
	defer s.close()
	plan, err := s.seriesPlan(ctx, series)
	if err != nil {
		return SeriesDetail{}, err
	}
	snapshot, err := s.seriesResults(ctx, series)
	if err != nil {
		return SeriesDetail{}, err
	}
	detail := SeriesDetail{Series: series, Plan: plan, Snapshot: snapshot}
	rows, err := s.db.QueryContext(ctx, `
SELECT a.id,r.id,r.repeat_no,a.status,a.started_at,coalesce(a.manifest_sha256,''),
 coalesce((SELECT e.detail FROM event e WHERE e.attempt_id=a.id ORDER BY e.id DESC LIMIT 1),'')
FROM attempt a JOIN run r ON r.id=a.run_id WHERE r.series_id=? ORDER BY a.rowid`, series)
	if err != nil {
		return detail, err
	}
	for rows.Next() {
		var item AttemptInfo
		if err := rows.Scan(&item.ID, &item.Run, &item.Repeat, &item.Status, &item.StartedAt, &item.ManifestSHA, &item.Reason); err != nil {
			rows.Close()
			return detail, err
		}
		item.Path = filepath.ToSlash(filepath.Join("series", series, "runs", item.Run, "attempts", item.ID))
		detail.Attempts = append(detail.Attempts, item)
	}
	if err := rows.Close(); err != nil {
		return detail, err
	}
	reports, err := s.snapshots(ctx, series)
	if err != nil {
		return detail, err
	}
	detail.Reports = reports
	return detail, nil
}

// Snapshots lists all stored report snapshots of a project.
func (c *Core) Snapshots(ctx context.Context, project string) ([]SnapshotInfo, error) {
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return nil, err
	}
	defer s.close()
	return s.snapshots(ctx, "")
}

func (s *projectStore) snapshots(ctx context.Context, series string) ([]SnapshotInfo, error) {
	query := "SELECT seq,id,series_id,digest FROM report_snapshot"
	var args []any
	if series != "" {
		query += " WHERE series_id=?"
		args = append(args, series)
	}
	query += " ORDER BY seq DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SnapshotInfo
	for rows.Next() {
		var item SnapshotInfo
		if err := rows.Scan(&item.Seq, &item.ID, &item.Series, &item.Digest); err != nil {
			return nil, err
		}
		dir := filepath.Join(s.dir, "reports", item.Series, item.ID)
		item.Path = dir
		var snapshot SeriesSnapshot
		if err := readJSON(filepath.Join(dir, "snapshot.json"), &snapshot); err == nil {
			item.Version, item.Plan = snapshot.Version, snapshot.Plan
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func jsonUnmarshalPlan(raw string, plan *ExperimentPlan) error {
	return json.Unmarshal([]byte(raw), plan)
}

// RunPlan validates and runs one custom plan under the project lock.
func (c *Core) RunPlan(ctx context.Context, project string, form PlanForm) (SeriesResult, error) {
	plan := form.ExperimentPlan()
	if err := plan.validate(); err != nil {
		return SeriesResult{}, err
	}
	if err := plan.executable(); err != nil {
		return SeriesResult{}, err
	}
	s, err := openProject(ctx, c.root, project, false)
	if err != nil {
		return SeriesResult{}, err
	}
	s.core = c
	defer s.close()
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return SeriesResult{}, err
	}
	id, err := executeSeriesPlan(ctx, c.box, s, cfg, plan, "", false)
	return SeriesResult{Series: id}, err
}

// CompareSnapshotDetails compares two explicit snapshots and returns the
// numbers, condition verdict and paths of the generated files.
func (c *Core) CompareSnapshotDetails(ctx context.Context, base, candidate string) (ComparisonDetails, error) {
	var details ComparisonDetails
	a, err := loadSnapshot(ctx, c.root, base, true)
	if err != nil {
		return details, err
	}
	b, err := loadSnapshot(ctx, c.root, candidate, true)
	if err != nil {
		return details, err
	}
	comparison, err := compareReports(a, b)
	if err != nil {
		return details, err
	}
	details.Result = comparison
	details.HTML = filepath.Join(comparison.Path, "compare.html")
	details.CSV = filepath.Join(comparison.Path, "compare.csv")
	details.Base = snapshotSummary(a)
	details.Candidate = snapshotSummary(b)
	details.Conditions = compareConditions(a.Profile, b.Profile)
	details.Verdict = conditionsVerdict(details.Conditions)
	return details, nil
}

func snapshotSummary(report savedReport) SnapshotSummary {
	valid, time, goodput := report.numbers()
	return SnapshotSummary{Snapshot: report.ID, Series: report.Series,
		Path:    filepath.Join(report.root, "projects", report.project, "reports", report.Series, report.ID),
		Planned: report.Plan.Repeats, Valid: valid, MedianTime: time, MedianGoodput: goodput}
}

// AttemptFiles lists the primary materials of one attempt and whether they are
// present. The attempt must belong to the project and series in the database.
func (c *Core) AttemptFiles(ctx context.Context, project, attempt string) ([]AttemptFile, error) {
	if !uuidRE.MatchString(attempt) {
		return nil, errors.New("invalid attempt ID")
	}
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var series, run string
	if err := s.db.QueryRowContext(ctx, `SELECT r.series_id,r.id FROM attempt a JOIN run r ON r.id=a.run_id WHERE a.id=?`, attempt).Scan(&series, &run); err != nil {
		return nil, fmt.Errorf("attempt %s: %w", attempt, err)
	}
	dir := filepath.Join(s.dir, "series", series, "runs", run, "attempts", attempt)
	var files []AttemptFile
	for _, name := range attemptEvidenceFiles {
		path := filepath.Join(dir, filepath.FromSlash(name))
		info, err := os.Stat(path)
		item := AttemptFile{Name: name, Path: path, Available: err == nil}
		if err == nil {
			item.Size = info.Size()
		}
		files = append(files, item)
	}
	return files, nil
}

// AttemptFile is one primary material of an attempt.
type AttemptFile struct {
	Name      string
	Path      string
	Available bool
	Size      int64
}

var attemptEvidenceFiles = []string{
	"manifest.json", "quality.json", "metrics.json", "effective.json", "capture-stats.json", "syn.tsv",
	"workload/curl.json", "workload/server.json", "workload/warmup.json", "workload/payload.bin",
	"left.pcap", "right.pcap",
	"logs/model.stdout.log", "logs/model.stderr.log", "logs/model.exit",
	"logs/capture-left.stderr.log", "logs/capture-right.stderr.log",
	"logs/curl.stderr.log", "logs/nginx-access.log",
}

// ReportFiles returns the HTML and CSV paths of a stored snapshot and verifies
// that the snapshot belongs to the project.
func (c *Core) ReportFiles(ctx context.Context, project, snapshot string) ([]AttemptFile, error) {
	if !uuidRE.MatchString(snapshot) {
		return nil, errors.New("invalid snapshot ID")
	}
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return nil, err
	}
	defer s.close()
	var series string
	if err := s.db.QueryRowContext(ctx, "SELECT series_id FROM report_snapshot WHERE id=?", snapshot).Scan(&series); err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", snapshot, err)
	}
	dir := filepath.Join(s.dir, "reports", series, snapshot)
	var files []AttemptFile
	for _, name := range []string{"report.html", "runs.csv", "summary.csv", "conditions.csv", "evidence.csv", "timeline.csv", "snapshot.json"} {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		files = append(files, AttemptFile{Name: name, Path: path, Available: err == nil, Size: func() int64 {
			if err == nil {
				return info.Size()
			}
			return 0
		}()})
	}
	return files, nil
}

// SnapshotSummaryString renders a short label for selection lists.
func (s SnapshotInfo) Summary() string {
	return strings.TrimSpace(s.ID + " · " + s.Series)
}
