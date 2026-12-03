package provision

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
)

// BuildToolchainPlan compiles a declarative config.Provision block into an
// ordered list of idempotent Steps for `kaas provision` and `kaas check`.
func BuildToolchainPlan(cfg config.Provision) []Step {
	var steps []Step
	if len(cfg.Apt) > 0 {
		steps = append(steps, &AptStep{Packages: cfg.Apt})
	}
	if len(cfg.Tools) > 0 {
		steps = append(steps, &MiseInstallStep{})
		steps = append(steps, &MiseToolsStep{Tools: cfg.Tools})
	}
	if len(cfg.NPMGlobal) > 0 {
		steps = append(steps, &NPMGlobalStep{Packages: cfg.NPMGlobal})
	}
	if cfg.Devbox {
		steps = append(steps, &DevboxInstallStep{})
	}
	if cfg.Herdr {
		steps = append(steps, &CommandStep{
			Label:    "herdr multiplexer",
			CheckCmd: "command -v herdr >/dev/null 2>&1",
			RunCmd:   "curl -fsSL https://herdr.dev/install.sh | sh",
		})
	}
	for _, f := range cfg.Files {
		steps = append(steps, &FileStep{
			Path:    f.Path,
			Content: []byte(f.Content),
			Mode:    ParseMode(f.Mode),
			Sudo:    f.Sudo,
		})
	}
	for _, u := range cfg.Systemd {
		steps = append(steps, &SystemdStep{
			UnitName: u.Name,
			Content:  u.Content,
			Enabled:  u.Enabled,
		})
	}
	for _, st := range cfg.Steps {
		steps = append(steps, &CommandStep{
			Label:    st.Name,
			CheckCmd: st.Check,
			RunCmd:   st.Run,
			Sudo:     st.Sudo,
		})
	}
	return steps
}

// BuildAgentsPlan compiles configured coding agents into idempotent steps.
func BuildAgentsPlan(agents []string) []Step {
	if len(agents) == 0 {
		agents = []string{"pi", "omp"}
	}
	var steps []Step
	for _, raw := range agents {
		ag := strings.ToLower(strings.TrimSpace(raw))
		switch ag {
		case "pi":
			steps = append(steps, &CommandStep{
				Label:    "agent: pi",
				CheckCmd: "command -v pi >/dev/null 2>&1",
				RunCmd:   "npm install -g @mariozechner/pi-coding-agent && (command -v mise >/dev/null 2>&1 && mise reshim || true)",
			})
		case "omp":
			steps = append(steps, &CommandStep{
				Label:    "agent: omp",
				CheckCmd: "command -v omp >/dev/null 2>&1",
				RunCmd:   "curl -fsSL https://omp.sh/install.sh | sh",
			})
		case "claude":
			steps = append(steps, &CommandStep{
				Label:    "agent: claude",
				CheckCmd: "command -v claude >/dev/null 2>&1",
				RunCmd:   "npm install -g @anthropic-ai/claude-code && (command -v mise >/dev/null 2>&1 && mise reshim || true)",
			})
		case "codex":
			steps = append(steps, &CommandStep{
				Label:    "agent: codex",
				CheckCmd: "command -v codex >/dev/null 2>&1",
				RunCmd:   "npm install -g @openai/codex && (command -v mise >/dev/null 2>&1 && mise reshim || true)",
			})
		case "prime-agent":
			steps = append(steps, &CommandStep{
				Label:    "agent: prime-agent",
				CheckCmd: "command -v prime-agent >/dev/null 2>&1",
				RunCmd:   "uv tool install prime-agent",
			})
		}
	}
	return steps
}

// WorkspaceEnvResult reports which first-class workspace environment files
// (mise.toml / .tool-versions and/or devbox.json) were detected and converged.
type WorkspaceEnvResult struct {
	MiseDetected   bool
	MiseFile       string
	DevboxDetected bool
}

// ConvergeWorkspaceEnv inspects primaryDir inside the guest for first-class
// workspace environment declarations (`mise.toml`, `.mise.toml`, `.tool-versions`,
// and `devbox.json`), ensuring their runtimes are installed and converged before
// `scripts/kaas-setup` runs.
func ConvergeWorkspaceEnv(ctx context.Context, cl *guest.Client, primaryDir string, stdout, stderr io.Writer) (WorkspaceEnvResult, error) {
	var res WorkspaceEnvResult

	// 1. First-class mise.toml / .mise.toml / .tool-versions support
	for _, candidate := range []string{"mise.toml", ".mise.toml", ".tool-versions"} {
		exists, err := cl.FileExists(ctx, primaryDir+"/"+candidate)
		if err != nil {
			return res, fmt.Errorf("check workspace %s: %w", candidate, err)
		}
		if exists {
			res.MiseDetected = true
			res.MiseFile = candidate
			break
		}
	}
	if res.MiseDetected {
		if _, err := Run(ctx, cl, []Step{&MiseInstallStep{}}, RunOptions{Stdout: stdout, Stderr: stderr}); err != nil {
			return res, fmt.Errorf("ensure mise for %s: %w", res.MiseFile, err)
		}
		cmd := `set -euo pipefail
export PATH="$HOME/.local/share/mise/shims:$HOME/.local/bin:$PATH"
mise trust --yes
mise install -y
mise reshim`
		if _, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{
			Cwd:     primaryDir,
			Stdout:  stdout,
			Stderr:  stderr,
			Timeout: 15 * time.Minute,
		}); err != nil {
			return res, fmt.Errorf("mise install (%s): %w", res.MiseFile, err)
		}
	}

	// 2. First-class opt-in devbox.json support (Nix + Devbox)
	hasDevbox, err := cl.FileExists(ctx, primaryDir+"/devbox.json")
	if err != nil {
		return res, fmt.Errorf("check workspace devbox.json: %w", err)
	}
	if hasDevbox {
		res.DevboxDetected = true
		if _, err := Run(ctx, cl, []Step{&DevboxInstallStep{}}, RunOptions{Stdout: stdout, Stderr: stderr}); err != nil {
			return res, fmt.Errorf("ensure nix+devbox for devbox.json: %w", err)
		}
		cmd := `set -euo pipefail
[ -r /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh ] && . /nix/var/nix/profiles/default/etc/profile.d/nix-daemon.sh
export PATH="/nix/var/nix/profiles/default/bin:$HOME/.local/bin:$PATH"
devbox install`
		if _, err := cl.Run(ctx, "bash -lc "+guest.ShellQuote(cmd), guest.RunOpts{
			Cwd:     primaryDir,
			Stdout:  stdout,
			Stderr:  stderr,
			Timeout: 15 * time.Minute,
		}); err != nil {
			return res, fmt.Errorf("devbox install: %w", err)
		}
		// Wire devbox shellenv automatically for the workspace when entering shells.
		hook := fmt.Sprintf(`# Managed by kaas — activate workspace devbox.json environment on login.
if [ -f %s/devbox.json ] && command -v devbox >/dev/null 2>&1; then
  eval "$(devbox shellenv --config %s --init-hook 2>/dev/null || devbox shellenv --config %s 2>/dev/null)" || true
fi
`, guest.RemotePath(primaryDir), guest.RemotePath(primaryDir), guest.RemotePath(primaryDir))
		if err := cl.WriteFile(ctx, "~/.profile.d/kaas-devbox-workspace.sh", []byte(hook), 0o644, false); err != nil {
			return res, fmt.Errorf("write workspace devbox hook: %w", err)
		}
	}

	return res, nil
}
