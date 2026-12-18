import { batch, createEffect, createMemo, createSignal, getOwner, onCleanup, untrack } from "solid-js";
import type { AgentEvent, DaemonCommand, DaemonMessage } from "../daemon-protocol";
import { createTranscriptScroll } from "../scroll";
import { createTranscriptOrder } from "../transcript/order";
import {
  appendReasoningDelta,
  appendTextDelta,
  appendToolArgsDelta,
  appendToolResult,
  cutTail,
  hashTranscriptPayload,
  mergeAssistantMessage,
  mergeTranscriptTail,
  normalizeSessionMessages,
  orderedMessages,
  parseMessageTime,
  pushAssistantCarrier,
  stampDuration,
  upsertToolCall,
} from "../transcript/updaters";
import type { ChatMessage, ToolUnit } from "../types";
import { sharedBlobUrlCache } from "../utils/blobUrlCache";
import { stripToolEnvelopeDetailed } from "../utils/envelope";
import { parseContentBlocks } from "../utils/wire";
import { createReconciledRenderBlocks } from "./createReconciledRenderBlocks";

function makeFetchId(): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `inspect_${crypto.randomUUID()}`;
  }
  return `inspect_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
}

function buildOverlayRawMessages(rawMsgs: any[], rawSession: any): any[] {
  let out = rawMsgs;
  if (rawSession?.liveMessage) {
    out = [...out, rawSession.liveMessage];
  }
  if (Array.isArray(rawSession?.pendingToolResults) && rawSession.pendingToolResults.length > 0) {
    const calls = new Set(
      out.flatMap((m) =>
        parseContentBlocks(m)
          .filter((b) => b.type === "tool_call")
          .map((b) => b.toolId),
      ),
    );
    const pending = rawSession.pendingToolResults.filter((r: any) =>
      calls.has(r.call_id || r.tool_use_id || r.id),
    );
    if (pending.length > 0) {
      out = [...out, { role: "tool", content: pending }];
    }
  }
  return out;
}

/**
 * Isolated read-only transcript inspector for child/worker sessions.
 *
 * CRITICAL INVARIANTS:
 * - Never touches `activeSessionId`, `localStorage`, or parent `Composer`.
 * - Intercepts inspected-child `session_data` / `session_content` / `agent_event` /
 *   `session_status` / `session_truncated` BEFORE `transcript.noteSessionDataRequestGuard`
 *   in `IndirectCodePage.tsx`.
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
  const [thinkingIndex, setThinkingIndex] = createSignal(0);
  const [turnClock, setTurnClock] = createSignal(Date.now());
  const [isAtBottom, setIsAtBottom] = createSignal(true);
  const [scrollContainerRef, setScrollContainerRef] = createSignal<HTMLDivElement | null>(null);
  const [scrollContentRef, setScrollContentRef] = createSignal<HTMLDivElement | null>(null);
  const pendingFetchIds = new Set<string>();

  let thinkingTimer: ReturnType<typeof setInterval> | undefined;
  let clockTimer: ReturnType<typeof setInterval> | undefined;
  let lastAppliedTranscriptSig: { sid: string; sig: string } | null = null;
  let initialScrollPending = false;

  const transcriptScroll = createTranscriptScroll({
    element: scrollContainerRef,
    running: () => status() === "running",
    atBottom: setIsAtBottom,
    frame: (cb) => (typeof requestAnimationFrame === "function" ? requestAnimationFrame(cb) : 0),
    cancelFrame: (id) => {
      if (id && typeof cancelAnimationFrame === "function") cancelAnimationFrame(id);
    },
  });

  function scrollToBottom(force = false) {
    transcriptScroll.schedule(force);
  }

  function pinAtBottom() {
    transcriptScroll.pin();
  }

  // Gate non-critical view updates while document is hidden (matching useTranscript).
  const [pageVisible, setPageVisible] = createSignal(
    typeof document === "undefined" ? true : !document.hidden,
  );
  if (getOwner() && typeof document !== "undefined") {
    const onVisibility = () => setPageVisible(!document.hidden);
    document.addEventListener("visibilitychange", onVisibility);
    onCleanup(() => document.removeEventListener("visibilitychange", onVisibility));
  }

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

  const reconciled = createReconciledRenderBlocks(messages, {
    enabled: pageVisible,
    onBeforeApply: () => transcriptScroll.preserveReadingPosition(),
  });
  const renderBlocks = reconciled.blocks;
  const lastBlockId = reconciled.lastBlockId;

  if (getOwner()) {
    createEffect(() => {
      if (inspectedSessionId() && status() === "running" && pageVisible()) {
        setTurnClock(Date.now());
        stopClockTimer();
        clockTimer = setInterval(() => setTurnClock(Date.now()), 1000);
      } else {
        stopClockTimer();
      }
    });
    createEffect(() => {
      const content = scrollContentRef();
      if (!content || typeof ResizeObserver === "undefined") return;
      const observer = new ResizeObserver(() => transcriptScroll.schedule());
      observer.observe(content);
      onCleanup(() => observer.disconnect());
    });
    onCleanup(() => {
      transcriptScroll.dispose();
      close();
    });
  }

  const open = createMemo(() => inspectedSessionId() !== null);

  function specialProgress(units: ToolUnit[]): string | undefined {
    const progress = toolProgress();
    for (let i = units.length - 1; i >= 0; i--) {
      const id = units[i]?.call?.toolId;
      const text = id ? progress[id] : undefined;
      if (text) return text;
    }
    return undefined;
  }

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

  const transcriptOrder = createTranscriptOrder(() => {
    const cur = untrack(inspectedSessionId);
    if (cur && opts.isOpen()) requestSnapshot(cur);
  });

  function inspect(childSessionId: string) {
    const target = (childSessionId || "").trim();
    if (!target) return;
    const prev = untrack(inspectedSessionId);
    if (prev === target) {
      if (untrack(messages).length === 0 && !untrack(loading)) {
        batch(() => {
          setLoading(true);
          setError("");
        });
        requestSnapshot(target);
      }
      return;
    }
    if (prev) sendUnsubscribe(prev);
    pendingFetchIds.clear();
    transcriptOrder.reset();
    lastAppliedTranscriptSig = null;
    initialScrollPending = true;
    transcriptScroll.reset();
    batch(() => {
      stopThinkingTimer();
      stopClockTimer();
      setThinkingIndex(0);
      setIsAtBottom(true);
      reconciled.reset();
      setMessages([]);
      setToolProgress({});
      setToolStarts({});
      setStatus("idle");
      setError("");
      setLoading(true);
      setInspectedSessionId(target);
    });
    requestSnapshot(target);
  }

  function close() {
    const prev = untrack(inspectedSessionId);
    if (prev) sendUnsubscribe(prev);
    pendingFetchIds.clear();
    transcriptOrder.reset();
    lastAppliedTranscriptSig = null;
    initialScrollPending = false;
    transcriptScroll.reset();
    batch(() => {
      stopThinkingTimer();
      stopClockTimer();
      setThinkingIndex(0);
      setIsAtBottom(true);
      reconciled.reset();
      setInspectedSessionId(null);
      setMessages([]);
      setToolProgress({});
      setToolStarts({});
      setStatus("idle");
      setLoading(false);
      setError("");
    });
  }

  function resubscribe() {
    const cur = untrack(inspectedSessionId);
    if (!cur || !opts.isOpen()) return;
    requestSnapshot(cur);
  }

  function applySessionMetadata(rawSession: any) {
    const nextStatus = rawSession.status === "running" ? "running" : "idle";
    setStatus(nextStatus);
    setLoading(false);
    setError("");
    setTurnClock(Date.now());
    const rawProgress = rawSession.toolProgress;
    setToolProgress(
      rawProgress && typeof rawProgress === "object"
        ? Object.fromEntries(
            Object.entries(rawProgress).map(([k, v]) => [
              k,
              stripToolEnvelopeDetailed(String(v)).body,
            ]),
          )
        : {},
    );
    const rawStarts = rawSession.toolStarts;
    setToolStarts(
      rawStarts && typeof rawStarts === "object"
        ? { ...(rawStarts as Record<string, number>) }
        : {},
    );
    if (rawSession.thinkingStartedAt && nextStatus === "running") {
      startThinkingTimer(rawSession.thinkingStartedAt);
    } else {
      stopThinkingTimer();
    }
  }

  function applySnapshotMessages(
    cur: string,
    rawInput: any[],
    rawSession: any,
    orderedReplay: (() => void)[],
    isLiveOverlay: boolean,
    nextSig: string,
  ) {
    const firstIndex =
      typeof rawSession.history?.firstIndex === "number" && rawSession.history.firstIndex >= 0
        ? rawSession.history.firstIndex
        : 0;
    const withOverlay = buildOverlayRawMessages(rawInput, rawSession);
    const prevMsgs = untrack(messages);
    const normalized = normalizeSessionMessages(withOverlay, prevMsgs, firstIndex);
    const interned = sharedBlobUrlCache.internMessages(normalized, cur);
    batch(() => {
      applySessionMetadata(rawSession);
      setMessages(
        firstIndex > 0 ? mergeTranscriptTail(prevMsgs, interned, firstIndex) : interned,
      );
      for (const apply of orderedReplay) apply();
    });
    if (!isLiveOverlay && orderedReplay.length === 0) {
      lastAppliedTranscriptSig = { sid: cur, sig: nextSig };
    } else {
      lastAppliedTranscriptSig = null;
    }
    if (initialScrollPending) {
      initialScrollPending = false;
      if (transcriptScroll.isPinned()) scrollToBottom(true);
    } else {
      scrollToBottom();
    }
  }

  function applyContentMessages(
    cur: string,
    rawInput: any[],
    history: any,
    orderedReplay: (() => void)[],
    nextSig: string,
  ) {
    const firstIndex =
      typeof history?.firstIndex === "number" && history.firstIndex >= 0
        ? history.firstIndex
        : 0;
    const prevMsgs = untrack(messages);
    const normalized = normalizeSessionMessages(rawInput, prevMsgs, firstIndex);
    const interned = sharedBlobUrlCache.internMessages(normalized, cur);
    batch(() => {
      setMessages(
        firstIndex > 0 ? mergeTranscriptTail(prevMsgs, interned, firstIndex) : interned,
      );
      setLoading(false);
      for (const apply of orderedReplay) apply();
    });
    if (untrack(status) !== "running" && orderedReplay.length === 0) {
      lastAppliedTranscriptSig = { sid: cur, sig: nextSig };
    } else {
      lastAppliedTranscriptSig = null;
    }
    if (initialScrollPending) {
      initialScrollPending = false;
      if (transcriptScroll.isPinned()) scrollToBottom(true);
    } else {
      scrollToBottom();
    }
  }

  function applyAgentEvent(ev: AgentEvent | undefined) {
    if (!ev || typeof ev !== "object") return;
    if (
      ev.type !== "usage" &&
      ev.type !== "todo_update" &&
      ev.type !== "tool_progress" &&
      ev.type !== "tool_execution_start" &&
      ev.type !== "compact_progress"
    ) {
      lastAppliedTranscriptSig = null;
    }
    batch(() => {
      switch (ev.type) {
        case "turn_start":
          setStatus("running");
          setError("");
          break;
        case "user_message": {
          const normalized = normalizeSessionMessages([ev.message], [], ev.index);
          if (normalized.length > 0) {
            const curSid = untrack(inspectedSessionId) || undefined;
            const interned = sharedBlobUrlCache.internMessages(normalized, curSid);
            const rawIncoming = interned[0]!;
            const resolvedTime = parseMessageTime(rawIncoming.time) || Date.now();
            const incoming = rawIncoming.time === resolvedTime ? rawIncoming : { ...rawIncoming, time: resolvedTime };
            setMessages((prev) => {
              if (
                prev.some(
                  (m) =>
                    m.id === incoming.id ||
                    (incoming.srcIdx != null && m.srcIdx === incoming.srcIdx),
                )
              ) {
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
          setThinkingIndex(0);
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
            prev.filter((m) =>
              ev.index == null ? !m.streaming : m.srcIdx == null || m.srcIdx < ev.index,
            ),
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
    });
    scrollToBottom();
  }

  /**
   * Intercepts inbound daemon messages belonging to the inspected child session.
   * Must run BEFORE `transcript.noteSessionDataRequestGuard` in `IndirectCodePage.tsx`.
   * Returns `true` when consumed so parent transcript never touches the event.
   */
  function handleMessage(msg: DaemonMessage): boolean {
    if (!msg || typeof msg !== "object" || !("type" in msg)) return false;
    const cur = untrack(inspectedSessionId);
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
        const rawInput = Array.isArray(rawSession.messages)
          ? rawSession.messages
          : Array.isArray(rawSession.Messages)
            ? rawSession.Messages
            : [];
        const isLiveOverlay = Boolean(
          rawSession.status === "running" ||
          rawSession.liveMessage ||
          (Array.isArray(rawSession.pendingToolResults) && rawSession.pendingToolResults.length > 0),
        );
        const cursor = rawSession.transcript ?? msg.transcript;
        const nextSig = hashTranscriptPayload(rawInput, rawSession.compaction, rawSession.history);

        if (
          !isLiveOverlay &&
          untrack(status) !== "running" &&
          lastAppliedTranscriptSig !== null &&
          lastAppliedTranscriptSig.sid === cur &&
          lastAppliedTranscriptSig.sig === nextSig
        ) {
          const orderedReplay = transcriptOrder.snapshot(cursor);
          if (orderedReplay !== null) {
            if (orderedReplay.length === 0) {
              batch(() => {
                applySessionMetadata(rawSession);
              });
              if (initialScrollPending) {
                initialScrollPending = false;
                if (transcriptScroll.isPinned()) scrollToBottom(true);
              }
            } else {
              applySnapshotMessages(cur, rawInput, rawSession, orderedReplay, false, nextSig);
            }
          }
        } else {
          const orderedReplay = transcriptOrder.snapshot(cursor);
          if (orderedReplay !== null) {
            applySnapshotMessages(
              cur,
              rawInput,
              rawSession,
              orderedReplay,
              isLiveOverlay,
              nextSig,
            );
          }
        }
      }
      // If inspecting the currently active full-screen session, still mirror into
      // childInspector (clearing loading) while returning false so transcript ALSO processes it.
      if (sid && sid === activeSid) return false;
      return true;
    }

    if (msg.type === "session_content") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      const rawInput = Array.isArray(msg.messages) ? msg.messages : [];
      const nextSig = hashTranscriptPayload(rawInput, msg.compaction, msg.history);
      if (
        untrack(status) !== "running" &&
        lastAppliedTranscriptSig !== null &&
        lastAppliedTranscriptSig.sid === cur &&
        lastAppliedTranscriptSig.sig === nextSig
      ) {
        const orderedReplay = transcriptOrder.snapshot(msg.transcript);
        if (orderedReplay !== null) {
          if (orderedReplay.length === 0) {
            batch(() => {
              setLoading(false);
            });
          } else {
            applyContentMessages(cur, rawInput, msg.history, orderedReplay, nextSig);
          }
        }
        return sid !== activeSid;
      }
      const orderedReplay = transcriptOrder.snapshot(msg.transcript);
      if (orderedReplay !== null) {
        applyContentMessages(cur, rawInput, msg.history, orderedReplay, nextSig);
      }
      return sid !== activeSid;
    }

    if (msg.type === "session_truncated") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      const keep = typeof msg.keepIndex === "number" ? msg.keepIndex : -1;
      const applyCut = () => {
        if (keep < -1) return;
        lastAppliedTranscriptSig = null;
        batch(() => {
          setMessages((prev) => cutTail(prev, keep));
        });
      };
      if (msg.transcript) {
        transcriptOrder.event(msg.transcript, applyCut);
      } else {
        applyCut();
      }
      return sid !== activeSid;
    }

    if (msg.type === "agent_event") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      if (msg.transcript) {
        transcriptOrder.event(msg.transcript, () => applyAgentEvent(msg.event));
      } else {
        applyAgentEvent(msg.event);
      }
      return sid !== activeSid;
    }

    if (msg.type === "session_status") {
      const sid = String(msg.sessionId || "").trim();
      if (!cur || !sid || sid !== cur) return false;
      const applyStatus = () => {
        batch(() => {
          const nextStatus = msg.status === "running" ? "running" : "idle";
          setStatus(nextStatus);
          if (nextStatus === "idle") {
            setToolProgress({});
            setToolStarts({});
            if (thinkingStart() !== null) {
              const dur = stopThinkingTimer();
              setMessages((prev) => stampDuration(prev, dur));
            }
          }
        });
      };
      if (msg.transcript) {
        transcriptOrder.event(msg.transcript, applyStatus);
      } else {
        applyStatus();
      }
      return sid !== activeSid;
    }

    if (msg.type === "error") {
      const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
      const sid = String(msg.sessionId || "").trim();
      const matchedReq = Boolean(reqId && pendingFetchIds.has(reqId));
      if (matchedReq) {
        pendingFetchIds.delete(reqId);
        batch(() => {
          setLoading(false);
          setError(msg.message || "Could not load subagent transcript");
        });
        return sid !== activeSid;
      }
      if (cur && sid && sid === cur) {
        batch(() => {
          setLoading(false);
          setError(msg.message || "Subagent returned an error");
        });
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
    lastBlockId,
    status,
    loading,
    error,
    toolProgress,
    toolStarts,
    thinkingStart,
    thinkingElapsed,
    thinkingIndex,
    turnClock,
    isAtBottom,
    scrollContainerRef,
    setScrollContainerRef,
    scrollContentRef,
    setScrollContentRef,
    transcriptScroll,
    scrollToBottom,
    pinAtBottom,
    specialProgress,
    pendingFetchIds,
    inspect,
    close,
    resubscribe,
    handleMessage,
  };
}

export type ChildInspector = ReturnType<typeof createChildInspector>;
