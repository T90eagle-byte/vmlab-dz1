package vmlab

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"
)

const (
	clientCAPath  = "/home/vmlab/vmlab-stage1/CA.pem"
	serverCAPath  = "/home/vmlab/vmlab-stage1/https/CA.pem"
	payloadPath   = "/home/vmlab/vmlab-stage1/https/www/payload.bin"
	payloadSize64 = int64(payloadSize)
)

// CAStatus reports the trusted certificate hashes of Client and Server.
type CAStatus struct {
	ClientSHA256 string
	ServerSHA256 string
	Match        bool
}

// PayloadStatus reports the control file used by the HTTPS workload.
type PayloadStatus struct {
	Size     int64
	SHA256   string
	Expected string
	Match    bool
}

// WorkloadStatus is the structured readiness result of the HTTPS workload.
type WorkloadStatus struct {
	CA      CAStatus
	Payload PayloadStatus
}

func clientWorkloadScript() string {
	return `# vmlab:workload
set -eu
printf 'client_ca='; sha256sum ` + shellQuote(clientCAPath) + ` | cut -d ' ' -f 1
`
}

func serverWorkloadScript() string {
	return `# vmlab:workload
set -eu
printf 'server_ca='; sha256sum ` + shellQuote(serverCAPath) + ` | cut -d ' ' -f 1
printf 'payload_size='; stat -c %s ` + shellQuote(payloadPath) + `
printf 'payload_sha='; sha256sum ` + shellQuote(payloadPath) + ` | cut -d ' ' -f 1
`
}

// checkWorkload verifies both trusted CA files and the control payload against
// the configuration. The expected hash is never replaced by an observed one.
func checkWorkload(ctx context.Context, client, server *ssh.Client, cfg labConfig) (WorkloadStatus, error) {
	var status WorkloadStatus
	var clientOutput, serverOutput lockedBuffer
	if err := rootCommand(ctx, client, clientWorkloadScript(), &clientOutput); err != nil {
		return status, fmt.Errorf("Client workload files: %w", err)
	}
	if err := rootCommand(ctx, server, serverWorkloadScript(), &serverOutput); err != nil {
		return status, fmt.Errorf("Server workload files: %w", err)
	}
	clientValues := markerValues(clientOutput.String())
	values := markerValues(serverOutput.String())
	status.CA.ClientSHA256 = clientValues["client_ca"]
	status.CA.ServerSHA256 = values["server_ca"]
	if status.CA.ClientSHA256 == "" || status.CA.ServerSHA256 == "" {
		return status, fmt.Errorf("CA certificate is missing on %s", missingRole(status.CA.ClientSHA256, status.CA.ServerSHA256))
	}
	if status.CA.ClientSHA256 != status.CA.ServerSHA256 {
		return status, fmt.Errorf("Client and Server CA certificates differ: %s and %s", status.CA.ClientSHA256, status.CA.ServerSHA256)
	}
	status.CA.Match = true
	size, err := strconv.ParseInt(values["payload_size"], 10, 64)
	if err != nil {
		return status, fmt.Errorf("control payload size is unavailable")
	}
	status.Payload = PayloadStatus{Size: size, SHA256: values["payload_sha"], Expected: cfg.PayloadSHA}
	if size != payloadSize64 {
		return status, fmt.Errorf("control payload size is %d bytes, expected %d", size, payloadSize64)
	}
	if status.Payload.SHA256 != cfg.PayloadSHA {
		return status, fmt.Errorf("control payload SHA-256 is %s, expected %s", status.Payload.SHA256, cfg.PayloadSHA)
	}
	status.Payload.Match = true
	return status, nil
}

func missingRole(client, server string) string {
	if client == "" && server == "" {
		return "Client and Server"
	}
	if client == "" {
		return "Client"
	}
	return "Server"
}

func markerValues(output string) map[string]string {
	values := make(map[string]string)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		key, value, ok := strings.Cut(line, "=")
		if ok {
			values[key] = value
		}
	}
	return values
}

// CheckWorkload verifies the HTTPS workload files of an existing project
// without taking the project lock or changing the stand.
func (c *Core) CheckWorkload(ctx context.Context, project string) (WorkloadStatus, error) {
	s, err := openProjectReadOnly(ctx, c.root, project)
	if err != nil {
		return WorkloadStatus{}, err
	}
	s.core = c
	defer s.close()
	cfg, err := s.configuration(ctx, project)
	if err != nil {
		return WorkloadStatus{}, err
	}
	signer, err := identity()
	if err != nil {
		return WorkloadStatus{}, err
	}
	client, err := guest(ctx, cfg.Roles["client"], signer)
	if err != nil {
		return WorkloadStatus{}, fmt.Errorf("client: %w", err)
	}
	defer client.Close()
	server, err := guest(ctx, cfg.Roles["server"], signer)
	if err != nil {
		return WorkloadStatus{}, fmt.Errorf("server: %w", err)
	}
	defer server.Close()
	return checkWorkload(ctx, client, server, cfg)
}
