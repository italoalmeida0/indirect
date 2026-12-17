import { createSignal } from "solid-js";

/**
 * Typed fetch client for the gateway REST API.
 * - Attaches the bearer token automatically.
 * - On 401 with an expired access token, rotates via the refresh token once
 *   (single-flight) and retries the original request.
 * - On hard auth failure, drops the session and routes to the login page.
 */

export interface PublicUser {
  id: string;
  email: string;
  name: string;
  role: "admin" | "project_manager" | "user";
  hasPassword: boolean;
  googleLinked: boolean;
  totpEnabled: boolean;
  oidcLinked?: boolean;
  managed?: boolean;
  status: "active" | "banned";
  createdAt: number;
}

export interface Session {
  accessToken: string;
  refreshToken: string;
  user: PublicUser;
}

const LS = "cache_code_session";

function loadStored(): Session | null {
  if (typeof localStorage === "undefined" || typeof localStorage.getItem !== "function") {
    return null;
  }
  try {
    const raw = localStorage.getItem(LS);
    return raw ? JSON.parse(raw) : null;
  } catch {
    try {
      if (typeof localStorage.removeItem === "function") localStorage.removeItem(LS);
    } catch {}
    return null;
  }
}

export type BudgetPresentation = "usd" | "percent" | "hidden";

export interface FinancialPolicyDto {
  showModelPrices: boolean;
  budgetPresentation: BudgetPresentation;
  inherited?: boolean;
}

const [session, setSessionSignal] = createSignal<Session | null>(loadStored());
const [serverPolicy, setServerPolicy] = createSignal<FinancialPolicyDto | null>(null);
const [financialPolicyRev, setFinancialPolicyRev] = createSignal(0);

function parseFinancialPolicyHeader(raw: string | null): FinancialPolicyDto | null {
  if (!raw) return null;
  const [modePart, pricesPart] = raw.split(";");
  const mode = modePart?.trim();
  if (mode !== "usd" && mode !== "percent" && mode !== "hidden") return null;
  const showModelPrices = pricesPart?.trim() !== "prices=0";
  return { budgetPresentation: mode, showModelPrices };
}

function observeFinancialPolicy(next: FinancialPolicyDto | null): void {
  if (!next) return;
  const prev = serverPolicy();
  if (
    !prev ||
    prev.budgetPresentation !== next.budgetPresentation ||
    prev.showModelPrices !== next.showModelPrices
  ) {
    setServerPolicy(next);
    if (prev) queueMicrotask(() => setFinancialPolicyRev((n) => n + 1));
  }
}

export function currentFinancialPolicy(): FinancialPolicyDto {
  const s = session();
  if (s?.user.role === "admin") {
    return { showModelPrices: true, budgetPresentation: "usd", inherited: false };
  }
  return serverPolicy() ?? { showModelPrices: true, budgetPresentation: "usd", inherited: true };
}

export function policyRevision(): number {
  return financialPolicyRev();
}

export function currentSession(): Session | null {
  return session();
}

/** Another tab may have rotated the pair (or logged out) — the freshest
 *  stored copy wins, so this tab never replays an already-rotated token.
 *  Syncing a same-user token rotation must NOT reset policy or trigger a full
 *  page remount. */
function latestSession(): Session | null {
  if (typeof localStorage === "undefined" || typeof localStorage.getItem !== "function") {
    return session();
  }
  const stored = loadStored();
  const current = session();
  if (stored && (!current || stored.refreshToken !== current.refreshToken || stored.accessToken !== current.accessToken)) {
    const sameIdentity =
      current !== null &&
      current.user.id === stored.user.id &&
      current.user.role === stored.user.role;
    if (!sameIdentity) {
      setServerPolicy(null);
      setFinancialPolicyRev((n) => n + 1);
    }
    setSessionSignal(stored);
  }
  if (!stored && current) {
    setServerPolicy(null);
    setFinancialPolicyRev((n) => n + 1);
    setSessionSignal(null);
  }
  return stored ?? null;
}

/** Bearer authorization header for authenticated fetches outside `api()`. */
export function authHeaders(explicitToken?: string | null): Record<string, string> {
  if (explicitToken === null) return {};
  const token = explicitToken ?? latestSession()?.accessToken;
  return token ? { Authorization: `Bearer ${token}` } : {};
}

/** Purge user-scoped localStorage entries and SignalDB IndexedDB caches. */
export async function clearClientStorage(): Promise<void> {
  try {
    const keysToRemove: string[] = [];
    for (let i = 0; i < localStorage.length; i++) {
      const key = localStorage.key(i);
      if (key && (key.startsWith("llmgw-") || key.startsWith("gu:state:"))) {
        keysToRemove.push(key);
      }
    }
    for (const key of keysToRemove) localStorage.removeItem(key);
  } catch {}
  try {
    if (typeof indexedDB !== "undefined" && typeof indexedDB.databases === "function") {
      const dbs = await indexedDB.databases();
      await Promise.all(
        dbs
          .map((db) => db.name)
          .filter((name): name is string => typeof name === "string" && name.startsWith("signaldb-rc:"))
          .map(
            (name) =>
              new Promise<void>((resolve) => {
                try {
                  const req = indexedDB.deleteDatabase(name);
                  req.onsuccess = () => resolve();
                  req.onerror = () => resolve();
                  req.onblocked = () => resolve();
                } catch {
                  resolve();
                }
              }),
          ),
      );
    }
  } catch {}
}

export function setSession(s: Session | null): void {
  const prev = session();
  const sameIdentity =
    prev !== null &&
    s !== null &&
    prev.user.id === s.user.id &&
    prev.user.role === s.user.role;

  // Storage BEFORE the signal: signal updates re-render synchronously, and a
  // mounted AppShell fires its first `api()` call inside that render — whose
  // latestSession() reads localStorage. If the signal went first, that read
  // found an empty store, zeroed the signal back to null mid-render (killing
  // the fresh session: no setItem, no reload, a 401 without a bearer), which
  // is exactly what happened when signing in from "/" (no #/login hash).
  if (typeof localStorage !== "undefined") {
    if (s) localStorage.setItem(LS, JSON.stringify(s));
    else {
      localStorage.removeItem(LS);
      void clearClientStorage();
    }
  } else if (!s) {
    void clearClientStorage();
  }
  if (!sameIdentity) {
    setServerPolicy(null);
    setFinancialPolicyRev((n) => n + 1);
  }
  setSessionSignal(s);
}

type RefreshOutcome = "refreshed" | "unauthorized" | "network_error";

let refreshPromise: Promise<RefreshOutcome> | null = null;

async function refresh(): Promise<RefreshOutcome> {
  const s = latestSession();
  if (!s) return "unauthorized";
  const usedRefreshToken = s.refreshToken;
  try {
    const res = await fetch("/api/auth/refresh", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ refreshToken: usedRefreshToken }),
    });
    if (res.status >= 500 || res.status === 429) {
      return "network_error";
    }
    let j: any = null;
    try {
      j = await res.json();
    } catch {}
    if (!res.ok || !j?.success) {
      // Another tab may have rotated localStorage while our refresh was in flight.
      const stored = loadStored();
      if (stored && stored.refreshToken !== usedRefreshToken) {
        setSession(stored);
        return "refreshed";
      }
      return "unauthorized";
    }
    setSession({
      accessToken: j.accessToken,
      refreshToken: j.refreshToken,
      user: j.user,
    });
    return "refreshed";
  } catch {
    return "network_error";
  }
}

async function refreshSingleFlight(failedAccessToken?: string): Promise<RefreshOutcome> {
  // If another request or another tab already rotated past the token that failed,
  // reuse the fresh token instead of rotating again (rotating again revokes the
  // brand-new session jti and triggers a self-sustaining 401/remount storm).
  if (!refreshPromise && failedAccessToken) {
    const cur = latestSession();
    if (!cur) return "unauthorized";
    if (cur.accessToken !== failedAccessToken) return "refreshed";
  }
  if (!refreshPromise) {
    refreshPromise = refresh().finally(() => {
      refreshPromise = null;
    });
  }
  return refreshPromise;
}

export class ApiFail extends Error {
  status: number;
  constructor(status: number, message: string) {
    super(message);
    this.status = status;
  }
}

async function rawCall<T>(
  method: string,
  path: string,
  body?: unknown,
  signal?: AbortSignal,
  explicitToken?: string | null,
): Promise<T> {
  const headers: Record<string, string> = { ...authHeaders(explicitToken) };
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const res = await fetch(path, {
    method,
    headers,
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal,
  });
  let j: any = null;
  try {
    j = await res.json();
  } catch {}
  signal?.throwIfAborted();
  if (!res.ok) throw new ApiFail(res.status, j?.error ?? `HTTP ${res.status}`);
  const headerPolicy = parseFinancialPolicyHeader(res.headers.get("x-financial-policy"));
  if (headerPolicy) {
    observeFinancialPolicy(headerPolicy);
  } else if (j && typeof j === "object") {
    const embedded = j.financialPolicy ?? j.billing?.financialPolicy ?? j.policy;
    if (
      embedded &&
      typeof embedded === "object" &&
      (embedded.budgetPresentation === "usd" ||
        embedded.budgetPresentation === "percent" ||
        embedded.budgetPresentation === "hidden") &&
      typeof embedded.showModelPrices === "boolean" &&
      path !== "/api/admin/financial-policy" &&
      !path.startsWith("/api/admin/users/")
    ) {
      observeFinancialPolicy(embedded as FinancialPolicyDto);
    }
  }
  return j as T;
}

export async function api<T = any>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const firstToken = latestSession()?.accessToken;
  try {
    return await rawCall<T>(method, path, body, signal, firstToken);
  } catch (e) {
    if (!(e instanceof ApiFail) || e.status !== 401) throw e;
    const cur = latestSession();
    if (!cur) throw e;

    // 1. If a concurrent request or sibling tab already rotated our access token
    //    while this call was in flight, retry once with the fresh token directly.
    let retryToken = cur.accessToken;
    let didRefresh = false;
    if (!firstToken || cur.accessToken === firstToken) {
      const outcome = await refreshSingleFlight(firstToken);
      if (outcome === "unauthorized") {
        setSession(null);
        throw e;
      }
      if (outcome !== "refreshed") throw e;
      didRefresh = true;
      retryToken = latestSession()?.accessToken ?? "";
      if (!retryToken) throw e;
    }

    try {
      return await rawCall<T>(method, path, body, signal, retryToken);
    } catch (retryErr) {
      if (!(retryErr instanceof ApiFail) || retryErr.status !== 401) throw retryErr;
      const after = latestSession();
      if (!after) throw retryErr;
      // If we only tried a sibling-rotated token and never refreshed ourselves,
      // allow one single-flight refresh before giving up.
      if (!didRefresh) {
        const outcome = await refreshSingleFlight(retryToken);
        if (outcome === "refreshed") {
          const fresh = latestSession()?.accessToken;
          if (fresh) {
            try {
              return await rawCall<T>(method, path, body, signal, fresh);
            } catch (finalErr) {
              if (finalErr instanceof ApiFail && finalErr.status === 401 && latestSession()?.accessToken === fresh) {
                setSession(null);
              }
              throw finalErr;
            }
          }
        } else if (outcome === "unauthorized") {
          setSession(null);
        }
        throw retryErr;
      }
      // Our freshly minted token was still rejected with 401 (and no newer token
      // superseded it): treat as hard auth failure so the UI transitions to login.
      if (after.accessToken === retryToken) {
        setSession(null);
      }
      throw retryErr;
    }
  }
}

/** Authenticated fetch returning the raw Response (for streaming endpoints),
 *  with token-aware single-flight refresh + retry on 401. */
export async function authFetch(path: string, init: RequestInit = {}): Promise<Response> {
  const run = (token?: string) => {
    const headers = new Headers(init.headers);
    const auth = authHeaders(token);
    if (auth.Authorization) headers.set("Authorization", auth.Authorization);
    return fetch(path, { ...init, headers });
  };
  const firstToken = latestSession()?.accessToken;
  let res = await run(firstToken);
  if (res.status === 401 && latestSession() && !init.signal?.aborted) {
    res.body?.cancel().catch(() => {});
    const cur = latestSession();
    if (!cur) return res;
    let nextToken = cur.accessToken;
    let didRefresh = false;
    if (!firstToken || cur.accessToken === firstToken) {
      const outcome = await refreshSingleFlight(firstToken);
      init.signal?.throwIfAborted();
      if (outcome === "unauthorized") {
        setSession(null);
        return res;
      }
      if (outcome !== "refreshed") return res;
      didRefresh = true;
      nextToken = latestSession()?.accessToken ?? "";
      if (!nextToken) return res;
    }
    res = await run(nextToken);
    if (res.status === 401 && !init.signal?.aborted) {
      if (!didRefresh && latestSession()) {
        res.body?.cancel().catch(() => {});
        const outcome = await refreshSingleFlight(nextToken);
        init.signal?.throwIfAborted();
        if (outcome === "refreshed") {
          const fresh = latestSession()?.accessToken;
          if (fresh) {
            res = await run(fresh);
            if (res.status === 401 && latestSession()?.accessToken === fresh) setSession(null);
          }
        } else if (outcome === "unauthorized") {
          setSession(null);
        }
      } else if (latestSession()?.accessToken === nextToken) {
        setSession(null);
      }
    }
  }
  return res;
}

/** Unauthenticated calls (login, reset, 2FA step). */
export async function publicApi<T = any>(method: string, path: string, body?: unknown): Promise<T> {
  return rawCall<T>(method, path, body, undefined, null);
}

const resumeListeners = new Set<(hiddenMs: number) => void>();

/** Subscribe to tab/PWA wakeups after being hidden or restored from bfcache.
 *  Runs AFTER any wake-up session refresh settles so views never query with
 *  an expired access token. */
export function onTabResume(fn: (hiddenMs: number) => void): () => void {
  resumeListeners.add(fn);
  return () => {
    resumeListeners.delete(fn);
  };
}

let hiddenAt: number | null = null;
let lastWakeProbeAt = 0;

function handleTabWake(persisted = false): void {
  const now = Date.now();
  const hiddenMs = persisted
    ? Math.max(hiddenAt ? now - hiddenAt : 0, 5 * 60_000)
    : hiddenAt !== null
      ? Math.max(0, now - hiddenAt)
      : 0;
  hiddenAt = null;

  const s = latestSession();
  const notify = () => {
    for (const fn of resumeListeners) {
      try {
        fn(hiddenMs);
      } catch {}
    }
  };
  if (!s) {
    notify();
    return;
  }
  if (now - lastWakeProbeAt < 5_000 && !persisted) {
    notify();
    return;
  }
  lastWakeProbeAt = now;
  void api("GET", "/api/me/financial-policy")
    .catch(() => {})
    .finally(() => {
      if (latestSession()) notify();
    });
}

if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
  document.addEventListener("visibilitychange", () => {
    if (document.visibilityState === "hidden") {
      hiddenAt = Date.now();
    } else if (document.visibilityState === "visible") {
      handleTabWake(false);
    }
  });
}

if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
  window.addEventListener("pageshow", (event) => {
    if (event.persisted) handleTabWake(true);
  });
  window.addEventListener("storage", (event) => {
    if (event.key === LS || event.key === null) {
      latestSession();
    }
  });
}

// ===== Shared DTOs =====

interface ApiKeyBaseDto {
  id: string;
  userId: string;
  userEmail?: string;
  name: string;
  prefix: string;
  createdAt: number;
  expiresAt: number | null;
  rpm: number | null;
  status: "active" | "revoked" | "exhausted" | "expired" | "daily_limit" | "total_limit";
  lastUsedAt: number | null;
  revealable: boolean;
  projectId?: string | null;
}

export interface ApiKeyDto extends ApiKeyBaseDto {
  presentation?: "usd";
  dailyLimitUsd: number | null;
  totalLimitUsd: number | null;
  /** Settled billable spend in USD, including all priced token categories. */
  spendTodayUsd: number;
  spendTotalUsd: number;
}

export interface PercentApiKeyDto extends ApiKeyBaseDto {
  presentation: "percent";
  dailyLimitConfigured: boolean;
  totalLimitConfigured: boolean;
  dailyUsedPercent: number | null;
  totalUsedPercent: number | null;
}

export interface HiddenApiKeyDto extends ApiKeyBaseDto {
  presentation: "hidden";
  dailyLimitConfigured: boolean;
  totalLimitConfigured: boolean;
}

export type ProjectedApiKeyDto = ApiKeyDto | PercentApiKeyDto | HiddenApiKeyDto;

export interface DailyPoint {
  date: string;
  /** Cache-free input tokens. */
  in_tok: number;
  /** Cached input tokens (billed at cache rate upstream). */
  cache_tok: number;
  out_tok: number;
  reqs: number;
  /** Cost in USD split by bucket + total. */
  cost_in?: number;
  cost_cache?: number;
  cost_out?: number;
  cost?: number;
  /** Hour buckets carry a short tick label ("13:00"); day buckets don't. */
  label?: string;
}

export interface TopModelDto {
  model: string;
  model_name: string;
  reqs: number;
  provider_id: string;
  provider_name: string | null;
  upstream_model: string;
  /** Distinct provider/upstream routes; the displayed route has the most requests. */
  route_count: number;
}

export interface AnalyticsEntity extends Omit<DailyPoint, "date" | "label"> {
  id: string | null;
  label: string;
  detail: string;
  members: number;
}

export interface ModelTimeline {
  groups: { id: string | null; label: string }[];
  points: { date: string; lastDate?: string; label: string; values: number[] }[];
}

export interface UsageHistoryDto {
  requested: { from: number | null; to: number };
  effective: { from: number | null; to: number };
  rawFrom: number | null;
  resolution: "millisecond" | "day";
  adjusted: boolean;
}

export interface AnalyticsReport {
  series: DailyPoint[];
  previous: DailyPoint[];
  granularity: "minute" | "hour" | "day" | "month";
  scope: { from: number | null; to: number };
  history?: UsageHistoryDto;
  previousHistory?: UsageHistoryDto | null;
  modelSpend: ModelTimeline;
  modelRequests: ModelTimeline;
  users: AnalyticsEntity[];
  keys: AnalyticsEntity[];
  outcomes: { date: string; lastDate?: string; label: string; success: number; errors: number; unknown: number }[];
  providers: AnalyticsEntity[];
  protocols: AnalyticsEntity[];
  activeUsers: number;
}

export type AuthStyle = "bearer" | "x-api-key";

/** One upstream key of a provider (failover order). The key material itself
 *  never leaves the server. `failCount` is an admin-visible health signal
 *  only — keys are never removed from rotation automatically (only an
 *  explicit `disabled` keeps one out). `cooldownUntil`/`exhaustedReason` are
 *  legacy fields, always null on new writes. */
export interface ProviderKeyDto {
  id: string;
  label: string;
  priority: number;
  status: "active" | "disabled" | "exhausted";
  failCount: number;
  cooldownUntil: number | null;
  exhaustedReason: string | null;
  createdAt: number;
}

export interface ProviderDto {
  id: string;
  name: string;
  openaiBaseUrl: string | null;
  openaiAuthStyle: AuthStyle;
  anthropicBaseUrl: string | null;
  anthropicAuthStyle: AuthStyle;
  responsesBaseUrl: string | null;
  responsesAuthStyle: AuthStyle;
  stripParams: string[];
  enabled: boolean;
  priority: number;
  createdAt: number;
  hasApiKey: boolean;
  modelCount: number;
  /** Upstream keys in failover order (secret material never included). */
  keys: ProviderKeyDto[];
}

/** One routing target of a registered model (failover order). */
export interface ModelTargetDto {
  providerId: string;
  providerName: string | null;
  upstreamModel: string;
  priority: number;
  enabled: boolean;
}

/** Per-capability result of a model-registry sync (best-effort). */
export interface SyncOutcome {
  added: number;
  skipped: number;
  error?: string;
}

/** Per-capability peek at a provider's GET /models (before importing). */
export interface CapPreview {
  count?: number;
  sample?: string[];
  error?: string;
}

export interface SyncPreview {
  openai?: CapPreview;
  anthropic?: CapPreview;
  /** Ids present on both lists (only when both fetches succeeded). */
  common?: number;
}

export type RoutingMode = "passthrough" | "router";

/** Per-model tool-call strategy (see server/tool-call-mode.ts). */
export type ToolCallMode = "native" | "fallback" | "workaround" | "own";

/** Admin view of a registered model (camelCase mirror of the models table). */
export interface ModelDto {
  id: string;
  providerId: string | null;
  providerName: string | null;
  upstreamModel: string;
  name: string;
  description: string;
  enabled: boolean;
  contextLength: number | null;
  maxOutputLength: number | null;
  inputModalities: string[];
  outputModalities: string[];
  samplingParams: string[];
  features: string[];
  reasoningEfforts: string[] | null;
  toolCallMode: ToolCallMode;
  pricing: Record<string, number> | null;
  pricingInput: number | null;
  pricingInputCache: number | null;
  pricingInputCacheWrite: number | null;
  pricingOutput: number | null;
  source: "auto" | "manual";
  createdAt: number;
  updatedAt: number;
  /** Ordered failover chain; the first entry mirrors providerId/upstreamModel. */
  targets: ModelTargetDto[];
}

export interface AdminUserDto {
  id: string;
  email: string;
  name: string;
  role: "admin" | "project_manager" | "user";
  status: "active" | "banned";
  hasPassword: boolean;
  googleLinked: boolean;
  totpEnabled: boolean;
  oidcLinked?: boolean;
  managed?: boolean;
  createdAt: number;
  lastLoginAt: number | null;
  keyCount: number;
  planId?: string | null;
  planName?: string | null;
}

/** Gateway billing scopes; unrelated to daemon-owned workspace projects. */
export interface FinancialProjectDto {
  id: string;
  code: string;
  name: string;
  description: string;
  kind: "project" | "cost_center";
  costCenterId: string | null;
  responsibleUserId: string | null;
  status: "active" | "archived";
  membership: "member" | "manager" | null;
  budgets: { kind: "monthly" | "lifetime"; resetsAt: number | null; limitConfigured?: boolean; limitUsd?: number | null; spentUsd?: number; reservedUsd?: number; usedPercent?: number | null }[];
  createdAt: number;
  updatedAt: number;
}

export interface ProjectMemberDto {
  userId: string;
  email: string;
  name: string;
  role: "member" | "manager";
}

export interface ProjectUsageDto {
  requests: number;
  inputTokens: number;
  cacheTokens: number;
  outputTokens: number;
  successRequests: number;
  errorRequests: number;
  costUsd?: number;
}

export interface ModelPolicyDto {
  id: string;
  name: string;
  kind: "default" | "project";
  project_id: string | null;
  enabled: number;
  models: string[];
  missingModels?: string[];
}

export interface RemoteHostDto {
  id: string;
  userId: string;
  name: string;
  hostname: string | null;
  os: string | null;
  arch: string | null;
  apiKeyId: string | null;
  status: "online" | "offline" | "updating";
  lastSeenAt: number | null;
  createdAt: number;
}

export interface RemotePairDto {
  token: string;
  expiresAt: number;
  connectUrl: string;
}


export interface BillingPlanDto {
  id: string; name: string; monthlyUsd: number | null;
  weeklyEnabled: boolean; sessionEnabled: boolean; members?: number;
  createdAt: number; updatedAt: number;
}
export interface ProjectedBillingPlanDto {
  id: string;
  name: string;
  limitConfigured: boolean;
  weeklyEnabled?: boolean;
  sessionEnabled?: boolean;
}
interface BudgetWindowBaseDto {
  kind: "monthly" | "weekly" | "session" | "daily" | "lifetime";
  startsAt: number;
  resetsAt: number | null;
}
export interface UsdBudgetWindowDto extends BudgetWindowBaseDto {
  presentation?: "usd";
  limitUsd: number | null;
  spentUsd: number;
  billedUsd: number;
  reservedUsd: number;
  remainingUsd: number | null;
}
export interface PercentBudgetWindowDto extends BudgetWindowBaseDto {
  presentation: "percent";
  limitConfigured: boolean;
  usedPercent: number | null;
  holdPercent?: number | null;
}
export interface HiddenBudgetWindowDto extends BudgetWindowBaseDto {
  presentation: "hidden";
  limitConfigured: boolean;
  activeHold?: boolean;
  exhausted?: boolean;
}
export type BudgetWindowDto = UsdBudgetWindowDto | PercentBudgetWindowDto | HiddenBudgetWindowDto;

export interface BillingDto {
  plan: BillingPlanDto | ProjectedBillingPlanDto | null;
  windows: BudgetWindowDto[]; sessionStarted: boolean;
  resets: { id: string; kind: "weekly" | "session" | "both"; remaining: number; expiresAt: number | null; note: string }[];
  serverTime: number;
  financialPolicy?: FinancialPolicyDto;
}
