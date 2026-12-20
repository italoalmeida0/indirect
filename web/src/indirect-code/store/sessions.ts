/**
 * SignalDB data layer for Remote Code.
 *
 * The Go daemon is the single source of truth (projects / sessions / config
 * live on its disk). This module mirrors each host's data into per-host
 * SignalDB collections persisted in IndexedDB, so the UI paints instantly
 * from cache — even offline or on another device — and self-corrects on
 * every {type:"change"} ping the daemon broadcasts after a mutation.
 *
 * The web client is a dumb monitor: it never owns state, only renders the
 * collections and sends commands. There is no push: every mutation goes
 * through an explicit daemon command, and the resulting change ping makes
 * sync pull the fresh snapshot (stale local items simply disappear).
 */
import { Collection, createPersistenceAdapter, type PersistenceAdapter } from "@signaldb/core";
import solidReactivityAdapter from "@signaldb/solid";
import { SyncManager } from "@signaldb/sync";
import type {
  DaemonCommand,
  DaemonConfigPullItem,
  DaemonMessage,
  PullCommand,
  PullWireMessage,
} from "../daemon-protocol";
import type {
  GoalPhase,
  GoalSummary,
  SkillFileErrorEntry,
  SkillTemplateEntry,
  SubagentWorkspaceMode,
  WorkspaceTrustState,
} from "../types";
import {
  normalizeAccessMode,
  normalizePermissionRules,
  type AccessMode,
  type GuardPolicy,
  type MidTurnDelivery,
  type PermissionRule,
} from "../utils/settingsValidation";

export type SessionAttentionKind = "approval" | "question" | "completed" | "error" | "cancelled" | "";

export type SessionKind = "main" | "subagent" | "swarm_worker" | "harness_assistant";

export function isChildSessionKind(kind: unknown): boolean {
  return kind === "subagent" || kind === "swarm_worker";
}

interface HarnessAssistantSessionLike {
  kind?: unknown;
  sessionKind?: unknown;
  session_kind?: unknown;
  skills?: Record<string, { priority?: number; active?: boolean } | undefined> | null;
  options?: {
    skills?: ReadonlyArray<{ name?: string } | string> | null;
  } | null;
}

/** True when a session record or summary belongs to Harness Assistant (by kind or active primary skill). */
export function isHarnessAssistantSession(
  s: HarnessAssistantSessionLike | null | undefined,
): boolean {
  if (!s || typeof s !== "object") return false;
  const kind = s.kind ?? s.sessionKind ?? s.session_kind;
  if (kind === "harness_assistant") return true;
  if (s.skills && typeof s.skills === "object") {
    let best: { name: string; priority: number } | undefined;
    for (const [name, st] of Object.entries(s.skills)) {
      if (!st || typeof st !== "object" || !st.active) continue;
      const priority = typeof st.priority === "number" ? st.priority : 0;
      if (
        !best ||
        priority < best.priority ||
        (priority === best.priority && name < best.name)
      ) {
        best = { name, priority };
      }
    }
    if (best) return best.name === "harness_assistant";
  }
  const optSkills = s.options?.skills;
  if (Array.isArray(optSkills) && optSkills.length > 0) {
    const first = optSkills[0];
    const firstName = typeof first === "string" ? first : first?.name;
    if (firstName === "harness_assistant") return true;
  }
  return false;
}

export interface SessionSubagentCount {
  running: number;
  total: number;
  needsYou: number;
}

export interface SessionSwarmSummary {
  active: boolean;
  working: number;
  total: number;
  needsYou: number;
  stalled?: boolean;
}

/** One mirrored conversation summary (SessionSummary shape from the daemon). */
export interface RcSession {
  id: string;
  hostId: string;
  cwd: string;
  title: string;
  model: string;
  status: "idle" | "running";
  pinned: boolean;
  createdAt: number;
  updatedAt: number;
  /** Session hierarchy kind (omitted or "main" for top-level user sessions). */
  kind?: SessionKind;
  /** Parent session id for child/worker sessions (defensively filtered out of main list). */
  parentSessionId?: string;
  /** Root user conversation id for nested child/worker sessions. */
  rootSessionId?: string;
  /** Owning swarm id when this session is a swarm worker. */
  swarmId?: string;
  /** Display name / role label of a child subagent or swarm worker. */
  agentName?: string;
  /** Agent role / template ("explore", "general", "worker", "monitor", ...). */
  agentRole?: string;
  /** Internal profile skill pinned to this child/worker session. */
  agentProfile?: string;
  /** Isolated workspace mode for a child/worker session. */
  workspaceMode?: SubagentWorkspaceMode;
  /** Original parent repository cwd when running in an isolated worktree/clone. */
  sourceCwd?: string;
  /** True when a swarm worker has been permanently killed (read-only transcript). */
  swarmKilled?: boolean;
  /** True when a subagent has been permanently killed (read-only transcript). */
  subagentKilled?: boolean;
  /** Nesting depth for child subagents (1 = direct child of main conversation). */
  depth?: number;
  /** Live rollup of child subagents on a parent session. */
  subagentCount?: SessionSubagentCount;
  /** Live rollup of an active swarm on a coordinator session. */
  swarmSummary?: SessionSwarmSummary;
  /** Compact Goal Mode projection carried on SessionSummary. */
  goal?: GoalSummary;
  /** Start time of the most recent turn (live-session ordering); 0/absent
   * on sessions that never ran a turn — callers fall back to updatedAt. */
  lastTurnStartedAt?: number;
  /** End time of the most recent finished turn (finished-session
   * ordering); 0/absent on running sessions — callers fall back to
   * updatedAt. */
  lastTurnEndedAt?: number;
  /** Monotonic watermark incremented when the session needs user attention
   * (turn completed/errored/cancelled or mid-turn approval/question await). */
  attentionSeq?: number;
  /** Monotonic watermark acknowledged by the user across devices. */
  seenSeq?: number;
  /** Semantic reason for the latest attention event when attentionSeq > seenSeq. */
  attentionKind?: SessionAttentionKind;
  todosOpen?: boolean;
  options?: { effort: string; mode: string; skills: { name: string; usable?: string }[]; access: AccessMode };
  /** Session skill selection (daemon SessionRecord.Skills, complete
   * snapshot): name -> {priority, active, usable} plus the daemon-owned
   * turn markers (once/inContext/byAI). */
  skills?: Record<string, { priority: number; active: boolean; usable: string; once?: boolean; inContext?: boolean; byAI?: boolean }>;
  /** Resolved approval mode ("ask" | "yolo"): "yolo" hides the YOLO/ASK
   * selector in the UI. */
  approvalMode?: string;
  /** Per-session permission grants saved with "Allow for session". */
  sessionGrants?: PermissionRule[];
}

/** One mirrored project (host folder grouping conversations). */
export interface RcProject {
  folderStatus?: "available" | "missing" | "unavailable";
  id: string;
  hostId: string;
  name: string;
  path: string;
  createdAt: number;
  /** The default (home) project — present but never deletable. */
  protected?: boolean;
  collapsed?: boolean;
  /** Workspace trust status for executable .indirect/ customizations. */
  trustState?: WorkspaceTrustState;
  trusted?: boolean;
  trustReason?: string;
}

/** One mirrored installed/discovered plugin summary (lean metadata only). */
export interface RcPlugin {
  id: string;
  hostId: string;
  dir: string;
  name: string;
  displayName: string;
  description: string;
  version: string;
  author?: string;
  homepage?: string;
  repository?: string;
  license?: string;
  keywords: string[];
  scope: "builtin" | "global" | "workspace";
  projectId?: string;
  workspacePath?: string;
  isBuiltin: boolean;
  enabled: boolean;
  userEnabled?: boolean;
  manifestDisabled?: boolean;
  status:
    | "enabled"
    | "disabled"
    | "setup_needed"
    | "auth_needed"
    | "trust_required"
    | "reapproval_required"
    | "error"
    | "warning";
  hasLogo: boolean;
  logoHash?: string;
  hasReadme: boolean;
  suggestedPrompts: string[];
  counts: {
    mcps: number;
    skills: number;
    rules: number;
    hooks: number;
  };
  errorCount: number;
  warningCount: number;
  unsetVariableCount: number;
  source?: string;
  sourceRef?: string;
  installedAt?: number;
  updatedAt?: number;
}

/** One mirrored MCP server live summary (lean metadata + counts only). */
export interface RcMcpServer {
  id: string;
  hostId: string;
  name: string;
  transport: "stdio" | "streamable-http";
  scope: "global" | "workspace" | "plugin";
  pluginDir?: string;
  pluginName?: string;
  projectId?: string;
  workspacePath?: string;
  enabled: boolean;
  status:
    | "connected"
    | "initializing"
    | "idle"
    | "auth_needed"
    | "setup_needed"
    | "trust_required"
    | "reapproval_required"
    | "error"
    | "disabled";
  commandSummary?: string;
  urlHost?: string;
  toolCount: number;
  eagerToolCount: number;
  lazyToolCount: number;
  resourceCount: number;
  hasInstructions: boolean;
  hasUI?: boolean;
  authStatus: "none" | "authed" | "auth_needed";
  oauthExpiresAt?: number;
  unsetVariableCount: number;
  lastError?: string;
  lastConnectedAt?: number;
  timeoutSeconds?: number;
}

/** Daemon configuration mirror (single doc per host). */
export interface RcConfig {
  revision?: string;
  /** Daemon storage schema version (monotonic positive integer). */
  storageVersion?: number;
  /** Last explicit create/configure choice: the default for new drafts.
   * `skills` is the active selection that choice carried (the daemon drops
   * unknown and base-only names). */
  lastSelection?: { model: string; effort: string; mode?: string; access?: string; skills?: { name: string; usable?: string }[] };
  id: string;
  hostId: string;
  settings?: {
    mid_turn_send?: MidTurnDelivery;
    default_access?: AccessMode;
    jail_by_default?: boolean;
    sensitive_daemon_read_policy?: GuardPolicy;
    shell_pipe_to_interpreter_policy?: GuardPolicy;
    permission_rules?: PermissionRule[];
    [key: string]: any;
  };
  mcpServers?: Record<string, any>;
  skills?: Record<string, any>;
  /** Skill files the daemon could not load (one message per file). */
  skillErrors?: string[];
  /** Structured per-file load errors for standalone custom skills. */
  skillFileErrors?: SkillFileErrorEntry[];
  /** Base-only (usable:"never") skill templates available for JS imports. */
  skillTemplates?: SkillTemplateEntry[];
  /** Whether the host has an encrypted secrets vault configured on disk. */
  secretsConfigured?: boolean;
  /** Whether the configured host secrets vault is currently locked. */
  secretsLocked?: boolean;
  /** Count of configured host secrets (count only; never names or values). */
  secretsCount?: number;
  /** Monotonic vault state/content revision for cross-tab cache invalidation. */
  secretsRev?: number;
  name?: string;
}

export interface RcHostStore {
  projects: Collection<RcProject>;
  sessions: Collection<RcSession>;
  config: Collection<RcConfig>;
  plugins: Collection<RcPlugin>;
  mcps: Collection<RcMcpServer>;
  /** (Re)pull everything from the daemon, if the socket is up. */
  syncAll: () => Promise<void>;
}

export interface RcDataLayer {
  storeFor: (hostId: string) => RcHostStore;
  disconnect: () => void;
  /**
   * Routes an incoming relay message. Returns true when the message belongs
   * to the sync protocol (pull responses / change pings) and was consumed.
   */
  handleMessage: (msg: DaemonMessage) => boolean;
  /** Releases a host's collections + sync manager (e.g. after host removal). */
  disposeHost: (hostId: string) => Promise<void>;
  /** Releases every host store (e.g. on page unmount). */
  disposeAll: () => Promise<void>;
}

interface PendingReq {
  hostId: string;
  /** Pull collection: the daemon echoes it in the response — the guard
   * rejects a wrong-collection reply (stale id / cross-tab id collision)
   * instead of resolving the wrong pull (audit bug 34). */
  collection: string;
  resolve: (msg: any) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
}

/** Pull-reply correlation: matches on id + hostId + collection. A reply for
 * another host, another tab's namespace or ANOTHER COLLECTION must not
 * resolve this request (audit bug 34). Pure and exported as the test seam
 * for the guard. */
export function pullReplyMatches(req: Pick<PendingReq, "hostId" | "collection">, reply: { hostId?: string; collection?: string }): boolean {
  return reply.hostId === req.hostId &&
    (typeof reply.collection !== "string" || reply.collection === req.collection);
}

/** Zero/negative timestamps are corruption, not 1970. The fallback must NOT
 * read the clock: useMirror suppresses mirror updates by comparing
 * JSON.stringify-equal summaries, and a fresh `Date.now()` per pull made
 * every corrupted session churn the sidebar on every pull forever. A single
 * frozen sentinel keeps the value stable per payload — and timeAgo renders a
 * non-positive stamp as "—", never "20706d". */
const CORRUPT_TIMESTAMP = 0;

/** One pulled session row from the daemon (unvalidated wire shape: only the
 * fields normalizeSession reads). */
interface RawSessionRow {
  id: string;
  cwd?: string;
  title?: string;
  model?: string;
  status?: string;
  pinned?: boolean;
  createdAt?: number;
  updatedAt?: number;
  lastTurnStartedAt?: number;
  lastTurnEndedAt?: number;
  attentionSeq?: number;
  seenSeq?: number;
  attentionKind?: string;
  todosOpen?: boolean;
  options?: { effort?: string; mode?: string; skills?: { name: string; usable?: string }[]; access?: string };
  skills?: Record<string, { priority?: number; active?: boolean; usable?: string }>;
  approvalMode?: string;
  sessionGrants?: unknown;
  session_grants?: unknown;
  kind?: string;
  sessionKind?: string;
  session_kind?: string;
  parentSessionId?: string;
  parent_session_id?: string;
  rootSessionId?: string;
  root_session_id?: string;
  swarmId?: string;
  swarm_id?: string;
  agentName?: string;
  agent_name?: string;
  agentRole?: string;
  agent_role?: string;
  agentProfile?: string;
  agent_profile?: string;
  workspaceMode?: string;
  workspace_mode?: string;
  sourceCwd?: string;
  source_cwd?: string;
  swarmKilled?: boolean;
  swarm_killed?: boolean;
  subagentKilled?: boolean;
  subagent_killed?: boolean;
  depth?: number;
  subagentCount?: unknown;
  subagent_count?: unknown;
  swarmSummary?: unknown;
  swarm_summary?: unknown;
  goal?: unknown;
}

function normalizeSessionKind(raw: unknown): SessionKind | undefined {
  if (
    raw === "main" ||
    raw === "subagent" ||
    raw === "swarm_worker" ||
    raw === "harness_assistant"
  ) {
    return raw;
  }
  return undefined;
}

function normalizeWorkspaceMode(raw: unknown): SubagentWorkspaceMode | undefined {
  const s = typeof raw === "string" ? raw.trim().toLowerCase() : "";
  if (s === "inherit" || s === "share" || s === "branch") return s;
  return undefined;
}

function nonEmptyString(raw: unknown): string | undefined {
  if (typeof raw !== "string") return undefined;
  const trimmed = raw.trim();
  return trimmed ? trimmed : undefined;
}

function normalizeSubagentCount(raw: unknown): SessionSubagentCount | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const r = raw as Record<string, unknown>;
  const running = typeof r.running === "number" && Number.isFinite(r.running) ? Math.max(0, Math.floor(r.running)) : 0;
  const total = typeof r.total === "number" && Number.isFinite(r.total) ? Math.max(0, Math.floor(r.total)) : running;
  const rawNeeds = r.needsYou ?? r.needs_you;
  const needsYou = typeof rawNeeds === "number" && Number.isFinite(rawNeeds) ? Math.max(0, Math.floor(rawNeeds)) : 0;
  return { running, total, needsYou };
}

function normalizeSwarmSummary(raw: unknown): SessionSwarmSummary | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const r = raw as Record<string, unknown>;
  const active = Boolean(r.active);
  const working = typeof r.working === "number" && Number.isFinite(r.working) ? Math.max(0, Math.floor(r.working)) : 0;
  const total = typeof r.total === "number" && Number.isFinite(r.total) ? Math.max(0, Math.floor(r.total)) : working;
  const rawNeeds = r.needsYou ?? r.needs_you;
  const needsYou = typeof rawNeeds === "number" && Number.isFinite(rawNeeds) ? Math.max(0, Math.floor(rawNeeds)) : 0;
  const stalled = typeof r.stalled === "boolean" ? r.stalled : undefined;
  return {
    active,
    working,
    total,
    needsYou,
    ...(stalled !== undefined ? { stalled } : {}),
  };
}

function normalizeGoalPhase(raw: unknown): GoalPhase | undefined {
  if (
    raw === "clarifying" ||
    raw === "active" ||
    raw === "paused" ||
    raw === "blocked" ||
    raw === "time_limited" ||
    raw === "complete"
  ) {
    return raw;
  }
  return undefined;
}

export function normalizeGoalSummary(raw: unknown): GoalSummary | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const r = raw as Record<string, unknown>;
  const phase = normalizeGoalPhase(r.phase);
  const id = typeof r.id === "string" ? r.id.trim() : "";
  if (!phase || !id) return undefined;
  const revision =
    typeof r.revision === "number" && Number.isFinite(r.revision)
      ? Math.max(0, Math.floor(r.revision))
      : 0;
  const rawPaused = r.pausedByHuman ?? r.paused_by_human;
  const pausedByHuman = typeof rawPaused === "boolean" ? rawPaused : undefined;
  const objective = typeof r.objective === "string" && r.objective.trim() ? r.objective.trim() : undefined;
  const rawDeadline = r.deadlineAt ?? r.deadline_at;
  const deadlineAt =
    typeof rawDeadline === "number" && Number.isFinite(rawDeadline) && rawDeadline > 0
      ? Math.floor(rawDeadline)
      : undefined;
  const rawTotalDur = r.totalDurationMs ?? r.total_duration_ms;
  const totalDurationMs =
    typeof rawTotalDur === "number" && Number.isFinite(rawTotalDur) && rawTotalDur > 0
      ? Math.floor(rawTotalDur)
      : undefined;
  const rawRounds = r.judgeRounds ?? r.judge_rounds;
  const judgeRounds =
    typeof rawRounds === "number" && Number.isFinite(rawRounds) && rawRounds >= 0
      ? Math.floor(rawRounds)
      : undefined;
  const rawMaxRounds = r.maxJudgeRounds ?? r.max_judge_rounds;
  const maxJudgeRounds =
    typeof rawMaxRounds === "number" && Number.isFinite(rawMaxRounds) && rawMaxRounds > 0
      ? Math.floor(rawMaxRounds)
      : undefined;
  return {
    id,
    revision,
    phase,
    ...(pausedByHuman !== undefined ? { pausedByHuman } : {}),
    ...(objective !== undefined ? { objective } : {}),
    ...(deadlineAt !== undefined ? { deadlineAt } : {}),
    ...(totalDurationMs !== undefined ? { totalDurationMs } : {}),
    ...(judgeRounds !== undefined ? { judgeRounds } : {}),
    ...(maxJudgeRounds !== undefined ? { maxJudgeRounds } : {}),
  };
}

export function normalizeAttentionKind(k: unknown): Exclude<SessionAttentionKind, ""> | undefined {
  if (
    k === "approval" ||
    k === "question" ||
    k === "completed" ||
    k === "error" ||
    k === "cancelled"
  ) {
    return k;
  }
  return undefined;
}

/** One pulled session row mapped to the mirror schema. Exported as a test
 * seam (the data layer itself needs IndexedDB to stand up). */
export function normalizeSession(r: RawSessionRow, hostId: string): RcSession {
  return {
    id: r.id,
    hostId,
    cwd: r.cwd || "",
    title: r.title || r.cwd || "New conversation",
    model: r.model || "",
    status: r.status === "running" ? "running" : "idle",
    pinned: !!r.pinned,
    createdAt: typeof r.createdAt === "number" && r.createdAt > 0 ? r.createdAt : CORRUPT_TIMESTAMP,
    updatedAt: typeof r.updatedAt === "number" && r.updatedAt > 0 ? r.updatedAt : CORRUPT_TIMESTAMP,
    lastTurnStartedAt: typeof r.lastTurnStartedAt === "number" && r.lastTurnStartedAt > 0 ? r.lastTurnStartedAt : undefined,
    lastTurnEndedAt: typeof r.lastTurnEndedAt === "number" && r.lastTurnEndedAt > 0 ? r.lastTurnEndedAt : undefined,
    attentionSeq: typeof r.attentionSeq === "number" && Number.isFinite(r.attentionSeq) && r.attentionSeq > 0 ? Math.floor(r.attentionSeq) : undefined,
    seenSeq: typeof r.seenSeq === "number" && Number.isFinite(r.seenSeq) && r.seenSeq > 0 ? Math.floor(r.seenSeq) : undefined,
    attentionKind: normalizeAttentionKind(r.attentionKind),
    todosOpen: typeof r.todosOpen === "boolean" ? r.todosOpen : undefined,
    options: r.options ? {
      effort: r.options.effort || "medium",
      // The daemon collapses every unknown/absent mode to "talk"
      // (canonicalSessionMode); mirror the same default here instead of the
      // retired "build" name.
      mode: r.options.mode || "talk",
      skills: Array.isArray(r.options.skills) ? r.options.skills : [],
      access: normalizeAccessMode(r.options.access, "full"),
    } : undefined,
    skills: normalizeSessionSkills(r.skills),
    approvalMode: r.approvalMode === "yolo" ? "yolo" : r.approvalMode === "ask" ? "ask" : undefined,
    ...(() => {
      const kind = normalizeSessionKind(r.kind ?? r.sessionKind ?? r.session_kind);
      const parentSessionId = nonEmptyString(r.parentSessionId ?? r.parent_session_id);
      const rootSessionId = nonEmptyString(r.rootSessionId ?? r.root_session_id);
      const swarmId = nonEmptyString(r.swarmId ?? r.swarm_id);
      const agentName = nonEmptyString(r.agentName ?? r.agent_name);
      const agentRole = nonEmptyString(r.agentRole ?? r.agent_role);
      const agentProfile = nonEmptyString(r.agentProfile ?? r.agent_profile);
      const workspaceMode = normalizeWorkspaceMode(r.workspaceMode ?? r.workspace_mode);
      const sourceCwd = nonEmptyString(r.sourceCwd ?? r.source_cwd);
      const rawSwarmKilled = r.swarmKilled ?? r.swarm_killed;
      const swarmKilled = typeof rawSwarmKilled === "boolean" ? rawSwarmKilled : undefined;
      const rawSubagentKilled = r.subagentKilled ?? r.subagent_killed;
      const subagentKilled = typeof rawSubagentKilled === "boolean" ? rawSubagentKilled : undefined;
      const depth =
        typeof r.depth === "number" && Number.isFinite(r.depth) && r.depth >= 0
          ? Math.floor(r.depth)
          : undefined;
      const subagentCount = normalizeSubagentCount(r.subagentCount ?? r.subagent_count);
      const swarmSummary = normalizeSwarmSummary(r.swarmSummary ?? r.swarm_summary);
      const goal = normalizeGoalSummary(r.goal);
      return {
        ...(kind ? { kind } : {}),
        ...(parentSessionId ? { parentSessionId } : {}),
        ...(rootSessionId ? { rootSessionId } : {}),
        ...(swarmId ? { swarmId } : {}),
        ...(agentName ? { agentName } : {}),
        ...(agentRole ? { agentRole } : {}),
        ...(agentProfile ? { agentProfile } : {}),
        ...(workspaceMode ? { workspaceMode } : {}),
        ...(sourceCwd ? { sourceCwd } : {}),
        ...(swarmKilled !== undefined ? { swarmKilled } : {}),
        ...(subagentKilled !== undefined ? { subagentKilled } : {}),
        ...(depth !== undefined ? { depth } : {}),
        ...(subagentCount ? { subagentCount } : {}),
        ...(swarmSummary ? { swarmSummary } : {}),
        ...(goal ? { goal } : {}),
      };
    })(),
    ...(() => {
      const rawGrants = r.sessionGrants ?? r.session_grants;
      return Array.isArray(rawGrants) ? { sessionGrants: normalizePermissionRules(rawGrants) } : {};
    })(),
  };
}

/** Normalizes the session skill map (raw wire entries may omit fields). */
function normalizeSessionSkills(raw: any): Record<string, { priority: number; active: boolean; usable: string }> | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const out: Record<string, { priority: number; active: boolean; usable: string }> = {};
  for (const [name, entry] of Object.entries<any>(raw)) {
    if (!entry || typeof entry !== "object") continue;
    out[name] = {
      priority: typeof entry.priority === "number" ? entry.priority : 0,
      active: !!entry.active,
      usable: typeof entry.usable === "string" ? entry.usable : "inherit",
    };
  }
  return Object.keys(out).length ? out : undefined;
}

interface HostIdbTracker {
  dbs: Set<IDBDatabase>;
  disposed: boolean;
}

/**
 * Closing IndexedDB persistence adapter matching `@signaldb/indexeddb`'s exact
 * `signaldb-${name}` DB name, `"items"` object store, and `load`/`save`/`register`
 * contract — without leaking open `IDBDatabase` handles across operations so
 * `indexedDB.deleteDatabase()` is never blocked by stale handles.
 */
export function createClosingIndexedDBAdapter<
  T extends { id: I } & Record<string, any>,
  I extends IDBValidKey = string,
>(
  name: string,
  tracker: HostIdbTracker,
  prefix = "signaldb-",
): PersistenceAdapter<T, I> {
  const dbName = `${prefix}${name}`;
  const storeName = "items";
  const closeDb = (db: IDBDatabase) => {
    tracker.dbs.delete(db);
    try {
      db.close();
    } catch {}
  };
  const openDb = (): Promise<IDBDatabase | null> => {
    if (tracker.disposed || typeof indexedDB === "undefined") return Promise.resolve(null);
    return new Promise<IDBDatabase | null>((resolve, reject) => {
      const req = indexedDB.open(dbName, 1);
      req.onupgradeneeded = () => {
        const db = req.result;
        if (!db.objectStoreNames.contains(storeName)) {
          db.createObjectStore(storeName, { keyPath: "id" });
        }
      };
      req.onsuccess = () => {
        const db = req.result;
        if (tracker.disposed) {
          closeDb(db);
          resolve(null);
          return;
        }
        tracker.dbs.add(db);
        db.onversionchange = () => closeDb(db);
        resolve(db);
      };
      req.onerror = () => reject(new Error(req.error?.message || "Database error"));
    });
  };
  return createPersistenceAdapter<T, I>({
    async load() {
      const db = await openDb();
      if (!db) return { items: [] };
      return new Promise((resolve, reject) => {
        try {
          const tx = db.transaction(storeName, "readonly");
          const req = tx.objectStore(storeName).getAll();
          let items: T[] = [];
          req.onsuccess = () => {
            items = (req.result as T[]) || [];
          };
          tx.oncomplete = () => {
            closeDb(db);
            resolve({ items });
          };
          const fail = (err?: DOMException | null) => {
            closeDb(db);
            reject(new Error(err?.message || "Error fetching items"));
          };
          req.onerror = () => fail(req.error);
          tx.onerror = () => fail(tx.error);
          tx.onabort = () => fail(tx.error);
        } catch (err) {
          closeDb(db);
          reject(err instanceof Error ? err : new Error("Error fetching items"));
        }
      });
    },
    async save(_items, { added, modified, removed }) {
      if (tracker.disposed || (added.length === 0 && modified.length === 0 && removed.length === 0)) {
        return;
      }
      const db = await openDb();
      if (!db) return;
      return new Promise<void>((resolve, reject) => {
        try {
          const tx = db.transaction(storeName, "readwrite");
          const store = tx.objectStore(storeName);
          for (const item of added) store.put(item);
          for (const item of modified) store.put(item);
          for (const item of removed) store.delete(item.id);
          tx.oncomplete = () => {
            closeDb(db);
            resolve();
          };
          const fail = (err?: DOMException | null) => {
            closeDb(db);
            reject(new Error(err?.message || "Transaction error"));
          };
          tx.onerror = () => fail(tx.error);
          tx.onabort = () => fail(tx.error);
        } catch (err) {
          closeDb(db);
          reject(err instanceof Error ? err : new Error("Transaction error"));
        }
      });
    },
    async register() {},
  });
}

/**
 * Creates the data layer. `send` transmits over the page's daemon socket and
 * must stamp the hostId itself; `isOpen` reports socket readiness.
 */
export function createDataLayer(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  onConfigPull?: (hostId: string, config: RcConfig) => boolean | void | Promise<boolean | void>;
}): RcDataLayer {
  const pending = new Map<number, PendingReq>();
  // Replies are broadcast to every browser. Per-page namespaces prevent one
  // tab's pull from resolving another tab's request with the same counter.
  let nextReqId = crypto.getRandomValues(new Uint32Array(1))[0] * 1_000_000;
  const changeListeners = new Map<string, Set<() => void>>();
  const stores = new Map<string, {
    api: RcHostStore;
    mgr: SyncManager<{ name: string }>;
    cols: Array<{ dispose(): Promise<void> }>;
    idbTracker: HostIdbTracker;
  }>();

  function request(hostId: string, pull: PullCommand): Promise<any> {
    if (!opts.isOpen()) return Promise.reject(new Error("daemon socket is closed"));
    const id = nextReqId++;
    return new Promise((resolve, reject) => {
      const timer = setTimeout(() => {
        pending.delete(id);
        reject(new Error(`pull '${pull.collection}' timed out`));
      }, 12000);
      pending.set(id, { hostId, collection: pull.collection, resolve, reject, timer });
      opts.send({ ...pull, hostId, id });
    });
  }

  function normalizeProject(p: any, hostId: string): RcProject {
    const rawPath = String(p.path || "");
    // Windows hosts echo `C:\work\TAP`: strip both separators so the
    // fallback name is `TAP`, not the whole path.
    const fallback = rawPath.replace(/[/\\]+$/, "").split(/[/\\]/).pop() || rawPath || "/";
    const rawTrust = String(p.trustState ?? p.trust_state ?? "").trim();
    const trustState: RcProject["trustState"] =
      rawTrust === "trusted" || rawTrust === "untrusted" || rawTrust === "reapproval_required"
        ? rawTrust
        : typeof p.trusted === "boolean"
          ? p.trusted
            ? "trusted"
            : "untrusted"
          : undefined;
    return {
      id: p.id,
      hostId,
      name: p.name || fallback,
      path: rawPath,
      createdAt: p.createdAt ?? Date.now(),
      protected: !!p.protected,
      folderStatus: p.folderStatus,
      collapsed: !!p.collapsed,
      ...(trustState ? { trustState } : {}),
      ...(typeof p.trusted === "boolean" ? { trusted: p.trusted } : trustState ? { trusted: trustState === "trusted" } : {}),
      ...(typeof (p.trustReason ?? p.trust_reason) === "string" && (p.trustReason ?? p.trust_reason)
        ? { trustReason: String(p.trustReason ?? p.trust_reason) }
        : {}),
    };
  }

  function normalizePlugin(raw: any, hostId: string): RcPlugin {
    const dir = String(raw.dir || raw.id || "").trim();
    const name = String(raw.name || dir).trim();
    const rawScope = String(raw.scope || "").trim();
    const scope: RcPlugin["scope"] =
      rawScope === "builtin" || rawScope === "workspace" ? rawScope : raw.isBuiltin || raw.is_builtin ? "builtin" : "global";
    const workspacePath = typeof (raw.workspacePath ?? raw.workspace_path) === "string"
      ? String(raw.workspacePath ?? raw.workspace_path)
      : undefined;
    const rawStatus = String(raw.status || "").trim();
    const status: RcPlugin["status"] =
      rawStatus === "enabled" ||
      rawStatus === "disabled" ||
      rawStatus === "setup_needed" ||
      rawStatus === "auth_needed" ||
      rawStatus === "trust_required" ||
      rawStatus === "reapproval_required" ||
      rawStatus === "error" ||
      rawStatus === "warning"
        ? rawStatus
        : raw.enabled
          ? "enabled"
          : "disabled";
    const rawAuthor = raw.author;
    const author =
      typeof rawAuthor === "string"
        ? rawAuthor.trim() || undefined
        : rawAuthor && typeof rawAuthor === "object" && typeof rawAuthor.name === "string"
          ? rawAuthor.name.trim() || undefined
          : undefined;
    const rawRepo = raw.repository;
    const repository =
      typeof rawRepo === "string"
        ? rawRepo.trim() || undefined
        : rawRepo && typeof rawRepo === "object" && typeof rawRepo.url === "string"
          ? rawRepo.url.trim() || undefined
          : undefined;
    const counts = raw.counts && typeof raw.counts === "object" ? raw.counts : {};
    const prompts = Array.isArray(raw.suggestedPrompts ?? raw.suggested_prompts)
      ? (raw.suggestedPrompts ?? raw.suggested_prompts)
          .filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0)
          .map((x: string) => x.trim())
          .slice(0, 3)
      : [];
    const keywords = Array.isArray(raw.keywords)
      ? raw.keywords.filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0).map((x: string) => x.trim())
      : [];
    const id = String(raw.id || `${scope}:${workspacePath ? `${workspacePath}:` : ""}${dir}`);
    return {
      id,
      hostId,
      dir,
      name,
      displayName: String(raw.displayName ?? raw.display_name ?? name),
      description: String(raw.description || ""),
      version: String(raw.version || ""),
      ...(author ? { author } : {}),
      ...(typeof raw.homepage === "string" && raw.homepage ? { homepage: raw.homepage } : {}),
      ...(repository ? { repository } : {}),
      ...(typeof raw.license === "string" && raw.license ? { license: raw.license } : {}),
      keywords,
      scope,
      ...(typeof (raw.projectId ?? raw.project_id) === "string" && (raw.projectId ?? raw.project_id)
        ? { projectId: String(raw.projectId ?? raw.project_id) }
        : {}),
      ...(workspacePath ? { workspacePath } : {}),
      isBuiltin: Boolean(raw.isBuiltin ?? raw.is_builtin ?? scope === "builtin"),
      enabled: Boolean(raw.enabled),
      ...(typeof (raw.userEnabled ?? raw.user_enabled) === "boolean"
        ? { userEnabled: Boolean(raw.userEnabled ?? raw.user_enabled) }
        : {}),
      ...(typeof (raw.manifestDisabled ?? raw.manifest_disabled) === "boolean"
        ? { manifestDisabled: Boolean(raw.manifestDisabled ?? raw.manifest_disabled) }
        : {}),
      status,
      hasLogo: Boolean(raw.hasLogo ?? raw.has_logo),
      ...(typeof (raw.logoHash ?? raw.logo_hash) === "string" && (raw.logoHash ?? raw.logo_hash)
        ? { logoHash: String(raw.logoHash ?? raw.logo_hash) }
        : {}),
      hasReadme: Boolean(raw.hasReadme ?? raw.has_readme),
      suggestedPrompts: prompts,
      counts: {
        mcps: Number(counts.mcps ?? raw.mcpCount ?? 0) || 0,
        skills: Number(counts.skills ?? raw.skillCount ?? 0) || 0,
        rules: Number(counts.rules ?? raw.ruleCount ?? 0) || 0,
        hooks: Number(counts.hooks ?? raw.hookCount ?? 0) || 0,
      },
      errorCount: Number(raw.errorCount ?? raw.error_count ?? 0) || 0,
      warningCount: Number(raw.warningCount ?? raw.warning_count ?? 0) || 0,
      unsetVariableCount: Number(raw.unsetVariableCount ?? raw.unset_variable_count ?? 0) || 0,
      ...(typeof raw.source === "string" && raw.source ? { source: raw.source } : {}),
      ...(typeof (raw.sourceRef ?? raw.source_ref) === "string" && (raw.sourceRef ?? raw.source_ref)
        ? { sourceRef: String(raw.sourceRef ?? raw.source_ref) }
        : {}),
      ...(typeof (raw.installedAt ?? raw.installed_at) === "number"
        ? { installedAt: Number(raw.installedAt ?? raw.installed_at) }
        : {}),
      ...(typeof (raw.updatedAt ?? raw.updated_at) === "number"
        ? { updatedAt: Number(raw.updatedAt ?? raw.updated_at) }
        : {}),
    };
  }

  function normalizeMcpServer(raw: any, hostId: string): RcMcpServer {
    const id = String(raw.id || raw.serverId || raw.server_id || raw.name || "").trim();
    const name = String(raw.name || raw.displayKey || raw.display_key || id).trim();
    const rawTransport = String(raw.transport || "").trim().toLowerCase();
    const transport: RcMcpServer["transport"] =
      rawTransport === "streamable-http" || rawTransport === "http" ? "streamable-http" : "stdio";
    const rawScope = String(raw.scope || "").trim().toLowerCase();
    const scope: RcMcpServer["scope"] =
      rawScope === "plugin" || rawScope === "workspace" ? rawScope : raw.pluginDir || raw.plugin_dir ? "plugin" : "global";
    const rawStatus = String(raw.status || "").trim().toLowerCase();
    const status: RcMcpServer["status"] =
      rawStatus === "connected" ||
      rawStatus === "initializing" ||
      rawStatus === "idle" ||
      rawStatus === "auth_needed" ||
      rawStatus === "setup_needed" ||
      rawStatus === "trust_required" ||
      rawStatus === "reapproval_required" ||
      rawStatus === "error" ||
      rawStatus === "disabled"
        ? rawStatus
        : raw.disabled
          ? "disabled"
          : "error";
    const rawAuth = String(raw.authStatus ?? raw.auth_status ?? "").trim().toLowerCase();
    const authStatus: RcMcpServer["authStatus"] =
      rawAuth === "authed" || rawAuth === "auth_needed" ? rawAuth : status === "auth_needed" ? "auth_needed" : "none";
    const enabled = typeof raw.enabled === "boolean" ? raw.enabled : !raw.disabled;
    const toolCount = Number(raw.toolCount ?? raw.tool_count ?? 0) || 0;
    const eagerToolCount = Number(raw.eagerToolCount ?? raw.eager_tool_count ?? raw.eagerCount ?? 0) || 0;
    const lazyToolCount =
      Number(raw.lazyToolCount ?? raw.lazy_tool_count ?? raw.lazyCount ?? Math.max(0, toolCount - eagerToolCount)) || 0;
    return {
      id,
      hostId,
      name,
      transport,
      scope,
      ...(typeof (raw.pluginDir ?? raw.plugin_dir) === "string" && (raw.pluginDir ?? raw.plugin_dir)
        ? { pluginDir: String(raw.pluginDir ?? raw.plugin_dir) }
        : {}),
      ...(typeof (raw.pluginName ?? raw.plugin_name) === "string" && (raw.pluginName ?? raw.plugin_name)
        ? { pluginName: String(raw.pluginName ?? raw.plugin_name) }
        : {}),
      ...(typeof (raw.projectId ?? raw.project_id) === "string" && (raw.projectId ?? raw.project_id)
        ? { projectId: String(raw.projectId ?? raw.project_id) }
        : {}),
      ...(typeof (raw.workspacePath ?? raw.workspace_path) === "string" && (raw.workspacePath ?? raw.workspace_path)
        ? { workspacePath: String(raw.workspacePath ?? raw.workspace_path) }
        : {}),
      enabled,
      status,
      ...(typeof (raw.commandSummary ?? raw.command_summary) === "string" && (raw.commandSummary ?? raw.command_summary)
        ? { commandSummary: String(raw.commandSummary ?? raw.command_summary) }
        : {}),
      ...(typeof (raw.urlHost ?? raw.url_host) === "string" && (raw.urlHost ?? raw.url_host)
        ? { urlHost: String(raw.urlHost ?? raw.url_host) }
        : {}),
      toolCount,
      eagerToolCount,
      lazyToolCount,
      resourceCount: Number(raw.resourceCount ?? raw.resource_count ?? 0) || 0,
      hasInstructions: Boolean(raw.hasInstructions ?? raw.has_instructions),
      ...(typeof (raw.hasUI ?? raw.has_ui) === "boolean" ? { hasUI: Boolean(raw.hasUI ?? raw.has_ui) } : {}),
      authStatus,
      ...(typeof (raw.oauthExpiresAt ?? raw.oauth_expires_at) === "number"
        ? { oauthExpiresAt: Number(raw.oauthExpiresAt ?? raw.oauth_expires_at) }
        : {}),
      unsetVariableCount: Number(raw.unsetVariableCount ?? raw.unset_variable_count ?? 0) || 0,
      ...(typeof (raw.lastError ?? raw.last_error ?? raw.error) === "string" && (raw.lastError ?? raw.last_error ?? raw.error)
        ? { lastError: String(raw.lastError ?? raw.last_error ?? raw.error) }
        : {}),
      ...(typeof (raw.lastConnectedAt ?? raw.last_connected_at) === "number"
        ? { lastConnectedAt: Number(raw.lastConnectedAt ?? raw.last_connected_at) }
        : {}),
      ...(typeof (raw.timeoutSeconds ?? raw.timeout_seconds) === "number"
        ? { timeoutSeconds: Number(raw.timeoutSeconds ?? raw.timeout_seconds) }
        : {}),
    };
  }

  function normalizeSkillFileErrors(raw: unknown): SkillFileErrorEntry[] {
    if (!Array.isArray(raw)) return [];
    const out: SkillFileErrorEntry[] = [];
    for (const item of raw) {
      if (!item || typeof item !== "object") continue;
      const r = item as Record<string, unknown>;
      const stem = typeof r.stem === "string" ? r.stem.trim() : "";
      const file = typeof r.file === "string" ? r.file.trim() : "";
      const error = typeof r.error === "string" ? r.error.trim() : "";
      if (!stem && !file) continue;
      out.push({
        stem: stem || file.replace(/^skills\//, "").replace(/\.js$/i, ""),
        file: file || `${stem}.js`,
        source: "global",
        editable: r.editable !== false,
        deletable: r.deletable !== false,
        error: error || "Skill file failed to load",
      });
    }
    return out;
  }

  function normalizeSkillTemplates(raw: unknown): SkillTemplateEntry[] {
    if (!Array.isArray(raw)) return [];
    const out: SkillTemplateEntry[] = [];
    for (const item of raw) {
      if (!item || typeof item !== "object") continue;
      const r = item as Record<string, unknown>;
      const stem = typeof r.stem === "string" ? r.stem.trim() : "";
      const name = typeof r.name === "string" ? r.name.trim() : stem;
      if (!stem && !name) continue;
      const rawSource = typeof r.source === "string" ? r.source.trim().toLowerCase() : "";
      if (rawSource === "plugin") continue;
      out.push({
        stem: stem || name,
        name: name || stem,
        description: typeof r.description === "string" ? r.description : "",
        ...(typeof r.mode === "string" && r.mode ? { mode: r.mode } : {}),
        source: rawSource === "builtin" ? "builtin" : "global",
        editable: Boolean(r.editable),
        deletable: Boolean(r.deletable),
      });
    }
    return out;
  }

  function normalizeConfig(c: DaemonConfigPullItem, hostId: string): RcConfig {
    const rawStorageVersion = c.storageVersion ?? c.storage_version;
    const storageVersion =
      typeof rawStorageVersion === "number" &&
      Number.isSafeInteger(rawStorageVersion) &&
      rawStorageVersion > 0
        ? rawStorageVersion
        : undefined;
    const rawSecretsConfigured = c.secretsConfigured ?? c.secrets_configured;
    const secretsConfigured =
      typeof rawSecretsConfigured === "boolean" ? rawSecretsConfigured : undefined;
    const rawSecretsLocked = c.secretsLocked ?? c.secrets_locked;
    const secretsLocked =
      typeof rawSecretsLocked === "boolean" ? rawSecretsLocked : undefined;
    const rawSecretsCount = c.secretsCount ?? c.secrets_count;
    const secretsCount =
      typeof rawSecretsCount === "number" &&
      Number.isFinite(rawSecretsCount) &&
      rawSecretsCount >= 0
        ? Math.floor(rawSecretsCount)
        : undefined;
    const rawSecretsRev = c.secretsRev ?? c.secrets_rev;
    const secretsRev =
      typeof rawSecretsRev === "number" &&
      Number.isFinite(rawSecretsRev) &&
      rawSecretsRev >= 0
        ? Math.floor(rawSecretsRev)
        : undefined;
    return {
      id: c.id || "daemon",
      revision: c.revision,
      ...(storageVersion !== undefined ? { storageVersion } : {}),
      hostId,
      lastSelection: c.lastSelection ?? c.last_selection,
      settings: c.settings && typeof c.settings === "object" ? c.settings : {},
      mcpServers: c.mcpServers ?? c.mcp_servers ?? {},
      skills: c.skills ?? {},
      skillErrors: Array.isArray(c.skillErrors) ? c.skillErrors.filter((e: unknown) => typeof e === "string") : [],
      skillFileErrors: normalizeSkillFileErrors(c.skillFileErrors ?? c.skill_file_errors),
      skillTemplates: normalizeSkillTemplates(c.skillTemplates ?? c.skill_templates),
      ...(secretsConfigured !== undefined ? { secretsConfigured } : {}),
      ...(secretsLocked !== undefined ? { secretsLocked } : {}),
      ...(secretsCount !== undefined ? { secretsCount } : {}),
      ...(secretsRev !== undefined ? { secretsRev } : {}),
      name: c.name,
    };
  }

  function buildStore(hostId: string): RcHostStore {
    const idbTracker: HostIdbTracker = { dbs: new Set<IDBDatabase>(), disposed: false };
    const mk = <T extends { id: string }>(name: string) => {
      const col = new Collection<T>({
        reactivity: solidReactivityAdapter,
        persistence: createClosingIndexedDBAdapter<T>(`rc:${hostId}:${name}`, idbTracker),
      });
      col.on("persistence.error", (error: Error) => {
        if (!idbTracker.disposed) console.warn(`[rc-sync] persistence ${name}:`, error);
      });
      return col;
    };
    const projects = mk<RcProject>("projects");
    const sessions = mk<RcSession>("sessions");
    const config = mk<RcConfig>("config");
    const plugins = mk<RcPlugin>("plugins");
    const mcps = mk<RcMcpServer>("mcps");

    const mgr = new SyncManager<{ name: string }>({
      id: `rc-${hostId}`,
      reactivity: solidReactivityAdapter,
      persistenceAdapter: (syncId) =>
        createClosingIndexedDBAdapter(`rc:${hostId}:sync:${syncId}`, idbTracker),
      onError: (o, e) => {
        if (!idbTracker.disposed) console.warn(`[rc-sync] ${o?.name}:`, e);
      },
      pull: async ({ name }) => {
        let resp: any;
        try {
          resp = await request(hostId, { type: "pull", collection: name });
        } catch (err) {
          // Older daemons do not recognize "plugins" or "mcps" pull collections:
          // degrade gracefully to empty collections without breaking syncAll().
          if (
            (name === "plugins" || name === "mcps") &&
            err instanceof Error &&
            /unknown|unsupported|not supported|invalid collection/i.test(err.message)
          ) {
            return { items: [] };
          }
          throw err;
        }
        if (!Array.isArray(resp?.items)) {
          if (name === "plugins" || name === "mcps") return { items: [] };
          throw new Error(`pull '${name}' returned no items`);
        }
        const raw = resp.items;
        if (name === "projects") {
          return { items: raw.map((p: any) => normalizeProject(p, hostId)) };
        }
        if (name === "sessions") {
          return { items: raw.map((s: any) => normalizeSession(s, hostId)) };
        }
        if (name === "plugins") {
          return { items: raw.map((p: any) => normalizePlugin(p, hostId)) };
        }
        if (name === "mcps") {
          return { items: raw.map((m: any) => normalizeMcpServer(m, hostId)) };
        }
        const items = raw.map((c: DaemonConfigPullItem) => normalizeConfig(c, hostId));
        if (items[0]) {
          const cleanedUp = await opts.onConfigPull?.(hostId, items[0]);
          if (cleanedUp === true) {
            return { items: [] };
          }
        }
        return { items };
      },
      // No client-side pushes: mutations are daemon commands; the daemon's
      // change ping pulls the corrected snapshot back down.
      push: async () => {},
      registerRemoteChange: ({ name }, onChange) => {
        const key = `${hostId}:${name}`;
        let set = changeListeners.get(key);
        if (!set) {
          set = new Set();
          changeListeners.set(key, set);
        }
        const fire = () => {
          void Promise.resolve(onChange()).catch(() => {});
        };
        set.add(fire);
        return () => {
          set.delete(fire);
        };
      },
    });
    mgr.addCollection(projects, { name: "projects" });
    mgr.addCollection(sessions, { name: "sessions" });
    mgr.addCollection(config, { name: "config" });
    mgr.addCollection(plugins, { name: "plugins" });
    mgr.addCollection(mcps, { name: "mcps" });

    const api: RcHostStore = {
      projects,
      sessions,
      config,
      plugins,
      mcps,
      syncAll: () => {
        if (!opts.isOpen()) return Promise.resolve();
        return mgr.syncAll();
      },
    };
    stores.set(hostId, { api, mgr, cols: [projects, sessions, config, plugins, mcps], idbTracker });
    return api;
  }

  function closeTrackedDbs(tracker: HostIdbTracker) {
    for (const db of [...tracker.dbs]) {
      try {
        db.close();
      } catch {}
    }
    tracker.dbs.clear();
  }

  async function disposeHost(hostId: string) {
    const entry = stores.get(hostId);
    if (!entry) return;
    stores.delete(hostId);
    entry.idbTracker.disposed = true;
    closeTrackedDbs(entry.idbTracker);
    for (const key of [...changeListeners.keys()]) {
      if (key === hostId || key.startsWith(`${hostId}:`)) changeListeners.delete(key);
    }
    for (const [id, request] of [...pending.entries()]) {
      if (request.hostId === hostId) {
        pending.delete(id);
        clearTimeout(request.timer);
        request.reject(new Error(`host '${hostId}' disposed`));
      }
    }
    await entry.mgr.dispose();
    await Promise.all(entry.cols.map((c) => c.dispose()));
    closeTrackedDbs(entry.idbTracker);
  }

  return {
    disconnect() {
      for (const request of pending.values()) {
        clearTimeout(request.timer);
        request.reject(new Error("daemon socket disconnected"));
      }
      pending.clear();
    },
    storeFor(hostId: string) {
      return stores.get(hostId)?.api ?? buildStore(hostId);
    },
    disposeHost(hostId: string) {
      return disposeHost(hostId);
    },
    disposeAll() {
      return (async () => {
        for (const hostId of [...stores.keys()]) await disposeHost(hostId);
      })();
    },
    handleMessage(msg: DaemonMessage): boolean {
      // pull responses resolve their pending request by numeric id.
      const replyId = (msg as { id?: unknown }).id;
      if (typeof replyId === "number" && pending.has(replyId)) {
        const pull = msg as PullWireMessage;
        const p = pending.get(replyId)!;
        // A reply for another host (or another tab's namespace) must NOT be
        // swallowed here: returning false lets it fall through instead of
        // resolving the wrong request. Same for a wrong COLLECTION (audit bug
        // 34): a stale id or a cross-tab id collision must never resolve a
        // projects pull with sessions items (or vice versa).
        if (!pullReplyMatches(p, pull)) return false;
        pending.delete(replyId);
        clearTimeout(p.timer);
        const relayError = typeof pull.error === "string" && pull.error
          ? pull.error
          : msg.type === "error"
            ? String(pull.message || "daemon pull failed")
            : "";
        if (relayError) p.reject(new Error(relayError));
        else if (!Array.isArray(pull.items)) p.reject(new Error("pull response was missing items"));
        else p.resolve(pull);
        return true;
      }
      // change pings wake the matching collection's sync.
      if (msg?.type === "change" && typeof msg.collection === "string" && msg.hostId) {
        const set = changeListeners.get(`${msg.hostId}:${msg.collection}`);
        if (set) for (const cb of set) cb();
        return true;
      }
      return false;
    },
  };
}
