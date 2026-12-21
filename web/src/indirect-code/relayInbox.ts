const CURSORLESS_COALESCE_TYPES = new Set([
  "text_delta",
  "reasoning_delta",
  "tool_use_args",
  "tool_progress",
]);
const SEQUENCED_COALESCE_TYPES = new Set([
  "text_delta",
  "reasoning_delta",
  "tool_use_args",
]);

function canCoalesceAgentEvents(prev: any, next: any, type: string, field: string): "cursorless" | "sequenced" | null {
  if (next?.type !== "agent_event" || prev?.type !== "agent_event") return null;
  if (next.hostId !== prev.hostId || next.sessionId !== prev.sessionId) return null;
  if (prev.event?.type !== type) return null;
  if (
    prev.event.id !== next.event.id ||
    prev.event.index !== next.event.index ||
    prev.event.messageId !== next.event.messageId
  ) {
    return null;
  }
  if (typeof prev.event[field] !== "string" || typeof next.event[field] !== "string") return null;

  if (!prev.transcript && !next.transcript) {
    return CURSORLESS_COALESCE_TYPES.has(type) ? "cursorless" : null;
  }
  if (
    SEQUENCED_COALESCE_TYPES.has(type) &&
    prev.transcript &&
    next.transcript &&
    typeof prev.transcript.stream === "string" &&
    prev.transcript.stream !== "" &&
    prev.transcript.stream === next.transcript.stream &&
    Number.isSafeInteger(prev.transcript.seq) &&
    Number.isSafeInteger(next.transcript.seq)
  ) {
    const nextFirst =
      typeof next.transcript.firstSeq === "number" && Number.isSafeInteger(next.transcript.firstSeq)
        ? next.transcript.firstSeq
        : next.transcript.seq;
    if (nextFirst === prev.transcript.seq + 1 && next.transcript.seq >= nextFirst) {
      return "sequenced";
    }
  }
  return null;
}

/** Ordered, bounded batching for relay traffic. All event types share one
 * queue, so snapshots/status cannot overtake an assistant carrier or delta.
 * The callback owns a Solid batch; this helper is also usable in unit tests. */
export function createRelayInbox(opts: {
  apply: (messages: unknown[]) => void;
  schedule: (flush: () => void) => ReturnType<typeof setTimeout>;
  cancel: (timer: ReturnType<typeof setTimeout>) => void;
}) {
  let pending: unknown[] = [];
  let timer: ReturnType<typeof setTimeout> | undefined;
  function flush() {
    if (timer !== undefined) opts.cancel(timer);
    timer = undefined;
    const messages = pending;
    pending = [];
    if (messages.length) opts.apply(messages);
  }
  return {
    push(message: unknown) {
      const next = message as any;
      const prev = pending.at(-1) as any;
      const type = next?.event?.type;
      const field = type === "tool_progress" ? "text" : "delta";
      const mode = typeof type === "string" ? canCoalesceAgentEvents(prev, next, type, field) : null;
      if (mode === "cursorless") {
        // Copy: callers may retain their decoded message for other consumers.
        pending[pending.length - 1] = {
          ...next,
          event: { ...next.event, [field]: prev.event[field] + next.event[field] },
        };
      } else if (mode === "sequenced") {
        const firstSeq =
          typeof prev.transcript.firstSeq === "number" && Number.isSafeInteger(prev.transcript.firstSeq)
            ? prev.transcript.firstSeq
            : prev.transcript.seq;
        pending[pending.length - 1] = {
          ...next,
          transcript: { stream: next.transcript.stream, seq: next.transcript.seq, firstSeq },
          event: { ...next.event, [field]: prev.event[field] + next.event[field] },
        };
      } else pending.push(message);
      // Never discard old events. Bound both event count and long delta ropes
      // even when a background tab's timers are throttled by the browser.
      if (pending.length >= 256 || ((pending.at(-1) as any)?.event?.[field]?.length ?? 0) >= 65_536) flush();
      else if (timer === undefined) timer = opts.schedule(flush);
    },
    flush,
    clear() {
      if (timer !== undefined) opts.cancel(timer);
      timer = undefined;
      pending = [];
    },
  };
}
