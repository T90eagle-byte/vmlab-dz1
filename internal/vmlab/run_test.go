package vmlab

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

func TestWarmupTimeoutPreservesEvidenceWithoutCollectingUnstartedJobs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "attempt")
	local := dir + ".incoming"
	jobs := []guestJob{{"server", "server"}, {"network", "model"}, {"client", "warmup"}}
	for _, file := range evidenceFiles(true) {
		switch file.job {
		case "", "server", "model", "warmup":
			fixtureWrite(t, local, file.target, []byte("0\n"))
		}
	}
	fixtureWrite(t, local, "logs/model.stderr.log", []byte("Hard real-time limit exceeded (jitter = 2774126799)\n"))
	fixtureWrite(t, local, "logs/model.exit", []byte("134\n"))
	fixtureWrite(t, local, "workload/warmup.json", []byte(`{"exitcode":28,"size_download":5783305}`))

	s := &projectStore{}
	ids := runIDs{Attempt: fixtureAttempt, Repeat: 1}
	if err := s.saveAttemptEvidence(context.Background(), nil, "unused", local, dir, ids, labConfig{}, fixturePlan(), jobs, true, false); err != nil {
		t.Fatal(err)
	}
	var collected collectionRecord
	if err := readJSON(localPath(dir, "collection.json"), &collected); err != nil {
		t.Fatal(err)
	}
	if !collected.WarmupStarted || collected.MeasurementStarted || collected.Complete {
		t.Fatalf("unexpected collection state: %+v", collected)
	}
	for _, entry := range collected.Files {
		switch entry.Target {
		case "left.pcap", "right.pcap", "workload/curl.json":
			if entry.Present || entry.Error != "JOB_NOT_STARTED" {
				t.Fatalf("unstarted job reported as a collection failure: %+v", entry)
			}
		case "logs/model.stderr.log", "workload/warmup.json":
			if !entry.Present {
				t.Fatalf("available artifact was not preserved: %+v", entry)
			}
		}
	}
	err := explainAttemptTimeout(fmt.Errorf("warmup: %w", errGuestTimeout), dir)
	if !errors.Is(err, errGuestTimeout) || !strings.Contains(err.Error(), "ns-3 exceeded HardLimit") {
		t.Fatalf("timeout lost its evidence or cause: %v", err)
	}
}
