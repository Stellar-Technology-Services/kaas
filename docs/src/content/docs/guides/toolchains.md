---
title: Toolchains & Coding Agents
description: Declarative guest provisioning with KaaS's Go Step Engine, mise toolchains, opt-in Devbox/Nix, and coding agents.
---

By default (`provisioner: native`), KaaS converges every sandbox using its **built-in declarative Go Step Engine** (`internal/provision`) over one multiplexed Go SSH connection — no Ansible or Python required on your host.

## Configure the baseline (`~/.kaas/kaas.yaml`)

Edit the host-owned `provision:` block in `~/.kaas/kaas.yaml`:

```yaml
provision:
  apt:
    - build-essential
    - git
    - curl
    - ca-certificates
    - gnupg
    - pkg-config
    - libssl-dev
    - unzip
    - tmux
    - cmake
    - clang
    - nftables

  # Managed by mise inside the guest (~/.config/mise/config.toml + PATH shims).
  tools:
    go: "1.24"
    node: "22"
    python: "3.13"
    uv: latest
    rust: stable
    gh: latest
    ripgrep: latest
    fd: latest
    fzf: latest
    jq: latest

  npm_global: [pnpm, yarn, typescript, tsx]
  agents: [pi, omp]        # supported: pi, omp, claude, codex, prime-agent
  devbox: false            # opt-in Determinate Nix + Devbox globally
  herdr: false             # opt-in Herdr terminal multiplexer

  # Optional declarative guest files (SHA-256 + mode checked idempotently)
  files:
    - path: ~/.tmux.conf
      mode: "0644"
      content: |
        set -g mouse on

  # Optional systemd services
  systemd:
    - name: my-worker
      enabled: true
      content: |
        [Unit]
        Description=My worker

  # Optional custom idempotent steps (like Ansible shell + creates/changed_when)
  steps:
    - name: Install bun
      check: command -v bun >/dev/null 2>&1
      run: curl -fsSL https://bun.sh/install | bash
```

## Dry-run and converge

```bash
kaas check my-app        # dry-run: prints OK / WOULD CHANGE per step without mutating the VM
kaas provision my-app    # converges only drifted steps; prints OK / CHANGED recap
kaas agents my-app       # installs configured coding agents idempotently
```

Every step also emits structured `provision_step` records when `--jsonl` is enabled.

## First-class workspace environments (`mise.toml` and `devbox.json`)

During `kaas up` and `kaas setup` (right after Git checkout and before `scripts/kaas-setup`), KaaS automatically detects project-level environment files in the primary workspace directory:

- **`mise.toml` / `.mise.toml` / `.tool-versions`:** ensures `mise` is installed, runs `mise trust --yes && mise install -y && mise reshim`, and records a `mise` event. Because `mise` shims live on `PATH` in `~/.profile.d/kaas-path.sh` and `/etc/profile.d/kaas-mise.sh`, every non-interactive `kaas exec` and `kaas agent` command sees the exact project toolchain versions automatically.
- **`devbox.json` (opt-in Nix + Devbox):** automatically installs Determinate Nix + Jetify Devbox inside the guest if missing, runs `devbox install` for pinned native libraries and compilers, wires `~/.profile.d/kaas-devbox-workspace.sh`, and records a `devbox` event.

When running with `proxy_only` delegated egress, add the curated `mise` and/or `nix` presets to `egress.presets` (or bake heavy toolchains once via `kaas base build`).

## Coding agents

`kaas agents [name]` installs every agent listed in `provision.agents`:

| Agent | CLI | Package / Installer |
|---|---|---|
| `pi` | `pi` | `@mariozechner/pi-coding-agent` (npm) |
| `omp` | `omp` | `https://omp.sh/install.sh` |
| `claude` | `claude` | `@anthropic-ai/claude-code` (npm) |
| `codex` | `codex` | `@openai/codex` (npm) |
| `prime-agent` | `prime-agent` | `uv tool install prime-agent` |

Dispatch turns directly from the CLI with `kaas agent <sandbox> --harness <agent> -- "<prompt>"`.

## Opt-in Ansible mode

If you maintain custom playbooks in `~/.kaas/ansible/`, set `provisioner: ansible` in `~/.kaas/kaas.yaml` (and initialize with `kaas init --ansible-repo <url>`). KaaS will then route `provision`, `agents`, and `check` through `ansible-playbook` as before.
