import type { SubagentInfo, SubagentStatus, SubagentStep, SubagentWorkspaceMode } from "../types";

export interface ModelCatalogRef {
  id: string;
  name?: string;
  upstreamModel?: string;
}

const MODEL_WORD_CAPS: Record<string, string> = {
  claude: "Claude",
  opus: "Opus",
  sonnet: "Sonnet",
  haiku: "Haiku",
  gemini: "Gemini",
  pro: "Pro",
  flash: "Flash",
  lite: "Lite",
  ultra: "Ultra",
  mini: "Mini",
  nano: "Nano",
  turbo: "Turbo",
  preview: "Preview",
  thinking: "Thinking",
  codex: "Codex",
  gpt: "GPT",
  deepseek: "DeepSeek",
  qwen: "Qwen",
  llama: "Llama",
  mistral: "Mistral",
  grok: "Grok",
};

/**
 * Formats a model ID consistently into a clean human-readable display name across
 * Subagent cards, Subagent Inspector, and Swarm Worker Inspector.
 */
export function formatModelDisplayName(
  model?: string,
  displayName?: string,
  catalog?: readonly ModelCatalogRef[],
): string {
  if (displayName && displayName.trim()) return displayName.trim();
  const raw = (model || "").trim();
  if (!raw) return "";
  const tail = raw.split("/").pop() || raw;
  const rawLower = raw.toLowerCase();
  const tailLower = tail.toLowerCase();
  if (catalog && catalog.length > 0) {
    const match = catalog.find((m) => {
      const mId = (m.id || "").trim().toLowerCase();
      const mUp = (m.upstreamModel || "").trim().toLowerCase();
      const mTail = mId.split("/").pop() || mId;
      return mId === rawLower || mUp === rawLower || mTail === tailLower || mUp === tailLower;
    });
    if (match?.name?.trim()) return match.name.trim();
  }
  if (/\s/.test(tail)) return tail;
  const gptMatch = /^gpt-([0-9][a-z0-9.]*)(?:-(.+))?$/i.exec(tail);
  if (gptMatch) {
    const rest = gptMatch[2]
      ? " " +
        gptMatch[2]
          .split("-")
          .filter(Boolean)
          .map((p) => MODEL_WORD_CAPS[p.toLowerCase()] ?? p)
          .join(" ")
      : "";
    return `GPT-${gptMatch[1]}${rest}`;
  }
  const parts = tail.split("-").filter(Boolean);
  if (parts.length >= 2 && MODEL_WORD_CAPS[parts[0]!.toLowerCase()]) {
    const out: string[] = [];
    for (let i = 0; i < parts.length; i++) {
      const cur = parts[i]!;
      const next = parts[i + 1];
      if (/^\d{1,2}$/.test(cur) && next && /^\d{1,2}$/.test(next)) {
        out.push(`${cur}.${next}`);
        i++;
        continue;
      }
      if (i === parts.length - 1 && /^\d{8}$/.test(cur) && out.length >= 2) {
        continue;
      }
      out.push(MODEL_WORD_CAPS[cur.toLowerCase()] ?? cur);
    }
    return out.join(" ");
  }
  return tail;
}

export const SUBAGENT_TOOL_NAMES = [
  "invoke_subagent",
  "send_message",
  "await_subagents",
  "manage_subagents",
] as const;

export type SubagentToolName = (typeof SUBAGENT_TOOL_NAMES)[number];

const SUBAGENT_TOOL_SET: ReadonlySet<string> = new Set<string>(SUBAGENT_TOOL_NAMES);

export function isSubagentToolName(name?: string): name is SubagentToolName {
  return Boolean(name && SUBAGENT_TOOL_SET.has(name));
}

function asRecord(value: unknown): Record<string, unknown> | null {
  if (!value || typeof value !== "object" || Array.isArray(value)) return null;
  return value as Record<string, unknown>;
}

function tryParseJsonRecord(text?: string): Record<string, unknown> | null {
  const trimmed = (text || "").trim();
  if (!trimmed || (!trimmed.startsWith("{") && !trimmed.startsWith("["))) return null;
  try {
    const parsed = JSON.parse(trimmed);
    return asRecord(parsed);
  } catch {
    return null;
  }
}

function pickString(...values: unknown[]): string {
  for (const v of values) {
    if (typeof v === "string" && v.trim()) return v.trim();
  }
  return "";
}

function normalizeStatus(raw: unknown): SubagentStatus | undefined {
  const s = String(raw ?? "").trim().toLowerCase();
  if (s === "running" || s === "working" || s === "active" || s === "started" || s === "spawned") return "running";
  if (s === "waiting" || s === "idle" || s === "paused") return "waiting";
  if (s === "done" || s === "completed" || s === "succeeded" || s === "finished") return "done";
  if (s === "error" || s === "failed") return "error";
  if (s === "cancelled" || s === "canceled" || s === "killed" || s === "stopped") return "cancelled";
  return undefined;
}

function normalizeWorkspaceMode(raw: unknown): SubagentWorkspaceMode | undefined {
  const s = String(raw ?? "").trim().toLowerCase();
  if (s === "inherit" || s === "share" || s === "branch") return s;
  return undefined;
}

export function workspaceBadgeMeta(
  mode?: SubagentWorkspaceMode,
): { label: string; icon: string; tipPrefix: string } | null {
  if (mode === "share") {
    return { label: "worktree", icon: "iconoven:folder-stack", tipPrefix: "Isolated git worktree" };
  }
  if (mode === "branch") {
    return { label: "clone", icon: "iconoven:git-branch", tipPrefix: "Isolated git clone" };
  }
  return null;
}

export function subagentStatusMeta(status: SubagentStatus): {
  label: string;
  icon: string;
  toneClass: string;
} {
  switch (status) {
    case "running":
      return { label: "Running", icon: "iconoven:git-fork", toneClass: "text-accent" };
    case "waiting":
      return { label: "Waiting", icon: "iconoven:clock", toneClass: "text-warning" };
    case "done":
      return { label: "Completed", icon: "iconoven:check-circle", toneClass: "text-success" };
    case "error":
      return { label: "Failed", icon: "iconoven:x-circle", toneClass: "text-danger" };
    case "cancelled":
      return { label: "Canceled", icon: "iconoven:empty-set", toneClass: "text-fg-muted" };
  }
}

/** Extracts the target child sessionId from toolDetails, call args, or result JSON/text. */
export function extractSubagentSessionId(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
): string {
  const d = asRecord(details);
  const a = asRecord(args);
  const dSub = asRecord(d?.subagent);
  const direct = pickString(
    d?.childSessionId,
    d?.child_session_id,
    d?.sessionId,
    d?.session_id,
    dSub?.sessionId,
    dSub?.session_id,
    a?.sessionId,
    a?.session_id,
    a?.childSessionId,
    a?.child_session_id,
  );
  if (direct) return direct;
  const parsed = tryParseJsonRecord(rawOutput);
  if (parsed) {
    const pSub = asRecord(parsed.subagent);
    const fromJson = pickString(
      parsed.childSessionId,
      parsed.child_session_id,
      parsed.sessionId,
      parsed.session_id,
      pSub?.sessionId,
      pSub?.session_id,
    );
    if (fromJson) return fromJson;
  }
  const match = (rawOutput || "").match(/\bsession[_-]?id\s*[:=]\s*["']?([a-zA-Z0-9_-]{4,})["']?/i);
  return match?.[1] ?? "";
}

export interface InvokeSubagentView {
  sessionId: string;
  role: string;
  agent: string;
  model?: string;
  prompt: string;
  workspaceMode?: SubagentWorkspaceMode;
  workspacePath?: string;
  status: SubagentStatus;
  currentTool?: string;
  recentSteps: SubagentStep[];
  startedAt?: number;
  finishedAt?: number;
  summary?: string;
  error?: string;
  depth?: number;
  hasPendingApproval: boolean;
  isContinuation: boolean;
  forked: boolean;
}

export function parseInvokeSubagentView(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
  live?: SubagentInfo,
  hasResult = false,
  isError = false,
): InvokeSubagentView {
  const a = asRecord(args);
  const d = asRecord(details);
  const env = asRecord(d?.env);
  const parsed = tryParseJsonRecord(rawOutput);
  const sessionId = live?.sessionId || extractSubagentSessionId(args, rawOutput, details);
  const isContinuation = Boolean(pickString(a?.sessionId, a?.session_id));
  const forked = Boolean(
    a?.fork === true ||
      d?.forked === true ||
      d?.fork === true ||
      env?.forked === "true" ||
      env?.fork === "true" ||
      parsed?.forked === true ||
      parsed?.fork === true,
  );
  const agent = live?.agent || pickString(d?.agent, parsed?.agent, a?.agent, "general");
  const role = live?.role || pickString(d?.role, parsed?.role, a?.role, agent, "Subagent");
  const model = live?.model || pickString(d?.model, parsed?.model, a?.model) || undefined;
  const prompt = pickString(a?.prompt, a?.task, a?.message);
  const workspaceMode =
    live?.workspaceMode ??
    normalizeWorkspaceMode(d?.workspaceMode ?? d?.workspace_mode ?? parsed?.workspaceMode ?? parsed?.workspace_mode ?? a?.workspace);
  const workspacePath =
    live?.workspacePath ||
    pickString(d?.workspacePath, d?.workspace_path, parsed?.workspacePath, parsed?.workspace_path) ||
    undefined;

  const fallbackStatus: SubagentStatus = isError
    ? "error"
    : normalizeStatus(d?.status ?? parsed?.status) ?? (hasResult ? "running" : "running");
  const status: SubagentStatus = live?.status ?? fallbackStatus;
  const recentSteps = (live?.recentSteps ?? []).slice(-3);
  const summary =
    live?.summary ||
    pickString(d?.summary, parsed?.summary) ||
    (!isError && status === "done" && rawOutput && !parsed ? rawOutput.trim() : undefined);
  const error =
    live?.error ||
    pickString(d?.error, parsed?.error) ||
    (isError && rawOutput ? rawOutput.trim() : undefined);

  return {
    sessionId,
    role,
    agent,
    model,
    prompt,
    workspaceMode,
    workspacePath,
    status,
    currentTool: live?.currentTool,
    recentSteps,
    startedAt: live?.startedAt,
    finishedAt: live?.finishedAt,
    summary,
    error,
    depth: live?.depth,
    hasPendingApproval: Boolean(live?.hasPendingApproval),
    isContinuation,
    forked,
  };
}

export interface SendMessageView {
  sessionId: string;
  role: string;
  agent?: string;
  message: string;
  status?: SubagentStatus;
  ackText: string;
  error?: string;
}

export function parseSendMessageView(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
  live?: SubagentInfo,
  isError = false,
): SendMessageView {
  const a = asRecord(args);
  const d = asRecord(details);
  const parsed = tryParseJsonRecord(rawOutput);
  const sessionId = live?.sessionId || extractSubagentSessionId(args, rawOutput, details);
  const role = live?.role || pickString(d?.role, parsed?.role, sessionId, "Subagent");
  const message = pickString(a?.message, a?.prompt, a?.text);
  const ackText = pickString(d?.summary, parsed?.summary, !isError && !parsed ? rawOutput : "");
  const error = isError ? pickString(d?.error, parsed?.error, rawOutput, "Failed to deliver message.") : undefined;
  return {
    sessionId,
    role,
    agent: live?.agent,
    message,
    status: live?.status ?? normalizeStatus(d?.status ?? parsed?.status),
    ackText,
    error,
  };
}

export interface AwaitSubagentsView {
  sessionIds: string[];
  waitFor: "any" | "all";
  timeoutSeconds?: number;
  summary: string;
  error?: string;
  matched: SubagentInfo[];
}

export function parseAwaitSubagentsView(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
  allSubagents: readonly SubagentInfo[] = [],
  isError = false,
): AwaitSubagentsView {
  const a = asRecord(args);
  const d = asRecord(details);
  const parsed = tryParseJsonRecord(rawOutput);
  const rawIds = Array.isArray(a?.sessionIds)
    ? a.sessionIds
    : Array.isArray(a?.session_ids)
      ? a.session_ids
      : Array.isArray(d?.sessionIds)
        ? d.sessionIds
        : [];
  const sessionIds = rawIds.map((v) => String(v || "").trim()).filter(Boolean);
  const rawWait = String(a?.waitFor ?? a?.wait_for ?? d?.waitFor ?? "all").trim().toLowerCase();
  const waitFor: "any" | "all" = rawWait === "any" ? "any" : "all";
  const rawTimeout = Number(a?.timeoutSeconds ?? a?.timeout_seconds ?? 0);
  const timeoutSeconds = Number.isFinite(rawTimeout) && rawTimeout > 0 ? Math.round(rawTimeout) : undefined;
  const matched =
    sessionIds.length > 0
      ? allSubagents.filter((s) => sessionIds.includes(s.sessionId))
      : [...allSubagents];
  const summary = pickString(d?.summary, parsed?.summary, !isError ? rawOutput : "");
  const error = isError ? pickString(d?.error, parsed?.error, rawOutput, "Failed while awaiting subagents.") : undefined;
  return { sessionIds, waitFor, timeoutSeconds, summary, error, matched };
}

export interface ManageSubagentsView {
  action: string;
  sessionIds: string[];
  summary: string;
  error?: string;
  matched: SubagentInfo[];
}

export function parseManageSubagentsView(
  args: unknown,
  rawOutput?: string,
  details?: unknown,
  allSubagents: readonly SubagentInfo[] = [],
  isError = false,
): ManageSubagentsView {
  const a = asRecord(args);
  const d = asRecord(details);
  const parsed = tryParseJsonRecord(rawOutput);
  const action = pickString(a?.action, d?.action, parsed?.action, "status").toLowerCase();
  const rawIds = Array.isArray(a?.sessionIds)
    ? a.sessionIds
    : Array.isArray(a?.session_ids)
      ? a.session_ids
      : [];
  const sessionIds = rawIds.map((v) => String(v || "").trim()).filter(Boolean);
  for (const single of [a?.sessionId, a?.session_id]) {
    const trimmed = String(single || "").trim();
    if (trimmed && !sessionIds.includes(trimmed)) {
      sessionIds.push(trimmed);
    }
  }
  if (sessionIds.length === 0 && Array.isArray(d?.subagents)) {
    for (const item of d.subagents) {
      const rec = asRecord(item);
      const id = pickString(rec?.sessionId, rec?.session_id);
      if (id && !sessionIds.includes(id)) {
        sessionIds.push(id);
      }
    }
  }
  const matched =
    sessionIds.length > 0
      ? allSubagents.filter((s) => sessionIds.includes(s.sessionId))
      : [...allSubagents];
  const summary = pickString(d?.summary, parsed?.summary, !isError ? rawOutput : "");
  const error = isError ? pickString(d?.error, parsed?.error, rawOutput, "Subagent management failed.") : undefined;
  return { action, sessionIds, summary, error, matched };
}
