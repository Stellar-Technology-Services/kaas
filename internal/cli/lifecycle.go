package cli

import (
	"os/exec"

	"github.com/Stellar-Technology-Services/kaas/internal/lima"
	"github.com/Stellar-Technology-Services/kaas/internal/sandbox/lifecycle"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
)

// newLifecycleService builds a lifecycle.Service for CLI commands.
// Provider selection honors config.Provider:
//   - "lima"   → direct limactl provider (no Colima required)
//   - "colima" → Colima provider
//   - "auto"   → Colima if installed (preserves existing Colima VMs), else direct Lima
func newLifecycleService(store *state.Store, app *App) *lifecycle.Service {
	portBase := 6022
	egressRoot := ""
	daemonRoot := ""
	providerMode := "auto"
	if app != nil && app.Config != nil {
		if app.Config.Defaults.SSHPortBase > 0 {
			portBase = app.Config.Defaults.SSHPortBase
		}
		egressRoot = app.Config.EgressRuntime.Root
		daemonRoot = app.Config.DaemonRuntime.Root
		if app.Config.Provider != "" {
			providerMode = app.Config.Provider
		}
	}
	return lifecycle.NewService(lifecycle.Deps{
		Provider: selectProvider(providerMode, app),
		Store:    store,
		Events:   lifecycle.StoreEvents{Store: store},
		Egress:   lifecycle.RuntimeEgress{Root: egressRoot, DaemonRoot: daemonRoot},
		Ports:    lifecycle.NewStorePortAllocator(store),
		PortBase: portBase,
	})
}

func selectProvider(mode string, app *App) lifecycle.Provider {
	switch mode {
	case "lima":
		return lifecycle.NewLimaProvider(newLimaClient(app))
	case "colima":
		return lifecycle.NewColimaProvider(newColimaClient(app))
	default: // "auto"
		if _, err := exec.LookPath("colima"); err == nil {
			return lifecycle.NewColimaProvider(newColimaClient(app))
		}
		if _, err := exec.LookPath("limactl"); err == nil {
			return lifecycle.NewLimaProvider(newLimaClient(app))
		}
		return lifecycle.NewLimaProvider(newLimaClient(app))
	}
}

func newLimaClient(app *App) *lima.Client {
	client := lima.New()
	if app != nil && app.Flags.JSONL {
		client.Stdout = commandOutputFromApp(app)
		client.Stderr = commandOutputFromApp(app)
	}
	return client
}
