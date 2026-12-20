import { For, Show, createMemo } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { stripToolEnvelopeDetailed } from "../../utils/envelope";
import { formatGoalPhaseLabel, parseGoalToolView } from "../../utils/goalTools";
import { StreamingMarkdown } from "../StreamingMarkdown";
import type { ToolPartProps } from "./toolUnitModel";

function phaseBadgeClass(phase?: string): string {
  const p = (phase || "").trim().toLowerCase();
  if (p === "active" || p === "clarifying") {
    return "border-border-subtle bg-info-subtle text-info";
  }
  if (p === "complete") {
    return "border-border-subtle bg-success-subtle text-success";
  }
  if (p === "blocked" || p === "time_limited") {
    return "border-border-subtle bg-warning-subtle text-warning";
  }
  return "border-border bg-surface text-fg-secondary";
}

function judgeVerdictClass(verdict?: string): string {
  const v = (verdict || "").trim().toLowerCase();
  if (v === "complete") return "border-border-subtle bg-success-subtle text-success";
  if (v === "blocked") return "border-border-subtle bg-warning-subtle text-warning";
  if (v === "continue") return "border-border-subtle bg-info-subtle text-info";
  return "border-border bg-surface-muted text-fg-secondary";
}

function formatJudgeVerdict(verdict?: string): string {
  const v = (verdict || "").trim().toLowerCase();
  if (!v) return "Reviewed";
  return v[0]!.toUpperCase() + v.slice(1).replace(/_/g, " ");
}

export function ToolGoalBody(props: ToolPartProps) {
  const mergedDetails = () => {
    const raw = props.u.result?.toolResult || "";
    const d = props.u.result?.toolDetails as any;
    if (!raw.includes("<tool_result")) return d;
    const stripped = stripToolEnvelopeDetailed(raw);
    if (Object.keys(stripped.attrs).length === 0) return d;
    return {
      ...(d && typeof d === "object" ? d : {}),
      env: { ...stripped.attrs, ...(d?.env || {}) },
    };
  };

  const view = createMemo(() =>
    parseGoalToolView(
      props.m.args(),
      props.m.rawOutput(),
      mergedDetails(),
      Boolean(props.u.result?.isError),
    ),
  );

  const pendingCopy = () => {
    const op = view().op;
    if (props.active) {
      if (op === "get") return "Checking goal state…";
      if (op === "progress") return "Recording progress checkpoint…";
      if (op === "complete") return "Submitting goal completion…";
      if (op === "blocked") return "Reporting goal blocker…";
      return "Updating goal…";
    }
    if (op === "get") return "Goal check did not complete.";
    if (op === "progress") return "Progress checkpoint did not complete.";
    if (op === "complete") return "Completion assertion did not complete.";
    if (op === "blocked") return "Blocker report did not complete.";
    return "Goal operation did not complete.";
  };

  return (
    <div data-tool-goal={view().op} class="overflow-visible min-w-0 max-w-full">
      <Show
        when={Boolean(props.u.result)}
        fallback={
          <div class="px-3 py-2 space-y-1.5 min-w-0">
            <div class="flex items-center gap-2 text-xs text-fg-muted min-w-0">
              <Show
                when={props.active}
                fallback={<Iconify icon="iconoven:target" size={13} class="shrink-0 text-fg-muted" />}
              >
                <span class="w-3.5 h-3.5 ui-spinner text-info shrink-0" />
              </Show>
              <span class="truncate">{pendingCopy()}</span>
            </div>
            <Show when={view().note || view().summary || view().reason}>
              <div class="max-h-48 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                  {(view().note || view().summary || view().reason)!}
                </StreamingMarkdown>
              </div>
            </Show>
          </div>
        }
      >
        <Show
          when={!view().error}
          fallback={
            <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
              {view().error}
            </div>
          }
        >
          <Show when={view().op === "get"}>
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0 flex-wrap">
                <Iconify icon="iconoven:target" size={13} class="shrink-0 text-info" />
                <span class="text-xs font-medium text-fg-secondary">Goal state</span>
                <Show when={view().phase}>
                  <span
                    class={`inline-flex items-center rounded-inner border px-1.5 py-px text-2xs font-medium shrink-0 ${phaseBadgeClass(view().phase)}`}
                  >
                    {formatGoalPhaseLabel(view().phase)}
                  </span>
                </Show>
              </div>
              <div class="flex items-center gap-1.5 flex-wrap font-mono text-2xs text-fg-muted tabular-nums ml-auto shrink-0">
                <Show when={view().remaining}>
                  <span class="inline-flex items-center gap-1 rounded-xs border border-border bg-surface px-1.5 py-px text-fg-secondary">
                    <Iconify icon="iconoven:clock" size={10} class="shrink-0 text-fg-muted" />
                    <span>{view().remaining}</span>
                  </span>
                </Show>
                <Show when={view().judgeRounds !== undefined && view().maxJudgeRounds !== undefined}>
                  <span class="rounded-xs border border-border bg-surface px-1.5 py-px">
                    Round {view().judgeRounds}/{view().maxJudgeRounds}
                  </span>
                </Show>
              </div>
            </div>

            <Show when={view().objective}>
              <div class="border-b border-border-subtle bg-surface px-3 py-2 max-h-64 overflow-y-auto overscroll-contain space-y-1.5 min-w-0">
                <div class="rc-markdown text-xs font-medium text-fg leading-snug [overflow-wrap:anywhere] break-words">
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs font-medium leading-snug">
                    {view().objective!}
                  </StreamingMarkdown>
                </div>
                <Show when={view().notes}>
                  <div class="rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                      {view().notes!}
                    </StreamingMarkdown>
                  </div>
                </Show>
              </div>
            </Show>

            <Show when={view().completionCriteria.length > 0}>
              <div data-goal-criteria class="border-b border-border-subtle bg-surface px-3 py-2 space-y-1 min-w-0">
                <div class="text-2xs font-medium text-fg-muted">Completion criteria</div>
                <ol class="max-h-64 overflow-y-auto overscroll-contain space-y-1">
                  <For each={view().completionCriteria}>
                    {(criterion, idx) => (
                      <li class="flex items-start gap-1.5 text-xs text-fg-secondary leading-snug min-w-0">
                        <span class="font-mono text-2xs text-fg-muted tabular-nums shrink-0 pt-0.5">
                          {idx() + 1}.
                        </span>
                        <div class="rc-markdown min-w-0 flex-1 text-xs leading-snug [overflow-wrap:anywhere] break-words">
                          <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                            {criterion}
                          </StreamingMarkdown>
                        </div>
                      </li>
                    )}
                  </For>
                </ol>
              </div>
            </Show>

            <Show when={view().progressNotes.length > 0}>
              <div data-goal-progress-notes class="border-b border-border-subtle bg-surface px-3 py-2 space-y-1 min-w-0">
                <div class="text-2xs font-medium text-fg-muted">
                  Progress checkpoints ({view().progressNotes.length})
                </div>
                <ul class="max-h-64 overflow-y-auto overscroll-contain space-y-1">
                  <For each={view().progressNotes}>
                    {(entry, idx) => (
                      <li class="flex items-start gap-1.5 text-xs text-fg-secondary leading-snug min-w-0">
                        <span class="font-mono text-2xs text-fg-muted tabular-nums shrink-0 pt-0.5">
                          #{idx() + 1}
                        </span>
                        <div class="rc-markdown min-w-0 flex-1 text-xs leading-snug [overflow-wrap:anywhere] break-words">
                          <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                            {entry}
                          </StreamingMarkdown>
                        </div>
                      </li>
                    )}
                  </For>
                </ul>
              </div>
            </Show>

            <Show when={view().latestJudge}>
              {(judge) => (
                <div data-goal-latest-judge class="bg-surface px-3 py-2 space-y-1.5 min-w-0">
                  <div class="flex items-center gap-1.5 flex-wrap text-2xs">
                    <span class="font-medium text-fg-muted">Latest judge review</span>
                    <Show when={judge().round > 0}>
                      <span class="font-mono text-fg-muted tabular-nums">Round {judge().round}</span>
                    </Show>
                    <Show when={judge().verdict}>
                      <span
                        class={`inline-flex items-center rounded-inner border px-1.5 py-px font-medium ${judgeVerdictClass(judge().verdict)}`}
                      >
                        {formatJudgeVerdict(judge().verdict)}
                      </span>
                    </Show>
                  </div>
                  <div class="max-h-64 overflow-y-auto overscroll-contain space-y-1.5 min-w-0">
                    <Show when={judge().reason}>
                      <div class="rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                        <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                          {judge().reason!}
                        </StreamingMarkdown>
                      </div>
                    </Show>
                    <Show when={judge().feedback && judge().feedback !== judge().reason}>
                      <div class="rc-markdown text-xs text-fg-muted leading-relaxed [overflow-wrap:anywhere] break-words">
                        <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                          {judge().feedback!}
                        </StreamingMarkdown>
                      </div>
                    </Show>
                    <Show when={judge().missingItems.length > 0}>
                      <ul class="space-y-0.5 pl-3 list-disc text-xs text-fg-secondary">
                        <For each={judge().missingItems}>
                          {(item) => (
                            <li class="[overflow-wrap:anywhere] break-words">
                              <div class="rc-markdown text-xs leading-snug">
                                <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-snug">
                                  {item}
                                </StreamingMarkdown>
                              </div>
                            </li>
                          )}
                        </For>
                      </ul>
                    </Show>
                  </div>
                </div>
              )}
            </Show>

            <Show
              when={
                !view().objective &&
                view().completionCriteria.length === 0 &&
                view().progressNotes.length === 0 &&
                !view().latestJudge
              }
            >
              <div class="px-3 py-2 text-xs text-fg-muted">Goal state inspected.</div>
            </Show>
          </Show>

          <Show when={view().op === "progress"}>
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <Iconify icon="iconoven:flag" size={13} class="shrink-0 text-info" />
                <span class="text-xs font-medium text-fg-secondary">Progress checkpoint</span>
              </div>
              <Show when={view().progressCount !== undefined && view().progressCount! > 0}>
                <span class="rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums">
                  #{view().progressCount}
                </span>
              </Show>
            </div>
            <div class="bg-surface px-3 py-2 space-y-1 min-w-0">
              <Show when={view().note}>
                <div class="max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg leading-relaxed [overflow-wrap:anywhere] break-words">
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().note!}
                  </StreamingMarkdown>
                </div>
              </Show>
              <p class="text-2xs text-fg-muted leading-snug">
                {view().message || "Progress checkpoint recorded."}
              </p>
            </div>
          </Show>

          <Show when={view().op === "complete"}>
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <Iconify icon="iconoven:check-circle" size={13} class="shrink-0 text-success" />
                <span class="text-xs font-medium text-fg-secondary">Completion asserted</span>
              </div>
              <span class="rounded-inner border border-border-subtle bg-info-subtle px-1.5 py-px text-2xs font-medium text-info shrink-0">
                Pending judge
              </span>
            </div>
            <div class="bg-surface px-3 py-2 space-y-1.5 min-w-0">
              <Show when={view().summary}>
                <div class="max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg leading-relaxed [overflow-wrap:anywhere] break-words">
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().summary!}
                  </StreamingMarkdown>
                </div>
              </Show>
              <Show when={view().message}>
                <p class="text-2xs text-fg-muted leading-snug [overflow-wrap:anywhere] break-words">
                  {view().message}
                </p>
              </Show>
              <Show when={!view().summary && !view().message}>
                <p class="text-xs text-fg-muted">Completion assertion recorded.</p>
              </Show>
            </div>
          </Show>

          <Show when={view().op === "blocked"}>
            <div
              data-goal-block-rejected={view().blockRejected ? "true" : undefined}
              class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap"
            >
              <div class="flex items-center gap-1.5 min-w-0 flex-wrap">
                <Iconify
                  icon={view().blockRejected ? "iconoven:shield-alert" : "iconoven:alert-triangle"}
                  size={13}
                  class={`shrink-0 ${view().blockRejected ? "text-danger" : "text-warning"}`}
                />
                <span class="text-xs font-medium text-fg-secondary">
                  {view().blockRejected ? "Blocker rejected" : "Blocker reported"}
                </span>
                <Show when={view().needsHuman}>
                  <span
                    data-goal-needs-human
                    class="rounded-inner border border-border-subtle bg-warning-subtle px-1.5 py-px text-2xs font-medium text-warning shrink-0"
                  >
                    Needs human
                  </span>
                </Show>
              </div>
              <Show when={view().blockRejected}>
                <span
                  data-goal-block-attempt
                  class="rounded-inner border border-border-subtle bg-danger-subtle px-1.5 py-px font-mono text-2xs font-medium text-danger tabular-nums shrink-0"
                >
                  Attempt {view().attempt ?? 1}/2
                </span>
              </Show>
            </div>
            <div class="bg-surface px-3 py-2 space-y-1.5 min-w-0">
              <Show when={view().reason}>
                <div class="max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg leading-relaxed [overflow-wrap:anywhere] break-words">
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().reason!}
                  </StreamingMarkdown>
                </div>
              </Show>
              <Show when={view().message}>
                <p
                  class={`text-2xs leading-snug [overflow-wrap:anywhere] break-words ${
                    view().blockRejected ? "text-warning" : "text-fg-muted"
                  }`}
                >
                  {view().message}
                </p>
              </Show>
              <Show when={!view().reason && !view().message}>
                <p class="text-xs text-fg-muted">
                  {view().blockRejected ? "Block assertion rejected." : "Blocker recorded."}
                </p>
              </Show>
            </div>
          </Show>

          <Show when={view().op === "unknown"}>
            <div class="px-3 py-2 text-xs text-fg-muted [overflow-wrap:anywhere] break-words">
              {view().message || "Goal state updated."}
            </div>
          </Show>
        </Show>
      </Show>
    </div>
  );
}
