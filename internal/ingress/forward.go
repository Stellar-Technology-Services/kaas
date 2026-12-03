package ingress

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Forwarder maintains multiplexed, auto-reconnecting native Go SSH TCP tunnels
// for published sandbox services — zero `ssh -N -L` child processes.
type Forwarder struct {
	mu      sync.Mutex
	tunnels map[string]*activeTunnel // key: hostname
}

type activeTunnel struct {
	route  Route
	cancel context.CancelFunc
	ln     net.Listener
}

// NewForwarder constructs an empty native SSH forwarder.
func NewForwarder() *Forwarder {
	return &Forwarder{tunnels: map[string]*activeTunnel{}}
}

// Sync reconciles active local TCP listeners and SSH tunnels with routes.
func (f *Forwarder) Sync(routes []Route) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	wanted := make(map[string]Route, len(routes))
	for _, r := range routes {
		if r.Hostname == "" || r.HostPort < 1 || r.GuestPort < 1 || r.SSHPort < 1 {
			continue
		}
		wanted[r.Hostname] = r
	}

	for host, t := range f.tunnels {
		w, ok := wanted[host]
		if !ok || !sameTunnelTarget(t.route, w) {
			t.stop()
			delete(f.tunnels, host)
		}
	}

	var firstErr error
	for host, route := range wanted {
		if _, ok := f.tunnels[host]; ok {
			continue
		}
		t, err := startNativeTunnel(route)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("forward %s: %w", host, err)
			}
			continue
		}
		f.tunnels[host] = t
	}
	return firstErr
}

// StopAll closes every local listener and active SSH tunnel.
func (f *Forwarder) StopAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for host, t := range f.tunnels {
		t.stop()
		delete(f.tunnels, host)
	}
}

func sameTunnelTarget(a, b Route) bool {
	return a.HostPort == b.HostPort &&
		a.GuestPort == b.GuestPort &&
		a.SSHHost == b.SSHHost &&
		a.SSHPort == b.SSHPort &&
		a.SSHUser == b.SSHUser &&
		a.SSHKey == b.SSHKey
}

func (t *activeTunnel) stop() {
	if t.cancel != nil {
		t.cancel()
	}
	if t.ln != nil {
		_ = t.ln.Close()
	}
}

func startNativeTunnel(r Route) (*activeTunnel, error) {
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", r.HostPort))
	if err != nil {
		return nil, fmt.Errorf("listen 127.0.0.1:%d: %w", r.HostPort, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t := &activeTunnel{route: r, cancel: cancel, ln: ln}
	go t.serve(ctx)
	return t, nil
}

// serve accepts local TCP connections and dials the guest port over a shared,
// auto-reconnecting SSH connection.
func (t *activeTunnel) serve(ctx context.Context) {
	var (
		sshMu  sync.Mutex
		client *ssh.Client
	)
	defer func() {
		sshMu.Lock()
		if client != nil {
			_ = client.Close()
		}
		sshMu.Unlock()
	}()

	getClient := func() (*ssh.Client, error) {
		sshMu.Lock()
		defer sshMu.Unlock()
		if client != nil {
			// Verify the connection is still alive via a lightweight keepalive check.
			if _, _, err := client.SendRequest("keepalive@kaas", true, nil); err == nil {
				return client, nil
			}
			_ = client.Close()
			client = nil
		}
		c, err := dialTunnelSSH(ctx, t.route)
		if err != nil {
			return nil, err
		}
		client = c
		return client, nil
	}

	guestAddr := fmt.Sprintf("127.0.0.1:%d", t.route.GuestPort)
	for {
		localConn, err := t.ln.Accept()
		if err != nil {
			return
		}
		go func(lc net.Conn) {
			defer lc.Close()
			c, err := getClient()
			if err != nil {
				return
			}
			remoteConn, err := c.Dial("tcp", guestAddr)
			if err != nil {
				// Retry once with a fresh SSH connection in case the VM restarted.
				sshMu.Lock()
				if client == c {
					_ = client.Close()
					client = nil
				}
				sshMu.Unlock()
				c, err = getClient()
				if err != nil {
					return
				}
				remoteConn, err = c.Dial("tcp", guestAddr)
				if err != nil {
					return
				}
			}
			defer remoteConn.Close()
			done := make(chan struct{}, 2)
			go func() { _, _ = io.Copy(remoteConn, lc); done <- struct{}{} }()
			go func() { _, _ = io.Copy(lc, remoteConn); done <- struct{}{} }()
			<-done
		}(localConn)
	}
}

func dialTunnelSSH(ctx context.Context, r Route) (*ssh.Client, error) {
	user := r.SSHUser
	if user == "" {
		user = os.Getenv("USER")
	}
	host := r.SSHHost
	if host == "" {
		host = "127.0.0.1"
	}
	key := r.SSHKey
	if key == "" {
		if home, err := os.UserHomeDir(); err == nil {
			key = filepath.Join(home, ".colima", "_lima", "_config", "user")
		}
	}
	keyBytes, err := os.ReadFile(key)
	if err != nil {
		return nil, fmt.Errorf("read ssh key %s: %w", key, err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return nil, fmt.Errorf("parse ssh key %s: %w", key, err)
	}
	cfg := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	addr := net.JoinHostPort(host, strconv.Itoa(r.SSHPort))
	raw, err := (&net.Dialer{Timeout: 10 * time.Second}).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	cc, chans, reqs, err := ssh.NewClientConn(raw, addr, cfg)
	if err != nil {
		_ = raw.Close()
		return nil, err
	}
	return ssh.NewClient(cc, chans, reqs), nil
}
