package vmlab

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	sshConnectTimeout   = 3 * time.Second
	sshHandshakeTimeout = 6 * time.Second
	sshCommandTimeout   = 30 * time.Second
	sshSessionTimeout   = 5 * time.Second
	sshCloseTimeout     = 5 * time.Second
)

var errHostKeyMismatch = errors.New("guest host key does not match the trusted template fingerprint")

func identity() (ssh.Signer, error) {
	path := os.Getenv("VMLAB_SSH_KEY")
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, ".ssh", "vmlab_ed25519")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ssh.ParsePrivateKey(data)
}

func guest(ctx context.Context, r roleConfig, signer ssh.Signer) (*ssh.Client, error) {
	address := fmt.Sprintf("127.0.0.1:%d", r.Port)
	dialer := net.Dialer{Timeout: sshConnectTimeout}
	socket, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, fmt.Errorf("ssh %s: %w", address, err)
	}
	socket.SetDeadline(time.Now().Add(sshHandshakeTimeout))
	config := ssh.ClientConfig{
		User: "vmlab-agent", Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			if ssh.FingerprintSHA256(key) != r.Fingerprint {
				return errHostKeyMismatch
			}
			return nil
		},
	}
	connection, chans, requests, err := ssh.NewClientConn(socket, address, &config)
	if err != nil {
		socket.Close()
		return nil, fmt.Errorf("ssh %s: %w", address, err)
	}
	socket.SetDeadline(time.Time{})
	return ssh.NewClient(connection, chans, requests), nil
}

// lockedBuffer collects remote stderr while the session goroutine may still be
// running after a cancellation.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *lockedBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *lockedBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// permanentSSHError reports failures that will not disappear by waiting for the
// guest to finish booting: a wrong host key or rejected credentials.
func permanentSSHError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errHostKeyMismatch) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"unable to authenticate", "no supported methods", "host key", "knownhosts"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// ns-3.44 reads system_clock. A boot-time chronyd step during warmup
// looks like a missed realtime deadline even when the VM keeps up.
func waitNetworkClock(ctx context.Context, network *ssh.Client, log io.Writer) error {
	const script = `set -eu
state=$(systemctl show chronyd.service --property=ActiveState --value)
case "$state" in
    active|activating|reloading) sudo -n chronyc -n waitsync 90 0.05 0 1 ;;
    inactive) echo "chronyd inactive" ;;
    *) echo "unexpected chronyd state: $state" >&2; exit 1 ;;
esac
`
	stderr, err := executeGuestTimeout(ctx, network, script, log, 100*time.Second)
	if err != nil {
		return fmt.Errorf("Network: не удалось подтвердить синхронизацию часов, проверьте chronyc tracking и источники времени: %w %s", err, strings.TrimSpace(stderr))
	}
	return nil
}

// executeGuest runs one shell script on the guest with the standard command
// deadline.
func executeGuest(ctx context.Context, c *ssh.Client, script string, stdout io.Writer) (string, error) {
	return executeGuestTimeout(ctx, c, script, stdout, sshCommandTimeout)
}

// executeGuestTimeout runs one shell script on the guest. Session creation and
// the remote command are bounded: a stuck transport is closed, but closing the
// SSH connection is not treated as proof that the guest job finished.
func executeGuestTimeout(ctx context.Context, c *ssh.Client, script string, stdout io.Writer, timeout time.Duration) (string, error) {
	return runGuestSession(ctx, c, "sh -s", strings.NewReader(script), stdout, timeout)
}

// runGuestSession runs one command on the guest with the provided stdin. It is
// used both for scripts and for copying file contents without an SCP binary.
func runGuestSession(ctx context.Context, c *ssh.Client, command string, stdin io.Reader, stdout io.Writer, timeout time.Duration) (string, error) {
	if c == nil {
		return "", errors.New("ssh: no connection")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type sessionResult struct {
		session *ssh.Session
		err     error
	}
	opened := make(chan sessionResult, 1)
	go func() {
		session, err := c.NewSession()
		opened <- sessionResult{session, err}
	}()
	var session *ssh.Session
	select {
	case result := <-opened:
		if result.err != nil {
			return "", result.err
		}
		session = result.session
	case <-time.After(sshSessionTimeout):
		c.Close()
		return "", errors.New("ssh: session creation timed out")
	case <-ctx.Done():
		c.Close()
		return "", ctx.Err()
	}
	// Session.Close can itself wait for a blocked network write.
	stopClose := context.AfterFunc(ctx, func() { c.Close() })
	defer stopClose()
	defer session.Close()
	session.Stdin = stdin
	session.Stdout = stdout
	var stderr lockedBuffer
	session.Stderr = &stderr
	done := make(chan error, 1)
	go func() { done <- session.Run(command) }()
	select {
	case err := <-done:
		return stderr.String(), err
	case <-ctx.Done():
		// Closing the transport unblocks both channel writes and remote output.
		c.Close()
		select {
		case <-done:
		case <-time.After(sshCloseTimeout):
			return stderr.String(), fmt.Errorf("ssh command did not stop: %w", ctx.Err())
		}
		return stderr.String(), ctx.Err()
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
