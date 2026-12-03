package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/ansible"
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
	"github.com/spf13/cobra"
)

// phaseLog tees a readiness phase's output into
// <paths.logs_dir>/<sandbox>/<phase>.log so the UI and `kaas logs` can inspect
// why a phase failed without re-running it.
type phaseLog struct {
	file *os.File
}

// openPhaseLogWriters creates a phase log file and returns teed stdout/stderr writers.
func openPhaseLogWriters(app *App, sandbox, phase string, stdout, stderr io.Writer) (io.Writer, io.Writer, *phaseLog) {
	if app == nil || app.Config == nil || app.Config.Paths.LogsDir == "" {
		return stdout, stderr, &phaseLog{}
	}
	path := PhaseLogPath(app.Config.Paths.LogsDir, sandbox, phase)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return stdout, stderr, &phaseLog{}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return stdout, stderr, &phaseLog{}
	}
	fmt.Fprintf(f, "# kaas %s %s · %s\n", phase, sandbox, time.Now().UTC().Format(time.RFC3339))
	return io.MultiWriter(stdout, f), io.MultiWriter(stderr, f), &phaseLog{file: f}
}

// attachPhaseLog points an Ansible runner's streams at the terminal and log file.
func attachPhaseLog(app *App, runner *ansible.Runner, sandbox, phase string) *phaseLog {
	out, errW, pl := openPhaseLogWriters(app, sandbox, phase, runner.Stdout, runner.Stderr)
	runner.Stdout = out
	runner.Stderr = errW
	return pl
}

func (p *phaseLog) Close() {
	if p != nil && p.file != nil {
		_ = p.file.Close()
	}
}

// PhaseLogPath is shared with the UI so both sides agree on the layout.
func PhaseLogPath(logsDir, sandbox, phase string) string {
	return filepath.Join(logsDir, sandbox, phase+".log")
}

// runPreStopHook executes scripts/kaas-prestop in the primary workspace
// directory over native Go SSH when present. Failure is recorded, never fatal.
func runPreStopHook(cmd *cobra.Command, store *state.Store, sb state.Sandbox) {
	dir := strings.TrimSpace(sb.WorkspaceDirectory)
	if dir == "" || sb.ObservedState != state.ObservedRunning {
		return
	}
	cl, err := guest.Dial(cmd.Context(), guest.EndpointFromSandbox(sb))
	if err != nil {
		return
	}
	defer cl.Close()

	script := dir + "/scripts/kaas-prestop"
	exists, err := cl.FileExists(cmd.Context(), script)
	if err != nil || !exists {
		return
	}
	var tail strings.Builder
	printStyled(cmd, styleInfo, "Running scripts/kaas-prestop on %s\n", sb.Name)
	_, err = cl.Run(cmd.Context(), "./scripts/kaas-prestop", guest.RunOpts{
		Cwd:     dir,
		Stdout:  commandOutput(cmd),
		Stderr:  io.MultiWriter(os.Stderr, &tail),
		Timeout: 2 * time.Minute,
	})
	if err != nil {
		detail := strings.TrimSpace(lastLine(tail.String()))
		if detail == "" {
			detail = err.Error()
		}
		recordEvent(store, sb.Name, "prestop", "failed", detail)
		printStyled(cmd, styleWarn, "pre-stop hook failed (%s); stopping anyway\n", detail)
		return
	}
	recordEvent(store, sb.Name, "prestop", "ok", "")
}

func lastLine(s string) string {
	sc := bufio.NewScanner(strings.NewReader(s))
	last := ""
	for sc.Scan() {
		if t := strings.TrimSpace(sc.Text()); t != "" {
			last = t
		}
	}
	return last
}

// confirmPrompt asks a y/N question on the terminal.
func confirmPrompt(cmd *cobra.Command, question string) bool {
	fmt.Fprint(commandOutput(cmd), question)
	answer, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && len(answer) == 0 {
		return false
	}
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "y" || answer == "yes"
}
