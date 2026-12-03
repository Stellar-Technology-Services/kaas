package provision

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Stellar-Technology-Services/kaas/internal/config"
	"github.com/Stellar-Technology-Services/kaas/internal/guest"
	"golang.org/x/crypto/ssh"
)

func startFakeGuestSSH(t *testing.T, handler func(cmd, stdin string) (string, int)) (guest.Endpoint, *[]string, *sync.Mutex) {
	t.Helper()
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(keyPEM), 0o600); err != nil {
		t.Fatal(err)
	}
	clientSigner, _ := ssh.NewSignerFromKey(clientPriv)
	clientPub := clientSigner.PublicKey().Marshal()

	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, _ := ssh.NewSignerFromKey(hostPriv)

	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(pub.Marshal(), clientPub) {
				return &ssh.Permissions{}, nil
			}
			return nil, os.ErrPermission
		},
	}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var cmds []string

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								_ = req.Reply(true, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &p)
							_ = req.Reply(true, nil)
							var inBuf bytes.Buffer
							if strings.Contains(p.Command, "cat >") {
								_, _ = inBuf.ReadFrom(ch)
							}
							mu.Lock()
							cmds = append(cmds, p.Command)
							mu.Unlock()
							out, code := handler(p.Command, inBuf.String())
							if out != "" {
								_, _ = ch.Write([]byte(out))
							}
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{Status: uint32(code)}))
							return
						}
					}()
				}
			}(raw)
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	return guest.Endpoint{Host: "127.0.0.1", Port: addr.Port, User: "tester", IdentityFile: keyPath}, &cmds, &mu
}

func TestRenderMiseConfigSorted(t *testing.T) {
	got := RenderMiseConfig(map[string]string{
		"node": "22",
		"go":   "1.24",
		"uv":   "latest",
	})
	want := "# Managed by kaas provision — edit provision.tools in ~/.kaas/kaas.yaml.\n[tools]\n\"go\" = \"1.24\"\n\"node\" = \"22\"\n\"uv\" = \"latest\"\n"
	if got != want {
		t.Fatalf("RenderMiseConfig:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestEngineCheckOnlyAndApplyConvergence(t *testing.T) {
	bunInstalled := false
	tmuxSum := sha256Hex([]byte("set -g mouse on\n"))

	ep, cmds, mu := startFakeGuestSSH(t, func(cmd, _ string) (string, int) {
		switch {
		case strings.Contains(cmd, "dpkg-query"):
			return "git=install ok installed\n", 0
		case strings.Contains(cmd, "apt-get install"):
			return "", 0
		case strings.Contains(cmd, "sha256sum"):
			if strings.Contains(cmd, ".tmux.conf") {
				return tmuxSum + " 644\n", 0
			}
			return "MISSING\n", 0
		case strings.Contains(cmd, "command -v bun"):
			if bunInstalled {
				return "", 0
			}
			return "", 1
		case strings.Contains(cmd, "install-bun"):
			bunInstalled = true
			return "", 0
		default:
			return "", 0
		}
	})

	cl, err := guest.Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	steps := []Step{
		&AptStep{Packages: []string{"git", "redis-tools"}},
		&FileStep{Path: "~/.tmux.conf", Content: []byte("set -g mouse on\n"), Mode: 0o644},
		&CommandStep{Label: "install bun", CheckCmd: "command -v bun", RunCmd: "install-bun"},
	}

	// 1. Dry-run (CheckOnly) must NOT execute any Apply commands.
	sum, err := Run(context.Background(), cl, steps, RunOptions{CheckOnly: true})
	if err != nil {
		t.Fatalf("CheckOnly run failed: %v", err)
	}
	if sum.OK != 1 || sum.WouldChange != 2 || sum.Changed != 0 {
		t.Fatalf("unexpected dry-run summary: %+v", sum)
	}
	mu.Lock()
	for _, c := range *cmds {
		if strings.Contains(c, "apt-get install") || strings.Contains(c, "install-bun") {
			t.Fatalf("CheckOnly mutated guest with: %s", c)
		}
	}
	mu.Unlock()

	// 2. Apply mode converges only the 2 drifted steps and skips the OK file step.
	sum2, err := Run(context.Background(), cl, steps, RunOptions{CheckOnly: false})
	if err != nil {
		t.Fatalf("Apply run failed: %v", err)
	}
	if sum2.OK != 1 || sum2.Changed != 2 || sum2.Failed != 0 {
		t.Fatalf("unexpected apply summary: %+v", sum2)
	}
	if !bunInstalled {
		t.Fatal("expected bun step to have applied")
	}
}

func TestBuildToolchainPlanIncludesOptInDevbox(t *testing.T) {
	cfg := config.BuiltIn().Provision
	noDevbox := BuildToolchainPlan(cfg)
	for _, s := range noDevbox {
		if s.Name() == "nix + devbox runtime" {
			t.Fatal("devbox should be opt-in when provision.devbox=false")
		}
	}
	cfg.Devbox = true
	cfg.Steps = []config.ProvisionStep{{Name: "custom", Check: "true", Run: "echo hi"}}
	withDevbox := BuildToolchainPlan(cfg)
	foundDevbox, foundCustom := false, false
	for _, s := range withDevbox {
		if s.Name() == "nix + devbox runtime" {
			foundDevbox = true
		}
		if s.Name() == "custom" {
			foundCustom = true
		}
	}
	if !foundDevbox || !foundCustom {
		t.Fatalf("expected devbox and custom step in plan; devbox=%v custom=%v", foundDevbox, foundCustom)
	}
}

func TestConvergeWorkspaceEnvDetectsMiseAndDevbox(t *testing.T) {
	ep, cmds, mu := startFakeGuestSSH(t, func(cmd, _ string) (string, int) {
		switch {
		case strings.Contains(cmd, "test -f") && strings.Contains(cmd, "mise.toml"):
			return "", 0
		case strings.Contains(cmd, "test -f") && strings.Contains(cmd, "devbox.json"):
			return "", 0
		case strings.Contains(cmd, "test -f"):
			return "", 1
		default:
			return "", 0
		}
	})

	cl, err := guest.Dial(context.Background(), ep)
	if err != nil {
		t.Fatal(err)
	}
	defer cl.Close()

	res, err := ConvergeWorkspaceEnv(context.Background(), cl, "~/workspace/payments", nil, nil)
	if err != nil {
		t.Fatalf("ConvergeWorkspaceEnv failed: %v", err)
	}
	if !res.MiseDetected || res.MiseFile != "mise.toml" || !res.DevboxDetected {
		t.Fatalf("unexpected workspace env result: %+v", res)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawMise, sawDevbox, sawHook bool
	for _, c := range *cmds {
		if strings.Contains(c, "mise trust --yes") && strings.Contains(c, "mise install -y") {
			sawMise = true
		}
		if strings.Contains(c, "devbox install") {
			sawDevbox = true
		}
		if strings.Contains(c, "kaas-devbox-workspace.sh") {
			sawHook = true
		}
	}
	if !sawMise || !sawDevbox || !sawHook {
		t.Fatalf("expected mise=%v devbox=%v hook=%v in %v", sawMise, sawDevbox, sawHook, *cmds)
	}
}
