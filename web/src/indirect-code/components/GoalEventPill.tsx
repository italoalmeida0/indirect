import { createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { formatExactTimestamp } from "../utils/format";
import { DisclosureBody } from "./Disclosure";
import { StreamingMarkdown } from "./StreamingMarkdown";
import type { GoalDeliveryEvent } from "../types";

export interface GoalEventPillProps {
  event: GoalDeliveryEvent;
  timestamp?: number;
}

function formatPillClock(ts?: number): string {
  if (!ts || !Number.isFinite(ts) || ts <= 0) return "";
  try {
    return new Date(ts).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit" });
  } catch {
    return "";
  }
}

function isUrgentMilestone(key?: string): boolean {
  if (!key) return false;
  const k = key.trim().toLowerCase();
  return (
    k === "final2m" ||
    k === "2%" ||
    k === "5%" ||
    k === "10%" ||
    k === "app_wrap_up" ||
    k.startsWith("app_final_")
  );
}

function pillMeta(event: GoalDeliveryEvent): {
  icon: string;
  pillCls: string;
  iconCls: string;
} {
  switch (event.kind) {
    case "judge_continue":
      return {
        icon: "iconoven:balance-scale",
        pillCls:
          "border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-surface-subtle text-fg-secondary hover:text-fg hover:border-[color-mix(in_oklab,var(--info)_50%,var(--border))]",
        iconCls: "text-info",
      };
    case "milestone":
      return isUrgentMilestone(event.milestoneKey)
        ? {
            icon: "iconoven:clock",
            pillCls:
              "border-[color-mix(in_oklab,var(--warning)_32%,var(--border))] bg-warning-subtle text-warning",
            iconCls: "text-warning",
          }
        : {
            icon: "iconoven:clock",
            pillCls: "border-border bg-surface-subtle text-fg-secondary",
            iconCls: "text-fg-muted",
          };
    case "wrap_up":
      return {
        icon: "iconoven:clock-alert",
        pillCls:
          "border-[color-mix(in_oklab,var(--warning)_35%,var(--border))] bg-warning-subtle text-warning",
        iconCls: "text-warning",
      };
    case "boot_recover":
      return {
        icon: "iconoven:rotate-ccw",
        pillCls:
          "border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle text-info",
        iconCls: "text-info",
      };
    case "updated":
    case "resume":
      return {
        icon: "iconoven:target",
        pillCls:
          "border-[color-mix(in_oklab,var(--info)_28%,var(--border))] bg-surface-subtle text-fg-secondary",
        iconCls: "text-info",
      };
  }
}

/**
 * Compact inline transcript notice for Goal Mode autonomous transitions
 * (`judge_continue`, `milestone`, `wrap_up`, `boot_recover`, `updated`, `resume`).
 * Never rendered as a user bubble and never eligible for edit/fork/regenerate.
 */
export function GoalEventPill(props: GoalEventPillProps) {
  const [expanded, setExpanded] = createSignal(false);

  const meta = () => pillMeta(props.event);
  const missingItems = () => props.event.missingItems ?? [];
  const clockLabel = () => formatPillClock(props.timestamp);
  const exactTimestamp = () =>
    props.timestamp && props.timestamp > 0 ? formatExactTimestamp(props.timestamp) : "";
  const hasExpandableDetails = () => {
    const ev = props.event;
    if (ev.kind === "judge_continue") {
      return Boolean(ev.reason || ev.feedback || missingItems().length > 0 || ev.objective);
    }
    return Boolean(ev.guidance || ev.detail || ev.userUpdate || ev.objective || ev.deadline);
  };

  return (
    <div
      data-goal-event={props.event.kind}
      class="w-full select-text"
    >
      <div class="flex items-center gap-3">
        <div class="h-px flex-1 bg-border-subtle" />
        <Show
          when={hasExpandableDetails()}
          fallback={
            <div
              data-rc-tip={exactTimestamp() || undefined}
              class={`inline-flex items-center gap-1.5 max-w-full rounded-pill border px-2.5 py-1 text-2xs ${meta().pillCls}`}
            >
              <Iconify icon={meta().icon} size={11} class={`shrink-0 ${meta().iconCls}`} />
              <span class="font-medium truncate">{props.event.title}</span>
              <Show when={clockLabel()}>
                <span
                  data-goal-event-time
                  class="hidden sm:inline font-mono text-2xs text-fg-muted/75 tabular-nums shrink-0"
                >
                  {clockLabel()}
                </span>
              </Show>
            </div>
          }
        >
          <button
            type="button"
            ref={press}
            aria-expanded={expanded()}
            data-rc-tip={exactTimestamp() || undefined}
            onClick={() => setExpanded((v) => !v)}
            class={`inline-flex items-center gap-1.5 max-w-full rounded-pill border px-2.5 py-1 text-2xs transition-colors cursor-pointer ${meta().pillCls}`}
          >
            <Iconify icon={meta().icon} size={11} class={`shrink-0 ${meta().iconCls}`} />
            <span class="font-medium shrink-0">{props.event.title}</span>
            <Show when={props.event.kind === "judge_continue" && props.event.reason}>
              <span class="hidden sm:inline text-fg-muted truncate max-w-[18rem]">
                · {props.event.reason}
              </span>
            </Show>
            <Show when={props.event.kind === "updated" && props.event.userUpdate}>
              <span class="hidden sm:inline text-fg-muted truncate max-w-[16rem]">
                · {props.event.userUpdate}
              </span>
            </Show>
            <Show when={clockLabel()}>
              <span
                data-goal-event-time
                class="hidden sm:inline font-mono text-2xs text-fg-muted/75 tabular-nums shrink-0"
              >
                {clockLabel()}
              </span>
            </Show>
            <Iconify
              icon="iconoven:chevron-right"
              size={11}
              class={`shrink-0 text-fg-muted transition-transform duration-150 ${expanded() ? "rotate-90" : ""}`}
            />
          </button>
        </Show>
        <div class="h-px flex-1 bg-border-subtle" />
      </div>

      <Show when={hasExpandableDetails()}>
        <DisclosureBody open={expanded()}>
          <div class="mt-2 rounded-panel border border-border bg-surface-subtle px-3 py-2.5 text-xs space-y-2">
            <Show when={props.event.kind === "judge_continue"}>
              <div class="flex items-center justify-between gap-2">
                <div class="flex items-center gap-1.5">
                  <span class="font-medium text-fg">Goal Judge feedback</span>
                  <Show when={props.event.round}>
                    <span class="font-mono text-2xs text-fg-muted tabular-nums">
                      Round {props.event.round}
                    </span>
                  </Show>
                </div>
                <div class="flex items-center gap-1.5 shrink-0">
                  <Show when={clockLabel()}>
                    <span class="font-mono text-2xs text-fg-muted tabular-nums">
                      {clockLabel()}
                    </span>
                  </Show>
                  <span class="inline-flex items-center rounded-pill border border-[color-mix(in_oklab,var(--info)_32%,var(--border))] bg-info-subtle px-1.5 py-px text-2xs font-medium text-info">
                    Continue
                  </span>
                </div>
              </div>
              <div class="max-h-64 overflow-y-auto overscroll-contain space-y-2 min-w-0">
                <Show when={props.event.reason}>
                  <div class="rc-markdown text-xs text-fg leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-relaxed">
                      {props.event.reason!}
                    </StreamingMarkdown>
                  </div>
                </Show>
                <Show when={missingItems().length > 0}>
                  <div class="space-y-1">
                    <span class="block text-2xs font-medium text-fg-muted">Remaining items</span>
                    <ul class="space-y-0.5 pl-4 list-disc text-xs text-fg-secondary">
                      <For each={missingItems()}>
                        {(item) => (
                          <li class="[overflow-wrap:anywhere] break-words leading-snug">
                            <div class="rc-markdown text-xs leading-snug">
                              <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-snug">
                                {item}
                              </StreamingMarkdown>
                            </div>
                          </li>
                        )}
                      </For>
                    </ul>
                  </div>
                </Show>
                <Show when={props.event.feedback}>
                  <div class="rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-relaxed">
                      {props.event.feedback!}
                    </StreamingMarkdown>
                  </div>
                </Show>
              </div>
            </Show>

            <Show when={props.event.kind !== "judge_continue"}>
              <div class="max-h-64 overflow-y-auto overscroll-contain space-y-2 min-w-0">
                <Show when={props.event.userUpdate}>
                  <div class="rc-markdown text-xs text-fg leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-relaxed">
                      {props.event.userUpdate!}
                    </StreamingMarkdown>
                  </div>
                </Show>
                <Show when={props.event.guidance}>
                  <div class="rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-relaxed">
                      {props.event.guidance!}
                    </StreamingMarkdown>
                  </div>
                </Show>
                <Show when={props.event.detail}>
                  <div class="rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-relaxed">
                      {props.event.detail!}
                    </StreamingMarkdown>
                  </div>
                </Show>
                <Show when={props.event.objective}>
                  <div class="space-y-0.5 text-2xs text-fg-muted leading-snug [overflow-wrap:anywhere] break-words">
                    <span class="font-medium text-fg-muted">Objective</span>
                    <div class="rc-markdown text-xs text-fg-secondary leading-snug">
                      <StreamingMarkdown compact streaming={false} active={expanded()} noNestedScroll class="text-xs leading-snug">
                        {props.event.objective!}
                      </StreamingMarkdown>
                    </div>
                  </div>
                </Show>
                <Show when={props.event.deadline}>
                  <p class="font-mono text-2xs text-fg-muted tabular-nums break-words">
                    {props.event.deadline}
                  </p>
                </Show>
              </div>
            </Show>
          </div>
        </DisclosureBody>
      </Show>
    </div>
  );
}
