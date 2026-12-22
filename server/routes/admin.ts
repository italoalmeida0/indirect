import { assignPlan, requirePlan } from "../billing";
import { catalogListSource, catalogWhere, type CatalogKind } from "../catalog";
import { LIMITS, SMTP_ENABLED } from "../config";
import { db, stmts, inImmediateTx, parseStripParams, type ProviderRow, type ProviderKeyRow, type ModelTargetRow, type ApiKeyRow, type UserRow, type AuthStyle, type ModelRow } from "../db";
import { encryptSecret, decryptSecret, randomToken, sha256Hex } from "../crypto";
import { requireAdmin, markUserSessionsRevoked, auditAdmin, effectiveRole, EFFECTIVE_ROLE_SQL } from "../auth";
import { disconnectSessionSockets, disconnectUserDaemons } from "./relay";
import { markKeyRevoked, publicKey } from "../keys";
import { dropKeyLimiter } from "../ratelimit";
import { GATEWAY_SECRET } from "../config";
import { sendInviteEmail, sendResetEmail } from "../email";
import { stickyClearAll } from "../failover";
import {
  getRoutingMode,
  setRoutingMode,
  syncProviderModels,
  previewProviderModels,
  publicModelAdmin,
  invalidateModelCache,
  modelTargetsFor,
  refreshModelMirror,
  refreshProviderKeyMirror,
  primaryAdminKey,
  type ModelTargetDto,
} from "../models";
import { ApiError, clientIp, err, ok, readJsonBody, v } from "../http";
import { hourlySeries, utcDate } from "../usage";
import { kvSnapshotCached } from "../tokens";
import { gridPage, parseGridQuery, parseCursor, buildGridWhere, type ColSpec } from "../gridql";
import { queryKeys } from "../keys";
import { normalizePricing, pricingColumns, modelPricingJoins, costAggFieldsSql } from "../pricing";
import { TOOL_CALL_MODES, type ToolCallMode } from "../tool-call-mode";
import { fetchOpenRouterCatalog, matchOpenRouterModel } from "../openrouter";
import { readUsageScope } from "../usage-filters";
import { readAuthorizedUsage } from "../authorized-usage";
import { requireLiveActor } from "../live-auth";
import { deletePolicy, listPolicies, readPolicy, upsertPolicy } from "../model-policy";
import { projectById, validateProjectAssignment } from "../projects";
import { assertAdminAccountMutationAllowed, assertMfaCanDisable, corporateAuthConfig, requiresSso } from "../auth-policy";
import { applyRetention, backupRoot, backupStatus, createBackup, deleteBackup, listBackups, verifyBackup } from "../backup";
import {
  COMMAND_CODE_SESSION_HEADER,
  isCommandCodeProvider,
  isSessionIdRequiredError,
  rememberCommandCodeProvider,
} from "../proxy/session-id";
import { existsSync } from "node:fs";
// The handler's `path` parameter is the request path; this alias keeps the
// filesystem join unambiguous.
import nodePath from "node:path";

/**
 * /api/admin/* — everything requires role=admin. Every mutation is audited.
 */

function publicProvider(p: ProviderRow, modelCount?: number, keys?: ProviderKeyRow[]) {
  return {
    id: p.id,
    name: p.name,
    openaiBaseUrl: p.openai_base_url,
    openaiAuthStyle: p.openai_auth_style,
    anthropicBaseUrl: p.anthropic_base_url,
    anthropicAuthStyle: p.anthropic_auth_style,
    responsesBaseUrl: p.responses_base_url,
    responsesAuthStyle: p.responses_auth_style,
    stripParams: parseStripParams(p.strip_params),
    enabled: !!p.enabled,
    priority: p.priority,
    createdAt: p.created_at,
    hasApiKey: !!p.api_key_enc,
    modelCount: modelCount ?? providerModelCount(p.id),
    // Upstream keys in failover order — NEVER including the key material.
    keys: (keys ?? providerKeysFor(p.id)).map(publicProviderKey),
  };
}

function providerKeysFor(providerId: string): ProviderKeyRow[] {
  return db
    .prepare<ProviderKeyRow, [string]>(
      "SELECT * FROM provider_keys WHERE provider_id = ? ORDER BY priority ASC, created_at ASC",
    )
    .all(providerId);
}

function publicProviderKey(k: ProviderKeyRow) {
  return {
    id: k.id,
    label: k.label,
    priority: k.priority,
    status: k.status,
    failCount: k.fail_count,
    cooldownUntil: k.cooldown_until,
    exhaustedReason: k.exhausted_reason,
    createdAt: k.created_at,
  };
}

/** Insert a new upstream key at the end of a provider's failover chain. */
async function addProviderKey(
  providerId: string,
  apiKey: string,
  label: string,
  onCommitted?: (row: ProviderKeyRow) => void,
  status: "active" | "disabled" = "active",
) {
  const id = randomToken(12);
  const enc = await encryptSecret(apiKey, GATEWAY_SECRET);
  const row = inImmediateTx(() => {
    const maxP = db
      .prepare<{ p: number | null }, [string]>("SELECT MAX(priority) AS p FROM provider_keys WHERE provider_id = ?")
      .get(providerId)!.p;
    const now = Date.now();
    db.prepare(
      `INSERT INTO provider_keys (id, provider_id, label, api_key_enc, priority, status, created_at, updated_at)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
    ).run(id, providerId, label, enc, (maxP ?? -10) + 10, status, now, now);
    refreshProviderKeyMirror(providerId);
    const inserted = db.prepare<ProviderKeyRow, [string]>("SELECT * FROM provider_keys WHERE id = ?").get(id)!;
    onCommitted?.(inserted);
    return inserted;
  });
  // New candidate in the chain: rebuild sticky lanes.
  stickyClearAll();
  return row;
}

/** Legacy single-key write: route an incoming `apiKey` to the provider's
 *  TOP-1 key row (create when missing), keeping the mirror invariant. */
function rotatePrimaryKeySync(providerId: string, apiKeyEnc: string): void {
  const top = providerKeysFor(providerId)[0];
  if (top) {
    // A new secret is a fresh credential: clear its visible failure counter.
    db.prepare(
      `UPDATE provider_keys SET api_key_enc = ?, status = 'active', fail_count = 0,
         cooldown_until = NULL, exhausted_reason = NULL, updated_at = ? WHERE id = ?`,
    ).run(apiKeyEnc, Date.now(), top.id);
  } else {
    const now = Date.now();
    db.prepare(
      `INSERT INTO provider_keys (id, provider_id, label, api_key_enc, priority, status, created_at, updated_at)
       VALUES (?, ?, 'primary', ?, 0, 'active', ?, ?)`,
    ).run(randomToken(12), providerId, apiKeyEnc, now, now);
  }
  refreshProviderKeyMirror(providerId);
}

function providerModelCount(providerId: string): number {
  return db
    .prepare<{ n: number }, [string]>("SELECT COUNT(*) AS n FROM models WHERE provider_id = ?")
    .get(providerId)!.n;
}

function validBaseUrl(raw: string | null, field: string): string | null {
  if (!raw) return null;
  let u: URL;
  try {
    u = new URL(raw);
  } catch {
    throw new ApiError(400, `${field} is not a valid URL`);
  }
  if (u.protocol !== "http:" && u.protocol !== "https:") {
    throw new ApiError(400, `${field} must be http(s)`);
  }
  return u.toString().replace(/\/+$/, "");
}

function authStyleField(body: Record<string, unknown>, field: string): AuthStyle | undefined {
  if (!(field in body)) return undefined;
  const val = body[field];
  if (val !== "bearer" && val !== "x-api-key") {
    throw new ApiError(400, `${field} must be "bearer" or "x-api-key"`);
  }
  return val;
}

async function providerWrite(body: Record<string, unknown>, existing?: ProviderRow) {
  const name =
    v.str(body, "name", { min: 1, max: 64, optional: !!existing }) ?? existing?.name;
  if (!name) throw new ApiError(400, "name is required");
  const openaiBaseUrl =
    "openaiBaseUrl" in body
      ? validBaseUrl(v.str(body, "openaiBaseUrl", { max: 512, optional: true }), "openaiBaseUrl")
      : (existing?.openai_base_url ?? null);
  const anthropicBaseUrl =
    "anthropicBaseUrl" in body
      ? validBaseUrl(v.str(body, "anthropicBaseUrl", { max: 512, optional: true }), "anthropicBaseUrl")
      : (existing?.anthropic_base_url ?? null);
  const responsesBaseUrl =
    "responsesBaseUrl" in body
      ? validBaseUrl(v.str(body, "responsesBaseUrl", { max: 512, optional: true }), "responsesBaseUrl")
      : (existing?.responses_base_url ?? null);
  const openaiAuthStyle =
    authStyleField(body, "openaiAuthStyle") ?? existing?.openai_auth_style ?? "bearer";
  const anthropicAuthStyle =
    authStyleField(body, "anthropicAuthStyle") ?? existing?.anthropic_auth_style ?? "x-api-key";
  const responsesAuthStyle =
    authStyleField(body, "responsesAuthStyle") ?? existing?.responses_auth_style ?? "bearer";
  const enabled = "enabled" in body ? !!body.enabled : existing ? !!existing.enabled : true;
  const priority =
    v.int(body, "priority", { min: 0, max: 10_000, optional: true }) ?? existing?.priority ?? 100;

  if (!openaiBaseUrl && !anthropicBaseUrl && !responsesBaseUrl) {
    throw new ApiError(400, "configure at least one base URL (openaiBaseUrl, anthropicBaseUrl or responsesBaseUrl)");
  }

  // apiKey: required on create; on update, only replaced when a non-empty value is sent.
  let apiKeyEnc = existing?.api_key_enc;
  const apiKey = v.str(body, "apiKey", { max: 512, optional: true });
  if (apiKey) apiKeyEnc = await encryptSecret(apiKey, GATEWAY_SECRET);
  if (!apiKeyEnc) throw new ApiError(400, "apiKey is required");

  // stripParams: top-level upstream body keys the provider rejects (e.g.
  // reasoning-only models refusing `temperature`). Absent PATCH fields keep
  // the existing value.
  let stripParams: string[] | undefined;
  if ("stripParams" in body) {
    const val = body.stripParams;
    if (
      !Array.isArray(val) ||
      val.length > 32 ||
      val.some((x) => typeof x !== "string" || x.length === 0 || x.length > 64)
    ) {
      throw new ApiError(400, "stripParams must be an array of up to 32 strings (1-64 chars each)");
    }
    stripParams = [...new Set(val as string[])];
  }
  const stripParamsJson =
    stripParams !== undefined ? JSON.stringify(stripParams) : (existing?.strip_params ?? "[]");

  return { name, openaiBaseUrl, anthropicBaseUrl, responsesBaseUrl, openaiAuthStyle, anthropicAuthStyle, responsesAuthStyle, enabled, priority, apiKeyEnc, stripParamsJson };
}

/** Validated model-registry column values for create/update. Absent PATCH
 *  fields keep the existing value; nullable fields accept explicit null. */
function modelFields(body: Record<string, unknown>, existing?: ModelRow) {
  const strOpt = (key: string, max: number): string | undefined => {
    if (!(key in body)) return undefined;
    const val = body[key];
    if (typeof val !== "string") throw new ApiError(400, `${key} must be a string`);
    if (val.length > max) throw new ApiError(400, `${key} is too long (max ${max})`);
    return val;
  };
  const arrOpt = (key: string): string[] | undefined => {
    if (!(key in body)) return undefined;
    const val = body[key];
    if (
      !Array.isArray(val) ||
      val.length > 24 ||
      val.some((x) => typeof x !== "string" || x.length === 0 || x.length > 64)
    ) {
      throw new ApiError(400, `${key} must be an array of up to 24 strings (≤64 chars each)`);
    }
    return val as string[];
  };
  const intOpt = (key: string, max: number): number | null | undefined => {
    if (!(key in body)) return undefined;
    const val = body[key];
    if (val === null) return null;
    if (typeof val !== "number" || !Number.isInteger(val) || val < 0 || val > max) {
      throw new ApiError(400, `${key} must be an integer between 0 and ${max}`);
    }
    return val;
  };
  const pricingOpt = (): {
    json: string | null;
    input: number | null;
    inputCache: number | null;
    inputCacheWrite: number | null;
    output: number | null;
  } | null | undefined => {
    if (!("pricing" in body)) return undefined;
    const val = body.pricing;
    if (val === null) return null;
    if (typeof val !== "object" || Array.isArray(val)) {
      throw new ApiError(400, "pricing must be an object of string or number values");
    }
    for (const [k, p] of Object.entries(val as Record<string, unknown>).slice(0, 16)) {
      if (k.length > 48) throw new ApiError(400, "pricing keys are too long");
      if (typeof p === "string" && p.length > 32) throw new ApiError(400, `pricing.${k} is too long`);
      if (normalizePricing({ [k]: p }) === null && p !== "") {
        throw new ApiError(400, `pricing.${k} must contain a numeric value`);
      }
    }
    const normalized = normalizePricing(val);
    const columns = pricingColumns(normalized);
    return {
      json: normalized ? JSON.stringify(normalized) : null,
      input: columns.input,
      inputCache: columns.inputCache,
      inputCacheWrite: columns.inputCacheWrite,
      output: columns.output,
    };
  };
  const boolOpt = (key: string): number | undefined => {
    if (!(key in body)) return undefined;
    return body[key] ? 1 : 0;
  };
  const jsonOr = (arr: string[] | undefined, prev: string): string =>
    arr === undefined ? prev : JSON.stringify(arr);

  // Nullable fields: undefined = keep, null = clear (must NOT use ?? chains,
  // which would turn an explicit clear into "keep").
  const cl = intOpt("contextLength", 1e10);
  const mol = intOpt("maxOutputLength", 1e10);
  const pricing = pricingOpt();
  const efforts = arrOpt("reasoningEfforts");
  const tcm = strOpt("toolCallMode", 16);
  if (tcm !== undefined && !TOOL_CALL_MODES.includes(tcm as ToolCallMode)) {
    throw new ApiError(400, "toolCallMode must be one of native, fallback, workaround, own");
  }

  return {
    upstream_model: strOpt("upstreamModel", 256) ?? existing?.upstream_model,
    name: strOpt("name", 256) ?? existing?.name ?? "",
    description: strOpt("description", 2000) ?? existing?.description ?? "",
    enabled: boolOpt("enabled") ?? existing?.enabled ?? 1,
    context_length: cl === undefined ? (existing?.context_length ?? null) : cl,
    max_output_length: mol === undefined ? (existing?.max_output_length ?? null) : mol,
    input_modalities: jsonOr(arrOpt("inputModalities"), existing?.input_modalities ?? '["text"]'),
    output_modalities: jsonOr(arrOpt("outputModalities"), existing?.output_modalities ?? '["text"]'),
    sampling_params: jsonOr(arrOpt("samplingParams"), existing?.sampling_params ?? "[]"),
    features: jsonOr(arrOpt("features"), existing?.features ?? "[]"),
    reasoning_efforts:
      efforts === undefined
        ? (existing?.reasoning_efforts ?? null)
        : efforts.length
          ? JSON.stringify(efforts)
          : null,
    pricing: pricing === undefined ? (existing?.pricing ?? null) : pricing?.json ?? null,
    pricing_input: pricing === undefined ? (existing?.pricing_input ?? null) : pricing?.input ?? null,
    pricing_input_cache: pricing === undefined ? (existing?.pricing_input_cache ?? null) : pricing?.inputCache ?? null,
    pricing_input_cache_write: pricing === undefined ? (existing?.pricing_input_cache_write ?? null) : pricing?.inputCacheWrite ?? null,
    pricing_output: pricing === undefined ? (existing?.pricing_output ?? null) : pricing?.output ?? null,
    tool_call_mode:
      tcm === undefined ? (existing?.tool_call_mode ?? "fallback") : (tcm as ToolCallMode),
  };
}

// ---------- model failover targets ----------

interface TargetInput {
  providerId: string;
  upstreamModel: string;
  enabled: boolean;
}

const MAX_MODEL_TARGETS = 8;

/** Validate a `targets` array (ordered failover chain) for a model. */
export function validateTargets(raw: unknown, modelId: string): TargetInput[] {
  if (!Array.isArray(raw)) throw new ApiError(400, "targets must be an array");
  if (raw.length < 1 || raw.length > MAX_MODEL_TARGETS) {
    throw new ApiError(400, `targets must have between 1 and ${MAX_MODEL_TARGETS} entries`);
  }
  const seen = new Set<string>();
  const exists = db.prepare<{ id: string }, [string]>("SELECT id FROM providers WHERE id = ?");
  return raw.map((t, i) => {
    if (!t || typeof t !== "object" || Array.isArray(t)) {
      throw new ApiError(400, `targets[${i}] must be an object`);
    }
    const o = t as Record<string, unknown>;
    const providerId = o.providerId;
    if (typeof providerId !== "string" || providerId.length > 64) {
      throw new ApiError(400, `targets[${i}].providerId must be a provider id string`);
    }
    if (!exists.get(providerId)) {
      throw new ApiError(400, `targets[${i}].providerId does not match any provider`);
    }
    if (seen.has(providerId)) {
      throw new ApiError(400, "the same provider cannot appear twice in a model's chain");
    }
    seen.add(providerId);
    let upstreamModel = modelId;
    if (o.upstreamModel !== undefined && o.upstreamModel !== null && o.upstreamModel !== "") {
      if (typeof o.upstreamModel !== "string" || o.upstreamModel.length > 256 || /\s/.test(o.upstreamModel)) {
        throw new ApiError(400, `targets[${i}].upstreamModel is invalid (max 256 chars, no spaces)`);
      }
      upstreamModel = o.upstreamModel;
    }
    return { providerId, upstreamModel, enabled: o.enabled !== false };
  });
}

/** Replace a model's whole failover chain (order = priority) + mirror. */
function replaceModelTargetsSync(modelId: string, targets: TargetInput[]): void {
  db.prepare("DELETE FROM model_targets WHERE model_id = ?").run(modelId);
  const ins = db.prepare(
    "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?)",
  );
  const now = Date.now();
  targets.forEach((t, i) => ins.run(modelId, t.providerId, t.upstreamModel, i * 10, t.enabled ? 1 : 0, now));
  refreshModelMirror(modelId);
}

/** Legacy single-link edit (PATCH providerId/upstreamModel): sync the TOP-1
 *  target; `providerId === null` drops the top of the chain. */
function upsertPrimaryTarget(modelId: string, providerId: string | null, upstreamModel: string): void {
  const qFirst = db.prepare<ModelTargetRow, [string]>(
    "SELECT * FROM model_targets WHERE model_id = ? ORDER BY priority ASC LIMIT 1",
  );
  const first = qFirst.get(modelId);
  // One provider may only appear once per model (chain PRIMARY KEY).
  db.prepare("DELETE FROM model_targets WHERE model_id = ? AND provider_id = ?").run(
    modelId,
    providerId ?? "__none__",
  );
  if (providerId === null) {
    if (first) {
      db.prepare("DELETE FROM model_targets WHERE model_id = ? AND provider_id = ?").run(modelId, first.provider_id);
    }
  } else if (first) {
    db.prepare("DELETE FROM model_targets WHERE model_id = ? AND provider_id = ?").run(modelId, first.provider_id);
    db.prepare(
      "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, ?, ?, 1, ?)",
    ).run(modelId, providerId, upstreamModel, first.priority, first.created_at);
  } else {
    db.prepare(
      "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, ?, 0, 1, ?)",
    ).run(modelId, providerId, upstreamModel, Date.now());
  }
  refreshModelMirror(modelId);
  // Single-link edit changes the chain: rebuild sticky lanes.
  stickyClearAll();
}

export async function handleAdminRoute(path: string, req: Request, url: URL): Promise<Response | null> {
  const ctx = await requireAdmin(req); // every admin route is gated
  const ip = clientIp(req);

  // ================= providers =================

  // TEST-ONLY E2E hook (scripts/test-indirect-compaction-e2e.ts): arm a
  // one-shot forced context-overflow on the next proxied POST. Only
  // registered when E2E_FORCE_OVERFLOW=1 — absent in production.
  // Never remove the env gate.
  if (process.env.E2E_FORCE_OVERFLOW && path === "/api/admin/e2e-overflow" && req.method === "POST") {
    const body = await readJsonBody(req, 1024).catch(() => ({} as any));
    (globalThis as any).__e2eOverflowArmed = (body as any)?.armed !== false;
    return ok({ armed: !!(globalThis as any).__e2eOverflowArmed }, req);
  }
  if (process.env.E2E_FORCE_OVERFLOW && path === "/api/admin/e2e-overflow" && req.method === "GET") {
    return ok({ armed: !!(globalThis as any).__e2eOverflowArmed }, req);
  }

  const catalogFacets = path.match(/^\/api\/admin\/(providers|models|users|keys|audit)\/filter-options$/);
  if (catalogFacets && req.method === "GET") {
    return readAuthorizedUsage(ctx, req,
      () => ({ kind: "catalog-facets", catalog: catalogFacets[1] as CatalogKind, userId: null, search: url.searchParams.toString(), scope: { from: null, to: Infinity, selection: {} } }),
      (result) => ok(result, req));
  }
  if (path === "/api/admin/models/selection" && req.method === "GET") {
    const source = catalogListSource("models", url.searchParams, null);
    if (url.searchParams.has("selected_ids")) {
      let ids: unknown;
      try { ids = JSON.parse(url.searchParams.get("selected_ids")!); } catch { return err(400, "selected_ids is invalid", req); }
      if (!Array.isArray(ids) || ids.length > 10000 || ids.some((id) => typeof id !== "string" || !id || id.length > 256)) return err(400, "selected_ids is invalid", req);
      source.sql = `SELECT * FROM (${source.sql}) WHERE id IN (SELECT value FROM json_each(?))`;
      source.params.push(JSON.stringify(ids));
    }
    const rows = db.prepare<{ id: string }, Array<string | number>>(`SELECT id FROM (${source.sql}) ORDER BY id LIMIT 10001`).all(...source.params);
    if (rows.length > 10000) return err(400, "Select up to 10,000 models at a time. Narrow your filters first.", req);
    return ok({ ids: rows.map((row) => row.id) }, req);
  }

  if (path === "/api/admin/providers" && req.method === "GET") {
    const source = url.searchParams.has("selection") ? catalogListSource("providers", url.searchParams, null) : { sql: "SELECT * FROM providers", params: [] };
    const grid = url.searchParams.has("limit") || url.searchParams.has("selection") ? parseGridQuery(url) : null;
    const page = grid ? gridPage({ baseSql: source.sql, baseParams: source.params,
      cols: { name: { col: "name" }, enabled: { col: "enabled", kind: "number" }, priority: { col: "priority", kind: "number" }, createdAt: { col: "created_at", kind: "number" } }, grid, defaultOrder: "priority ASC", tieBreak: "id ASC" }) : null;
    const rows = (page?.rows ?? db.prepare<ProviderRow, Array<string | number>>(`SELECT * FROM (${source.sql}) ORDER BY priority ASC, created_at ASC`).all(...source.params)) as ProviderRow[];
    const counts = new Map(
      db
        .query<{ provider_id: string; n: number }, []>(
          "SELECT provider_id, COUNT(*) AS n FROM models GROUP BY provider_id",
        )
        .all()
        .map((r) => [r.provider_id, r.n]),
    );
    const keysByProvider = new Map<string, ProviderKeyRow[]>();
    for (const k of db
      .query<ProviderKeyRow, [string]>("SELECT * FROM provider_keys WHERE provider_id IN (SELECT value FROM json_each(?)) ORDER BY priority ASC, created_at ASC")
      .all(JSON.stringify(rows.map((provider) => provider.id)))) {
      const list = keysByProvider.get(k.provider_id);
      if (list) list.push(k);
      else keysByProvider.set(k.provider_id, [k]);
    }
    return ok(
      { providers: rows.map((p) => publicProvider(p, counts.get(p.id) ?? 0, keysByProvider.get(p.id) ?? [])), ...(page ? { total: page.total } : {}) },
      req,
    );
  }

  if (path === "/api/admin/providers" && req.method === "POST") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const data = await providerWrite(body);
    const plainApiKey = v.str(body, "apiKey", { max: 512, optional: true });
    const id = randomToken(12);
    const dual = !!data.openaiBaseUrl && !!data.anthropicBaseUrl;
    const row = inImmediateTx(() => {
      const now = Date.now();
      db.prepare(
        `INSERT INTO providers (id, name, openai_base_url, anthropic_base_url, responses_base_url, openai_auth_style, anthropic_auth_style, responses_auth_style, strip_params, api_key_enc, enabled, priority, created_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
      ).run(
        id,
        data.name,
        data.openaiBaseUrl,
        data.anthropicBaseUrl,
        data.responsesBaseUrl,
        data.openaiAuthStyle,
        data.anthropicAuthStyle,
        data.responsesAuthStyle,
        data.stripParamsJson,
        data.apiKeyEnc!,
        data.enabled ? 1 : 0,
        data.priority,
        now,
      );
      // The submitted key becomes the provider's primary upstream key.
      db.prepare(
        `INSERT INTO provider_keys (id, provider_id, label, api_key_enc, priority, status, created_at, updated_at)
         VALUES (?, ?, 'primary', ?, 0, 'active', ?, ?)`,
      ).run(randomToken(12), id, data.apiKeyEnc!, now, now);
      auditAdmin(
        ctx.user,
        "provider.created",
        id,
        { name: data.name, ...(plainApiKey && dual ? { import: "pending-choice" } : {}) },
        ip,
      );
      return db.prepare<ProviderRow, [string]>("SELECT * FROM providers WHERE id = ?").get(id)!;
    });
    invalidateModelCache();
    // Dual-capability provider: don't import yet — preview both /models lists
    // and let the dashboard confirm the import. Single-capability:
    // auto-import right away.
    if (plainApiKey && dual) {
      const preview = await previewProviderModels(row, plainApiKey);
      return ok({ provider: publicProvider(row), preview }, req);
    }
    // Model registry auto-import: best-effort — a failing /models endpoint
    // yields per-capability errors in `sync` but never blocks creation.
    const sync = plainApiKey ? await syncProviderModels(row, plainApiKey) : {};
    return ok({ provider: publicProvider(row), sync }, req);
  }

  // Failover order of providers themselves (used by passthrough mode and as
  // display order): the submitted id list IS the new order.
  if (path === "/api/admin/providers/reorder" && req.method === "POST") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const ids = body.ids;
    if (
      !Array.isArray(ids) ||
      ids.length === 0 ||
      ids.length > 500 ||
      ids.some((x) => typeof x !== "string" || !/^[a-f0-9]{24}$/.test(x))
    ) {
      throw new ApiError(400, "ids must be an array of provider ids");
    }
    const existing = db.prepare<{ id: string }, []>("SELECT id FROM providers").all();
    if (ids.length !== existing.length || existing.some((p) => !ids.includes(p.id))) {
      throw new ApiError(400, "ids must list every provider exactly once");
    }
    inImmediateTx(() => {
      const upd = db.prepare("UPDATE providers SET priority = ? WHERE id = ?");
      (ids as string[]).forEach((pid, i) => upd.run(i * 10, pid));
      auditAdmin(ctx.user, "providers.reordered", undefined, { count: ids.length }, ip);
    });
    // Provider order changed: sticky winners may now be wrong-ordered —
    // lanes rebuild from the new order.
    stickyClearAll();
    invalidateModelCache();
    const rows = db
      .prepare<ProviderRow, []>("SELECT * FROM providers ORDER BY priority ASC, created_at ASC")
      .all();
    return ok({ providers: rows.map((p) => publicProvider(p)) }, req);
  }

  const providerMatch = path.match(/^\/api\/admin\/providers\/([a-f0-9]{24})(\/test|\/sync-models|\/keys|\/keys\/reorder|\/keys\/([a-f0-9]{24}))?$/);
  if (providerMatch) {
    const providerId = providerMatch[1]!;
    const action = providerMatch[2] ?? "";
    const keyId = providerMatch[3];
    const isTest = action === "/test";
    const isSync = action === "/sync-models";
    const existing = db
      .prepare<ProviderRow, [string]>("SELECT * FROM providers WHERE id = ?")
      .get(providerId);
    if (!existing) return err(404, "provider not found", req);

    // ---------- upstream keys (failover chain) ----------

    if (req.method === "POST" && action === "/keys") {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      const apiKey = v.str(body, "apiKey", { min: 1, max: 512 })!;
      const label = v.str(body, "label", { max: 64, optional: true }) ?? "";
      const row = await addProviderKey(providerId, apiKey, label.trim(), (inserted) => {
        auditAdmin(ctx.user, "provider_key.created", inserted.id, { provider: providerId, label: inserted.label }, ip);
      });
      invalidateModelCache();
      return ok({ key: publicProviderKey(row) }, req);
    }

    if (req.method === "POST" && action === "/keys/reorder") {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      const ids = body.ids;
      const current = providerKeysFor(providerId);
      if (
        !Array.isArray(ids) ||
        ids.length !== current.length ||
        current.some((k) => !ids.includes(k.id)) ||
        ids.some((x) => typeof x !== "string")
      ) {
        throw new ApiError(400, "ids must list every key of this provider exactly once");
      }
      inImmediateTx(() => {
        const upd = db.prepare("UPDATE provider_keys SET priority = ?, updated_at = ? WHERE id = ?");
        const now = Date.now();
        (ids as string[]).forEach((kid, i) => upd.run(i * 10, now, kid));
        // A new key became top-1: the mirror follows.
        refreshProviderKeyMirror(providerId);
        auditAdmin(ctx.user, "provider_keys.reordered", providerId, { count: ids.length }, ip);
      });
      // Key order changed: lanes rebuild from the new order.
      stickyClearAll();
      invalidateModelCache();
      return ok({ keys: providerKeysFor(providerId).map(publicProviderKey) }, req);
    }

    if (keyId) {
      const keyRow = db
        .prepare<ProviderKeyRow, [string, string]>(
          "SELECT * FROM provider_keys WHERE id = ? AND provider_id = ?",
        )
        .get(keyId, providerId);
      if (!keyRow) return err(404, "key not found", req);

      if (req.method === "PATCH") {
        const body = await readJsonBody(req, LIMITS.apiBodyBytes);
        let { label, status, api_key_enc } = keyRow;
        let failCount = keyRow.fail_count;
        let cooldownUntil = keyRow.cooldown_until;
        let exhaustedReason = keyRow.exhausted_reason;
        if ("label" in body) {
          label = v.str(body, "label", { max: 64, optional: true }) ?? "";
        }
        if ("apiKey" in body) {
          // New secret = fresh credential: wipe billing/auth/transient state.
          const apiKey = v.str(body, "apiKey", { min: 1, max: 512 })!;
          api_key_enc = await encryptSecret(apiKey, GATEWAY_SECRET);
          status = "active";
          failCount = 0;
          cooldownUntil = null;
          exhaustedReason = null;
        }
        if ("status" in body) {
          if (body.status !== "active" && body.status !== "disabled") {
            throw new ApiError(400, 'status must be "active" or "disabled"');
          }
          status = body.status;
          if (status === "active") {
            failCount = 0;
            cooldownUntil = null;
            exhaustedReason = null;
          }
        }
        const row = inImmediateTx(() => {
          db.prepare(
            `UPDATE provider_keys SET label = ?, api_key_enc = ?, status = ?, fail_count = ?,
               cooldown_until = ?, exhausted_reason = ?, updated_at = ? WHERE id = ?`,
          ).run(label, api_key_enc, status, failCount, cooldownUntil, exhaustedReason, Date.now(), keyId);
          refreshProviderKeyMirror(providerId);
          auditAdmin(
            ctx.user,
            status !== keyRow.status && status === "active" ? "provider_key.reenabled" : "provider_key.updated",
            keyId,
            { provider: providerId, status },
            ip,
          );
          return db.prepare<ProviderKeyRow, [string]>("SELECT * FROM provider_keys WHERE id = ?").get(keyId)!;
        });
        // Key identity/order may have changed (rotation, re-enable,
        // disable): drop every sticky winner so lanes rebuild from the
        // current priority order instead of a stale candidate.
        stickyClearAll();
        invalidateModelCache();
        return ok({ key: publicProviderKey(row) }, req);
      }

      if (req.method === "DELETE") {
        // providers.api_key_enc is NOT NULL — the failover chain must never
        // become empty. Deleting the last key would orphan the provider.
        inImmediateTx(() => {
          const n = db
            .prepare<{ n: number }, [string]>("SELECT COUNT(*) AS n FROM provider_keys WHERE provider_id = ?")
            .get(providerId)!.n;
          if (n <= 1) throw new ApiError(400, "a provider needs at least one upstream key");
          db.prepare("DELETE FROM provider_keys WHERE id = ?").run(keyId);
          refreshProviderKeyMirror(providerId);
          auditAdmin(ctx.user, "provider_key.deleted", keyId, { provider: providerId, label: keyRow.label }, ip);
        });
        // Same as PATCH above: a deleted key must not stay pinned as a
        // sticky winner.
        stickyClearAll();
        invalidateModelCache();
        return ok({ deleted: true }, req);
      }
    }

    if (req.method === "PATCH" && !action) {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      const data = await providerWrite(body, existing);
      const priKeyRotated = !!v.str(body, "apiKey", { max: 512, optional: true });
      const row = inImmediateTx(() => {
        db.prepare(
          `UPDATE providers SET name = ?, openai_base_url = ?, anthropic_base_url = ?, responses_base_url = ?, openai_auth_style = ?, anthropic_auth_style = ?, responses_auth_style = ?, strip_params = ?, api_key_enc = ?, enabled = ?, priority = ?
           WHERE id = ?`,
        ).run(
          data.name,
          data.openaiBaseUrl,
          data.anthropicBaseUrl,
          data.responsesBaseUrl,
          data.openaiAuthStyle,
          data.anthropicAuthStyle,
          data.responsesAuthStyle,
          data.stripParamsJson,
          data.apiKeyEnc!,
          data.enabled ? 1 : 0,
          data.priority,
          providerId,
        );
        // A submitted apiKey rotates the TOP-1 upstream key (legacy single-key
        // semantics) and refreshes its failure state.
        if (priKeyRotated) rotatePrimaryKeySync(providerId, data.apiKeyEnc!);
        auditAdmin(ctx.user, "provider.updated", providerId, { name: data.name }, ip);
        return db.prepare<ProviderRow, [string]>("SELECT * FROM providers WHERE id = ?").get(providerId)!;
      });
      // Identity/order/capabilities may have changed: rebuild sticky lanes.
      stickyClearAll();
      invalidateModelCache();
      return ok({ provider: publicProvider(row) }, req);
    }

    if (req.method === "DELETE" && !action) {
      // Default: models keep their rows; targets pointing at this provider
      // cascade away, so models with no remaining targets become orphaned
      // (badge "no provider") and can be re-linked from the Models tab.
      // ?deleteModels=true opts into cascading deletion.
      const deleteModels = url.searchParams.get("deleteModels") === "true";
      const n = providerModelCount(providerId);
      const affected = db
        .prepare<{ model_id: string }, [string]>(
          "SELECT DISTINCT model_id FROM model_targets WHERE provider_id = ?",
        )
        .all(providerId)
        .map((r) => r.model_id);
      inImmediateTx(() => {
        if (deleteModels) db.prepare("DELETE FROM models WHERE provider_id = ?").run(providerId);
        db.prepare("DELETE FROM providers WHERE id = ?").run(providerId);
        for (const mid of affected) refreshModelMirror(mid);
        auditAdmin(
          ctx.user,
          "provider.deleted",
          providerId,
          { name: existing.name, models: deleteModels ? { deleted: n } : { orphaned: n } },
          ip,
        );
      });
      // Provider gone (keys cascade away): stale winners must not survive.
      stickyClearAll();
      invalidateModelCache();
      return ok(
        { deleted: true, modelsDeleted: deleteModels ? n : 0, modelsOrphaned: deleteModels ? 0 : n },
        req,
      );
    }

    if (req.method === "POST" && isSync) {
      // Re-run the registry import on demand (models added upstream since the
      // provider was created). Imports the union of the configured lists;
      // duplicates are skipped; admin edits survive.
      const key = await primaryAdminKey(providerId);
      if (!key) return err(400, "provider has no upstream key", req);
      const sync = await syncProviderModels(existing, key);
      auditAdmin(ctx.user, "provider.models_synced", providerId, { sync }, ip);
      return ok({ sync }, req);
    }

    if (req.method === "POST" && isTest) {
      // Smoke-test the upstream with a real key (never echoing it back).
      // Optional JSON body { cap?, model?, keyId? } — keyId tests one
      // specific key of the failover chain instead of the top usable one.
      let body: Record<string, unknown> = {};
      if ((req.headers.get("content-type") ?? "").includes("application/json")) {
        body = await readJsonBody(req, LIMITS.apiBodyBytes);
      }
      const model = v.str(body, "model", { max: 256, optional: true });
      const capReq = v.str(body, "cap", { max: 16, optional: true });
      if (capReq && capReq !== "openai" && capReq !== "anthropic") {
        return err(400, 'cap must be "openai" or "anthropic"', req);
      }

      let key: string | null;
      const keyIdReq = v.str(body, "keyId", { max: 64, optional: true });
      if (keyIdReq) {
        const kr = db
          .prepare<ProviderKeyRow, [string, string]>(
            "SELECT * FROM provider_keys WHERE id = ? AND provider_id = ?",
          )
          .get(keyIdReq, providerId);
        if (!kr) return err(404, "key not found", req);
        try {
          key = await decryptSecret(kr.api_key_enc, GATEWAY_SECRET);
        } catch {
          return err(500, "key material is unreadable", req);
        }
      } else {
        key = await primaryAdminKey(providerId);
      }
      if (!key) return err(400, "provider has no usable upstream key", req);
      const headersFor = (cap: "openai" | "anthropic" | "responses"): Record<string, string> => {
        const style =
          cap === "openai"
            ? existing.openai_auth_style
            : cap === "responses"
              ? existing.responses_auth_style
              : existing.anthropic_auth_style;
        const h: Record<string, string> =
          style === "x-api-key" ? { "x-api-key": key } : { Authorization: `Bearer ${key}` };
        if (cap === "anthropic") h["anthropic-version"] = "2023-06-01";
        h["Content-Type"] = "application/json";
        return h;
      };

      const results: Record<string, unknown> = {};

      if (model) {
        const cap = (capReq ?? (existing.openai_base_url ? "openai" : existing.responses_base_url ? "responses" : "anthropic")) as
          | "openai"
          | "anthropic"
          | "responses";
        const base =
          cap === "openai" ? existing.openai_base_url : cap === "responses" ? existing.responses_base_url : existing.anthropic_base_url;
        if (!base) return err(400, `provider has no ${cap} base URL configured`, req);
        const started = performance.now();
        try {
          const testUrl = `${base}${cap === "openai" ? "/chat/completions" : cap === "responses" ? "/responses" : "/messages"}`;
          const testBody = JSON.stringify(
            cap === "responses"
              ? { model, input: "Say hello in one short sentence.", max_output_tokens: 16 }
              : cap === "openai"
                ? {
                    model,
                    max_tokens: 16,
                    messages: [{ role: "user", content: "Say hello in one short sentence." }],
                  }
                : {
                    model,
                    max_tokens: 16,
                    messages: [{ role: "user", content: "Say hello in one short sentence." }],
                  },
          );
          let sendCcSession = isCommandCodeProvider({
            baseUrl: base,
            providerName: existing.name,
            providerId,
          });
          let res!: Response;
          let text = "";
          for (let attempt = 0; attempt < 2; attempt++) {
            const h = headersFor(cap);
            if (sendCcSession) h[COMMAND_CODE_SESSION_HEADER] = crypto.randomUUID();
            res = await fetch(testUrl, {
              method: "POST",
              signal: AbortSignal.timeout(20_000),
              headers: h,
              body: testBody,
            });
            text = await res.text();
            if (attempt === 0 && !sendCcSession && isSessionIdRequiredError(res.status, text)) {
              rememberCommandCodeProvider(providerId);
              sendCcSession = true;
              continue;
            }
            break;
          }
          let reply: string | undefined;
          try {
            const j = JSON.parse(text);
            reply = (
              cap === "openai"
                ? j?.choices?.[0]?.message?.content
                : cap === "responses"
                  ? j?.output?.find((o: any) => o?.type === "message")?.content?.[0]?.text
                  : j?.content?.[0]?.text
            )?.slice(0, 240);
          } catch {}
          results[cap] = {
            reachable: true,
            status: res.status,
            latencyMs: Math.round(performance.now() - started),
            model,
            ...(reply ? { reply } : {}),
            ...(res.status >= 400 ? { upstreamError: text.slice(0, 300) } : {}),
          };
        } catch (e) {
          results[cap] = { reachable: false, model, error: (e as Error).message.slice(0, 160) };
        }
      } else {
        // Only chat and Messages expose GET /models; a responses-only
        // provider is covered by the sibling lists.
        for (const cap of ["openai", "anthropic"] as const) {
          const base = cap === "openai" ? existing.openai_base_url : existing.anthropic_base_url;
          if (!base) continue;
          const started = performance.now();
          try {
            const res = await fetch(`${base}/models`, {
              signal: AbortSignal.timeout(8_000),
              headers: headersFor(cap),
            });
            const text = await res.text();
            let models: string[] = [];
            try {
              const j = JSON.parse(text);
              if (Array.isArray(j?.data)) {
                models = j.data
                  .map((m: any) => String(m?.id ?? ""))
                  .filter(Boolean)
                  .slice(0, 100);
              }
            } catch {}
            results[cap] = {
              reachable: true,
              status: res.status,
              latencyMs: Math.round(performance.now() - started),
              models,
            };
          } catch (e) {
            results[cap] = { reachable: false, error: (e as Error).message.slice(0, 160) };
          }
        }
      }
      auditAdmin(ctx.user, "provider.tested", providerId, model ? { model } : undefined, ip);
      return ok({ results }, req);
    }
  }

  // ================= settings =================

  if (path === "/api/admin/settings" && req.method === "GET") {
    return ok({ settings: { routingMode: getRoutingMode() } }, req);
  }

  if (path === "/api/admin/settings" && req.method === "PATCH") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const mode = v.str(body, "routingMode", { max: 16 });
    if (mode !== "passthrough" && mode !== "router") {
      throw new ApiError(400, 'routingMode must be "passthrough" or "router"');
    }
    inImmediateTx(() => {
      setRoutingMode(mode);
      auditAdmin(ctx.user, "settings.updated", "routing_mode", { routingMode: mode }, ip);
    });
    invalidateModelCache();
    return ok({ settings: { routingMode: mode } }, req);
  }

  // ================= models (registry) =================

  if ((path === "/api/admin/models" && req.method === "GET") || (path === "/api/admin/models/query" && req.method === "POST")) {
    const grid = url.searchParams.has("limit") || url.searchParams.has("selection") || req.method === "POST" ? parseGridQuery(url) : null;
    let selectedIds: string[] | null = null;
    // A bounded read payload can hold 10,000 IDs without putting them in a
    // URL. Mutations retain their smaller cap and delete in 500-ID batches.
    const selectedRaw = req.method === "POST"
      ? JSON.stringify((await readJsonBody(req, 4 * 1024 * 1024)).selected_ids ?? null)
      : url.searchParams.get("selected_ids");
    if (selectedRaw !== null) {
      try {
        const parsed = JSON.parse(selectedRaw);
        if (!Array.isArray(parsed) || parsed.length > 10_000) return err(400, "selected_ids is invalid", req);
        if (parsed.some((id) => typeof id !== "string" || id.length === 0 || id.length > 256)) {
          return err(400, "selected_ids is invalid", req);
        }
        selectedIds = parsed;
      } catch {
        return err(400, "selected_ids is invalid", req);
      }
    }
    const catalog = url.searchParams.has("selection") ? catalogListSource("models", url.searchParams, null) : null;
    const selectedWhere = selectedIds === null ? "" : " WHERE m.id IN (SELECT value FROM json_each(?))";
    const page = grid
      ? gridPage({
          baseSql: catalog ? `SELECT m.* FROM (${catalog.sql}) m${selectedWhere}` : `SELECT m.*, p.name AS provider_name
                    FROM models m LEFT JOIN providers p ON p.id = m.provider_id${selectedWhere}`,
          baseParams: [...(catalog?.params ?? []), ...(selectedIds === null ? [] : [JSON.stringify(selectedIds)])],
          cols: {
            id: { col: "id" },
            providerId: { col: "provider_id" },
            providerName: { col: "provider_name" },
            upstreamModel: { col: "upstream_model" },
            name: { col: "name" },
            source: { col: "source" },
            enabled: { col: "enabled", kind: "number" },
            contextLength: { col: "context_length", kind: "number" },
            pricing_input: { col: "pricing_input * 1000000", kind: "number" },
            pricing_cache: { col: "pricing_input_cache * 1000000", kind: "number" },
            pricing_cache_write: { col: "pricing_input_cache_write * 1000000", kind: "number" },
            pricing_output: { col: "pricing_output * 1000000", kind: "number" },
            createdAt: { col: "created_at", kind: "number" },
            updatedAt: { col: "updated_at", kind: "number" },
          },
          grid,
          defaultOrder: "id ASC",
          tieBreak: "id ASC",
        })
      : null;
    const rows = (page?.rows ?? (selectedIds === null
      ? db
          .prepare<ModelRow & { provider_name: string | null }, []>(
            `SELECT m.*, p.name AS provider_name FROM models m
             LEFT JOIN providers p ON p.id = m.provider_id
             ORDER BY m.id`,
          )
          .all()
      : db
          .prepare<ModelRow & { provider_name: string | null }, [string]>(
            `SELECT m.*, p.name AS provider_name FROM models m
             LEFT JOIN providers p ON p.id = m.provider_id
             WHERE m.id IN (SELECT value FROM json_each(?))
             ORDER BY m.id`,
          )
          .all(JSON.stringify(selectedIds)))) as Array<ModelRow & { provider_name: string | null }>;
    const byModel = new Map<string, ModelTargetDto[]>();
    const modelIds = rows.map((m) => m.id);
    if (modelIds.length > 0) {
      const placeholders = modelIds.map(() => "?").join(",");
      const targetRows = db
        .prepare<ModelTargetDto & { model_id: string }, any>(
          `SELECT t.model_id, t.provider_id AS "providerId", p.name AS "providerName",
                  t.upstream_model AS "upstreamModel", t.priority, t.enabled
           FROM model_targets t JOIN providers p ON p.id = t.provider_id
           WHERE t.model_id IN (${placeholders}) ORDER BY t.priority ASC`,
        )
        .all(...(modelIds as any));
      for (const t of targetRows) {
        const dto: ModelTargetDto = {
          providerId: t.providerId,
          providerName: t.providerName,
          upstreamModel: t.upstreamModel,
          priority: t.priority,
          enabled: !!t.enabled,
        };
        const list = byModel.get(t.model_id);
        if (list) list.push(dto);
        else byModel.set(t.model_id, [dto]);
      }
    }
    const models = rows.map((m) => publicModelAdmin(m, byModel.get(m.id) ?? []));
    if (grid && page) return ok({ models, total: page.total, limit: grid.limit, offset: grid.offset }, req);
    return ok({ models }, req);
  }

  if (path === "/api/admin/models" && req.method === "POST") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const id = v.str(body, "id", { min: 1, max: 256 })!;
    // eslint-disable-next-line no-control-regex -- intentional: reject control chars in model ids
    if (/\s|[\x00-\x1f]/.test(id)) {
      throw new ApiError(400, "id must not contain whitespace or control characters");
    }
    if (db.prepare<{ id: string }, [string]>("SELECT id FROM models WHERE id = ?").get(id)) {
      throw new ApiError(409, "a model with this id is already registered");
    }
    // Either a single providerId (legacy) or an ordered targets chain.
    const targets = "targets" in body ? validateTargets(body.targets, id) : null;
    const providerId = targets?.[0]?.providerId ?? v.str(body, "providerId", { min: 1, max: 64 })!;
    const provider = db
      .prepare<ProviderRow, [string]>("SELECT * FROM providers WHERE id = ?")
      .get(providerId);
    if (!provider) throw new ApiError(400, "providerId does not match any provider");
    const f = modelFields(body);
    const upstreamModel =
      targets?.[0]?.upstreamModel ?? f.upstream_model ?? id;

    // Auto-enrich missing pricing and metadata from OpenRouter on creation only
    const openRouterCatalog = await fetchOpenRouterCatalog();
    if (openRouterCatalog && openRouterCatalog.length > 0) {
      const match = matchOpenRouterModel(id, openRouterCatalog) || matchOpenRouterModel(upstreamModel, openRouterCatalog);
      if (match) {
        if (f.pricing === null && match.pricing) {
          f.pricing = JSON.stringify(match.pricing);
          f.pricing_input = match.pricing_input ?? null;
          f.pricing_input_cache = match.pricing_input_cache ?? null;
          f.pricing_input_cache_write = match.pricing_input_cache_write ?? null;
          f.pricing_output = match.pricing_output ?? null;
        }
        if (f.context_length === null && match.context_length != null) {
          f.context_length = match.context_length;
        }
        if (f.max_output_length === null && match.max_output_length != null) {
          f.max_output_length = match.max_output_length;
        }
        if (!f.description && match.description) {
          f.description = match.description;
        }
        if (f.input_modalities === '["text"]' && match.input_modalities && match.input_modalities.length > 1) {
          f.input_modalities = JSON.stringify(match.input_modalities);
        }
        if (f.output_modalities === '["text"]' && match.output_modalities && match.output_modalities.length > 1) {
          f.output_modalities = JSON.stringify(match.output_modalities);
        }
        if (f.sampling_params === '[]' && match.sampling_params && match.sampling_params.length > 0) {
          f.sampling_params = JSON.stringify(match.sampling_params);
        }
        if (f.features === '[]' && match.features && match.features.length > 0) {
          f.features = JSON.stringify(match.features);
        }
        if (f.reasoning_efforts === null && match.reasoning_efforts) {
          f.reasoning_efforts = JSON.stringify(match.reasoning_efforts);
        }
      }
    }

    // Default is passive 'fallback' when the admin did not pick a strategy.
    const toolCallMode = f.tool_call_mode;
    const now = Date.now();
    const chain = targets ?? [{ providerId, upstreamModel, enabled: f.enabled === 1 }];
    inImmediateTx(() => {
      db.prepare(
        `INSERT INTO models
           (id, provider_id, upstream_model, name, description, enabled, context_length,
             max_output_length, input_modalities, output_modalities,
             sampling_params, features, reasoning_efforts, pricing,
             pricing_input, pricing_input_cache, pricing_input_cache_write, pricing_output,
             tool_call_mode, source, created_at, updated_at)
         VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'manual', ?, ?)`,
      ).run(
        id, providerId, upstreamModel, f.name, f.description, f.enabled, f.context_length,
        f.max_output_length, f.input_modalities, f.output_modalities,
        f.sampling_params, f.features, f.reasoning_efforts, f.pricing,
        f.pricing_input, f.pricing_input_cache, f.pricing_input_cache_write, f.pricing_output,
        toolCallMode,
        now, now,
      );
      const ins = db.prepare(
        "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?)",
      );
      chain.forEach((t, i) => ins.run(id, t.providerId, t.upstreamModel, i * 10, t.enabled ? 1 : 0, now));
      refreshModelMirror(id);
      auditAdmin(ctx.user, "model.created", id, { providerId, upstreamModel, targets: chain.length }, ip);
    });
    invalidateModelCache();
    const row = db
      .prepare<ModelRow & { provider_name: string | null }, [string]>(
        `SELECT m.*, p.name AS provider_name FROM models m LEFT JOIN providers p ON p.id = m.provider_id WHERE m.id = ?`,
      )
      .get(id)!;
    return ok({ model: publicModelAdmin(row, modelTargetsFor(id)) }, req);
  }

  if (path === "/api/admin/models/bulk-delete" && req.method === "POST") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const ids = body.ids;
    if (
      !Array.isArray(ids) ||
      ids.length === 0 ||
      ids.length > 500 ||
      ids.some((x) => typeof x !== "string" || x.length === 0 || x.length > 256)
    ) {
      throw new ApiError(400, "ids must be an array of 1..500 model id strings");
    }
    const del = db.prepare("DELETE FROM models WHERE id = ?");
    const exists = db.prepare("SELECT 1 AS x FROM models WHERE id = ?");
    let deleted = 0;
    inImmediateTx(() => {
      // NB: bun:sqlite's .changes includes FK-cascaded model_targets rows —
      // count models by existence instead.
      for (const mid of ids as string[]) {
        if (exists.get(mid)) {
          del.run(mid);
          deleted++;
        }
      }
      auditAdmin(ctx.user, "models.bulk_deleted", undefined, { requested: ids.length, deleted }, ip);
    });
    invalidateModelCache();
    return ok({ deleted }, req);
  }

  if (path === "/api/admin/models/lookup-openrouter" && req.method === "GET") {
    const q = url.searchParams.get("id") || url.searchParams.get("q") || "";
    const catalog = await fetchOpenRouterCatalog();
    const match = catalog ? matchOpenRouterModel(q, catalog) : null;
    return ok({ match }, req);
  }

  if (path === "/api/admin/models/enrich-missing" && req.method === "POST") {
    const catalog = await fetchOpenRouterCatalog();
    if (!catalog || catalog.length === 0) return ok({ count: 0 }, req);
    const rows = db
      .prepare<ModelRow, []>(
        "SELECT * FROM models WHERE pricing IS NULL OR pricing_input IS NULL OR context_length IS NULL",
      )
      .all();
    let count = 0;
    inImmediateTx(() => {
      const upd = db.prepare(
        `UPDATE models SET pricing = COALESCE(?, pricing),
                           pricing_input = COALESCE(?, pricing_input),
                           pricing_input_cache = COALESCE(?, pricing_input_cache),
                           pricing_input_cache_write = COALESCE(?, pricing_input_cache_write),
                           pricing_output = COALESCE(?, pricing_output),
                           context_length = COALESCE(?, context_length),
                           max_output_length = COALESCE(?, max_output_length),
                           description = CASE WHEN description = '' THEN ? ELSE description END,
                           updated_at = ?
         WHERE id = ?`,
      );
      const now = Date.now();
      for (const row of rows) {
        const match = matchOpenRouterModel(row.id, catalog) || matchOpenRouterModel(row.upstream_model, catalog);
        if (!match) continue;
        const pricingJson = !row.pricing && match.pricing ? JSON.stringify(match.pricing) : null;
        const pricingInput = row.pricing_input == null && match.pricing_input != null ? match.pricing_input : null;
        const pricingInputCache =
          row.pricing_input_cache == null && match.pricing_input_cache != null ? match.pricing_input_cache : null;
        const pricingInputCacheWrite =
          row.pricing_input_cache_write == null && match.pricing_input_cache_write != null
            ? match.pricing_input_cache_write
            : null;
        const pricingOutput =
          row.pricing_output == null && match.pricing_output != null ? match.pricing_output : null;
        const ctxLen = row.context_length == null && match.context_length != null ? match.context_length : null;
        const maxOut =
          row.max_output_length == null && match.max_output_length != null ? match.max_output_length : null;
        const desc = !row.description && match.description ? match.description : "";
        if (pricingJson || pricingInput != null || ctxLen != null || desc) {
          upd.run(
            pricingJson,
            pricingInput,
            pricingInputCache,
            pricingInputCacheWrite,
            pricingOutput,
            ctxLen,
            maxOut,
            desc,
            now,
            row.id,
          );
          count++;
        }
      }
      auditAdmin(ctx.user, "models.enriched_from_openrouter", "all", { count }, ip);
    });
    if (count > 0) invalidateModelCache();
    return ok({ count }, req);
  }

  const modelTargetsMatch = path.match(/^\/api\/admin\/models\/(.+)\/targets$/);
  if (modelTargetsMatch && (req.method === "PUT" || req.method === "POST")) {
    let modelId: string;
    try {
      modelId = decodeURIComponent(modelTargetsMatch[1]!);
    } catch {
      return err(400, "malformed model id", req);
    }
    const existing = db.prepare<ModelRow, [string]>("SELECT * FROM models WHERE id = ?").get(modelId);
    if (!existing) return err(404, "model not found", req);
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const targets = validateTargets(body.targets, modelId);
    inImmediateTx(() => {
      replaceModelTargetsSync(modelId, targets);
      // The mirror makes the top-1 visible on the models row itself.
      db.prepare("UPDATE models SET updated_at = ? WHERE id = ?").run(Date.now(), modelId);
      auditAdmin(
        ctx.user,
        "model.targets_updated",
        modelId,
        { chain: targets.map((t) => `${t.providerId} → ${t.upstreamModel}`) },
        ip,
      );
    });
    stickyClearAll();
    invalidateModelCache();
    const row = db
      .prepare<ModelRow & { provider_name: string | null }, [string]>(
        `SELECT m.*, p.name AS provider_name FROM models m LEFT JOIN providers p ON p.id = m.provider_id WHERE m.id = ?`,
      )
      .get(modelId)!;
    return ok({ model: publicModelAdmin(row, modelTargetsFor(modelId)) }, req);
  }

  const modelMatch = path.match(/^\/api\/admin\/models\/(.+)$/);
  if (modelMatch && modelMatch[1] !== "bulk-delete") {
    let modelId = modelMatch[1]!;
    try {
      modelId = decodeURIComponent(modelMatch[1]!);
    } catch {
      return err(400, "malformed model id", req);
    }
    const existing = db
      .prepare<ModelRow, [string]>("SELECT * FROM models WHERE id = ?")
      .get(modelId);
    if (!existing) return err(404, "model not found", req);

    if (req.method === "PATCH") {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      const hasTargets = "targets" in body;
      if (hasTargets && ("providerId" in body || "upstreamModel" in body)) {
        throw new ApiError(400, "pass either `targets` or providerId/upstreamModel, not both");
      }
      const targets = hasTargets ? validateTargets(body.targets, modelId) : null;

      let providerId = existing.provider_id;
      if (!hasTargets && "providerId" in body) {
        const pid = body.providerId;
        if (pid === null) {
          providerId = null; // explicit unlink of the top-1 target
        } else {
          if (typeof pid !== "string") throw new ApiError(400, "providerId must be a string or null");
          const p = db
            .prepare<{ id: string }, [string]>("SELECT id FROM providers WHERE id = ?")
            .get(pid);
          if (!p) throw new ApiError(400, "providerId does not match any provider");
          providerId = pid;
        }
      }
      // Optional rename: `id` is the PRIMARY KEY, updated in place — model
      // targets follow via ON UPDATE CASCADE and usage events record the
      // model as plain text, so history keeps the old id.
      let newId: string | undefined;
      if ("id" in body) {
        const candidate = v.str(body, "id", { min: 1, max: 256 })!;
        // eslint-disable-next-line no-control-regex -- intentional: reject control chars in model ids
        if (/\s|[\x00-\x1f]/.test(candidate)) {
          throw new ApiError(400, "id must not contain whitespace or control characters");
        }
        if (candidate !== modelId) {
          if (db.prepare<{ id: string }, [string]>("SELECT id FROM models WHERE id = ?").get(candidate)) {
            throw new ApiError(409, "a model with this id is already registered");
          }
          newId = candidate;
        }
      }
      const f = modelFields(body, existing);
      const finalId = newId ?? modelId;
      inImmediateTx(() => {
        db.prepare(
          `UPDATE models SET provider_id = ?, upstream_model = ?, name = ?,
             description = ?, enabled = ?, context_length = ?, max_output_length = ?,
              input_modalities = ?, output_modalities = ?, sampling_params = ?,
              features = ?, reasoning_efforts = ?, pricing = ?, pricing_input = ?,
              pricing_input_cache = ?, pricing_input_cache_write = ?, pricing_output = ?,
              tool_call_mode = ?, updated_at = ?
           WHERE id = ?`,
        ).run(
          targets ? existing.provider_id : providerId,
          targets ? existing.upstream_model : (f.upstream_model ?? existing.upstream_model),
          f.name, f.description,
          f.enabled, f.context_length, f.max_output_length,
          f.input_modalities, f.output_modalities, f.sampling_params, f.features,
          f.reasoning_efforts, f.pricing, f.pricing_input, f.pricing_input_cache,
          f.pricing_input_cache_write, f.pricing_output, f.tool_call_mode, Date.now(), modelId,
        );
        if (targets) {
          replaceModelTargetsSync(modelId, targets);
        } else if ("providerId" in body || "upstreamModel" in body) {
          upsertPrimaryTarget(modelId, providerId, f.upstream_model ?? existing.upstream_model);
        }
        if (newId) db.prepare("UPDATE models SET id = ? WHERE id = ?").run(newId, modelId);
        refreshModelMirror(finalId);
        auditAdmin(
          ctx.user,
          newId ? "model.renamed" : "model.updated",
          finalId,
          {
            providerId,
            ...(targets ? { targets: targets.length } : {}),
            ...(newId ? { renamedFrom: modelId } : {}),
          },
          ip,
        );
      });
      if (targets || "providerId" in body || "upstreamModel" in body || newId) stickyClearAll();
      invalidateModelCache();
      const row = db
        .prepare<ModelRow & { provider_name: string | null }, [string]>(
          `SELECT m.*, p.name AS provider_name FROM models m LEFT JOIN providers p ON p.id = m.provider_id WHERE m.id = ?`,
        )
        .get(finalId)!;
      return ok({ model: publicModelAdmin(row, modelTargetsFor(finalId)) }, req);
    }

    if (req.method === "DELETE") {
      inImmediateTx(() => {
        db.prepare("DELETE FROM models WHERE id = ?").run(modelId);
        auditAdmin(ctx.user, "model.deleted", modelId, undefined, ip);
      });
      invalidateModelCache();
      return ok({ deleted: true }, req);
    }
  }

  // ================= users =================

  if (path === "/api/admin/users" && req.method === "GET") {
    if (url.searchParams.has("limit") || url.searchParams.has("selection")) {
      const grid = parseGridQuery(url);
      const cols: Record<string, ColSpec> = {
        email: { col: "email" },
        name: { col: "name" },
        role: { col: "effective_role" },
        status: { col: "status" },
        keyCount: { col: "key_count", kind: "number" },
        planName: { col: "plan_name" },
         lastLoginAt: { col: "last_login_at", kind: "date" },
        createdAt: { col: "created_at", kind: "number" },
      };
      const source = url.searchParams.has("selection") ? catalogListSource("users", url.searchParams, null) : { sql: `SELECT u.*, ${EFFECTIVE_ROLE_SQL} AS effective_role, b.plan_id, bp.name AS plan_name, (SELECT COUNT(*) FROM api_keys k WHERE k.user_id = u.id) AS key_count FROM users u LEFT JOIN user_billing b ON b.user_id = u.id LEFT JOIN billing_plans bp ON bp.id = b.plan_id`, params: [] };
      const { rows, total } = gridPage({
        baseSql: source.sql,
        baseParams: source.params,
        cols,
        grid,
        defaultOrder: "created_at DESC",
        tieBreak: "id DESC",
      });
      return ok({
        users: rows.map((u: UserRow & { key_count: number; plan_id: string | null; plan_name: string | null }) => ({
          id: u.id,
          email: u.email,
          name: u.name,
          role: effectiveRole(u),
          status: u.status,
          hasPassword: !!u.password_hash,
          googleLinked: !!u.google_id,
          totpEnabled: !!u.totp_secret,
          createdAt: u.created_at,
          lastLoginAt: u.last_login_at,
          keyCount: u.key_count,
          planId: u.plan_id,
          planName: u.plan_name,
        })),
        total,
        limit: grid.limit,
        offset: grid.offset,
      }, req);
    }
    const rows = db
      .prepare<UserRow & { plan_id: string | null; plan_name: string | null }, []>("SELECT u.*, b.plan_id, bp.name AS plan_name FROM users u LEFT JOIN user_billing b ON b.user_id = u.id LEFT JOIN billing_plans bp ON bp.id = b.plan_id ORDER BY u.created_at DESC LIMIT 1000")
      .all();
    const keyCounts = db
      .prepare<{ user_id: string; n: number }, []>(
        "SELECT user_id, COUNT(*) AS n FROM api_keys GROUP BY user_id",
      )
      .all();
    const countMap = new Map(keyCounts.map((r) => [r.user_id, r.n]));
    return ok(
      {
        users: rows.map((u) => ({
          id: u.id,
          email: u.email,
          name: u.name,
          role: effectiveRole(u),
          status: u.status,
          hasPassword: !!u.password_hash,
          googleLinked: !!u.google_id,
          totpEnabled: !!u.totp_secret,
          createdAt: u.created_at,
          lastLoginAt: u.last_login_at,
          keyCount: countMap.get(u.id) ?? 0,
          planId: u.plan_id,
          planName: u.plan_name,
        })),
      },
      req,
    );
  }

  if (path === "/api/admin/users" && req.method === "POST") {
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const email = v.email(body, "email");
    const name = v.str(body, "name", { min: 1, max: 128 })!;
    if (body.role !== undefined && body.role !== "admin" && body.role !== "user" && body.role !== "project_manager") throw new ApiError(400, "Invalid role");
    const role = body.role === "admin" || body.role === "project_manager" ? body.role : "user";
    const sendInvite = body.sendInvite !== false;
    const planId = requirePlan(body.planId);

    if (stmts.userByEmail.get(email)) return err(409, "email already registered", req);

    const id = randomToken(12);
    const inviteToken = sendInvite ? randomToken(32) : null;
    inImmediateTx(() => {
      if (role === "admin" && corporateAuthConfig().requireAdminMfa) throw new ApiError(409, "enroll an authenticator before promoting an administrator");
      db.prepare("INSERT INTO users (id, email, name, role, enterprise_role, created_at) VALUES (?, ?, ?, ?, ?, ?)").run(id, email, name, role === "admin" ? "admin" : "user", role === "project_manager" ? "project_manager" : null, Date.now());
      if (planId) assignPlan(id, planId);
      if (inviteToken) {
        db.prepare(
          "INSERT INTO password_tokens (token_hash, user_id, kind, expires_at) VALUES (?, ?, 'invite', ?)",
        ).run(sha256Hex(inviteToken), id, Date.now() + LIMITS.passwordTokenTtlMs);
      }
      auditAdmin(ctx.user, "user.created", id, { email, role, planId, sendInvite, smtpConfigured: SMTP_ENABLED }, ip);
    });

    let inviteSent = false;
    let inviteLink: string | null = null;
    if (inviteToken) {
      inviteSent = await sendInviteEmail(email, name, inviteToken);
      // Relative link when PUBLIC_URL is unset — the dashboard prefixes the
      // origin the admin is actually browsing with (handles port-forwarding).
      const base = (process.env.PUBLIC_URL ?? "").replace(/\/$/, "");
      inviteLink = inviteSent ? null : `${base}/#/set-password?token=${encodeURIComponent(inviteToken)}`;
    }
    return ok(
      {
        user: { id, email, name, role },
        invite: { sent: inviteSent, link: inviteLink, smtpConfigured: SMTP_ENABLED },
      },
      req,
    );
  }

  const userMatch = path.match(
    /^\/api\/admin\/users\/([a-f0-9]{24})(\/reset-2fa|\/send-reset|\/revoke-sessions)?$/,
  );
  if (userMatch) {
    const targetId = userMatch[1]!;
    const action = userMatch[2] || "";
    const target = stmts.userById.get(targetId);
    if (!target) return err(404, "user not found", req);

    if (req.method === "PATCH" && !action) {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      const requestedName = v.str(body, "name", { min: 1, max: 128, optional: true });
      if (body.role !== undefined && body.role !== "admin" && body.role !== "user" && body.role !== "project_manager") throw new ApiError(400, "Invalid role");
      const requestedRole = body.role === "admin" || body.role === "user" || body.role === "project_manager" ? body.role : undefined;
      if (body.status !== undefined && body.status !== "banned" && body.status !== "active") throw new ApiError(400, "Invalid status");
      const requestedStatus = body.status === "banned" || body.status === "active" ? body.status : undefined;
      const changed = inImmediateTx(() => {
        const current = stmts.userById.get(targetId);
        if (!current) throw new ApiError(404, "user not found");
        const name = requestedName ?? current.name;
        const role = requestedRole ?? effectiveRole(current);
        const status = requestedStatus ?? current.status;
        if (targetId === ctx.user.id && (role !== "admin" || status !== "active")) throw new ApiError(400, "you cannot demote or ban yourself");
        const demotesActiveAdmin = current.role === "admin" && current.status === "active" && (role !== "admin" || status !== "active");
        const privilegesChanged = role !== effectiveRole(current) || status !== current.status;
        assertAdminAccountMutationAllowed(targetId, { role, status });
        const result = demotesActiveAdmin
          ? db.prepare(
            `UPDATE users SET name = ?, role = ?, enterprise_role = ?, status = ?
             WHERE id = ? AND (
               SELECT COUNT(*) FROM users
               WHERE role = 'admin' AND status = 'active'
             ) > 1`,
            ).run(name, role === "admin" ? "admin" : "user", role === "project_manager" ? "project_manager" : null, status, targetId)
          : db.prepare("UPDATE users SET name = ?, role = ?, enterprise_role = ?, status = ? WHERE id = ?").run(
              name, role === "admin" ? "admin" : "user", role === "project_manager" ? "project_manager" : null, status, targetId,
            );
        if (result.changes !== 1) return null;
        // A later promotion must not silently revive old delegated scope.
        if (role !== effectiveRole(current)) db.prepare("UPDATE project_members SET role = 'member' WHERE user_id = ? AND role = 'manager'").run(targetId);
        if (role !== "admin") db.prepare("UPDATE corporate_account_policy SET sso_exempt=0 WHERE user_id=?").run(targetId);
        if (privilegesChanged) markUserSessionsRevoked(targetId);
        if (status === "banned") {
          db.prepare("DELETE FROM remote_pairing_tokens WHERE user_id = ?").run(targetId);
        }
        auditAdmin(ctx.user, "user.updated", targetId, { name, role, status, before: { name: current.name, role: effectiveRole(current), status: current.status }, after: { name, role, status } }, ip);
        return { privilegesChanged, status };
      });
      if (!changed) {
        return err(400, "cannot remove the last active admin", req);
      }
      if (changed.privilegesChanged) disconnectSessionSockets(targetId);
      if (changed.status === "banned") {
        disconnectUserDaemons(targetId);
      }
      return ok({ done: true }, req);
    }

    if (req.method === "DELETE" && !action) {
      if (targetId === ctx.user.id) return err(400, "you cannot delete yourself", req);
      const deleted = inImmediateTx(() => {
        const current = stmts.userById.get(targetId);
        if (!current) throw new ApiError(404, "user not found");
        assertAdminAccountMutationAllowed(targetId, { deleted: true });
        if (current.role === "admin" && current.status === "active") {
          db.prepare(
            `DELETE FROM users WHERE id = ? AND (
              SELECT COUNT(*) FROM users
              WHERE role = 'admin' AND status = 'active'
            ) > 1`,
          ).run(targetId);
        } else {
          db.prepare("DELETE FROM users WHERE id = ?").run(targetId);
        }
        // bun:sqlite may count cascaded FK deletes in .changes. Check whether
        // the target survived the guarded delete instead of comparing the count.
        if (stmts.userById.get(targetId)) {
          return false;
        }
        auditAdmin(ctx.user, "user.deleted", targetId, { email: current.email }, ip);
        return true;
      });
      if (!deleted) {
        return err(400, "cannot remove the last active admin", req);
      }
      disconnectSessionSockets(targetId);
      disconnectUserDaemons(targetId);
      return ok({ deleted: true }, req);
    }

    if (req.method === "POST" && action === "/reset-2fa") {
      inImmediateTx(() => {
        const current = stmts.userById.get(targetId);
        if (!current) throw new ApiError(404, "user not found");
        assertMfaCanDisable(current);
        db.prepare("UPDATE users SET totp_secret = NULL, totp_pending = NULL WHERE id = ?").run(
          targetId,
        );
        db.prepare("DELETE FROM auth_recovery_codes WHERE user_id = ?").run(targetId);
        db.prepare("UPDATE corporate_account_policy SET sso_exempt = 0 WHERE user_id = ?").run(
          targetId,
        );
        markUserSessionsRevoked(targetId);
        auditAdmin(ctx.user, "user.2fa.reset", targetId, undefined, ip);
      });
      disconnectSessionSockets(targetId);
      return ok({ done: true }, req);
    }

    if (req.method === "POST" && action === "/revoke-sessions") {
      inImmediateTx(() => {
        markUserSessionsRevoked(targetId);
        auditAdmin(ctx.user, "user.sessions.revoked", targetId, undefined, ip);
      });
      disconnectSessionSockets(targetId);
      return ok({ done: true }, req);
    }

    if (req.method === "POST" && action === "/send-reset") {
      const token = randomToken(32);
      inImmediateTx(() => {
        const current = stmts.userById.get(targetId);
        if (!current) throw new ApiError(404, "user not found");
        if (requiresSso(current)) throw new ApiError(403, "This account requires corporate sign-in");
        db.prepare("DELETE FROM password_tokens WHERE user_id = ? AND used_at IS NULL").run(targetId);
        db.prepare(
          "INSERT INTO password_tokens (token_hash, user_id, kind, expires_at) VALUES (?, ?, 'reset', ?)",
        ).run(sha256Hex(token), targetId, Date.now() + LIMITS.passwordTokenTtlMs);
        auditAdmin(ctx.user, "user.reset.sent", targetId, { smtpConfigured: SMTP_ENABLED }, ip);
      });
      const sent = await sendResetEmail(target.email, token);
      const base = (process.env.PUBLIC_URL ?? "").replace(/\/$/, "");
      const link = sent ? null : `${base}/#/set-password?token=${encodeURIComponent(token)}`;
      return ok({ sent, link }, req);
    }
  }

  // ================= keys (global view) =================

  if (path === "/api/admin/keys" && req.method === "GET") {
    if (url.searchParams.has("limit") || url.searchParams.has("selection")) {
      const grid = parseGridQuery(url);
      const { keys, total } = queryKeys(null, grid, url.searchParams.has("selection") ? catalogWhere("keys", url.searchParams, null) : undefined);
      return ok({ keys, total, limit: grid.limit, offset: grid.offset }, req);
    }
    const rows = db
      .prepare<ApiKeyRow, []>("SELECT * FROM api_keys ORDER BY created_at DESC LIMIT 1000")
      .all();
    const users = db.prepare<UserRow, []>("SELECT * FROM users").all();
    const emailById = new Map(users.map((u) => [u.id, u.email]));
    return ok({ keys: rows.map((k) => publicKey(k, emailById.get(k.user_id))) }, req);
  }

  const adminKeyMatch = path.match(/^\/api\/admin\/keys\/([a-f0-9]{24})(\/reveal)?$/);
  if (adminKeyMatch && req.method === "PATCH" && !adminKeyMatch[2]) {
    const keyId = adminKeyMatch[1]!, body = await readJsonBody(req, LIMITS.apiBodyBytes);
    if (!("projectId" in body) || Object.keys(body).some((key) => key !== "projectId")) throw new ApiError(400, "Only projectId can be changed here");
    const key = inImmediateTx(() => {
      const current = db.prepare<ApiKeyRow, [string]>("SELECT * FROM api_keys WHERE id = ?").get(keyId);
      if (!current) throw new ApiError(404, "key not found");
      const projectId = validateProjectAssignment(current.user_id, body.projectId);
      db.prepare("UPDATE api_keys SET project_id = ? WHERE id = ?").run(projectId, keyId);
      auditAdmin(ctx.user, "key.project_updated.admin", keyId, { owner: current.user_id, previousProjectId: current.project_id ?? null, projectId }, ip);
      return db.prepare<ApiKeyRow, [string]>("SELECT * FROM api_keys WHERE id = ?").get(keyId)!;
    });
    return ok({ key: publicKey(key, stmts.userById.get(key.user_id)?.email) }, req);
  }
  if (adminKeyMatch && req.method === "DELETE" && !adminKeyMatch[2]) {
    const keyId = adminKeyMatch[1]!;
    const key = db.prepare<ApiKeyRow, [string]>("SELECT * FROM api_keys WHERE id = ?").get(keyId);
    if (!key) return err(404, "key not found", req);

    const hard = new URL(req.url).searchParams.get("hard") === "true";
    if (hard) {
      inImmediateTx(() => {
        db.prepare("DELETE FROM api_keys WHERE id = ?").run(keyId);
        auditAdmin(ctx.user, "key.deleted.admin", keyId, { owner: key.user_id, name: key.name }, ip);
      });
      dropKeyLimiter(keyId);
      return ok({ deleted: true }, req);
    }

    inImmediateTx(() => {
      markKeyRevoked(keyId);
      auditAdmin(ctx.user, "key.revoked.admin", keyId, { owner: key.user_id }, ip);
    });
    dropKeyLimiter(keyId);
    return ok({ revoked: true }, req);
  }

  if (adminKeyMatch && adminKeyMatch[2] === "/reveal" && req.method === "GET") {
    const keyId = adminKeyMatch[1]!;
    const key = db.prepare<ApiKeyRow, [string]>("SELECT * FROM api_keys WHERE id = ?").get(keyId);
    if (!key) return err(404, "key not found", req);
    if (!key.token_enc) {
      return err(404, "this key predates reveal support", req);
    }
    const token = await decryptSecret(key.token_enc, GATEWAY_SECRET);
    auditAdmin(ctx.user, "key.revealed.admin", keyId, { owner: key.user_id }, ip);
    return ok({ token }, req);
  }

  // ================= stats =================

  if (path === "/api/admin/analytics" && req.method === "GET") {
    const scope = readUsageScope(url, true) ?? { from: Date.now() - 14 * 86_400_000, to: Date.now(), selection: {} };
    // A dashboard snapshot may lag the ledger by a moment: ingestion invalidates
    // every window containing "now", so strict read-through recomputes a
    // cross-user page for every poll while traffic flows.
    return readAuthorizedUsage(ctx, req,
      () => ({ kind: "analytics", scope, userId: null, staleWhileRevalidateMs: LIMITS.analyticsStaleMs }),
      (result) => ok(result, req));
  }

  if (path === "/api/admin/usage-filter-options" && req.method === "GET") {
    const scope = readUsageScope(url, true) ?? { from: Date.now() - 14 * 86_400_000, to: Date.now(), selection: {} };
    return readAuthorizedUsage(ctx, req,
      () => ({ kind: "facets", userId: null, scope, search: url.searchParams.toString() }),
      (result) => ok(result, req));
  }

  if (path === "/api/admin/stats" && req.method === "GET") {
    const scope = readUsageScope(url, true);
    if (scope) {
      const counts = {
        users: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM users").get()!.n,
        keys: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM api_keys").get()!.n,
        activeKeys: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM api_keys WHERE status = 'active'").get()!.n,
        providers: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM providers").get()!.n,
      };
      return readAuthorizedUsage(ctx, req,
        () => ({ kind: "series", scope, userId: null, staleWhileRevalidateMs: LIMITS.analyticsStaleMs }),
        (result) => ok({ ...result, counts, kvCache: kvSnapshotCached() }, req));
    }
    // Hour granularity ("1D"): the window tables come from usage_events so
    // series/top-lists stay consistent with the trailing-N-hours chart.
    // provider_id narrows the SERIES (and so the window cards) — usage_daily
    // has no provider dimension, so the filtered day/all series reads the
    // migration-011 provider rollup instead.
    const hoursParam = url.searchParams.get("hours");
    const hours = hoursParam !== null ? Math.min(Math.max(Number(hoursParam) || 24, 1), 168) : null;
    const daysAll = url.searchParams.get("days") === "all";
    const days = daysAll ? "all" : Math.min(Number(url.searchParams.get("days") || 14), 365);
    const providerId = url.searchParams.get("provider_id");

    const range =
      hours !== null
        ? hourlySeries(null, null, hours, providerId ?? undefined)
        : providerId
          ? days === "all"
            ? db
                .prepare(
                  `SELECT m.date, SUM(m.in_tok) AS in_tok, SUM(m.cache_tok) AS cache_tok, SUM(m.out_tok) AS out_tok, SUM(m.reqs) AS reqs,
                          ${costAggFieldsSql("m")}
                   FROM usage_model_provider_daily m
                   ${modelPricingJoins("m")}
                   WHERE m.provider_id = ? GROUP BY m.date ORDER BY m.date`,
                )
                .all(providerId)
            : db
                .prepare(
                  `SELECT m.date, SUM(m.in_tok) AS in_tok, SUM(m.cache_tok) AS cache_tok, SUM(m.out_tok) AS out_tok, SUM(m.reqs) AS reqs,
                          ${costAggFieldsSql("m")}
                   FROM usage_model_provider_daily m
                   ${modelPricingJoins("m")}
                   WHERE m.provider_id = ? AND m.date >= date('now', ?) GROUP BY m.date ORDER BY m.date`,
                )
                .all(providerId, `-${days} days`)
          : days === "all"
          ? db
              .prepare(
                `SELECT m.date, SUM(m.in_tok) AS in_tok, SUM(cache_tok) AS cache_tok, SUM(out_tok) AS out_tok, SUM(reqs) AS reqs,
                        ${costAggFieldsSql("m")}
                 FROM usage_model_provider_daily m
                 ${modelPricingJoins("m")}
                 GROUP BY m.date ORDER BY m.date`,
              )
              .all()
          : db
              .prepare(
                `SELECT m.date, SUM(m.in_tok) AS in_tok, SUM(m.cache_tok) AS cache_tok, SUM(m.out_tok) AS out_tok, SUM(m.reqs) AS reqs,
                        ${costAggFieldsSql("m")}
                 FROM usage_model_provider_daily m
                 ${modelPricingJoins("m")}
                 WHERE m.date >= date('now', ?) GROUP BY m.date ORDER BY m.date`,
              )
              .all(`-${days} days`);
    const perUser =
      hours !== null
        ? db
            .prepare(
              `SELECT ue.user_id, COALESCE(u.email, ue.user_id) AS email, SUM(ue.in_tok) AS in_tok, SUM(ue.cache_tok) AS cache_tok, SUM(ue.out_tok) AS out_tok, COUNT(*) AS reqs,
                      ${costAggFieldsSql("ue")}
               FROM usage_events ue
               LEFT JOIN users u ON u.id = ue.user_id
               ${modelPricingJoins("ue")}
               WHERE ue.ts >= ? GROUP BY ue.user_id ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 50`,
            )
            .all(Date.now() - hours * 3_600_000)
        : days === "all"
          ? db
              .prepare(
                `SELECT ud.user_id, COALESCE(u.email, ud.user_id) AS email, SUM(ud.in_tok) AS in_tok, SUM(ud.cache_tok) AS cache_tok, SUM(ud.out_tok) AS out_tok, SUM(ud.reqs) AS reqs,
                        ${costAggFieldsSql("ud")}
                 FROM usage_model_provider_daily ud
                 LEFT JOIN users u ON u.id = ud.user_id
                 ${modelPricingJoins("ud")}
                 GROUP BY ud.user_id ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 50`,
              )
              .all()
          : db
              .prepare(
                `SELECT ud.user_id, COALESCE(u.email, ud.user_id) AS email, SUM(ud.in_tok) AS in_tok, SUM(ud.cache_tok) AS cache_tok, SUM(ud.out_tok) AS out_tok, SUM(ud.reqs) AS reqs,
                        ${costAggFieldsSql("ud")}
                 FROM usage_model_provider_daily ud
                 LEFT JOIN users u ON u.id = ud.user_id
                 ${modelPricingJoins("ud")}
                 WHERE ud.date >= date('now', ?) GROUP BY ud.user_id ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 50`,
              )
              .all(`-${days} days`);
    // Hour windows need sub-day granularity -> usage_events (selective range,
    // <1ms with planner stats). Day/all windows read the usage_model_daily
    // rollup instead of grouping millions of raw events (3330ms -> ~30ms at
    // 10y scale).
    const perModel =
      hours !== null
        ? db
            .prepare(
              `SELECT ue.model, ue.proto, COALESCE(SUM(ue.in_tok),0) AS in_tok, COALESCE(SUM(ue.cache_tok),0) AS cache_tok, COALESCE(SUM(ue.out_tok),0) AS out_tok, COUNT(*) AS reqs,
                      ${costAggFieldsSql("ue")}
               FROM usage_events ue
               ${modelPricingJoins("ue")}
               WHERE ue.ts >= ?
               GROUP BY ue.model, ue.proto ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 20`,
            )
            .all(Date.now() - hours * 3_600_000)
        : days === "all"
          ? db
              .prepare(
                `SELECT m.model, m.proto, COALESCE(SUM(m.in_tok),0) AS in_tok, COALESCE(SUM(m.cache_tok),0) AS cache_tok, COALESCE(SUM(m.out_tok),0) AS out_tok, COALESCE(SUM(m.reqs),0) AS reqs,
                        ${costAggFieldsSql("m")}
                 FROM usage_model_provider_daily m
                 ${modelPricingJoins("m")}
                 GROUP BY m.model, m.proto ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 20`,
              )
              .all()
          : db
              .prepare(
                `SELECT m.model, m.proto, COALESCE(SUM(m.in_tok),0) AS in_tok, COALESCE(SUM(m.cache_tok),0) AS cache_tok, COALESCE(SUM(m.out_tok),0) AS out_tok, COALESCE(SUM(m.reqs),0) AS reqs,
                        ${costAggFieldsSql("m")}
                 FROM usage_model_provider_daily m
                 ${modelPricingJoins("m")}
                 WHERE m.date >= date('now', ?)
                 GROUP BY m.model, m.proto ORDER BY (in_tok + cache_tok + out_tok) DESC LIMIT 20`,
              )
              .all(`-${days} days`);
    const totals = db
      .prepare(
        `SELECT COALESCE(SUM(m.in_tok),0) AS in_tok, COALESCE(SUM(m.cache_tok),0) AS cache_tok, COALESCE(SUM(m.out_tok),0) AS out_tok, COALESCE(SUM(m.reqs),0) AS reqs,
                ${costAggFieldsSql("m")}
         FROM usage_model_provider_daily m
         ${modelPricingJoins("m")}`,
      )
      .get();
    const todayRow = db
      .prepare(
        `SELECT COALESCE(SUM(m.in_tok),0) AS in_tok, COALESCE(SUM(m.cache_tok),0) AS cache_tok, COALESCE(SUM(m.out_tok),0) AS out_tok, COALESCE(SUM(m.reqs),0) AS reqs,
                ${costAggFieldsSql("m")}
         FROM usage_model_provider_daily m
         ${modelPricingJoins("m")}
         WHERE m.date = ?`,
      )
      .get(utcDate(Date.now()));
    const counts = {
      users: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM users").get()!.n,
      keys: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM api_keys").get()!.n,
      activeKeys: db
        .prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM api_keys WHERE status = 'active'")
        .get()!.n,
      providers: db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM providers").get()!.n,
    };
    return ok(
      { series: range, perUser, perModel, totals, today: todayRow, counts, granularity: hours !== null ? "hour" : "day", kvCache: kvSnapshotCached() },
      req,
    );
  }

  // KV-cache snapshot for the Global overview chip (same 60s server-side
  // cache as the bundled field above; a dedicated endpoint so other pages
  // can read it without the full stats payload).
  if (path === "/api/admin/kv-cache" && req.method === "GET") {
    return ok({ kvCache: kvSnapshotCached() }, req);
  }

  // ================= usage breakdown (per user + per model × provider) =================

  if ((path === "/api/admin/usage-breakdown/users" || path === "/api/admin/usage-breakdown/models") && req.method === "GET") {
    const grid = parseGridQuery(url);
    const scope = readUsageScope(url, true);
    if (scope) {
      return readAuthorizedUsage(ctx, req,
        () => ({ kind: "breakdown", scope, userId: null, grid, users: path.endsWith("/users"), summaryOnly: url.searchParams.get("summary") === "1" }),
        (page) => ok({ [path.endsWith("/users") ? "users" : "models"]: page.rows, total: page.total, totals: page.totals, limit: grid.limit, offset: grid.offset }, req));
    }
    const daysAll = url.searchParams.get("days") === "all";
    const days = daysAll ? "all" : Math.min(Number(url.searchParams.get("days") || 14), 365);
    const providerId = url.searchParams.get("provider_id");
    const userId = url.searchParams.get("user_id");
    const clauses: string[] = [];
    const params: Array<string | number> = [];
    if (!daysAll) {
      clauses.push("ud.date >= date('now', ?)");
      params.push(`-${days as number} days`);
    }
    if (providerId) {
      clauses.push("ud.provider_id = ?");
      params.push(providerId);
    }
    if (userId) {
      clauses.push("ud.user_id = ?");
      params.push(userId);
    }
    const where = clauses.length ? `WHERE ${clauses.join(" AND ")}` : "";
    if (path.endsWith("/users")) {
      const page = gridPage({
        baseSql: `
          SELECT ud.user_id, COALESCE(u.email, ud.user_id) AS email,
                 SUM(ud.in_tok) AS in_tok, SUM(ud.cache_tok) AS cache_tok,
                 SUM(ud.out_tok) AS out_tok, SUM(ud.reqs) AS reqs,
                 ${costAggFieldsSql("ud")}
          FROM usage_model_provider_daily ud
          LEFT JOIN users u ON u.id = ud.user_id
          ${modelPricingJoins("ud")}
          ${where}
          GROUP BY ud.user_id`,
        baseParams: params,
        cols: {
          user_id: { col: "user_id" },
          email: { col: "email" },
          in_tok: { col: "in_tok", kind: "number" },
          cache_tok: { col: "cache_tok", kind: "number" },
          out_tok: { col: "out_tok", kind: "number" },
          reqs: { col: "reqs", kind: "number" },
          cost_in: { col: "cost_in", kind: "number" },
          cost_cache: { col: "cost_cache", kind: "number" },
          cost_out: { col: "cost_out", kind: "number" },
          cost: { col: "cost", kind: "number" },
        },
        grid,
        defaultOrder: "(in_tok + cache_tok + out_tok) DESC",
        tieBreak: "user_id DESC",
        sumCols: ["in_tok", "cache_tok", "out_tok", "reqs", "cost_in", "cost_cache", "cost_out", "cost"],
      });
      return ok({ users: page.rows, total: page.total, limit: grid.limit, offset: grid.offset, totals: page.totals }, req);
    }
    const modelClauses = clauses.map((c) => c.replaceAll("ud.", "m."));
    const modelParams = params;
    const modelWhere = modelClauses.length ? `WHERE ${modelClauses.join(" AND ")}` : "";
    const page = gridPage({
      baseSql: `
        SELECT m.model, m.proto, m.provider_id, p.name AS provider_name,
               m.provider_key_id, pk.label AS provider_key_label, m.upstream_model,
               SUM(m.in_tok) AS in_tok, SUM(m.cache_tok) AS cache_tok,
               SUM(m.out_tok) AS out_tok, SUM(m.reqs) AS reqs,
               ${costAggFieldsSql("m")}
        FROM usage_model_provider_daily m
        LEFT JOIN providers p ON p.id = m.provider_id
        LEFT JOIN provider_keys pk ON pk.id = m.provider_key_id
        ${modelPricingJoins("m")}
        ${modelWhere}
        GROUP BY m.model, m.proto, m.provider_id, m.provider_key_id, m.upstream_model`,
      baseParams: modelParams,
      cols: {
        model: { col: "model" },
        proto: { col: "proto" },
        provider_id: { col: "provider_id" },
        provider_name: { col: "provider_name" },
        provider_key_id: { col: "provider_key_id" },
        provider_key_label: { col: "provider_key_label" },
        upstream_model: { col: "upstream_model" },
        in_tok: { col: "in_tok", kind: "number" },
        cache_tok: { col: "cache_tok", kind: "number" },
        out_tok: { col: "out_tok", kind: "number" },
        reqs: { col: "reqs", kind: "number" },
        cost_in: { col: "cost_in", kind: "number" },
        cost_cache: { col: "cost_cache", kind: "number" },
        cost_out: { col: "cost_out", kind: "number" },
        cost: { col: "cost", kind: "number" },
      },
      grid,
      defaultOrder: "(in_tok + cache_tok + out_tok) DESC",
      tieBreak: "model DESC, provider_id DESC, provider_key_id DESC, upstream_model DESC",
      sumCols: ["in_tok", "cache_tok", "out_tok", "reqs", "cost_in", "cost_cache", "cost_out", "cost"],
    });
    return ok({ models: page.rows, total: page.total, limit: grid.limit, offset: grid.offset, totals: page.totals }, req);
  }

  if (path === "/api/admin/usage-breakdown" && req.method === "GET") {
    // Day-granularity breakdown over the migration-011 rollup (usage_model_
    // provider_daily): feeds the AG Grid panels (per-user aggregate + the
    // detailed model×provider×upstream×provider-key table) with optional
    // provider/user filters. The 1D view is "today" via the rollup.
    const daysAll = url.searchParams.get("days") === "all";
    const days = daysAll ? "all" : Math.min(Number(url.searchParams.get("days") || 14), 365);
    const providerId = url.searchParams.get("provider_id");
    const userId = url.searchParams.get("user_id");

    // users: aggregate per user, narrowed by provider and/or the window.
    const uClauses: string[] = [];
    const uParams: Array<string | number> = [];
    if (!daysAll) {
      uClauses.push("ud.date >= date('now', ?)");
      uParams.push(`-${days as number} days`);
    }
    if (providerId) {
      uClauses.push("ud.provider_id = ?");
      uParams.push(providerId);
    }
    if (userId) {
      uClauses.push("ud.user_id = ?");
      uParams.push(userId);
    }
    const uWhere = uClauses.length ? `WHERE ${uClauses.join(" AND ")}` : "";
    const users = db
      .prepare(
        `SELECT ud.user_id, COALESCE(u.email, ud.user_id) AS email,
                SUM(ud.in_tok) AS in_tok, SUM(ud.cache_tok) AS cache_tok, SUM(ud.out_tok) AS out_tok, SUM(ud.reqs) AS reqs,
                ${costAggFieldsSql("ud")}
         FROM usage_model_provider_daily ud
         LEFT JOIN users u ON u.id = ud.user_id
         ${modelPricingJoins("ud")}
         ${uWhere}
         GROUP BY ud.user_id
         ORDER BY (SUM(ud.in_tok) + SUM(ud.cache_tok) + SUM(ud.out_tok)) DESC
         LIMIT 2000`,
      )
      .all(...uParams);

    // models: per model × provider × upstream model × provider key.
    const mClauses: string[] = [];
    const mParams: Array<string | number> = [];
    if (!daysAll) {
      mClauses.push("m.date >= date('now', ?)");
      mParams.push(`-${days as number} days`);
    }
    if (providerId) {
      mClauses.push("m.provider_id = ?");
      mParams.push(providerId);
    }
    if (userId) {
      mClauses.push("m.user_id = ?");
      mParams.push(userId);
    }
    const mWhere = mClauses.length ? `WHERE ${mClauses.join(" AND ")}` : "";
    const models = db
      .prepare(
        `SELECT m.model, m.proto, m.provider_id, p.name AS provider_name,
                m.provider_key_id, pk.label AS provider_key_label, m.upstream_model,
                SUM(m.in_tok) AS in_tok, SUM(m.cache_tok) AS cache_tok, SUM(m.out_tok) AS out_tok, SUM(m.reqs) AS reqs,
                ${costAggFieldsSql("m")}
         FROM usage_model_provider_daily m
         LEFT JOIN providers p ON p.id = m.provider_id
         LEFT JOIN provider_keys pk ON pk.id = m.provider_key_id
         ${modelPricingJoins("m")}
         ${mWhere}
         GROUP BY m.model, m.proto, m.provider_id, m.provider_key_id, m.upstream_model
         ORDER BY (SUM(m.in_tok) + SUM(m.cache_tok) + SUM(m.out_tok)) DESC
         LIMIT 2000`,
      )
      .all(...mParams);

    return ok({ users, models }, req);
  }

  // ---- model access policies ----
  if (path === "/api/admin/model-policies" && (req.method === "GET" || req.method === "POST")) {
    const ctx = await requireAdmin(req);
    if (req.method === "GET") return ok({ policies: listPolicies() }, req);
    const body = await readJsonBody(req, LIMITS.apiBodyBytes);
    const name = v.str(body, "name", { min: 1, max: 64 })!;
    if (body.kind !== undefined && body.kind !== "project" && body.kind !== "default") throw new ApiError(400, "Invalid policy kind");
    if (body.models !== undefined && (!Array.isArray(body.models) || body.models.length > 10_000 || body.models.some((id) => typeof id !== "string"))) throw new ApiError(400, "models must be an array of up to 10000 public model IDs");
    const kind = body.kind === "project" ? "project" : "default";
    const projectId = kind === "project" && typeof body.projectId === "string" ? body.projectId : null;
    if (kind === "project" && (!projectId || projectById(projectId)?.kind !== "project")) throw new ApiError(400, "A valid projectId is required");
    const models = Array.isArray(body.models) ? body.models.filter((id): id is string => typeof id === "string").slice(0, 10_000) : [];
    // Every id must exist: a typo must not silently narrow a policy.
    const missing = models.filter((id) => !db.query("SELECT id FROM models WHERE id = ?").get(id));
    if (missing.length) throw new ApiError(400, `Unknown model ids: ${missing.slice(0, 5).join(", ")}`);
    const id = inImmediateTx(() => {
      const createdId = upsertPolicy({ name, kind, projectId, enabled: body.enabled !== false, models }, Date.now());
      auditAdmin(ctx.user, "model_policy.created", createdId, { name, kind, projectId, models: models.length }, clientIp(req));
      return createdId;
    });
    return ok({ policy: readPolicy(id) }, req);
  }
  const policyIdMatch = path.match(/^\/api\/admin\/model-policies\/([A-Za-z0-9_]+)$/);
  if (policyIdMatch) {
    const ctx = await requireAdmin(req);
    const existing = readPolicy(policyIdMatch[1]!);
    if (!existing) return err(404, "not found", req);
    if (req.method === "GET") return ok({ policy: existing }, req);
    if (req.method === "DELETE") {
      inImmediateTx(() => {
        deletePolicy(existing.id);
        auditAdmin(ctx.user, "model_policy.deleted", existing.id, undefined, clientIp(req));
      });
      return ok({ deleted: true }, req);
    }
    if (req.method === "PATCH") {
      const body = await readJsonBody(req, LIMITS.apiBodyBytes);
      if (body.models !== undefined && (!Array.isArray(body.models) || body.models.length > 10_000 || body.models.some((id) => typeof id !== "string"))) throw new ApiError(400, "models must be an array of up to 10000 public model IDs");
      const models = Array.isArray(body.models)
        ? body.models.filter((id): id is string => typeof id === "string").slice(0, 10_000)
        : existing.models;
      const missing = models.filter((id) => !db.query("SELECT id FROM models WHERE id = ?").get(id));
      if (missing.length) throw new ApiError(400, `Unknown model ids: ${missing.slice(0, 5).join(", ")}`);
      const id = inImmediateTx(() => {
        const updatedId = upsertPolicy({
          id: existing.id,
          name: typeof body.name === "string" && body.name ? body.name.slice(0, 64) : existing.name,
          kind: existing.kind,
          projectId: existing.project_id,
          enabled: "enabled" in body ? body.enabled !== false : !!existing.enabled,
          models: "models" in body ? models : undefined,
        }, Date.now());
        auditAdmin(ctx.user, "model_policy.updated", updatedId, { models: models.length }, clientIp(req));
        return updatedId;
      });
      return ok({ policy: readPolicy(id) }, req);
    }
    return null;
  }

  if (path === "/api/admin/audit" && req.method === "GET") {
    if (url.searchParams.has("selection")) {
      return readAuthorizedUsage(ctx, req,
        () => ({ kind: "catalog-audit", userId: null, search: url.searchParams.toString(), scope: { from: null, to: Infinity, selection: {} } }),
        (result) => ok(result, req));
    }
    if (url.searchParams.has("limit") || url.searchParams.has("selection")) {
      const grid = parseGridQuery(url);
      // Keyset continuation for the default (ts DESC, id DESC) ordering —
      // deep forward pages become O(page) instead of walking O(offset) rows.
      // Custom sorts still use gridPage's OFFSET.
      const cursor = parseCursor(url.searchParams.get("cursor"));
      // actor_email filters need the users join; everything else can count
      // the bare table (LEFT JOIN costs one PK lookup per history row —
      // ~200ms at 1.8M audit rows, measured).
      const actorFilter = !!grid.filters && "actor_email" in grid.filters;
      if (cursor && (!grid.sort || grid.sort.length === 0)) {
        const cols: Record<string, ColSpec> = {
          ts: { col: "a.ts", kind: "date" },
          action: { col: "a.action" },
          target: { col: "a.target" },
          meta: { col: "a.meta" },
          ip: { col: "a.ip" },
          actor_email: { col: "COALESCE(u.email, '')" },
        };
        const { clauses, params } = buildGridWhere(grid.filters, cols);
        // Single backward index range (`ts <= X`) plus an exclusion
        // predicate for the boundary row — a `ts < ? OR (ts = ? AND id < ?)`
        // collapses on a near-now cursor (SQLite's MULTI-INDEX OR temp-sorts
        // the whole log); the exclusion is a post-filter over the indexed
        // range: O(page + ties-at-boundary), exact even on shared ms.
        const base = `FROM audit_log a${actorFilter ? " LEFT JOIN users u ON u.id = a.actor_id" : ""}`;
        const filterWhere = clauses.length ? `AND ${clauses.join(" AND ")}` : "";
        const rows = db
          .prepare(
            `SELECT a.id, a.ts, a.action, a.target, a.meta, a.ip,
                    u.email AS actor_email
             FROM audit_log a LEFT JOIN users u ON u.id = a.actor_id
             WHERE a.ts <= ? AND NOT (a.ts = ? AND a.id >= ?) ${filterWhere}
             ORDER BY a.ts DESC, a.id DESC LIMIT ?`,
          )
          .all(cursor.ts, cursor.ts, cursor.id, ...params, grid.limit) as Array<{
            id: number;
            ts: number;
            action: string;
            target: string | null;
            meta: string | null;
            ip: string | null;
            actor_email: string | null;
          }>;
        const total = db
          .prepare<{ n: number }, Array<string | number>>(
            `SELECT COUNT(*) AS n ${base}
             ${clauses.length ? `WHERE ${clauses.join(" AND ")}` : ""}`,
          )
          .get(...params)!.n;
        return ok({ entries: rows, total, limit: grid.limit, offset: grid.offset }, req);
      }
      const page = gridPage({
        baseSql: `
          SELECT a.id AS audit_id, a.ts, a.action, a.target, a.meta, a.ip,
                 u.email AS actor_email
          FROM audit_log a LEFT JOIN users u ON u.id = a.actor_id`,
        baseParams: [],
        // join-free COUNT unless an actor_email filter needs the join
        countFrom: actorFilter ? undefined : "FROM audit_log a",
        cols: {
           ts: { col: "ts", kind: "date" },
          action: { col: "action" },
          target: { col: "target" },
          meta: { col: "meta" },
          ip: { col: "ip" },
          actor_email: { col: "actor_email" },
        },
        grid,
        defaultOrder: "ts DESC",
        tieBreak: "audit_id DESC",
      });
      // `id` rides along so the grid can build keyset cursors for forward
      // scrolling (the column defs ignore it).
      return ok({ entries: page.rows.map(({ audit_id: id, ...row }) => ({ id, ...row })), total: page.total, limit: grid.limit, offset: grid.offset }, req);
    }
    const limit = Math.min(Math.max(Number(url.searchParams.get("limit") || 50), 1), 500);
    const offset = Math.max(Number(url.searchParams.get("offset") || 0), 0);
    const rows = db
      .prepare(
        `SELECT a.ts, a.action, a.target, a.meta, a.ip, u.email AS actor_email
         FROM audit_log a LEFT JOIN users u ON u.id = a.actor_id
         ORDER BY a.ts DESC, a.id DESC LIMIT ? OFFSET ?`,
      )
      .all(limit, offset);
    const total = db.prepare<{ n: number }, []>("SELECT COUNT(*) AS n FROM audit_log").get()!.n;
    return ok({ entries: rows, total }, req);
  }

  // ================= supported backup =================

  if ((path === "/api/admin/backups" || path === "/api/admin/backups/status") && req.method === "GET") {
    return ok({ backups: listBackups(), status: backupStatus() }, req);
  }

  if (path === "/api/admin/backups" && req.method === "POST") {
    // Filesystem work cannot roll back with SQLite. Persist authorization and
    // intent before starting it; completion rows retain the same request id.
    inImmediateTx(() => auditAdmin(ctx.user, "backup.create_requested", undefined, { kind: "manual" }, ip));
    // The snapshot itself runs in a worker thread, so serving traffic
    // continues while the copy is written.
    const manifest = await createBackup({ kind: "manual" });
    inImmediateTx(() => auditAdmin(ctx.user, "backup.retention_requested", manifest.id, undefined, ip));
    const retention = applyRetention({ now: manifest.createdAt });
    auditAdmin(ctx.user, "backup.created", manifest.id, {
      kind: manifest.kind,
      bytes: manifest.totalBytes,
      schemaVersion: manifest.schemaVersion,
      verified: manifest.verification?.ok ?? null,
      includeDaemon: manifest.includeDaemon,
      error: manifest.error,
      retentionRemoved: retention.removed.length,
    }, ip);
    if (retention.removed.length) auditAdmin(ctx.user, "backup.retention", "", { removed: retention.removed }, ip);
    return ok({ backup: manifest, retention }, req);
  }

  const backupMatch = path.match(/^\/api\/admin\/backups\/([A-Za-z0-9][A-Za-z0-9._-]{0,127})(\/verify)?$/);
  if (backupMatch) {
    const id = backupMatch[1]!;
    if (backupMatch[2] && req.method === "POST") {
      const dir = nodePath.join(backupRoot(), id);
      if (!existsSync(nodePath.join(dir, "manifest.json"))) return err(404, "Backup not found", req);
      inImmediateTx(() => auditAdmin(ctx.user, "backup.verify_requested", id, undefined, ip));
      const verification = await verifyBackup(dir);
      auditAdmin(ctx.user, "backup.verified", id, { ok: verification.ok, error: verification.error }, ip);
      requireLiveActor(ctx);
      return ok({ id, verification }, req);
    }
    if (!backupMatch[2] && req.method === "DELETE") {
      inImmediateTx(() => auditAdmin(ctx.user, "backup.delete_requested", id, undefined, ip));
      if (!deleteBackup(id)) return err(404, "Backup not found", req);
      auditAdmin(ctx.user, "backup.deleted", id, {}, ip);
      return ok({ deleted: true, id }, req);
    }
  }

  return null;
}

