package vmlab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
)

type savedReport struct {
	SeriesSnapshot
	digest, project, root string
}

func loadSnapshot(ctx context.Context, root, id string, explicit bool) (savedReport, error) {
	out := savedReport{}
	project, err := projectForRecord(ctx, root, id, explicit)
	if err != nil {
		return out, err
	}
	s, err := openProjectReadOnly(ctx, root, project)
	if err != nil {
		return out, err
	}
	defer s.close()
	out.project = project
	out.root = s.root
	query := "SELECT id,series_id,digest FROM report_snapshot WHERE id=?"
	if !explicit {
		query = "SELECT id,series_id,digest FROM report_snapshot WHERE series_id=? ORDER BY seq DESC LIMIT 1"
	}
	var snapshot, series string
	if err := s.db.QueryRowContext(ctx, query, id).Scan(&snapshot, &series, &out.digest); err != nil {
		return out, fmt.Errorf("report snapshot for %s: %w", id, err)
	}
	dir := filepath.Join(s.dir, "reports", series, snapshot)
	actual, err := localArtifact(dir, "snapshot.json")
	if err != nil || actual.SHA256 != out.digest {
		return out, errors.New("report snapshot hash differs from SQLite")
	}
	if err := readJSON(filepath.Join(dir, "snapshot.json"), &out.SeriesSnapshot); err != nil {
		return out, err
	}
	if (out.Version != 1 && out.Version != 2 && out.Version != 3) || out.ID != snapshot || out.Series != series {
		return out, errors.New("unsupported or inconsistent report snapshot")
	}
	if len(out.Profile) == 0 {
		// Historical snapshots did not store the comparable profile; rebuild it
		// from the saved per-attempt conditions instead of claiming that the
		// fields were never observed.
		out.Profile = withWarmup(buildProfile(out.Runs), out.Runs)
	}
	if out.RTT != nil {
		rtt, err := localArtifact(dir, "rtt.csv")
		if err != nil || rtt != *out.RTT {
			return out, errors.New("RTT source differs from report snapshot")
		}
	}
	return out, nil
}

func exactDifference(a, b SeriesSnapshot, field func(Measurements) float64) string {
	read := func(s SeriesSnapshot) []float64 {
		var values []float64
		for _, row := range s.Runs {
			if row.Attempt != "" {
				values = append(values, field(row.Metrics))
			}
		}
		return values
	}
	left, right := read(a), read(b)
	if len(left) == 0 || len(right) == 0 {
		return "недоступно"
	}
	return number(median(right) - median(left))
}

func compareReports(a, b savedReport) (CompareResult, error) {
	var result CompareResult
	id, err := newID()
	if err != nil {
		return result, err
	}
	target := filepath.Join(a.root, "projects", a.project, "reports", "comparisons", id)
	if err := os.MkdirAll(target, 0700); err != nil {
		return result, err
	}
	t := reportTable{Title: "Условия, повторы и разница медиан B − A", Columns: []string{
		"section", "side", "item", "base", "candidate", "difference", "repeat", "run", "attempt", "time_total_s", "goodput_mbps", "source",
	}}
	summaryRow := func(item, left, right, delta string) {
		t.add("comparison", "", item, left, right, delta, "", "", "", "", "", "")
	}
	summaryRow("series", a.Series, b.Series, "")
	summaryRow("snapshot_id", a.ID, b.ID, "")
	summaryRow("snapshot_sha256", a.digest, b.digest, "")
	av, at, ar, as := a.figures()
	bv, bt, br, bs := b.figures()
	summaryRow("valid/planned", fmt.Sprintf("%d/%d", av, a.Plan.Repeats), fmt.Sprintf("%d/%d", bv, b.Plan.Repeats), "")
	summaryRow("sample", as, bs, "")
	summaryRow("median_time_total_s", at, bt, exactDifference(a.SeriesSnapshot, b.SeriesSnapshot, func(m Measurements) float64 { return m.Time }))
	summaryRow("median_goodput_mbps", ar, br, exactDifference(a.SeriesSnapshot, b.SeriesSnapshot, func(m Measurements) float64 { return m.Goodput }))
	comparisons := compareConditions(a.Profile, b.Profile)
	summaryRow("conditions_verdict", conditionsVerdict(comparisons), "", "")
	for _, comparison := range comparisons {
		t.add("condition_compare", "", comparison.Field, comparison.Base, comparison.Candidate, comparison.Verdict, "", "", "", "", "", "")
	}
	for i, report := range []savedReport{a, b} {
		side := []string{"A", "B"}[i]
		relative, err := filepath.Rel(target, filepath.Join(a.root, "projects", report.project))
		if err != nil {
			return result, err
		}
		root := filepath.ToSlash(relative) + "/"
		t.add("source", side, "snapshot", "", "", "", "", "", "", "", "")
		t.link("Снимок", root+"reports/"+report.Series+"/"+report.ID+"/snapshot.json")
		t.add("source", side, "timeline", "", "", "", "", "", "", "", "")
		t.link("Хронология UTC", root+"reports/"+report.Series+"/"+report.ID+"/timeline.csv")
		for _, event := range report.History {
			t.add("timeline", side, event.Status, event.At, event.Detail, "", strconv.Itoa(event.Repeat), "", event.Attempt, "", "", "")
		}
		evidenceRow := func(section, item, value, repeat, run, attempt, label, link string) {
			values := [2]string{}
			values[i] = value
			t.add(section, side, item, values[0], values[1], "", repeat, run, attempt, "", "")
			t.link(label, link)
		}
		if report.Version == 1 && report.RTT != nil {
			t.add("source", side, "P4_rtt", "", "", "", "", "", "", "", "")
			t.link("Контрольный RTT по П4", root+"reports/"+report.Series+"/"+report.ID+"/rtt.csv")
		}
		if report.Version >= 2 {
			if rtt := report.RTTValues; rtt != nil {
				source := root + "reports/" + report.Series + "/" + report.ID + "/rtt.csv"
				evidenceRow("control_rtt", "p4_rtt_0_ms", number(rtt.ZeroMS), "", "", "", "Первичные измерения П4", source)
				evidenceRow("control_rtt", "p4_rtt_25_ms", number(rtt.DelayMS), "", "", "", "Первичные измерения П4", source)
				evidenceRow("control_rtt", "p4_rtt_delta_ms", number(rtt.DeltaMS), "", "", "", "Первичные измерения П4", source)
				evidenceRow("control_rtt", "p4_rtt_provenance", rtt.Provenance, "", "", "", "", "")
			} else {
				evidenceRow("control_rtt", "P4_rtt", "недоступно", "", "", "", "", "")
			}
		}
		for _, row := range report.Runs {
			t.add("repeat", side, row.Status, "", "", "", strconv.Itoa(row.Repeat), row.Run, row.Attempt, "", "")
			if row.Attempt == "" {
				t.link("", "")
				continue
			}
			cells := t.Rows[len(t.Rows)-1]
			cells[9].Value, cells[10].Value = number(row.Metrics.Time), number(row.Metrics.Goodput)
			projectDir := filepath.Join(a.root, "projects", report.project)
			attemptDir := filepath.Join(projectDir, filepath.FromSlash(row.Path))
			attemptLink := func(name string) (string, bool) {
				return relativeLink(target, filepath.Join(attemptDir, filepath.FromSlash(name)))
			}
			for _, name := range []string{"manifest.json", "quality.json", "metrics.json", "workload/curl.json", "left.pcap", "right.pcap"} {
				if _, err := os.Stat(filepath.Join(attemptDir, filepath.FromSlash(name))); err == nil {
					if link, ok := attemptLink(name); ok {
						t.link(name, link)
					}
				}
			}
			source, sourceOK := attemptLink("capture-stats.json")
			if report.Version == 1 {
				t.add("source", side, "capture_stats", "", "", "", "", row.Run, row.Attempt, "", "")
				if sourceOK {
					t.link("Счётчики захвата", source)
				}
				continue
			}
			var counts CaptureDrops
			if row.CaptureDrops != nil {
				counts = *row.CaptureDrops
			} else {
				source = ""
			}
			repeat := strconv.Itoa(row.Repeat)
			evidenceRow("capture_stats", "dropped_left", countText(counts.Left), repeat, row.Run, row.Attempt, "Счётчики захвата", source)
			evidenceRow("capture_stats", "dropped_right", countText(counts.Right), repeat, row.Run, row.Attempt, "Счётчики захвата", source)
		}
	}
	if err := errors.Join(csvTable(filepath.Join(target, "compare.csv"), t),
		htmlReport(filepath.Join(target, "compare.html"), "Сравнение HTTPS на стенде VM NS3 Lab", t)); err != nil {
		return result, err
	}
	return CompareResult{BaseSnapshot: a.ID, CandidateSnapshot: b.ID, Path: target}, nil
}
