import { parseContentBlocks, prettyArgs } from "../utils/wire";
import { stripToolEnvelopeDetailed } from "../utils/envelope";
import { isHiddenGoalDelivery, parseGoalDeliveryEvent } from "../utils/goalEvents";
import type { ChatMessage, ContentBlock, SessionUsage } from "../types";
import type { TurnActivity } from "../viewTypes";

/** Pure transcript reducers (extracted verbatim from RemoteCodePage,
 * with no Solid dependency — covered by tests). Each function receives the
 * previous list and returns the next; Solid hook/threading lives in useTranscript. */

/** Parse a daemon/wire message timestamp into positive epoch ms (0 when missing,
 * invalid, or Go's zero time `"0001-01-01T00:00:00Z"` which `Date.parse` yields
 * as a negative truthy integer). */
export function parseMessageTime(raw: unknown): number {
  if (typeof raw === "number") {
    return Number.isFinite(raw) && raw > 0 ? raw : 0;
  }
  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (!trimmed) return 0;
    const ms = Date.parse(trimmed);
    return Number.isFinite(ms) && ms > 0 ? ms : 0;
  }
  return 0;
}

function hashFeedStr(h: { a: number; b: number; chars: number }, s: string) {
  let a = (h.a ^ s.length) | 0;
  let b = (h.b + s.length) | 0;
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    a = Math.imul(a ^ code, 16777619);
    b = (Math.imul(b, 31) + code) | 0;
  }
  h.a = a;
  h.b = b;
  h.chars += s.length;
}

function hashFeedVal(h: { a: number; b: number; chars: number }, v: any, depth: number) {
  if (v === null || v === undefined) {
    hashFeedStr(h, v === null ? "N" : "U");
    return;
  }
  const t = typeof v;
  if (t === "string") {
    hashFeedStr(h, "S:");
    hashFeedStr(h, v);
    return;
  }
  if (t === "number" || t === "boolean") {
    hashFeedStr(h, `${t[0]}:${String(v)};`);
    return;
  }
  if (depth > 5) return;
  if (Array.isArray(v)) {
    hashFeedStr(h, `[${v.length}:`);
    for (let i = 0; i < v.length; i++) hashFeedVal(h, v[i], depth + 1);
    hashFeedStr(h, "]");
    return;
  }
  if (t === "object") {
    const keys = Object.keys(v);
    hashFeedStr(h, `{${keys.length}:`);
    for (let i = 0; i < keys.length; i++) {
      const k = keys[i]!;
      hashFeedStr(h, k);
      hashFeedVal(h, v[k], depth + 1);
    }
    hashFeedStr(h, "}");
  }
}

/** Fast structural signature of a transcript snapshot payload (`messages`, `compaction`, `history`)
 * so identical idle refreshes skip `normalizeSessionMessages` and keep block identities intact. */
export function hashTranscriptPayload(rawMsgs: any[], compaction?: any, history?: any): string {
  const h = { a: -2128831035, b: 5381, chars: 0 };
  const len = Array.isArray(rawMsgs) ? rawMsgs.length : 0;
  hashFeedVal(h, rawMsgs, 0);
  hashFeedVal(h, compaction ?? null, 0);
  hashFeedVal(h, history ?? null, 0);
  const firstId = len > 0 ? String(rawMsgs[0]?.id ?? rawMsgs[0]?.role ?? "") : "";
  const lastId = len > 0 ? String(rawMsgs[len - 1]?.id ?? rawMsgs[len - 1]?.role ?? "") : "";
  return `${len}:${h.chars}:${h.a >>> 0}:${h.b >>> 0}:${firstId}:${lastId}`;
}

/** Normalizes the raw daemon transcript into renderable bubbles: tool
 * results are hoisted onto the assistant carrier (with srcIdx for
 * edit/delete/regenerate ops); "tool" envelopes never become a bubble.
 * The daemon stamps `turnIndex` (session turn sequence) on every message;
 * it is metadata only, nothing renders from it. */
export function normalizeSessionMessages(rawMsgs: any[], previous: ChatMessage[] = [], indexBase = 0): ChatMessage[] {
  const out: ChatMessage[] = [];
  // Paged blocks carry their raw transcript offset (history.firstIndex):
  // srcIdx must stay global so edit/delete/regenerate map back to the
  // daemon array. Full snapshots use base 0 (positions are already raw).
  const at = (idx: number) => idx + indexBase;
  const byIndex = new Map(previous.filter((m) => m.srcIdx != null).map((m) => [m.srcIdx, m]));
  let carrier: ChatMessage | null = null;
  const callCarriers = new Map<string, ChatMessage>();
  const ensureCarrier = (srcIdx: number, wire: any): ChatMessage => {
    if (!carrier || carrier.role !== "assistant") {
      carrier = {
        id: typeof wire?.id === "string" ? `tools_${wire.id}` : `tools_${srcIdx}`,
        role: "assistant",
        blocks: [],
        time: parseMessageTime(wire?.time) || parseMessageTime(byIndex.get(srcIdx)?.time),
        srcIdx,
        turnIndex: typeof wire?.turnIndex === "number" ? wire.turnIndex : undefined,
      };
      out.push(carrier);
    }
    return carrier;
  };
  (rawMsgs || []).forEach((m: any, idx: number) => {
    // Background completion notices (system-reminders, model-facing only):
    // never rendered, never a carrier — not even an empty one. Checked FIRST
    // (audit bug 69): a fold row carrying a tool_result hoisted a synthetic
    // carrier before this check ran, leaving an empty bubble on screen.
    if (typeof m.meta?.background_delivery === "string" && m.meta.background_delivery) {
      return;
    }
    // Subagent and Swarm delivery/wake notices are model-facing runtime folds:
    // never rendered, and must not become a carrier for later tool results.
    if (m.meta?.subagent_delivery || m.meta?.swarm_delivery) {
      return;
    }
    // Skill-deactivation notices are model-facing runtime context: they
    // never render, and must not become a carrier for later tool results.
    if (typeof m.meta?.skill_notice === "string" && m.meta.skill_notice) {
      return;
    }
    // Model-switch handoff notes are model-facing runtime context: they
    // never render, and must not become a carrier or consume optimistic echoes.
    if (m.meta?.model_switch === true || m.meta?.model_switch === "true") {
      return;
    }
    // Goal Mode synthetic deliveries:
    // - `compaction_reanchor` and `reminder` are model-facing only: hide silently
    //   without breaking the active assistant carrier.
    // - `judge_continue`, `milestone`, `wrap_up`, `boot_recover`, `updated`, and
    //   `resume` become lightweight structured GoalEventPill entries (never user
    //   bubbles, never editable/forkable, never altering carrier or turn numbering).
    if (typeof m.meta?.goal_delivery === "string" && m.meta.goal_delivery) {
      if (isHiddenGoalDelivery(m.meta.goal_delivery)) {
        return;
      }
      const goalDelivery = parseGoalDeliveryEvent(m);
      if (!goalDelivery) {
        return;
      }
      const goalMsg: ChatMessage = {
        id: typeof m.id === "string" && m.id ? m.id : byIndex.get(at(idx))?.id ?? `goal_${at(idx)}`,
        role: "user",
        blocks: [{ type: "text", text: goalDelivery.title }],
        time: parseMessageTime(m.time) || parseMessageTime(byIndex.get(at(idx))?.time),
        srcIdx: at(idx),
        isTurnStart: false,
        midTurn: true,
        turnIndex: typeof m.turnIndex === "number" ? m.turnIndex : undefined,
        goalDelivery,
      };
      out.push(goalMsg);
      return;
    }
    const blocks = parseContentBlocks(m);
    const role = m.role === "assistant" ? "assistant" : m.role === "tool" ? "tool" : "user";
    if (role === "assistant") {
      const reason: ContentBlock[] = [];
      const rest: ContentBlock[] = [];
      for (const b of blocks) (b.type === "reasoning" ? reason : rest).push(b);
      // Newest thoughts first: the turn's last reasoning stays at the top.
      reason.reverse();
      const msg: ChatMessage = {
        id: typeof m.id === "string" && m.id ? m.id : byIndex.get(at(idx))?.id ?? `msg_${at(idx)}`,
        role,
        streaming: m.streaming === true,
        blocks: [...reason, ...rest],
        thinkingDuration: Number(m.meta?.thinking_ms) > 0 ? Math.max(1, Math.ceil(Number(m.meta.thinking_ms) / 1000)) : undefined,
        turnDurationMs: Number(m.meta?.turn_ms) > 0 ? Number(m.meta.turn_ms) : undefined,
        ...(m.meta?.stop_length_continuation === "true" ? { hasContinuationText: true } : {}),
        time: parseMessageTime(m.time) || parseMessageTime(byIndex.get(at(idx))?.time),
        srcIdx: at(idx),
        turnIndex: typeof m.turnIndex === "number" ? m.turnIndex : undefined,
      };
      out.push(msg);
      carrier = msg;
      for (const b of msg.blocks) if (b.type === "tool_call" && b.toolId) callCarriers.set(b.toolId,msg);
      return;
    }
    // user / tool envelope: split tool results away from real content.
    const rest: ContentBlock[] = [];
    for (const b of blocks) {
      if (b.type === "tool_result") {
        const owner=(b.toolId && callCarriers.get(b.toolId)) || ensureCarrier(at(idx),m);
        // A hoisted result lives on its CALL's carrier, which may be far
        // older than the raw "tool" envelope it came from: stamp the block
        // with its own envelope index so edit/regenerate cuts can prune it
        // (cutTail) even when the carrier itself survives.
        const hoisted: ContentBlock = { ...b, srcIdx: at(idx) };
        const existing=owner.blocks.findIndex(x=>x.type==="tool_result" && x.toolId===b.toolId);
        if(existing>=0) owner.blocks[existing]=hoisted; else owner.blocks.push(hoisted);
      }
      else rest.push(b);
    }
    if (role === "tool" || rest.length === 0) {
      // "tool" envelopes never become bubbles; a user envelope holding
      // only tool results must not render as an empty user bubble.
      if (rest.length > 0) ensureCarrier(at(idx), m).blocks.push(...rest);
      return;
    }
    const isStart = m.isTurnStart !== undefined ? Boolean(m.isTurnStart) : !m.midTurn;
    const msg: ChatMessage = {
      id: typeof m.id === "string" && m.id ? m.id : byIndex.get(at(idx))?.id ?? `msg_${at(idx)}`,
      role: "user",
      attachments: parseMessageAttachments(m),
      blocks: typeof m.meta?.user_text === "string" ? [{ type: "text", text: m.meta.user_text }] : rest,
      time: parseMessageTime(m.time) || parseMessageTime(byIndex.get(at(idx))?.time),
      srcIdx: at(idx),
      isTurnStart: isStart,
      midTurn: Boolean(m.midTurn),
      turnIndex: typeof m.turnIndex === "number" ? m.turnIndex : undefined,
    };
    out.push(msg);
    carrier = msg;
  });
  return previous.length > 0 ? preserveTransientToolPreviews(previous, out) : out;
}

/** Carries live-only toolDetails.preview_data_url across tail/full snapshot
 * reconciliations while the page stays open; page reload starts with an empty
 * previous list so hydrated WAL snapshots render the icon tile cleanly. */
export function preserveTransientToolPreviews(prev: ChatMessage[], next: ChatMessage[]): ChatMessage[] {
  const previews = new Map<string, string>();
  const blobShas = new Map<string, string>();
  for (const m of prev) {
    for (const b of m.blocks) {
      if (b.type !== "tool_result" || !b.toolId) continue;
      const url = b.toolDetails?.preview_data_url ?? b.toolDetails?.previewDataUrl;
      if (typeof url === "string" && url.startsWith("data:image/")) {
        previews.set(b.toolId, url);
      }
      const sha = b.toolDetails?.blob_sha256 ?? b.toolDetails?.blobSha256 ?? b.imageSha256;
      if (typeof sha === "string" && /^[a-f0-9]{64}$/i.test(sha)) {
        blobShas.set(b.toolId, sha);
      }
    }
  }
  if (previews.size === 0 && blobShas.size === 0) return next;
  let mutated = false;
  const mapped = next.map((m) => {
    let msgChanged = false;
    const blocks = m.blocks.map((b) => {
      if (b.type !== "tool_result" || !b.toolId) return b;
      const existingPreview = b.toolDetails?.preview_data_url ?? b.toolDetails?.previewDataUrl;
      const savedPreview = !existingPreview ? previews.get(b.toolId) : undefined;
      const existingSha = b.toolDetails?.blob_sha256 ?? b.toolDetails?.blobSha256 ?? b.imageSha256;
      const savedSha = !existingSha ? blobShas.get(b.toolId) : undefined;
      if (!savedPreview && !savedSha) return b;
      msgChanged = true;
      return {
        ...b,
        ...(savedSha && !b.imageSha256 ? { imageSha256: savedSha } : {}),
        toolDetails: {
          ...(b.toolDetails && typeof b.toolDetails === "object" ? b.toolDetails : {}),
          ...(savedPreview ? { preview_data_url: savedPreview } : {}),
          ...(savedSha ? { blob_sha256: savedSha } : {}),
        },
      };
    });
    if (!msgChanged) return m;
    mutated = true;
    return { ...m, blocks };
  });
  return mutated ? mapped : next;
}

/** Accumulates usage (cumulative wins) without losing previous buckets.
 * Pass `reset = true` to clear a session's cached usage (e.g. after clear). */
export function mergeUsage(
  prev: Record<string, SessionUsage>,
  sessionId: string,
  u: any,
  cum: any,
  reset = false,
): Record<string, SessionUsage> {
  if (!sessionId) return prev;
  if (reset) {
    if (!(sessionId in prev)) return prev;
    const next = { ...prev };
    delete next[sessionId];
    return next;
  }
  const src = cum || u || {};
  return {
    ...prev,
    [sessionId]: {
      inTok: src.input_tokens ?? src.inTok ?? prev[sessionId]?.inTok ?? 0,
      outTok: src.output_tokens ?? src.outTok ?? prev[sessionId]?.outTok ?? 0,
      cacheTok:
        src.cache_read_tokens == null && src.cache_write_tokens == null && src.cache_creation_tokens == null
          ? (prev[sessionId]?.cacheTok ?? 0)
          : (src.cache_read_tokens ?? 0) + (src.cache_write_tokens ?? src.cache_creation_tokens ?? 0),
      reasoningTok: src.reasoning_tokens ?? prev[sessionId]?.reasoningTok ?? 0,
      costUsd: src.cost_usd ?? prev[sessionId]?.costUsd ?? 0,
      costInUsd: src.cost_input_usd ?? prev[sessionId]?.costInUsd ?? 0,
      costCacheUsd: src.cost_cache_usd ?? prev[sessionId]?.costCacheUsd ?? 0,
      costOutUsd: src.cost_output_usd ?? prev[sessionId]?.costOutUsd ?? 0,
    },
  };
}

/** Appends a text delta to the last text block of the active assistant. */
export function appendTextDelta(prev: ChatMessage[], delta: string, messageId?: string): ChatMessage[] {
  if (messageId) return updateMessage(prev, messageId, m => appendTextDelta([m], delta)[0]);
  const last = prev[prev.length - 1];
  if (last && last.role === "assistant") {
    const blocks = [...last.blocks];
    const lastBlock = blocks[blocks.length - 1];
    if (lastBlock && lastBlock.type === "text") {
      blocks[blocks.length - 1] = {
        ...lastBlock,
        text: (lastBlock.text || "") + delta,
      };
    } else {
      blocks.push({ type: "text", text: delta });
    }
    return [...prev.slice(0, -1), { ...last, blocks }];
  }
  return [
    ...prev,
    {
      id: `asst_${Date.now()}`,
      role: "assistant",
      turnIndex: last?.turnIndex,
      streaming: true,
      blocks: [{ type: "text", text: delta }],
      time: Date.now(),
    },
  ];
}

/** Appends a reasoning delta to the active assistant's thinking panel
 * (merges into the existing panel, which stays on top; new panel goes in front
 * so the live view matches the normalized refresh). */
export function appendReasoningDelta(prev: ChatMessage[], delta: string, messageId?: string): ChatMessage[] {
  if (messageId) return updateMessage(prev, messageId, m => appendReasoningDelta([m], delta)[0]);
  const last = prev[prev.length - 1];
  if (last && last.role === "assistant") {
    const blocks = [...last.blocks];
    // Merge into the existing thinking panel; a fresh one goes in front
    // so the live view already matches the normalized refresh (top).
    const ri = blocks.findIndex((b) => b.type === "reasoning");
    if (ri >= 0) {
      const merged = {
        ...blocks[ri],
        reasoning: (blocks[ri].reasoning || "") + delta,
      };
      const next = [...blocks];
      // Keep the merged panel at the top so text never overtakes it.
      next.splice(ri, 1);
      next.unshift(merged);
      return [...prev.slice(0, -1), { ...last, blocks: next }];
    }
    return [
      ...prev.slice(0, -1),
      { ...last, blocks: [{ type: "reasoning", reasoning: delta }, ...blocks] },
    ];
  }
  return [
    ...prev,
    {
      id: `asst_${Date.now()}`,
      role: "assistant",
      turnIndex: last?.turnIndex,
      streaming: true,
      blocks: [{ type: "reasoning", reasoning: delta }],
      time: Date.now(),
    },
  ];
}

/** Upsert of tool_call: tool_use_start pre-creates the card, tool_call finalizes it. */
export function upsertToolCall(prev: ChatMessage[], callId: string, name: string, args: any, messageId?: string): ChatMessage[] {
  if (messageId) return updateMessage(prev, messageId, m => upsertToolCall([m], callId, name, args)[0]);
  const argsStr = prettyArgs(args);
  for (let i = prev.length - 1; i >= 0; i--) {
    const m = prev[i];
    if (m.role !== "assistant") continue;
    const bi = m.blocks.findIndex(
      (b) => b.type === "tool_call" && b.toolId === callId,
    );
    if (bi >= 0) {
      const blocks = [...m.blocks];
      blocks[bi] = { ...blocks[bi], toolName: name || blocks[bi].toolName, toolArgs: argsStr || blocks[bi].toolArgs };
      return [...prev.slice(0, i), { ...m, blocks }, ...prev.slice(i + 1)];
    }
    // Keep scanning: the call card may live in an EARLIER carrier (a
    // steering/retry opened a new one). Stopping at the first assistant
    // would duplicate the card.
  }
  const toolBlock: ContentBlock = {
    type: "tool_call",
    toolId: callId,
    toolName: name,
    toolArgs: argsStr,
  };

  const last = prev[prev.length - 1];
  if (last && last.role === "assistant") {
    return [
      ...prev.slice(0, -1),
      { ...last, blocks: [...last.blocks, toolBlock] },
    ];
  }
  return [
    ...prev,
    {
      id: `asst_${Date.now()}`,
      role: "assistant",
      turnIndex: last?.turnIndex,
      streaming: true,
      blocks: [toolBlock],
      time: Date.now(),
    },
  ];
}

/** Appends streaming args to the existing tool_call (without card: no-op). */
export function appendToolArgsDelta(prev: ChatMessage[], callId: string, delta: string, messageId?: string): ChatMessage[] {
  if (messageId) return updateMessage(prev, messageId, m => appendToolArgsDelta([m], callId, delta)[0]);
  for (let i = prev.length - 1; i >= 0; i--) {
    const m = prev[i];
    if (m.role !== "assistant") continue;
    const bi = m.blocks.findIndex(
      (b) => b.type === "tool_call" && b.toolId === callId,
    );
    if (bi >= 0) {
      const blocks = [...m.blocks];
      blocks[bi] = { ...blocks[bi], toolArgs: (blocks[bi].toolArgs || "") + delta };
      return [...prev.slice(0, i), { ...m, blocks }, ...prev.slice(i + 1)];
    }
  }
  return prev;
}

/** Appends tool_result to the active assistant (or opens a new carrier). */
export function appendToolResult(
  prev: ChatMessage[],
  callId: string,
  result: string | undefined,
  isError?: boolean,
  startedAt?: number,
  durationMs?: number,
  details?: any,
  messageId?: string,
): ChatMessage[] {
  if (messageId) return updateMessage(prev,messageId,m=>appendToolResult([m],callId,result,isError,startedAt,durationMs,details)[0]);
  const target = prev.findLastIndex(m => m.role === "assistant" && m.blocks.some(b => b.toolId === callId));
  // An orphan result (call cut by edit/regenerate, or a late event) must not
  // pollute an unrelated completed bubble: only the ACTIVE streaming carrier
  // may host it without a matching call card; otherwise open a dedicated one.
  const last = prev[prev.length - 1];
  const fallback = target < 0 && last?.role === "assistant" && last.streaming ? prev.length - 1 : -1;
  const index = target >= 0 ? target : fallback;
  const carrier = index >= 0 ? prev[index] : undefined;
  const detailed = result == null ? null : stripToolEnvelopeDetailed(result);
  const env = detailed && Object.keys(detailed.attrs).length
    ? {
        ...(details as any),
        ...(detailed.attrs.truncated === "true" ? { truncated: true, ...(detailed.attrs.page ? { page: detailed.attrs.page } : {}) } : {}),
        env: detailed.attrs,
        footer: detailed.footer,
      }
    : details;
  const resBlock: ContentBlock = {
    type: "tool_result", toolId: callId,
    toolResult: detailed ? detailed.body : result,
    toolStartedAt: startedAt, toolDurationMs: startedAt ? durationMs || 0 : undefined,
    isError: !!isError, toolDetails: env,
  };
  if (carrier?.role === "assistant") {
    const blocks = [...carrier.blocks];
    const existing = blocks.findIndex(b => b.type === "tool_result" && b.toolId === callId);
    if (existing >= 0) {
      // A replayed detach placeholder must not undo a terminal background fold.
      if ((blocks[existing].toolDetails as any)?.detached && !(details as any)?.detached) return prev;
      // Keep the hoisted envelope stamp: the live event carries no raw index,
      // and cutTail prunes orphaned results by it (BUG 30).
      blocks[existing] = { ...resBlock, srcIdx: blocks[existing].srcIdx };
    } else blocks.push(resBlock);
    return [...prev.slice(0,index),{...carrier,blocks},...prev.slice(index+1)];
  }
  return [...prev,{id:`tools_${callId}`,role:"assistant",blocks:[resBlock],time:0}];
}

/** Stamps thinking duration onto the most recent assistant that actually
 * thought. Messages without reasoning keep no duration (a stop landing on
 * a fresh empty carrier must not mint a phantom "0s"), and sub-second
 * thinkings clamp to 1s — same convention as the persisted meta. */
export function stampDuration(prev: ChatMessage[], dur: number): ChatMessage[] {
  for (let i = prev.length - 1; i >= 0; i--) {
    if (prev[i].role !== "assistant") continue;
    const thought = prev[i].blocks.some((b) => b.type === "reasoning" && !!b.reasoning?.trim());
    if (!thought) continue;
    const m = { ...prev[i], thinkingDuration: Math.max(1, dur) };
    return [...prev.slice(0, i), m, ...prev.slice(i + 1)];
  }
  return prev;
}

/** Optimistic cut of the rendered tail (edit/regenerate): discards messages
 * with srcIdx beyond the retained raw index. Rows without a raw index
 * (pending optimistic echoes) are never retained by a keep >= 0 cut — they
 * describe intent for a tail that is being discarded; keepRawIdx -1 clears
 * everything (matches handleTruncated's "cut all"). A hoisted tool_result
 * block knows its own raw envelope index (its carrier may be far older), so
 * it is pruned even when the carrier itself survives the cut. */
export function cutTail(prev: ChatMessage[], keepRawIdx: number): ChatMessage[] {
  if (keepRawIdx < 0) return [];
  const cut = prev.findIndex((m) => (m.srcIdx ?? -1) > keepRawIdx);
  const bound = cut < 0 ? prev.length : cut;
  const kept: ChatMessage[] = [];
  let changed = cut >= 0;
  for (let i = 0; i < bound; i++) {
    const m = prev[i];
    // Unstamped rows (pending optimistic echoes) are never raw-addressable:
    // a keep >= 0 cut discards them together with the tail.
    if (m.srcIdx == null) { changed = true; continue; }
    // A hoisted tool_result carries its own raw envelope index (its carrier
    // may be far older): prune it even when the carrier survives the cut.
    if (!m.blocks.some((b) => b.type === "tool_result" && b.srcIdx != null && b.srcIdx > keepRawIdx)) {
      kept.push(m);
      continue;
    }
    kept.push({ ...m, blocks: m.blocks.filter((b) => !(b.type === "tool_result" && b.srcIdx != null && b.srcIdx > keepRawIdx)) });
    changed = true;
  }
  return changed ? kept : prev;
}

/** Merges assistant_message: merges into the last assistant or opens a bubble
 * (reasoning first — newest on top —, thinking duration preserved). */
export function mergeAssistantMessage(prev: ChatMessage[], ev: any): ChatMessage[] {
  const id = ev.message?.id || ev.messageId;
  const index = id ? prev.findIndex(m => m.id === id) : typeof ev.index === "number"
    ? prev.findIndex(m => m.srcIdx === ev.index)
    : prev.at(-1)?.role === "assistant" ? prev.length - 1 : -1;
  const old = prev[index];
  const blocks = parseContentBlocks(ev.message);
  const calls = new Set(blocks.filter(b => b.type === "tool_call").map(b => b.toolId));
  const results = (old?.blocks || []).filter(b => b.type === "tool_result" && calls.has(b.toolId));
  const reason = blocks.filter(b => b.type === "reasoning").reverse();
  const duration = Number(ev.message?.meta?.thinking_ms);
  const message: ChatMessage = {
    id: id || old?.id || `msg_${ev.index}`, role:"assistant",
    blocks:[...reason,...blocks.filter(b=>b.type!=="reasoning"),...results],
    time: parseMessageTime(ev.message?.time) || parseMessageTime(old?.time) || Date.now(),
    srcIdx:ev.index ?? old?.srcIdx, turnIndex:ev.message?.turnIndex ?? ev.turnIndex ?? old?.turnIndex,
    streaming:false,
    thinkingDuration:duration>0 ? Math.max(1,Math.ceil(duration/1000)) : old?.thinkingDuration,
    turnDurationMs:Number(ev.message?.meta?.turn_ms)>0 ? Number(ev.message.meta.turn_ms) : old?.turnDurationMs,
    ...(ev.message?.meta?.stop_length_continuation === "true" || old?.hasContinuationText ? { hasContinuationText: true } : {}),
  };
  return index>=0 ? [...prev.slice(0,index),message,...prev.slice(index+1)] : orderedMessages([...prev,message]);
}

/** A model step has one daemon identity across deltas, commit and snapshots. */
export function pushAssistantCarrier(prev: ChatMessage[], index?: number, turnIndex?: number, messageId?: string): ChatMessage[] {
  if (messageId && prev.some(m=>m.id===messageId)) return prev;
  const kept = index == null ? prev : prev.filter(m => m.srcIdx == null || m.srcIdx < index);
  return [...kept,{id:messageId || (index==null ? `asst_${crypto.randomUUID()}` : `msg_${index}`),
    srcIdx:index,turnIndex:turnIndex ?? prev.at(-1)?.turnIndex,streaming:true,role:"assistant",blocks:[],time:0}];
}

function updateMessage(prev: ChatMessage[], id: string, update: (m: ChatMessage) => ChatMessage): ChatMessage[] {
  const index=prev.findIndex(m=>m.id===id);
  if(index<0 || prev[index].role!=="assistant") return prev;
  return [...prev.slice(0,index),update(prev[index]),...prev.slice(index+1)];
}

export function orderedMessages(messages: ChatMessage[]): ChatMessage[] {
  return messages.toSorted((a,b)=>(a.srcIdx ?? Infinity)-(b.srcIdx ?? Infinity));
}

/** A tail snapshot replaces its raw range, including removed/retried rows.
 * Older pages remain intact; snapshot order is authoritative. Rows without a
 * raw index (optimistic echo, live carrier) are pending intent, not "old
 * tail" — a refresh must not wipe them; they are the newest content
 * (orderedMessages sorts them last), so they follow the snapshot tail. */
export function mergeTranscriptTail(prev: ChatMessage[], tail: ChatMessage[], firstIndex: number): ChatMessage[] {
  const ids = new Set(tail.map((m) => m.id));
  const merged = [
    ...prev.filter((m) => m.srcIdx != null && m.srcIdx < firstIndex && !ids.has(m.id)),
    ...tail,
    ...prev.filter((m) => m.srcIdx == null && !ids.has(m.id)),
  ];
  return prev.length > 0 ? preserveTransientToolPreviews(prev, merged) : merged;
}

/** Turn transition when becoming idle (turn end without endedAt). */
export function normalizeTurnActivity(turn: any, previous: TurnActivity | null = null, fallback?: string): TurnActivity | null {
  if (!turn || !Number.isFinite(turn.startedAt)) return null;
  const status = turn.status === "done"
    ? (previous?.startedAt === turn.startedAt && previous?.status === "cancelled" ? "cancelled" : "completed")
    : turn.status || fallback;
  if (!["running", "cancelling", "cancelled", "completed", "failed"].includes(status)) return null;
  return { ...turn, status };
}

export function finishTurn(turn: TurnActivity | null): TurnActivity | null {
  return turn && !turn.endedAt
    ? {
        ...turn,
        endedAt: Date.now(),
        status: turn.status === "cancelling" ? "cancelled" : turn.status === "running" ? "completed" : turn.status,
      }
    : turn;
}

/** Message-local references, never guessed from filenames shared across turns. */
export function parseMessageAttachments(message: any): import("../viewTypes").StoredAttachment[] {
  try {
    const refs = JSON.parse(message.meta?.attachments || "[]");
    return Array.isArray(refs) ? refs.filter((a) => a && typeof a.id === "string" && typeof a.name === "string") : [];
  } catch { return []; }
}
