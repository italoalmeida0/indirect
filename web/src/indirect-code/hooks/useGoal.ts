import { createEffect, createMemo, createSignal, getOwner, onCleanup } from "solid-js";
import type { DaemonCommand, DaemonMessage, WireSessionOptions } from "../daemon-protocol";
import type { GoalState, GoalSummary } from "../types";
import {
  goalStateToSummary,
  isGoalLivePhase,
  normalizeGoalState,
} from "../utils/goalEvents";

export interface GoalMutationResult {
  ok: boolean;
  goal?: GoalState | null;
  message?: string;
  error?: string;
  code?: string;
}

interface PendingGoalRequest {
  op: string;
  sessionId: string;
  prevClearedId?: string;
  resolve: (res: GoalMutationResult) => void;
  timer: ReturnType<typeof setTimeout>;
}

const GOAL_CMD_TIMEOUT_MS = 20_000;

export function createGoal(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline?: () => boolean;
  getSessionId: () => string;
  isChildView?: () => boolean;
  getModel?: () => string;
  getOptions?: () => WireSessionOptions;
  getMirrorGoal?: (sessionId: string) => GoalSummary | undefined;
  toast: (message: string, kind?: "ok" | "err") => void;
}) {
  // All signals and helpers declared strictly ABOVE createMemo (prevents Solid TDZ).
  const [goalBySession, setGoalBySession] = createSignal<Record<string, GoalState | null>>({});
  const [clearedGoalIds, setClearedGoalIds] = createSignal<Record<string, string>>({});
  const [dismissedCompleteKeys, setDismissedCompleteKeys] = createSignal<Record<string, string>>({});
  const [pendingOp, setPendingOp] = createSignal<string | null>(null);
  const [drawerOpen, setDrawerOpen] = createSignal(false);
  const [editing, setEditing] = createSignal(false);
  const [startModalOpen, setStartModalOpen] = createSignal(false);
  const [mutationError, setMutationError] = createSignal("");
  const [nowMs, setNowMs] = createSignal(Date.now());

  // Synchronous single-flight guard blocks double-clicks across pause/resume/clear/edit/extend.
  let pendingRef: string | null = null;
  const pendingReqs = new Map<string, PendingGoalRequest>();

  const isConnected = () =>
    opts.isOpen() && (opts.isHostOnline ? opts.isHostOnline() : true);

  function setSessionGoalState(sessionId: string, next: GoalState | null, authoritative = false) {
    if (!sessionId) return;
    setGoalBySession((prev) => {
      const cur = prev[sessionId];
      if (!authoritative && cur && next && cur.id === next.id && cur.revision > next.revision) {
        return prev;
      }
      if (cur === next) return prev;
      return { ...prev, [sessionId]: next };
    });
    if (!next) {
      setClearedGoalIds((prev) => {
        if (!(sessionId in prev)) return prev;
        const copy = { ...prev };
        delete copy[sessionId];
        return copy;
      });
    } else {
      setClearedGoalIds((prev) => {
        if (!prev[sessionId] || prev[sessionId] === next.id) return prev;
        const copy = { ...prev };
        delete copy[sessionId];
        return copy;
      });
    }
  }

  /** Hydrates GoalState from `session_data.session.goal` (null/absent clears stale local cache). */
  function noteSessionSnapshot(sessionId: string, rawGoal: unknown) {
    if (!sessionId) return;
    const normalized = normalizeGoalState(rawGoal);
    setSessionGoalState(sessionId, normalized, true);
  }

  /** Resolves the current GoalState for any sessionId (live WS state takes precedence over mirror). */
  function goalForSession(sessionId: string): GoalState | null {
    if (!sessionId) return null;
    const map = goalBySession();
    const clearedId = clearedGoalIds()[sessionId];
    if (sessionId in map) {
      const full = map[sessionId];
      if (!full) return null;
      if (clearedId && full.id === clearedId) return null;
      return full;
    }
    // Zero-flicker fallback to mirrored summary before full session_data hydrates.
    const sum = opts.getMirrorGoal?.(sessionId);
    if (!sum) return null;
    if (clearedId && sum.id === clearedId) return null;
    return {
      id: sum.id,
      revision: sum.revision,
      phase: sum.phase,
      ...(sum.pausedByHuman !== undefined ? { pausedByHuman: sum.pausedByHuman } : {}),
      ...(sum.objective ? { objective: sum.objective } : {}),
      ...(sum.deadlineAt ? { deadlineAt: sum.deadlineAt } : {}),
      ...(sum.totalDurationMs ? { totalDurationMs: sum.totalDurationMs } : {}),
      ...(sum.judgeRounds !== undefined ? { judgeRounds: sum.judgeRounds } : {}),
      ...(sum.maxJudgeRounds ? { maxJudgeRounds: sum.maxJudgeRounds } : {}),
    };
  }

  const activeGoal = createMemo<GoalState | null>(() => {
    if (opts.isChildView?.()) return null;
    return goalForSession(opts.getSessionId());
  });

  const completeDismissKey = createMemo(() => {
    const g = activeGoal();
    return g ? `${g.id}:${g.revision}` : "";
  });

  const isCompletedDismissed = createMemo(() => {
    const sid = opts.getSessionId();
    const g = activeGoal();
    if (!sid || !g || g.phase !== "complete") return false;
    return dismissedCompleteKeys()[sid] === `${g.id}:${g.revision}`;
  });

  const visibleGoal = createMemo<GoalState | null>(() => {
    const g = activeGoal();
    if (!g) return null;
    if (g.phase === "complete" && isCompletedDismissed()) return null;
    return g;
  });

  /** True ONLY when active or clarifying (drives the signature blue border + rotating beam). */
  const isGoalLive = createMemo(() => isGoalLivePhase(visibleGoal()?.phase));

  /** Timer hygiene: run 1s interval ONLY while viewed session has live goal with deadlineAt > 0. */
  const hasLiveDeadline = createMemo(() => {
    const g = activeGoal();
    return Boolean(
      g &&
        isGoalLivePhase(g.phase) &&
        !g.wrapUpRequested &&
        typeof g.deadlineAt === "number" &&
        g.deadlineAt > 0,
    );
  });

  /** Lightweight 15s tick while viewing a paused/blocked goal with a future deadline so countdowns stay accurate. */
  const hasPassiveDeadline = createMemo(() => {
    const g = activeGoal();
    return Boolean(
      g &&
        (g.phase === "paused" || g.phase === "blocked") &&
        typeof g.deadlineAt === "number" &&
        g.deadlineAt > nowMs(),
    );
  });

  const remainingMs = createMemo(() => {
    const g = activeGoal();
    if (!g?.deadlineAt || g.deadlineAt <= 0) return 0;
    return Math.max(0, g.deadlineAt - nowMs());
  });

  // Refresh clock immediately whenever the viewed session or goal state changes.
  createEffect(() => {
    opts.getSessionId();
    const g = activeGoal();
    void g?.id;
    void g?.phase;
    void g?.deadlineAt;
    void g?.revision;
    void g?.wrapUpRequested;
    setNowMs(Date.now());
  });

  createEffect(() => {
    const live = hasLiveDeadline();
    const passive = !live && hasPassiveDeadline();
    if (!live && !passive) return;
    setNowMs(Date.now());
    const timer = setInterval(() => setNowMs(Date.now()), live ? 1000 : 15_000);
    const onVis =
      typeof document !== "undefined"
        ? () => {
            if (!document.hidden) setNowMs(Date.now());
          }
        : null;
    if (onVis) document.addEventListener("visibilitychange", onVis);
    onCleanup(() => {
      clearInterval(timer);
      if (onVis) document.removeEventListener("visibilitychange", onVis);
    });
  });

  // Reset edit mode, details drawer, and inline error when session or goal.id changes.
  let lastScopeKey = "";
  createEffect(() => {
    const sid = opts.getSessionId();
    const gid = activeGoal()?.id || "";
    const key = `${sid}\0${gid}`;
    if (key !== lastScopeKey) {
      lastScopeKey = key;
      setDrawerOpen(false);
      setEditing(false);
      setStartModalOpen(false);
      setMutationError("");
    }
  });

  function clearPendingMap(reason: string) {
    for (const [reqId, req] of pendingReqs.entries()) {
      clearTimeout(req.timer);
      if (req.op === "clear") {
        setClearedGoalIds((prev) => {
          if (!(req.sessionId in prev)) return prev;
          const copy = { ...prev };
          delete copy[req.sessionId];
          return copy;
        });
      }
      pendingReqs.delete(reqId);
      req.resolve({ ok: false, error: reason });
    }
    pendingRef = null;
    setPendingOp(null);
  }

  function finishPending(requestId: string, res: GoalMutationResult) {
    const req = pendingReqs.get(requestId);
    if (!req) return false;
    clearTimeout(req.timer);
    pendingReqs.delete(requestId);
    if (pendingReqs.size === 0) {
      pendingRef = null;
      setPendingOp(null);
    }
    if (!res.ok && req.op === "clear") {
      setClearedGoalIds((prev) => {
        if (!(req.sessionId in prev)) return prev;
        const copy = { ...prev };
        delete copy[req.sessionId];
        return copy;
      });
    }
    req.resolve(res);
    return true;
  }

  function dispatchGoalCommand(
    op: string,
    buildCmd: (sessionId: string, requestId: string) => DaemonCommand,
    cmdOpts?: { sessionId?: string; optimisticClearGoalId?: string; silentError?: boolean },
  ): Promise<GoalMutationResult> {
    if (pendingRef) {
      return Promise.resolve({ ok: false, error: "Goal update already in progress" });
    }
    const sid = (cmdOpts?.sessionId ?? "").trim() || opts.getSessionId();
    if (!sid) {
      const err = "No active conversation";
      if (!cmdOpts?.silentError) setMutationError(err);
      return Promise.resolve({ ok: false, error: err });
    }
    if (!isConnected()) {
      const err = "Reconnect the host before updating the goal";
      if (!cmdOpts?.silentError) {
        setMutationError(err);
        opts.toast(err, "err");
      }
      return Promise.resolve({ ok: false, error: err });
    }

    const requestId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `goal_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;

    pendingRef = op;
    setPendingOp(op);
    setMutationError("");

    if (cmdOpts?.optimisticClearGoalId) {
      setClearedGoalIds((prev) => ({ ...prev, [sid]: cmdOpts.optimisticClearGoalId! }));
      setDrawerOpen(false);
      setEditing(false);
    }

    return new Promise<GoalMutationResult>((resolve) => {
      const timer = setTimeout(() => {
        const err = "Goal command timed out";
        finishPending(requestId, { ok: false, error: err });
        if (!cmdOpts?.silentError) {
          if (sid === opts.getSessionId()) setMutationError(err);
          opts.toast(err, "err");
        }
      }, GOAL_CMD_TIMEOUT_MS);

      pendingReqs.set(requestId, {
        op,
        sessionId: sid,
        prevClearedId: cmdOpts?.optimisticClearGoalId,
        resolve,
        timer,
      });

      try {
        opts.send(buildCmd(sid, requestId));
      } catch (e) {
        const err = e instanceof Error ? e.message : "Could not send goal command";
        finishPending(requestId, { ok: false, error: err });
        if (!cmdOpts?.silentError) {
          if (sid === opts.getSessionId()) setMutationError(err);
          opts.toast(err, "err");
        }
      }
    });
  }

  function setGoal(params: {
    sessionId?: string;
    prompt?: string;
    timeSpec?: string;
    replace?: boolean;
    clearDeadline?: boolean;
    deadlineAt?: number;
    totalDurationMs?: number;
    attachmentIds?: string[];
    model?: string;
    options?: WireSessionOptions;
    silentError?: boolean;
  }): Promise<GoalMutationResult> {
    const prompt = (params.prompt ?? "").trim();
    const timeSpec = (params.timeSpec ?? "").trim();
    const clearDeadline = Boolean(params.clearDeadline);
    const deadlineAt =
      !clearDeadline &&
      !timeSpec &&
      typeof params.deadlineAt === "number" &&
      Number.isFinite(params.deadlineAt) &&
      params.deadlineAt > 0
        ? Math.floor(params.deadlineAt)
        : 0;
    const totalDurationMs =
      deadlineAt > 0 &&
      typeof params.totalDurationMs === "number" &&
      Number.isFinite(params.totalDurationMs) &&
      params.totalDurationMs > 0
        ? Math.floor(params.totalDurationMs)
        : 0;
    const model = (params.model ?? "").trim() || opts.getModel?.() || "";
    const sessionOptions = params.options ?? opts.getOptions?.();
    return dispatchGoalCommand(
      "set",
      (sessionId, requestId) => ({
        type: "set_goal",
        sessionId,
        requestId,
        ...(prompt ? { prompt } : {}),
        ...(timeSpec ? { timeSpec } : {}),
        ...(params.replace ? { replace: true } : {}),
        ...(clearDeadline ? { clearDeadline: true } : {}),
        ...(deadlineAt > 0 ? { deadlineAt } : {}),
        ...(totalDurationMs > 0 ? { totalDurationMs } : {}),
        ...(params.attachmentIds?.length ? { attachmentIds: params.attachmentIds } : {}),
        ...(model ? { model } : {}),
        ...(sessionOptions
          ? { yolo: sessionOptions.access === "full", options: sessionOptions }
          : {}),
      }),
      { sessionId: params.sessionId, silentError: params.silentError },
    );
  }

  function startSessionGoal(params: {
    sessionId: string;
    prompt: string;
    timeSpec?: string;
    replace?: boolean;
    model?: string;
    options?: WireSessionOptions;
    attachmentIds?: string[];
    silentError?: boolean;
  }): Promise<GoalMutationResult> {
    return setGoal(params);
  }

  function pauseGoal(sessionId?: string): Promise<GoalMutationResult> {
    return dispatchGoalCommand(
      "pause",
      (sid, requestId) => ({
        type: "pause_goal",
        sessionId: sid,
        requestId,
      }),
      { sessionId },
    );
  }

  function resumeGoal(sessionId?: string): Promise<GoalMutationResult> {
    const model = opts.getModel?.() || "";
    return dispatchGoalCommand(
      "resume",
      (sid, requestId) => ({
        type: "resume_goal",
        sessionId: sid,
        requestId,
        ...(model ? { model } : {}),
      }),
      { sessionId },
    );
  }

  function clearGoal(sessionId?: string): Promise<GoalMutationResult> {
    const targetSid = (sessionId ?? "").trim() || opts.getSessionId();
    const curId = goalForSession(targetSid)?.id;
    return dispatchGoalCommand(
      "clear",
      (sid, requestId) => ({
        type: "clear_goal",
        sessionId: sid,
        requestId,
      }),
      { sessionId: targetSid, optimisticClearGoalId: curId },
    );
  }

  function extendGoal(deltaMs: number, sessionId?: string): Promise<GoalMutationResult> {
    if (!Number.isFinite(deltaMs) || deltaMs <= 0) {
      return Promise.resolve({ ok: false, error: "Invalid goal duration" });
    }
    const targetSid = (sessionId ?? "").trim() || opts.getSessionId();
    const g = goalForSession(targetSid);
    const now = Date.now();
    const existingDeadline =
      g && typeof g.deadlineAt === "number" && Number.isFinite(g.deadlineAt) && g.deadlineAt > 0
        ? g.deadlineAt
        : 0;
    const base = Math.max(now, existingDeadline);
    const newDeadlineAt = base + deltaMs;
    const newTotalDurationMs =
      existingDeadline > now
        ? (g?.totalDurationMs && g.totalDurationMs > 0
            ? g.totalDurationMs
            : Math.max(deltaMs, existingDeadline - (g?.createdAt || now))) + deltaMs
        : deltaMs;
    return setGoal({
      sessionId: targetSid || undefined,
      deadlineAt: newDeadlineAt,
      totalDurationMs: newTotalDurationMs,
    });
  }

  function removeDeadline(sessionId?: string): Promise<GoalMutationResult> {
    return setGoal({ sessionId, clearDeadline: true });
  }

  function refreshGoal(sessionId?: string) {
    const sid = sessionId || opts.getSessionId();
    if (!sid || !isConnected()) return;
    opts.send({ type: "get_goal", sessionId: sid });
  }

  function dismissCompleted() {
    const sid = opts.getSessionId();
    const key = completeDismissKey();
    if (!sid || !key) return;
    setDismissedCompleteKeys((prev) => ({ ...prev, [sid]: key }));
    setDrawerOpen(false);
  }

  function openDetails() {
    const g = activeGoal();
    if (!g) return;
    if (g.phase === "complete") {
      const sid = opts.getSessionId();
      if (sid) {
        setDismissedCompleteKeys((prev) => {
          if (!(sid in prev)) return prev;
          const copy = { ...prev };
          delete copy[sid];
          return copy;
        });
      }
    }
    setEditing(false);
    setDrawerOpen(true);
  }

  function closeDetails() {
    setDrawerOpen(false);
  }

  function toggleDetails() {
    if (!activeGoal()) return;
    setDrawerOpen((open) => !open);
  }

  function openEdit() {
    if (!activeGoal()) return;
    setMutationError("");
    setEditing(true);
  }

  function closeEdit() {
    setEditing(false);
    setMutationError("");
  }

  function openStartModal() {
    setStartModalOpen(true);
  }

  function closeStartModal() {
    setStartModalOpen(false);
  }

  /** Resolves live GoalSummary for any session row (live WS state takes precedence over mirror). */
  function goalSummaryFor(
    sessionId: string,
    mirrored?: GoalSummary,
  ): GoalSummary | undefined {
    const clearedId = clearedGoalIds()[sessionId];
    const map = goalBySession();
    if (sessionId in map) {
      const full = map[sessionId];
      if (!full) return undefined;
      if (clearedId && full.id === clearedId) return undefined;
      return goalStateToSummary(full);
    }
    if (!mirrored) return undefined;
    if (clearedId && mirrored.id === clearedId) return undefined;
    return mirrored;
  }

  /** Handles inbound goal_updated, goal_data, and correlated error responses. */
  function handleMessage(msg: DaemonMessage): boolean {
    if (!msg || typeof msg !== "object" || !("type" in msg)) return false;

    if (msg.type === "goal_updated") {
      const sid = typeof msg.sessionId === "string" ? msg.sessionId : "";
      if (sid) {
        const normalized = normalizeGoalState(msg.goal);
        setSessionGoalState(sid, normalized, false);
      }
      return true;
    }

    if (msg.type === "goal_data") {
      const sid = typeof msg.sessionId === "string" ? msg.sessionId : "";
      const normalized = normalizeGoalState(msg.goal);
      if (sid) {
        setSessionGoalState(sid, normalized, true);
      }
      if (msg.requestId) {
        finishPending(msg.requestId, {
          ok: true,
          goal: normalized,
          message: typeof msg.message === "string" ? msg.message : undefined,
        });
      }
      return true;
    }

    if (msg.type === "error" && typeof msg.requestId === "string" && pendingReqs.has(msg.requestId)) {
      const reqSessionId = pendingReqs.get(msg.requestId)?.sessionId || "";
      const errText =
        typeof msg.message === "string" && msg.message.trim()
          ? msg.message.trim()
          : typeof msg.error === "string" && msg.error.trim()
            ? msg.error.trim()
            : "Goal command failed";
      const errCode = typeof msg.code === "string" && msg.code.trim() ? msg.code.trim() : undefined;
      finishPending(msg.requestId, {
        ok: false,
        error: errText,
        ...(errCode ? { code: errCode } : {}),
      });
      if (reqSessionId === opts.getSessionId()) {
        setMutationError(errText);
      }
      return true;
    }

    return false;
  }

  function purgeSession(sessionId: string) {
    if (!sessionId) return;
    setGoalBySession((prev) => {
      if (!(sessionId in prev)) return prev;
      const copy = { ...prev };
      delete copy[sessionId];
      return copy;
    });
    setClearedGoalIds((prev) => {
      if (!(sessionId in prev)) return prev;
      const copy = { ...prev };
      delete copy[sessionId];
      return copy;
    });
    setDismissedCompleteKeys((prev) => {
      if (!(sessionId in prev)) return prev;
      const copy = { ...prev };
      delete copy[sessionId];
      return copy;
    });
  }

  function onDisconnected() {
    clearPendingMap("Connection lost before goal update completed");
  }

  function reset() {
    clearPendingMap("Host changed");
    setGoalBySession({});
    setClearedGoalIds({});
    setDismissedCompleteKeys({});
    setDrawerOpen(false);
    setEditing(false);
    setStartModalOpen(false);
    setMutationError("");
  }

  if (getOwner()) {
    onCleanup(() => {
      for (const req of pendingReqs.values()) {
        clearTimeout(req.timer);
      }
      pendingReqs.clear();
      pendingRef = null;
    });
  }

  return {
    goalBySession,
    activeGoal,
    visibleGoal,
    isGoalLive,
    hasLiveDeadline,
    remainingMs,
    nowMs,
    pendingOp,
    drawerOpen,
    setDrawerOpen,
    editing,
    setEditing,
    startModalOpen,
    openStartModal,
    closeStartModal,
    mutationError,
    setMutationError,
    isCompletedDismissed,
    setGoal,
    startSessionGoal,
    pauseGoal,
    resumeGoal,
    clearGoal,
    extendGoal,
    removeDeadline,
    refreshGoal,
    dismissCompleted,
    openDetails,
    closeDetails,
    toggleDetails,
    openEdit,
    closeEdit,
    goalForSession,
    goalSummaryFor,
    handleMessage,
    noteSessionSnapshot,
    purgeSession,
    onDisconnected,
    reset,
  };
}

export type GoalDomain = ReturnType<typeof createGoal>;
