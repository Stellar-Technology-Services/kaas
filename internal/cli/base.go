package cli

import (
	"errors"
	"fmt"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/sandbox/lifecycle"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"github.com/spf13/cobra"
)

// BaseTemplateName is the default golden base template auto-cloned by `kaas up`
// when present, cutting fresh sandbox creation from minutes to seconds.
const BaseTemplateName = "kaas-base"

func newBaseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "base",
		Short: "Build and manage the default golden base template (fast sandboxes)",
		Long: `A golden base template (` + BaseTemplateName + `) is a stopped Ubuntu VM pre-loaded
with toolchains and coding agents. Once built, every 'kaas up <name>' clones it
automatically via copy-on-write and skips base provisioning (pass --no-base to opt out).`,
	}
	cmd.AddCommand(newBaseBuildCmd(), newBaseStatusCmd(), newBaseRmCmd())
	return cmd
}

func newBaseBuildCmd() *cobra.Command {
	var opts createOpts
	var size string
	var rebuild bool
	cmd := &cobra.Command{
		Use:   "build",
		Short: "Create and provision the golden " + BaseTemplateName + " template",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, app, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			if err := applySize(app.Config, size, &opts); err != nil {
				return err
			}
			if existing, err := store.GetSandbox(BaseTemplateName); err == nil {
				if !rebuild {
					printStyled(cmd, styleInfo, "Base template %s already exists (%d/%d/%d, created %s). Pass --rebuild to recreate.\n",
						BaseTemplateName, existing.CPUs, existing.MemoryGiB, existing.DiskGiB, existing.CreatedAt.Local().Format("2006-01-02 15:04"))
					return nil
				}
				svc := newLifecycleService(store, app)
				if err := svc.Destroy(cmd.Context(), lifecycle.DestroyInput{Name: BaseTemplateName}); err != nil {
					return fmt.Errorf("remove existing base template: %w", err)
				}
			} else if !errors.Is(err, state.ErrNotFound) {
				return err
			}
			_ = store.Close()

			if err := runCreate(cmd.Context(), cmd, BaseTemplateName, opts); err != nil {
				return err
			}
			if err := runProvision(cmd, BaseTemplateName, false); err != nil {
				return err
			}
			if err := runAgents(cmd, BaseTemplateName); err != nil {
				return fmt.Errorf("install coding agents on base: %w", err)
			}

			store2, app2, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store2.Close()
			svc := newLifecycleService(store2, app2)
			if err := svc.Stop(cmd.Context(), BaseTemplateName); err != nil {
				return fmt.Errorf("stop base template: %w", err)
			}
			sb, err := store2.GetSandbox(BaseTemplateName)
			if err != nil {
				return err
			}
			sb.Role = state.RoleTemplate
			sb.DesiredState = state.DesiredStopped
			sb.AutoStopTTL, sb.AutoStopAt = 0, nil
			if err := store2.UpdateSandbox(*sb); err != nil {
				return err
			}
			recordEvent(store2, BaseTemplateName, "base", "ok", "golden base template built")
			printStyled(cmd, styleSuccess, "Built base template %s; future 'kaas up' commands will clone it automatically\n", BaseTemplateName)
			return nil
		},
	}
	cmd.Flags().StringVar(&size, "size", "", "resource preset for base disk")
	cmd.Flags().IntVar(&opts.CPUs, "cpus", 0, "vCPUs")
	cmd.Flags().IntVar(&opts.Memory, "memory", 0, "memory GiB")
	cmd.Flags().IntVar(&opts.Disk, "disk", 0, "disk GiB")
	cmd.Flags().BoolVar(&rebuild, "rebuild", false, "destroy and recreate an existing base template")
	return cmd
}

func newBaseStatusCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Check whether the golden base template exists",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, _, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			sb, err := store.GetSandbox(BaseTemplateName)
			if errors.Is(err, state.ErrNotFound) {
				if jsonlEnabled(cmd) {
					emitJSONL("base", map[string]any{"exists": false, "name": BaseTemplateName})
					return nil
				}
				printStyled(cmd, styleInfo, "No base template yet. Build one with: kaas base build\n")
				return nil
			}
			if err != nil {
				return err
			}
			if jsonlEnabled(cmd) {
				emitJSONL("base", map[string]any{
					"exists": true, "name": sb.Name, "observed": sb.ObservedState,
					"cpus": sb.CPUs, "memory_gib": sb.MemoryGiB, "disk_gib": sb.DiskGiB,
					"created_at": sb.CreatedAt.Format(time.RFC3339),
				})
				return nil
			}
			writeKV(commandOutput(cmd), []kvPair{
				{Key: "TEMPLATE", Value: sb.Name},
				{Key: "OBSERVED", Value: sb.ObservedState},
				{Key: "RESOURCES", Value: fmt.Sprintf("%d CPU / %d GiB RAM / %d GiB disk", sb.CPUs, sb.MemoryGiB, sb.DiskGiB)},
				{Key: "CREATED", Value: sb.CreatedAt.Local().Format("2006-01-02 15:04")},
			})
			return nil
		},
	}
}

func newBaseRmCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:     "rm",
		Aliases: []string{"remove", "delete"},
		Short:   "Delete the golden base template",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			store, app, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			if _, err := store.GetSandbox(BaseTemplateName); errors.Is(err, state.ErrNotFound) {
				printStyled(cmd, styleInfo, "Base template %s does not exist\n", BaseTemplateName)
				return nil
			}
			if !yes && !jsonlEnabled(cmd) {
				if !confirmPrompt(cmd, fmt.Sprintf("Remove base template %q and delete its disk? [y/N] ", BaseTemplateName)) {
					printStyled(cmd, styleWarn, "Cancelled\n")
					return nil
				}
			}
			svc := newLifecycleService(store, app)
			if err := svc.Destroy(cmd.Context(), lifecycle.DestroyInput{Name: BaseTemplateName}); err != nil {
				return err
			}
			printStyled(cmd, styleSuccess, "Removed base template %s\n", BaseTemplateName)
			return nil
		},
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "skip confirmation")
	return cmd
}
