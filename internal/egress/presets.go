package egress

import (
	"fmt"
	"sort"
	"strings"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
)

// Preset defines a curated, reviewable set of egress rules for a common
// coding-agent LLM provider or package registry. Values are never stored here.
type Preset struct {
	Name        string
	Description string
	SecretKey   string // optional primary SecretSpec/env key used by this preset
	Rules       []config.EgressRule
}

var builtinPresets = map[string]Preset{
	"anthropic": {
		Name:        "anthropic",
		Description: "Anthropic Claude API (x-api-key)",
		SecretKey:   "ANTHROPIC_API_KEY",
		Rules: []config.EgressRule{
			{Host: "api.anthropic.com", InjectSecret: &config.EgressCredential{Key: "ANTHROPIC_API_KEY", Type: "header", Header: "x-api-key"}},
		},
	},
	"openai": {
		Name:        "openai",
		Description: "OpenAI API (Bearer)",
		SecretKey:   "OPENAI_API_KEY",
		Rules: []config.EgressRule{
			{Host: "api.openai.com", InjectSecret: &config.EgressCredential{Key: "OPENAI_API_KEY", Type: "bearer"}},
		},
	},
	"google": {
		Name:        "google",
		Description: "Google Gemini API (x-goog-api-key)",
		SecretKey:   "GOOGLE_API_KEY",
		Rules: []config.EgressRule{
			{Host: "generativelanguage.googleapis.com", InjectSecret: &config.EgressCredential{Key: "GOOGLE_API_KEY", Type: "header", Header: "x-goog-api-key"}},
		},
	},
	"openrouter": {
		Name:        "openrouter",
		Description: "OpenRouter API (Bearer)",
		SecretKey:   "OPENROUTER_API_KEY",
		Rules: []config.EgressRule{
			{Host: "openrouter.ai", InjectSecret: &config.EgressCredential{Key: "OPENROUTER_API_KEY", Type: "bearer"}},
		},
	},
	"deepseek": {
		Name:        "deepseek",
		Description: "DeepSeek API (Bearer)",
		SecretKey:   "DEEPSEEK_API_KEY",
		Rules: []config.EgressRule{
			{Host: "api.deepseek.com", InjectSecret: &config.EgressCredential{Key: "DEEPSEEK_API_KEY", Type: "bearer"}},
		},
	},
	"github": {
		Name:        "github",
		Description: "GitHub git/releases + API (optional GITHUB_TOKEN Bearer)",
		SecretKey:   "GITHUB_TOKEN",
		Rules: []config.EgressRule{
			{Host: "github.com"},
			{Host: "objects.githubusercontent.com"},
			{Host: "codeload.github.com"},
			{Host: "api.github.com", InjectSecret: &config.EgressCredential{Key: "GITHUB_TOKEN", Type: "bearer"}},
		},
	},
	"github-public": {
		Name:        "github-public",
		Description: "GitHub git/releases/API without credentials",
		Rules: []config.EgressRule{
			{Host: "github.com"},
			{Host: "objects.githubusercontent.com"},
			{Host: "codeload.github.com"},
			{Host: "api.github.com"},
		},
	},
	"npm": {
		Name:        "npm",
		Description: "npm registry (read-only)",
		Rules: []config.EgressRule{
			{Host: "registry.npmjs.org"},
		},
	},
	"pypi": {
		Name:        "pypi",
		Description: "PyPI Python package registry (read-only)",
		Rules: []config.EgressRule{
			{Host: "pypi.org"},
			{Host: "files.pythonhosted.org"},
		},
	},
	"golang": {
		Name:        "golang",
		Description: "Go module proxy and checksum DB (read-only)",
		Rules: []config.EgressRule{
			{Host: "proxy.golang.org"},
			{Host: "sum.golang.org"},
		},
	},
	"crates": {
		Name:        "crates",
		Description: "Rust crates.io registry (read-only)",
		Rules: []config.EgressRule{
			{Host: "crates.io"},
			{Host: "static.crates.io"},
			{Host: "index.crates.io"},
		},
	},
	"mise": {
		Name:        "mise",
		Description: "mise toolchain manager & upstream language downloads (read-only)",
		Rules: []config.EgressRule{
			{Host: "mise.jdx.dev"},
			{Host: "mise-versions.jdx.dev"},
			{Host: "nodejs.org"},
			{Host: "go.dev"},
			{Host: "dl.google.com"},
			{Host: "static.rust-lang.org"},
			{Host: "sh.rustup.rs"},
		},
	},
	"nix": {
		Name:        "nix",
		Description: "Nix binary cache & Devbox installers (read-only)",
		Rules: []config.EgressRule{
			{Host: "cache.nixos.org"},
			{Host: "releases.nixos.org"},
			{Host: "install.determinate.systems"},
			{Host: "get.jetify.com"},
		},
	},
}

// LLMPresetNames lists the credentialed AI provider presets inspected for --trust untrusted.
var LLMPresetNames = []string{"anthropic", "openai", "google", "openrouter", "deepseek"}

// RegistryPresetNames lists the credential-free package registry presets enabled by default for --trust untrusted.
var RegistryPresetNames = []string{"npm", "pypi", "golang", "crates"}

// PresetNames returns all built-in preset names sorted alphabetically.
func PresetNames() []string {
	names := make([]string, 0, len(builtinPresets))
	for k := range builtinPresets {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// LookupPreset returns a built-in egress preset by name.
func LookupPreset(name string) (Preset, bool) {
	p, ok := builtinPresets[strings.ToLower(strings.TrimSpace(name))]
	return p, ok
}

// ExpandPresets merges any named presets into policy.Rules (explicit rules win
// on host collision) and clears policy.Presets on the returned copy.
func ExpandPresets(policy config.Egress) (config.Egress, error) {
	if len(policy.Presets) == 0 {
		return policy, nil
	}
	out := policy
	out.Presets = nil

	explicitHosts := make(map[string]bool, len(policy.Rules))
	for _, r := range policy.Rules {
		explicitHosts[strings.ToLower(strings.TrimSpace(r.Host))] = true
	}

	seen := make(map[string]bool, len(policy.Rules))
	var merged []config.EgressRule

	for _, name := range policy.Presets {
		p, ok := LookupPreset(name)
		if !ok {
			return config.Egress{}, fmt.Errorf("unknown egress preset %q (available: %s)", name, strings.Join(PresetNames(), ", "))
		}
		for _, r := range p.Rules {
			h := strings.ToLower(strings.TrimSpace(r.Host))
			if explicitHosts[h] || seen[h] {
				continue
			}
			seen[h] = true
			merged = append(merged, r)
		}
	}
	merged = append(merged, policy.Rules...)
	out.Rules = merged
	return out, nil
}

// SmartUntrustedPresets builds a practical default-deny preset list for
// `--trust untrusted` based on which keys are currently available on the host:
// always allows public package registries + GitHub, and injects credentials for
// whichever LLM providers (and GitHub) have resolved keys.
func SmartUntrustedPresets(availableKeys map[string]string) []string {
	presets := append([]string(nil), RegistryPresetNames...)
	if strings.TrimSpace(availableKeys["GITHUB_TOKEN"]) != "" {
		presets = append(presets, "github")
	} else {
		presets = append(presets, "github-public")
	}
	for _, name := range LLMPresetNames {
		p := builtinPresets[name]
		if p.SecretKey != "" && strings.TrimSpace(availableKeys[p.SecretKey]) != "" {
			presets = append(presets, name)
		}
	}
	return presets
}
