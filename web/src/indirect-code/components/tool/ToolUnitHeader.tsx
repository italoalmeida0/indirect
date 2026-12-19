import { Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { createShimmerStyle } from "../../../ds/motion/shimmer";
import { absoluteRemotePath, collapseCwd } from "../../paths";
import {
  bgJobSummary,
  conciseBgSummary,
  decapitalizeToolTarget,
  latestReadProgress,
  latestToolProgress,
} from "../../transcript";
import { latestExploreProgress } from "../../utils/contextTools";
import { isMcpToolName } from "../../utils/mcpTools";
import { ShellCmd } from "../CodeBlock";
import { FileIcon } from "../../presentation";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import type { ToolPartProps } from "./toolUnitModel";

export function ToolUnitHeader(props: ToolPartProps) {
  const targetPath = () => {
    const n = props.m.name();
    if (isMcpToolName(n)) return "";
    const a = props.m.args();
    if (a.path) return String(a.path);
    if (a.file) return String(a.file);
    if (n === "widget_set" && a.src_file) return String(a.src_file);
    if (Array.isArray(a.edits) && a.edits.length === 1) {
      return String(a.edits[0]?.path || a.edits[0]?.file || "");
    }
    return "";
  };

  const isBgRefTool = () => {
    const n = props.m.name();
    return n === "bg_check" || n === "bg_tail" || n === "bg_cancel";
  };

  const bgLinkedJob = () => {
    if (!isBgRefTool()) return undefined;
    const a = props.m.args();
    const details = props.u.result?.toolDetails as any;
    const jobId = String(a.job_id || a.id || details?.background_job_id || "").trim();
    if (!jobId) return undefined;
    return props.ctx.backgroundJobs?.().find((j) => j.id === jobId);
  };

  const bgExplicitSummary = () => {
    if (!isBgRefTool()) return "";
    const env = props.m.mergedEnv();
    const details = props.u.result?.toolDetails as any;
    return conciseBgSummary(env?.summary ?? details?.summary);
  };

  const bgResolvedSummary = () => bgExplicitSummary() || bgJobSummary(bgLinkedJob());

  const isMonoIdentifier = () => {
    const n = props.m.name();
    if (n === "bg_tail") return !bgResolvedSummary();
    return (
      n === "use_skill" ||
      n === "widget_set" ||
      n === "widget_edit" ||
      n === "widget_read" ||
      n === "widget_lint" ||
      isMcpToolName(n)
    );
  };

  const verbActive = () =>
    Boolean((props.running && props.active && !props.u.result) || props.m.subagentRunning());
  const verbShimmerStyle = createShimmerStyle(verbActive);

  const isCommandTool = () => {
    const n = props.m.name();
    return n === "bash" || n === "run_code" || n === "exec_script" || n === "python";
  };

  const rowIcon = () => {
    const baseIcon = props.m.sum().icon;
    if (isBgRefTool() && baseIcon === "lucide:terminal") {
      const kind = bgLinkedJob()?.kind;
      if (kind === "run_code" || kind === "exec_script") return "mdi:language-javascript";
      if (kind === "python") return "mdi:language-python";
    }
    return baseIcon;
  };

  const rowTarget = () => {
    const n = props.m.name();
    if (n === "bg_await") {
      const raw = props.m.sleepLabel();
      const sep = raw.indexOf(" · ");
      if (sep >= 0) {
        return `${raw.slice(0, sep + 3)}${decapitalizeToolTarget(raw.slice(sep + 3))}`;
      }
      return decapitalizeToolTarget(raw);
    }
    const base = props.m.sum().target;
    if (n === "send_message") {
      const liveRole = props.m.subagent()?.role?.trim();
      if (liveRole) return liveRole.length > 80 ? `${liveRole.slice(0, 80)}…` : liveRole;
    }
    if (n === "invoke_subagent") {
      const liveRole = props.m.subagent()?.role?.trim();
      if (liveRole && (base === "subagent" || base === props.m.subagentId())) {
        return liveRole.length > 80 ? `${liveRole.slice(0, 80)}…` : liveRole;
      }
    }
    if (isBgRefTool()) {
      let resolved = base;
      if (!bgExplicitSummary()) {
        const fallbackSummary = bgJobSummary(bgLinkedJob());
        if (fallbackSummary) {
          if (n === "bg_cancel") {
            resolved = fallbackSummary;
          } else {
            const hashIdx = base.indexOf("#L");
            resolved = hashIdx >= 0 ? `${fallbackSummary}${base.slice(hashIdx)}` : fallbackSummary;
          }
        }
      }
      return decapitalizeToolTarget(resolved);
    }
    if ((isCommandTool() && Boolean(props.m.taskSummary())) || n === "bg_list" || n === "explore") {
      return decapitalizeToolTarget(base);
    }
    return base;
  };

  const exploreStep = () =>
    props.m.name() === "explore" && props.running && props.active && !props.u.result
      ? latestExploreProgress(props.m.prog())
      : "";

  const readProgress = () =>
    props.m.name() === "read" && props.running && props.active && !props.u.result
      ? latestReadProgress(props.m.prog())
      : "";

  const inspectImagesProgress = () =>
    props.m.name() === "inspect_images" && props.running && props.active && !props.u.result
      ? latestToolProgress(props.m.prog())
      : "";

  const rowChildren = () => (
    <>
      <span class="inline-flex w-3.5 shrink-0 items-center justify-center">
        <Show
          when={props.m.subagentRunning()}
          fallback={
            <Iconify
              icon={rowIcon()}
              size={13}
              class="shrink-0 text-fg-muted group-hover/tool:text-fg-secondary transition-colors"
            />
          }
        >
          <NeuralMatrixLoader size={12} class="text-accent" />
        </Show>
      </span>
      <span class={`shrink-0 ${verbActive() ? "ui-shimmer font-medium text-fg-secondary" : "text-fg-muted"}`} style={verbShimmerStyle()}>{props.m.sum().verb}</span>
      <span class="flex items-center gap-1 sm:gap-1.5 min-w-0 flex-1">
        <span
          class="inline-flex items-center gap-1 sm:gap-1.5 min-w-0 flex-1"
          data-rc-tip={
            targetPath()
              ? absoluteRemotePath(
                  targetPath(),
                  props.ctx.activeSession()?.cwd || "",
                  props.ctx.projects().find((p: { protected?: boolean }) => p.protected)?.path,
                )
              : undefined
          }
        >
          <Show when={targetPath()}><FileIcon path={targetPath()} size={13} /></Show>
          <Show when={isCommandTool() && !props.m.taskSummary()} fallback={
            <span class={`truncate text-fg-secondary group-hover/tool:text-fg min-w-0 transition-colors ${isMonoIdentifier() ? "font-mono text-xs" : ""}`}>{rowTarget()}</span>
          }>
            <span class="truncate text-fg-secondary group-hover/tool:text-fg min-w-0 text-xs transition-colors"><ShellCmd prompt={props.m.name() === "run_code" || props.m.name() === "exec_script" || props.m.name() === "python" ? "> " : "$ "} text={collapseCwd(props.m.bashHeaderCmd(), props.ctx.activeSession()?.cwd || "")} /></span>
          </Show>
        </span>
      </span>
      <Show when={props.m.sum().statAdd != null || props.m.sum().statDel != null}>
        <span class="font-mono text-2xs shrink-0 tabular-nums">
          <Show when={(props.m.sum().statAdd || 0) > 0}>
            <span class="text-success">+{props.m.sum().statAdd}</span>
          </Show>
          <Show when={(props.m.sum().statAdd || 0) > 0 && (props.m.sum().statDel || 0) > 0}>
            <span class="text-fg-muted"> </span>
          </Show>
          <Show when={(props.m.sum().statDel || 0) > 0}>
            <span class="text-danger">-{props.m.sum().statDel}</span>
          </Show>
        </span>
      </Show>
      <Show when={props.m.syntaxWarning()}>
        {(warn) => {
          const tip = () =>
            warn().line
              ? `Syntax warning · Line ${warn().line}: ${warn().message}`
              : `Syntax warning · ${warn().message}`;
          return (
            <span
              data-tool-syntax-warning
              data-rc-tip={tip()}
              aria-label={tip()}
              class="inline-flex items-center shrink-0 text-warning"
            >
              <Iconify icon="lucide:alert-triangle" size={12} class="shrink-0" />
            </span>
          );
        }}
      </Show>
      <Show when={props.m.ptcInfo()}>
        {(ptc) => {
          const tip = () =>
            ptc().isPtc ? "QuickJS read-only sandbox" : "Read-only script sandbox";
          return (
            <span
              data-tool-ptc-badge
              data-rc-tip={tip()}
              aria-label={tip()}
              class="inline-flex items-center shrink-0 text-info"
            >
              <Iconify icon="lucide:shield-check" size={12} class="shrink-0" />
            </span>
          );
        }}
      </Show>
      <Show when={props.m.subagentForked()}>
        <span
          data-subagent-forked
          data-rc-tip="Forked from parent context"
          aria-label="Forked from parent context"
          class="inline-flex items-center shrink-0 text-info"
        >
          <Iconify icon="lucide:git-branch" size={12} class="shrink-0" />
        </span>
      </Show>
      <Show when={props.m.name() === "invoke_subagent" && props.m.subagent()?.hasPendingApproval}>
        <span
          data-subagent-pending-approval
          data-rc-tip="Waiting for permission approval"
          aria-label="Waiting for permission approval"
          class="inline-flex items-center shrink-0"
        >
          <UnreadDot size="sm" tone="warning" />
        </span>
      </Show>
      <Show when={props.m.sum().stat && props.m.sum().statAdd == null}>
        <span data-tool-stat class="hidden sm:inline text-2xs text-fg-muted shrink-0 tabular-nums">{props.m.sum().stat}</span>
      </Show>
      <Show when={props.m.name() === "invoke_subagent" && props.m.subagentRunning() && props.m.subagent()?.currentTool}>
        <Show when={props.m.sum().stat && props.m.sum().statAdd == null}>
          <span aria-hidden="true" data-subagent-meta-sep class="hidden sm:inline text-2xs text-fg-muted/55 shrink-0 select-none">·</span>
        </Show>
        <span data-subagent-current-tool class="font-mono text-2xs text-fg-muted truncate max-w-[30%] sm:max-w-[10rem]">
          {props.m.subagent()!.currentTool}
        </span>
      </Show>
      <Show when={exploreStep()}>
        {(step) => (
          <span data-explore-step class="font-mono text-2xs text-accent truncate max-w-[30%] sm:max-w-[14rem]">{step()}</span>
        )}
      </Show>
      <Show when={readProgress()}>
        {(progress) => (
          <span data-read-progress class="font-mono text-2xs text-accent tabular-nums truncate max-w-[30%] sm:max-w-[14rem]">{progress()}</span>
        )}
      </Show>
      <Show when={inspectImagesProgress()}>
        {(progress) => (
          <span data-inspect-images-progress class="font-mono text-2xs text-accent tabular-nums truncate max-w-[30%] sm:max-w-[14rem]">{progress()}</span>
        )}
      </Show>
      <Show when={props.m.elapsed() && !props.m.isDetachedBg()}>
        <Show
          when={
            props.m.name() === "invoke_subagent" &&
            ((props.m.sum().stat && props.m.sum().statAdd == null) ||
              (props.m.subagentRunning() && props.m.subagent()?.currentTool))
          }
        >
          <span
            aria-hidden="true"
            data-subagent-meta-sep
            class={`text-2xs text-fg-muted/55 shrink-0 select-none ${
              props.m.subagentRunning() && props.m.subagent()?.currentTool ? "" : "hidden sm:inline"
            }`}
          >
            ·
          </span>
        </Show>
        <span data-tool-duration class="text-2xs text-fg-muted tabular-nums shrink-0">{props.m.elapsed()}</span>
      </Show>
      <Show when={props.m.expandable()}>
        <Iconify
          icon="lucide:chevron-right"
          size={12}
          class={`shrink-0 text-fg-muted group-hover/tool:text-fg-secondary transition-transform duration-150 ${props.m.open() ? "rotate-90 text-fg-secondary" : ""}`}
        />
      </Show>
    </>
  );

  return (
    <Show
      when={props.m.expandable()}
      fallback={
        <div class="group/tool flex w-[calc(100%+0.75rem)] -mx-1.5 px-1.5 py-0.5 items-center gap-1 sm:gap-1.5 rounded-md text-xs">
          {rowChildren()}
        </div>
      }
    >
      <button
        type="button"
        ref={press}
        aria-expanded={props.m.open()}
        onClick={props.m.toggle}
        class="group/tool flex w-[calc(100%+0.75rem)] -mx-1.5 px-1.5 py-0.5 items-center gap-1 sm:gap-1.5 rounded-md text-left text-xs cursor-pointer hover:bg-surface-muted/60 transition-colors"
      >
        {rowChildren()}
      </button>
    </Show>
  );
}
