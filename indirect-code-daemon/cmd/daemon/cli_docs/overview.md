# Indirect Code CLI Overview

`indirect-code` is a single multi-call binary that serves four roles:

- **Boot supervisor** (default, no subcommand): runs environment checkup, storage migrations, and integrity checks, then launches and supervises the worker daemon.
- **Worker daemon** (`--worker`, `--slot`, `--update-start`, `--update-end`): owns sessions, projects, skills, plugins, MCP servers, and gateway WebSocket relay state on disk.
- **Embedded runtimes** (`--sh`, `--sh-c`, `--js`, `--runner`): built-in `unish` shell, QuickJS script runtime, and isolated command runner.
- **Operator & harness CLI** (subcommands below): inspects and manages a live or offline installation safely.

## On-Disk Layout

By default, Indirect Code stores data under `~/.indirect-code` (override with `--data-dir <path>`).

### Root-shared paths (`<root>`)

- `slots/active`: active slot letter (`a` or `b`)
- `slots/slot-a/`, `slots/slot-b/`: A/B update slots holding slot-local state
- `plugins/`: globally installed plugin directories (`<root>/plugins/<dir>/`)
- `plugin_data/`: persistent writable per-plugin data directories
- `mcp_config.json`: global standalone MCP server definitions
- `mcp/`: materialized lazy MCP tool schema caches
- `mcp_pids/`: stdio MCP process tracking files (`*.pid.json`)
- `runners/`: background runner state files (`<jobId>.state.json`, `.disposition`) and `runners/out/` logs (GC-exempt)
- `brain/<sessionId>/`: per-session scratch space and copied terminal runner logs
- `logs/`: `daemon.log`, `install.log`, `boot.log`
- `admin-ipc.json`: local loopback IPC descriptor (`0600`, protected; never exposed to normal sessions)

### Slot-local paths (`<slot>`, typically `<root>/slots/slot-a|b`)

- `config.json`: pairing config, `settings`, plugin enablement, workspace trust pins, MCP overrides, disabled skills
- `projects.json`: registered project directories (includes protected `Home` project)
- `sessions/`: v2 segmented session directories (`<id>/meta.json`, `manifest.json`, `turn.idx`, warm/cold segments), legacy `<id>.jsonl`, and active `<id>.wal.jsonl`
- `blobs/`: content-addressed image blob store (CAS)
- `skills/`: standalone user JavaScript ES-module skills (`*.js`)
- `backups/`: timestamped backups created by `doctor --fix`, `sessions backup|repair`, and `config set`
- `daemon.pid`: live worker PID file
- `mcp_secrets.json`, `mcp_oauth_tokens.json`: daemon-owned secret/OAuth stores (`0600`, never printed by CLI)

## Global Flags and Output Contract

- `--data-dir <dir>`: target a specific Indirect Code root or slot directory.
- `--json`: emit pure machine-readable JSON on `stdout` (no banners or ANSI codes; diagnostics go to `stderr`).
- Non-OK `--json` responses use the canonical error envelope:
  `{"ok":false,"code":"...","error":"...","nextStep":"...","exitCode":1}`.

## Semantic Exit Codes

- `0`: success (broken pipe / `EPIPE` when piping to `head` exits cleanly with `0`).
- `1`: operational, validation, or IPC error.
- `2`: human action required (for example: MCP OAuth sign-in needed, active session lock blocking repair, or missing required variables).

## Online vs. Offline Execution

1. The CLI prefers the live daemon over authenticated loopback HTTP (`INDIRECT_ADMIN_IPC_ADDR`/`INDIRECT_ADMIN_IPC_TOKEN` or `<root>/admin-ipc.json`), verifying descriptor PID liveness before sending any bearer token.
2. If no daemon is reachable (`neverConnected`), read commands inspect disk directly and write commands acquire an exclusive `<root>/cli-offline.lock` before mutating files atomically.
3. If the daemon accepts a TCP connection and then times out or resets mid-flight (`unanswered`), the CLI **never** falls back to an offline write — inspect state before retrying.

## Command Reference

- `indirect-code status [--json]`
- `indirect-code paths [root|slot|config|sessions|skills|plugins|logs|backups|brain] [--json]`
- `indirect-code doctor [--dry-run] [--fix] [--json]`
- `indirect-code logs [--source daemon|install|boot] [--lines N] [--grep PAT] [--json]`
- `indirect-code config show|get|set|unset|validate [--json]`
- `indirect-code sessions list|show|inspect|backup|repair|export|delete [--json]`
- `indirect-code plugins list|show|validate|scaffold|install|enable|disable|set-var|uninstall|reload [--json]`
- `indirect-code mcp list|show|add|update|remove|enable|disable|test|reload [--json]`
- `indirect-code skills list|show|builtin|validate|create|delete|reload [--json]`
- `indirect-code projects list|add|remove [--json]`
- `indirect-code docs [list|<topic>] [--outline] [--section <heading>] [--json]`
