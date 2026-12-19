/**
 * Pure, framework-free parser for the root-only `goal` tool
 * (`indirect-code-daemon/packages/agent/tools/goal.go` & `cmd/daemon/goal_driver.go`).
 *
 * Supports live `toolDetails` payloads and WAL-reloaded `<tool_result op="...">JSON</tool_result>`
 * strings uniformly so `ToolGoalBody` and `toolSummary` never dump raw JSON.
 */

export type GoalToolOp = "get" | "progress" | "complete" | "blocked" | "unknown";

export interface GoalToolJudgeSnapshot {
  round: number;
  verdict: string;
  reason: string;
  feedback?: string;
  missingItems: string[];
}

export interface GoalToolView {
  op: GoalToolOp;
  rawOp: string;
  phase?: string;
  objective?: string;
  completionCriteria: string[];
  notes?: string;
  progressNotes: string[];
  progressCount?: number;
  note?: string;
  summary?: string;
  reason?: string;
  needsHuman: boolean;
  blockRejected: boolean;
  attempt?: number;
  judgeRounds?: number;
  maxJudgeRounds?: number;
  deadlineAt?: string;
  remaining?: string;
  latestJudge?: GoalToolJudgeSnapshot;
  message?: string;
  error?: string;
}

function asRecord(v: unknown): Record<string, unknown> | null {
  if (!v || typeof v !== "object" || Array.isArray(v)) return null;
  return v as Record<string, unknown>;
}

function tryParseJsonRecord(raw?: string): Record<string, unknown> | null {
  const t = (raw || "").trim();
  if (!t || !t.startsWith("{")) return null;
  try {
    return asRecord(JSON.parse(t));
  } catch {
    return null;
  }
}

function pickStr(...vals: unknown[]): string | undefined {
  for (const v of vals) {
    if (typeof v === "string" && v.trim()) return v.trim();
  }
  return undefined;
}

function pickNonNegInt(...vals: unknown[]): number | undefined {
  for (const v of vals) {
    if (v === null || v === undefined || v === "") continue;
    const n = typeof v === "number" ? v : Number(v);
    if (Number.isFinite(n) && n >= 0) return Math.trunc(n);
  }
  return undefined;
}

function pickStrList(...vals: unknown[]): string[] {
  for (const v of vals) {
    if (Array.isArray(v)) {
      return v.map((x) => String(x ?? "").trim()).filter(Boolean);
    }
  }
  return [];
}

function normalizeOp(raw?: string): GoalToolOp {
  const s = (raw || "").trim().toLowerCase();
  if (s === "get" || s === "progress" || s === "complete" || s === "blocked") {
    return s;
  }
  return "unknown";
}

function parseLatestJudge(raw: unknown): GoalToolJudgeSnapshot | undefined {
  const rec = asRecord(raw);
  if (!rec) return undefined;
  const verdict = pickStr(rec.verdict) || "";
  const reason = pickStr(rec.reason) || "";
  const feedback = pickStr(rec.feedback);
  const missingItems = pickStrList(rec.missing_items, rec.missingItems);
  const round = pickNonNegInt(rec.round) ?? 0;
  if (!verdict && !reason && !feedback && missingItems.length === 0) return undefined;
  return {
    round,
    verdict,
    reason,
    ...(feedback ? { feedback } : {}),
    missingItems,
  };
}

export function formatGoalPhaseLabel(phase?: string): string {
  const p = (phase || "").trim().toLowerCase();
  switch (p) {
    case "clarifying":
      return "Clarifying";
    case "active":
      return "Active";
    case "paused":
      return "Paused";
    case "blocked":
      return "Blocked";
    case "time_limited":
      return "Time limit reached";
    case "complete":
      return "Complete";
    default:
      return p ? p.replace(/_/g, " ") : "";
  }
}

export function parseGoalToolView(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
  isError = false,
): GoalToolView {
  const a = asRecord(args);
  const d = asRecord(details);
  const env = asRecord(d?.env);
  const parsed = tryParseJsonRecord(rawOutput);

  const rawOp = pickStr(d?.op, parsed?.op, env?.op, a?.op) || "";
  const op = normalizeOp(rawOp);

  const phase = pickStr(d?.phase, parsed?.phase, env?.phase);
  const objective = pickStr(d?.objective, parsed?.objective);
  const completionCriteria = pickStrList(
    d?.completion_criteria,
    d?.completionCriteria,
    parsed?.completion_criteria,
    parsed?.completionCriteria,
  );
  const notes = pickStr(d?.notes, parsed?.notes);
  const progressNotes = pickStrList(
    d?.progress_notes,
    d?.progressNotes,
    parsed?.progress_notes,
    parsed?.progressNotes,
  );
  const progressCount = pickNonNegInt(
    d?.progress_count,
    d?.progressCount,
    parsed?.progress_count,
    parsed?.progressCount,
  );
  const note = pickStr(a?.note, d?.note, parsed?.note);
  const summary = pickStr(a?.summary, d?.summary, parsed?.summary);
  const reason = pickStr(a?.reason, d?.reason, parsed?.reason);
  const needsHuman = Boolean(
    d?.needs_human === true ||
      d?.needsHuman === true ||
      parsed?.needs_human === true ||
      parsed?.needsHuman === true ||
      a?.needs_human === true ||
      a?.needsHuman === true,
  );
  const blockRejected = Boolean(
    d?.block_rejected === true ||
      d?.blockRejected === true ||
      parsed?.block_rejected === true ||
      parsed?.blockRejected === true,
  );
  const attempt = pickNonNegInt(d?.attempt, parsed?.attempt);
  const judgeRounds = pickNonNegInt(d?.judge_rounds, d?.judgeRounds, parsed?.judge_rounds, parsed?.judgeRounds);
  const maxJudgeRounds = pickNonNegInt(
    d?.max_judge_rounds,
    d?.maxJudgeRounds,
    parsed?.max_judge_rounds,
    parsed?.maxJudgeRounds,
  );
  const deadlineAt = pickStr(d?.deadline_at, d?.deadlineAt, parsed?.deadline_at, parsed?.deadlineAt);
  const remaining = pickStr(d?.remaining, parsed?.remaining);
  const latestJudge = parseLatestJudge(d?.latest_judge ?? d?.latestJudge ?? parsed?.latest_judge ?? parsed?.latestJudge);
  const message = pickStr(d?.message, parsed?.message);

  // Error handling: `block_rejected` carries structured JSON (rendered as a
  // structured rejected-blocker card, never a raw JSON dump). Plain tool errors
  // (e.g. forbidden op or boundary refusal) surface cleanly in `error`.
  const error =
    isError && !blockRejected
      ? pickStr(
          parsed?.error,
          parsed?.message,
          !parsed ? rawOutput : undefined,
          d?.error,
          env?.error,
          "Goal operation failed.",
        )
      : undefined;

  return {
    op,
    rawOp,
    ...(phase ? { phase } : {}),
    ...(objective ? { objective } : {}),
    completionCriteria,
    ...(notes ? { notes } : {}),
    progressNotes,
    ...(progressCount !== undefined ? { progressCount } : {}),
    ...(note ? { note } : {}),
    ...(summary ? { summary } : {}),
    ...(reason ? { reason } : {}),
    needsHuman,
    blockRejected,
    ...(attempt !== undefined ? { attempt } : {}),
    ...(judgeRounds !== undefined ? { judgeRounds } : {}),
    ...(maxJudgeRounds !== undefined ? { maxJudgeRounds } : {}),
    ...(deadlineAt ? { deadlineAt } : {}),
    ...(remaining ? { remaining } : {}),
    ...(latestJudge ? { latestJudge } : {}),
    ...(message ? { message } : {}),
    ...(error ? { error } : {}),
  };
}
