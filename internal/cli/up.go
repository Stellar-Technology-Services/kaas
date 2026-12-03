package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/ansible"
	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"github.com/Stellar-Technology-Services/kaas/internal/provision"
	"github.com/Stellar-Technology-Services/kaas/internal/sandbox/contract"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"github.com/spf13/cobra"
)

func newUpCmd() *cobra.Command {
	var opts upOpts
	cmd := &cobra.Command{
		Use:   "up [name]",
		Short: "Create sandbox VM and prepare toolchains, credentials, and workspace",
		Long: `Create and prepare a sandbox in one command.

Inside a Git repository, [name] may be omitted: KaaS infers the sandbox name
from the repository directory and auto-detects the origin remote and branch
when no kaas.yaml is present.

If a golden base template (kaas-base) exists and --from is not set, KaaS clones
it automatically to skip slow toolchain/agent installation (pass --no-base to opt out).`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := AppFrom(cmd)
			if app == nil || app.Config == nil {
				return fmt.Errorf("app not initialized")
			}

			var name string
			if len(args) == 1 {
				name = args[0]
			} else {
				cwd, _ := os.Getwd()
				inferredName, inferredRepo, inferredBranch, ok := inferGitSandbox(cwd)
				if !ok {
					return fmt.Errorf("sandbox name is required outside a Git repository (usage: kaas up <name>)")
				}
				name = inferredName
				if opts.Repo == "" && len(app.Config.Workspace.Sources) == 0 && inferredRepo != "" {
					opts.Repo = inferredRepo
					if opts.Branch == "" {
						opts.Branch = inferredBranch
					}
					printStyled(cmd, styleInfo, "Inferred sandbox %s from Git repo (%s @ %s)\n", name, opts.Repo, opts.Branch)
				}
			}

			// Ergonomics presets resolve before the contract is persisted so the
			// sandbox records exactly what the user asked for.
			if err := applySize(app.Config, opts.Size, &opts.createOpts); err != nil {
				return err
			}
			if err := applyRepo(app.Config, opts.Repo, opts.Branch); err != nil {
				return err
			}
			var availSecrets map[string]string
			if strings.EqualFold(strings.TrimSpace(opts.Trust), TrustUntrusted) {
				availSecrets, _ = resolveHostSecrets(app, name, "")
			}
			if err := applyTrustWithSecrets(app.Config, opts.Trust, availSecrets); err != nil {
				return err
			}

			if app.Config.Provisioner == "ansible" {
				if err := installGalaxyCollections(cmd.Context(), cmd, app); err != nil {
					if store, openErr := state.Open(app.Config.State.Path); openErr == nil {
						recordEvent(store, name, "dependencies", "failed", err.Error())
						_ = store.Close()
					}
					return fmt.Errorf("dependencies phase: %w", err)
				}
				if store, openErr := state.Open(app.Config.State.Path); openErr == nil {
					recordEvent(store, name, "dependencies", "ok", "Ansible Galaxy collections installed")
					_ = store.Close()
				}
			}

			// Auto-use golden kaas-base template if present and --from/--no-base unset.
			fromTemplate := opts.From
			if fromTemplate == "" && !opts.NoBase && name != BaseTemplateName {
				if st, openErr := state.Open(app.Config.State.Path); openErr == nil {
					if _, existsErr := st.GetSandbox(name); existsErr != nil {
						if base, baseErr := st.GetSandbox(BaseTemplateName); baseErr == nil && base.IsTemplate() {
							fromTemplate = BaseTemplateName
							printStyled(cmd, styleInfo, "Using golden base template %s (pass --no-base to provision from scratch)\n", BaseTemplateName)
						}
					}
					_ = st.Close()
				}
			}

			if fromTemplate != "" {
				// Template deploy: the cloned disk already carries toolchains and
				// agents, so only the per-sandbox phases run.
				if err := deployFromTemplate(cmd.Context(), cmd, fromTemplate, name, opts.createOpts); err != nil {
					return err
				}
			} else {
				if err := runCreate(cmd.Context(), cmd, name, opts.createOpts); err != nil {
					return err
				}
				if err := runProvision(cmd, name, false); err != nil {
					return err
				}
				if err := runAgents(cmd, name); err != nil {
					return fmt.Errorf("install coding agents: %w", err)
				}
			}

			// Decide credential mode from the persisted contract (sole authority).
			egressMode := app.Config.Egress.Mode
			if st, openErr := state.Open(app.Config.State.Path); openErr == nil {
				if c, getErr := contract.NewStoreRepository(st).Get(cmd.Context(), name); getErr == nil {
					egressMode = c.Egress.Mode
				}
				_ = st.Close()
			}
			if egressMode == "" || egressMode == "open" {
				if err := newSecretsDeployCmd().RunE(cmd, []string{name}); err != nil {
					return fmt.Errorf("deploy secrets: %w", err)
				}
			} else {
				// Delegated mode must never route resolved values through guest files.
				if err := configureEgress(cmd, name); err != nil {
					return fmt.Errorf("configure delegated egress: %w", err)
				}
			}
			if err := runWorkspaceSetup(cmd, name); err != nil {
				return fmt.Errorf("project setup: %w", err)
			}
			store, err := state.Open(app.Config.State.Path)
			if err != nil {
				return err
			}
			defer store.Close()
			if _, err := syncSandboxServices(cmd, store, app, name); err != nil {
				return fmt.Errorf("sync services: %w", err)
			}
			if err := armAutoStop(store, name, opts.AutoStop, app.Config.Defaults.AutoStop, cmd.Flags().Changed("auto-stop")); err != nil {
				return err
			}
			if sb, err := store.GetSandbox(name); err == nil && sb.AutoStopAt != nil {
				_ = ensureDaemonRunning(app)
			}
			printAutoStop(cmd, store, name)
			return printPublishedURLs(cmd, store, app, name)
		},
	}
	cmd.Flags().StringVar(&opts.Size, "size", "", "resource preset: default, small, large (see defaults.sizes)")
	cmd.Flags().IntVar(&opts.CPUs, "cpus", 0, "vCPUs (overrides --size and config)")
	cmd.Flags().IntVar(&opts.Memory, "memory", 0, "memory GiB (overrides --size and config)")
	cmd.Flags().IntVar(&opts.Disk, "disk", 0, "disk GiB (overrides --size and config)")
	cmd.Flags().StringVar(&opts.Repo, "repo", "", "git repository to clone as the primary workspace source (no kaas.yaml needed)")
	cmd.Flags().StringVar(&opts.Branch, "branch", "", "branch for --repo")
	cmd.Flags().StringVar(&opts.Trust, "trust", "", "credential model: trusted (deploy secrets) or untrusted (proxy_only, no guest secrets)")
	cmd.Flags().StringVar(&opts.From, "from", "", "clone this template's disk instead of provisioning (see kaas template)")
	cmd.Flags().StringVar(&opts.AutoStop, "auto-stop", "", "stop automatically this long after each start, e.g. 1h, 2d, or never (default: defaults.auto_stop)")
	cmd.Flags().BoolVar(&opts.NoBase, "no-base", false, "provision from scratch even if the kaas-base template exists")
	return cmd
}

// printAutoStop tells the operator when the sandbox will stop, if ever.
func printAutoStop(cmd *cobra.Command, store *state.Store, name string) {
	sb, err := store.GetSandbox(name)
	if err != nil || sb.AutoStopAt == nil {
		return
	}
	if jsonlEnabled(cmd) {
		emitJSONL("auto_stop", map[string]any{"sandbox": name, "auto_stop_at": sb.AutoStopAt.Format(time.RFC3339), "auto_stop_ttl_seconds": sb.AutoStopTTL})
		return
	}
	printStyled(cmd, styleInfo, "Auto-stop at %s (in %s); kaas extend %s --for <duration> to change\n", sb.AutoStopAt.Local().Format("15:04"), time.Until(*sb.AutoStopAt).Round(time.Minute), name)
}

func newSetupCmd() *cobra.Command {
	return &cobra.Command{
		Use: "setup [name]", Short: "Run the repository's standard scripts/kaas-setup contract", Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, app, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			name, err := resolveSandboxName(cmd, store, args)
			if err != nil {
				return err
			}
			if c, adopted, err := ensureContract(cmd.Context(), app, name, contract.NewStoreRepository(store)); err != nil {
				return err
			} else if adopted {
				printContractAdoption(cmd, name, c)
			}
			return runWorkspaceSetup(cmd, name)
		},
	}
}

func runWorkspaceSetup(cmd *cobra.Command, name string) error {
	app := AppFrom(cmd)
	if app == nil || app.Config == nil {
		return fmt.Errorf("app not initialized")
	}
	store, err := state.Open(app.Config.State.Path)
	if err != nil {
		return err
	}
	defer store.Close()
	sb, err := loadSandbox(store, name)
	if err != nil {
		return err
	}
	ws := app.Config.Workspace
	setupScript := contract.DefaultSetupScript
	// Prefer persisted contract workspace when present (resume authority).
	if row, getErr := contract.NewStoreRepository(store).Get(cmd.Context(), name); getErr == nil {
		row.Normalize()
		ws = contract.WorkspaceToConfig(row.Workspace)
		if row.Workspace.Setup.Script != "" {
			setupScript = row.Workspace.Setup.Script
		}
	}
	sources := ws.Sources
	if len(sources) == 0 {
		recordEvent(store, name, "checkout", "skipped", "no workspace configured")
		recordEvent(store, name, "environment", "skipped", "no workspace configured")
		recordEvent(store, name, "setup", "skipped", "no workspace configured")
		printStyled(cmd, styleInfo, "No workspace.sources configured; skipping checkout and setup on %s\n", name)
		return nil
	}
	primary := sources[0]
	if sb.RepoPath != "" {
		app.Config.RepoRoot = sb.RepoPath
	}
	// Keep managed workspace identity with the sandbox so list/inspect remain
	// meaningful outside the original project directory (primary source only).
	sb.ConfigSource = app.Config.ConfigPath
	sb.WorkspaceRepository = primary.Repository
	sb.WorkspaceBranch = primary.Branch
	sb.WorkspaceDirectory = primary.Directory
	if err := store.UpdateSandbox(*sb); err != nil {
		return err
	}

	cl, err := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(*sb))
	if err != nil {
		return err
	}
	defer cl.Close()

	stdout, stderr, setupLog := openPhaseLogWriters(app, name, "setup", commandOutput(cmd), os.Stderr)
	defer setupLog.Close()
	forwardAgent := ws.GitAuth == "agent"
	app.Log.Info("running workspace setup", "name", name, "sources", len(sources), "script", setupScript, "git_auth", ws.GitAuth)

	checkedOut := 0
	for i, src := range sources {
		if strings.TrimSpace(src.Repository) == "" {
			recordEvent(store, name, "checkout", "skipped", fmt.Sprintf("sources[%d]: no repository", i))
			continue
		}
		if err := cl.Checkout(cmd.Context(), src, forwardAgent, stdout, stderr); err != nil {
			sb.SetupStatus = "failed"
			_ = store.UpdateSandbox(*sb)
			recordEvent(store, name, "checkout", "failed", fmt.Sprintf("%s: %v", src.Directory, err))
			recordEvent(store, name, "setup", "failed", "checkout failed")
			return fmt.Errorf("checkout phase (%s): %w", src.Directory, err)
		}
		checkedOut++
		recordEvent(store, name, "checkout", "ok", fmt.Sprintf("%s cloned or updated", src.Directory))
	}
	if checkedOut == 0 {
		recordEvent(store, name, "checkout", "skipped", "no workspace.sources repository configured")
	}

	// First-class workspace environment files: auto-converge mise.toml/.tool-versions
	// and opt-in devbox.json before Varlock validation and scripts/kaas-setup.
	wsEnv, envErr := provision.ConvergeWorkspaceEnv(cmd.Context(), cl, primary.Directory, stdout, stderr)
	if envErr != nil {
		sb.SetupStatus = "failed"
		_ = store.UpdateSandbox(*sb)
		recordEvent(store, name, "workspace_env", "failed", envErr.Error())
		recordEvent(store, name, "setup", "failed", "workspace environment convergence failed")
		return fmt.Errorf("workspace environment phase: %w", envErr)
	}
	if wsEnv.MiseDetected {
		recordEvent(store, name, "mise", "ok", wsEnv.MiseFile)
		printStyled(cmd, styleSuccess, "Converged workspace %s on %s\n", wsEnv.MiseFile, name)
	}
	if wsEnv.DevboxDetected {
		recordEvent(store, name, "devbox", "ok", "devbox.json")
		printStyled(cmd, styleSuccess, "Converged workspace devbox.json on %s\n", name)
	}

	if schema := ws.Varlock.Schema; schema != "" {
		validate := ws.Varlock.ValidateCommand
		if validate == "" {
			validate = "varlock load --agent --summary-stderr"
		}
		command := "test -f " + remotePath(schema) + " && " + validate
		if _, err := cl.Run(cmd.Context(), command, guest.RunOpts{Cwd: primary.Directory, Stdout: stdout, Stderr: stderr, Timeout: 2 * time.Minute}); err != nil {
			sb.SetupStatus = "failed"
			_ = store.UpdateSandbox(*sb)
			recordEvent(store, name, "environment", "failed", err.Error())
			recordEvent(store, name, "setup", "failed", "Varlock environment validation failed")
			return fmt.Errorf("environment validation phase: %w", err)
		}
		recordEvent(store, name, "environment", "ok", "Varlock schema validated")
	} else {
		recordEvent(store, name, "environment", "skipped", "no workspace.varlock.schema configured")
	}
	setupPath := primary.Directory + "/" + setupScript
	if exists, err := cl.FileExists(cmd.Context(), setupPath); err != nil {
		recordEvent(store, name, "setup", "failed", err.Error())
		return fmt.Errorf("locate standard setup script: %w", err)
	} else if !exists {
		recordEvent(store, name, "setup", "skipped", setupScript+" not found")
		return nil
	}
	setupRun := `for f in "$HOME"/.profile.d/*.sh; do [ -r "$f" ] && . "$f"; done; ./` + setupScript
	if _, err := cl.Run(cmd.Context(), "bash -lc "+shellQuote(setupRun), guest.RunOpts{
		Cwd:          primary.Directory,
		Stdout:       stdout,
		Stderr:       stderr,
		ForwardAgent: forwardAgent,
		Timeout:      20 * time.Minute,
	}); err != nil {
		sb.SetupStatus = "failed"
		_ = store.UpdateSandbox(*sb)
		recordEvent(store, name, "setup", "failed", err.Error())
		return fmt.Errorf("setup phase: %w", err)
	}

	if sb.WorkspaceDirectory != "" {
		if commit, err := cl.WorkspaceCommit(cmd.Context(), sb.WorkspaceDirectory); err == nil {
			sb.WorkspaceCommit = commit
		}
	}
	now := time.Now().UTC()
	sb.SetupStatus, sb.SetupCompletedAt = "ok", &now
	if err := store.UpdateSandbox(*sb); err != nil {
		return err
	}
	recordEvent(store, name, "setup", "ok", "")
	printStyled(cmd, styleSuccess, "Completed workspace setup on %s\n", name)
	return nil
}

func checkoutWorkspaceSource(cmd *cobra.Command, runner *ansible.Runner, sb state.Sandbox, src config.WorkspaceSource) error {
	repository := strings.TrimSpace(src.Repository)
	directory := strings.TrimSpace(src.Directory)
	branch := strings.TrimSpace(src.Branch)
	if repository == "" || directory == "" {
		return fmt.Errorf("repository and directory are required")
	}
	checkout := "if [ -d " + remotePath(directory+"/.git") + " ]; then git -C " + remotePath(directory) + " fetch origin"
	if branch != "" {
		checkout += " " + shellQuote(branch) + " && git -C " + remotePath(directory) + " checkout " + shellQuote(branch) + " && git -C " + remotePath(directory) + " pull --ff-only origin " + shellQuote(branch)
	}
	checkout += "; else mkdir -p " + remotePath(filepath.Dir(directory)) + " && git clone"
	if branch != "" {
		checkout += " --branch " + shellQuote(branch)
	}
	checkout += " " + shellQuote(repository) + " " + remotePath(directory) + "; fi"
	return runner.RunShell(cmd.Context(), sb, checkout)
}

func shellQuote(value string) string { return guest.ShellQuote(value) }

// remotePath preserves the conventional ~/ prefix for expansion in the guest.
func remotePath(value string) string { return guest.RemotePath(value) }

func workspaceFileExists(cmd *cobra.Command, sb state.Sandbox, path string) (bool, error) {
	user, host, key := sandboxSSH(sb)
	sshCmd := exec.Command("ssh", "-i", key, "-p", fmt.Sprint(sb.SSHPort), "-o", "IdentitiesOnly=yes", "-o", "StrictHostKeyChecking=accept-new", fmt.Sprintf("%s@%s", user, host), "test -f "+remotePath(path))
	err := sshCmd.Run()
	if err == nil {
		return true, nil
	}
	if exit, ok := err.(*exec.ExitError); ok && exit.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func newProvisionCmd() *cobra.Command {
	var check bool
	cmd := &cobra.Command{
		Use:   "provision [name]",
		Short: "Install packages and language toolchains on a sandbox",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, _, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			name, err := resolveSandboxName(cmd, store, args)
			if err != nil {
				return err
			}
			return runProvision(cmd, name, check)
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "dry-run: inspect what would change without modifying the VM")
	return cmd
}

func runProvision(cmd *cobra.Command, name string, check bool) error {
	store, app, err := openStore(cmd)
	if err != nil {
		return err
	}
	defer store.Close()

	sb, err := loadSandbox(store, name)
	if err != nil {
		return err
	}
	if sb.RepoPath != "" {
		app.Config.RepoRoot = sb.RepoPath
	}

	app.Log.Info("provisioning sandbox", "name", name, "check", check, "provisioner", app.Config.Provisioner)
	if app.Config.Provisioner == "ansible" {
		if err := ansible.Preflight(false); err != nil {
			return err
		}
		runner := newRunner(app)
		provisionLog := attachPhaseLog(app, runner, name, "provision")
		defer provisionLog.Close()
		err = runner.RunPlaybook(cmd.Context(), ansible.PlaybookOpts{
			Playbook: app.Config.Ansible.Playbooks.Setup,
			Sandbox:  *sb,
			Check:    check,
		})
		if err != nil {
			recordEvent(store, name, "provision", "failed", err.Error())
			return err
		}
		if !check {
			now := time.Now().UTC()
			sb.LastProvisionedAt = &now
			sb.DesiredState = state.DesiredRunning
			sb.ObservedState = state.ObservedRunning
			_ = store.UpdateSandbox(*sb)
			recordEvent(store, name, "provision", "ok", "ansible")
		}
		printStyled(cmd, styleSuccess, "Provisioned sandbox %s\n", name)
		return nil
	}

	// Default: built-in declarative Go Step Engine + mise (+ opt-in devbox).
	cl, dialErr := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(*sb))
	if dialErr != nil {
		recordEvent(store, name, "provision", "failed", dialErr.Error())
		return dialErr
	}
	defer cl.Close()

	stdout, stderr, pl := openPhaseLogWriters(app, name, "provision", commandOutput(cmd), os.Stderr)
	defer pl.Close()

	steps := provision.BuildToolchainPlan(app.Config.Provision)
	sum, runErr := provision.Run(cmd.Context(), cl, steps, provision.RunOptions{
		CheckOnly: check,
		Stdout:    stdout,
		Stderr:    stderr,
		OnStep: func(res provision.StepResult) {
			if jsonlEnabled(cmd) {
				emitJSONL("provision_step", map[string]any{
					"sandbox": name, "step": res.Name, "status": res.Status,
					"detail": res.Detail, "duration_ms": res.DurationMs, "error": res.Error,
				})
			}
		},
	})
	if !jsonlEnabled(cmd) {
		renderProvisionSummary(cmd, sum)
	}
	if runErr != nil {
		action := "provision"
		if check {
			action = "check"
		}
		recordEvent(store, name, action, "failed", runErr.Error())
		return runErr
	}
	if check {
		detail := fmt.Sprintf("ok=%d would_change=%d", sum.OK, sum.WouldChange)
		recordEvent(store, name, "check", "ok", detail)
		if sum.WouldChange == 0 {
			printStyled(cmd, styleSuccess, "Check passed for %s: all %d step(s) converged\n", name, sum.OK)
		} else {
			printStyled(cmd, styleWarn, "Check for %s: %d ok, %d would change (run kaas provision %s to apply)\n", name, sum.OK, sum.WouldChange, name)
		}
		return nil
	}

	now := time.Now().UTC()
	sb.LastProvisionedAt = &now
	sb.DesiredState = state.DesiredRunning
	sb.ObservedState = state.ObservedRunning
	_ = store.UpdateSandbox(*sb)
	recordEvent(store, name, "provision", "ok", fmt.Sprintf("native ok=%d changed=%d", sum.OK, sum.Changed))
	printStyled(cmd, styleSuccess, "Provisioned %s (%d ok, %d changed)\n", name, sum.OK, sum.Changed)
	return nil
}

func renderProvisionSummary(cmd *cobra.Command, sum provision.Summary) {
	rows := make([][]string, 0, len(sum.Results))
	for _, r := range sum.Results {
		rows = append(rows, []string{
			r.Name,
			strings.ToUpper(string(r.Status)),
			r.Detail,
			fmt.Sprintf("%dms", r.DurationMs),
		})
	}
	if len(rows) > 0 {
		writeTable(commandOutput(cmd), []string{"STEP", "STATUS", "DETAIL", "DURATION"}, rows, tableOpts{StatusCols: []int{1}})
	}
}
