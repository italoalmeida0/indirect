# Troubleshooting Indirect Code

Use this playbook to diagnose and recover a host installation cleanly without destructive guesswork.

## 1. Quick Triage Sequence

```bash
indirect-code status --json
indirect-code doctor --json
indirect-code logs --source daemon --lines 80
```

`doctor` sorts subsystem checks **fail first, then warning, then ok** so bounded terminal or agent outputs always surface real problems first.

## 2. Preview and Apply Safe Repairs

Always preview with `--dry-run` before mutating disk:

```bash
indirect-code doctor --dry-run --json
indirect-code doctor --fix --json
```

`doctor --fix` creates a timestamped backup under `<slot>/backups/doctor-<ts>/` before touching any file, never modifies sessions currently active in the daemon, never deletes user code/skills/plugins, and never reads or prints secrets.

## 3. Common Failure Modes

### Corrupt WAL tail or stuck `"running"` session

- **Symptom**: Session fails to resume, appears permanently `"running"` while daemon is idle, or returns API errors about orphaned `tool_use` blocks.
- **Fix**:
  ```bash
  indirect-code sessions inspect <id> --json
  indirect-code sessions repair <id> --dry-run
  indirect-code sessions repair <id>
  ```
- If `sessions repair` returns **exit code `2`**, the turn is still active in the live daemon — cancel/stop the turn in the UI first.

### Broken skill `.js` file or built-in name collision

- **Symptom**: Skill missing from picker or `doctor` reports `skill_load_error`.
- **Fix**:
  ```bash
  indirect-code skills list --errors-only --json
  indirect-code skills validate <slot>/skills/<stem>.js --json
  ```
- Remember: no `inherit` key (use `import base from "skill:agentic_base"` + spread), no `eval`/`Function`, plain-data exports only, and built-in names (`build`, `plan`, `learning`, `talk`, etc.) are reserved.

### Plugin validation or Workspace Trust errors

- **Symptom**: Plugin status is `error`, `trust_required`, `reapproval_required`, or `setup_needed`.
- **Fix**:
  - Run `indirect-code plugins validate <dir> --strict --json` to catch manifest, `hooks.json`, `mcp_config.json`, symlink escape, or QuickJS skill errors.
  - For `setup_needed`, set missing variables with `indirect-code plugins set-var <id> <KEY> <VAL>`.
  - For workspace plugins (`trust_required` / `reapproval_required`), review `.indirect/` changes and approve trust in the Indirect Code dashboard.

### MCP server fails to connect or needs OAuth

- **Symptom**: MCP tools unavailable or server stuck in `auth_needed` / `error`.
- **Fix**:
  ```bash
  indirect-code mcp test <id> --json
  ```
- **Exit code `2`** (`auth_needed`): complete browser OAuth sign-in in the Indirect Code dashboard (**Plugins & MCP -> Sign in**).
- Legacy `sseUrl`/`httpUrl` endpoints are unsupported; switch to Streamable HTTP (`serverUrl`) or bridge via `npx -y mcp-remote <url>`.

### IPC `unanswered` vs. offline lock

- If a mutating CLI command fails with `code: "ipc_unanswered"`, the live daemon accepted the request before timing out or disconnecting. **Do not blindly retry** — run `status`, `config show`, or `sessions inspect` first to verify whether the mutation applied.
- Stale `<root>/admin-ipc.json` or `<root>/cli-offline.lock` left by a hard-killed process are detected automatically via PID liveness and process identity (`processutil.Matches` / `processutil.Alive`) and cleaned safely by `doctor --fix` (without copying `admin-ipc.json` into `backups/`).
