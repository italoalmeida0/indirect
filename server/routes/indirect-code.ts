import { db, audit, inImmediateTx, type ApiKeyRow, type RemoteHostRow, type RemotePairingTokenRow, type UserRow } from "../db";
import { requireAuth } from "../auth";
import { insertPreparedKey, markKeyRevoked, prepareKey } from "../keys";
import { b64uDecode, b64uEncode, decryptSecret, encryptSecret, randomToken, sha256Hex, timingSafeEq, totpVerify, verifyPassword } from "../crypto";
import { bruteforceClear, bruteforceFail, bruteforceLocked, consumeTotpCode, dropKeyLimiter } from "../ratelimit";
import { ApiError, baseHeaders, err, hasControlCharacters, json, rateLimitError, readJsonBody, v } from "../http";
import { GATEWAY_SECRET, GOOGLE_CLIENT_ID, LIMITS, PUBLIC_URL } from "../config";
import { verifyGoogleIdToken } from "../google";
import { consumeDurableTotp, recoveryCodeHash } from "../auth-policy";
import { isBlockedAddress, isIPv4Literal } from "../safe-fetch";
import { closeDaemonSocket, disconnectDaemonSocket, isHostOnline, isHostUpdating, isSessionUsableForStream, openDaemonFileRangeStream } from "./relay";
import { publicModelEntry, routerSnapshot } from "../models";
import { allowedModels, modelAllowed } from "../model-policy";
import { financialPolicyFor, usedPercent } from "../financial-policy";
import { billingStatus, keySpend } from "../billing";
import { requireKeyProject } from "../projects";

/**
 * Indirect Code REST endpoints:
 *  - GET    /api/indirect-code/mcp/oauth/callback             -> stateless MCP OAuth popup callback (public)
 *  - GET    /api/indirect-code/mcp/oauth/client-metadata.json -> stateless MCP OAuth CIMD metadata (public HTTPS only)
 *  - GET    /api/indirect-code/models                         -> gateway model metadata (daemon token)
 *  - GET    /api/indirect-code/quota                          -> sanitized allowance quota status (daemon token)
 *  - POST   /api/indirect-code/pair                           -> generate a temporary pairing token + connect URL
 *  - POST   /api/indirect-code/connect/:token                 -> daemon handshake (exchanges pairing token for persistent host credentials + API key)
 *  - GET    /api/indirect-code/hosts                          -> list user's registered indirect-code hosts
 *  - DELETE /api/indirect-code/hosts/:id                      -> disconnect host (revokes daemon access & dedicated API key)
 */

const FILE_STREAM_TICKET_TTL_MS = 2 * 60 * 60 * 1000;

interface FileStreamTicketPayload {
  v: 1;
  u: string;
  j: string;
  fam?: string;
  h: string;
  f: string;
  s?: string;
  p?: string;
  exp: number;
}

function fileStreamHmacKey(): string {
  return sha256Hex(`indirect-file-stream-v1:${GATEWAY_SECRET}`);
}

function signFileStreamTicket(payload: FileStreamTicketPayload): string {
  const encoded = b64uEncode(new TextEncoder().encode(JSON.stringify(payload)));
  const mac = new Bun.CryptoHasher("sha256", fileStreamHmacKey()).update(encoded).digest();
  return `${encoded}.${b64uEncode(mac)}`;
}

function verifyFileStreamTicket(raw: string): FileStreamTicketPayload | null {
  const dot = raw.indexOf(".");
  if (dot <= 0 || dot >= raw.length - 1 || raw.indexOf(".", dot + 1) !== -1) return null;
  const encoded = raw.slice(0, dot);
  const sig = raw.slice(dot + 1);
  const expected = b64uEncode(new Bun.CryptoHasher("sha256", fileStreamHmacKey()).update(encoded).digest());
  if (!timingSafeEq(sig, expected)) return null;
  try {
    const parsed = JSON.parse(new TextDecoder().decode(b64uDecode(encoded))) as Partial<FileStreamTicketPayload>;
    if (
      parsed.v !== 1 ||
      typeof parsed.u !== "string" ||
      !parsed.u ||
      typeof parsed.j !== "string" ||
      !parsed.j ||
      (parsed.fam !== undefined && typeof parsed.fam !== "string") ||
      typeof parsed.h !== "string" ||
      !parsed.h ||
      typeof parsed.f !== "string" ||
      !parsed.f ||
      typeof parsed.exp !== "number" ||
      !Number.isFinite(parsed.exp) ||
      parsed.exp <= Date.now()
    ) {
      return null;
    }
    return parsed as FileStreamTicketPayload;
  } catch {
    return null;
  }
}

interface ParsedByteRange {
  hasRange: boolean;
  invalid?: boolean;
  start: number;
  end: number;
  suffix: number;
}

function parseByteRangeHeader(raw: string | null): ParsedByteRange {
  if (!raw || !raw.trim()) {
    return { hasRange: false, start: 0, end: -1, suffix: 0 };
  }
  const trimmed = raw.trim();
  if (!/^bytes=/i.test(trimmed)) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  const spec = trimmed.slice(6).trim();
  if (!spec) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  if (spec.includes(",")) {
    // RFC 9110: multi-range requests fall back to serving the full representation (200)
    // instead of rejecting with 416.
    return { hasRange: false, start: 0, end: -1, suffix: 0 };
  }
  const dash = spec.indexOf("-");
  if (dash < 0) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  const startStr = spec.slice(0, dash).trim();
  const endStr = spec.slice(dash + 1).trim();
  if (!startStr && !endStr) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  if (!startStr) {
    if (!/^\d+$/.test(endStr)) return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
    const suffix = Number.parseInt(endStr, 10);
    if (!Number.isSafeInteger(suffix) || suffix <= 0) {
      return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
    }
    return { hasRange: true, start: 0, end: -1, suffix };
  }
  if (!/^\d+$/.test(startStr)) return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  const start = Number.parseInt(startStr, 10);
  if (!Number.isSafeInteger(start) || start < 0) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  if (!endStr) {
    return { hasRange: true, start, end: -1, suffix: 0 };
  }
  if (!/^\d+$/.test(endStr)) return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  const end = Number.parseInt(endStr, 10);
  if (!Number.isSafeInteger(end) || end < start) {
    return { hasRange: true, invalid: true, start: 0, end: -1, suffix: 0 };
  }
  return { hasRange: true, start, end, suffix: 0 };
}

const SAFE_INLINE_MEDIA_TYPES = new Set([
  "application/pdf",
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/gif",
  "image/bmp",
  "image/avif",
  "video/mp4",
  "video/webm",
  "video/quicktime",
  "video/ogg",
  "video/x-matroska",
  "audio/mpeg",
  "audio/wav",
  "audio/ogg",
  "audio/mp4",
  "audio/flac",
  "audio/aac",
  "audio/opus",
]);

function safeStreamContentType(rawMime: string, isDownload: boolean): string {
  if (isDownload) return "application/octet-stream";
  const base = (rawMime || "").split(";")[0]!.trim().toLowerCase();
  if (SAFE_INLINE_MEDIA_TYPES.has(base)) {
    return base;
  }
  return "application/octet-stream";
}

function sanitizeStreamHeaderValue(raw: string, maxLen = 128): string {
  const input = raw || "";
  let out = "";
  for (let i = 0; i < input.length; i++) {
    const code = input.charCodeAt(i);
    if (code >= 32 && code < 127) {
      out += input[i];
    }
  }
  return out.trim().slice(0, maxLen);
}

function safeDownloadFilename(name: string): string {
  const cleaned = (name || "file")
    .replace(/[\r\n\0"\\]/g, "_")
    .replace(/^[/\\]+/, "")
    .trim();
  return cleaned || "file";
}

function cspSha256(content: string): string {
  return new Bun.CryptoHasher("sha256").update(content).digest("base64");
}

const MCP_OAUTH_CALLBACK_STYLE = String.raw`
:root { color-scheme: light dark; }
* { box-sizing: border-box; }
body {
  margin: 0;
  min-height: 100vh;
  display: grid;
  place-items: center;
  padding: 24px;
  font-family: system-ui, -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
  background: Canvas;
  color: CanvasText;
}
.card {
  width: 100%;
  max-width: 420px;
  padding: 24px;
  border-radius: 12px;
  border: 1px solid color-mix(in srgb, CanvasText 15%, transparent);
  background: color-mix(in srgb, Canvas 96%, CanvasText 4%);
}
h1 {
  margin: 0 0 8px;
  font-size: 16px;
  font-weight: 600;
  line-height: 1.4;
}
.detail {
  margin: 0;
  font-size: 14px;
  line-height: 1.5;
  opacity: 0.78;
  word-break: break-word;
}
.detail.error {
  opacity: 1;
  color: #c62828;
}
@media (prefers-color-scheme: dark) {
  .detail.error {
    color: #ef9a9a;
  }
}
`.trim();

const MCP_OAUTH_CALLBACK_SCRIPT = String.raw`
(function () {
  const titleEl = document.getElementById("title");
  const detailEl = document.getElementById("detail");
  function cleanText(value, maxLen) {
    if (!value) return "";
    return String(value)
      .replace(/[\u0000-\u001f\u007f]+/g, " ")
      .replace(/\s+/g, " ")
      .trim()
      .slice(0, maxLen);
  }
  function setStatus(title, detail, isError) {
    if (titleEl) titleEl.textContent = title;
    if (detailEl) {
      detailEl.textContent = detail;
      detailEl.className = isError ? "detail error" : "detail";
    }
  }

  const params = new URLSearchParams(window.location.search);
  const code = params.get("code") || undefined;
  const state = params.get("state") || "";
  const error = params.get("error") || undefined;
  const errorDescription = params.get("error_description") || undefined;

  try {
    window.history.replaceState(null, "", window.location.pathname);
  } catch (_) {}

  const payload = {
    type: "mcp_oauth_callback",
    state,
    code,
    error,
    errorDescription,
  };

  if (code || error || state) {
    if (typeof BroadcastChannel === "function") {
      try {
        const channel = new BroadcastChannel("indirect-mcp-oauth");
        channel.postMessage(payload);
        channel.close();
      } catch (_) {}
    }
    try {
      if (
        window.opener &&
        window.opener !== window &&
        typeof window.opener.postMessage === "function" &&
        window.location.origin &&
        window.location.origin !== "null"
      ) {
        window.opener.postMessage(payload, window.location.origin);
      }
    } catch (_) {}
  }

  if (error) {
    const safeError = cleanText(error, 120);
    const safeDesc = cleanText(errorDescription, 240);
    const msg = safeDesc ? safeError + ": " + safeDesc : safeError;
    setStatus(
      "Authentication failed",
      (msg || "Authorization was denied") + " — you can close this window.",
      true,
    );
    return;
  }

  if (!code) {
    setStatus(
      "Authentication incomplete",
      "No authorization code was received — you can close this window.",
      true,
    );
    return;
  }

  setStatus(
    "Authentication complete — you can close this window",
    "You can return to Indirect Code now.",
    false,
  );
  window.setTimeout(function () {
    try {
      window.close();
    } catch (_) {}
  }, 100);
})();
`.trim();

const MCP_OAUTH_CALLBACK_CSP = [
  "default-src 'none'",
  `script-src 'sha256-${cspSha256(MCP_OAUTH_CALLBACK_SCRIPT)}'`,
  `style-src 'sha256-${cspSha256(MCP_OAUTH_CALLBACK_STYLE)}'`,
  "base-uri 'none'",
  "form-action 'none'",
  "frame-ancestors 'none'",
].join("; ");

const MCP_OAUTH_CALLBACK_HTML =
  "<!doctype html>\n" +
  '<html lang="en">\n' +
  "<head>\n" +
  '  <meta charset="utf-8">\n' +
  '  <meta name="viewport" content="width=device-width, initial-scale=1">\n' +
  '  <meta name="referrer" content="no-referrer">\n' +
  "  <title>Indirect Code — Authentication</title>\n" +
  `  <style>${MCP_OAUTH_CALLBACK_STYLE}</style>\n` +
  "</head>\n" +
  "<body>\n" +
  '  <main class="card" role="status" aria-live="polite">\n' +
  '    <h1 id="title">Completing authentication…</h1>\n' +
  '    <p id="detail" class="detail">Returning to Indirect Code…</p>\n' +
  '    <noscript><p class="detail error">JavaScript is required to complete authentication.</p></noscript>\n' +
  "  </main>\n" +
  `  <script>${MCP_OAUTH_CALLBACK_SCRIPT}</script>\n` +
  "</body>\n" +
  "</html>\n";

function resolvePublicCimdOrigin(rawPublicUrl: string): string | null {
  const trimmed = rawPublicUrl.trim();
  if (!trimmed || hasControlCharacters(trimmed)) return null;
  let parsed: URL;
  try {
    parsed = new URL(trimmed);
  } catch {
    return null;
  }
  if (parsed.protocol !== "https:") return null;
  if (parsed.username || parsed.password || parsed.search || parsed.hash) return null;
  if (parsed.pathname !== "/" && parsed.pathname !== "") return null;
  const host = parsed.hostname;
  if (!host || isBlockedAddress(host)) return null;
  const bare = host.replace(/^\[|\]$/g, "").split("%")[0]!.replace(/\.+$/, "");
  if (!bare || (!isIPv4Literal(bare) && !bare.includes(":") && !bare.includes("."))) return null;
  return parsed.origin;
}

const MCP_OAUTH_CIMD_ORIGIN = resolvePublicCimdOrigin(PUBLIC_URL);

export async function handleIndirectCodeRestRoute(
  path: string,
  req: Request,
  url: URL,
): Promise<Response | null> {
  // Stateless public MCP OAuth popup callback: never reflects query params into
  // HTML; the inline script scrubs the URL and hands off via BroadcastChannel.
  if (path === "/api/indirect-code/mcp/oauth/callback" && req.method === "GET") {
    return new Response(MCP_OAUTH_CALLBACK_HTML, {
      status: 200,
      headers: {
        "Content-Type": "text/html; charset=utf-8",
        "Cache-Control": "no-store",
        "Referrer-Policy": "no-referrer",
        "X-Frame-Options": "DENY",
        "X-Content-Type-Options": "nosniff",
        "Permissions-Policy": "camera=(), microphone=(), geolocation=()",
        "Content-Security-Policy": MCP_OAUTH_CALLBACK_CSP,
      },
    });
  }

  // Stateless MCP OAuth Client ID Metadata Document (CIMD): served only when
  // PUBLIC_URL is a valid public, non-loopback https:// origin.
  if (path === "/api/indirect-code/mcp/oauth/client-metadata.json" && req.method === "GET") {
    if (!MCP_OAUTH_CIMD_ORIGIN) {
      return err(404, "MCP OAuth client metadata requires a public HTTPS PUBLIC_URL", req);
    }
    const res = json(
      {
        client_id: `${MCP_OAUTH_CIMD_ORIGIN}/api/indirect-code/mcp/oauth/client-metadata.json`,
        client_name: "Indirect Code",
        client_uri: MCP_OAUTH_CIMD_ORIGIN,
        redirect_uris: [`${MCP_OAUTH_CIMD_ORIGIN}/api/indirect-code/mcp/oauth/callback`],
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
        token_endpoint_auth_method: "none",
      },
      { req },
    );
    res.headers.set("Cache-Control", "public, max-age=3600");
    return res;
  }
  // The daemon reads the configured registry even in passthrough mode.
  // /v1/models may proxy an upstream catalog with different limits.
  if (path === "/api/indirect-code/models" && req.method === "GET") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const row = db.prepare<UserRow & { host_id: string; api_key_id: string | null }, [string]>(
      `SELECT u.*, h.id AS host_id, h.api_key_id FROM remote_hosts h JOIN users u ON u.id = h.user_id
       WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
    ).get(sha256Hex(token));
    if (!row) return err(401, "unauthorized daemon token", req);
    let projectId: string | null = null;
    if (row.api_key_id) {
      const keyRow = db
        .prepare<Pick<ApiKeyRow, "user_id" | "project_id" | "status">, [string]>(
          "SELECT user_id, project_id, status FROM api_keys WHERE id = ?",
        )
        .get(row.api_key_id);
      if (keyRow && keyRow.user_id === row.id && keyRow.status === "active" && keyRow.project_id) {
        try {
          projectId = requireKeyProject(row.id, keyRow.project_id)?.project.id ?? null;
        } catch (error) {
          if (error instanceof ApiError) return err(error.status, error.message, req, error.code);
          throw error;
        }
      }
    }
    const allowed = allowedModels({ role: row.role, projectId });
    const { showModelPrices } = financialPolicyFor(row);
    const snap = await routerSnapshot();
    // The daemon speaks Anthropic exclusively; every enabled registry model
    // is servable on that surface (OpenAI-only providers via translation).
    const models = Array.from(snap.models.values())
      .filter((m) => m.enabled && modelAllowed(allowed, m.id))
      .map((m) => publicModelEntry(m, "gateway", { includePricing: showModelPrices }));
    return json({ success: true, models }, { req });
  }

  // GET /api/indirect-code/quota -> sanitized quota status for swarm model
  // checks & proactive low-quota warnings (daemon token). Never exposes USD
  // amounts or secrets; strictly honors financialPolicyFor(user).
  if (path === "/api/indirect-code/quota" && req.method === "GET") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const row = db.prepare<UserRow & { host_id: string; api_key_id: string | null }, [string]>(
      `SELECT u.*, h.id AS host_id, h.api_key_id FROM remote_hosts h JOIN users u ON u.id = h.user_id
       WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
    ).get(sha256Hex(token));
    if (!row) return err(401, "unauthorized daemon token", req);

    const policy = financialPolicyFor(row);
    const hidePercent = policy.budgetPresentation === "hidden";
    const now = Date.now();
    const billing = billingStatus(row.id, now);

    type QuotaWindow = {
      kind: string;
      resetsAt: string | null;
      limitConfigured: boolean;
      exhausted: boolean;
      remainingPercent?: number | null;
    };

    const windows: QuotaWindow[] = [];
    let exhausted = false;
    let minRemainingPct: number | null = null;
    let earliestResetMs: number | null = null;

    const recordWindow = (
      kind: string,
      resetsAtMs: number | null,
      limitUsd: number | null,
      spentUsd: number,
      reservedUsd: number,
      remainingUsd: number | null,
    ) => {
      const configured = limitUsd !== null && limitUsd > 0;
      const isExhausted = configured && remainingUsd !== null && remainingUsd <= 0;
      if (isExhausted) exhausted = true;
      const resetsAt = resetsAtMs && Number.isFinite(resetsAtMs) ? new Date(resetsAtMs).toISOString() : null;
      if (configured && resetsAtMs && Number.isFinite(resetsAtMs)) {
        if (earliestResetMs === null || resetsAtMs < earliestResetMs) {
          earliestResetMs = resetsAtMs;
        }
      }
      const entry: QuotaWindow = {
        kind,
        resetsAt,
        limitConfigured: configured,
        exhausted: isExhausted,
      };
      if (!hidePercent) {
        const used = configured ? usedPercent(spentUsd + reservedUsd, limitUsd) : null;
        const rem = used === null ? null : Math.max(0, Math.min(100, Math.round((100 - used) * 10) / 10));
        entry.remainingPercent = rem;
        if (rem !== null && (minRemainingPct === null || rem < minRemainingPct)) {
          minRemainingPct = rem;
        }
      }
      windows.push(entry);
    };

    for (const w of billing.windows) {
      recordWindow(w.kind, w.resetsAt, w.limitUsd, w.spentUsd, w.reservedUsd ?? 0, w.remainingUsd);
    }

    if (row.api_key_id) {
      const keyRow = db
        .prepare<Pick<ApiKeyRow, "id" | "user_id" | "status" | "daily_usd_nanos" | "total_usd_nanos">, [string]>(
          "SELECT id, user_id, status, daily_usd_nanos, total_usd_nanos FROM api_keys WHERE id = ?",
        )
        .get(row.api_key_id);
      if (keyRow && keyRow.user_id === row.id && keyRow.status === "active") {
        const spend = keySpend(keyRow.id, now);
        const dayReset = (Math.floor(now / 86_400_000) + 1) * 86_400_000;
        if (keyRow.daily_usd_nanos != null) {
          const limit = keyRow.daily_usd_nanos / 1_000_000_000;
          const rem = Math.max(0, limit - spend.today - spend.reservedToday);
          recordWindow("key_daily", dayReset, limit, spend.today, spend.reservedToday, rem);
        }
        if (keyRow.total_usd_nanos != null) {
          const limit = keyRow.total_usd_nanos / 1_000_000_000;
          const rem = Math.max(0, limit - spend.total - spend.reservedTotal);
          recordWindow("key_lifetime", null, limit, spend.total, spend.reservedTotal, rem);
        }
      }
    }

    const body: Record<string, unknown> = {
      success: true,
      presentation: policy.budgetPresentation,
      exhausted,
      resetsAt: earliestResetMs !== null ? new Date(earliestResetMs).toISOString() : null,
      windows,
    };
    if (!hidePercent) {
      body.remainingPercent = minRemainingPct;
    }
    return json(body, { req });
  }

  // GET /api/indirect-code/versions -> local versions.json (instant,
  // no CDN cache). Daemons prefer this over the GitHub mirror; the mirror
  // stays as fallback for bootstrap/first-install.
  if (path === "/api/indirect-code/versions" && req.method === "GET") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const host = db.prepare<{ id: string }, [string]>(
      `SELECT h.id FROM remote_hosts h JOIN users u ON u.id = h.user_id
       WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
    ).get(sha256Hex(token));
    if (!host) return err(401, "unauthorized daemon token", req);
    try {
      let file = Bun.file("dist/r/versions.json");
      if (!(await file.exists())) {
        file = Bun.file("indirect-code-daemon/dist/versions.json");
      }
      const text = await file.text();
      return new Response(text, { headers: { "Content-Type": "application/json" } });
    } catch {
      return err(404, "versions manifest unavailable", req);
    }
  }

  // POST /api/indirect-code/pair
  if (path === "/api/indirect-code/pair" && req.method === "POST") {
    const { user } = await requireAuth(req);
    const token = randomToken(16);
    const now = Date.now();
    const expiresAt = now + 15 * 60_000; // 15 minutes TTL

    inImmediateTx(() => {
      db.prepare(
        "INSERT INTO remote_pairing_tokens (token, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)",
      ).run(token, user.id, expiresAt, now);
      audit("remote_host.pair_token_created", { actorId: user.id });
    });

    return json(
      {
        success: true,
        token,
        connectUrl: `${PUBLIC_URL}/api/indirect-code/connect/${token}`,
        expiresAt,
      },
      { req },
    );
  }

  // POST /api/indirect-code/connect/:token (called by the daemon during initial setup)
  if (path.startsWith("/api/indirect-code/connect/") && req.method === "POST") {
    const token = path.slice("/api/indirect-code/connect/".length).trim();
    if (!token) return err(400, "missing pairing token", req);

    const now = Date.now();
    const row = db
      .prepare<RemotePairingTokenRow, [string, number]>(
        "SELECT p.* FROM remote_pairing_tokens p JOIN users u ON u.id = p.user_id WHERE p.token = ? AND p.expires_at > ? AND u.status = 'active'",
      )
      .get(token, now);

    if (!row) {
      return err(401, "invalid or expired pairing token", req);
    }

    let body: any = null;
    try {
      body = await readJsonBody(req, 16 * 1024);
    } catch {}

    if (db.prepare<{ status: string }, [string]>("SELECT status FROM users WHERE id = ?").get(row.user_id)?.status !== "active") {
      return err(401, "account unavailable", req);
    }

    const hostName = (body?.name || body?.hostname || "Indirect Machine").slice(0, 64);
    const hostname = (body?.hostname || "").slice(0, 128);
    const os = (body?.os || "").slice(0, 32);
    const arch = (body?.arch || "").slice(0, 32);

    // Host reuse (B): the daemon proves its previous identity with the
    // hostId + daemonToken stored in ~/.indirect-code/config.json. When the
    // proof checks out (same user, token matches the stored hash) we rotate
    // the token on the SAME host row instead of inserting a new one — so
    // re-running the install command on the same PC never duplicates the
    // host list. Anything else (unknown id, wrong user, wrong token, deleted
    // row) falls through to the fresh-pair path below.
    const claimedHostId = typeof body?.hostId === "string" ? body.hostId.slice(0, 64) : "";
    const claimedToken = typeof body?.daemonToken === "string" ? body.daemonToken : "";
    if (claimedHostId && claimedToken) {
      const existing = db
        .prepare<RemoteHostRow, [string, string]>(
          "SELECT * FROM remote_hosts WHERE id = ? AND user_id = ?",
        )
        .get(claimedHostId, row.user_id);
      if (existing && existing.daemon_token_hash === sha256Hex(claimedToken)) {
        const newDaemonToken = `dmt_${randomToken(24)}`;
        // Reuse the dedicated API key value when it is still revealable;
        // otherwise mint a fresh one (old key row revoked below is harmless).
        let apiKeyValue: string | null = null;
        if (existing.api_key_id) {
          const keyRow = db
            .prepare<ApiKeyRow, [string]>("SELECT * FROM api_keys WHERE id = ?")
            .get(existing.api_key_id);
          if (keyRow?.token_enc) {
            try {
              apiKeyValue = await decryptSecret(keyRow.token_enc, GATEWAY_SECRET);
            } catch {}
          }
        }
        const replacementKey = apiKeyValue ? null : await prepareKey(row.user_id, { name: `Daemon: ${hostName}` });
        const consumed = inImmediateTx(() => {
          const used = db.prepare("DELETE FROM remote_pairing_tokens WHERE token = ? AND expires_at > ?").run(token, Date.now());
          if (used.changes !== 1) return false;
          if (db.prepare<{ status: string }, [string]>("SELECT status FROM users WHERE id = ?").get(row.user_id)?.status !== "active") {
            return false;
          }
          db.prepare(
            `UPDATE remote_hosts
             SET name = ?, hostname = ?, os = ?, arch = ?,
                 daemon_token_hash = ?, status = 'offline', last_seen_at = ?
             WHERE id = ?`,
          ).run(hostName, hostname, os, arch, sha256Hex(newDaemonToken), now, existing.id);
          if (replacementKey) {
            if (existing.api_key_id) markKeyRevoked(existing.api_key_id);
            const createdRow = insertPreparedKey(replacementKey, now);
            db.prepare("UPDATE remote_hosts SET api_key_id = ? WHERE id = ?").run(createdRow.id, existing.id);
          }
          audit("remote_host.repaired", {
            actorId: row.user_id,
            target: existing.id,
            meta: { hostname, os, arch },
          });
          return true;
        });
        if (!consumed) return err(401, "invalid or expired pairing token", req);
        if (replacementKey && existing.api_key_id) dropKeyLimiter(existing.api_key_id);

        // Drop any stale socket still keyed by this host so the re-paired
        // daemon is the only writer. NO remote-kill frames here: this is a
        // repair (host row survives, token just rotated) — the daemon keeps
        // running and its reconnect loop re-handshakes with the new token.
        // The kill frames of closeDaemonSocket are reserved for real host
        // deletion below (they make a live daemon self-terminate).
        disconnectDaemonSocket(existing.id);

        return json(
          {
            success: true,
            hostId: existing.id,
            daemonToken: newDaemonToken,
            apiKey: apiKeyValue ?? replacementKey!.token,
            gatewayUrl: PUBLIC_URL,
            reused: true,
          },
          { req },
        );
      }
    }

    const hostId = `host_${randomToken(12)}`;
    const daemonToken = `dmt_${randomToken(24)}`;
    const daemonTokenHash = sha256Hex(daemonToken);

    // Create a dedicated gateway API key for this daemon so its LLM calls are attributed to this user
    const preparedKey = await prepareKey(row.user_id, { name: `Daemon: ${hostName}` });
    const paired = inImmediateTx(() => {
      const used = db.prepare("DELETE FROM remote_pairing_tokens WHERE token = ? AND expires_at > ?").run(token, Date.now());
      if (used.changes !== 1) return false;
      if (db.prepare<{ status: string }, [string]>("SELECT status FROM users WHERE id = ?").get(row.user_id)?.status !== "active") {
        return false;
      }
      const apiKeyRow = insertPreparedKey(preparedKey, now);
      db.prepare(
        `INSERT INTO remote_hosts (id, user_id, name, hostname, os, arch, daemon_token_hash, api_key_id, status, last_seen_at, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'offline', ?, ?)`,
      ).run(
        hostId,
        row.user_id,
        hostName,
        hostname,
        os,
        arch,
        daemonTokenHash,
        apiKeyRow.id,
        now,
        now,
      );
      audit("remote_host.paired", {
        actorId: row.user_id,
        target: hostId,
        meta: { hostname, os, arch },
      });
      return true;
    });
    if (!paired) return err(401, "invalid or expired pairing token", req);

    return json(
      {
        success: true,
        hostId,
        daemonToken,
        apiKey: preparedKey.token,
        gatewayUrl: PUBLIC_URL,
      },
      { req },
    );
  }

  // GET /api/indirect-code/hosts
  if (path === "/api/indirect-code/hosts" && req.method === "GET") {
    const { user } = await requireAuth(req);
    const rows = db
      .prepare<RemoteHostRow, [string]>(
        "SELECT id, user_id, name, hostname, os, arch, api_key_id, status, last_seen_at, created_at FROM remote_hosts WHERE user_id = ? ORDER BY created_at DESC",
      )
      .all(user.id);

    // A frontend listing hosts mid-update missed the updating broadcast:
    // overlay the ephemeral updating state so the overlay shows immediately.
    const hosts = rows.map((r) => ({
      id: r.id,
      userId: r.user_id,
      name: r.name,
      hostname: r.hostname,
      os: r.os,
      arch: r.arch,
      apiKeyId: r.api_key_id,
      status: isHostOnline(r.id) ? (isHostUpdating(r.id) ? "updating" : "online") : "offline",
      lastSeenAt: r.last_seen_at,
      createdAt: r.created_at,
    }));

    return json({ success: true, hosts }, { req });
  }

  // PUT /api/indirect-code/daemon/vault-recovery -> daemon stores/rotates its split-trust recovery KEK
  if (path === "/api/indirect-code/daemon/vault-recovery" && req.method === "PUT") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const row = db
      .prepare<{ host_id: string; user_id: string }, [string]>(
        `SELECT h.id AS host_id, h.user_id FROM remote_hosts h JOIN users u ON u.id = h.user_id
         WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
      )
      .get(sha256Hex(token));
    if (!row) return err(401, "unauthorized daemon token", req);

    const body = await readJsonBody(req, LIMITS.authBodyBytes);
    const recoveryKey = v.str(body, "recoveryKey", { min: 32, max: 128 })!;
    const keyId = v.str(body, "keyId", { min: 8, max: 64 })!;
    if (!/^[A-Za-z0-9_-]{8,64}$/.test(keyId)) {
      return err(400, "invalid recovery keyId", req);
    }
    let decodedBytes: Buffer;
    try {
      decodedBytes = Buffer.from(recoveryKey, "base64");
    } catch {
      return err(400, "invalid recoveryKey encoding", req);
    }
    if (decodedBytes.byteLength !== 32) {
      return err(400, "recoveryKey must decode to 32 bytes", req);
    }
    const canonicalKey = decodedBytes.toString("base64");
    decodedBytes.fill(0);
    const enc = await encryptSecret(canonicalKey, GATEWAY_SECRET);
    const now = Date.now();
    inImmediateTx(() => {
      db.prepare(
        `INSERT INTO host_vault_recovery (host_id, user_id, recovery_key_enc, key_id, created_at, updated_at)
         VALUES (?, ?, ?, ?, ?, ?)
         ON CONFLICT(host_id) DO UPDATE SET
           user_id = excluded.user_id,
           recovery_key_enc = excluded.recovery_key_enc,
           key_id = excluded.key_id,
           updated_at = excluded.updated_at`,
      ).run(row.host_id, row.user_id, enc, keyId, now, now);
      audit("remote_host.vault_recovery_stored", {
        actorId: row.user_id,
        target: row.host_id,
        meta: { keyId },
      });
    });
    const res = json({ success: true, keyId }, { req });
    res.headers.set("Cache-Control", "no-store");
    return res;
  }

  // DELETE /api/indirect-code/daemon/vault-recovery -> daemon clears recovery key on vault reset
  if (path === "/api/indirect-code/daemon/vault-recovery" && req.method === "DELETE") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const row = db
      .prepare<{ host_id: string; user_id: string }, [string]>(
        `SELECT h.id AS host_id, h.user_id FROM remote_hosts h JOIN users u ON u.id = h.user_id
         WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
      )
      .get(sha256Hex(token));
    if (!row) return err(401, "unauthorized daemon token", req);

    inImmediateTx(() => {
      db.prepare("DELETE FROM host_vault_recovery WHERE host_id = ?").run(row.host_id);
      audit("remote_host.vault_recovery_deleted", {
        actorId: row.user_id,
        target: row.host_id,
      });
    });
    return json({ success: true }, { req });
  }

  // GET /api/indirect-code/hosts/:id/vault-recovery/status
  const SSO_VAULT_RECOVERY_MAX_AGE_MS = 5 * 60 * 1000;
  const decodeHostIdParam = (raw: string): string | null => {
    try {
      const decoded = decodeURIComponent(raw).trim();
      return decoded.length > 0 ? decoded : null;
    } catch {
      return null;
    }
  };
  const recoveryStatusMatch = /^\/api\/indirect-code\/hosts\/([^/]+)\/vault-recovery\/status$/.exec(path);
  if (recoveryStatusMatch && req.method === "GET") {
    const { user, session } = await requireAuth(req);
    const hostId = decodeHostIdParam(recoveryStatusMatch[1]!);
    if (!hostId) return err(400, "invalid host id", req);
    const host = db
      .prepare<RemoteHostRow, [string, string]>(
        "SELECT id, user_id FROM remote_hosts WHERE id = ? AND user_id = ?",
      )
      .get(hostId, user.id);
    if (!host) return err(404, "host not found", req);

    const rec = db
      .prepare<{ key_id: string; updated_at: number }, [string, string]>(
        "SELECT key_id, updated_at FROM host_vault_recovery WHERE host_id = ? AND user_id = ?",
      )
      .get(host.id, user.id);

    const hasPassword = Boolean(user.password_hash);
    const hasGoogle = Boolean(user.google_id && GOOGLE_CLIENT_ID);
    const hasSsoSession = !hasPassword && !hasGoogle && session.auth_method === "oidc";
    const ssoFresh = hasSsoSession && Date.now() - session.created_at <= SSO_VAULT_RECOVERY_MAX_AGE_MS;
    const res = json(
      {
        success: true,
        available: Boolean(rec),
        ...(rec ? { keyId: rec.key_id, updatedAt: rec.updated_at } : {}),
        methods: {
          password: hasPassword,
          google: hasGoogle,
          googleClientId: hasGoogle ? GOOGLE_CLIENT_ID : null,
          sso: hasSsoSession,
          ssoFresh,
          totpRequired: Boolean(user.totp_secret),
        },
      },
      { req },
    );
    res.headers.set("Cache-Control", "no-store");
    return res;
  }

  // POST /api/indirect-code/hosts/:id/vault-recovery/retrieve
  const recoveryRetrieveMatch = /^\/api\/indirect-code\/hosts\/([^/]+)\/vault-recovery\/retrieve$/.exec(path);
  if (recoveryRetrieveMatch && req.method === "POST") {
    const { user, session } = await requireAuth(req);
    const hostId = decodeHostIdParam(recoveryRetrieveMatch[1]!);
    if (!hostId) return err(400, "invalid host id", req);
    const host = db
      .prepare<RemoteHostRow, [string, string]>(
        "SELECT id, user_id FROM remote_hosts WHERE id = ? AND user_id = ?",
      )
      .get(hostId, user.id);
    if (!host) return err(404, "host not found", req);

    const bfScope = `vault-recovery:${user.id}`;
    const lockSec = bruteforceLocked(bfScope);
    if (lockSec > 0) {
      return rateLimitError("Too many failed verification attempts. Try again later.", lockSec, req);
    }

    const body = await readJsonBody(req, LIMITS.authBodyBytes);
    const method = v.str(body, "method", { min: 1, max: 32 })!;

    if (method === "password") {
      if (!user.password_hash) {
        return err(400, "Account password sign-in is not enabled for this account", req);
      }
      const password = v.str(body, "password", { min: 1, max: 256 })!;
      const validPw = await verifyPassword(password, user.password_hash).catch(() => false);
      if (!validPw) {
        bruteforceFail(bfScope);
        audit("remote_host.vault_recovery_failed", {
          actorId: user.id,
          target: host.id,
          meta: { method: "password", reason: "invalid_password" },
        });
        return err(401, "Incorrect account password", req);
      }
    } else if (method === "google") {
      if (!user.google_id || !GOOGLE_CLIENT_ID) {
        return err(400, "Google sign-in is not linked to this account", req);
      }
      const idToken = v.str(body, "idToken", { min: 20, max: 8192 })!;
      let identity: { sub: string };
      try {
        identity = await verifyGoogleIdToken(idToken);
      } catch {
        bruteforceFail(bfScope);
        audit("remote_host.vault_recovery_failed", {
          actorId: user.id,
          target: host.id,
          meta: { method: "google", reason: "invalid_token" },
        });
        return err(401, "Google verification failed", req);
      }
      if (identity.sub !== user.google_id) {
        bruteforceFail(bfScope);
        audit("remote_host.vault_recovery_failed", {
          actorId: user.id,
          target: host.id,
          meta: { method: "google", reason: "account_mismatch" },
        });
        return err(403, "Google account does not match your signed-in account", req);
      }
    } else if (method === "sso") {
      if (user.password_hash || (user.google_id && GOOGLE_CLIENT_ID) || session.auth_method !== "oidc") {
        return err(400, "Use your account password or Google sign-in to verify identity", req);
      }
      if (Date.now() - session.created_at > SSO_VAULT_RECOVERY_MAX_AGE_MS) {
        audit("remote_host.vault_recovery_failed", {
          actorId: user.id,
          target: host.id,
          meta: { method: "sso", reason: "stale_sso_session" },
        });
        return err(
          401,
          "Recent SSO login required for vault recovery. Sign out and sign back in with SSO to verify your identity.",
          req,
        );
      }
    } else {
      return err(400, "Unsupported verification method", req);
    }

    // If account has 2FA enabled, require fresh TOTP or account recovery code too.
    let usedRecoveryCodeHash: string | null = null;
    let usedTotpCode: string | null = null;
    if (user.totp_secret) {
      const code = v.str(body, "totpCode", { min: 6, max: 64, optional: true });
      if (!code) {
        return err(400, "Two-factor authentication code is required", req);
      }
      const isTotp = /^\d{6}$/.test(code);
      const recHash = recoveryCodeHash(user.id, code);
      const valid2fa = isTotp
        ? await totpVerify(user.totp_secret, code)
        : /^[a-f0-9]{4}(?:-[a-f0-9]{4}){4}$/i.test(code) &&
          !!db.query("SELECT 1 FROM auth_recovery_codes WHERE user_id=? AND code_hash=?").get(user.id, recHash);
      if (!valid2fa || (isTotp && !consumeTotpCode(sha256Hex(`${user.totp_secret}:${code}`)))) {
        bruteforceFail(bfScope);
        audit("remote_host.vault_recovery_failed", {
          actorId: user.id,
          target: host.id,
          meta: { method, reason: "invalid_2fa" },
        });
        return err(401, "Invalid two-factor authentication code", req);
      }
      if (isTotp) usedTotpCode = code;
      else usedRecoveryCodeHash = recHash;
    }

    const rec = db
      .prepare<{ recovery_key_enc: string; key_id: string }, [string, string]>(
        "SELECT recovery_key_enc, key_id FROM host_vault_recovery WHERE host_id = ? AND user_id = ?",
      )
      .get(host.id, user.id);
    if (!rec) {
      return err(404, "No vault recovery key is stored for this host", req);
    }

    let recoveryKey: string;
    try {
      recoveryKey = await decryptSecret(rec.recovery_key_enc, GATEWAY_SECRET);
    } catch {
      return err(500, "Stored vault recovery key could not be decrypted", req);
    }

    inImmediateTx(() => {
      if (usedTotpCode && user.totp_secret) {
        consumeDurableTotp(user.totp_secret, usedTotpCode);
      } else if (usedRecoveryCodeHash) {
        const used = db
          .prepare("DELETE FROM auth_recovery_codes WHERE user_id=? AND code_hash=?")
          .run(user.id, usedRecoveryCodeHash);
        if (used.changes !== 1) throw new ApiError(401, "Recovery code was already used");
      }
      audit("remote_host.vault_recovery_retrieved", {
        actorId: user.id,
        target: host.id,
        meta: { method, keyId: rec.key_id },
      });
    });
    bruteforceClear(bfScope);

    const res = json({ success: true, recoveryKey, keyId: rec.key_id }, { req });
    res.headers.set("Cache-Control", "no-store");
    return res;
  }

  // POST /api/indirect-code/hosts/:id/file-stream-ticket
  // Mints a short-lived, single-file, session-bound HMAC ticket so native
  // <video>/<audio> elements and streaming downloads can authenticate Range
  // requests without placing the user's bearer JWT in URLs.
  const fileStreamTicketMatch = /^\/api\/indirect-code\/hosts\/([^/]+)\/file-stream-ticket$/.exec(path);
  if (fileStreamTicketMatch && req.method === "POST") {
    const { user, session } = await requireAuth(req);
    const hostId = decodeHostIdParam(fileStreamTicketMatch[1]!);
    if (!hostId) return err(400, "invalid host id", req);

    const host = db
      .prepare<RemoteHostRow, [string, string]>(
        "SELECT id, user_id FROM remote_hosts WHERE id = ? AND user_id = ?",
      )
      .get(hostId, user.id);
    if (!host) return err(404, "host not found", req);

    if (isHostUpdating(host.id)) return err(503, "Remote host is updating", req);
    if (!isHostOnline(host.id)) return err(503, "Remote host is offline", req);

    const body = await readJsonBody(req, LIMITS.authBodyBytes);
    const filePath = v.str(body, "path", { min: 1, max: 4096 })!;
    if (filePath.includes("\0")) return err(400, "invalid file path", req);
    const sessionId = v.str(body, "sessionId", { min: 1, max: 256, optional: true });
    const projectId = v.str(body, "projectId", { min: 1, max: 256, optional: true });
    if (!sessionId && !projectId) {
      return err(400, "sessionId or projectId is required", req);
    }

    const expiresAt = Date.now() + FILE_STREAM_TICKET_TTL_MS;
    const ticket = signFileStreamTicket({
      v: 1,
      u: user.id,
      j: session.jti,
      fam: session.family || session.jti,
      h: host.id,
      f: filePath,
      ...(sessionId ? { s: sessionId } : {}),
      ...(projectId ? { p: projectId } : {}),
      exp: expiresAt,
    });
    const baseUrl = `/api/indirect-code/hosts/${encodeURIComponent(host.id)}/file-stream?t=${encodeURIComponent(ticket)}`;
    const res = json(
      {
        success: true,
        url: baseUrl,
        downloadUrl: `${baseUrl}&download=1`,
        expiresAt,
      },
      { req },
    );
    res.headers.set("Cache-Control", "no-store");
    return res;
  }

  // GET / HEAD /api/indirect-code/hosts/:id/file-stream?t=<ticket>[&download=1]
  // Streams byte ranges on demand from the user's daemon over the existing WS
  // relay with proper HTTP 206 Partial Content / Accept-Ranges support so
  // <video> and <audio> start immediately and seek without buffering the whole file.
  const fileStreamMatch = /^\/api\/indirect-code\/hosts\/([^/]+)\/file-stream$/.exec(path);
  if (fileStreamMatch && (req.method === "GET" || req.method === "HEAD")) {
    const headOnly = req.method === "HEAD";
    const streamBaseHeaders = (): Headers => {
      const h = baseHeaders(req);
      h.set("Referrer-Policy", "no-referrer");
      h.set("Cache-Control", "private, no-store");
      return h;
    };
    const streamErr = (
      status: number,
      message: string,
      extraHeaders?: Record<string, string>,
      extraBody?: Record<string, unknown>,
    ): Response => {
      const h = streamBaseHeaders();
      if (extraHeaders) {
        for (const [k, val] of Object.entries(extraHeaders)) {
          h.set(k, val);
        }
      }
      if (status === 429 && !h.has("Retry-After")) {
        h.set("Retry-After", "2");
      }
      if (headOnly) {
        if (!h.has("X-Stream-Error")) {
          h.set("X-Stream-Error", encodeURIComponent((message || "Could not stream file").slice(0, 240)));
        }
        return new Response(null, { status, headers: h });
      }
      if (status === 416) {
        return new Response(null, { status: 416, headers: h });
      }
      h.set("Content-Type", "application/json; charset=utf-8");
      return new Response(JSON.stringify({ success: false, error: message, ...extraBody }), { status, headers: h });
    };

    const hostId = decodeHostIdParam(fileStreamMatch[1]!);
    if (!hostId) return streamErr(400, "invalid host id");

    const rawTicket = url.searchParams.get("t") || "";
    const ticket = verifyFileStreamTicket(rawTicket);
    if (!ticket || ticket.h !== hostId) {
      return streamErr(401, "Invalid or expired file stream ticket");
    }
    if (!isSessionUsableForStream(ticket.u, ticket.j, ticket.fam)) {
      return streamErr(401, "Session expired or revoked");
    }
    const host = db
      .prepare<RemoteHostRow, [string, string]>(
        "SELECT id, user_id FROM remote_hosts WHERE id = ? AND user_id = ?",
      )
      .get(hostId, ticket.u);
    if (!host) return streamErr(404, "host not found");

    const isDownload = url.searchParams.get("download") === "1";
    const parsedRange = isDownload
      ? { hasRange: false, start: 0, end: -1, suffix: 0 }
      : parseByteRangeHeader(req.headers.get("range"));
    if (parsedRange.invalid) {
      return streamErr(416, "Invalid byte range", { "Accept-Ranges": "bytes" });
    }

    const { head, stream } = await openDaemonFileRangeStream({
      hostId: host.id,
      userId: ticket.u,
      sessionId: ticket.s,
      projectId: ticket.p,
      path: ticket.f,
      hasRange: parsedRange.hasRange,
      start: parsedRange.start,
      end: parsedRange.end,
      suffix: parsedRange.suffix,
      headOnly,
      signal: req.signal,
    });

    if (head.isDir) {
      const status = head.status >= 400 && head.status < 600 ? head.status : 400;
      const dirErr = sanitizeStreamHeaderValue(head.error || "path is a directory", 240) || "path is a directory";
      const extraHeaders: Record<string, string> = {
        "X-Stream-Is-Dir": "1",
        "X-Stream-Error": dirErr,
      };
      if (head.resolvedPath) extraHeaders["X-File-Path"] = encodeURIComponent(head.resolvedPath);
      if (head.relPath) extraHeaders["X-File-Rel-Path"] = encodeURIComponent(head.relPath);
      if (head.name) extraHeaders["X-File-Name"] = encodeURIComponent(head.name);
      return streamErr(status, dirErr, extraHeaders, {
        isDir: true,
        ...(head.relPath ? { relPath: head.relPath } : {}),
        ...(head.resolvedPath ? { resolvedPath: head.resolvedPath } : {}),
      });
    }
    if (head.status === 416) {
      return streamErr(416, head.error || "Range not satisfiable", {
        "Accept-Ranges": "bytes",
        "Content-Range": `bytes */${head.totalBytes}`,
      });
    }
    if (head.error || head.status >= 400) {
      const status = head.status >= 400 && head.status < 600 ? head.status : 502;
      return streamErr(status, head.error || "Could not stream file");
    }

    const headers = streamBaseHeaders();
    headers.set("Content-Type", safeStreamContentType(head.mediaType, isDownload));
    if (!isDownload) {
      headers.set("Accept-Ranges", "bytes");
    }
    headers.set("Content-Length", String(head.length));
    headers.set("Content-Security-Policy", "sandbox");
    headers.set("X-File-Total-Bytes", String(head.totalBytes));
    const safeKind = sanitizeStreamHeaderValue(head.kind, 64);
    if (safeKind) headers.set("X-File-Kind", safeKind);
    const safeMediaType = sanitizeStreamHeaderValue((head.mediaType || "").split(";")[0] || "", 128);
    if (safeMediaType) headers.set("X-File-Media-Type", safeMediaType);
    if (head.name) headers.set("X-File-Name", encodeURIComponent(head.name));
    if (head.relPath) headers.set("X-File-Rel-Path", encodeURIComponent(head.relPath));
    if (head.modTimeMs > 0) headers.set("X-File-Mod-Time", String(head.modTimeMs));
    if (head.partial && head.totalBytes > 0) {
      headers.set("Content-Range", `bytes ${head.start}-${head.end}/${head.totalBytes}`);
    }
    if (isDownload) {
      const fname = safeDownloadFilename(head.name || ticket.f.split(/[\\/]/).pop() || "file");
      const asciiFallback = fname.replace(/[^\x20-\x7E]/g, "_") || "file";
      headers.set(
        "Content-Disposition",
        `attachment; filename="${asciiFallback}"; filename*=UTF-8''${encodeURIComponent(fname)}`,
      );
    }

    const status = head.partial ? 206 : 200;
    return new Response(headOnly ? null : stream, { status, headers });
  }

  // DELETE /api/indirect-code/hosts/:id
  if (path.startsWith("/api/indirect-code/hosts/") && req.method === "DELETE") {
    const { user } = await requireAuth(req);
    const hostId = path.slice("/api/indirect-code/hosts/".length).trim();

    const host = db
      .prepare<RemoteHostRow, [string, string]>(
        "SELECT * FROM remote_hosts WHERE id = ? AND user_id = ?",
      )
      .get(hostId, user.id);

    if (!host) return err(404, "host not found", req);

    inImmediateTx(() => {
      if (host.api_key_id) markKeyRevoked(host.api_key_id);
      db.prepare("DELETE FROM remote_hosts WHERE id = ?").run(host.id);
      audit("remote_host.deleted", { actorId: user.id, target: host.id });
    });

    // Close any active WebSocket connection for this daemon. Kill frames
    // ARE intended here: the host row goes away for good — the daemon must
    // self-terminate, not redial (any redial would 401).
    closeDaemonSocket(host.id);
    if (host.api_key_id) dropKeyLimiter(host.api_key_id);

    return json({ success: true }, { req });
  }

  return null;
}
