package lifecycle

import (
	"context"
	"errors"
	"os"

	"github.com/Stellar-Technology-Services/kaas/internal/daemon"
	eruntime "github.com/Stellar-Technology-Services/kaas/internal/egress/runtime"
)

// RuntimeEgress adapts the unified host daemon (and legacy per-sandbox egress
// runtime directory) to EgressCoordinator.
type RuntimeEgress struct {
	Root       string
	DaemonRoot string
}

func (e RuntimeEgress) Stop(_ context.Context, name string) error {
	if name == "" {
		return nil
	}
	if e.DaemonRoot != "" && daemon.Running(e.DaemonRoot) {
		if _, err := daemon.Call(e.DaemonRoot, daemon.Request{Action: "egress_stop", Sandbox: name}); err != nil {
			return err
		}
	}
	// Legacy fallback: stop any standalone per-sandbox egress process.
	if e.Root == "" {
		return nil
	}
	if _, err := os.Stat(eruntime.Dir(e.Root, name)); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if _, statErr := os.Stat(eruntime.Socket(e.Root, name)); errors.Is(statErr, os.ErrNotExist) {
		return nil
	}
	_, err := eruntime.Call(e.Root, name, eruntime.Request{Action: "stop"})
	return err
}

func (e RuntimeEgress) Restore(context.Context, string) error {
	return nil
}

func (e RuntimeEgress) RemoveRuntime(_ context.Context, name string) error {
	if name == "" {
		return nil
	}
	if e.DaemonRoot != "" && daemon.Running(e.DaemonRoot) {
		_, _ = daemon.Call(e.DaemonRoot, daemon.Request{Action: "egress_remove", Sandbox: name})
	}
	if e.Root == "" {
		return nil
	}
	return os.RemoveAll(eruntime.Dir(e.Root, name))
}
