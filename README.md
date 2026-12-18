# Indirect

**Self-hosted AI platform for a team or a single person.** One Bun process
provides an **LLM API gateway**, its dashboard, and the relay for **Indirect
Code**, a full coding-agent workspace whose daemon runs on the user's own
machines.

- **Gateway** — OpenAI-, Anthropic- and Responses-compatible APIs with
  cross-protocol translation, open-source model tool-call recovery, per-user
  `gw_` keys, USD budgets (monthly, weekly and 5-hour windows), model routing,
  failover and exact usage accounting.
- **Dashboard** — usage analytics, keys, plans, financial projects, financial
  policies, users, audit, providers, model registry, backups and operational
  metrics.
- **Indirect Code** — a browser coding-agent workspace backed by a single
  self-contained Go binary on the user's host (`unish` shell, QuickJS, PDFium
  WASM). Supports multi-agent Subagents and Swarm Mode, MCP servers, plugins,
  composable ES-module skills, offline PDF/vision tools, Generative UI widgets,
  and local browser voice dictation. The host owns all projects, sessions,
  transcripts and files; the gateway only relays the browser ↔ daemon
  connection.
- **Simple to run** — Bun + SQLite. No Redis, Postgres, queue or separate
  services. Optional SMTP, Google sign-in and corporate OIDC integration.

One installation represents one organization (or one person): accounts share
the gateway's providers and model registry, while keys, budgets, financial
projects and model policies scope what each account can do.

## Quick start (Docker)

```bash
docker build -t indirect .
docker run -d --name indirect \
  -p 3000:3000 \
  -v indirect-data:/data \
  -e INDIRECT_SECRET="$(openssl rand -hex 32)" \
  -e ADMIN_EMAIL="you@example.com" \
  -e ADMIN_PASSWORD="use-a-long-random-password" \
  -e PUBLIC_URL="http://localhost:3000" \
  indirect
```

Open `http://localhost:3000` and sign in with `ADMIN_EMAIL` / `ADMIN_PASSWORD`.
The first admin is created only when the installation has no active
administrator. Then add a provider under **Admin → Providers**, sync its model
list, and invite users.

`PUBLIC_URL` must be the URL users and Indirect Code hosts can reach: the
Indirect Code pairing command, MCP OAuth callback/metadata and email links are
built from it.

To build the image directly from this repository instead of a local checkout,
use `docker build -f Dockerfile.github -t indirect .`.

## Quick start (from source)

Requirements: **Bun 1.4.4** (pinned in CI and Docker). Building the Indirect
Code daemon also needs **Go 1.26.11** and `CGO_ENABLED=1` (for the prebuilt
`quickjs-ng` static archives); the build scripts resolve and SHA-256-verify the
pinned **Zig 0.17.0** toolchain automatically (`bun run toolchains:vendor`
prefetches toolchains for offline builds). Docker users need neither Go nor Zig.

```bash
bun install
bun run build:web             # SPA into dist/, committed daemon releases into dist/r/
cp .env.example .env          # set INDIRECT_SECRET, ADMIN_EMAIL, ADMIN_PASSWORD, PUBLIC_URL
bun start                     # http://localhost:3000
```

`bun run build` also cross-builds the daemon for Linux, macOS and Windows
(`amd64`/`arm64`). `bun run build:daemon` builds only the current host's daemon.
For development, `bun run dev` serves the backend on `:3000` and
`bun run dev:web` serves the SPA with live reload on `:5700`.

## Using the gateway

Point any OpenAI or Anthropic client at the gateway and use a `gw_` key instead
of the real provider key:

```bash
export INDIRECT_KEY="gw_..."

curl http://localhost:3000/openai/v1/chat/completions \
  -H "Authorization: Bearer $INDIRECT_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model":"your-model-id","messages":[{"role":"user","content":"Hello"}]}'

curl http://localhost:3000/anthropic/v1/messages \
  -H "x-api-key: $INDIRECT_KEY" \
  -H "anthropic-version: 2023-06-01" \
  -H "Content-Type: application/json" \
  -d '{"model":"your-model-id","max_tokens":256,"messages":[{"role":"user","content":"Hello"}]}'
```

The `/openai/v1/*` and `/anthropic/v1/*` prefixes pin the wire protocol for
clients that need one unambiguous base URL. Bare `/v1/*` is also served and
infers the protocol from the endpoint (and from the auth header for
`/v1/models`). `GET /v1/models` lists what the key may use: the registry in
router mode, the upstream catalog in pass-through mode.

## Gateway

### Protocol proxy

- OpenAI-compatible: Chat Completions, Completions, Responses, Embeddings and
  Models (`/openai/v1/...` or `/v1/...`).
- Anthropic-compatible: Messages, token counting and Models
  (`/anthropic/v1/...` or `/v1/...`).
- One registered model can serve all three surfaces: a unified Gateway IR
  translates between OpenAI Chat, OpenAI Responses and Anthropic Messages —
  including reasoning efforts and multimodal `tool_result` images — when the
  upstream provider speaks another protocol.
- SSE streams are relayed incrementally with backpressure, keepalive pings and
  cancellation, never buffered. Request bodies support up to 32 MiB by default
  (`LIMIT_PROXY_BODY_BYTES`) for multimodal payloads; bytes stay untouched
  except for the OpenAI streaming `stream_options.include_usage` hint, injected
  only when the client did not send it.
- Token accounting keeps input, cached input, cache writes and output separate
  (with `btdby4-wasm` synchronous fallback estimation only when an upstream
  reports all-zero usage on non-empty output). Pricing is frozen onto each
  request when admitted, so later registry edits never reprice settled usage.
- Upstream error bodies pass through byte-for-byte only when they are
  same-protocol JSON; cross-protocol or non-JSON bodies (HTML interstitials,
  plain-text banners) are re-enveloped to match the client's protocol. Failover
  attempts are exposed as `x-gateway-attempts`; retryable limits carry
  `Retry-After`. Token counting is free and does not consume allowance.
- Per-IP, per-key and per-account buckets, a bounded admission queue, and a
  per-provider/capability circuit breaker protect the process and upstreams.

### Models, routing and failover

- Providers may expose OpenAI-compatible, Anthropic-compatible and Responses
  API capabilities, each with its own base URL and auth style (`Bearer` or
  `x-api-key`). A provider can hold several keys, ordered by priority; keys are
  never auto-disabled, only explicitly disabled by an administrator.
- Creating or syncing a provider imports its `/models` list into the registry
  (tolerant of OpenAI, Anthropic and OpenRouter-style payloads; re-syncing
  never overwrites admin edits). Optional OpenRouter lookup fills in missing
  pricing and metadata.
- Registry entries carry context/output limits, modalities, pricing, reasoning
  efforts, aliases and an ordered **failover chain** of provider/model targets.
- Per-model **tool-call recovery modes** (`native`, `fallback` [default],
  `workaround`, `own`) handle open-source upstreams that leak tool calls as
  markup: `fallback` passively recovers Xiaomi XML, MiniMax `<invoke>`,
  Hermes/Qwen JSON, DeepSeek DSML and fenced ```` ```tool_call ```` blocks
  without touching native `tool_calls`; `workaround` and `own` actively deliver
  tool schemas in-band for models with unreliable native function calling.
- **Routing mode** switches the proxy between `passthrough` (model names
  forwarded untouched, the default) and `router` (strict: unknown models 404,
  aliases rewrite to the registered upstream id, and `/v1/models` is served
  from the registry).
- Model access policies can be scoped to financial projects, so a project only
  sees and uses the models granted to it. Administrators are exempt.
- Failover happens only before the first byte reaches the client. Billing,
  auth, rate-limit, transient and model-not-found failures may advance the
  request; other 4xx errors are returned as-is. A short-lived sticky winner per
  routing lane avoids re-trying a known-bad candidate first.

### Billing and spend controls

Billing is an allowance system, not a payment processor: there is no checkout,
invoice or subscription flow. Plans and financial projects are optional: an
account without a plan is unlimited, and keys are personal until associated
with a project.

- **Plans** set a monthly USD allowance per account, with optional weekly and
  five-hour session distribution windows. All keys and protocols of an account
  share the same cap. A plan or key can be unlimited; zero blocks new billable
  work.
- **Keys** can add independent daily and lifetime USD caps, RPM and concurrency
  limits, expiration and optional financial-project association.
- **Financial projects and cost centers** add optional shared monthly/lifetime
  ceilings. Admissions reserve account, key, project and cost-center holds
  atomically; a request settles against the scopes captured when it was
  admitted, so renaming or reorganizing never reclassifies history.
- Admission and settlement use integer nanodollars and BigInt arithmetic, with
  bounded image-token reservations and exact reconciliation for client-cancelled
  (`499`) and upstream-interrupted (`502`) streams. Pending holds survive
  crashes and are recovered conservatively.
- Administrators can grant one-off weekly/session resets that the user redeems
  explicitly. A reset never changes monthly spend, key caps or renewal times.
- Financial visibility is configurable per installation and per user (`usd`,
  `percent` or `hidden`), independently from model-price visibility. A finite
  plan whose amounts are hidden is still finite and is not rendered as
  unlimited. A sanitized quota endpoint (`/api/indirect-code/quota`) lets
  connected daemons inspect allowance status without exposing hidden amounts.

### Usage analytics

- Date-bounded charts, heatmaps, comparisons, breakdowns, filters and a
  per-request history with the same window and filters.
- Ingestion writes events and minute/hour/day/month rollups in one SQLite
  transaction. Long ranges read monthly/daily aggregates; detailed events are
  retained for `USAGE_EVENT_RETENTION_DAYS` (default 400) while daily and
  monthly totals stay independent of raw retention.
- Scoped analytics run on CPU-aware worker threads with their own read-only
  connections, bounded queues and deadlines, plus a bounded in-process result
  cache. Identical in-flight requests share one job; saturation returns a
  normal retryable dashboard error.
- Grid pages request summaries separately from rows, so long windows do not
  materialize result sets they will not render.

### Users, roles and authentication

- Accounts are invite-only: only administrators create users. A new user can
  receive an invite email (or a copyable setup link when SMTP is not
  configured).
- Roles: `admin`, `project_manager` and `user`. Project managers only act on
  the financial scopes where they hold a manager membership; out-of-scope
  reads and writes return 404.
- Password login with PBKDF2-SHA256 hashing, optional TOTP 2FA with
  anti-replay, single-use recovery codes, step-up verification for sensitive
  password/2FA/credential changes, Google sign-in, session listing and
  revocation, brute-force lockouts and no account enumeration in errors.
- Corporate OIDC sign-in with authorization code + PKCE, nonce/state binding,
  issuer/audience/signature validation and bounded JWKS/discovery fetching.
  Administrators can require managed SSO and administrator MFA; an account is
  only linked to a corporate identity by an explicit, verified bind.
- Bulk import accepts a bounded CSV or JSON batch (500 users / 256 KiB) with a
  preview, row errors, atomic commit and replayable batch IDs. It creates no
  passwords and sends no notifications.
- Every sensitive mutation writes an audit record in the same transaction (or
  rolls back). Audit captures actor, action, target, time, correlation and
  context without secrets.

### Security

- Upstream provider keys are encrypted at rest with AES-256-GCM under
  `INDIRECT_SECRET`; decrypted values never reach API responses or logs.
- `gw_` keys are stored as SHA-256 hashes for lookup, with an encrypted copy
  when the owner or an administrator is allowed to reveal them; every reveal is
  audited.
- Strict CSP, `nosniff` and frame headers on every response, a
  path-traversal-protected static server with precompressed Brotli/gzip LRU
  caching, an origin allow-list and request-body caps.
- Centralized SSRF-safe external fetching (`server/safe-fetch.ts`) with DNS
  pre-resolution, loopback/RFC1918/link-local/metadata IP blocking and redirect
  re-validation, plus a Web Push endpoint vendor allowlist (`PUSH_EXTRA_HOSTS`).
- Live WebSocket relay authorization revalidates browser sessions and daemon
  owner status continuously, propagating revocations and account lockouts
  immediately.
- Forwarding headers are honored only from explicitly trusted proxy CIDRs
  (`TRUST_PROXY` + `TRUSTED_PROXY_CIDRS`); the edge must overwrite client
  headers.
- Capacity and financial operations are bounded: retention, analytics, backup
  and maintenance work yield between micro-transactions instead of holding the
  SQLite writer for an unbounded run.

### Administration and operations

The admin area covers organization-wide settings:

- **Providers** — base URLs, auth styles, keys, connection test and model sync.
- **Models** — registry CRUD, aliases, failover chains, tool-call recovery
  modes, pricing, capabilities, model policies and routing mode.
- **Users / Plans / Financial policies / All keys / Audit** — account
  lifecycle, password and 2FA resets, session revocation, plan assignment,
  financial visibility overrides and financial-project association.
- **Organization** — installation-wide financial defaults, corporate
  authentication, operations/backups and bulk import.
- **Global stats** — cross-user usage and model/provider breakdowns.
- **Operations** — backups (list/create/verify/delete), backup status and
  operational metrics.
- **Metrics** — `GET /api/admin/metrics` returns JSON for HTTP status classes,
  latency percentiles per route family, active/admitted requests, analytics
  workers, SQLite contention/checkpoints, retention and backups. A read-only
  `GATEWAY_METRICS_TOKEN` (32+ characters) can scrape it without admin access.
- **Health** — `GET /api/health` (liveness) and `GET /api/ready` (readiness).
- **Backups** — consistent `VACUUM INTO` snapshots with a manifest and hashes,
  verified in worker threads. Restore is an offline CLI operation into a new or
  empty directory; it never restores over a live installation.

## Indirect Code

Indirect Code is an agent workspace in the dashboard (`#/code`). The agent does
not run in the gateway: each machine runs `indirect-code-daemon`, a single Go
binary that owns its projects, sessions, transcripts, configuration and files.
The browser reaches that daemon through the gateway's compressed WebSocket
relay. The daemon only makes outbound connections, so the host needs no open
inbound ports.

### Connecting a host

Open **Indirect Code → Connect a host** and run the one-line installer shown
for Linux/macOS or Windows. The pairing token is valid for about 15 minutes;
the installer downloads the matching daemon release from the gateway's `/r/`
assets, connects it, and keeps it running in the background. The handshake
registers the host with a persistent daemon token and a dedicated gateway API
key, so agent traffic is metered and billed like any other key. Disconnecting a
host revokes that access; the host's files stay on the host.

### Modes and workspace UX

- **Modes** — five built-in modes defined as skills: **Build** (implement and
  validate), **Plan** (read-only exploration and planning), **Learning**
  (guided Socratic hints, read-only), **Swarm** (multi-agent coordinator over a
  shared board) and **Talk** (conversational research + Generative UI, no
  workspace access). Custom skills can define additional modes.
- **Sessions and projects** — multiple hosts, projects and conversations;
  cross-session LSM-BM25F full-text search; pinned sessions; cross-device
  unread attention watermarks; inline turn file-change diffs
  (`TurnChangesBalloon`); `@` file mentions; fork, edit-and-resend and
  regenerate; and mid-turn message staging with three delivery modes (`queue`,
  `steer` on next step, or `interrupt`).
- **Slash commands** — `/auto`, `/ask`, `/full` (with `/jail` and `/unjail`
  aliases), `/compact`, `/clear`, `/plugins`, `/mcp`, `/skills`, `/model`,
  `/reasoning`, `/help`, plus commands registered by installed plugins.
- **Models, reasoning and appearance** — the model picker lists the gateway
  registry (subject to the user's model policy) with 7 reasoning-effort levels
  (`none`, `minimum`, `low`, `medium`, `high`, `xhigh`, `max`). Supports light,
  dark, high-contrast and system themes across 8 accent colors, configurable
  conversation width, browser back-navigation history, PWA installability and
  Web Push turn-finished notifications.

### Agent tools, PDF/vision and context

- **Workspace, web and script tools** — `read`, `write`, `edit`, `glob`,
  `search`, `inspect` (structured tree with sizes, line counts and git status),
  `bash` (embedded `unish`), `exec_script` (embedded QuickJS with `$` shell
  helper), `fetch_url`, `search_web`, `todo`, `question`, `use_skill` and
  background job controls (`bg_check`, `bg_await`, `bg_cancel`).
- **Native offline PDF ingestion and vision** — reading a PDF (up to 250 MiB)
  uses an embedded **PDFium WASM** engine (`wazero`) to extract Markdown,
  embedded images and rendered page PNGs into a content-addressed read-only
  cache (`pdf_cache/`), transcribing visual/scanned pages with a vision
  subagent. `read` supports full-resolution **image region zoom** and high-DPI
  (up to 600 DPI) **PDF vector region zoom**. `inspect_images` batches up to 64
  images, crops or PDF pages inside an isolated vision subagent with labeled
  3×3 comparison contact sheets. The dashboard provides a fullscreen zoom/pan
  `ImageLightbox` and client-side Office document conversion (`pandoc.wasm` for
  `.docx`/`.odt`/`.epub`/`.rtf`/`.ipynb`).
- **KV-cache-aligned context management** — automatic and manual compaction use
  an append-only **LSM FoldBlock** pipeline (Tier-1 ~45K-token blocks and
  Tier-2 rollups) with deterministic Tombstone headers, monotonic `ViewLatch`
  tool-output pruning to preserve upstream KV-cache prefix hits, lossless
  arrival spill (>20 KiB) to `brain/`, and a sliding visual digest window for
  images. Paired with `session_history` (BM25 search + raw turn recall),
  `explore` (in-process read-only research subagent) and an interactive Context
  Meter showing token mix and cache hit rate.

### Multi-agent orchestration (Subagents & Swarm Mode)

- **Subagents** — the `subagents` skill provides `invoke_subagent`,
  `send_message`, `await_subagents`, `manage_subagents` and `message_user` with
  built-in `general`, `explore` (read-only) and `self` profiles (or any
  installed skill), up to nesting depth 2. Supports three workspace isolation
  modes: `inherit` (shared directory), `share` (detached git worktree) and
  `branch` (isolated local git clone). Child sessions appear live in the
  dashboard with full-screen inspection, approval handling and direct
  model/skill editing.
- **Swarm Mode** — coordinates persistent worker agents (plus an internal
  read-only stall monitor) over a durable append-only message board
  (`board.jsonl`, channels, `@mention` wake routing, shared `swarm_plan`,
  `$SWARM_SCRATCH` and live model hot-swap via `swarm`, `post_message`,
  `read_board`, `swarm_wait`, `swarm_plan`). Includes a 4-tab **Swarm Panel**
  (**Overview**, **Board**, **Members** and **Graph** replay visualization).

### Extensibility: Skills, MCP, Plugins and Rules

- **Skills** — JavaScript ES modules stored under `<slot>/skills/` (polled for
  live reload) alongside built-in modules covering the five modes, subagents,
  swarm and Generative UI. Modules compose one another with standard imports
  (`import base from "skill:..."`) and spread/concatenation, evaluated inside a
  restricted zero-I/O QuickJS sandbox with no file, process, network or
  dynamic-code access. Managed directly in the dashboard's **Skills Manager**
  (CRUD, icon picker, live JS preview, per-skill usable overrides).
- **MCP (Model Context Protocol)** — built-in pure-Go client supporting
  **stdio** and **Streamable HTTP** transports, lazy schema caching
  (`call_mcp_tool`, `mcp_tool_schema`, `list_resources`, `read_resource`) or
  eager preloading, per-tool allow/deny policies, SSRF guards and full **OAuth
  2.1 + PKCE** (CIMD, Dynamic Client Registration and manual clients) via the
  gateway's stateless `/api/indirect-code/mcp/oauth/callback` and
  `client-metadata.json` endpoints.
- **Plugins and always-on rules** — `plugin.json` packages bundle skills,
  `mcp_config.json` servers, `rules/AGENTS.md`, secrets/variables and slash
  commands; installable globally or per-workspace from a local directory, HTTPS
  Git repository or archive. Always-on `AGENTS.md` rules load with trusted
  global vs untrusted repository separation and a 20,000-token budget.

### Generative UI

- Interactive TSX/React widgets rendered inline in the transcript via
  header-only `generative_ui` fences (`widget_id:`, `placeholder:`, `state:`),
  with source stored in the session widget store via `widget_set`,
  `widget_list`, `widget_lint`, `widget_read` and `widget_edit` (available by
  default in Talk and opt-in via `generative_ui_agentic` in agentic modes, plus
  11 built-in domain craft subskills).
- Every `widget_set` runs server-side linting (`POST /api/indirect-code/gen-ui/lint`):
  sucrase + source-map compilation → AST sandbox-escape audit → smoke render
  and optional test execution inside an isolated pinned **Obscura `0.2.5`**
  stealth browser (auto-downloaded with SHA-256 verification into
  `DATA_DIR/obscura`; `OBSCURA_PATH` and `OBSCURA_ARCHIVE` support offline
  installs), returning original-source code frames on errors.
- Sandboxed `allow-scripts` opaque-origin iframes ship 7 vendored offline ESM
  libraries (`d3`, `gsap`, `chart.js`, `three`, `leaflet`, `cannon-es`,
  `matter-js`), an SSRF-protected image proxy (`/api/indirect-code/gen-ui/img`),
  an **embedded AI SDK** (`window.__gu.ai` routed through the gateway's billing
  and model policy), dynamic composer attachments (`window.__gu.attach`), and
  explicit `window.__gu.saveState()` persistence.

### Local voice dictation

- Push-to-dictate directly in the composer runs **100% locally in the browser**
  using `AudioWorklet` + Web Worker + `onnxruntime-web` WASM with **Parakeet
  TDT 0.6B v3** (`parakeet.js`).
- The gateway downloads the quantized ONNX weights once at boot into
  `DATA_DIR/voice-models/parakeet-tdt-0.6b-v3/` and serves them same-origin
  (`/api/indirect-code/voice/model/:file`), cached in browser IndexedDB — zero
  cloud audio uploads and zero runtime HuggingFace dependency in browser CSP.
  Supports offline provisioning (`INDIRECT_VOICE_MODEL_DIR`) or opt-out
  (`INDIRECT_SKIP_VOICE_MODEL_DOWNLOAD=1`).

### Sandbox, permissions and daemon runtime

- **Single multi-call binary** — ships for Linux, macOS and Windows
  (`amd64`/`arm64`), ~30–36 MiB per platform, with **static glibc-free Linux
  musl binaries** verified on bare Alpine. Embeds **`unish v1.2.0`** (`--sh` /
  `--sh-c`), **`quickjs-ng 0.18.0`** (`--js`), and **PDFium WASM** directly —
  no host bash, Node.js or Python installation required.
- **Unified 3-tier access and runtime jail** — sessions run in `auto`
  (sandboxed default: auto-runs safe edits/dev commands, asks on outside paths,
  secrets, network or destructive operations), `ask` (sandboxed, prompts before
  writes/commands/network) or `full` (unrestricted). Pre-tool AST shell
  classification (`mvdan.cc/sh/v3`) and runtime `unish` + QuickJS hooks enforce
  workspace/brain/tmp confinement, protected subpaths (`.git/hooks`,
  `.git/config`, `.env*`, `.indirect`, `.vscode`, SSH/private keys), SSRF
  blocks and global/session permission rules (`exec`, `fs_read`, `fs_write`,
  `net`, `tool`, `mcp`, `Deny > Allow`). Mid-execution prompts route over
  authenticated loopback IPC, pausing the 10-second `AutoBackgroundAfter` timer.
- **Crash-safe runners and actor supervision** — every `bash`/`exec_script`
  runs in a self-copied `--runner` process backed by durable
  `runners/<jobId>.state.json` and `disposition` files, GC-exempt
  `runners/out/` logs copied to `brain/` on completion, and full process-tree
  reaping (`KillTree`). After a restart, the daemon re-adopts live runners from
  state files and replays turn WALs without re-running completed jobs.
- **Storage and A/B updates** — daemon data lives under `~/.indirect-code`:
  `slots/slot-a|b/` (binary, tiered segmented v2 `sessions/` with seekable
  Zstandard cold frames, `blobs/sha256/` CAS store, `search/` LSM-BM25F index,
  `skills/`, `config.json`, `projects.json`, `mcp_oauth_tokens.json`), plus
  root `brain/`, `logs/`, `runners/`, `plugins/`, `plugin_data/`, `mcp/`,
  `rules/`, `swarms/` and `pdf_cache/`. Isolated subagent/swarm checkouts live
  under the OS user cache dir (`<UserCacheDir>/ic-sw/`). Auto-updates install
  into the inactive A/B slot from `/r/` with SHA-256 verification and automatic
  rollback.

## Architecture

```
OpenAI/Anthropic clients ── gw_ key ──▶ gateway ── real provider key ──▶ upstream providers
                                         │
browser ── HTTP + WS (deflate) ──────────┤  dashboard, REST API, gen-ui/voice, relay
                                         │
Indirect Code daemon ── outbound WS ─────┘  projects, sessions, files stay on the host
```

The gateway is a single Bun process with one SQLite database in `DATA_DIR`.
It serves the proxy surfaces, the dashboard REST API, static/voice/gen-ui
endpoints and the built SolidJS SPA, and relays selectively compressed
(`permessage-deflate`) WebSocket frames between an authenticated browser
session and a paired daemon. The relay does not persist transcript content.

**Financial projects are not Indirect Code projects.** A financial project is a
gateway billing/access scope; an Indirect Code project is a directory and
conversation workspace owned by the daemon on the host. They deliberately do
not share storage or lifecycle.

## Repository layout

| Path | Contents |
| --- | --- |
| `server/` | Bun gateway: IR proxy, tool-call recovery, auth/OIDC, billing, analytics, audit, relay, gen-ui lint/AI/image proxy, voice model hosting, SSRF fetch, backups |
| `web/` | SolidJS + Tailwind v4 dashboard, design system (`web/src/ds/`) and Indirect Code workspace (Swarm, Subagents, MCP/Plugins/Skills, Voice, Lightbox) |
| `indirect-code-daemon/` | Multi-call Go daemon: actor runtime, tools, `unish` jail, QuickJS skills/`exec_script`, runners, Subagents, Swarm, MCP, Plugins, Rules, PDFium WASM, `sessionstore`, `searchindex` |
| `docs/` | Gateway billing, analytics, enterprise, capacity/validation guides and design system reference |
| `test/` | Unit, black-box integration, security and contract tests |
| `scripts/` | Build/release, Zig toolchain resolution, benchmark, fixture and Playwright browser-regression scripts |
| `plugins/` | Solid, Tailwind and Iconify build plugins |
| `build.ts` | Production SPA build; stages daemon releases under `dist/r/` |

## Configuration

Deployment configuration is environment-based; see [`.env.example`](.env.example)
for a starting point. Organization-level settings — plans, financial visibility,
corporate auth, backup schedule and similar — live in the admin UI, and the
operator docs cover every environment knob.

| Variable | Purpose |
| --- | --- |
| `INDIRECT_SECRET` | Required in production: 32+ random bytes; signs JWTs and encrypts provider credentials. Preserve it across upgrades. `INDIRECT_SECRET_FILE` reads it from a file. |
| `ADMIN_EMAIL` / `ADMIN_PASSWORD` | First-admin bootstrap; only used when no active administrator exists. Password must be at least 10 characters. |
| `PUBLIC_URL` | Absolute public URL of the dashboard; used for email links, Indirect Code pairing and MCP OAuth callback/CIMD metadata. |
| `DATA_DIR` | Directory for `gateway.db`, the development secret, backups, Obscura and voice weights. Default `./data`; mount it as a volume in Docker. |
| `PORT` / `HOST` / `STATIC_DIR` | HTTP listen port/interface (default `3000` / `0.0.0.0`) and optional built SPA directory override. |
| `TRUST_PROXY` / `TRUSTED_PROXY_CIDRS` | Honor forwarding headers only from these proxy peers. |
| `ALLOWED_ORIGINS` | CORS allow-list for the dashboard API (mainly for `dev:web`). |
| `GOOGLE_CLIENT_ID` | Enables Google sign-in; empty disables it. |
| `SMTP_*` | Invite, reset and security emails; when unset, no mail is sent and invite/reset links are returned to the administrator for copying. |
| `GATEWAY_METRICS_TOKEN` | Optional read-only bearer token (32+ chars) for `GET /api/admin/metrics`. |
| `FINANCIAL_DEFAULT_BUDGET` / `FINANCIAL_DEFAULT_SHOW_PRICES` | Installation-level financial visibility defaults (`usd` \| `percent` \| `hidden`, `true` \| `false`). |
| `OBSCURA_PATH` / `OBSCURA_ARCHIVE` | Offline binary or release archive path for the Obscura `0.2.5` Generative UI lint browser. |
| `INDIRECT_VOICE_MODEL_DIR` / `INDIRECT_SKIP_VOICE_MODEL_DOWNLOAD` | Local directory for pre-provisioned Parakeet v3 ONNX weights, or `1` to skip boot download. |
| `PUSH_EXTRA_HOSTS` | Extra allowed Web Push endpoint hostnames/patterns beyond default browser push vendors. |
| `BACKUP_*` / `INDIRECT_CODE_DATA_DIRS` | Backup directory, schedule, retention and optional daemon directories. |
| `USAGE_EVENT_RETENTION_DAYS` / `AUDIT_RETENTION_DAYS` | Detailed usage days (default 400; daily/monthly totals remain) and audit days (default 0 = retain indefinitely). |
| `UPSTREAM_TIMEOUT_*` / `PROXY_STREAM_IDLE_MS` / `LIMIT_PROXY_BODY_BYTES` | Proxy timeouts (120s/60s/180s), failover attempt cap (8) and request body cap (default 32 MiB). |
| `SQLITE_BUSY_TIMEOUT_MS` / `SQLITE_BOOT_LOCK_TIMEOUT_MS` | SQLite lock busy timeout (25 ms) and boot migration lock timeout (120 s). |
| `ANALYTICS_*`, `LIMIT_*`, `DEFAULT_KEY_*` | Analytics workers/deadlines, rate limits, concurrency and admission tuning. |
| `ZIG` / `INDIRECT_TOOLCHAIN_DIR` | Build-only overrides for the pinned Zig `0.17.0` cgo toolchain. |

## Deployment

- Terminate TLS at a reverse proxy (Caddy, nginx, Cloudflare) and set
  `PUBLIC_URL` to the HTTPS origin (required for Web Push and MCP OAuth CIMD).
  To honor forwarded IP/origin headers, set `TRUST_PROXY=true` and list only
  the real proxy peers in `TRUSTED_PROXY_CIDRS`; the edge must overwrite
  client-supplied headers.
- Persist `DATA_DIR` and `INDIRECT_SECRET`. The secret decrypts provider
  credentials and signs sessions; changing or losing it makes existing
  encrypted values unreadable. In Docker, mount `/data` as a volume.
- On first boot, the gateway automatically fetches the pinned Obscura lint
  browser (~stealth build) and Parakeet v3 ONNX voice weights into `DATA_DIR`.
  For air-gapped deployments, pre-provision them via `OBSCURA_PATH` /
  `OBSCURA_ARCHIVE` and `INDIRECT_VOICE_MODEL_DIR` (or set
  `INDIRECT_SKIP_VOICE_MODEL_DOWNLOAD=1`).
- `GET /api/health` is liveness; `GET /api/ready` is readiness. Point the
  container/load-balancer probes at them; both bypass the public IP bucket.
- Backups are produced from the admin UI or built-in schedule and stored under
  `BACKUP_DIR` (default `DATA_DIR/backups`). Snapshots include a manifest,
  hashes and the secret needed to decrypt credentials, so protect them and keep
  an off-host copy. Restore is an offline CLI operation into a new or empty
  directory: `bun scripts/restore-gateway-backup.ts --snapshot=... --destination=...`.
- Upgrades replace the checked-out release and restart the process: run
  `bun install` and `bun run build:web` (or rebuild the Docker image), then
  start it again. SQLite migrations run at boot and are append-only; take a
  verified backup before a major upgrade.
- Capacity, retention and the manual enterprise qualification workflow are
  documented in [docs/gateway-enterprise.md](docs/gateway-enterprise.md) and
  [docs/gateway-enterprise-checklist.md](docs/gateway-enterprise-checklist.md).

## Development

Prerequisites: **Bun 1.4.4**; **Go 1.26.11** and the pinned **Zig 0.17.0**
toolchain (`CGO_ENABLED=1`) for daemon builds; Playwright/Chromium for the
external browser regressions (the financial UI script runs under Node 22).

```bash
bun run lint                  # ESLint + unused-export check
bun run typecheck             # tsc --noEmit
bun test                      # unit, black-box integration and security suites
bun run build:web             # production SPA build
bun run build:daemon          # build current host daemon via pinned Zig
bun run toolchains:vendor     # prefetch Zig toolchains for offline builds
bun run bench                 # direct-vs-proxied load benchmark
bun run fake-upstream         # standalone fake provider on :3399

cd indirect-code-daemon
CGO_ENABLED=1 go test ./...   # daemon suites (needs Go 1.26.11 + Zig 0.17.0)
```

`test/openrouter-integration.test.ts` ships a live OpenRouter smoke suite
(real catalog, streaming and non-streaming inference, rejected-credential
handling). It runs when `OPENROUTER_API_KEY` is present, which Bun loads from
the gitignored `.env`; `OPENROUTER_BASE_URL` overrides the API root and
`OPENROUTER_TEST_MODEL` the smoke model (default: `openrouter/free`). Without a
key those tests skip, so `bun test` stays offline. Never commit the key.

Browser UI checks are external Playwright scripts (such as
`scripts/test-indirect-transcript-ui.ts`, `scripts/test-indirect-swarm-ui.ts`,
`scripts/test-indirect-plugins-ui.ts` and `scripts/test-gateway-billing-ui.ts`).
They require a built SPA, a Playwright installation and a Chromium binary via
`PLAYWRIGHT_MODULE` and `CHROMIUM_PATH`. Full-stack real-model scenarios
(background turns, compaction, Generative UI) additionally require the daemon
binary and an upstream API key.

### CI and releases

`.github/workflows/ci.yml` runs the gateway gates, 11 Playwright UI regression
suites, daemon protocol lifecycle tests, native Go suites across all 6
OS/architecture targets (`linux`, `darwin`, `windows` × `amd64`, `arm64`),
real executable A/B update and rollback tests (`test-indirect-handoff-e2e.ts`),
a Linux static musl/glibc-free + embedded `--sh-c` proof on bare Alpine, and
the Go race detector. `.github/workflows/enterprise-qualification.yml` is a
separate, manual capacity gate whose results are documented in
[`docs/gateway-enterprise-checklist.md`](docs/gateway-enterprise-checklist.md).

Releases are tag-driven: `vX.Y.Z` for the gateway and `ind-vX.Y.Z` for
Indirect Code. The release workflow runs the full CI gate, builds and verifies
the daemon artifacts for every supported platform, publishes a GitHub Release,
and commits the refreshed `indirect-code-daemon/dist/` back to `main`; gateways
serve those assets at `/r/` for host installs and updates.

## Documentation

- [Gateway billing](docs/gateway-billing.md) — USD plans, budgets, financial
  projects, resets and settlement semantics.
- [Gateway analytics](docs/gateway-analytics.md) — date windows, filters,
  rollups, caching, retention and benchmark commands.
- [Gateway enterprise](docs/gateway-enterprise.md) — roles, financial scopes,
  corporate auth, bulk import, audit, metrics, backups and offline restore.
- [Enterprise validation checklist](docs/gateway-enterprise-checklist.md) —
  capacity and qualification evidence and remaining scenarios.
- [Design system](docs/design-system.md) — SolidJS UI tokens, themes, accents
  and WAAPI spring motion architecture.
- [AGENTS.md](AGENTS.md) — architecture invariants, daemon contracts and
  contributor notes.

## License

[MIT](LICENSE)
