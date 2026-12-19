# Indirect Code MCP Servers

Indirect Code implements a native Go MCP **2025-03-26** client supporting **stdio** and **Streamable HTTP** transports, OAuth 2.0 + PKCE, and lazy on-disk tool schema materialization.

## Configuration Files and Scopes

- **Global standalone**: `<root>/mcp_config.json` (server ID: `<serverKey>`)
- **Workspace standalone**: `<workspace>/.indirect/mcp_config.json` (server ID: `ws:<hash8>:<serverKey>`; gated by Workspace Trust)
- **Plugin-bundled**: `<plugin>/mcp_config.json` (server ID: `plugin:<dir>:<serverKey>`, `wsplugin:<hash8>:<dir>:<serverKey>`, or `builtin:<dir>:<serverKey>`)

Per-server overrides (enablement and tool policies, especially for read-only plugin/built-in servers) persist in `<slot>/config.json` under `mcp_server_overrides`.

## Schema (`mcp_config.json`)

```jsonc
{
  "mcpServers": {
    "local-tool": {
      "command": "node",
      "args": ["server.js"],
      "cwd": "/path/to/dir",
      "env": { "API_KEY": "${MY_API_KEY}" },
      "variables": [
        { "name": "MY_API_KEY", "title": "API Key", "secret": true }
      ],
      "disabled": false,
      "defaultEager": false,
      "enabledTools": [],
      "disabledTools": [],
      "tools": {
        "search": { "eager": true, "background": "off" }
      },
      "timeoutSeconds": 60
    },
    "remote-api": {
      "serverUrl": "https://mcp.example.com/mcp",
      "headers": { "X-Custom": "value" },
      "oauth": { "clientId": "...", "scopes": ["read"] },
      "allowLoopback": false,
      "allowPrivateLAN": false
    }
  }
}
```

### Transport Rules

- Each server must declare **either** `"command"` (`stdio`) **or** `"serverUrl"` / `"url"` (`streamable-http`), never both.
- Legacy MCP 2024-11-05 HTTP+SSE keys (`sseUrl`, `httpUrl`, `--transport sse`) are explicitly rejected. Bridge legacy SSE servers via stdio (`npx -y mcp-remote <url>`).
- Tool `background` override accepts `"off"` or `"always"`.

## Security, SSRF, and Environment Guards

- **Dangerous env vars rejected**: `LD_*` (`LD_PRELOAD`, `LD_LIBRARY_PATH`, `LD_AUDIT`), `DYLD_*`, `NODE_OPTIONS`, `BASH_ENV`, `ENV`, `PROMPT_COMMAND`, `SHELLOPTS`, `PYTHONSTARTUP`, `RUBYOPT`, `PERL5OPT`, `IFS`, `ZDOTDIR`, `GCONV_PATH`, and daemon-internal `INDIRECT_*` / `__INDIRECT_*` keys.
- **Daemon env scrubbing**: stdio children never inherit `INDIRECT_*`, `__INDIRECT_*`, `GATEWAY_SECRET`, `META_API_KEY`, or `ADMIN_PASSWORD`.
- **SSRF & runner isolation**: Streamable HTTP blocks private LAN, link-local/metadata IPs, and active daemon/runner loopback control ports by default. Use `allowLoopback: true` or `allowPrivateLAN: true` explicitly when targeting local services.
- **Secrets**: variable values live in `<slot>/mcp_secrets.json` (`0600`) and are never printed by `mcp list`, `mcp show`, or logs.

## OAuth 2.0 + PKCE Flow

Remote Streamable HTTP servers that return HTTP `401 Unauthorized` enter `auth_needed` status:

- `indirect-code mcp test <id>` probes even disabled servers, reports discovered tools and latency, and returns **exit code `2`** with `code: "auth_needed"` when interactive OAuth sign-in is required.
- Complete sign-in in the Indirect Code web dashboard (**Plugins & MCP -> Sign in**). Tokens are persisted in `<slot>/mcp_oauth_tokens.json` (`0600`) and refreshed automatically.

## CLI Workflow

```bash
indirect-code mcp list --json
indirect-code mcp add docs --url https://mcp.example.com/mcp
indirect-code mcp add sqlite --env DB_PATH=/tmp/app.db -- npx -y @modelcontextprotocol/server-sqlite
indirect-code mcp test docs --json
indirect-code mcp disable sqlite
indirect-code mcp remove sqlite --yes
```
