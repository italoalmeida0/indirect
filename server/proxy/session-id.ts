/**
 * Conversation session-id resolution and Command Code upstream header policy.
 *
 * Command Code's Provider API (`/provider/v1`) requires a stable per-conversation
 * `CommandCode-Session-Id` header on `/chat/completions`, `/responses`, and
 * `/messages` (otherwise HTTP 400 `session_id_required`), and its MOAT API
 * (`/inference/v1`) uses it for prompt-cache routing/pricing.
 *
 * Resolution priority (strictly read-only on request bodies):
 *   1. Explicit client session headers (`CommandCode-Session-Id`, `X-Session-Id`,
 *      `Session-Id`, `session_id`, `X-Claude-Code-Session-Id`, `X-Opencode-Session`,
 *      `Conversation-Id`, etc.).
 *   2. Explicit conversation/session fields in the JSON body (`prompt_cache_key`,
 *      `conversation`, `metadata.session_id`, Claude Code / Indirect Code
 *      session-shaped `metadata.user_id`).
 *   3. Stateful `/v1/responses` `previous_response_id` chain lookup (bounded LRU).
 *   4. Deterministic conversation-prefix fingerprint scoped to the gateway tenant
 *      (`tenantScope`, optional end-user scope, immutable first system block, and
 *      first user message) so generic multi-turn clients without session headers
 *      still reuse the exact same ID across turns 1..N for KV cache hits.
 *   5. Fresh random UUID fallback when a request has no conversational prefix.
 */

import type { Proto } from "../db";

export const COMMAND_CODE_SESSION_HEADER = "CommandCode-Session-Id";
const MAX_SESSION_ID_LENGTH = 256;
const MAX_SNIPPET_CHARS = 4096;
const MAX_LEARNED_PROVIDERS = 512;
const MAX_RESPONSE_CHAIN_ENTRIES = 10_000;
const RESPONSE_CHAIN_TTL_MS = 24 * 60 * 60 * 1000;

/** Incoming client headers that carry a conversation/session identifier, in
 *  descending priority order. Covers Command Code, Indirect Code, Claude Code,
 *  Codex, OpenCode, Kilo Code, Goose, MiMo Code, DeepSeek Harness, and generic
 *  OpenAI/Anthropic clients. */
const CLIENT_SESSION_HEADERS = [
  "commandcode-session-id",
  "x-session-id",
  "session-id",
  "session_id",
  "x-indirect-session-id",
  "x-claude-code-session-id",
  "x-opencode-session",
  "x-opencode-session-id",
  "conversation-id",
  "x-conversation-id",
  "openai-conversation-id",
  "x-client-session-id",
  "x-anthropic-session-id",
  "x-goose-session-id",
  "x-kilo-session-id",
] as const;

/** Conversational endpoints where Command Code expects `CommandCode-Session-Id`. */
const CONVERSATIONAL_UPSTREAM_PATHS = new Set([
  "/chat/completions",
  "/responses",
  "/messages",
]);

/** Providers discovered dynamically via a `400 session_id_required` response
 *  (covers custom proxy URLs or aliases that do not mention Command Code). */
const learnedCommandCodeProviders = new Set<string>();

/** Bounded LRU+TTL map from `${tenantScope}\0${responseId}` -> sessionId so
 *  multi-turn `/v1/responses` chains using `previous_response_id` stay on the
 *  exact same `CommandCode-Session-Id`. */
const responsesChainSessions = new Map<string, { sessionId: string; expiresAt: number }>();

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const SESSION_SHAPED_ID_RE = /^(?:sess[_-]|s[_-]|app[_-]|swarm[_-]|ind[_-]|conv[_-]|thread[_-]|chat[_-]|sub[_-]|session[_-])/i;
const CLAUDE_CODE_SESSION_RE = /(?:^|[_-])session[_-]([A-Za-z0-9._-]{4,128})$/i;
const COMMAND_CODE_NAME_RE = /command[\s_-]*code/i;
const PRINTABLE_ASCII_TOKEN_RE = /^[\x21-\x7E]+$/;

function sha256Hex(input: string): string {
  return Bun.CryptoHasher.hash("sha256", input, "hex");
}

/** Validate/normalize a raw session identifier into printable ASCII <= 256 chars.
 *  Well-formed visible ASCII tokens (UUIDs, `sess_...`, etc.) pass through
 *  verbatim; over-long or non-ASCII/whitespace strings collapse to a
 *  deterministic `ind-sid-<hex>` hash. Empty/blank values return null. */
export function sanitizeCommandCodeSessionId(raw: string | null | undefined): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  if (trimmed.length <= MAX_SESSION_ID_LENGTH && PRINTABLE_ASCII_TOKEN_RE.test(trimmed)) {
    return trimmed;
  }
  return `ind-sid-${sha256Hex(trimmed).slice(0, 48)}`;
}

export function isConversationalUpstreamPath(upstreamPath: string): boolean {
  return CONVERSATIONAL_UPSTREAM_PATHS.has(upstreamPath);
}

/** True when a provider/base URL is a Command Code endpoint (Provider API
 *  `/provider/v1`, MOAT API `/inference/v1`, `*.commandcode.*` host, provider
 *  named "Command Code", or dynamically learned after `session_id_required`). */
export function isCommandCodeProvider(opts: {
  baseUrl?: string | null;
  providerName?: string | null;
  providerId?: string | null;
}): boolean {
  if (opts.providerId && learnedCommandCodeProviders.has(opts.providerId)) {
    return true;
  }
  const rawUrl = (opts.baseUrl ?? "").trim();
  if (rawUrl) {
    try {
      const parsed = new URL(rawUrl);
      const host = parsed.hostname.toLowerCase();
      const pathname = parsed.pathname.toLowerCase().replace(/\/+$/, "");
      if (host === "commandcode.ai" || host.endsWith(".commandcode.ai") || host.includes("commandcode")) {
        return true;
      }
      if (
        pathname === "/provider/v1" ||
        pathname.endsWith("/provider/v1") ||
        pathname === "/inference/v1" ||
        pathname.endsWith("/inference/v1")
      ) {
        return true;
      }
    } catch {
      const lower = rawUrl.toLowerCase();
      if (lower.includes("commandcode") || lower.includes("/provider/v1") || lower.includes("/inference/v1")) {
        return true;
      }
    }
  }
  if (opts.providerName && COMMAND_CODE_NAME_RE.test(opts.providerName)) {
    return true;
  }
  return false;
}

/** Remember a provider that returned HTTP 400 `session_id_required` so all
 *  subsequent requests attach `CommandCode-Session-Id` on the first try. */
export function rememberCommandCodeProvider(providerId: string | null | undefined): void {
  if (!providerId) return;
  if (learnedCommandCodeProviders.has(providerId)) return;
  if (learnedCommandCodeProviders.size >= MAX_LEARNED_PROVIDERS) {
    const oldest = learnedCommandCodeProviders.values().next().value;
    if (oldest !== undefined) learnedCommandCodeProviders.delete(oldest);
  }
  learnedCommandCodeProviders.add(providerId);
}

/** True when an upstream HTTP 400 error indicates a missing/invalid Command Code
 *  session header (unbilled per Command Code's API contract). */
export function isSessionIdRequiredError(status: number, errBody: string): boolean {
  if (status !== 400 || !errBody) return false;
  const lower = errBody.toLowerCase();
  return (
    lower.includes("session_id_required") ||
    (lower.includes("commandcode-session-id") && (lower.includes("required") || lower.includes("missing")))
  );
}

export function rememberResponsesChainSession(
  tenantScope: string,
  responseId: string | null | undefined,
  sessionId: string | null | undefined,
  now = Date.now(),
): void {
  const rid = typeof responseId === "string" ? responseId.trim() : "";
  const sid = sanitizeCommandCodeSessionId(sessionId);
  if (!rid || !sid) return;
  const key = `${tenantScope}\0${rid}`;
  // Refresh recency in Map iteration order.
  responsesChainSessions.delete(key);
  responsesChainSessions.set(key, { sessionId: sid, expiresAt: now + RESPONSE_CHAIN_TTL_MS });
  if (responsesChainSessions.size > MAX_RESPONSE_CHAIN_ENTRIES) {
    const oldest = responsesChainSessions.keys().next().value;
    if (oldest !== undefined) responsesChainSessions.delete(oldest);
  }
}

function lookupResponsesChainSession(
  tenantScope: string,
  previousResponseId: string | null | undefined,
  now = Date.now(),
): string | null {
  const rid = typeof previousResponseId === "string" ? previousResponseId.trim() : "";
  if (!rid) return null;
  const key = `${tenantScope}\0${rid}`;
  const hit = responsesChainSessions.get(key);
  if (!hit) return null;
  if (hit.expiresAt <= now) {
    responsesChainSessions.delete(key);
    return null;
  }
  // Touch recency.
  responsesChainSessions.delete(key);
  responsesChainSessions.set(key, hit);
  return hit.sessionId;
}

/** Extract the response id from a buffered `/v1/responses` JSON payload. */
export function extractResponsesIdFromJson(respText: string): string | null {
  if (!respText) return null;
  try {
    const parsed = JSON.parse(respText) as Record<string, unknown>;
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
      if (typeof parsed.id === "string" && parsed.id.trim()) return parsed.id.trim();
      const nested = parsed.response;
      if (nested && typeof nested === "object" && !Array.isArray(nested)) {
        const nid = (nested as Record<string, unknown>).id;
        if (typeof nid === "string" && nid.trim()) return nid.trim();
      }
    }
  } catch {
    /* non-JSON or malformed */
  }
  return null;
}

/** Extract the response id from early `/v1/responses` SSE chunks (e.g. the
 *  opening `response.created` event). Scans bounded head text only. */
export function extractResponsesIdFromSseChunk(sseHead: string): string | null {
  if (!sseHead) return null;
  const lines = sseHead.split(/\r?\n/);
  for (const line of lines) {
    if (!line.startsWith("data:")) continue;
    const payload = line.slice(5).trim();
    if (!payload || payload === "[DONE]") continue;
    const id = extractResponsesIdFromJson(payload);
    if (id) return id;
  }
  return null;
}

function asRecord(v: unknown): Record<string, unknown> | null {
  return v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
}

/** Extract a session identifier from Anthropic `metadata.user_id` when it
 *  carries a per-session value (Claude Code JSON/suffix or Indirect Code
 *  session/cache ids). Plain static user ids return null so they scope the
 *  prefix fingerprint instead of collapsing all conversations into one bucket. */
function extractSessionFromMetadataUserId(raw: unknown): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;

  if (trimmed.startsWith("{") && trimmed.endsWith("}")) {
    try {
      const parsed = asRecord(JSON.parse(trimmed));
      if (parsed) {
        const sid = parsed.session_id ?? parsed.sessionId ?? parsed.conversation_id ?? parsed.conversationId;
        if (typeof sid === "string") {
          const clean = sanitizeCommandCodeSessionId(sid);
          if (clean) return clean;
        }
      }
    } catch {
      /* not JSON */
    }
  }

  const claudeMatch = CLAUDE_CODE_SESSION_RE.exec(trimmed);
  if (claudeMatch?.[1]) {
    const clean = sanitizeCommandCodeSessionId(claudeMatch[1]);
    if (clean) return clean;
  }

  if (UUID_RE.test(trimmed) || SESSION_SHAPED_ID_RE.test(trimmed)) {
    return sanitizeCommandCodeSessionId(trimmed);
  }

  return null;
}

function extractExplicitBodySessionId(bodyJson: Record<string, unknown> | null): string | null {
  if (!bodyJson) return null;

  // OpenAI Chat / Responses prompt_cache_key.
  if (typeof bodyJson.prompt_cache_key === "string") {
    const clean = sanitizeCommandCodeSessionId(bodyJson.prompt_cache_key);
    if (clean) return clean;
  }

  // OpenAI Responses `conversation` (string id or `{ id: string }`).
  if (typeof bodyJson.conversation === "string") {
    const clean = sanitizeCommandCodeSessionId(bodyJson.conversation);
    if (clean) return clean;
  } else {
    const convObj = asRecord(bodyJson.conversation);
    if (convObj && typeof convObj.id === "string") {
      const clean = sanitizeCommandCodeSessionId(convObj.id);
      if (clean) return clean;
    }
  }

  // Metadata session fields (OpenAI / Anthropic / coding harnesses).
  const meta = asRecord(bodyJson.metadata);
  if (meta) {
    for (const key of ["session_id", "sessionId", "conversation_id", "conversationId"] as const) {
      if (typeof meta[key] === "string") {
        const clean = sanitizeCommandCodeSessionId(meta[key] as string);
        if (clean) return clean;
      }
    }
    const fromUserId = extractSessionFromMetadataUserId(meta.user_id);
    if (fromUserId) return fromUserId;
  }

  return null;
}

function appendBounded(parts: string[], chunk: string, state: { remaining: number }): void {
  if (state.remaining <= 0 || !chunk) return;
  if (chunk.length <= state.remaining) {
    parts.push(chunk);
    state.remaining -= chunk.length;
  } else {
    parts.push(chunk.slice(0, state.remaining));
    state.remaining = 0;
  }
}

/** Produce a fast, bounded, stable canonical text snippet from any OpenAI,
 *  Anthropic, or Responses message `content` field (never stringifies multi-MB
 *  base64 blobs in full). */
function extractStableContentSnippet(content: unknown, maxChars = MAX_SNIPPET_CHARS): string {
  if (typeof content === "string") {
    return content.slice(0, maxChars);
  }
  if (!Array.isArray(content)) return "";
  const parts: string[] = [];
  const state = { remaining: maxChars };
  for (const rawBlock of content) {
    if (state.remaining <= 0) break;
    if (typeof rawBlock === "string") {
      appendBounded(parts, rawBlock, state);
      appendBounded(parts, "\n", state);
      continue;
    }
    const blk = asRecord(rawBlock);
    if (!blk) continue;
    const type = typeof blk.type === "string" ? blk.type : "";
    if (typeof blk.text === "string") {
      appendBounded(parts, blk.text, state);
      appendBounded(parts, "\n", state);
      continue;
    }
    if (type === "image_url") {
      const urlObj = asRecord(blk.image_url);
      const u = typeof urlObj?.url === "string" ? urlObj.url : typeof blk.image_url === "string" ? blk.image_url : "";
      appendBounded(parts, `[img:${u.slice(0, 256)}]\n`, state);
      continue;
    }
    if (type === "image" || type === "input_image") {
      const src = asRecord(blk.source);
      const token =
        (typeof src?.url === "string" && src.url) ||
        (typeof src?.data === "string" && src.data) ||
        (typeof blk.image_url === "string" && blk.image_url) ||
        (typeof blk.file_id === "string" && blk.file_id) ||
        "";
      appendBounded(parts, `[img:${token.slice(0, 256)}]\n`, state);
      continue;
    }
    if (type === "document" || type === "file" || type === "input_file") {
      const src = asRecord(blk.source);
      const token =
        (typeof src?.url === "string" && src.url) ||
        (typeof src?.data === "string" && src.data) ||
        (typeof blk.file_id === "string" && blk.file_id) ||
        (typeof blk.filename === "string" && blk.filename) ||
        "";
      appendBounded(parts, `[file:${token.slice(0, 256)}]\n`, state);
      continue;
    }
    if (typeof blk.content === "string") {
      appendBounded(parts, `${type}:${blk.content}`, state);
      appendBounded(parts, "\n", state);
    } else if (type) {
      appendBounded(parts, `[${type}]\n`, state);
    }
  }
  return parts.join("");
}

/** Extract the immutable opening system block (first block only, ignoring
 *  per-turn dynamic system blocks such as timestamps or live workspace state). */
function extractFirstSystemSnippet(bodyJson: Record<string, unknown>, proto: Proto): string {
  // Anthropic top-level `system` (string or block array: take block 0 only).
  if (typeof bodyJson.system === "string") {
    return bodyJson.system.slice(0, MAX_SNIPPET_CHARS);
  }
  if (Array.isArray(bodyJson.system) && bodyJson.system.length > 0) {
    return extractStableContentSnippet([bodyJson.system[0]], MAX_SNIPPET_CHARS);
  }
  // Responses top-level `instructions`.
  if (typeof bodyJson.instructions === "string") {
    return bodyJson.instructions.slice(0, MAX_SNIPPET_CHARS);
  }
  // OpenAI Chat `messages` or Responses `input` leading system/developer item.
  const list =
    proto === "responses" && Array.isArray(bodyJson.input)
      ? bodyJson.input
      : Array.isArray(bodyJson.messages)
        ? bodyJson.messages
        : Array.isArray(bodyJson.input)
          ? bodyJson.input
          : null;
  if (!list) return "";
  for (const raw of list) {
    const item = asRecord(raw);
    if (!item) continue;
    const role = typeof item.role === "string" ? item.role.toLowerCase() : "";
    if (role === "system" || role === "developer") {
      if (Array.isArray(item.content) && item.content.length > 0) {
        return extractStableContentSnippet([item.content[0]], MAX_SNIPPET_CHARS);
      }
      return extractStableContentSnippet(item.content, MAX_SNIPPET_CHARS);
    }
  }
  return "";
}

/** Extract the first user turn snippet (invariant across turns 1..N of the same
 *  conversation). Falls back to the first non-system item when no user message
 *  is present. */
function extractFirstUserSnippet(bodyJson: Record<string, unknown>, proto: Proto): string {
  if (proto === "responses" && typeof bodyJson.input === "string") {
    return bodyJson.input.slice(0, MAX_SNIPPET_CHARS);
  }
  const list =
    proto === "responses" && Array.isArray(bodyJson.input)
      ? bodyJson.input
      : Array.isArray(bodyJson.messages)
        ? bodyJson.messages
        : Array.isArray(bodyJson.input)
          ? bodyJson.input
          : null;
  if (!list || list.length === 0) {
    if (typeof bodyJson.input === "string") return bodyJson.input.slice(0, MAX_SNIPPET_CHARS);
    return "";
  }
  let fallback = "";
  for (const raw of list) {
    if (typeof raw === "string") {
      if (raw.trim()) return raw.slice(0, MAX_SNIPPET_CHARS);
      continue;
    }
    const item = asRecord(raw);
    if (!item) continue;
    const role = typeof item.role === "string" ? item.role.toLowerCase() : "";
    const snippet = extractStableContentSnippet(item.content ?? item.text ?? "", MAX_SNIPPET_CHARS);
    if (role === "user" && snippet.trim()) {
      return snippet;
    }
    if (!fallback && role !== "system" && role !== "developer" && snippet.trim()) {
      fallback = snippet;
    }
  }
  return fallback;
}

interface ResolveSessionIdInput {
  req: Request;
  bodyJson: Record<string, unknown> | null;
  proto: Proto;
  /** Tenant isolation scope (e.g. gateway `keyRow.user_id || keyRow.id`). */
  tenantScope: string;
}

/** Resolve a valid, stable `CommandCode-Session-Id` for a proxied request.
 *  Always returns printable ASCII <= 256 chars (never empty). */
export function resolveConversationSessionId(input: ResolveSessionIdInput): string {
  const { req, bodyJson, proto, tenantScope } = input;

  // 1. Explicit client session headers.
  for (const headerName of CLIENT_SESSION_HEADERS) {
    const clean = sanitizeCommandCodeSessionId(req.headers.get(headerName));
    if (clean) return clean;
  }

  // 2. Explicit conversation/session fields in the JSON body.
  const explicitBody = extractExplicitBodySessionId(bodyJson);
  if (explicitBody) return explicitBody;

  // 3. Stateful `/v1/responses` chain via `previous_response_id`.
  if (bodyJson && typeof bodyJson.previous_response_id === "string" && bodyJson.previous_response_id.trim()) {
    const prevId = bodyJson.previous_response_id.trim();
    const chained = lookupResponsesChainSession(tenantScope, prevId);
    if (chained) return chained;
    return `ind-resp-${sha256Hex(`${tenantScope}\0${prevId}`).slice(0, 32)}`;
  }

  // 4. Deterministic conversation-prefix fingerprint (stable across turns 1..N).
  if (bodyJson) {
    const sysSnippet = extractFirstSystemSnippet(bodyJson, proto);
    const userSnippet = extractFirstUserSnippet(bodyJson, proto);
    if (sysSnippet.trim() || userSnippet.trim()) {
      const endUser =
        typeof bodyJson.user === "string" && bodyJson.user.trim()
          ? bodyJson.user.trim().slice(0, 256)
          : typeof asRecord(bodyJson.metadata)?.user_id === "string"
            ? String(asRecord(bodyJson.metadata)!.user_id).trim().slice(0, 256)
            : "";
      const material = `${tenantScope}\0${endUser}\0${sysSnippet}\0${userSnippet}`;
      return `ind-conv-${sha256Hex(material).slice(0, 32)}`;
    }
  }

  // 5. Fallback for empty/stateless requests.
  return crypto.randomUUID();
}

/** @test-hook Reset learned provider/response-chain maps between tests. */
export function resetSessionIdStateForTests(): void {
  learnedCommandCodeProviders.clear();
  responsesChainSessions.clear();
}
