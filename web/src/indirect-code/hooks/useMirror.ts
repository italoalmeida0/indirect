import { createMemo, createSignal, getOwner, onCleanup, runWithOwner } from "solid-js";
import { createDataLayer, isChildSessionKind, type RcConfig } from "../store/sessions";
import type { DaemonCommand } from "../daemon-protocol";
import { projectsByActivity, compareSessions } from "../paths";
import type { AppRecord, McpServerSummary, PluginSummary, Project, SessionSummary } from "../types";
import { arePermissionRulesEqual } from "../utils/settingsValidation";
import {
  capturePreBootCacheSnapshot,
  checkDaemonStorageVersion,
} from "../utils/storageVersionGuard";

function areSessionOptionsEqual(
  a: SessionSummary["options"],
  b: SessionSummary["options"],
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  if (
    a.effort !== b.effort ||
    a.mode !== b.mode ||
    a.access !== b.access ||
    a.skills.length !== b.skills.length
  ) {
    return false;
  }
  for (let i = 0; i < a.skills.length; i++) {
    const sa = a.skills[i]!;
    const sb = b.skills[i]!;
    if (sa.name !== sb.name || sa.usable !== sb.usable) return false;
  }
  return true;
}

function areSessionSkillsEqual(
  a: SessionSummary["skills"],
  b: SessionSummary["skills"],
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  const aKeys = Object.keys(a);
  const bKeys = Object.keys(b);
  if (aKeys.length !== bKeys.length) return false;
  for (let i = 0; i < aKeys.length; i++) {
    const k = aKeys[i]!;
    if (!(k in b)) return false;
    const va = a[k]!;
    const vb = b[k]!;
    if (va === vb) continue;
    if (typeof va !== "object" || !va || typeof vb !== "object" || !vb) {
      return false;
    }
    if (
      va.priority !== vb.priority ||
      va.active !== vb.active ||
      va.usable !== vb.usable ||
      va.once !== vb.once ||
      va.inContext !== vb.inContext ||
      va.byAI !== vb.byAI
    ) {
      return false;
    }
  }
  return true;
}

// Top-level visible user sessions ("main", omitted, and "harness_assistant").
// Only "subagent" and "swarm_worker" are hidden child sessions.
function isMainSession(s: SessionSummary): boolean {
  return !isChildSessionKind(s.kind);
}

function areSubagentCountsEqual(
  a: SessionSummary["subagentCount"],
  b: SessionSummary["subagentCount"],
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return a.running === b.running && a.total === b.total && a.needsYou === b.needsYou;
}

function areSwarmSummariesEqual(
  a: SessionSummary["swarmSummary"],
  b: SessionSummary["swarmSummary"],
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.active === b.active &&
    a.working === b.working &&
    a.total === b.total &&
    a.needsYou === b.needsYou &&
    a.stalled === b.stalled
  );
}

export function areGoalSummariesEqual(
  a: SessionSummary["goal"],
  b: SessionSummary["goal"],
): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  return (
    a.id === b.id &&
    a.revision === b.revision &&
    a.phase === b.phase &&
    a.pausedByHuman === b.pausedByHuman &&
    a.objective === b.objective &&
    a.deadlineAt === b.deadlineAt &&
    a.totalDurationMs === b.totalDurationMs &&
    a.judgeRounds === b.judgeRounds &&
    a.maxJudgeRounds === b.maxJudgeRounds
  );
}

export function areSessionsEqual(a: SessionSummary, b: SessionSummary): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.hostId === b.hostId &&
    a.cwd === b.cwd &&
    a.title === b.title &&
    a.model === b.model &&
    a.status === b.status &&
    a.pinned === b.pinned &&
    a.createdAt === b.createdAt &&
    a.updatedAt === b.updatedAt &&
    a.kind === b.kind &&
    a.parentSessionId === b.parentSessionId &&
    a.rootSessionId === b.rootSessionId &&
    a.swarmId === b.swarmId &&
    a.agentName === b.agentName &&
    a.agentRole === b.agentRole &&
    a.agentProfile === b.agentProfile &&
    a.workspaceMode === b.workspaceMode &&
    a.sourceCwd === b.sourceCwd &&
    a.swarmKilled === b.swarmKilled &&
    a.subagentKilled === b.subagentKilled &&
    a.depth === b.depth &&
    a.lastTurnStartedAt === b.lastTurnStartedAt &&
    a.lastTurnEndedAt === b.lastTurnEndedAt &&
    a.attentionSeq === b.attentionSeq &&
    a.seenSeq === b.seenSeq &&
    a.attentionKind === b.attentionKind &&
    a.todosOpen === b.todosOpen &&
    a.approvalMode === b.approvalMode &&
    a.appId === b.appId &&
    areSubagentCountsEqual(a.subagentCount, b.subagentCount) &&
    areSwarmSummariesEqual(a.swarmSummary, b.swarmSummary) &&
    areGoalSummariesEqual(a.goal, b.goal) &&
    areSessionOptionsEqual(a.options, b.options) &&
    areSessionSkillsEqual(a.skills, b.skills) &&
    arePermissionRulesEqual(a.sessionGrants, b.sessionGrants)
  );
}

export function areSessionListsEqual(
  a: SessionSummary[],
  b: SessionSummary[],
): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!areSessionsEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

export function areProjectsEqual(a: Project, b: Project): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.hostId === b.hostId &&
    a.name === b.name &&
    a.path === b.path &&
    a.createdAt === b.createdAt &&
    a.protected === b.protected &&
    a.folderStatus === b.folderStatus &&
    a.collapsed === b.collapsed &&
    a.trustState === b.trustState &&
    a.trusted === b.trusted &&
    a.trustReason === b.trustReason
  );
}

export function areProjectListsEqual(a: Project[], b: Project[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!areProjectsEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

function areStringArraysEqual(a: readonly string[], b: readonly string[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export function arePluginsEqual(a: PluginSummary, b: PluginSummary): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.hostId === b.hostId &&
    a.dir === b.dir &&
    a.name === b.name &&
    a.displayName === b.displayName &&
    a.description === b.description &&
    a.version === b.version &&
    a.author === b.author &&
    a.homepage === b.homepage &&
    a.repository === b.repository &&
    a.license === b.license &&
    a.scope === b.scope &&
    a.projectId === b.projectId &&
    a.workspacePath === b.workspacePath &&
    a.isBuiltin === b.isBuiltin &&
    a.enabled === b.enabled &&
    a.userEnabled === b.userEnabled &&
    a.manifestDisabled === b.manifestDisabled &&
    a.status === b.status &&
    a.hasLogo === b.hasLogo &&
    a.logoHash === b.logoHash &&
    a.hasReadme === b.hasReadme &&
    a.counts.mcps === b.counts.mcps &&
    a.counts.skills === b.counts.skills &&
    a.counts.rules === b.counts.rules &&
    a.counts.hooks === b.counts.hooks &&
    a.errorCount === b.errorCount &&
    a.warningCount === b.warningCount &&
    a.unsetVariableCount === b.unsetVariableCount &&
    a.source === b.source &&
    a.sourceRef === b.sourceRef &&
    a.installedAt === b.installedAt &&
    a.updatedAt === b.updatedAt &&
    areStringArraysEqual(a.suggestedPrompts, b.suggestedPrompts) &&
    areStringArraysEqual(a.keywords, b.keywords)
  );
}

export function arePluginListsEqual(a: PluginSummary[], b: PluginSummary[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!arePluginsEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

export function areMcpServersEqual(a: McpServerSummary, b: McpServerSummary): boolean {
  if (a === b) return true;
  return (
    a.id === b.id &&
    a.hostId === b.hostId &&
    a.name === b.name &&
    a.transport === b.transport &&
    a.scope === b.scope &&
    a.pluginDir === b.pluginDir &&
    a.pluginName === b.pluginName &&
    a.projectId === b.projectId &&
    a.workspacePath === b.workspacePath &&
    a.enabled === b.enabled &&
    a.status === b.status &&
    a.commandSummary === b.commandSummary &&
    a.urlHost === b.urlHost &&
    a.toolCount === b.toolCount &&
    a.eagerToolCount === b.eagerToolCount &&
    a.lazyToolCount === b.lazyToolCount &&
    a.resourceCount === b.resourceCount &&
    a.hasInstructions === b.hasInstructions &&
    a.hasUI === b.hasUI &&
    a.authStatus === b.authStatus &&
    a.oauthExpiresAt === b.oauthExpiresAt &&
    a.unsetVariableCount === b.unsetVariableCount &&
    a.lastError === b.lastError &&
    a.lastConnectedAt === b.lastConnectedAt &&
    a.timeoutSeconds === b.timeoutSeconds
  );
}

export function areMcpServerListsEqual(a: McpServerSummary[], b: McpServerSummary[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!areMcpServersEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

function areAppsEqual(a: AppRecord, b: AppRecord): boolean {
  if (a === b) return true;
  if (
    a.id !== b.id ||
    a.hostId !== b.hostId ||
    a.name !== b.name ||
    a.description !== b.description ||
    a.category !== b.category ||
    a.icon !== b.icon ||
    a.iconSvg !== b.iconSvg ||
    a.accent !== b.accent ||
    a.sessionId !== b.sessionId ||
    a.phase !== b.phase ||
    a.hasBackend !== b.hasBackend ||
    a.backendMode !== b.backendMode ||
    a.runtimeStatus !== b.runtimeStatus ||
    a.buildHash !== b.buildHash ||
    a.version !== b.version ||
    a.hasSnapshot !== b.hasSnapshot ||
    a.pendingApproval !== b.pendingApproval ||
    a.lastError !== b.lastError ||
    a.memoryMb !== b.memoryMb ||
    a.createdAt !== b.createdAt ||
    a.updatedAt !== b.updatedAt ||
    a.lastOpenedAt !== b.lastOpenedAt
  ) {
    return false;
  }
  return (
    areJsonValuesEqual(a.capabilities, b.capabilities) &&
    areJsonValuesEqual(a.requestedCapabilities, b.requestedCapabilities) &&
    areJsonValuesEqual(a.schedules, b.schedules) &&
    areJsonValuesEqual(a.buildProgress, b.buildProgress)
  );
}

function areAppListsEqual(a: AppRecord[], b: AppRecord[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (!areAppsEqual(a[i]!, b[i]!)) return false;
  }
  return true;
}

function areJsonValuesEqual(a: unknown, b: unknown): boolean {
  if (Object.is(a, b)) return true;
  if (typeof a !== "object" || typeof b !== "object" || a === null || b === null) {
    return false;
  }
  const aIsArr = Array.isArray(a);
  if (aIsArr !== Array.isArray(b)) return false;
  if (aIsArr) {
    const arrA = a as unknown[];
    const arrB = b as unknown[];
    if (arrA.length !== arrB.length) return false;
    for (let i = 0; i < arrA.length; i++) {
      if (!areJsonValuesEqual(arrA[i], arrB[i])) return false;
    }
    return true;
  }
  const recA = a as Record<string, unknown>;
  const recB = b as Record<string, unknown>;
  const keysA = Object.keys(recA);
  const keysB = Object.keys(recB);
  let countA = 0;
  for (let i = 0; i < keysA.length; i++) {
    const k = keysA[i]!;
    const va = recA[k];
    if (va === undefined) continue;
    countA++;
    if (!Object.prototype.hasOwnProperty.call(recB, k) || !areJsonValuesEqual(va, recB[k])) {
      return false;
    }
  }
  let countB = 0;
  for (let i = 0; i < keysB.length; i++) {
    if (recB[keysB[i]!] !== undefined) countB++;
  }
  return countA === countB;
}

export function areConfigDocsEqual(a: RcConfig | null, b: RcConfig | null): boolean {
  if (a === b) return true;
  if (!a || !b) return false;
  if (
    a.id !== b.id ||
    a.hostId !== b.hostId ||
    a.revision !== b.revision ||
    a.storageVersion !== b.storageVersion ||
    a.name !== b.name ||
    a.secretsConfigured !== b.secretsConfigured ||
    a.secretsLocked !== b.secretsLocked ||
    a.secretsCount !== b.secretsCount ||
    a.secretsRev !== b.secretsRev
  ) {
    return false;
  }
  return areJsonValuesEqual(a, b);
}

function reuseEqualItems<T>(
  prev: readonly T[],
  next: T[],
  keyOf: (item: T) => string,
  equals: (a: T, b: T) => boolean,
): T[] {
  if (prev.length === 0) return next;
  if (next.length === 0) return [];
  const byKey = new Map<string, T>();
  for (let i = 0; i < prev.length; i++) {
    const item = prev[i]!;
    byKey.set(keyOf(item), item);
  }
  let sameOrderAndRefs = prev.length === next.length;
  const out = new Array<T>(next.length);
  for (let i = 0; i < next.length; i++) {
    const item = next[i]!;
    const old = byKey.get(keyOf(item));
    if (old && equals(old, item)) {
      out[i] = old;
      if (sameOrderAndRefs && prev[i] !== old) sameOrderAndRefs = false;
    } else {
      out[i] = item;
      sameOrderAndRefs = false;
    }
  }
  return sameOrderAndRefs ? (prev as T[]) : out;
}

export interface SessionTitleOverride {
  title: string;
  baseTitle: string;
}

/**
 * Reconciles transient `session_renamed` title overrides against an authoritative
 * SignalDB session snapshot.
 *
 * - When `baseTitle === ""` (event arrived before the session existed in the mirror),
 *   ONLY empty or `"New conversation"` placeholder titles may be replaced; any
 *   non-placeholder authoritative title wins cleanly and prunes the override.
 * - Once the mirror matches `ov.title` or advances to a distinct non-placeholder
 *   title, the override is returned in `pruneKeys` so stale overrides never linger.
 */
export function reconcileSessionTitleOverrides(
  hid: string,
  list: SessionSummary[],
  overrides: Record<string, SessionTitleOverride>,
): { sessions: SessionSummary[]; pruneKeys: string[] } {
  if (Object.keys(overrides).length === 0) return { sessions: list, pruneKeys: [] };
  let changed = false;
  const pruneKeys: string[] = [];
  const out = list.map((s) => {
    const key = `${hid}:${s.id}`;
    const ov = overrides[key];
    if (!ov) return s;
    const isPlaceholder = s.title === "" || s.title === "New conversation";
    // Authoritative mirror caught up to the renamed title: mirror wins & prune.
    if (s.title === ov.title) {
      pruneKeys.push(key);
      return s;
    }
    const matchesPrior =
      ov.baseTitle === ""
        ? isPlaceholder
        : s.title === ov.baseTitle || isPlaceholder;
    if (!matchesPrior) {
      // Authoritative mirror has a distinct non-placeholder title: mirror wins & prune.
      pruneKeys.push(key);
      return s;
    }
    changed = true;
    return { ...s, title: ov.title };
  });
  return { sessions: changed ? out : list, pruneKeys };
}

/** SignalDB mirror (sessions/projects/config per host). The page never
 * owns this data — the daemon does (extracted verbatim from RemoteCodePage). */
export function createMirror(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getHostId: () => string;
}) {
  // Capture browser cache state before SignalDB initializes any per-host
  // IndexedDB databases so brand-new browsers stamp storageVersion silently.
  const preBootSnapshot = capturePreBootCacheSnapshot();
  const dataLayer = createDataLayer({
    send: (payload) => opts.send(payload),
    isOpen: opts.isOpen,
    onConfigPull: async (hostId, cfg) => {
      let cleanupTriggered = false;
      const res = await checkDaemonStorageVersion(hostId, cfg?.storageVersion, {
        preBootSnapshot,
        onBeforeCleanup: () => {
          cleanupTriggered = true;
          return dataLayer.disposeAll();
        },
      });
      return cleanupTriggered || res.action === "reloaded";
    },
  });
  const store = createMemo(() => {
    const hid = opts.getHostId();
    return hid ? dataLayer.storeFor(hid) : null;
  });
  // Fast transient title overrides from `session_renamed` WS events so
  // auto-title / explicit rename renders instantaneously before the debounced
  // 300ms `change: sessions` mirror pull arrives. Automatically yields to any
  // newer authoritative mirrored title and prunes settled entries.
  const [titleOverrides, setTitleOverrides] = createSignal<
    Record<string, SessionTitleOverride>
  >({});

  function patchSessionTitle(hostId: string, sessionId: string, title: string) {
    const hid = (hostId || opts.getHostId() || "").trim();
    const sid = (sessionId || "").trim();
    const clean = (title || "").trim();
    if (!hid || !sid || !clean) return;
    const st = dataLayer.storeFor(hid);
    const existing = st.sessions.findOne({ id: sid, hostId: hid });
    const baseTitle = existing?.title ?? "";
    setTitleOverrides((prev) => ({
      ...prev,
      [`${hid}:${sid}`]: { title: clean, baseTitle },
    }));
  }

  function clearSessionTitleOverride(hostId: string, sessionId: string) {
    const key = `${hostId}:${sessionId}`;
    setTitleOverrides((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      return next;
    });
  }

  function schedulePruneOverrides(
    keys: string[],
    snapshot: Record<string, SessionTitleOverride>,
  ) {
    if (keys.length === 0) return;
    queueMicrotask(() => {
      setTitleOverrides((prev) => {
        let next: Record<string, SessionTitleOverride> | null = null;
        for (const k of keys) {
          if (k in prev && prev[k] === snapshot[k]) {
            if (!next) next = { ...prev };
            delete next[k];
          }
        }
        return next ?? prev;
      });
    });
  }

  function applyTitleOverrides(hid: string, list: SessionSummary[]): SessionSummary[] {
    const overrides = titleOverrides();
    const { sessions: nextSessions, pruneKeys } = reconcileSessionTitleOverrides(
      hid,
      list,
      overrides,
    );
    if (pruneKeys.length > 0) {
      schedulePruneOverrides(pruneKeys, overrides);
    }
    return nextSessions;
  }

  // Compare complete summaries structurally (avoids multi-MB JSON.stringify):
  // timestamps alone do not change for every mutation (project rename, session
  // options, pin/status updates). Also structurally share unchanged per-item
  // references because SignalDB `.fetch()` deep-clones every doc on any write.
  const sessions = createMemo<SessionSummary[]>((prev) => {
    const st = store();
    if (!st) return prev.length === 0 ? prev : [];
    const hid = opts.getHostId();
    const rows = st.sessions
      .find({ hostId: hid })
      .fetch()
      .filter(isMainSession)
      .sort(compareSessions);
    const next = applyTitleOverrides(hid, rows);
    return reuseEqualItems(prev, next, (s) => s.id, areSessionsEqual);
  }, [], { equals: areSessionListsEqual });
  const projects = createMemo<Project[]>((prev) => {
    const st = store();
    if (!st) return prev.length === 0 ? prev : [];
    const nonAppSessions = sessions().filter((s) => !s.appId && s.kind !== "app_builder");
    const next = projectsByActivity(st.projects.find({ hostId: opts.getHostId() }).fetch(), nonAppSessions);
    return reuseEqualItems(prev, next, (p) => p.id, areProjectsEqual);
  }, [], { equals: areProjectListsEqual });
  const configDoc = createMemo<RcConfig | null>(() => {
    const st = store();
    if (!st) return null;
    return st.config.find({ hostId: opts.getHostId() }).fetch()[0] ?? null;
  }, null, { equals: areConfigDocsEqual });
  const plugins = createMemo<PluginSummary[]>((prev) => {
    const st = store();
    if (!st) return prev.length === 0 ? prev : [];
    const next = st.plugins
      .find({ hostId: opts.getHostId() })
      .fetch()
      .slice()
      .sort((a, b) => a.displayName.localeCompare(b.displayName) || a.dir.localeCompare(b.dir));
    return reuseEqualItems(prev, next, (p) => p.id || p.dir, arePluginsEqual);
  }, [], { equals: arePluginListsEqual });
  const mcps = createMemo<McpServerSummary[]>((prev) => {
    const st = store();
    if (!st) return prev.length === 0 ? prev : [];
    const next = st.mcps
      .find({ hostId: opts.getHostId() })
      .fetch()
      .slice()
      .sort((a, b) => a.name.localeCompare(b.name) || a.id.localeCompare(b.id));
    return reuseEqualItems(prev, next, (m) => m.id, areMcpServersEqual);
  }, [], { equals: areMcpServerListsEqual });
  const apps = createMemo<AppRecord[]>((prev) => {
    const st = store();
    if (!st) return prev.length === 0 ? prev : [];
    const next = st.apps
      .find({ hostId: opts.getHostId() })
      .fetch()
      .slice()
      .sort(
        (a, b) =>
          (b.updatedAt || b.createdAt) - (a.updatedAt || a.createdAt) ||
          a.name.localeCompare(b.name) ||
          a.id.localeCompare(b.id),
      );
    return reuseEqualItems(prev, next, (a) => a.id, areAppsEqual);
  }, [], { equals: areAppListsEqual });

  const mirrorOwner = getOwner();
  const hostSessionsMemos = new Map<string, () => SessionSummary[]>();
  const hostSessionsIndexMemos = new Map<string, () => Map<string, SessionSummary>>();

  function sessionsForHost(hostId: string): SessionSummary[] {
    if (!hostId) return [];
    if (!mirrorOwner) {
      return dataLayer.storeFor(hostId).sessions.find({ hostId }).fetch().filter(isMainSession);
    }
    let memo = hostSessionsMemos.get(hostId);
    if (!memo) {
      memo = runWithOwner(mirrorOwner, () =>
        createMemo<SessionSummary[]>(
          (prev) => {
            const next = dataLayer
              .storeFor(hostId)
              .sessions.find({ hostId })
              .fetch()
              .filter(isMainSession);
            return reuseEqualItems(prev, next, (s) => s.id, areSessionsEqual);
          },
          [],
          { equals: areSessionListsEqual },
        ),
      )!;
      hostSessionsMemos.set(hostId, memo);
    }
    return memo();
  }

  function sessionById(hostId: string, sessionId: string): SessionSummary | undefined {
    if (!hostId || !sessionId) return undefined;
    if (!mirrorOwner) {
      const hit = dataLayer.storeFor(hostId).sessions.findOne({ id: sessionId, hostId });
      return hit && isMainSession(hit) ? hit : undefined;
    }
    let indexMemo = hostSessionsIndexMemos.get(hostId);
    if (!indexMemo) {
      indexMemo = runWithOwner(mirrorOwner, () =>
        createMemo(() => {
          const map = new Map<string, SessionSummary>();
          for (const s of sessionsForHost(hostId)) map.set(s.id, s);
          return map;
        }),
      )!;
      hostSessionsIndexMemos.set(hostId, indexMemo);
    }
    return indexMemo().get(sessionId);
  }

  function configForHost(hostId: string) {
    if (!hostId) return null;
    return dataLayer.storeFor(hostId).config.find({ hostId }).fetch()[0] ?? null;
  }

  onCleanup(() => {
    hostSessionsMemos.clear();
    hostSessionsIndexMemos.clear();
    dataLayer.disconnect();
    void dataLayer.disposeAll();
  });

  return {
    dataLayer,
    store,
    sessions,
    sessionsForHost,
    sessionById,
    configForHost,
    projects,
    configDoc,
    plugins,
    mcps,
    apps,
    patchSessionTitle,
    clearSessionTitleOverride,
  };
}

export type Mirror = ReturnType<typeof createMirror>;
