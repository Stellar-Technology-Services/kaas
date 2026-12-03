// Package secrets provides flexible, layered host secret resolution.
// It supports SecretSpec (when installed and configured), optional dotenv files,
// and direct host environment variables — keeping secrets out of git and SQLite
// without forcing SecretSpec installation on every workstation.
package secrets

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Stellar-Technology-Services/kaas/internal/secretspec"
)

// StandardKeys are the common coding-agent and GitHub credential keys KaaS
// inspects when resolving from host environment variables.
var StandardKeys = []string{
	"ANTHROPIC_API_KEY",
	"OPENAI_API_KEY",
	"GITHUB_TOKEN",
	"OPENROUTER_API_KEY",
	"GOOGLE_API_KEY",
	"DEEPSEEK_API_KEY",
}

// Options configures host secret resolution.
type Options struct {
	// Sources lists providers in ascending priority order (later wins).
	// Default: ["env", "dotenv", "secretspec"].
	Sources    []string
	GlobalRoot string // ~/.kaas for secretspec.toml
	EnvFile    string // optional host-only .env file path
	ExtraKeys  []string
	Stdout     io.Writer
	Stderr     io.Writer
}

// Resolve merges secrets for sandboxName (and optional scope) across the
// configured sources. Missing optional providers (e.g. uninstalled secretspec)
// are skipped cleanly rather than failing when another source is enabled.
func Resolve(opts Options, sandboxName, scope string) (map[string]string, error) {
	sources := opts.Sources
	if len(sources) == 0 {
		sources = []string{"env", "dotenv", "secretspec"}
	}
	merged := map[string]string{}
	keys := make(map[string]bool, len(StandardKeys)+len(opts.ExtraKeys))
	for _, k := range StandardKeys {
		keys[k] = true
	}
	for _, k := range opts.ExtraKeys {
		if k = strings.TrimSpace(k); k != "" {
			keys[k] = true
		}
	}

	var specErr error
	usedAny := false
	for _, src := range sources {
		switch strings.ToLower(strings.TrimSpace(src)) {
		case "env":
			usedAny = true
			for k := range keys {
				if v := strings.TrimSpace(os.Getenv(k)); v != "" {
					merged[k] = v
				}
			}
		case "dotenv", "file":
			if strings.TrimSpace(opts.EnvFile) == "" {
				continue
			}
			m, err := parseDotEnv(opts.EnvFile)
			if err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return nil, fmt.Errorf("read secrets env_file %s: %w", opts.EnvFile, err)
			}
			usedAny = true
			for k, v := range m {
				if strings.TrimSpace(v) != "" {
					merged[k] = v
				}
			}
		case "secretspec":
			if opts.GlobalRoot == "" {
				continue
			}
			client := secretspec.New(opts.GlobalRoot)
			client.Stdout = opts.Stdout
			client.Stderr = opts.Stderr
			if err := client.Available(); err != nil {
				specErr = err
				continue
			}
			if err := client.EnsureManifest(); err != nil {
				specErr = err
				continue
			}
			usedAny = true
			vals, err := client.ResolveSandbox(sandboxName, scope)
			if err != nil {
				specErr = err
				continue
			}
			for k, v := range vals {
				if strings.TrimSpace(v) != "" {
					merged[k] = v
				}
			}
		}
	}
	if !usedAny && specErr != nil {
		return nil, specErr
	}
	return merged, nil
}

func parseDotEnv(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]string{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if k != "" && v != "" {
			out[k] = v
		}
	}
	return out, sc.Err()
}
