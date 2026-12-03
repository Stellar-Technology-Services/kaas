package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/Stellar-Technology-Services/kaas/internal/ansible"
	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/daemon"
	"github.com/Stellar-Technology-Services/kaas/internal/egress"
	eruntime "github.com/Stellar-Technology-Services/kaas/internal/egress/runtime"
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"github.com/Stellar-Technology-Services/kaas/internal/sandbox"
	"github.com/Stellar-Technology-Services/kaas/internal/sandbox/contract"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

func newEgressCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "egress", Short: "Manage delegated-credential HTTP(S) egress"}
	cmd.AddCommand(
		newEgressPlanCmd(),
		newEgressPresetsCmd(),
		newEgressConfigureCmd(),
		newEgressReloadCmd(),
		newEgressStatusCmd(),
		newEgressVerifyCmd(),
		newEgressServeCmd(), // hidden legacy plumbing
	)
	return cmd
}

func newEgressPresetsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "presets",
		Short: "List built-in egress presets (anthropic, openai, github, npm, pypi, golang, crates, ...)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			names := egress.PresetNames()
			if jsonlEnabled(cmd) {
				for _, n := range names {
					p, _ := egress.LookupPreset(n)
					emitJSONL("egress_preset", map[string]any{"name": p.Name, "description": p.Description, "secret_key": p.SecretKey, "rules": p.Rules})
				}
				return nil
			}
			rows := make([][]string, 0, len(names))
			for _, n := range names {
				p, _ := egress.LookupPreset(n)
				key := p.SecretKey
				if key == "" {
					key = "-"
				}
				hosts := make([]string, 0, len(p.Rules))
				for _, r := range p.Rules {
					hosts = append(hosts, r.Host)
				}
				rows = append(rows, []string{p.Name, key, strings.Join(hosts, ", "), p.Description})
			}
			writeTable(commandOutput(cmd), []string{"PRESET", "SECRET KEY", "HOSTS", "DESCRIPTION"}, rows, tableOpts{})
			return nil
		},
	}
}

func newEgressPlanCmd() *cobra.Command {
	return &cobra.Command{Use: "plan", Short: "Print the effective redacted egress policy", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		app := AppFrom(cmd)
		if app == nil || app.Config == nil {
			return fmt.Errorf("app not initialized")
		}
		expanded, err := egress.ExpandPresets(app.Config.Egress)
		if err != nil {
			return err
		}
		plan := egress.Plan(expanded)
		if plan.SchemaVersion == 0 {
			return fmt.Errorf("no egress policy configured")
		}
		if jsonlEnabled(cmd) {
			emitJSONL("egress_plan", map[string]any{"command": cmd.CommandPath(), "plan": plan})
			return nil
		}
		out := commandOutput(cmd)
		writeKV(out, []kvPair{
			{Key: "MODE", Value: plan.Mode},
			{Key: "DEFAULT", Value: plan.Default},
		})
		rows := make([][]string, 0, len(plan.Rules))
		for _, r := range plan.Rules {
			rows = append(rows, []string{r.Host, r.Credential, r.Injection, r.Header})
		}
		writeTable(out, []string{"HOST", "CREDENTIAL", "INJECTION", "HEADER"}, rows, tableOpts{})
		return nil
	}}
}

func newEgressServeCmd() *cobra.Command {
	var root string
	c := &cobra.Command{
		Use:    "serve <name>",
		Short:  "Run a standalone egress proxy (legacy; superseded by kaas daemon)",
		Hidden: true,
		Args:   cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer cancel()
			return eruntime.Serve(ctx, root, args[0], os.Stdin)
		},
	}
	c.Flags().StringVar(&root, "runtime-root", "", "host runtime root")
	return c
}

func referencedCredentials(app *App, name string, policy config.Egress) (map[string]string, error) {
	keys := map[string]config.EgressCredential{}
	extraKeys := make([]string, 0)
	for _, r := range policy.Rules {
		if r.InjectSecret != nil {
			keys[r.InjectSecret.Key] = *r.InjectSecret
			extraKeys = append(extraKeys, r.InjectSecret.Key)
		}
	}
	if len(keys) == 0 {
		return map[string]string{}, nil
	}
	all, err := resolveHostSecrets(app, name, "", extraKeys...)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for key, credential := range keys {
		v := all[key]
		if v == "" {
			return nil, fmt.Errorf("delegated credential %s is unresolved (set in env, dotenv, or SecretSpec)", key)
		}
		if credential.Type == "basic" && !strings.Contains(v, ":") {
			return nil, fmt.Errorf("delegated basic key %s must have username:password form", key)
		}
		out[key] = v
	}
	return out, nil
}

// ensureEgress ensures the sandbox's in-process egress proxy is running inside
// the unified host daemon (zero extra per-sandbox OS processes).
func ensureEgress(cmd *cobra.Command, store *state.Store, sb *state.Sandbox, app *App, policy config.Egress) (eruntime.Status, error) {
	_ = cmd
	if policy.Mode == "open" || policy.Mode == "" {
		return eruntime.Status{}, nil
	}
	creds, e := referencedCredentials(app, sb.Name, policy)
	if e != nil {
		return eruntime.Status{}, e
	}
	if err := ensureDaemonRunning(app); err != nil {
		return eruntime.Status{}, fmt.Errorf("start kaas daemon for egress: %w", err)
	}
	port := sb.EgressPort
	if port == 0 {
		used, err := store.UsedEgressPorts()
		if err != nil {
			return eruntime.Status{}, err
		}
		allocated, err := sandbox.NextPort(app.Config.EgressRuntime.PortBase, used)
		if err != nil {
			return eruntime.Status{}, fmt.Errorf("allocate egress port: %w", err)
		}
		port = allocated
	}
	resp, err := daemon.Call(app.Config.DaemonRuntime.Root, daemon.Request{
		Action:      "egress_ensure",
		Sandbox:     sb.Name,
		Listen:      app.Config.EgressRuntime.ListenHost + ":" + strconv.Itoa(port),
		Policy:      policy,
		Credentials: creds,
	})
	if err != nil {
		return eruntime.Status{}, err
	}
	sb.EgressPort = port
	st := eruntime.Status{Running: true, PID: resp.PID}
	if resp.Egress != nil {
		st.Running = resp.Egress.Running
		st.Listen = resp.Egress.Listen
		st.CAFingerprint = resp.Egress.CAFingerprint
	}
	return st, nil
}

func openDevNull() *os.File { f, _ := os.OpenFile(os.DevNull, os.O_RDWR, 0); return f }

func egressPolicyHash(p any) string {
	b, _ := json.Marshal(p)
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func configureEgress(cmd *cobra.Command, name string) error {
	store, app, e := openStore(cmd)
	if e != nil {
		return e
	}
	defer store.Close()
	c, adopted, err := ensureContract(cmd.Context(), app, name, contract.NewStoreRepository(store))
	if err != nil {
		return err
	}
	if adopted {
		printContractAdoption(cmd, name, c)
	}
	sb, e := loadSandbox(store, name)
	if e != nil {
		return e
	}
	if sb.RepoPath != "" {
		app.Config.RepoRoot = sb.RepoPath
	}
	// Honor the persisted contract as sole authority on resume (never CWD).
	policy := contract.EgressToConfig(c.Egress)
	if expanded, err := egress.ExpandPresets(policy); err == nil {
		policy = expanded
	}
	if policy.Mode == "" || policy.Mode == "open" {
		return nil
	}
	st, e := ensureEgress(cmd, store, sb, app, policy)
	if e != nil {
		recordEvent(store, name, "egress", "failed", e.Error())
		return e
	}
	host := app.Config.EgressRuntime.GuestHost
	proxyURL := "http://" + host + ":" + strconv.Itoa(sb.EgressPort)
	keys := []string{}
	for _, r := range policy.Rules {
		if r.InjectSecret != nil {
			keys = append(keys, r.InjectSecret.Key)
		}
	}
	caFile := filepath.Join(eruntime.Dir(app.Config.EgressRuntime.Root, name), "ca.pem")

	if app.Config.Provisioner == "ansible" {
		vars := map[string]any{
			"egress_mode":             policy.Mode,
			"egress_proxy_host":       host,
			"egress_proxy_port":       sb.EgressPort,
			"egress_proxy_url":        proxyURL,
			"egress_ca_file":          caFile,
			"egress_placeholder_keys": keys,
		}
		tmp, e := writePublicYAML(vars)
		if e != nil {
			return e
		}
		defer os.Remove(tmp)
		runner := newRunner(app)
		if e = runner.RunPlaybook(cmd.Context(), ansible.PlaybookOpts{Playbook: app.Config.Ansible.Playbooks.Egress, Sandbox: *sb, ExtraArgs: []string{"-e", "@" + tmp}}); e != nil {
			recordEvent(store, name, "egress", "failed", e.Error())
			return e
		}
	} else {
		// Default native path: install CA, profile env, placeholders, and
		// nftables policy directly over Go SSH (version-locked to this binary).
		caPEM, err := os.ReadFile(caFile)
		if err != nil {
			recordEvent(store, name, "egress", "failed", err.Error())
			return fmt.Errorf("read proxy public CA %s: %w", caFile, err)
		}
		cl, err := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(*sb))
		if err != nil {
			recordEvent(store, name, "egress", "failed", err.Error())
			return err
		}
		defer cl.Close()
		if err := cl.ConfigureEgress(cmd.Context(), guest.EgressGuestConfig{
			Mode:            policy.Mode,
			ProxyHost:       host,
			ProxyPort:       sb.EgressPort,
			CACertPEM:       caPEM,
			PlaceholderKeys: keys,
		}); err != nil {
			recordEvent(store, name, "egress", "failed", err.Error())
			return err
		}
	}

	sb.EgressMode = policy.Mode
	sb.EgressStatus = "running"
	sb.EgressCAFingerprint = st.CAFingerprint
	sb.EgressPolicyHash = egressPolicyHash(policy)
	if e = store.UpdateSandbox(*sb); e != nil {
		return e
	}
	recordEvent(store, name, "egress", "ok", fmt.Sprintf("mode=%s policy=%s", sb.EgressMode, sb.EgressPolicyHash))
	printStyled(cmd, styleSuccess, "Configured %s egress for %s (proxy %s)\n", sb.EgressMode, name, proxyURL)
	return nil
}

func writePublicYAML(v any) (string, error) {
	f, e := os.CreateTemp("", "kaas-egress-public-*.yml")
	if e != nil {
		return "", e
	}
	p := f.Name()
	_ = os.Chmod(p, 0600)
	e = yaml.NewEncoder(f).Encode(v)
	_ = f.Close()
	if e != nil {
		_ = os.Remove(p)
	}
	return p, e
}

func resolveName(cmd *cobra.Command, args []string) (string, error) {
	store, _, e := openStore(cmd)
	if e != nil {
		return "", e
	}
	defer store.Close()
	return resolveSandboxName(cmd, store, args)
}

func newEgressConfigureCmd() *cobra.Command {
	return &cobra.Command{Use: "configure [name]", Short: "Start/reload proxy and configure guest trust and topology", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		n, e := resolveName(cmd, args)
		if e != nil {
			return e
		}
		return configureEgress(cmd, n)
	}}
}

func newEgressReloadCmd() *cobra.Command {
	return &cobra.Command{Use: "reload [name]", Short: "Reload delegated values over the private control socket", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		store, app, e := openStore(cmd)
		if e != nil {
			return e
		}
		defer store.Close()
		n, e := resolveSandboxName(cmd, store, args)
		if e != nil {
			return e
		}
		sb, e := loadSandbox(store, n)
		if e != nil {
			return e
		}
		c, adopted, err := ensureContract(cmd.Context(), app, n, contract.NewStoreRepository(store))
		if err != nil {
			return err
		}
		if adopted {
			printContractAdoption(cmd, n, c)
		}
		app.Config.RepoRoot = sb.RepoPath
		policy := contract.EgressToConfig(c.Egress)
		creds, e := referencedCredentials(app, n, policy)
		if e != nil {
			return e
		}
		resp, err := daemon.Call(app.Config.DaemonRuntime.Root, daemon.Request{
			Action:      "egress_reload",
			Sandbox:     n,
			Policy:      policy,
			Credentials: creds,
		})
		if err != nil {
			return err
		}
		recordEvent(store, n, "egress_reload", "ok", "delegated credentials reloaded")
		if jsonlEnabled(cmd) {
			emitJSONL("egress_status", map[string]any{"status": resp.Egress})
			return nil
		}
		printStyled(cmd, styleSuccess, "Reloaded delegated credentials for %s\n", n)
		return nil
	}}
}

func newEgressStatusCmd() *cobra.Command {
	return &cobra.Command{Use: "status [name]", Short: "Show redacted egress runtime status", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		store, app, e := openStore(cmd)
		if e != nil {
			return e
		}
		defer store.Close()
		n, e := resolveSandboxName(cmd, store, args)
		if e != nil {
			return e
		}
		sb, e := loadSandbox(store, n)
		if e != nil {
			return e
		}
		var st eruntime.Status
		if resp, err := daemon.Call(app.Config.DaemonRuntime.Root, daemon.Request{Action: "egress_status", Sandbox: n}); err == nil && resp.Egress != nil {
			st = eruntime.Status{Running: resp.Egress.Running, PID: resp.PID, Listen: resp.Egress.Listen, CAFingerprint: resp.Egress.CAFingerprint}
		} else if legacy, lerr := eruntime.Call(app.Config.EgressRuntime.Root, n, eruntime.Request{Action: "status"}); lerr == nil {
			st = legacy
		} else if err != nil {
			st.Error = err.Error()
		}
		if jsonlEnabled(cmd) {
			emitJSONL("egress_status", map[string]any{"sandbox": n, "configured": sb, "runtime": st})
			return nil
		}
		writeKV(commandOutput(cmd), []kvPair{
			{Key: "SANDBOX", Value: n},
			{Key: "MODE", Value: sb.EgressMode},
			{Key: "RUNNING", Value: fmt.Sprintf("%t", st.Running)},
			{Key: "LISTEN", Value: st.Listen},
			{Key: "CA FINGERPRINT", Value: st.CAFingerprint},
		})
		return nil
	}}
}

func newEgressVerifyCmd() *cobra.Command {
	return &cobra.Command{Use: "verify [name]", Short: "Adversarially verify proxy-only bypass resistance", Args: cobra.MaximumNArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		store, app, e := openStore(cmd)
		if e != nil {
			return e
		}
		defer store.Close()
		n, e := resolveSandboxName(cmd, store, args)
		if e != nil {
			return e
		}
		sb, e := loadSandbox(store, n)
		if e != nil {
			return e
		}
		if sb.EgressMode != "proxy_only" {
			return fmt.Errorf("sandbox %s is not configured for proxy_only", n)
		}
		cl, err := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(*sb))
		if err != nil {
			recordEvent(store, n, "egress_verify", "failed", err.Error())
			return err
		}
		defer cl.Close()
		if err := cl.VerifyEgress(cmd.Context(), app.Config.EgressRuntime.GuestHost, sb.EgressPort); err != nil {
			recordEvent(store, n, "egress_verify", "failed", err.Error())
			return fmt.Errorf("proxy_only bypass verification failed: %w", err)
		}
		recordEvent(store, n, "egress_verify", "ok", "direct IP, DNS TCP/UDP, raw TCP, clean environment denied")
		printStyled(cmd, styleSuccess, "Verified unprivileged proxy-only boundary for %s\n", n)
		return nil
	}}
}
