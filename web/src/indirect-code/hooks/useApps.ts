import { batch, createEffect, createMemo, createSignal, onCleanup, untrack } from "solid-js";
import type { DaemonCommand, WireSessionOptions } from "../daemon-protocol";
import { normalizeApp } from "../store/sessions";
import type {
  AppBackendMode,
  AppBuildProgress,
  AppBuildStageId,
  AppCapabilities,
  AppCategory,
  AppFsAccessMode,
  AppFsPathRule,
  AppLogLine,
  AppPhase,
  AppRecord,
  AppRuntimeStatus,
  GoalState,
} from "../types";
import { normalizeGoalState } from "../utils/goalEvents";
import type { GoalMutationResult } from "./useGoal";

const REQUEST_TIMEOUT_MS = 25_000;
const BUNDLE_TIMEOUT_MS = 30_000;
const RPC_TIMEOUT_MS = 125_000;
const RPC_STREAM_IDLE_TIMEOUT_MS = 120_000;
const PROMPT_ACK_TIMEOUT_MS = 15_000;
const MAX_LOGS_PER_APP = 500;

interface PendingRequest<T = Record<string, unknown>> {
  resolve: (value: T) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
  hostId: string;
}

interface PendingPrompt {
  hostId: string;
  sessionId: string;
  resolve: () => void;
  reject: (err: Error & { code?: string }) => void;
  timer: ReturnType<typeof setTimeout>;
}

interface PendingAppGoal {
  hostId: string;
  sessionId: string;
  resolve: (goal: GoalState | null) => void;
  reject: (err: Error & { code?: string }) => void;
  timer: ReturnType<typeof setTimeout>;
}

interface PendingAppRpc {
  appId: string;
  hostId: string;
  stream: boolean;
  resolve: (value: unknown) => void;
  reject: (err: Error) => void;
  onDelta?: (delta: string) => void;
  timer: ReturnType<typeof setTimeout>;
  resetTimer: () => ReturnType<typeof setTimeout>;
  cleanupAbort?: () => void;
}

interface OptimisticAppPatch {
  patch: Partial<AppRecord>;
  baseUpdatedAt: number;
}

export interface AppBundlePayload {
  entry: string;
  files: Record<string, string>;
  buildHash: string;
  meta: Record<string, unknown>;
}

export interface AppRealtimeEvent {
  event: string;
  payload: unknown;
  ts: number;
}

function normalizeLogLevel(raw: unknown): AppLogLine["level"] {
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (s === "error" || s === "err" || s === "fatal") return "error";
  if (s === "warn" || s === "warning") return "warn";
  if (s === "debug" || s === "trace") return "debug";
  return "info";
}

function normalizeLogLine(raw: unknown): AppLogLine | null {
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    return trimmed ? { ts: Date.now(), level: "info", message: trimmed } : null;
  }
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const message = String(r.message ?? r.msg ?? r.text ?? r.line ?? "").trim();
  if (!message) return null;
  const rawTs = r.ts ?? r.timestamp ?? r.time;
  const ts =
    typeof rawTs === "number" && Number.isFinite(rawTs) && rawTs > 0
      ? rawTs
      : typeof rawTs === "string" && Number.isFinite(Date.parse(rawTs))
        ? Date.parse(rawTs)
        : Date.now();
  const source = typeof r.source === "string" && r.source.trim() ? r.source.trim() : undefined;
  return {
    ts,
    level: normalizeLogLevel(r.level ?? r.severity),
    message,
    ...(source ? { source } : {}),
  };
}

function normalizeLogLines(raw: unknown): AppLogLine[] {
  if (!Array.isArray(raw)) return [];
  const out: AppLogLine[] = [];
  for (const item of raw) {
    const parsed = normalizeLogLine(item);
    if (parsed) out.push(parsed);
  }
  return out.slice(-MAX_LOGS_PER_APP);
}

function normalizeStageId(raw: unknown): AppBuildStageId {
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (s === "manifest" || s === "backend" || s === "frontend" || s === "verify" || s === "ready") {
    return s;
  }
  return "manifest";
}

function normalizeRuntimeStatusValue(raw: unknown): AppRuntimeStatus | undefined {
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (s === "crashed") return "error";
  if (s === "idle") return "stopped";
  if (
    s === "running" ||
    s === "starting" ||
    s === "sleeping" ||
    s === "stopped" ||
    s === "error" ||
    s === "ready"
  ) {
    return s;
  }
  return undefined;
}

function serializeWireCapabilities(c: AppCapabilities): Record<string, unknown> {
  return {
    ai: c.ai,
    storage: true,
    notifications: c.notifications,
    shell: c.runCommands,
    network: {
      allowAllHttps: c.allowAllWebsites,
      domains: c.allowedDomains,
      localNetwork: c.allowLocalNetwork,
    },
    fs: {
      mode: c.fsMode,
      paths: c.fsPaths,
    },
    secrets: c.secrets,
  };
}

function wireCategory(cat?: AppCategory): string | undefined {
  if (!cat) return undefined;
  return cat === "ai" ? "ai-tools" : cat;
}

function normalizePhaseValue(raw: unknown): AppPhase | undefined {
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (s === "draft" || s === "building" || s === "ready") return s;
  return undefined;
}

function parseBundlePayload(raw: Record<string, unknown>): AppBundlePayload {
  const container =
    raw.bundle && typeof raw.bundle === "object" && !Array.isArray(raw.bundle)
      ? (raw.bundle as Record<string, unknown>)
      : raw;
  const entry = String(container.entry ?? "App.tsx").trim() || "App.tsx";
  const rawFiles = container.files;
  const files: Record<string, string> = {};
  if (rawFiles && typeof rawFiles === "object" && !Array.isArray(rawFiles)) {
    for (const [k, v] of Object.entries(rawFiles as Record<string, unknown>)) {
      if (typeof v === "string") files[k] = v;
    }
  }
  const buildHash = String(
    container.buildHash ?? container.build_hash ?? raw.buildHash ?? raw.build_hash ?? "",
  ).trim();
  const rawMeta = container.meta ?? raw.meta;
  const meta =
    rawMeta && typeof rawMeta === "object" && !Array.isArray(rawMeta)
      ? (rawMeta as Record<string, unknown>)
      : {};
  return { entry, files, buildHash, meta };
}

export function createApps(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  getHostId: () => string;
  apps: () => AppRecord[];
  toast: (message: string, kind?: "ok" | "err") => void;
  ensureSecretsUnlocked?: (text: string) => Promise<boolean>;
  startGoal?: (params: {
    sessionId: string;
    prompt: string;
    timeSpec?: string;
    replace?: boolean;
    model?: string;
    options?: WireSessionOptions;
    silentError?: boolean;
  }) => Promise<GoalMutationResult>;
}) {
  const pendingRequests = new Map<string, PendingRequest>();
  const pendingRpcs = new Map<string, PendingAppRpc>();
  const pendingPrompts = new Map<string, PendingPrompt>();
  const pendingGoals = new Map<string, PendingAppGoal>();
  const subscribers = new Map<string, Set<(ev: AppRealtimeEvent) => void>>();

  const [optimisticPatches, setOptimisticPatches] = createSignal<Record<string, OptimisticAppPatch>>({});
  const [optimisticCreated, setOptimisticCreated] = createSignal<Record<string, AppRecord>>({});
  const [optimisticDeleted, setOptimisticDeleted] = createSignal<Record<string, number>>({});
  const [logsByApp, setLogsByApp] = createSignal<Record<string, AppLogLine[]>>({});
  const [logsLoadingByApp, setLogsLoadingByApp] = createSignal<Record<string, boolean>>({});
  const [busyApps, setBusyApps] = createSignal<Record<string, boolean>>({});

  function sendRaw(payload: Record<string, unknown>) {
    opts.send(payload as unknown as DaemonCommand);
  }

  function applyOptimisticPatch(
    appId: string,
    patch: Partial<AppRecord>,
    baseUpdatedAtOverride?: number,
  ) {
    if (!appId) return;
    const mirrored = untrack(opts.apps).find((a) => a.id === appId);
    const createdFallback = untrack(optimisticCreated)[appId]?.updatedAt ?? 0;
    setOptimisticPatches((prev) => {
      const existing = prev[appId];
      const baseUpdatedAt =
        typeof baseUpdatedAtOverride === "number"
          ? baseUpdatedAtOverride
          : mirrored
            ? Math.max(existing?.baseUpdatedAt ?? 0, mirrored.updatedAt)
            : existing?.baseUpdatedAt || createdFallback;
      return {
        ...prev,
        [appId]: {
          patch: { ...(existing?.patch ?? {}), ...patch },
          baseUpdatedAt,
        },
      };
    });
  }

  function markAppBuilding(appId: string) {
    applyOptimisticPatch(appId, { phase: "building" });
  }

  function clearOptimisticPatch(appId: string) {
    setOptimisticPatches((prev) => {
      if (!(appId in prev)) return prev;
      const next = { ...prev };
      delete next[appId];
      return next;
    });
  }

  function revertOptimisticRuntimeStatus(
    appId: string,
    hadPrev: boolean,
    prevStatus: AppRuntimeStatus | undefined,
  ) {
    setOptimisticPatches((prev) => {
      const cur = prev[appId];
      if (!cur) return prev;
      const nextPatch = { ...cur.patch };
      if (hadPrev) {
        nextPatch.runtimeStatus = prevStatus;
      } else {
        delete nextPatch.runtimeStatus;
      }
      if (Object.keys(nextPatch).length === 0) {
        const next = { ...prev };
        delete next[appId];
        return next;
      }
      return {
        ...prev,
        [appId]: { ...cur, patch: nextPatch },
      };
    });
  }

  function setAppBusy(appId: string, busy: boolean) {
    setBusyApps((prev) => {
      if (busy) return { ...prev, [appId]: true };
      if (!(appId in prev)) return prev;
      const next = { ...prev };
      delete next[appId];
      return next;
    });
  }

  // Prune optimistic overlays once the authoritative SignalDB mirror catches up.
  createEffect(() => {
    const mirrored = opts.apps();
    const byId = new Map<string, AppRecord>();
    for (const a of mirrored) byId.set(a.id, a);

    const created = optimisticCreated();
    if (Object.keys(created).length > 0) {
      let changed = false;
      const next: Record<string, AppRecord> = {};
      for (const [id, rec] of Object.entries(created)) {
        if (byId.has(id)) {
          changed = true;
        } else {
          next[id] = rec;
        }
      }
      if (changed) setOptimisticCreated(next);
    }

    const deleted = optimisticDeleted();
    if (Object.keys(deleted).length > 0) {
      let changed = false;
      const next: Record<string, number> = {};
      for (const [id, at] of Object.entries(deleted)) {
        if (!byId.has(id)) {
          changed = true;
        } else {
          next[id] = at;
        }
      }
      if (changed) setOptimisticDeleted(next);
    }

    const patches = optimisticPatches();
    if (Object.keys(patches).length > 0) {
      let changed = false;
      const next: Record<string, OptimisticAppPatch> = {};
      for (const [id, entry] of Object.entries(patches)) {
        if (deleted[id]) {
          changed = true;
          continue;
        }
        const m = byId.get(id);
        if (!m) {
          next[id] = entry;
          continue;
        }
        const mirrorCaughtUp =
          (entry.baseUpdatedAt > 0 && m.updatedAt > entry.baseUpdatedAt) ||
          Boolean(entry.patch.buildHash && m.buildHash === entry.patch.buildHash) ||
          Boolean(
            entry.patch.runtimeStatus &&
              !entry.patch.buildProgress &&
              !entry.patch.phase &&
              m.runtimeStatus === entry.patch.runtimeStatus,
          );
        if (mirrorCaughtUp) {
          changed = true;
        } else {
          next[id] = entry;
        }
      }
      if (changed) setOptimisticPatches(next);
    }
  });

  // Re-subscribe active realtime listeners whenever the relay socket reconnects.
  let wasSocketOpen = opts.isOpen();
  createEffect(() => {
    const open = opts.isOpen();
    if (open && !wasSocketOpen) {
      for (const [appId, set] of subscribers.entries()) {
        if (set.size > 0) {
          sendRaw({ type: "app_subscribe", appId });
        }
      }
    }
    wasSocketOpen = open;
  });

  const apps = createMemo<AppRecord[]>(() => {
    const mirrored = opts.apps();
    const patches = optimisticPatches();
    const created = optimisticCreated();
    const deleted = optimisticDeleted();
    const seen = new Set<string>();
    const out: AppRecord[] = [];

    for (const item of mirrored) {
      if (deleted[item.id]) continue;
      seen.add(item.id);
      const ov = patches[item.id];
      out.push(ov ? { ...item, ...ov.patch } : item);
    }
    for (const [id, rec] of Object.entries(created)) {
      if (seen.has(id) || deleted[id]) continue;
      const ov = patches[id];
      out.unshift(ov ? { ...rec, ...ov.patch } : rec);
    }
    return out;
  });

  const appById = (id: string): AppRecord | null => {
    if (!id) return null;
    return apps().find((a) => a.id === id) ?? null;
  };

  const runningCount = createMemo(
    () =>
      apps().filter(
        (a) => a.runtimeStatus === "running" || a.runtimeStatus === "starting",
      ).length,
  );

  const buildingCount = createMemo(
    () => apps().filter((a) => a.phase === "building").length,
  );

  const pendingApprovalCount = createMemo(
    () => apps().filter((a) => Boolean(a.pendingApproval)).length,
  );

  function ensureOnline(): string {
    const hostId = opts.getHostId();
    if (!hostId || !opts.isOpen() || !opts.isHostOnline()) {
      throw new Error("Your PC is offline. Reconnect to manage your apps.");
    }
    return hostId;
  }

  function sendRequest(
    type: string,
    payload: Record<string, unknown>,
    timeoutMs = REQUEST_TIMEOUT_MS,
  ): Promise<Record<string, unknown>> {
    const hostId = ensureOnline();
    const requestId = crypto.randomUUID();
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        pendingRequests.delete(requestId);
        reject(new Error("Request timed out. Please try again."));
      }, timeoutMs);
      pendingRequests.set(requestId, { resolve, reject, timer, hostId });
      sendRaw({ type, requestId, ...payload });
    });
  }

  function failAllPending(reason: string) {
    for (const [id, req] of pendingRequests.entries()) {
      clearTimeout(req.timer);
      pendingRequests.delete(id);
      req.reject(new Error(reason));
    }
    for (const [id, rpc] of pendingRpcs.entries()) {
      clearTimeout(rpc.timer);
      rpc.cleanupAbort?.();
      pendingRpcs.delete(id);
      rpc.reject(new Error(reason));
    }
    for (const [id, p] of pendingPrompts.entries()) {
      clearTimeout(p.timer);
      pendingPrompts.delete(id);
      p.reject(new Error(reason));
    }
    for (const [id, g] of pendingGoals.entries()) {
      clearTimeout(g.timer);
      pendingGoals.delete(id);
      g.reject(new Error(reason));
    }
  }

  async function createApp(req: {
    name?: string;
    description?: string;
    category?: AppCategory;
    fsMode?: AppFsAccessMode;
    fsPaths?: AppFsPathRule[];
    model?: string;
    effort?: string;
  }): Promise<{ app: AppRecord; sessionId: string }> {
    const hostId = opts.getHostId();
    const resp = await sendRequest("create_app", {
      ...(req.name?.trim() ? { name: req.name.trim() } : {}),
      ...(req.description?.trim() ? { description: req.description.trim() } : {}),
      ...(req.category ? { category: wireCategory(req.category) } : {}),
      ...(req.fsMode ? { fsMode: req.fsMode } : {}),
      ...(req.fsPaths && req.fsPaths.length > 0 ? { fsPaths: req.fsPaths } : {}),
      ...(req.model ? { model: req.model } : {}),
      ...(req.effort ? { effort: req.effort } : {}),
    });
    const rawApp = resp.app && typeof resp.app === "object" ? resp.app : resp;
    const normalized = normalizeApp(rawApp, hostId);
    const sessionId = String(
      resp.sessionId ?? resp.session_id ?? normalized.sessionId ?? "",
    ).trim();
    const app: AppRecord = {
      ...normalized,
      sessionId: sessionId || normalized.sessionId,
      phase: normalized.phase === "draft" ? "building" : normalized.phase,
    };
    if (!app.id) {
      throw new Error("Could not create app.");
    }
    batch(() => {
      setOptimisticCreated((prev) => ({ ...prev, [app.id]: app }));
      if (normalized.phase === "draft") {
        applyOptimisticPatch(app.id, { phase: "building" }, normalized.updatedAt);
      }
    });
    return { app, sessionId: app.sessionId };
  }

  async function deleteApp(appId: string): Promise<void> {
    setAppBusy(appId, true);
    try {
      await sendRequest("delete_app", { appId });
      batch(() => {
        setOptimisticDeleted((prev) => ({ ...prev, [appId]: Date.now() }));
        setOptimisticCreated((prev) => {
          if (!(appId in prev)) return prev;
          const next = { ...prev };
          delete next[appId];
          return next;
        });
        clearOptimisticPatch(appId);
        setLogsByApp((prev) => {
          if (!(appId in prev)) return prev;
          const next = { ...prev };
          delete next[appId];
          return next;
        });
      });
      opts.toast("App deleted", "ok");
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function clearAppSession(appId: string): Promise<void> {
    setAppBusy(appId, true);
    try {
      await sendRequest("clear_app_session", { appId });
      opts.toast("Conversation cleared", "ok");
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function resetAppData(appId: string): Promise<void> {
    setAppBusy(appId, true);
    try {
      await sendRequest("reset_app_data", { appId });
      try {
        localStorage.removeItem(`gu:app-state:${opts.getHostId()}:${appId}`);
      } catch {}
      opts.toast("App data reset", "ok");
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function rollbackApp(appId: string): Promise<void> {
    setAppBusy(appId, true);
    try {
      const resp = await sendRequest("rollback_app", { appId });
      if (resp.app && typeof resp.app === "object") {
        const updated = normalizeApp(resp.app, opts.getHostId());
        applyOptimisticPatch(appId, updated);
      }
      opts.toast("Previous version restored", "ok");
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function startApp(appId: string): Promise<void> {
    setAppBusy(appId, true);
    const existingPatch = untrack(optimisticPatches)[appId]?.patch;
    const hadPrevRuntimeStatus = Boolean(existingPatch && "runtimeStatus" in existingPatch);
    const prevRuntimeStatus = existingPatch?.runtimeStatus;
    applyOptimisticPatch(appId, { runtimeStatus: "starting" });
    try {
      const resp = await sendRequest("app_start", { appId });
      const status = normalizeRuntimeStatusValue(resp.runtimeStatus ?? resp.status) ?? "running";
      applyOptimisticPatch(appId, { runtimeStatus: status, lastError: undefined });
    } catch (err) {
      revertOptimisticRuntimeStatus(appId, hadPrevRuntimeStatus, prevRuntimeStatus);
      throw err;
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function stopApp(appId: string): Promise<void> {
    setAppBusy(appId, true);
    try {
      await sendRequest("app_stop", { appId });
      applyOptimisticPatch(appId, { runtimeStatus: "stopped" });
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function restartApp(appId: string): Promise<void> {
    setAppBusy(appId, true);
    const existingPatch = untrack(optimisticPatches)[appId]?.patch;
    const hadPrevRuntimeStatus = Boolean(existingPatch && "runtimeStatus" in existingPatch);
    const prevRuntimeStatus = existingPatch?.runtimeStatus;
    applyOptimisticPatch(appId, { runtimeStatus: "starting" });
    try {
      const resp = await sendRequest("app_restart", { appId });
      const status = normalizeRuntimeStatusValue(resp.runtimeStatus ?? resp.status) ?? "running";
      applyOptimisticPatch(appId, { runtimeStatus: status, lastError: undefined });
      opts.toast("App restarted", "ok");
    } catch (err) {
      revertOptimisticRuntimeStatus(appId, hadPrevRuntimeStatus, prevRuntimeStatus);
      throw err;
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function fetchLogs(
    appId: string,
    reqOpts?: { tail?: number; clear?: boolean },
  ): Promise<AppLogLine[]> {
    setLogsLoadingByApp((prev) => ({ ...prev, [appId]: true }));
    try {
      const resp = await sendRequest("app_logs", {
        appId,
        ...(reqOpts?.tail !== undefined ? { tail: reqOpts.tail } : {}),
        ...(reqOpts?.clear ? { clear: true } : {}),
      });
      const lines = reqOpts?.clear
        ? []
        : normalizeLogLines(resp.logs ?? resp.lines ?? resp.items);
      setLogsByApp((prev) => ({ ...prev, [appId]: lines }));
      return lines;
    } finally {
      setLogsLoadingByApp((prev) => ({ ...prev, [appId]: false }));
    }
  }

  function logsFor(appId: string): AppLogLine[] {
    return logsByApp()[appId] ?? [];
  }

  function logsLoading(appId: string): boolean {
    return Boolean(logsLoadingByApp()[appId]);
  }

  function isAppBusy(appId: string): boolean {
    return Boolean(busyApps()[appId]);
  }

  async function updateSettings(
    appId: string,
    patch: {
      capabilities?: AppCapabilities;
      approvePending?: boolean;
      backendMode?: AppBackendMode;
      memoryMb?: number;
    },
  ): Promise<AppRecord> {
    setAppBusy(appId, true);
    try {
      const resp = await sendRequest("app_update_settings", {
        appId,
        ...(patch.capabilities ? { capabilities: serializeWireCapabilities(patch.capabilities) } : {}),
        ...(patch.approvePending !== undefined ? { approvePending: patch.approvePending } : {}),
        ...(patch.backendMode ? { backendMode: patch.backendMode } : {}),
        ...(patch.memoryMb !== undefined ? { memoryMb: patch.memoryMb, memoryMB: patch.memoryMb } : {}),
      });
      const hostId = opts.getHostId();
      let nextRecord: AppRecord;
      if (resp.app && typeof resp.app === "object") {
        nextRecord = normalizeApp(resp.app, hostId);
      } else {
        const cur = appById(appId);
        nextRecord = normalizeApp(
          {
            ...(cur ?? { id: appId }),
            ...(patch.capabilities ? { capabilities: patch.capabilities } : {}),
            ...(patch.approvePending ? { pendingApproval: false, requestedCapabilities: undefined } : {}),
            ...(patch.backendMode ? { backendMode: patch.backendMode } : {}),
            ...(patch.memoryMb !== undefined ? { memoryMb: patch.memoryMb } : {}),
            updatedAt: Date.now(),
          },
          hostId,
        );
      }
      applyOptimisticPatch(appId, {
        capabilities: nextRecord.capabilities,
        backendMode: nextRecord.backendMode,
        pendingApproval: nextRecord.pendingApproval,
        requestedCapabilities: nextRecord.requestedCapabilities,
        memoryMb: nextRecord.memoryMb,
        runtimeStatus: nextRecord.runtimeStatus,
      });
      return nextRecord;
    } finally {
      setAppBusy(appId, false);
    }
  }

  async function fetchBundle(appId: string): Promise<AppBundlePayload> {
    const resp = await sendRequest("app_get_bundle", { appId }, BUNDLE_TIMEOUT_MS);
    return parseBundlePayload(resp);
  }

  async function sendAppPrompt(
    sessionId: string,
    text: string,
    model: string,
  ): Promise<{ accepted: boolean; cancelled?: boolean }> {
    const clean = text.trim();
    if (!sessionId || !clean) {
      throw new Error("Could not send request.");
    }
    if (opts.ensureSecretsUnlocked) {
      const unlocked = await opts.ensureSecretsUnlocked(clean);
      if (!unlocked) return { accepted: false, cancelled: true };
    }
    const hostId = ensureOnline();
    const requestId = crypto.randomUUID();
    await new Promise<void>((resolve, reject) => {
      const timer = setTimeout(() => {
        pendingPrompts.delete(requestId);
        reject(new Error("Could not confirm your request. Please check the session and try again."));
      }, PROMPT_ACK_TIMEOUT_MS);
      pendingPrompts.set(requestId, { hostId, sessionId, resolve, reject, timer });
      sendRaw({
        type: "prompt",
        requestId,
        sessionId,
        text: clean,
        model,
        attachmentIds: [],
      });
    });
    return { accepted: true };
  }

  async function startAppGoal(
    sessionId: string,
    prompt: string,
    goalOpts: {
      timeSpec: string;
      model?: string;
      effort?: string;
    },
  ): Promise<{ accepted: boolean; cancelled?: boolean; goal?: GoalState | null }> {
    const clean = prompt.trim();
    const timeSpec = (goalOpts.timeSpec || "").trim();
    if (!sessionId || !clean || !timeSpec) {
      throw new Error("Could not start timed build.");
    }
    if (opts.ensureSecretsUnlocked) {
      const unlocked = await opts.ensureSecretsUnlocked(clean);
      if (!unlocked) return { accepted: false, cancelled: true };
    }
    const hostId = ensureOnline();
    const model = (goalOpts.model || "").trim();
    const effort = (goalOpts.effort || "").trim() || "medium";
    const options: WireSessionOptions = {
      effort,
      mode: "agentic",
      skills: [{ name: "app_builder" }],
      access: "auto",
    };

    if (opts.startGoal) {
      const res = await opts.startGoal({
        sessionId,
        prompt: clean,
        timeSpec,
        replace: true,
        ...(model ? { model } : {}),
        options,
        silentError: true,
      });
      if (!res.ok) {
        const err = new Error(res.error || "Could not start timed build.") as Error & { code?: string };
        if (res.code) err.code = res.code;
        throw err;
      }
      return { accepted: true, goal: res.goal ?? null };
    }

    const requestId = crypto.randomUUID();
    const goal = await new Promise<GoalState | null>((resolve, reject) => {
      const timer = setTimeout(() => {
        pendingGoals.delete(requestId);
        reject(new Error("Could not confirm your timed build. Please check the session and try again."));
      }, PROMPT_ACK_TIMEOUT_MS);
      pendingGoals.set(requestId, { hostId, sessionId, resolve, reject, timer });
      sendRaw({
        type: "set_goal",
        requestId,
        sessionId,
        prompt: clean,
        timeSpec,
        replace: true,
        ...(model ? { model } : {}),
        yolo: false,
        options,
      });
    });
    return { accepted: true, goal };
  }

  function callRpc(
    appId: string,
    method: string,
    payload?: unknown,
    rpcOpts?: {
      stream?: boolean;
      onDelta?: (delta: string) => void;
      signal?: AbortSignal;
    },
  ): Promise<unknown> {
    let hostId: string;
    try {
      hostId = ensureOnline();
    } catch (err) {
      return Promise.reject(err);
    }
    if (rpcOpts?.signal?.aborted) {
      return Promise.reject(new Error("Request cancelled"));
    }
    const reqId = crypto.randomUUID();
    const isStream = Boolean(rpcOpts?.stream);
    const timeoutMs = isStream ? RPC_STREAM_IDLE_TIMEOUT_MS : RPC_TIMEOUT_MS;
    return new Promise((resolve, reject) => {
      const armTimer = () =>
        setTimeout(() => {
          const entry = pendingRpcs.get(reqId);
          if (!entry) return;
          pendingRpcs.delete(reqId);
          entry.cleanupAbort?.();
          if (opts.isOpen()) {
            sendRaw({ type: "app_rpc_cancel", appId, requestId: reqId, reqId });
          }
          reject(new Error("Request timed out"));
        }, timeoutMs);

      const timer = armTimer();

      let cleanupAbort: (() => void) | undefined;
      if (rpcOpts?.signal) {
        const onAbort = () => {
          const entry = pendingRpcs.get(reqId);
          if (!entry) return;
          clearTimeout(entry.timer);
          pendingRpcs.delete(reqId);
          if (opts.isOpen()) {
            sendRaw({ type: "app_rpc_cancel", requestId: reqId, reqId, appId });
          }
          reject(new Error("Request cancelled"));
        };
        rpcOpts.signal.addEventListener("abort", onAbort, { once: true });
        cleanupAbort = () => rpcOpts.signal?.removeEventListener("abort", onAbort);
      }

      pendingRpcs.set(reqId, {
        appId,
        hostId,
        stream: isStream,
        resolve,
        reject,
        onDelta: rpcOpts?.onDelta,
        timer,
        resetTimer: armTimer,
        cleanupAbort,
      });

      sendRaw({
        type: "app_rpc",
        requestId: reqId,
        reqId,
        appId,
        method,
        payload,
        stream: isStream,
      });
    });
  }

  function subscribeApp(
    appId: string,
    onEvent: (ev: AppRealtimeEvent) => void,
  ): () => void {
    let set = subscribers.get(appId);
    const wasEmpty = !set || set.size === 0;
    if (!set) {
      set = new Set();
      subscribers.set(appId, set);
    }
    set.add(onEvent);
    if (wasEmpty && set.size === 1 && opts.isOpen()) {
      sendRaw({ type: "app_subscribe", appId });
    }
    let active = true;
    return () => {
      if (!active) return;
      active = false;
      const cur = subscribers.get(appId);
      if (!cur) return;
      const had = cur.delete(onEvent);
      if (had && cur.size === 0) {
        subscribers.delete(appId);
        if (opts.isOpen()) {
          sendRaw({ type: "app_unsubscribe", appId });
        }
      }
    };
  }

  function resolvePendingRequest(msg: Record<string, unknown>): boolean {
    const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
    if (!reqId || !pendingRequests.has(reqId)) return false;
    const entry = pendingRequests.get(reqId)!;
    if (msg.hostId && msg.hostId !== entry.hostId) return false;
    pendingRequests.delete(reqId);
    clearTimeout(entry.timer);
    const errText =
      typeof msg.error === "string" && msg.error.trim()
        ? msg.error.trim()
        : msg.ok === false
          ? typeof msg.message === "string" && msg.message.trim()
            ? msg.message.trim()
            : "Action failed"
          : "";
    if (errText) {
      entry.reject(new Error(errText));
    } else {
      entry.resolve(msg);
    }
    return true;
  }

  function handleMessage(msg: Record<string, unknown>): boolean {
    const type = typeof msg.type === "string" ? msg.type : "";
    if (!type) return false;

    if (type === "app_build_stage") {
      const appId = String(msg.appId ?? msg.app_id ?? "").trim();
      if (!appId) return true;
      const stage = normalizeStageId(msg.stage);
      const label =
        typeof (msg.label ?? msg.message) === "string"
          ? String(msg.label ?? msg.message).trim()
          : undefined;
      const rawPct = msg.percent ?? msg.progress;
      const percent =
        typeof rawPct === "number" && Number.isFinite(rawPct)
          ? Math.max(0, Math.min(100, Math.round(rawPct)))
          : undefined;
      const progress: AppBuildProgress = {
        stage,
        ...(label ? { label } : {}),
        ...(percent !== undefined ? { percent } : {}),
        updatedAt: Date.now(),
      };
      const nextPhase =
        normalizePhaseValue(msg.phase) ?? (stage === "ready" ? "ready" : "building");
      const patch: Partial<AppRecord> = {
        phase: nextPhase,
        buildProgress: progress,
      };
      if (typeof msg.name === "string" && msg.name.trim()) patch.name = msg.name.trim();
      if (typeof msg.description === "string" && msg.description.trim()) {
        patch.description = msg.description.trim();
      }
      if (typeof (msg.iconSvg ?? msg.icon_svg) === "string" && String(msg.iconSvg ?? msg.icon_svg).trim()) {
        patch.iconSvg = String(msg.iconSvg ?? msg.icon_svg);
      }
      if (typeof (msg.buildHash ?? msg.build_hash) === "string" && String(msg.buildHash ?? msg.build_hash).trim()) {
        patch.buildHash = String(msg.buildHash ?? msg.build_hash).trim();
      }
      applyOptimisticPatch(appId, patch);
      return true;
    }

    if (type === "app_runtime_event") {
      const appId = String(msg.appId ?? msg.app_id ?? "").trim();
      if (!appId) return true;
      const status = normalizeRuntimeStatusValue(msg.runtimeStatus ?? msg.runtime_status ?? msg.status);
      const hasErrorField = "error" in msg || "lastError" in msg || "last_error" in msg;
      const lastError =
        typeof (msg.error ?? msg.lastError ?? msg.last_error) === "string"
          ? String(msg.error ?? msg.lastError ?? msg.last_error).trim()
          : undefined;
      const patch: Partial<AppRecord> = {};
      if (status) patch.runtimeStatus = status;
      if (lastError) {
        patch.lastError = lastError;
      } else if (hasErrorField || status === "running") {
        patch.lastError = undefined;
      }
      if (typeof (msg.pendingApproval ?? msg.pending_approval) === "boolean") {
        patch.pendingApproval = Boolean(msg.pendingApproval ?? msg.pending_approval);
      }
      if (Object.keys(patch).length > 0) {
        applyOptimisticPatch(appId, patch);
      }
      return true;
    }

    if (type === "app_event") {
      const appId = String(msg.appId ?? msg.app_id ?? "").trim();
      const eventName = String(msg.event ?? msg.name ?? "").trim();
      if (!appId || !eventName) return true;
      const set = subscribers.get(appId);
      if (set && set.size > 0) {
        const ts = typeof msg.ts === "number" && Number.isFinite(msg.ts) ? msg.ts : Date.now();
        const ev: AppRealtimeEvent = { event: eventName, payload: msg.payload ?? msg.data, ts };
        for (const fn of [...set]) {
          try {
            fn(ev);
          } catch {}
        }
      }
      return true;
    }

    if (type === "app_rpc_chunk") {
      const reqId = String(msg.reqId ?? msg.requestId ?? "").trim();
      const rpc = reqId ? pendingRpcs.get(reqId) : undefined;
      if (!rpc) return true;
      if (msg.hostId && msg.hostId !== rpc.hostId) return true;
      clearTimeout(rpc.timer);
      rpc.timer = rpc.resetTimer();
      const rawDelta = msg.delta ?? msg.chunk ?? msg.text ?? msg.data;
      const delta =
        typeof rawDelta === "string"
          ? rawDelta
          : rawDelta !== undefined
            ? JSON.stringify(rawDelta)
            : "";
      if (delta) {
        try {
          rpc.onDelta?.(delta);
        } catch {}
      }
      return true;
    }

    if (type === "app_rpc_result") {
      const reqId = String(msg.reqId ?? msg.requestId ?? "").trim();
      const rpc = reqId ? pendingRpcs.get(reqId) : undefined;
      if (!rpc) return true;
      if (msg.hostId && msg.hostId !== rpc.hostId) return true;
      pendingRpcs.delete(reqId);
      clearTimeout(rpc.timer);
      rpc.cleanupAbort?.();
      const errText =
        typeof msg.error === "string" && msg.error.trim()
          ? msg.error.trim()
          : msg.ok === false
            ? "Request failed"
            : "";
      if (errText) {
        rpc.reject(new Error(errText));
      } else {
        rpc.resolve(msg.data ?? msg.result);
      }
      return true;
    }

    if (type === "app_log_line" || type === "app_log") {
      const appId = String(msg.appId ?? msg.app_id ?? "").trim();
      const parsed = normalizeLogLine(msg.line ?? msg.log ?? msg);
      if (appId && parsed) {
        setLogsByApp((prev) => ({
          ...prev,
          [appId]: [...(prev[appId] ?? []), parsed].slice(-MAX_LOGS_PER_APP),
        }));
      }
      return true;
    }

    if (type === "app_push_notify") {
      const appId = String(msg.appId ?? msg.app_id ?? "").trim();
      const appName =
        (typeof msg.appName === "string" && msg.appName.trim()) ||
        (appId ? appById(appId)?.name : "") ||
        "App";
      const title = typeof msg.title === "string" ? msg.title.trim() : "";
      const body = typeof (msg.body ?? msg.message) === "string" ? String(msg.body ?? msg.message).trim() : "";
      const summary = [title, body].filter(Boolean).join(": ");
      if (summary) {
        const level = typeof msg.level === "string" ? msg.level.toLowerCase() : "";
        const kind: "ok" | "err" = level === "error" || level === "warn" || level === "warning" ? "err" : "ok";
        opts.toast(`${appName}: ${summary}`, kind);
      }
      return true;
    }

    if (
      type === "app_logs_result" ||
      type === "app_created" ||
      type === "app_deleted" ||
      type === "app_session_cleared" ||
      type === "app_data_reset" ||
      type === "app_rolled_back" ||
      type === "app_runtime_result" ||
      type === "app_started" ||
      type === "app_stopped" ||
      type === "app_restarted" ||
      type === "app_settings_updated" ||
      type === "app_updated" ||
      type === "app_bundle" ||
      type === "app_bundle_result" ||
      type === "app_action_result"
    ) {
      if (resolvePendingRequest(msg)) return true;
      if (type === "app_logs_result") {
        const appId = String(msg.appId ?? msg.app_id ?? "").trim();
        if (appId) {
          setLogsByApp((prev) => ({
            ...prev,
            [appId]: normalizeLogLines(msg.logs ?? msg.lines ?? msg.items),
          }));
        }
      }
      return true;
    }

    if (type === "prompt_accepted") {
      const reqId = typeof msg.requestId === "string" ? msg.requestId.trim() : "";
      const pending = reqId ? pendingPrompts.get(reqId) : undefined;
      if (!pending) return false;
      if (msg.hostId && msg.hostId !== pending.hostId) return false;
      pendingPrompts.delete(reqId);
      clearTimeout(pending.timer);
      pending.resolve();
      return true;
    }

    if (type === "goal_data") {
      const reqId = typeof msg.requestId === "string" ? msg.requestId.trim() : "";
      const pending = reqId ? pendingGoals.get(reqId) : undefined;
      if (!pending) return false;
      if (msg.hostId && msg.hostId !== pending.hostId) return false;
      pendingGoals.delete(reqId);
      clearTimeout(pending.timer);
      pending.resolve(normalizeGoalState(msg.goal));
      return true;
    }

    if (type === "error") {
      if (resolvePendingRequest(msg)) return true;
      const reqId = String(msg.reqId ?? msg.requestId ?? "").trim();
      if (reqId && pendingGoals.has(reqId)) {
        const pending = pendingGoals.get(reqId)!;
        if (!msg.hostId || msg.hostId === pending.hostId) {
          pendingGoals.delete(reqId);
          clearTimeout(pending.timer);
          const errText =
            typeof (msg.message ?? msg.error) === "string" && String(msg.message ?? msg.error).trim()
              ? String(msg.message ?? msg.error).trim()
              : "Could not start timed build";
          const err = new Error(errText) as Error & { code?: string };
          if (typeof msg.code === "string" && msg.code) err.code = msg.code;
          pending.reject(err);
          return true;
        }
      }
      if (reqId && pendingPrompts.has(reqId)) {
        const pending = pendingPrompts.get(reqId)!;
        if (!msg.hostId || msg.hostId === pending.hostId) {
          pendingPrompts.delete(reqId);
          clearTimeout(pending.timer);
          const errText =
            typeof (msg.message ?? msg.error) === "string" && String(msg.message ?? msg.error).trim()
              ? String(msg.message ?? msg.error).trim()
              : "Could not send request";
          const err = new Error(errText) as Error & { code?: string };
          if (typeof msg.code === "string" && msg.code) err.code = msg.code;
          pending.reject(err);
          return true;
        }
      }
      if (reqId && pendingRpcs.has(reqId)) {
        const rpc = pendingRpcs.get(reqId)!;
        if (!msg.hostId || msg.hostId === rpc.hostId) {
          pendingRpcs.delete(reqId);
          clearTimeout(rpc.timer);
          rpc.cleanupAbort?.();
          const errText =
            typeof (msg.message ?? msg.error) === "string" && String(msg.message ?? msg.error).trim()
              ? String(msg.message ?? msg.error).trim()
              : "Request failed";
          rpc.reject(new Error(errText));
          return true;
        }
      }
      return false;
    }

    return false;
  }

  function onDisconnected() {
    failAllPending("Connection lost. Reconnect to continue.");
    setLogsLoadingByApp({});
    setBusyApps({});
  }

  function reset() {
    failAllPending("Switched PC.");
    subscribers.clear();
    batch(() => {
      setOptimisticPatches({});
      setOptimisticCreated({});
      setOptimisticDeleted({});
      setLogsByApp({});
      setLogsLoadingByApp({});
      setBusyApps({});
    });
  }

  onCleanup(() => {
    failAllPending("Apps controller disposed.");
    subscribers.clear();
  });

  return {
    apps,
    appById,
    runningCount,
    buildingCount,
    pendingApprovalCount,
    isAppBusy,
    createApp,
    deleteApp,
    clearAppSession,
    resetAppData,
    rollbackApp,
    startApp,
    stopApp,
    restartApp,
    fetchLogs,
    logsFor,
    logsLoading,
    updateSettings,
    fetchBundle,
    markAppBuilding,
    sendAppPrompt,
    startAppGoal,
    callRpc,
    subscribeApp,
    handleMessage,
    onDisconnected,
    reset,
  };
}

export type AppsDomain = ReturnType<typeof createApps>;
