import {
  createEffect,
  createMemo,
  createSignal,
  createUniqueId,
  For,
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

function formatCustomDeadlineHint(deadlineAt: number): string {
  try {
    const d = new Date(deadlineAt);
    const sameDay = d.toDateString() === new Date().toDateString();
    return sameDay
      ? `Until ${d.toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" })}`
      : `Until ${d.toLocaleString([], {
          month: "short",
          day: "numeric",
          hour: "2-digit",
          minute: "2-digit",
        })}`;
  } catch {
    return "";
  }
}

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
  const initialDraft = readPrefillableDraft(untrack(() => c.inputPrompt()));
  const [objective, setObjective] = createSignal(initialDraft);
  const [timePreset, setTimePreset] = createSignal<GoalTimePresetId>("none");
  const [customDuration, setCustomDuration] = createSignal("");
  const [customTouched, setCustomTouched] = createSignal(false);
  const [submitting, setSubmitting] = createSignal(false);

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

  const customValidation = createMemo(() => validateGoalTimeSpec(customDuration()));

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

  const hasValidTimeLimit = createMemo(() => Boolean(resolvedTimeSpec()));

  const customSuccessHint = createMemo(() => {
    if (timePreset() !== "custom") return "";
    const v = customValidation();
    if (!v.ok) return "";
    if (v.kind === "datetime" && v.deadlineAt) {
      return `${formatCustomDeadlineHint(v.deadlineAt)} (${formatGoalRemaining(v.durationMs)})`;
    }
    return `Runs for ${formatGoalRemaining(v.durationMs)}`;
  });

  const canSubmit = createMemo(() => {
    if (isBusy() || !connected()) return false;
    if (!objective().trim()) return false;
    if (timePreset() === "custom" && !customValidation().ok) return false;
    return true;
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
        setTimePreset("none");
        setCustomDuration("");
        setCustomTouched(false);
        setSubmitting(false);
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

  function selectPreset(id: GoalTimePresetId) {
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
    const count = GOAL_TIME_PRESETS.length;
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
    const target = GOAL_TIME_PRESETS[nextIdx]!;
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
      chromeless
    >
      <form
        data-start-goal-modal
        onSubmit={(e) => void handleSubmit(e)}
        class="flex min-h-0 flex-1 flex-col"
      >
        {/* Header */}
        <div class="ui-dialog-header">
          <div class="flex min-w-0 flex-1 items-start gap-3">
            <span
              aria-hidden="true"
              class="mt-0.5 inline-flex h-8 w-8 shrink-0 items-center justify-center rounded-xl border border-[color-mix(in_oklab,var(--accent)_30%,var(--border))] bg-accent-subtle text-accent"
            >
              <Iconify icon="lucide:target" size={16} />
            </span>
            <div class="min-w-0 flex-1">
              <div class="ui-dialog-title">Start Goal</div>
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
            <Iconify icon="lucide:x" size={16} />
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
              <Iconify icon="lucide:wifi-off" size={14} class="shrink-0" />
              <span>Host is offline. Reconnect to start a goal.</span>
            </div>
          </Show>

          {/* Objective Field */}
          <div class="space-y-1.5">
            <label for={objectiveId} class="ui-label mb-0">
              Objective
            </label>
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
              class="ui-field min-h-[6.25rem] max-h-52 resize-y py-2.5 leading-relaxed select-text"
            />
            <p class="text-2xs text-fg-muted leading-relaxed">
              If the goal is ambiguous, the agent may ask clarifying questions before starting.
            </p>
          </div>

          {/* Optional Time Limit */}
          <div class="space-y-2">
            <div class="flex items-baseline justify-between gap-2">
              <span id={timeLimitLabelId} class="ui-label mb-0">
                Time limit
              </span>
              <span class="text-2xs text-fg-muted">Optional</span>
            </div>

            <div
              ref={(el) => {
                presetGroupRef = el;
              }}
              role="radiogroup"
              aria-labelledby={timeLimitLabelId}
              class="grid grid-cols-3 sm:flex sm:flex-wrap sm:items-center gap-1.5"
            >
              <For each={GOAL_TIME_PRESETS}>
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
                      class={`inline-flex h-8 items-center justify-center rounded-pill border px-3 text-xs font-medium transition-colors cursor-pointer select-none disabled:opacity-40 disabled:cursor-not-allowed ${
                        preset.mono ? "font-mono tabular-nums" : ""
                      } ${
                        active()
                          ? "border-[color-mix(in_oklab,var(--accent)_45%,var(--border))] bg-accent-subtle text-accent-strong"
                          : "border-border bg-surface text-fg-secondary hover:border-border-strong hover:bg-surface-subtle hover:text-fg"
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
                  class="ui-field h-8 font-mono text-xs select-text"
                />
                <Show
                  when={showCustomError()}
                  fallback={
                    <Show when={customSuccessHint()}>
                      {(hint) => (
                        <p
                          data-start-goal-custom-valid
                          class="font-mono text-2xs text-fg-muted tabular-nums"
                        >
                          {hint()}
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
                    <Iconify icon="lucide:alert-circle" size={12} class="mt-0.5 shrink-0" />
                    <span>
                      {!customValidation().ok
                        ? (customValidation() as { ok: false; error: string }).error
                        : ""}
                    </span>
                  </p>
                </Show>
              </div>
            </Show>

            <Show when={hasValidTimeLimit()}>
              <p
                data-start-goal-deadline-note
                class="flex items-start gap-2 rounded-inner border border-border-subtle bg-surface-subtle px-2.5 py-2 text-2xs text-fg-secondary leading-relaxed"
              >
                <Iconify icon="lucide:clock" size={12} class="mt-0.5 shrink-0 text-fg-muted" />
                <span>
                  Includes periodic progress checkpoints and an automatic wrap-up at the deadline.
                </span>
              </p>
            </Show>
          </div>

          {/* Pending Composer Attachments Awareness */}
          <Show when={attachmentCount() > 0}>
            <div class="pt-0.5">
              <span
                data-start-goal-attachments-pill
                class="inline-flex items-center gap-1.5 rounded-pill border border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle px-2.5 py-1 text-2xs font-medium text-info"
              >
                <Iconify icon="lucide:paperclip" size={12} class="shrink-0" />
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
          >
            <span class="inline-flex items-center gap-1.5">
              <Iconify icon="lucide:target" size={13} class="shrink-0" />
              <span>Start goal</span>
            </span>
          </Button>
        </div>
      </form>
    </Modal>
  );
}
