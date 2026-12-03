package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
)

func TestHTTPPolicyAndInjection(t *testing.T) {
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(204)
	}))
	defer upstream.Close()
	upstreamAddr := strings.TrimPrefix(upstream.URL, "http://")
	ca, e := NewCA()
	if e != nil {
		t.Fatal(e)
	}
	s := &Server{
		Policy: config.Egress{
			SchemaVersion: 1, Mode: "proxy_preferred", Default: "deny",
			Rules: []config.EgressRule{{Host: "secret.test", InjectSecret: &config.EgressCredential{Key: "TOKEN", Type: "bearer"}}},
		},
		Credentials: map[string]string{"TOKEN": "actual-secret"},
		CA:          ca,
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, upstreamAddr)
		}},
	}
	req := httptest.NewRequest("GET", "http://secret.test/", nil)
	req.Header.Set("Authorization", "Bearer attacker-value")
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != 204 {
		t.Fatalf("status %d", rr.Code)
	}
	if gotAuth != "Bearer actual-secret" {
		t.Fatalf("auth = %q", gotAuth)
	}
}

func TestDisallowedHostDenied(t *testing.T) {
	ca, _ := NewCA()
	s := &Server{Policy: config.Egress{SchemaVersion: 1, Mode: "proxy_preferred", Default: "deny"}, CA: ca}
	req := httptest.NewRequest("GET", "http://evil.example/path", nil)
	rr := httptest.NewRecorder()
	s.Handler().ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("code %d", rr.Code)
	}
}

func TestCAFilesPrivate(t *testing.T) {
	dir := t.TempDir()
	ca, e := LoadOrCreateCA(dir)
	if e != nil || len(ca.CertPEM) == 0 {
		t.Fatalf("CA: %v", e)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.CertPEM) {
		t.Fatal("bad public cert")
	}
	info, e := os.Stat(filepath.Join(dir, "ca-key.pem"))
	if e != nil {
		t.Fatal(e)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("private key permissions %o", info.Mode().Perm())
	}
	if strings.Contains(string(ca.CertPEM), "PRIVATE") {
		t.Fatal("public cert leaked private material")
	}
}

func TestInjectionTypesOverwriteClientValues(t *testing.T) {
	cases := []struct{ typ, header, want string }{{"basic", "", "Basic dXNlcjpzM2NyM3Q="}, {"header", "X-Api-Key", "user:s3cr3t"}}
	for _, tc := range cases {
		t.Run(tc.typ, func(t *testing.T) {
			rule := config.EgressRule{Host: "api.test", InjectSecret: &config.EgressCredential{Key: "GITHUB_TOKEN", Type: tc.typ, Header: tc.header}}
			s := &Server{Policy: config.Egress{Default: "deny", Rules: []config.EgressRule{rule}}, Credentials: map[string]string{"GITHUB_TOKEN": "user:s3cr3t"}}
			r := httptest.NewRequest("GET", "http://api.test/", nil)
			r.Header.Set("Authorization", "attacker")
			r.Header.Set("X-Api-Key", "attacker")
			s.inject(r, "api.test")
			if tc.typ == "basic" {
				if got := r.Header.Get("Authorization"); got != tc.want {
					t.Fatalf("auth %q", got)
				}
			} else if got := r.Header.Get(tc.header); got != tc.want {
				t.Fatalf("header %q", got)
			}
		})
	}
}

func TestReloadCopiesCredentials(t *testing.T) {
	s := &Server{}
	input := map[string]string{"TOKEN": "first"}
	s.Reload(input)
	input["TOKEN"] = "mutated"
	s.mu.RLock()
	got := s.Credentials["TOKEN"]
	s.mu.RUnlock()
	if got != "first" {
		t.Fatalf("credentials aliased: %q", got)
	}
}

func TestLeafCertCached(t *testing.T) {
	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{CA: ca}
	c1, err := s.leaf("api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	c2, err := s.leaf("api.anthropic.com")
	if err != nil {
		t.Fatal(err)
	}
	if c1.Leaf == nil || c2.Leaf == nil {
		t.Fatal("expected parsed leaf certificates")
	}
	if c1.Leaf.SerialNumber.Cmp(c2.Leaf.SerialNumber) != 0 {
		t.Fatalf("leaf cert was not cached: %v vs %v", c1.Leaf.SerialNumber, c2.Leaf.SerialNumber)
	}
}

// TestHTTPSStreamingCONNECT verifies that MITM CONNECT streams chunked/SSE
// responses immediately instead of buffering the full body in memory.
func TestHTTPSStreamingCONNECT(t *testing.T) {
	gotFirst := make(chan struct{})
	var gotAPIKey string
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAPIKey = r.Header.Get("x-api-key")
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "data: chunk-1\n\n")
		flusher.Flush()
		select {
		case <-gotFirst:
		case <-time.After(3 * time.Second):
			t.Errorf("client never received chunk-1 before upstream closed (response was buffered!)")
			return
		}
		fmt.Fprint(w, "data: chunk-2\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	ca, err := NewCA()
	if err != nil {
		t.Fatal(err)
	}
	upstreamAddr := strings.TrimPrefix(upstream.URL, "https://")
	s := &Server{
		Policy: config.Egress{
			SchemaVersion: 1,
			Mode:          "proxy_only",
			Default:       "deny",
			Rules: []config.EgressRule{{
				Host:         "api.anthropic.com",
				InjectSecret: &config.EgressCredential{Key: "ANTHROPIC_API_KEY", Type: "header", Header: "x-api-key"},
			}},
		},
		Credentials: map[string]string{"ANTHROPIC_API_KEY": "sk-ant-secret"},
		CA:          ca,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, upstreamAddr)
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	proxyURLStr, closeFn, err := Listen(ctx, "127.0.0.1:0", s)
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()

	proxyURL, err := url.Parse(proxyURLStr)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(ca.CertPEM)
	client := &http.Client{
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(proxyURL),
			TLSClientConfig: &tls.Config{RootCAs: pool},
		},
	}
	req, err := http.NewRequest("GET", "https://api.anthropic.com/v1/messages", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", "kaas-placeholder")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("proxy request failed: %v", err)
	}
	defer resp.Body.Close()

	sc := bufio.NewScanner(resp.Body)
	if !sc.Scan() || sc.Text() != "data: chunk-1" {
		t.Fatalf("expected chunk-1 immediately, got %q (err=%v)", sc.Text(), sc.Err())
	}
	close(gotFirst)

	var seenSecond bool
	for sc.Scan() {
		if sc.Text() == "data: chunk-2" {
			seenSecond = true
		}
	}
	if !seenSecond {
		t.Fatalf("expected chunk-2 after unblocking upstream")
	}
	if gotAPIKey != "sk-ant-secret" {
		t.Fatalf("expected injected key sk-ant-secret, got %q", gotAPIKey)
	}
}
