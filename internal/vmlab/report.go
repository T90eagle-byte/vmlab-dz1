package vmlab

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

func projectForRecord(ctx context.Context, root, id string, snapshot bool) (string, error) {
	if !uuidRE.MatchString(id) {
		return "", errors.New("invalid or missing --series ID")
	}
	entries, err := os.ReadDir(filepath.Join(root, "projects"))
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !nameRE.MatchString(entry.Name()) {
			continue
		}
		file := filepath.Join(root, "projects", entry.Name(), "state.sqlite")
		if _, err := os.Stat(file); os.IsNotExist(err) {
			continue
		} else if err != nil {
			return "", err
		}
		db, err := sql.Open("sqlite", readOnlyDSN(file))
		if err != nil {
			return "", err
		}
		db.SetMaxOpenConns(1)
		if _, err := db.ExecContext(ctx, "PRAGMA busy_timeout=3000"); err != nil {
			db.Close()
			return "", err
		}
		if err := checkSchemaVersion(ctx, db); err != nil {
			db.Close()
			return "", fmt.Errorf("project %s: %w", entry.Name(), err)
		}
		var found string
		query := "SELECT id FROM series WHERE id=?"
		if snapshot {
			query = "SELECT id FROM report_snapshot WHERE id=?"
		}
		if snapshot {
			var exists int
			err = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE name='report_snapshot'").Scan(&exists)
			if err != nil {
				db.Close()
				return "", err
			}
			if exists == 0 {
				db.Close()
				continue
			}
		}
		err = db.QueryRowContext(ctx, query, id).Scan(&found)
		db.Close()
		if err == nil {
			return entry.Name(), nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return "", fmt.Errorf("unknown series %s", id)
}

type RunResult struct {
	Repeat                     int
	Run, Attempt, Status, Path string
	Metrics                    Measurements
	Conditions                 map[string]string
	CaptureDrops               *CaptureDrops `json:",omitempty"`
}

type CaptureDrops struct {
	Left  *int `json:"left"`
	Right *int `json:"right"`
}

func countText(n *int) string {
	if n == nil {
		return "недоступно"
	}
	return strconv.Itoa(*n)
}

type HistoryRow struct {
	Repeat                      int
	Attempt, At, Status, Detail string
}

type SeriesSnapshot struct {
	Version    int
	ID, Series string
	Plan       ExperimentPlan
	Runs       []RunResult
	History    []HistoryRow
	RTT        *Artifact
	RTTValues  *RTTSummary      `json:",omitempty"`
	Profile    []ConditionField `json:",omitempty"`
}

func (s *projectStore) seriesResults(ctx context.Context, id string) (SeriesSnapshot, error) {
	out := SeriesSnapshot{Version: 3, Series: id}
	p, err := s.seriesPlan(ctx, id)
	if err != nil {
		return out, err
	}
	out.Plan = p
	var projectName, config string
	if err := s.db.QueryRowContext(ctx, "SELECT name,config FROM project").Scan(&projectName, &config); err != nil {
		return out, err
	}
	var projectConfig labConfig
	if err := json.Unmarshal([]byte(config), &projectConfig); err != nil {
		return out, err
	}
	warmups, err := s.warmupRequirements(ctx, id)
	if err != nil {
		return out, err
	}
	// Read one consistent slice of the database and close the transaction
	// before hashing artifacts: verification of a published attempt reads tens
	// of megabytes per attempt and must not hold a database transaction open.
	type attemptRow struct {
		repeat         int
		run, attempt   string
		status, digest string
	}
	var attempts []attemptRow
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `
SELECT r.repeat_no,r.id,coalesce(a.id,''),coalesce(a.status,'planned'),coalesce(a.manifest_sha256,'')
FROM run r LEFT JOIN attempt a ON a.run_id=r.id
WHERE r.series_id=? ORDER BY r.repeat_no,a.rowid DESC`, id)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var row attemptRow
		if err := rows.Scan(&row.repeat, &row.run, &row.attempt, &row.status, &row.digest); err != nil {
			rows.Close()
			return out, err
		}
		attempts = append(attempts, row)
	}
	if err := rows.Close(); err != nil {
		return out, err
	}
	events, err := tx.QueryContext(ctx, `SELECT r.repeat_no,e.attempt_id,e.at,e.status,e.detail FROM event e JOIN attempt a ON a.id=e.attempt_id JOIN run r ON r.id=a.run_id WHERE r.series_id=? ORDER BY e.id`, id)
	if err != nil {
		return out, err
	}
	type warmupEvidence struct{ required, verified bool }
	warmup := make(map[string]warmupEvidence)
	for events.Next() {
		var row HistoryRow
		if err := events.Scan(&row.Repeat, &row.Attempt, &row.At, &row.Status, &row.Detail); err != nil {
			events.Close()
			return out, err
		}
		state := warmup[row.Attempt]
		switch row.Status {
		case "warmup_required":
			state.required = true
		case "warmup":
			state.verified = true
		}
		warmup[row.Attempt] = state
		out.History = append(out.History, row)
	}
	if err := events.Close(); err != nil {
		return out, err
	}
	if err := tx.Commit(); err != nil {
		return out, err
	}
	for _, row := range attempts {
		r := RunResult{Repeat: row.repeat, Run: row.run, Status: row.status}
		if len(out.Runs) == 0 || out.Runs[len(out.Runs)-1].Run != r.Run {
			out.Runs = append(out.Runs, r)
		}
		current := &out.Runs[len(out.Runs)-1]
		if row.status != "succeeded" || current.Attempt != "" {
			continue
		}
		r.Attempt = row.attempt
		r.Path = filepath.ToSlash(filepath.Join("series", id, "runs", r.Run, "attempts", row.attempt))
		expected := resultExpectation{Project: projectName, Series: id, Run: r.Run, Attempt: row.attempt, Repeat: r.Repeat, Warmup: warmups[row.attempt], Plan: p, Config: projectConfig}
		if err := s.verifyResult(ctx, &r, row.digest, expected); err != nil {
			if current.Status == "succeeded" {
				current.Status = "unverified"
			}
			continue
		}
		r.Conditions["quality_profile"] = p.Quality
		r.Conditions["project_config"] = config
		*current = r
	}
	for i := range out.Runs {
		run := &out.Runs[i]
		if run.Attempt == "" {
			continue
		}
		dir := localPath(s.dir, run.Path)
		collectConditions(dir, run.Conditions)
		state := warmup[run.Attempt]
		fileErr := warmupDownload().check(dir)
		value, requiredWord, verifiedWord := warmupConditions(state.required || warmups[run.Attempt], state.verified, fileErr == nil)
		run.Conditions["warmup_required"] = requiredWord
		run.Conditions["warmup_verified"] = verifiedWord
		if value != "" {
			run.Conditions["warmup"] = value
		}
	}
	out.Profile = withWarmup(buildProfile(out.Runs), out.Runs)
	return out, nil
}

type reportCell struct{ Value, Link string }
type reportTable struct {
	Title   string
	Columns []string
	Rows    [][]reportCell
}

func (t *reportTable) add(values ...string) {
	row := make([]reportCell, len(values))
	for i, value := range values {
		row[i].Value = value
	}
	t.Rows = append(t.Rows, row)
}
func (t *reportTable) link(label, path string) {
	t.Rows[len(t.Rows)-1] = append(t.Rows[len(t.Rows)-1], reportCell{label, path})
}

var reportTemplate = template.Must(template.New("report").Parse(`<!doctype html>
<html lang="ru"><meta charset="utf-8"><title>{{.Title}}</title>
<style>body{font:16px system-ui;margin:2rem;color:#17233a}table{border-collapse:collapse;margin-bottom:2rem}th,td{border:1px solid #aeb8c9;padding:.4rem .7rem;vertical-align:top}th{background:#e8eef8}td{overflow-wrap:anywhere;white-space:pre-line}</style>
<h1>{{.Title}}</h1>
{{range .Tables}}<h2>{{.Title}}</h2><table><thead><tr>{{range .Columns}}<th>{{.}}</th>{{end}}</tr></thead><tbody>
{{range .Rows}}<tr>{{range .}}<td>{{if .Link}}<a href="{{.Link}}">{{.Value}}</a>{{else}}{{.Value}}{{end}}</td>{{end}}</tr>
{{end}}</tbody></table>{{end}}</html>`))

func csvTable(path string, table reportTable) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	rows := [][]string{table.Columns}
	for _, row := range table.Rows {
		values := make([]string, len(row))
		for i, cell := range row {
			values[i] = cell.Value
			if cell.Link != "" {
				values[i] = cell.Link
			}
		}
		rows = append(rows, values)
	}
	return errors.Join(w.WriteAll(rows), f.Close())
}
func htmlReport(path, title string, tables ...reportTable) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	err = reportTemplate.Execute(f, struct {
		Title  string
		Tables []reportTable
	}{title, tables})
	return errors.Join(err, f.Close())
}
func number(value float64) string { return strconv.FormatFloat(value, 'f', 6, 64) }
func median(values []float64) float64 {
	sort.Float64s(values)
	mid := len(values) / 2
	if len(values)%2 == 1 {
		return values[mid]
	}
	return (values[mid-1] + values[mid]) / 2
}

// numbers returns the accepted sample count and the medians of time_total and
// goodput. It is the single calculation used by reports and the demonstration.
func (s SeriesSnapshot) numbers() (int, float64, float64) {
	var times, rates []float64
	for _, r := range s.Runs {
		if r.Attempt != "" {
			times = append(times, r.Metrics.Time)
			rates = append(rates, r.Metrics.Goodput)
		}
	}
	if len(times) == 0 {
		return 0, 0, 0
	}
	return len(times), median(times), median(rates)
}

func (s SeriesSnapshot) figures() (valid int, duration, goodput string, single string) {
	valid, time, rate := s.numbers()
	if valid == 0 {
		return 0, "", "", ""
	}
	if valid == 1 {
		single = "одиночное измерение"
	}
	return valid, number(time), number(rate), single
}
func (s SeriesSnapshot) repeatTable() reportTable {
	t := reportTable{Title: "Повторы", Columns: []string{"repeat", "run", "attempt", "status", "time_total_s", "goodput_mbps", "dropped_left", "dropped_right", "manifest", "curl", "quality", "capture_stats", "effective"}}
	for _, r := range s.Runs {
		if r.Attempt == "" {
			t.add(strconv.Itoa(r.Repeat), r.Run, "", r.Status, "", "", "", "", "", "", "", "", "")
			continue
		}
		var counts CaptureDrops
		if r.CaptureDrops != nil {
			counts = *r.CaptureDrops
		}
		t.add(strconv.Itoa(r.Repeat), r.Run, r.Attempt, r.Status, number(r.Metrics.Time), number(r.Metrics.Goodput), countText(counts.Left), countText(counts.Right))
		for _, name := range []string{"manifest.json", "workload/curl.json", "quality.json"} {
			t.link(name, "../../../"+r.Path+"/"+name)
		}
		if r.CaptureDrops != nil {
			t.link("capture-stats.json", "../../../"+r.Path+"/capture-stats.json")
		} else {
			t.link("", "")
		}
		t.link("effective.json", "../../../"+r.Path+"/effective.json")
	}
	return t
}
func (s SeriesSnapshot) timeline() reportTable {
	t := reportTable{Title: "Хронология UTC", Columns: []string{"repeat", "attempt", "utc", "event", "detail"}}
	for _, row := range s.History {
		t.add(strconv.Itoa(row.Repeat), row.Attempt, row.At, row.Status, row.Detail)
	}
	return t
}

func conditionStateText(state string) string {
	switch state {
	case conditionSame:
		return "подтверждено"
	case conditionHeterogeneous:
		return "неоднородно"
	case conditionDifferent:
		return "различается"
	default:
		return "нет сведений"
	}
}

func (s SeriesSnapshot) conditionsTable() reportTable {
	t := reportTable{Title: "Условия серии", Columns: []string{"параметр", "состояние", "значения"}}
	for _, field := range s.Profile {
		t.add(field.Name, conditionStateText(field.State), strings.Join(field.Values, " | "))
	}
	return t
}

func (s SeriesSnapshot) rttTable() reportTable {
	t := reportTable{Title: "Контрольный RTT П4", Columns: []string{"параметр", "значение"}}
	if rtt := s.RTTValues; rtt != nil {
		t.add("медиана 0 мс", number(rtt.ZeroMS))
		t.add("медиана 25 мс", number(rtt.DelayMS))
		t.add("разность медиан, мс", number(rtt.DeltaMS))
		t.add("порядок режимов", rtt.Order)
		t.add("происхождение", rtt.Provenance)
		t.add("первичный файл", "rtt.csv")
		t.Rows[len(t.Rows)-1][1].Link = "rtt.csv"
	} else {
		t.add("источник", "контрольный CSV не передан")
	}
	return t
}

// reportEvidence lists the primary artifacts a published attempt links to.
// Numbers come from the stored metrics; availability is checked when the report
// is generated, so removing a file never changes a saved measurement.
var reportEvidence = []string{
	"manifest.json", "quality.json", "metrics.json", "effective.json", "capture-stats.json", "syn.tsv",
	"workload/curl.json", "workload/server.json", "workload/warmup.json", "workload/payload.bin",
	"left.pcap", "right.pcap",
	"logs/model.stdout.log", "logs/model.stderr.log", "logs/model.exit",
	"logs/capture-left.stderr.log", "logs/capture-right.stderr.log",
	"logs/capture-left.exit", "logs/capture-right.exit", "logs/curl.stderr.log", "logs/nginx-access.log",
}

func relativeLink(target, path string) (string, bool) {
	relative, err := filepath.Rel(target, path)
	if err != nil {
		return "", false
	}
	link := filepath.ToSlash(relative)
	if filepath.IsAbs(link) || filepath.VolumeName(link) != "" {
		return "", false
	}
	return link, true
}

func (s SeriesSnapshot) evidenceTable(projectDir, target string) reportTable {
	t := reportTable{Title: "Первичные материалы попыток", Columns: []string{"повтор", "attempt", "файл", "состояние"}}
	for _, run := range s.Runs {
		if run.Attempt == "" {
			continue
		}
		dir := filepath.Join(projectDir, filepath.FromSlash(run.Path))
		for _, name := range reportEvidence {
			row := []reportCell{{Value: strconv.Itoa(run.Repeat)}, {Value: run.Attempt}, {Value: name}, {Value: "недоступен"}}
			if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err == nil {
				row[3].Value = "доступен"
				if link, ok := relativeLink(target, filepath.Join(dir, filepath.FromSlash(name))); ok {
					row[3].Link = link
				}
			}
			t.Rows = append(t.Rows, row)
		}
	}
	return t
}

func report(ctx context.Context, s *projectStore, id, rttPath string) (ReportResult, error) {
	var result ReportResult
	snapshot, err := s.seriesResults(ctx, id)
	if err != nil {
		return result, err
	}
	snapshot.ID, err = newID()
	if err != nil {
		return result, err
	}
	target := filepath.Join(s.dir, "reports", id, snapshot.ID)
	if err = os.MkdirAll(target, 0700); err != nil {
		return result, err
	}
	if rttPath != "" {
		data, err := os.ReadFile(rttPath)
		if err != nil {
			return result, err
		}
		values, err := controlRTT(bytes.NewReader(data))
		if err != nil {
			return result, fmt.Errorf("control RTT: %w", err)
		}
		snapshot.RTTValues = &values
		if err := os.WriteFile(filepath.Join(target, "rtt.csv"), data, 0600); err != nil {
			return result, err
		}
		evidence, err := localArtifact(target, "rtt.csv")
		if err != nil {
			return result, err
		}
		snapshot.RTT = &evidence
	}
	if err = writeJSON(filepath.Join(target, "snapshot.json"), snapshot); err != nil {
		return result, err
	}
	digest, err := localArtifact(target, "snapshot.json")
	if err != nil {
		return result, err
	}
	valid, dt, rate, single := snapshot.figures()
	summary := reportTable{Title: "Сводка", Columns: []string{"series", "snapshot", "valid", "planned", "median_time_total_s", "median_goodput_mbps", "sample", "p4_rtt_0_ms", "p4_rtt_25_ms", "p4_rtt_delta_ms", "p4_rtt_source"}}
	if rtt := snapshot.RTTValues; rtt != nil {
		summary.add(id, snapshot.ID, strconv.Itoa(valid), strconv.Itoa(snapshot.Plan.Repeats), dt, rate, single,
			number(rtt.ZeroMS), number(rtt.DelayMS), number(rtt.DeltaMS))
		summary.link("Первичные измерения П4", "rtt.csv")
	} else {
		summary.add(id, snapshot.ID, strconv.Itoa(valid), strconv.Itoa(snapshot.Plan.Repeats), dt, rate, single,
			"недоступно", "недоступно", "недоступно", "")
	}
	runs, timeline := snapshot.repeatTable(), snapshot.timeline()
	conditions := snapshot.conditionsTable()
	controlRTTTable := snapshot.rttTable()
	evidence := snapshot.evidenceTable(s.dir, target)
	if err := errors.Join(csvTable(filepath.Join(target, "runs.csv"), runs), csvTable(filepath.Join(target, "summary.csv"), summary),
		csvTable(filepath.Join(target, "timeline.csv"), timeline), csvTable(filepath.Join(target, "conditions.csv"), conditions),
		csvTable(filepath.Join(target, "evidence.csv"), evidence),
		htmlReport(filepath.Join(target, "report.html"), "Серия HTTPS", summary, runs, conditions, controlRTTTable, evidence, timeline)); err != nil {
		return result, err
	}
	if _, err = s.db.ExecContext(ctx, "INSERT INTO report_snapshot(id,series_id,digest) VALUES (?,?,?)", snapshot.ID, id, digest.SHA256); err != nil {
		return result, err
	}
	return ReportResult{Snapshot: snapshot.ID, Path: target}, nil
}
