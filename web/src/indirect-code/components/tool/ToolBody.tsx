import { Match, Show, Switch, onCleanup } from "solid-js";
import { isMcpToolName } from "../../utils/mcpTools";
import { isSubagentToolName } from "../../utils/subagentTools";
import { isSwarmToolName } from "../../utils/swarmTools";
import { followTail, recordToolScroll, restoreToolScroll } from "../../utils/scrollMemory";
import { ToolFooter } from "./ToolFooter";
import { ToolContextBodies } from "./ToolContextBodies";
import { ToolEditBodies } from "./ToolEditBodies";
import { ArrivalSpillBanner, ToolSearchBodies } from "./ToolSearchBodies";
import { ToolQuestionBodies } from "./ToolQuestionBodies";
import { ToolWidgetBodies } from "./ToolWidgetBodies";
import { ToolMcpBodies } from "./ToolMcpBodies";
import { ToolSubagentBodies } from "./ToolSubagentBodies";
import { ToolSwarmBodies } from "./ToolSwarmBodies";
import { ToolAppBodies } from "./ToolAppBodies";
import type { ToolPartProps } from "./toolUnitModel";

const EDIT_TOOL_BODIES: ReadonlySet<string> = new Set([
  "edit",
  "read",
  "write",
]);

const SCRIPT_TOOL_BODIES: ReadonlySet<string> = new Set([
  "run_code",
]);

const CONTEXT_TOOL_BODIES: ReadonlySet<string> = new Set([
  "explore",
  "inspect_images",
  "session_history",
  "checkpoint",
  "message_user",
  "finish_entire_request",
  "goal",
]);

const WIDGET_TOOL_BODIES: ReadonlySet<string> = new Set([
  "widget_set",
  "widget_read",
  "widget_edit",
  "widget_lint",
  "widget_list",
  "todo",
  "use_skill",
]);

const APP_TOOL_BODIES: ReadonlySet<string> = new Set([
  "app_stage",
  "app_manifest_set",
  "app_backend_test",
  "app_frontend_lint",
  "app_deploy",
  "app_server_logs",
]);

/** Tools whose body is wrapped prose/cards rather than unwrapped horizontal code/terminal output. */
const WRAPPED_TOOL_BODIES: ReadonlySet<string> = new Set([
  "explore",
  "inspect_images",
  "session_history",
  "checkpoint",
  "message_user",
  "finish_entire_request",
  "question",
  "todo",
  "goal",
  "use_skill",
  "bg_cancel",
  "fetch_url",
  "invoke_subagent",
  "send_message",
  "await_subagents",
  "manage_subagents",
  "swarm",
  "post_message",
  "read_board",
  "swarm_wait",
  "swarm_plan",
  "app_stage",
  "app_manifest_set",
  "app_backend_test",
  "app_frontend_lint",
  "app_deploy",
  "app_server_logs",
]);

/**
 * The scrolling container of one tool body. It is the ONLY scroll surface of
 * a tool: the body components render their blocks with overflow-visible, so a
 * tool never shows nested scrollbars. Scroll position and tail-follow are
 * recorded here on the tool's row key.
 */
export function ToolBody(props: ToolPartProps) {
  const isWrapped = () => WRAPPED_TOOL_BODIES.has(props.m.name());
  return (
    <div
      data-tool-body={props.m.name()}
      ref={(el) => {
        restoreToolScroll(props.m.key(), el);
        requestAnimationFrame(() => restoreToolScroll(props.m.key(), el));
        onCleanup(followTail(el, () => props.m.open() && props.running));
      }}
      onScroll={(e) => recordToolScroll(props.m.key(), e.currentTarget)}
      class="mt-1 mb-2 rounded-control border border-border bg-surface-subtle max-h-96 overflow-auto overscroll-contain"
    >
      {/* Code/diff/terminal tools use min-w-full w-fit so separator borders stretch
          across horizontal scroll; wrapped prose/context tools stay bounded to w-full
          min-w-0 max-w-full so long tokens wrap cleanly on narrow mobile viewports. */}
      <div class={isWrapped() ? "w-full min-w-0 max-w-full" : "min-w-full w-fit"}>
        <Switch fallback={<ToolSearchBodies {...props} />}>
          <Match when={EDIT_TOOL_BODIES.has(props.m.name())}>
            <ToolEditBodies {...props} />
          </Match>
          <Match when={SCRIPT_TOOL_BODIES.has(props.m.name())}>
            <Show when={props.m.spill().spilled && !props.m.bgRunning()}>
              <ArrivalSpillBanner spill={props.m.spill()} />
            </Show>
            <ToolEditBodies {...props} />
          </Match>
          <Match when={CONTEXT_TOOL_BODIES.has(props.m.name())}>
            <ToolContextBodies {...props} />
          </Match>
          <Match when={props.m.name() === "question"}>
            <ToolQuestionBodies {...props} />
          </Match>
          <Match when={WIDGET_TOOL_BODIES.has(props.m.name())}>
            <ToolWidgetBodies {...props} />
          </Match>
          <Match when={isMcpToolName(props.m.name())}>
            <ToolMcpBodies {...props} />
          </Match>
          <Match when={isSubagentToolName(props.m.name())}>
            <ToolSubagentBodies {...props} />
          </Match>
          <Match when={isSwarmToolName(props.m.name())}>
            <ToolSwarmBodies {...props} />
          </Match>
          <Match when={APP_TOOL_BODIES.has(props.m.name())}>
            <ToolAppBodies {...props} />
          </Match>
        </Switch>
        <ToolFooter facts={props.m.footer()} />
      </div>
    </div>
  );
}
