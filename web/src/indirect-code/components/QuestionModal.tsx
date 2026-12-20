import { createSignal, For, Show, untrack } from "solid-js";
import { createStore } from "solid-js/store";
import { Icon } from "../../components/icon";
import { animate } from "../../ds/motion/animate";
import { press } from "../../ds/motion/press";
import { reducedMotion } from "../../ds/motion/reduced";
import { motionTokens } from "../../ds/motion/tokens";

export interface PendingQuestion {
  id: string;
  sessionId?: string;
  parentSessionId?: string;
  rootSessionId?: string;
  agentName?: string;
  agentRole?: string;
  source?: "subagent" | "swarm";
  questions: {header:string; question:string; options:{label:string; description?:string}[]; multiple?:boolean; custom?:boolean; recommend?:string; decide_later?:boolean}[];
}

const DELEGATE_LABEL = "Decide later (do whatever you think is best)";

/** One request stays mounted across live snapshots so typed answers survive. */
export function QuestionPanel(props: {
  request: PendingQuestion;
  connected: boolean;
  submitting: boolean;
  error: string;
  onSubmit: (answers: string[][]) => void;
  isGoalClarifying?: boolean;
}) {
  const [step, setStep] = createSignal(0);
  const questions = () => Array.isArray(props.request?.questions) ? props.request.questions : [];
  const [drafts, setDrafts] = createStore(questions().map((q) => ({selected:[] as string[], custom:!q.options?.length, text:""})));
  const question = () => questions()[step()] || { header: "", question: "", options: [] };
  const draft = () => drafts[step()] || { selected: [], custom: false, text: "" };
  const answers = (i: number) => {
    const d = drafts[i];
    if (!d) return [];
    return [...d.selected, ...(d.custom && d.text.trim() ? [d.text.trim()] : [])];
  };
  const ready = (i: number) => answers(i).length > 0 && (!drafts[i]?.custom || !!drafts[i]?.text.trim());
  let heading: HTMLLegendElement | undefined;
  let fieldsetRef: HTMLFieldSetElement | undefined;
  let customTextareaRef: HTMLTextAreaElement | undefined;
  function move(next: number) {
    const dir = next >= step() ? 1 : -1;
    setStep(next);
    if (fieldsetRef && !untrack(reducedMotion)) {
      animate(
        fieldsetRef,
        { opacity: 1, translate: "0px 0px", filter: "blur(0px)" },
        { duration: 0.22, ease: motionTokens.ease.enter },
        {
          from: {
            opacity: 0.25,
            translate: `${dir * 16}px 0px`,
            filter: "blur(2.5px)",
          },
        },
      );
    }
    requestAnimationFrame(() => heading?.focus());
  }
  function choose(label: string, checked: boolean) {
    const q = question();
    const d = draft();
    if (q.multiple) setDrafts(step(), "selected", checked ? [...d.selected, label] : d.selected.filter((v) => v !== label));
    else setDrafts(step(), {selected:[label], custom:false});
  }
  return <section
    aria-label={props.isGoalClarifying ? "Clarifying your goal" : "Questions from assistant"}
    data-goal-clarifying={props.isGoalClarifying ? "true" : undefined}
    class={`mb-3 overflow-hidden rounded-panel border bg-surface ${
      props.isGoalClarifying
        ? "border-[color-mix(in_oklab,var(--info)_40%,var(--border))]"
        : "border-border"
    }`}
  >
    <div class="flex items-center gap-2 px-3.5 py-2.5 border-b border-border-subtle bg-surface-subtle text-xs text-fg-secondary">
      <Icon
        icon={props.isGoalClarifying ? "iconoven:target" : "iconoven:message-question"}
        size={14}
        class={props.isGoalClarifying ? "text-info shrink-0" : "text-fg-muted shrink-0"}
      />
      <span class="font-medium text-fg">
        {props.isGoalClarifying ? "Clarifying your goal" : "Your input is needed"}
      </span>
      <Show when={props.isGoalClarifying}>
        <span
          data-goal-clarifying-badge
          class="inline-flex items-center rounded-pill border border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle px-1.5 py-px text-2xs font-medium text-info shrink-0"
        >
          Goal
        </span>
      </Show>
      <Show when={questions().length > 1}>
        <div class="hidden sm:flex items-center gap-1 ml-1.5" aria-hidden="true">
          <For each={questions()}>
            {(_, idx) => (
              <span
                class={`h-1 rounded-full transition-all duration-200 ${
                  idx() === step()
                    ? "w-3.5 bg-fg"
                    : ready(idx())
                    ? "w-1.5 bg-success"
                    : "w-1.5 bg-border-strong"
                }`}
              />
            )}
          </For>
        </div>
      </Show>
      <Show when={questions().length > 1}>
        <span class="ml-auto font-mono text-2xs tabular-nums text-fg-muted" aria-live="polite">
          {step()+1} of {questions().length}
        </span>
      </Show>
    </div>
    <form onSubmit={(e) => {
      e.preventDefault();
      if (!ready(step()) || props.submitting) return;
      if (step() < questions().length-1) move(step()+1);
      else if (props.connected && drafts.every((_, i) => ready(i))) props.onSubmit(drafts.map((_, i) => answers(i)));
    }}>
      <fieldset ref={fieldsetRef} disabled={props.submitting} class="px-3.5 py-3 min-w-0">
        <legend ref={heading} tabIndex={-1} class="float-left w-full mb-3 outline-none">
          <Show when={question().header}>
            <span class="block text-2xs font-medium text-accent mb-1">{question().header}</span>
          </Show>
          <span class="block text-sm font-medium text-fg whitespace-pre-wrap break-words leading-snug">{question().question}</span>
        </legend>
        <div class="clear-both space-y-2">
          <Show when={question().multiple}><p class="text-2xs text-fg-muted">Select all that apply.</p></Show>
          <For each={(() => {
            const opts = [...(question().options || [])];
            const rec = ((question() as any).recommend as string | undefined || "").trim().toLowerCase();
            if (rec && !question().multiple) {
              const i = opts.findIndex((o) => o.label.trim().toLowerCase() === rec);
              if (i > 0) { const [r] = opts.splice(i, 1); opts.unshift(r); }
            }
            return opts;
          })()}>{(option) => {
            const isSelected = () => draft().selected.includes(option.label);
            const isRec = () => Boolean((question() as any).recommend && option.label.trim().toLowerCase() === ((question() as any).recommend as string).trim().toLowerCase());
            return (
              <label
                ref={press}
                class={`flex items-start gap-2.5 rounded-lg border px-3 py-2 cursor-pointer transition-colors has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-ring ${
                  isSelected()
                    ? "border-[color-mix(in_oklab,var(--accent)_42%,var(--border))] bg-accent-subtle"
                    : "border-border bg-surface hover:bg-surface-muted hover:border-border-strong"
                }`}
              >
                <input
                  type={question().multiple ? "checkbox" : "radio"}
                  name={`${props.request.id}-${step()}`}
                  checked={isSelected()}
                  onChange={(e) => choose(option.label, e.currentTarget.checked)}
                  class="sr-only"
                />
                <span
                  aria-hidden="true"
                  class={`mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center border transition-colors ${
                    question().multiple ? "rounded" : "rounded-full"
                  } ${
                    isSelected()
                      ? "border-accent bg-accent text-accent-foreground"
                      : "border-border-strong bg-surface"
                  }`}
                >
                  <Show when={isSelected()}>
                    <Show
                      when={question().multiple}
                      fallback={<span class="h-1.5 w-1.5 rounded-full bg-accent-foreground" />}
                    >
                      <Icon icon="iconoven:check" size={11} />
                    </Show>
                  </Show>
                </span>
                <span class="min-w-0 flex-1">
                  <span class="flex items-center gap-1.5 flex-wrap text-xs font-medium text-fg break-words">
                    <span>{option.label}</span>
                    <Show when={isRec()}>
                      <span class="rounded-full border border-[color-mix(in_oklab,var(--accent)_28%,var(--border))] bg-accent-subtle px-1.5 py-px leading-tight shrink-0 text-2xs font-medium text-accent">
                        Recommended
                      </span>
                    </Show>
                  </span>
                  <Show when={option.description}>
                    <span class="block mt-1 text-xs text-fg-muted break-words leading-snug">{option.description}</span>
                  </Show>
                </span>
              </label>
            );
          }}</For>
          <Show when={(question() as any).decide_later && !question().multiple}>
            <button type="button" ref={press} onClick={() => {
              if (props.submitting) return;
              if (step() < questions().length-1) { setDrafts(step(), {selected:[DELEGATE_LABEL], custom:false}); move(step()+1); }
              else if (props.connected) props.onSubmit(drafts.map((_, i) => i === step() ? [DELEGATE_LABEL] : answers(i)));
            }} class="flex w-full items-start gap-2.5 rounded-lg border border-dashed border-border-strong px-3 py-2 text-left text-xs text-fg-secondary transition-colors hover:border-[color-mix(in_oklab,var(--accent)_45%,var(--border))] hover:bg-accent-subtle hover:text-fg cursor-pointer">
              <Icon icon="iconoven:sparkles" size={14} class="mt-0.5 text-accent shrink-0" />
              <span class="min-w-0 flex-1">
                <span class="block font-medium text-fg">Let the assistant decide</span>
                <span class="block mt-0.5 text-2xs text-fg-muted leading-snug">Proceeds using its best judgment</span>
              </span>
            </button>
          </Show>
          <label
            ref={press}
            class={`flex items-center gap-2.5 rounded-lg border px-3 py-2 cursor-pointer transition-colors has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-ring ${
              draft().custom
                ? "border-[color-mix(in_oklab,var(--accent)_42%,var(--border))] bg-accent-subtle"
                : "border-border bg-surface hover:bg-surface-muted hover:border-border-strong"
            }`}
          >
            <input
              type={question().multiple ? "checkbox" : "radio"}
              name={`${props.request.id}-${step()}`}
              checked={draft().custom}
              onChange={(e) => {
                const checked = e.currentTarget.checked;
                setDrafts(step(), "custom", checked);
                if (!question().multiple) setDrafts(step(), "selected", []);
                if (checked) {
                  requestAnimationFrame(() => customTextareaRef?.focus());
                }
              }}
              class="sr-only"
            />
            <span
              aria-hidden="true"
              class={`flex h-4 w-4 shrink-0 items-center justify-center border transition-colors ${
                question().multiple ? "rounded" : "rounded-full"
              } ${
                draft().custom
                  ? "border-accent bg-accent text-accent-foreground"
                  : "border-border-strong bg-surface"
              }`}
            >
              <Show when={draft().custom}>
                <Show
                  when={question().multiple}
                  fallback={<span class="h-1.5 w-1.5 rounded-full bg-accent-foreground" />}
                >
                  <Icon icon="iconoven:check" size={11} />
                </Show>
              </Show>
            </span>
            <span class="text-xs font-medium text-fg-secondary">Type your own answer</span>
          </label>
          <Show when={draft().custom}>
            <textarea ref={customTextareaRef} aria-label="Your answer" placeholder="Type your own answer or provide more details…" value={draft().text} maxLength={4000} rows={2} onInput={(e) => setDrafts(step(), "text", e.currentTarget.value)} class="block w-full resize-y rounded-lg border border-border bg-surface-subtle px-3 py-2 text-[13px] text-fg outline-none focus:border-accent focus:bg-surface placeholder:text-fg-muted transition-colors" />
          </Show>
        </div>
      </fieldset>
      <Show when={props.error}><p role="alert" class="px-3.5 pb-2 text-xs text-danger">{props.error}</p></Show>
      <div class="flex items-center gap-2 border-t border-border-subtle bg-surface-subtle px-3.5 py-2">
        <Show when={questions().length > 1}>
          <button type="button" ref={press} disabled={step() === 0 || props.submitting} onClick={() => move(step()-1)} class="rounded-lg border border-border bg-surface px-3 py-1.5 text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-muted disabled:opacity-40 cursor-pointer disabled:cursor-default transition-colors">Back</button>
        </Show>
        <Show when={!props.connected}><span class="text-2xs text-warning flex items-center gap-1"><span class="w-1.5 h-1.5 rounded-full bg-warning animate-pulse" />Reconnecting…</span></Show>
        <button type="submit" ref={press} disabled={!ready(step()) || props.submitting || (step() === questions().length-1 && !props.connected)} class="ml-auto rounded-lg bg-accent hover:bg-accent-strong text-accent-foreground px-4 py-1.5 text-xs font-medium disabled:opacity-40 cursor-pointer disabled:cursor-default transition-colors">
          {props.submitting ? "Sending…" : step() < questions().length-1 ? "Next" : questions().length === 1 ? "Send answer" : "Send answers"}
        </button>
      </div>
    </form>
  </section>;
}
