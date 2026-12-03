package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

var agentHarnesses = map[string]string{
	"pi":          "pi -p %s",
	"omp":         "omp -p %s",
	"claude":      "claude -p %s",
	"codex":       "codex exec %s",
	"prime-agent": "prime-agent -p %s",
}

func newAgentCmd() *cobra.Command {
	var (
		harness string
		cwd     string
		detach  bool
		timeout time.Duration
	)
	cmd := &cobra.Command{
		Use:   "agent <sandbox> [flags] -- <prompt...>",
		Short: "Send a coding-agent prompt to a sandbox (pi, omp, claude, codex, prime-agent)",
		Long: `Run a coding-agent turn inside a sandbox guest directly from the CLI.

Examples:
  kaas agent my-app -- "Add unit tests for the billing module"
  kaas agent my-app --harness claude --detach -- "Refactor auth middleware"
  kaas agent my-app "Fix failing lint checks"`,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			store, _, err := openStore(cmd)
			if err != nil {
				return err
			}
			defer store.Close()
			sb, err := loadSandbox(store, args[0])
			if err != nil {
				return err
			}
			tmpl, ok := agentHarnesses[strings.ToLower(strings.TrimSpace(harness))]
			if !ok {
				return fmt.Errorf("unknown harness %q (supported: pi, omp, claude, codex, prime-agent)", harness)
			}
			var promptParts []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				promptParts = args[dash:]
			} else {
				promptParts = args[1:]
			}
			prompt := strings.TrimSpace(strings.Join(promptParts, " "))
			if prompt == "" {
				return fmt.Errorf("prompt is required")
			}
			command := fmt.Sprintf(tmpl, shellQuote(prompt))
			if detach {
				return execDetach(cmd, store, *sb, cwd, command)
			}
			return execSync(cmd, store, *sb, cwd, command, timeout)
		},
	}
	cmd.Flags().StringVar(&harness, "harness", "pi", "coding agent CLI: pi, omp, claude, codex, prime-agent")
	cmd.Flags().StringVar(&cwd, "cwd", "", "guest working directory (default: workspace directory)")
	cmd.Flags().BoolVar(&detach, "detach", false, "run in background and print command id")
	cmd.Flags().DurationVar(&timeout, "timeout", 0, "kill synchronous run after this duration (default: none)")
	return cmd
}
