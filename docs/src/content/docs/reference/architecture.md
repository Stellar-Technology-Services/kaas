---
title: Architecture
description: How kaas orchestrates Colima, Ansible, SecretSpec.
---

```mermaid
flowchart LR
  subgraph host [Host macOS or Linux]
    cli["kaas CLI"]
    keyring["SecretSpec provider"]
    state["SQLite: redacted metadata"]
    proxy["Per-sandbox egress proxy"]
    ingress["Ingress proxy + DNS"]
    ca["Private proxy CA key"]
    socket["0600 control socket"]
  end
  subgraph guest [Colima / Lima guest]
    workload["Agent / project process"]
    placeholder["Non-secret placeholders"]
    trust["Public proxy CA"]
    firewall["nftables: proxy_only"]
    guestApp["Guest HTTP app"]
  end
  upstream["Approved HTTP(S) destinations"]
  browser["Browser *.kaas.test"]

  keyring -->|"resolve referenced keys only"| cli
  cli -->|"initial values over private stdin"| proxy
  cli --> state
  socket -->|"reload in memory"| proxy
  ca --> proxy
  cli -->|"Ansible: public CA + proxy vars + placeholders"| guest
  placeholder --> workload
  trust --> workload
  workload --> firewall
  firewall -->|"only proxy IP:port"| proxy
  proxy -->|"match host, inject credential"| upstream
  browser --> ingress
  ingress -->|"Host route + SSH -L"| guestApp
  cli --> ingress
  state --> ingress
```

> The diagram above is a fenced `mermaid` block. To render it, add a mermaid integration (e.g. `starlight-mermaid`); without one it previews as a code block.

## Components

| Layer | Role |
|---|---|
| **`kaas` CLI** | VM orchestration, secret resolution, guest SSH engine, redacted events, and contract persistence |
| **Lima / Colima** | Persistent Ubuntu guests (`provider: auto \| lima \| colima`), with SSH published on a per-sandbox localhost port |
| **Unified host daemon (`kaas daemon`)** | Auto-started single process owning multi-sandbox streaming egress proxies, loopback HTTP ingress + UDP DNS + auto-reconnecting Go SSH forwards, auto-stop deadline enforcement, and the embedded local web UI (`127.0.0.1:18181`) |
| **Native Go SSH engine (`internal/guest`)** | Pure-Go SSH guest operations (`pubkey`, `ping`, `checkout`, `setup`, `secrets deploy`, `egress configure/verify`, `exec`, `ps`) — version-locked to the binary, zero Ansible requirement |
| **Declarative Step Engine (`internal/provision`)** | Built-in idempotent convergence engine (`apt`, `mise` tools, `npm_global`, opt-in `devbox`/Nix, `files`, `systemd`, custom `steps`) with real `kaas check` dry-run and automatic `mise.toml` / `devbox.json` workspace convergence |
| **Secret sources (`internal/secrets`)** | Host-side resolution across host env vars, optional host dotenv file, and/or SecretSpec (`default ∪ <sandbox>`) |
| **Optional Ansible** | Opt-in playbook provisioner (`provisioner: ansible`) for users maintaining custom `~/.kaas/ansible` playbooks |
| **SQLite state** | Sandbox registry, redacted contracts, services, jobs, commands, and locked operation claims (`idx_sandbox_operations_active`). Never stores credential values or private CA material |

## End-to-end control flow

1. Host setup (`kaas init` / `kaas project init`) prepares `~/.kaas` and the
   project contract. Machine lifecycle commands then create or start the Colima
   profile; guest readiness commands provision toolchains and agents.
2. `kaas up <name>` is the one-shot path: Galaxy deps → create/start → provision
   → agents → credentials (see below) → checkout → `scripts/kaas-setup`.
3. In `open` mode, `up` runs the traditional optional SecretSpec deployment and
   writes resolved values into the guest.
4. In `proxy_preferred` or `proxy_only`, `up` instead starts the host proxy,
   resolves only policy-referenced keys, and runs `ansible/egress.yml` with
   public/non-secret inputs.
5. Requests from proxy-aware clients reach the host proxy. It checks the host
   policy and injects a configured credential only after a rule match.
6. In `proxy_only`, guest nftables prevents unprivileged direct egress and
   forwards/container egress except to the pinned proxy address.
7. Machine lifecycle, guest readiness, credentials, and observe commands keep VM
   state, project state, proxy-private state, and redacted registry metadata
   separate. `kaas --help` surfaces that split as help groups.
8. When `workspace.services` is declared, `up`/`start`/`services sync` allocates
   host ports, starts the loopback ingress daemon, and maintains SSH local
   forwards so browsers can use `http://service.sandbox.kaas.test` after
   `kaas dns enable`.
9. Optional `kaas ui` serves a loopback management dashboard over the registry
   (sandboxes, services, events, jobs). It does not replace the ingress catalog
   at `http://kaas.test/`.

## UI job runner

The dashboard never calls `internal/sandbox/lifecycle` directly. A button or the
**New sandbox** form creates a row in `jobs` (`id, sandbox, verb, args_json,
status, phase, summary, exit_code, log_path, …`) and starts
`kaas <verb> <args> --jsonl --state <db>` as a child process. The runner tees
stdout/stderr to `~/.kaas/ui/jobs/<id>.log`, parses JSONL `message` records
into `phase`, and marks the job `ok`/`failed` from the `result` record and exit
code. One active job per sandbox is allowed; the CLI's `sandbox_operations`
claims stay the authoritative concurrency guard. Jobs run from the sandbox's
recorded `repo_path` when it exists (so the project contract applies) or `$HOME`.

Readiness shown in the UI is a pure function of registry facts
(`internal/ui/readiness.go`): observed state, `setup_status`, `up` phase events
since the latest `create`, and the active job. It never queries the provider.

## Templates and auto-stop

A **template** is a sandbox row with `role = template`: a stopped golden disk
produced by `kaas template save` (fork + stop + tag). `kaas up --from` forks it
under the new name, persists a fresh contract from the current config stack,
records `provision`/`agents` as skipped, and continues with the per-sandbox
phases. Templates are exempt from auto-stop and refuse `kaas start`. This is
the Lima-feasible equivalent of a cloud "named snapshot": the disk is the
template, the contract and SecretSpec profile are the environment.

**Auto-stop** is two columns on `sandboxes`: `auto_stop_ttl` (seconds, kept
across stops) and `auto_stop_at` (deadline while running, cleared on stop,
re-armed as now + TTL on each start). `kaas extend` rewrites both and ensures
the unified `kaas daemon` is running. The daemon ticks every 30 s and stops
overdue, running, non-template sandboxes that have no active job and no running
detached guest command. Auto-stop works even when nobody opens the browser UI.

**Golden base template (`kaas-base`):** `kaas base build` creates a stopped
template pre-loaded with toolchains and coding agents. When `kaas-base` exists,
`kaas up` clones it automatically (pass `--no-base` to opt out).

**Phase logs**: `runProvision`, `runNamedPlaybook`, and `runWorkspaceSetup`
tee their Ansible/SSH streams to `<paths.logs_dir>/<sandbox>/<phase>.log`
(`internal/cli/phaselog.go`); the UI lists and tails them. `kaas stop` first
runs an optional repository `scripts/kaas-prestop` over SSH.

## Guest commands

`kaas exec` (`internal/cli/exec.go`) is SSH plus bookkeeping. A detached
command runs `nohup setsid bash -lc '<cmd>; echo $? > ~/.kaas-runs/<id>.exit'`
with output to `~/.kaas-runs/<id>.log` and prints the pid; status is read back
from the `.exit` file or `kill -0`, attach is `tail -f --pid`, kill is `TERM`
to the process group then `KILL`. The host keeps one `sandbox_commands` row per
command (id, cwd, pid, status, exit code); `kaas stop` marks running rows
`lost`. Nothing but the index lives on the host, so stop/start/fork keep the
guest-side history. The UI's Run and Prompt boxes call
`kaas exec … --detach --jsonl` synchronously and poll `--status --jsonl`.

## Why there are two secret paths

SecretSpec answers *which keys exist and where their values are stored*. KaaS
still has to decide whether a guest should **possess** a value or merely be able
to **exercise** it at an approved HTTP destination.

`kaas secrets deploy` resolves values into a protected host temporary file,
passes them through Ansible, and writes guest shell exports. This is the right
mechanism when a trusted local process must read a database password, signing
key, mTLS key, test secret, or another non-HTTP credential. It is not suitable
for keeping a value secret from guest code: that code can read and exfiltrate
it.

Delegated egress keeps HTTP bearer, basic, and named-header values outside the
guest. The capability becomes “authenticate this request to this host” instead
of “read this token.” This limits possession and destination, but not the
provider-side operations the token authorizes and not other data sent to an
allowed host.

## How delegated egress works

1. The project policy contains host rules, injection types, and SecretSpec key
   **names**, never values. Reachability is independent: a host rule without
   `inject_secret` receives no credential.
2. KaaS resolves only referenced keys from `default ∪ <sandbox>`. Initial
   values enter the host proxy over inherited stdin; rotation uses a per-sandbox
   `0600` Unix socket.
3. The proxy holds values in memory. After matching the destination, it
   overwrites the configured bearer/basic/named header. Default-deny policies
   reject unlisted hosts and blind CONNECT tunnels.
4. HTTPS is terminated and re-established by the proxy. Its private CA key
   remains in a host-only `0700` runtime directory with `0600` key permissions.
   Ansible receives only the public certificate, proxy URL, and non-secret
   placeholders.
5. `proxy_preferred` configures compliant clients but permits bypass.
   `proxy_only` additionally installs nftables output/forward rules that allow
   loopback, SSH replies, and the pinned proxy IP/port only.
6. SQLite and events contain only mode, port, status, CA fingerprint, and policy
   hash—not values or secret-bearing headers.

The `proxy_only` boundary covers unprivileged guest workloads. Because nftables
runs inside the VM, guest root or `CAP_NET_ADMIN` can remove it. KaaS does not
claim a guest-root boundary.

## Sandbox identity

`internal/sandbox/identity` owns the secret-free sandbox identity: name,
provider profile, control-repo provenance, workspace identity, SSH endpoint,
desired VM resources, and config provenance. It does not start VMs, resolve
secrets, or carry egress runtime credentials.

Constructors:

- `New` — validate and build a new identity (provider profile = sandbox name;
  Colima also receives that name as the guest `--hostname`)
- `FromFork` — copy workspace/resources/control-repo; regenerate name, profile, endpoint
- `WithSSHConfig` — reconcile endpoint fields from provider SSH config
- `FromState` / `ApplyToState` — map to the existing SQLite row shape without
  touching lifecycle, setup, or egress columns

New sandbox names must be lowercase letters, digits, and internal hyphens only
(`my-app`), at most 63 characters; reserved names such as `default` are
rejected. The same name is the Colima profile, the Ansible inventory host, the
SecretSpec profile, and the guest hostname (`user@my-app`).

## Sandbox contract

`internal/sandbox/contract` owns the secret-free desired-behavior contract:
VM resources, workspace intent, secret mode and key references, redacted egress
policy, provenance, and a stable hash. Resolution precedence is built-in → user
→ project → env → flags. After a contract is persisted, resume treats it as
sole authority (no silent cwd override); legacy sandboxes with no contract row
are adopted once from the current stack. Persisted JSON lives in
`sandbox_contracts` and never includes credential values or private CA material.

## Sandbox lifecycle

`internal/sandbox/lifecycle` owns provider orchestration and state transitions:
create, start, stop, destroy, fork, and reconcile. The CLI parses arguments,
confirms destructive intent, and renders results; it does not decide transitions.

```mermaid
flowchart LR
  host[Host setup] --> life[Machine lifecycle]
  life --> guest[Guest readiness]
  guest --> creds[Secrets and egress]
  life --> access[Sandbox access]
  life --> observe[Inspect and diagnose]
```

| Help group | CLI commands | Domain owner |
|---|---|---|
| Machine lifecycle | `up`, `create`, `start`, `stop`, `extend`, `fork`, `template`, `destroy` | `internal/sandbox/lifecycle` (+ `up` orchestration, templates, auto-stop columns) |
| Guest readiness | `provision`, `agents`, `setup`, `check` | Ansible playbooks / project contract |
| Sandbox access | `ssh`, `exec`, `ps`, `cp`, `ping`, `services`, `dns`, `ingress`, `ui` | SSH helpers + `sandbox_commands` index + ingress runtime |
| Inspect and diagnose | `list`, `inspect`, `contract`, `doctor`, `events` | registry + reconcile + audit log |

`kaas create` is a raw machine operation (Colima + state DB only). `kaas up`
and `kaas provision` require Ansible assets. Guest readiness and credential
commands assume a registered sandbox; resume paths (`start`, `setup`,
`secrets deploy`, egress) treat the persisted contract as sole authority.

Persisted state is split (D2):

- **Desired** — operator intent: `registered` | `running` | `stopped` | `destroyed`
- **Observed** — last reconciled fact: `absent` | `creating` | `starting` |
  `running` | `stopping` | `stopped` | `destroying` | `failed` | `unknown`

A registry row with `desired=running` is never proof the VM is up; only a
provider status (or reconcile) updates observed. `kaas list --refresh`
reconciles and **reports** typed discrepancies; it never silently rewrites
state.

Destroy (D5) separates provider deletion from registry deletion. Default
destroy retains the registry row when provider delete fails; `--force` is the
escape hatch to drop registry metadata anyway. Fork (D4) restores the source to
its exact prior observed state; a source-restore failure after a healthy target
returns a typed partial error (non-zero) without deleting the target.

Operation claims (`sandbox_operations`) and short-lived `port_reservations`
stage concurrency for create/fork port allocation.

## Lifecycle and egress ownership

- `kaas up` uses delegated setup instead of automatic guest secret deployment
  whenever mode is `proxy_preferred` or `proxy_only`.
- `kaas egress reload` re-resolves values and atomically replaces in-memory
  proxy credentials without guest deployment.
- `stop` terminates the proxy; `start` restores and reconfigures it.
- `destroy` removes the host-private CA, socket, and runtime directory.
- `fork` clones public guest disk state but clears egress metadata and never
  copies the host proxy runtime or credentials; configure the target explicitly.

See [Delegated Egress](../guides/egress.md) for usage and for choosing this path
versus guest injection.

## Defaults and boundaries

- **Guest `$HOME`** comes from Ansible facts (`ansible_user_dir`). Colima/Lima often uses `/home/<user>.guest`, not `/home/<user>`.

## Internal packages

```
internal/cli/             command-line entrypoints for every subcommand
internal/config/          kaas.yaml / env / flag configuration loading (koanf)
internal/state/           SQLite registry + migrations (sandboxes, events, contracts, services, jobs, commands)
internal/ui/              loopback dashboard: HTMX pages, readiness view-model, background job runner, auto-stop ticker
internal/colima/          Colima client wrappers + lifecycle
internal/ansible/         playbook runner + inventory generation
internal/secretspec/      SecretSpec CLI client (set/export/check/resolve)
internal/sandbox/         SSH port allocation
internal/sandbox/identity sandbox name grammar and identity value types
internal/sandbox/lifecycle provider orchestration, desired/observed state, fake provider tests
internal/sandbox/contract contract types, resolution (D3/D6), redacted persistence
```
