// Package guest implements KaaS's native Go SSH guest engine.
// It replaces Ansible subprocess wrappers for day-to-day guest operations
// (pubkey, checkout, setup, secrets, egress, exec, ps, and native provisioning),
// keeping security-critical guest scripts version-locked to the kaas binary.
package guest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
)

// Endpoint describes how to reach a sandbox guest over SSH.
type Endpoint struct {
	Host         string
	Port         int
	User         string
	IdentityFile string
}

// EndpointFromSandbox resolves SSH connection parameters for a registered sandbox.
func EndpointFromSandbox(sb state.Sandbox) Endpoint {
	user := sb.SSHUser
	if user == "" {
		user = os.Getenv("USER")
	}
	host := sb.SSHHost
	if host == "" {
		host = "127.0.0.1"
	}
	key := sb.SSHKey
	if key == "" {
		if home, err := os.UserHomeDir(); err == nil {
			key = filepath.Join(home, ".colima", "_lima", "_config", "user")
		}
	}
	return Endpoint{
		Host:         host,
		Port:         sb.SSHPort,
		User:         user,
		IdentityFile: key,
	}
}

// Client is an open native Go SSH connection to one sandbox guest.
type Client struct {
	endpoint Endpoint
	conn     *ssh.Client
}

// Dial opens a native Go SSH connection to ep.
func Dial(ctx context.Context, ep Endpoint) (*Client, error) {
	if ep.Port < 1 || ep.Port > 65535 {
		return nil, fmt.Errorf("invalid ssh port: %d", ep.Port)
	}
	if ep.Host == "" {
		ep.Host = "127.0.0.1"
	}
	if ep.User == "" {
		ep.User = os.Getenv("USER")
	}
	auths, err := authMethods(ep.IdentityFile)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ClientConfig{
		User:            ep.User,
		Auth:            auths,
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // local ephemeral loopback VM
		Timeout:         10 * time.Second,
	}
	addr := net.JoinHostPort(ep.Host, strconv.Itoa(ep.Port))
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	rawConn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", addr, err)
	}
	// Cancel handshake if ctx expires.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			_ = rawConn.Close()
		case <-done:
		}
	}()
	cc, chans, reqs, err := ssh.NewClientConn(rawConn, addr, cfg)
	close(done)
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("ssh handshake %s@%s: %w", ep.User, addr, err)
	}
	return &Client{endpoint: ep, conn: ssh.NewClient(cc, chans, reqs)}, nil
}

func authMethods(identityFile string) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod
	if identityFile != "" {
		keyData, err := os.ReadFile(identityFile)
		if err != nil {
			return nil, fmt.Errorf("read ssh identity %s: %w", identityFile, err)
		}
		signer, err := ssh.ParsePrivateKey(keyData)
		if err != nil {
			return nil, fmt.Errorf("parse ssh identity %s: %w", identityFile, err)
		}
		methods = append(methods, ssh.PublicKeys(signer))
	}
	if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
		if conn, err := net.Dial("unix", sock); err == nil {
			// Keep a signer factory backed by the host agent as fallback.
			ag := agent.NewClient(conn)
			methods = append(methods, ssh.PublicKeysCallback(ag.Signers))
		}
	}
	if len(methods) == 0 {
		return nil, fmt.Errorf("no ssh authentication method available (missing identity file and SSH_AUTH_SOCK)")
	}
	return methods, nil
}

// Close closes the underlying SSH connection.
func (c *Client) Close() error {
	if c == nil || c.conn == nil {
		return nil
	}
	return c.conn.Close()
}

// Raw returns the underlying *ssh.Client (used by TCP port forwarders).
func (c *Client) Raw() *ssh.Client { return c.conn }

// RunOpts configures a remote command execution.
type RunOpts struct {
	Cwd          string
	Stdin        io.Reader
	Stdout       io.Writer
	Stderr       io.Writer
	ForwardAgent bool
	Timeout      time.Duration
}

// RunResult reports the exit code of a remote command.
type RunResult struct {
	ExitCode int
}

// Run executes a command on the guest via `bash -lc` (or directly if already
// wrapped) with optional cwd, streaming stdio, timeout, and SSH agent forwarding.
func (c *Client) Run(ctx context.Context, command string, opts RunOpts) (RunResult, error) {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	sess, err := c.conn.NewSession()
	if err != nil {
		return RunResult{ExitCode: -1}, fmt.Errorf("new ssh session: %w", err)
	}
	defer sess.Close()

	var agentConn net.Conn
	if opts.ForwardAgent {
		if sock := os.Getenv("SSH_AUTH_SOCK"); sock != "" {
			if ac, dialErr := net.Dial("unix", sock); dialErr == nil {
				agentConn = ac
				defer agentConn.Close()
				if err := agent.ForwardToAgent(c.conn, agent.NewClient(ac)); err == nil {
					_ = agent.RequestAgentForwarding(sess)
				}
			}
		}
	}

	sess.Stdin = opts.Stdin
	sess.Stdout = opts.Stdout
	sess.Stderr = opts.Stderr

	remote := command
	if strings.TrimSpace(opts.Cwd) != "" {
		remote = "cd " + RemotePath(opts.Cwd) + " && " + command
	}

	done := make(chan error, 1)
	go func() {
		done <- sess.Run(remote)
	}()

	select {
	case <-ctx.Done():
		_ = sess.Signal(ssh.SIGTERM)
		_ = sess.Close()
		return RunResult{ExitCode: -1}, ctx.Err()
	case err := <-done:
		if err == nil {
			return RunResult{ExitCode: 0}, nil
		}
		if exitErr, ok := err.(*ssh.ExitError); ok {
			return RunResult{ExitCode: exitErr.ExitStatus()}, err
		}
		return RunResult{ExitCode: -1}, err
	}
}

// Output runs command and returns its stdout, surfacing stderr on error.
func (c *Client) Output(ctx context.Context, command string, opts RunOpts) (string, error) {
	var stdout, stderr bytes.Buffer
	opts.Stdout = &stdout
	opts.Stderr = &stderr
	_, err := c.Run(ctx, command, opts)
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.String(), fmt.Errorf("%s", msg)
	}
	return stdout.String(), nil
}

// Ping verifies basic SSH command execution on the guest.
func (c *Client) Ping(ctx context.Context) error {
	_, err := c.Output(ctx, "true", RunOpts{Timeout: 10 * time.Second})
	return err
}

// FileExists reports whether path exists on the guest.
func (c *Client) FileExists(ctx context.Context, path string) (bool, error) {
	res, err := c.Run(ctx, "test -f "+RemotePath(path), RunOpts{Timeout: 15 * time.Second})
	if err == nil {
		return true, nil
	}
	if res.ExitCode == 1 {
		return false, nil
	}
	return false, err
}

// WriteFile writes data to remotePath atomically via stdin so content never
// touches host temp files or remote command lines.
func (c *Client) WriteFile(ctx context.Context, remotePath string, data []byte, mode os.FileMode, sudo bool) error {
	perm := fmt.Sprintf("%04o", mode.Perm())
	target := RemotePath(remotePath)
	prefix := ""
	if sudo {
		prefix = "sudo "
	}
	script := fmt.Sprintf(
		`set -eu; dst=%s; %smkdir -p "$(dirname "$dst")"; tmp=$(mktemp); trap 'rm -f "$tmp"' EXIT; cat > "$tmp"; chmod %s "$tmp"; %smv "$tmp" "$dst"; %schmod %s "$dst"`,
		target, prefix, perm, prefix, prefix, perm,
	)
	var stderr bytes.Buffer
	_, err := c.Run(ctx, script, RunOpts{
		Stdin:   bytes.NewReader(data),
		Stderr:  &stderr,
		Timeout: 30 * time.Second,
	})
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("write %s: %s", remotePath, msg)
		}
		return fmt.Errorf("write %s: %w", remotePath, err)
	}
	return nil
}

// ShellQuote safely single-quotes a value for POSIX sh / bash.
func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// RemotePath preserves the conventional ~/ prefix for guest $HOME expansion.
func RemotePath(value string) string {
	if value == "~" {
		return "$HOME"
	}
	if strings.HasPrefix(value, "~/") {
		return "$HOME/" + ShellQuote(value[2:])
	}
	return ShellQuote(value)
}
