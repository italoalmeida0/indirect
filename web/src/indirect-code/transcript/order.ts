export interface TranscriptCursor {
  stream: string;
  seq: number;
  /** Inclusive start seq when consecutive delta frames were coalesced in relayInbox. */
  firstSeq?: number;
}

/** A bounded replay window joins point-in-time snapshots with later events.
 * Missing events require an authoritative snapshot, never guessed text merges. */
export function createTranscriptOrder(resync: () => void, capacity = 512) {
  let stream = "";
  let seq = 0;
  let maxBufferedSeq = 0;
  let waiting = false;
  const retired = new Set<string>();
  let events: { firstSeq: number; seq: number; apply: () => void }[] = [];
  const valid = (cursor: TranscriptCursor) =>
    typeof cursor.stream === "string" && !!cursor.stream &&
    Number.isSafeInteger(cursor.seq) && cursor.seq >= 0 &&
    (cursor.firstSeq === undefined ||
      (Number.isSafeInteger(cursor.firstSeq) && cursor.firstSeq >= 0 && cursor.firstSeq <= cursor.seq));

  function change(next: string) {
    if (stream) retired.add(stream);
    stream = next;
    seq = 0;
    maxBufferedSeq = 0;
    events = [];
    waiting = false;
  }
  function request() {
    if (waiting) return;
    waiting = true;
    resync();
  }

  return {
    event(cursor: TranscriptCursor | undefined, apply: () => void) {
      if (!cursor) {
        if (!stream) { apply(); return; }
        // Cursor-less event after stream init (audit bug 46): dropped silently
        // by the old code — no apply AND no resync, so text_delta/tool_result
        // were lost until the next snapshot. Ask for an authoritative
        // snapshot instead (same contract as a seq gap).
        request();
        return;
      }
      if (!valid(cursor) || retired.has(cursor.stream)) return;
      if (cursor.stream !== stream) change(cursor.stream);
      const first = cursor.firstSeq ?? cursor.seq;
      const last = cursor.seq;
      if (last <= seq) return;
      if (first <= seq) {
        // Partial overlap with already-applied seqs: cannot split a coalesced batch.
        request();
        return;
      }
      if (first <= maxBufferedSeq) {
        for (let i = 0; i < events.length; i++) {
          const ev = events[i]!;
          if (ev.firstSeq <= first && ev.seq >= last) return;
          if (ev.firstSeq <= last && ev.seq >= first) {
            request();
            return;
          }
        }
      }
      events.push({ firstSeq: first, seq: last, apply });
      if (last > maxBufferedSeq) maxBufferedSeq = last;
      if (events.length > capacity) {
        events.shift();
        let nextMax = 0;
        for (let i = 0; i < events.length; i++) {
          if (events[i]!.seq > nextMax) nextMax = events[i]!.seq;
        }
        maxBufferedSeq = nextMax;
      }
      if (waiting || first !== seq + 1) { request(); return; }
      seq = last;
      apply();
    },
    snapshot(cursor: TranscriptCursor | undefined): (() => void)[] | null {
      if (!cursor) {
        if (stream) {
          // Cursor-less snapshot with an active stream (audit bug 26): the
          // old code returned null WITHOUT requesting a resync, so the
          // caller discarded the snapshot and the client silently diverged.
          // Re-anchor with an authoritative fetch first.
          request();
        }
        return stream ? null : [];
      }
      if (!valid(cursor) || retired.has(cursor.stream)) return null;
      if (cursor.stream !== stream) change(cursor.stream);
      for (let i = 0; i < events.length; i++) {
        const ev = events[i]!;
        if (ev.firstSeq <= cursor.seq && ev.seq > cursor.seq) {
          // Snapshot landed inside a coalesced delta range; request a fresh authoritative snapshot.
          waiting = false;
          request();
          return null;
        }
      }
      const after = events.filter(event => event.firstSeq > cursor.seq).sort((a, b) => a.firstSeq - b.firstSeq);
      let end = cursor.seq;
      for (const event of after) {
        if (event.firstSeq !== end + 1) { waiting = false; request(); return null; }
        end = event.seq;
      }
      if (end < seq) { waiting = false; request(); return null; }
      seq = end;
      waiting = false;
      events = after;
      maxBufferedSeq = events.length > 0 ? events[events.length - 1]!.seq : 0;
      return after.map(event => event.apply);
    },
    reset() {
      stream = "";
      seq = 0;
      maxBufferedSeq = 0;
      waiting = false;
      events = [];
      retired.clear();
    },
  };
}
