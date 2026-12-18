package vmlab

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeGuest is an in-process SSH guest used to exercise the automation without
// touching real virtual machines. It implements only the small command contract
// the automation scripts use.
type fakeGuest struct {
	role        string
	hostname    string
	signer      ssh.Signer
	fingerprint string
	listener    net.Listener
	mu          sync.Mutex
	files       map[string][]byte
	commands    []string
	buildCalls  int
	buildFailed bool
	sudoFailed  bool
	clockFailed bool
	buildDelay  time.Duration
	lastLaunch  string
	corrupt     bool
	truncate    bool
	rejectFirst int
	readyAt     time.Time
	started     bool

	buildInfo  string // the fragment printed by the binary's --build-info
	unitActive bool
	unitLoaded bool
	buildID    string
	buildExit  string
	buildLog   string
}

func newFakeGuest(t *testing.T, role, hostname string) *fakeGuest {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	return &fakeGuest{
		role: role, hostname: hostname, signer: signer,
		fingerprint: ssh.FingerprintSHA256(signer.PublicKey()),
		files:       make(map[string][]byte),
	}
}

func (f *fakeGuest) config(port int) roleConfig {
	return roleConfig{Port: port, Fingerprint: f.fingerprint}
}

func (f *fakeGuest) start(port int) error {
	f.mu.Lock()
	if f.started {
		f.mu.Unlock()
		return nil
	}
	listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		f.mu.Unlock()
		return err
	}
	f.listener = listener
	f.started = true
	f.mu.Unlock()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return nil
}

func (f *fakeGuest) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listener != nil {
		f.listener.Close()
	}
}

func (f *fakeGuest) serve(conn net.Conn) {
	if delay := time.Until(f.readyAt); delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	reject := f.rejectFirst > 0
	if reject {
		f.rejectFirst--
	}
	f.mu.Unlock()
	if reject {
		conn.Close()
		return
	}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) { return nil, nil },
	}
	config.AddHostKey(f.signer)
	server, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		conn.Close()
		return
	}
	defer server.Close()
	go ssh.DiscardRequests(requests)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			channel.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		session, sessionRequests, err := channel.Accept()
		if err != nil {
			continue
		}
		go f.handleRequests(session, sessionRequests)
	}
}

func (f *fakeGuest) handleRequests(session ssh.Channel, requests <-chan *ssh.Request) {
	for request := range requests {
		switch request.Type {
		case "exec":
			var payload struct{ Command string }
			if err := ssh.Unmarshal(request.Payload, &payload); err != nil {
				request.Reply(false, nil)
				continue
			}
			request.Reply(true, nil)
			code := f.execute(payload.Command, session)
			session.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
			session.Close()
		default:
			request.Reply(false, nil)
		}
	}
}

func (f *fakeGuest) execute(command string, session ssh.Channel) int {
	f.mu.Lock()
	f.commands = append(f.commands, command)
	f.mu.Unlock()
	if strings.Contains(command, "cat >") {
		data, _ := io.ReadAll(session)
		f.mu.Lock()
		if f.truncate && len(data) > 1 {
			data = data[:len(data)/2]
		}
		if f.corrupt && len(data) > 0 {
			data = append([]byte(nil), data...)
			data[0] ^= 0xff
		}
		f.mu.Unlock()
		path := uploadedPath(command)
		f.mu.Lock()
		f.files[path] = data
		f.mu.Unlock()
		return 0
	}
	if strings.Contains(command, "sh -s") {
		script, _ := io.ReadAll(session)
		return f.script(string(script), session)
	}
	return 0
}

var (
	uploadedPathRE = regexp.MustCompile(`(/tmp/[A-Za-z0-9_./-]+)`)
	buildIDRE      = regexp.MustCompile(`printf '%s\\n' '([0-9a-f-]+)'`)
)

func uploadedPath(command string) string {
	if match := uploadedPathRE.FindString(command); match != "" {
		return match
	}
	path := command[strings.Index(command, "cat >")+5:]
	return strings.Trim(strings.TrimSpace(path), "'")
}

func (f *fakeGuest) script(script string, session ssh.Channel) int {
	switch {
	case strings.Contains(script, "vmlab:model-build-launch"):
		return f.launch(script, session)
	case strings.Contains(script, "vmlab:model-build-wait"):
		return f.wait(session)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case strings.Contains(script, "chronyc -n waitsync"):
		if f.clockFailed {
			return 1
		}
		return 0
	case strings.Contains(script, "vmlab:upload-verify"):
		for path := range f.files {
			if !strings.Contains(path, "vmlab-prepare-") {
				continue
			}
			switch {
			case strings.HasSuffix(path, "/build-model.sh"):
				fmt.Fprintf(session, "script_sha=%s\n", f.fileSHA(path))
			case strings.HasSuffix(path, "/vmlab-gateway.cc"):
				fmt.Fprintf(session, "scenario_sha=%s\n", f.fileSHA(path))
			}
		}
		return 0
	case strings.Contains(script, "id -un"):
		fmt.Fprintf(session, "%s\nvmlab-agent\n", f.hostname)
		if f.sudoFailed {
			session.Stderr().Write([]byte("sudo: a password is required\n"))
			return 1
		}
		return 0
	case strings.Contains(script, "vmlab:model-state"):
		active := "no"
		if f.unitActive {
			active = "yes"
		}
		loaded := "no"
		if f.unitLoaded {
			loaded = "yes"
		}
		fmt.Fprintf(session, "active=%s\nloaded=%s\n", active, loaded)
		if f.buildID != "" {
			fmt.Fprintf(session, "id=%s\n", f.buildID)
		}
		if f.buildExit != "" {
			fmt.Fprintf(session, "exit=%s\n", f.buildExit)
		}
		return 0
	case strings.Contains(script, "vmlab:model-status"):
		scenario := f.fileSHA(ns3Root + "/scratch/vmlab-gateway.cc")
		binary := f.fileSHA(ns3Binary)
		fmt.Fprintf(session, "build_info_begin\nversion=3.44\n")
		if f.buildInfo != "" {
			fmt.Fprintf(session, "%s\n", f.buildInfo)
		}
		if len(f.files[ns3Binary]) > 0 {
			fmt.Fprintf(session, "executable_sha256=%s\n", binary)
		}
		fmt.Fprintf(session, "source_on_disk_sha256=%s\ncmake_build_type=release\nbuild_info_end\n", scenario)
		fmt.Fprintf(session, "source_sha=%s\n", scenario)
		if len(f.files[ns3Binary]) > 0 {
			fmt.Fprintf(session, "binary_present=true\nbinary_sha=%s\n", binary)
		} else {
			fmt.Fprintf(session, "binary_present=false\nbinary_sha=\n")
		}
		return 0
	case strings.Contains(script, "vmlab:workload"):
		writeHash := func(name, path string) {
			if _, ok := f.files[path]; ok {
				fmt.Fprintf(session, "%s=%s\n", name, f.fileSHA(path))
			} else {
				fmt.Fprintf(session, "%s=\n", name)
			}
		}
		writeHash("client_ca", "/home/vmlab/vmlab-stage1/CA.pem")
		writeHash("server_ca", "/home/vmlab/vmlab-stage1/https/CA.pem")
		payload, ok := f.files["/home/vmlab/vmlab-stage1/https/www/payload.bin"]
		if !ok {
			fmt.Fprintf(session, "payload_size=0\npayload_sha=\n")
			return 0
		}
		payloadSum := sha256.Sum256(payload)
		fmt.Fprintf(session, "payload_size=%d\n", len(payload))
		fmt.Fprintf(session, "payload_sha=%s\n", hex.EncodeToString(payloadSum[:]))
		return 0
	}
	return 0
}

func (f *fakeGuest) launch(script string, session ssh.Channel) int {
	if !strings.Contains(script, "sudo -n") || !strings.Contains(script, "systemd-run") {
		session.Stderr().Write([]byte("build requires the documented sudo wrapper\n"))
		return 1
	}
	if !strings.Contains(script, "install -o vmlab -g vmlab -m 0644") ||
		!strings.Contains(script, "runuser -u vmlab -- env USER=vmlab LOGNAME=vmlab") {
		session.Stderr().Write([]byte("build launch is incomplete\n"))
		return 1
	}
	f.mu.Lock()
	f.buildCalls++
	f.lastLaunch = script
	f.unitLoaded = true
	f.unitActive = true
	f.buildID = "fake-build"
	if match := buildIDRE.FindStringSubmatch(script); len(match) == 2 {
		f.buildID = match[1]
	}
	f.buildExit, f.buildLog = "", ""
	delay := f.buildDelay
	f.mu.Unlock()
	go func() {
		if delay > 0 {
			time.Sleep(delay)
		}
		f.finishBuild()
	}()
	return 0
}

func (f *fakeGuest) finishBuild() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.buildFailed {
		f.buildExit, f.buildLog = "1", "build failed\n"
		f.unitActive = false
		return
	}
	var uploadedSource, uploadedScript []byte
	for path, data := range f.files {
		if !strings.Contains(path, "vmlab-prepare-") {
			continue
		}
		switch {
		case strings.HasSuffix(path, "/vmlab-gateway.cc"):
			uploadedSource = data
		case strings.HasSuffix(path, "/build-model.sh"):
			uploadedScript = data
		}
	}
	if uploadedSource != nil {
		f.files[modelStageSource] = uploadedSource
	}
	if uploadedScript != nil {
		f.files[modelStageScript] = uploadedScript
	}
	f.files[ns3Root+"/scratch/vmlab-gateway.cc"] = append([]byte(nil), f.files[modelStageSource]...)
	scenario := f.fileSHA(ns3Root + "/scratch/vmlab-gateway.cc")
	f.files[ns3Binary] = []byte("binary:" + scenario)
	f.buildInfo = "compiler=13.2.1\nsource_sha256=" + scenario
	f.buildExit, f.buildLog = "0", "scons: building vmlab-gateway\nfinished building\n"
	f.unitActive = false
}

func (f *fakeGuest) wait(session ssh.Channel) int {
	f.mu.Lock()
	limit := f.buildDelay + 5*time.Second
	f.mu.Unlock()
	deadline := time.Now().Add(limit)
	for {
		f.mu.Lock()
		if f.buildExit != "" {
			fmt.Fprintf(session, "exit=%s\nlog_begin\n%s\nlog_end\n", f.buildExit, f.buildLog)
			f.mu.Unlock()
			return 0
		}
		active := f.unitActive
		f.mu.Unlock()
		if !active {
			fmt.Fprintf(session, "error=unit stopped without a completion marker\n")
			return 1
		}
		if time.Now().After(deadline) {
			fmt.Fprintf(session, "error=build still running\n")
			return 2
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func (f *fakeGuest) fileSHA(path string) string {
	sum := sha256.Sum256(f.files[path])
	return hex.EncodeToString(sum[:])
}

func (f *fakeGuest) put(path string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = append([]byte(nil), data...)
}

func (f *fakeGuest) buildCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.buildCalls
}

func (f *fakeGuest) commandList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

// automationFixture builds a fake stand: three guests, their templates and a
// VirtualBox inventory that starts the guests when a clone is powered on.
type automationFixture struct {
	root    string
	core    *Core
	box     *fakeVBox
	cfg     labConfig
	payload []byte
	guests  map[string]*fakeGuest
	input   EnvironmentInput
}

func newAutomationFixture(t *testing.T) *automationFixture {
	t.Helper()
	root := t.TempDir()
	cfg := inventoryConfig()
	guests := map[string]*fakeGuest{
		"client":  newFakeGuest(t, "client", "vmlab-client"),
		"network": newFakeGuest(t, "network", "vmlab-network"),
		"server":  newFakeGuest(t, "server", "vmlab-server"),
	}
	for role, guest := range guests {
		value := cfg.Roles[role]
		value.Fingerprint = guest.fingerprint
		cfg.Roles[role] = value
	}
	payload := make([]byte, payloadSize)
	payloadSum := sha256.Sum256(payload)
	cfg.PayloadSHA = hex.EncodeToString(payloadSum[:])
	ca := []byte("test certificate authority")
	guests["client"].put("/home/vmlab/vmlab-stage1/CA.pem", ca)
	guests["server"].put("/home/vmlab/vmlab-stage1/https/CA.pem", ca)
	guests["server"].put("/home/vmlab/vmlab-stage1/https/www/payload.bin", payload)
	box := newFakeVBox()
	addTemplates(box, cfg)
	box.onStart = func(uuid string, info map[string]string) {
		for role, guest := range guests {
			if info["name"] == cfg.Name+"-"+role {
				port := forwardPort(info["Forwarding(0)"])
				if err := guest.start(port); err != nil {
					t.Errorf("starting fake %s: %v", role, err)
				}
			}
		}
	}
	core := coreWithFake(t, root, box)
	core.sshReady = 15 * time.Second
	return &automationFixture{root: root, core: core, box: box, cfg: cfg, payload: payload, guests: guests, input: environmentInput(t, cfg)}
}

func forwardPort(rule string) int {
	fields := strings.Split(rule, ",")
	if len(fields) < 4 {
		return 0
	}
	port := 0
	fmt.Sscanf(fields[3], "%d", &port)
	return port
}

func (f *automationFixture) stop() {
	for _, guest := range f.guests {
		guest.stop()
	}
}
