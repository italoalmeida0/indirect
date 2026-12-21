import {
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  For,
  onCleanup,
  Show,
  untrack,
  useContext,
} from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { Button } from "../../ds/components/button";
import { Kbd } from "../../ds/components/controls";
import { press } from "../../ds/motion/press";
import { Modal } from "../../ui";
import { GoalCtx, HostCtx, useComposerCtx, useSession } from "../ctx";
import {
  buildGoalSlashCommand,
  formatGoalRemaining,
  GOAL_TIME_PRESETS,
  type GoalTimePresetId,
  validateGoalTimeSpec,
} from "../utils/goalEvents";

function readPrefillableDraft(raw: string): string {
  const trimmed = (raw || "").trim();
  if (!trimmed || trimmed.startsWith("/")) return "";
  return trimmed;
}

function isMacPlatform(): boolean {
  try {
    return /mac|iphone|ipad|ipod/i.test(navigator.platform || navigator.userAgent || "");
  } catch {
    return false;
  }
}

function formatClockTarget(deadlineAt: number, nowMs: number): string {
  try {
    const d = new Date(deadlineAt);
    const sameDay = d.toDateString() === new Date(nowMs).toDateString();
    return sameDay
      ? d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })
      : d.toLocaleString([], {
          month: "short",
          day: "numeric",
          hour: "2-digit",
          minute: "2-digit",
        });
  } catch {
    return "";
  }
}

function formatCustomDeadlineHint(deadlineAt: number, nowMs: number): string {
  const formatted = formatClockTarget(deadlineAt, nowMs);
  return formatted ? `Until ${formatted}` : "";
}

const APP_BUILDER_GOAL_PRESETS = [
  { id: "none", label: "No limit", mono: false },
  { id: "15m", label: "15m", mono: true },
  { id: "30m", label: "30m", mono: true },
  { id: "1h", label: "1h", mono: true },
  { id: "2h", label: "2h", mono: true },
  { id: "custom", label: "Custom", mono: false },
] as const;

type ModalTimePresetId = GoalTimePresetId | "15m";

const AUTONOMOUS_PILLARS = [
  { icon: "iconoven:compass", label: "Refines criteria" },
  { icon: "iconoven:refresh", label: "Self-corrects" },
  { icon: "iconoven:shield-check", label: "Verifies 100%" },
] as const;

export function StartGoalModal() {
  const goalCtx = useContext(GoalCtx);
  const hostCtx = useContext(HostCtx);
  const c = useComposerCtx();
  const s = useSession();

  const objectiveId = createUniqueId();
  const timeLimitLabelId = createUniqueId();
  const customInputId = createUniqueId();
  const customErrorId = createUniqueId();

  // Signals & helpers declared strictly ABOVE createMemo (Solid TDZ discipline).
  const open = () => Boolean(goalCtx?.startModalOpen());
  const isAppBuilderSession = () => s.activeSession?.()?.kind === "app_builder";
  const timePresets = () => (isAppBuilderSession() ? APP_BUILDER_GOAL_PRESETS : GOAL_TIME_PRESETS);
  const initialDraft = readPrefillableDraft(untrack(() => c.inputPrompt()));
  const [objective, setObjective] = createSignal(initialDraft);
  const [timePreset, setTimePreset] = createSignal<ModalTimePresetId>(
    untrack(() => (isAppBuilderSession() ? "15m" : "none")),
  );
  const [customDuration, setCustomDuration] = createSignal("");
  const [customTouched, setCustomTouched] = createSignal(false);
  const [submitting, setSubmitting] = createSignal(false);
  const [nowMs, setNowMs] = createSignal(Date.now());

  let prefilledDraft: string | undefined = initialDraft || undefined;
  let objectiveRef: HTMLTextAreaElement | undefined;
  let customInputRef: HTMLInputElement | undefined;
  let presetGroupRef: HTMLDivElement | undefined;

  const isMac = isMacPlatform();

  const connected = () => {
    if (!hostCtx) return true;
    if (!hostCtx.wsOpen()) return false;
    const active = hostCtx.activeHost?.();
    return active ? active.status === "online" : true;
  };

  const attachmentCount = () => c.pendingAttachments().length;
  const isBusy = () => submitting() || c.sending() || s.creatingSession();
  const hasObjective = () => objective().trim().length > 0;

  const customValidation = createMemo(() => validateGoalTimeSpec(customDuration(), nowMs()));

  const showCustomError = createMemo(() => {
    if (timePreset() !== "custom") return false;
    const raw = customDuration().trim();
    if (!raw) return customTouched();
    return !customValidation().ok;
  });

  const resolvedTimeSpec = createMemo(() => {
    const preset = timePreset();
    if (preset === "none") return "";
    if (preset === "custom") {
      const v = customValidation();
      return v.ok ? v.normalized : "";
    }
    return preset;
  });

  const resolvedBudget = createMemo(() => {
    const spec = resolvedTimeSpec();
    if (!spec) return null;
    const v = validateGoalTimeSpec(spec, nowMs());
    if (!v.ok) return null;
    const deadlineAt = v.kind === "datetime" && v.deadlineAt ? v.deadlineAt : nowMs() + v.durationMs;
    return {
      kind: v.kind,
      durationMs: v.durationMs,
      durationLabel: formatGoalRemaining(v.durationMs),
      deadlineAt,
      clockLabel: formatClockTarget(deadlineAt, nowMs()),
    };
  });

  const hasValidTimeLimit = createMemo(() => resolvedBudget() !== null);

  const customSuccessHint = createMemo(() => {
    if (timePreset() !== "custom") return "";
    const v = customValidation();
    if (!v.ok) return "";
    if (v.kind === "datetime" && v.deadlineAt) {
      return `${formatCustomDeadlineHint(v.deadlineAt, nowMs())} (${formatGoalRemaining(v.durationMs)})`;
    }
    return `Runs for ${formatGoalRemaining(v.durationMs)}`;
  });

  const canSubmit = createMemo(() => {
    if (isBusy() || !connected()) return false;
    if (!hasObjective()) return false;
    if (timePreset() === "custom" && !customValidation().ok) return false;
    return true;
  });

  // Refresh the live ETA clock every 30s while the modal is open.
  createEffect(() => {
    if (!open() || typeof window === "undefined") return;
    setNowMs(Date.now());
    const id = window.setInterval(() => setNowMs(Date.now()), 30_000);
    onCleanup(() => window.clearInterval(id));
  });

  // Reset modal form and prefill from composer draft (without clearing #rc-composer)
  // whenever the modal opens.
  let wasOpen = untrack(open);
  createEffect(() => {
    const isOpen = open();
    if (isOpen && !wasOpen) {
      untrack(() => {
        const draft = readPrefillableDraft(c.inputPrompt());
        prefilledDraft = draft || undefined;
        setObjective(draft);
        setTimePreset(isAppBuilderSession() ? "15m" : "none");
        setCustomDuration("");
        setCustomTouched(false);
        setSubmitting(false);
        setNowMs(Date.now());
      });
      if (typeof requestAnimationFrame === "function") {
        requestAnimationFrame(() => {
          if (!objectiveRef || !open()) return;
          objectiveRef.focus({ preventScroll: true });
          const len = objectiveRef.value.length;
          try {
            objectiveRef.setSelectionRange(len, len);
          } catch {}
        });
      }
    }
    wasOpen = isOpen;
  });

  function closeModal() {
    if (submitting()) return;
    goalCtx?.closeStartModal();
  }

  function selectPreset(id: ModalTimePresetId) {
    if (isBusy()) return;
    setTimePreset(id);
    if (id !== "custom") {
      setCustomTouched(false);
    } else if (typeof requestAnimationFrame === "function") {
      requestAnimationFrame(() => {
        customInputRef?.focus({ preventScroll: true });
      });
    }
  }

  function handlePresetKeyDown(e: KeyboardEvent, idx: number) {
    const presets = timePresets();
    const count = presets.length;
    let nextIdx = -1;
    if (e.key === "ArrowRight" || e.key === "ArrowDown") {
      nextIdx = (idx + 1) % count;
    } else if (e.key === "ArrowLeft" || e.key === "ArrowUp") {
      nextIdx = (idx - 1 + count) % count;
    } else if (e.key === "Home") {
      nextIdx = 0;
    } else if (e.key === "End") {
      nextIdx = count - 1;
    }
    if (nextIdx < 0) return;
    e.preventDefault();
    const target = presets[nextIdx]!;
    selectPreset(target.id);
    const radios = presetGroupRef?.querySelectorAll<HTMLButtonElement>('[role="radio"]');
    radios?.[nextIdx]?.focus({ preventScroll: true });
  }

  async function handleSubmit(e?: Event) {
    e?.preventDefault();
    if (timePreset() === "custom" && !customValidation().ok) {
      setCustomTouched(true);
      customInputRef?.focus({ preventScroll: true });
      return;
    }
    if (!canSubmit()) return;

    const existingGoal = !s.draftMode() ? goalCtx?.activeGoal() : null;
    const clearExistingDeadline = Boolean(
      existingGoal &&
        existingGoal.phase === "time_limited" &&
        typeof existingGoal.deadlineAt === "number" &&
        existingGoal.deadlineAt > 0,
    );

    const cmd = buildGoalSlashCommand({
      objective: objective(),
      timeSpec: resolvedTimeSpec() || undefined,
      clearExistingDeadline,
    });
    if (!cmd) return;

    setSubmitting(true);
    try {
      const ok = await c.sendGoalPrompt(cmd, { prefilledDraft });
      if (ok) {
        goalCtx?.closeStartModal();
      }
    } finally {
      setSubmitting(false);
    }
  }

  return (
    <Modal
      open={open()}
      onClose={closeModal}
      title="Start Goal"
      width="max-w-lg"
      panelClass="rc-goal-modal-dialog"
      chromeless
    >
      <form
        data-start-goal-modal
        data-goal-ready={canSubmit() ? "true" : undefined}
        onSubmit={(e) => void handleSubmit(e)}
        class="rc-goal-modal-form flex min-h-0 flex-1 flex-col"
      >
        {/* Top orbital light horizon */}
        <div aria-hidden="true" class="rc-goal-modal-horizon" />

        {/* Header */}
        <div class="ui-dialog-header rc-goal-modal-header">
          <div class="flex min-w-0 flex-1 items-start gap-3.5">
            {/* Concentric Goal orbital emblem */}
            <div aria-hidden="true" class="rc-goal-emblem mt-0.5">
              <span class="rc-goal-emblem-orbit" />
              <span class="rc-goal-emblem-core">
                <Iconify icon="iconoven:target" size={18} />
              </span>
            </div>

            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-2">
                <div class="ui-dialog-title">Start Goal</div>
                <span
                  data-start-goal-mode-pill
                  class="inline-flex items-center gap-1.5 rounded-pill border border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle px-2 py-0.5 text-2xs font-medium text-info"
                >
                  <Show
                    when={resolvedBudget()}
                    fallback={
                      <>
                        <span
                          aria-hidden="true"
                          class="rc-goal-live-dot h-1.5 w-1.5 rounded-full bg-info shrink-0"
                        />
                        <span>Autonomous</span>
                      </>
                    }
                  >
                    {(budget) => (
                      <>
                        <Iconify icon="iconoven:timer" size={11} class="shrink-0 text-info" />
                        <span class="font-mono tabular-nums">{budget().durationLabel}</span>
                      </>
                    )}
                  </Show>
                </span>
              </div>
              <p class="ui-dialog-description text-pretty">
                Keep the agent working autonomously until all criteria are met.
              </p>
            </div>
          </div>
          <button
            type="button"
            class="ui-dialog-close"
            aria-label="Close"
            data-rc-tip="Close"
            disabled={submitting()}
            onClick={closeModal}
          >
            <Iconify icon="iconoven:close" size={16} />
          </button>
        </div>

        {/* Body */}
        <div class="ui-dialog-body min-h-0 flex-1 space-y-4 overflow-y-auto overscroll-contain">
          <Show when={!connected()}>
            <div
              role="alert"
              data-start-goal-offline
              class="flex items-center gap-2 rounded-inner border border-[color-mix(in_oklab,var(--warning)_35%,var(--border))] bg-warning-subtle px-3 py-2 text-xs text-warning"
            >
              <Iconify icon="iconoven:wifi-off" size={14} class="shrink-0" />
              <span>Host is offline. Reconnect to start a goal.</span>
            </div>
          </Show>

          {/* Objective Field */}
          <div class="space-y-1.5">
            <div class="flex items-center justify-between gap-2">
              <label
                for={objectiveId}
                class="ui-label mb-0 inline-flex items-center gap-1.5"
              >
                <Iconify icon="iconoven:crosshair" size={13} class="shrink-0 text-info" />
                <span>Objective</span>
              </label>
              <Show
                when={hasObjective()}
                fallback={
                  <span class="text-2xs text-fg-muted">Describe what done looks like</span>
                }
              >
                <span
                  data-start-goal-target-locked
                  class="inline-flex items-center gap-1 text-2xs font-medium text-info"
                >
                  <Iconify icon="iconoven:check" size={11} class="shrink-0" />
                  <span>Target locked</span>
                </span>
              </Show>
            </div>
            <textarea
              id={objectiveId}
              ref={(el) => {
                objectiveRef = el;
              }}
              autofocus
              rows={4}
              value={objective()}
              disabled={isBusy()}
              onInput={(e) => setObjective(e.currentTarget.value)}
              onKeyDown={(e) => {
                if ((e.ctrlKey || e.metaKey) && e.key === "Enter" && !e.isComposing) {
                  e.preventDefault();
                  void handleSubmit();
                }
              }}
              placeholder="e.g. Implement OAuth login with tests and verify the full build passes..."
              data-start-goal-objective
              class="ui-field rc-goal-field min-h-[6.25rem] max-h-52 resize-y py-2.5 leading-relaxed select-text"
            />
            <p class="flex items-start gap-1.5 text-2xs text-fg-muted leading-relaxed">
              <Iconify icon="iconoven:sparkles" size={12} class="mt-0.5 shrink-0 text-info" />
              <span>
                If the goal is ambiguous, the agent may ask clarifying questions before starting.
              </span>
            </p>
          </div>

          {/* Time Limit */}
          <div class="space-y-2.5">
            <div class="flex items-center justify-between gap-2 flex-wrap">
              <div class="inline-flex items-center gap-1.5">
                <Iconify icon="iconoven:timer" size={13} class="shrink-0 text-info" />
                <span id={timeLimitLabelId} class="ui-label mb-0">
                  Time limit
                </span>
                <Show when={!hasValidTimeLimit()}>
                  <span class="text-2xs text-fg-muted">Optional</span>
                </Show>
              </div>
              <Show
                when={resolvedBudget()}
                fallback={
                  <span data-start-goal-eta class="text-2xs text-fg-muted">
                    Runs until verified
                  </span>
                }
              >
                {(budget) => (
                  <span
                    data-start-goal-eta
                    class="inline-flex items-center gap-1 font-mono text-2xs font-medium text-info tabular-nums"
                  >
                    <Iconify icon="iconoven:clock" size={11} class="shrink-0 text-info" />
                    <span>
                      {budget().kind === "datetime" ? "Ends " : "Ends ~"}
                      {budget().clockLabel}
                    </span>
                  </span>
                )}
              </Show>
            </div>

            <div
              ref={(el) => {
                presetGroupRef = el;
              }}
              role="radiogroup"
              aria-labelledby={timeLimitLabelId}
              class="grid grid-cols-3 sm:grid-cols-6 gap-1 rounded-panel border border-border-subtle bg-surface-subtle p-1"
            >
              <For each={timePresets()}>
                {(preset, idx) => {
                  const active = () => timePreset() === preset.id;
                  return (
                    <button
                      type="button"
                      role="radio"
                      aria-checked={active()}
                      tabindex={active() ? 0 : -1}
                      ref={press}
                      disabled={isBusy()}
                      data-start-goal-time-preset={preset.id}
                      onClick={() => selectPreset(preset.id)}
                      onKeyDown={(e) => handlePresetKeyDown(e, idx())}
                      class={`rc-goal-preset-btn inline-flex h-8 items-center justify-center rounded-inner px-2 text-xs font-medium cursor-pointer select-none disabled:opacity-40 disabled:cursor-not-allowed ${
                        preset.mono ? "font-mono tabular-nums" : ""
                      }`}
                    >
                      {preset.label}
                    </button>
                  );
                }}
              </For>
            </div>

            <Show when={timePreset() === "custom"}>
              <div class="space-y-1.5 pt-0.5">
                <div class="relative">
                  <span
                    aria-hidden="true"
                    class="pointer-events-none absolute inset-y-0 left-2.5 inline-flex items-center text-info"
                  >
                    <Iconify icon="iconoven:calendar-clock" size={13} />
                  </span>
                  <input
                    id={customInputId}
                    ref={(el) => {
                      customInputRef = el;
                    }}
                    type="text"
                    spellcheck={false}
                    autocomplete="off"
                    value={customDuration()}
                    disabled={isBusy()}
                    onInput={(e) => {
                      setCustomDuration(e.currentTarget.value);
                      if (!customTouched() && e.currentTarget.value.trim().length > 0) {
                        setCustomTouched(true);
                      }
                    }}
                    onBlur={() => setCustomTouched(true)}
                    onKeyDown={(e) => {
                      if ((e.ctrlKey || e.metaKey) && e.key === "Enter" && !e.isComposing) {
                        e.preventDefault();
                        void handleSubmit();
                      }
                    }}
                    placeholder="e.g. 45m, 1h30m, 2d"
                    aria-label="Custom time limit"
                    aria-invalid={showCustomError() ? "true" : undefined}
                    aria-describedby={showCustomError() ? customErrorId : undefined}
                    data-start-goal-custom-duration
                    class="ui-field rc-goal-field h-8 pl-8 font-mono text-xs select-text"
                  />
                </div>
                <Show
                  when={showCustomError()}
                  fallback={
                    <Show when={customSuccessHint()}>
                      {(hint) => (
                        <p
                          data-start-goal-custom-valid
                          class="inline-flex items-center gap-1.5 font-mono text-2xs text-info tabular-nums"
                        >
                          <Iconify icon="iconoven:check" size={11} class="shrink-0" />
                          <span>{hint()}</span>
                        </p>
                      )}
                    </Show>
                  }
                >
                  <p
                    id={customErrorId}
                    role="alert"
                    data-start-goal-duration-error
                    class="flex items-start gap-1.5 text-2xs text-danger leading-snug"
                  >
                    <Iconify icon="iconoven:alert-circle" size={12} class="mt-0.5 shrink-0" />
                    <span>
                      {!customValidation().ok
                        ? (customValidation() as { ok: false; error: string }).error
                        : ""}
                    </span>
                  </p>
                </Show>
              </div>
            </Show>

            {/* Mission flight-path: autonomous pillars vs timed trajectory */}
            <Show
              when={resolvedBudget()}
              fallback={
                <div
                  data-start-goal-pillars
                  class="rc-goal-brief-card rounded-panel px-3 py-2.5 grid grid-cols-1 min-[420px]:grid-cols-3 gap-2"
                >
                  <For each={AUTONOMOUS_PILLARS}>
                    {(item) => (
                      <div class="flex items-center gap-1.5 text-2xs text-fg-secondary min-w-0">
                        <Iconify icon={item.icon} size={13} class="shrink-0 text-info" />
                        <span class="truncate font-medium">{item.label}</span>
                      </div>
                    )}
                  </For>
                </div>
              }
            >
              {(budget) => (
                <div
                  data-start-goal-deadline-note
                  class="rc-goal-brief-card rounded-panel px-3 py-2.5 space-y-2"
                >
                  <div class="flex items-center gap-2 text-2xs">
                    <span class="inline-flex items-center gap-1 font-medium text-fg shrink-0">
                      <span
                        aria-hidden="true"
                        class="h-1.5 w-1.5 rounded-full bg-info shrink-0"
                      />
                      <span>Start</span>
                    </span>
                    <div aria-hidden="true" class="rc-goal-timeline-rail-start flex-1 min-w-4" />
                    <span class="inline-flex items-center gap-1 font-medium text-info shrink-0">
                      <Iconify icon="iconoven:flag" size={11} class="shrink-0 text-info" />
                      <span>Checkpoints</span>
                    </span>
                    <div aria-hidden="true" class="rc-goal-timeline-rail-end flex-1 min-w-4" />
                    <span class="inline-flex items-center gap-1 font-mono font-medium text-warning tabular-nums shrink-0">
                      <Iconify icon="iconoven:timer-reset" size={11} class="shrink-0 text-warning" />
                      <span>{budget().clockLabel || budget().durationLabel}</span>
                    </span>
                  </div>
                  <p class="text-2xs text-fg-secondary leading-relaxed">
                    Includes periodic progress checkpoints and an automatic wrap-up at the deadline.
                  </p>
                </div>
              )}
            </Show>
          </div>

          {/* Pending Composer Attachments Awareness */}
          <Show when={attachmentCount() > 0}>
            <div class="pt-0.5">
              <span
                data-start-goal-attachments-pill
                class="inline-flex items-center gap-1.5 rounded-pill border border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle px-2.5 py-1 text-2xs font-medium text-info"
              >
                <Iconify icon="iconoven:paperclip" size={12} class="shrink-0 text-info" />
                <span>
                  {attachmentCount() === 1
                    ? "1 attached file will be included"
                    : `${attachmentCount()} attached files will be included`}
                </span>
              </span>
            </div>
          </Show>
        </div>

        {/* Footer */}
        <div class="ui-dialog-footer">
          <span class="hidden sm:inline-flex items-center gap-1 text-2xs text-fg-muted mr-auto select-none">
            <Kbd>{isMac ? "⌘" : "Ctrl"}</Kbd>
            <Kbd>Enter</Kbd>
            <span class="ml-0.5">to start</span>
          </span>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            disabled={submitting()}
            onClick={closeModal}
            data-start-goal-cancel
          >
            Cancel
          </Button>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            loading={submitting()}
            disabled={!canSubmit()}
            data-start-goal-submit
            class="rc-goal-launch-btn"
          >
            <span class="inline-flex items-center gap-1.5">
              <Iconify icon="iconoven:target" size={14} class="shrink-0" />
              <span>Start goal</span>
              <Iconify icon="iconoven:arrow-right" size={13} class="rc-goal-launch-arrow shrink-0" />
            </span>
          </Button>
        </div>
      </form>
    </Modal>
  );
}
