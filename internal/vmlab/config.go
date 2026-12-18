package vmlab

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

var roles = []string{"client", "network", "server"}
var nameRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,30}$`)
var fingerprintRE = regexp.MustCompile(`^SHA256:[A-Za-z0-9+/]{43}$`)
var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

type roleConfig struct {
	Template    string `json:"template"`
	Snapshot    string `json:"snapshot"`
	CPU         int    `json:"cpu"`
	Memory      int    `json:"memory_mib"`
	Port        int    `json:"ssh_port"`
	Fingerprint string `json:"ssh_fingerprint"`
}

type labConfig struct {
	Version    int                   `json:"schema_version"`
	Name       string                `json:"name"`
	Provider   string                `json:"provider"`
	Topology   string                `json:"topology"`
	Workload   string                `json:"workload"`
	PayloadSHA string                `json:"payload_sha256"`
	Roles      map[string]roleConfig `json:"roles"`
}

type ExperimentPlan struct {
	Version     int       `json:"schema_version"`
	Delay       []int     `json:"channel_delay_one_way_ms"`
	Rate        []int     `json:"channel_rate_mbps"`
	Loss        []float64 `json:"loss_per_direction_pct"`
	Repeats     int       `json:"repeats"`
	Seed        int       `json:"random_seed"`
	Timeout     int       `json:"run_timeout_s"`
	Parallelism int       `json:"parallelism"`
	Quality     string    `json:"quality_profile"`
}

func readJSON(path string, value any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("%s: expected one JSON value", path)
	}
	return nil
}

func (c labConfig) validate() error {
	if c.Version != 1 || !nameRE.MatchString(c.Name) || c.Provider != "virtualbox" ||
		c.Topology != "three-vm-ns3-gateway-v1" || c.Workload != "https-file-v1" || !shaRE.MatchString(c.PayloadSHA) {
		return errors.New("invalid lab schema, name, provider, topology or workload")
	}
	if len(c.Roles) != len(roles) {
		return errors.New("expected client, network and server roles")
	}
	ports := make(map[int]bool)
	templates := make(map[string]bool)
	for _, role := range roles {
		r := c.Roles[role]
		if r.Template == "" || !uuidRE.MatchString(r.Snapshot) || r.CPU < 1 || r.Memory < 512 ||
			r.Port < 1024 || r.Port > 65535 || !fingerprintRE.MatchString(r.Fingerprint) {
			return fmt.Errorf("%s: invalid template, snapshot, resources or SSH configuration", role)
		}
		if ports[r.Port] || templates[r.Template] {
			return errors.New("SSH ports and templates must be distinct")
		}
		ports[r.Port], templates[r.Template] = true, true
	}
	return nil
}

func (p ExperimentPlan) validate() error {
	if p.Version != 1 || len(p.Delay) == 0 || len(p.Rate) == 0 || len(p.Loss) == 0 ||
		p.Repeats < 1 || p.Timeout < 1 || p.Seed < 1 || p.Parallelism != 1 || p.Quality != "validated-local-v1" {
		return errors.New("invalid run plan")
	}
	for _, value := range p.Delay {
		if value < 0 {
			return errors.New("channel delay must be nonnegative")
		}
	}
	for _, value := range p.Rate {
		if value <= 0 {
			return errors.New("channel rate must be positive")
		}
	}
	for _, value := range p.Loss {
		if value < 0 || value > 100 {
			return errors.New("packet loss must be in 0..100 percent")
		}
	}
	return nil
}

// executable checks that the plan stays inside the envelope the only approved
// profile can run. The schema accepts wider ranges for future profiles, so
// validate, up, run and resume must all apply this check before any resource is
// created or changed.
func (p ExperimentPlan) executable() error {
	if len(p.Delay) != 1 || len(p.Rate) != 1 || len(p.Loss) != 1 {
		return errors.New("validated-local-v1 runs one experiment point: channel_delay_one_way_ms, channel_rate_mbps and loss_per_direction_pct must each hold exactly one value")
	}
	if p.Delay[0] != 0 && p.Delay[0] != 25 {
		return fmt.Errorf("channel_delay_one_way_ms: %d is not supported by validated-local-v1, allowed 0 or 25", p.Delay[0])
	}
	if p.Rate[0] != 10 {
		return fmt.Errorf("channel_rate_mbps: %d is not supported by validated-local-v1, allowed 10", p.Rate[0])
	}
	if p.Loss[0] != 0 {
		return fmt.Errorf("loss_per_direction_pct: %v is not supported by validated-local-v1, allowed 0", p.Loss[0])
	}
	if p.Repeats < 1 || p.Repeats > 2 {
		return fmt.Errorf("repeats: %d is not supported by validated-local-v1, allowed 1 or 2", p.Repeats)
	}
	if p.Seed != 100 {
		return fmt.Errorf("random_seed: %d is not supported by validated-local-v1, allowed 100", p.Seed)
	}
	if p.Timeout != 120 {
		return fmt.Errorf("run_timeout_s: %d is not supported by validated-local-v1, allowed 120", p.Timeout)
	}
	if p.Parallelism != 1 {
		return fmt.Errorf("parallelism: %d is not supported by validated-local-v1, allowed 1", p.Parallelism)
	}
	return nil
}
