package cli

import (
	"fmt"
	"os/exec"
	"path"
	"path/filepath"
	"strings"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/egress"
)

// Trust presets collapse the two kaas credential models into one switch, the
// way boat.dev's "safe for third parties" toggle does.
const (
	TrustTrusted   = "trusted"   // deploy secrets into the guest (default)
	TrustUntrusted = "untrusted" // proxy_only delegated egress; the guest never holds a value
)

// upOpts are the ergonomics flags shared by `kaas up` (and the UI create form).
type upOpts struct {
	createOpts
	Size     string
	Repo     string
	Branch   string
	Trust    string
	From     string // template (or sandbox) whose disk is cloned instead of provisioning
	AutoStop string // TTL spec; "" means defaults.auto_stop
	NoBase   bool   // opt out of auto-cloning kaas-base template
}

// applySize fills unset CPU/memory/disk from a named preset. Explicit
// --cpus/--memory/--disk still win over the preset.
func applySize(cfg *config.Config, size string, opts *createOpts) error {
	if strings.TrimSpace(size) == "" {
		return nil
	}
	s, err := cfg.Defaults.ResolveSize(size)
	if err != nil {
		return err
	}
	if opts.CPUs == 0 {
		opts.CPUs = s.CPUs
	}
	if opts.Memory == 0 {
		opts.Memory = s.MemoryGiB
	}
	if opts.Disk == 0 {
		opts.Disk = s.DiskGiB
	}
	return nil
}

// applyRepo makes a one-off repository the primary workspace source so the
// persisted contract records it without a project kaas.yaml.
func applyRepo(cfg *config.Config, repo, branch string) error {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		if strings.TrimSpace(branch) != "" {
			return fmt.Errorf("--branch requires --repo")
		}
		return nil
	}
	dir := "~/workspace/" + repoBaseName(repo)
	cfg.Workspace.Sources = []config.WorkspaceSource{{Repository: repo, Branch: strings.TrimSpace(branch), Directory: dir}}
	return nil
}

// repoBaseName derives a directory name from a git URL or path.
func repoBaseName(repo string) string {
	name := strings.TrimSuffix(strings.TrimRight(repo, "/"), ".git")
	if i := strings.LastIndexAny(name, "/:"); i >= 0 {
		name = name[i+1:]
	}
	name = path.Base(name)
	if name == "" || name == "." || name == "/" {
		return "project"
	}
	return name
}

// applyTrust switches the credential model. "untrusted" forces proxy_only
// delegated egress with a default-deny policy. When the project declares no
// rules or presets, safe public defaults (GitHub + package registries) are used.
func applyTrust(cfg *config.Config, trust string) error {
	return applyTrustWithSecrets(cfg, trust, nil)
}

// applyTrustWithSecrets is like applyTrust, additionally enabling credentialed
// LLM/GitHub presets for keys actually present on the host when no explicit
// policy was declared, so `kaas up --trust untrusted` works out of the box.
func applyTrustWithSecrets(cfg *config.Config, trust string, availableKeys map[string]string) error {
	switch strings.ToLower(strings.TrimSpace(trust)) {
	case "", TrustTrusted:
		return nil
	case TrustUntrusted:
		if cfg.Egress.Mode == "" || cfg.Egress.Mode == "open" {
			if len(cfg.Egress.Rules) == 0 && len(cfg.Egress.Presets) == 0 {
				presets := egress.SmartUntrustedPresets(availableKeys)
				expanded, err := egress.ExpandPresets(config.Egress{
					SchemaVersion: 1,
					Mode:          "proxy_only",
					Default:       "deny",
					Presets:       presets,
				})
				if err != nil {
					return err
				}
				cfg.Egress = expanded
			}
			cfg.Egress.SchemaVersion = 1
		}
		cfg.Egress.Mode = "proxy_only"
		cfg.Egress.Default = "deny"
		return cfg.Egress.Validate()
	default:
		return fmt.Errorf("--trust must be %s or %s", TrustTrusted, TrustUntrusted)
	}
}

// inferGitSandbox detects a sandbox name, origin remote URL, and branch from
// the current Git repository so `kaas up` works zero-config inside any repo.
func inferGitSandbox(cwd string) (name, repo, branch string, ok bool) {
	topOut, err := exec.Command("git", "-C", cwd, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return "", "", "", false
	}
	top := strings.TrimSpace(string(topOut))
	if top == "" {
		return "", "", "", false
	}
	name = sanitizeSandboxName(filepath.Base(top))
	if remoteOut, err := exec.Command("git", "-C", top, "config", "--get", "remote.origin.url").Output(); err == nil {
		repo = strings.TrimSpace(string(remoteOut))
	}
	if branchOut, err := exec.Command("git", "-C", top, "rev-parse", "--abbrev-ref", "HEAD").Output(); err == nil {
		b := strings.TrimSpace(string(branchOut))
		if b != "" && b != "HEAD" {
			branch = b
		}
	}
	return name, repo, branch, name != ""
}

// sanitizeSandboxName turns an arbitrary directory name into a valid KaaS
// sandbox name (lowercase ASCII letters, digits, and internal hyphens, <=63 chars).
func sanitizeSandboxName(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevHyphen := true
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			prevHyphen = false
		default:
			if !prevHyphen && b.Len() > 0 {
				b.WriteByte('-')
				prevHyphen = true
			}
		}
		if b.Len() >= 63 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" || out == "default" {
		return "sandbox"
	}
	return out
}
