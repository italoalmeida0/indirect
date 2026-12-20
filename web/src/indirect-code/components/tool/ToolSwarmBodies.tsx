import { For, Show, createMemo } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import {
  authorToneVar,
  buildSwarmMentionUniverse,
  parsePostMessageView,
  parseReadBoardView,
  parseSwarmPlanView,
  parseSwarmToolView,
  parseSwarmWaitView,
  shortModelLabel,
  swarmMemberStatusMeta,
  swarmMentionUniverseEqual,
  swarmWorkspaceMeta,
} from "../../utils/swarmTools";
import { SwarmAntAvatar, type SwarmAntState } from "../swarm/SwarmAntAvatar";
import { SwarmMarkdownBody } from "../swarm/SwarmBoardTab";
import { StreamingMarkdown } from "../StreamingMarkdown";
import type { ToolPartProps } from "./toolUnitModel";

const SWARM_ACTION_LABELS: Record<string, string> = {
  title: "Set title",
  add: "Spawned worker",
  status: "Checked roster",
  models: "Listed models",
  model: "Switched model",
  kill: "Removed worker",
  channel: "Updated channel",
  transcript: "Read transcript",
};

function OpenSwarmBoardButton(props: { onClick: () => void; class?: string }) {
  return (
    <button
      type="button"
      ref={press}
      data-swarm-tool-open-board
      data-rc-tip="Open Swarm Board"
      onClick={() => props.onClick()}
      class={`rc-swarm-ant-hover-march ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1.5 shrink-0${
        props.class ? ` ${props.class}` : ""
      }`}
    >
      <SwarmAntAvatar
        name="coordinator"
        isCoordinator
        state="idle"
        variant="inline"
        size="xs"
        hoverMarch
      />
      <span class="ui-button-label">Open Swarm Board</span>
    </button>
  );
}

function antStateMapEqual(
  a: ReadonlyMap<string, SwarmAntState>,
  b: ReadonlyMap<string, SwarmAntState>,
): boolean {
  if (a === b) return true;
  if (a.size !== b.size) return false;
  for (const [k, v] of a) {
    if (b.get(k) !== v) return false;
  }
  return true;
}

function stringSetsEqual(a: ReadonlySet<string>, b: ReadonlySet<string>): boolean {
  if (a === b) return true;
  if (a.size !== b.size) return false;
  for (const v of a) {
    if (!b.has(v)) return false;
  }
  return true;
}

export function ToolSwarmBodies(props: ToolPartProps) {
  const mentionUniverse = createMemo(
    () => {
      const n = props.m.name();
      if (n !== "swarm" && n !== "post_message" && n !== "read_board") return undefined;
      const sw = props.ctx.swarmState?.();
      return sw ? buildSwarmMentionUniverse(sw) : undefined;
    },
    undefined,
    {
      equals: (a, b) => {
        if (a === b) return true;
        if (!a || !b) return false;
        return swarmMentionUniverseEqual(a, b);
      },
    },
  );

  const headSeq = createMemo(() => {
    const n = props.m.name();
    if (n !== "swarm" && n !== "post_message" && n !== "read_board") return 0;
    return props.ctx.swarmState?.()?.headSeq ?? 0;
  });

  const swarmView = createMemo(() => {
    if (props.m.name() !== "swarm") return null;
    return parseSwarmToolView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      Boolean(props.u.result?.isError),
    );
  });

  const postView = createMemo(() => {
    if (props.m.name() !== "post_message") return null;
    return parsePostMessageView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      Boolean(props.u.result?.isError),
      mentionUniverse(),
    );
  });

  const readView = createMemo(() => {
    if (props.m.name() !== "read_board") return null;
    return parseReadBoardView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      Boolean(props.u.result?.isError),
    );
  });

  const waitView = createMemo(() => {
    if (props.m.name() !== "swarm_wait") return null;
    return parseSwarmWaitView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      Boolean(props.u.result?.isError),
    );
  });

  const planView = createMemo(() => {
    if (props.m.name() !== "swarm_plan") return null;
    return parseSwarmPlanView(
      props.m.args(),
      props.m.rawOutput(),
      props.u.result?.toolDetails,
      Boolean(props.u.result?.isError),
    );
  });

  const inspectableMemberNames = createMemo(
    () => {
      const set = new Set<string>();
      if (props.m.name() !== "swarm" || !props.ctx.inspectSwarmMember) return set;
      const sw = props.ctx.swarmState?.();
      if (!sw) return set;
      for (const m of sw.members) {
        if (m.role !== "coordinator") set.add(m.name);
      }
      return set;
    },
    undefined,
    { equals: stringSetsEqual },
  );

  const canInspectName = (name: string) => inspectableMemberNames().has(name);

  const memberStateByLower = createMemo(
    () => {
      const map = new Map<string, SwarmAntState>();
      const n = props.m.name();
      if (n !== "swarm" && n !== "read_board") return map;
      const sw = props.ctx.swarmState?.();
      if (!sw) return map;
      for (const m of sw.members) {
        map.set(
          m.name.toLowerCase(),
          m.killed ? "killed" : m.lastError ? "error" : swarmMemberStatusMeta(m).effectiveState,
        );
      }
      return map;
    },
    undefined,
    { equals: antStateMapEqual },
  );

  const antStateOf = (name: string, fallback: SwarmAntState = "idle"): SwarmAntState =>
    memberStateByLower().get(name.trim().toLowerCase()) ?? fallback;

  const selfAgentName = createMemo(() => {
    if (props.m.name() !== "swarm_wait") return "coordinator";
    const s = props.ctx.activeSession?.();
    const sid = props.ctx.activeSessionId?.() || s?.id || "";
    const sw = props.ctx.swarmState?.();
    if (sid && sw) {
      const member = sw.members.find((m) => m.conversationId === sid);
      if (member) return member.name;
    }
    if (s?.kind === "swarm_worker" && s.agentName) return s.agentName;
    return "coordinator";
  });

  return (
    <>
      {/* swarm management tool */}
      <Show when={props.m.name() === "swarm" && swarmView()}>
        {(view) => {
          const actionLabel = () => SWARM_ACTION_LABELS[view().action] ?? `Swarm · ${view().action}`;
          const wsMeta = () => (view().workspace ? swarmWorkspaceMeta(view().workspace) : null);
          const primaryTarget = () => view().names[0];
          return (
            <div
              data-tool-swarm="swarm"
              data-swarm-action={view().action}
              class="rc-swarm-tool-card overflow-visible min-w-0 max-w-full"
            >
              <div class="bg-surface-subtle border-b border-border-subtle px-3 py-2 flex items-center gap-1.5 flex-wrap min-w-0">
                <SwarmAntAvatar
                  name="coordinator"
                  isCoordinator
                  state={props.m.running() ? "working" : view().error ? "error" : "idle"}
                  variant="inline"
                  size="xs"
                />
                <span class="text-xs font-medium text-fg shrink-0">{actionLabel()}</span>
                <Show when={view().title}>
                  <span class="text-xs text-fg-secondary truncate min-w-0">“{view().title}”</span>
                </Show>
                <For each={view().names}>
                  {(workerName) => (
                    <span
                      class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface pl-1 pr-1.5 py-px font-mono text-2xs text-fg shrink-0"
                    >
                      <SwarmAntAvatar
                        name={workerName}
                        state={view().action === "kill" ? "killed" : antStateOf(workerName, "idle")}
                        variant="inline"
                        size="xs"
                      />
                      <span>{workerName}</span>
                    </span>
                  )}
                </For>
                <Show when={wsMeta()}>
                  {(ws) => (
                    <span
                      data-rc-tip={ws().tipPrefix}
                      class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0"
                    >
                      <Iconify icon={ws().icon} size={11} class="text-fg-muted shrink-0" />
                      <span>{ws().label}</span>
                    </span>
                  )}
                </Show>
                <Show when={view().model}>
                  <span class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-px font-mono text-2xs text-fg-muted truncate max-w-44">
                    {shortModelLabel(view().model!)}
                  </span>
                </Show>
                <Show when={view().fork}>
                  <span class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface px-1.5 py-px text-2xs text-fg-muted shrink-0">
                    <Iconify icon="iconoven:git-fork" size={10} class="shrink-0" />
                    <span>fork: {view().fork}</span>
                  </span>
                </Show>
              </div>

              <Show when={view().brief}>
                <div
                  data-swarm-brief-body
                  class="border-b border-border-subtle bg-surface px-3 py-2 min-w-0 max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words"
                >
                  <SwarmMarkdownBody
                    text={view().brief!}
                    mentionUniverse={mentionUniverse()}
                    headSeq={headSeq()}
                    onClickSeq={props.ctx.jumpToSwarmSeq}
                    noNestedScroll
                    class="text-xs leading-relaxed"
                  />
                </div>
              </Show>

              <Show when={view().error}>
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {view().error}
                </div>
              </Show>

              <Show when={!view().error && view().summary && !view().brief}>
                <Show
                  when={view().action === "transcript"}
                  fallback={
                    <div class="px-3 py-2 bg-surface max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                      <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                        {view().summary!}
                      </StreamingMarkdown>
                    </div>
                  }
                >
                  <div class="px-3 py-2 bg-surface max-h-72 overflow-y-auto overscroll-contain text-2xs font-mono leading-relaxed text-fg-secondary whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                    {view().summary}
                  </div>
                </Show>
              </Show>

              <Show when={props.ctx.openSwarmPane || (primaryTarget() && canInspectName(primaryTarget()!))}>
                <div class="border-t border-border-subtle bg-surface-subtle px-3 py-1.5 flex items-center justify-end gap-1.5 flex-wrap">
                  <Show when={primaryTarget() && canInspectName(primaryTarget()!)}>
                    <button
                      type="button"
                      ref={press}
                      data-swarm-tool-inspect={primaryTarget()}
                      data-rc-tip={`Preview ${primaryTarget()} transcript`}
                      onClick={() => props.ctx.inspectSwarmMember?.(primaryTarget()!)}
                      class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1.5"
                    >
                      <Iconify icon="iconoven:eye" size={12} class="shrink-0" />
                      <span class="ui-button-label">Preview {primaryTarget()}</span>
                    </button>
                  </Show>
                  <Show when={props.ctx.openSwarmPane}>
                    <OpenSwarmBoardButton onClick={() => props.ctx.openSwarmPane?.("board")} />
                  </Show>
                </div>
              </Show>
            </div>
          );
        }}
      </Show>

      {/* post_message tool */}
      <Show when={props.m.name() === "post_message" && postView()}>
        {(view) => {
          const accentClass = () =>
            view().kind === "done"
              ? "border-l-2 border-l-success"
              : view().kind === "stall"
                ? "border-l-2 border-l-warning"
                : "";
          return (
            <div
              data-tool-swarm="post_message"
              data-swarm-seq={view().seq ?? undefined}
              class={`rc-swarm-tool-card overflow-visible min-w-0 max-w-full ${accentClass()}`}
            >
              <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center gap-1.5 flex-wrap min-w-0">
                <Show when={!view().seq && !view().channel && view().mentions.length === 0}>
                  <span class="text-xs font-medium text-fg-secondary">
                    {props.m.running() ? "Posting to board…" : "Board post"}
                  </span>
                </Show>
                <Show when={view().seq}>
                  <span class="inline-flex items-center rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-2xs font-medium text-fg tabular-nums shrink-0">
                    #{view().seq}
                  </span>
                </Show>
                <Show when={view().channel}>
                  <span class="inline-flex items-center gap-0.5 rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0">
                    <Iconify icon="iconoven:hashtag" size={10} class="text-fg-muted shrink-0" />
                    <span>{view().channel}</span>
                  </span>
                </Show>
                <For each={view().mentions.slice(0, 4)}>
                  {(mention) => {
                    const target = mention.slice(1);
                    const showAnt = !mention.startsWith("@#") && target.toLowerCase() !== "all";
                    return (
                      <span
                        data-swarm-mention-pill={mention}
                        class={`inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface ${
                          showAnt ? "pl-1 pr-1.5" : "px-1.5"
                        } py-px font-mono text-2xs font-medium shrink-0`}
                        style={{ color: `var(${authorToneVar(target.replace(/^#/, ""))})` }}
                      >
                        <Show when={showAnt}>
                          <SwarmAntAvatar name={target} state="idle" variant="inline" size="xs" />
                        </Show>
                        <span>{mention}</span>
                      </span>
                    );
                  }}
                </For>
                <Show when={view().seq && props.ctx.jumpToSwarmSeq}>
                  <button
                    type="button"
                    ref={press}
                    data-swarm-jump-seq={view().seq}
                    data-rc-tip={`Jump to #${view().seq} on Swarm Board`}
                    onClick={() => props.ctx.jumpToSwarmSeq?.(view().seq!)}
                    class="ml-auto ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1 shrink-0"
                  >
                    <span class="ui-button-label font-mono tabular-nums">Jump to #{view().seq}</span>
                    <Iconify icon="iconoven:arrow-up-right" size={11} class="shrink-0" />
                  </button>
                </Show>
              </div>
              <Show when={view().text}>
                <div
                  data-swarm-post-body
                  class="px-3 py-2 bg-surface max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words"
                >
                  <SwarmMarkdownBody
                    text={view().text}
                    mentionUniverse={mentionUniverse()}
                    headSeq={headSeq()}
                    onClickSeq={props.ctx.jumpToSwarmSeq}
                    noNestedScroll
                    class="text-xs leading-relaxed"
                  />
                </div>
              </Show>
              <Show when={view().error}>
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {view().error}
                </div>
              </Show>
            </div>
          );
        }}
      </Show>

      {/* read_board tool */}
      <Show when={props.m.name() === "read_board" && readView()}>
        {(view) => (
          <div data-tool-swarm="read_board" class="rc-swarm-tool-card overflow-visible min-w-0 max-w-full">
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center gap-1.5 flex-wrap min-w-0">
              <Iconify icon="iconoven:messages" size={12} class="text-fg-muted shrink-0" />
              <span class="text-xs font-medium text-fg-secondary">
                {view().mode === "status"
                  ? "Board roster status"
                  : view().mode === "seqs"
                    ? `Board messages (${view().seqs!.map((s) => `#${s}`).join(", ")})`
                    : view().mode === "since"
                      ? `Board since #${view().since}`
                      : "Recent board messages"}
              </span>
              <Show when={view().count > 0}>
                <span class="rounded-inner border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums">
                  {view().count}
                </span>
              </Show>
              <Show when={props.ctx.openSwarmPane}>
                <OpenSwarmBoardButton
                  class="ml-auto"
                  onClick={() => props.ctx.openSwarmPane?.("board")}
                />
              </Show>
            </div>
            <Show when={view().rows.length > 0}>
              <div
                data-swarm-read-board-rows
                class="max-h-72 overflow-y-auto overscroll-contain divide-y divide-border-subtle bg-surface"
              >
                <For each={view().rows}>
                  {(row) => (
                    <div class="px-3 py-2 space-y-1 min-w-0 text-xs">
                      <div class="flex items-center gap-1.5 min-w-0">
                        <button
                          type="button"
                          ref={press}
                          disabled={!props.ctx.jumpToSwarmSeq}
                          onClick={() => props.ctx.jumpToSwarmSeq?.(row.seq)}
                          data-rc-tip={`Jump to #${row.seq}`}
                          class="font-mono text-2xs text-accent hover:underline shrink-0 tabular-nums cursor-pointer disabled:cursor-default"
                        >
                          #{row.seq}
                        </button>
                        <span class="inline-flex items-center gap-1 shrink-0">
                          <SwarmAntAvatar
                            name={row.agent}
                            state={antStateOf(row.agent, "idle")}
                            variant="inline"
                            size="xs"
                          />
                          <span
                            class="font-medium text-2xs"
                            style={{ color: `var(${authorToneVar(row.agent)})` }}
                          >
                            {row.agent}
                          </span>
                        </span>
                      </div>
                      <div class="rc-markdown text-xs text-fg-secondary leading-relaxed min-w-0 [overflow-wrap:anywhere] break-words">
                        <SwarmMarkdownBody
                          text={row.text}
                          mentionUniverse={mentionUniverse()}
                          headSeq={Math.max(view().head ?? 0, headSeq())}
                          onClickSeq={props.ctx.jumpToSwarmSeq}
                          noNestedScroll
                          class="text-xs leading-relaxed"
                        />
                      </div>
                    </div>
                  )}
                </For>
              </div>
            </Show>
            <Show when={view().error}>
              <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                {view().error}
              </div>
            </Show>
            <Show when={!view().error && view().rawSummary}>
              <div class="px-3 py-2 bg-surface max-h-64 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                  {view().rawSummary!}
                </StreamingMarkdown>
              </div>
            </Show>
          </div>
        )}
      </Show>

      {/* swarm_wait quiet sleep row */}
      <Show when={props.m.name() === "swarm_wait" && waitView()}>
        {(view) => (
          <div
            data-tool-swarm="swarm_wait"
            class="px-3 py-1.5 bg-surface flex items-center gap-2 flex-wrap text-xs text-fg-muted min-w-0"
          >
            <SwarmAntAvatar
              name={selfAgentName()}
              state={view().error ? "error" : "waiting"}
              variant="inline"
              size="sm"
            />
            <span>
              Parked on board after{" "}
              <span class="font-mono text-fg-secondary tabular-nums">#{view().since}</span>
            </span>
            <span class="rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted shrink-0">
              {view().mentionsOnly ? "Mentions only" : "Any post"}
            </span>
            <Show when={view().note}>
              <span class="text-2xs text-fg-secondary truncate min-w-0">· {view().note}</span>
            </Show>
            <Show when={view().error}>
              <span class="text-danger font-mono text-2xs">{view().error}</span>
            </Show>
          </div>
        )}
      </Show>

      {/* swarm_plan compact update badge */}
      <Show when={props.m.name() === "swarm_plan" && planView()}>
        {(view) => (
          <div data-tool-swarm="swarm_plan" class="rc-swarm-tool-card overflow-visible min-w-0 max-w-full">
            <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center gap-2 flex-wrap min-w-0">
              <Iconify icon="iconoven:target" size={12} class="text-accent shrink-0" />
              <span class="text-xs font-medium text-fg truncate min-w-0">
                {view().goalTitle || "Updated Swarm plan"}
              </span>
              <Show when={view().threadTitles.length > 0}>
                <span class="rounded-inner border border-border bg-surface px-1.5 py-px text-2xs text-fg-muted tabular-nums shrink-0">
                  {view().threadTitles.length} {view().threadTitles.length === 1 ? "thread" : "threads"}
                </span>
              </Show>
              <Show when={props.ctx.openSwarmPane}>
                <button
                  type="button"
                  ref={press}
                  data-swarm-tool-open-overview
                  data-rc-tip="Open Swarm Overview"
                  onClick={() => props.ctx.openSwarmPane?.("overview")}
                  class="ml-auto rc-swarm-ant-hover-march ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1.5 shrink-0"
                >
                  <SwarmAntAvatar
                    name="coordinator"
                    isCoordinator
                    state="idle"
                    variant="inline"
                    size="xs"
                    hoverMarch
                  />
                  <span class="ui-button-label">Open Overview</span>
                </button>
              </Show>
            </div>
            <Show when={view().goalLine || view().threadTitles.length > 0}>
              <div class="px-3 py-2 bg-surface space-y-1.5 min-w-0">
                <Show when={view().goalLine}>
                  <div class="max-h-40 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed [overflow-wrap:anywhere] break-words">
                    <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                      {view().goalLine!}
                    </StreamingMarkdown>
                  </div>
                </Show>
                <Show when={view().threadTitles.length > 0}>
                  <div class="flex flex-wrap gap-1">
                    <For each={view().threadTitles}>
                      {(title) => (
                        <span class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-subtle px-2 py-0.5 text-2xs text-fg-secondary">
                          {title}
                        </span>
                      )}
                    </For>
                  </div>
                </Show>
              </div>
            </Show>
            <Show when={view().error}>
              <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                {view().error}
              </div>
            </Show>
          </div>
        )}
      </Show>
    </>
  );
}
