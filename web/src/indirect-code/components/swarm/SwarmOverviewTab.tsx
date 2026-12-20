import { createEffect, createMemo, createSignal, For, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge } from "../../../ds/components/controls";
import { Collapse } from "../../../ds/components/overlay";
import { RollingNumber } from "../../../ds/components/rolling-number";
import { press } from "../../../ds/motion/press";
import { ComposerCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { PendingApproval, SwarmMember, SwarmScreenshotRef, SwarmStateSnapshot } from "../../types";
import {
  arrayShallowEqual,
  authorToneVar,
  deriveSwarmProgress,
  formatBoardTimestampFull,
  formatProgressTimestamp,
  shortModelLabel,
  tasksDoneAtSeq,
  type DerivedSwarmProgress,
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

function ProgressScreenshotCard(props: {
  snap: () => SwarmStateSnapshot;
  progress: () => DerivedSwarmProgress;
  screenshots: () => SwarmScreenshotRef[];
  onJumpSeq: (seq: number) => void;
}) {
  const swarm = useContext(SwarmCtx);
  const [selectedIdx, setSelectedIdx] = createSignal(Math.max(0, props.screenshots().length - 1));
  const [pinnedLatest, setPinnedLatest] = createSignal(true);
  const [comparing, setComparing] = createSignal(false);
  const [splitPct, setSplitPct] = createSignal(50);

  let lastSwarmKey = "";
  let prevCount = props.screenshots().length;
  let scrubberEl: HTMLDivElement | undefined;
  let compareStageEl: HTMLDivElement | undefined;
  let activeDragCleanup: (() => void) | null = null;

  onCleanup(() => {
    activeDragCleanup?.();
    activeDragCleanup = null;
  });

  // Follow newly arriving frames while pinned to latest; clamp if list shrinks or swarm switches.
  createEffect(() => {
    const sw = props.snap();
    const list = props.screenshots();
    const swarmKey = sw.swarmId || sw.title || "";
    const last = Math.max(0, list.length - 1);
    if (swarmKey !== lastSwarmKey) {
      lastSwarmKey = swarmKey;
      prevCount = list.length;
      setSelectedIdx(last);
      setPinnedLatest(true);
      setComparing(false);
      setSplitPct(50);
      return;
    }
    if (list.length < 2 && comparing()) {
      setComparing(false);
    }
    if (list.length !== prevCount) {
      prevCount = list.length;
      if (pinnedLatest() || selectedIdx() > last) {
        setSelectedIdx(last);
        setPinnedLatest(true);
      }
    } else if (selectedIdx() > last) {
      setSelectedIdx(last);
    }
  });

  const lastIdx = createMemo(() => Math.max(0, props.screenshots().length - 1));
  const clampedIdx = createMemo(() => Math.min(Math.max(0, selectedIdx()), lastIdx()));
  const activeShot = createMemo(() => props.screenshots()[clampedIdx()]);
  const canCompare = createMemo(() => props.screenshots().length >= 2);
  const compareLeftIdx = createMemo(() => (clampedIdx() < lastIdx() ? clampedIdx() : 0));
  const compareRightIdx = createMemo(() => lastIdx());
  const compareLeftShot = createMemo(() => props.screenshots()[compareLeftIdx()]);
  const compareRightShot = createMemo(() => props.screenshots()[compareRightIdx()]);

  // Eagerly ensure the active frame, its immediate neighbors, and the compare partner are fetched.
  createEffect(() => {
    if (!swarm) return;
    const list = props.screenshots();
    if (list.length === 0) return;
    const idx = clampedIdx();
    const indices = new Set<number>([idx, Math.max(0, idx - 1), Math.min(list.length - 1, idx + 1), list.length - 1]);
    if (comparing()) {
      indices.add(compareLeftIdx());
      indices.add(compareRightIdx());
    }
    for (const i of indices) {
      const p = list[i]?.path;
      if (p) swarm.ensureScreenshot(p);
    }
  });

  const selectIndex = (next: number) => {
    const last = lastIdx();
    const clamped = Math.min(Math.max(0, next), last);
    setSelectedIdx(clamped);
    setPinnedLatest(clamped === last);
  };

  const activeUrl = () => {
    const p = activeShot()?.path;
    return p ? swarm?.screenshotUrl(p) : undefined;
  };
  const activeLoading = () => {
    const p = activeShot()?.path;
    return p ? (swarm?.screenshotLoading(p) ?? false) : false;
  };
  const activeError = () => {
    const p = activeShot()?.path;
    return p ? (swarm?.screenshotError(p) || "") : "";
  };

  const compareLeftUrl = () => {
    const p = compareLeftShot()?.path;
    return p ? swarm?.screenshotUrl(p) : undefined;
  };
  const compareLeftError = () => {
    const p = compareLeftShot()?.path;
    return p ? (swarm?.screenshotError(p) || "") : "";
  };
  const compareRightUrl = () => {
    const p = compareRightShot()?.path;
    return p ? swarm?.screenshotUrl(p) : undefined;
  };
  const compareRightError = () => {
    const p = compareRightShot()?.path;
    return p ? (swarm?.screenshotError(p) || "") : "";
  };

  const tasksDoneLabel = createMemo(() => {
    const shot = activeShot();
    const prog = props.progress();
    const total = prog.totalCount;
    if (total <= 0) return "";
    const allowedWorkers = new Set(prog.workerOutcomes.keys());
    const done = shot
      ? tasksDoneAtSeq(props.snap(), shot.seq, prog.doneCount, total, allowedWorkers)
      : prog.doneCount;
    return `${done} of ${total} ${total === 1 ? "task" : "tasks"} done`;
  });

  const compareButtonLabel = createMemo(() => {
    if (comparing()) return "Single view";
    return clampedIdx() < lastIdx() ? "Compare with now" : "Compare with first";
  });

  const indexFromScrubberX = (clientX: number): number => {
    const el = scrubberEl;
    const count = props.screenshots().length;
    if (!el || count <= 1) return 0;
    const rect = el.getBoundingClientRect();
    const pad = 8;
    const span = Math.max(1, rect.width - pad * 2);
    const ratio = Math.min(1, Math.max(0, (clientX - rect.left - pad) / span));
    return Math.round(ratio * (count - 1));
  };

  const startScrub = (e: PointerEvent) => {
    if (e.button !== 0 || props.screenshots().length <= 1) return;
    e.preventDefault();
    scrubberEl?.focus({ preventScroll: true });
    activeDragCleanup?.();
    const target = e.currentTarget as HTMLElement;
    selectIndex(indexFromScrubberX(e.clientX));
    try {
      target.setPointerCapture(e.pointerId);
    } catch {}
    const onMove = (ev: PointerEvent) => selectIndex(indexFromScrubberX(ev.clientX));
    const cleanup = () => {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", cleanup);
      window.removeEventListener("pointercancel", cleanup);
      if (activeDragCleanup === cleanup) activeDragCleanup = null;
    };
    activeDragCleanup = cleanup;
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", cleanup);
    window.addEventListener("pointercancel", cleanup);
  };

  const updateCompareSplit = (clientX: number) => {
    const el = compareStageEl;
    if (!el) return;
    const rect = el.getBoundingClientRect();
    if (rect.width <= 0) return;
    const pct = ((clientX - rect.left) / rect.width) * 100;
    setSplitPct(Math.min(96, Math.max(4, Math.round(pct * 10) / 10)));
  };

  const startCompareDrag = (e: PointerEvent) => {
    if (e.button !== 0) return;
    e.preventDefault();
    e.stopPropagation();
    activeDragCleanup?.();
    const target = e.currentTarget as HTMLElement;
    updateCompareSplit(e.clientX);
    try {
      target.setPointerCapture(e.pointerId);
    } catch {}
    const onMove = (ev: PointerEvent) => updateCompareSplit(ev.clientX);
    const cleanup = () => {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", cleanup);
      window.removeEventListener("pointercancel", cleanup);
      if (activeDragCleanup === cleanup) activeDragCleanup = null;
    };
    activeDragCleanup = cleanup;
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", cleanup);
    window.addEventListener("pointercancel", cleanup);
  };

  const handleCompareKeyDown = (e: KeyboardEvent) => {
    const step = e.shiftKey ? 10 : 5;
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      e.preventDefault();
      setSplitPct((p) => Math.max(4, Math.round((p - step) * 10) / 10));
    } else if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      e.preventDefault();
      setSplitPct((p) => Math.min(96, Math.round((p + step) * 10) / 10));
    } else if (e.key === "Home") {
      e.preventDefault();
      setSplitPct(4);
    } else if (e.key === "End") {
      e.preventDefault();
      setSplitPct(96);
    }
  };

  const handleScrubberKeyDown = (e: KeyboardEvent) => {
    const count = props.screenshots().length;
    if (count <= 1) return;
    if (e.key === "ArrowLeft" || e.key === "ArrowDown") {
      e.preventDefault();
      selectIndex(clampedIdx() - 1);
    } else if (e.key === "ArrowRight" || e.key === "ArrowUp") {
      e.preventDefault();
      selectIndex(clampedIdx() + 1);
    } else if (e.key === "Home") {
      e.preventDefault();
      selectIndex(0);
    } else if (e.key === "End") {
      e.preventDefault();
      selectIndex(lastIdx());
    }
  };

  const showDiscreteDots = createMemo(() => props.screenshots().length <= 24);
  const continuousPct = createMemo(() => {
    const last = lastIdx();
    return last <= 0 ? 50 : (clampedIdx() / last) * 100;
  });

  return (
    <Show when={activeShot()}>
      {(shot) => (
        <section data-swarm-screenshot-timeline class="rc-swarm-card p-3.5 space-y-3">
          {/* Header: PROGRESS + timestamp + Compare with now */}
          <div class="flex items-center justify-between gap-2 min-w-0">
            <div class="flex items-center gap-2 min-w-0">
              <span class="text-xs font-medium tracking-wide text-fg-secondary shrink-0">
                Progress
              </span>
              <Show when={shot().time}>
                <span
                  data-swarm-progress-time
                  data-rc-tip={formatBoardTimestampFull(shot().time)}
                  class="text-xs text-fg-muted tabular-nums truncate"
                >
                  {formatProgressTimestamp(shot().time)}
                </span>
              </Show>
            </div>
            <Show when={canCompare()}>
              <button
                type="button"
                ref={press}
                data-swarm-progress-compare
                aria-pressed={comparing()}
                onClick={() => {
                  setComparing((v) => !v);
                  setSplitPct(50);
                }}
                class={`rounded-control border px-2.5 py-1 text-xs font-medium transition-colors cursor-pointer shrink-0 ${
                  comparing()
                    ? "border-accent/40 bg-accent-subtle text-accent"
                    : "border-border bg-surface-subtle text-fg-secondary hover:bg-surface-muted hover:border-border-strong hover:text-fg"
                }`}
              >
                {compareButtonLabel()}
              </button>
            </Show>
          </div>

          {/* Large 16:9 Hero Stage (single frame or inline before/now split compare) */}
          <div
            ref={compareStageEl}
            data-swarm-progress-stage
            class="group/progress-stage relative aspect-video w-full overflow-hidden rounded-control border border-border-subtle bg-surface-subtle select-none"
          >
            <Show
              when={comparing() && canCompare()}
              fallback={
                <>
                  <button
                    type="button"
                    data-swarm-progress-hero
                    onClick={() => swarm?.openLightbox(clampedIdx())}
                    aria-label={shot().caption || `Open screenshot ${clampedIdx() + 1} of ${props.screenshots().length}`}
                    class="flex h-full w-full items-center justify-center cursor-zoom-in focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-accent"
                  >
                    <Show
                      when={activeUrl()}
                      fallback={
                        <Show
                          when={activeError()}
                          fallback={
                            <div class="flex items-center gap-2 text-xs text-fg-muted">
                              <NeuralMatrixLoader size={13} class="text-accent" />
                              <span>{activeLoading() ? "Loading screenshot…" : "Loading preview…"}</span>
                            </div>
                          }
                        >
                          <div class="flex flex-col items-center gap-1.5 px-4 text-center text-xs text-fg-muted">
                            <Iconify icon="iconoven:image-x" size={18} class="text-fg-muted" />
                            <span>{activeError()}</span>
                          </div>
                        </Show>
                      }
                    >
                      {(src) => (
                        <img
                          src={src()}
                          alt={shot().caption || `Screenshot by ${shot().agent}`}
                          class="h-full w-full object-contain"
                        />
                      )}
                    </Show>
                  </button>

                  {/* Top-left frame counter badge (e.g. 10 / 13) */}
                  <span
                    data-swarm-progress-counter
                    class="rc-swarm-stage-pill pointer-events-none absolute top-2.5 left-2.5 rounded-inner px-2 py-0.5 font-mono text-2xs font-medium tabular-nums"
                  >
                    {clampedIdx() + 1} / {props.screenshots().length}
                  </span>

                  {/* Top-right fullscreen expand icon */}
                  <button
                    type="button"
                    ref={press}
                    data-swarm-progress-expand
                    data-rc-tip="Open fullscreen"
                    aria-label="Open screenshot fullscreen"
                    onClick={(e) => {
                      e.stopPropagation();
                      swarm?.openLightbox(clampedIdx());
                    }}
                    class="rc-swarm-stage-pill-btn absolute top-2.5 right-2.5 inline-flex h-7 w-7 items-center justify-center rounded-inner cursor-pointer"
                  >
                    <Iconify icon="iconoven:maximize" size={13} />
                  </button>

                  {/* Subtle prev / next hover buttons */}
                  <Show when={clampedIdx() > 0}>
                    <button
                      type="button"
                      ref={press}
                      data-swarm-progress-prev
                      aria-label="Previous screenshot"
                      onClick={(e) => {
                        e.stopPropagation();
                        selectIndex(clampedIdx() - 1);
                      }}
                      class="rc-swarm-stage-pill-btn absolute left-2.5 top-1/2 -translate-y-1/2 inline-flex h-7 w-7 items-center justify-center rounded-full opacity-0 group-hover/progress-stage:opacity-100 focus-visible:opacity-100 cursor-pointer"
                    >
                      <Iconify icon="iconoven:chevron-left" size={14} />
                    </button>
                  </Show>
                  <Show when={clampedIdx() < lastIdx()}>
                    <button
                      type="button"
                      ref={press}
                      data-swarm-progress-next
                      aria-label="Next screenshot"
                      onClick={(e) => {
                        e.stopPropagation();
                        selectIndex(clampedIdx() + 1);
                      }}
                      class="rc-swarm-stage-pill-btn absolute right-2.5 top-1/2 -translate-y-1/2 inline-flex h-7 w-7 items-center justify-center rounded-full opacity-0 group-hover/progress-stage:opacity-100 focus-visible:opacity-100 cursor-pointer"
                    >
                      <Iconify icon="iconoven:chevron-right" size={14} />
                    </button>
                  </Show>
                </>
              }
            >
              {/* Inline Before vs Now Interactive Split Comparison */}
              <div
                data-swarm-progress-compare-stage
                data-no-drag=""
                onPointerDown={startCompareDrag}
                class="relative h-full w-full cursor-ew-resize"
              >
                <Show
                  when={compareRightUrl()}
                  fallback={
                    <Show
                      when={compareRightError()}
                      fallback={
                        <div class="flex h-full w-full items-center justify-center text-xs text-fg-muted">
                          <NeuralMatrixLoader size={13} class="text-accent mr-1.5" />
                          <span>Loading latest…</span>
                        </div>
                      }
                    >
                      <div class="flex h-full w-full flex-col items-center justify-center gap-1.5 px-4 text-center text-xs text-fg-muted">
                        <Iconify icon="iconoven:image-x" size={18} class="text-fg-muted" />
                        <span>{compareRightError()}</span>
                      </div>
                    </Show>
                  }
                >
                  {(src) => (
                    <img
                      src={src()}
                      alt={compareRightShot()?.caption || "Latest screenshot"}
                      class="h-full w-full object-contain pointer-events-none"
                    />
                  )}
                </Show>

                <div
                  class="absolute inset-0 bg-surface-subtle pointer-events-none"
                  style={{ "clip-path": `inset(0 ${100 - splitPct()}% 0 0)` }}
                >
                  <Show
                    when={compareLeftUrl()}
                    fallback={
                      <Show
                        when={compareLeftError()}
                        fallback={
                          <div class="flex h-full w-full items-center justify-center text-xs text-fg-muted">
                            <NeuralMatrixLoader size={13} class="text-accent mr-1.5" />
                            <span>Loading frame…</span>
                          </div>
                        }
                      >
                        <div class="flex h-full w-full flex-col items-center justify-center gap-1.5 px-4 text-center text-xs text-fg-muted">
                          <Iconify icon="iconoven:image-x" size={18} class="text-fg-muted" />
                          <span>{compareLeftError()}</span>
                        </div>
                      </Show>
                    }
                  >
                    {(src) => (
                      <img
                        src={src()}
                        alt={compareLeftShot()?.caption || "Earlier screenshot"}
                        class="h-full w-full object-contain"
                      />
                    )}
                  </Show>
                </div>

                {/* Draggable + keyboard-accessible split divider */}
                <div
                  role="slider"
                  tabIndex={0}
                  data-swarm-compare-slider
                  aria-label="Compare before and now split position"
                  aria-valuemin={4}
                  aria-valuemax={96}
                  aria-valuenow={Math.round(splitPct())}
                  onKeyDown={handleCompareKeyDown}
                  class="rc-swarm-compare-divider absolute top-0 bottom-0 w-0.5 -translate-x-1/2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
                  style={{ left: `${splitPct()}%` }}
                >
                  <span class="rc-swarm-compare-handle absolute top-1/2 left-1/2 -translate-x-1/2 -translate-y-1/2 inline-flex h-7 w-7 items-center justify-center rounded-full">
                    <Iconify icon="iconoven:chevrons-left-right" size={13} />
                  </span>
                </div>

                {/* Before / Now corner labels */}
                <span class="rc-swarm-stage-pill pointer-events-none absolute top-2.5 left-2.5 rounded-inner px-2 py-0.5 font-mono text-2xs font-medium tabular-nums">
                  {compareLeftIdx() + 1} / {props.screenshots().length}
                </span>
                <div class="absolute top-2.5 right-2.5 flex items-center gap-1.5">
                  <span class="rc-swarm-stage-pill pointer-events-none rounded-inner px-2 py-0.5 font-mono text-2xs font-medium">
                    Now ({compareRightIdx() + 1}/{props.screenshots().length})
                  </span>
                  <button
                    type="button"
                    ref={press}
                    data-swarm-progress-expand
                    data-rc-tip="Open fullscreen"
                    aria-label="Open screenshot fullscreen"
                    onPointerDown={(e) => e.stopPropagation()}
                    onClick={(e) => {
                      e.stopPropagation();
                      swarm?.openLightbox(clampedIdx());
                    }}
                    class="rc-swarm-stage-pill-btn inline-flex h-7 w-7 items-center justify-center rounded-inner cursor-pointer"
                  >
                    <Iconify icon="iconoven:maximize" size={13} />
                  </button>
                </div>
              </div>
            </Show>
          </div>

          {/* Caption + task progress subtitle */}
          <div class="space-y-0.5 min-w-0">
            <div class="flex items-start justify-between gap-2 min-w-0">
              <p
                data-swarm-progress-caption
                class="text-[13px] font-medium text-fg leading-snug min-w-0 flex-1 [overflow-wrap:anywhere]"
              >
                {shot().caption || "Captured view"}
              </p>
              <Show when={shot().seq > 0}>
                <button
                  type="button"
                  ref={press}
                  data-swarm-progress-seq={shot().seq}
                  data-rc-tip={`Jump to #${shot().seq} by ${shot().agent} on Swarm Board`}
                  onClick={() => props.onJumpSeq(shot().seq)}
                  class="shrink-0 inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-muted hover:border-border-strong hover:text-fg transition-colors tabular-nums cursor-pointer"
                >
                  <span>#{shot().seq}</span>
                </button>
              </Show>
            </div>
            <Show when={tasksDoneLabel()}>
              <p data-swarm-progress-tasks class="text-xs text-fg-muted tabular-nums">
                {tasksDoneLabel()}
              </p>
            </Show>
          </div>

          {/* Horizontal timeline scrubber track with discrete dots + active pill thumb */}
          <Show
            when={props.screenshots().length > 1}
            fallback={
              <div data-no-drag="" data-swarm-progress-scrubber class="relative flex items-center justify-center w-full min-h-5">
                <div aria-hidden="true" class="rc-swarm-scrubber-rail" />
                <span
                  data-swarm-shot-card={0}
                  data-active="true"
                  class="relative h-4 w-2 rounded-full bg-fg shadow-xs"
                />
              </div>
            }
          >
            <div
              ref={scrubberEl}
              data-no-drag=""
              data-swarm-progress-scrubber
              role="slider"
              tabIndex={0}
              aria-label="Progress screenshot timeline"
              aria-valuemin={1}
              aria-valuemax={props.screenshots().length}
              aria-valuenow={clampedIdx() + 1}
              aria-valuetext={`${clampedIdx() + 1} of ${props.screenshots().length}: ${shot().caption || "Captured view"}`}
              onPointerDown={startScrub}
              onKeyDown={handleScrubberKeyDown}
              class="rc-swarm-scrubber focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent rounded-inner"
            >
              <div aria-hidden="true" class="rc-swarm-scrubber-rail" />
              <Show
                when={showDiscreteDots()}
                fallback={
                  <div class="relative mx-2 flex-1 h-5">
                    <span
                      data-swarm-shot-card={clampedIdx()}
                      data-active="true"
                      class="absolute top-1/2 -translate-y-1/2 -translate-x-1/2 h-4 w-2 rounded-full bg-fg shadow-xs pointer-events-none"
                      style={{ left: `${continuousPct()}%` }}
                    />
                  </div>
                }
              >
                <div class="relative flex w-full items-center justify-between">
                  <For each={props.screenshots()}>
                    {(item, idx) => {
                      const isActive = () => idx() === clampedIdx();
                      return (
                        <button
                          type="button"
                          tabIndex={-1}
                          data-swarm-shot-card={idx()}
                          data-active={isActive() ? "true" : undefined}
                          data-rc-tip={`${idx() + 1}/${props.screenshots().length} · ${item.caption || "Captured view"}`}
                          aria-label={`View screenshot ${idx() + 1} of ${props.screenshots().length}`}
                          onClick={(e) => {
                            e.stopPropagation();
                            selectIndex(idx());
                          }}
                          class="group/dot relative flex h-6 w-4 items-center justify-center cursor-pointer"
                        >
                          <span
                            class={`rc-swarm-scrubber-dot rounded-full ${
                              isActive()
                                ? "h-4 w-2 bg-fg shadow-xs"
                                : "h-1.5 w-1.5 bg-fg-muted/50 group-hover/dot:bg-fg-secondary group-hover/dot:scale-125"
                            }`}
                          />
                        </button>
                      );
                    }}
                  </For>
                </div>
              </Show>
            </div>
          </Show>
        </section>
      )}
    </Show>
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
            icon="iconoven:chevron-right"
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
                        <Iconify icon="iconoven:arrow-up-right" size={11} class="shrink-0" />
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
                      <Iconify icon="iconoven:radio" size={11} class="shrink-0" />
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
                    <Iconify icon="iconoven:message-text" size={13} class="text-accent mt-0.5 shrink-0" />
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
                      <Iconify icon="iconoven:send" size={11} class="shrink-0" />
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
                          <Iconify icon="iconoven:shield-alert" size={13} class="text-warning shrink-0" />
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
                                  <Iconify icon="iconoven:eye" size={11} class="shrink-0" />
                                  <span class="ui-button-label">Preview</span>
                                </button>
                              }
                            >
                              <span
                                data-swarm-approval-viewing={pa.callId}
                                data-rc-tip="Already open in main view"
                                class="inline-flex h-6 items-center gap-1 rounded-lg border border-accent/30 bg-accent-subtle px-2 text-2xs font-medium text-accent shrink-0 mr-auto select-none"
                              >
                                <Iconify icon="iconoven:eye" size={11} class="shrink-0" />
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
                            <Iconify icon="iconoven:alert-triangle" size={13} class="text-warning shrink-0" />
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

        {/* 4. Progress Screenshot Timeline (renders prominently when >= 1 screenshot exists) */}
        <Show when={screenshots().length >= 1}>
          <ProgressScreenshotCard
            snap={() => snap()!}
            progress={() => progress()!}
            screenshots={screenshots}
            onJumpSeq={(seq) => void swarm.openAtSeq(seq)}
          />
        </Show>

        {/* 5. Grouped Threads / Workstreams */}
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
      </div>
    </Show>
  );
}
