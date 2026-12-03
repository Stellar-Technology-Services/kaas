package cli

import (
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"github.com/spf13/cobra"
)

func newPingCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ping [name]",
		Short: "Confirm SSH connectivity to a sandbox",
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
			sb, err := loadSandbox(store, name)
			if err != nil {
				return err
			}

			cl, err := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(*sb))
			if err != nil {
				recordEvent(store, name, "ping", "failed", err.Error())
				return err
			}
			defer cl.Close()
			if err := cl.Ping(cmd.Context()); err != nil {
				recordEvent(store, name, "ping", "failed", err.Error())
				return err
			}
			recordEvent(store, name, "ping", "ok", "")
			if jsonlEnabled(cmd) {
				emitJSONL("ping", map[string]any{"sandbox": name, "ok": true})
				return nil
			}
			printStyled(cmd, styleSuccess, "Pong from %s (%s:%d)\n", name, sb.SSHHost, sb.SSHPort)
			return nil
		},
	}
}
