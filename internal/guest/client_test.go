package guest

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

	"golang.org/x/crypto/ssh"
)

type recordedExec struct {
	cmd   string
	stdin string
}

// startTestSSHServer starts an in-process Go SSH server that records executed
// commands and stdin, returning its host/port, client key path, and cleanup.
func startTestSSHServer(t *testing.T, handler func(cmd, stdin string) (stdout string, exit int)) (Endpoint, *[]recordedExec, *sync.Mutex) {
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
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPubBytes := clientSigner.PublicKey().Marshal()

	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}

	serverCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, pub ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(pub.Marshal(), clientPubBytes) {
				return &ssh.Permissions{}, nil
			}
			return nil, os.ErrPermission
		},
	}
	serverCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var mu sync.Mutex
	var recorded []recordedExec

	go func() {
		for {
			raw, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, chans, reqs, err := ssh.NewServerConn(c, serverCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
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
							var payload struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &payload)
							_ = req.Reply(true, nil)
							var inBuf bytes.Buffer
							if strings.Contains(payload.Command, "cat >") {
								_, _ = inBuf.ReadFrom(ch)
							}
							mu.Lock()
							recorded = append(recorded, recordedExec{cmd: payload.Command, stdin: inBuf.String()})
							mu.Unlock()
							out, code := handler(payload.Command, inBuf.String())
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
	return Endpoint{Host: "127.0.0.1", Port: addr.Port, User: "tester", IdentityFile: keyPath}, &recorded, &mu
}

func TestClientPingWriteAndDeploySecrets(t *testing.T) {
	ep, recorded, mu := startTestSSHServer(t, func(cmd, stdin string) (string, int) {
		switch {
		case cmd == "true":
			return "", 0
		case strings.Contains(cmd, "cat \"$HOME/.ssh/id_ed25519.pub\""):
			return "ssh-ed25519 AAAAC3Nza test@sandbox\n", 0
		case strings.Contains(cmd, "ps -eo"):
			return "PID %CPU RSS USER ELAPSED COMMAND\n100 12.5 20480 ubuntu 00:05 node server.js\n", 0
		default:
			return "", 0
		}
	})

	ctx := context.Background()
	cl, err := Dial(ctx, ep)
	if err != nil {
		t.Fatalf("Dial failed: %v", err)
	}
	defer cl.Close()

	if err := cl.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	pub, err := cl.EnsurePubkey(ctx)
	if err != nil || !strings.HasPrefix(pub, "ssh-ed25519 ") {
		t.Fatalf("EnsurePubkey: %q err=%v", pub, err)
	}

	if err := cl.DeploySecrets(ctx, map[string]string{
		"ANTHROPIC_API_KEY": "sk-ant-123",
		"GITHUB_TOKEN":      "ghp_456",
	}); err != nil {
		t.Fatalf("DeploySecrets failed: %v", err)
	}

	_, rows, err := cl.Ps(ctx)
	if err != nil || len(rows) != 1 || rows[0].PID != 100 || rows[0].MemoryMB != 20 {
		t.Fatalf("Ps: %+v err=%v", rows, err)
	}

	mu.Lock()
	defer mu.Unlock()
	foundSecretStream := false
	for _, r := range *recorded {
		// Verify secrets never appear on the remote command line, only over stdin.
		if strings.Contains(r.cmd, "sk-ant-123") || strings.Contains(r.cmd, "ghp_456") {
			t.Fatalf("secret leaked onto command line: %s", r.cmd)
		}
		if strings.Contains(r.stdin, "export ANTHROPIC_API_KEY='sk-ant-123'") &&
			strings.Contains(r.stdin, "export GITHUB_TOKEN='ghp_456'") {
			foundSecretStream = true
		}
	}
	if !foundSecretStream {
		t.Fatalf("expected DeploySecrets to stream exports via stdin; got %+v", *recorded)
	}
}
