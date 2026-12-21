import type {
  GoalDeliveryEvent,
  GoalDeliveryKind,
  GoalJudgeRecord,
  GoalPhase,
  GoalState,
  GoalSummary,
} from "../types";

const GOAL_PHASES = new Set<GoalPhase>([
  "clarifying",
  "active",
  "paused",
  "blocked",
  "time_limited",
  "complete",
]);

const HIDDEN_GOAL_DELIVERIES = new Set(["compaction_reanchor", "reminder"]);

const VISIBLE_GOAL_DELIVERIES = new Set<GoalDeliveryKind>([
  "judge_continue",
  "milestone",
  "wrap_up",
  "boot_recover",
  "updated",
  "resume",
]);

export function normalizeGoalPhase(raw: unknown): GoalPhase | undefined {
  if (typeof raw !== "string") return undefined;
  const s = raw.trim().toLowerCase() as GoalPhase;
  return GOAL_PHASES.has(s) ? s : undefined;
}

function cleanStringArray(raw: unknown): string[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const out = raw
    .filter((item): item is string => typeof item === "string")
    .map((item) => item.trim())
    .filter(Boolean);
  return out.length > 0 ? out : undefined;
}

function posInt(raw: unknown): number | undefined {
  if (typeof raw !== "number" || !Number.isFinite(raw) || raw <= 0) return undefined;
  return Math.floor(raw);
}

function nonNegInt(raw: unknown): number | undefined {
  if (typeof raw !== "number" || !Number.isFinite(raw) || raw < 0) return undefined;
  return Math.floor(raw);
}

export function normalizeGoalJudgeRecord(raw: unknown): GoalJudgeRecord | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const round = nonNegInt(r.round) ?? 0;
  const at = nonNegInt(r.at) ?? 0;
  const verdict = typeof r.verdict === "string" && r.verdict.trim() ? r.verdict.trim().toLowerCase() : "continue";
  const agentSummary =
    typeof (r.agentSummary ?? r.agent_summary) === "string" && String(r.agentSummary ?? r.agent_summary).trim()
      ? String(r.agentSummary ?? r.agent_summary).trim()
      : undefined;
  const reason = typeof r.reason === "string" && r.reason.trim() ? r.reason.trim() : undefined;
  const feedback = typeof r.feedback === "string" && r.feedback.trim() ? r.feedback.trim() : undefined;
  const missingItems = cleanStringArray(r.missingItems ?? r.missing_items);
  const checkedFiles = cleanStringArray(r.checkedFiles ?? r.checked_files);
  return {
    round,
    at,
    verdict,
    ...(agentSummary ? { agentSummary } : {}),
    ...(reason ? { reason } : {}),
    ...(feedback ? { feedback } : {}),
    ...(missingItems ? { missingItems } : {}),
    ...(checkedFiles ? { checkedFiles } : {}),
  };
}

/** Normalizes a full daemon core.GoalState payload (from session_data, goal_updated, goal_data). */
export function normalizeGoalState(raw: unknown): GoalState | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const phase = normalizeGoalPhase(r.phase);
  const id = typeof r.id === "string" ? r.id.trim() : "";
  if (!phase || !id) return null;

  const revision = nonNegInt(r.revision) ?? 0;
  const rawPaused = r.pausedByHuman ?? r.paused_by_human;
  const rawAppBuilder = r.appBuilder ?? r.app_builder;
  const rawWrapUp = r.wrapUpRequested ?? r.wrap_up_requested;
  const rawClaimed = r.agentClaimedComplete ?? r.agent_claimed_complete;
  const rawNeedsHuman = r.agentBlockedNeedsHuman ?? r.agent_blocked_needs_human;

  const str = (...vals: unknown[]): string | undefined => {
    for (const v of vals) {
      if (typeof v === "string" && v.trim()) return v.trim();
    }
    return undefined;
  };

  const rawHistory = r.judgeHistory ?? r.judge_history;
  const judgeHistory = Array.isArray(rawHistory)
    ? rawHistory
        .map(normalizeGoalJudgeRecord)
        .filter((rec): rec is GoalJudgeRecord => rec !== null)
    : undefined;

  const completionCriteria = cleanStringArray(r.completionCriteria ?? r.completion_criteria);
  const progressNotes = cleanStringArray(r.progressNotes ?? r.progress_notes);
  const firedMilestones = cleanStringArray(r.firedMilestones ?? r.fired_milestones);

  return {
    id,
    revision,
    phase,
    ...(typeof rawPaused === "boolean" ? { pausedByHuman: rawPaused } : {}),
    ...(typeof rawAppBuilder === "boolean" ? { appBuilder: rawAppBuilder } : {}),
    ...(posInt(r.periodicIntervalMs ?? r.periodic_interval_ms)
      ? { periodicIntervalMs: posInt(r.periodicIntervalMs ?? r.periodic_interval_ms) }
      : {}),
    ...(str(r.rawPrompt, r.raw_prompt) ? { rawPrompt: str(r.rawPrompt, r.raw_prompt) } : {}),
    ...(str(r.objective) ? { objective: str(r.objective) } : {}),
    ...(completionCriteria ? { completionCriteria } : {}),
    ...(str(r.notes) ? { notes: str(r.notes) } : {}),
    ...(progressNotes ? { progressNotes } : {}),
    ...(posInt(r.createdAt ?? r.created_at) ? { createdAt: posInt(r.createdAt ?? r.created_at) } : {}),
    ...(posInt(r.updatedAt ?? r.updated_at) ? { updatedAt: posInt(r.updatedAt ?? r.updated_at) } : {}),
    ...(posInt(r.totalDurationMs ?? r.total_duration_ms)
      ? { totalDurationMs: posInt(r.totalDurationMs ?? r.total_duration_ms) }
      : {}),
    ...(posInt(r.deadlineAt ?? r.deadline_at) ? { deadlineAt: posInt(r.deadlineAt ?? r.deadline_at) } : {}),
    ...(firedMilestones ? { firedMilestones } : {}),
    ...(nonNegInt(r.judgeRounds ?? r.judge_rounds) !== undefined
      ? { judgeRounds: nonNegInt(r.judgeRounds ?? r.judge_rounds) }
      : {}),
    ...(posInt(r.maxJudgeRounds ?? r.max_judge_rounds)
      ? { maxJudgeRounds: posInt(r.maxJudgeRounds ?? r.max_judge_rounds) }
      : {}),
    ...(nonNegInt(r.stallRounds ?? r.stall_rounds) !== undefined
      ? { stallRounds: nonNegInt(r.stallRounds ?? r.stall_rounds) }
      : {}),
    ...(str(r.lastActivityHash, r.last_activity_hash)
      ? { lastActivityHash: str(r.lastActivityHash, r.last_activity_hash) }
      : {}),
    ...(nonNegInt(r.consecutiveBlockAttempts ?? r.consecutive_block_attempts) !== undefined
      ? { consecutiveBlockAttempts: nonNegInt(r.consecutiveBlockAttempts ?? r.consecutive_block_attempts) }
      : {}),
    ...(judgeHistory && judgeHistory.length > 0 ? { judgeHistory } : {}),
    ...(typeof rawWrapUp === "boolean" ? { wrapUpRequested: rawWrapUp } : {}),
    ...(nonNegInt(r.lastCompactionRev ?? r.last_compaction_rev) !== undefined
      ? { lastCompactionRev: nonNegInt(r.lastCompactionRev ?? r.last_compaction_rev) }
      : {}),
    ...(typeof rawClaimed === "boolean" ? { agentClaimedComplete: rawClaimed } : {}),
    ...(str(r.agentCompleteSummary, r.agent_complete_summary)
      ? { agentCompleteSummary: str(r.agentCompleteSummary, r.agent_complete_summary) }
      : {}),
    ...(str(r.agentBlockedReason, r.agent_blocked_reason)
      ? { agentBlockedReason: str(r.agentBlockedReason, r.agent_blocked_reason) }
      : {}),
    ...(typeof rawNeedsHuman === "boolean" ? { agentBlockedNeedsHuman: rawNeedsHuman } : {}),
  };
}

/** Projects a full GoalState down to the compact GoalSummary shape used by SessionSidebar. */
export function goalStateToSummary(g: GoalState): GoalSummary {
  return {
    id: g.id,
    revision: g.revision,
    phase: g.phase,
    ...(g.pausedByHuman !== undefined ? { pausedByHuman: g.pausedByHuman } : {}),
    ...(g.objective ? { objective: g.objective } : g.rawPrompt ? { objective: g.rawPrompt } : {}),
    ...(g.deadlineAt ? { deadlineAt: g.deadlineAt } : {}),
    ...(g.totalDurationMs ? { totalDurationMs: g.totalDurationMs } : {}),
    ...(g.judgeRounds !== undefined ? { judgeRounds: g.judgeRounds } : {}),
    ...(g.maxJudgeRounds ? { maxJudgeRounds: g.maxJudgeRounds } : {}),
  };
}

/** True ONLY when the signature active-goal blue border + rotating beam should be on. */
export function isGoalLivePhase(phase: GoalPhase | undefined | null): boolean {
  return phase === "active" || phase === "clarifying";
}

export function goalPhaseLabel(phase: GoalPhase, wrapUpRequested?: boolean): string {
  switch (phase) {
    case "clarifying":
      return "Clarifying goal";
    case "active":
      return wrapUpRequested ? "Wrapping up" : "Active goal";
    case "paused":
      return "Paused goal";
    case "blocked":
      return "Goal blocked";
    case "time_limited":
      return "Time limit reached";
    case "complete":
      return "Goal complete";
  }
}

/** Human-friendly remaining duration matching Go core.FormatGoalRemaining. */
export function formatGoalRemaining(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "0s";
  let sec = Math.floor((ms + 500) / 1000);
  if (sec < 60) return `${sec}s`;
  const days = Math.floor(sec / 86400);
  sec %= 86400;
  const hours = Math.floor(sec / 3600);
  sec %= 3600;
  const mins = Math.floor(sec / 60);
  sec %= 60;
  const parts: string[] = [];
  if (days > 0) parts.push(`${days}d`);
  if (hours > 0) parts.push(`${hours}h`);
  if (mins > 0) parts.push(`${mins}m`);
  if (parts.length === 0 || (days === 0 && hours === 0 && mins < 5 && sec > 0)) {
    parts.push(`${sec}s`);
  }
  return parts.join("");
}

/** Ultra-compact remaining badge for narrow sidebar chips (e.g. "2d", "3h", "42m", "45s"). */
export function formatGoalCompactRemaining(ms: number): string {
  if (!Number.isFinite(ms) || ms <= 0) return "0s";
  const sec = Math.ceil(ms / 1000);
  if (sec < 60) return `${sec}s`;
  const mins = Math.ceil(sec / 60);
  if (mins < 60) return `${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h`;
  return `${Math.floor(hours / 24)}d`;
}

/** Remaining fraction [0..1] of a bounded goal window, or null if unbounded. */
export function goalRemainingFraction(
  deadlineAt: number | undefined,
  totalDurationMs: number | undefined,
  nowMs: number,
): number | null {
  if (!deadlineAt || deadlineAt <= 0 || !totalDurationMs || totalDurationMs <= 0) return null;
  const rem = Math.max(0, deadlineAt - nowMs);
  return Math.max(0, Math.min(1, rem / totalDurationMs));
}

/** True when remaining time drops below 20% of the total budget (or <= 2 minutes remaining). */
export function isGoalDeadlineWarning(
  deadlineAt: number | undefined,
  totalDurationMs: number | undefined,
  nowMs: number,
): boolean {
  if (!deadlineAt || deadlineAt <= 0) return false;
  const rem = Math.max(0, deadlineAt - nowMs);
  if (rem <= 120_000) return true;
  const frac = goalRemainingFraction(deadlineAt, totalDurationMs, nowMs);
  return frac !== null && frac < 0.2;
}

/** Strips any Goal-related XML wrappers so model-facing directives never leak into UI strings. */
export function stripGoalReminderXml(raw: string): string {
  return (raw || "")
    .replace(/<\/?system-reminder>/gi, "")
    .replace(/<\/?goal-updated>/gi, "")
    .replace(/<\/?goal-active>/gi, "")
    .replace(/<goal-judge-feedback\b[^>]*>/gi, "")
    .replace(/<\/goal-judge-feedback>/gi, "")
    .trim();
}

export function isHiddenGoalDelivery(delivery: unknown): boolean {
  if (typeof delivery !== "string") return false;
  return HIDDEN_GOAL_DELIVERIES.has(delivery.trim().toLowerCase());
}

function extractRawText(rawMsg: any): string {
  if (!rawMsg) return "";
  if (typeof rawMsg.content === "string") return rawMsg.content;
  if (Array.isArray(rawMsg.content)) {
    return rawMsg.content
      .map((part: any) => (typeof part?.text === "string" ? part.text : ""))
      .filter(Boolean)
      .join("\n");
  }
  return "";
}

function matchLine(body: string, prefix: string): string | undefined {
  const escaped = prefix.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
  const re = new RegExp(`^${escaped}:\\s*(.+)$`, "im");
  const m = re.exec(body);
  return m?.[1]?.trim() || undefined;
}

function parseJudgeContinue(rawText: string, meta: Record<string, string>): GoalDeliveryEvent {
  // Isolate <goal-judge-feedback> block if a pending milestone reminder was prepended.
  const fbMatch = /<goal-judge-feedback\b([^>]*)>([\s\S]*?)<\/goal-judge-feedback>/i.exec(rawText);
  const attrs = fbMatch?.[1] || "";
  const body = stripGoalReminderXml(fbMatch ? fbMatch[2] || "" : rawText);

  const metaRound = Number(meta.goal_round);
  const attrRoundMatch = /round\s*=\s*"?(\d+)"?/i.exec(attrs);
  const round =
    Number.isFinite(metaRound) && metaRound > 0
      ? Math.floor(metaRound)
      : attrRoundMatch
        ? Math.floor(Number(attrRoundMatch[1]))
        : undefined;

  const objective = matchLine(body, "Objective");
  const verdict = matchLine(body, "Verdict")?.toLowerCase() || "continue";
  const reason = matchLine(body, "Reason");

  const missingItems: string[] = [];
  const lines = body.split(/\r?\n/);
  let inMissing = false;
  let inFeedback = false;
  const feedbackLines: string[] = [];

  for (const rawLine of lines) {
    const line = rawLine.trim();
    if (/^Missing items:\s*$/i.test(line)) {
      inMissing = true;
      inFeedback = false;
      continue;
    }
    if (/^Feedback:\s*/i.test(line)) {
      inMissing = false;
      inFeedback = true;
      const first = line.replace(/^Feedback:\s*/i, "").trim();
      if (first) feedbackLines.push(first);
      continue;
    }
    if (/^Continue working to complete/i.test(line)) {
      inMissing = false;
      inFeedback = false;
      continue;
    }
    if (inMissing) {
      if (line.startsWith("- ")) {
        const item = line.slice(2).trim();
        if (item) missingItems.push(item);
      } else if (line !== "") {
        inMissing = false;
      }
      continue;
    }
    if (inFeedback && line) {
      feedbackLines.push(line);
    }
  }

  const feedback = feedbackLines.join(" ").trim() || undefined;
  const title = round ? `Goal Judge · Round ${round} — Continuing` : "Goal Judge — Continuing";
  const subtitle = reason || missingItems[0] || feedback;

  return {
    kind: "judge_continue",
    title,
    ...(subtitle ? { subtitle } : {}),
    ...(objective ? { objective } : {}),
    ...(round ? { round } : {}),
    verdict,
    ...(reason ? { reason } : {}),
    ...(feedback ? { feedback } : {}),
    ...(missingItems.length > 0 ? { missingItems } : {}),
  };
}

function parseMilestone(rawText: string, meta: Record<string, string>): GoalDeliveryEvent {
  // If multiple reminders were concatenated, inspect the most recent reminder block.
  const blocks = rawText.split(/\[(?:Goal Time Reminder|App Builder Time Check)\s*(?:—|--|-)\s*/i);
  const lastSegment = blocks.length > 1 ? blocks[blocks.length - 1]! : rawText;
  const clean = stripGoalReminderXml(lastSegment);

  const keyFromText = /^([^\]\r\n]+)\]/.exec(clean)?.[1]?.trim();
  const milestoneKey = (meta.goal_milestone || keyFromText || "").trim() || undefined;
  const remMatch = /Remaining(?: time)?:\s*([^(\r\n.]+)/i.exec(clean);
  const remaining = remMatch?.[1]?.trim() || undefined;
  const guidance = matchLine(clean, "Guidance");
  const objective = matchLine(clean, "Objective");

  const keyLower = (milestoneKey || "").toLowerCase();
  let title: string;
  if (keyLower === "final2m" || keyLower.startsWith("app_final_")) {
    title = remaining ? `Final countdown · ${remaining} left` : "Final countdown";
  } else if (keyLower === "app_wrap_up") {
    title = remaining ? `Wrap-up window · ${remaining} left` : "Wrap-up window";
  } else if (keyLower.startsWith("tick_")) {
    title = remaining ? `Time check · ${remaining} left` : "Time check";
  } else if (milestoneKey) {
    title = remaining
      ? `${milestoneKey} time remaining · ${remaining} left`
      : `${milestoneKey} time remaining`;
  } else {
    title = remaining ? `Goal time reminder · ${remaining} left` : "Goal time reminder";
  }

  return {
    kind: "milestone",
    title,
    ...(guidance ? { subtitle: guidance, guidance } : {}),
    ...(objective ? { objective } : {}),
    ...(milestoneKey ? { milestoneKey } : {}),
    ...(remaining ? { remaining } : {}),
  };
}

function parseWrapUp(rawText: string): GoalDeliveryEvent {
  const clean = stripGoalReminderXml(rawText);
  const objective = matchLine(clean, "Objective");
  const deadline = matchLine(clean, "Deadline reached at");
  return {
    kind: "wrap_up",
    title: "Goal deadline reached — final wrap-up",
    subtitle: objective || "Active workers stopped; delivering final status report",
    ...(objective ? { objective } : {}),
    ...(deadline ? { deadline } : {}),
  };
}

function parseBootRecover(rawText: string): GoalDeliveryEvent {
  const clean = stripGoalReminderXml(rawText);
  const objective = matchLine(clean, "Objective");
  const detailMatch = /(The daemon (?:crashed|restarted)[^\r\n]+)/i.exec(clean);
  const detail = detailMatch?.[1]?.trim() || undefined;
  return {
    kind: "boot_recover",
    title: "Goal auto-recovered after daemon restart",
    ...(objective ? { subtitle: objective, objective } : {}),
    ...(detail ? { detail } : {}),
  };
}

function parseUpdated(rawText: string): GoalDeliveryEvent {
  const isMidTurnActivation = /\[(?:Goal Mode|App Builder(?: Timed)? Goal) Active\]/i.test(rawText);
  // Mid-turn activation steer concatenates `<system-reminder>...</system-reminder>\n\n<rawPrompt>`.
  const withoutReminderBlocks = rawText
    .replace(/<system-reminder>[\s\S]*?<\/system-reminder>/gi, "")
    .trim();
  const trailingUserText = stripGoalReminderXml(withoutReminderBlocks) || undefined;

  const clean = stripGoalReminderXml(rawText);
  const objective = matchLine(clean, "Objective");
  const userUpdate = matchLine(clean, "User update text") || trailingUserText;
  const deadline = matchLine(clean, "Deadline");

  const title = isMidTurnActivation ? "Goal activated" : "Goal updated";
  const subtitle = userUpdate || objective || deadline;

  return {
    kind: "updated",
    title,
    ...(subtitle ? { subtitle } : {}),
    ...(objective ? { objective } : {}),
    ...(userUpdate ? { userUpdate } : {}),
    ...(deadline ? { deadline } : {}),
  };
}

function parseResume(rawText: string): GoalDeliveryEvent {
  const clean = stripGoalReminderXml(rawText);
  const objective = matchLine(clean, "Objective");
  const deadline = matchLine(clean, "Deadline");
  return {
    kind: "resume",
    title: "Goal resumed",
    ...(objective ? { subtitle: objective, objective } : {}),
    ...(deadline ? { deadline } : {}),
  };
}

/**
 * Parses a raw daemon transcript message with `meta.goal_delivery` into a
 * structured GoalDeliveryEvent for rendering as a GoalEventPill.
 * Returns null when the delivery is hidden (compaction_reanchor / reminder) or absent.
 */
export function parseGoalDeliveryEvent(rawMsg: any): GoalDeliveryEvent | null {
  const meta = rawMsg?.meta;
  if (!meta || typeof meta !== "object") return null;
  const rawKind = typeof meta.goal_delivery === "string" ? meta.goal_delivery.trim().toLowerCase() : "";
  if (!rawKind || isHiddenGoalDelivery(rawKind)) return null;
  if (!VISIBLE_GOAL_DELIVERIES.has(rawKind as GoalDeliveryKind)) return null;

  const rawText = extractRawText(rawMsg);
  switch (rawKind as GoalDeliveryKind) {
    case "judge_continue":
      return parseJudgeContinue(rawText, meta);
    case "milestone":
      return parseMilestone(rawText, meta);
    case "wrap_up":
      return parseWrapUp(rawText);
    case "boot_recover":
      return parseBootRecover(rawText);
    case "updated":
      return parseUpdated(rawText);
    case "resume":
      return parseResume(rawText);
  }
}

// ---- Start Goal modal helpers (exact parity with Go core.ParseGoalCommand) ----

export const GOAL_TIME_PRESETS = [
  { id: "none", label: "No limit", mono: false },
  { id: "30m", label: "30m", mono: true },
  { id: "1h", label: "1h", mono: true },
  { id: "2h", label: "2h", mono: true },
  { id: "4h", label: "4h", mono: true },
  { id: "custom", label: "Custom", mono: false },
] as const;

export type GoalTimePresetId = (typeof GOAL_TIME_PRESETS)[number]["id"];

export const APP_GOAL_TIME_PRESETS = ["quick", "15m", "30m", "1h", "custom"] as const;

export type AppGoalTimePresetId = (typeof APP_GOAL_TIME_PRESETS)[number];

export function appGoalPresetLabel(preset: AppGoalTimePresetId): string {
  switch (preset) {
    case "quick":
      return "Quick";
    case "custom":
      return "Custom";
    default:
      return preset;
  }
}

export function appGoalPresetHint(preset: AppGoalTimePresetId): string {
  switch (preset) {
    case "quick":
      return "Fast direct build without a time budget.";
    case "15m":
      return "Plans requirements first and uses the full 15 min to build, test, and polish.";
    case "30m":
      return "Deep multi-pass build — uses the full 30 min for complex apps and thorough polish.";
    case "1h":
    case "custom":
      return "Plans requirements first and uses the full allocated time to build and refine.";
  }
}

export type GoalTimeValidation =
  | {
      ok: true;
      kind: "duration" | "datetime";
      normalized: string;
      durationMs: number;
      deadlineAt?: number;
    }
  | { ok: false; error: string };

const GOAL_DURATION_TOKEN_RE = /^(?:\d+(?:\.\d+)?[dhms])+$/i;
const GOAL_DURATION_PART_RE = /(\d+(?:\.\d+)?)([dhms])/gi;
const GOAL_DATE_ONLY_RE = /^\d{4}-\d{2}-\d{2}$/;
const GOAL_TIME_ONLY_RE = /^\d{2}:\d{2}(?::\d{2})?(?:Z|[+-]\d{2}:?\d{2})?$/;
const GOAL_DATETIME_RE =
  /^(\d{4})-(\d{2})-(\d{2})([T ])(\d{2}):(\d{2})(?::(\d{2})(?:\.(\d{1,9}))?)?(Z|([+-])(\d{2}):(\d{2}))?$/;
const GOAL_MAX_DURATION_SEC = 365 * 86400;

function daysInUtcMonth(year: number, month: number): number {
  return new Date(Date.UTC(year, month, 0)).getUTCDate();
}

/**
 * Validates a Goal time limit string with 100% parity against Go's
 * `core.ParseGoalDuration` and `core.ParseGoalTimeSpec`:
 *  - Relative durations: `30s`, `45m`, `1h`, `1h30m`, `2d`, `1d12h`, `1.5h`
 *    (unique d/h/m/s units, > 0, <= 365d).
 *  - Absolute future date-time: `2026-12-19T18:00Z`, `2026-12-19 18:00`, etc.
 */
export function validateGoalTimeSpec(raw: string, nowMs = Date.now()): GoalTimeValidation {
  const s = (raw || "").trim();
  if (!s) {
    return { ok: false, error: "Enter a duration (e.g. 45m, 1h30m, 2d)" };
  }

  if (GOAL_DURATION_TOKEN_RE.test(s)) {
    const seen = new Set<string>();
    let totalSec = 0;
    GOAL_DURATION_PART_RE.lastIndex = 0;
    let m: RegExpExecArray | null;
    while ((m = GOAL_DURATION_PART_RE.exec(s)) !== null) {
      const val = Number(m[1]);
      if (!Number.isFinite(val) || val < 0) {
        return { ok: false, error: "Invalid duration (examples: 45m, 1h30m, 2d)" };
      }
      const unit = m[2]!.toLowerCase();
      if (seen.has(unit)) {
        return { ok: false, error: `Duplicate unit "${unit}" in duration` };
      }
      seen.add(unit);
      switch (unit) {
        case "d":
          totalSec += val * 86400;
          break;
        case "h":
          totalSec += val * 3600;
          break;
        case "m":
          totalSec += val * 60;
          break;
        case "s":
          totalSec += val;
          break;
      }
    }
    if (totalSec <= 0) {
      return { ok: false, error: "Duration must be greater than zero" };
    }
    if (totalSec > GOAL_MAX_DURATION_SEC) {
      return { ok: false, error: "Duration exceeds the 365d maximum" };
    }
    const durationMs = Math.round(totalSec * 1000);
    if (durationMs <= 0) {
      return { ok: false, error: "Duration must be greater than zero" };
    }
    return {
      ok: true,
      kind: "duration",
      normalized: s.toLowerCase(),
      durationMs,
    };
  }

  const dt = GOAL_DATETIME_RE.exec(s);
  if (dt) {
    const year = Number(dt[1]);
    const month = Number(dt[2]);
    const day = Number(dt[3]);
    const sep = dt[4]!;
    const hour = Number(dt[5]);
    const minute = Number(dt[6]);
    const second = dt[7] ? Number(dt[7]) : 0;
    const frac = dt[8];
    const tz = dt[9];
    const tzSign = dt[10];
    const tzHour = dt[11] ? Number(dt[11]) : 0;
    const tzMin = dt[12] ? Number(dt[12]) : 0;

    // Go only accepts fractional seconds in RFC3339Nano (T separator + timezone).
    const fracAllowed = !frac || (sep === "T" && Boolean(tz));
    const dateValid =
      fracAllowed &&
      month >= 1 &&
      month <= 12 &&
      day >= 1 &&
      day <= daysInUtcMonth(year, month) &&
      hour <= 23 &&
      minute <= 59 &&
      second <= 59 &&
      tzHour <= 23 &&
      tzMin <= 59;

    if (dateValid) {
      const fracMs = frac ? Math.round(Number(`0.${frac}`) * 1000) : 0;
      let deadlineAt: number;
      if (tz) {
        let utcMs = Date.UTC(year, month - 1, day, hour, minute, second, fracMs);
        if (tz !== "Z") {
          const offsetMs = (tzHour * 60 + tzMin) * 60_000;
          utcMs = tzSign === "+" ? utcMs - offsetMs : utcMs + offsetMs;
        }
        deadlineAt = utcMs;
      } else {
        deadlineAt = new Date(year, month - 1, day, hour, minute, second, 0).getTime();
      }
      const durationMs = deadlineAt - nowMs;
      if (!Number.isFinite(durationMs) || durationMs <= 0) {
        return { ok: false, error: "Deadline must be in the future" };
      }
      return {
        ok: true,
        kind: "datetime",
        normalized: s,
        durationMs,
        deadlineAt,
      };
    }
  }

  return {
    ok: false,
    error: "Invalid time limit (examples: 45m, 1h30m, 2d)",
  };
}

function peelGoalToken(raw: string): [token: string, tail: string] {
  const s = raw.replace(/^[ \t\r\n]+/, "");
  if (!s) return ["", ""];
  if (s[0] === '"' || s[0] === "'") {
    const q = s[0];
    const end = s.indexOf(q, 1);
    if (end >= 1) {
      return [s.slice(1, end), s.slice(end + 1).replace(/^[ \t]+/, "")];
    }
  }
  const idx = s.search(/[ \t\r\n]/);
  if (idx < 0) return [s, ""];
  return [s.slice(0, idx), s.slice(idx).replace(/^[ \t]+/, "")];
}

function looksLikeLeadingGoalTimeToken(tok: string): boolean {
  if (!tok) return false;
  if (GOAL_DURATION_TOKEN_RE.test(tok)) return true;
  if (
    tok.length >= 16 &&
    tok[4] === "-" &&
    tok[7] === "-" &&
    (tok[10] === "T" || tok[10] === "t")
  ) {
    return true;
  }
  return false;
}

function objectiveNeedsExplicitNoTime(objective: string): boolean {
  const trimmed = objective.trim();
  if (!trimmed) return false;
  const fields = trimmed.split(/\s+/);
  if (fields.length === 1 && /^(?:pause|resume|clear|status)$/i.test(fields[0]!)) {
    return true;
  }
  const [firstTok, afterFirst] = peelGoalToken(trimmed);
  const firstLower = firstTok.toLowerCase();
  if (
    firstLower === "--time" ||
    firstLower === "--until-time" ||
    firstLower.startsWith("--time=") ||
    firstLower.startsWith("--until-time=")
  ) {
    return true;
  }
  if (GOAL_DATE_ONLY_RE.test(firstTok)) {
    const [maybeTime] = peelGoalToken(afterFirst);
    if (GOAL_TIME_ONLY_RE.test(maybeTime)) {
      return true;
    }
  }
  return looksLikeLeadingGoalTimeToken(firstTok);
}

/**
 * Constructs a `/goal ...` slash command from modal inputs, safely escaping
 * objectives whose leading token would otherwise be parsed as a duration,
 * date-time, flag, or control subcommand by Go's `core.ParseGoalCommand`.
 */
export function buildGoalSlashCommand(opts: {
  objective: string;
  timeSpec?: string;
  clearExistingDeadline?: boolean;
}): string {
  const objective = (opts.objective || "").trim();
  if (!objective) return "";
  const rawSpec = (opts.timeSpec || "").trim();
  if (rawSpec) {
    const formattedSpec = GOAL_DURATION_TOKEN_RE.test(rawSpec)
      ? rawSpec.toLowerCase()
      : rawSpec;
    return `/goal ${formattedSpec} ${objective}`;
  }
  if (opts.clearExistingDeadline || objectiveNeedsExplicitNoTime(objective)) {
    return `/goal --time none ${objective}`;
  }
  return `/goal ${objective}`;
}

/** True when GoalBar currently holds a live goal (active, clarifying, paused, or blocked). */
export function hasLiveGoalInBar(phase: GoalPhase | null | undefined): boolean {
  return (
    phase === "clarifying" ||
    phase === "active" ||
    phase === "paused" ||
    phase === "blocked"
  );
}

/**
 * Visibility predicate for the "Set goal" action inside the composer `+` menu:
 * available only in root agentic sessions (never Talk mode or child/subagent/
 * swarm-worker views) and only when no live goal is already shown in GoalBar.
 */
export function canShowSetGoalAction(opts: {
  mode: string | undefined;
  isChildSession: boolean;
  draftMode?: boolean;
  goalPhase?: GoalPhase | null;
}): boolean {
  if (opts.isChildSession) return false;
  if ((opts.mode || "").trim().toLowerCase() === "talk") return false;
  if (!opts.draftMode && hasLiveGoalInBar(opts.goalPhase)) return false;
  return true;
}
