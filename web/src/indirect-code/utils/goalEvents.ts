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
  // If multiple reminders were concatenated, inspect the most recent [Goal Time Reminder — ...] block.
  const blocks = rawText.split(/\[Goal Time Reminder\s*(?:—|--|-)\s*/i);
  const lastSegment = blocks.length > 1 ? blocks[blocks.length - 1]! : rawText;
  const clean = stripGoalReminderXml(lastSegment);

  const keyFromText = /^([^\]\r\n]+)\]/.exec(clean)?.[1]?.trim();
  const milestoneKey = (meta.goal_milestone || keyFromText || "").trim() || undefined;
  const remMatch = /Remaining time:\s*([^(\r\n.]+)/i.exec(clean);
  const remaining = remMatch?.[1]?.trim() || undefined;
  const guidance = matchLine(clean, "Guidance");
  const objective = matchLine(clean, "Objective");

  let title: string;
  if (milestoneKey === "final2m") {
    title = remaining ? `Final countdown · ${remaining} left` : "Final 2 minutes remaining";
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
  const isMidTurnActivation = /\[Goal Mode Active\]/i.test(rawText);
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
