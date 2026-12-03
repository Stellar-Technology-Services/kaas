# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Unified host daemon (`kaas daemon`).** One auto-started background process
  (`start` / `stop` / `status` / `serve` / `install` / `uninstall`) now owns
  multi-sandbox in-process egress proxies, loopback `*.kaas.test` HTTP ingress
  + DNS + auto-reconnecting native Go SSH forwards, auto-stop deadline
  enforcement (respecting active jobs and running detached guest commands), and
  the embedded web dashboard.
- **Built-in Declarative Go Step Engine (`internal/provision`) + `mise` + opt-in `devbox`.**
  Replaces Ansible's convergence model with zero host dependencies: declare
  `provision:` (`apt`, `tools` via `mise`, `npm_global`, `agents`, `devbox`,
  `herdr`, `files` with SHA-256 + mode checks, `systemd` units, and custom
  `check`/`run` `steps`) in `~/.kaas/kaas.yaml`. `kaas check <name>` performs a
  real native dry-run (`OK` / `WOULD CHANGE`), and `kaas provision` / `kaas agents`
  emit per-step `OK` / `CHANGED` tables and `provision_step` JSONL events.
- **First-class `mise.toml` and opt-in `devbox.json` workspace support.**
  During `kaas up` / `kaas setup`, KaaS auto-detects `mise.toml` / `.mise.toml`
  / `.tool-versions` (running `mise trust && mise install`) and `devbox.json`
  (installing Determinate Nix + Devbox, running `devbox install`, and wiring
  `devbox shellenv`). Added `mise` and `nix` curated egress presets.
- **Native Go SSH guest engine (`internal/guest`).** Day-to-day guest
  operations (`pubkey`, `ping`, `checkout`, `varlock`, `setup`, `secrets deploy`,
  `egress configure`, `egress verify`, `provision`, `agents`, `pre-stop`) now
  run directly over pure-Go SSH without requiring Ansible or Python on the host.
  Ansible remains opt-in (`provisioner: ansible`).
- **Direct Lima VM provider (`internal/lima`).** `provider: auto | lima | colima`
  supports running Ubuntu VMs directly via `limactl` with no Colima wrapper
  required (`auto` keeps Colima if installed, or uses Lima directly).
- **Golden base template (`kaas base build | status | rm`).** `kaas up` now
  automatically clones `kaas-base` when present (pass `--no-base` to opt out).
- **Composable egress presets (`egress.presets`, `kaas egress presets`).**
  Built-in presets for `anthropic`, `openai`, `google`, `openrouter`,
  `deepseek`, `github`, `github-public`, `npm`, `pypi`, `golang`, and `crates`.
  `kaas up --trust untrusted` automatically enables package registries, GitHub,
  and whichever LLM provider keys exist on the host.
- **Flexible host secret sources (`secrets.sources`).** Resolves credentials
  from host environment variables, an optional host-only dotenv file, and/or
  SecretSpec — so KaaS works without installing `secretspec`.
- **CLI agent & log ergonomics.** `kaas agent <sandbox> -- <prompt>` launches
  `pi` / `omp` / `claude` / `codex` / `prime-agent` directly from the CLI;
  `kaas logs [name] [phase]` tails phase logs; `kaas up` inside a Git repo now
  auto-infers sandbox name, origin remote, and branch when omitted.

### Fixed

- **Streaming HTTPS egress proxy.** `internal/egress/proxy` now streams
  upstream HTTP/HTTPS responses chunk-by-chunk (no whole-body `bytes.Buffer`
  buffering or 30s write timeout) and caches leaf TLS certificates per host so
  streaming LLM SSE responses and large downloads work cleanly.
- **Strict persisted contract authority on resume.** `kaas start`, `kaas setup`,
  `kaas egress configure`, and `kaas egress reload` now read egress policy,
  `git_auth`, and Varlock config strictly from the persisted contract rather
  than the caller's CWD `kaas.yaml`.
- **Enforced concurrency lock.** Migration `006_operation_locks.sql` adds a
  partial unique index on active `sandbox_operations` so concurrent mutations
  for the same sandbox fail fast with `ErrOperationInProgress`.
- **Egress port allocation, `list --repo`, and JSONL errors.** Egress ports now
  allocate via `sandbox.NextPort(portBase, store.UsedEgressPorts())`;
  `kaas list --repo` now matches `repo_name` and `repo_path` as documented;
  `output.jsonl: true` now emits structured JSONL error records on failure.

---

Borrowed from a study of boat.dev's sandbox ergonomics
(`notes/boat-dev-ui-borrowings.md`): the local web UI now drives the CLI, and
the CLI gains presets, templates, auto-stop, and detached guest commands.

### Added

- **UI job runner.** Every dashboard action starts one
  `kaas <verb> … --jsonl` background process, recorded in a new `jobs` table
  with a log under `~/.kaas/ui/jobs/<id>.log`, and polled with HTMX. One active
  job per sandbox. New **Jobs** page and `/jobs/<id>/log`.
- **New sandbox form** (`/sandboxes/new`): suggested name, size preset, trust
  preset, start from a template, auto-stop, optional project directory or
  repository URL. Submits a `kaas up` job and shows a pending page until the
  registry row exists.
- **Lifecycle buttons** gated by observed state: Start, Stop, Extend, Re-run
  setup, Sync services, Fork…, Save as template…, Destroy… (type the name to
  confirm). The fork dialog states that the source is stopped briefly and that
  secrets/egress are not copied.
- **Readiness badge** (Ready / Starting phase N/6 / Working / Stopped /
  Setup failed / Failed) derived from registry facts only; **creds** chip with
  the exact fix command; **host capacity meter** on Overview.
- `kaas up --size | --repo/--branch | --trust untrusted | --from <template> |
  --auto-stop`; `kaas create --size | --from | --auto-stop`;
  `defaults.sizes` presets (`small`, `large`).
- **Templates**: `kaas template save <sandbox> <template>` / `list` / `rm`
  (a stopped golden disk, `role=template`); `--from` clones it and skips
  provision/agents. UI **Templates** page.
- **Auto-stop**: `defaults.auto_stop` (built-in `never`), `--auto-stop`,
  `kaas extend [name] --for <dur> | --never`; the UI daemon enforces deadlines
  every 30 s. Deadline is now + TTL at each start; templates are exempt.
- **Phase logs**: provision, agents, pubkey, and setup tee their output to
  `<paths.logs_dir>/<sandbox>/<phase>.log` (default `~/.kaas/logs`); the
  sandbox page lists and tails them.
- `kaas contract show | adopt`: persisted contract, field-level drift from the
  project `kaas.yaml`, explicit re-adopt. UI **Environment** card with drift and
  a Re-adopt button.
- Optional repository pre-stop hook `scripts/kaas-prestop`, run by `kaas stop`
  and auto-stop before the VM stops.
- `kaas exec <name> -- <cmd>` with `--detach`, `--status`, `--attach`,
  `--kill`, `--history`, `--cwd`, `--timeout`; detached output lives on the
  guest under `~/.kaas-runs/<id>.log`, indexed in a new `sandbox_commands`
  table. `kaas ps [name]` lists the busiest guest processes.
- UI **Run in the guest**: detached command box, agent prompt box
  (`pi`/`omp`/`prime-agent -p …`), live command list with Kill, Processes.
- Service rows on the sandbox page show **health** (host-port probe) and offer a
  systemd unit snippet for services that are declared but not listening.

### Changed

- `kaas stop` clears the auto-stop deadline and marks running detached
  commands `lost`; `kaas start` refuses templates and re-arms auto-stop.
- The UI's security note no longer omits destroy/fork; destroy requires typing
  the sandbox name.
- State schema migrations 003 (`jobs`), 004 (`sandboxes.role`,
  `auto_stop_ttl`, `auto_stop_at`), 005 (`sandbox_commands`).

## [0.2.5] - 2026-08-29

### Fixed

- KaaS now loads and runs when `workspace.sources` is empty or still a
  scaffolded placeholder (`kaas project init` no longer requires a
  repository before any command works). Checkout, Varlock, and setup are
  skipped until a source is configured.

[0.2.5]: https://github.com/Stellar-Technology-Services/kaas/releases/tag/v0.2.5

## [0.2.4] - 2026-08-22

### Changed

- Default Ansible git repository cloned by `kaas init` is now
  [`https://github.com/kaas-dev/ansible`](https://github.com/kaas-dev/ansible)
  (override with `--ansible-repo` or the init prompt). Existing
  `~/.kaas/ansible` clones keep their current remote until updated.

[0.2.4]: https://github.com/Stellar-Technology-Services/kaas/releases/tag/v0.2.4
