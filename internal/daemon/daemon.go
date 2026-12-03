// Package daemon implements KaaS's unified host daemon (`kaas daemon`).
// One lightweight, auto-started background process owns all four host runtime
// responsibilities:
//   1. Multi-sandbox delegated HTTP(S) egress proxies (credentials in memory only)
//   2. Host loopback HTTP ingress (*.kaas.test) + UDP DNS + native Go SSH forwards
//   3. Auto-stop deadline enforcement (works even without opening the Web UI)
//   4. Embedded loopback management dashboard (kaas ui)
package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/egress/proxy"
	eruntime "github.com/Stellar-Technology-Services/kaas/internal/egress/runtime"
	"github.com/Stellar-Technology-Services/kaas/internal/ingress"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"github.com/Stellar-Technology-Services/kaas/internal/ui"
)

// Options configures the unified host daemon.
type Options struct {
	Root           string // default: ~/.kaas/daemon
	StatePath      string
	LogsDir        string
	EgressRoot     string // per-sandbox CA directories (~/.kaas/egress)
	IngressRuntime config.IngressRuntime
	UIRuntime      config.UIRuntime
	Defaults       config.Defaults
	Executable     string
	NoUI           bool
	NoIngress      bool
}

// Request is a control-socket RPC sent over the 0600 Unix domain socket.
type Request struct {
	Action string `json:"action"` // status | stop | egress_ensure | egress_reload | egress_status | egress_stop | egress_remove | ingress_reload | ingress_status

	// Egress fields (values stay in memory only, never persisted)
	Sandbox     string            `json:"sandbox,omitempty"`
	Listen      string            `json:"listen,omitempty"`
	Policy      config.Egress     `json:"policy,omitempty"`
	Credentials map[string]string `json:"credentials,omitempty"`

	// Ingress fields
	Routes []ingress.Route `json:"routes,omitempty"`
}

// Response is a redacted control-socket reply.
type Response struct {
	OK            bool            `json:"ok"`
	Error         string          `json:"error,omitempty"`
	PID           int             `json:"pid,omitempty"`
	UIListen      string          `json:"ui_listen,omitempty"`
	IngressListen string          `json:"ingress_listen,omitempty"`
	DNSListen     string          `json:"dns_listen,omitempty"`
	Domain        string          `json:"domain,omitempty"`
	IngressRoutes int             `json:"ingress_routes,omitempty"`
	EgressProxies []EgressSummary `json:"egress_proxies,omitempty"`
	Egress        *EgressSummary  `json:"egress,omitempty"`
}

// EgressSummary is redacted status for one sandbox's in-process egress proxy.
type EgressSummary struct {
	Sandbox       string `json:"sandbox"`
	Running       bool   `json:"running"`
	Listen        string `json:"listen,omitempty"`
	CAFingerprint string `json:"ca_fingerprint,omitempty"`
}

type managedEgress struct {
	sandbox       string
	listen        string
	caFingerprint string
	server        *proxy.Server
	closeFn       func() error
}

func Socket(root string) string  { return filepath.Join(root, "daemon.sock") }
func PidFile(root string) string { return filepath.Join(root, "daemon.pid") }
func LogFile(root string) string { return filepath.Join(root, "daemon.log") }

// Server is the in-process unified host daemon.
type Server struct {
	opts Options

	egressMu sync.Mutex
	egress   map[string]*managedEgress

	ingressMu    sync.Mutex
	ingressProxy *ingress.Proxy
	ingressFwd   *ingress.Forwarder
	ingressLn    net.Listener
	ingressUp    bool
}

// Serve runs the unified daemon until ctx is cancelled.
func Serve(ctx context.Context, opts Options) error {
	if opts.Root == "" {
		return fmt.Errorf("daemon root is required")
	}
	if err := os.MkdirAll(opts.Root, 0o700); err != nil {
		return fmt.Errorf("create daemon root: %w", err)
	}
	if opts.EgressRoot == "" {
		opts.EgressRoot = filepath.Join(filepath.Dir(opts.Root), "egress")
	}

	s := &Server{
		opts:   opts,
		egress: map[string]*managedEgress{},
	}

	// Start ingress HTTP proxy + DNS + native SSH forwarder unless disabled.
	if !opts.NoIngress && opts.IngressRuntime.Listen != "" {
		if err := s.startIngress(ctx); err != nil {
			log.Printf("kaas daemon: ingress listen failed (continuing): %v", err)
		}
	}
	defer s.stopAll()

	// Start embedded loopback Web UI unless disabled.
	if !opts.NoUI && opts.UIRuntime.Listen != "" && opts.StatePath != "" {
		go func() {
			err := ui.ListenAndServe(ctx, ui.Options{
				Listen:          opts.UIRuntime.Listen,
				StatePath:       opts.StatePath,
				Root:            opts.UIRuntime.Root,
				LogsDir:         opts.LogsDir,
				IngressRuntime:  opts.IngressRuntime,
				Defaults:        opts.Defaults,
				Executable:      opts.Executable,
				DisableAutoStop: true, // unified daemon owns the single auto-stop ticker
			})
			if err != nil {
				log.Printf("kaas daemon: ui stopped: %v", err)
			}
		}()
	}

	// Start unified auto-stop enforcer (active even if Web UI is disabled).
	if opts.StatePath != "" {
		go s.autoStopLoop(ctx)
	}

	sock := Socket(opts.Root)
	_ = os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fmt.Errorf("listen daemon socket %s: %w", sock, err)
	}
	defer func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	}()
	_ = os.Chmod(sock, 0o600)
	_ = os.WriteFile(PidFile(opts.Root), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600)
	defer os.Remove(PidFile(opts.Root))

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-ctx.Done():
				return nil
			default:
				return err
			}
		}
		go s.handleConn(ctx, conn)
	}
}

func (s *Server) startIngress(ctx context.Context) error {
	rt := s.opts.IngressRuntime
	domain := rt.Domain
	if domain == "" {
		domain = ingress.DefaultDomain
	}
	p := ingress.NewProxy(domain)
	fwd := ingress.NewForwarder()

	routes := s.loadRoutesFromStore()
	p.SetRoutes(routes)
	if len(routes) > 0 {
		_ = fwd.Sync(routes)
	}

	httpLn, err := ingress.ListenAndServeHTTP(rt.Listen, p)
	if err != nil {
		return err
	}
	if rt.DNSListen != "" {
		dns := &ingress.DNSServer{
			Domain:   domain,
			Address:  net.IPv4(127, 0, 0, 1),
			Address6: net.ParseIP("::1"),
			Allowed:  p.HasHostname,
		}
		go func() { _ = dns.ListenAndServe(ctx, rt.DNSListen) }()
	}

	s.ingressMu.Lock()
	s.ingressProxy = p
	s.ingressFwd = fwd
	s.ingressLn = httpLn
	s.ingressUp = true
	s.ingressMu.Unlock()
	return nil
}

func (s *Server) loadRoutesFromStore() []ingress.Route {
	if s.opts.StatePath == "" {
		return nil
	}
	st, err := state.Open(s.opts.StatePath)
	if err != nil {
		return nil
	}
	defer st.Close()
	list, err := st.ListServices("")
	if err != nil {
		return nil
	}
	out := make([]ingress.Route, 0, len(list))
	for _, svc := range list {
		sb, err := st.GetSandbox(svc.Sandbox)
		if err != nil {
			continue
		}
		if sb.ObservedState != "" && sb.ObservedState != state.ObservedRunning && sb.DesiredState != state.DesiredRunning {
			continue
		}
		user := sb.SSHUser
		if user == "" {
			user = os.Getenv("USER")
		}
		host := sb.SSHHost
		if host == "" {
			host = "127.0.0.1"
		}
		out = append(out, ingress.Route{
			Hostname:  svc.Hostname,
			HostPort:  svc.HostPort,
			Scheme:    svc.Scheme,
			Sandbox:   svc.Sandbox,
			Service:   svc.Service,
			GuestPort: svc.GuestPort,
			SSHHost:   host,
			SSHPort:   sb.SSHPort,
			SSHUser:   user,
			SSHKey:    sb.SSHKey,
		})
	}
	return out
}

func (s *Server) stopAll() {
	s.egressMu.Lock()
	for name, m := range s.egress {
		if m.closeFn != nil {
			_ = m.closeFn()
		}
		delete(s.egress, name)
	}
	s.egressMu.Unlock()

	s.ingressMu.Lock()
	if s.ingressFwd != nil {
		s.ingressFwd.StopAll()
	}
	if s.ingressLn != nil {
		_ = s.ingressLn.Close()
	}
	s.ingressUp = false
	s.ingressMu.Unlock()
}

func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	var req Request
	if err := json.NewDecoder(io.LimitReader(conn, 2<<20)).Decode(&req); err != nil {
		return
	}
	var resp Response
	switch req.Action {
	case "status":
		resp = s.handleStatus()
	case "stop":
		resp = Response{OK: true, PID: os.Getpid()}
		_ = json.NewEncoder(conn).Encode(resp)
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
		return
	case "egress_ensure":
		resp = s.handleEgressEnsure(ctx, req)
	case "egress_reload":
		resp = s.handleEgressReload(req)
	case "egress_status":
		resp = s.handleEgressStatus(req.Sandbox)
	case "egress_stop":
		resp = s.handleEgressStop(req.Sandbox)
	case "egress_remove":
		resp = s.handleEgressRemove(req.Sandbox)
	case "ingress_reload":
		resp = s.handleIngressReload(req.Routes)
	case "ingress_status":
		resp = s.handleStatus()
	default:
		resp = Response{OK: false, Error: "unknown action: " + req.Action}
	}
	_ = json.NewEncoder(conn).Encode(resp)
}

func (s *Server) handleStatus() Response {
	s.egressMu.Lock()
	proxies := make([]EgressSummary, 0, len(s.egress))
	for _, m := range s.egress {
		proxies = append(proxies, EgressSummary{
			Sandbox:       m.sandbox,
			Running:       true,
			Listen:        m.listen,
			CAFingerprint: m.caFingerprint,
		})
	}
	s.egressMu.Unlock()

	s.ingressMu.Lock()
	routes := 0
	if s.ingressProxy != nil {
		routes = len(s.ingressProxy.Routes())
	}
	ingressUp := s.ingressUp
	s.ingressMu.Unlock()

	resp := Response{
		OK:            true,
		PID:           os.Getpid(),
		Domain:        s.opts.IngressRuntime.Domain,
		IngressRoutes: routes,
		EgressProxies: proxies,
	}
	if !s.opts.NoUI {
		resp.UIListen = s.opts.UIRuntime.Listen
	}
	if ingressUp {
		resp.IngressListen = s.opts.IngressRuntime.Listen
		resp.DNSListen = s.opts.IngressRuntime.DNSListen
	}
	return resp
}

func (s *Server) handleEgressEnsure(ctx context.Context, req Request) Response {
	if req.Sandbox == "" {
		return Response{OK: false, Error: "sandbox is required"}
	}
	s.egressMu.Lock()
	defer s.egressMu.Unlock()

	if existing, ok := s.egress[req.Sandbox]; ok {
		existing.server.ReloadPolicy(req.Policy, req.Credentials)
		return Response{
			OK: true,
			Egress: &EgressSummary{
				Sandbox:       req.Sandbox,
				Running:       true,
				Listen:        existing.listen,
				CAFingerprint: existing.caFingerprint,
			},
		}
	}
	if req.Listen == "" {
		return Response{OK: false, Error: "listen address is required"}
	}
	caDir := eruntime.Dir(s.opts.EgressRoot, req.Sandbox)
	ca, err := proxy.LoadOrCreateCA(caDir)
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	srv := &proxy.Server{
		Policy:      req.Policy,
		Credentials: copyMap(req.Credentials),
		CA:          ca,
	}
	listenURL, closeFn, err := proxy.Listen(ctx, req.Listen, srv)
	if err != nil {
		return Response{OK: false, Error: err.Error()}
	}
	fp := eruntime.Fingerprint(ca)
	s.egress[req.Sandbox] = &managedEgress{
		sandbox:       req.Sandbox,
		listen:        listenURL,
		caFingerprint: fp,
		server:        srv,
		closeFn:       closeFn,
	}
	return Response{
		OK: true,
		Egress: &EgressSummary{
			Sandbox:       req.Sandbox,
			Running:       true,
			Listen:        listenURL,
			CAFingerprint: fp,
		},
	}
}

func (s *Server) handleEgressReload(req Request) Response {
	s.egressMu.Lock()
	defer s.egressMu.Unlock()
	m, ok := s.egress[req.Sandbox]
	if !ok {
		return Response{OK: false, Error: fmt.Sprintf("egress proxy for %s is not running", req.Sandbox)}
	}
	if req.Policy.Mode != "" {
		m.server.ReloadPolicy(req.Policy, req.Credentials)
	} else {
		m.server.Reload(req.Credentials)
	}
	return Response{
		OK: true,
		Egress: &EgressSummary{
			Sandbox:       req.Sandbox,
			Running:       true,
			Listen:        m.listen,
			CAFingerprint: m.caFingerprint,
		},
	}
}

func (s *Server) handleEgressStatus(name string) Response {
	s.egressMu.Lock()
	defer s.egressMu.Unlock()
	m, ok := s.egress[name]
	if !ok {
		return Response{OK: true, Egress: &EgressSummary{Sandbox: name, Running: false}}
	}
	return Response{
		OK: true,
		Egress: &EgressSummary{
			Sandbox:       name,
			Running:       true,
			Listen:        m.listen,
			CAFingerprint: m.caFingerprint,
		},
	}
}

func (s *Server) handleEgressStop(name string) Response {
	s.egressMu.Lock()
	defer s.egressMu.Unlock()
	if m, ok := s.egress[name]; ok {
		if m.closeFn != nil {
			_ = m.closeFn()
		}
		delete(s.egress, name)
	}
	return Response{OK: true, Egress: &EgressSummary{Sandbox: name, Running: false}}
}

func (s *Server) handleEgressRemove(name string) Response {
	s.handleEgressStop(name)
	if s.opts.EgressRoot != "" && name != "" {
		_ = os.RemoveAll(eruntime.Dir(s.opts.EgressRoot, name))
	}
	return Response{OK: true}
}

func (s *Server) handleIngressReload(routes []ingress.Route) Response {
	s.ingressMu.Lock()
	defer s.ingressMu.Unlock()
	if s.ingressProxy == nil {
		return Response{OK: false, Error: "ingress is not enabled in daemon"}
	}
	if routes == nil {
		routes = s.loadRoutesFromStore()
	}
	s.ingressProxy.SetRoutes(routes)
	if s.ingressFwd != nil {
		_ = s.ingressFwd.Sync(routes)
	}
	return Response{
		OK:            true,
		PID:           os.Getpid(),
		IngressListen: s.opts.IngressRuntime.Listen,
		DNSListen:     s.opts.IngressRuntime.DNSListen,
		Domain:        s.opts.IngressRuntime.Domain,
		IngressRoutes: len(routes),
	}
}

// autoStopLoop enforces auto-stop deadlines for all sandboxes, respecting both
// active jobs and active detached guest commands.
func (s *Server) autoStopLoop(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			s.autoStopTick(now.UTC())
		}
	}
}

func (s *Server) autoStopTick(now time.Time) {
	st, err := state.Open(s.opts.StatePath)
	if err != nil {
		return
	}
	defer st.Close()

	sandboxes, err := st.ListSandboxes("")
	if err != nil {
		return
	}
	active := map[string]bool{}
	if jobs, err := st.ActiveJobs(); err == nil {
		for _, j := range jobs {
			active[j.Sandbox] = true
		}
	}
	if runningCmds, err := st.RunningCommandSandboxes(); err == nil {
		for name := range runningCmds {
			active[name] = true
		}
	}

	exe := s.opts.Executable
	if exe == "" {
		exe, _ = os.Executable()
	}
	for _, sb := range sandboxes {
		if sb.IsTemplate() || sb.AutoStopAt == nil || sb.ObservedState != state.ObservedRunning {
			continue
		}
		if active[sb.Name] || sb.AutoStopAt.After(now) {
			continue
		}
		log.Printf("kaas daemon: auto-stopping overdue sandbox %s (deadline %s)", sb.Name, sb.AutoStopAt.Format(time.RFC3339))
		_ = st.AddEvent(sb.Name, "auto_stop", "ok", "deadline reached (daemon)")
		cmd := exec.Command(exe, "stop", sb.Name, "--jsonl", "--state", s.opts.StatePath)
		if err := cmd.Run(); err != nil {
			log.Printf("kaas daemon: auto-stop %s failed: %v", sb.Name, err)
		}
	}
}

// Call sends one control RPC to the unified daemon over its 0600 Unix socket.
func Call(root string, req Request) (Response, error) {
	conn, err := net.DialTimeout("unix", Socket(root), 2*time.Second)
	if err != nil {
		return Response{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{}, err
	}
	var resp Response
	if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&resp); err != nil {
		return Response{}, err
	}
	if !resp.OK && resp.Error != "" {
		return resp, errors.New(resp.Error)
	}
	return resp, nil
}

// Running reports whether the unified daemon answers status on its socket.
func Running(root string) bool {
	resp, err := Call(root, Request{Action: "status"})
	return err == nil && resp.OK
}

// EnsureRunning starts the unified daemon in the background if not already running.
func EnsureRunning(opts Options) error {
	if Running(opts.Root) {
		return nil
	}
	return StartDaemon(opts)
}

// StartDaemon spawns `kaas daemon serve` detached with Setsid: true.
func StartDaemon(opts Options) error {
	if Running(opts.Root) {
		return nil
	}
	if err := os.MkdirAll(opts.Root, 0o700); err != nil {
		return err
	}
	exe := opts.Executable
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return err
		}
	}
	logFile, err := os.OpenFile(LogFile(opts.Root), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	args := []string{"daemon", "serve"}
	if opts.StatePath != "" {
		args = append(args, "--state", opts.StatePath)
	}
	if opts.NoUI {
		args = append(args, "--no-ui")
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Env = os.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return err
	}
	_ = cmd.Process.Release()
	_ = logFile.Close()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if Running(opts.Root) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("kaas daemon failed to become ready (check %s)", LogFile(opts.Root))
}

// StopDaemon stops the unified daemon cleanly via its control socket (falling back to PID).
func StopDaemon(root string) error {
	if _, err := Call(root, Request{Action: "stop"}); err == nil {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if !Running(root) {
				return nil
			}
			time.Sleep(100 * time.Millisecond)
		}
		return nil
	}
	b, err := os.ReadFile(PidFile(root))
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("kaas daemon is not running")
		}
		return err
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return err
	}
	proc, err := os.FindProcess(pid)
	if err == nil {
		_ = proc.Signal(syscall.SIGTERM)
	}
	_ = os.Remove(PidFile(root))
	return nil
}

func copyMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
