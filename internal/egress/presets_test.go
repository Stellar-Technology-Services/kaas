package egress

import (
	"testing"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
)

func TestExpandPresetsAndOverride(t *testing.T) {
	pol := config.Egress{
		SchemaVersion: 1,
		Mode:          "proxy_only",
		Default:       "deny",
		Presets:       []string{"anthropic", "npm"},
		Rules: []config.EgressRule{
			{Host: "api.anthropic.com", InjectSecret: &config.EgressCredential{Key: "CUSTOM_KEY", Type: "bearer"}},
		},
	}
	expanded, err := ExpandPresets(pol)
	if err != nil {
		t.Fatal(err)
	}
	if len(expanded.Rules) != 2 {
		t.Fatalf("expected 2 rules, got %+v", expanded.Rules)
	}
	d := Decide(expanded, "api.anthropic.com")
	if !d.Allowed || d.Rule.InjectSecret == nil || d.Rule.InjectSecret.Key != "CUSTOM_KEY" {
		t.Fatalf("explicit rule should win over preset: %+v", d)
	}
	if !Decide(expanded, "registry.npmjs.org").Allowed {
		t.Fatal("expected npm registry allowed")
	}
}

func TestSmartUntrustedPresets(t *testing.T) {
	presets := SmartUntrustedPresets(map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant",
		"OPENAI_API_KEY":    "",
	})
	pol, err := ExpandPresets(config.Egress{
		SchemaVersion: 1, Mode: "proxy_only", Default: "deny", Presets: presets,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !Decide(pol, "api.anthropic.com").Allowed {
		t.Fatal("expected anthropic allowed when key present")
	}
	if Decide(pol, "api.openai.com").Allowed {
		t.Fatal("did not expect openai allowed when key absent")
	}
	if !Decide(pol, "github.com").Allowed || !Decide(pol, "registry.npmjs.org").Allowed {
		t.Fatal("expected github and npm allowed")
	}
	if d := Decide(pol, "api.github.com"); d.Rule == nil || d.Rule.InjectSecret != nil {
		t.Fatalf("expected github-public without GITHUB_TOKEN injection, got %+v", d)
	}
}
