// Package proxy provides KaaS's host-owned, policy-enforcing HTTP(S) proxy.
// It deliberately supports only HTTP/1.x requests and MITM CONNECT; blind
// tunnels are rejected so they cannot bypass host/injection policy.
package proxy

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/egress"
)

type cachedLeaf struct {
	cert      tls.Certificate
	notAfter  time.Time
}

type Server struct {
	Policy      config.Egress
	Credentials map[string]string
	CA          *CA
	Transport   http.RoundTripper
	mu          sync.RWMutex

	leafMu    sync.RWMutex
	leafCache map[string]cachedLeaf
}

// CA is proxy-private signing material. CertPEM is safe to install in a guest;
// KeyPEM must remain in a host-owned 0600 runtime directory.
type CA struct {
	cert    *x509.Certificate
	key     *ecdsa.PrivateKey
	CertPEM []byte
	KeyPEM  []byte
}

func NewCA() (*CA, error) {
	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return nil, e
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(now.UnixNano()),
		Subject:               pkix.Name{CommonName: "KaaS Egress Proxy CA"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(5, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if e != nil {
		return nil, e
	}
	parsed, e := x509.ParseCertificate(der)
	if e != nil {
		return nil, e
	}
	return &CA{
		cert:    parsed,
		key:     key,
		CertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		KeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustMarshal(key)}),
	}, nil
}

func mustMarshal(k *ecdsa.PrivateKey) []byte {
	b, e := x509.MarshalECPrivateKey(k)
	if e != nil {
		panic(e)
	}
	return b
}

// LoadOrCreateCA persists host-only CA material with restrictive permissions.
func LoadOrCreateCA(dir string) (*CA, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	cp, kp := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "ca-key.pem")
	cb, ce := os.ReadFile(cp)
	kb, ke := os.ReadFile(kp)
	if ce == nil && ke == nil {
		block, _ := pem.Decode(cb)
		if block == nil {
			return nil, fmt.Errorf("invalid proxy CA certificate")
		}
		cert, e := x509.ParseCertificate(block.Bytes)
		if e != nil {
			return nil, e
		}
		block, _ = pem.Decode(kb)
		if block == nil {
			return nil, fmt.Errorf("invalid proxy CA key")
		}
		key, e := x509.ParseECPrivateKey(block.Bytes)
		if e != nil {
			return nil, e
		}
		return &CA{cert: cert, key: key, CertPEM: cb, KeyPEM: kb}, nil
	}
	if !os.IsNotExist(ce) && ce != nil {
		return nil, ce
	}
	if !os.IsNotExist(ke) && ke != nil {
		return nil, ke
	}
	ca, e := NewCA()
	if e != nil {
		return nil, e
	}
	if e = os.WriteFile(cp, ca.CertPEM, 0644); e != nil {
		return nil, e
	}
	if e = os.WriteFile(kp, ca.KeyPEM, 0600); e != nil {
		return nil, e
	}
	return ca, nil
}

func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveHTTP) }

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		s.connect(w, r)
		return
	}
	host := requestHost(r)
	if !s.allow(host, w) {
		return
	}
	s.forward(w, r)
}

func requestHost(r *http.Request) string {
	h := r.URL.Hostname()
	if h == "" {
		h = r.Host
	}
	// URL.Hostname has already removed any port. Only parse r.Host when it
	// supplied the host; preserve a bare DNS host on SplitHostPort failure.
	if r.URL.Hostname() == "" {
		if parsed, _, err := net.SplitHostPort(h); err == nil {
			h = parsed
		}
	}
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

func (s *Server) policy() config.Egress {
	s.mu.RLock()
	p := s.Policy
	s.mu.RUnlock()
	return p
}

func (s *Server) allow(host string, w http.ResponseWriter) bool {
	if !egress.Decide(s.policy(), host).Allowed {
		http.Error(w, "egress denied", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) inject(r *http.Request, host string) {
	d := egress.Decide(s.policy(), host)
	if d.Rule == nil || d.Rule.InjectSecret == nil {
		return
	}
	c := d.Rule.InjectSecret
	s.mu.RLock()
	v := s.Credentials[c.Key]
	s.mu.RUnlock()
	if v == "" {
		return
	}
	switch c.Type {
	case "bearer":
		r.Header.Set("Authorization", "Bearer "+v)
	case "basic":
		// A basic SecretSpec value is `username:password`; the key name is
		// never transmitted as an identity.
		user, password, ok := strings.Cut(v, ":")
		if !ok {
			return
		}
		r.SetBasicAuth(user, password)
	case "header":
		r.Header.Set(c.Header, v)
	}
}

func (s *Server) roundTrip(r *http.Request, host string) (*http.Response, error) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	if !out.URL.IsAbs() {
		out.URL.Scheme = "http"
		out.URL.Host = r.Host
	}
	out.Header = out.Header.Clone()
	out.Header.Del("Proxy-Authorization")
	out.Header.Del("Proxy-Connection")
	s.inject(out, host)
	tr := s.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	return tr.RoundTrip(out)
}

func (s *Server) forward(w http.ResponseWriter, r *http.Request) {
	host := requestHost(r)
	resp, e := s.roundTrip(r, host)
	if e != nil {
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	copyFlushing(w, resp.Body)
}

func copyFlushing(w io.Writer, r io.Reader) {
	flusher, canFlush := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			if canFlush {
				flusher.Flush()
			}
		}
		if err != nil {
			return
		}
	}
}

func copyHeader(dst, src http.Header) {
	for k, v := range src {
		for _, x := range v {
			dst.Add(k, x)
		}
	}
}

func (s *Server) connect(w http.ResponseWriter, r *http.Request) {
	host, _, e := net.SplitHostPort(r.Host)
	if e != nil {
		http.Error(w, "CONNECT requires host:port", http.StatusBadRequest)
		return
	}
	hostLower := strings.ToLower(strings.TrimSuffix(host, "."))
	if !s.allow(hostLower, w) {
		return
	}
	if s.CA == nil {
		http.Error(w, "TLS interception unavailable", http.StatusServiceUnavailable)
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unavailable", http.StatusInternalServerError)
		return
	}
	conn, _, e := hj.Hijack()
	if e != nil {
		return
	}
	defer conn.Close()
	if _, e = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); e != nil {
		return
	}
	cert, e := s.leaf(hostLower)
	if e != nil {
		return
	}
	tlsConn := tlsServer(conn, cert)
	if e = tlsConn.Handshake(); e != nil {
		return
	}
	defer tlsConn.Close()
	br := bufio.NewReader(tlsConn)
	for {
		req, e := http.ReadRequest(br)
		if e != nil {
			return
		}
		req = req.WithContext(r.Context())
		req.URL.Scheme = "https"
		req.URL.Host = r.Host
		req.Host = r.Host
		if !egress.Decide(s.policy(), hostLower).Allowed {
			writeResponse(tlsConn, http.StatusForbidden, "egress denied")
			return
		}
		resp, err := s.roundTrip(req, hostLower)
		if err != nil {
			writeResponse(tlsConn, http.StatusBadGateway, "upstream unavailable")
			if req.Close {
				return
			}
			continue
		}
		closeAfter, writeErr := streamHTTP11Response(tlsConn, req, resp)
		_ = resp.Body.Close()
		if writeErr != nil || closeAfter {
			return
		}
	}
}

// streamHTTP11Response writes an HTTP/1.1 response directly to conn without
// buffering the body, flushing every read chunk immediately so SSE / streaming
// LLM responses and large downloads work without stalls or memory spikes.
func streamHTTP11Response(conn io.Writer, req *http.Request, resp *http.Response) (closeAfter bool, err error) {
	statusText := http.StatusText(resp.StatusCode)
	if statusText == "" {
		statusText = "Status"
	}
	var hdr strings.Builder
	fmt.Fprintf(&hdr, "HTTP/1.1 %d %s\r\n", resp.StatusCode, statusText)

	noBody := req.Method == http.MethodHead ||
		(resp.StatusCode >= 100 && resp.StatusCode < 200) ||
		resp.StatusCode == http.StatusNoContent ||
		resp.StatusCode == http.StatusNotModified

	chunked := !noBody && resp.ContentLength < 0
	closeAfter = req.Close || resp.Close

	for k, vals := range resp.Header {
		switch strings.ToLower(k) {
		case "transfer-encoding", "content-length", "connection":
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&hdr, "%s: %s\r\n", k, v)
		}
	}
	if !noBody {
		if chunked {
			hdr.WriteString("Transfer-Encoding: chunked\r\n")
		} else {
			fmt.Fprintf(&hdr, "Content-Length: %d\r\n", resp.ContentLength)
		}
	}
	if closeAfter {
		hdr.WriteString("Connection: close\r\n")
	}
	hdr.WriteString("\r\n")

	if _, err := io.WriteString(conn, hdr.String()); err != nil {
		return true, err
	}
	if noBody || resp.Body == nil {
		return closeAfter, nil
	}

	buf := make([]byte, 32*1024)
	if chunked {
		for {
			n, rerr := resp.Body.Read(buf)
			if n > 0 {
				if _, werr := fmt.Fprintf(conn, "%x\r\n", n); werr != nil {
					return true, werr
				}
				if _, werr := conn.Write(buf[:n]); werr != nil {
					return true, werr
				}
				if _, werr := io.WriteString(conn, "\r\n"); werr != nil {
					return true, werr
				}
			}
			if rerr != nil {
				if errors.Is(rerr, io.EOF) {
					_, werr := io.WriteString(conn, "0\r\n\r\n")
					return closeAfter, werr
				}
				return true, rerr
			}
		}
	}

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return true, werr
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return closeAfter, nil
			}
			return true, rerr
		}
	}
}

// leaf returns a cached TLS leaf certificate for host, minting one on miss or
// when within 24 hours of expiry.
func (s *Server) leaf(host string) (tls.Certificate, error) {
	now := time.Now()
	s.leafMu.RLock()
	if cached, ok := s.leafCache[host]; ok && cached.notAfter.After(now.Add(24*time.Hour)) {
		s.leafMu.RUnlock()
		return cached.cert, nil
	}
	s.leafMu.RUnlock()

	key, e := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if e != nil {
		return tls.Certificate{}, e
	}
	notAfter := now.AddDate(0, 3, 0)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()),
		Subject:      pkix.Name{CommonName: host},
		DNSNames:     []string{host},
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
		tmpl.DNSNames = nil
	}
	der, e := x509.CreateCertificate(rand.Reader, tmpl, s.CA.cert, &key.PublicKey, s.CA.key)
	if e != nil {
		return tls.Certificate{}, e
	}
	cert, e := tls.X509KeyPair(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: mustMarshal(key)}),
	)
	if e != nil {
		return tls.Certificate{}, e
	}
	if parsed, err := x509.ParseCertificate(der); err == nil {
		cert.Leaf = parsed
	}

	s.leafMu.Lock()
	if s.leafCache == nil {
		s.leafCache = make(map[string]cachedLeaf)
	}
	s.leafCache[host] = cachedLeaf{cert: cert, notAfter: notAfter}
	s.leafMu.Unlock()
	return cert, nil
}

func tlsServer(c net.Conn, cert tls.Certificate) *tls.Conn {
	return tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
}

func writeResponse(w io.Writer, status int, message string) {
	_, _ = fmt.Fprintf(w, "HTTP/1.1 %d %s\r\nContent-Length: %d\r\n\r\n%s", status, http.StatusText(status), len(message), message)
}

// Reload atomically replaces credentials held solely by this host process.
func (s *Server) Reload(credentials map[string]string) {
	copied := make(map[string]string, len(credentials))
	for k, v := range credentials {
		copied[k] = v
	}
	s.mu.Lock()
	s.Credentials = copied
	s.mu.Unlock()
}

// ReloadPolicy atomically replaces both policy and credentials.
func (s *Server) ReloadPolicy(policy config.Egress, credentials map[string]string) {
	copied := make(map[string]string, len(credentials))
	for k, v := range credentials {
		copied[k] = v
	}
	s.mu.Lock()
	s.Policy = policy
	s.Credentials = copied
	s.mu.Unlock()
}

// Listen starts the policy-enforcing proxy server. ReadTimeout and WriteTimeout
// are intentionally unset so long-lived streaming LLM calls and large transfers
// are never terminated mid-stream.
func Listen(ctx context.Context, addr string, s *Server) (string, func() error, error) {
	ln, e := net.Listen("tcp", addr)
	if e != nil {
		return "", nil, e
	}
	h := &http.Server{
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		<-ctx.Done()
		_ = h.Shutdown(context.Background())
	}()
	go func() { _ = h.Serve(ln) }()
	return "http://" + ln.Addr().String(), h.Close, nil
}
