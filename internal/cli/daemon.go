package cli

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/Stellar-Technology-Services/kaas/internal/daemon"
	"github.com/spf13/cobra"
)

func daemonOptions(app *App) (daemon.Options, error) {
	if app == nil || app.Config == nil {
		return daemon.Options{}, fmt.Errorf("app not initialized")
	}
	exe, _ := os.Executable()
	return daemon.Options{
		Root:           app.Config.DaemonRuntime.Root,
		StatePath:      app.Config.State.Path,
		LogsDir:        app.Config.Paths.LogsDir,
		EgressRoot:     app.Config.EgressRuntime.Root,
		IngressRuntime: app.Config.IngressRuntime,
		UIRuntime:      app.Config.UIRuntime,
		Defaults:       app.Config.Defaults,
		Executable:     exe,
	}, nil
}

// ensureDaemonRunning starts the unified host daemon in the background if it
// is not already running, so egress proxies, ingress forwards, and auto-stop
// deadlines work transparently without manual daemon management.
func ensureDaemonRunning(app *App) error {
	opts, err := daemonOptions(app)
	if err != nil {
		return err
	}
	return daemon.EnsureRunning(opts)
}

func newDaemonCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the unified host daemon (egress, ingress, auto-stop, and web UI)",
		Long: `One lightweight background process owns all host-side runtime concerns:
  - Multi-sandbox delegated HTTP(S) egress proxies (credentials in memory only)
  - Loopback HTTP ingress (*.kaas.test), DNS stub, and auto-reconnecting SSH forwards
  - Auto-stop deadline enforcement (even when the browser UI is never opened)
  - Embedded local web dashboard (http://127.0.0.1:18181)

The daemon auto-starts on demand when you run kaas up/start/extend/services/egress.
Use 'kaas daemon install' to register a user login service (launchd / systemd).`,
	}
	cmd.AddCommand(
		newDaemonStartCmd(),
		newDaemonStopCmd(),
		newDaemonStatusCmd(),
		newDaemonServeCmd(),
		newDaemonInstallCmd(),
		newDaemonUninstallCmd(),
	)
	return cmd
}

func newDaemonServeCmd() *cobra.Command {
	var noUI bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the unified host daemon in the foreground",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := daemonOptions(AppFrom(cmd))
			if err != nil {
				return err
			}
			opts.NoUI = noUI
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			printStyled(cmd, styleInfo, "KaaS daemon running (socket %s, UI http://%s)\n", daemon.Socket(opts.Root), opts.UIRuntime.Listen)
			return daemon.Serve(ctx, opts)
		},
	}
	cmd.Flags().BoolVar(&noUI, "no-ui", false, "disable the embedded web dashboard")
	return cmd
}

func newDaemonStartCmd() *cobra.Command {
	var noUI bool
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start the unified host daemon in the background",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := daemonOptions(AppFrom(cmd))
			if err != nil {
				return err
			}
			opts.NoUI = noUI
			if err := daemon.StartDaemon(opts); err != nil {
				return err
			}
			st, _ := daemon.Call(opts.Root, daemon.Request{Action: "status"})
			if jsonlEnabled(cmd) {
				emitJSONL("daemon", map[string]any{"action": "start", "status": st})
				return nil
			}
			printStyled(cmd, styleSuccess, "Started KaaS daemon (pid %d)\n", st.PID)
			if st.UIListen != "" {
				printMessage(cmd, "  UI:      http://%s/\n", st.UIListen)
			}
			if st.IngressListen != "" {
				printMessage(cmd, "  Ingress: http://%s/ (*.%s)\n", st.IngressListen, st.Domain)
			}
			printMessage(cmd, "  Log:     %s\n", daemon.LogFile(opts.Root))
			return nil
		},
	}
	cmd.Flags().BoolVar(&noUI, "no-ui", false, "disable the embedded web dashboard")
	return cmd
}

func newDaemonStopCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the unified host daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := daemonOptions(AppFrom(cmd))
			if err != nil {
				return err
			}
			if err := daemon.StopDaemon(opts.Root); err != nil {
				return err
			}
			if jsonlEnabled(cmd) {
				emitJSONL("daemon", map[string]any{"action": "stop", "ok": true})
				return nil
			}
			printStyled(cmd, styleSuccess, "Stopped KaaS daemon\n")
			return nil
		},
	}
}

func newDaemonStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show unified daemon, ingress, egress, and UI status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := daemonOptions(AppFrom(cmd))
			if err != nil {
				return err
			}
			st, callErr := daemon.Call(opts.Root, daemon.Request{Action: "status"})
			running := callErr == nil && st.OK
			if jsonlEnabled(cmd) {
				emitJSONL("daemon_status", map[string]any{"running": running, "status": st, "error": errString(callErr)})
				return nil
			}
			pairs := []kvPair{
				{Key: "RUNNING", Value: fmt.Sprintf("%t", running)},
				{Key: "PID", Value: fmt.Sprintf("%d", st.PID)},
				{Key: "SOCKET", Value: daemon.Socket(opts.Root)},
				{Key: "UI", Value: emptyDash(st.UIListen)},
				{Key: "INGRESS", Value: emptyDash(st.IngressListen)},
				{Key: "DNS", Value: emptyDash(st.DNSListen)},
				{Key: "ROUTES", Value: fmt.Sprintf("%d", st.IngressRoutes)},
				{Key: "EGRESS PROXIES", Value: fmt.Sprintf("%d", len(st.EgressProxies))},
			}
			writeKV(commandOutput(cmd), pairs)
			return nil
		},
	}
}

func newDaemonInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Install and start a user login service (launchd on macOS, systemd --user on Linux)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			opts, err := daemonOptions(AppFrom(cmd))
			if err != nil {
				return err
			}
			path, err := daemon.InstallService(opts.Executable, opts.StatePath, daemon.LogFile(opts.Root))
			if err != nil {
				return err
			}
			if jsonlEnabled(cmd) {
				emitJSONL("daemon_service", map[string]any{"action": "install", "path": path})
				return nil
			}
			printStyled(cmd, styleSuccess, "Installed KaaS daemon service: %s\n", path)
			return nil
		},
	}
}

func newDaemonUninstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Stop and remove the user login service",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			path, err := daemon.UninstallService()
			if err != nil {
				return err
			}
			if jsonlEnabled(cmd) {
				emitJSONL("daemon_service", map[string]any{"action": "uninstall", "path": path})
				return nil
			}
			printStyled(cmd, styleSuccess, "Removed KaaS daemon service: %s\n", path)
			return nil
		},
	}
}
