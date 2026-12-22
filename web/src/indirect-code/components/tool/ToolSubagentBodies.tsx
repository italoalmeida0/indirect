import { For, Show, createMemo } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { ConfirmButton } from "../../../ds/components/overlay";
import { press } from "../../../ds/motion/press";
import { elapsedLabel } from "../../utils/format";
import {
  formatModelDisplayName,
  parseAwaitSubagentsView,
  parseInvokeSubagentView,
  parseManageSubagentsView,
  parseSendMessageView,
  subagentStatusMeta,
  workspaceBadgeMeta,
} from "../../utils/subagentTools";
import type { SubagentStatus } from "../../types";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { StreamingMarkdown } from "../StreamingMarkdown";
import type { ToolPartProps } from "./toolUnitModel";

function SubagentStatusGlyph(props: { status: SubagentStatus; size?: number }) {
  const meta = () => subagentStatusMeta(props.status);
  return (
    <Show
      when={props.status === "running"}
      fallback={<Iconify icon={meta().icon} size={props.size ?? 13} class={`shrink-0 ${meta().toneClass}`} />}
    >
      <NeuralMatrixLoader size={props.size ? props.size - 1 : 12} class="text-accent shrink-0" />
    </Show>
  );
}

export function ToolSubagentBodies(props: ToolPartProps) {
  const invokeView = createMemo(() => {
    if (props.m.name() !== "invoke_subagent") return null;
    return parseInvokeSubagentView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      props.m.subagent(),
      Boolean(props.u.result),
      Boolean(props.u.result?.isError),
    );
  });

  const sendView = createMemo(() => {
    if (props.m.name() !== "send_message") return null;
    return parseSendMessageView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      props.m.subagent(),
      Boolean(props.u.result?.isError),
    );
  });

  const awaitView = createMemo(() => {
    if (props.m.name() !== "await_subagents") return null;
    return parseAwaitSubagentsView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      props.ctx.subagents?.() ?? [],
      Boolean(props.u.result?.isError),
    );
  });

  const manageView = createMemo(() => {
    if (props.m.name() !== "manage_subagents") return null;
    return parseManageSubagentsView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      props.ctx.subagents?.() ?? [],
      Boolean(props.u.result?.isError),
    );
  });

  const invokeElapsed = () => {
    const view = invokeView();
    if (!view || !view.startedAt) return props.m.elapsed();
    if (view.status === "running" || view.status === "waiting") {
      const now = props.ctx.subagentClock ? props.ctx.subagentClock() : props.ctx.turnClock();
      return elapsedLabel(Math.max(0, now - view.startedAt));
    }
    const end = view.finishedAt;
    if (end && end >= view.startedAt) return elapsedLabel(Math.max(0, end - view.startedAt));
    return props.m.elapsed();
  };

  return (
    <>
      <Show when={props.m.name() === "invoke_subagent" && invokeView()}>
        {(view) => {
          const isActive = () => view().status === "running" || view().status === "waiting";
          const wsMeta = () => workspaceBadgeMeta(view().workspaceMode);
          const statusMeta = () => subagentStatusMeta(view().status);
          const formattedModel = () =>
            view().model ? formatModelDisplayName(view().model, undefined, props.ctx.models?.()) : "";
          const footerTag = () =>
            view().isContinuation ? "Continued" : view().depth && view().depth! > 1 ? `Depth ${view().depth}` : "";
          return (
            <div
              data-tool-subagent="invoke"
              data-subagent-id={view().sessionId || undefined}
              data-subagent-status={view().status}
              class="rc-subagent-card overflow-visible min-w-0 max-w-full"
            >
              <div class="rc-subagent-card-header bg-surface-subtle border-b border-border-subtle px-3 py-2 flex items-center gap-1.5 flex-wrap min-w-0">
                <SubagentStatusGlyph status={view().status} />
                <span data-subagent-role class="text-xs font-medium text-fg truncate min-w-0">
                  {view().role}
                </span>
                <span
                  data-subagent-profile
                  class="inline-flex items-center rounded-inner border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary shrink-0"
                >
                  {view().agent}
                </span>
                <Show when={formattedModel()}>
                  <span
                    data-subagent-model
                    data-rc-tip={view().model && formattedModel() !== view().model ? view().model : undefined}
                    class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-px text-2xs text-fg-secondary truncate max-w-44"
                  >
                    {formattedModel()}
                  </span>
                </Show>
                <Show when={view().forked}>
                  <span
                    data-subagent-forked
                    data-rc-tip="Forked parent session context (warm prompt cache)"
                    class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-info-subtle px-1.5 py-px text-2xs font-medium text-info shrink-0"
                  >
                    <Iconify icon="iconoven:git-branch" size={11} class="shrink-0" />
                    <span>Forked</span>
                  </span>
                </Show>
                <Show when={wsMeta()}>
                  {(ws) => (
                    <span
                      data-subagent-workspace={view().workspaceMode}
                      data-rc-tip={
                        view().workspacePath
                          ? `${ws().tipPrefix}: ${view().workspacePath}`
                          : ws().tipPrefix
                      }
                      class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0"
                    >
                      <Iconify icon={ws().icon} size={11} class="text-fg-muted shrink-0" />
                      <span>{ws().label}</span>
                    </span>
                  )}
                </Show>
                <div class="ml-auto flex items-center gap-2 shrink-0 text-2xs text-fg-muted tabular-nums">
                  <span class={statusMeta().toneClass}>{statusMeta().label}</span>
                  <Show when={invokeElapsed()}>
                    <span data-subagent-elapsed>{invokeElapsed()}</span>
                  </Show>
                </div>
              </div>

              <Show when={view().hasPendingApproval}>
                <div
                  data-subagent-needs-approval
                  class="border-b border-border-subtle bg-surface px-3 py-1.5 flex items-center gap-2 text-2xs text-fg-secondary"
                >
                  <UnreadDot size="sm" tone="warning" />
                  <span class="font-medium text-fg">Waiting for your permission approval</span>
                </div>
              </Show>

              <Show when={view().prompt}>
                <div
                  data-subagent-prompt
                  class="border-b border-border-subtle bg-surface px-3 py-2 min-w-0 max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words"
                >
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().prompt!}
                  </StreamingMarkdown>
                </div>
              </Show>

              <Show when={view().recentSteps.length > 0 || (isActive() && view().currentTool)}>
                <div data-subagent-steps class="bg-surface px-3 py-2 space-y-1 min-w-0 border-b border-border-subtle">
                  <div class="ml-1 pl-2.5 border-l border-border space-y-1 min-w-0">
                    <Show
                      when={view().recentSteps.length > 0}
                      fallback={
                        <div class="flex items-center gap-1.5 text-xs text-fg-muted min-w-0">
                          <NeuralMatrixLoader size={10} class="text-accent shrink-0" />
                          <span class="font-mono text-2xs text-fg-secondary truncate">
                            {view().currentTool}
                          </span>
                        </div>
                      }
                    >
                      <For each={view().recentSteps}>
                        {(step) => (
                          <div data-subagent-step class="flex items-center gap-1.5 min-w-0 text-xs">
                            <Show
                              when={step.status === "running"}
                              fallback={
                                <Iconify
                                  icon={step.status === "error" ? "iconoven:close" : "iconoven:check"}
                                  size={11}
                                  class={`shrink-0 ${step.status === "error" ? "text-danger" : "text-success"}`}
                                />
                              }
                            >
                              <NeuralMatrixLoader size={10} class="text-accent shrink-0" />
                            </Show>
                            <span class="font-mono text-2xs text-fg-muted shrink-0">
                              {step.tool}
                            </span>
                            <Show when={step.summary && step.summary !== step.tool}>
                              <span class="text-xs text-fg-secondary truncate min-w-0">
                                {step.summary}
                              </span>
                            </Show>
                          </div>
                        )}
                      </For>
                    </Show>
                  </div>
                </div>
              </Show>

              <Show when={view().error}>
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {view().error}
                </div>
              </Show>

              <Show when={!view().error && view().summary}>
                <div
                  data-subagent-summary
                  class="px-3 py-2 bg-surface max-h-80 overflow-y-auto overscroll-contain text-xs leading-relaxed text-fg-secondary rc-markdown min-w-0 max-w-full [overflow-wrap:anywhere] break-words"
                >
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().summary!}
                  </StreamingMarkdown>
                </div>
              </Show>

              <Show when={view().sessionId && (props.ctx.inspectSubagent || (isActive() && props.ctx.cancelSubagent))}>
                <div class="border-t border-border-subtle bg-surface-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
                  <Show when={footerTag()}>
                    <span class="font-mono text-2xs text-fg-muted truncate min-w-0">
                      {footerTag()}
                    </span>
                  </Show>
                  <div class="flex items-center gap-1.5 ml-auto min-w-0 max-w-full">
                    <Show when={isActive() && props.ctx.cancelSubagent}>
                      <ConfirmButton
                        label="Stop"
                        question="Stop subagent?"
                        confirmLabel="Stop"
                        size="xs"
                        onConfirm={() => props.ctx.cancelSubagent?.(view().sessionId)}
                      />
                    </Show>
                    <Show when={props.ctx.inspectSubagent}>
                      <button
                        type="button"
                        ref={press}
                        data-subagent-open={view().sessionId}
                        data-subagent-inspect={view().sessionId}
                        data-rc-tip="Open subagent session"
                        aria-label={`Open ${view().role}`}
                        onClick={() => props.ctx.inspectSubagent?.(view().sessionId)}
                        class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1.5 shrink-0"
                      >
                        <Iconify icon="iconoven:arrow-up-right" size={12} class="shrink-0" />
                        <span class="ui-button-label">Open</span>
                      </button>
                    </Show>
                  </div>
                </div>
              </Show>
            </div>
          );
        }}
      </Show>

      <Show when={props.m.name() === "send_message" && sendView()}>
        {(view) => (
          <div
            data-tool-subagent="send-message"
            data-subagent-id={view().sessionId || undefined}
            class="overflow-visible min-w-0 max-w-full"
          >
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <Iconify icon="iconoven:send" size={12} class="text-accent shrink-0" />
                <span class="text-xs font-medium text-fg truncate">{view().role}</span>
                <Show when={view().agent}>
                  <span class="rounded-inner border border-border bg-surface px-1.5 py-px text-2xs text-fg-muted shrink-0">
                    {view().agent}
                  </span>
                </Show>
              </div>
              <Show when={view().sessionId && props.ctx.inspectSubagent}>
                <button
                  type="button"
                  ref={press}
                  data-subagent-open={view().sessionId}
                  data-subagent-inspect={view().sessionId}
                  data-rc-tip="Open subagent session"
                  aria-label={`Open ${view().role}`}
                  onClick={() => props.ctx.inspectSubagent?.(view().sessionId)}
                  class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1.5 shrink-0"
                >
                  <Iconify icon="iconoven:arrow-up-right" size={12} class="shrink-0" />
                  <span class="ui-button-label">Open</span>
                </button>
              </Show>
            </div>
            <Show when={view().message}>
              <div
                data-subagent-message
                class="px-3 py-2 bg-surface max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words"
              >
                <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                  {view().message}
                </StreamingMarkdown>
              </div>
            </Show>
            <Show when={view().error}>
              <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                {view().error}
              </div>
            </Show>
            <Show when={!view().error && view().ackText}>
              <div class="border-t border-border-subtle px-3 py-1.5 text-2xs text-fg-muted [overflow-wrap:anywhere] break-words">
                {view().ackText}
              </div>
            </Show>
          </div>
        )}
      </Show>

      <Show when={props.m.name() === "await_subagents" && awaitView()}>
        {(view) => (
          <div data-tool-subagent="await" class="overflow-visible min-w-0 max-w-full">
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <Iconify icon="iconoven:clock" size={12} class="text-fg-muted shrink-0" />
                <span class="text-xs font-medium text-fg-secondary">
                  Wait for {view().waitFor === "any" ? "any subagent" : "all subagents"}
                </span>
              </div>
              <Show when={view().timeoutSeconds}>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {view().timeoutSeconds}s cap
                </span>
              </Show>
            </div>
            <Show when={view().matched.length > 0}>
              <div class="px-3 py-2 bg-surface flex flex-wrap items-center gap-1.5 border-b border-border-subtle">
                <For each={view().matched}>
                  {(sub) => (
                    <button
                      type="button"
                      ref={press}
                      disabled={!props.ctx.inspectSubagent}
                      onClick={() => props.ctx.inspectSubagent?.(sub.sessionId)}
                      data-rc-tip={`Open ${sub.role}`}
                      class="inline-flex items-center gap-1.5 rounded-inner border border-border bg-surface-subtle px-2 py-0.5 text-2xs text-fg hover:bg-surface-muted transition-colors cursor-pointer disabled:cursor-default"
                    >
                      <SubagentStatusGlyph status={sub.status} size={11} />
                      <span class="truncate max-w-36">{sub.role}</span>
                    </button>
                  )}
                </For>
              </div>
            </Show>
            <Show
              when={!view().error}
              fallback={
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {view().error}
                </div>
              }
            >
              <Show when={view().summary}>
                <div
                  data-subagent-await-summary
                  class="px-3 py-2 bg-surface max-h-80 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words"
                >
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {view().summary!}
                  </StreamingMarkdown>
                </div>
              </Show>
            </Show>
          </div>
        )}
      </Show>

      <Show when={props.m.name() === "manage_subagents" && manageView()}>
        {(view) => (
          <div data-tool-subagent="manage" class="overflow-visible min-w-0 max-w-full">
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <Iconify icon="iconoven:graph-nodes" size={12} class="text-fg-muted shrink-0" />
                <span class="text-xs font-medium text-fg-secondary">Subagents</span>
                <span class="rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted">
                  {view().action}
                </span>
              </div>
              <Show when={view().matched.length > 0}>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {view().matched.length}
                </span>
              </Show>
            </div>
            <Show when={view().matched.length > 0}>
              <div class="divide-y divide-border-subtle bg-surface">
                <For each={view().matched}>
                  {(sub) => (
                    <div class="px-3 py-1.5 flex items-center gap-2 min-w-0 text-xs">
                      <SubagentStatusGlyph status={sub.status} size={12} />
                      <span class="font-medium text-fg truncate min-w-0 flex-1">{sub.role}</span>
                      <span class="text-2xs text-fg-muted shrink-0">
                        {subagentStatusMeta(sub.status).label}
                      </span>
                      <Show when={props.ctx.inspectSubagent}>
                        <button
                          type="button"
                          ref={press}
                          onClick={() => props.ctx.inspectSubagent?.(sub.sessionId)}
                          data-rc-tip={`Open ${sub.role}`}
                          aria-label={`Open ${sub.role}`}
                          class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
                        >
                          <Iconify icon="iconoven:arrow-up-right" size={12} />
                        </button>
                      </Show>
                    </div>
                  )}
                </For>
              </div>
            </Show>
            <Show
              when={!view().error}
              fallback={
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {view().error}
                </div>
              }
            >
              <Show when={view().summary}>
                <Show
                  when={view().action === "transcript"}
                  fallback={
                    <div class="border-t border-border-subtle px-3 py-2 bg-surface max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                      <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                        {view().summary!}
                      </StreamingMarkdown>
                    </div>
                  }
                >
                  <div class="border-t border-border-subtle px-3 py-2 bg-surface max-h-80 overflow-y-auto overscroll-contain font-mono text-2xs leading-relaxed text-fg-secondary whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                    {view().summary}
                  </div>
                </Show>
              </Show>
            </Show>
          </div>
        )}
      </Show>
    </>
  );
}
