import { createEffect, createMemo, For, Show, onCleanup } from "solid-js";
import { createStore, reconcile } from "solid-js/store";
import { press } from "../../ds/motion/press";
import { createShimmerStyle } from "../../ds/motion/shimmer";
import { createDisclosure, DisclosureBody, DisclosureTrigger } from "./Disclosure";
import { StreamingMarkdown } from "./StreamingMarkdown";
import { followTail } from "../utils/scrollMemory";
import { Icon as Iconify } from "../../components/icon";
import type { ChatMessage, ContentBlock, RenderBlock, RenderBlockSeries, ToolUnit, TurnEntry } from "../types";
import { partitionToolSegs } from "../utils/toolSegs";
import type { ToolSeg } from "../utils/toolSegs";
import { groupTitle, specialTitle, talkAggregateTitle } from "../utils/titles";
import { isBlockRunning, groupToolRuns } from "../utils/blockRuns";
import { extractSubagentSessionId } from "../utils/subagentTools";
import { tryParseArgs } from "../utils/tools";
import { formatDurationSecs } from "../utils/format";
import { useToolUnitModel } from "./tool/toolUnitModel";
import { ToolUnitHeader } from "./tool/ToolUnitHeader";
import { ToolBody } from "./tool/ToolBody";
import { sharedBlobUrlCache } from "../utils/blobUrlCache";
import { hasNonWhitespace } from "../live";
import type { LightboxItem, LightboxOpenOptions } from "../hooks/useImageLightbox";


/** Read-only exploration tools stay closed-header-only during multi-tool
 * parallel waves so 5+ concurrent reads/searches never jump vertically. */
const PARALLEL_QUIET_READONLY_TOOLS = new Set(["read", "glob", "search", "inspect"]);

/** Reactive transcript state shared by aggregate rows. */
export interface TranscriptRenderCtx {
  renderBlocks: () => RenderBlock[];
  sessionStatus: () => string;
  isPinned?: () => boolean;
  messages: () => ChatMessage[];
  thinkingStart: () => number | null;
  thinkingElapsed: () => number;
  toolProgress: () => Record<string, string>;
  elapsedLabel: (ms: number) => string;
  specialProgress: (units: ToolUnit[]) => string | undefined;
  thinkingIndex: () => number;
  verboseChat: () => boolean;
  hideToolMessages: () => boolean;
  setPreviewFile: (v: import("../types").PreviewFile | null) => void;
  turnClock: () => number;
  toolStarts: () => Record<string, number>;
  activeSession: () => import("../types").SessionSummary | null;
  activeSessionId?: () => string;
  /** True when the active conversation is in Talk mode (keeps turn aggregates collapsed with latest-action titles). */
  isTalkMode?: () => boolean;
  pendingApproval: () => import("../types").PendingApproval | null;
  projects: () => import("../types").Project[];
  /** Live background job registry — lets bash/run_code rows keep spinning
   * and streaming after their detach, independent of the turn. */
  backgroundJobs: () => import("../hooks/useBackground").BgTask[];
  /** Per-job streamed output (bg_output chunks + bg_check seed). */
  bgOutput: () => Record<string, string>;
  /** 1s ticker while any job runs, for elapsed labels. */
  bgClock: () => number;
  /** Live child subagents of the active session (Phase 1 multi-agent harness). */
  subagents?: () => import("../types").SubagentInfo[];
  /** Shared 1Hz clock while any subagent runs. */
  subagentClock?: () => number;
  /** Opens a specific child subagent session in full screen. */
  inspectSubagent?: (childSessionId: string) => void;
  /** Stops (or kills) a running subagent from its transcript card. */
  cancelSubagent?: (childSessionId: string, opts?: { kill?: boolean }) => Promise<boolean> | void;
  /** Loaded gateway models for consistent human model badge display. */
  models?: () => import("../context").GatewayModel[];
  /** Live Swarm snapshot of the active session (Phase 2 Swarm mode). */
  swarmState?: () => import("../types").SwarmStateSnapshot | null;
  /** Opens the Swarm panel on the requested tab. */
  openSwarmPane?: (tab?: import("../types").SwarmTab) => void;
  /** Opens the Swarm Board jumped & highlighted at `#seq`. */
  jumpToSwarmSeq?: (seq: number) => void;
  /** Drills into a Swarm worker's live transcript inside SwarmPane. */
  inspectSwarmMember?: (memberName: string) => void;
  /** Optional daemon command sender for lazy CAS blob resolution (`get_blob`). */
  send?: (payload: import("../daemon-protocol").DaemonCommand) => void;
  /** Opens the shared fullscreen zoom/pan ImageLightbox. */
  openLightbox?: (items: LightboxItem[], startIndex?: number, opts?: LightboxOpenOptions) => void;
}

/** Thinking as a tool-style row: header (label + timer, no icon) with an
 * incremental Markdown body. Open by default while the turn runs, closed after —
 * unless the user toggled it explicitly. */
function renderThinkingRow(
  ctx: TranscriptRenderCtx,
  entry: Extract<TurnEntry, { kind: "thinking" }>,
  openByDefault: () => boolean,
  hidden: () => boolean,
  live: () => boolean,
  streaming: () => boolean,
  running: () => boolean,
  suppressHeader: () => boolean = () => false,
  allowAutomatic: () => boolean = () => true,
) {
  const key = `${entry.msg.id}:think:${entry.nth}`;
  const { open, toggle } = createDisclosure(() => `${running()}:${live()}`, openByDefault, allowAutomatic);
  const shimmerStyle = createShimmerStyle(live);
  const effectiveOpen = () => (suppressHeader() ? true : open());
  const label = () =>
    live()
      ? `Thinking ${formatDurationSecs(ctx.thinkingElapsed())}`
      : entry.msg.thinkingDuration !== undefined
        ? `Thought ${formatDurationSecs(entry.msg.thinkingDuration)}`
        : open()
          ? "Hide thinking"
          : "Thought";
  return (
    <div class="w-full min-w-0 flex flex-col" style={hidden() ? { display: "none" } : undefined} data-thinking-row={key}>
      <Show when={!suppressHeader()}>
        <DisclosureTrigger
          open={open()}
          aria-expanded={open()}
          aria-label={label()}
          onClick={toggle}
          class="text-xs"
        >
          <span class={`truncate min-w-0 tabular-nums ${live() ? "ui-shimmer font-medium text-fg-secondary" : "text-fg-muted group-hover/disc:text-fg-secondary"}`} style={shimmerStyle()}>{label()}</span>
        </DisclosureTrigger>
      </Show>
      <DisclosureBody open={effectiveOpen()} keepMounted={running()}>
        <div
          ref={(el) => onCleanup(followTail(el, () => effectiveOpen() && streaming()))}
          class={`rc-markdown w-full text-xs leading-relaxed break-words overflow-x-auto overflow-y-auto max-h-64 ${suppressHeader() ? "pl-0" : "pl-5"} py-1 text-fg-muted`}
        >
          <StreamingMarkdown basic streaming={streaming()} active={effectiveOpen() && !hidden()}>
            {entry.block.reasoning || "Thinking…"}
          </StreamingMarkdown>
        </div>
      </DisclosureBody>
    </div>
  );
}

/**
 * The turn aggregate: one card per contiguous tool execution/thinking run.
 * Open by default while it is the live active tail, auto-collapsed once finished
 * or superseded — while preserving any post-finish manual expansion.
 * Questions stay collapsed here; the questionnaire renders separately.
 */
function renderTurnAggregate(
  ctx: TranscriptRenderCtx,
  series: () => RenderBlockSeries,
) {
  // NOTE: ctx.renderBlocks() is the FULL list (sealed blocks + live
  // tail; the <For> in TranscriptView slices by seal); the running turn
  // is always the newest block, which always renders.
  const running = createMemo(() => isBlockRunning(ctx.renderBlocks(), series(), ctx.sessionStatus()));
  const hasRunningSubagent = createMemo(() => {
    const subs = ctx.subagents?.();
    if (!subs || subs.length === 0) return false;
    for (const u of series().units) {
      if (u.call?.toolName !== "invoke_subagent") continue;
      const sid = extractSubagentSessionId(
        tryParseArgs(u.call.toolArgs),
        u.result?.toolResult,
        u.result?.toolDetails,
      );
      if (!sid) continue;
      const match = subs.find((s) => s.sessionId === sid);
      if (match && (match.status === "running" || match.status === "waiting")) return true;
    }
    return false;
  });
  const isTalkMode = createMemo(() =>
    ctx.isTalkMode ? ctx.isTalkMode() : (ctx.activeSession?.()?.options?.mode || "").toLowerCase() === "talk",
  );
  const onlyThinking = createMemo(() => series().entries.every((e) => e.kind === "thinking") && series().units.length === 0);
  const singleThinking = createMemo(() => onlyThinking() && series().entries.length === 1);
  // Tool aggregates always auto-collapse when finished or superseded (even if
  // the user clicked/scrolled in the transcript during the run, detaching pin).
  // Standalone thinking-only blocks retain unpinned-reading preservation.
  const allowAutoCollapse = () => (onlyThinking() ? (ctx.isPinned ? ctx.isPinned() : true) : true);
  const summary = createMemo(() => specialTitle(series().units, {
    thoughts: series().entries.filter((e) => e.kind === "thinking").length,
  }));
  const { open, toggle } = createDisclosure(
    () => `${running()}:${hasRunningSubagent()}`,
    () => !isTalkMode() && (running() || hasRunningSubagent()),
    allowAutoCollapse,
  );
  const lastTurnId = () => series().extras.at(-1)?.id ?? series().msg.id;
  /** Live tail: the turn's latest call, or any call with live progress
   * (parallel in-flight). Only the tail spins/auto-opens; when a new
   * entry arrives the previous one falls back to closed on its own. */
  const tailCallId = createMemo<string | undefined>(() => {
    const units = series().units;
    for (let i = units.length - 1; i >= 0; i--) {
      const call = units[i]?.call;
      if (call) return call.toolId;
    }
    return undefined;
  });
  const isActive = (u: ToolUnit) => {
    const s = series();
    const lastMsg = s.extras.at(-1) ?? s.msg;
    return running() && !u.result && !!u.call?.toolId && (
      ctx.toolStarts()[u.call.toolId] != null || ctx.toolProgress()[u.call.toolId] != null ||
      ctx.pendingApproval()?.callId === u.call.toolId ||
      (lastMsg.streaming === true &&
        u.call.toolId === tailCallId() &&
        lastMsg.blocks.some((b) => b.toolId === u.call?.toolId)));
  };
  const isPending = (u: ToolUnit) => {
    const s = series();
    const lastMsg = s.extras.at(-1) ?? s.msg;
    return running() && !u.result && !!u.call?.toolId &&
      lastMsg.blocks.some((b) => b.type === "tool_call" && b.toolId === u.call?.toolId);
  };
  const activeWaveCount = createMemo(() => {
    if (!running()) return 0;
    let n = 0;
    for (const u of series().units) {
      if (isActive(u)) n++;
    }
    return n;
  });
  const inParallelWave = () => activeWaveCount() > 1;
  const lastEntryIdx = () => (series().entries?.length ?? 0) - 1;
  /** A stale thinking timer (snapshot restart mid-tools) must not spin:
   * live only while the turn's tail is still thinking. */
  const tailIsThinking = () => series().entries?.[lastEntryIdx()]?.kind === "thinking";
  const thinkingHidden = () => !ctx.verboseChat();
  const visibleRuns = createMemo(() => groupToolRuns(series().entries));
  const singleThinkingEntry = () => {
    const first = series().entries[0];
    return singleThinking() && first?.kind === "thinking" ? first : undefined;
  };
  const singleThinkingLive = () => {
    const e = singleThinkingEntry();
    return Boolean(e && tailIsThinking() && running() && e.isNewest && e.msg.id === lastTurnId() && ctx.thinkingStart() !== null);
  };
  const tailThinkingEntry = () => {
    const last = series().entries[lastEntryIdx()];
    return last?.kind === "thinking" ? last : undefined;
  };
  const tailThinkingLive = () => {
    const e = tailThinkingEntry();
    return Boolean(e && running() && e.isNewest && e.msg.id === lastTurnId() && ctx.thinkingStart() !== null);
  };
  const totalThinkingDurationSecs = createMemo(() => {
    let sum = 0;
    let found = false;
    const seenMsgs = new Set<string>();
    for (const entry of series().entries) {
      if (entry.kind !== "thinking" || seenMsgs.has(entry.msg.id)) continue;
      seenMsgs.add(entry.msg.id);
      if (entry.msg.thinkingDuration !== undefined) {
        sum += entry.msg.thinkingDuration;
        found = true;
      }
    }
    return found ? sum : undefined;
  });
  const headerShimmerActive = createMemo(() => (
    onlyThinking() ? (tailThinkingLive() || (thinkingHidden() && running())) : running()
  ));
  const shimmerStyle = createShimmerStyle(headerShimmerActive);
  const bodyAllowed = () => !(onlyThinking() && thinkingHidden());
  const effectiveOpen = () => open() && bodyAllowed();
  const headerLabel = () => {
    if (isTalkMode()) {
      return talkAggregateTitle(series().units, {
        running: running(),
        thinkingLive: !thinkingHidden() && tailThinkingLive(),
        thinkingElapsedSecs: ctx.thinkingElapsed(),
        thoughts: series().entries.filter((entry) => entry.kind === "thinking").length,
        lastThinkingDurationSecs: onlyThinking() ? totalThinkingDurationSecs() : undefined,
      });
    }
    if (!bodyAllowed() && running()) return "Thinking…";
    const e = singleThinkingEntry();
    if (e) {
      if (singleThinkingLive()) return `Thinking ${formatDurationSecs(ctx.thinkingElapsed())}`;
      return e.msg.thinkingDuration !== undefined
        ? `Thought ${formatDurationSecs(e.msg.thinkingDuration)}`
        : "Thought";
    }
    return summary();
  };
  return (
    <div
      data-tool-aggregate={series().id || series().msg.id}
      data-talk-aggregate={isTalkMode() ? "" : undefined}
      class="w-full min-w-0 flex flex-col my-0.5"
      style={onlyThinking() && thinkingHidden() && !running() ? { display: "none" } : undefined}
    >
      <DisclosureTrigger
        open={effectiveOpen()}
        aria-expanded={effectiveOpen()}
        onClick={() => {
          if (bodyAllowed()) toggle();
        }}
        data-step-rail-header=""
        chevronSize={13}
        paddingClass="py-1.5"
        class="text-xs text-fg-muted hover:text-fg"
      >
        <span data-thinking-label={singleThinking() ? "" : undefined} class={`truncate min-w-0 tabular-nums ${headerShimmerActive() ? "ui-shimmer font-medium text-fg-secondary" : ""}`} style={shimmerStyle()}>
          {headerLabel()}
        </span>
        <Show when={ctx.specialProgress(series().units)}>
          {(t) => (
            <span class="font-mono text-2xs text-fg-muted truncate max-w-[40%] sm:max-w-[14rem]">
              {t()}
            </span>
          )}
        </Show>
      </DisclosureTrigger>
      <DisclosureBody open={effectiveOpen()} keepMounted={running()}>
        <div class="ml-1.5 mt-1 mb-1.5 pl-3 border-l border-border space-y-0.5 min-w-0">
          <For each={series().entries}>
            {(entry, ei) => {
              const tail = () => ei() === lastEntryIdx();
              if (entry.kind === "tools") {
                return renderToolSegs(ctx, entry.msg.id, () => visibleRuns().get(entry.id) ?? [], running, isActive, isPending, inParallelWave);
              }
              if (entry.kind === "thinking") {
                // Stale snapshot restarts must not spin: live only while
                // the tail is still thinking AND the clock is actually on.
                const live = () => tail() && tailIsThinking() && running() && entry.isNewest &&
                  entry.msg.id === lastTurnId() && ctx.thinkingStart() !== null;
                const content = () => hasNonWhitespace(entry.block.reasoning);
                return renderThinkingRow(ctx, entry, () => (live() && content()) || (open() && onlyThinking()), thinkingHidden, live, live, running, singleThinking, allowAutoCollapse);
              }
              const siblingImages = () =>
                series().entries
                  .filter((e): e is Extract<TurnEntry, { kind: "image" }> => e.kind === "image")
                  .map((e) => e.block);
              return renderImageBlock(ctx, entry.block, siblingImages);
            }}
          </For>
        </div>
      </DisclosureBody>
    </div>
  );
}

/** Assistant content: series renders aggregate (if any) + message text together in one balloon. */
export function AssistantTurnContent(props: { ctx: TranscriptRenderCtx; block: RenderBlock; finished: boolean }) {
  return (
    <Show when={props.block.kind === "series" ? props.block : undefined}
      fallback={renderSingleAssistant(props.ctx, props.block.msg)}>
      {(series) => (
        <div data-assistant-message={series().textMsg?.id || series().msg.id} class="w-full min-w-0 space-y-2.5">
          <Show when={series().entries.length > 0}>
            {renderTurnAggregate(props.ctx, series)}
          </Show>
          <Show when={series().textMsg}>
            {(textMsg) => {
              const siblingImages = () => textMsg().blocks.filter((b) => b.type === "image");
              return (
                <For each={textMsg().blocks}>
                  {(block) => (
                    <Show
                      when={block.type === "image"}
                      fallback={
                        <Show when={block.type === "text" && hasNonWhitespace(block.text)}>
                          <div class="rc-markdown w-full text-sm leading-relaxed break-words overflow-x-auto">
                            <StreamingMarkdown streaming={textMsg().streaming} sessionId={props.ctx.activeSessionId?.()}>{block.text}</StreamingMarkdown>
                          </div>
                        </Show>
                      }
                    >
                      {renderImageBlock(props.ctx, block, siblingImages)}
                    </Show>
                  )}
                </For>
              );
            }}
          </Show>
        </div>
      )}
    </Show>
  );
}

/** Plain assistant bubble for turns with no tools and no thinking. */
function renderSingleAssistant(ctx: TranscriptRenderCtx, msg: ChatMessage) {
  const siblingImages = () => msg.blocks.filter((b) => b.type === "image");
  return (
    <div data-assistant-message={msg.id} class="w-full min-w-0 space-y-2.5">
      <For each={msg.blocks}>
        {(block) => (
          <Show
            when={block.type === "image"}
            fallback={
              <Show when={block.type === "text" && hasNonWhitespace(block.text)}>
                <div class="rc-markdown w-full text-sm leading-relaxed break-words overflow-x-auto">
                  <StreamingMarkdown streaming={msg.streaming} sessionId={ctx.activeSessionId?.()}>{block.text}</StreamingMarkdown>
                </div>
              </Show>
            }
          >
            {renderImageBlock(ctx, block, siblingImages)}
          </Show>
        )}
      </For>
    </div>
  );
}


function renderImageBlock(
  ctx: TranscriptRenderCtx,
  block: ContentBlock,
  getSiblings?: () => ContentBlock[],
) {
  const sessionId = () => ctx.activeSessionId?.() || ctx.activeSession?.()?.id;
  const resolveSrc = (b: ContentBlock) =>
    sharedBlobUrlCache.resolveImageBlock(b, ctx.send, sessionId()) ||
    (b.imageData ? `data:${b.imageMime || "image/jpeg"};base64,${b.imageData}` : undefined);
  const src = () => resolveSrc(block);

  const openBlockLightbox = () => {
    if (!ctx.openLightbox) {
      ctx.setPreviewFile({
        name: "attached image",
        mime: block.imageMime || "image/jpeg",
        dataUrl: src(),
      });
      return;
    }
    const siblings = getSiblings?.() ?? [];
    const list = siblings.length > 0 && siblings.includes(block) ? siblings : [block];
    const activeIdx = Math.max(0, list.indexOf(block));
    const items: LightboxItem[] = list.map((b, i) => {
      const sha = b.imageSha256;
      const label = list.length > 1 ? `Image ${i + 1}` : "Image";
      return {
        id: `block-img:${sha || b.blobKey || i}`,
        title: label,
        mime: b.imageMime || undefined,
        downloadName: label,
        src: () => resolveSrc(b),
        loading: () => (sha ? sharedBlobUrlCache.isLoading(sha) : false),
        error: () => (sha ? sharedBlobUrlCache.blobError(sha) : undefined),
        onEnsure: () => {
          if (sha && ctx.send) sharedBlobUrlCache.requestBlob(sha, ctx.send, sessionId());
        },
        onRetry: () => {
          if (sha && ctx.send) sharedBlobUrlCache.retryBlob(sha, ctx.send, sessionId());
        },
      };
    });
    ctx.openLightbox(items, activeIdx);
  };

  return (
    <Show
      when={src()}
      fallback={
        <div class="flex items-center gap-1.5 text-2xs text-fg-muted border border-border rounded-control px-2.5 py-1.5">
          <Iconify icon="iconoven:image" size={12} />
          <span>{block.imageSha256 && ctx.send ? "Loading image…" : block.text || "Attached image"}</span>
        </div>
      }
    >
      <button
        type="button"
        ref={press}
        onClick={openBlockLightbox}
        class="group/imgblock relative inline-block rounded-control overflow-hidden border border-border hover:border-border-strong transition-colors cursor-zoom-in"
        data-rc-tip="Open fullscreen"
        aria-label="Open image fullscreen"
      >
        <img src={src()} class="max-h-64 max-w-full object-contain block" />
        <span
          aria-hidden="true"
          class="rc-image-expand-overlay pointer-events-none absolute top-2 right-2 inline-flex h-7 w-7 items-center justify-center rounded-inner border border-border bg-surface/90 text-fg shadow-raised backdrop-blur-xs opacity-0 group-hover/imgblock:opacity-100 group-focus-visible/imgblock:opacity-100 transition-opacity"
        >
          <Iconify icon="iconoven:maximize" size={13} />
        </span>
      </button>
    </Show>
  );
}

/**
 * Per-run collapsible sub-groups (explore/command runs) inside the
 * aggregate card. Same grouping as before, keyed on the series card so
 * state never collides across fused messages.
 */
function renderToolSegs(ctx: TranscriptRenderCtx, msgId: string, units: () => ToolUnit[], running: () => boolean, isActive: (u: ToolUnit) => boolean = running, isPending = isActive, inParallelWave: () => boolean = () => false) {
  // Partition consecutive explore/command runs into collapsible groups
  // (pure helper — algorithm lives in utils/toolSegs, covered by tests).
  const [state, setState] = createStore<{ segs: (ToolSeg & { id: string })[] }>({ segs: [] });
  createEffect(() => setState("segs", reconcile(
    partitionToolSegs(units(), true).map((seg) => ({ ...seg, id: segKey(seg) })), { merge: true },
  )));
  // Key by the first call so a growing subgroup retains its DOM and scroll.
  const segKey = (seg: ToolSeg) =>
    seg.kind === "unit"
      ? `u:${seg.unit.call?.toolId || seg.unit.result?.toolId || "i" + seg.idx}`
      : `g:${seg.cat}:${seg.units[0]?.call?.toolId || seg.units[0]?.result?.toolId || "0"}`;
  return (
    <div class="w-full min-w-0 space-y-0.5" style={{ "overflow-anchor": "none" }}>
      <For each={state.segs}>
        {(seg) => {
          if (seg.kind === "unit")
            return (
              <div class="w-full min-w-0" data-toolseg={segKey(seg)} style={{ "overflow-anchor": "none" }}>
                {renderToolUnit(ctx, msgId, seg.unit, seg.idx, running, () => isActive(seg.unit), inParallelWave)}
              </div>
            );
          const active = () => running() && seg.units.some(isPending);
          // Sub-groups open while they hold live work and always auto-collapse
          // when their work or the parent aggregate finishes; post-finish manual
          // opens stay preserved because `phase` remains `"false:false"`.
          const { open, toggle } = createDisclosure(() => `${running()}:${active()}`, active);
          return (
            <div class="w-full min-w-0 flex flex-col" data-toolseg={segKey(seg)} style={{ "overflow-anchor": "none" }}>
              <Show when={seg.units.length > 1}>
                <DisclosureTrigger
                  open={open()}
                  aria-expanded={open()}
                  onClick={toggle}
                  class="text-xs text-fg-muted hover:text-fg"
                >
                  <span class="truncate min-w-0">{groupTitle(seg.cat, seg.units)}</span>
                </DisclosureTrigger>
              </Show>
              <DisclosureBody open={seg.units.length === 1 || open()} keepMounted={running()}>
                <div class={seg.units.length > 1 ? "ml-1.5 border-l border-border-subtle pl-3 space-y-0.5 mt-0.5 min-w-0" : "space-y-0.5 min-w-0"} style={{ "overflow-anchor": "none" }}>
                  <For each={seg.units}>
                    {(u) => {
                      // Keep fallback keys relative to the complete tool run.
                      const gi = units().findIndex((item) => item.call?.toolId === u.call?.toolId);
                      return renderToolUnit(ctx, msgId, u, gi >= 0 ? gi : 0, running, () => isActive(u), inParallelWave);
                    }}
                  </For>
                </div>
              </DisclosureBody>
            </div>
          );
        }}
      </For>
    </div>
  );
}

function renderToolUnit(ctx: TranscriptRenderCtx, msgId: string, u: ToolUnit, ui: number, running: () => boolean, active: () => boolean, inParallelWave: () => boolean = () => false) {
  const quietParallelReadOnly = () =>
    inParallelWave() &&
    active() &&
    !u.result &&
    PARALLEL_QUIET_READONLY_TOOLS.has(u.call?.toolName || "");
  const m = useToolUnitModel(ctx, msgId, u, ui, running, () => active() && !quietParallelReadOnly());
  const part = { ctx, msgId, u, m, get running() { return running(); }, get active() { return active(); } };
  return (
    <div class="w-full min-w-0 flex flex-col">
      <ToolUnitHeader {...part} />
      <DisclosureBody open={m.openBody()} keepMounted={running()}>
        <ToolBody {...part} />
      </DisclosureBody>
    </div>
  );
}
