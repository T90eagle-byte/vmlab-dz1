package vmlab

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	sshReadyTimeout  = 5 * time.Minute
	sshReadyInterval = 2 * time.Second
	sshProbeTimeout  = 8 * time.Second
)

// PrepareClonesResult reports the deployed clones and their confirmed SSH state.
type PrepareClonesResult struct {
	Project  string
	Machines []Machine
	Ports    map[string]int
	Guests   []GuestStatus
}

// PrepareInput names the configuration and the sources installed on Network.
type PrepareInput struct {
	Config       string
	Plan         string
	BuildScript  string
	ScenarioFile string
}

// PrepareResult is the structured outcome of a completed preparation.
type PrepareResult struct {
	Project  string
	Machines []Machine
	Ports    map[string]int
	Guests   []GuestStatus
	Model    ModelInfo
	CA       CAStatus
	Payload  PayloadStatus
	LogPath  string
}

// Prepare runs the full stand preparation: environment and ports, clones, SSH
// readiness, the Network model build and the HTTPS workload check. Every step
// keeps the project locked, so a second manager cannot change the stand in the
// middle of the sequence.
func (c *Core) Prepare(ctx context.Context, in PrepareInput) (result PrepareResult, err error) {
	cfg, env, err := c.checkEnvironment(ctx, EnvironmentInput{Config: in.Config, Plan: in.Plan, BuildScript: in.BuildScript, ScenarioFile: in.ScenarioFile})
	if err != nil {
		return result, fmt.Errorf("environment: %w", err)
	}
	result.Project, result.Ports = cfg.Name, env.Ports
	for _, warning := range env.Warnings {
		c.emit("warning", "prepare: %s", warning)
	}
	c.emit("prepare", "prepare %s: deploying clones", cfg.Name)
	s, err := openProject(ctx, c.root, cfg.Name, true)
	if err != nil {
		return result, err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return result, fmt.Errorf("%w; run resume for the unfinished series first", err)
	}
	if err := s.saveConfig(ctx, cfg); err != nil {
		return result, fmt.Errorf("deploy: %w", err)
	}
	if err := deploy(ctx, s, c.box, cfg, false); err != nil {
		return result, fmt.Errorf("deploy: %w", err)
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return result, err
	}
	result.Machines = machines

	logDir := filepath.Join(s.dir, "prepare")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		return result, err
	}
	logPath := filepath.Join(logDir, "prepare.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return result, err
	}
	defer logFile.Close()
	result.LogPath = logPath
	fmt.Fprintf(logFile, "\n=== prepare %s ===\n", cfg.Name)

	c.emit("prepare", "prepare %s: waiting for SSH", cfg.Name)
	guests, err := c.waitForGuests(ctx, s, cfg, machines)
	if err != nil {
		return result, fmt.Errorf("ssh: %w", err)
	}
	result.Guests = guests

	signer, err := identity()
	if err != nil {
		return result, err
	}
	network, err := guest(ctx, cfg.Roles["network"], signer)
	if err != nil {
		return result, fmt.Errorf("network: %w", err)
	}
	defer network.Close()
	client, err := guest(ctx, cfg.Roles["client"], signer)
	if err != nil {
		return result, fmt.Errorf("client: %w", err)
	}
	defer client.Close()
	server, err := guest(ctx, cfg.Roles["server"], signer)
	if err != nil {
		return result, fmt.Errorf("server: %w", err)
	}
	defer server.Close()

	c.emit("prepare", "prepare %s: preparing the Network model", cfg.Name)
	model, err := prepareModel(ctx, cfg, network, in.BuildScript, in.ScenarioFile, logFile, c.modelBuildTimeout(), c.modelWaitSlack())
	if err != nil {
		return result, fmt.Errorf("model: %w", err)
	}
	model.LogPath = logPath
	result.Model = model

	c.emit("prepare", "prepare %s: checking the HTTPS workload", cfg.Name)
	workload, err := checkWorkload(ctx, client, server, cfg)
	if err != nil {
		return result, fmt.Errorf("workload: %w", err)
	}
	result.CA, result.Payload = workload.CA, workload.Payload
	fmt.Fprintf(logFile, "ca=%s payload=%d %s\n", workload.CA.ClientSHA256, workload.Payload.Size, workload.Payload.SHA256)
	c.emit("prepare", "prepare %s: waiting for Network clock synchronization", cfg.Name)
	if err := waitNetworkClock(ctx, network, logFile); err != nil {
		return result, err
	}
	c.emit("prepare", "prepare %s: ready", cfg.Name)
	return result, nil
}

func (c *Core) sshReadyTimeout() time.Duration {
	if c.sshReady > 0 {
		return c.sshReady
	}
	return sshReadyTimeout
}

// PrepareClones deploys or reuses the project clones, then waits until every
// guest accepts the trusted SSH key and the service account can run sudo -n.
func (c *Core) PrepareClones(ctx context.Context, in EnvironmentInput) (PrepareClonesResult, error) {
	var out PrepareClonesResult
	cfg, env, err := c.checkEnvironment(ctx, in)
	if err != nil {
		return out, err
	}
	out.Project, out.Ports = cfg.Name, env.Ports
	for _, warning := range env.Warnings {
		c.emit("warning", "prepare: %s", warning)
	}
	s, err := openProject(ctx, c.root, cfg.Name, true)
	if err != nil {
		return out, err
	}
	s.core = c
	defer s.close()
	if err := s.checkPending(ctx); err != nil {
		return out, fmt.Errorf("%w; run resume for the unfinished series first", err)
	}
	if err := s.saveConfig(ctx, cfg); err != nil {
		return out, err
	}
	if err := deploy(ctx, s, c.box, cfg, false); err != nil {
		return out, fmt.Errorf("deploy: %w", err)
	}
	machines, err := s.machines(ctx)
	if err != nil {
		return out, err
	}
	out.Machines = machines
	guests, err := c.waitForGuests(ctx, s, cfg, machines)
	if err != nil {
		return out, err
	}
	out.Guests = guests
	return out, nil
}

// waitForGuests polls each role until its SSH service and service account are
// ready. Wrong host keys and rejected credentials stop the wait immediately;
// connection refusals and resets while the guest boots are retried until the
// deadline.
func (c *Core) waitForGuests(ctx context.Context, s *projectStore, cfg labConfig, machines []Machine) ([]GuestStatus, error) {
	signer, err := identity()
	if err != nil {
		return nil, err
	}
	for _, m := range machines {
		if err := checkGuestBinding(ctx, c.box, s, m, cfg); err != nil {
			return nil, err
		}
	}
	ready := make(map[string]GuestStatus, len(machines))
	last := make(map[string]error, len(machines))
	deadline := time.Now().Add(c.sshReadyTimeout())
	for {
		for _, m := range machines {
			if _, ok := ready[m.Role]; ok {
				continue
			}
			config := cfg.Roles[m.Role]
			client, err := guest(ctx, config, signer)
			if err != nil {
				if permanentSSHError(err) {
					return nil, fmt.Errorf("%s: %w", m.Role, err)
				}
				last[m.Role] = err
				continue
			}
			probe, cancel := context.WithTimeout(ctx, sshProbeTimeout)
			var output lockedBuffer
			stderr, err := executeGuest(probe, client, "hostname\nid -un\nsudo -n true\n", &output)
			cancel()
			client.Close()
			if err != nil {
				if permanentSSHError(err) || stderr != "" {
					return nil, fmt.Errorf("%s: SSH readiness probe failed: %w: %s", m.Role, err, stderr)
				}
				last[m.Role] = err
				continue
			}
			hostname, user := firstLines(output.String())
			if user != "vmlab-agent" {
				return nil, fmt.Errorf("%s: SSH login user is %q, expected vmlab-agent", m.Role, user)
			}
			delete(last, m.Role)
			ready[m.Role] = GuestStatus{Role: m.Role, UUID: m.UUID, SSHPort: config.Port, Hostname: hostname, SSH: "ready"}
			c.emit("ssh", "%s SSH ready on 127.0.0.1:%d", m.Role, config.Port)
		}
		if len(ready) == len(machines) {
			out := make([]GuestStatus, 0, len(machines))
			for _, m := range machines {
				out = append(out, ready[m.Role])
			}
			return out, nil
		}
		if time.Now().After(deadline) {
			var detail string
			for _, m := range machines {
				if _, ok := ready[m.Role]; ok {
					continue
				}
				if err := last[m.Role]; err != nil {
					detail += fmt.Sprintf("; %s: %v", m.Role, err)
				} else {
					detail += fmt.Sprintf("; %s: no answer", m.Role)
				}
			}
			return nil, fmt.Errorf("SSH did not become ready in %s%s", c.sshReadyTimeout(), detail)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sshReadyInterval):
		}
	}
}

// firstLines returns the hostname and login user reported by the readiness probe.
func firstLines(text string) (string, string) {
	parts := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var values []string
	for _, part := range parts {
		if value := strings.TrimSpace(part); value != "" {
			values = append(values, value)
		}
	}
	if len(values) >= 2 {
		return values[0], values[1]
	}
	if len(values) == 1 {
		return values[0], ""
	}
	return "", ""
}
