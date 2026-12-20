# Indirect Code Configuration & Projects

Daemon configuration lives in `<slot>/config.json`, and registered host workspaces live in `<slot>/projects.json`.

## Redaction & Protected Identity Fields

The CLI **never** exposes raw credentials in `config show`, `config get`, `doctor`, or `logs`:

- `daemon_token`, `api_key`, and any key matching `token`, `secret`, `password`, `api_key`, `authorization`, `cookie`, or `private_key` are redacted to `[REDACTED]`.
- All values under `headers` maps are redacted.
- Embedded URL credentials (`https://user:pass@host`) and secret query parameters are scrubbed (`https://***@host`).

Protected pairing and trust fields **cannot** be edited via `config set` or `config unset`:

- `daemon_token`, `api_key`, `host_id`, `gateway_url`, `trusted_workspaces`.
- Re-pair a host with `indirect-code --connect <pairing-url>` instead.

### Harness Assistant Scoped Token Restrictions

In-app `harness_assistant` sessions authenticate to the local Admin IPC server using a **scoped assistant token** (distinct from the host-local admin token stored in `<root>/admin-ipc.json`). Requests using the scoped assistant token cannot modify security or permission settings:

- `permission_rules`, `default_access`, `jail_by_default`, `sensitive_daemon_read_policy`, `shell_pipe_to_interpreter_policy`, and `trusted_workspaces` return HTTP `403` (`forbidden_for_assistant`) when called with the assistant token.
- Ask the user to change security/permission settings directly in **Host Settings** or from a local terminal CLI session.

## Editable Config Keys

Settings keys can be passed with or without the `settings.` prefix (for example, `settings.reasoning` or `reasoning`).

| Key | Type | Allowed Values / Notes |
| --- | --- | --- |
| `auto_update` | bool | Enable or disable daemon self-updates |
| `name` | string | Host display name |
| `settings.model` | string | Default model ID |
| `settings.reasoning` | string | `off`, `low`, `medium`, `high` |
| `settings.auto_compact_threshold` | int | `0` (off) or `1..95` (typical: `80`, `85`, `90`, `95`) |
| `settings.no_auto_title` | bool | Disable automatic conversation titles |
| `settings.jail_by_default` | bool | Legacy jail fallback when `default_access` is empty |
| `settings.default_access` | string | `""`, `auto`, `ask`, `full` |
| `settings.sensitive_daemon_read_policy` | string | `ask` (default), `allow`, or `deny` — policy for reading protected daemon paths |
| `settings.shell_pipe_to_interpreter_policy` | string | `ask` (default), `allow`, or `deny` — policy for shell pipelines piping directly into an interpreter or privilege escalator |
| `settings.tool_render` | string | `box` or `flat` |
| `settings.mid_turn_send` | string | `queue`, `steer`, `interrupt` |
| `settings.compact_input` | bool | Compact composer layout |
| `settings.compact_mode` | bool | Compact transcript density |
| `settings.recursive_file_suggest` | bool | Recursive `@` file suggestions |
| `settings.respect_gitignore` | bool | Honor `.gitignore` in file search |
| `settings.insecure` | bool | Allow insecure TLS certificates for upstream/MCP |
| `settings.http_proxy` | string | HTTP/HTTPS/SOCKS5 proxy URL (validated on set) |

## Atomic Edits & Validation

When editing offline (`neverConnected`), `config set` / `config unset`:

1. Acquires `<root>/cli-offline.lock`.
2. Saves a backup copy to `<slot>/backups/config-<timestamp>.json`.
3. Validates settings (`validateEditableConfig` + proxy URL check).
4. Writes atomically (`0600` temp file + fsync + rename) and rolls back if post-write validation fails.

## Managing Projects (`projects.json`)

- `indirect-code projects list [--json]`: list all registered workspace folders.
- `indirect-code projects add <path> [--name NAME] [--json]`: register an existing folder.
- `indirect-code projects remove <id> --yes [--json]`: unregister a project and **cascade-purge** all sessions belonging to that project. The default `Home` project is protected and cannot be deleted.

## Examples

```bash
indirect-code config show --json
indirect-code config get settings.default_access
indirect-code config set settings.reasoning high
indirect-code config set settings.auto_compact_threshold 85
indirect-code config unset settings.http_proxy
indirect-code config validate --json
```
