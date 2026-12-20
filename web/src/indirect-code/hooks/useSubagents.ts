import { createSignal, getOwner, onCleanup } from "solid-js";
import type { DaemonCommand, ToolApprovalRequestEvent } from "../daemon-protocol";
import type {
  ApprovalDecision,
  ApprovalRuleScope,
  PendingApproval,
  SubagentInfo,
  SubagentStatus,
  SubagentStep,
  SubagentWorkspaceMode,
} from "../types";
import { normalizePendingApproval } from "./useTranscript";

const VALID_STATUSES: ReadonlySet<SubagentStatus> = new Set([
  "running",
  "waiting",
  "done",
  "error",
  "cancelled",
]);

const VALID_WORKSPACES: ReadonlySet<SubagentWorkspaceMode> = new Set([
  "inherit",
  "share",
  "branch",
]);

export function isSubagentActive(status: SubagentStatus | string | undefined): boolean {
  return status === "running" || status === "waiting";
}

function normalizeSubagentSteps(raw: unknown): SubagentStep[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const out: SubagentStep[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const r = item as Record<string, unknown>;
    const tool = typeof r.tool === "string" ? r.tool.trim() : "";
    const summary = typeof r.summary === "string" ? r.summary.trim() : "";
    if (!tool && !summary) continue;
    const st = String(r.status ?? "").trim().toLowerCase();
    const status: SubagentStep["status"] =
      st === "done" || st === "error" || st === "running" ? st : "done";
    out.push({ tool: tool || "tool", summary, status });
  }
  return out;
}

/** Normalizes a daemon SubagentInfo wire object (camelCase or snake_case). */
export function normalizeSubagentInfo(
  raw: unknown,
  fallbackParentId = "",
): SubagentInfo | null {
  if (!raw || typeof raw !== "object") return null;
  const r = raw as Record<string, unknown>;
  const sessionId = String(r.sessionId ?? r.session_id ?? "").trim();
  if (!sessionId) return null;
  const parentSessionId = String(
    r.parentSessionId ?? r.parent_session_id ?? fallbackParentId ?? "",
  ).trim();
  const rootSessionId = String(
    r.rootSessionId ?? r.root_session_id ?? parentSessionId ?? fallbackParentId ?? "",
  ).trim();
  const role = String(r.role ?? r.agentName ?? r.agent_name ?? "").trim();
  const agent = String(r.agent ?? r.agentRole ?? r.agent_role ?? r.agentProfile ?? r.agent_profile ?? "general").trim();
  const rawModel = String(r.model ?? "").trim();
  const rawWsMode = String(r.workspaceMode ?? r.workspace_mode ?? "").trim().toLowerCase();
  const workspaceMode: SubagentWorkspaceMode | undefined = VALID_WORKSPACES.has(
    rawWsMode as SubagentWorkspaceMode,
  )
    ? (rawWsMode as SubagentWorkspaceMode)
    : undefined;
  const rawWsPath = String(r.workspacePath ?? r.workspace_path ?? "").trim();
  const rawStatus = String(r.status ?? "").trim().toLowerCase();
  const rawFinishedAt = Number(r.finishedAt ?? r.finished_at ?? 0);
  const finishedAt = Number.isFinite(rawFinishedAt) && rawFinishedAt > 0 ? rawFinishedAt : undefined;
  const status: SubagentStatus = VALID_STATUSES.has(rawStatus as SubagentStatus)
    ? (rawStatus as SubagentStatus)
    : finishedAt
      ? "done"
      : "running";
  const currentTool = String(r.currentTool ?? r.current_tool ?? "").trim() || undefined;
  const recentSteps = normalizeSubagentSteps(r.recentSteps ?? r.recent_steps);
  const rawStarted = Number(r.startedAt ?? r.started_at ?? 0);
  const startedAt = Number.isFinite(rawStarted) && rawStarted > 0 ? rawStarted : Date.now();
  const rawUpdated = Number(r.updatedAt ?? r.updated_at ?? 0);
  const updatedAt = Number.isFinite(rawUpdated) && rawUpdated > 0 ? rawUpdated : startedAt;
  const summary = typeof r.summary === "string" && r.summary.trim() ? r.summary.trim() : undefined;
  const error = typeof r.error === "string" && r.error.trim() ? r.error.trim() : undefined;
  const rawDepth = Number(r.depth);
  const depth = Number.isFinite(rawDepth) && rawDepth >= 0 ? Math.floor(rawDepth) : undefined;
  const rawPendingApproval = r.hasPendingApproval ?? r.has_pending_approval;
  const hasPendingApproval = typeof rawPendingApproval === "boolean" ? rawPendingApproval : undefined;
  const killed = typeof r.killed === "boolean" ? r.killed : undefined;

  return {
    sessionId,
    parentSessionId,
    rootSessionId,
    role: role || agent || "Subagent",
    agent: agent || "general",
    ...(rawModel ? { model: rawModel } : {}),
    ...(workspaceMode ? { workspaceMode } : {}),
    ...(rawWsPath ? { workspacePath: rawWsPath } : {}),
    status,
    ...(currentTool ? { currentTool } : {}),
    ...(recentSteps ? { recentSteps } : {}),
    startedAt,
    updatedAt,
    ...(finishedAt ? { finishedAt } : {}),
    ...(summary ? { summary } : {}),
    ...(error ? { error } : {}),
    ...(depth !== undefined ? { depth } : {}),
    ...(hasPendingApproval !== undefined ? { hasPendingApproval } : {}),
    ...(killed !== undefined ? { killed } : {}),
  };
}

function ownerKeyOf(sub: SubagentInfo, envelopeSessionId?: string): string {
  return (sub.rootSessionId || envelopeSessionId || sub.parentSessionId || "").trim();
}

function makeRequestId(prefix: string): string {
  if (typeof crypto !== "undefined" && typeof crypto.randomUUID === "function") {
    return `${prefix}_${crypto.randomUUID()}`;
  }
  return `${prefix}_${Date.now()}_${Math.random().toString(36).slice(2, 8)}`;
}

/**
 * Per-parent subagent state slice (parallel to `useBackground`):
 * - Hydrates from parent `session_data.subagents` + live `subagent_*` deltas
 * - Runs a single shared `1Hz` clock only while any child is running/waiting
 * - Maintains a FIFO `pendingChildApprovals` queue per parent conversation
 * - Exposes `cancelSubagent`, `cancelAllSubagents`, and `steerSubagent` commands
 */
export function createSubagents(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getSessionId: () => string;
  toast: (msg: string, kind?: "ok" | "err") => void;
  onChildApprovalResolved?: (childSessionId: string) => void;
}) {
  const [byParent, setByParent] = createSignal<Record<string, SubagentInfo[]>>({});
  const [approvalsByParent, setApprovalsByParent] = createSignal<Record<string, PendingApproval[]>>({});
  const [clock, setClock] = createSignal(Date.now());
  const resolvedCallIds = new Set<string>();
  const knownChildCallOwners = new Map<string, { ownerSid: string; childSid: string }>();
  // Tracks children whose pending-approval state has been confirmed by an
  // authoritative supervisor event (session_data snapshot or subagent_update).
  // Prevents an earlier in-flight subagent_update(hasPendingApproval: false)
  // from deleting a brand-new synchronous tool_approval_request.
  const confirmedPendingChildren = new Set<string>();
  const pendingActions = new Map<
    string,
    { resolve: (ok: boolean) => void; timer: ReturnType<typeof setTimeout> }
  >();
  let timer: ReturnType<typeof setInterval> | undefined;

  function rememberResolvedCall(callId: string) {
    resolvedCallIds.add(callId);
    if (resolvedCallIds.size > 256) {
      for (const k of resolvedCallIds) {
        resolvedCallIds.delete(k);
        if (resolvedCallIds.size <= 128) break;
      }
    }
  }

  function rememberChildCallOwner(callId: string, ownerSid: string, childSid: string) {
    if (!callId) return;
    knownChildCallOwners.set(callId, { ownerSid, childSid });
    if (knownChildCallOwners.size > 256) {
      for (const k of knownChildCallOwners.keys()) {
        knownChildCallOwners.delete(k);
        if (knownChildCallOwners.size <= 128) break;
      }
    }
  }

  function anyActive(): boolean {
    for (const list of Object.values(byParent())) {
      if (list.some((sub) => isSubagentActive(sub.status))) return true;
    }
    return false;
  }

  function ensureClock() {
    if (!timer) {
      setClock(Date.now());
      timer = setInterval(() => setClock(Date.now()), 1000);
    }
  }

  function maybeStopClock() {
    if (timer && !anyActive()) {
      clearInterval(timer);
      timer = undefined;
    }
  }

  function clearPendingActions(ok = false) {
    for (const [, entry] of pendingActions) {
      clearTimeout(entry.timer);
      entry.resolve(ok);
    }
    pendingActions.clear();
  }

  function dispose() {
    if (timer) {
      clearInterval(timer);
      timer = undefined;
    }
    clearPendingActions(false);
  }

  if (getOwner()) {
    onCleanup(dispose);
  }

  function subagentsOf(parentSid: string): SubagentInfo[] {
    if (!parentSid) return [];
    return byParent()[parentSid] || [];
  }

  function activeSubagents(): SubagentInfo[] {
    return subagentsOf(opts.getSessionId());
  }

  function subagentById(childSid: string, parentSid?: string): SubagentInfo | undefined {
    if (!childSid) return undefined;
    const preferred = parentSid ?? opts.getSessionId();
    if (preferred) {
      const hit = subagentsOf(preferred).find((s) => s.sessionId === childSid);
      if (hit) return hit;
    }
    for (const list of Object.values(byParent())) {
      const hit = list.find((s) => s.sessionId === childSid);
      if (hit) return hit;
    }
    return undefined;
  }

  function isKnownChildSession(childSid: string): boolean {
    if (!childSid) return false;
    return subagentById(childSid) !== undefined;
  }

  function pendingChildApprovals(parentSid = opts.getSessionId()): PendingApproval[] {
    if (!parentSid) return [];
    return approvalsByParent()[parentSid] || [];
  }

  function runningCount(parentSid = opts.getSessionId()): number {
    return subagentsOf(parentSid).filter((s) => isSubagentActive(s.status)).length;
  }

  function needsYouCount(parentSid = opts.getSessionId()): number {
    const queueCount = pendingChildApprovals(parentSid).length;
    const flaggedCount = subagentsOf(parentSid).filter((s) => s.hasPendingApproval).length;
    return Math.max(queueCount, flaggedCount);
  }

  function setChildPendingFlag(ownerSid: string, childSid: string, flag: boolean) {
    if (!ownerSid || !childSid) return;
    setByParent((prev) => {
      const list = prev[ownerSid];
      if (!list) return prev;
      const idx = list.findIndex((s) => s.sessionId === childSid);
      if (idx < 0 || Boolean(list[idx]!.hasPendingApproval) === flag) return prev;
      const next = [...list];
      next[idx] = { ...next[idx]!, hasPendingApproval: flag };
      return { ...prev, [ownerSid]: next };
    });
  }

  function removeChildApprovals(ownerSid: string, childSid: string) {
    if (!ownerSid || !childSid) return;
    setApprovalsByParent((prev) => {
      const list = prev[ownerSid];
      if (!list || !list.some((p) => p.sessionId === childSid)) return prev;
      const filtered = list.filter((p) => p.sessionId !== childSid);
      if (filtered.length === 0) {
        const copy = { ...prev };
        delete copy[ownerSid];
        return copy;
      }
      return { ...prev, [ownerSid]: filtered };
    });
  }

  function clearChildApprovals(ownerSid: string, childIds: Iterable<string>) {
    const owner = String(ownerSid || "").trim();
    if (!owner) return;
    const idSet = new Set<string>();
    for (const id of childIds) {
      const clean = String(id || "").trim();
      if (clean) idSet.add(clean);
    }
    if (idSet.size === 0) return;
    for (const cid of idSet) {
      confirmedPendingChildren.delete(cid);
      setChildPendingFlag(owner, cid, false);
    }
    setApprovalsByParent((prev) => {
      const list = prev[owner];
      if (!list || !list.some((p) => p.sessionId && idSet.has(p.sessionId))) return prev;
      const filtered = list.filter((p) => !p.sessionId || !idSet.has(p.sessionId));
      if (filtered.length === 0) {
        const copy = { ...prev };
        delete copy[owner];
        return copy;
      }
      return { ...prev, [owner]: filtered };
    });
  }

  function clearSwarmApprovals(ownerSid: string) {
    const owner = String(ownerSid || "").trim();
    if (!owner) return;
    setApprovalsByParent((prev) => {
      const list = prev[owner];
      if (!list || !list.some((p) => p.source === "swarm")) return prev;
      const filtered = list.filter((p) => p.source !== "swarm");
      if (filtered.length === 0) {
        const copy = { ...prev };
        delete copy[owner];
        return copy;
      }
      return { ...prev, [owner]: filtered };
    });
  }

  /** Authoritative snapshot hydration from parent `session_data.subagents`. */
  function noteSessionSubagents(parentSid: string, list: unknown) {
    const owner = String(parentSid || opts.getSessionId() || "").trim();
    if (!owner || !Array.isArray(list)) return;
    const parsed: SubagentInfo[] = [];
    const seen = new Set<string>();
    for (const item of list) {
      const sub = normalizeSubagentInfo(item, owner);
      if (!sub || seen.has(sub.sessionId)) continue;
      seen.add(sub.sessionId);
      parsed.push(sub);
    }
    setByParent((prev) => ({ ...prev, [owner]: parsed }));
    const clearedChildIds = new Set<string>();
    for (const sub of parsed) {
      if (sub.hasPendingApproval === true && isSubagentActive(sub.status)) {
        confirmedPendingChildren.add(sub.sessionId);
      } else if (sub.hasPendingApproval === false || !isSubagentActive(sub.status)) {
        confirmedPendingChildren.delete(sub.sessionId);
        clearedChildIds.add(sub.sessionId);
      }
    }
    if (clearedChildIds.size > 0) {
      clearChildApprovals(owner, clearedChildIds);
    }
    if (parsed.some((s) => isSubagentActive(s.status))) ensureClock();
    else maybeStopClock();
  }

  /** Live `subagent_registered`, `subagent_update`, `subagent_finished` handler. */
  function noteSubagentEvent(msg: {
    type: "subagent_registered" | "subagent_update" | "subagent_finished";
    sessionId?: string;
    subagent?: unknown;
  }): boolean {
    const fallbackParent = String(msg.sessionId || opts.getSessionId() || "").trim();
    const sub = normalizeSubagentInfo(msg.subagent, fallbackParent);
    if (!sub) return false;
    const owner = ownerKeyOf(sub, msg.sessionId) || fallbackParent;
    if (!owner) return false;

    const normalized: SubagentInfo =
      msg.type === "subagent_finished" && isSubagentActive(sub.status)
        ? { ...sub, status: "done", finishedAt: sub.finishedAt ?? Date.now() }
        : sub;

    setByParent((prev) => {
      const list = [...(prev[owner] || [])];
      const idx = list.findIndex((item) => item.sessionId === normalized.sessionId);
      if (idx < 0) {
        list.push(normalized);
      } else {
        const existing = list[idx]!;
        list[idx] = {
          ...existing,
          ...normalized,
          recentSteps: normalized.recentSteps ?? existing.recentSteps,
          hasPendingApproval:
            normalized.hasPendingApproval !== undefined
              ? normalized.hasPendingApproval
              : isSubagentActive(normalized.status)
                ? existing.hasPendingApproval
                : false,
        };
      }
      return { ...prev, [owner]: list };
    });

    const wasConfirmedPending = confirmedPendingChildren.has(normalized.sessionId);
    if (msg.type === "subagent_finished" || !isSubagentActive(normalized.status)) {
      confirmedPendingChildren.delete(normalized.sessionId);
      removeChildApprovals(owner, normalized.sessionId);
      maybeStopClock();
    } else {
      if (normalized.hasPendingApproval === true) {
        confirmedPendingChildren.add(normalized.sessionId);
      } else if (normalized.hasPendingApproval === false && wasConfirmedPending) {
        // Only prune on an authoritative true -> false transition so an earlier
        // in-flight subagent_update(hasPendingApproval: false) cannot delete a
        // brand-new synchronous tool_approval_request.
        confirmedPendingChildren.delete(normalized.sessionId);
        removeChildApprovals(owner, normalized.sessionId);
      }
      ensureClock();
    }
    return true;
  }

  /** Enqueues a child `tool_approval_request` into the FIFO parent dock queue.
   * Returns `true` if handled as a child approval, `false` if it belongs to a parent session. */
  function noteChildApprovalRequest(msg: ToolApprovalRequestEvent): boolean {
    const raw = msg as unknown as Record<string, unknown>;
    const childSid = typeof msg.sessionId === "string" ? msg.sessionId.trim() : "";
    const parentSid =
      typeof (raw.parentSessionId ?? raw.parent_session_id) === "string"
        ? String(raw.parentSessionId ?? raw.parent_session_id).trim()
        : "";
    const rootSid =
      typeof (raw.rootSessionId ?? raw.root_session_id) === "string"
        ? String(raw.rootSessionId ?? raw.root_session_id).trim()
        : "";
    const source = raw.source === "subagent" || raw.source === "swarm" ? raw.source : undefined;
    const knownChild = childSid ? subagentById(childSid) : undefined;
    const isChild = Boolean(parentSid || rootSid || source || knownChild);
    if (!isChild) return false;

    const normalized = normalizePendingApproval(msg);
    if (!normalized) return true;
    if (resolvedCallIds.has(normalized.callId)) return true;

    const ownerSid =
      rootSid ||
      parentSid ||
      knownChild?.rootSessionId ||
      knownChild?.parentSessionId ||
      opts.getSessionId();
    if (!ownerSid) return true;

    const enriched: PendingApproval = {
      ...normalized,
      sessionId: normalized.sessionId || childSid || undefined,
      parentSessionId: normalized.parentSessionId || parentSid || knownChild?.parentSessionId || ownerSid,
      rootSessionId: normalized.rootSessionId || rootSid || knownChild?.rootSessionId || ownerSid,
      agentName: normalized.agentName || knownChild?.role || undefined,
      agentRole: normalized.agentRole || knownChild?.agent || undefined,
      source: normalized.source || source || "subagent",
    };

    rememberChildCallOwner(enriched.callId, ownerSid, enriched.sessionId || childSid);

    setApprovalsByParent((prev) => {
      const existing = prev[ownerSid] || [];
      const existingIdx = existing.findIndex((item) => item.callId === enriched.callId);
      if (existingIdx >= 0) {
        const next = [...existing];
        next[existingIdx] = enriched;
        return { ...prev, [ownerSid]: next };
      }
      return { ...prev, [ownerSid]: [...existing, enriched] };
    });

    if (enriched.sessionId) {
      setChildPendingFlag(ownerSid, enriched.sessionId, true);
    }
    return true;
  }

  /** Removes a resolved approval from child queues (returns true if handled as a child approval). */
  function noteApprovalResolved(
    sessionId: string | undefined,
    callId: string,
    error?: string,
    optimistic = false,
  ): boolean {
    if (!callId) return false;
    rememberResolvedCall(callId);
    let matchedOwner = "";
    let matchedChildSid = sessionId || "";
    let stillHasForChild = false;

    setApprovalsByParent((prev) => {
      let changed = false;
      const next: Record<string, PendingApproval[]> = {};
      for (const [owner, list] of Object.entries(prev)) {
        const hit = list.find((item) => item.callId === callId);
        if (!hit) {
          next[owner] = list;
          continue;
        }
        changed = true;
        matchedOwner = owner;
        matchedChildSid = hit.sessionId || matchedChildSid;
        const remaining = list.filter((item) => item.callId !== callId);
        if (remaining.length > 0) {
          next[owner] = remaining;
          stillHasForChild = remaining.some((item) => item.sessionId === matchedChildSid);
        }
      }
      return changed ? next : prev;
    });

    if (matchedOwner) {
      if (matchedChildSid && !stillHasForChild) {
        confirmedPendingChildren.delete(matchedChildSid);
        setChildPendingFlag(matchedOwner, matchedChildSid, false);
        opts.onChildApprovalResolved?.(matchedChildSid);
      }
      if (!optimistic) {
        knownChildCallOwners.delete(callId);
      }
      if (error) {
        opts.toast(error, "err");
      }
      return true;
    }

    // When a child approval was already removed optimistically via
    // respondChildApproval, keep its callId -> owner mapping so a subsequent
    // daemon `approval_resolved` carrying an error (e.g. failed grant save)
    // still surfaces a single error toast on the active parent/child view.
    const recorded = knownChildCallOwners.get(callId);
    const knownChild = sessionId ? subagentById(sessionId) : undefined;
    if (recorded || knownChild) {
      const resolvedChildSid = recorded?.childSid || knownChild?.sessionId || sessionId || "";
      const resolvedOwnerSid =
        recorded?.ownerSid || knownChild?.rootSessionId || knownChild?.parentSessionId || "";
      if (resolvedOwnerSid && resolvedChildSid) {
        const remainingForChild = (approvalsByParent()[resolvedOwnerSid] || []).some(
          (item) => item.sessionId === resolvedChildSid,
        );
        if (!remainingForChild) {
          confirmedPendingChildren.delete(resolvedChildSid);
          setChildPendingFlag(resolvedOwnerSid, resolvedChildSid, false);
          opts.onChildApprovalResolved?.(resolvedChildSid);
        }
      }
      if (!optimistic) {
        knownChildCallOwners.delete(callId);
      }
      if (error) {
        const activeSid = opts.getSessionId();
        const belongsToActive = Boolean(
          !activeSid ||
            (recorded && (recorded.ownerSid === activeSid || recorded.childSid === activeSid)) ||
            (knownChild &&
              (knownChild.rootSessionId === activeSid ||
                knownChild.parentSessionId === activeSid ||
                knownChild.sessionId === activeSid)),
        );
        if (belongsToActive) {
          opts.toast(error, "err");
        }
        return true;
      }
    }
    return false;
  }

  /** Sends `tool_approval_response` directly to the child session `pa.sessionId`. */
  function respondChildApproval(
    pa: PendingApproval,
    decision: ApprovalDecision | boolean,
    always = false,
    ruleScope?: ApprovalRuleScope,
    feedback?: string,
  ) {
    const targetSessionId = pa.sessionId || opts.getSessionId();
    if (!targetSessionId) return;
    const knownChild = subagentById(targetSessionId);
    const ownerSid =
      pa.rootSessionId ||
      pa.parentSessionId ||
      knownChild?.rootSessionId ||
      knownChild?.parentSessionId ||
      opts.getSessionId();
    rememberChildCallOwner(pa.callId, ownerSid, targetSessionId);
    const resolvedDecision: ApprovalDecision =
      typeof decision === "string"
        ? decision
        : !decision
          ? "deny"
          : always
            ? "always"
            : "once";
    const includeScope =
      ruleScope && (resolvedDecision === "session" || resolvedDecision === "always")
        ? { ruleScope }
        : {};
    const trimmedFeedback = typeof feedback === "string" ? feedback.trim() : "";
    const includeFeedback =
      resolvedDecision === "deny" && trimmedFeedback ? { feedback: trimmedFeedback } : {};
    opts.send({
      type: "tool_approval_response",
      sessionId: targetSessionId,
      callId: pa.callId,
      approved: resolvedDecision !== "deny",
      always: resolvedDecision === "always",
      decision: resolvedDecision,
      ...includeScope,
      ...includeFeedback,
    });
    noteApprovalResolved(targetSessionId, pa.callId, undefined, true);
  }

  function awaitAction(requestId: string): Promise<boolean> {
    return new Promise((resolve) => {
      const timerId = setTimeout(() => {
        pendingActions.delete(requestId);
        resolve(true);
      }, 1500);
      pendingActions.set(requestId, { resolve, timer: timerId });
    });
  }

  function noteActionResult(msg: {
    requestId?: string;
    ok?: boolean;
    error?: string;
  }): boolean {
    const reqId = typeof msg.requestId === "string" ? msg.requestId : "";
    const pending = reqId ? pendingActions.get(reqId) : undefined;
    if (pending) {
      clearTimeout(pending.timer);
      pendingActions.delete(reqId);
      const ok = msg.ok !== false;
      if (!ok && msg.error) opts.toast(msg.error, "err");
      pending.resolve(ok);
      return true;
    }
    if (msg.ok === false && msg.error) {
      opts.toast(msg.error, "err");
    }
    return false;
  }

  function cancelSubagent(
    childSessionId: string,
    options?: { kill?: boolean; parentSessionId?: string },
  ): Promise<boolean> {
    if (!childSessionId || !opts.isOpen()) return Promise.resolve(false);
    const known = subagentById(childSessionId, options?.parentSessionId);
    const parentSid =
      options?.parentSessionId || known?.rootSessionId || known?.parentSessionId || opts.getSessionId();
    if (!parentSid) return Promise.resolve(false);
    const requestId = makeRequestId("sub_cancel");
    opts.send({
      type: "cancel_subagent",
      sessionId: parentSid,
      childSessionId,
      ...(options?.kill ? { kill: true } : {}),
      requestId,
    });
    return awaitAction(requestId);
  }

  function cancelAllSubagents(parentSessionId?: string): Promise<boolean> {
    const parentSid = parentSessionId || opts.getSessionId();
    if (!parentSid || !opts.isOpen()) return Promise.resolve(false);
    const requestId = makeRequestId("sub_cancel_all");
    opts.send({
      type: "cancel_subagents",
      sessionId: parentSid,
      requestId,
    });
    return awaitAction(requestId);
  }

  function steerSubagent(
    childSessionId: string,
    message: string,
    parentSessionId?: string,
  ): Promise<boolean> {
    const trimmed = (message || "").trim();
    if (!childSessionId || !trimmed || !opts.isOpen()) return Promise.resolve(false);
    const known = subagentById(childSessionId, parentSessionId);
    const parentSid =
      parentSessionId || known?.rootSessionId || known?.parentSessionId || opts.getSessionId();
    if (!parentSid) return Promise.resolve(false);
    const requestId = makeRequestId("sub_steer");
    opts.send({
      type: "steer_subagent",
      sessionId: parentSid,
      childSessionId,
      message: trimmed,
      requestId,
    });
    return awaitAction(requestId);
  }

  function purgeSession(parentSid: string) {
    if (!parentSid) return;
    const ownedChildren = byParent()[parentSid] || [];
    for (const child of ownedChildren) {
      confirmedPendingChildren.delete(child.sessionId);
    }
    setByParent((prev) => {
      if (!(parentSid in prev)) return prev;
      const copy = { ...prev };
      delete copy[parentSid];
      return copy;
    });
    setApprovalsByParent((prev) => {
      if (!(parentSid in prev)) return prev;
      const copy = { ...prev };
      delete copy[parentSid];
      return copy;
    });
    for (const [callId, entry] of knownChildCallOwners) {
      if (entry.ownerSid === parentSid || entry.childSid === parentSid) {
        knownChildCallOwners.delete(callId);
      }
    }
    maybeStopClock();
  }

  function reset() {
    setByParent({});
    setApprovalsByParent({});
    resolvedCallIds.clear();
    knownChildCallOwners.clear();
    confirmedPendingChildren.clear();
    clearPendingActions(false);
    if (timer) {
      clearInterval(timer);
      timer = undefined;
    }
  }

  return {
    clock,
    subagentsOf,
    activeSubagents,
    subagentById,
    isKnownChildSession,
    runningCount,
    needsYouCount,
    pendingChildApprovals,
    noteSessionSubagents,
    noteSubagentEvent,
    noteChildApprovalRequest,
    noteApprovalResolved,
    clearChildApprovals,
    clearSwarmApprovals,
    respondChildApproval,
    noteActionResult,
    cancelSubagent,
    cancelAllSubagents,
    steerSubagent,
    purgeSession,
    reset,
    dispose,
  };
}

export type Subagents = ReturnType<typeof createSubagents>;
