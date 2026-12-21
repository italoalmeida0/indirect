import { createHash } from "node:crypto";
import { GATEWAY_SECRET } from "../config";
import { requireAuth } from "../auth";
import { b64uDecode, b64uEncode, sha256Hex, timingSafeEq } from "../crypto";
import { db } from "../db";
import { err, hasControlCharacters, isTrustedProxy, json, readJsonBody } from "../http";
import { isSessionUsableForStream } from "./relay";
import {
  APP_ONLY_LIB_FILES,
  APP_ONLY_MODULE_FILES,
  GEN_UI_LIB_FILES,
  readVendorFile,
  vendorFileVersion,
} from "./gen-ui-libs";
import { WidgetLintBusyError } from "./widget-lint";
import {
  bundleAppFrontend,
  runAppFrontendLint,
  serializeSafeScriptJson,
} from "./apps-bundle";
import {
  buildJsxImportMap,
  buildReactShimModule,
  buildRuntimeScript,
  escapeScriptClose,
  escapeStyleClose,
  makeScriptNonce,
  VALID_DOC_ACCENTS,
  WIDGET_BASE_CSS,
} from "../../web/src/indirect-code/components/generative-ui/widget-doc";
import { buildKitModule } from "../../web/src/indirect-code/components/generative-ui/kit";
import {
  APP_KIT_CSS,
  buildAppKitModule,
} from "../../web/src/indirect-code/components/generative-ui/app-kit";
import { REACT_RUNTIME_JS } from "../../web/src/indirect-code/components/generative-ui/react-runtime";

/**
 * Private, ticket-authenticated Personal App serving and lint routes:
 *
 *  POST /api/indirect-code/apps/lint            -> multi-file compile/audit + Obscura lint (daemon token)
 *  POST /api/indirect-code/apps/frame           -> compile/store multi-file app & mint owner-bound HMAC ticket (JWT)
 *  GET  /api/indirect-code/apps/render/:frameId -> private App HTML document (?t=<ticket>, strict opaque-origin CSP)
 *  GET  /api/indirect-code/apps/module/:modId   -> private compiled ESM module (?t=<ticket>, bound to frame + owner)
 *  GET  /api/indirect-code/apps/lib/:file       -> immutable prebuilt `indirect/app` kit & app-only vendored libs
 *
 * Security invariants:
 *  - ZERO public links for Personal App frames or modules: every GET verifies
 *    an HMAC-SHA256 ticket bound to `(userId, jti, family, hostId, appId, frameId)`,
 *    live session validity (`isSessionUsableForStream`), SQLite `remote_hosts`
 *    ownership (`WHERE id = ? AND user_id = ?`), and frame/module ownership.
 *  - `Cache-Control: private, no-store`, `Referrer-Policy: no-referrer`,
 *    `frame-ancestors 'self'`, `sandbox allow-scripts allow-forms allow-downloads`,
 *    and `connect-src 'none'` (Personal Apps talk to external APIs exclusively
 *    through their local daemon backend RPC, never bypassing capability allowlists).
 */

const APP_FRAME_TICKET_TTL_MS = 2 * 60 * 60 * 1000;
const APP_FRAME_STORE_MAX = 200;
const APP_MODULE_STORE_MAX = 1000;
const APP_STORE_MAX_BYTES = 64 * 1024 * 1024;
const MAX_APP_STATE_JSON_LEN = 65_536;
const CAPABILITY_SUMMARY_RE = /^[A-Za-z0-9:_-]{1,64}$/;
const SECRET_NAME_RE = /^[A-Za-z_][A-Za-z0-9_.-]{0,63}$/;

export interface AppFrameTicketPayload {
  v: 1;
  u: string;
  j: string;
  fam?: string;
  h: string;
  a: string;
  f: string;
  exp: number;
}

function appFrameHmacKey(): string {
  return sha256Hex(`indirect-app-frame-v1:${GATEWAY_SECRET}`);
}

/** Sign an owner/session/host/app/frame-bound HMAC-SHA256 frame ticket. */
export function signAppFrameTicket(payload: AppFrameTicketPayload): string {
  const encoded = b64uEncode(new TextEncoder().encode(JSON.stringify(payload)));
  const mac = new Bun.CryptoHasher("sha256", appFrameHmacKey()).update(encoded).digest();
  return `${encoded}.${b64uEncode(mac)}`;
}

function verifyAppFrameTicket(raw: string): AppFrameTicketPayload | null {
  if (!raw) return null;
  const dot = raw.indexOf(".");
  if (dot <= 0 || dot >= raw.length - 1 || raw.indexOf(".", dot + 1) !== -1) return null;
  const encoded = raw.slice(0, dot);
  const sig = raw.slice(dot + 1);
  const expected = b64uEncode(new Bun.CryptoHasher("sha256", appFrameHmacKey()).update(encoded).digest());
  if (!timingSafeEq(sig, expected)) return null;
  try {
    const parsed = JSON.parse(new TextDecoder().decode(b64uDecode(encoded))) as Partial<AppFrameTicketPayload>;
    if (
      parsed.v !== 1 ||
      typeof parsed.u !== "string" ||
      !parsed.u ||
      typeof parsed.j !== "string" ||
      !parsed.j ||
      (parsed.fam !== undefined && typeof parsed.fam !== "string") ||
      typeof parsed.h !== "string" ||
      !parsed.h ||
      typeof parsed.a !== "string" ||
      !parsed.a ||
      typeof parsed.f !== "string" ||
      !parsed.f ||
      typeof parsed.exp !== "number" ||
      !Number.isFinite(parsed.exp) ||
      parsed.exp <= Date.now()
    ) {
      return null;
    }
    return parsed as AppFrameTicketPayload;
  } catch {
    return null;
  }
}

/* ---------------- bounded LRU stores ---------------- */

type StoreEntry<T> = { id: string; body: T; bytes: number };

function makeLruStore<T>(maxEntries: number, measure: (body: T) => number) {
  const map = new Map<string, StoreEntry<T>>();
  let bytes = 0;
  return {
    get(id: string): StoreEntry<T> | undefined {
      const e = map.get(id);
      if (e) {
        map.delete(id);
        map.set(id, e);
      }
      return e;
    },
    put(id: string, body: T): StoreEntry<T> {
      const existing = map.get(id);
      if (existing) {
        map.delete(id);
        bytes -= existing.bytes;
      }
      const entry: StoreEntry<T> = { id, body, bytes: measure(body) };
      map.set(id, entry);
      bytes += entry.bytes;
      while (map.size > maxEntries || bytes > APP_STORE_MAX_BYTES) {
        const oldest = map.entries().next().value as [string, StoreEntry<T>] | undefined;
        if (!oldest) break;
        map.delete(oldest[0]);
        bytes -= oldest[1].bytes;
      }
      return entry;
    },
    size: () => map.size,
  };
}

interface StoredAppFrame {
  frameId: string;
  ownerUserId: string;
  hostId: string;
  appId: string;
  theme: "dark" | "light";
  accent?: string;
  entryModuleId: string;
  moduleIdsBySpec: Record<string, string>;
  allowedModuleIds: Set<string>;
  appCss: string;
  metaJSON: string;
  stateJSON: string;
}

const appFrames = makeLruStore<StoredAppFrame>(
  APP_FRAME_STORE_MAX,
  (f) => f.appCss.length + f.metaJSON.length + f.stateJSON.length + f.allowedModuleIds.size * 80 + 256,
);
const appModules = makeLruStore<string>(APP_MODULE_STORE_MAX, (code) => code.length);

function contentId(parts: unknown[]): string {
  return createHash("sha256").update(JSON.stringify(parts)).digest("hex");
}

/* ---------------- prebuilt library URLs ---------------- */

const REACT_SHIM_VERSION = createHash("sha256").update(buildReactShimModule()).digest("hex").slice(0, 8);
const KIT_MODULE_VERSION = createHash("sha256").update(buildKitModule()).digest("hex").slice(0, 8);
const APP_KIT_MODULE_SOURCE = buildAppKitModule();
const APP_KIT_MODULE_VERSION = createHash("sha256").update(APP_KIT_MODULE_SOURCE).digest("hex").slice(0, 8);

const REACT_SHIM_URL = `/api/indirect-code/gen-ui/lib/react-shim.js?v=${REACT_SHIM_VERSION}`;
const KIT_MODULE_URL = `/api/indirect-code/gen-ui/lib/kit.js?v=${KIT_MODULE_VERSION}`;
const APP_KIT_MODULE_URL = `/api/indirect-code/apps/lib/app-kit.js?v=${APP_KIT_MODULE_VERSION}`;

function buildAppLibUrls(): Record<string, string> {
  return {
    ...Object.fromEntries(
      Object.entries(GEN_UI_LIB_FILES).map(([name, file]) => [
        name,
        `/api/indirect-code/gen-ui/lib/${file}?v=${vendorFileVersion(file)}`,
      ]),
    ),
    ...Object.fromEntries(
      Object.entries(APP_ONLY_LIB_FILES).map(([name, file]) => [
        name,
        `/api/indirect-code/apps/lib/${file}?v=${vendorFileVersion(file)}`,
      ]),
    ),
  };
}

function requestOrigin(req: Request, server?: { requestIP(req: Request): { address: string } | null }): string {
  if (isTrustedProxy(req, server)) {
    const rawHost = (req.headers.get("x-forwarded-host") || req.headers.get("host") || "").split(",")[0]!.trim();
    const proto = (req.headers.get("x-forwarded-proto") || "https").split(",")[0]!.trim().toLowerCase();
    if (
      rawHost &&
      rawHost.length <= 255 &&
      !hasControlCharacters(rawHost) &&
      !/[\s/\\?#@]/.test(rawHost) &&
      (proto === "http" || proto === "https")
    ) {
      try {
        const parsed = new URL(`${proto}://${rawHost}/`);
        if (!parsed.username && !parsed.password && parsed.pathname === "/" && !parsed.search && !parsed.hash) {
          return parsed.origin;
        }
      } catch {}
    }
  }
  try {
    return new URL(req.url).origin;
  } catch {
    return "";
  }
}

/* ---------------- CSP & App HTML document builder ---------------- */

function appScriptSources(origin: string): string {
  return `${origin}/api/indirect-code/gen-ui/lib/ ${origin}/api/indirect-code/apps/lib/ ${origin}/api/indirect-code/apps/module/`;
}

function appCSP(nonce: string, origin: string): string {
  return [
    "sandbox allow-scripts allow-forms allow-downloads",
    "default-src 'none'",
    "img-src data: blob:",
    "style-src 'unsafe-inline'",
    `script-src 'nonce-${nonce}' ${appScriptSources(origin)}`,
    "font-src data:",
    "connect-src 'none'",
    "form-action 'none'",
    "base-uri 'none'",
    "frame-ancestors 'self'",
  ].join("; ");
}

function appMetaCSP(nonce: string, origin: string): string {
  return [
    "default-src 'none'",
    "img-src data: blob:",
    "style-src 'unsafe-inline'",
    `script-src 'nonce-${nonce}' ${appScriptSources(origin)}`,
    "font-src data:",
    "connect-src 'none'",
    "form-action 'none'",
    "base-uri 'none'",
  ].join("; ");
}

function sanitizeAppCapabilities(rawCaps: unknown): unknown {
  if (Array.isArray(rawCaps)) {
    return rawCaps
      .filter((c: unknown): c is string => typeof c === "string" && CAPABILITY_SUMMARY_RE.test(c.trim()))
      .map((c) => c.trim())
      .slice(0, 32);
  }
  if (!rawCaps || typeof rawCaps !== "object") {
    return [];
  }
  const src = rawCaps as Record<string, unknown>;
  const clean: Record<string, unknown> = {};
  if (typeof src.ai === "boolean") clean.ai = src.ai;
  if (typeof src.storage === "boolean") clean.storage = src.storage;
  if (typeof src.notifications === "boolean") clean.notifications = src.notifications;
  if (typeof src.shell === "boolean") clean.shell = src.shell;
  if (src.network && typeof src.network === "object" && !Array.isArray(src.network)) {
    const netSrc = src.network as Record<string, unknown>;
    const net: Record<string, unknown> = {};
    if (typeof netSrc.allowAllHttps === "boolean") net.allowAllHttps = netSrc.allowAllHttps;
    if (typeof netSrc.localNetwork === "boolean") net.localNetwork = netSrc.localNetwork;
    if (Array.isArray(netSrc.domains)) {
      net.domains = netSrc.domains
        .filter(
          (d: unknown): d is string =>
            typeof d === "string" && d.trim().length > 0 && d.length <= 255 && !hasControlCharacters(d),
        )
        .map((d) => d.trim())
        .slice(0, 64);
    }
    if (Object.keys(net).length > 0) clean.network = net;
  }
  if (src.fs && typeof src.fs === "object" && !Array.isArray(src.fs)) {
    const fsSrc = src.fs as Record<string, unknown>;
    const fsObj: Record<string, unknown> = {};
    if (fsSrc.mode === "sandbox" || fsSrc.mode === "folders" || fsSrc.mode === "full-pc") {
      fsObj.mode = fsSrc.mode;
    }
    if (Array.isArray(fsSrc.paths)) {
      fsObj.paths = fsSrc.paths
        .filter((p: unknown): p is Record<string, unknown> => !!p && typeof p === "object" && !Array.isArray(p))
        .map((p) => ({
          path:
            typeof p.path === "string" && !hasControlCharacters(p.path)
              ? p.path.trim().slice(0, 512)
              : "",
          access: p.access === "read-write" ? "read-write" : "read",
        }))
        .filter((p) => p.path.length > 0)
        .slice(0, 32);
    }
    if (Object.keys(fsObj).length > 0) clean.fs = fsObj;
  }
  if (Array.isArray(src.secrets)) {
    clean.secrets = src.secrets
      .filter((s: unknown): s is string => typeof s === "string" && SECRET_NAME_RE.test(s.trim()))
      .map((s) => s.trim())
      .slice(0, 64);
  }
  return clean;
}

function normalizeAppStateJson(
  rawStateJSON: unknown,
  rawState: unknown,
): { ok: true; stateJSON: string } | { ok: false; error: string } {
  let candidate: unknown;
  if (rawStateJSON !== undefined && rawStateJSON !== null && rawStateJSON !== "") {
    if (typeof rawStateJSON !== "string") {
      return { ok: false, error: "stateJSON must be a JSON string" };
    }
    const trimmed = rawStateJSON.trim();
    if (!trimmed) return { ok: true, stateJSON: "{}" };
    if (trimmed.length > MAX_APP_STATE_JSON_LEN) {
      return { ok: false, error: `stateJSON exceeds ${MAX_APP_STATE_JSON_LEN} character limit` };
    }
    try {
      candidate = JSON.parse(trimmed);
    } catch {
      return { ok: false, error: "invalid stateJSON" };
    }
  } else if (rawState !== undefined && rawState !== null && rawState !== "") {
    if (typeof rawState === "string") {
      const trimmed = rawState.trim();
      if (!trimmed) return { ok: true, stateJSON: "{}" };
      if (trimmed.length > MAX_APP_STATE_JSON_LEN) {
        return { ok: false, error: `state exceeds ${MAX_APP_STATE_JSON_LEN} character limit` };
      }
      try {
        candidate = JSON.parse(trimmed);
      } catch {
        return { ok: false, error: "invalid state JSON string" };
      }
    } else if (typeof rawState === "object" && !Array.isArray(rawState)) {
      candidate = rawState;
    } else {
      return { ok: false, error: "state must be a JSON object or JSON object string" };
    }
  } else {
    return { ok: true, stateJSON: "{}" };
  }

  if (!candidate || typeof candidate !== "object" || Array.isArray(candidate)) {
    return { ok: false, error: "app state must be a JSON object" };
  }
  const serialized = serializeSafeScriptJson(candidate);
  if (serialized.length > MAX_APP_STATE_JSON_LEN) {
    return { ok: false, error: `app state exceeds ${MAX_APP_STATE_JSON_LEN} character limit` };
  }
  return { ok: true, stateJSON: serialized };
}

function buildAppDocument(params: {
  frame: StoredAppFrame;
  origin: string;
  rawTicket: string;
  scriptNonce: string;
}): string {
  const { frame, origin, rawTicket, scriptNonce } = params;
  const encodedTicket = encodeURIComponent(rawTicket);
  const extraModules: Record<string, string> = {};
  for (const [spec, modId] of Object.entries(frame.moduleIdsBySpec)) {
    extraModules[spec] = `/api/indirect-code/apps/module/${modId}?t=${encodedTicket}`;
  }
  const importMap = buildJsxImportMap({
    react: REACT_SHIM_URL,
    kit: KIT_MODULE_URL,
    appKit: APP_KIT_MODULE_URL,
    libs: buildAppLibUrls(),
    extra: extraModules,
  });
  const accentAttr =
    frame.accent && VALID_DOC_ACCENTS.has(frame.accent) ? ` data-accent="${frame.accent}"` : "";
  const entryUrl = `/api/indirect-code/apps/module/${frame.entryModuleId}?t=${encodedTicket}`;

  return `<!doctype html>
<html data-theme="${frame.theme}"${accentAttr}><head><meta charset="utf-8">
<meta http-equiv="Content-Security-Policy" content="${appMetaCSP(scriptNonce, origin)}">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<style>${WIDGET_BASE_CSS}\n${APP_KIT_CSS}\n${escapeStyleClose(frame.appCss)}</style>
<script type="importmap" nonce="${scriptNonce}">${escapeScriptClose(importMap)}</script>
</head>
<body>
<div id="app-root"></div>
<script nonce="${scriptNonce}">window.__APP_META__ = ${frame.metaJSON};</script>
<script nonce="${scriptNonce}">${escapeScriptClose(REACT_RUNTIME_JS)}</script>
<script nonce="${scriptNonce}">${escapeScriptClose(buildRuntimeScript({ stateJSON: frame.stateJSON, appMode: true }))}</script>
<script type="module" src="${entryUrl}" crossorigin="anonymous"></script>
</body></html>`;
}

function privateError(status: number, message: string, req: Request): Response {
  const res = err(status, message, req);
  res.headers.set("Cache-Control", "private, no-store");
  res.headers.set("Referrer-Policy", "no-referrer");
  return res;
}

function immutableModuleHeaders(): Record<string, string> {
  return {
    "content-type": "text/javascript; charset=utf-8",
    "cache-control": "public, max-age=31536000, immutable",
    "access-control-allow-origin": "*",
    "x-content-type-options": "nosniff",
  };
}

const stmtOwnedHost = db.prepare<{ id: string }, [string, string]>(
  "SELECT id FROM remote_hosts WHERE id = ? AND user_id = ?",
);
const stmtDaemonHost = db.prepare<{ id: string }, [string]>(
  `SELECT h.id FROM remote_hosts h JOIN users u ON u.id = h.user_id
    WHERE h.daemon_token_hash = ? AND u.status = 'active'`,
);

function authorizeTicketRequest(
  rawTicket: string,
  expectedFrameId?: string,
): { ok: true; ticket: AppFrameTicketPayload; frame: StoredAppFrame } | { ok: false; status: number; error: string } {
  const ticket = verifyAppFrameTicket(rawTicket);
  if (!ticket) return { ok: false, status: 401, error: "invalid or expired app frame ticket" };
  if (expectedFrameId && ticket.f !== expectedFrameId) {
    return { ok: false, status: 403, error: "app frame ticket mismatch" };
  }
  if (!isSessionUsableForStream(ticket.u, ticket.j, ticket.fam)) {
    return { ok: false, status: 401, error: "session expired or revoked" };
  }
  const host = stmtOwnedHost.get(ticket.h, ticket.u);
  if (!host) {
    return { ok: false, status: 403, error: "host not owned by user" };
  }
  const entry = appFrames.get(ticket.f);
  if (!entry) {
    return { ok: false, status: 404, error: "app frame not found" };
  }
  const frame = entry.body;
  if (frame.ownerUserId !== ticket.u || frame.hostId !== ticket.h || frame.appId !== ticket.a) {
    return { ok: false, status: 403, error: "app frame ownership mismatch" };
  }
  return { ok: true, ticket, frame };
}

/* ---------------- route handler ---------------- */

export async function handleAppsRoute(
  path: string,
  req: Request,
  url: URL,
  server?: { requestIP(req: Request): { address: string } | null },
): Promise<Response | null> {
  if (!path.startsWith("/api/indirect-code/apps/")) return null;

  // POST /api/indirect-code/apps/lint (daemon token auth)
  if (path === "/api/indirect-code/apps/lint" && req.method === "POST") {
    const token = req.headers.get("authorization")?.replace(/^Bearer /, "") || "";
    const host = stmtDaemonHost.get(sha256Hex(token));
    if (!host) return err(401, "unauthorized daemon token", req);

    const body = await readJsonBody(req, 3_000_000);
    const appId =
      typeof body?.appId === "string"
        ? body.appId
        : typeof body?.app_id === "string"
          ? body.app_id
          : typeof body?.id === "string"
            ? body.id
            : "";
    const entry = typeof body?.entry === "string" ? body.entry : undefined;
    const files = body?.files;
    const test = typeof body?.test === "string" ? body.test : undefined;
    const rawMockRpc = body?.mockRpc ?? body?.mock_rpc;
    const mockRpc = rawMockRpc && typeof rawMockRpc === "object" && !Array.isArray(rawMockRpc)
      ? (rawMockRpc as Record<string, unknown>)
      : undefined;
    const meta = body?.meta && typeof body.meta === "object" && !Array.isArray(body.meta)
      ? (body.meta as Record<string, unknown>)
      : undefined;
    const screenshot = typeof body?.screenshot === "boolean" ? body.screenshot : undefined;
    const theme: "dark" | "light" | undefined =
      body?.theme === "light" ? "light" : body?.theme === "dark" ? "dark" : undefined;
    let viewport: { width?: number; height?: number } | undefined;
    if (body?.viewport && typeof body.viewport === "object" && !Array.isArray(body.viewport)) {
      const vp = body.viewport as Record<string, unknown>;
      const width = typeof vp.width === "number" && Number.isFinite(vp.width) ? vp.width : undefined;
      const height = typeof vp.height === "number" && Number.isFinite(vp.height) ? vp.height : undefined;
      if (width !== undefined || height !== undefined) {
        viewport = { width, height };
      }
    }

    if (!files || typeof files !== "object" || Array.isArray(files) || Object.keys(files).length === 0) {
      return err(400, "files map is required", req);
    }
    let totalLen = test ? test.length : 0;
    for (const val of Object.values(files as Record<string, unknown>)) {
      if (typeof val !== "string") return err(400, "all file entries must be strings", req);
      totalLen += val.length;
      if (totalLen > 2_500_000) return err(413, "app bundle too large", req);
    }

    try {
      const result = await runAppFrontendLint({
        appId,
        entry,
        files: files as Record<string, string>,
        test,
        mockRpc,
        meta,
        screenshot,
        theme,
        viewport,
        signal: req.signal,
      });
      return json(result, { req });
    } catch (e) {
      if (e instanceof WidgetLintBusyError) {
        const resp = err(503, e.message, req);
        resp.headers.set("Retry-After", "2");
        return resp;
      }
      console.error("[apps] lint internal error:", e);
      return json(
        {
          ok: false,
          errors: [{ phase: "compile", message: `internal lint error: ${e instanceof Error ? e.message : String(e)}` }],
          output: "",
          durationMs: 0,
        },
        { req },
      );
    }
  }

  // POST /api/indirect-code/apps/frame (JWT auth + host ownership)
  if (path === "/api/indirect-code/apps/frame" && req.method === "POST") {
    const { user, session } = await requireAuth(req);
    const body = await readJsonBody(req, 3_000_000);
    const hostId = typeof body?.hostId === "string" ? body.hostId.trim() : "";
    const appId = typeof body?.appId === "string" ? body.appId.trim() : "";
    if (!hostId || hostId.length > 128 || hasControlCharacters(hostId)) {
      return err(400, "valid hostId is required", req);
    }
    if (!appId || appId.length > 128 || hasControlCharacters(appId)) {
      return err(400, "valid appId is required", req);
    }
    const ownedHost = stmtOwnedHost.get(hostId, user.id);
    if (!ownedHost) {
      return err(403, "host not owned by user", req);
    }

    const files = body?.files;
    if (!files || typeof files !== "object" || Array.isArray(files) || Object.keys(files).length === 0) {
      return err(400, "files map is required", req);
    }
    const entry = typeof body?.entry === "string" ? body.entry : undefined;
    const theme: "dark" | "light" = body?.theme === "light" ? "light" : "dark";
    const accent =
      typeof body?.accent === "string" && VALID_DOC_ACCENTS.has(body.accent) ? body.accent : undefined;

    const bundled = bundleAppFrontend({ entry, files: files as Record<string, string> });
    if (!bundled.ok) {
      return json(
        {
          success: false,
          error: bundled.errors[0]?.message || "app compilation failed",
          errors: bundled.errors,
        },
        { status: 400, req },
      );
    }

    const moduleIdsBySpec: Record<string, string> = {};
    const allowedModuleIds = new Set<string>();
    let entryModuleId = "";
    for (const mod of bundled.modules) {
      const modId = contentId([mod.code]);
      appModules.put(modId, mod.code);
      moduleIdsBySpec[mod.virtualSpec] = modId;
      allowedModuleIds.add(modId);
      if (mod.virtualSpec === bundled.entrySpec) entryModuleId = modId;
    }

    const rawMeta: Record<string, unknown> =
      body?.meta && typeof body.meta === "object" && !Array.isArray(body.meta)
        ? (body.meta as Record<string, unknown>)
        : {};
    const stateParsed = normalizeAppStateJson(body?.stateJSON, body?.state);
    if (!stateParsed.ok) {
      return err(400, stateParsed.error, req);
    }
    const stateJSON = stateParsed.stateJSON;
    const safeCaps = sanitizeAppCapabilities(rawMeta.capabilities);
    const metaObj = {
      id: appId,
      name: typeof rawMeta.name === "string" && rawMeta.name.trim() ? rawMeta.name.slice(0, 120) : appId,
      description: typeof rawMeta.description === "string" ? rawMeta.description.slice(0, 500) : "",
      capabilities: safeCaps,
      backendStatus:
        typeof rawMeta.backendStatus === "string" && rawMeta.backendStatus.trim()
          ? rawMeta.backendStatus.slice(0, 32)
          : "connected",
    };
    const metaJSON = serializeSafeScriptJson(metaObj);

    const frameId = contentId([
      user.id,
      hostId,
      appId,
      theme,
      accent ?? "",
      stateJSON,
      metaJSON,
      bundled.appCss,
      entryModuleId,
      moduleIdsBySpec,
    ]);

    const existing = appFrames.get(frameId);
    const frameRecord: StoredAppFrame = existing
      ? existing.body
      : {
          frameId,
          ownerUserId: user.id,
          hostId,
          appId,
          theme,
          accent,
          entryModuleId,
          moduleIdsBySpec,
          allowedModuleIds,
          appCss: bundled.appCss,
          metaJSON,
          stateJSON,
        };
    appFrames.put(frameId, frameRecord);

    const expiresAt = Date.now() + APP_FRAME_TICKET_TTL_MS;
    const ticket = signAppFrameTicket({
      v: 1,
      u: user.id,
      j: session.jti,
      fam: session.family || session.jti,
      h: hostId,
      a: appId,
      f: frameId,
      exp: expiresAt,
    });

    const res = json(
      {
        success: true,
        frameId,
        url: `/api/indirect-code/apps/render/${frameId}?t=${encodeURIComponent(ticket)}`,
        expiresAt,
      },
      { req },
    );
    res.headers.set("Cache-Control", "private, no-store");
    res.headers.set("Referrer-Policy", "no-referrer");
    return res;
  }

  // GET /api/indirect-code/apps/render/:frameId?t=<ticket>
  const renderMatch = /^\/api\/indirect-code\/apps\/render\/([0-9a-f]{64})$/.exec(path);
  if (renderMatch && req.method === "GET") {
    const frameId = renderMatch[1]!;
    const rawTicket = url.searchParams.get("t") || "";
    const authz = authorizeTicketRequest(rawTicket, frameId);
    if (!authz.ok) return privateError(authz.status, authz.error, req);

    const origin = requestOrigin(req, server);
    const scriptNonce = makeScriptNonce();
    const html = buildAppDocument({ frame: authz.frame, origin, rawTicket, scriptNonce });
    return new Response(html, {
      status: 200,
      headers: {
        "content-type": "text/html; charset=utf-8",
        "cache-control": "private, no-store",
        "referrer-policy": "no-referrer",
        "vary": "host",
        "content-security-policy": appCSP(scriptNonce, origin),
        "x-content-type-options": "nosniff",
      },
    });
  }

  // GET /api/indirect-code/apps/module/:moduleId?t=<ticket>
  const moduleMatch = /^\/api\/indirect-code\/apps\/module\/([0-9a-f]{64})$/.exec(path);
  if (moduleMatch && req.method === "GET") {
    const moduleId = moduleMatch[1]!;
    const rawTicket = url.searchParams.get("t") || "";
    const authz = authorizeTicketRequest(rawTicket);
    if (!authz.ok) return privateError(authz.status, authz.error, req);
    if (!authz.frame.allowedModuleIds.has(moduleId)) {
      return privateError(403, "module does not belong to this app frame", req);
    }
    const mod = appModules.get(moduleId);
    if (!mod) return privateError(404, "app module not found", req);
    return new Response(mod.body, {
      status: 200,
      headers: {
        "content-type": "text/javascript; charset=utf-8",
        "cache-control": "private, no-store",
        "referrer-policy": "no-referrer",
        "access-control-allow-origin": "*",
        "x-content-type-options": "nosniff",
      },
    });
  }

  // GET /api/indirect-code/apps/lib/:file (immutable app-kit + app-only vendored libs)
  const appLibMatch = /^\/api\/indirect-code\/apps\/lib\/([\w.-]+)$/.exec(path);
  if (appLibMatch && req.method === "GET") {
    const file = appLibMatch[1]!;
    if (file === "app-kit.js") {
      return new Response(APP_KIT_MODULE_SOURCE, { headers: immutableModuleHeaders() });
    }
    if (APP_ONLY_MODULE_FILES.has(file)) {
      const source = readVendorFile(file);
      if (source == null) return err(404, "lib not vendored (run build)", req);
      return new Response(source, { headers: immutableModuleHeaders() });
    }
    return err(404, "unknown app lib", req);
  }

  return err(404, "not found", req);
}

/** @test-hook Bounded app frame store size. */
export function appFrameStoreSize(): number {
  return appFrames.size();
}
