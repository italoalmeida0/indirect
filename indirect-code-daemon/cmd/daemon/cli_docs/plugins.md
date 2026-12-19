# Indirect Code Plugins

Plugins bundle reusable MCP servers, JavaScript skills, always-on rules, and hooks in a single directory.

## Scopes and Discovery Paths

- **Global plugins**: `<root>/plugins/<dir>/` (always trusted; managed by the user or CLI).
- **Workspace plugins**: `<workspace>/.indirect/plugins/<dir>/` (gated by Workspace Trust with SHA-256 hash pinning in `config.json`).
- **Built-in plugins**: embedded in the daemon binary (read-only; cannot be uninstalled).

Install directory IDs must match `^[a-z0-9][a-z0-9._-]{0,63}$`. Persistent writable state for a plugin lives in `<root>/plugin_data/<dir>/` (exposed as `${PLUGIN_DATA}`).

## Directory Layout

```text
my-plugin/
  plugin.json        # required native manifest (JSONC)
  mcp_config.json    # optional MCP servers (JSONC)
  skills/*.js        # optional QuickJS ES-module skills
  rules/AGENTS.md    # optional always-on prompt rule (warns above 24 KB)
  hooks.json         # optional lifecycle hooks (JSONC)
  README.md          # optional UI documentation (not injected into prompts)
  assets/logo.svg    # optional logo (.svg, .png, .webp, .jpg, .jpeg)
```

All symlinks inside a plugin tree must remain strictly confined within the plugin root.

## Manifest Schema (`plugin.json`)

`plugin.json` supports JSONC comments and trailing commas. Known fields:

```jsonc
{
  "$schema": "https://indirect.code/schemas/plugin.json",
  "name": "my-plugin",              // required in strict mode; kebab-case ^[a-z0-9]+(-[a-z0-9]+)*$ (1-64 chars)
  "displayName": "My Plugin",       // recommended UI label
  "description": "What it does.",   // recommended short description
  "version": "0.1.0",               // recommended SemVer (MAJOR.MINOR.PATCH)
  "disabled": false,                // optional default-disabled flag
  "logo": "assets/logo.svg",        // optional relative path inside plugin
  "suggestedPrompts": ["..."],      // optional array (max 3 kept)
  "author": "Name",                 // string or {"name": "...", "email": "...", "url": "..."}
  "homepage": "https://...",        // optional URL
  "repository": "https://...",      // string or {"type": "git", "url": "..."}
  "license": "MIT",                 // optional SPDX identifier
  "keywords": ["tools"]             // optional string array
}
```

Unknown top-level keys emit warnings; wrong field types emit errors and block loading.

## Plugin Skills (`skills/*.js`)

- Only top-level `.js` files inside `skills/` are loaded; other extensions are ignored.
- Evaluated in the pure QuickJS sandbox; `skill:` imports can reference built-in stems or sibling `.js` files in the same plugin.
- Exposed to sessions under the plugin namespace `<pluginName>:<stem>` (for example, `my-plugin:review`).

## Rules (`rules/AGENTS.md`)

- Optional always-on instruction file (`trigger: "always_on"`).
- Must be valid UTF-8 and regular/confined inside the plugin root.
- Files larger than 24,000 bytes trigger a truncation warning during validation.

## Hooks Schema (`hooks.json`)

`hooks.json` is validated and SHA-256 hash-pinned on load. Top-level keys (other than `$schema`) are named hook groups:

```json
{
  "default": {
    "enabled": true,
    "SessionStart": [
      { "type": "command", "command": "echo started", "timeout": 10 }
    ],
    "PreToolUse": [
      {
        "matcher": "bash",
        "hooks": [
          { "type": "command", "command": "echo pre-tool", "timeout": 10 }
        ]
      }
    ]
  }
}
```

- **Flat events** (array of handlers): `SessionStart`, `PreInvocation`, `PostInvocation`, `Stop`.
- **Matcher-grouped events** (array of `{ "matcher"?, "hooks": [...] }`): `PreToolUse`, `PostToolUse`.
- Each handler requires `"type": "command"`, a non-empty `"command"` string, and optional non-negative integer `"timeout"`.

## Plugin MCP Variables and Secrets

Plugin `mcp_config.json` files do **not** expand ambient OS environment variables. Only:

- `${PLUGIN_ROOT}` — canonical install directory of the plugin
- `${PLUGIN_DATA}` — persistent writable plugin data directory
- `${VAR}` declared in the server's `variables` array and stored in `<slot>/mcp_secrets.json` (configured via `indirect-code plugins set-var <id> <KEY> <VAL>`)

## CLI Workflow

```bash
indirect-code plugins scaffold my-tool --with-skill --with-rule
indirect-code plugins validate ./my-tool --strict
indirect-code plugins install ./my-tool --mode copy
indirect-code plugins set-var my-tool API_TOKEN "$MY_TOKEN"
indirect-code plugins enable my-tool
indirect-code plugins list --json
```
