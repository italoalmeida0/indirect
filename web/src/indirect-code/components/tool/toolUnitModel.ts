import { createMemo, createSignal, untrack } from "solid-js";
import { tryParseArgs } from "../../utils/tools";
import {
  isHeaderOnlySleep,
  isImageReadHeaderLine,
  parseImageReadDetails,
  terminalPresentation,
  toolSummary,
  type ImageReadDetails,
} from "../../transcript";
import { toolRowKey } from "../../utils/titles";
import { formatDurationSecs } from "../../utils/format";
import { extractArrivalSpillInfo, parseHumanDurationMs } from "../../utils/contextTools";
import { isMcpToolName } from "../../utils/mcpTools";
import { extractSubagentSessionId, isSubagentToolName } from "../../utils/subagentTools";
import { isSwarmToolName } from "../../utils/swarmTools";
import { bodyWithoutFooter, stripToolEnvelopeDetailed, type FooterFact } from "../../utils/envelope";
import type { ToolUnit } from "../../types";
import type { TranscriptRenderCtx } from "../TranscriptBlocks";

/**
 * Disclosure state machine for live/finished transcript blocks and tool rows.
 *
 * Manual toggles are stamped with a monotonic phase generation so they survive
 * unrelated snapshots and clock ticks within the same phase, and expire
 * synchronously (zero-flash) when `phase` transitions (e.g. active -> finished)
 * while `allowAutomatic()` holds — preserving any post-finish manual opens.
 */
export function createDisclosure(phase: () => string, autoOpen: () => boolean, allowAutomatic = () => true) {
  const [manual, setManual] = createSignal<{ gen: number; open: boolean }>();
  // Pure reactive phase generation memo: isolates phase() inside its own child
  // computation (never subscribing an enclosing <Show>/<For>) and avoids
  // mutating closure state inside getters across multiple observers.
  const phaseState = createMemo<{ phase: string; gen: number }>((previous) => {
    const next = phase();
    if (previous === undefined) return { phase: next, gen: 0 };
    if (next === previous.phase) return previous;
    return { phase: next, gen: untrack(allowAutomatic) ? previous.gen + 1 : previous.gen };
  });
  // Preserve expanded state across phase transitions only when automatic
  // collapse is explicitly deferred (e.g. unpinned thinking-only reader).
  const automatic = createMemo<boolean>((previous) => {
    const next = autoOpen();
    return previous !== undefined && !untrack(allowAutomatic) ? previous : next;
  });
  const open = () => {
    const g = phaseState().gen;
    const current = manual();
    if (current !== undefined && current.gen === g) return current.open;
    return automatic();
  };
  return { open, toggle: () => setManual({ gen: phaseState().gen, open: !open() }) };
}

export interface ReadDedupInfo {
  startLine?: number;
  endLine?: number;
  totalLines?: number;
  sha256?: string;
  path?: string;
}

export interface EditSyntaxWarning {
  raw: string;
  line?: number;
  message: string;
}

export interface RunCodePtcInfo {
  isPtc: boolean;
  readonly: boolean;
  toolCalls?: number;
}

export interface PostEditSnippet {
  text: string;
  startLine: number;
  truncatedNote?: string;
}

export interface WriteOverwriteGuardInfo {
  path: string;
  bytes?: number;
}

const CHANGED_ON_DISK_NOTICE_RE = /^\[Note:\s*file changed on disk since last read\]\r?\n?/i;
const EDIT_SYNTAX_WARNING_LINE_RE = /^[ \t]*\[Syntax warning:\s*(?:line\s+(\d+):\s*)?([^\r\n]+)\][ \t]*$/im;
const EDIT_SYNTAX_WARNING_STRIP_RE = /(?:^|\r?\n)[ \t]*\[Syntax warning:\s*[^\r\n]+\][ \t]*(?=\r?\n|$)/gi;
const WRITE_OVERWRITE_GUARD_RE =
  /^Refusing to overwrite existing non-empty file (.+?)(?:\s+\((\d+)\s+bytes?\))?\s+because it has not been read in this session\./i;

export function stripChangedOnDiskNotice(text: string): { text: string; changedOnDisk: boolean } {
  const s = typeof text === "string" ? text : "";
  if (!CHANGED_ON_DISK_NOTICE_RE.test(s)) return { text: s, changedOnDisk: false };
  return { text: s.replace(CHANGED_ON_DISK_NOTICE_RE, ""), changedOnDisk: true };
}

export function extractEditSyntaxWarning(
  rawOutput: string,
  details?: any,
  env?: Record<string, string>,
): EditSyntaxWarning | undefined {
  const m = EDIT_SYNTAX_WARNING_LINE_RE.exec(rawOutput || "");
  if (m) {
    const line = m[1] ? Number(m[1]) : undefined;
    return {
      raw: m[0].trim(),
      ...(line && Number.isFinite(line) && line > 0 ? { line } : {}),
      message: (m[2] || "").trim() || "Syntax issue detected after edit.",
    };
  }
  if (env?.syntax_warning === "true" || details?.syntax_warning === true) {
    return {
      raw: "[Syntax warning]",
      message: "Syntax issue detected after edit.",
    };
  }
  return undefined;
}

export function stripEditSyntaxWarning(text: string): string {
  if (!text) return "";
  return text.replace(EDIT_SYNTAX_WARNING_STRIP_RE, "").replace(/^\r?\n/, "");
}

export function parsePostEditSnippet(raw: string): PostEditSnippet | null {
  const cleaned = stripEditSyntaxWarning(raw || "")
    .replace(
      /^\[Note: The line prefix "[^"]+" is for line identification only and is not part of the file content\.\]\r?\n?/,
      "",
    )
    .replace(/\r\n/g, "\n")
    .trim();
  if (!cleaned) return null;

  const lines = cleaned.split("\n");
  let firstLineNum: number | undefined;
  let numberedCount = 0;
  let truncatedNote: string | undefined;
  const outLines: string[] = [];

  for (const line of lines) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    if (
      /^(?:✓|○|✗)\s/.test(line) ||
      trimmed === "APPLIED." ||
      trimmed.startsWith("DRY RUN —") ||
      trimmed.startsWith("@@") ||
      trimmed.startsWith("---") ||
      trimmed.startsWith("+++") ||
      /^\d+:[+-]/.test(line)
    ) {
      return null;
    }
    const truncMatch = /^\.\.\.\s*\[snippet truncated;\s*([^\]]+)\]$/.exec(trimmed);
    if (truncMatch) {
      truncatedNote = `Snippet truncated (${truncMatch[1]!.trim()})`;
      continue;
    }
    if (trimmed === "...") {
      outLines.push("...");
      continue;
    }
    const numMatch = /^(\d+):(?: (.*))?$/.exec(line);
    if (!numMatch) return null;
    const lineNum = Number(numMatch[1]);
    if (!Number.isFinite(lineNum) || lineNum <= 0) return null;
    if (firstLineNum === undefined) firstLineNum = lineNum;
    numberedCount++;
    outLines.push(`${lineNum}:${numMatch[2] ?? ""}`);
  }

  if (numberedCount === 0 || firstLineNum === undefined) return null;
  return {
    text: outLines.join("\n"),
    startLine: firstLineNum,
    ...(truncatedNote ? { truncatedNote } : {}),
  };
}

export function parseReadDedupInfo(
  args: Record<string, any>,
  rawOutput: string,
  details?: any,
  env?: Record<string, string>,
): ReadDedupInfo | undefined {
  const isDedup = details?.dedup_suppressed === true || env?.dedup_suppressed === "true";
  if (!isDedup) return undefined;
  const pageMatch = /^(\d+)-(\d+)(?:\/(\d+))?$/.exec(String(env?.page || "").trim());
  const textMatch = /Already read\s+(.+?)\s+lines\s+(\d+)-(\d+)\b/i.exec(rawOutput || "");
  const toPosInt = (v: unknown): number | undefined => {
    const n = Number(v);
    return Number.isFinite(n) && n > 0 ? Math.trunc(n) : undefined;
  };
  const startLine =
    toPosInt(details?.start_line) ??
    (pageMatch ? toPosInt(pageMatch[1]) : undefined) ??
    (textMatch ? toPosInt(textMatch[2]) : undefined);
  const endLine =
    toPosInt(details?.end_line) ??
    (pageMatch ? toPosInt(pageMatch[2]) : undefined) ??
    (textMatch ? toPosInt(textMatch[3]) : undefined);
  const totalLines =
    toPosInt(details?.total_lines) ??
    (pageMatch?.[3] ? toPosInt(pageMatch[3]) : undefined);
  const shaMatch = /\bsha256=([a-f0-9]{6,64})\b/i.exec(rawOutput || "");
  const sha256 =
    (typeof details?.sha256 === "string" && details.sha256.trim()) ||
    (typeof env?.sha256 === "string" && env.sha256.trim()) ||
    shaMatch?.[1] ||
    undefined;
  const path =
    (typeof details?.path === "string" && details.path.trim()) ||
    (typeof args?.path === "string" && args.path.trim()) ||
    textMatch?.[1]?.trim() ||
    undefined;
  return {
    ...(startLine !== undefined ? { startLine } : {}),
    ...(endLine !== undefined ? { endLine } : {}),
    ...(totalLines !== undefined ? { totalLines } : {}),
    ...(sha256 ? { sha256 } : {}),
    ...(path ? { path } : {}),
  };
}

export function parseWriteOverwriteGuard(errText: string): WriteOverwriteGuardInfo | null {
  const m = WRITE_OVERWRITE_GUARD_RE.exec((errText || "").trim());
  if (!m) return null;
  const path = (m[1] || "").trim();
  if (!path) return null;
  const bytes = m[2] ? Number(m[2]) : undefined;
  return {
    path,
    ...(bytes !== undefined && Number.isFinite(bytes) && bytes >= 0 ? { bytes } : {}),
  };
}

function firstNonEmptyLine(text: string): string {
  let pos = 0;
  while (pos < text.length) {
    const nl = text.indexOf("\n", pos);
    const line = (nl === -1 ? text.slice(pos) : text.slice(pos, nl)).trim();
    if (line) return line;
    if (nl === -1) break;
    pos = nl + 1;
  }
  return "";
}

function footerFactsEqual(a: readonly FooterFact[], b: readonly FooterFact[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i]!.label !== b[i]!.label || a[i]!.tone !== b[i]!.tone) return false;
  }
  return true;
}

/** Reactive model of a tool row: memos derived from ToolUnit.
 * Called synchronously within the component (same Solid owner),
 * so createMemo instances belong to the row and dispose with it.
 * Rows start open only while active (the turn's live tail) with
 * non-blank content, and closed otherwise — unless the user toggled
 * them explicitly. bg_await is header-only until diagnostic output lands
 * (see expandable). */
export function useToolUnitModel(ctx: TranscriptRenderCtx, msgId: string, u: ToolUnit, ui: number, running: () => boolean, active: () => boolean) {
const key = () => toolRowKey(msgId, u, ui);
const sum = createMemo(() => toolSummary(u));
const prog = () => (u.call?.toolId ? ctx.toolProgress()[u.call.toolId] : undefined);
const args = createMemo(() => tryParseArgs(u.call?.toolArgs));
/** Declared before hasContent: Solid memos evaluate eagerly, so a memo
 * calling name() before this const initializes throws a TDZ
 * ReferenceError and breaks every tool row on expand. */
const name = () => u.call?.toolName || "tool";
/** Envelope & output helpers declared strictly ABOVE expandable, imageReadDetails,
 * and hasContent so eager Solid createMemo evaluation never hits TDZ. */
const rawEnvelope = createMemo(() => stripToolEnvelopeDetailed(u.result?.toolResult || ""));
const mergedEnv = createMemo<Record<string, string> | undefined>(() => {
  const detailEnv = (u.result?.toolDetails as any)?.env;
  const envAttrs = rawEnvelope().attrs;
  if (detailEnv && Object.keys(envAttrs).length > 0) return { ...envAttrs, ...detailEnv };
  if (detailEnv) return detailEnv;
  return Object.keys(envAttrs).length > 0 ? envAttrs : undefined;
});
// Strip at the model too: ingestion normally removes the envelope, but any
// path that lands raw text in toolResult (replay, fixture, late snapshot)
// must never render <tool_result …> XML in a body.
const rawOutput = createMemo(() => bodyWithoutFooter(rawEnvelope().body));
const spill = createMemo(() => extractArrivalSpillInfo(rawOutput(), mergedEnv()));
/** Tool output with the envelope footer and arrival-spill trailer removed; metadata lives in footer()/spill(). */
const output = () => (spill().spilled ? spill().cleanBody : rawOutput());
/** bg_await rows stay header-only while waiting or when empty, and become
 * expandable once inline BuildDiagnosticPreview output (or an error) lands. */
const expandable = () => !isHeaderOnlySleep(name(), Boolean(u.result), output());
/** ReadLedger duplicate-read suppression metadata (live & WAL reload). */
const readDedupInfo = createMemo<ReadDedupInfo | undefined>(() => {
  if (name() !== "read" || !u.result || u.result.isError) return undefined;
  return parseReadDedupInfo(args() as Record<string, any>, rawOutput(), u.result.toolDetails, mergedEnv());
});
/** True when `read` detected that the file changed on disk since its previous read. */
const changedOnDisk = createMemo<boolean>(() => {
  if (name() !== "read" || !u.result || u.result.isError) return false;
  const d: any = u.result.toolDetails;
  if (d?.changed_on_disk === true || mergedEnv()?.changed_on_disk === "true") return true;
  if (stripChangedOnDiskNotice(rawOutput()).changedOnDisk) return true;
  if (typeof d?.display === "string" && stripChangedOnDiskNotice(d.display).changedOnDisk) return true;
  return false;
});
/** Instant `<5ms` post-edit syntax warning extracted from raw output/attrs (even when `Details.display` is set). */
const syntaxWarning = createMemo<EditSyntaxWarning | undefined>(() => {
  const n = name();
  if ((n !== "edit" && n !== "patch") || !u.result || u.result.isError) return undefined;
  return extractEditSyntaxWarning(rawOutput(), u.result.toolDetails, mergedEnv());
});
/** QuickJS in-process PTC / read-only sandbox metadata for `run_code` / `exec_script`. */
const ptcInfo = createMemo<RunCodePtcInfo | undefined>(() => {
  const n = name();
  if (n !== "run_code" && n !== "exec_script") return undefined;
  const a: any = args();
  const d: any = u.result?.toolDetails;
  const env = mergedEnv();
  const isPtc = d?.mode === "ptc" || env?.mode === "ptc";
  const isReadonly = isPtc || a?.readonly === true || d?.readonly === true;
  if (!isReadonly) return undefined;
  const rawCalls = d?.tool_calls ?? env?.tool_calls;
  const toolCalls =
    rawCalls !== undefined && rawCalls !== "" && Number.isFinite(Number(rawCalls))
      ? Math.max(0, Math.trunc(Number(rawCalls)))
      : undefined;
  return {
    isPtc,
    readonly: true,
    ...(toolCalls !== undefined ? { toolCalls } : {}),
  };
});
/** Structured image metadata for `read` on image files (live, WAL-reloaded,
 * legacy text-only, or pending image path); undefined for text reads/errors. */
const imageReadDetails = createMemo<ImageReadDetails | undefined>(() => {
  if (name() !== "read" || u.result?.isError) return undefined;
  return parseImageReadDetails({
    args: args() as Record<string, any>,
    output: output(),
    details: u.result?.toolDetails,
    env: mergedEnv(),
    hasResult: Boolean(u.result),
    isError: Boolean(u.result?.isError),
  });
});
/** Subagent helpers declared strictly ABOVE hasContent & createDisclosure so
 * eager Solid createMemo evaluation never hits TDZ. */
const subagentId = () =>
  isSubagentToolName(name())
    ? extractSubagentSessionId(args(), rawOutput(), u.result?.toolDetails)
    : "";
const subagent = () => {
  const id = subagentId();
  return id ? ctx.subagents?.().find((s) => s.sessionId === id) : undefined;
};
const subagentRunning = () => {
  if (name() !== "invoke_subagent") return false;
  const sub = subagent();
  return Boolean(sub && (sub.status === "running" || sub.status === "waiting"));
};
const subagentForked = () => {
  if (name() !== "invoke_subagent") return false;
  const a: any = args();
  const d: any = u.result?.toolDetails;
  const env = mergedEnv();
  return Boolean(
    a?.fork === true ||
      d?.forked === true ||
      d?.fork === true ||
      env?.forked === "true" ||
      env?.fork === "true",
  );
};
/** Swarm tool helper declared strictly ABOVE hasContent so eager createMemo never hits TDZ. */
const isSwarmTool = () => isSwarmToolName(name());
/** Anything worth showing: result output, image metadata, streamed args/progress.
 * Rows with nothing (pre-created card, empty call) stay shut until content
 * lands — the chevron still opens them manually. */
const hasContent = createMemo(() => {
  if (!expandable()) return false;
  if (readDedupInfo() !== undefined) return true;
  if (imageReadDetails() !== undefined) return true;
  if (subagent() !== undefined) return true;
  if (isSwarmTool()) return true;
  if (mergedEnv()?.media?.startsWith("image/")) return true;
  if (((u.result?.toolDetails?.display ?? u.result?.toolResult) || "").trim() !== "") return true;
  if ((prog() || "").trim() !== "") return true;
  return Object.keys(args()).length > 0;
});
const { open, toggle } = createDisclosure(
  () => `${running()}:${active()}:${subagentRunning()}`,
  () =>
    (running() && active() && !u.result && u.call?.toolName !== "question" && hasContent()) ||
    subagentRunning(),
);
/** Header-only rows stay clickable but never reveal a body. */
const openBody = () => open() && expandable();
/** Human-readable task summary supplied on bash / run_code calls. */
const taskSummary = () => {
  const n = name();
  if (n !== "bash" && n !== "run_code" && n !== "exec_script" && n !== "python") return "";
  const a: any = args();
  return String(a.summary || a.description || "").replace(/\s+/g, " ").trim();
};
// Full shell command (for bash body & legacy header) or first code line
// (for run_code/exec_script/python legacy header & tooltip). Never returns taskSummary
// so expanded bash bodies always preserve the original command verbatim.
const bashHeaderCmd = () => {
  const a: any = args();
  if (name() === "run_code" || name() === "exec_script" || name() === "python") {
    const code = String(a.code || "");
    if (code.trim()) {
      for (const ln of code.split("\n")) {
        const t = ln.trim();
        if (t && !t.startsWith("//") && !t.startsWith("#") && !t.startsWith("/*") && !t.startsWith("*")) {
          return t;
        }
      }
      return code.replace(/\s+/g, " ").trim();
    }
    const script = String(a.script || "").trim();
    if (script) {
      return [script, ...(Array.isArray(a.args) ? a.args.map(String) : [])].filter(Boolean).join(" ");
    }
    return "";
  }
  if (Array.isArray(a.commands) && a.commands.length > 0) {
    return a.commands.map(String).join(a.stopOnError === false ? " ; " : " && ");
  }
  return String(a.command || "");
};
const terminalSource = () => {
  const src = String(u.result?.toolDetails?.display ?? u.result?.toolResult ?? "");
  const stripped = stripToolEnvelopeDetailed(src);
  const sp = extractArrivalSpillInfo(stripped.body, mergedEnv());
  return sp.spilled ? sp.cleanBody : stripped.body;
};
const terminal = createMemo(() => terminalPresentation(terminalSource()));
/** True when raw output is the daemon's LLM-facing background detach instruction block. */
const BG_DETACH_PLACEHOLDER_RE = /^(?:Command|Script) moved to background \(still running\)\./i;

/** Background job id when this call detached (placeholder or folded). Declared
 * strictly ABOVE elapsed / hasHeaderDuration / footer so eager createMemo never hits TDZ. */
const bgJobId = () => {
  const id = (u.result?.toolDetails as any)?.background_job_id;
  return typeof id === "string" && id ? id : "";
};
/** Matching session background job record, if registered. */
const bgJob = () => {
  const id = bgJobId();
  return id ? ctx.backgroundJobs?.().find((j) => j.id === id) : undefined;
};
/** True while the detached job is still running (registry-driven, so it
 * survives the turn ending — the row keeps spinning and streaming). */
const bgRunning = () => {
  const job = bgJob();
  return Boolean(job && job.status === "running");
};
/** Live streamed output for the running job (bg_output + bg_tail). */
const bgStream = () => {
  const id = bgJobId();
  return id ? ctx.bgOutput()[id] || "" : "";
};
/** Displayable output for a detached background bash/exec_script call: prefers
 * live stream or saved job log and never renders the LLM detach prompt. */
const bgDisplayOutput = () => {
  const streamed = bgStream();
  if (streamed.trim()) return streamed;
  const jobContent = typeof (bgJob() as any)?.content === "string" ? (bgJob() as any).content : "";
  if (jobContent.trim()) return jobContent;
  const out = output();
  if (out.trim() && !BG_DETACH_PLACEHOLDER_RE.test(out.trim())) return out;
  return prog() || "";
};
/** True once the call carries a background job — the row renders as a
 * background run (badge, spinner while running). */
const isDetachedBg = () => bgJobId() !== "";

const elapsed = () => {
  const n = name();
  const fmtElapsed = (ms: number) => (typeof ctx.elapsedLabel === "function" ? ctx.elapsedLabel(ms) : "");
  if (n === "invoke_subagent") {
    const sub = subagent();
    if (sub && sub.startedAt > 0) {
      if (sub.status === "running" || sub.status === "waiting") {
        const now = ctx.subagentClock ? ctx.subagentClock() : ctx.turnClock();
        return fmtElapsed(Math.max(0, now - sub.startedAt));
      }
      const end = sub.finishedAt || sub.updatedAt;
      if (end && end >= sub.startedAt) return fmtElapsed(Math.max(0, end - sub.startedAt));
    }
    const start = ctx.toolStarts?.()?.[u.call?.toolId || ""];
    if (start && active()) return fmtElapsed(Math.max(0, ctx.turnClock() - start));
    return "";
  }
  if (
    n !== "bash" &&
    n !== "run_code" &&
    n !== "exec_script" &&
    n !== "python" &&
    n !== "explore" &&
    n !== "inspect_images" &&
    n !== "await_subagents" &&
    !isMcpToolName(n)
  ) {
    return "";
  }
  const details = u.result?.toolDetails as any;
  const duration =
    u.result?.toolDurationMs ??
    terminal().durationMs ??
    (typeof details?.duration_ms === "number" && Number.isFinite(details.duration_ms) ? details.duration_ms : undefined);
  if (duration !== undefined) return fmtElapsed(duration);
  const envDuration = typeof mergedEnv()?.duration === "string" ? mergedEnv()!.duration.trim() : "";
  if (envDuration) {
    const parsedMs = parseHumanDurationMs(envDuration);
    if (parsedMs !== undefined) {
      return parsedMs > 0 && parsedMs < 1000 ? envDuration : fmtElapsed(parsedMs) || envDuration;
    }
    return envDuration;
  }
  // A running background job ticks off the background clock so the row
  // keeps counting after the turn ends (and across reloads).
  if (bgRunning()) {
    const job = ctx.backgroundJobs?.().find((j) => j.id === bgJobId());
    if (job && job.startedAt) return fmtElapsed(Math.max(0, ctx.bgClock() - job.startedAt));
  }
  const start = ctx.toolStarts?.()?.[u.call?.toolId || ""];
  if (start && active()) return fmtElapsed(ctx.turnClock() - start);
  // Detached window: the placeholder landed but the job isn't in the
  // session list yet (register/snapshot still flying). Keep ticking off
  // the tool start so the time never blanks mid-detach.
  if (isDetachedBg() && start) return fmtElapsed(Math.max(0, ctx.bgClock() - start));
  return "";
};

/** Boolean memo isolating 1Hz elapsed() ticks from static footer fact filtering. */
const hasHeaderDuration = createMemo(() => {
  if (isDetachedBg()) return false;
  const n = name();
  if (
    n !== "bash" &&
    n !== "run_code" &&
    n !== "exec_script" &&
    n !== "python" &&
    n !== "explore" &&
    n !== "inspect_images" &&
    n !== "invoke_subagent" &&
    n !== "await_subagents" &&
    !isMcpToolName(n)
  ) {
    return false;
  }
  return Boolean(elapsed());
});

/** Envelope facts as structured chips (exit, page, offset...). Suppresses
 * facts already rendered by the tool header, banner, or empty-state body. */
const footer = createMemo((): FooterFact[] => {
  const f = (u.result?.toolDetails as any)?.footer;
  const facts: FooterFact[] = Array.isArray(f) ? [...f] : [...rawEnvelope().footer];
  const n = name();
  const job = bgJob();
  if (isDetachedBg() && job && job.status !== "running" && typeof job.exitCode === "number") {
    if (!facts.some((fact) => /^exit\s+-?\d+$/i.test(fact.label))) {
      facts.unshift({ label: `exit ${job.exitCode}`, tone: job.exitCode === 0 ? "muted" : "fail" });
    }
  }
  if (facts.length === 0) return [];
  const first = firstNonEmptyLine(rawOutput());
  const isImg = imageReadDetails() !== undefined;
  const hasTookFact = facts.some((fact) => /^Took\s+/i.test(fact.label.trim()));
  const showsDurationInHeader = hasTookFact && hasHeaderDuration();
  const showsSpillBanner =
    spill().spilled &&
    !bgRunning() &&
    (n === "bash" || n === "run_code" || n === "exec_script" || n === "python" || n === "fetch_url" || n === "bg_await" || isMcpToolName(n));
  const showsSyntaxBanner = (n === "edit" || n === "patch") && syntaxWarning() !== undefined;
  return facts.filter((fact) => {
    const lbl = fact.label.trim();
    if (!lbl) return false;
    if (lbl === first) return false;
    if (lbl === "background") return false;
    if (isImg && isImageReadHeaderLine(lbl)) return false;
    if (showsDurationInHeader && /^Took\s+/i.test(lbl)) return false;
    if (showsSpillBanner && /^saved full output\b/i.test(lbl)) return false;
    if (showsSyntaxBanner && /^syntax warning$/i.test(lbl)) return false;
    if (n === "bg_cancel" && (/^Background task\b.*\bcancel(?:led|ed)\b/i.test(lbl) || /^(?:canceled|cancelled|finished|failed)$/i.test(lbl))) return false;
    if (n === "bg_check" || n === "bg_tail") {
      if (lbl === "No output yet." && !output().trim()) return false;
      if (mergedEnv()?.status && lbl === mergedEnv()!.status && !mergedEnv()?.command) return false;
    }
    if (
      (n === "bash" || n === "run_code" || n === "exec_script" || n === "python") &&
      /^no output$/i.test(lbl) &&
      !output().trim()
    ) return false;
    if ((n === "glob" || n === "search") && /^no matches$/i.test(lbl) && !output().trim()) return false;
    if (n === "inspect" && /^no entries$/i.test(lbl)) return false;
    if (n === "widget_list" && /^no widgets$/i.test(lbl)) return false;
    if (n === "write" && /^Successfully wrote to\b/i.test(lbl)) return false;
    if ((n === "edit" || n === "widget_edit") && /^Successfully replaced\b/i.test(lbl)) return false;
    if (n === "widget_set" && /^(?:Successfully stored widget|Deleted widget)\b/i.test(lbl)) return false;
    return true;
  });
}, undefined, { equals: footerFactsEqual });
/** Non-zero exit code for shell rows (drives the failure hint). */
const exitCode = () => String(mergedEnv()?.exit ?? "");
const webDetails = () => {
  const d: any = u.result?.toolDetails;
  if (!d || !Array.isArray(d.results)) return undefined;
  return d as { query?: string; cached?: boolean; results: { title?: string; url?: string; snippet?: string }[] };
};
const fetchDetails = () => {
  if (name() !== "fetch_url") return undefined;
  const d: any = u.result?.toolDetails;
  const env = mergedEnv();
  const rawUrl =
    (typeof d?.url === "string" && d.url.trim()) ||
    (typeof env?.url === "string" && env.url.trim()) ||
    (typeof args().url === "string" && String(args().url).trim()) ||
    "";
  if (!rawUrl && !d) return undefined;
  let derivedHost = "";
  if (rawUrl) {
    try {
      derivedHost = new URL(rawUrl).hostname;
    } catch {
      derivedHost = "";
    }
  }
  const host = (typeof d?.host === "string" && d.host.trim()) || derivedHost || undefined;
  const content =
    typeof d?.content === "string"
      ? d.content
      : u.result && !u.result.isError
        ? output()
        : undefined;
  let derivedTitle: string | undefined;
  if (typeof content === "string" && content) {
    for (const ln of content.split("\n")) {
      const t = ln.trim();
      if (t.startsWith("# ")) {
        derivedTitle = t.slice(2).trim() || undefined;
        break;
      }
    }
  }
  const title = (typeof d?.title === "string" && d.title.trim()) || derivedTitle;
  const truncated =
    typeof d?.truncated === "boolean"
      ? d.truncated
      : env?.truncated === "true"
        ? true
        : undefined;
  return { url: rawUrl, host, title, content, truncated };
};
/** Live remaining counter for a running bg_await ("42s left" / "1m 30s left"),
 * computed from the tool start + the turn clock — no progress spam needed. */
const sleepRemaining = () => {
  if (name() !== "bg_await" || u.result) return "";
  const total = Number((args() as any)?.max_wait_seconds);
  if (!Number.isFinite(total) || total <= 0) return "";
  const start = ctx.toolStarts?.()?.[u.call?.toolId || ""];
  if (!start) return "";
  return `${formatDurationSecs(Math.min(total, Math.max(0, Math.ceil(total - Math.max(0, (ctx.turnClock() - start) / 1000)))))} left`;
};
/** Header label for a bg_await row (the row is header-only): the time/counter
 * followed by the human-readable summary (or legacy reason) when present, e.g.
 * "1m 30s left · Unit test completion" or "30s · Unit test completion". */
const sleepLabel = () => {
  const when = sleepRemaining() || sum().target;
  const a: any = args();
  const summary = String(a?.summary || a?.reason || "").replace(/\s+/g, " ").trim();
  if (!summary || summary === when) return when;
  return when ? `${when} · ${summary}` : summary;
};
/** True while this tool unit is currently executing (no result yet and turn is running). */
const runningTool = () => !u.result && running();
  return { key, open, openBody, expandable, hasContent, toggle, sum, prog, args, name, taskSummary, sleepLabel, bashHeaderCmd, mergedEnv, terminal, rawOutput, spill, output, footer, exitCode, webDetails, fetchDetails, imageReadDetails, readDedupInfo, changedOnDisk, syntaxWarning, ptcInfo, elapsed, sleepRemaining, bgJobId, bgJob, bgRunning, bgStream, bgDisplayOutput, isDetachedBg, subagentId, subagent, subagentRunning, subagentForked, running: runningTool };
}

export type ToolModel = ReturnType<typeof useToolUnitModel>;

/** Props shared across sections of a tool row (header + bodies). Defined
 * once here; imported by ToolUnitHeader/ToolEditBodies/ToolSearchBodies. */
export interface ToolPartProps {
  ctx: TranscriptRenderCtx;
  msgId: string;
  u: ToolUnit;
  m: ToolModel;
  running: boolean;
  /** The turn's live tail (latest call, or live progress): only active
   * rows spin or auto-open. Stale result-less units stay neutral. */
  active: boolean;
}
