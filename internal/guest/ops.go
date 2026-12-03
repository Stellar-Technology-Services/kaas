package guest

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
)

// EnsurePubkey generates an ed25519 SSH keypair inside the guest if missing
// and returns the public key string.
func (c *Client) EnsurePubkey(ctx context.Context) (string, error) {
	script := `set -eu
mkdir -p "$HOME/.ssh"
chmod 700 "$HOME/.ssh"
if [ ! -f "$HOME/.ssh/id_ed25519" ]; then
  ssh-keygen -t ed25519 -N "" -f "$HOME/.ssh/id_ed25519" >/dev/null
fi
cat "$HOME/.ssh/id_ed25519.pub"`
	out, err := c.Output(ctx, script, RunOpts{Timeout: 30 * time.Second})
	if err != nil {
		return "", fmt.Errorf("ensure guest pubkey: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// Checkout clones or fast-forward updates one workspace source inside the guest.
func (c *Client) Checkout(ctx context.Context, src config.WorkspaceSource, forwardAgent bool, stdout, stderr io.Writer) error {
	repository := strings.TrimSpace(src.Repository)
	directory := strings.TrimSpace(src.Directory)
	branch := strings.TrimSpace(src.Branch)
	if repository == "" || directory == "" {
		return fmt.Errorf("repository and directory are required")
	}
	var cmd strings.Builder
	cmd.WriteString("set -eu; ")
	cmd.WriteString("if [ -d " + RemotePath(directory+"/.git") + " ]; then ")
	cmd.WriteString("git -C " + RemotePath(directory) + " fetch origin")
	if branch != "" {
		cmd.WriteString(" " + ShellQuote(branch) +
			" && git -C " + RemotePath(directory) + " checkout " + ShellQuote(branch) +
			" && git -C " + RemotePath(directory) + " pull --ff-only origin " + ShellQuote(branch))
	}
	cmd.WriteString("; else mkdir -p " + RemotePath(filepath.Dir(directory)) + " && git clone")
	if branch != "" {
		cmd.WriteString(" --branch " + ShellQuote(branch))
	}
	cmd.WriteString(" " + ShellQuote(repository) + " " + RemotePath(directory) + "; fi")

	_, err := c.Run(ctx, cmd.String(), RunOpts{
		Stdout:       stdout,
		Stderr:       stderr,
		ForwardAgent: forwardAgent,
		Timeout:      10 * time.Minute,
	})
	return err
}

// WorkspaceCommit returns HEAD commit SHA for directory.
func (c *Client) WorkspaceCommit(ctx context.Context, directory string) (string, error) {
	out, err := c.Output(ctx, "git rev-parse HEAD", RunOpts{Cwd: directory, Timeout: 15 * time.Second})
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// DeploySecrets streams resolved key=value exports directly over SSH stdin into
// ~/.profile.d/agent-secrets.sh (mode 0600) and ensures login/interactive shells
// source ~/.profile.d/*.sh. No plaintext secret file is ever written on the host.
func (c *Client) DeploySecrets(ctx context.Context, secrets map[string]string) error {
	keys := make([]string, 0, len(secrets))
	for k, v := range secrets {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	var body strings.Builder
	body.WriteString("# Managed by kaas secrets deploy. Do not commit.\n")
	for _, k := range keys {
		fmt.Fprintf(&body, "export %s=%s\n", k, ShellQuote(secrets[k]))
	}
	if err := c.WriteFile(ctx, "~/.profile.d/agent-secrets.sh", []byte(body.String()), 0o600, false); err != nil {
		return err
	}
	ensureSource := `set -eu
snippet='for f in "$HOME"/.profile.d/*.sh; do [ -r "$f" ] && . "$f"; done'
for rc in "$HOME/.profile" "$HOME/.bashrc"; do
  touch "$rc"
  grep -Fq '.profile.d/*.sh' "$rc" || printf '\n%s\n' "$snippet" >> "$rc"
done`
	_, err := c.Output(ctx, ensureSource, RunOpts{Timeout: 15 * time.Second})
	return err
}

// EgressGuestConfig holds ONLY public/non-secret inputs for configuring guest egress.
type EgressGuestConfig struct {
	Mode            string // proxy_preferred | proxy_only
	ProxyHost       string // e.g. host.lima.internal
	ProxyPort       int
	CACertPEM       []byte
	PlaceholderKeys []string
}

// ConfigureEgress installs the proxy's public CA, writes /etc/profile.d/kaas-egress.sh
// with proxy env vars and non-secret placeholders, and (for proxy_only) installs
// nftables rules restricting unprivileged guest egress to the pinned proxy IP:port.
func (c *Client) ConfigureEgress(ctx context.Context, cfg EgressGuestConfig) error {
	if cfg.Mode != "proxy_preferred" && cfg.Mode != "proxy_only" {
		return fmt.Errorf("unsupported delegated egress mode: %q", cfg.Mode)
	}
	if len(cfg.CACertPEM) == 0 {
		return fmt.Errorf("proxy CA certificate PEM is required")
	}
	if cfg.ProxyHost == "" || cfg.ProxyPort < 1 {
		return fmt.Errorf("proxy host and port are required")
	}

	const caPath = "/usr/local/share/ca-certificates/kaas-egress.crt"
	if err := c.WriteFile(ctx, caPath, cfg.CACertPEM, 0o644, true); err != nil {
		return fmt.Errorf("install proxy CA: %w", err)
	}
	if _, err := c.Output(ctx, "sudo update-ca-certificates", RunOpts{Timeout: 60 * time.Second}); err != nil {
		return fmt.Errorf("update-ca-certificates: %w", err)
	}

	proxyURL := fmt.Sprintf("http://%s:%d", cfg.ProxyHost, cfg.ProxyPort)
	keys := append([]string(nil), cfg.PlaceholderKeys...)
	sort.Strings(keys)

	var envFile strings.Builder
	envFile.WriteString("# Managed by kaas egress configure (non-secret placeholders only).\n")
	fmt.Fprintf(&envFile, "export HTTP_PROXY=%s\n", ShellQuote(proxyURL))
	fmt.Fprintf(&envFile, "export HTTPS_PROXY=%s\n", ShellQuote(proxyURL))
	fmt.Fprintf(&envFile, "export ALL_PROXY=%s\n", ShellQuote(proxyURL))
	fmt.Fprintf(&envFile, "export http_proxy=%s\n", ShellQuote(proxyURL))
	fmt.Fprintf(&envFile, "export https_proxy=%s\n", ShellQuote(proxyURL))
	fmt.Fprintf(&envFile, "export all_proxy=%s\n", ShellQuote(proxyURL))
	envFile.WriteString("export NO_PROXY='localhost,127.0.0.1,::1'\n")
	envFile.WriteString("export no_proxy='localhost,127.0.0.1,::1'\n")
	envFile.WriteString("export SSL_CERT_FILE='/etc/ssl/certs/ca-certificates.crt'\n")
	envFile.WriteString("export REQUESTS_CA_BUNDLE='/etc/ssl/certs/ca-certificates.crt'\n")
	envFile.WriteString("export CURL_CA_BUNDLE='/etc/ssl/certs/ca-certificates.crt'\n")
	envFile.WriteString("export GIT_SSL_CAINFO='/etc/ssl/certs/ca-certificates.crt'\n")
	fmt.Fprintf(&envFile, "export NODE_EXTRA_CA_CERTS=%s\n", ShellQuote(caPath))
	for _, k := range keys {
		fmt.Fprintf(&envFile, "export %s='kaas-delegated-placeholder'\n", k)
	}
	if err := c.WriteFile(ctx, "/etc/profile.d/kaas-egress.sh", []byte(envFile.String()), 0o644, true); err != nil {
		return fmt.Errorf("write guest egress profile: %w", err)
	}

	if cfg.Mode == "proxy_preferred" {
		// Ensure any previous proxy_only firewall table is removed.
		_, _ = c.Output(ctx, "sudo nft delete table inet kaas_egress 2>/dev/null || true", RunOpts{Timeout: 15 * time.Second})
		return nil
	}

	// proxy_only: resolve proxyHost inside the guest and pin nftables output/forward rules.
	nftScript := fmt.Sprintf(`set -eu
if ! command -v nft >/dev/null 2>&1; then
  sudo apt-get update -qq && sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq nftables
fi
PROXY_IP=$(getent ahostsv4 %s | awk '{print $1; exit}')
if [ -z "$PROXY_IP" ]; then
  echo "could not resolve proxy host %s" >&2
  exit 1
fi
sudo nft -f - <<EOF
table inet kaas_egress
delete table inet kaas_egress
table inet kaas_egress {
  chain output {
    type filter hook output priority 0; policy drop;
    oifname "lo" accept
    ct state established,related accept
    tcp sport 22 accept
    ip daddr $PROXY_IP tcp dport %d accept
  }
  chain forward {
    type filter hook forward priority 0; policy drop;
    ct state established,related accept
    ip daddr $PROXY_IP tcp dport %d accept
  }
}
EOF
`, ShellQuote(cfg.ProxyHost), cfg.ProxyHost, cfg.ProxyPort, cfg.ProxyPort)
	if _, err := c.Output(ctx, nftScript, RunOpts{Timeout: 2 * time.Minute}); err != nil {
		return fmt.Errorf("apply proxy_only nftables: %w", err)
	}
	return nil
}

// VerifyEgress runs adversarial bypass probes inside a proxy_only guest.
func (c *Client) VerifyEgress(ctx context.Context, proxyHost string, proxyPort int) error {
	port := strconv.Itoa(proxyPort)
	script := `set -eu
sudo nft list table inet kaas_egress | grep -q 'policy drop'
sudo nft list table inet kaas_egress | grep -q ` + ShellQuote(port) + `
timeout 3 bash -c '</dev/tcp/` + proxyHost + `/` + port + `'
! timeout 3 bash -c '</dev/tcp/1.1.1.1/443'
! timeout 3 bash -c '</dev/tcp/8.8.8.8/53'
! timeout 3 bash -c '</dev/tcp/93.184.216.34/443'
! timeout 3 bash -c 'exec 3<>/dev/udp/1.1.1.1/53; printf x >&3'
! timeout 3 bash -c 'exec 3<>/dev/udp/8.8.8.8/53; printf x >&3'
! env -i PATH=/usr/bin:/bin timeout 3 bash -c '</dev/tcp/1.1.1.1/443'
`
	_, err := c.Output(ctx, script, RunOpts{Timeout: 60 * time.Second})
	return err
}

