import { createEffect, createMemo, createSignal, For, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge } from "../../../ds/components/controls";
import { Collapse } from "../../../ds/components/overlay";
import { RollingNumber } from "../../../ds/components/rolling-number";
import { press } from "../../../ds/motion/press";
import { ComposerCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { PendingApproval, SwarmMember, SwarmScreenshotRef } from "../../types";
import {
  arrayShallowEqual,
  authorToneVar,
  deriveSwarmProgress,
  formatBoardTimestamp,
  shortModelLabel,
  swarmMemberStatusMeta,
  type DerivedSwarmThread,
  type DerivedWorkerOutcome,
  type DerivedWorkstreamStatus,
} from "../../utils/swarmTools";
import { tryParseArgs } from "../../utils/tools";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { StreamingMarkdown } from "../StreamingMarkdown";
import { SwarmAntAvatar, type SwarmAntState } from "./SwarmAntAvatar";

function compactApprovalPreview(pa: PendingApproval): string {
  if (pa.target && pa.target.trim()) return pa.target.trim();
  const parsed = tryParseArgs(pa.args);
  const a = (parsed && typeof parsed === "object" ? parsed : {}) as Record<string, unknown>;
  for (const key of ["command", "path", "url", "query", "pattern", "summary", "description"]) {
    const v = a[key];
    if (typeof v === "string" && v.trim()) return v.trim();
  }
  if (pa.reason && pa.reason.trim()) return pa.reason.trim();
  return pa.tool;
}

function threadStatusBadge(status: DerivedWorkstreamStatus): {
  label: string;
  tone: "accent" | "success" | "warning" | "danger" | "info" | "neutral";
} {
  switch (status) {
    case "done":
      return { label: "Done", tone: "success" };
    case "stopped":
      return { label: "Stopped", tone: "warning" };
    case "blocked":
      return { label: "Blocked", tone: "danger" };
    case "review":
      return { label: "In review", tone: "info" };
    case "waiting":
      return { label: "Waiting", tone: "neutral" };
    default:
      return { label: "Active", tone: "accent" };
  }
}

function GoalProgressRing(props: { percent: number; stoppedCount: number; done: boolean }) {
  const radius = 21;
  const circumference = 2 * Math.PI * radius;
  const clamped = () => Math.max(0, Math.min(100, props.percent));
  const dashOffset = () => circumference * (1 - clamped() / 100);
  const strokeColor = () =>
    props.done ? "var(--success)" : props.stoppedCount > 0 && clamped() === 0 ? "var(--warning)" : "var(--accent)";

  return (
    <div class="relative flex h-13 w-13 shrink-0 items-center justify-center" aria-hidden="true">
      <svg width="52" height="52" viewBox="0 0 52 52" class="-rotate-90">
        <circle
          cx="26"
          cy="26"
          r={radius}
          fill="none"
          stroke="var(--border)"
          stroke-width="3.5"
        />
        <circle
          cx="26"
          cy="26"
          r={radius}
          fill="none"
          stroke={strokeColor()}
          stroke-width="3.5"
          stroke-linecap="round"
          stroke-dasharray={`${circumference.toFixed(2)}`}
          stroke-dashoffset={`${dashOffset().toFixed(2)}`}
          style={{ transition: "stroke-dashoffset 320ms var(--ease-standard)" }}
        />
      </svg>
      <span class="absolute text-2xs font-medium text-fg tabular-nums">{clamped()}%</span>
    </div>
  );
}

function ScreenshotReelCard(props: { shot: SwarmScreenshotRef; index: number }) {
  const swarm = useContext(SwarmCtx);
  const shotPath = createMemo(() => props.shot.path);
  const url = () => swarm?.screenshotUrl(shotPath());
  const loading = () => swarm?.screenshotLoading(shotPath()) ?? false;
  const error = () => swarm?.screenshotError(shotPath()) || "";
  const shotAntState = (): SwarmAntState => {
    const target = props.shot.agent.trim().toLowerCase();
    const member = swarm?.activeSwarm()?.members.find((m) => m.name.toLowerCase() === target);
    if (!member) return "idle";
    if (member.killed) return "killed";
    if (member.lastError) return "error";
    return swarmMemberStatusMeta(member).effectiveState;
  };

  createEffect(() => {
    const path = shotPath();
    if (path && swarm) {
      swarm.ensureScreenshot(path);
    }
  });

  return (
    <button
      type="button"
      ref={press}
      data-swarm-shot-card={props.index}
      onClick={() => swarm?.openLightbox(props.index)}
      data-rc-tip={props.shot.caption || `Open screenshot #${props.shot.seq}`}
      class="group/shot rc-swarm-shot-thumb text-left flex flex-col cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
    >
      <div class="relative aspect-[16/10] w-full bg-surface-subtle flex items-center justify-center overflow-hidden border-b border-border-subtle">
        <Show
          when={url()}
          fallback={
            <Show
              when={error()}
              fallback={
                <div class="flex items-center gap-1.5 text-2xs text-fg-muted">
                  <NeuralMatrixLoader size={11} class="text-accent" />
                  <span>{loading() ? "Loading…" : "Preview"}</span>
                </div>
              }
            >
              <Iconify icon="lucide:image" size={16} class="text-fg-muted" />
            </Show>
          }
        >
          {(src) => (
            <img
              src={src()}
              alt={props.shot.caption || `Screenshot by ${props.shot.agent}`}
              class="h-full w-full object-cover"
              loading="lazy"
            />
          )}
        </Show>
        <span class="absolute top-1.5 left-1.5 inline-flex h-6 w-6 items-center justify-center rounded-inner border border-border bg-surface/90 text-fg opacity-0 group-hover/shot:opacity-100 group-focus-visible/shot:opacity-100 transition-opacity rc-image-expand-overlay" aria-hidden="true">
          <Iconify icon="lucide:maximize-2" size={11} />
        </span>
        <span class="absolute top-1.5 right-1.5 rounded-inner border border-border bg-surface/90 px-1.5 py-px font-mono text-2xs text-fg tabular-nums">
          #{props.shot.seq}
        </span>
      </div>
      <div class="px-2 py-1.5 space-y-0.5 min-w-0">
        <p class="text-2xs font-medium text-fg truncate">
          {props.shot.caption || "Captured view"}
        </p>
        <div class="flex items-center justify-between gap-1 text-2xs text-fg-muted">
          <span class="inline-flex items-center gap-1 min-w-0 truncate">
            <SwarmAntAvatar
              name={props.shot.agent}
              state={shotAntState()}
              variant="inline"
              size="xs"
            />
            <span class="truncate">{props.shot.agent}</span>
          </span>
          <Show when={props.shot.time}>
            <span class="tabular-nums shrink-0">{formatBoardTimestamp(props.shot.time)}</span>
          </Show>
        </div>
      </div>
    </button>
  );
}

function ThreadGroupCard(props: {
  thread: DerivedSwarmThread;
  defaultOpen: boolean;
  activeSessionId?: () => string;
  pendingApprovals?: () => PendingApproval[];
  onInspectWorker: (name: string) => void;
  onJumpSeq: (seq: number) => void;
}) {
  const [open, setOpen] = createSignal(props.defaultOpen);
  const badge = () => threadStatusBadge(props.thread.status);
  const workerNames = createMemo(
    () => props.thread.workers.map((w) => w.name),
    undefined,
    { equals: arrayShallowEqual },
  );
  const workerByName = createMemo(() => {
    const map = new Map<string, DerivedWorkerOutcome>();
    for (const w of props.thread.workers) map.set(w.name, w);
    return map;
  });
  const taskWorkerNames = createMemo(
    () => props.thread.workers.filter((w) => Boolean(w.taskLine)).map((w) => w.name),
    undefined,
    { equals: arrayShallowEqual },
  );

  return (
    <div data-swarm-thread={props.thread.id} data-thread-status={props.thread.status} class="rc-swarm-card overflow-hidden">
      <div class="flex items-center gap-2 px-3 py-2.5 min-w-0">
        <button
          type="button"
          onClick={() => setOpen((v) => !v)}
          aria-expanded={open()}
          class="flex flex-1 min-w-0 items-center gap-2 text-left cursor-pointer"
        >
          <Iconify
            icon="lucide:chevron-right"
            size={13}
            class={`shrink-0 text-fg-muted transition-transform duration-150 ${open() ? "rotate-90 text-fg" : ""}`}
          />
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 min-w-0">
              <span class="text-xs font-medium text-fg truncate">{props.thread.title}</span>
              <Badge tone={badge().tone} size="sm" dot>
                {badge().label}
              </Badge>
            </div>
            <Show when={props.thread.goal}>
              <p class="mt-0.5 text-2xs text-fg-muted truncate">{props.thread.goal}</p>
            </Show>
          </div>
        </button>
        <div class="flex items-center gap-1.5 shrink-0">
          <span class="font-mono text-2xs text-fg-muted tabular-nums">
            {props.thread.doneCount}/{props.thread.totalCount}
          </span>
          <Show when={props.thread.latestSeq}>
            {(seq) => (
              <button
                type="button"
                ref={press}
                data-swarm-seq-jump={seq()}
                data-rc-tip={`Jump to #${seq()} on Swarm Board`}
                onClick={() => props.onJumpSeq(seq())}
                class="inline-flex items-center gap-0.5 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-secondary hover:border-border-strong hover:text-fg transition-colors tabular-nums cursor-pointer"
              >
                <span>#{seq()}</span>
              </button>
            )}
          </Show>
        </div>
      </div>

      <Collapse open={open()}>
        <div class="border-t border-border-subtle bg-surface-subtle/60 px-3 py-2 space-y-2">
          <div class="flex flex-wrap gap-1.5">
            <For each={workerNames()}>
              {(workerName) => {
                const worker = () => workerByName().get(workerName);
                return (
                  <Show when={worker()}>
                    {(resolved) => {
                      const isViewing = () =>
                        Boolean(
                          resolved().member?.conversationId &&
                            props.activeSessionId?.() &&
                            resolved().member!.conversationId === props.activeSessionId!(),
                        );
                      const canInspect = () =>
                        Boolean(
                          resolved().member &&
                            resolved().member!.role !== "coordinator" &&
                            !isViewing(),
                        );
                      const hasLiveApproval = () => {
                        const member = resolved().member;
                        if (!member || member.killed || !props.pendingApprovals) return false;
                        const cid = member.conversationId;
                        const lower = member.name.toLowerCase();
                        return props.pendingApprovals().some(
                          (p) =>
                            (cid && p.sessionId === cid) ||
                            (p.agentName && p.agentName.toLowerCase() === lower),
                        );
                      };
                      const needsApproval = () =>
                        Boolean(
                          resolved().member &&
                            !resolved().member!.killed &&
                            (hasLiveApproval() || resolved().member!.hasPendingApproval),
                        );
                      const isWorking = () => resolved().outcome === "active" && !needsApproval();
                      const chipLabel = () =>
                        isViewing()
                          ? "Viewing"
                          : needsApproval()
                            ? "Approval"
                            : threadStatusBadge(resolved().outcome).label;
                      const chipLabelClass = () =>
                        isViewing()
                          ? "text-accent font-medium"
                          : needsApproval()
                            ? "text-fg-secondary font-medium"
                            : resolved().outcome === "blocked"
                              ? "text-danger"
                              : resolved().outcome === "stopped"
                                ? "text-fg-secondary"
                                : "text-fg-muted";
                      const chipTip = () =>
                        isViewing()
                          ? "Already open in main view"
                          : resolved().taskLine
                            ? `${workerName}: ${resolved().taskLine}`
                            : canInspect()
                              ? `Preview ${workerName}`
                              : workerName;
                      const antState = (): SwarmAntState => {
                        if (resolved().member?.killed) return "killed";
                        if (
                          needsApproval() ||
                          resolved().outcome === "blocked" ||
                          resolved().member?.lastError
                        ) {
                          return "error";
                        }
                        if (isWorking()) return "working";
                        if (resolved().outcome === "stopped") return "stopped";
                        if (resolved().outcome === "waiting") return "waiting";
                        return "idle";
                      };
                      const chipContent = () => (
                        <>
                          <SwarmAntAvatar
                            name={workerName}
                            isCoordinator={resolved().member?.role === "coordinator"}
                            state={antState()}
                            variant="inline"
                            size="xs"
                            showStatusDot
                          />
                          <span class="font-medium text-fg">{workerName}</span>
                          <span class={chipLabelClass()}>{chipLabel()}</span>
                        </>
                      );
                      return (
                        <Show
                          when={canInspect()}
                          fallback={
                            <span
                              data-swarm-worker-chip={workerName}
                              data-worker-outcome={needsApproval() ? "approval" : resolved().outcome}
                              data-worker-viewing={isViewing() ? "true" : undefined}
                              data-rc-tip={chipTip()}
                              class={`inline-flex items-center gap-1.5 rounded-lg border px-2 py-1 text-2xs text-fg select-none cursor-default ${
                                isViewing()
                                  ? "border-accent/35 bg-accent-subtle/60"
                                  : "border-border bg-surface"
                              }`}
                            >
                              {chipContent()}
                            </span>
                          }
                        >
                          <button
                            type="button"
                            ref={press}
                            data-swarm-worker-chip={workerName}
                            data-worker-outcome={needsApproval() ? "approval" : resolved().outcome}
                            data-rc-tip={chipTip()}
                            onClick={() => props.onInspectWorker(workerName)}
                            class="inline-flex items-center gap-1.5 rounded-lg border border-border bg-surface px-2 py-1 text-2xs text-fg hover:border-border-strong hover:bg-surface-muted transition-colors cursor-pointer"
                          >
                            {chipContent()}
                          </button>
                        </Show>
                      );
                    }}
                  </Show>
                );
              }}
            </For>
          </div>
          <Show when={taskWorkerNames().length > 0}>
            <div class="max-h-48 overflow-y-auto overscroll-contain space-y-1.5">
              <For each={taskWorkerNames()}>
                {(workerName) => {
                  const taskLine = createMemo(() => workerByName().get(workerName)?.taskLine ?? "");
                  return (
                    <div class="flex items-start gap-1.5 text-2xs text-fg-secondary leading-snug">
                      <span
                        class="font-mono text-2xs shrink-0 pt-px"
                        style={{ color: `var(${authorToneVar(workerName)})` }}
                      >
                        {workerName}
                      </span>
                      <div class="rc-markdown min-w-0 flex-1 text-2xs text-fg-secondary leading-snug [overflow-wrap:anywhere] break-words">
                        <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-2xs leading-snug">
                          {taskLine()}
                        </StreamingMarkdown>
                      </div>
                    </div>
                  );
                }}
              </For>
            </div>
          </Show>
        </div>
      </Collapse>
    </div>
  );
}

export function SwarmOverviewTab() {
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const session = useContext(SessionCtx);
  const composer = useContext(ComposerCtx);
  const ui = useContext(UICtx);
  const [nudging, setNudging] = createSignal(false);

  if (!swarm) return null;

  const snap = () => swarm.activeSwarm();

  const progress = createMemo(() => {
    const sw = snap();
    return sw ? deriveSwarmProgress(sw) : null;
  });

  const progressBar = createMemo(() => {
    const p = progress();
    if (!p) {
      return {
        doneCount: 0,
        stoppedCount: 0,
        blockedCount: 0,
        donePct: 0,
        stoppedPct: 0,
        blockedPct: 0,
        closedClean: false,
      };
    }
    const total = Math.max(1, p.totalCount);
    const closedClean =
      snap()?.phase === "closed" && p.stoppedCount === 0 && p.blockedCount === 0;
    return {
      doneCount: p.doneCount,
      stoppedCount: p.stoppedCount,
      blockedCount: p.blockedCount,
      donePct: (p.doneCount / total) * 100,
      stoppedPct: (p.stoppedCount / total) * 100,
      blockedPct: (p.blockedCount / total) * 100,
      closedClean,
    };
  });

  const threadIds = createMemo(
    () => (progress()?.threads ?? []).map((t) => t.id),
    undefined,
    { equals: arrayShallowEqual },
  );
  const threadById = createMemo(() => {
    const map = new Map<string, DerivedSwarmThread>();
    for (const t of progress()?.threads ?? []) {
      map.set(t.id, t);
    }
    return map;
  });

  const memberConvIds = createMemo(() => {
    const set = new Set<string>();
    const sw = snap();
    if (!sw) return set;
    for (const m of sw.members) {
      if (m.conversationId) set.add(m.conversationId);
    }
    return set;
  });

  const swarmApprovals = createMemo<PendingApproval[]>(() => {
    if (!sub) return [];
    const ids = memberConvIds();
    return sub
      .pendingChildApprovals()
      .filter((p) => p.source === "swarm" || (p.sessionId ? ids.has(p.sessionId) : false));
  });

  const quotaMembers = createMemo<SwarmMember[]>(() => {
    const sw = snap();
    if (!sw) return [];
    return sw.members.filter((m) => !m.killed && m.lastErrorKind === "quota");
  });

  const quotaMemberNames = createMemo(
    () => quotaMembers().map((m) => m.name),
    undefined,
    { equals: arrayShallowEqual },
  );
  const quotaMemberByName = createMemo(() => {
    const map = new Map<string, SwarmMember>();
    for (const m of quotaMembers()) map.set(m.name, m);
    return map;
  });

  const needsYouPresent = createMemo(() => {
    const sw = snap();
    return Boolean(
      sw?.replyAsk || swarmApprovals().length > 0 || quotaMembers().length > 0,
    );
  });

  const activeStall = createMemo(() => {
    const sw = snap();
    if (!sw || sw.phase !== "open" || !sw.stallBanner || sw.stallBanner.resolved) return null;
    return sw.stallBanner;
  });

  const screenshots = createMemo(() => snap()?.screenshots ?? []);
  const keyedScreenshots = createMemo(() => {
    const seen = new Map<string, number>();
    return screenshots().map((shot) => {
      const base = shot.id || `${shot.seq}:${shot.path}`;
      const count = seen.get(base) ?? 0;
      seen.set(base, count + 1);
      const key = count === 0 ? base : `${base}#${count}`;
      return { key, shot };
    });
  });
  const screenshotKeys = createMemo(
    () => keyedScreenshots().map((entry) => entry.key),
    undefined,
    { equals: arrayShallowEqual },
  );
  const screenshotByKey = createMemo(() => {
    const map = new Map<string, SwarmScreenshotRef>();
    for (const entry of keyedScreenshots()) map.set(entry.key, entry.shot);
    return map;
  });

  const handleNudge = async () => {
    if (nudging()) return;
    setNudging(true);
    try {
      const stall = activeStall();
      await swarm.nudgeCoordinator(
        stall?.seq ? `Check stall alert #${stall.seq} and unblock the swarm.` : undefined,
      );
    } finally {
      setNudging(false);
    }
  };

  const focusCoordinatorComposer = () => {
    if (session?.isChildView?.()) {
      session.returnToParentSession?.();
    }
    ui?.setComposerCollapsed?.(false);
    if (typeof window !== "undefined" && window.innerWidth < 1024) {
      swarm.closePane();
    }
    const focusEl = () => {
      const el = document.querySelector<HTMLTextAreaElement>("#rc-composer");
      if (el) {
        el.focus();
        el.scrollIntoView({ behavior: "smooth", block: "nearest" });
      }
    };
    if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(() => focusEl());
    } else {
      focusEl();
    }
  };

  const openSwitchModelFor = (memberName: string) => {
    swarm.setModelSwitcherMember(memberName);
    swarm.setActiveTab("members");
  };

  return (
    <Show when={snap() && progress()}>
      <div data-swarm-tab-panel="overview" class="rc-swarm-tab-body space-y-3.5 px-3.5 py-3.5">
        {/* 1. Goal & Progress Card */}
        <section data-swarm-goal-card class="rc-swarm-card p-3.5 space-y-3">
          <div class="rc-swarm-goal-grid flex items-center gap-3.5">
            <GoalProgressRing
              percent={progress()!.percent}
              stoppedCount={progress()!.stoppedCount}
              done={snap()!.phase === "closed" && progress()!.stoppedCount === 0}
            />
            <div class="min-w-0 flex-1 space-y-1">
              <div class="flex items-center gap-2 min-w-0">
                <h3 class="text-sm font-medium text-fg leading-snug truncate">
                  {progress()!.goalTitle}
                </h3>
              </div>
              <Show when={progress()!.goalLine}>
                <div class="max-h-32 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-snug [overflow-wrap:anywhere] break-words">
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                    {progress()!.goalLine!}
                  </StreamingMarkdown>
                </div>
              </Show>
              <div class="flex items-center flex-wrap gap-x-2 gap-y-0.5 text-2xs text-fg-muted tabular-nums pt-0.5">
                <span data-swarm-progress-summary class="rc-swarm-roll inline-flex items-center gap-1 text-fg-secondary font-medium">
                  <RollingNumber value={progress()!.doneCount} />
                  <span>of</span>
                  <RollingNumber value={progress()!.totalCount} />
                  <span>done</span>
                </span>
                <Show when={progress()!.stoppedCount > 0}>
                  <span aria-hidden="true" class="text-fg-muted/60">·</span>
                  <span data-swarm-stopped-count class="rc-swarm-roll inline-flex items-center gap-1 text-fg-secondary font-medium">
                    <span class="h-1.5 w-1.5 rounded-full bg-warning shrink-0" aria-hidden="true" />
                    <RollingNumber value={progress()!.stoppedCount} />
                    <span>stopped</span>
                  </span>
                </Show>
                <Show when={progress()!.activeCount > 0}>
                  <span aria-hidden="true" class="text-fg-muted/60">·</span>
                  <span>{progress()!.activeCount} active</span>
                </Show>
                <Show when={progress()!.blockedCount > 0}>
                  <span aria-hidden="true" class="text-fg-muted/60">·</span>
                  <span class="text-danger">{progress()!.blockedCount} blocked</span>
                </Show>
              </div>
            </div>
          </div>
          <div
            data-swarm-progress-bar
            role="progressbar"
            aria-label="Swarm completion progress"
            aria-valuemin={0}
            aria-valuemax={100}
            aria-valuenow={progress()!.percent}
            class="flex h-1.5 w-full overflow-hidden rounded-pill bg-surface-muted"
          >
            <span
              data-progress-segment={progressBar().donePct > 0 ? "done" : undefined}
              data-rc-tip={progressBar().donePct > 0 ? `${progressBar().doneCount} done` : undefined}
              style={{
                width: `${progressBar().donePct.toFixed(2)}%`,
                transition: "width 280ms var(--ease-standard)",
              }}
              class={`h-full shrink-0 ${progressBar().closedClean ? "bg-success" : "bg-accent"}`}
            />
            <span
              data-progress-segment={progressBar().stoppedPct > 0 ? "stopped" : undefined}
              data-rc-tip={progressBar().stoppedPct > 0 ? `${progressBar().stoppedCount} stopped` : undefined}
              style={{
                width: `${progressBar().stoppedPct.toFixed(2)}%`,
                transition: "width 280ms var(--ease-standard)",
              }}
              class="h-full shrink-0 bg-warning"
            />
            <span
              data-progress-segment={progressBar().blockedPct > 0 ? "blocked" : undefined}
              data-rc-tip={progressBar().blockedPct > 0 ? `${progressBar().blockedCount} blocked` : undefined}
              style={{
                width: `${progressBar().blockedPct.toFixed(2)}%`,
                transition: "width 280ms var(--ease-standard)",
              }}
              class="h-full shrink-0 bg-danger"
            />
          </div>
        </section>

        {/* 2. [stall] Monitor Banner */}
        <Show when={activeStall()}>
          {(stall) => (
            <div data-swarm-stall-banner>
              <Alert
                tone="warning"
                title={
                  <span class="flex items-center gap-1.5 flex-wrap">
                    <span>Swarm appears stalled</span>
                    <Show when={stall().seq > 0}>
                      <span class="font-mono text-2xs text-fg-muted tabular-nums">
                        @{stall().agent} #{stall().seq}
                      </span>
                    </Show>
                  </span>
                }
              >
                <div class="space-y-2 mt-0.5">
                  <div class="max-h-48 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-snug [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                      {stall().text}
                    </StreamingMarkdown>
                  </div>
                  <div class="flex items-center gap-1.5 flex-wrap">
                    <Show when={stall().seq > 0}>
                      <button
                        type="button"
                        ref={press}
                        data-stall-jump-seq={stall().seq}
                        data-rc-tip={`Jump to #${stall().seq} on Swarm Board`}
                        onClick={() => void swarm.openAtSeq(stall().seq)}
                        class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1"
                      >
                        <span class="ui-button-label inline-flex items-center gap-1">
                          <span>Jump to</span>
                          <span class="font-mono tabular-nums">#{stall().seq}</span>
                        </span>
                        <Iconify icon="lucide:arrow-up-right" size={11} class="shrink-0" />
                      </button>
                    </Show>
                    <button
                      type="button"
                      ref={press}
                      data-stall-nudge
                      disabled={nudging()}
                      data-rc-tip="Wake the coordinator to review the stall"
                      onClick={() => void handleNudge()}
                      class="ui-button ui-button-primary ui-button-xs inline-flex items-center gap-1"
                    >
                      <Iconify icon="lucide:radio" size={11} class="shrink-0" />
                      <span class="ui-button-label">{nudging() ? "Nudging…" : "Nudge coordinator"}</span>
                    </button>
                  </div>
                </div>
              </Alert>
            </div>
          )}
        </Show>

        {/* 3. "Needs you" Card */}
        <Show when={needsYouPresent()}>
          <section data-swarm-needs-you class="rc-swarm-card p-3 space-y-2.5 border-warning/40">
            <div class="flex items-center gap-2">
              <UnreadDot size="sm" tone="warning" />
              <h4 class="text-xs font-medium text-fg">Needs you</h4>
              <span class="ml-auto font-mono text-2xs text-fg-muted tabular-nums">
                {(snap()!.replyAsk ? 1 : 0) + swarmApprovals().length + quotaMembers().length}
              </span>
            </div>

            {/* Coordinator replyAsk */}
            <Show when={snap()!.replyAsk}>
              {(ask) => (
                <div
                  data-swarm-reply-ask
                  class="rounded-control border border-border bg-surface-subtle px-3 py-2.5 space-y-2"
                >
                  <div class="flex items-start gap-2">
                    <Iconify icon="lucide:message-square" size={13} class="text-accent mt-0.5 shrink-0" />
                    <div class="max-h-56 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg leading-snug [overflow-wrap:anywhere] break-words min-w-0 flex-1">
                      <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                        {ask()}
                      </StreamingMarkdown>
                    </div>
                  </div>
                  <div class="flex justify-end">
                    <button
                      type="button"
                      ref={press}
                      data-rc-tip="Focus the coordinator chat input"
                      onClick={focusCoordinatorComposer}
                      class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1"
                    >
                      <Iconify icon="lucide:send" size={11} class="shrink-0" />
                      <span class="ui-button-label">Reply in chat</span>
                    </button>
                  </div>
                </div>
              )}
            </Show>

            {/* Compact Swarm pending approval rows (avoids duplicating the full chat ApprovalCard) */}
            <Show when={swarmApprovals().length > 0 && sub}>
              <div class="space-y-1.5">
                <For each={swarmApprovals()}>
                  {(pa) => {
                    const workerLabel = () => pa.agentName || "Worker";
                    const preview = () => compactApprovalPreview(pa);
                    const canInspect = () => Boolean(pa.sessionId || pa.agentName);
                    return (
                      <div
                        data-swarm-approval-row={pa.callId}
                        class="rounded-control border border-border bg-surface-subtle px-3 py-2 space-y-2"
                      >
                        <div class="flex items-center gap-1.5 min-w-0 text-xs">
                          <Iconify icon="lucide:shield-alert" size={13} class="text-warning shrink-0" />
                          <SwarmAntAvatar
                            name={workerLabel()}
                            state="error"
                            variant="inline"
                            size="sm"
                          />
                          <span class="font-medium text-fg shrink-0">{workerLabel()}</span>
                          <span class="rounded-inner border border-border-subtle bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0">
                            {pa.tool}
                          </span>
                          <span
                            data-rc-tip={preview()}
                            class="font-mono text-2xs text-fg-muted truncate min-w-0 flex-1"
                          >
                            {preview()}
                          </span>
                        </div>
                        <div class="flex items-center justify-end gap-1.5 flex-wrap">
                          <Show when={canInspect()}>
                            <Show
                              when={Boolean(pa.sessionId && pa.sessionId === session?.activeSessionId?.())}
                              fallback={
                                <button
                                  type="button"
                                  ref={press}
                                  data-swarm-approval-inspect={pa.callId}
                                  data-rc-tip={`Preview ${workerLabel()} transcript`}
                                  onClick={() => {
                                    if (pa.sessionId && swarm.inspectMemberBySessionId(pa.sessionId)) return;
                                    if (pa.agentName) {
                                      swarm.inspectMember(pa.agentName);
                                    } else if (pa.sessionId) {
                                      session?.openChildSession?.(pa.sessionId);
                                    }
                                  }}
                                  class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1 mr-auto"
                                >
                                  <Iconify icon="lucide:eye" size={11} class="shrink-0" />
                                  <span class="ui-button-label">Preview</span>
                                </button>
                              }
                            >
                              <span
                                data-swarm-approval-viewing={pa.callId}
                                data-rc-tip="Already open in main view"
                                class="inline-flex h-6 items-center gap-1 rounded-lg border border-accent/30 bg-accent-subtle px-2 text-2xs font-medium text-accent shrink-0 mr-auto select-none"
                              >
                                <Iconify icon="lucide:eye" size={11} class="shrink-0" />
                                <span>Viewing</span>
                              </span>
                            </Show>
                          </Show>
                          <button
                            type="button"
                            ref={press}
                            data-swarm-approval-deny={pa.callId}
                            data-rc-tip={`Deny ${pa.tool} for ${workerLabel()}`}
                            onClick={() => sub!.respondChildApproval(pa, "deny", false)}
                            class="ui-button ui-button-secondary ui-button-xs"
                          >
                            <span class="ui-button-label">Deny</span>
                          </button>
                          <button
                            type="button"
                            ref={press}
                            data-swarm-approval-allow={pa.callId}
                            data-rc-tip={`Allow ${pa.tool} once for ${workerLabel()}`}
                            onClick={() => sub!.respondChildApproval(pa, "once", false)}
                            class="ui-button ui-button-xs rc-swarm-accent-btn"
                          >
                            <span class="ui-button-label">Allow</span>
                          </button>
                        </div>
                      </div>
                    );
                  }}
                </For>
              </div>
            </Show>

            {/* Worker quota errors with 1-click Switch model */}
            <Show when={quotaMemberNames().length > 0}>
              <div class="space-y-1.5">
                <For each={quotaMemberNames()}>
                  {(memberName) => {
                    const member = () => quotaMemberByName().get(memberName);
                    return (
                      <Show when={member()}>
                        {(resolved) => (
                          <div
                            data-swarm-quota-error={memberName}
                            class="rounded-control border border-warning/35 bg-warning-subtle/50 px-3 py-2 flex items-center gap-2.5 flex-wrap"
                          >
                            <Iconify icon="lucide:triangle-alert" size={13} class="text-warning shrink-0" />
                            <div class="min-w-0 flex-1">
                              <div class="flex items-center gap-1.5 text-xs">
                                <SwarmAntAvatar
                                  name={memberName}
                                  isCoordinator={resolved().role === "coordinator"}
                                  state="error"
                                  variant="inline"
                                  size="sm"
                                />
                                <span class="font-medium text-fg">{memberName}</span>
                                <span class="text-2xs text-fg-muted truncate">
                                  {shortModelLabel(resolved().model, resolved().modelDisplayName, composer?.models?.())}
                                </span>
                              </div>
                              <p class="text-2xs text-fg-secondary leading-snug [overflow-wrap:anywhere]">
                                {resolved().lastError || "Model quota exhausted — switch model to resume."}
                              </p>
                            </div>
                            <button
                              type="button"
                              ref={press}
                              data-swarm-quota-switch={memberName}
                              data-rc-tip={`Switch model for ${memberName}`}
                              onClick={() => openSwitchModelFor(memberName)}
                              class="ui-button ui-button-secondary ui-button-xs shrink-0"
                            >
                              <span class="ui-button-label">Switch model</span>
                            </button>
                          </div>
                        )}
                      </Show>
                    );
                  }}
                </For>
              </div>
            </Show>
          </section>
        </Show>

        {/* 4. Grouped Threads / Workstreams */}
        <section class="space-y-2">
          <div class="flex items-center justify-between px-0.5">
            <h4 class="text-xs font-medium text-fg-secondary">Workstreams</h4>
            <span class="font-mono text-2xs text-fg-muted tabular-nums">
              {progress()!.threads.length}
            </span>
          </div>
          <Show
            when={progress()!.threads.length > 0}
            fallback={
              <div class="rc-swarm-card px-3.5 py-3 text-xs text-fg-muted">
                No workstreams yet. Workers spawned by the coordinator will appear here.
              </div>
            }
          >
            <div class="space-y-2">
              <For each={threadIds()}>
                {(threadId, idx) => {
                  const thread = () => threadById().get(threadId);
                  return (
                    <Show when={thread()}>
                      {(resolved) => (
                        <ThreadGroupCard
                          thread={resolved()}
                          defaultOpen={resolved().status !== "done" || idx() < 2}
                          activeSessionId={session?.activeSessionId}
                          pendingApprovals={swarmApprovals}
                          onInspectWorker={(name) => swarm.inspectMember(name)}
                          onJumpSeq={(seq) => void swarm.openAtSeq(seq)}
                        />
                      )}
                    </Show>
                  );
                }}
              </For>
            </div>
          </Show>
        </section>

        {/* 5. Screenshot Timeline (renders when >= 1 worker screenshot exists) */}
        <Show when={screenshots().length >= 1}>
          <section data-swarm-screenshot-timeline class="space-y-2">
            <div class="flex items-center justify-between px-0.5">
              <div class="flex items-center gap-1.5">
                <Iconify icon="lucide:images" size={13} class="text-fg-muted shrink-0" />
                <h4 class="text-xs font-medium text-fg-secondary">Screenshots</h4>
              </div>
              <span class="font-mono text-2xs text-fg-muted tabular-nums">
                {screenshots().length} {screenshots().length === 1 ? "frame" : "frames"}
              </span>
            </div>
            <div data-no-drag="" class="rc-swarm-shot-strip">
              <For each={screenshotKeys()}>
                {(key, idx) => {
                  const shot = () => screenshotByKey().get(key);
                  return (
                    <Show when={shot()}>
                      {(resolved) => <ScreenshotReelCard shot={resolved()} index={idx()} />}
                    </Show>
                  );
                }}
              </For>
            </div>
          </section>
        </Show>
      </div>
    </Show>
  );
}
