package secrets

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveEnvAndDotEnvPrecedence(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "env-ant")
	t.Setenv("OPENAI_API_KEY", "env-oai")

	envFile := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(envFile, []byte("# comment\nexport OPENAI_API_KEY=\"file-oai\"\nCUSTOM_TOKEN='file-custom'\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Resolve(Options{
		Sources:   []string{"env", "dotenv"},
		EnvFile:   envFile,
		ExtraKeys: []string{"CUSTOM_TOKEN"},
	}, "demo", "")
	if err != nil {
		t.Fatal(err)
	}
	if got["ANTHROPIC_API_KEY"] != "env-ant" {
		t.Fatalf("expected env-ant, got %q", got["ANTHROPIC_API_KEY"])
	}
	if got["OPENAI_API_KEY"] != "file-oai" {
		t.Fatalf("expected dotenv to override env, got %q", got["OPENAI_API_KEY"])
	}
	if got["CUSTOM_TOKEN"] != "file-custom" {
		t.Fatalf("expected file-custom, got %q", got["CUSTOM_TOKEN"])
	}
}
