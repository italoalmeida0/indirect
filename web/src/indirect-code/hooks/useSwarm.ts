import { createMemo, createSignal, getOwner, onCleanup } from "solid-js";
import type { DaemonCommand, DaemonMessage } from "../daemon-protocol";
import type {
  SwarmBoardControl,
  SwarmBoardMessage,
  SwarmBoardMessageKind,
  SwarmChannelInfo,
  SwarmErrorKind,
  SwarmMember,
  SwarmMemberRole,
  SwarmPhase,
  SwarmPlan,
  SwarmPlanThread,
  SwarmRunState,
  SwarmScreenshotRef,
  SwarmStallAlert,
  SwarmStateSnapshot,
  SwarmTab,
  SwarmWakeMode,
  SwarmWorkspaceMode,
} from "../types";
import {
  countLiveSwarmWorkersTotal,
  countWorkingSwarmWorkers,
} from "../utils/activeChildren";
import { sharedBlobUrlCache } from "../utils/blobUrlCache";

const VALID_PHASES: ReadonlySet<SwarmPhase> = new Set(["open", "closed"]);
const VALID_ROLES: ReadonlySet<SwarmMemberRole> = new Set(["coordinator", "worker", "monitor"]);
const VALID_RUN_STATES: ReadonlySet<SwarmRunState> = new Set(["working", "waiting", "stopped", "killed"]);
const VALID_WAKE_MODES: ReadonlySet<SwarmWakeMode> = new Set(["working", "mentions", "anything"]);
const VALID_WORKSPACES: ReadonlySet<SwarmWorkspaceMode> = new Set(["inherit", "share", "branch"]);
const VALID_MSG_KINDS: ReadonlySet<SwarmBoardMessageKind> = new Set(["brief", "post", "control"]);
const VALID_ERROR_KINDS: ReadonlySet<SwarmErrorKind> = new Set(["quota", "error", ""]);

const DEFAULT_TAIL_LIMIT = 200;
const ACTION_TIMEOUT_MS = 15_000;
const BOARD_PAGE_TIMEOUT_MS = 15_000;
const SCREENSHOT_TIMEOUT_MS = 20_000;

function makeRequestId(prefix: string): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `${prefix}_${crypto.randomUUID()}`;
  }
  return `${prefix}_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
}

function toFiniteInt(v: unknown, fallback = 0): number {
  const n = Number(v);
  return Number.isFinite(n) ? Math.floor(n) : fallback;
}

function toStringArray(raw: unknown): string[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const out: string[] = [];
  for (const item of raw) {
    if (typeof item === "string" && item.trim()) out.push(item.trim());
  }
  return out;
}

function toIntArray(raw: unknown): number[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const out: number[] = [];
  for (const item of raw) {
    const n = Number(item);
    if (Number.isFinite(n) && n > 0) out.push(Math.floor(n));
  }
  return out.length > 0 ? out : undefined;
}

export function normalizeSwarmMember(raw: unknown): SwarmMember | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const name = String(r.name ?? "").trim();
  if (!name) return null;
  const conversationId = String(r.conversationId ?? r.conversation_id ?? "").trim();
  const rawRole = String(r.role ?? "worker").trim().toLowerCase();
  const role: SwarmMemberRole = VALID_ROLES.has(rawRole as SwarmMemberRole)
    ? (rawRole as SwarmMemberRole)
    : "worker";
  const addedBy = String(r.addedBy ?? r.added_by ?? "").trim() || undefined;
  const killed = Boolean(r.killed);
  const rawRunState = String(r.runState ?? r.run_state ?? (killed ? "killed" : "waiting"))
    .trim()
    .toLowerCase();
  const runState: SwarmRunState = VALID_RUN_STATES.has(rawRunState as SwarmRunState)
    ? (rawRunState as SwarmRunState)
    : killed
      ? "killed"
      : "waiting";
  const rawWake = String(r.wakeMode ?? r.wake_mode ?? (runState === "working" ? "working" : "mentions"))
    .trim()
    .toLowerCase();
  const wakeMode: SwarmWakeMode = VALID_WAKE_MODES.has(rawWake as SwarmWakeMode)
    ? (rawWake as SwarmWakeMode)
    : "mentions";
  const waitSince = Math.max(0, toFiniteInt(r.waitSince ?? r.wait_since, 0));
  const lastReadSeq = Math.max(0, toFiniteInt(r.lastReadSeq ?? r.last_read_seq, 0));
  const rawLastPostSeq = toFiniteInt(r.lastPostSeq ?? r.last_post_seq, 0);
  const lastPostSeq = rawLastPostSeq > 0 ? rawLastPostSeq : undefined;
  const lastPostTime = String(r.lastPostTime ?? r.last_post_time ?? "").trim() || undefined;
  const model = String(r.model ?? "").trim();
  const modelDisplayName = String(r.modelDisplayName ?? r.model_display_name ?? "").trim() || undefined;
  const rawWs = String(r.workspaceMode ?? r.workspace_mode ?? "inherit").trim().toLowerCase();
  const workspaceMode: SwarmWorkspaceMode = VALID_WORKSPACES.has(rawWs as SwarmWorkspaceMode)
    ? (rawWs as SwarmWorkspaceMode)
    : "inherit";
  const workspacePath = String(r.workspacePath ?? r.workspace_path ?? "").trim() || undefined;
  const baseRevision = String(r.baseRevision ?? r.base_revision ?? "").trim() || undefined;
  const channels = toStringArray(r.channels);
  const rawBgCount = toFiniteInt(r.activeBgCount ?? r.active_bg_count, 0);
  const activeBgCount = rawBgCount > 0 ? rawBgCount : undefined;
  const activeBgLabel = String(r.activeBgLabel ?? r.active_bg_label ?? "").trim() || undefined;
  const lastError = String(r.lastError ?? r.last_error ?? "").trim() || undefined;
  const rawErrKind = String(r.lastErrorKind ?? r.last_error_kind ?? "").trim().toLowerCase();
  const lastErrorKind: SwarmErrorKind | undefined = VALID_ERROR_KINDS.has(rawErrKind as SwarmErrorKind)
    ? (rawErrKind as SwarmErrorKind)
    : lastError
      ? "error"
      : undefined;
  const rawPending = r.hasPendingApproval ?? r.has_pending_approval;
  const hasPendingApproval = typeof rawPending === "boolean" ? rawPending : undefined;
  const createdAt = Math.max(0, toFiniteInt(r.createdAt ?? r.created_at, 0));

  return {
    name,
    conversationId,
    role,
    ...(addedBy ? { addedBy } : {}),
    runState,
    wakeMode,
    waitSince,
    lastReadSeq,
    ...(lastPostSeq !== undefined ? { lastPostSeq } : {}),
    ...(lastPostTime ? { lastPostTime } : {}),
    model,
    ...(modelDisplayName ? { modelDisplayName } : {}),
    workspaceMode,
    ...(workspacePath ? { workspacePath } : {}),
    ...(baseRevision ? { baseRevision } : {}),
    ...(channels ? { channels } : {}),
    ...(activeBgCount !== undefined ? { activeBgCount } : {}),
    ...(activeBgLabel ? { activeBgLabel } : {}),
    ...(lastError ? { lastError } : {}),
    ...(lastErrorKind !== undefined ? { lastErrorKind } : {}),
    ...(hasPendingApproval !== undefined ? { hasPendingApproval } : {}),
    killed,
    createdAt,
  };
}

function toControlMapOrString(raw: unknown): Record<string, string[]> | string | undefined {
  if (typeof raw === "string") return raw;
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return undefined;
  const out: Record<string, string[]> = {};
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    const key = k.trim();
    if (!key) continue;
    const list = toStringArray(v);
    if (list) out[key] = list;
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

export function normalizeSwarmBoardMessage(raw: unknown): SwarmBoardMessage | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const seq = toFiniteInt(r.seq, 0);
  if (seq <= 0) return null;
  const agent = String(r.agent ?? "").trim() || "unknown";
  const text = typeof r.text === "string" ? r.text : "";
  const time = String(r.time ?? "").trim();
  const requestId = String(r.requestId ?? r.request_id ?? "").trim() || undefined;
  const rawKind = String(r.kind ?? "").trim().toLowerCase();
  const kind: SwarmBoardMessageKind | undefined = VALID_MSG_KINDS.has(rawKind as SwarmBoardMessageKind)
    ? (rawKind as SwarmBoardMessageKind)
    : undefined;
  const channel = String(r.channel ?? "").trim() || undefined;
  let control: SwarmBoardControl | undefined;
  if (r.control && typeof r.control === "object") {
    const c = r.control as Record<string, unknown>;
    const op = String(c.op ?? "").trim();
    const ch = String(c.channel ?? channel ?? "").trim();
    if (op || ch) {
      const prev = toControlMapOrString(c.prev);
      const next = toControlMapOrString(c.next);
      control = {
        op,
        channel: ch,
        ...(typeof c.topic === "string" ? { topic: c.topic } : {}),
        ...(Array.isArray(c.members) ? { members: toStringArray(c.members) } : {}),
        ...(prev !== undefined ? { prev } : {}),
        ...(next !== undefined ? { next } : {}),
      };
    }
  }
  const refs = toIntArray(r.refs);

  return {
    seq,
    agent,
    text,
    time,
    ...(requestId ? { requestId } : {}),
    ...(kind ? { kind } : {}),
    ...(channel ? { channel } : {}),
    ...(control ? { control } : {}),
    ...(refs ? { refs } : {}),
  };
}

export function normalizeSwarmChannel(raw: unknown): SwarmChannelInfo | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const name = String(r.name ?? "").trim();
  if (!name) return null;
  const topic = String(r.topic ?? "").trim() || undefined;
  const createdBy = String(r.createdBy ?? r.created_by ?? "").trim();
  const createdSeq = Math.max(0, toFiniteInt(r.createdSeq ?? r.created_seq, 0));
  const rawArchived = toFiniteInt(r.archivedSeq ?? r.archived_seq, 0);
  const archivedSeq = rawArchived > 0 ? rawArchived : undefined;
  const members = toStringArray(r.members) ?? [];
  return {
    name,
    ...(topic ? { topic } : {}),
    createdBy,
    createdSeq,
    ...(archivedSeq !== undefined ? { archivedSeq } : {}),
    members,
  };
}

export function normalizeSwarmPlan(raw: unknown): SwarmPlan | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  let goal: SwarmPlan["goal"];
  if (r.goal && typeof r.goal === "object") {
    const g = r.goal as Record<string, unknown>;
    const title = String(g.title ?? "").trim();
    const line = String(g.line ?? "").trim() || undefined;
    if (title || line) {
      goal = { title: title || line || "", ...(line ? { line } : {}) };
    }
  }
  let tasks: Record<string, string> | undefined;
  if (r.tasks && typeof r.tasks === "object" && !Array.isArray(r.tasks)) {
    const out: Record<string, string> = {};
    for (const [k, v] of Object.entries(r.tasks as Record<string, unknown>)) {
      if (typeof v === "string" && k.trim()) out[k.trim()] = v;
    }
    if (Object.keys(out).length > 0) tasks = out;
  }
  let threads: SwarmPlanThread[] | undefined;
  if (Array.isArray(r.threads)) {
    const out: SwarmPlanThread[] = [];
    for (let i = 0; i < r.threads.length; i++) {
      const item = r.threads[i];
      if (!item || typeof item !== "object") continue;
      const t = item as Record<string, unknown>;
      const id = String(t.id ?? `thread-${i + 1}`).trim();
      const title = String(t.title ?? id).trim();
      const tGoal = String(t.goal ?? "").trim() || undefined;
      const tTasks = toStringArray(t.tasks) ?? [];
      out.push({ id, title, ...(tGoal ? { goal: tGoal } : {}), tasks: tTasks });
    }
    if (out.length > 0) threads = out;
  }
  if (!goal && !tasks && !threads) return null;
  return {
    ...(goal ? { goal } : {}),
    ...(tasks ? { tasks } : {}),
    ...(threads ? { threads } : {}),
  };
}

export function normalizeSwarmScreenshotRef(raw: unknown): SwarmScreenshotRef | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const path = String(r.path ?? "").trim();
  if (!path) return null;
  const seq = Math.max(0, toFiniteInt(r.seq, 0));
  const id = String(r.id ?? `${seq}:${path}`).trim();
  const agent = String(r.agent ?? "").trim() || "worker";
  const caption = String(r.caption ?? "").trim();
  const time = String(r.time ?? "").trim();
  return { id, seq, agent, path, caption, time };
}

export function normalizeSwarmStallAlert(raw: unknown): SwarmStallAlert | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const seq = Math.max(0, toFiniteInt(r.seq, 0));
  const text = String(r.text ?? "").trim();
  if (!seq && !text) return null;
  const agent = String(r.agent ?? "monitor").trim();
  const target = String(r.target ?? "coordinator").trim();
  const time = String(r.time ?? "").trim();
  const resolved = typeof r.resolved === "boolean" ? r.resolved : undefined;
  return { seq, agent, target, text, time, ...(resolved !== undefined ? { resolved } : {}) };
}

export function mergeBoardMessages(
  existing: readonly SwarmBoardMessage[],
  incoming: readonly SwarmBoardMessage[],
): SwarmBoardMessage[] {
  if (incoming.length === 0) return [...existing];
  const bySeq = new Map<number, SwarmBoardMessage>();
  for (const m of existing) bySeq.set(m.seq, m);
  for (const m of incoming) bySeq.set(m.seq, m);
  return Array.from(bySeq.values()).sort((a, b) => a.seq - b.seq);
}

export function mergeScreenshots(
  existing: readonly SwarmScreenshotRef[] | undefined,
  incoming: readonly SwarmScreenshotRef[] | undefined,
): SwarmScreenshotRef[] {
  const byKey = new Map<string, SwarmScreenshotRef>();
  for (const s of existing ?? []) {
    byKey.set(s.id || `${s.seq}:${s.path}`, s);
  }
  for (const s of incoming ?? []) {
    byKey.set(s.id || `${s.seq}:${s.path}`, s);
  }
  return Array.from(byKey.values()).sort((a, b) => a.seq - b.seq);
}

export function normalizeSwarmSnapshot(
  raw: unknown,
  fallbackSessionId = "",
): SwarmStateSnapshot | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const swarmId = String(r.swarmId ?? r.swarm_id ?? "").trim();
  const coordinatorSessionId = String(
    r.coordinatorSessionId ?? r.coordinator_session_id ?? fallbackSessionId ?? "",
  ).trim();
  if (!swarmId && !coordinatorSessionId) return null;
  const title = String(r.title ?? "").trim() || "Swarm";
  const rawPhase = String(r.phase ?? "open").trim().toLowerCase();
  const phase: SwarmPhase = VALID_PHASES.has(rawPhase as SwarmPhase)
    ? (rawPhase as SwarmPhase)
    : "open";
  const members: SwarmMember[] = Array.isArray(r.members)
    ? r.members.map(normalizeSwarmMember).filter((m): m is SwarmMember => m !== null)
    : [];
  const messages: SwarmBoardMessage[] = Array.isArray(r.messages)
    ? mergeBoardMessages(
        [],
        r.messages.map(normalizeSwarmBoardMessage).filter((m): m is SwarmBoardMessage => m !== null),
      )
    : [];
  const pinnedMessages = Array.isArray(r.pinnedMessages ?? r.pinned_messages)
    ? ((r.pinnedMessages ?? r.pinned_messages) as unknown[])
        .map(normalizeSwarmBoardMessage)
        .filter((m): m is SwarmBoardMessage => m !== null)
    : undefined;
  const channels = Array.isArray(r.channels)
    ? r.channels.map(normalizeSwarmChannel).filter((c): c is SwarmChannelInfo => c !== null)
    : undefined;
  const plan = normalizeSwarmPlan(r.plan);
  const screenshots = Array.isArray(r.screenshots)
    ? mergeScreenshots(
        [],
        r.screenshots.map(normalizeSwarmScreenshotRef).filter((s): s is SwarmScreenshotRef => s !== null),
      )
    : undefined;
  const stallBanner = normalizeSwarmStallAlert(r.stallBanner ?? r.stall_banner);
  const replyAsk = String(r.replyAsk ?? r.reply_ask ?? "").trim() || undefined;
  const maxMsgSeq = messages.length > 0 ? messages[messages.length - 1]!.seq : 0;
  const minMsgSeq = messages.length > 0 ? messages[0]!.seq : 1;
  const headSeq = Math.max(0, toFiniteInt(r.headSeq ?? r.head_seq, maxMsgSeq), maxMsgSeq);
  const rawTailFrom = toFiniteInt(r.tailFromSeq ?? r.tail_from_seq, minMsgSeq);
  const tailFromSeq = messages.length === 0 ? 1 : Math.max(1, rawTailFrom || minMsgSeq);
  const totalMessages = Math.max(
    messages.length,
    toFiniteInt(r.totalMessages ?? r.total_messages, headSeq),
  );
  const createdAt = Math.max(0, toFiniteInt(r.createdAt ?? r.created_at, 0));
  const updatedAt = Math.max(createdAt, toFiniteInt(r.updatedAt ?? r.updated_at, createdAt));

  return {
    swarmId: swarmId || `swarm-${coordinatorSessionId}`,
    coordinatorSessionId: coordinatorSessionId || fallbackSessionId,
    title,
    phase,
    headSeq,
    tailFromSeq,
    totalMessages,
    members,
    messages,
    ...(pinnedMessages && pinnedMessages.length > 0 ? { pinnedMessages } : {}),
    ...(channels && channels.length > 0 ? { channels } : {}),
    plan,
    ...(screenshots && screenshots.length > 0 ? { screenshots } : {}),
    stallBanner,
    ...(replyAsk ? { replyAsk } : {}),
    createdAt,
    updatedAt,
  };
}

export function swarmScreenshotCacheKey(sessionId: string, path: string): string {
  return `swarm-shot:${sessionId}:${path}`;
}

export interface SwarmBlobCacheAdapter {
  get: (key: string, sessionId?: string) => string | undefined;
  peek: (key: string) => string | undefined;
  putBase64: (key: string, base64: string, mediaType?: string, sessionId?: string) => string;
  evictSession: (sessionId: string) => number;
}

export function createSwarm(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getSessionId: () => string;
  toast: (msg: string, kind?: "ok" | "err") => void;
  onInspectMemberSession?: (conversationId: string) => void;
  onCloseMemberSession?: () => void;
  onPruneMemberApprovals?: (ownerSid: string, childIds: string[]) => void;
  onClearSwarmApprovals?: (ownerSid: string) => void;
  blobCache?: SwarmBlobCacheAdapter;
}) {
  const blobCache: SwarmBlobCacheAdapter = opts.blobCache ?? sharedBlobUrlCache;

  const [bySession, setBySession] = createSignal<Record<string, SwarmStateSnapshot>>({});
  const [loadingBySession, setLoadingBySession] = createSignal<Record<string, boolean>>({});
  const [loadingPage, setLoadingPage] = createSignal(false);
  const [loadingReplayHistory, setLoadingReplayHistory] = createSignal(false);

  // Panel UI state
  const [paneOpen, setPaneOpen] = createSignal(false);
  const [paneExpanded, setPaneExpanded] = createSignal(false);
  const [activeTab, setActiveTabSignal] = createSignal<SwarmTab>("overview");
  const [lastSeenSeqBySession, setLastSeenSeqBySession] = createSignal<Record<string, number>>({});
  const [unreadDividerSeq, setUnreadDividerSeq] = createSignal<number | null>(null);
  const [highlightedSeq, setHighlightedSeq] = createSignal<number | null>(null);
  const [inspectedMemberName, setInspectedMemberName] = createSignal<string | null>(null);
  const [lightboxIndex, setLightboxIndex] = createSignal<number | null>(null);
  const [modelSwitcherMember, setModelSwitcherMember] = createSignal<string | null>(null);

  // Screenshot fetch tracking (reactive maps)
  const [shotLoading, setShotLoading] = createSignal<Record<string, boolean>>({});
  const [shotErrors, setShotErrors] = createSignal<Record<string, string>>({});
  const [shotFallbackUrls, setShotFallbackUrls] = createSignal<Record<string, string>>({});

  const pendingActions = new Map<
    string,
    { resolve: (ok: boolean) => void; timer: ReturnType<typeof setTimeout> }
  >();
  const pendingPages = new Map<
    string,
    {
      resolve: (res: { ok: boolean; hasMore: boolean; earliestSeq: number }) => void;
      timer: ReturnType<typeof setTimeout>;
    }
  >();
  const inFlightShots = new Map<
    string,
    { requestId: string; sessionId: string; path: string; timer: ReturnType<typeof setTimeout> }
  >();
  const gapRecoveryInFlight = new Set<string>();
  let highlightClearTimer: ReturnType<typeof setTimeout> | undefined;

  function clearAllPending() {
    for (const [, entry] of pendingActions) {
      clearTimeout(entry.timer);
      entry.resolve(false);
    }
    pendingActions.clear();
    for (const [, entry] of pendingPages) {
      clearTimeout(entry.timer);
      entry.resolve({ ok: false, hasMore: false, earliestSeq: 1 });
    }
    pendingPages.clear();
    for (const [, entry] of inFlightShots) {
      clearTimeout(entry.timer);
    }
    inFlightShots.clear();
    gapRecoveryInFlight.clear();
    if (highlightClearTimer) {
      clearTimeout(highlightClearTimer);
      highlightClearTimer = undefined;
    }
  }

  if (getOwner()) {
    onCleanup(clearAllPending);
  }

  const activeSwarm = createMemo<SwarmStateSnapshot | null>(() => {
    const sid = opts.getSessionId();
    return sid ? (bySession()[sid] ?? null) : null;
  });

  function swarmOf(sessionId: string): SwarmStateSnapshot | null {
    return sessionId ? (bySession()[sessionId] ?? null) : null;
  }

  const lastSeenSeq = createMemo(() => {
    const sid = opts.getSessionId();
    if (!sid) return 0;
    const saved = lastSeenSeqBySession()[sid];
    if (typeof saved === "number") return saved;
    return activeSwarm()?.headSeq ?? 0;
  });

  const unreadCount = createMemo(() => {
    const sw = activeSwarm();
    if (!sw) return 0;
    const seen = lastSeenSeq();
    return Math.max(0, sw.headSeq - seen);
  });

  const workingCount = createMemo(() => countWorkingSwarmWorkers(activeSwarm()));

  const totalMemberCount = createMemo(() => countLiveSwarmWorkersTotal(activeSwarm()));

  const memberTabCount = createMemo(() => {
    const sw = activeSwarm();
    if (!sw) return 0;
    return sw.members.filter((m) => m.role !== "monitor").length;
  });

  const isStalled = createMemo(() => {
    const sw = activeSwarm();
    return Boolean(sw && sw.phase === "open" && sw.stallBanner && !sw.stallBanner.resolved);
  });

  const inspectedMember = createMemo<SwarmMember | null>(() => {
    const name = inspectedMemberName();
    const sw = activeSwarm();
    if (!name || !sw) return null;
    return sw.members.find((m) => m.name === name) ?? null;
  });

  function markBoardSeen(seq?: number, sessionId = opts.getSessionId()) {
    if (!sessionId) return;
    const sw = bySession()[sessionId];
    const target = seq ?? sw?.headSeq ?? 0;
    if (target <= 0) return;
    setLastSeenSeqBySession((prev) => {
      if ((prev[sessionId] ?? 0) >= target) return prev;
      return { ...prev, [sessionId]: target };
    });
  }

  function setActiveTab(next: SwarmTab) {
    const prev = activeTab();
    if (next === "board") {
      const sw = activeSwarm();
      if (sw) {
        const seen = lastSeenSeq();
        setUnreadDividerSeq(seen > 0 && seen < sw.headSeq ? seen : null);
        markBoardSeen(sw.headSeq, sw.coordinatorSessionId);
      }
    } else if (prev === "board") {
      setUnreadDividerSeq(null);
    }
    setActiveTabSignal(next);
  }

  function openPane(tab?: SwarmTab, options?: { keepInspector?: boolean }) {
    if (!options?.keepInspector && inspectedMemberName() !== null) {
      closeMemberInspector();
    }
    if (tab) {
      setActiveTab(tab);
    } else if (activeTab() === "board") {
      const sw = activeSwarm();
      if (sw) {
        const seen = lastSeenSeq();
        setUnreadDividerSeq(seen > 0 && seen < sw.headSeq ? seen : null);
        markBoardSeen(sw.headSeq, sw.coordinatorSessionId);
      }
    }
    setPaneOpen(true);
  }

  function closePane() {
    if (inspectedMemberName() !== null) {
      closeMemberInspector();
    }
    setLightboxIndex(null);
    setModelSwitcherMember(null);
    setUnreadDividerSeq(null);
    setPaneOpen(false);
  }

  function togglePane() {
    if (paneOpen()) closePane();
    else openPane();
  }

  function togglePaneExpanded() {
    setPaneExpanded((prev) => !prev);
  }

  function inspectMember(name: string) {
    const sw = activeSwarm();
    if (!sw) return;
    const target = sw.members.find((m) => m.name === name);
    if (!target) return;
    setModelSwitcherMember(null);
    setInspectedMemberName(target.name);
    setPaneOpen(true);
    if (target.conversationId) {
      opts.onInspectMemberSession?.(target.conversationId);
    }
  }

  function inspectMemberBySessionId(conversationId: string): boolean {
    const sw = activeSwarm();
    if (!sw || !conversationId) return false;
    const target = sw.members.find((m) => m.conversationId === conversationId);
    if (!target) return false;
    inspectMember(target.name);
    return true;
  }

  function closeMemberInspector() {
    if (inspectedMemberName() === null) return;
    setInspectedMemberName(null);
    opts.onCloseMemberSession?.();
  }

  function openLightbox(index: number) {
    const shots = activeSwarm()?.screenshots ?? [];
    if (shots.length === 0) return;
    const clamped = Math.max(0, Math.min(shots.length - 1, Math.floor(index)));
    setLightboxIndex(clamped);
    const shot = shots[clamped];
    if (shot) ensureScreenshot(shot.path);
  }

  function closeLightbox() {
    setLightboxIndex(null);
  }

  function flashHighlightSeq(seq: number) {
    setHighlightedSeq(seq);
    if (highlightClearTimer) clearTimeout(highlightClearTimer);
    highlightClearTimer = setTimeout(() => {
      setHighlightedSeq((cur) => (cur === seq ? null : cur));
    }, 3200);
  }

  function fetchSwarm(sessionId = opts.getSessionId(), tail = DEFAULT_TAIL_LIMIT) {
    const sid = (sessionId || "").trim();
    if (!sid || !opts.isOpen()) return;
    setLoadingBySession((prev) => ({ ...prev, [sid]: true }));
    opts.send({
      type: "get_swarm",
      sessionId: sid,
      tail,
      requestId: makeRequestId("swarm_get"),
    });
  }

  function requestBoardPage(params: {
    sessionId: string;
    beforeSeq?: number;
    since?: number;
    fromSeq?: number;
    limit?: number;
  }): Promise<{ ok: boolean; hasMore: boolean; earliestSeq: number }> {
    if (!params.sessionId || !opts.isOpen()) {
      return Promise.resolve({ ok: false, hasMore: false, earliestSeq: 1 });
    }
    const requestId = makeRequestId("swarm_board");
    setLoadingPage(true);
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        pendingPages.delete(requestId);
        if (pendingPages.size === 0) setLoadingPage(false);
        resolve({ ok: false, hasMore: false, earliestSeq: 1 });
      }, BOARD_PAGE_TIMEOUT_MS);
      pendingPages.set(requestId, { resolve, timer });
      opts.send({
        type: "get_swarm_board",
        sessionId: params.sessionId,
        ...(params.beforeSeq !== undefined ? { beforeSeq: params.beforeSeq } : {}),
        ...(params.since !== undefined ? { since: params.since } : {}),
        ...(params.fromSeq !== undefined ? { fromSeq: params.fromSeq } : {}),
        limit: params.limit ?? DEFAULT_TAIL_LIMIT,
        requestId,
      });
    });
  }

  async function loadEarlierMessages(limit = DEFAULT_TAIL_LIMIT): Promise<boolean> {
    const sw = activeSwarm();
    if (!sw) return false;
    const earliest = sw.messages.length > 0 ? Math.min(sw.tailFromSeq, sw.messages[0]!.seq) : sw.tailFromSeq;
    if (earliest <= 1) return false;
    const res = await requestBoardPage({
      sessionId: sw.coordinatorSessionId,
      beforeSeq: earliest,
      limit,
    });
    return res.ok;
  }

  async function loadAllMessagesForReplay(): Promise<boolean> {
    const sw = activeSwarm();
    if (!sw) return false;
    if (sw.tailFromSeq <= 1) return true;
    if (loadingReplayHistory()) return false;
    setLoadingReplayHistory(true);
    try {
      let guard = 0;
      while (guard < 25) {
        guard++;
        const cur = bySession()[sw.coordinatorSessionId];
        if (!cur || cur.tailFromSeq <= 1) return true;
        const earliest = cur.messages.length > 0 ? Math.min(cur.tailFromSeq, cur.messages[0]!.seq) : cur.tailFromSeq;
        if (earliest <= 1) return true;
        const res = await requestBoardPage({
          sessionId: sw.coordinatorSessionId,
          beforeSeq: earliest,
          limit: DEFAULT_TAIL_LIMIT,
        });
        if (!res.ok || !res.hasMore || res.earliestSeq <= 1) return res.ok;
      }
      return true;
    } finally {
      setLoadingReplayHistory(false);
    }
  }

  async function jumpToSeq(seq: number): Promise<boolean> {
    const sw = activeSwarm();
    if (!sw || !Number.isFinite(seq) || seq <= 0) return false;
    const targetSeq = Math.floor(seq);
    if (sw.messages.some((m) => m.seq === targetSeq)) {
      flashHighlightSeq(targetSeq);
      return true;
    }
    const res = await requestBoardPage({
      sessionId: sw.coordinatorSessionId,
      fromSeq: Math.max(1, targetSeq - 20),
      limit: DEFAULT_TAIL_LIMIT,
    });
    if (res.ok) {
      flashHighlightSeq(targetSeq);
    }
    return res.ok;
  }

  async function openAtSeq(seq?: number): Promise<boolean> {
    openPane("board");
    if (seq !== undefined && Number.isFinite(seq) && seq > 0) {
      return jumpToSeq(seq);
    }
    return true;
  }

  function screenshotUrl(path: string, sessionId = opts.getSessionId()): string | undefined {
    const sid = (sessionId || "").trim();
    if (!sid || !path) return undefined;
    const key = swarmScreenshotCacheKey(sid, path);
    return blobCache.get(key, sid) ?? shotFallbackUrls()[key];
  }

  function screenshotLoading(path: string, sessionId = opts.getSessionId()): boolean {
    const sid = (sessionId || "").trim();
    if (!sid || !path) return false;
    return Boolean(shotLoading()[swarmScreenshotCacheKey(sid, path)]);
  }

  function screenshotError(path: string, sessionId = opts.getSessionId()): string {
    const sid = (sessionId || "").trim();
    if (!sid || !path) return "";
    return shotErrors()[swarmScreenshotCacheKey(sid, path)] || "";
  }

  function ensureScreenshot(path: string, sessionId = opts.getSessionId()): string | undefined {
    const sid = (sessionId || "").trim();
    if (!sid || !path) return undefined;
    const key = swarmScreenshotCacheKey(sid, path);
    const cached = blobCache.get(key, sid) ?? shotFallbackUrls()[key];
    if (cached) return cached;
    if (inFlightShots.has(key) || !opts.isOpen()) return undefined;
    if (shotErrors()[key]) return undefined;

    const requestId = makeRequestId("swarm_shot");
    const timer = setTimeout(() => {
      const cur = inFlightShots.get(key);
      if (cur?.requestId === requestId) {
        inFlightShots.delete(key);
        setShotLoading((prev) => {
          const copy = { ...prev };
          delete copy[key];
          return copy;
        });
        setShotErrors((prev) => ({ ...prev, [key]: "Screenshot request timed out" }));
      }
    }, SCREENSHOT_TIMEOUT_MS);

    inFlightShots.set(key, { requestId, sessionId: sid, path, timer });
    setShotLoading((prev) => ({ ...prev, [key]: true }));
    opts.send({
      type: "get_swarm_screenshot",
      sessionId: sid,
      path,
      requestId,
    });
    return undefined;
  }

  function retryScreenshot(path: string, sessionId = opts.getSessionId()) {
    const sid = (sessionId || "").trim();
    if (!sid || !path) return;
    const key = swarmScreenshotCacheKey(sid, path);
    setShotErrors((prev) => {
      if (!(key in prev)) return prev;
      const copy = { ...prev };
      delete copy[key];
      return copy;
    });
    ensureScreenshot(path, sid);
  }

  function sendSwarmAction(
    makeCommand: (sessionId: string, requestId: string) => DaemonCommand,
    prefix: string,
  ): Promise<boolean> {
    const sid = opts.getSessionId();
    if (!sid || !opts.isOpen()) {
      opts.toast("Host is offline", "err");
      return Promise.resolve(false);
    }
    const requestId = makeRequestId(prefix);
    return new Promise((resolve) => {
      const timer = setTimeout(() => {
        pendingActions.delete(requestId);
        resolve(false);
      }, ACTION_TIMEOUT_MS);
      pendingActions.set(requestId, { resolve, timer });
      opts.send(makeCommand(sid, requestId));
    });
  }

  function killMember(name: string): Promise<boolean> {
    const clean = name.trim();
    if (!clean) return Promise.resolve(false);
    return sendSwarmAction(
      (sessionId, requestId) => ({
        type: "swarm_kill_member",
        sessionId,
        name: clean,
        requestId,
      }),
      "swarm_kill",
    );
  }

  function switchModel(name: string, model: string): Promise<boolean> {
    const cleanName = name.trim();
    const cleanModel = model.trim();
    if (!cleanName || !cleanModel) return Promise.resolve(false);
    return sendSwarmAction(
      (sessionId, requestId) => ({
        type: "swarm_switch_model",
        sessionId,
        name: cleanName,
        model: cleanModel,
        requestId,
      }),
      "swarm_model",
    );
  }

  function steerMember(name: string, message: string): Promise<boolean> {
    const cleanName = name.trim();
    const cleanMsg = message.trim();
    if (!cleanName || !cleanMsg) return Promise.resolve(false);
    return sendSwarmAction(
      (sessionId, requestId) => ({
        type: "swarm_steer_member",
        sessionId,
        name: cleanName,
        message: cleanMsg,
        requestId,
      }),
      "swarm_steer",
    );
  }

  function nudgeCoordinator(text?: string): Promise<boolean> {
    const cleanText = text?.trim() || undefined;
    return sendSwarmAction(
      (sessionId, requestId) => ({
        type: "swarm_nudge_coordinator",
        sessionId,
        ...(cleanText ? { text: cleanText } : {}),
        requestId,
      }),
      "swarm_nudge",
    );
  }

  function isKnownSwarmWorkerSession(sessionId: string): boolean {
    if (!sessionId) return false;
    for (const sw of Object.values(bySession())) {
      if (sw.members.some((m) => m.role !== "coordinator" && m.conversationId === sessionId)) {
        return true;
      }
    }
    return false;
  }

  function noteMemberApprovalResolved(childSessionId: string) {
    if (!childSessionId) return;
    setBySession((prev) => {
      let changed = false;
      const next: typeof prev = {};
      for (const [sid, sw] of Object.entries(prev)) {
        let swChanged = false;
        const members = sw.members.map((m) => {
          if (m.conversationId === childSessionId && m.hasPendingApproval) {
            swChanged = true;
            changed = true;
            return { ...m, hasPendingApproval: false };
          }
          return m;
        });
        next[sid] = swChanged ? { ...sw, members } : sw;
      }
      return changed ? next : prev;
    });
  }

  function handleMessage(msg: DaemonMessage): boolean {
    if (!msg || typeof msg !== "object" || !("type" in msg)) return false;

    switch (msg.type) {
      case "swarm_state": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        if (!sid) return true;
        setLoadingBySession((prev) => {
          if (!(sid in prev)) return prev;
          const copy = { ...prev };
          delete copy[sid];
          return copy;
        });
        if (!msg.swarm) {
          setBySession((prev) => {
            if (!(sid in prev)) return prev;
            const copy = { ...prev };
            delete copy[sid];
            return copy;
          });
          opts.onClearSwarmApprovals?.(sid);
          if (sid === opts.getSessionId()) {
            closePane();
          }
          return true;
        }
        const snap = normalizeSwarmSnapshot(msg.swarm, sid);
        if (!snap) return true;
        const ownerSid = snap.coordinatorSessionId || sid;
        const staleMemberIds = snap.members
          .filter((m) => m.conversationId && (!m.hasPendingApproval || m.killed))
          .map((m) => m.conversationId);
        if (staleMemberIds.length > 0) {
          opts.onPruneMemberApprovals?.(ownerSid, staleMemberIds);
        }
        setBySession((prev) => {
          const existing = prev[ownerSid];
          // Preserve earlier loaded pages if this is a reconnect refresh on the same swarmId
          if (existing && existing.swarmId === snap.swarmId && existing.messages.length > 0) {
            const mergedMsgs = mergeBoardMessages(existing.messages, snap.messages);
            const mergedTail = Math.min(existing.tailFromSeq, snap.tailFromSeq);
            return {
              ...prev,
              [ownerSid]: {
                ...snap,
                messages: mergedMsgs,
                tailFromSeq: mergedTail,
                headSeq: Math.max(snap.headSeq, mergedMsgs[mergedMsgs.length - 1]?.seq ?? 0),
                screenshots: mergeScreenshots(existing.screenshots, snap.screenshots),
              },
            };
          }
          return { ...prev, [ownerSid]: snap };
        });
        setLastSeenSeqBySession((prev) => {
          if (ownerSid in prev) return prev;
          return { ...prev, [ownerSid]: snap.headSeq };
        });
        return true;
      }

      case "swarm_board_message": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        const incoming = normalizeSwarmBoardMessage(msg.message);
        if (!sid || !incoming) return true;
        const newShots = Array.isArray(msg.screenshots)
          ? msg.screenshots
              .map(normalizeSwarmScreenshotRef)
              .filter((s): s is SwarmScreenshotRef => s !== null)
          : [];

        let gapSince = 0;
        let knownSwarm = false;
        setBySession((prev) => {
          const cur = prev[sid];
          if (!cur) return prev;
          knownSwarm = true;
          const prevHead = cur.headSeq;
          if (prevHead > 0 && incoming.seq > prevHead + 1) {
            gapSince = prevHead;
          }
          const merged = mergeBoardMessages(cur.messages, [incoming]);
          const nextHead = Math.max(cur.headSeq, incoming.seq, toFiniteInt(msg.headSeq, 0));
          const nextTail = cur.messages.length === 0 ? incoming.seq : Math.min(cur.tailFromSeq, incoming.seq);
          const nextTotal = Math.max(cur.totalMessages, merged.length, nextHead);
          const nextShots = newShots.length > 0 ? mergeScreenshots(cur.screenshots, newShots) : cur.screenshots;
          return {
            ...prev,
            [sid]: {
              ...cur,
              messages: merged,
              headSeq: nextHead,
              tailFromSeq: nextTail,
              totalMessages: nextTotal,
              ...(nextShots && nextShots.length > 0 ? { screenshots: nextShots } : {}),
              updatedAt: Date.now(),
            },
          };
        });

        if (!knownSwarm) {
          fetchSwarm(sid);
          return true;
        }

        if (gapSince > 0) {
          const gapKey = `${sid}:${gapSince}`;
          if (!gapRecoveryInFlight.has(gapKey)) {
            gapRecoveryInFlight.add(gapKey);
            void requestBoardPage({ sessionId: sid, since: gapSince, limit: DEFAULT_TAIL_LIMIT }).finally(() => {
              gapRecoveryInFlight.delete(gapKey);
            });
          }
        }
        return true;
      }

      case "swarm_board_page": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        const pageMsgs = Array.isArray(msg.messages)
          ? msg.messages
              .map(normalizeSwarmBoardMessage)
              .filter((m): m is SwarmBoardMessage => m !== null)
          : [];
        const hasMore = Boolean(msg.hasMore);
        const reportedEarliest = toFiniteInt(msg.earliestSeq, 0);
        const reportedHead = toFiniteInt(msg.headSeq, 0);
        if (sid) {
          setBySession((prev) => {
            const cur = prev[sid];
            if (!cur) return prev;
            const merged = mergeBoardMessages(cur.messages, pageMsgs);
            const minLoaded = merged.length > 0 ? merged[0]!.seq : 1;
            const nextTail = !hasMore
              ? 1
              : Math.min(
                  cur.tailFromSeq,
                  reportedEarliest > 0 ? reportedEarliest : minLoaded,
                  minLoaded,
                );
            const nextHead = Math.max(
              cur.headSeq,
              reportedHead,
              merged.length > 0 ? merged[merged.length - 1]!.seq : 0,
            );
            return {
              ...prev,
              [sid]: {
                ...cur,
                messages: merged,
                tailFromSeq: Math.max(1, nextTail),
                headSeq: nextHead,
                totalMessages: Math.max(cur.totalMessages, merged.length, nextHead),
              },
            };
          });
        }
        const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
        const pending = reqId ? pendingPages.get(reqId) : undefined;
        if (pending) {
          clearTimeout(pending.timer);
          pendingPages.delete(reqId);
          pending.resolve({
            ok: true,
            hasMore,
            earliestSeq: reportedEarliest > 0 ? reportedEarliest : (pageMsgs[0]?.seq ?? 1),
          });
        }
        if (pendingPages.size === 0) setLoadingPage(false);
        return true;
      }

      case "swarm_roster_update": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        if (!sid) return true;
        const members = Array.isArray(msg.members)
          ? msg.members.map(normalizeSwarmMember).filter((m): m is SwarmMember => m !== null)
          : undefined;
        const channels = Array.isArray(msg.channels)
          ? msg.channels.map(normalizeSwarmChannel).filter((c): c is SwarmChannelInfo => c !== null)
          : undefined;
        const rawPhase = typeof msg.phase === "string" ? msg.phase.trim().toLowerCase() : "";
        const phase: SwarmPhase | undefined = VALID_PHASES.has(rawPhase as SwarmPhase)
          ? (rawPhase as SwarmPhase)
          : undefined;
        let found = false;
        let prunedOwnerSid = sid;
        const prunedMemberIds: string[] = [];
        setBySession((prev) => {
          const cur = prev[sid];
          if (!cur) return prev;
          found = true;
          prunedOwnerSid = cur.coordinatorSessionId || sid;
          if (members) {
            const prevByConv = new Map(
              cur.members
                .filter((m) => m.conversationId)
                .map((m) => [m.conversationId, m] as const),
            );
            for (const nextM of members) {
              if (!nextM.conversationId) continue;
              const prevM = prevByConv.get(nextM.conversationId);
              if (nextM.killed || (prevM?.hasPendingApproval === true && !nextM.hasPendingApproval)) {
                prunedMemberIds.push(nextM.conversationId);
              }
            }
          }
          const nextReplyAsk =
            msg.replyAsk !== undefined
              ? (String(msg.replyAsk || "").trim() || undefined)
              : cur.replyAsk;
          return {
            ...prev,
            [sid]: {
              ...cur,
              ...(msg.title ? { title: String(msg.title).trim() } : {}),
              ...(phase ? { phase } : {}),
              ...(members ? { members } : {}),
              ...(channels ? { channels } : {}),
              replyAsk: nextReplyAsk,
              updatedAt: Date.now(),
            },
          };
        });
        if (prunedMemberIds.length > 0) {
          opts.onPruneMemberApprovals?.(prunedOwnerSid, prunedMemberIds);
        }
        if (!found) fetchSwarm(sid);
        return true;
      }

      case "swarm_plan_update": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        if (!sid) return true;
        const plan = normalizeSwarmPlan(msg.plan);
        setBySession((prev) => {
          const cur = prev[sid];
          if (!cur) return prev;
          return {
            ...prev,
            [sid]: {
              ...cur,
              plan,
              updatedAt: Date.now(),
            },
          };
        });
        return true;
      }

      case "swarm_stall": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        if (!sid) return true;
        const banner = normalizeSwarmStallAlert(msg.stallBanner);
        setBySession((prev) => {
          const cur = prev[sid];
          if (!cur) return prev;
          return {
            ...prev,
            [sid]: {
              ...cur,
              stallBanner: banner,
              updatedAt: Date.now(),
            },
          };
        });
        return true;
      }

      case "swarm_screenshot_data": {
        const sid = String(msg.sessionId || opts.getSessionId() || "").trim();
        const path = String(msg.path || "").trim();
        let key = sid && path ? swarmScreenshotCacheKey(sid, path) : "";
        if (!key && msg.requestId) {
          for (const [k, entry] of inFlightShots.entries()) {
            if (entry.requestId === msg.requestId) {
              key = k;
              break;
            }
          }
        }
        if (!key) return true;
        const flight = inFlightShots.get(key);
        if (flight) {
          clearTimeout(flight.timer);
          inFlightShots.delete(key);
        }
        setShotLoading((prev) => {
          if (!(key in prev)) return prev;
          const copy = { ...prev };
          delete copy[key];
          return copy;
        });

        const ownerSid = sid || flight?.sessionId || opts.getSessionId();
        if (msg.ok === false || msg.error || typeof msg.data !== "string" || !msg.data) {
          setShotErrors((prev) => ({
            ...prev,
            [key]: msg.error || "Screenshot unavailable",
          }));
          return true;
        }
        setShotErrors((prev) => {
          if (!(key in prev)) return prev;
          const copy = { ...prev };
          delete copy[key];
          return copy;
        });
        const mediaType = msg.mediaType || "image/png";
        try {
          blobCache.putBase64(key, msg.data, mediaType, ownerSid || undefined);
        } catch {
          const dataUrl = msg.data.startsWith("data:") ? msg.data : `data:${mediaType};base64,${msg.data}`;
          setShotFallbackUrls((prev) => ({ ...prev, [key]: dataUrl }));
        }
        return true;
      }

      case "swarm_action_result": {
        const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
        const pending = reqId ? pendingActions.get(reqId) : undefined;
        if (pending) {
          clearTimeout(pending.timer);
          pendingActions.delete(reqId);
          pending.resolve(msg.ok !== false);
        }
        if (msg.ok === false && msg.error) {
          opts.toast(msg.error, "err");
        }
        return true;
      }

      default:
        return false;
    }
  }

  function purgeSession(sessionId: string) {
    if (!sessionId) return;
    blobCache.evictSession(sessionId);
    const prefix = `swarm-shot:${sessionId}:`;
    for (const [k, entry] of [...inFlightShots.entries()]) {
      if (k.startsWith(prefix)) {
        clearTimeout(entry.timer);
        inFlightShots.delete(k);
      }
    }
    setShotLoading((prev) => {
      const next: Record<string, boolean> = {};
      let changed = false;
      for (const [k, v] of Object.entries(prev)) {
        if (k.startsWith(prefix)) changed = true;
        else next[k] = v;
      }
      return changed ? next : prev;
    });
    setShotErrors((prev) => {
      const next: Record<string, string> = {};
      let changed = false;
      for (const [k, v] of Object.entries(prev)) {
        if (k.startsWith(prefix)) changed = true;
        else next[k] = v;
      }
      return changed ? next : prev;
    });
    setShotFallbackUrls((prev) => {
      const next: Record<string, string> = {};
      let changed = false;
      for (const [k, v] of Object.entries(prev)) {
        if (k.startsWith(prefix)) changed = true;
        else next[k] = v;
      }
      return changed ? next : prev;
    });
    setBySession((prev) => {
      if (!(sessionId in prev)) return prev;
      const copy = { ...prev };
      delete copy[sessionId];
      return copy;
    });
    setLastSeenSeqBySession((prev) => {
      if (!(sessionId in prev)) return prev;
      const copy = { ...prev };
      delete copy[sessionId];
      return copy;
    });
    if (sessionId === opts.getSessionId()) {
      closePane();
    }
  }

  function reset() {
    clearAllPending();
    setBySession({});
    setLoadingBySession({});
    setLoadingPage(false);
    setLoadingReplayHistory(false);
    setLastSeenSeqBySession({});
    setUnreadDividerSeq(null);
    setHighlightedSeq(null);
    setInspectedMemberName(null);
    setLightboxIndex(null);
    setModelSwitcherMember(null);
    setPaneOpen(false);
    setShotLoading({});
    setShotErrors({});
    setShotFallbackUrls({});
  }

  return {
    bySession,
    activeSwarm,
    swarmOf,
    loading: () => Boolean(loadingBySession()[opts.getSessionId()]),
    loadingPage,
    loadingReplayHistory,
    paneOpen,
    setPaneOpen,
    openPane,
    closePane,
    togglePane,
    paneExpanded,
    setPaneExpanded,
    togglePaneExpanded,
    activeTab,
    setActiveTab,
    lastSeenSeq,
    unreadCount,
    unreadDividerSeq,
    setUnreadDividerSeq,
    markBoardSeen,
    workingCount,
    totalMemberCount,
    memberTabCount,
    isStalled,
    highlightedSeq,
    setHighlightedSeq,
    clearHighlightedSeq: () => setHighlightedSeq(null),
    inspectedMemberName,
    inspectedMember,
    inspectMember,
    inspectMemberBySessionId,
    closeMemberInspector,
    lightboxIndex,
    openLightbox,
    closeLightbox,
    modelSwitcherMember,
    setModelSwitcherMember,
    fetchSwarm,
    loadEarlierMessages,
    loadAllMessagesForReplay,
    jumpToSeq,
    openAtSeq,
    screenshotUrl,
    screenshotLoading,
    screenshotError,
    ensureScreenshot,
    retryScreenshot,
    killMember,
    switchModel,
    steerMember,
    nudgeCoordinator,
    isKnownSwarmWorkerSession,
    noteMemberApprovalResolved,
    handleMessage,
    purgeSession,
    reset,
  };
}

export type SwarmDomain = ReturnType<typeof createSwarm>;
