// Package lima wraps the `limactl` CLI directly so KaaS can manage Ubuntu VMs
// without requiring Colima as an intermediate wrapper.
package lima

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/colima"
)

// Instance is one row from `limactl list --json`.
type Instance struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Arch   string `json:"arch"`
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory"`
	Disk   int64  `json:"disk"`
}

// StartOptions configures creating or starting a direct Lima Ubuntu VM.
type StartOptions struct {
	Name    string
	CPUs    int
	Memory  int // GiB
	Disk    int // GiB
	Arch    string
	SSHPort int
}

// Client wraps `limactl`.
type Client struct {
	Bin     string
	Prefix  string // instance name prefix (default "kaas-") so KaaS never collides with non-KaaS Lima VMs
	Timeout time.Duration
	Stdout  io.Writer
	Stderr  io.Writer
}

func New() *Client {
	return &Client{
		Bin:     "limactl",
		Prefix:  "kaas-",
		Timeout: 30 * time.Second,
	}
}

func (c *Client) bin() string {
	if c.Bin != "" {
		return c.Bin
	}
	return "limactl"
}

func (c *Client) instanceName(profile string) string {
	return c.Prefix + profile
}

func (c *Client) trimProfile(instance string) (string, bool) {
	if c.Prefix == "" {
		return instance, true
	}
	if !strings.HasPrefix(instance, c.Prefix) {
		return "", false
	}
	return strings.TrimPrefix(instance, c.Prefix), true
}

func (c *Client) Output() io.Writer {
	if c.Stdout != nil {
		return c.Stdout
	}
	return os.Stdout
}

func (c *Client) ErrorOutput() io.Writer {
	if c.Stderr != nil {
		return c.Stderr
	}
	return os.Stderr
}

// Available reports whether `limactl` is on PATH.
func (c *Client) Available() error {
	if _, err := exec.LookPath(c.bin()); err != nil {
		return fmt.Errorf("limactl not found on PATH (macOS: brew install lima; Linux: see docs)")
	}
	return nil
}

// List returns KaaS-managed Lima instances (stripping Prefix).
func (c *Client) List(ctx context.Context) ([]Instance, error) {
	out, err := c.run(ctx, "list", "--json")
	if err != nil {
		if strings.TrimSpace(string(out)) == "" {
			return nil, nil
		}
		return nil, err
	}
	return c.parseList(out)
}

func (c *Client) parseList(out []byte) ([]Instance, error) {
	var instances []Instance
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var inst Instance
		if err := json.Unmarshal([]byte(line), &inst); err != nil {
			return nil, fmt.Errorf("parse limactl list json: %w", err)
		}
		if name, ok := c.trimProfile(inst.Name); ok {
			inst.Name = name
			instances = append(instances, inst)
		}
	}
	return instances, nil
}

// InstanceStatus returns status for one profile, or "" if absent.
func (c *Client) InstanceStatus(ctx context.Context, name string) (string, error) {
	list, err := c.List(ctx)
	if err != nil {
		return "", err
	}
	for _, inst := range list {
		if inst.Name == name {
			return inst.Status, nil
		}
	}
	return "", nil
}

// Create creates and starts a new Ubuntu Lima VM for opts.Name.
func (c *Client) Create(ctx context.Context, opts StartOptions) error {
	if opts.Name == "" {
		return fmt.Errorf("profile name is required")
	}
	args := []string{"start", "--tty=false", "--name=" + c.instanceName(opts.Name)}
	if opts.CPUs > 0 {
		args = append(args, "--cpus="+strconv.Itoa(opts.CPUs))
	}
	if opts.Memory > 0 {
		args = append(args, "--memory="+strconv.Itoa(opts.Memory))
	}
	if opts.Disk > 0 {
		args = append(args, "--disk="+strconv.Itoa(opts.Disk))
	}
	if opts.Arch != "" {
		args = append(args, "--arch="+opts.Arch)
	}
	if opts.SSHPort > 0 {
		args = append(args, "--set=.ssh.localPort="+strconv.Itoa(opts.SSHPort))
	}
	args = append(args, "template://ubuntu")
	return c.runStreaming(ctx, 15*time.Minute, args...)
}

// Start starts an existing stopped Lima VM.
func (c *Client) Start(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("profile name is required")
	}
	return c.runStreaming(ctx, 10*time.Minute, "start", "--tty=false", c.instanceName(name))
}

// Stop stops a running Lima VM without deleting its disk.
func (c *Client) Stop(ctx context.Context, name string) error {
	if name == "" {
		return fmt.Errorf("profile name is required")
	}
	return c.runStreaming(ctx, 5*time.Minute, "stop", c.instanceName(name))
}

// Delete removes a Lima VM and its disk.
func (c *Client) Delete(ctx context.Context, name string, force bool) error {
	if name == "" {
		return fmt.Errorf("profile name is required")
	}
	args := []string{"delete"}
	if force {
		args = append(args, "--force")
	}
	args = append(args, c.instanceName(name))
	return c.runStreaming(ctx, 5*time.Minute, args...)
}

// Clone clones a stopped Lima VM under target and starts it.
func (c *Client) Clone(ctx context.Context, source, target string, sshPort int) error {
	if source == "" || target == "" {
		return fmt.Errorf("source and target profile names are required")
	}
	args := []string{"clone", "--tty=false", c.instanceName(source), c.instanceName(target)}
	if sshPort > 0 {
		args = append(args, "--set=.ssh.localPort="+strconv.Itoa(sshPort))
	}
	if err := c.runStreaming(ctx, 15*time.Minute, args...); err != nil {
		return err
	}
	return c.Start(ctx, target)
}

// SSHConfig parses `limactl show-ssh --format config <instance>`.
func (c *Client) SSHConfig(ctx context.Context, name string) (*colima.SSHConfig, error) {
	out, err := c.run(ctx, "show-ssh", "--format", "config", c.instanceName(name))
	if err != nil {
		return nil, err
	}
	return colima.ParseSSHConfig(string(out))
}

// UsedSSHPorts returns SSH ports currently used by KaaS Lima instances.
func (c *Client) UsedSSHPorts(ctx context.Context) ([]int, error) {
	list, err := c.List(ctx)
	if err != nil {
		return nil, err
	}
	var ports []int
	for _, inst := range list {
		cfg, err := c.SSHConfig(ctx, inst.Name)
		if err != nil {
			continue
		}
		ports = append(ports, cfg.Port)
	}
	return ports, nil
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.bin(), args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return stdout.Bytes(), fmt.Errorf("limactl %s: %s", strings.Join(args, " "), msg)
	}
	return stdout.Bytes(), nil
}

func (c *Client) runStreaming(ctx context.Context, timeout time.Duration, args ...string) error {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.bin(), args...)
	cmd.Stdout = c.Output()
	cmd.Stderr = c.ErrorOutput()
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("limactl %s: %w", strings.Join(args, " "), err)
	}
	return nil
}
