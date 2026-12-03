package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

const (
	launchdLabel = "dev.kaas.daemon"
	systemdUnit  = "kaas-daemon.service"
)

// ServiceFilePath returns the user service definition path for the current OS.
func ServiceFilePath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "LaunchAgents", launchdLabel+".plist"), nil
	case "linux":
		return filepath.Join(home, ".config", "systemd", "user", systemdUnit), nil
	default:
		return "", fmt.Errorf("service installation unsupported on %s", runtime.GOOS)
	}
}

// InstallService writes and activates a user-level launchd or systemd service
// so `kaas daemon` starts automatically at login.
func InstallService(exe, statePath, logPath string) (string, error) {
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return "", err
		}
	}
	path, err := ServiceFilePath()
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		plist := renderLaunchdPlist(exe, statePath, logPath)
		if err := os.WriteFile(path, []byte(plist), 0o644); err != nil {
			return "", err
		}
		_ = exec.Command("launchctl", "unload", path).Run()
		if out, err := exec.Command("launchctl", "load", "-w", path).CombinedOutput(); err != nil {
			return path, fmt.Errorf("launchctl load: %v (%s)", err, string(out))
		}
		return path, nil
	case "linux":
		unit := renderSystemdUnit(exe, statePath)
		if err := os.WriteFile(path, []byte(unit), 0o644); err != nil {
			return "", err
		}
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		if out, err := exec.Command("systemctl", "--user", "enable", "--now", systemdUnit).CombinedOutput(); err != nil {
			return path, fmt.Errorf("systemctl enable: %v (%s)", err, string(out))
		}
		return path, nil
	default:
		return "", fmt.Errorf("service installation unsupported on %s", runtime.GOOS)
	}
}

// UninstallService stops and removes the user-level daemon service file.
func UninstallService() (string, error) {
	path, err := ServiceFilePath()
	if err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("launchctl", "unload", "-w", path).Run()
	case "linux":
		_ = exec.Command("systemctl", "--user", "disable", "--now", systemdUnit).Run()
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return path, err
	}
	return path, nil
}

func renderLaunchdPlist(exe, statePath, logPath string) string {
	args := fmt.Sprintf("    <string>%s</string>\n    <string>daemon</string>\n    <string>serve</string>\n", exe)
	if statePath != "" {
		args += fmt.Sprintf("    <string>--state</string>\n    <string>%s</string>\n", statePath)
	}
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
%s  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>StandardOutPath</key>
  <string>%s</string>
  <key>StandardErrorPath</key>
  <string>%s</string>
</dict>
</plist>
`, launchdLabel, args, logPath, logPath)
}

func renderSystemdUnit(exe, statePath string) string {
	execStart := exe + " daemon serve"
	if statePath != "" {
		execStart += " --state " + statePath
	}
	return fmt.Sprintf(`[Unit]
Description=KaaS Unified Host Daemon (egress, ingress, auto-stop, UI)
After=network.target

[Service]
ExecStart=%s
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
`, execStart)
}
