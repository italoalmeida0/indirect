import { createSignal, getOwner, onCleanup } from "solid-js";
import type { DaemonMessage } from "../daemon-protocol";
import type { RemoteHostDto } from "../../api";
import type { ActivePresence } from "../utils/activePresence";
import { isChildSessionKind, type SessionKind } from "../store/sessions";

/**
 * Turn-end browser notification (Camada A: at least one tab open).
 *
 * Triggers:
 * - `session_status: idle` for a turn we saw running — finishTurn() is the
 *   only real turn end. `turn_end` agent events fire per model step, so they
 *   only enrich the text (done/error/cancelled), never notify by themselves.
 * - `tool_approval_request` / `question_request` — the turn PAUSES waiting
 *   for the user (approval or answers). Deduped per call/question id.
 * - `turn_end` with error and NO `retry` following — the turn died waiting
 *   on nothing (a retry means it continues alone: silence).
 *
 * Runs BEFORE the page's active-host filter so turns on any host/session
 * notify (user decision). Click focuses the window and navigates to the
 * finished session.
 */

export type TurnDisposition =
  | "done"
  | "error"
  | "cancelled"
  | "approval"
  | "question"
  | "goal_complete"
  | "goal_blocked"
  | "goal_time_limited";

export interface TurnNotifyTarget {
  hostId: string;
  sessionId: string;
  title: string;
  hostName: string;
  disposition: TurnDisposition;
}

const MASTER_KEY = "llmgw-rc-turn-notify";
const SOUND_KEY = "llmgw-rc-turn-sound";

export function isTurnNotifyEnabled(): boolean {
  try {
    return localStorage.getItem(MASTER_KEY) !== "0";
  } catch {
    return true;
  }
}

export function setTurnNotifyEnabled(v: boolean): void {
  try {
    localStorage.setItem(MASTER_KEY, v ? "1" : "0");
  } catch {}
}

export function isTurnSoundEnabled(): boolean {
  try {
    return localStorage.getItem(SOUND_KEY) !== "0";
  } catch {
    return true;
  }
}

export function setTurnSoundEnabled(v: boolean): void {
  try {
    localStorage.setItem(SOUND_KEY, v ? "1" : "0");
  } catch {}
}

function openActionPhrase(): string {
  try {
    if (
      typeof window !== "undefined" &&
      typeof window.matchMedia === "function" &&
      window.matchMedia("(pointer: coarse)").matches
    ) {
      return "tap to open";
    }
  } catch {}
  return "click to open";
}

/** Pure text builder (unit-tested without Notification). */
export function turnNotifyText(t: Pick<TurnNotifyTarget, "title" | "hostName" | "disposition">): {
  title: string;
  body: string;
} {
  const title =
    t.disposition === "error"
      ? `Turn failed — ${t.title}`
      : t.disposition === "cancelled"
        ? `Turn cancelled — ${t.title}`
        : t.disposition === "approval"
          ? `Approval needed — ${t.title}`
          : t.disposition === "question"
            ? `Your answer needed — ${t.title}`
            : t.disposition === "goal_complete"
              ? `Goal completed — ${t.title}`
              : t.disposition === "goal_blocked"
                ? `Goal blocked — ${t.title}`
                : t.disposition === "goal_time_limited"
                  ? `Goal time limit reached — ${t.title}`
                  : `Turn finished — ${t.title}`;
  return { title, body: `${t.hostName} · ${openActionPhrase()}` };
}

/** Short random suffix so each notification is a NEW one (reusing a tag
 * would replace the previous instead of stacking). Keeps the
 * host:session prefix for grouping. */
export function notifyTag(prefix: string, hostId: string, sessionId: string): string {
  const rand = Math.floor(Math.random() * 0xffffff)
    .toString(16)
    .padStart(6, "0");
  return `${prefix}-${hostId}-${sessionId}-${rand}`;
}
function playChime(): void {
  try {
    const win =
      typeof window !== "undefined"
        ? (window as Window & { AudioContext?: typeof AudioContext; webkitAudioContext?: typeof AudioContext })
        : undefined;
    const Ctx =
      win?.AudioContext ||
      win?.webkitAudioContext ||
      (typeof AudioContext !== "undefined" ? AudioContext : undefined);
    if (!Ctx) return;
    const ctx: AudioContext = new Ctx();
    void ctx.resume?.().catch(() => {});
    const osc = ctx.createOscillator();
    const gain = ctx.createGain();
    osc.type = "sine";
    osc.frequency.value = 880;
    gain.gain.setValueAtTime(0.0001, ctx.currentTime);
    gain.gain.exponentialRampToValueAtTime(0.25, ctx.currentTime + 0.02);
    gain.gain.exponentialRampToValueAtTime(0.0001, ctx.currentTime + 0.35);
    osc.connect(gain).connect(ctx.destination);
    osc.start();
    osc.stop(ctx.currentTime + 0.4);
    osc.onended = () => void ctx.close().catch(() => {});
  } catch {}
}

/** Mirror rows the notifier reads: base mode plus the session skill map
 * (the v5 wire mode is only "agentic" | "talk", so the primary skill name
 * is what still tells Plan/Learning/Talk apart). */
export interface NotifySession {
  id: string;
  title: string;
  hostId?: string;
  kind?: SessionKind;
  parentSessionId?: string;
  options?: { mode?: string };
  skills?: Record<string, { priority?: number; active?: boolean }>;
  goal?: { id?: string; phase?: string };
  subagentCount?: { running?: number; needsYou?: number };
  swarmSummary?: { active?: boolean; working?: number; needsYou?: number };
}

/** Optional skill lookup so turn-end silencing reads daemon `silentNotify` metadata. */
export type NotifySkillLookup = (
  name: string,
  hostId?: string,
) => { silentNotify?: boolean } | undefined;

/** The primary skill is the lowest-priority active entry (first in the
 * selection). */
function primarySkillName(session: NotifySession | undefined): string | undefined {
  let best: { name: string; priority: number } | undefined;
  for (const [name, st] of Object.entries(session?.skills || {})) {
    if (!st || st.active === false) continue;
    const priority = typeof st.priority === "number" ? st.priority : 0;
    if (!best || priority < best.priority) best = { name, priority };
  }
  return best?.name;
}

/** Whether a finished turn on this session deserves a notification.
 *
 * Talk-mode sessions and sessions whose active primary skill declares
 * `silentNotify: true` stay silent because they are watched up-close.
 * An empty mode or a session not in the mirror yet notifies: better loud
 * than silent. */
export function notifiesOnTurnEnd(
  session: NotifySession | undefined,
  lookupSkill?: NotifySkillLookup,
): boolean {
  if (!session) return true;
  const mode = (session.options?.mode || "").toLowerCase();
  if (!mode) return true;
  if (mode === "talk") return false;
  const primary = primarySkillName(session);
  if (!primary) return true;
  return !lookupSkill?.(primary, session.hostId)?.silentNotify;
}

function turnToastLabel(disposition: TurnDisposition): string {
  switch (disposition) {
    case "error":
      return "Turn failed";
    case "cancelled":
      return "Turn cancelled";
    case "approval":
      return "Approval needed";
    case "question":
      return "Your answer needed";
    case "goal_complete":
      return "Goal completed";
    case "goal_blocked":
      return "Goal blocked";
    case "goal_time_limited":
      return "Goal time limit reached";
    default:
      return "Turn finished";
  }
}

export function createTurnNotify(opts: {
  hosts: () => RemoteHostDto[];
  sessions: () => NotifySession[];
  sessionsForHost?: (hostId: string) => NotifySession[];
  sessionById?: (hostId: string, sessionId: string) => NotifySession | undefined;
  lookupSkill?: NotifySkillLookup;
  toast: (message: string, kind?: "ok" | "err") => void;
  onOpenSession: (hostId: string, sessionId: string) => void;
  activeHostId?: () => string;
  activeSessionId?: () => string;
  isViewportActive?: () => boolean;
  /** High-precision browser presence tracker (visibility + focus + recent activity). */
  activePresence?: ActivePresence;
  /** Full active-viewing predicate for a target host+session (overrides simpler checks). */
  isActivelyViewingSession?: (hostId: string, sessionId: string) => boolean;
  /** Optional predicate identifying child/worker sessions so turn-end noise stays silent. */
  isChildSession?: (hostId: string, sessionId: string) => boolean;
  /** Injectable sound player for deterministic testing (default: Web Audio chime). */
  playSound?: () => void;
}) {
  const [notifyOn, setNotifyOn] = createSignal(isTurnNotifyEnabled());
  const [soundOn, setSoundOn] = createSignal(isTurnSoundEnabled());
  const [permission, setPermission] = createSignal<
    typeof Notification.permission | "unsupported"
  >(typeof Notification === "undefined" ? "unsupported" : Notification.permission);

  /** Turns currently running, keyed `hostId:sessionId`. */
  const running = new Map<string, TurnDisposition>();
  /** Already-notified wait prompts, keyed `hostId:sessionId:callOrQuestionId`. */
  const notifiedWaits = new Set<string>();
  /** Last observed Goal phase per `hostId:sessionId` to detect terminal transitions. */
  const lastGoalPhase = new Map<string, string>();
  /** Already-notified Goal terminal transitions, keyed `hostId:sessionId:goalId:rev:phase`. */
  const notifiedGoalTransitions = new Set<string>();
  /** Timestamp of recent Goal terminal notification per `hostId:sessionId` to suppress trailing "Turn finished" duplicates. */
  const recentGoalTerminalAt = new Map<string, number>();
  const GOAL_TERMINAL_DEDUP_MS = 5_000;
  /** Pending fatal error per turn (cleared when a `retry` shows it continues). */
  const pendingFatal = new Map<string, string>();
  /** Watchdog timers for stalled-after-error turns. */
  const fatalTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const FATAL_STALL_MS = 10_000;

  function clearFatal(key: string): void {
    pendingFatal.delete(key);
    const t = fatalTimers.get(key);
    if (t !== undefined) {
      clearTimeout(t);
      fatalTimers.delete(key);
    }
  }

  /** turn_end with error and no retry: the turn may be stalled. If nothing
   * resumes it within FATAL_STALL_MS, notify (sound included). */
  function watchFatal(hostId: string, sessionId: string, key: string, error: string): void {
    clearFatal(key);
    pendingFatal.set(key, error);
    fatalTimers.set(
      key,
      setTimeout(() => {
        fatalTimers.delete(key);
        if (!pendingFatal.has(key)) return;
        pendingFatal.delete(key);
        // Still stalled: idle would have notified already (running entry
        // gone); only notify when the turn never closed.
        if (!running.has(key)) return;
        running.delete(key);
        const { hostName, title } = resolveNames(hostId, sessionId);
        showNotification({ hostId, sessionId, title, hostName, disposition: "error" });
      }, FATAL_STALL_MS),
    );
  }

  function setEnabled(v: boolean): void {
    setTurnNotifyEnabled(v);
    setNotifyOn(v);
    if (v) void ensurePermission();
  }

  function setSound(v: boolean): void {
    setTurnSoundEnabled(v);
    setSoundOn(v);
  }

  async function ensurePermission(): Promise<boolean> {
    if (typeof Notification === "undefined") {
      setPermission("unsupported");
      return false;
    }
    if (Notification.permission === "granted") {
      setPermission("granted");
      return true;
    }
    if (Notification.permission === "denied") {
      setPermission("denied");
      return false;
    }
    try {
      const res = await Notification.requestPermission();
      setPermission(res);
      return res === "granted";
    } catch {
      return false;
    }
  }

  function findSession(hostId: string, sessionId: string): NotifySession | undefined {
    if (opts.activeHostId && opts.activeHostId() === hostId) {
      const activeHit = opts.sessions().find((s) => s.id === sessionId && (!s.hostId || s.hostId === hostId));
      if (activeHit) return activeHit;
    }
    if (opts.sessionById) {
      const hit = opts.sessionById(hostId, sessionId);
      if (hit) return hit;
    }
    if (opts.sessionsForHost) {
      const hit = opts.sessionsForHost(hostId).find((s) => s.id === sessionId);
      if (hit) return hit;
    }
    return opts.sessions().find((s) => s.id === sessionId && (!s.hostId || s.hostId === hostId));
  }

  function resolveNames(hostId: string, sessionId: string): { hostName: string; title: string } {
    const host = opts.hosts().find((h) => h.id === hostId);
    const session = findSession(hostId, sessionId);
    return {
      hostName: host?.name || host?.hostname || "host",
      title: session?.title || "Conversation",
    };
  }

  /** Workspace (Build/Plan) turns notify; Talk/Learning stay silent. See
   * notifiesOnTurnEnd for how the primary skill and the base mode combine. */
  function shouldNotify(hostId: string, sessionId: string): boolean {
    const session = findSession(hostId, sessionId);
    const resolved = session && !session.hostId ? { ...session, hostId } : session;
    return notifiesOnTurnEnd(resolved, opts.lookupSkill);
  }

  /** Whether the user is actively viewing this exact host+session right now. */
  function isActivelyViewing(hostId: string, sessionId: string): boolean {
    if (!hostId || !sessionId) return false;
    if (opts.isActivelyViewingSession) {
      return opts.isActivelyViewingSession(hostId, sessionId);
    }
    if (!opts.activeHostId || !opts.activeSessionId) return false;
    if (opts.activePresence) {
      return opts.activePresence.isActivelyViewingSession(hostId, sessionId, {
        activeHostId: opts.activeHostId,
        activeSessionId: opts.activeSessionId,
      });
    }
    if (opts.activeHostId() !== hostId || opts.activeSessionId() !== sessionId) return false;
    if (opts.isViewportActive) {
      return opts.isViewportActive();
    }
    return (
      typeof document !== "undefined" &&
      (document.visibilityState ?? "visible") === "visible" &&
      (typeof document.hasFocus !== "function" || document.hasFocus())
    );
  }

  function emitFallbackToast(target: TurnNotifyTarget): void {
    const prefix = turnToastLabel(target.disposition);
    const text = target.title ? `${prefix}: ${target.title}` : prefix;
    const isErr =
      target.disposition === "error" ||
      target.disposition === "goal_blocked" ||
      target.disposition === "goal_time_limited";
    opts.toast(text, isErr ? "err" : "ok");
  }

  const triggerSound = opts.playSound ?? playChime;

  function showNotification(target: TurnNotifyTarget, isTest = false): void {
    const isGoalTerminal =
      target.disposition === "goal_complete" ||
      target.disposition === "goal_blocked" ||
      target.disposition === "goal_time_limited";
    // Interactive modes (learning/talk) are watched up-close: stay silent on normal turns.
    if (!isTest && !isGoalTerminal && !shouldNotify(target.hostId, target.sessionId)) return;
    // User is actively looking at / interacting with this exact host+session:
    // suppress OS popup, fallback toast, AND sound chime (the finished reply,
    // ApprovalCard, or QuestionModal is already right in front of them).
    if (!isTest && isActivelyViewing(target.hostId, target.sessionId)) return;
    const { title, body } = turnNotifyText(target);
    const go = () => opts.onOpenSession(target.hostId, target.sessionId);
    if (typeof Notification !== "undefined" && Notification.permission === "granted") {
      try {
        const tag =
          target.disposition === "approval" || target.disposition === "question"
            ? notifyTag("wait", target.hostId, target.sessionId)
            : isGoalTerminal
              ? notifyTag("goal", target.hostId, target.sessionId)
              : notifyTag("turn", target.hostId, target.sessionId);
        const n = new Notification(title, { body, tag, icon: "/indirect-icon.svg" });
        n.onclick = () => {
          try {
            window.focus();
          } catch {}
          if (!isTest) go();
          n.close();
        };
      } catch {
        emitFallbackToast(target);
      }
    } else {
      emitFallbackToast(target);
    }
    if (soundOn()) triggerSound();
  }

  function isChildEnvelope(hostId: string, msg: Record<string, unknown>, sessionId: string): boolean {
    const kind = msg.sessionKind ?? msg.session_kind;
    if (isChildSessionKind(kind)) return true;
    const parentId = msg.parentSessionId ?? msg.parent_session_id;
    if (typeof parentId === "string" && parentId.trim() !== "") return true;
    if (opts.isChildSession?.(hostId, sessionId)) return true;
    const found = findSession(hostId, sessionId);
    if (found && (isChildSessionKind(found.kind) || Boolean(found.parentSessionId))) {
      return true;
    }
    return false;
  }

  function resolveWaitParentSessionId(msg: Record<string, unknown>, fallbackSessionId: string): string {
    const rootId = msg.rootSessionId ?? msg.root_session_id;
    if (typeof rootId === "string" && rootId.trim()) return rootId.trim();
    const parentId = msg.parentSessionId ?? msg.parent_session_id;
    if (typeof parentId === "string" && parentId.trim()) return parentId.trim();
    return fallbackSessionId;
  }

  function notifyWait(
    hostId: string,
    sessionId: string,
    waitId: string,
    disposition: "approval" | "question",
    detail: string,
    agentName?: string,
  ): boolean {
    const key = `${hostId}:${sessionId}:${waitId}`;
    if (notifiedWaits.has(key)) return false;
    notifiedWaits.add(key);
    if (notifiedWaits.size > 500) {
      const first = notifiedWaits.values().next();
      if (!first.done) notifiedWaits.delete(first.value);
    }
    const { hostName, title } = resolveNames(hostId, sessionId);
    const displayTitle = agentName ? `${agentName} · ${title}` : title;
    showNotification({
      hostId,
      sessionId,
      title: displayTitle,
      hostName,
      disposition,
    });
    void detail;
    return true;
  }

  /**
   * Feed every inbound daemon message BEFORE the active-host filter.
   * Returns true when the message was a turn boundary (for tests).
   */
  function noteMessage(msg: DaemonMessage): boolean {
    if (!notifyOn()) return false;
    if (!msg || typeof msg !== "object" || !("type" in msg)) return false;
    const hostId = (msg as { hostId?: unknown }).hostId;
    if (typeof hostId !== "string" || !hostId) return false;
    // Turn pauses waiting for the user: tool approval (child requests route under parent session).
    if (msg.type === "tool_approval_request") {
      const m = msg as unknown as Record<string, unknown>;
      if (typeof m.sessionId !== "string" || !m.sessionId) return false;
      const callId = typeof m.callId === "string" && m.callId ? m.callId : "approval";
      const targetSid = resolveWaitParentSessionId(m, m.sessionId);
      const agentName = typeof m.agentName === "string" && m.agentName.trim() ? m.agentName.trim() : undefined;
      return notifyWait(hostId, targetSid, callId, "approval", typeof m.tool === "string" ? m.tool : "", agentName);
    }
    // Turn pauses waiting for the user: question answers (child requests route under parent session).
    if (msg.type === "question_request") {
      const m = msg as unknown as Record<string, unknown>;
      if (typeof m.sessionId !== "string" || !m.sessionId) return false;
      const q = m.question as { id?: unknown } | undefined;
      const qid = q && typeof q.id === "string" && q.id ? q.id : "question";
      const targetSid = resolveWaitParentSessionId(m, m.sessionId);
      const agentName = typeof m.agentName === "string" && m.agentName.trim() ? m.agentName.trim() : undefined;
      return notifyWait(hostId, targetSid, qid, "question", "", agentName);
    }
    // Goal Mode terminal phase transitions (complete / blocked / time_limited).
    if (msg.type === "goal_updated") {
      const m = msg as unknown as Record<string, unknown>;
      const sessionId = typeof m.sessionId === "string" ? m.sessionId : "";
      if (!sessionId) return false;
      const key = `${hostId}:${sessionId}`;
      const rawGoal = m.goal as Record<string, unknown> | null | undefined;
      if (!rawGoal || typeof rawGoal !== "object") {
        lastGoalPhase.set(key, "");
        return false;
      }
      const phase = typeof rawGoal.phase === "string" ? rawGoal.phase.trim().toLowerCase() : "";
      if (!phase) return false;
      const prevPhase = lastGoalPhase.get(key);
      lastGoalPhase.set(key, phase);
      if (phase !== "complete" && phase !== "blocked" && phase !== "time_limited") {
        return false;
      }
      if (prevPhase === phase) return false;
      const goalId = typeof rawGoal.id === "string" ? rawGoal.id : "goal";
      const rev = typeof rawGoal.revision === "number" ? rawGoal.revision : 0;
      const dedupeKey = `${hostId}:${sessionId}:${goalId}:${rev}:${phase}`;
      if (notifiedGoalTransitions.has(dedupeKey)) return false;
      notifiedGoalTransitions.add(dedupeKey);
      if (notifiedGoalTransitions.size > 500) {
        const first = notifiedGoalTransitions.values().next();
        if (!first.done) notifiedGoalTransitions.delete(first.value);
      }
      const disposition: TurnDisposition =
        phase === "complete"
          ? "goal_complete"
          : phase === "blocked"
            ? "goal_blocked"
            : "goal_time_limited";
      // Consume the in-flight turn marker so an immediately following `session_status: idle`
      // does not emit a redundant "Turn finished" notification alongside the Goal notification.
      running.delete(key);
      clearFatal(key);
      recentGoalTerminalAt.set(key, Date.now());
      const { hostName, title } = resolveNames(hostId, sessionId);
      showNotification({ hostId, sessionId, title, hostName, disposition });
      return true;
    }
    if (msg.type === "agent_event") {
      const m = msg as unknown as Record<string, unknown>;
      const ev = m.event as
        | { type?: unknown; cancelled?: unknown; error?: unknown }
        | undefined;
      const sessionId = m.sessionId;
      if (typeof sessionId !== "string" || !sessionId || !ev || typeof ev !== "object") return false;
      const evType = ev.type;
      // Fast O(1) short-circuit for high-frequency streaming events before
      // consulting SignalDB via isChildEnvelope(): only turn_start, turn_end
      // (for a running turn), or fatal-clearing progress when pendingFatal is
      // non-empty for this exact session need to inspect session metadata.
      if (evType !== "turn_start" && evType !== "turn_end") {
        if (pendingFatal.size === 0) return false;
        if (
          evType !== "retry" &&
          evType !== "text_delta" &&
          evType !== "reasoning_delta" &&
          evType !== "tool_call" &&
          evType !== "tool_use_start" &&
          evType !== "tool_use_args" &&
          evType !== "tool_use_end" &&
          evType !== "tool_execution_start" &&
          evType !== "tool_progress" &&
          evType !== "tool_result" &&
          evType !== "assistant_message"
        ) {
          return false;
        }
        const key = `${hostId}:${sessionId}`;
        if (!pendingFatal.has(key)) return false;
        if (isChildEnvelope(hostId, m, sessionId)) return false;
        clearFatal(key);
        return false;
      }
      const key = `${hostId}:${sessionId}`;
      if (evType === "turn_end" && !running.has(key)) return false;
      if (isChildEnvelope(hostId, m, sessionId)) return false;
      if (evType === "turn_start") {
        recentGoalTerminalAt.delete(key);
        clearFatal(key);
        running.set(key, "done");
        return true;
      }
      const disposition =
        ev.cancelled === true ? "cancelled" : typeof ev.error === "string" && ev.error ? "error" : "done";
      running.set(key, disposition);
      if (disposition === "error" && typeof ev.error === "string") {
        watchFatal(hostId, sessionId, key, ev.error);
      } else {
        clearFatal(key);
      }
      return true;
    }
    if (msg.type === "session_status") {
      const m = msg as unknown as Record<string, unknown>;
      if (typeof m.sessionId !== "string" || !m.sessionId) return false;
      if (isChildEnvelope(hostId, m, m.sessionId)) return false;
      const key = `${hostId}:${m.sessionId}`;
      if (m.status === "running") {
        running.set(key, running.get(key) ?? "done");
        return true;
      }
      if (m.status === "idle") {
        const disposition = running.get(key);
        // Only notify for turns we actually saw running: stray idles
        // (reconnect replays, compaction) must stay silent.
        if (disposition === undefined) return false;
        running.delete(key);
        clearFatal(key);
        if (disposition === "done") {
          // Suppress intermediate "Turn finished" notifications while child
          // subagents or swarm workers are still actively executing (unless
          // attention/replyAsk is explicitly needed) or while Goal Mode is
          // active/clarifying (between autonomous Judge rounds or right after
          // a Goal terminal notification fired).
          if (m.activeChildren === true || m.goalActive === true) {
            return false;
          }
          const sess = findSession(hostId, m.sessionId);
          // Treat an explicit boolean `activeChildren` from the daemon as authoritative.
          // Only fall back to mirrored rollups for legacy daemons that omit the field so
          // stale mirror counts never silence an authoritative `activeChildren: false`.
          if (typeof m.activeChildren !== "boolean") {
            const swarmWorking = sess?.swarmSummary?.active && (sess.swarmSummary.working ?? 0) > 0;
            const subRunning = (sess?.subagentCount?.running ?? 0) > 0;
            const childNeedsYou =
              (sess?.swarmSummary?.needsYou ?? 0) > 0 || (sess?.subagentCount?.needsYou ?? 0) > 0;
            if ((swarmWorking || subRunning) && !childNeedsYou) {
              return false;
            }
          }
          const liveGoalPhase =
            lastGoalPhase.get(key) ?? sess?.goal?.phase?.trim().toLowerCase();
          if (liveGoalPhase === "active" || liveGoalPhase === "clarifying") {
            return false;
          }
          const lastTermAt = recentGoalTerminalAt.get(key);
          if (lastTermAt !== undefined && Date.now() - lastTermAt <= GOAL_TERMINAL_DEDUP_MS) {
            recentGoalTerminalAt.delete(key);
            return false;
          }
        }
        const { hostName, title } = resolveNames(hostId, m.sessionId);
        showNotification({ hostId, sessionId: m.sessionId, title, hostName, disposition });
        return true;
      }
      return false;
    }
    return false;
  }

  /** Manual test button in Settings. */
  function testNotify(): void {
    if (!notifyOn()) {
      opts.toast("Turn notifications are off", "err");
      return;
    }
    void ensurePermission().then((granted) => {
      if (!granted && typeof Notification !== "undefined" && Notification.permission === "denied") {
        return;
      }
      showNotification(
        {
          hostId: "test",
          sessionId: "test",
          title: "Test conversation",
          hostName: "Test host",
          disposition: "done",
        },
        true,
      );
    });
  }

  function dispose(): void {
    for (const t of fatalTimers.values()) clearTimeout(t);
    fatalTimers.clear();
    pendingFatal.clear();
    recentGoalTerminalAt.clear();
  }

  if (getOwner()) {
    onCleanup(dispose);
  }

  return { notifyOn, soundOn, permission, setEnabled, setSound, ensurePermission, noteMessage, testNotify, dispose };
}

export type TurnNotify = ReturnType<typeof createTurnNotify>;
