package vmlab

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
)

type runIDs struct {
	Project string `json:"project"`
	Series  string `json:"series"`
	Run     string `json:"run"`
	Attempt string `json:"attempt"`
	Repeat  int    `json:"repeat,omitempty"`
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(data, '\n'), 0600)
}

func (s *projectStore) state(ctx context.Context, id, status, detail, digest string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, "UPDATE attempt SET status=?,manifest_sha256=NULLIF(?,'') WHERE id=?", status, digest, id); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?,?,?)", id, status, detail); err != nil {
		return err
	}
	return tx.Commit()
}

func rootCommand(ctx context.Context, c *ssh.Client, script string, out io.Writer) error {
	stderr, err := executeGuest(ctx, c, "sudo -n /bin/sh -c "+shellQuote("set -eu\n"+script)+"\n", out)
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr))
	}
	return nil
}

func prepareGuests(ctx context.Context, g map[string]*ssh.Client, remote string) error {
	cfg := map[string]string{
		"client": "ip addr replace 10.10.10.10/24 dev enp0s8\nip route replace 10.20.20.0/24 via 10.10.10.1 dev enp0s8",
		"server": `ip addr replace 10.20.20.20/24 dev enp0s8
ip route replace 10.10.10.0/24 via 10.20.20.1 dev enp0s8
dir=/home/vmlab/vmlab-stage1/https
if ! systemctl is-active --quiet vmlab-control-https; then
 systemd-run --quiet --unit=vmlab-control-https /usr/sbin/nginx -e "$dir/error.log" -p "$dir/" -c "$dir/nginx.conf" -g 'user vmlab; daemon off;'
fi
for i in $(seq 1 30); do
 if ss -ltn | grep -q '10.20.20.20:443'; then exit 0; fi
 sleep .1
done
exit 1`,
		"network": `test "$(cat /proc/sys/net/ipv4/ip_forward)" = 0
test -z "$(ip -br link show type bridge)"
for n in enp0s8 enp0s9; do
 ip link set "$n" promisc on
 /sbin/ethtool -K "$n" rx off tx off tso off gso off gro off
done`,
	}
	cfg["network"] += "\n" + `mkdir -p /usr/local/libexec/vmlab-control
install -o root -g vmlab -m 0750 /bin/tcpdump /usr/local/libexec/vmlab-control/tcpdump
/sbin/setcap cap_net_raw=ep /usr/local/libexec/vmlab-control/tcpdump
chgrp vmlab .
chmod 0770 .`
	for _, r := range roles {
		if err := rootCommand(ctx, g[r], "umask 077\nmkdir "+shellQuote(remote)+"\ncd "+shellQuote(remote)+"\n"+cfg[r], io.Discard); err != nil {
			return fmt.Errorf("prepare %s: %w", r, err)
		}
	}
	return nil
}

func launchJob(ctx context.Context, g *ssh.Client, dir, id, label, command string) error {
	program := "umask 077\ncd " + shellQuote(dir) + "\nulimit -c 0\nset +e\n" +
		command + " >" + label + ".stdout 2>" + label + ".stderr &\n" +
		"child=$!\nprintf '%s\\n' \"$child\" >" + label + ".pid\n" +
		"wait \"$child\"\nprintf '%s\\n' \"$?\" >" + label + ".exit\n"
	return rootCommand(ctx, g, "systemd-run --quiet --unit="+shellQuote("vmlab-"+id+"-"+label)+
		" --property=RuntimeMaxSec=280 --property=TimeoutStopSec=5 /bin/sh -c "+shellQuote(program), io.Discard)
}

func waitReady(ctx context.Context, g *ssh.Client, dir, label, pattern, suffix string) error {
	return rootCommand(ctx, g, "cd "+shellQuote(dir)+"\n"+
		"for i in $(seq 1 50); do\n"+
		" if test -s "+label+".exit; then cat "+label+".stderr >&2; exit 1; fi\n"+
		" if grep -q "+shellQuote(pattern)+" "+label+"."+suffix+" 2>/dev/null; then exit 0; fi\n"+
		" sleep .1\n"+
		"done\nexit 1", io.Discard)
}

func stopJob(ctx context.Context, g *ssh.Client, dir, id, label string) error {
	return rootCommand(ctx, g, "cd "+shellQuote(dir)+"\n"+
		"if test ! -s "+label+".exit; then\n"+
		" pid=$(cat "+label+".pid)\n"+
		" group=$(systemctl show --property=ControlGroup --value "+shellQuote("vmlab-"+id+"-"+label+".service")+")\n"+
		" if test -n \"$group\" && test -r \"/proc/$pid/cgroup\" && cut -d : -f 3- \"/proc/$pid/cgroup\" | grep -Fxq -- \"$group\"; then\n"+
		"  kill -TERM \"$pid\" 2>/dev/null || :\n"+
		" fi\n"+
		"fi\n"+
		"for i in $(seq 1 50); do test ! -s "+label+".exit || exit 0; sleep .1; done\nexit 1", io.Discard)
}

func curlCommand(label, ca, source string, limit int) string {
	bind := ""
	if source != "" {
		bind = " --interface " + shellQuote(source)
	}
	return fmt.Sprintf("curl -q -4 --http1.1 --noproxy '*' %s --cacert %s --resolve lab.test:443:10.20.20.20 --connect-timeout 10 --max-time %d --write-out '%%{json}\n' -o %s.bin https://lab.test/payload.bin", bind, shellQuote(ca), limit, label)
}

func warmupOK(ctx context.Context, g *ssh.Client, dir, label, expected string) error {
	return rootCommand(ctx, g, "cd "+shellQuote(dir)+"\n"+
		"test \"$(cat "+label+".exit)\" = 0\n"+
		"test \"$(wc -c <"+label+".bin)\" = 10485760\n"+
		"test \"$(sha256sum "+label+".bin | cut -d ' ' -f 1)\" = "+shellQuote(expected), io.Discard)
}

type Artifact struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

func collectFile(ctx context.Context, g *ssh.Client, remote, base, relative string) (Artifact, error) {
	entry := Artifact{Path: relative}
	var info bytes.Buffer
	f := shellQuote(remote)
	if err := rootCommand(ctx, g, "stat -c %s "+f+"\nsha256sum "+f, &info); err != nil {
		return entry, err
	}
	fields := strings.Fields(info.String())
	if len(fields) < 2 || !shaRE.MatchString(fields[1]) {
		return entry, errors.New("invalid remote file inventory")
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil || size < 0 {
		return entry, errors.New("invalid remote file size")
	}
	entry.Size, entry.SHA256 = size, fields[1]
	target := filepath.Join(base, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return entry, err
	}
	w, err := os.CreateTemp(filepath.Dir(target), filepath.Base(target)+".part-")
	if err != nil {
		return entry, err
	}
	hash := sha256.New()
	err = rootCommand(ctx, g, "cat "+f, io.MultiWriter(w, hash))
	closeErr := w.Close()
	if err != nil {
		return entry, err
	}
	if closeErr != nil {
		return entry, closeErr
	}
	st, err := os.Stat(w.Name())
	if err != nil {
		return entry, err
	}
	if st.Size() != size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
		return entry, fmt.Errorf("%s: copied file does not match guest inventory", relative)
	}
	if err := os.Rename(w.Name(), target); err != nil {
		return entry, err
	}
	return entry, nil
}

func runAttempt(ctx context.Context, v virtualBox, s *projectStore, c labConfig, p ExperimentPlan, guests map[string]*ssh.Client, ids runIDs, warmup *bool, haltCollection bool) (ret error) {
	dir := filepath.Join(s.dir, "series", ids.Series, "runs", ids.Run, "attempts", ids.Attempt)
	local := dir + ".incoming"
	remote := "/var/tmp/vmlab-" + ids.Attempt
	status := "failed"
	warmupExpected := *warmup
	warmupStarted, measured := false, false
	var jobs []guestJob
	settled := false
	start := func(role, label, command string) error {
		jobs = append(jobs, guestJob{role, label})
		return launchJob(ctx, guests[role], remote, ids.Attempt, label, command)
	}
	finish := func() error {
		if settled {
			return nil
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 35*time.Second)
		defer cancel()
		var failures error
		for i := len(jobs) - 1; i >= 0; i-- {
			job := jobs[i]
			if err := settleJob(cleanup, guests[job.role], remote, ids.Attempt, job.label); err != nil {
				failures = errors.Join(failures, fmt.Errorf("cannot confirm completion of %s: %w", job.label, err))
			}
		}
		settled = failures == nil
		return failures
	}
	defer func() {
		if ret == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		if err := finish(); err != nil {
			status = "interrupted"
			ret = errors.Join(ret, fmt.Errorf("%w: %v", errGuestStateUnconfirmed, err))
		} else if errors.Is(ret, errStopRequested) {
			status = "cancelled"
		}
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			if err := s.state(cleanup, ids.Attempt, "collecting", "saving available evidence", ""); err != nil {
				ret = errors.Join(ret, err)
			}
			if err := s.saveAttemptEvidence(cleanup, guests, remote, local, dir, ids, c, p, jobs, warmupStarted, measured); err != nil {
				ret = errors.Join(ret, err)
				if errors.Is(err, errCollectionIncomplete) && status != "cancelled" {
					status = "interrupted"
				}
			}
		}
		ret = explainAttemptTimeout(ret, dir)
		detail := ret.Error()
		if status == "cancelled" {
			detail = "STOP_REQUESTED"
		}
		if err := s.state(cleanup, ids.Attempt, status, detail, ""); err != nil {
			ret = errors.Join(ret, err)
		}
	}()
	s.emit("series", "series %s", ids.Series)
	s.emit("run", "run %s", ids.Run)
	s.core.publish(Event{Kind: "attempt", Message: "attempt " + ids.Attempt, Project: ids.Project, Series: ids.Series, Attempt: ids.Attempt})
	if err := os.MkdirAll(local, 0700); err != nil {
		return err
	}
	if err := prepareGuests(ctx, guests, remote); err != nil {
		return err
	}
	versions, build, inventory, err := recordPassport(ctx, v, s, guests, local)
	if err != nil {
		return err
	}
	if err := start("server", "server", curlCommand("server", "/home/vmlab/vmlab-stage1/https/CA.pem", "", 15)); err != nil {
		return err
	}
	if err := waitWorkload(ctx, s, guests["server"], ids, "server", 15); err != nil {
		return fmt.Errorf("server control: %w", err)
	}
	if err := warmupOK(ctx, guests["server"], remote, "server", c.PayloadSHA); err != nil {
		return fmt.Errorf("server control: %w", err)
	}
	model := fmt.Sprintf("chrt -r 5 %s --left=enp0s8 --right=enp0s9 --delay-ms=%d --duration-s=265 --hard-limit-ms=1000 --attempt-id=%s", ns3Binary, p.Delay[0], ids.Attempt)
	if ids.Repeat > 1 {
		model += fmt.Sprintf(" --run=%d", ids.Repeat)
	}
	if err := start("network", "model", model); err != nil {
		return err
	}
	if err := waitReady(ctx, guests["network"], remote, "model", "^ready ", "stdout"); err != nil {
		return fmt.Errorf("model readiness: %w", err)
	}
	const readyWriter = `import json, sys
with open("model.stdout") as source:
    line = next(line for line in source if line.startswith("ready "))
actual = dict(field.split("=", 1) for field in line.split()[1:])
attempt_id = actual.pop("attempt_id")
if attempt_id != sys.argv[1]:
    sys.exit("model readiness belongs to a different attempt")
with open("ready.json", "x") as target:
    json.dump({"attempt_id": attempt_id, "actual": actual}, target)
`
	if err := rootCommand(ctx, guests["network"], "cd "+shellQuote(remote)+"\npython3 -c "+shellQuote(readyWriter)+" "+shellQuote(ids.Attempt), io.Discard); err != nil {
		return fmt.Errorf("record guest readiness: %w", err)
	}
	didWarmup := *warmup
	if didWarmup {
		if err := start("client", "warmup", curlCommand("warmup", "/home/vmlab/vmlab-stage1/CA.pem", "10.10.10.10", p.Timeout)); err != nil {
			return err
		}
		warmupStarted = true
		if err := waitWorkload(ctx, s, guests["client"], ids, "warmup", p.Timeout); err != nil {
			return fmt.Errorf("warmup: %w", err)
		}
		if err := warmupOK(ctx, guests["client"], remote, "warmup", c.PayloadSHA); err != nil {
			return fmt.Errorf("warmup: %w", err)
		}
		if _, err := s.db.ExecContext(ctx, "INSERT INTO event(attempt_id,status,detail) VALUES (?,'warmup','verified HTTPS download excluded from Measurements')", ids.Attempt); err != nil {
			return err
		}
		*warmup = false
	}
	for i, label := range []string{"left", "right"} {
		nic := []string{"enp0s8", "enp0s9"}[i]
		capture := captureCommand(label, nic)
		if err := start("network", label, capture); err != nil {
			return err
		}
		if err := waitReady(ctx, guests["network"], remote, label, "listening on ", "stderr"); err != nil {
			return fmt.Errorf("%s capture readiness: %w", label, err)
		}
	}
	if err := start("client", "curl", curlCommand("curl", "/home/vmlab/vmlab-stage1/CA.pem", "10.10.10.10", p.Timeout)); err != nil {
		return err
	}
	measured = true
	if err := s.state(ctx, ids.Attempt, "running", "model and both captures ready", ""); err != nil {
		return err
	}
	if err := waitWorkload(ctx, s, guests["client"], ids, "curl", p.Timeout); err != nil {
		return fmt.Errorf("measured download: %w", err)
	}
	if err := s.state(ctx, ids.Attempt, "collecting", "client completed", ""); err != nil {
		return err
	}
	if requested, err := s.stopRequested(ctx, ids.Attempt); err != nil {
		return err
	} else if requested {
		return errStopRequested
	}
	// curl can exit before the last FIN/ACK crosses the link and libpcap
	// delivers its final batch. Keep both captures running outside time_total.
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}
	if err := finish(); err != nil {
		status = "interrupted"
		return err
	}
	entries, collectionErr := collectEvidence(ctx, guests, remote, local, evidenceFiles(didWarmup), haltCollection, s.core)
	if collectionErr != nil {
		status = "interrupted"
		collectionErr = errors.Join(errors.New("COLLECTION_INCOMPLETE"), collectionErr)
	}
	if err := assess(ctx, local, ids, c, p, collectionErr == nil, warmupExpected); err != nil || collectionErr != nil {
		return errors.Join(err, collectionErr)
	}
	manifest, err := writeManifest(local, ids, p, versions, build, append(inventory, entries...))
	if err != nil {
		return err
	}
	if err := os.Rename(local, dir); err != nil {
		return err
	}
	if err := s.state(ctx, ids.Attempt, "succeeded", "verified artifacts published", manifest); err != nil {
		status = "interrupted"
		return err
	}
	s.emit("succeeded", "succeeded %s", dir)
	return nil
}

func explainAttemptTimeout(err error, dir string) error {
	if errors.Is(err, errGuestTimeout) &&
		strings.Contains(textFile(dir, "logs/model.stderr.log"), "Hard real-time limit exceeded") {
		return fmt.Errorf("ns-3 exceeded HardLimit (logs/model.stderr.log): %w", err)
	}
	return err
}

type guestFile struct{ role, job, source, target string }

func evidenceFiles(didWarmup bool) []guestFile {
	files := []guestFile{
		{"network", "model", "ready.json", "ready.json"},
		{"network", "model", "model.stdout", "logs/model.stdout.log"},
		{"network", "model", "model.stderr", "logs/model.stderr.log"},
		{"network", "model", "model.exit", "logs/model.exit"},
		{"network", "left", "left.exit", "logs/capture-left.exit"},
		{"network", "right", "right.exit", "logs/capture-right.exit"},
		{"network", "left", "left.stderr", "logs/capture-left.stderr.log"},
		{"network", "right", "right.stderr", "logs/capture-right.stderr.log"},
		{"network", "left", "left.pcap", "left.pcap"},
		{"network", "right", "right.pcap", "right.pcap"},
		{"client", "curl", "curl.exit", "workload/curl.exit"},
		{"client", "curl", "curl.stdout", "workload/curl.json"},
		{"client", "curl", "curl.stderr", "logs/curl.stderr.log"},
		{"client", "curl", "curl.bin", "workload/payload.bin"},
		{"server", "server", "server.stdout", "workload/server.json"},
		{"server", "server", "server.exit", "workload/server.exit"},
		{"server", "", "/home/vmlab/vmlab-stage1/https/access.log", "logs/nginx-access.log"},
	}
	if didWarmup {
		files = append(files,
			guestFile{"client", "warmup", "warmup.stdout", "workload/warmup.json"},
			guestFile{"client", "warmup", "warmup.exit", "workload/warmup.exit"},
			guestFile{"client", "warmup", "warmup.stderr", "logs/warmup.stderr.log"})
	}
	return files
}

func collectEvidence(ctx context.Context, guests map[string]*ssh.Client, remote, local string, files []guestFile, halt bool, core *Core) ([]Artifact, error) {
	var entries []Artifact
	var collectionErr error
	for _, f := range files {
		item, err := collectFile(ctx, guests[f.role], guestPath(remote, f), local, f.target)
		if err != nil {
			collectionErr = errors.Join(collectionErr, fmt.Errorf("collect %s: %w", f.target, err))
			continue
		}
		entries = append(entries, item)
		if halt {
			core.emit("warning", "test interruption: curl finished and first artifact copied")
			core.haltCollection()
		}
	}
	return entries, collectionErr
}

func guestPath(remote string, f guestFile) string {
	if strings.HasPrefix(f.source, "/") {
		return f.source
	}
	return remote + "/" + f.source
}

// collectionEntry records one expected Artifact and whether it could be saved.
// A missing entry keeps the guest error so the reason is not lost.
type collectionEntry struct {
	Role    string `json:"role"`
	Target  string `json:"target"`
	Present bool   `json:"present"`
	Error   string `json:"error,omitempty"`
}

type collectionRecord struct {
	Attempt            string            `json:"attempt_id"`
	WarmupStarted      bool              `json:"warmup_started"`
	MeasurementStarted bool              `json:"measurement_started"`
	Complete           bool              `json:"complete"`
	Files              []collectionEntry `json:"files"`
}

// saveAttemptEvidence preserves every Artifact the guests can still provide,
// records the unavailable ones with their reasons, and publishes the partial
// attempt directory. Only an attempt that had started the measured download
// reports an incomplete collection: an earlier failure simply did not produce
// the later files.
func (s *projectStore) saveAttemptEvidence(ctx context.Context, guests map[string]*ssh.Client, remote, local, dir string, ids runIDs, c labConfig, p ExperimentPlan, jobs []guestJob, warmupStarted, measured bool) error {
	if err := os.MkdirAll(local, 0700); err != nil {
		return err
	}
	files := evidenceFiles(warmupStarted)
	entries := make([]collectionEntry, 0, len(files))
	requested := make(map[guestJob]bool, len(jobs))
	for _, job := range jobs {
		requested[job] = true
	}
	skipped := false
	var failures error
	for _, f := range files {
		entry := collectionEntry{Role: f.role, Target: f.target}
		if _, err := os.Stat(localPath(local, f.target)); err == nil {
			entry.Present = true
			entries = append(entries, entry)
			continue
		}
		if f.job != "" && !requested[guestJob{role: f.role, label: f.job}] {
			entry.Error = "JOB_NOT_STARTED"
			entries = append(entries, entry)
			skipped = true
			continue
		}
		_, err := collectFile(ctx, guests[f.role], guestPath(remote, f), local, f.target)
		if err != nil {
			entry.Error = err.Error()
			failures = errors.Join(failures, fmt.Errorf("collect %s: %w", f.target, err))
		} else {
			entry.Present = true
		}
		entries = append(entries, entry)
	}
	if _, err := assessQuality(ctx, local, ids, c, p, false, warmupStarted); err != nil {
		failures = errors.Join(failures, fmt.Errorf("save quality: %w", err))
	}
	record := collectionRecord{
		Attempt: ids.Attempt, WarmupStarted: warmupStarted, MeasurementStarted: measured,
		Complete: failures == nil && !skipped, Files: entries,
	}
	if err := writeJSON(localPath(local, "collection.json"), record); err != nil {
		failures = errors.Join(failures, err)
	}
	if filepath.Clean(local) != filepath.Clean(dir) {
		if _, err := os.Stat(dir); os.IsNotExist(err) {
			if err := os.Rename(local, dir); err != nil {
				return errors.Join(failures, err)
			}
		}
	}
	if failures != nil && measured {
		return errors.Join(errCollectionIncomplete, failures)
	}
	return failures
}
