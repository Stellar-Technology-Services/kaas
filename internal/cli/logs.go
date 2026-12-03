package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"
)

func newLogsCmd() *cobra.Command {
	var lines int
	cmd := &cobra.Command{
		Use:   "logs [name] [phase]",
		Short: "Show phase logs for a sandbox (provision, agents, setup, pubkey)",
		Args:  cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, app, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()

			var name, phase string
			switch len(args) {
			case 0:
				name, err = resolveSandboxName(cmd, store, nil)
			case 1:
				if _, getErr := store.GetSandbox(args[0]); getErr == nil {
					name = args[0]
				} else {
					phase = args[0]
					name, err = resolveSandboxName(cmd, store, nil)
				}
			case 2:
				name, phase = args[0], args[1]
			}
			if err != nil {
				return err
			}
			dir := filepath.Join(app.Config.Paths.LogsDir, name)
			if phase == "" {
				entries, err := os.ReadDir(dir)
				if err != nil {
					if os.IsNotExist(err) {
						printStyled(cmd, styleInfo, "No phase logs recorded for %s yet\n", name)
						return nil
					}
					return err
				}
				var phases []string
				for _, e := range entries {
					if !e.IsDir() && strings.HasSuffix(e.Name(), ".log") {
						phases = append(phases, strings.TrimSuffix(e.Name(), ".log"))
					}
				}
				sort.Strings(phases)
				if jsonlEnabled(cmd) {
					emitJSONL("logs", map[string]any{"sandbox": name, "phases": phases})
					return nil
				}
				if len(phases) == 0 {
					printStyled(cmd, styleInfo, "No phase logs recorded for %s yet\n", name)
					return nil
				}
				for _, p := range phases {
					printMessage(cmd, "  %s  (kaas logs %s %s)\n", p, name, p)
				}
				return nil
			}
			path := filepath.Join(dir, filepath.Base(phase)+".log")
			data, err := os.ReadFile(path)
			if err != nil {
				return fmt.Errorf("read %s log for %s: %w", phase, name, err)
			}
			allLines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
			if lines > 0 && len(allLines) > lines {
				allLines = allLines[len(allLines)-lines:]
			}
			if jsonlEnabled(cmd) {
				emitJSONL("log", map[string]any{"sandbox": name, "phase": phase, "lines": allLines})
				return nil
			}
			fmt.Fprintln(commandOutput(cmd), strings.Join(allLines, "\n"))
			return nil
		},
	}
	cmd.Flags().IntVarP(&lines, "lines", "n", 100, "number of trailing lines to print (0 = all)")
	return cmd
}
