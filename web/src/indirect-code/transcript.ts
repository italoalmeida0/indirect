import type { ChatMessage, ContentBlock, RenderBlock, ToolUnit, TurnBalloon, TurnEntry } from "./types";
import { formatDurationSecs } from "./utils/format";
import { displayToolArgs, hasNonWhitespace, withoutContinueNudges, withoutTodoActivity } from "./live";
import { parseExploreView, parseSessionHistoryView } from "./utils/contextTools";
import { parseGoalToolView } from "./utils/goalTools";
import { isMcpToolName, parseMcpCallMeta } from "./utils/mcpTools";
import { bodyWithoutFooter, stripToolEnvelopeDetailed } from "./utils/envelope";
import { extractTodoItems, resolveWidgetId } from "./utils/tools";
import { parseInspectSymbols } from "./utils/toolTrees";

/** bg_cancel/bg_check kind: run_code vs terminal. The daemon includes the
 * kind in the result header ("Background Task (run_code) — …"); fall back
 * to the job registry via toolDetails when present. */
function bgTaskKind(args: any, res: string, env?: Record<string, string>, details?: any): "bash" | "run_code" {
  const k = String(env?.kind || details?.kind || "").toLowerCase();
  if (k === "run_code" || k === "bash") return k;
  const m = /Background Task \((bash|run_code)\)/.exec(res || "");
  if (m) return m[1] as "bash" | "run_code";
  const ak = String((args as any)?.kind || "").toLowerCase();
  if (ak === "run_code") return ak;
  return "bash";
}
function bgCancelKind(args: any, res: string, env?: Record<string, string>, details?: any): string {
  return bgTaskKind(args, res, env, details);
}
function bgCheckKind(args: any, res: string, env?: Record<string, string>, details?: any): string {
  return bgTaskKind(args, res, env, details);
}
/** Extracts the "LX-Y" range from a bg_check result (envelope page attr,
 * legacy header "Lines X–Y of N") for the row target. */
function bgCheckRange(res: string, env?: Record<string, string>): string {
  const pm = /^(\d+)-(\d+)\//.exec(env?.page || "");
  if (pm) return `L${pm[1]}-${pm[2]}`;
  const m = /Lines (\d+)[–-](\d+) of \d+/.exec(res || "");
  if (m) return `L${m[1]}-${m[2]}`;
  return "";
}

function hasVisibleText(message: ChatMessage): boolean {
  return message.blocks.some((b) => b.type === "text" && hasNonWhitespace(b.text));
}

function hasToolActivity(message: ChatMessage): boolean {
  return message.blocks.some((b) => b.type === "tool_call" || b.type === "tool_result");
}

/**
 * Ephemeral interim text (Talk-style turns): a plain assistant text segment
 * is shown while it streams, but once a tool call, a new thinking run or an
 * image lands after it in the same turn, the segment is superseded and stops
 * rendering — only the turn's trailing text stays visible as the final
 * answer. Summary (`hasSummary`) and completion (`hasCompletion`) texts are
 * deliberate user-facing signals and are never superseded, so workspace
 * turns (whose only visible texts are those projections) are unaffected.
 * Display-only: raw messages and srcIdx mapping are untouched, and messages
 * are kept even when emptied so turn structure stays stable.
 */
function stripEphemeralTurnText(turnMsgs: ChatMessage[]): ChatMessage[] {
  let ordinal = 0;
  let lastSuperseder = -1;
  const candidateAt = new Map<string, number>(); // "msg:block" -> ordinal
  for (let mi = 0; mi < turnMsgs.length; mi++) {
    const m = turnMsgs[mi];
    const candidate =
      m.role === "assistant" && !m.hasCompletion && !m.hasSummary && !m.hasUserMessage && !m.hasContinuationText;
    for (let bi = 0; bi < m.blocks.length; bi++) {
      const b = m.blocks[bi];
      if (candidate && b.type === "text" && hasNonWhitespace(b.text)) {
        candidateAt.set(`${mi}:${bi}`, ordinal);
      } else if (
        b.type === "tool_call" ||
        b.type === "image" ||
        (b.type === "reasoning" && hasNonWhitespace(b.reasoning))
      ) {
        lastSuperseder = ordinal;
      }
      ordinal++;
    }
  }
  if (lastSuperseder < 0 || candidateAt.size === 0) return turnMsgs;
  let changed = false;
  const out = turnMsgs.map((m, mi) => {
    const blocks = m.blocks.filter((_, bi) => {
      const at = candidateAt.get(`${mi}:${bi}`);
      return at === undefined || at > lastSuperseder;
    });
    if (blocks.length === m.blocks.length) return m;
    changed = true;
    return { ...m, blocks };
  });
  return changed ? out : turnMsgs;
}

/** Per-row session costs with the output bucket split pro-rata between
 * plain output and reasoning (same unit price, so the split is exact).
 * Null when the daemon reported no pricing — callers then hide costs. */
export function usageCosts(usage: {
  outTok: number; reasoningTok: number; costUsd: number;
  costInUsd?: number; costCacheUsd?: number; costOutUsd?: number;
}): { total: number; input: number; cache: number; output: number; reasoning: number } | null {
  const ci = usage.costInUsd || 0;
  const cc = usage.costCacheUsd || 0;
  const co = usage.costOutUsd || 0;
  if (ci + cc + co <= 0 && !(usage.costUsd > 0)) return null;
  const out = Math.max(0, usage.outTok || 0);
  const reason = Math.min(Math.max(0, usage.reasoningTok || 0), out);
  const reasoningShare = out > 0 ? (co * reason) / out : 0;
  return {
    total: usage.costUsd || 0,
    input: ci,
    cache: cc,
    output: co - reasoningShare,
    reasoning: reasoningShare,
  };
}

/** USD with 2 decimals, truncated (never rounded up): $0.001 shows
 * as $0.00. */
export function fmtUsd(v: number): string {
  const n = Number(v) || 0;
  return (Math.floor(n * 100) / 100).toFixed(2);
}

/** Share of input tokens served from cache: cache / (fresh + cache).
 * Null when nothing was read yet — the caller then shows bare "Cache". */
export function cacheHitPct(usage: { inTok: number; cacheTok: number }): number | null {
  const total = (usage.inTok || 0) + (usage.cacheTok || 0);
  if (total <= 0) return null;
  return Math.round((100 * (usage.cacheTok || 0)) / total);
}

/** Max chars for the live turn hint shown next to "Working · <time>". */
const TURN_HINT_MAX_CHARS = 100;
const TURN_HINT_SCAN_CAP = 512;

function isWhitespaceAt(s: string, idx: number): boolean {
  const c = s.charCodeAt(idx);
  if (c <= 32) return c === 32 || (c >= 9 && c <= 13);
  return c >= 0x00a0 && /\s/.test(s[idx]!);
}

/** Bounded O(1) single-line text extractor for an assistant message.
 * Collapses whitespace across text blocks and stops immediately once collapsed
 * length exceeds `maxLen`, avoiding `.replace(/\s+/g, " ")` over 100KB prose. */
function assistantSingleLineBounded(
  message: ChatMessage,
  maxLen: number,
  truncate: boolean,
): string {
  let out = "";
  let pendingSpace = false;
  let scannedAfterStart = 0;
  for (let bi = 0; bi < message.blocks.length; bi++) {
    const b = message.blocks[bi]!;
    if (b.type !== "text" || !b.text) continue;
    const s = b.text;
    if (out.length > 0) pendingSpace = true;
    let i = 0;
    while (i < s.length) {
      if (out.length > 0 && scannedAfterStart >= TURN_HINT_SCAN_CAP) {
        return truncate ? (out.length > maxLen ? out.slice(0, maxLen - 1) + "…" : out) : "";
      }
      if (isWhitespaceAt(s, i)) {
        if (out.length > 0) {
          pendingSpace = true;
          scannedAfterStart++;
        }
        i++;
        continue;
      }
      if (pendingSpace) {
        if (out.length >= maxLen) {
          return truncate ? out.slice(0, maxLen - 1) + "…" : "";
        }
        out += " ";
        pendingSpace = false;
      }
      const runStart = i;
      const needed = maxLen - out.length + 1;
      const runLimit = Math.min(s.length, runStart + needed);
      i++;
      while (i < runLimit && !isWhitespaceAt(s, i)) i++;
      const runLen = i - runStart;
      scannedAfterStart += runLen;
      if (out.length + runLen > maxLen) {
        if (!truncate) return "";
        const take = Math.max(0, maxLen - 1 - out.length);
        return (out + s.slice(runStart, runStart + take)).slice(0, maxLen - 1) + "…";
      }
      out += s.slice(runStart, i);
    }
  }
  return out;
}

/** Latest short (<100 chars) assistant text of the current turn: the turn
 * is the max stamped turnIndex, or — when nothing is stamped yet (live
 * streaming) — the tail after the last user turn-start message. Walks
 * back so a long/streaming bubble falls through to an earlier short one. */
export function latestShortTurnMessage(messages: ChatMessage[]): string {
  if (!messages || messages.length === 0) return "";
  let maxStamped = 0;
  for (const m of messages) {
    if (typeof m.turnIndex === "number" && m.turnIndex > maxStamped) maxStamped = m.turnIndex;
  }
  let turnMsgs: ChatMessage[];
  if (maxStamped > 0) {
    let start = messages.findIndex((m) => m.turnIndex === maxStamped);
    for (let i = messages.length - 1; i > start; i--) {
      if (isTurnStartMessage(messages[i]) && messages[i].turnIndex !== maxStamped) { start = i + 1; break; }
    }
    turnMsgs = messages.slice(start);
  } else {
    let start = 0;
    for (let i = messages.length - 1; i >= 0; i--) {
      if (isTurnStartMessage(messages[i])) { start = i + 1; break; }
    }
    turnMsgs = messages.slice(start);
  }
  // Use the same successful-signal projection as the transcript. Pending or
  // rejected summary arguments must not leak through the Working hint.
  const visible = withoutTodoActivity(turnMsgs);
  for (let i = visible.length - 1; i >= 0; i--) {
    if (!visible[i].hasSummary && !visible[i].hasUserMessage) continue;
    const text = assistantSingleLineBounded(visible[i], TURN_HINT_MAX_CHARS, true);
    if (text) return text;
  }

  // In tool turns without an explicit summary tool call, suppress conversational chatter hints.
  if (turnMsgs.some(hasToolActivity)) {
    return "";
  }

  for (let i = turnMsgs.length - 1; i >= 0; i--) {
    const m = turnMsgs[i];
    if (m.role !== "assistant") continue;
    const text = assistantSingleLineBounded(m, TURN_HINT_MAX_CHARS - 1, false);
    if (text) return text;
  }
  return "";
}

/** Pair tool calls with results across a turn, in display order.
 * Duplicate calls with the same id (pre-created card + finalized call)
 * merge into one unit so no result-less orphan lingers mid-list. */
function pushCallUnit(units: ToolUnit[], byId: Map<string, ToolUnit>, block: ContentBlock): void {
  const existing = block.toolId ? byId.get(block.toolId) : undefined;
  if (existing) {
    existing.call = block;
    return;
  }
  const unit: ToolUnit = { id: block.toolId, call: block };
  units.push(unit);
  if (block.toolId) byId.set(block.toolId, unit);
}

function pairTurnUnits(turnMsgs: ChatMessage[]): ToolUnit[] {
  const units: ToolUnit[] = [];
  const byId = new Map<string, ToolUnit>();
  for (const message of turnMsgs) {
    for (const block of message.blocks) {
      if (block.type === "tool_call") {
        pushCallUnit(units, byId, block);
      } else if (block.type === "tool_result") {
        const unit = block.toolId ? byId.get(block.toolId) : undefined;
        if (unit) unit.result = block;
        else {
          const orphan = { id: block.toolId, result: block };
          units.push(orphan);
          if (block.toolId) byId.set(block.toolId, orphan);
        }
      }
    }
  }
  return units;
}

/** Ordered aggregate rows for a tool/thinking block, in stored (daemon) block order.
 * Tool runs stay merged across messages until a thinking/image entry breaks them. */
function buildTurnEntries(turnMsgs: ChatMessage[]): TurnEntry[] {
  const entries: TurnEntry[] = [];
  let run: ToolUnit[] = [];
  let runMsg: ChatMessage | null = null;
  const byId = new Map<string, ToolUnit>();
  const flushRun = () => {
    if (run.length && runMsg) entries.push({ kind: "tools", msg: runMsg, units: run });
    run = [];
    runMsg = null;
  };
  for (const message of turnMsgs) {
    const reasoning = message.blocks.filter((b) => b.type === "reasoning" && hasNonWhitespace(b.reasoning));
    // Stored (daemon) order, newest first; stored[0] is the live one.
    for (let r = 0; r < reasoning.length; r++) {
      flushRun();
      entries.push({ kind: "thinking", msg: message, block: reasoning[r], nth: r, isNewest: r === 0 });
    }
    for (const block of message.blocks) {
      if (block.type === "tool_call") {
        if (!runMsg) runMsg = message;
        pushCallUnit(run, byId, block);
      } else if (block.type === "tool_result") {
        const unit = block.toolId ? byId.get(block.toolId) : undefined;
        if (unit) {
          unit.result = block;
        } else {
          if (!runMsg) runMsg = message;
          const orphan = { id: block.toolId, result: block };
          run.push(orphan);
          if (block.toolId) byId.set(block.toolId, orphan);
        }
      } else if (block.type === "image") {
        flushRun();
        entries.push({ kind: "image", msg: message, block });
      }
    }
  }
  flushRun();
  return entries.map((entry, index) => ({
    ...entry,
    id: entry.kind === "tools"
      ? `${entry.msg.id}:tools:${entry.units[0]?.id || index}`
      : `${entry.msg.id}:${entry.kind}:${"nth" in entry ? entry.nth : index}`,
  }));
}

function buildTurnBlocks(turnMsgs: ChatMessage[], turnKey: string): RenderBlock[] {
  const blocks: RenderBlock[] = [];
  let currentGroup: ChatMessage[] = [];

  const flushGroup = (textMsg?: ChatMessage) => {
    if (currentGroup.length === 0 && !textMsg) return;
    const groupMsgs = textMsg && !currentGroup.includes(textMsg)
      ? [...currentGroup, textMsg]
      : [...currentGroup];
    const entries = buildTurnEntries(groupMsgs);
    const leadMsg = groupMsgs[0] || textMsg!;
    const blockId = leadMsg.id;

    if (entries.length > 0) {
      blocks.push({
        kind: "series",
        id: blockId,
        turnKey,
        msg: leadMsg,
        extras: groupMsgs.slice(1),
        units: pairTurnUnits(groupMsgs),
        entries,
        textMsg,
      });
    } else {
      const singleMsg = textMsg || leadMsg;
      blocks.push({ kind: "single", id: singleMsg.id, turnKey, msg: singleMsg });
    }
    currentGroup = [];
  };

  for (const m of turnMsgs) {
    if (hasVisibleText(m)) {
      currentGroup.push(m);
      flushGroup(m);
    } else {
      currentGroup.push(m);
    }
  }
  flushGroup(undefined);
  return blocks;
}

type RenderCache = Map<string, { messages: ChatMessage[]; blocks: RenderBlock[] }>;

/** Per-view cache: immutable message identities invalidate only changed turns.
 * Keeping only the latest turn set bounds retention across session switches. */
export function createRenderBlockBuilder() {
  const cache: RenderCache = new Map();
  return (messages: ChatMessage[]) => buildRenderBlocks(messages, cache);
}

/** One aggregate per contiguous tool execution/thinking run; visible text
 * messages (summaries, completions, direct answers) separate as individual
 * bubbles. Source indices remain attached to the original daemon messages. */
export function buildRenderBlocks(
  messages: ChatMessage[], cache?: RenderCache,
): RenderBlock[] {
  const list = withoutContinueNudges(withoutTodoActivity(messages));
  const result: RenderBlock[] = [];
  const nextCache: RenderCache = new Map();

  for (let i = 0; i < list.length; i++) {
    const head = list[i];
    // Turn identity shared by every block of the turn: the daemon's turn
    // sequence keeps mid-turn steering splits unified, and the group's lead
    // message id covers legacy messages without a stamped turnIndex. Live
    // state is turn-scoped — consumers match this key, never block position.
    const turnKey = head.turnIndex != null ? `turn:${head.turnIndex}` : `msg:${head.id}`;
    if (head.role === "user") {
      const cachedUser = cache?.get(head.id);
      if (cachedUser && cachedUser.messages.length === 1 && cachedUser.messages[0] === head) {
        result.push(...cachedUser.blocks);
        nextCache.set(head.id, cachedUser);
      } else {
        const userBlock: RenderBlock = { kind: "single", id: head.id, turnKey, msg: head };
        result.push(userBlock);
        nextCache.set(head.id, { messages: [head], blocks: [userBlock] });
      }
      continue;
    }

    let turnEnd = i;
    while (turnEnd + 1 < list.length && list[turnEnd + 1].role !== "user" &&
      !(head.turnIndex && list[turnEnd + 1].turnIndex && head.turnIndex !== list[turnEnd + 1].turnIndex)) turnEnd++;
    const turnMsgs = list.slice(i, turnEnd + 1);
    const cached = cache?.get(head.id);
    if (cached && cached.messages.length === turnMsgs.length && cached.messages.every((m, index) => m === turnMsgs[index])) {
      result.push(...cached.blocks); nextCache.set(head.id, cached); i = turnEnd; continue;
    }
    const blocks = buildTurnBlocks(stripEphemeralTurnText(turnMsgs), turnKey);
    result.push(...blocks);
    nextCache.set(head.id, { messages: turnMsgs, blocks });
    i = turnEnd;
  }
  if (cache) { cache.clear(); for (const [key, value] of nextCache) cache.set(key, value); }
  return result;
}

/** Wall-clock duration belongs to the turn, regardless of its presentation. */
export function blockTurnDuration(block: RenderBlock): number | undefined {
  const messages = block.kind === "series"
    ? (block.textMsg ? [block.textMsg, block.msg, ...block.extras] : [block.msg, ...block.extras])
    : [block.msg];
  return messages.find((m) => Number.isFinite(m.turnDurationMs) && (m.turnDurationMs ?? 0) > 0)?.turnDurationMs;
}

/** Completion/creation timestamp (epoch ms) for a render block, ignoring invalid/zero stamps. */
export function blockTimestamp(block: RenderBlock): number | undefined {
  const valid = (t: number | undefined): number | undefined =>
    typeof t === "number" && Number.isFinite(t) && t > 0 ? t : undefined;
  if (block.kind === "series") {
    const textTime = valid(block.textMsg?.time);
    if (textTime !== undefined) return textTime;
    for (let i = block.extras.length - 1; i >= 0; i--) {
      const extraTime = valid(block.extras[i]?.time);
      if (extraTime !== undefined) return extraTime;
    }
    return valid(block.msg.time);
  }
  return valid(block.msg.time);
}

/** Strip only the daemon's terminal footer. Preserve actual command output. */
export function terminalPresentation(text: string): {output:string; durationMs?:number} {
  const match = /\n\[exit -?\d+\](?: \(full output: ([^\n]+)\))? {2}Took ((?:\d+h ?)?(?:\d+m ?)?(?:[\d.]+s)?)\s*$/.exec(text);
  if (!match) return {output:text};
  return {output:text.slice(0, match.index).trimEnd() + (match[1] ? `\n\nFull output: ${match[1]}` : ""),
    durationMs:Array.from(match[2].matchAll(/([\d.]+)([hms])/g)).reduce((sum, part) => sum + Number(part[1])*({h:3600000,m:60000,s:1000}[part[2]] || 0), 0)};
}

export function baseNameOf(p?: string): string {
  if (!p) return "";
  const t = String(p).replace(/\\/g, "/").replace(/\/+$/, "");
  const i = t.lastIndexOf("/");
  return i >= 0 ? t.slice(i + 1) : t;
}

export function diffStat(text: string): { add: number; del: number } {
  let add = 0;
  let del = 0;
  for (const ln of (text || "").split("\n")) {
    const clean = ln.replace(/^\d+:/, "");
    if (clean.startsWith("+") && !clean.startsWith("+++")) add++;
    else if (clean.startsWith("-") && !clean.startsWith("---")) del++;
  }
  return { add, del };
}

export interface ToolSummary {
  icon: string;
  verb: string;
  target: string;
  stat?: string;
  statAdd?: number;
  statDel?: number;
}

function isCleanQuestionLabel(text: any): boolean {
  if (typeof text !== "string") return false;
  const t = text.trim();
  if (!t) return false;
  if (t.startsWith("[") || t.startsWith("{") || t.includes('"header"') || t.includes('"options"') || t.includes('{"')) {
    return false;
  }
  return true;
}

function extractQuestionItems(args: any): any[] {
  if (!args) return [];
  if (Array.isArray(args)) return args;

  const raw = args.questions ?? args.question;
  if (!raw) return [];

  if (typeof raw === "string") {
    const trimmed = raw.trim();
    if (trimmed.startsWith("[") || trimmed.startsWith("{")) {
      try {
        const parsed = JSON.parse(trimmed);
        if (Array.isArray(parsed)) return parsed;
        if (parsed && typeof parsed === "object") {
          return Array.isArray(parsed.questions)
            ? parsed.questions
            : Array.isArray(parsed.question)
              ? parsed.question
              : [parsed];
        }
      } catch {
        return [];
      }
    }
    if (isCleanQuestionLabel(trimmed)) {
      return [{ question: trimmed }];
    }
    return [];
  }

  if (Array.isArray(raw)) return raw;
  if (typeof raw === "object") {
    if (Array.isArray(raw.questions)) return raw.questions;
    if (Array.isArray(raw.question)) return raw.question;
    return [raw];
  }

  return [];
}


function editsLineStat(edits: unknown): { add: number; del: number } {
  if (!Array.isArray(edits)) return { add: 0, del: 0 };
  let add = 0;
  let del = 0;
  for (const item of edits) {
    if (!item || typeof item !== "object") continue;
    const oldRaw = (item as any).old_text ?? (item as any).old;
    const newRaw = (item as any).new_text ?? (item as any).new;
    if (typeof oldRaw !== "string" && typeof newRaw !== "string") continue;
    const oldLines = typeof oldRaw === "string" && oldRaw.length > 0 ? oldRaw.split("\n") : [];
    const newLines = typeof newRaw === "string" && newRaw.length > 0 ? newRaw.split("\n") : [];
    let prefix = 0;
    while (prefix < oldLines.length && prefix < newLines.length && oldLines[prefix] === newLines[prefix]) {
      prefix++;
    }
    let suffix = 0;
    while (
      suffix < oldLines.length - prefix &&
      suffix < newLines.length - prefix &&
      oldLines[oldLines.length - 1 - suffix] === newLines[newLines.length - 1 - suffix]
    ) {
      suffix++;
    }
    del += oldLines.length - prefix - suffix;
    add += newLines.length - prefix - suffix;
  }
  return { add, del };
}

/**
 * Lowercase the leading sentence-capitalized word of an AI-authored summary
 * when it renders directly after a verb prefix in a tool row (e.g. "Ran" +
 * "Check status something" -> "Ran check status something"), while preserving
 * acronyms ("API", "E2E", "CI"), PascalCase/product names ("TypeScript",
 * "GitHub", "SQLite"), drive/file paths, code identifiers ("Foo.bar",
 * "Foo_bar"), and standalone "I".
 */
export function decapitalizeToolTarget(text: string): string {
  if (!text) return text;
  // Isolate the leading word token (up to whitespace or #L range suffix).
  const firstToken = text.split(/[\s#]/, 1)[0] ?? "";
  if (firstToken.length < 2) return text;
  if (!/^\p{Lu}\p{Ll}/u.test(firstToken)) return text;
  if (/\p{Lu}/u.test(firstToken.slice(1))) return text;
  if (/[._/\\(:]/.test(firstToken)) return text;
  return text[0]!.toLowerCase() + text.slice(1);
}

/** Returns a concise single-line human summary for background task headers and
 * bodies, rejecting multiline or overly long raw command/script payloads. */
export function conciseBgSummary(raw: unknown, maxLen = 90): string {
  if (typeof raw !== "string") return "";
  if (/[\r\n]/.test(raw)) return "";
  const clean = raw.replace(/\s+/g, " ").trim();
  if (!clean || clean.length > 120) return "";
  return clean.length > maxLen ? clean.slice(0, maxLen) + "…" : clean;
}

/** Resolves a concise human summary from a session background job record.
 * Jobs with a distinct command preview surface their summary label; legacy jobs
 * (where label == command) only surface concise single-line labels (<=64 chars). */
export function bgJobSummary(
  job?: { label?: string; command?: string } | null,
  maxLen = 80,
): string {
  if (!job || typeof job.label !== "string") return "";
  if (/[\r\n]/.test(job.label)) return "";
  const label = job.label.replace(/\s+/g, " ").trim();
  if (!label) return "";
  const cmd = typeof job.command === "string" ? job.command.replace(/\s+/g, " ").trim() : "";
  if (cmd && label !== cmd) {
    return conciseBgSummary(label, maxLen);
  }
  return label.length <= 64 ? label : "";
}

function unwrapToolSummaryInput(res: string, details: any): { cleanRes: string; mergedDetails: any } {
  if (!res || !res.includes("<tool_result")) {
    return { cleanRes: res, mergedDetails: details };
  }
  const stripped = stripToolEnvelopeDetailed(res);
  if (Object.keys(stripped.attrs).length === 0) {
    return { cleanRes: stripped.body, mergedDetails: details };
  }
  return {
    cleanRes: stripped.body,
    mergedDetails: {
      ...(details && typeof details === "object" ? details : {}),
      env: { ...stripped.attrs, ...(details?.env || {}) },
    },
  };
}

function compactCharCount(chars: number): string {
  if (chars >= 1000) {
    const rounded = (Math.round(chars / 100) / 10).toFixed(1).replace(/\.0$/, "");
    return `${rounded}k chars`;
  }
  return `${chars} chars`;
}

export interface ImageCropRegion {
  x1: number;
  y1: number;
  x2: number;
  y2: number;
  units?: "norm" | "px";
}

export interface ImageCropRect {
  x1: number;
  y1: number;
  x2: number;
  y2: number;
  width: number;
  height: number;
}

export interface ImageReadDetails {
  path: string;
  media: string;
  origMedia?: string;
  formatLabel: string;
  origFormatLabel?: string;
  width?: number;
  height?: number;
  origWidth?: number;
  origHeight?: number;
  resized: boolean;
  converted: boolean;
  bytes?: number;
  origBytes?: number;
  sha256?: string;
  blobSha256?: string;
  inlineImageData?: string;
  previewDataUrl?: string;
  cropRegion?: ImageCropRegion;
  cropRect?: ImageCropRect;
  pdfPage?: number;
  pdfPages?: number;
  pdfDpi?: number;
  hints: string[];
}

const IMAGE_READ_EXT_RE = /\.(png|jpe?g|gif|webp|bmp)$/i;
const PDF_READ_EXT_RE = /\.pdf$/i;
const FULL_HEX_SHA256_RE = /^[a-f0-9]{64}$/i;
const SAFE_DATA_IMAGE_URL_RE = /^data:image\/[a-z0-9.+-]+;base64,[a-z0-9+/=\s]+$/i;
const IMAGE_READ_HEADER_RE = /^(?:Read image file|Image\s+.+?)\s+\[(image\/[^\]]+)\]\s*$/i;
const CHANGED_ON_DISK_PREFIX_RE = /^\[Note:\s*file changed on disk since last read\]\r?\n?/i;

/** Recognizes both legacy (`Read image file [image/png]`) and modern (`Image <path> [image/png]`) headers. */
export function isImageReadHeaderLine(line: string): boolean {
  return IMAGE_READ_HEADER_RE.test((line || "").trim());
}

function parseCropRegion(raw: unknown, allowPx = false): ImageCropRegion | undefined {
  if (raw && typeof raw === "object") {
    const rec = raw as Record<string, unknown>;
    const x1 = Number(rec.x1);
    const y1 = Number(rec.y1);
    const x2 = Number(rec.x2);
    const y2 = Number(rec.y2);
    if (![x1, y1, x2, y2].every((n) => Number.isFinite(n))) return undefined;
    if (x1 >= x2 || y1 >= y2) return undefined;
    const rawUnits = typeof rec.units === "string" ? rec.units.trim().toLowerCase() : "";
    const units = rawUnits === "px" ? "px" : rawUnits === "norm" || !rawUnits ? "norm" : undefined;
    if (!units) return undefined;
    if (units === "px" && !allowPx) return undefined;
    if (units === "norm" && (x1 < 0 || y1 < 0 || x2 > 1 || y2 > 1)) return undefined;
    return units === "px" ? { x1, y1, x2, y2, units: "px" } : { x1, y1, x2, y2 };
  }
  if (typeof raw === "string") {
    const s = raw.trim();
    if (!s) return undefined;
    const m =
      /^\(?\s*(-?\d+(?:\.\d+)?)\s*,\s*(-?\d+(?:\.\d+)?)\s*\)?\s*(?:,|[-–])\s*\(?\s*(-?\d+(?:\.\d+)?)\s*,\s*(-?\d+(?:\.\d+)?)\s*\)?(?:\s*(px|norm))?$/i.exec(
        s,
      );
    if (!m) return undefined;
    const x1 = Number(m[1]);
    const y1 = Number(m[2]);
    const x2 = Number(m[3]);
    const y2 = Number(m[4]);
    if (![x1, y1, x2, y2].every((n) => Number.isFinite(n))) return undefined;
    if (x1 >= x2 || y1 >= y2) return undefined;
    const unitRaw = (m[5] || "").toLowerCase();
    if (unitRaw === "px") {
      return allowPx ? { x1, y1, x2, y2, units: "px" } : undefined;
    }
    if (x1 < 0 || y1 < 0 || x2 > 1 || y2 > 1) {
      return allowPx ? { x1, y1, x2, y2, units: "px" } : undefined;
    }
    return { x1, y1, x2, y2 };
  }
  return undefined;
}

function parseCropRect(raw: unknown): ImageCropRect | undefined {
  if (raw && typeof raw === "object") {
    const rec = raw as Record<string, unknown>;
    const x1 = Number(rec.x1);
    const y1 = Number(rec.y1);
    const x2 = Number(rec.x2);
    const y2 = Number(rec.y2);
    if (![x1, y1, x2, y2].every((n) => Number.isFinite(n))) return undefined;
    const width = posInt(rec.width) ?? Math.max(0, Math.round(x2 - x1));
    const height = posInt(rec.height) ?? Math.max(0, Math.round(y2 - y1));
    if (width <= 0 || height <= 0) return undefined;
    return {
      x1: Math.round(x1),
      y1: Math.round(y1),
      x2: Math.round(x2),
      y2: Math.round(y2),
      width,
      height,
    };
  }
  if (typeof raw === "string") {
    const m = /^(\d+)\s*,\s*(\d+)\s*(?:,|[-–])\s*(\d+)\s*,\s*(\d+)/.exec(raw.trim());
    if (!m) return undefined;
    const x1 = Number(m[1]);
    const y1 = Number(m[2]);
    const x2 = Number(m[3]);
    const y2 = Number(m[4]);
    const width = Math.max(0, x2 - x1);
    const height = Math.max(0, y2 - y1);
    if (width <= 0 || height <= 0) return undefined;
    return { x1, y1, x2, y2, width, height };
  }
  return undefined;
}

export function formatImageCropBadge(region?: ImageCropRegion): string | undefined {
  if (!region) return undefined;
  if (region.units === "px") {
    return `crop ${Math.round(region.x1)},${Math.round(region.y1)}–${Math.round(region.x2)},${Math.round(region.y2)} px`;
  }
  return `crop ${region.x1.toFixed(2)},${region.y1.toFixed(2)}–${region.x2.toFixed(2)},${region.y2.toFixed(2)}`;
}

export function formatImagePdfBadge(info: {
  pdfPage?: number;
  pdfPages?: number;
  pdfDpi?: number;
}): string | undefined {
  if (!info.pdfPage) return undefined;
  const pagePart = info.pdfPages ? `p. ${info.pdfPage}/${info.pdfPages}` : `p. ${info.pdfPage}`;
  return info.pdfDpi ? `${pagePart} · ${info.pdfDpi} DPI` : pagePart;
}

export function formatImageMetaBadge(info: {
  cropRegion?: ImageCropRegion;
  pdfPage?: number;
  pdfPages?: number;
  pdfDpi?: number;
}): string | undefined {
  const parts: string[] = [];
  const pdf = formatImagePdfBadge(info);
  if (pdf) parts.push(pdf);
  const crop = formatImageCropBadge(info.cropRegion);
  if (crop) parts.push(crop);
  return parts.length > 0 ? parts.join(" · ") : undefined;
}

export function isImageReadPath(p?: unknown): boolean {
  if (typeof p !== "string") return false;
  const clean = p.trim().replace(/[?#].*$/, "");
  return IMAGE_READ_EXT_RE.test(clean);
}

function mimeFromImagePath(p?: unknown): string {
  if (typeof p !== "string") return "";
  const clean = p.trim().replace(/[?#].*$/, "").toLowerCase();
  if (clean.endsWith(".png")) return "image/png";
  if (clean.endsWith(".jpg") || clean.endsWith(".jpeg")) return "image/jpeg";
  if (clean.endsWith(".gif")) return "image/gif";
  if (clean.endsWith(".webp")) return "image/webp";
  if (clean.endsWith(".bmp")) return "image/bmp";
  return "";
}

function canonicalImageMime(raw?: unknown): string {
  if (typeof raw !== "string") return "";
  const clean = raw.trim().toLowerCase().split(";")[0]?.trim() || "";
  if (!clean.startsWith("image/")) return "";
  if (clean === "image/jpg" || clean === "image/pjpeg") return "image/jpeg";
  if (clean === "image/x-bmp" || clean === "image/x-ms-bmp") return "image/bmp";
  return clean;
}

export function formatImageMimeLabel(mime?: string): string {
  const m = canonicalImageMime(mime);
  if (!m) return "IMAGE";
  const sub = m.slice(6);
  if (sub === "svg+xml") return "SVG";
  return sub.replace(/^x-/, "").toUpperCase();
}

export function formatImageBytes(bytes?: number): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes <= 0) return "";
  if (bytes < 1024) return `${Math.round(bytes)} B`;
  if (bytes < 1024 * 1024) {
    const kb = bytes / 1024;
    return kb < 10 ? `${kb.toFixed(1).replace(/\.0$/, "")} KB` : `${Math.round(kb)} KB`;
  }
  const mb = bytes / (1024 * 1024);
  return `${mb >= 100 ? Math.round(mb) : mb.toFixed(1).replace(/\.0$/, "")} MB`;
}

export function formatImageSummaryStat(info: ImageReadDetails): string | undefined {
  let base: string | undefined;
  if (info.width && info.height && info.bytes) {
    base = `${info.width}×${info.height} · ${formatImageBytes(info.bytes)}`;
  } else if (info.width && info.height) {
    base =
      info.resized && info.origWidth && info.origHeight
        ? `${info.origWidth}×${info.origHeight} → ${info.width}×${info.height}`
        : `${info.width}×${info.height}`;
  } else if (info.bytes) {
    base = formatImageBytes(info.bytes);
  } else {
    base = info.formatLabel || undefined;
  }
  const parts: string[] = [];
  if (info.pdfPage) {
    parts.push(info.pdfPages ? `p. ${info.pdfPage}/${info.pdfPages}` : `p. ${info.pdfPage}`);
  }
  if (info.cropRegion) {
    parts.push("crop");
  }
  if (base) parts.push(base);
  return parts.length > 0 ? parts.join(" · ") : undefined;
}

function posInt(v: unknown): number | undefined {
  if (typeof v === "number") {
    return Number.isFinite(v) && v > 0 ? Math.round(v) : undefined;
  }
  if (typeof v === "string") {
    const trimmed = v.trim();
    if (!trimmed) return undefined;
    const n = Number(trimmed);
    return Number.isFinite(n) && n > 0 ? Math.round(n) : undefined;
  }
  return undefined;
}

export function parseImageReadDetails(input: {
  args: Record<string, any>;
  output: string;
  details?: any;
  env?: Record<string, string>;
  hasResult: boolean;
  isError: boolean;
}): ImageReadDetails | undefined {
  if (input.isError) return undefined;
  const { args, details, env } = input;
  const argPath = typeof args?.path === "string" ? args.path.trim() : "";
  const detailPath = typeof details?.path === "string" ? details.path.trim() : "";
  const envPath = typeof env?.path === "string" ? env.path.trim() : "";
  const path = detailPath || envPath || argPath;

  if (!input.hasResult) {
    const pendingPdfPage = PDF_READ_EXT_RE.test(path.replace(/[?#].*$/, "")) ? posInt(args?.page) : undefined;
    if (!isImageReadPath(path) && !pendingPdfPage) return undefined;
    const media = pendingPdfPage ? "image/png" : mimeFromImagePath(path) || "image/png";
    const formatLabel = formatImageMimeLabel(media);
    const pendingCrop = parseCropRegion(args?.region, true);
    return {
      path,
      media,
      origMedia: media,
      formatLabel,
      origFormatLabel: formatLabel,
      resized: false,
      converted: false,
      ...(pendingCrop ? { cropRegion: pendingCrop } : {}),
      ...(pendingPdfPage ? { pdfPage: pendingPdfPage } : {}),
      hints: [],
    };
  }

  const primaryResultImg = Array.isArray(details?.resultImages) ? details.resultImages[0] : undefined;
  const detailMedia = canonicalImageMime(details?.media ?? primaryResultImg?.mediaType);
  const envMedia = canonicalImageMime(env?.media);
  const hasExplicitImageMedia = Boolean(detailMedia || envMedia);
  // Check explicit image MIME BEFORE env?.page so PDF-page / image reads are never
  // misclassified as paginated text reads.
  const isTextPaginated =
    !hasExplicitImageMedia &&
    (typeof details?.start_line === "number" ||
      typeof details?.total_lines === "number" ||
      Boolean(
        env?.page ||
          env?.line ||
          env?.line_size ||
          env?.shown ||
          env?.next_byte ||
          env?.next ||
          env?.truncated,
      ));
  if (isTextPaginated) return undefined;

  const body = (input.output || "").trim();
  const hasTextWindowArgs = Boolean(posInt(args?.offset) || posInt(args?.limit));
  const rawBodyLines = body ? body.split(/\r?\n/) : [];
  const firstBodyLine = (rawBodyLines[0] || "").trim();
  const headerMatch =
    !detailMedia &&
    !envMedia &&
    !hasTextWindowArgs &&
    (!path || isImageReadPath(path) || PDF_READ_EXT_RE.test(path.replace(/[?#].*$/, "")))
      ? IMAGE_READ_HEADER_RE.exec(firstBodyLine)
      : null;
  const legacyTrailingLinesValid =
    !headerMatch ||
    rawBodyLines.slice(1).every((rawLine) => {
      const t = rawLine.trim();
      return !t || (t.startsWith("[") && t.endsWith("]"));
    });
  const headerMedia =
    headerMatch && legacyTrailingLinesValid ? canonicalImageMime(headerMatch[1]) : "";
  let media = detailMedia || envMedia || headerMedia;
  if (!media) return undefined;

  let hintOrigMedia = "";
  let hintTargetMedia = "";
  let hintOrigW: number | undefined;
  let hintOrigH: number | undefined;
  let hintW: number | undefined;
  let hintH: number | undefined;
  const hints: string[] = [];

  if (body) {
    const rawLines = body.split(/\r?\n/);
    for (let i = 0; i < rawLines.length; i++) {
      const line = rawLines[i]!.trim();
      if (!line) continue;
      if (i === 0 && IMAGE_READ_HEADER_RE.test(line)) continue;
      const inner = line.startsWith("[") && line.endsWith("]") ? line.slice(1, -1).trim() : line;
      if (!inner) continue;

      const pureResize = /^Image resized from (\d+)\s*[x×]\s*(\d+) to (\d+)\s*[x×]\s*(\d+)\.?$/i.exec(inner);
      if (pureResize) {
        hintOrigW = posInt(pureResize[1]);
        hintOrigH = posInt(pureResize[2]);
        hintW = posInt(pureResize[3]);
        hintH = posInt(pureResize[4]);
        continue;
      }

      const pureConvert = /^Image converted from (image\/[a-z0-9.+-]+) to (image\/[a-z0-9.+-]+)\.?$/i.exec(inner);
      if (pureConvert) {
        hintOrigMedia = canonicalImageMime(pureConvert[1]);
        hintTargetMedia = canonicalImageMime(pureConvert[2]);
        continue;
      }

      const legacyCoord =
        /^Image:\s*original\s+(\d+)\s*[x×]\s*(\d+),\s*displayed at\s+(\d+)\s*[x×]\s*(\d+)\.?\s*(.*)$/i.exec(inner);
      if (legacyCoord) {
        hintOrigW = posInt(legacyCoord[1]);
        hintOrigH = posInt(legacyCoord[2]);
        hintW = posInt(legacyCoord[3]);
        hintH = posInt(legacyCoord[4]);
        const remainder = (legacyCoord[5] || "")
          .replace(/Multiply coordinates by [0-9.]+ to map to original image\.?/i, "")
          .trim();
        if (remainder) hints.push(remainder);
        continue;
      }

      const inlineResize = /resized from (\d+)\s*[x×]\s*(\d+) to (\d+)\s*[x×]\s*(\d+)/i.exec(inner);
      if (inlineResize) {
        hintOrigW = hintOrigW ?? posInt(inlineResize[1]);
        hintOrigH = hintOrigH ?? posInt(inlineResize[2]);
        hintW = hintW ?? posInt(inlineResize[3]);
        hintH = hintH ?? posInt(inlineResize[4]);
      }
      const inlineConvert = /converted from (image\/[a-z0-9.+-]+) to (image\/[a-z0-9.+-]+)/i.exec(inner);
      if (inlineConvert) {
        hintOrigMedia = hintOrigMedia || canonicalImageMime(inlineConvert[1]);
        hintTargetMedia = hintTargetMedia || canonicalImageMime(inlineConvert[2]);
      }
      hints.push(inner);
    }
  }

  if (!media && hintTargetMedia) media = hintTargetMedia;
  const origMedia =
    canonicalImageMime(details?.orig_media ?? details?.origMedia) ||
    canonicalImageMime(env?.orig_media) ||
    hintOrigMedia ||
    undefined;
  const width = posInt(details?.width) ?? posInt(env?.width) ?? posInt(primaryResultImg?.width) ?? hintW;
  const height = posInt(details?.height) ?? posInt(env?.height) ?? posInt(primaryResultImg?.height) ?? hintH;
  const origWidth =
    posInt(details?.orig_width ?? details?.origWidth) ?? posInt(env?.orig_width) ?? hintOrigW ?? width;
  const origHeight =
    posInt(details?.orig_height ?? details?.origHeight) ?? posInt(env?.orig_height) ?? hintOrigH ?? height;
  const bytes = posInt(details?.bytes) ?? posInt(env?.bytes) ?? posInt(primaryResultImg?.byteLen);
  const origBytes = posInt(details?.orig_bytes ?? details?.origBytes) ?? posInt(env?.orig_bytes);
  const sha256 =
    (typeof details?.sha256 === "string" && details.sha256.trim()) ||
    (typeof env?.sha256 === "string" && env.sha256.trim()) ||
    undefined;
  const rawBlobSha =
    (typeof details?.blob_sha256 === "string" && details.blob_sha256.trim()) ||
    (typeof details?.blobSha256 === "string" && details.blobSha256.trim()) ||
    (typeof primaryResultImg?.blobSha256 === "string" && primaryResultImg.blobSha256.trim()) ||
    (sha256 && FULL_HEX_SHA256_RE.test(sha256) ? sha256 : "");
  const blobSha256 = rawBlobSha && FULL_HEX_SHA256_RE.test(rawBlobSha) ? rawBlobSha : undefined;
  const inlineImageData =
    typeof primaryResultImg?.data === "string" && primaryResultImg.data.trim()
      ? primaryResultImg.data.trim()
      : undefined;
  const rawPreview =
    typeof details?.preview_data_url === "string"
      ? details.preview_data_url.trim()
      : typeof details?.previewDataUrl === "string"
        ? details.previewDataUrl.trim()
        : "";
  const previewDataUrl = SAFE_DATA_IMAGE_URL_RE.test(rawPreview) ? rawPreview : undefined;
  const cropRegion =
    parseCropRegion(details?.crop_region ?? details?.cropRegion ?? details?.region, false) ??
    parseCropRegion(env?.crop_region, false) ??
    parseCropRegion(args?.region, true);
  const cropRect =
    parseCropRect(details?.crop_rect ?? details?.cropRect) ??
    parseCropRect(env?.crop_px);
  const pdfPage =
    posInt(details?.pdf_page ?? details?.pdfPage) ??
    posInt(env?.pdf_page) ??
    (PDF_READ_EXT_RE.test(path.replace(/[?#].*$/, "")) ? posInt(args?.page) : undefined);
  const pdfPages = posInt(details?.pdf_pages ?? details?.pdfPages) ?? posInt(env?.pdf_pages);
  const pdfDpi =
    posInt(details?.pdf_dpi ?? details?.pdfDpi ?? details?.dpi) ??
    posInt(env?.pdf_dpi ?? env?.dpi);

  const resized = Boolean(
    width && height && origWidth && origHeight && (width !== origWidth || height !== origHeight),
  );
  const converted = Boolean(media && origMedia && media !== origMedia);
  const formatLabel = formatImageMimeLabel(media);
  const origFormatLabel = origMedia ? formatImageMimeLabel(origMedia) : undefined;

  return {
    path,
    media,
    origMedia,
    formatLabel,
    origFormatLabel,
    width,
    height,
    origWidth,
    origHeight,
    resized,
    converted,
    bytes,
    origBytes,
    sha256,
    ...(blobSha256 ? { blobSha256 } : {}),
    ...(inlineImageData ? { inlineImageData } : {}),
    previewDataUrl,
    ...(cropRegion ? { cropRegion } : {}),
    ...(cropRect ? { cropRect } : {}),
    ...(pdfPage ? { pdfPage } : {}),
    ...(pdfPages ? { pdfPages } : {}),
    ...(pdfDpi ? { pdfDpi } : {}),
    hints,
  };
}

const DEFAULT_TOOL_PROGRESS_MARKER =
  /(?:PDF\s*·\s*|Inspecting\s+(?:\d+\s+)?images?(?:\s*·\s*|\b))/g;

/**
 * Extracts the latest non-empty status label from a streamed `tool_progress`
 * buffer, ignoring empty heartbeat chunks. `EvToolProgress` concatenates
 * chunks directly without a separator, so when a repeated status prefix
 * matches `marker` (e.g. `"PDF · "` or `"Inspecting 24 images · "`), slice
 * from the final occurrence before taking the last non-empty line.
 */
export function latestToolProgress(
  raw?: string,
  marker: RegExp = DEFAULT_TOOL_PROGRESS_MARKER,
): string {
  const s = typeof raw === "string" ? raw : "";
  if (!s.trim()) return "";
  const flags = marker.flags.includes("g") ? marker.flags : `${marker.flags}g`;
  const re = new RegExp(marker.source, flags);
  let lastIdx = -1;
  for (const m of s.matchAll(re)) {
    if (m.index !== undefined) lastIdx = m.index;
  }
  const tail = lastIdx >= 0 ? s.slice(lastIdx) : s;
  const lines = tail
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  return lines.length > 0 ? lines[lines.length - 1]! : "";
}

/**
 * Extracts the latest status label from a streamed `tool_progress` buffer for
 * `read` calls (e.g. native PDF ingestion).
 */
export function latestReadProgress(raw?: string): string {
  return latestToolProgress(raw, /PDF\s*·\s*/g);
}

export interface InspectImagesView {
  prompt: string;
  paths: string[];
  glob?: string;
  contactSheetArg?: boolean;
  imagesCount?: number;
  batches?: number;
  contactSheets?: number;
  region?: ImageCropRegion;
  regionsCount?: number;
  pdfPage?: number;
  report: string;
}

/**
 * Parses `inspect_images` call arguments, live `toolDetails`, and durable
 * `<tool_result>` envelope attributes into a single presentation model.
 */
export function parseInspectImagesView(
  args: any,
  rawOutput: string,
  details?: any,
): InspectImagesView {
  const env = (details?.env || {}) as Record<string, string>;
  const prompt =
    (typeof args?.prompt === "string" && args.prompt.trim()) ||
    (typeof details?.prompt === "string" && details.prompt.trim()) ||
    "";
  const paths = Array.isArray(args?.paths)
    ? args.paths.map((p: unknown) => String(p ?? "").trim()).filter(Boolean)
    : [];
  const glob = typeof args?.glob === "string" && args.glob.trim() ? args.glob.trim() : undefined;
  const contactSheetArg =
    typeof args?.contact_sheet === "boolean" ? args.contact_sheet : undefined;

  const imagesCount =
    posInt(details?.images_count) ??
    posInt(details?.images) ??
    posInt(env.images) ??
    posInt(env.images_count);
  const batches = posInt(details?.batches) ?? posInt(env.batches);
  const contactSheets = posInt(details?.contact_sheets) ?? posInt(env.contact_sheets);
  const region =
    parseCropRegion(details?.region, true) ??
    parseCropRegion(env.region, true) ??
    parseCropRegion(args?.region, true);
  const regionsCount =
    posInt(details?.regions_count) ??
    posInt(env.regions) ??
    (Array.isArray(args?.regions) && args.regions.length > 0 ? args.regions.length : undefined);
  const pdfPage =
    posInt(details?.pdf_page ?? details?.pdfPage) ??
    posInt(env.pdf_page) ??
    posInt(args?.page);
  const report = String(rawOutput || "").trim();

  return {
    prompt,
    paths,
    ...(glob ? { glob } : {}),
    ...(contactSheetArg !== undefined ? { contactSheetArg } : {}),
    ...(imagesCount !== undefined ? { imagesCount } : {}),
    ...(batches !== undefined ? { batches } : {}),
    ...(contactSheets !== undefined ? { contactSheets } : {}),
    ...(region ? { region } : {}),
    ...(regionsCount !== undefined ? { regionsCount } : {}),
    ...(pdfPage !== undefined ? { pdfPage } : {}),
    report,
  };
}

export function formatInspectImagesSummaryStat(details: any): string | undefined {
  const env = details?.env;
  const imagesCount =
    posInt(details?.images_count) ??
    posInt(details?.images) ??
    posInt(env?.images) ??
    posInt(env?.images_count);
  const batches = posInt(details?.batches) ?? posInt(env?.batches);

  const parts: string[] = [];
  if (imagesCount !== undefined) {
    parts.push(`${imagesCount} ${imagesCount === 1 ? "image" : "images"}`);
  }
  if (batches !== undefined && batches > 1) {
    parts.push(`${batches} batches`);
  }
  return parts.length > 0 ? parts.join(" · ") : undefined;
}

function isPdfIngestRead(details: any): boolean {
  if (!details || typeof details !== "object") return false;
  if (details.kind === "pdf_ingest") return true;
  const env = details.env;
  return Boolean(
    env &&
      typeof env === "object" &&
      String(env.format || "").trim().toLowerCase() === "pdf" &&
      !env.page,
  );
}

function formatPdfIngestSummaryStat(details: any): string | undefined {
  const env = details?.env;
  const pages = posInt(details?.pages) ?? posInt(env?.pages);
  const rawMode = String(details?.mode ?? env?.mode ?? "").trim().toLowerCase();
  const mode = rawMode === "vision" || rawMode === "text" ? rawMode : "";
  const rawCache = String(details?.cache ?? env?.cache ?? "").trim().toLowerCase();
  const cacheLabel =
    rawCache === "hit"
      ? "cached"
      : rawCache === "coalesced"
        ? "shared"
        : rawCache === "upgraded"
          ? "upgraded"
          : "";

  const parts: string[] = [];
  if (pages !== undefined) {
    parts.push(`${pages} ${pages === 1 ? "page" : "pages"}`);
  }
  if (mode) parts.push(mode);
  if (cacheLabel) parts.push(cacheLabel);
  return parts.length > 0 ? parts.join(" · ") : undefined;
}

export function toolSummary(u: ToolUnit): ToolSummary {
  const name = u.call?.toolName || "tool";
  const args = displayToolArgs(u.call?.toolArgs);
  const res = u.result?.toolResult || "";
  const details = u.result?.toolDetails as any;
  if (isMcpToolName(name)) {
    const meta = parseMcpCallMeta(name, args, details);
    if (meta.kind === "list_resources") {
      return {
        icon: "iconoven:folder-search",
        verb: u.result ? "Listed resources" : "Listing resources",
        target: meta.serverName || "MCP server",
        stat:
          u.result?.isError
            ? "Failed"
            : typeof meta.resourceCount === "number"
              ? `${meta.resourceCount} ${meta.resourceCount === 1 ? "resource" : "resources"}`
              : undefined,
      };
    }
    if (meta.kind === "read_resource") {
      const target = meta.uri
        ? meta.serverName
          ? `${meta.serverName} · ${meta.uri}`
          : meta.uri
        : meta.serverName || "resource";
      return {
        icon: "iconoven:file-code",
        verb: u.result ? "Read resource" : "Reading resource",
        target: target.length > 90 ? target.slice(0, 90) + "…" : target,
        stat: u.result?.isError ? "Failed" : undefined,
      };
    }
    if (meta.kind === "tool_schema") {
      const target = meta.remoteToolName
        ? `${meta.serverName || "mcp"} / ${meta.remoteToolName}`
        : meta.serverName || "MCP schema";
      return {
        icon: "iconoven:plug",
        verb: u.result ? "Inspected MCP" : "Inspecting MCP",
        target,
        stat: u.result?.isError ? "Failed" : undefined,
      };
    }
    const target = meta.remoteToolName
      ? `${meta.serverName || "mcp"} / ${meta.remoteToolName}`
      : meta.serverName || name;
    return {
      icon: "iconoven:plug",
      verb: u.result ? "MCP" : "Calling MCP",
      target: target.length > 90 ? target.slice(0, 90) + "…" : target,
      stat: u.result ? (u.result.isError ? "Failed" : details?.spilled ? "saved to file" : undefined) : undefined,
    };
  }
  switch (name) {
    case "question": {
      const qList = extractQuestionItems(args);
      const targets = qList
        .map((q: any) => {
          if (typeof q === "string") return isCleanQuestionLabel(q) ? q.trim() : "";
          const label = q?.header || q?.question || "";
          return isCleanQuestionLabel(label) ? label.trim() : "";
        })
        .filter(Boolean);
      return {
        icon: "iconoven:message",
        verb: u.result ? "Asked" : "Asking",
        target: targets.join(" · ") || "Questions",
      };
    }
    case "read": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const imageInfo = parseImageReadDetails({
        args,
        output: bodyWithoutFooter(cleanRes),
        details: mergedDetails,
        env: mergedDetails?.env,
        hasResult: Boolean(u.result),
        isError: Boolean(u.result?.isError),
      });
      if (imageInfo) {
        const pendingParts: string[] = [];
        if (!u.result) {
          if (imageInfo.pdfPage) pendingParts.push(`p.${imageInfo.pdfPage}`);
          if (imageInfo.cropRegion) pendingParts.push("crop");
        }
        const stat =
          u.result && !u.result.isError
            ? formatImageSummaryStat(imageInfo)
            : pendingParts.length > 0
              ? pendingParts.join(" · ")
              : undefined;
        return {
          icon: "iconoven:image",
          verb: u.result ? "Read" : "Reading",
          target: baseNameOf(imageInfo.path || args.path) || imageInfo.path || String(args.path || "") || "image",
          ...(stat ? { stat } : {}),
        };
      }
      if (u.result?.isError && isImageReadPath(args.path)) {
        const errArgParts: string[] = [];
        if (posInt(args.page)) errArgParts.push(`p.${posInt(args.page)}`);
        if (args.region) errArgParts.push("crop");
        return {
          icon: "iconoven:image",
          verb: "Read",
          target: baseNameOf(args.path) || String(args.path || "") || "image",
          ...(errArgParts.length > 0 ? { stat: errArgParts.join(" · ") } : {}),
        };
      }
      const fileLabel = baseNameOf(args.path) || args.path || "file";
      if (u.result && !u.result.isError && isPdfIngestRead(mergedDetails)) {
        const stat = formatPdfIngestSummaryStat(mergedDetails);
        return {
          icon: "iconoven:file-text",
          verb: "Read",
          target: fileLabel,
          ...(stat ? { stat } : {}),
        };
      }
      const dedupSuppressed = Boolean(
        u.result &&
          !u.result.isError &&
          (mergedDetails?.dedup_suppressed === true || mergedDetails?.env?.dedup_suppressed === "true"),
      );
      const pageStr = String(mergedDetails?.env?.page || "").trim();
      const pageRange = /^(\d+)-(\d+)(?:\/\d+)?$/.exec(pageStr);
      if (dedupSuppressed) {
        const startLine = posInt(mergedDetails?.start_line) ?? (pageRange ? Number(pageRange[1]) : undefined);
        const endLine = posInt(mergedDetails?.end_line) ?? (pageRange ? Number(pageRange[2]) : undefined);
        const rangeTarget = startLine && endLine ? `${fileLabel}#L${startLine}-${endLine}` : fileLabel;
        return {
          icon: "iconoven:file-text",
          verb: "Read",
          target: rangeTarget,
          stat: "unchanged",
        };
      }
      if (pageRange) {
        return {
          icon: "iconoven:file-text",
          verb: u.result ? "Read" : "Reading",
          target: `${fileLabel}#L${pageRange[1]}-${pageRange[2]}`,
        };
      }
      const hasExplicitRange = Boolean(args.offset) || Boolean(args.limit);
      const argPageCropParts: string[] = [];
      if (posInt(args.page)) argPageCropParts.push(`p.${posInt(args.page)}`);
      if (args.region) argPageCropParts.push("crop");
      const argPageCropStat = argPageCropParts.length > 0 ? argPageCropParts.join(" · ") : undefined;
      if (!u.result || u.result.isError) {
        if (!hasExplicitRange) {
          return {
            icon: "iconoven:file-text",
            verb: u.result ? "Read" : "Reading",
            target: fileLabel,
            ...(argPageCropStat ? { stat: argPageCropStat } : {}),
          };
        }
        const off = Math.max(1, Number(args.offset || 1));
        const lim = Number(args.limit || 0);
        return {
          icon: "iconoven:file-text",
          verb: u.result ? "Read" : "Reading",
          target: lim > 0 ? `${fileLabel}#L${off}-${off + lim - 1}` : `${fileLabel}#L${off}+`,
          ...(argPageCropStat ? { stat: argPageCropStat } : {}),
        };
      }
      // Daemon offset is 1-indexed (schema: "Line number to start reading
      // from (1-indexed)"); strip changed-on-disk advisory and trailing newline
      // so a 35-line file shows #L1-35, not #L1-36.
      const off = Math.max(1, Number(args.offset || 1));
      const cleanBody = bodyWithoutFooter(cleanRes)
        .replace(CHANGED_ON_DISK_PREFIX_RE, "")
        .replace(/\r?\n$/, "");
      const lines = cleanBody ? cleanBody.split("\n").length : 0;
      const lim = Number(args.limit || 0);
      const end = lines > 0 ? off + lines - 1 : lim > 0 ? off + lim - 1 : off;
      return {
        icon: "iconoven:file-text",
        verb: "Read",
        target: lines > 0 || hasExplicitRange ? `${fileLabel}#L${off}-${Math.max(end, off)}` : fileLabel,
      };
    }
    case "glob": {
      const { cleanRes } = unwrapToolSummaryInput(res, details);
      const bodyLines = bodyWithoutFooter(cleanRes)
        .split("\n")
        .map((l) => l.trim())
        .filter((l) => l && !/^\(Truncated:/i.test(l) && !/^\[glob reached its \d+s time budget/i.test(l) && l !== "No files matched the pattern.");
      const n = bodyLines.length;
      return {
        icon: "iconoven:search",
        verb: u.result ? "Searched" : "Searching",
        target: String(args.pattern || ""),
        stat: n > 0 ? `${n} match${n === 1 ? "" : "es"}` : undefined,
      };
    }
    case "bash": {
      const summary = String(args.summary || args.description || "").replace(/\s+/g, " ").trim();
      const cmd = String(args.command || "").replace(/\s+/g, " ").trim();
      const bg = details?.background_job_id;
      // Detached runs (placeholder or folded result) read as background
      // work in the turn and the card, never as a plain synchronous run.
      const verb = typeof bg === "string" && bg ? "Background" : "Ran";
      const text = summary || cmd;
      return {
        icon: "iconoven:terminal",
        verb,
        target: text.length > 90 ? text.slice(0, 90) + "…" : text,
      };
    }
    case "bg_await": {
      const s = Number(args.max_wait_seconds);
      const elapsedMs = u.result?.toolDurationMs;
      const target = u.result && elapsedMs != null
        ? formatDurationSecs(Math.round(elapsedMs / 1000))
        : (Number.isFinite(s) ? formatDurationSecs(s) : "");
      return {
        icon: "iconoven:timer",
        verb: u.result ? "Waited" : "Awaiting",
        target,
      };
    }
    case "bg_cancel": {
      // Prefer the task's concise human summary; fall back to "<kind> background task".
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const env = mergedDetails?.env;
      const kind = bgCancelKind(args, cleanRes, env, mergedDetails);
      const summary = conciseBgSummary(env?.summary ?? mergedDetails?.summary);
      const isErr = Boolean(u.result && (u.result.isError || env?.error));
      const notCancelled = Boolean(
        u.result &&
        (mergedDetails?.cancelled === false ||
          (env && (env.cancelled === false || env.cancelled === "false")))
      );
      return {
        icon: kind === "run_code" ? "mdi:language-javascript" : "iconoven:terminal",
        verb: !u.result ? "Canceling" : isErr ? "Failed" : notCancelled ? "Checked" : "Canceled",
        target: summary || `${kind === "run_code" ? "Script" : "Terminal"} background task`,
      };
    }
    case "bg_check": {
      // Reads like a file: "<Summary>#Lfrom-to" when available, else "Background task#Lfrom-to".
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const env = mergedDetails?.env;
      const kind = bgCheckKind(args, cleanRes, env, mergedDetails);
      const range = bgCheckRange(cleanRes, env);
      const summary = conciseBgSummary(env?.summary ?? mergedDetails?.summary);
      const label = summary || "Background task";
      return {
        icon: kind === "run_code" ? "mdi:language-javascript" : "iconoven:terminal",
        verb: u.result ? "Read" : "Reading",
        target: range ? `${label}#${range}` : label,
      };
    }
    case "search": {
      const pat = String(args.pattern || "").replace(/\s+/g, " ").trim();
      const scope = args.path && String(args.path) !== "." ? ` in ${baseNameOf(args.path) || args.path}` : "";
      const target = `${pat.length > 80 ? pat.slice(0, 80) + "…" : pat}${scope}`;
      return {
        icon: "iconoven:search",
        verb: u.result ? "Searched" : "Searching",
        target: target || "pattern",
      };
    }
    case "inspect": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const env = mergedDetails?.env;
      const isSymbols =
        args.symbols === true ||
        String(args.mode || "").trim().toLowerCase() === "symbols" ||
        String(env?.mode || "").trim().toLowerCase() === "symbols";
      const target = args.path && String(args.path) !== "." ? String(args.path) : "workspace";
      if (isSymbols) {
        let totalSymbols: number | undefined;
        if (env?.total !== undefined && env.total !== "" && Number.isFinite(Number(env.total))) {
          totalSymbols = Math.max(0, Math.trunc(Number(env.total)));
        } else if (u.result && !u.result.isError) {
          const parsed = parseInspectSymbols(bodyWithoutFooter(cleanRes), env);
          if (parsed) totalSymbols = parsed.totalSymbols;
        }
        const stat =
          u.result && !u.result.isError && totalSymbols !== undefined
            ? `${totalSymbols} ${totalSymbols === 1 ? "symbol" : "symbols"}`
            : undefined;
        return {
          icon: "iconoven:list-tree",
          verb: u.result ? "Outlined" : "Outlining",
          target,
          ...(stat ? { stat } : {}),
        };
      }
      return { icon: "iconoven:folder-tree", verb: u.result ? "Inspected" : "Inspecting", target };
    }
    case "edit": {
      const edits = Array.isArray(args.edits) ? args.edits : [];
      const files = [...new Set([
        args.path ? (baseNameOf(args.path) || args.path) : null,
        args.file ? (baseNameOf(args.file) || args.file) : null,
        ...edits.map((e: any) => baseNameOf(e?.file || e?.path) || e?.file || e?.path),
      ].filter(Boolean))];
      const shown = files.slice(0, 3).join(", ") + (files.length > 3 ? ` +${files.length - 3}` : "");
      const isPreview = details?.dry_run === true;
      const verb = isPreview ? "Preview edit" : u.result ? "Edited" : "Editing";
      // Prefer the frontend-only display rendering (details.display); the
      // AI-visible text is a one-line confirmation with no diff.
      const st = diffStat(details?.display ?? res);
      return {
        icon: "iconoven:file-diff",
        verb,
        target: shown || (baseNameOf(args.path) || args.path || `${edits.length} edit${edits.length === 1 ? "" : "s"}`),
        ...(st.add > 0 || st.del > 0 ? { statAdd: st.add, statDel: st.del } : {}),
      };
    }
    case "web_search": {
      const q = String(args.query || "").replace(/\s+/g, " ").trim();
      const rawDomains = Array.isArray(args.allowed_domains)
        ? args.allowed_domains
            .map((d: unknown) =>
              String(d || "")
                .trim()
                .replace(/^https?:\/\//i, "")
                .replace(/^\/\//, "")
                .replace(/[/?#].*$/, "")
                .replace(/^\*\./, "")
                .replace(/^www\./i, "")
                .toLowerCase(),
            )
            .filter(Boolean)
        : [];
      const domains = Array.from(new Set(rawDomains));
      const domainHint =
        domains.length === 0
          ? ""
          : domains.length <= 2
            ? ` (${domains.join(", ")})`
            : ` (${domains[0]} +${domains.length - 1})`;
      const base = q || (domains.length > 0 ? domains.join(", ") : "query");
      const full = q && domainHint ? `${base}${domainHint}` : base;
      return {
        icon: "iconoven:globe",
        verb: u.result ? "Searched web" : "Searching web",
        target: full.length > 90 ? full.slice(0, 90) + "…" : full,
      };
    }
    case "fetch_url": {
      let host = String(args.url || "");
      try {
        host = new URL(String(args.url || "")).hostname.replace(/^www\./, "");
      } catch {
        // keep raw url string
      }
      return {
        icon: "iconoven:link",
        verb: u.result ? "Fetched" : "Fetching",
        target: host.length > 90 ? host.slice(0, 90) + "…" : host || "url",
      };
    }
    case "run_code": {
      const { mergedDetails } = unwrapToolSummaryInput(res, details);
      const env = mergedDetails?.env;
      const summary = String(args.summary || args.description || "").replace(/\s+/g, " ").trim();
      const codeStr = String(args.code || "");
      const extractFirstCodeLine = (src: string): string => {
        let i = 0;
        const n = src.length;
        while (i < n) {
          while (i < n && (src[i] === " " || src[i] === "\t" || src[i] === "\r" || src[i] === "\n")) i++;
          if (i >= n) break;
          if ((src[i] === "/" && src[i + 1] === "/") || src[i] === "#") {
            while (i < n && src[i] !== "\n") i++;
            continue;
          }
          if (src[i] === "/" && src[i + 1] === "*") {
            i += 2;
            while (i < n && !(src[i] === "*" && src[i + 1] === "/")) i++;
            if (i < n) i += 2;
            continue;
          }
          let lineEnd = src.indexOf("\n", i);
          if (lineEnd < 0) lineEnd = n;
          return src.slice(i, lineEnd).trim();
        }
        return "";
      };
      const first = codeStr.trim() ? extractFirstCodeLine(codeStr) : "";
      const one = summary || (first || "snippet").replace(/\s+/g, " ").trim();
      const bg = mergedDetails?.background_job_id;
      const verb = typeof bg === "string" && bg ? "Background" : "Ran";
      const isPtc =
        mergedDetails?.mode === "ptc" ||
        env?.mode === "ptc" ||
        args.readonly === true ||
        mergedDetails?.readonly === true;
      const rawToolCalls = mergedDetails?.tool_calls ?? env?.tool_calls;
      const toolCalls =
        rawToolCalls !== undefined && rawToolCalls !== "" && Number.isFinite(Number(rawToolCalls))
          ? Math.max(0, Math.trunc(Number(rawToolCalls)))
          : undefined;
      const ptcStat =
        isPtc && toolCalls !== undefined && toolCalls > 0
          ? `${toolCalls} ${toolCalls === 1 ? "call" : "calls"}`
          : undefined;
      return {
        icon: "mdi:language-javascript",
        verb,
        target: one.length > 90 ? one.slice(0, 90) + "…" : one,
        ...(ptcStat ? { stat: ptcStat } : {}),
      };
    }
    case "write": {
      const content = String(args.content || "").replace(/\r?\n$/, "");
      const n = content ? content.split("\n").length : 0;
      const verb = !u.result ? "Writing" : details?.created === false ? "Updated" : "Created";
      return {
        icon: "iconoven:file-text",
        verb,
        target: baseNameOf(args.path) || args.path || "file",
        stat: n > 0 ? `${n} ${n === 1 ? "line" : "lines"}` : undefined,
      };
    }
    case "goal": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const view = parseGoalToolView(args, bodyWithoutFooter(cleanRes), mergedDetails, Boolean(u.result?.isError));
      const clip = (s?: string) => {
        const clean = (s || "")
          .replace(/#{1,6}\s+/g, "")
          .replace(/\*\*([^*]+)\*\*/g, "$1")
          .replace(/`([^`]+)`/g, "$1")
          .replace(/\s+/g, " ")
          .trim();
        return clean.length > 80 ? clean.slice(0, 80) + "…" : clean;
      };
      switch (view.op) {
        case "get": {
          const stat = u.result?.isError
            ? "Failed"
            : view.remaining
              ? view.remaining
              : view.completionCriteria.length > 0
                ? `${view.completionCriteria.length} ${view.completionCriteria.length === 1 ? "criterion" : "criteria"}`
                : undefined;
          return {
            icon: "iconoven:target",
            verb: u.result ? "Checked goal" : "Checking goal",
            target: clip(view.objective) || "Active goal",
            ...(stat ? { stat } : {}),
          };
        }
        case "progress": {
          const stat = u.result?.isError
            ? "Failed"
            : view.progressCount !== undefined && view.progressCount > 0
              ? `#${view.progressCount}`
              : undefined;
          return {
            icon: "iconoven:target",
            verb: u.result ? "Goal checkpoint" : "Recording checkpoint",
            target: clip(view.note) || "Progress update",
            ...(stat ? { stat } : {}),
          };
        }
        case "complete": {
          const stat = u.result?.isError ? "Failed" : u.result ? "pending judge" : undefined;
          return {
            icon: "iconoven:target",
            verb: u.result ? "Completed goal" : "Completing goal",
            target: clip(view.summary) || "Verification ready",
            ...(stat ? { stat } : {}),
          };
        }
        case "blocked": {
          const verb = !u.result
            ? "Reporting blocker"
            : view.blockRejected
              ? "Blocker rejected"
              : "Reported blocker";
          const stat = view.blockRejected
            ? `attempt ${view.attempt ?? 1}/2`
            : view.needsHuman
              ? "needs human"
              : u.result?.isError
                ? "Failed"
                : undefined;
          return {
            icon: "iconoven:target",
            verb,
            target: clip(view.reason) || "Goal blocked",
            ...(stat ? { stat } : {}),
          };
        }
        default: {
          return {
            icon: "iconoven:target",
            verb: u.result ? "Updated goal" : "Updating goal",
            target: clip(view.rawOp) || "Goal",
            ...(u.result?.isError ? { stat: "Failed" } : {}),
          };
        }
      }
    }
    case "use_skill": {
      const skillName = String(args.name || args.skill || details?.skill || "").trim();
      return {
        icon: "iconoven:sparkles",
        verb: u.result ? "Loaded skill" : "Loading skill",
        target: skillName || "skill",
        stat: args.once ? "this turn" : undefined,
      };
    }
    case "todo": {
      const items = extractTodoItems(args, res, details);
      const total = items.length > 0 ? items.length : Number(details?.total || 0);
      const done = items.length > 0
        ? items.filter((it) => it.status === "completed").length
        : Number(details?.done || 0);
      const activeItem = items.find((it) => it.status === "in_progress");
      const rawTarget = activeItem?.text
        ? activeItem.text
        : total > 0 && done === total
          ? "All tasks completed"
          : "Task plan";
      return {
        icon: "iconoven:list-checks",
        verb: u.result ? "Updated plan" : "Updating plan",
        target: rawTarget.length > 80 ? rawTarget.slice(0, 80) + "…" : rawTarget,
        stat: total > 0 ? `${done}/${total} done` : undefined,
      };
    }
    case "widget_set": {
      if (args._truncated === true) {
        return {
          icon: "iconoven:shield-alert",
          verb: "Widget save truncated",
          target: "",
          stat: "max_tokens",
        };
      }
      const id = resolveWidgetId(args, details);
      const srcFile = args.src_file ? (baseNameOf(String(args.src_file)) || String(args.src_file)) : "";
      if (args.delete || details?.deleted) {
        return {
          icon: "iconoven:trash",
          verb: u.result ? "Deleted widget" : "Deleting widget",
          target: id || "widget",
        };
      }
      const target = id && srcFile ? `${id} ← ${srcFile}` : (id || srcFile || "widget");
      const content = String(args.content || "");
      const totalLines = Number(details?.total_lines || 0) || (content ? content.split("\n").length : 0);
      const lintFailed = details?.lint_ok === false || (details?.lint?.ok === false && !details?.lint?.skipped) || /LINT FAILED:/i.test(res);
      const st = details?.diff ? diffStat(String(details.diff)) : { add: 0, del: 0 };
      return {
        icon: lintFailed ? "iconoven:shield-alert" : "iconoven:layout-cards",
        verb: !u.result ? "Saving widget" : srcFile ? "Imported widget" : "Saved widget",
        target,
        ...(lintFailed
          ? { stat: "lint failed" }
          : st.add > 0 || st.del > 0
            ? { statAdd: st.add, statDel: st.del }
            : totalLines > 0
              ? { stat: `${totalLines} line${totalLines === 1 ? "" : "s"}` }
              : {}),
      };
    }
    case "widget_read": {
      const id = resolveWidgetId(args, details) || "widget";
      const off = Math.max(1, Number(args.offset || details?.start_line || 1));
      const lines = res ? res.split("\n").length : Number(details?.total_lines || 0);
      const lim = Number(args.limit || 0);
      const end = lim > 0 ? off + lim - 1 : (lines > 0 ? off + lines - 1 : 0);
      const hasRange = end > 0 || Boolean(args.offset) || Boolean(args.limit);
      return {
        icon: "iconoven:braces",
        verb: "Read widget",
        target: hasRange ? `${id}#L${off}-${Math.max(end, off)}` : id,
      };
    }
    case "widget_edit": {
      const { cleanRes } = unwrapToolSummaryInput(res, details);
      const id = resolveWidgetId(args, details) || "widget";
      const edits = Array.isArray(args.edits) ? args.edits : [];
      const isWidgetLintText =
        /^lint skipped\b|^LINT (?:OK(?:\s*—\s*INTERACTIVE WARNINGS)?|FAILED):|^\[(?:compile|audit|render|test|lint|note)\]\s+/im.test(
          cleanRes.trim(),
        );
      const fromResult = diffStat(String(details?.display ?? details?.diff ?? (isWidgetLintText ? "" : cleanRes)));
      const st = fromResult.add > 0 || fromResult.del > 0 ? fromResult : editsLineStat(edits);
      const lintFailed =
        details?.lint_ok === false ||
        (details?.lint?.ok === false && !details?.lint?.skipped) ||
        /LINT FAILED:/i.test(cleanRes);
      return {
        icon: lintFailed ? "iconoven:shield-alert" : "iconoven:file-diff",
        verb: u.result ? "Edited widget" : "Editing widget",
        target: id,
        ...(lintFailed
          ? { stat: "lint failed" }
          : st.add > 0 || st.del > 0
            ? { statAdd: st.add, statDel: st.del }
            : edits.length > 0
              ? { stat: `${edits.length} edit${edits.length === 1 ? "" : "s"}` }
              : {}),
      };
    }
    case "widget_list": {
      const total = typeof details?.total === "number"
        ? details.total
        : (() => {
            const m = /^widgets \((\d+) entr/m.exec(res);
            return m ? Number(m[1]) : null;
          })();
      return {
        icon: "iconoven:grid",
        verb: "Listed",
        target: "widgets",
        stat: total !== null ? `${total} widget${total === 1 ? "" : "s"}` : undefined,
      };
    }
    case "widget_lint": {
      const id = resolveWidgetId(args, details) || "widget";
      const lint = details?.lint;
      const failed = details?.lint_ok === false || lint?.ok === false || /LINT FAILED:/i.test(res);
      const skipped = Boolean(lint?.skipped || /lint skipped/i.test(res));
      const errCount = Array.isArray(lint?.errors)
        ? lint.errors.length
        : (() => {
            const m = /LINT FAILED:.*\((\d+)\s+error/i.exec(res);
            return m ? Number(m[1]) : 0;
          })();
      const dur = typeof lint?.durationMs === "number"
        ? lint.durationMs
        : (() => {
            const m = /LINT OK(?:\s*—\s*INTERACTIVE WARNINGS)?:.*\((\d+)ms\)/i.exec(res);
            return m ? Number(m[1]) : null;
          })();
      return {
        icon: failed ? "iconoven:shield-alert" : "iconoven:shield-check",
        verb: !u.result ? "Linting widget" : failed ? "Lint failed" : "Linted widget",
        target: id,
        stat: !u.result
          ? undefined
          : skipped
            ? "skipped"
            : failed
              ? (errCount > 0 ? `${errCount} error${errCount === 1 ? "" : "s"}` : "failed")
              : dur !== null
                ? `${dur}ms`
                : "passed",
      };
    }
    case "app_stage": {
      const label = typeof args.label === "string" ? args.label.replace(/\s+/g, " ").trim() : "";
      return {
        icon: "iconoven:milestone",
        verb: "Progress",
        target: label ? (label.length > 80 ? label.slice(0, 80) + "…" : label) : "Updated build stage",
      };
    }
    case "app_manifest_set": {
      const name = typeof args.manifest?.name === "string" ? args.manifest.name.trim() : "";
      return {
        icon: "iconoven:layers",
        verb: !u.result ? "Configuring app" : "Configured app",
        target: name || "app details",
      };
    }
    case "app_backend_test": {
      const failed = Boolean(u.result?.isError) || /BACKEND TEST FAILED/i.test(res);
      return {
        icon: failed ? "iconoven:shield-alert" : "iconoven:shield-check",
        verb: !u.result ? "Testing app logic" : failed ? "Logic check failed" : "Tested app logic",
        target: "app service",
        stat: !u.result ? undefined : failed ? "failed" : "passed",
      };
    }
    case "app_frontend_lint": {
      const failed = Boolean(u.result?.isError) || /FRONTEND LINT FAILED|LINT FAILED/i.test(res);
      return {
        icon: failed ? "iconoven:shield-alert" : "iconoven:shield-check",
        verb: !u.result ? "Checking interface" : failed ? "Interface check failed" : "Checked interface",
        target: "app interface",
        stat: !u.result ? undefined : failed ? "failed" : "passed",
      };
    }
    case "app_deploy": {
      const failed = Boolean(u.result?.isError) || /DEPLOY FAILED/i.test(res);
      const pending = /PENDING APPROVAL/i.test(res);
      return {
        icon: failed ? "iconoven:alert-circle" : "iconoven:check-circle",
        verb: !u.result ? "Launching app" : failed ? "Launch failed" : pending ? "Awaiting approval" : "Launched app",
        target: "personal app",
        stat: !u.result ? undefined : failed ? "failed" : pending ? "approval needed" : "ready",
      };
    }
    case "app_server_logs": {
      const tail = typeof args.tail === "number" ? args.tail : undefined;
      return {
        icon: "iconoven:activity",
        verb: !u.result ? "Reading logs" : "Read logs",
        target: "app activity",
        stat: tail ? `last ${tail}` : undefined,
      };
    }
    case "checkpoint": {
      const rawSnippet = typeof args.status === "string" ? args.status : "";
      const snippet = rawSnippet.replace(/\s+/g, " ").trim();
      return {
        icon: "iconoven:milestone",
        verb: "Checkpoint",
        target: snippet ? (snippet.length > 80 ? snippet.slice(0, 80) + "…" : snippet) : "Progress checkpoint",
      };
    }
    case "message_user": {
      const snippet = typeof args.message === "string" ? args.message.replace(/\s+/g, " ").trim() : "";
      return {
        icon: "iconoven:message-text",
        verb: "Message",
        target: snippet ? (snippet.length > 80 ? snippet.slice(0, 80) + "…" : snippet) : "Sent message",
      };
    }
    case "finish_entire_request": {
      const snippet = typeof args.final_message_to_user === "string"
        ? args.final_message_to_user.replace(/\s+/g, " ").trim()
        : "";
      return {
        icon: "iconoven:check-circle",
        verb: "Completed",
        target: snippet ? (snippet.length > 80 ? snippet.slice(0, 80) + "…" : snippet) : "Final response",
      };
    }
    case "session_history": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const view = parseSessionHistoryView(args, cleanRes, mergedDetails);
      if (view.action === "recall") {
        const rawTarget = view.blockId
          ? view.startMsg !== undefined
            ? `era ${view.blockId} (msgs #${view.startMsg}–#${view.endMsg ?? view.startMsg})`
            : `era ${view.blockId}`
          : view.startMsg !== undefined
            ? view.endMsg !== undefined && view.endMsg !== view.startMsg
              ? `msgs #${view.startMsg}–#${view.endMsg}`
              : `msg #${view.startMsg}`
            : "transcript";
        const stat =
          u.result && !u.result.isError
            ? view.truncated
              ? "paginated"
              : view.totalChars && view.totalChars > 0
                ? compactCharCount(view.totalChars)
                : undefined
            : undefined;
        return {
          icon: "iconoven:history",
          verb: u.result ? "Recalled history" : "Recalling history",
          target: rawTarget.length > 90 ? rawTarget.slice(0, 90) + "…" : rawTarget,
          ...(stat ? { stat } : {}),
        };
      }
      const q = view.query.replace(/\s+/g, " ").trim();
      const rawTarget = q || "transcript";
      const stat =
        u.result && !u.result.isError && view.hitCountKnown
          ? `${view.hitCount} ${view.hitCount === 1 ? "match" : "matches"}`
          : undefined;
      return {
        icon: "iconoven:history",
        verb: u.result ? "Searched history" : "Searching history",
        target: rawTarget.length > 90 ? rawTarget.slice(0, 90) + "…" : rawTarget,
        ...(stat ? { stat } : {}),
      };
    }
    case "explore": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const view = parseExploreView(args, cleanRes, mergedDetails);
      const task = view.task.replace(/\s+/g, " ").trim();
      const turns = view.turns ?? 0;
      const calls = view.toolCalls ?? 0;
      const stat =
        u.result && !u.result.isError && turns > 0
          ? calls > 0
            ? `${turns} ${turns === 1 ? "turn" : "turns"} · ${calls} ${calls === 1 ? "call" : "calls"}`
            : `${turns} ${turns === 1 ? "turn" : "turns"}`
          : undefined;
      return {
        icon: "iconoven:compass",
        verb: u.result ? "Explored" : "Exploring",
        target: task ? (task.length > 90 ? task.slice(0, 90) + "…" : task) : "codebase",
        ...(stat ? { stat } : {}),
      };
    }
    case "inspect_images": {
      const { cleanRes, mergedDetails } = unwrapToolSummaryInput(res, details);
      const view = parseInspectImagesView(args, bodyWithoutFooter(cleanRes), mergedDetails);
      const promptText = view.prompt.replace(/\s+/g, " ").trim();
      const fallbackTarget = view.glob
        ? view.glob
        : view.paths.length === 1
          ? baseNameOf(view.paths[0]) || view.paths[0]!
          : view.paths.length > 1
            ? `${view.paths.length} paths`
            : "images";
      const rawTarget = promptText || fallbackTarget;
      const stat =
        u.result && !u.result.isError
          ? formatInspectImagesSummaryStat(mergedDetails)
          : undefined;
      return {
        icon: "iconoven:images",
        verb: u.result ? "Inspected images" : "Inspecting images",
        target: rawTarget.length > 90 ? rawTarget.slice(0, 90) + "…" : rawTarget,
        ...(stat ? { stat } : {}),
      };
    }
    case "invoke_subagent": {
      const role = String(args.role || details?.role || "").replace(/\s+/g, " ").trim();
      const agent = String(args.agent || details?.agent || "").replace(/\s+/g, " ").trim();
      const target = role || agent || "subagent";
      const stat =
        u.result?.isError
          ? "Failed"
          : agent && agent.toLowerCase() !== target.toLowerCase()
            ? agent
            : undefined;
      return {
        icon: "iconoven:git-fork",
        verb: u.result ? "Delegated" : "Delegating",
        target: target.length > 80 ? target.slice(0, 80) + "…" : target,
        ...(stat ? { stat } : {}),
      };
    }
    case "send_message": {
      const target = String(
        details?.role || args.role || args.sessionId || args.session_id || "subagent",
      ).replace(/\s+/g, " ").trim();
      return {
        icon: "iconoven:send",
        verb: u.result ? "Messaged" : "Messaging",
        target: target.length > 80 ? target.slice(0, 80) + "…" : target,
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    case "await_subagents": {
      const ids = Array.isArray(args.sessionIds)
        ? args.sessionIds
        : Array.isArray(args.session_ids)
          ? args.session_ids
          : [];
      const waitFor = String(args.waitFor || args.wait_for || "all").toLowerCase();
      const target =
        ids.length === 1
          ? "1 subagent"
          : ids.length > 1
            ? `${ids.length} subagents (${waitFor})`
            : waitFor === "any"
              ? "any subagent"
              : "all subagents";
      return {
        icon: "iconoven:clock",
        verb: u.result ? "Awaited" : "Awaiting",
        target,
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    case "manage_subagents": {
      const rawAction = String(args.action || details?.action || "status").trim().toLowerCase();
      const action = rawAction.replace(/_/g, " ");
      const verb =
        rawAction === "transcript"
          ? u.result ? "Read transcript" : "Reading transcript"
          : u.result ? "Managed" : "Managing";
      return {
        icon: rawAction === "transcript" ? "iconoven:scroll" : "iconoven:graph-nodes",
        verb,
        target: rawAction === "transcript" ? "subagent transcript" : action ? `subagents · ${action}` : "subagents",
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    case "swarm": {
      const action = String(args.action || details?.action || "status").trim();
      const name = String(args.name || details?.name || "").trim();
      const title = String(args.title || details?.title || "").trim();
      const verb =
        action === "add"
          ? u.result ? "Spawned" : "Spawning"
          : action === "kill"
            ? u.result ? "Killed" : "Killing"
            : action === "model"
              ? u.result ? "Switched model" : "Switching model"
              : action === "title"
                ? u.result ? "Named swarm" : "Naming swarm"
                : action === "transcript"
                  ? u.result ? "Read transcript" : "Reading transcript"
                  : u.result ? "Swarm" : "Coordinating";
      const target =
        action === "title" && title
          ? title
          : name
            ? name
            : action;
      return {
        icon: "iconoven:network",
        verb,
        target: target.length > 80 ? target.slice(0, 80) + "…" : target,
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    case "post_message": {
      const text = String(args.text || details?.text || "")
        .replace(/#{1,6}\s+/g, "")
        .replace(/\*\*([^*]+)\*\*/g, "$1")
        .replace(/`([^`]+)`/g, "$1")
        .replace(/\s+/g, " ")
        .trim();
      const seqNum = Number(details?.seq);
      const stat = u.result?.isError
        ? "Failed"
        : Number.isFinite(seqNum) && seqNum > 0
          ? `#${Math.floor(seqNum)}`
          : undefined;
      return {
        icon: "iconoven:at-sign",
        verb: u.result ? "Posted" : "Posting",
        target: text ? (text.length > 80 ? text.slice(0, 80) + "…" : text) : "board message",
        ...(stat ? { stat } : {}),
      };
    }
    case "read_board": {
      const target = args.status
        ? "roster status"
        : Array.isArray(args.seqs) && args.seqs.length > 0
          ? args.seqs.map((s: unknown) => `#${s}`).join(", ")
          : args.since !== undefined
            ? `since #${args.since}`
            : "recent messages";
      return {
        icon: "iconoven:messages",
        verb: u.result ? "Read board" : "Reading board",
        target,
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    case "swarm_wait": {
      const since = Number(args.since ?? details?.since ?? 0);
      const mentionsOnly = args.mentions_only === false || args.mentionsOnly === false ? false : true;
      return {
        icon: "iconoven:moon",
        verb: "Waiting on board",
        target: Number.isFinite(since) && since > 0 ? `after #${Math.floor(since)}` : "for updates",
        stat: mentionsOnly ? "mentions" : "any post",
      };
    }
    case "swarm_plan": {
      const goalTitle = String(args.goal?.title || details?.plan?.goal?.title || "").replace(/\s+/g, " ").trim();
      return {
        icon: "iconoven:target",
        verb: u.result ? "Updated plan" : "Updating plan",
        target: goalTitle ? (goalTitle.length > 80 ? goalTitle.slice(0, 80) + "…" : goalTitle) : "swarm overview",
        ...(u.result?.isError ? { stat: "Failed" } : {}),
      };
    }
    default: {
      // Result without its call (a late or replayed tool_result): label it as
      // a result and let the body carry the text. The target repeats the
      // daemon's command label when it knows one; never echo body lines.
      if (!u.call?.toolName) {
        const env = details?.env || {};
        return { icon: "iconoven:file-text", verb: "Result", target: String(env.command || "") };
      }
      return { icon: "iconoven:wrench", verb: name, target: "" };
    }
  }
}

const LEGACY_BG_AWAIT_STATUS_ONLY_RE =
  /^(?:Woken early\b|Timed out\b|Background task .* already\b|Sleep cance(?:ll|l)ed\b|Cance(?:ll|l)ed\b)[^\r\n]*$/i;

/** bg_await rows are header-only while waiting or when they finished without
 * displayable diagnostic output (including legacy single-line status replies
 * like "Woken early after 12s: …"). When `BuildDiagnosticPreview` output (or
 * an error message) is present, the row becomes expandable so users can inspect
 * the inline diagnostic preview directly. Single source of truth for the row
 * model and the body gate. */
export function isHeaderOnlySleep(toolName: string, hasResult: boolean, outputText?: string): boolean {
  if (toolName !== "bg_await") return false;
  if (!hasResult) return true;
  const trimmed = (outputText || "").trim();
  if (!trimmed) return true;
  if (LEGACY_BG_AWAIT_STATUS_ONLY_RE.test(trimmed)) return true;
  return false;
}

/** Determines if a chat message marks the beginning of an agent turn.
 * User messages initiate a turn by default, unless explicitly marked
 * as a mid-turn follow-up (midTurn: true or isTurnStart: false). */
export function isTurnStartMessage(msg: ChatMessage): boolean {
  if (msg.role !== "user") return false;
  if (typeof msg.isTurnStart === "boolean") return msg.isTurnStart;
  if (msg.midTurn) return false;
  return true;
}

/** Anchors per-turn file change balloons (both live changes of the current
 * turn and persistent changes of finished turns) to the final block of
 * their corresponding turn. If subsequent turns exist, the balloon sits
 * right above the next turn's initiating message; for the latest turn,
 * it sits at the bottom of the active conversation. */
export function mapBalloonsToBlocks(
  blocks: (RenderBlock & { id?: string })[],
  balloons: TurnBalloon[],
  oldestLoadedTurn = 0,
): Map<string, TurnBalloon[]> {
  const result = new Map<string, TurnBalloon[]>();
  if (!blocks || blocks.length === 0) return result;

  // Pagination frontier: committed balloons of turns below the oldest
  // loaded turn are not rendered yet — hide them instead of pinning
  // them onto the nearest visible block (that fallback stays for
  // pruned/compacted turns AT or ABOVE the frontier). Live balloons
  // always show (current turn). 0/undefined = everything loaded.
  const validBalloons = (balloons || []).filter((b) => {
    if ((b.files?.length || 0) === 0) return false;
    if (b.live) return true;
    const tIdx = typeof b.turnIndex === "number" ? b.turnIndex : 0;
    if (oldestLoadedTurn > 0 && tIdx > 0 && tIdx < oldestLoadedTurn) return false;
    return true;
  });
  if (validBalloons.length === 0) return result;

  // Deduplicate by turnIndex: finished balloon (live === false) supersedes live balloon
  const byTurn = new Map<number, TurnBalloon>();
  for (const b of validBalloons) {
    const existing = byTurn.get(b.turnIndex);
    if (!existing || (existing.live && !b.live)) {
      byTurn.set(b.turnIndex, b);
    }
  }
  const turnBalloons = Array.from(byTurn.values());

  let currentTurn = 0;
  const lastBlockOfTurn = new Map<number, string>();
  // Highest daemon-stamped turn seen: separates "turn not rendered yet"
  // (attach at the end) from "turn gone" (attach at nearest older turn).
  let maxStampedTurn = 0;

  for (let i = 0; i < blocks.length; i++) {
    const block = blocks[i];
    const blockId = (block as any).id || block.msg.id;
    // Prefer the daemon-stamped session turn sequence carried on every
    // message; fall back to counting visible user bubbles only for
    // unstamped (legacy) messages.
    const stamped = typeof block.msg.turnIndex === "number" && block.msg.turnIndex > 0 ? block.msg.turnIndex : 0;
    if (stamped > 0) {
      currentTurn = stamped;
      if (stamped > maxStampedTurn) maxStampedTurn = stamped;
      lastBlockOfTurn.set(stamped, blockId);
    } else {
      if (isTurnStartMessage(block.msg)) {
        currentTurn++;
      }
      const tIdx = currentTurn > 0 ? currentTurn : 1;
      lastBlockOfTurn.set(tIdx, blockId);
    }
  }

  const lastBlockId = (blocks[blocks.length - 1] as any).id || blocks[blocks.length - 1].msg.id;
  const firstBlockId = (blocks[0] as any).id || blocks[0].msg.id;

  for (const b of turnBalloons) {
    const tIdx = typeof b.turnIndex === "number" && b.turnIndex > 0 ? b.turnIndex : 1;
    let targetId = lastBlockOfTurn.get(tIdx);

    if (!targetId) {
      if (tIdx > maxStampedTurn) {
        // Turn not rendered yet (live/current): pin to the end.
        targetId = lastBlockId;
      } else {
        // Turn gone (pruned/compacted): walk back to the nearest older
        // rendered turn instead of piling onto the first block.
        for (let t = tIdx - 1; t >= 1 && !targetId; t--) {
          targetId = lastBlockOfTurn.get(t);
        }
        targetId = targetId || firstBlockId;
      }
    }

    if (targetId) {
      const existing = result.get(targetId);
      if (existing) {
        existing.push(b);
        existing.sort((x, y) => x.turnIndex - y.turnIndex);
      } else {
        result.set(targetId, [b]);
      }
    }
  }

  return result;
}
