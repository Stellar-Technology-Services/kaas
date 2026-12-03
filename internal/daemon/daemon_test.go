package daemon

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/ingress"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func TestUnifiedDaemonEgressAndIngress(t *testing.T) {
	// Keep Unix socket path under macOS's 104-byte sun_path limit.
	dir, err := os.MkdirTemp("", "kd-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root := filepath.Join(dir, "d")
	egressRoot := filepath.Join(dir, "e")
	ingressPort := freePort(t)
	egressPortA := freePort(t)
	egressPortB := freePort(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- Serve(ctx, Options{
			Root:       root,
			EgressRoot: egressRoot,
			NoUI:       true,
			IngressRuntime: config.IngressRuntime{
				Root:      filepath.Join(dir, "ingress"),
				Listen:    fmt.Sprintf("127.0.0.1:%d", ingressPort),
				DNSListen: "", // avoid UDP port binding conflict in parallel tests
				Domain:    "kaas.test",
			},
		})
	}()

	deadline := time.Now().Add(3 * time.Second)
	for !Running(root) && time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("daemon exited early: %v", err)
		default:
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !Running(root) {
		t.Fatal("daemon did not become ready")
	}

	// Start two independent sandbox egress proxies inside the same daemon process.
	respA, err := Call(root, Request{
		Action:  "egress_ensure",
		Sandbox: "box-a",
		Listen:  fmt.Sprintf("127.0.0.1:%d", egressPortA),
		Policy: config.Egress{
			SchemaVersion: 1, Mode: "proxy_only", Default: "deny",
			Rules: []config.EgressRule{{Host: "api.anthropic.com", InjectSecret: &config.EgressCredential{Key: "ANTHROPIC_API_KEY", Type: "header", Header: "x-api-key"}}},
		},
		Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-a"},
	})
	if err != nil || respA.Egress == nil || !respA.Egress.Running || respA.Egress.CAFingerprint == "" {
		t.Fatalf("egress_ensure box-a: %+v err=%v", respA, err)
	}

	respB, err := Call(root, Request{
		Action:      "egress_ensure",
		Sandbox:     "box-b",
		Listen:      fmt.Sprintf("127.0.0.1:%d", egressPortB),
		Policy:      config.Egress{SchemaVersion: 1, Mode: "proxy_preferred", Default: "deny"},
		Credentials: map[string]string{},
	})
	if err != nil || respB.Egress == nil || !respB.Egress.Running {
		t.Fatalf("egress_ensure box-b: %+v err=%v", respB, err)
	}

	// Reload credentials atomically.
	if _, err := Call(root, Request{
		Action:      "egress_reload",
		Sandbox:     "box-a",
		Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-a-rotated"},
	}); err != nil {
		t.Fatalf("egress_reload: %v", err)
	}

	// Reload ingress routes.
	ingResp, err := Call(root, Request{
		Action: "ingress_reload",
		Routes: []ingress.Route{{Hostname: "api.box-a.kaas.test", HostPort: 0, Scheme: "http", Sandbox: "box-a", Service: "api", GuestPort: 8080}},
	})
	if err != nil || ingResp.IngressRoutes != 1 {
		t.Fatalf("ingress_reload: %+v err=%v", ingResp, err)
	}

	// Status reports both egress proxies and 1 ingress route.
	st, err := Call(root, Request{Action: "status"})
	if err != nil || len(st.EgressProxies) != 2 || st.IngressRoutes != 1 {
		t.Fatalf("status: %+v err=%v", st, err)
	}

	// Stop one egress proxy.
	if _, err := Call(root, Request{Action: "egress_stop", Sandbox: "box-a"}); err != nil {
		t.Fatalf("egress_stop: %v", err)
	}
	st2, err := Call(root, Request{Action: "egress_status", Sandbox: "box-a"})
	if err != nil || st2.Egress == nil || st2.Egress.Running {
		t.Fatalf("expected box-a stopped, got %+v err=%v", st2, err)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("daemon exit: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not shut down")
	}
}
