import { createEffect, createMemo, createSignal, getOwner, onCleanup } from "solid-js";
import type { AgentEvent, DaemonCommand, DaemonMessage } from "../daemon-protocol";
import { createRenderBlockBuilder } from "../transcript";
import {
  appendReasoningDelta,
  appendTextDelta,
  appendToolArgsDelta,
  appendToolResult,
  mergeAssistantMessage,
  mergeTranscriptTail,
  normalizeSessionMessages,
  orderedMessages,
  pushAssistantCarrier,
  stampDuration,
  upsertToolCall,
} from "../transcript/updaters";
import type { ChatMessage, RenderBlock } from "../types";
import { stripToolEnvelopeDetailed } from "../utils/envelope";

function makeFetchId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `inspect_${crypto.randomUUID()}`;
  }
  return `inspect_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
}

/**
 * Isolated read-only transcript inspector for child/worker sessions.
 *
 * CRITICAL INVARIANTS:
 * - Never touches `activeSessionId`, `localStorage`, or parent `Composer`.
 * - Intercepts inspected-child `session_data` / `session_content` / `agent_event` /
 *   `session_status` BEFORE `transcript.noteSessionDataRequestGuard` in
 *   `IndirectCodePage.tsx`.
 * - Sends `subscribe_session` + `get_session` on open and `unsubscribe_session`
 *   cleanly on close, child switch, parent switch, or unmount.
 */
export function createChildInspector(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getActiveSessionId: () => string;
}) {
  const [inspectedSessionId, setInspectedSessionId] = createSignal<string | null>(null);
  const [messages, setMessages] = createSignal<ChatMessage[]>([]);
  const [status, setStatus] = createSignal<"idle" | "running">("idle");
  const [loading, setLoading] = createSignal(false);
  const [error, setError] = createSignal("");
  const [toolProgress, setToolProgress] = createSignal<Record<string, string>>({});
  const [toolStarts, setToolStarts] = createSignal<Record<string, number>>({});
  const [thinkingStart, setThinkingStart] = createSignal<number | null>(null);
  const [thinkingElapsed, setThinkingElapsed] = createSignal(0);
  const [turnClock, setTurnClock] = createSignal(Date.now());
  const pendingFetchIds = new Set<string>();
  const buildBlocks = createRenderBlockBuilder();

  let thinkingTimer: ReturnType<typeof setInterval> | undefined;
  let clockTimer: ReturnType<typeof setInterval> | undefined;

  function stopThinkingTimer(): number {
    if (thinkingTimer) {
      clearInterval(thinkingTimer);
      thinkingTimer = undefined;
    }
    const start = thinkingStart();
    const dur = start ? Math.floor((Date.now() - start) / 1000) : 0;
    setThinkingStart(null);
    setThinkingElapsed(0);
    return dur;
  }

  function startThinkingTimer(startedAt = Date.now()) {
    if (thinkingStart() !== null) return;
    setThinkingStart(startedAt);
    setThinkingElapsed(Math.max(0, Math.floor((Date.now() - startedAt) / 1000)));
    thinkingTimer = setInterval(() => {
      const s = thinkingStart();
      if (s) setThinkingElapsed(Math.floor((Date.now() - s) / 1000));
    }, 1000);
  }

  function stopClockTimer() {
    if (clockTimer) {
      clearInterval(clockTimer);
      clockTimer = undefined;
    }
  }

  if (getOwner()) {
    createEffect(() => {
      if (inspectedSessionId() && status() === "running") {
        setTurnClock(Date.now());
        stopClockTimer();
        clockTimer = setInterval(() => setTurnClock(Date.now()), 1000);
      } else {
        stopClockTimer();
      }
    });
    onCleanup(() => {
      close();
    });
  }

  const open = createMemo(() => inspectedSessionId() !== null);
  const renderBlocks = createMemo<RenderBlock[]>(() => buildBlocks(messages()));

  function sendUnsubscribe(sid: string | null) {
    if (!sid || !opts.isOpen()) return;
    if (sid === opts.getActiveSessionId()) return;
    opts.send({ type: "unsubscribe_session", sessionId: sid });
  }

  function requestSnapshot(childSessionId: string) {
    if (!opts.isOpen()) return;
    const requestId = makeFetchId();
    pendingFetchIds.add(requestId);
    if (pendingFetchIds.size > 32) {
      const first = pendingFetchIds.values().next();
      if (!first.done) pendingFetchIds.delete(first.value);
    }
    opts.send({ type: "subscribe_session", sessionId: childSessionId });
    opts.send({ type: "get_session", sessionId: childSessionId, requestId });
  }

  function inspect(childSessionId: string) {
    const target = (childSessionId || "").trim();
    if (!target) return;
    const prev = inspectedSessionId();
    if (prev === target) {
      if (messages().length === 0 && !loading()) {
        setLoading(true);
        setError("");
        requestSnapshot(target);
      }
      return;
    }
    if (prev) sendUnsubscribe(prev);
    stopThinkingTimer();
    stopClockTimer();
    pendingFetchIds.clear();
    setMessages([]);
    setToolProgress({});
    setToolStarts({});
    setStatus("idle");
    setError("");
    setLoading(true);
    setInspectedSessionId(target);
    requestSnapshot(target);
  }

  function close() {
    const prev = inspectedSessionId();
    if (prev) sendUnsubscribe(prev);
    stopThinkingTimer();
    stopClockTimer();
    pendingFetchIds.clear();
    setInspectedSessionId(null);
    setMessages([]);
    setToolProgress({});
    setToolStarts({});
    setStatus("idle");
    setLoading(false);
    setError("");
  }

  function resubscribe() {
    const cur = inspectedSessionId();
    if (!cur || !opts.isOpen()) return;
    requestSnapshot(cur);
  }

  function applyAgentEvent(ev: AgentEvent | undefined) {
    if (!ev || typeof ev !== "object") return;
    switch (ev.type) {
      case "turn_start":
        setStatus("running");
        setError("");
        break;
      case "user_message": {
        const normalized = normalizeSessionMessages([ev.message], [], ev.index);
        if (normalized.length > 0) {
          setMessages((prev) => {
            const incoming = normalized[0]!;
            if (prev.some((m) => m.id === incoming.id || (incoming.srcIdx != null && m.srcIdx === incoming.srcIdx))) {
              return prev;
            }
            return orderedMessages([...prev, incoming]);
          });
        }
        break;
      }
      case "assistant_start":
        setMessages((prev) => pushAssistantCarrier(prev, ev.index, ev.turnIndex, ev.messageId));
        break;
      case "assistant_message":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) => mergeAssistantMessage(prev, ev));
        break;
      case "text_delta":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) => appendTextDelta(prev, ev.delta, ev.messageId));
        break;
      case "reasoning_delta":
        if (thinkingStart() === null) startThinkingTimer();
        setMessages((prev) => appendReasoningDelta(prev, ev.delta || "", ev.messageId));
        break;
      case "tool_use_start":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) => upsertToolCall(prev, ev.id, ev.name, "", ev.messageId));
        break;
      case "tool_use_args":
        setMessages((prev) => appendToolArgsDelta(prev, ev.id, ev.delta, ev.messageId));
        break;
      case "tool_call":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) => upsertToolCall(prev, ev.id, ev.name, ev.args, ev.messageId));
        break;
      case "tool_execution_start":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setToolStarts((prev) => ({ ...prev, [ev.id]: ev.startedAt }));
        break;
      case "tool_progress":
        if (ev.id) {
          const clean = stripToolEnvelopeDetailed(String(ev.text || "")).body;
          setToolProgress((prev) => ({
            ...prev,
            [ev.id]: ((prev[ev.id] || "") + clean).slice(-32768),
          }));
        }
        break;
      case "tool_result":
        setToolProgress((prev) => {
          if (!(ev.id in prev)) return prev;
          const next = { ...prev };
          delete next[ev.id];
          return next;
        });
        setToolStarts((prev) => {
          if (!(ev.id in prev)) return prev;
          const next = { ...prev };
          delete next[ev.id];
          return next;
        });
        setMessages((prev) =>
          appendToolResult(
            prev,
            ev.id,
            ev.result ?? ev.content,
            ev.isError,
            ev.startedAt,
            ev.durationMs,
            ev.details,
            ev.messageId,
          ),
        );
        break;
      case "retry":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) =>
          prev.filter((m) => (ev.index == null ? !m.streaming : m.srcIdx == null || m.srcIdx < ev.index)),
        );
        break;
      case "turn_end":
        if (thinkingStart() !== null) {
          const dur = stopThinkingTimer();
          setMessages((prev) => stampDuration(prev, dur));
        }
        setMessages((prev) => prev.map((m) => (m.streaming ? { ...m, streaming: false } : m)));
        if (ev.error) setError(ev.error);
        break;
      case "error":
        if (ev.message) setError(ev.message);
        break;
      default:
        break;
    }
  }

  /**
   * Intercepts inbound daemon messages belonging to the inspected child session.
   * Must run BEFORE `transcript.noteSessionDataRequestGuard` in `IndirectCodePage.tsx`.
   * Returns `true` when consumed so parent transcript never touches the event.
   */
  function handleMessage(msg: DaemonMessage): boolean {
    if (!msg || typeof msg !== "object" || !("type" in msg)) return false;
    const cur = inspectedSessionId();
    const activeSid = opts.getActiveSessionId();

    if (msg.type === "session_data") {
      const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
      const rawSession = msg.session;
      const sid = String(rawSession?.id || msg.sessionId || "").trim();
      const matchedReq = Boolean(reqId && pendingFetchIds.has(reqId));
      const matchedChild = Boolean(cur && sid && sid === cur);
      if (!matchedReq && !matchedChild) return false;
      if (matchedReq) pendingFetchIds.delete(reqId);
      if (cur && sid === cur && rawSession) {
        const firstIndex =
          typeof rawSession.history?.firstIndex === "number" && rawSession.history.firstIndex >= 0
            ? rawSession.history.firstIndex
            : 0;
        const normalized = normalizeSessionMessages(
          Array.isArray(rawSession.messages) ? rawSession.messages : [],
          messages(),
          firstIndex,
        );
        setMessages(firstIndex > 0 ? mergeTranscriptTail(messages(), normalized, firstIndex) : normalized);
        setStatus(rawSession.status === "running" ? "running" : "idle");
        setLoading(false);
        setError("");
      }
      // If inspecting the currently active full-screen session, still mirror into
      // childInspector (clearing loading) while returning false so transcript ALSO processes it.
      if (sid && sid === activeSid) return false;
      return true;
    }

    if (msg.type === "session_content") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      const firstIndex =
        typeof msg.history?.firstIndex === "number" && msg.history.firstIndex >= 0
          ? msg.history.firstIndex
          : 0;
      const normalized = normalizeSessionMessages(
        Array.isArray(msg.messages) ? msg.messages : [],
        messages(),
        firstIndex,
      );
      setMessages(firstIndex > 0 ? mergeTranscriptTail(messages(), normalized, firstIndex) : normalized);
      setLoading(false);
      return sid !== activeSid;
    }

    if (msg.type === "agent_event") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      applyAgentEvent(msg.event);
      return sid !== activeSid;
    }

    if (msg.type === "session_status") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      setStatus(msg.status === "running" ? "running" : "idle");
      return sid !== activeSid;
    }

    if (msg.type === "error") {
      const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
      const sid = String(msg.sessionId || "").trim();
      const matchedReq = Boolean(reqId && pendingFetchIds.has(reqId));
      if (matchedReq) {
        pendingFetchIds.delete(reqId);
        setLoading(false);
        setError(msg.message || "Could not load subagent transcript");
        return sid !== activeSid;
      }
      if (cur && sid && sid === cur) {
        setLoading(false);
        setError(msg.message || "Subagent returned an error");
        return sid !== activeSid;
      }
      return false;
    }

    return false;
  }

  return {
    inspectedSessionId,
    open,
    messages,
    renderBlocks,
    status,
    loading,
    error,
    toolProgress,
    toolStarts,
    thinkingStart,
    thinkingElapsed,
    turnClock,
    pendingFetchIds,
    inspect,
    close,
    resubscribe,
    handleMessage,
  };
}

export type ChildInspector = ReturnType<typeof createChildInspector>;
