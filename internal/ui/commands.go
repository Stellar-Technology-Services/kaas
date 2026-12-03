package ui

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"github.com/Stellar-Technology-Services/kaas/internal/state"
)

// CommandDTO is one detached guest command as the detail page shows it.
type CommandDTO struct {
	ID        string
	Command   string
	Cwd       string
	PID       int
	Status    string
	Running   bool
	ExitCode  string
	StartedAt time.Time
	Tail      []string
}

// harnesses map the prompt form's selector onto the installed agent CLIs.
// Each is invoked in prompt mode (-p) so a turn runs without a TTY.
var harnesses = map[string]string{
	"pi":          "pi -p %s",
	"omp":         "omp -p %s",
	"claude":      "claude -p %s",
	"codex":       "codex exec %s",
	"prime-agent": "prime-agent -p %s",
}

var harnessOrder = []string{"pi", "omp", "claude", "codex", "prime-agent"}

func toCommandDTO(c state.Command) CommandDTO {
	dto := CommandDTO{ID: c.ID, Command: c.Command, Cwd: c.Cwd, PID: c.PID, Status: c.Status, Running: c.Running(), StartedAt: c.StartedAt}
	if c.ExitCode != nil {
		dto.ExitCode = fmt.Sprint(*c.ExitCode)
	}
	return dto
}

// commandDTOs lists a sandbox's commands and, for running ones, queries the
// guest directly over native Go SSH (one shared connection per poll, zero CLI
// subprocess forks). r may be nil when no refresh is wanted.
func (s *Server) commandDTOs(r *http.Request, sb state.Sandbox, refresh bool) []CommandDTO {
	list, err := s.store.ListCommands(sb.Name, 12)
	if err != nil {
		return nil
	}
	var cl *guest.Client
	if refresh && r != nil && sb.ObservedState == state.ObservedRunning {
		for _, c := range list {
			if c.Running() && c.PID > 0 {
				cl, _ = guest.Dial(r.Context(), guest.EndpointFromSandbox(sb))
				break
			}
		}
		if cl != nil {
			defer cl.Close()
		}
	}
	out := make([]CommandDTO, 0, len(list))
	for _, c := range list {
		dto := toCommandDTO(c)
		if cl != nil && c.Running() && c.PID > 0 {
			if res, err := cl.ExecStatus(r.Context(), c.ID, c.PID, 20); err == nil {
				now := time.Now().UTC()
				switch res.State {
				case "exited":
					if c.Status != state.CmdKilled {
						c.Status = state.CmdExited
					}
					c.ExitCode, c.EndedAt = res.ExitCode, &now
					_ = s.store.UpdateCommand(c)
				case "lost":
					c.Status, c.EndedAt = state.CmdLost, &now
					_ = s.store.UpdateCommand(c)
				}
				dto = toCommandDTO(c)
				dto.Tail = res.Tail
			}
		}
		out = append(out, dto)
	}
	return out
}

func (s *Server) handlePartialCommands(w http.ResponseWriter, r *http.Request) {
	sb, err := s.store.GetSandbox(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	dto := toSandboxDTO(*sb, nil, nil)
	s.renderPartial(w, "partial_commands", pageData{Sandbox: &dto, Commands: s.commandDTOs(r, *sb, true)})
}

// handleRunCommand detaches a shell command in the guest directly via Go SSH.
func (s *Server) handleRunCommand(w http.ResponseWriter, r *http.Request) {
	sb, err := s.store.GetSandbox(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if sb.ObservedState != state.ObservedRunning {
		http.Error(w, "sandbox is not running", http.StatusConflict)
		return
	}
	command := strings.TrimSpace(r.FormValue("command"))
	if command == "" {
		http.Error(w, "command is required", http.StatusBadRequest)
		return
	}
	s.detachAndRedirect(w, r, *sb, strings.TrimSpace(r.FormValue("cwd")), command)
}

// handlePrompt wraps a prompt in the chosen harness's prompt mode and detaches it.
func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	sb, err := s.store.GetSandbox(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if sb.ObservedState != state.ObservedRunning {
		http.Error(w, "sandbox is not running", http.StatusConflict)
		return
	}
	tmpl, ok := harnesses[strings.TrimSpace(r.FormValue("harness"))]
	if !ok {
		http.Error(w, "unknown harness", http.StatusBadRequest)
		return
	}
	prompt := strings.TrimSpace(r.FormValue("prompt"))
	if prompt == "" {
		http.Error(w, "prompt is required", http.StatusBadRequest)
		return
	}
	s.detachAndRedirect(w, r, *sb, "", fmt.Sprintf(tmpl, shellQuote(prompt)))
}

func (s *Server) detachAndRedirect(w http.ResponseWriter, r *http.Request, sb state.Sandbox, cwd, command string) {
	if strings.TrimSpace(cwd) == "" {
		if sb.WorkspaceDirectory != "" {
			cwd = sb.WorkspaceDirectory
		} else {
			cwd = "~"
		}
	}
	cl, err := guest.Dial(r.Context(), guest.EndpointFromSandbox(sb))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer cl.Close()
	var b [4]byte
	_, _ = rand.Read(b[:])
	id := hex.EncodeToString(b[:])
	pid, err := cl.ExecDetach(r.Context(), id, cwd, command)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	row := state.Command{ID: id, Sandbox: sb.Name, Command: command, Cwd: cwd, PID: pid, StartedAt: time.Now().UTC()}
	if err := s.store.CreateCommand(row); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/sandboxes/"+sb.Name+"#commands", http.StatusSeeOther)
}

func (s *Server) handleKillCommand(w http.ResponseWriter, r *http.Request) {
	sb, err := s.store.GetSandbox(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	row, err := s.store.GetCommand(r.PathValue("id"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if row.Running() {
		now := time.Now().UTC()
		if sb.ObservedState == state.ObservedRunning && row.PID > 0 {
			cl, err := guest.Dial(r.Context(), guest.EndpointFromSandbox(*sb))
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer cl.Close()
			if err := cl.ExecKill(r.Context(), row.PID); err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			row.Status, row.EndedAt = state.CmdKilled, &now
		} else {
			row.Status, row.EndedAt = state.CmdLost, &now
		}
		_ = s.store.UpdateCommand(*row)
	}
	http.Redirect(w, r, "/sandboxes/"+sb.Name+"#commands", http.StatusSeeOther)
}

// ProcessDTO is one row of guest `ps`.
type ProcessDTO struct {
	PID      int
	CPU      string
	MemoryMB int
	User     string
	Elapsed  string
	Command  string
}

func (s *Server) handlePartialProcesses(w http.ResponseWriter, r *http.Request) {
	sb, err := s.store.GetSandbox(r.PathValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	data := pageData{Sandbox: &SandboxDTO{Name: sb.Name}}
	if sb.ObservedState != state.ObservedRunning {
		data.Error = "sandbox is not running"
		s.renderPartial(w, "partial_processes", data)
		return
	}
	cl, err := guest.Dial(r.Context(), guest.EndpointFromSandbox(*sb))
	if err != nil {
		data.Error = err.Error()
		s.renderPartial(w, "partial_processes", data)
		return
	}
	defer cl.Close()
	_, rows, err := cl.Ps(r.Context())
	if err != nil {
		data.Error = err.Error()
	}
	for _, row := range rows {
		data.Processes = append(data.Processes, ProcessDTO{
			PID:      row.PID,
			CPU:      fmt.Sprintf("%.1f", row.CPUPercent),
			MemoryMB: row.MemoryMB,
			User:     row.User,
			Elapsed:  row.Elapsed,
			Command:  row.Command,
		})
	}
	s.renderPartial(w, "partial_processes", data)
}

// Credentials is the "can this sandbox authenticate?" chip (boat fails fast
// with provider_not_configured; we show the fix command instead).
type Credentials struct {
	Label string // deployed, delegated, none, failed
	Class string
	Fix   string // exact command to run, "" when nothing to do
}

func credentialsFor(sb state.Sandbox, events []state.Event) Credentials {
	if sb.EgressMode != "" && sb.EgressMode != "open" {
		if sb.EgressStatus == "running" {
			return Credentials{Label: "delegated (" + sb.EgressMode + ")", Class: "ok"}
		}
		return Credentials{Label: "delegated · proxy down", Class: "warn", Fix: "kaas egress configure " + sb.Name}
	}
	for _, ev := range events { // newest first
		if ev.Action != "secrets" {
			continue
		}
		switch ev.Status {
		case "ok":
			return Credentials{Label: "deployed", Class: "ok"}
		case "skipped":
			return Credentials{Label: "none", Class: "warn", Fix: "kaas secrets set <KEY> && kaas secrets deploy " + sb.Name}
		case "failed":
			return Credentials{Label: "deploy failed", Class: "bad", Fix: "kaas secrets deploy " + sb.Name}
		}
	}
	return Credentials{Label: "none", Class: "warn", Fix: "kaas secrets deploy " + sb.Name}
}

// probeHostPort reports whether anything accepts TCP on the allocated host
// port — the SSH forward is up and the guest listener answers.
func probeHostPort(port int) bool {
	if port <= 0 {
		return false
	}
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 300*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// systemdUnit is the always-on snippet boat recommends: an enabled unit comes
// back after stop/start, a dev server started by hand does not.
func systemdUnit(sb state.Sandbox, svc ServiceDTO) string {
	user := sb.SSHUser
	if user == "" {
		user = "$USER"
	}
	dir := sb.WorkspaceDirectory
	if dir == "" {
		dir = "/home/" + user
	}
	return fmt.Sprintf(`# /etc/systemd/system/%[1]s.service — then: sudo systemctl daemon-reload && sudo systemctl enable --now %[1]s
[Unit]
Description=%[1]s (kaas %[2]s)
After=network.target

[Service]
User=%[3]s
WorkingDirectory=%[4]s
# Replace with the real start command; it must listen on 0.0.0.0:%[5]d (or 127.0.0.1:%[5]d).
ExecStart=/bin/bash -lc 'exec npm run start -- --port %[5]d'
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
`, svc.Service, sb.Name, user, dir, svc.GuestPort)
}
