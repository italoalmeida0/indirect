import { createEffect, createMemo, createSignal, For, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { GoalCtx, useHost, useSession } from "../../ctx";
import { baseNameOf } from "../../transcript";
import { FileIcon } from "../../presentation";
import type { GoalJudgeRecord, GoalPhase } from "../../types";
import {
  formatGoalCompactRemaining,
  formatGoalRemaining,
  goalPhaseLabel,
  goalRemainingFraction,
  isGoalDeadlineWarning,
} from "../../utils/goalEvents";

function phaseGlyph(phase: GoalPhase, wrapUpRequested?: boolean): { icon: string; tone: string } {
  switch (phase) {
    case "clarifying":
      return { icon: "iconoven:target", tone: "text-info" };
    case "active":
      return wrapUpRequested
        ? { icon: "iconoven:timer-reset", tone: "text-warning" }
        : { icon: "iconoven:target", tone: "text-info" };
    case "paused":
      return { icon: "iconoven:pause-circle", tone: "text-fg-muted" };
    case "blocked":
      return { icon: "iconoven:alert-triangle", tone: "text-warning" };
    case "time_limited":
      return { icon: "iconoven:clock-alert", tone: "text-warning" };
    case "complete":
      return { icon: "iconoven:check-circle", tone: "text-success" };
  }
}

function phaseBadgeTone(phase: GoalPhase, wrapUpRequested?: boolean): string {
  switch (phase) {
    case "clarifying":
      return "text-info";
    case "active":
      return wrapUpRequested ? "text-warning" : "text-info";
    case "paused":
      return "text-fg-secondary";
    case "blocked":
    case "time_limited":
      return "text-warning";
    case "complete":
      return "text-success";
  }
}

const GOAL_EXTEND_30M_MS = 30 * 60_000;
const GOAL_EXTEND_1H_MS = 60 * 60_000;

function judgeVerdictMeta(verdict: string): { label: string; cls: string } {
  switch (verdict.toLowerCase()) {
    case "complete":
      return {
        label: "Complete",
        cls: "border-[color-mix(in_oklab,var(--success)_32%,var(--border))] bg-success-subtle text-success",
      };
    case "blocked":
      return {
        label: "Blocked",
        cls: "border-[color-mix(in_oklab,var(--warning)_35%,var(--border))] bg-warning-subtle text-warning",
      };
    case "wait":
      return {
        label: "Wait",
        cls: "border-border bg-surface-muted text-fg-secondary",
      };
    default:
      return {
        label: "Continue",
        cls: "border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle text-info",
      };
  }
}

function formatDeadlineClock(deadlineAt: number): string {
  try {
    const d = new Date(deadlineAt);
    const sameDay = d.toDateString() === new Date().toDateString();
    return sameDay
      ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
      : d.toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  } catch {
    return "";
  }
}

function JudgeHistoryCard(props: { rec: GoalJudgeRecord; maxRounds: number }) {
  const meta = () => judgeVerdictMeta(props.rec.verdict);
  const missing = () => props.rec.missingItems ?? [];
  const files = () => props.rec.checkedFiles ?? [];

  return (
    <div
      data-goal-judge-round={props.rec.round}
      class="rounded-inner border border-border bg-surface-subtle px-2.5 py-2 space-y-1.5 text-xs"
    >
      <div class="flex items-center justify-between gap-2">
        <div class="flex items-center gap-1.5 min-w-0">
          <span class="font-mono text-2xs font-medium text-fg-secondary tabular-nums">
            Round {props.rec.round}/{props.maxRounds}
          </span>
          <span
            class={`inline-flex items-center rounded-pill border px-1.5 py-px text-2xs font-medium leading-tight ${meta().cls}`}
          >
            {meta().label}
          </span>
        </div>
        <Show when={props.rec.at > 0}>
          <span class="font-mono text-2xs text-fg-muted tabular-nums shrink-0">
            {formatDeadlineClock(props.rec.at)}
          </span>
        </Show>
      </div>
      <Show when={props.rec.reason}>
        <p class="text-xs text-fg leading-snug break-words">{props.rec.reason}</p>
      </Show>
      <Show when={props.rec.feedback}>
        <p class="text-xs text-fg-secondary leading-snug break-words">{props.rec.feedback}</p>
      </Show>
      <Show when={missing().length > 0}>
        <ul class="space-y-0.5 pl-3.5 list-disc text-xs text-fg-secondary">
          <For each={missing()}>
            {(item) => <li class="break-words leading-snug">{item}</li>}
          </For>
        </ul>
      </Show>
      <Show when={files().length > 0}>
        <div class="flex flex-wrap items-center gap-1 pt-0.5">
          <For each={files()}>
            {(file) => (
              <span
                data-rc-tip={file}
                class="inline-flex items-center gap-1 rounded-xs border border-border bg-surface px-1.5 py-0.5 font-mono text-2xs text-fg-secondary max-w-full"
              >
                <FileIcon path={file} size={11} />
                <span class="truncate max-w-[14rem]">{baseNameOf(file) || file}</span>
              </span>
            )}
          </For>
        </div>
      </Show>
    </div>
  );
}

/**
 * Tucked Goal Mode tab rising directly from behind the composer's top edge.
 *
 * Strictly fixed 30px visible single-row strip (+ hidden `--radius-surface`
 * tuck apron behind `.rc-composer`) across all phases and inline edit mode,
 * with an upward-anchored details drawer (`position: absolute; z-30`) so
 * toggling Goal phases or inspecting details shifts `.rc-composer` by 0.0px.
 */
export function GoalBar() {
  const goalCtx = useContext(GoalCtx);
  const s = useSession();
  const h = useHost();

  const [editPrompt, setEditPrompt] = createSignal("");
  const [editTime, setEditTime] = createSignal("");
  const [clearDeadlineDraft, setClearDeadlineDraft] = createSignal(false);
  const [progressOverride, setProgressOverride] = createSignal<boolean | null>(null);

  let containerRef: HTMLDivElement | undefined;
  let editInputRef: HTMLInputElement | undefined;

  // Helpers declared strictly ABOVE memos (Solid TDZ discipline).
  const goal = () => (!s.draftMode() && !s.isChildView?.() ? goalCtx?.visibleGoal() ?? null : null);
  const connected = () => h.wsOpen() && h.activeHost()?.status === "online";
  const isBusy = () => Boolean(goalCtx?.pendingOp());
  const phase = (): GoalPhase | null => goal()?.phase ?? null;
  const objectiveText = () => {
    const g = goal();
    if (!g) return "";
    return (g.objective || g.rawPrompt || "").replace(/\s+/g, " ").trim();
  };
  const hasDeadline = () => {
    const g = goal();
    return Boolean(g && typeof g.deadlineAt === "number" && g.deadlineAt > 0);
  };
  const remainingMs = () => goalCtx?.remainingMs() ?? 0;
  const remainingFrac = createMemo(() => {
    const g = goal();
    if (!g || !hasDeadline()) return null;
    return goalRemainingFraction(g.deadlineAt, g.totalDurationMs, goalCtx?.nowMs() ?? Date.now());
  });
  const deadlineWarning = createMemo(() => {
    const g = goal();
    if (!g || !hasDeadline()) return false;
    if (g.phase === "time_limited" || g.wrapUpRequested) return true;
    return isGoalDeadlineWarning(g.deadlineAt, g.totalDurationMs, goalCtx?.nowMs() ?? Date.now());
  });
  const showCountdownInStrip = () => {
    const p = phase();
    return hasDeadline() && (p === "active" || p === "clarifying" || p === "paused" || p === "blocked");
  };
  const maxRounds = () => {
    const g = goal();
    return g?.maxJudgeRounds && g.maxJudgeRounds > 0 ? g.maxJudgeRounds : 40;
  };
  const judgeRounds = () => goal()?.judgeRounds ?? 0;
  const canQuickExtend = () => {
    const p = phase();
    return p === "active" || p === "paused" || p === "blocked" || p === "time_limited";
  };

  // Prefill edit draft cleanly whenever edit mode opens.
  let wasEditing = false;
  createEffect(() => {
    const editingNow = Boolean(goalCtx?.editing());
    const g = goal();
    if (editingNow && !wasEditing && g) {
      setEditPrompt(g.objective || g.rawPrompt || "");
      setEditTime("");
      setClearDeadlineDraft(false);
      queueMicrotask(() => {
        editInputRef?.focus();
        editInputRef?.select();
      });
    }
    wasEditing = editingNow;
  });

  // Reset collapsible progress timeline when goal identity changes.
  let lastGoalId = "";
  createEffect(() => {
    const gid = goal()?.id || "";
    if (gid !== lastGoalId) {
      lastGoalId = gid;
      setProgressOverride(null);
    }
  });

  // Close drawer on Escape or outside pointerdown (zero self-close loops).
  createEffect(() => {
    if (!goalCtx?.drawerOpen()) return;
    if (typeof document === "undefined") return;
    const onPointerDown = (e: PointerEvent) => {
      const target = e.target as Node | null;
      if (containerRef && target && containerRef.contains(target)) return;
      goalCtx.closeDetails();
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.preventDefault();
        e.stopPropagation();
        goalCtx.closeDetails();
      }
    };
    document.addEventListener("pointerdown", onPointerDown, true);
    document.addEventListener("keydown", onKeyDown, true);
    onCleanup(() => {
      document.removeEventListener("pointerdown", onPointerDown, true);
      document.removeEventListener("keydown", onKeyDown, true);
    });
  });

  async function submitInlineEdit(e?: Event) {
    e?.preventDefault();
    if (!goalCtx || isBusy()) return;
    const promptVal = editPrompt().trim();
    const timeVal = editTime().trim();
    const clearDl = clearDeadlineDraft();
    if (!promptVal && !timeVal && !clearDl) return;
    const res = await goalCtx.setGoal({
      ...(promptVal ? { prompt: promptVal } : {}),
      ...(timeVal && !clearDl ? { timeSpec: timeVal } : {}),
      ...(clearDl ? { clearDeadline: true } : {}),
    });
    if (res.ok) {
      goalCtx.closeEdit();
      setEditTime("");
      setClearDeadlineDraft(false);
    }
    // On failure: keep editing=true + draft intact; mutationError shows in role="alert".
  }

  return (
    <Show when={goal()}>
      {(g) => {
        const glyph = () => phaseGlyph(g().phase, g().wrapUpRequested);
        const labelText = () => goalPhaseLabel(g().phase, g().wrapUpRequested);
        const labelTone = () => phaseBadgeTone(g().phase, g().wrapUpRequested);
        const criteria = () => g().completionCriteria ?? [];
        const progressNotes = () => g().progressNotes ?? [];
        const judgeHistory = () => g().judgeHistory ?? [];
        const isProgressOpen = () =>
          progressOverride() ?? (progressNotes().length <= 3 && judgeHistory().length === 0);
        const isExtendingDeadline = () => hasDeadline() || g().phase === "time_limited";
        const canSubmitEdit = () =>
          !isBusy() &&
          connected() &&
          Boolean(editPrompt().trim() || editTime().trim() || clearDeadlineDraft());

        return (
          <div
            ref={containerRef}
            data-goal-bar-container
            class="rc-goal-bar-container"
          >
            {/* Inline mutation error alert (anchored above the fixed 36px bar; never shifts composer) */}
            <Show when={goalCtx?.mutationError() && !goalCtx?.drawerOpen()}>
              <div
                role="alert"
                data-goal-error
                class="absolute left-0 right-0 bottom-[calc(100%+6px)] z-30 flex items-center gap-2 rounded-control border border-[color-mix(in_oklab,var(--danger)_34%,var(--border))] bg-surface px-2.5 py-1.5 text-xs text-danger shadow-floating"
              >
                <Iconify icon="iconoven:alert-circle" size={13} class="shrink-0" />
                <span class="min-w-0 flex-1 truncate">{goalCtx!.mutationError()}</span>
                <button
                  type="button"
                  onClick={() => goalCtx!.setMutationError("")}
                  data-rc-tip="Dismiss error"
                  aria-label="Dismiss error"
                  class="inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                >
                  <Iconify icon="iconoven:close" size={12} />
                </button>
              </div>
            </Show>

            {/* Expandable upward Goal details drawer (position: absolute so composer shifts 0.0px) */}
            <Show when={goalCtx?.drawerOpen()}>
              <section
                aria-label="Goal details"
                data-goal-drawer
                class="rc-goal-drawer absolute left-0 right-0 bottom-[calc(100%+6px)] z-30 rounded-panel border border-border bg-surface shadow-floating overflow-hidden"
              >
                {/* Drawer Header */}
                <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle px-3 py-2">
                  <div class="flex items-center gap-2 min-w-0">
                    <Iconify icon={glyph().icon} size={13} class={`shrink-0 ${glyph().tone}`} />
                    <span class={`text-xs font-medium shrink-0 ${labelTone()}`}>
                      {labelText()}
                    </span>
                    <span class="inline-flex items-center rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums shrink-0">
                      rev {g().revision}
                    </span>
                    <Show when={judgeRounds() > 0}>
                      <span class="hidden sm:inline-flex items-center font-mono text-2xs text-fg-muted tabular-nums shrink-0">
                        Judge {judgeRounds()}/{maxRounds()}
                      </span>
                    </Show>
                  </div>
                  <button
                    type="button"
                    ref={press}
                    onClick={() => goalCtx!.closeDetails()}
                    data-rc-tip="Close details"
                    aria-label="Close goal details"
                    class="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:close" size={13} />
                  </button>
                </div>

                {/* Drawer Scrollable Body */}
                <div class="max-h-80 overflow-y-auto overscroll-contain px-3 pt-3 pb-3 space-y-3 select-text">
                  <Show when={goalCtx?.mutationError()}>
                    <div
                      role="alert"
                      data-goal-error
                      class="flex items-center gap-2 rounded-inner border border-[color-mix(in_oklab,var(--danger)_34%,var(--border))] bg-danger-subtle px-2.5 py-1.5 text-xs text-danger"
                    >
                      <Iconify icon="iconoven:alert-circle" size={13} class="shrink-0" />
                      <span class="min-w-0 flex-1 break-words">{goalCtx!.mutationError()}</span>
                      <button
                        type="button"
                        onClick={() => goalCtx!.setMutationError("")}
                        aria-label="Dismiss error"
                        class="inline-flex h-5 w-5 shrink-0 items-center justify-center rounded text-danger/80 hover:text-danger cursor-pointer"
                      >
                        <Iconify icon="iconoven:close" size={12} />
                      </button>
                    </div>
                  </Show>

                  {/* Distilled Objective */}
                  <div class="space-y-1">
                    <p class="text-[13px] font-medium text-fg leading-snug break-words">
                      {g().objective || g().rawPrompt || "Goal in progress"}
                    </p>
                    <Show when={g().notes?.trim()}>
                      <p class="rounded-inner border border-border-subtle bg-surface-subtle px-2.5 py-1.5 text-xs text-fg-secondary leading-relaxed break-words">
                        {g().notes}
                      </p>
                    </Show>
                  </div>

                  {/* Live Deadline Progress Bar & Quick Time Controls */}
                  <Show when={hasDeadline() || canQuickExtend()}>
                    <div class="space-y-2 rounded-inner border border-border-subtle bg-surface-subtle px-2.5 py-2">
                      <Show
                        when={hasDeadline()}
                        fallback={
                          <div class="flex items-center justify-between gap-2 text-2xs text-fg-muted">
                            <span class="inline-flex items-center gap-1.5">
                              <Iconify icon="iconoven:infinity" size={12} class="shrink-0" />
                              <span>No time limit</span>
                            </span>
                          </div>
                        }
                      >
                        <div class="space-y-1.5">
                          <div class="flex items-center justify-between gap-2 text-2xs">
                            <span class={`inline-flex items-center gap-1.5 font-mono font-medium tabular-nums ${deadlineWarning() ? "text-warning" : "text-fg-secondary"}`}>
                              <Iconify icon="iconoven:clock" size={11} class="shrink-0" />
                              <span>
                                {g().phase === "time_limited" || remainingMs() <= 0
                                  ? "Deadline expired"
                                  : `${formatGoalRemaining(remainingMs())} remaining`}
                              </span>
                            </span>
                            <span class="font-mono text-fg-muted tabular-nums">
                              until {formatDeadlineClock(g().deadlineAt!)}
                            </span>
                          </div>
                          <Show when={remainingFrac() !== null}>
                            <div class="h-1.5 w-full overflow-hidden rounded-full bg-surface-muted">
                              <div
                                data-goal-deadline-bar
                                class={`h-full rounded-full transition-all duration-500 ${
                                  deadlineWarning()
                                    ? "bg-warning"
                                    : g().phase === "paused"
                                      ? "bg-fg-muted"
                                      : "bg-info"
                                }`}
                                style={{ width: `${Math.round((remainingFrac() ?? 0) * 100)}%` }}
                              />
                            </div>
                          </Show>
                        </div>
                      </Show>

                      <Show when={canQuickExtend()}>
                        <div class="flex flex-wrap items-center gap-1.5 pt-0.5">
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => void goalCtx!.extendGoal(GOAL_EXTEND_30M_MS)}
                            data-goal-quick-extend="30m"
                            class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-2 py-0.5 font-mono text-2xs font-medium text-fg-secondary hover:border-border-strong hover:text-fg disabled:opacity-40 transition-colors cursor-pointer"
                          >
                            {isExtendingDeadline() ? "+30m" : "Set 30m"}
                          </button>
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => void goalCtx!.extendGoal(GOAL_EXTEND_1H_MS)}
                            data-goal-quick-extend="1h"
                            class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-2 py-0.5 font-mono text-2xs font-medium text-fg-secondary hover:border-border-strong hover:text-fg disabled:opacity-40 transition-colors cursor-pointer"
                          >
                            {isExtendingDeadline() ? "+1h" : "Set 1h"}
                          </button>
                          <Show when={hasDeadline()}>
                            <button
                              type="button"
                              ref={press}
                              disabled={isBusy() || !connected()}
                              onClick={() => void goalCtx!.removeDeadline()}
                              data-goal-remove-deadline
                              class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-2 py-0.5 text-2xs text-fg-muted hover:border-border-strong hover:text-fg disabled:opacity-40 transition-colors cursor-pointer"
                            >
                              Remove deadline
                            </button>
                          </Show>
                        </div>
                      </Show>
                    </div>
                  </Show>

                  {/* Numbered Completion Criteria */}
                  <Show when={criteria().length > 0}>
                    <div class="space-y-1.5">
                      <div class="flex items-center justify-between gap-2 text-2xs font-medium text-fg-muted">
                        <span>Completion criteria</span>
                        <span class="font-mono tabular-nums">{criteria().length}</span>
                      </div>
                      <ol class="space-y-1">
                        <For each={criteria()}>
                          {(item, idx) => (
                            <li class="flex items-start gap-2 text-xs text-fg-secondary leading-snug">
                              <span class="mt-px inline-flex h-4 min-w-4 shrink-0 items-center justify-center rounded-xs bg-surface-muted px-1 font-mono text-2xs text-fg-muted tabular-nums">
                                {idx() + 1}
                              </span>
                              <span class="min-w-0 flex-1 break-words text-fg">{item}</span>
                            </li>
                          )}
                        </For>
                      </ol>
                    </div>
                  </Show>

                  {/* Progress Checkpoints Timeline */}
                  <Show when={progressNotes().length > 0}>
                    <div class="space-y-1.5">
                      <button
                        type="button"
                        onClick={() => setProgressOverride(!isProgressOpen())}
                        aria-expanded={isProgressOpen()}
                        data-goal-progress-toggle
                        class="flex w-full items-center gap-1.5 text-2xs font-medium text-fg-muted hover:text-fg transition-colors cursor-pointer"
                      >
                        <Iconify
                          icon="iconoven:chevron-right"
                          size={11}
                          class={`shrink-0 transition-transform duration-150 ${isProgressOpen() ? "rotate-90" : ""}`}
                        />
                        <span>Progress checkpoints</span>
                        <span class="font-mono tabular-nums">({progressNotes().length})</span>
                      </button>
                      <Show when={isProgressOpen()}>
                        <ul data-goal-progress-list class="space-y-1 border-l border-border pl-2.5 ml-1">
                          <For each={progressNotes()}>
                            {(note) => (
                              <li class="text-xs text-fg-secondary leading-snug break-words">
                                {note}
                              </li>
                            )}
                          </For>
                        </ul>
                      </Show>
                    </div>
                  </Show>

                  {/* Chronological Judge History */}
                  <Show when={judgeHistory().length > 0}>
                    <div class="space-y-1.5">
                      <div class="flex items-center justify-between gap-2 text-2xs font-medium text-fg-muted">
                        <span>Judge evaluations</span>
                        <span class="font-mono tabular-nums">
                          {judgeHistory().length} {judgeHistory().length === 1 ? "round" : "rounds"}
                        </span>
                      </div>
                      <div class="space-y-1.5">
                        <For each={judgeHistory()}>
                          {(rec) => <JudgeHistoryCard rec={rec} maxRounds={maxRounds()} />}
                        </For>
                      </div>
                    </div>
                  </Show>
                </div>

                {/* Drawer Footer Quick Actions */}
                <div class="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle bg-surface-subtle px-3 py-2 text-xs">
                  <div class="flex items-center gap-1.5">
                    <Show when={g().phase !== "complete"}>
                      <button
                        type="button"
                        ref={press}
                        disabled={isBusy() || !connected()}
                        onClick={() => {
                          goalCtx!.closeDetails();
                          goalCtx!.openEdit();
                        }}
                        class="inline-flex items-center gap-1 rounded-lg border border-border bg-surface px-2 py-1 text-2xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg disabled:opacity-40 transition-colors cursor-pointer"
                      >
                        <Iconify icon="iconoven:pencil" size={11} />
                        <span>Edit</span>
                      </button>
                    </Show>
                    <Show when={g().phase === "active" || g().phase === "clarifying"}>
                      <button
                        type="button"
                        ref={press}
                        disabled={isBusy() || !connected()}
                        onClick={() => void goalCtx!.pauseGoal()}
                        class="inline-flex items-center gap-1 rounded-lg border border-border bg-surface px-2 py-1 text-2xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg disabled:opacity-40 transition-colors cursor-pointer"
                      >
                        <Iconify icon="iconoven:pause" size={11} />
                        <span>Pause</span>
                      </button>
                    </Show>
                    <Show when={g().phase === "paused" || g().phase === "blocked"}>
                      <button
                        type="button"
                        ref={press}
                        disabled={isBusy() || !connected()}
                        onClick={() => void goalCtx!.resumeGoal()}
                        class="inline-flex items-center gap-1 rounded-lg border border-[color-mix(in_oklab,var(--info)_38%,var(--border))] bg-info-subtle px-2 py-1 text-2xs font-medium text-info hover:opacity-90 disabled:opacity-40 transition-opacity cursor-pointer"
                      >
                        <Iconify icon="iconoven:play" size={11} />
                        <span>Resume</span>
                      </button>
                    </Show>
                  </div>
                  <button
                    type="button"
                    ref={press}
                    disabled={isBusy() || !connected()}
                    onClick={() => void goalCtx!.clearGoal()}
                    class="inline-flex items-center gap-1 rounded-lg border border-border bg-surface px-2 py-1 text-2xs font-medium text-fg-muted hover:border-[color-mix(in_oklab,var(--danger)_35%,var(--border))] hover:bg-danger-subtle hover:text-danger disabled:opacity-40 transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:trash" size={11} />
                    <span>Clear goal</span>
                  </button>
                </div>
              </section>
            </Show>

            {/* Tucked 30px Single-Line Goal Tab Emerging From Behind Composer */}
            <div
              data-goal-bar
              data-goal-phase={g().phase}
              data-goal-wrapup={g().wrapUpRequested ? "true" : undefined}
              class="rc-goal-bar overflow-hidden transition-colors"
            >
              <div
                data-goal-bar-strip
                class="h-[30px] flex items-center gap-1.5 min-[480px]:gap-2 px-3 min-[480px]:px-3.5"
              >
                <Show
                  when={goalCtx?.editing()}
                  fallback={
                    <>
                      {/* Left/Center clickable strip opening details drawer */}
                      <button
                        type="button"
                        onClick={() => goalCtx!.toggleDetails()}
                        aria-expanded={goalCtx?.drawerOpen() ?? false}
                        aria-label={objectiveText() ? `${labelText()}: ${objectiveText()}` : labelText()}
                        data-goal-details-trigger
                        class="flex-1 min-w-0 h-full flex items-center gap-1.5 text-left cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-ring rounded-md"
                      >
                        <span
                          data-goal-phase-icon
                          data-rc-tip={labelText()}
                          class="relative inline-flex items-center justify-center shrink-0 text-[var(--rc-goal-tab-fg)]"
                        >
                          <Iconify icon={glyph().icon} size={13} class="shrink-0" />
                          <Show when={g().phase === "clarifying"}>
                            <span
                              aria-hidden="true"
                              class="rc-goal-live-dot absolute -top-0.5 -right-0.5 h-1.5 w-1.5 rounded-full bg-[var(--rc-goal-tab-fg)]"
                            />
                          </Show>
                        </span>
                        <span
                          data-goal-phase-label
                          class={`text-xs font-medium tracking-[-0.01em] shrink-0 text-[var(--rc-goal-tab-fg)] ${
                            objectiveText() ? "hidden min-[480px]:inline" : "inline"
                          }`}
                        >
                          {labelText()}
                        </span>
                        <Show when={objectiveText()}>
                          <span
                            class="hidden min-[480px]:inline text-xs text-[var(--rc-goal-tab-muted)] opacity-60 shrink-0 select-none"
                            aria-hidden="true"
                          >
                            ·
                          </span>
                          <span
                            data-goal-objective
                            data-rc-tip={objectiveText().length > 48 ? objectiveText() : undefined}
                            class="flex-1 min-w-0 truncate text-xs font-medium text-[var(--rc-goal-tab-fg)] opacity-90"
                          >
                            {objectiveText()}
                          </span>
                        </Show>
                      </button>

                      {/* Live Countdown & Judge Round Badges */}
                      <Show when={showCountdownInStrip() || judgeRounds() > 0}>
                        <div class="flex items-center gap-1 min-[480px]:gap-1.5 shrink-0">
                          <Show when={showCountdownInStrip()}>
                            <span
                              data-goal-countdown
                              data-rc-tip={`Deadline ${formatDeadlineClock(g().deadlineAt!)}`}
                              class={`inline-flex items-center gap-1 rounded-full px-1.5 py-0.5 font-mono text-[11px] font-medium leading-none tabular-nums shrink-0 ${
                                deadlineWarning() && g().phase === "active" && !g().wrapUpRequested
                                  ? "border border-[color-mix(in_oklab,var(--warning)_45%,var(--border))] bg-warning-subtle text-warning"
                                  : "rc-goal-bar-chip"
                              }`}
                            >
                              <Iconify icon="iconoven:clock" size={10} class="hidden min-[480px]:inline-flex shrink-0" />
                              <span class="min-[480px]:hidden">{formatGoalCompactRemaining(remainingMs())}</span>
                              <span class="hidden min-[480px]:inline">{formatGoalRemaining(remainingMs())}</span>
                            </span>
                          </Show>
                          <Show when={judgeRounds() > 0}>
                            <span
                              data-goal-rounds
                              data-rc-tip={`Judge round ${judgeRounds()} of ${maxRounds()}`}
                              class="hidden sm:inline-flex items-center font-mono text-[11px] font-medium text-[var(--rc-goal-tab-muted)] tabular-nums shrink-0"
                            >
                              R{judgeRounds()}
                            </span>
                          </Show>
                        </div>
                      </Show>

                      {/* Right Icon Actions (sleek 22px controls centered inside the 30px tab) */}
                      <div class="flex items-center gap-0.5 shrink-0">
                        <button
                          type="button"
                          ref={press}
                          onClick={() => goalCtx!.toggleDetails()}
                          aria-expanded={goalCtx?.drawerOpen() ?? false}
                          data-goal-toggle-details
                          data-rc-tip={goalCtx?.drawerOpen() ? "Hide details" : "Goal details"}
                          aria-label={goalCtx?.drawerOpen() ? "Hide goal details" : "Show goal details"}
                          class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md cursor-pointer"
                        >
                          <Iconify
                            icon="iconoven:chevron-up"
                            size={12}
                            class={`transition-transform duration-150 ${goalCtx?.drawerOpen() ? "rotate-180 text-[var(--rc-goal-tab-fg)]" : ""}`}
                          />
                        </button>

                        {/* time_limited: +30m quick extend (never a dead Resume button!) */}
                        <Show when={g().phase === "time_limited"}>
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => void goalCtx!.extendGoal(GOAL_EXTEND_30M_MS)}
                            data-goal-extend-30m
                            data-rc-tip="Extend deadline by 30 minutes"
                            aria-label="Extend goal deadline by 30 minutes"
                            class="rc-goal-bar-chip inline-flex h-[22px] shrink-0 items-center justify-center rounded-full px-2 font-mono text-[11px] font-medium tabular-nums hover:opacity-90 disabled:opacity-40 transition-opacity cursor-pointer"
                          >
                            +30m
                          </button>
                        </Show>

                        {/* Inline Edit (all non-complete phases) */}
                        <Show when={g().phase !== "complete"}>
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => goalCtx!.openEdit()}
                            data-goal-edit
                            data-rc-tip="Edit goal"
                            aria-label="Edit goal"
                            class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md disabled:opacity-40 cursor-pointer"
                          >
                            <Iconify icon="iconoven:pencil" size={12} />
                          </button>
                        </Show>

                        {/* Pause (active or clarifying) / Resume (paused or blocked) */}
                        <Show when={g().phase === "active" || g().phase === "clarifying"}>
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => void goalCtx!.pauseGoal()}
                            data-goal-pause
                            data-rc-tip="Pause goal"
                            aria-label="Pause goal"
                            class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md disabled:opacity-40 cursor-pointer"
                          >
                            <Iconify icon="iconoven:pause" size={12} />
                          </button>
                        </Show>
                        <Show when={g().phase === "paused" || g().phase === "blocked"}>
                          <button
                            type="button"
                            ref={press}
                            disabled={isBusy() || !connected()}
                            onClick={() => void goalCtx!.resumeGoal()}
                            data-goal-resume
                            data-rc-tip="Resume goal"
                            aria-label="Resume goal"
                            class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md disabled:opacity-40 cursor-pointer"
                          >
                            <Iconify icon="iconoven:play" size={12} />
                          </button>
                        </Show>

                        {/* Clear / Dismiss */}
                        <Show
                          when={g().phase === "complete"}
                          fallback={
                            <button
                              type="button"
                              ref={press}
                              disabled={isBusy() || !connected()}
                              onClick={() => void goalCtx!.clearGoal()}
                              data-goal-clear
                              data-rc-tip="Clear goal"
                              aria-label="Clear goal"
                              class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md disabled:opacity-40 cursor-pointer"
                            >
                              <Iconify icon="iconoven:close" size={12} />
                            </button>
                          }
                        >
                          <button
                            type="button"
                            ref={press}
                            onClick={() => goalCtx!.dismissCompleted()}
                            data-goal-dismiss
                            data-rc-tip="Dismiss"
                            aria-label="Dismiss completed goal"
                            class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md cursor-pointer"
                          >
                            <Iconify icon="iconoven:close" size={12} />
                          </button>
                        </Show>
                      </div>
                    </>
                  }
                >
                  {/* In-Place 30px Inline Edit Mode */}
                  <form
                    onSubmit={(e) => void submitInlineEdit(e)}
                    class="flex-1 min-w-0 h-full flex items-center gap-1.5"
                  >
                    <Iconify icon="iconoven:target" size={13} class="shrink-0 text-[var(--rc-goal-tab-fg)]" />
                    <input
                      ref={editInputRef}
                      type="text"
                      value={editPrompt()}
                      disabled={isBusy()}
                      onInput={(e) => setEditPrompt(e.currentTarget.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          e.preventDefault();
                          e.stopPropagation();
                          goalCtx!.closeEdit();
                        }
                      }}
                      placeholder="Update goal objective…"
                      aria-label="Goal objective"
                      data-goal-edit-input
                      class="rc-goal-bar-input flex-1 min-w-0 h-[22px] bg-transparent text-xs font-medium outline-none select-text"
                    />
                    <input
                      type="text"
                      value={clearDeadlineDraft() ? "" : editTime()}
                      disabled={isBusy() || clearDeadlineDraft()}
                      onInput={(e) => {
                        setClearDeadlineDraft(false);
                        setEditTime(e.currentTarget.value);
                      }}
                      onKeyDown={(e) => {
                        if (e.key === "Escape") {
                          e.preventDefault();
                          e.stopPropagation();
                          goalCtx!.closeEdit();
                        }
                      }}
                      placeholder={
                        clearDeadlineDraft()
                          ? "No limit"
                          : hasDeadline()
                            ? "Time (e.g. 1h)"
                            : "Duration"
                      }
                      aria-label="Goal time budget"
                      data-goal-edit-time
                      class="rc-goal-bar-chip rc-goal-bar-input w-16 min-[480px]:w-20 sm:w-24 h-[21px] shrink-0 rounded-full px-2 font-mono text-[11px] outline-none disabled:opacity-50 select-text"
                    />
                    <Show when={hasDeadline()}>
                      <button
                        type="button"
                        ref={press}
                        disabled={isBusy()}
                        aria-pressed={clearDeadlineDraft()}
                        onClick={() => {
                          const next = !clearDeadlineDraft();
                          setClearDeadlineDraft(next);
                          if (next) setEditTime("");
                        }}
                        data-goal-edit-clear-deadline
                        data-rc-tip={clearDeadlineDraft() ? "Keep current deadline" : "Clear deadline"}
                        aria-label={clearDeadlineDraft() ? "Keep current deadline" : "Clear deadline"}
                        class={`inline-flex h-[21px] shrink-0 items-center justify-center gap-1 rounded-full px-1.5 text-[11px] font-medium transition-colors cursor-pointer disabled:opacity-40 ${
                          clearDeadlineDraft()
                            ? "rc-goal-bar-save"
                            : "rc-goal-bar-chip opacity-85 hover:opacity-100"
                        }`}
                      >
                        <Iconify icon="iconoven:alarm-off" size={11} class="shrink-0" />
                        <span class="hidden sm:inline">{clearDeadlineDraft() ? "Clearing" : "Clear"}</span>
                      </button>
                    </Show>
                    <button
                      type="submit"
                      ref={press}
                      disabled={!canSubmitEdit()}
                      data-goal-edit-save
                      data-rc-tip="Save goal"
                      aria-label="Save goal"
                      class="rc-goal-bar-save inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md disabled:opacity-35 transition-opacity cursor-pointer disabled:cursor-default"
                    >
                      <Iconify icon="iconoven:check" size={12} />
                    </button>
                    <button
                      type="button"
                      ref={press}
                      onClick={() => goalCtx!.closeEdit()}
                      data-goal-edit-cancel
                      data-rc-tip="Cancel"
                      aria-label="Cancel editing goal"
                      class="rc-goal-bar-btn inline-flex h-[22px] w-[22px] shrink-0 items-center justify-center rounded-md cursor-pointer"
                    >
                      <Iconify icon="iconoven:close" size={12} />
                    </button>
                  </form>
                </Show>
              </div>
            </div>
          </div>
        );
      }}
    </Show>
  );
}
