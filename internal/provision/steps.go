package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/guest"
)

// --- 1. AptStep ---

// AptStep idempotently ensures a set of Ubuntu apt packages are installed.
type AptStep struct {
	Packages []string
	missing  []string // populated by Check for Apply
}

func (s *AptStep) Name() string { return "apt packages" }

func (s *AptStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	pkgs := uniqueNonEmpty(s.Packages)
	if len(pkgs) == 0 {
		return false, "none configured", nil
	}
	// Single dpkg-query call checks every requested package at once.
	quoted := make([]string, len(pkgs))
	for i, p := range pkgs {
		quoted[i] = guest.ShellQuote(p)
	}
	script := `dpkg-query -W -f='${Package}=${Status}\n' ` + strings.Join(quoted, " ") + ` 2>/dev/null || true`
	out, err := cl.Output(ctx, script, guest.RunOpts{Timeout: 30 * time.Second})
	if err != nil {
		return false, "", err
	}
	installed := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		pkg, status, ok := strings.Cut(strings.TrimSpace(line), "=")
		if ok && strings.Contains(status, "install ok installed") {
			installed[pkg] = true
		}
	}
	var missing []string
	for _, p := range pkgs {
		if !installed[p] {
			missing = append(missing, p)
		}
	}
	s.missing = missing
	if len(missing) == 0 {
		return false, fmt.Sprintf("%d package(s) installed", len(pkgs)), nil
	}
	return true, "missing: " + strings.Join(missing, ", "), nil
}

func (s *AptStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	pkgs := s.missing
	if len(pkgs) == 0 {
		pkgs = uniqueNonEmpty(s.Packages)
	}
	if len(pkgs) == 0 {
		return "no packages to install", nil
	}
	quoted := make([]string, len(pkgs))
	for i, p := range pkgs {
		quoted[i] = guest.ShellQuote(p)
	}
	cmd := "set -eu; export DEBIAN_FRONTEND=noninteractive; sudo apt-get update -qq && sudo apt-get install -y -qq " + strings.Join(quoted, " ")
	_, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 10 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("installed %d package(s)", len(pkgs)), nil
}

// --- 2. FileStep ---

// FileStep manages one guest file idempotently by comparing SHA-256 and mode.
type FileStep struct {
	Label   string
	Path    string
	Content []byte
	Mode    os.FileMode
	Sudo    bool
}

func (s *FileStep) Name() string {
	if s.Label != "" {
		return s.Label
	}
	return "file " + s.Path
}

func (s *FileStep) mode() os.FileMode {
	if s.Mode == 0 {
		return 0o644
	}
	return s.Mode.Perm()
}

func (s *FileStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	wantSum := sha256Hex(s.Content)
	wantMode := fmt.Sprintf("%04o", s.mode())
	target := guest.RemotePath(s.Path)
	prefix := ""
	if s.Sudo {
		prefix = "sudo "
	}
	script := fmt.Sprintf(
		`p=%s; if [ ! -f "$p" ]; then echo MISSING; else printf '%%s %%04o\n' "$(%ssha256sum "$p" | awk '{print $1}')" "$(%sstat -c '%%a' "$p" | sed 's/^/0/' | xargs printf '%%d')"; fi`,
		target, prefix, prefix,
	)
	// Simpler, POSIX-safe octal formatting without xargs arithmetic edge cases:
	script = fmt.Sprintf(
		`p=%s; if [ ! -f "$p" ]; then echo MISSING; else echo "$(%ssha256sum "$p" | awk '{print $1}') $(%sstat -c '%%a' "$p")"; fi`,
		target, prefix, prefix,
	)
	out, err := cl.Output(ctx, script, guest.RunOpts{Timeout: 15 * time.Second})
	if err != nil {
		return false, "", err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "MISSING" {
		return true, "missing", nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) < 2 {
		return true, "unreadable", nil
	}
	gotSum := fields[0]
	gotMode := padOctalMode(fields[1])
	if gotSum != wantSum {
		return true, "content differs", nil
	}
	if gotMode != wantMode {
		return true, fmt.Sprintf("mode %s -> %s", gotMode, wantMode), nil
	}
	return false, "matches (" + wantMode + ")", nil
}

func (s *FileStep) Apply(ctx context.Context, cl *guest.Client, _, _ io.Writer) (string, error) {
	if err := cl.WriteFile(ctx, s.Path, s.Content, s.mode(), s.Sudo); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %s (%04o)", s.Path, s.mode()), nil
}

// --- 3. SystemdStep ---

// SystemdStep manages a systemd service unit file and enabled/active state.
type SystemdStep struct {
	UnitName string
	Content  string
	Enabled  bool
	fileStep *FileStep
}

func (s *SystemdStep) Name() string { return "systemd " + s.UnitName }

func (s *SystemdStep) unitFile() *FileStep {
	if s.fileStep == nil {
		unit := s.UnitName
		if !strings.HasSuffix(unit, ".service") {
			unit += ".service"
		}
		s.fileStep = &FileStep{
			Label:   "systemd " + s.UnitName,
			Path:    "/etc/systemd/system/" + unit,
			Content: []byte(s.Content),
			Mode:    0o644,
			Sudo:    true,
		}
	}
	return s.fileStep
}

func (s *SystemdStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	changed, detail, err := s.unitFile().Check(ctx, cl)
	if err != nil || changed {
		return changed, detail, err
	}
	if !s.Enabled {
		return false, "unit installed", nil
	}
	res, err := cl.Run(ctx, "systemctl is-enabled "+guest.ShellQuote(s.UnitName)+" && systemctl is-active "+guest.ShellQuote(s.UnitName), guest.RunOpts{Timeout: 15 * time.Second})
	if err != nil && res.ExitCode < 0 {
		return false, "", err
	}
	if res.ExitCode != 0 {
		return true, "unit not enabled/active", nil
	}
	return false, "enabled & active", nil
}

func (s *SystemdStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	if _, err := s.unitFile().Apply(ctx, cl, stdout, stderr); err != nil {
		return "", err
	}
	cmd := "sudo systemctl daemon-reload"
	if s.Enabled {
		cmd += " && sudo systemctl enable --now " + guest.ShellQuote(s.UnitName)
	}
	if _, err := cl.Run(ctx, cmd, guest.RunOpts{Stdout: stdout, Stderr: stderr, Timeout: 60 * time.Second}); err != nil {
		return "", err
	}
	if s.Enabled {
		return "installed & enabled", nil
	}
	return "installed", nil
}

// --- 4. MiseInstallStep & MiseToolsStep ---

const pathSnippet = `# Managed by kaas provision — ensures mise shims & local toolchains work in every shell.
export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:/usr/local/go/bin:$HOME/go/bin:$HOME/.cargo/bin:$PATH"
`

// MiseInstallStep ensures `mise` is installed and its shims are wired into
// login and non-login shells.
type MiseInstallStep struct{}

func (s *MiseInstallStep) Name() string { return "mise runtime & PATH shims" }

func (s *MiseInstallStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	checkCmd := `set -e
[ -x "$HOME/.local/bin/mise" ] || command -v mise >/dev/null 2>&1
[ -f "$HOME/.profile.d/kaas-path.sh" ]
grep -Fq '.profile.d/*.sh' "$HOME/.profile" 2>/dev/null
grep -Fq '.profile.d/*.sh' "$HOME/.bashrc" 2>/dev/null`
	res, err := cl.Run(ctx, "bash -c "+guest.ShellQuote(checkCmd), guest.RunOpts{Timeout: 15 * time.Second})
	if err != nil && res.ExitCode < 0 {
		return false, "", err
	}
	if res.ExitCode == 0 {
		return false, "mise + shims configured", nil
	}
	return true, "mise or shell shims missing", nil
}

func (s *MiseInstallStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	if err := cl.WriteFile(ctx, "~/.profile.d/kaas-path.sh", []byte(pathSnippet), 0o644, false); err != nil {
		return "", err
	}
	if err := cl.WriteFile(ctx, "/etc/profile.d/kaas-mise.sh", []byte(pathSnippet), 0o644, true); err != nil {
		return "", err
	}
	installScript := `set -euo pipefail
mkdir -p "$HOME/.local/bin" "$HOME/.profile.d" "$HOME/.config/mise"
snippet='for f in "$HOME"/.profile.d/*.sh; do [ -r "$f" ] && . "$f"; done'
for rc in "$HOME/.profile" "$HOME/.bashrc"; do
  touch "$rc"
  grep -Fq '.profile.d/*.sh' "$rc" || printf '\n%s\n' "$snippet" >> "$rc"
done
if [ ! -x "$HOME/.local/bin/mise" ] && ! command -v mise >/dev/null 2>&1; then
  curl -fsSL https://mise.run | sh
fi`
	_, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(installScript), guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 5 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	return "installed mise + PATH shims", nil
}

// MiseToolsStep syncs ~/.config/mise/config.toml and converges declared tools.
type MiseToolsStep struct {
	Tools map[string]string
}

func (s *MiseToolsStep) Name() string { return "mise toolchains" }

func (s *MiseToolsStep) configFile() *FileStep {
	return &FileStep{
		Label:   "mise config.toml",
		Path:    "~/.config/mise/config.toml",
		Content: []byte(RenderMiseConfig(s.Tools)),
		Mode:    0o644,
	}
}

func (s *MiseToolsStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	if len(s.Tools) == 0 {
		return false, "no tools configured", nil
	}
	cfgChanged, detail, err := s.configFile().Check(ctx, cl)
	if err != nil {
		return false, "", err
	}
	if cfgChanged {
		return true, "config.toml " + detail, nil
	}
	// Check whether mise reports any missing tools from config.toml.
	checkCmd := `export PATH="$HOME/.local/bin:$PATH"
if ! command -v mise >/dev/null 2>&1; then echo MISE_MISSING; exit 0; fi
mise ls --missing --global 2>/dev/null || true`
	out, err := cl.Output(ctx, "bash -lc "+guest.ShellQuote(checkCmd), guest.RunOpts{Timeout: 30 * time.Second})
	if err != nil {
		return false, "", err
	}
	trimmed := strings.TrimSpace(out)
	if trimmed == "MISE_MISSING" {
		return true, "mise not installed yet", nil
	}
	if trimmed != "" {
		lines := strings.Split(trimmed, "\n")
		return true, fmt.Sprintf("%d tool(s) missing", len(lines)), nil
	}
	return false, fmt.Sprintf("%d tool(s) converged", len(s.Tools)), nil
}

func (s *MiseToolsStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	if _, err := s.configFile().Apply(ctx, cl, stdout, stderr); err != nil {
		return "", err
	}
	cmd := `set -euo pipefail
export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:$PATH"
mise settings set experimental true >/dev/null 2>&1 || true
mise install -y
mise reshim`
	_, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 15 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("converged %d tool(s)", len(s.Tools)), nil
}

// --- 5. NPMGlobalStep ---

// NPMGlobalStep ensures global npm packages (e.g. pnpm, yarn, tsx) are installed.
type NPMGlobalStep struct {
	Packages []string
	missing  []string
}

func (s *NPMGlobalStep) Name() string { return "npm global packages" }

func (s *NPMGlobalStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	pkgs := uniqueNonEmpty(s.Packages)
	if len(pkgs) == 0 {
		return false, "none configured", nil
	}
	var checks []string
	for _, p := range pkgs {
		checks = append(checks, fmt.Sprintf(`npm list -g --depth=0 %s >/dev/null 2>&1 || echo %s`, guest.ShellQuote(p), guest.ShellQuote(p)))
	}
	cmd := `export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:$PATH"
if ! command -v npm >/dev/null 2>&1; then printf '%s\n' ` + strings.Join(quoteAll(pkgs), " ") + `; exit 0; fi
` + strings.Join(checks, "\n")
	out, err := cl.Output(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{Timeout: 30 * time.Second})
	if err != nil {
		return false, "", err
	}
	var missing []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			missing = append(missing, t)
		}
	}
	s.missing = missing
	if len(missing) == 0 {
		return false, fmt.Sprintf("%d package(s) installed", len(pkgs)), nil
	}
	return true, "missing: " + strings.Join(missing, ", "), nil
}

func (s *NPMGlobalStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	pkgs := s.missing
	if len(pkgs) == 0 {
		pkgs = uniqueNonEmpty(s.Packages)
	}
	cmd := `set -euo pipefail
export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:$PATH"
npm install -g ` + strings.Join(quoteAll(pkgs), " ") + `
if command -v mise >/dev/null 2>&1; then mise reshim; fi`
	_, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 5 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("installed %s", strings.Join(pkgs, ", ")), nil
}

// --- 6. DevboxInstallStep ---

// DevboxInstallStep idempotently installs Determinate Nix + Jetify Devbox inside
// the guest when opted in via `provision.devbox: true` or a project `devbox.json`.
type DevboxInstallStep struct{}

func (s *DevboxInstallStep) Name() string { return "nix + devbox runtime" }

func (s *DevboxInstallStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	cmd := `export PATH="/nix/var/nix/profiles/default/bin:$HOME/.local/bin:$PATH"
command -v nix >/dev/null 2>&1 && command -v devbox >/dev/null 2>&1`
	res, err := cl.Run(ctx, "bash -c "+guest.ShellQuote(cmd), guest.RunOpts{Timeout: 15 * time.Second})
	if err != nil && res.ExitCode < 0 {
		return false, "", err
	}
	if res.ExitCode == 0 {
		return false, "nix + devbox installed", nil
	}
	return true, "nix or devbox missing", nil
}

func (s *DevboxInstallStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	script := `set -euo pipefail
export PATH="/nix/var/nix/profiles/default/bin:$HOME/.local/bin:$PATH"
if ! command -v nix >/dev/null 2>&1; then
  curl --proto '=https' --tlsv1.2 -sSf -L https://install.determinate.systems/nix | sh -s -- install --no-confirm
fi
[ -r /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh ] && . /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh
if ! command -v devbox >/dev/null 2>&1; then
  curl -fsSL https://get.jetify.com/devbox | FORCE=1 sh
fi`
	_, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(script), guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 15 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	devboxProfile := `# Managed by kaas — exposes Nix daemon and Devbox on PATH.
if [ -r /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh ]; then
  . /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh
fi
export PATH="/nix/var/nix/profiles/default/bin:$PATH"
`
	if err := cl.WriteFile(ctx, "/etc/profile.d/kaas-devbox.sh", []byte(devboxProfile), 0o644, true); err != nil {
		return "", err
	}
	return "installed Determinate Nix + devbox", nil
}

// --- 7. CommandStep (Custom user steps + Agents + Herdr) ---

// CommandStep runs CheckCmd; if non-zero (or empty), runs RunCmd.
type CommandStep struct {
	Label    string
	CheckCmd string
	RunCmd   string
	Sudo     bool
}

func (s *CommandStep) Name() string { return s.Label }

func (s *CommandStep) Check(ctx context.Context, cl *guest.Client) (bool, string, error) {
	if strings.TrimSpace(s.CheckCmd) == "" {
		return true, "always run (no check defined)", nil
	}
	envPrefix := `export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:/nix/var/nix/profiles/default/bin:/usr/local/go/bin:$HOME/go/bin:$HOME/.cargo/bin:$PATH"; `
	res, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(envPrefix+s.CheckCmd), guest.RunOpts{Timeout: 30 * time.Second})
	if err != nil && res.ExitCode < 0 {
		return false, "", err
	}
	if res.ExitCode == 0 {
		return false, "check passed", nil
	}
	return true, "needs apply", nil
}

func (s *CommandStep) Apply(ctx context.Context, cl *guest.Client, stdout, stderr io.Writer) (string, error) {
	envPrefix := `set -euo pipefail; export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:/nix/var/nix/profiles/default/bin:/usr/local/go/bin:$HOME/go/bin:$HOME/.cargo/bin:$PATH"; `
	cmd := "bash -lc " + guest.ShellQuote(envPrefix+s.RunCmd)
	if s.Sudo {
		cmd = "sudo " + cmd
	}
	_, err := cl.Run(ctx, cmd, guest.RunOpts{
		Stdout:  stdout,
		Stderr:  stderr,
		Timeout: 10 * time.Minute,
	})
	if err != nil {
		return "", err
	}
	return "applied", nil
}

// --- Helpers ---

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func padOctalMode(raw string) string {
	raw = strings.TrimSpace(raw)
	n, err := strconv.ParseUint(raw, 8, 32)
	if err != nil {
		return raw
	}
	return fmt.Sprintf("%04o", n)
}

func uniqueNonEmpty(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func quoteAll(in []string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = guest.ShellQuote(s)
	}
	return out
}

// ParseMode parses an octal string like "0644" or "755" into os.FileMode.
func ParseMode(s string) os.FileMode {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0o644
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return 0o644
	}
	return os.FileMode(n)
}

// RenderMiseConfig generates a deterministic, sorted ~/.config/mise/config.toml.
func RenderMiseConfig(tools map[string]string) string {
	keys := make([]string, 0, len(tools))
	for k, v := range tools {
		if strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# Managed by kaas provision — edit provision.tools in ~/.kaas/kaas.yaml.\n")
	b.WriteString("[tools]\n")
	for _, k := range keys {
		fmt.Fprintf(&b, "%q = %q\n", k, strings.TrimSpace(tools[k]))
	}
	return b.String()
}
