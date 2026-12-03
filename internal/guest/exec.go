package guest

import (
	"bufio"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

const RunsDir = "$HOME/.kaas-runs"

// LogPath returns the guest-side log path for a detached command id.
func LogPath(id string) string { return RunsDir + "/" + id + ".log" }

// DetachScript returns the remote shell command that launches command in its
// own session, logs to ~/.kaas-runs/<id>.log, records exit code, and prints pid.
func DetachScript(id, cwd, command string) string {
	wrapped := command + "; echo $? > " + RunsDir + "/" + id + ".exit"
	return "mkdir -p " + RunsDir + " && cd " + RemotePath(cwd) +
		" && nohup setsid bash -lc " + ShellQuote(wrapped) +
		" > " + LogPath(id) + " 2>&1 < /dev/null & echo $!"
}

// StatusScript returns the remote script that prints status ("exit <code>",
// "running", or "lost"), "---", and the last tail lines of the log.
func StatusScript(id string, pid, tail int) string {
	return "if [ -f " + RunsDir + "/" + id + ".exit ]; then echo \"exit $(cat " + RunsDir + "/" + id + ".exit)\"; " +
		"elif kill -0 " + strconv.Itoa(pid) + " 2>/dev/null; then echo running; else echo lost; fi; " +
		"echo ---; tail -n " + strconv.Itoa(tail) + " " + LogPath(id) + " 2>/dev/null"
}

// ExecDetach starts a background command in the guest and returns its PID.
func (c *Client) ExecDetach(ctx context.Context, id, cwd, command string) (int, error) {
	out, err := c.Output(ctx, DetachScript(id, cwd, command), RunOpts{Timeout: 30 * time.Second})
	if err != nil {
		return 0, fmt.Errorf("start detached command: %w", err)
	}
	pidStr := lastLine(out)
	pid, err := strconv.Atoi(strings.TrimSpace(pidStr))
	if err != nil {
		return 0, fmt.Errorf("start detached command: could not read pid from %q", strings.TrimSpace(out))
	}
	return pid, nil
}

// ExecStatusResult holds live guest status for a detached command.
type ExecStatusResult struct {
	State    string // "running" | "exited" | "lost"
	ExitCode *int
	Tail     []string
}

// ExecStatus queries the live state and log tail of a detached command.
func (c *Client) ExecStatus(ctx context.Context, id string, pid, tail int) (ExecStatusResult, error) {
	out, err := c.Output(ctx, StatusScript(id, pid, tail), RunOpts{Timeout: 20 * time.Second})
	if err != nil {
		return ExecStatusResult{}, err
	}
	head, rest, _ := strings.Cut(out, "---\n")
	head = strings.TrimSpace(head)
	res := ExecStatusResult{Tail: splitLines(rest)}
	switch {
	case strings.HasPrefix(head, "exit "):
		code, _ := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(head, "exit ")))
		res.State = "exited"
		res.ExitCode = &code
	case head == "running":
		res.State = "running"
	default:
		res.State = "lost"
	}
	return res, nil
}

// ExecKill sends SIGTERM to the detached command's process group, then SIGKILL after 5s.
func (c *Client) ExecKill(ctx context.Context, pid int) error {
	pg := strconv.Itoa(pid)
	remote := "kill -TERM -- -" + pg + " 2>/dev/null || kill -TERM " + pg + " 2>/dev/null; " +
		"for i in 1 2 3 4 5; do kill -0 " + pg + " 2>/dev/null || break; sleep 1; done; " +
		"kill -KILL -- -" + pg + " 2>/dev/null; kill -KILL " + pg + " 2>/dev/null; true"
	_, err := c.Output(ctx, remote, RunOpts{Timeout: 30 * time.Second})
	return err
}

// ProcessRow is one row parsed from `ps`.
type ProcessRow struct {
	PID        int     `json:"pid"`
	CPUPercent float64 `json:"cpu_percent"`
	MemoryMB   int     `json:"memory_mb"`
	User       string  `json:"user"`
	Elapsed    string  `json:"elapsed"`
	Command    string  `json:"command"`
}

// Ps returns raw `ps` output and parsed process rows for the busiest guest processes.
func (c *Client) Ps(ctx context.Context) (string, []ProcessRow, error) {
	out, err := c.Output(ctx, "ps -eo pid,pcpu,rss,user,etime,args --sort=-pcpu | head -n 16", RunOpts{Timeout: 20 * time.Second})
	if err != nil {
		return "", nil, err
	}
	return out, ParsePs(out), nil
}

// ParsePs turns `ps -eo pid,pcpu,rss,user,etime,args` output into rows.
func ParsePs(out string) []ProcessRow {
	var rows []ProcessRow
	sc := bufio.NewScanner(strings.NewReader(out))
	first := true
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		pid, _ := strconv.Atoi(fields[0])
		cpu, _ := strconv.ParseFloat(fields[1], 64)
		rss, _ := strconv.Atoi(fields[2])
		rows = append(rows, ProcessRow{
			PID:        pid,
			CPUPercent: cpu,
			MemoryMB:   rss / 1024,
			User:       fields[3],
			Elapsed:    fields[4],
			Command:    strings.Join(fields[5:], " "),
		})
	}
	return rows
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) == 0 {
		return ""
	}
	return lines[len(lines)-1]
}

func splitLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
