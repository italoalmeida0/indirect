import { MentionMenu } from "./MentionMenu";
import { batch, createEffect, createMemo, createSignal, For, Match, onCleanup, Show, Switch, useContext, type JSX } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { reducedMotion } from "../../ds/motion/reduced";
import { CompactionBalloon } from "./CompactionBalloon";
import { GoalEventPill } from "./GoalEventPill";
import { FileIcon } from "../presentation";
import { elapsedLabel, messageText, useRelativeNow } from "../utils/format";
import type { TranscriptRenderCtx } from "./TranscriptBlocks";
import { AssistantTurnContent } from "./TranscriptBlocks";
import { HistoryView } from "./HistoryView";
import { PluginsView } from "./plugins/PluginsView";
import { AppsView } from "./apps/AppsView";
import { HarnessAssistantHero } from "./HarnessAssistantHero";
import { ApprovalCard } from "./ApprovalCard";
import { QuestionPanel } from "./QuestionModal";
import { QueueCard } from "./QueueCard";
import { BackgroundCard } from "./BackgroundCard";
import { AssistantMsgActions, UserMsgActions } from "./MsgActions";
import { useComposerCtx, useHost, useSession, useTranscriptCtx, useModal, useUI, useTurnChanges, useBackground, SubagentsCtx, SwarmCtx, GoalCtx } from "../ctx";
import { parseSwarmHref } from "../utils/swarmTools";
import { Btn } from "../../ui";
import { TurnChangesBalloon } from "./TurnChangesBalloon";
import { blockTimestamp, blockTurnDuration, mapBalloonsToBlocks } from "../transcript";
import { hasNonWhitespace } from "../live";
import { isAppBuilderSession, isHarnessAssistantSession } from "../store/sessions";
import type { ChatMessage, RenderBlock } from "../types";

const INLINE_USER_CODE_RE = /(?<!`)`([^`\n]+)`(?!`)/g;

/** One visual turn group: an initiating user prompt (when present) plus its
 * following assistant blocks, keeping original RenderBlock identities intact. */
export interface TurnSlice {
  id: string;
  startIdx: number;
  userBlock: RenderBlock | null;
  assistantBlocks: RenderBlock[];
}

/** Group visible transcript blocks into turn sections so each user prompt owns
 * the assistant work beneath it without mutating or cloning RenderBlock items. */
export function groupBlocksIntoTurns(blocks: readonly RenderBlock[]): TurnSlice[] {
  const turns: TurnSlice[] = [];
  for (let i = 0; i < blocks.length; i++) {
    const block = blocks[i]!;
    const blockId = block.id || block.msg.id || `turn-${i}`;
    if (block.msg.role === "user" && !block.msg.goalDelivery) {
      turns.push({
        id: blockId,
        startIdx: i,
        userBlock: block,
        assistantBlocks: [],
      });
      continue;
    }
    const last = turns[turns.length - 1];
    if (last) {
      last.assistantBlocks.push(block);
    } else {
      turns.push({
        id: `orphan:${blockId}`,
        startIdx: i,
        userBlock: null,
        assistantBlocks: [block],
      });
    }
  }
  return turns;
}

/** Compact single-flow preview text for a stuck user prompt header. */
export function formatStickyPromptPreview(
  text: string,
  attachments?: readonly { name?: string }[],
): string {
  const compact = (text || "").replace(/\s+/g, " ").trim();
  if (compact) return compact;
  if (attachments && attachments.length > 0) {
    const first = (attachments[0]?.name || "").trim() || "Attached file";
    return attachments.length === 1 ? first : `${first} +${attachments.length - 1}`;
  }
  return "";
}

interface StickyPromptCacheEntry {
  blockTexts: (string | undefined)[];
  attLen: number;
  firstAttName: string | undefined;
  preview: string;
}

const stickyPromptPreviewCache = new WeakMap<ChatMessage, StickyPromptCacheEntry>();

function cachedStickyPromptPreview(msg: ChatMessage): string {
  const blocks = msg.blocks;
  const atts = msg.attachments;
  const attLen = atts?.length ?? 0;
  const firstAttName = attLen > 0 ? atts![0]?.name : undefined;
  const cached = stickyPromptPreviewCache.get(msg);
  if (cached && cached.attLen === attLen && cached.firstAttName === firstAttName && cached.blockTexts.length === blocks.length) {
    let same = true;
    for (let i = 0; i < blocks.length; i++) {
      const b = blocks[i]!;
      const t = b.type === "text" ? b.text : undefined;
      if (cached.blockTexts[i] !== t) {
        same = false;
        break;
      }
    }
    if (same) return cached.preview;
  }
  const blockTexts = new Array<string | undefined>(blocks.length);
  for (let i = 0; i < blocks.length; i++) {
    const b = blocks[i]!;
    blockTexts[i] = b.type === "text" ? b.text : undefined;
  }
  const preview = formatStickyPromptPreview(messageText(msg), atts);
  stickyPromptPreviewCache.set(msg, { blockTexts, attLen, firstAttName, preview });
  return preview;
}

export interface StickyTurnMetrics {
  id: string;
  /** In-flow user prompt bottom relative to scroll container top. */
  userBottomRel: number;
  /** Turn section bottom relative to scroll container top. */
  sectionBottomRel: number;
  /** True when the turn has visible sticky preview text and is not being edited. */
  eligible: boolean;
}

export interface StickyTurnResult {
  turnId: string | null;
  /** Negative Y translation while the next turn pushes the current sticky bar out. */
  pushY: number;
}

/** Determine which turn's user prompt should stick at the top of the transcript
 * scroll viewport and its push-out offset as the next turn arrives. */
export function resolveStickyTurnState(
  turns: readonly StickyTurnMetrics[],
  barHeight: number,
  scrollTop: number,
): StickyTurnResult {
  if (scrollTop <= 2 || turns.length === 0) return { turnId: null, pushY: 0 };
  const effectiveBarH = barHeight > 0 ? barHeight : 44;
  for (let i = 0; i < turns.length; i++) {
    const turn = turns[i]!;
    if (!turn.eligible) continue;
    if (turn.userBottomRel <= 4 && turn.sectionBottomRel > 8) {
      const pushY = turn.sectionBottomRel < effectiveBarH
        ? Math.round(turn.sectionBottomRel - effectiveBarH)
        : 0;
      return { turnId: turn.id, pushY };
    }
  }
  return { turnId: null, pushY: 0 };
}

/** Style inline single-backtick code spans in user messages while keeping whitespace/plain text intact. */
function renderUserText(text: string, compact = false): JSX.Element {
  if (!text.includes("`")) return text;
  const parts: JSX.Element[] = [];
  let last = 0;
  let match: RegExpExecArray | null;
  INLINE_USER_CODE_RE.lastIndex = 0;
  while ((match = INLINE_USER_CODE_RE.exec(text)) !== null) {
    if (match.index > last) {
      parts.push(text.slice(last, match.index));
    }
    parts.push(
      <code
        class={
          compact
            ? "rounded-xs bg-surface-muted px-1 py-px font-mono text-2xs text-fg border border-border-subtle [overflow-wrap:anywhere]"
            : "rounded-xs bg-surface px-1.5 py-0.5 font-mono text-xs text-fg border border-border-subtle"
        }
      >
        {match[1]}
      </code>,
    );
    last = match.index + match[0].length;
  }
  if (parts.length === 0) return text;
  if (last < text.length) parts.push(text.slice(last));
  return parts;
}

export function TranscriptView(props: {
  appFullscreen?: () => boolean;
  onExitAppFullscreen?: () => void;
}) {
  const t = useTranscriptCtx();
  const s = useSession();
  const h = useHost();
  const c = useComposerCtx();
  const m = useModal();
  const ui = useUI();
  const tc = useTurnChanges();
  const bg = useBackground();
  const sub = useContext(SubagentsCtx);
  const swarm = useContext(SwarmCtx);
  const goal = useContext(GoalCtx);
  const relativeNow = useRelativeNow();
  const isAppsOverlay = () =>
    Boolean(
      ui.appsView?.() &&
        !(ui.appsRoute?.().appId && ui.appsRoute?.().viewMode === "session"),
    );
  const isChildView = () => Boolean(s.isChildView?.());
  const isKilledChild = () =>
    Boolean(
      s.activeSession?.()?.swarmKilled ||
        s.activeSession?.()?.subagentKilled ||
        swarm?.activeSwarm()?.members.find((m) => m.conversationId === s.activeSessionId?.())?.killed ||
        (s.activeSessionId?.() &&
          sub?.subagentById(s.activeSessionId(), s.rootSessionId?.() || "")?.killed),
    );
  // Persistent balloons anchored to the last block of their turn.
  // When a new turn starts, the previous turn's balloon stays anchored above
  // the new turn's initiating message, never jumping to the tail.
  const balloonsByBlockId = createMemo(() =>
    mapBalloonsToBlocks(t.renderBlocks(), tc.balloons(), t.historyOldestTurn()),
  );
  const balloonsForBlock = (block: any) =>
    balloonsByBlockId().get(block.id || block.msg.id) || [];
  const compaction = () => t.sessionCompaction();
  const shouldShowCompactionBalloon = () =>
    Boolean(compaction()?.previousSummary || compaction()?.pinnedInitialGoal);
  const isHarnessAssistant = createMemo(
    () =>
      !s.draftMode() &&
      !isChildView() &&
      (Boolean(s.isHarnessAssistant?.()) || isHarnessAssistantSession(s.activeSession?.())),
  );
  const isAppBuilder = createMemo(
    () => !s.draftMode() && !isChildView() && isAppBuilderSession(s.activeSession?.()),
  );
  const isTalkMode = createMemo(() => {
    if (isChildView()) return false;
    const sess = s.activeSession?.();
    if (sess) {
      return s.isTalkSession
        ? s.isTalkSession(sess)
        : (sess.options?.mode || "").toLowerCase() === "talk";
    }
    return (c.agentMode?.() || "").toLowerCase() === "talk";
  });
  const showHarnessHero = createMemo(
    () =>
      isHarnessAssistant() &&
      Boolean(t.sessionLoaded?.()) &&
      t.messages().length === 0 &&
      t.sessionStatus() !== "running" &&
      !t.historyHasOlder() &&
      !shouldShowCompactionBalloon(),
  );
  const firstKeptBlockIdx = createMemo(() => {
    const cp = compaction();
    if (!cp) return -1;
    const cut = cp.keepFrom ?? 0;
    return t.visibleBlocks().findIndex((b) => (b.msg.srcIdx ?? t.blockRawIdx(b)) >= cut);
  });

  // Per-turn grouping with primitive-ID stability so streaming tokens or
  // appended assistant blocks inside a turn never remount the turn section.
  const turnSlices = createMemo(() => groupBlocksIntoTurns(t.visibleBlocks()));
  const turnSliceMap = createMemo(() => {
    const map = new Map<string, TurnSlice>();
    for (const slice of turnSlices()) map.set(slice.id, slice);
    return map;
  });
  const turnIds = createMemo(
    () => turnSlices().map((slice) => slice.id),
    [],
    { equals: (a, b) => a.length === b.length && a.every((v, i) => v === b[i]) },
  );

  // Sticky user prompt tracking: reads DOM rects only on scroll/resize/turn
  // changes (coalesced via rAF) and keeps zero in-flow layout height.
  const [stuckTurnId, setStuckTurnId] = createSignal<string | null>(null);
  const [stickyPushY, setStickyPushY] = createSignal(0);
  const sectionEls = new Map<string, HTMLElement>();
  const userPromptEls = new Map<string, HTMLElement>();
  let scrollEl: HTMLDivElement | null = null;
  let stickyShellEl: HTMLDivElement | null = null;
  let stickyFrame = 0;
  let stickyContentTimer: ReturnType<typeof setTimeout> | undefined;
  let lastStickySyncAt = 0;
  const STICKY_CONTENT_RESIZE_THROTTLE_MS = 150;

  const findLastUserSlice = (slices: readonly TurnSlice[]): TurnSlice | null => {
    for (let i = slices.length - 1; i >= 0; i--) {
      if (slices[i]!.userBlock) return slices[i]!;
    }
    return null;
  };

  const syncStickyPrompt = () => {
    lastStickySyncAt = performance.now();
    if (!scrollEl || ui.historyView() || ui.pluginsView?.() || isAppsOverlay() || s.draftMode()) {
      setStuckTurnId(null);
      setStickyPushY(0);
      return;
    }
    const slices = turnSlices();
    const scrollTop = scrollEl.scrollTop;
    if (slices.length === 0 || scrollTop <= 2) {
      setStuckTurnId(null);
      setStickyPushY(0);
      return;
    }
    const containerTop = scrollEl.getBoundingClientRect().top;
    const barH = stickyShellEl?.offsetHeight || 48;
    const effectiveBarH = barH > 0 ? barH : 44;
    const editingIdx = t.editingMsgIdx();

    const checkSlice = (slice: TurnSlice): StickyTurnResult | null => {
      const userBlock = slice.userBlock;
      if (!userBlock) return null;
      const sectionEl = sectionEls.get(slice.id);
      const userEl = userPromptEls.get(slice.id);
      if (!sectionEl || !userEl) return null;
      const sectionBottomRel = sectionEl.getBoundingClientRect().bottom - containerTop;
      if (sectionBottomRel <= 8) return null;
      const userBottomRel = userEl.getBoundingClientRect().bottom - containerTop;
      if (userBottomRel > 4) return null;
      const rawIdx = t.blockRawIdx(userBlock);
      const eligible = editingIdx !== rawIdx && cachedStickyPromptPreview(userBlock.msg) !== "";
      if (!eligible) return null;
      const pushY = sectionBottomRel < effectiveBarH ? Math.round(sectionBottomRel - effectiveBarH) : 0;
      return { turnId: slice.id, pushY };
    };

    // Fast O(1) check: since turns are non-overlapping in vertical flow, at most
    // one turn can satisfy (userBottomRel <= 4 && sectionBottomRel > 8). Check
    // the currently stuck turn and the last turn (when pinned) before scanning.
    const curId = stuckTurnId();
    if (curId) {
      const curSlice = turnSliceMap().get(curId);
      if (curSlice) {
        const hit = checkSlice(curSlice);
        if (hit) {
          setStuckTurnId(hit.turnId);
          setStickyPushY(hit.pushY);
          return;
        }
      }
    }
    if (t.transcriptScroll.isPinned()) {
      const lastSlice = findLastUserSlice(slices);
      if (lastSlice && lastSlice.id !== curId) {
        const hit = checkSlice(lastSlice);
        if (hit) {
          setStuckTurnId(hit.turnId);
          setStickyPushY(hit.pushY);
          return;
        }
      }
    }

    const metrics: StickyTurnMetrics[] = [];
    for (let i = 0; i < slices.length; i++) {
      const slice = slices[i]!;
      const userBlock = slice.userBlock;
      if (!userBlock) continue;
      const sectionEl = sectionEls.get(slice.id);
      const userEl = userPromptEls.get(slice.id);
      if (!sectionEl || !userEl) continue;
      const sectionRect = sectionEl.getBoundingClientRect();
      const sectionBottomRel = sectionRect.bottom - containerTop;
      if (sectionBottomRel <= 8) continue;
      const userRect = userEl.getBoundingClientRect();
      // Turns are in vertical DOM order: once a user prompt starts below the
      // sticky bar region, neither it nor any subsequent turn can be stuck.
      if (userRect.top > containerTop + effectiveBarH) break;
      const userBottomRel = userRect.bottom - containerTop;
      if (userBottomRel > 4) break;
      const rawIdx = t.blockRawIdx(userBlock);
      const preview = cachedStickyPromptPreview(userBlock.msg);
      const eligible = preview !== "" && editingIdx !== rawIdx;
      metrics.push({
        id: slice.id,
        userBottomRel,
        sectionBottomRel,
        eligible,
      });
    }
    const next = resolveStickyTurnState(metrics, barH, scrollTop);
    setStuckTurnId(next.turnId);
    setStickyPushY(next.pushY);
  };

  const scheduleStickySync = (reason: "default" | "content" = "default") => {
    if (typeof requestAnimationFrame !== "function") return;
    if (reason === "content") {
      // While pinned at bottom and the current tail turn is already solidly stuck,
      // content growth below the viewport cannot change which turn is stuck;
      // throttle ResizeObserver checks instead of running getBoundingClientRect every frame.
      if (t.transcriptScroll.isPinned() && stickyPushY() === 0) {
        const lastUser = findLastUserSlice(turnSlices());
        if (lastUser && stuckTurnId() === lastUser.id) {
          const elapsed = performance.now() - lastStickySyncAt;
          if (elapsed < STICKY_CONTENT_RESIZE_THROTTLE_MS) {
            if (stickyContentTimer === undefined && !stickyFrame) {
              stickyContentTimer = setTimeout(() => {
                stickyContentTimer = undefined;
                scheduleStickySync("default");
              }, STICKY_CONTENT_RESIZE_THROTTLE_MS - elapsed);
            }
            return;
          }
        }
      }
    } else if (stickyContentTimer !== undefined) {
      clearTimeout(stickyContentTimer);
      stickyContentTimer = undefined;
    }
    if (stickyFrame) return;
    stickyFrame = requestAnimationFrame(() => {
      stickyFrame = 0;
      syncStickyPrompt();
    });
  };

  onCleanup(() => {
    if (stickyContentTimer !== undefined) {
      clearTimeout(stickyContentTimer);
      stickyContentTimer = undefined;
    }
    if (stickyFrame && typeof cancelAnimationFrame === "function") {
      cancelAnimationFrame(stickyFrame);
      stickyFrame = 0;
    }
  });

  createEffect(() => {
    // Re-sync whenever turns, edit state, lane width, session, or view mode change.
    turnSlices();
    t.editingMsgIdx();
    ui.convWidthClass();
    s.activeSessionId();
    const hidden = ui.historyView() || ui.pluginsView?.() || isAppsOverlay() || s.draftMode();
    if (hidden) {
      setStuckTurnId(null);
      setStickyPushY(0);
      return;
    }
    scheduleStickySync();
  });

  const stuckTurn = createMemo(() => {
    const id = stuckTurnId();
    if (!id) return null;
    const slice = turnSliceMap().get(id);
    if (!slice?.userBlock) return null;
    if (t.editingMsgIdx() === t.blockRawIdx(slice.userBlock)) return null;
    const preview = cachedStickyPromptPreview(slice.userBlock.msg);
    if (!preview) return null;
    return {
      id,
      preview,
      attachmentCount: slice.userBlock.msg.attachments?.length ?? 0,
    };
  });

  const scrollToUserPrompt = (turnId: string) => {
    const container = scrollEl;
    const userEl = userPromptEls.get(turnId);
    if (!container || !userEl) return;
    t.transcriptScroll.detach();
    const containerTop = container.getBoundingClientRect().top;
    const userTop = userEl.getBoundingClientRect().top;
    const targetTop = Math.max(0, container.scrollTop + (userTop - containerTop) - 24);
    if (typeof container.scrollTo === "function") {
      container.scrollTo({ top: targetTop, behavior: reducedMotion() ? "auto" : "smooth" });
    } else {
      container.scrollTop = targetTop;
    }
    scheduleStickySync();
  };

  const renderCtx: TranscriptRenderCtx = {
    renderBlocks: t.renderBlocks,
    sessionStatus: t.sessionStatus,
    isPinned: t.transcriptScroll.isPinned,
    messages: t.messages,
    thinkingStart: t.thinkingStart,
    thinkingElapsed: t.thinkingElapsed,
    toolProgress: t.toolProgress,
    elapsedLabel,
    specialProgress: t.specialProgress,
    thinkingIndex: t.thinkingIndex,
    verboseChat: ui.verboseChat,
    hideToolMessages: () => !ui.verboseChat() || ui.hideToolMessages(),
    setPreviewFile: m.setPreviewFile,
    turnClock: t.turnClock,
    toolStarts: t.toolStarts,
    activeSession: s.activeSession,
    activeSessionId: s.activeSessionId,
    isTalkMode,
    pendingApproval: t.pendingApproval,
    projects: s.projects,
    backgroundJobs: bg.sessionJobs,
    bgOutput: bg.output,
    bgClock: bg.clock,
    ...(sub
      ? {
          subagents: sub.activeSubagents,
          subagentClock: sub.clock,
          inspectSubagent: (childSid: string) => s.openChildSession?.(childSid),
          cancelSubagent: (childSid: string, opts?: { kill?: boolean }) => sub.cancelSubagent(childSid, opts),
        }
      : {}),
    models: c.models,
    ...(swarm
      ? {
          swarmState: swarm.activeSwarm,
          openSwarmPane: (tab) => swarm.openPane(tab ?? "board"),
          jumpToSwarmSeq: (seq) => {
            void swarm.openAtSeq(seq);
          },
          inspectSwarmMember: (memberName) => swarm.inspectMember(memberName),
        }
      : {}),
    send: h.send,
    openLightbox: m.openLightbox,
  };
  let lastEditInputCaret: number | null = null;

  const renderBlockItem = (getBlock: () => RenderBlock, bi: () => number, registerUserEl?: (el: HTMLElement) => void) => {
    const msg = () => getBlock().msg;
    const blockId = () => getBlock().id || getBlock().msg.id;
    const isLast = () => blockId() === t.lastVisibleBlockId();
    const rawIdx = () => t.blockRawIdx(getBlock());
    const isHighlighted = () => {
      const hIdx = t.highlightedMsgIdx();
      if (hIdx === null) return false;
      const r = rawIdx();
      if (hIdx === r) return true;
      if (hIdx < r) return false;
      const vis = t.visibleBlocks();
      const next = vis[bi() + 1];
      if (next) return hIdx < t.blockRawIdx(next);
      const block = getBlock();
      if (block.kind === "series") {
        const lastExtra = block.extras.at(-1);
        const maxSrc = Math.max(
          r,
          block.textMsg?.srcIdx ?? r,
          lastExtra?.srcIdx ?? r,
        );
        return hIdx <= maxSrc + 2;
      }
      return hIdx <= r + 1;
    };
    const isFirstKeptBlock = () => {
      if (!shouldShowCompactionBalloon()) return false;
      const keptIdx = firstKeptBlockIdx();
      if (keptIdx !== -1) return bi() === keptIdx;
      return isLast();
    };
    const textOf = () => {
      const block = getBlock();
      return messageText(block.kind === "series" && block.textMsg ? block.textMsg : block.msg);
    };
    const isEditing = () => !isKilledChild() && t.editingMsgIdx() === rawIdx();
    return (
      <>
        <Show when={isFirstKeptBlock()}>
          <div class={`w-full ${ui.convWidthClass()} mx-auto`}>
            <CompactionBalloon
              compaction={compaction()}
              hasOlderAbove={bi() > 0 || t.historyHasOlder() || t.hiddenSeals() > 0}
            />
          </div>
        </Show>
        <div
          ref={(el) => {
            registerUserEl?.(el);
          }}
          data-transcript-id={blockId()}
          data-raw-idx={rawIdx()}
          data-highlighted={isHighlighted() ? "true" : undefined}
          class={`group/msg flex flex-col w-full ${ui.convWidthClass()} mx-auto transition-colors duration-300 ${
            isHighlighted() ? "rounded-surface ring-1 ring-accent bg-accent-subtle p-1 -m-1" : ""
          } ${
            msg().role === "user" && !msg().goalDelivery && !isEditing() ? "items-end" : "items-start"
          }`}
        >
        {/* ===== GOAL EVENT PILL (autonomous transitions — never a user bubble) ===== */}
        <Show when={msg().goalDelivery}>
          {(ev) => <GoalEventPill event={ev()} timestamp={msg().time} />}
        </Show>

        {/* ===== USER ===== */}
        <Show when={msg().role === "user" && !msg().goalDelivery}>
          <div class={isEditing() ? "w-full" : "flex min-w-0 flex-col items-end max-w-[90%] sm:max-w-[80%]"}>
            <Show when={!isEditing() && msg().attachments && msg().attachments!.length > 0}>
              <div class={`flex flex-wrap gap-1.5 mb-1.5 ${isEditing() ? "justify-start" : "justify-end"}`}>
                <For each={msg().attachments || []}>
                  {(file) => (
                    <button type="button" ref={press} data-rc-tip="Open preview" onClick={() => m.openStoredPreview(s.activeSessionId(), file.id, msg().attachments || [])} class="text-2xs bg-surface-subtle border border-border hover:border-border-strong px-2.5 py-1 rounded-control text-fg-secondary hover:text-fg flex items-center gap-1.5 transition-colors cursor-pointer">
                      <FileIcon path={file.name} size={13} />
                      <span class="truncate max-w-[14rem]">{file.name}</span>
                    </button>
                  )}
                </For>
              </div>
            </Show>
            {/* Inline edit mode (chatbot) */}
            <Show
              when={isEditing()}
              fallback={
                <Show when={hasNonWhitespace(textOf())}>
                  <div class="rc-user-bubble bg-surface-muted border border-border text-fg px-4 py-2.5 rounded-panel">
                    <p class="whitespace-pre-wrap break-words text-sm leading-relaxed">{renderUserText(textOf())}</p>
                  </div>
                </Show>
              }
            >
              <div class="w-full p-2.5 rounded-panel border border-border-strong bg-surface">
                <MentionMenu mentions={t.editMentions} inputId="rc-editing-msg" />
                <div class="flex flex-wrap gap-1.5 mb-2">
                  <For each={t.editingAttachments()}>{(file) => <span class="flex items-center gap-1.5 rounded-inner border border-border bg-surface-subtle pl-2 pr-1 py-0.5 text-xs text-fg-secondary">
                    <FileIcon path={file.name} size={13} />
                    <button type="button" data-rc-tip="Open preview" onClick={() => m.openMixedAttachmentPreview(s.activeSessionId(), { kind: "stored", file }, t.editingAttachments(), t.editAttachments.pendingAttachments())} class="cursor-pointer hover:underline hover:text-fg truncate max-w-[12rem]">{file.name}</button>
                    <button type="button" disabled={t.savingEdit()} data-rc-tip="Remove attachment" aria-label={`Remove ${file.name}`} onClick={() => t.setEditingAttachments((prev) => prev.filter((a) => a.id !== file.id))} class="inline-flex items-center justify-center p-1 rounded-inner cursor-pointer text-fg-muted hover:text-danger hover:bg-danger-subtle transition-colors disabled:opacity-40"><Iconify icon="iconoven:close" size={11} /></button>
                  </span>}</For>
                  <For each={t.editAttachments.pendingAttachments()}>{(file) => <span class="flex items-center gap-1.5 rounded-inner border border-border bg-surface-subtle pl-2 pr-1 py-0.5 text-xs text-fg-secondary">
                    <FileIcon path={file.name} size={13} />
                    <button type="button" data-rc-tip="Open preview" onClick={() => m.openMixedAttachmentPreview(s.activeSessionId(), { kind: "pending", file }, t.editingAttachments(), t.editAttachments.pendingAttachments())} class="cursor-pointer hover:underline hover:text-fg truncate max-w-[12rem]">{file.name}</button>
                    <button type="button" disabled={t.savingEdit()} data-rc-tip="Remove attachment" aria-label={`Remove ${file.name}`} onClick={() => t.editAttachments.removePendingAttachment(file.key)} class="inline-flex items-center justify-center p-1 rounded-inner cursor-pointer text-fg-muted hover:text-danger hover:bg-danger-subtle transition-colors disabled:opacity-40"><Iconify icon="iconoven:close" size={11} /></button>
                  </span>}</For>
                  <Show when={t.editAttachments.preparingAttachments()}><span role="status" class="text-xs text-fg-muted">Preparing files…</span></Show>
                </div>
                <textarea
                  id="rc-editing-msg"
                  disabled={t.savingEdit()}
                  onFocus={() => t.editMentions.setFocused(true)}
                  onSelect={(e) => t.editMentions.setCaret(e.currentTarget.selectionStart)}
                  onClick={(e) => t.editMentions.setCaret(e.currentTarget.selectionStart)}
                  onKeyUp={(e) => {
                    const pos = e.currentTarget.selectionStart;
                    if (lastEditInputCaret === pos) {
                      lastEditInputCaret = null;
                      return;
                    }
                    lastEditInputCaret = null;
                    t.editMentions.setCaret(pos);
                  }}
                  onPaste={(e) => { const files = Array.from(e.clipboardData?.files || []); if (files.length) { e.preventDefault(); void t.editAttachments.handleFiles(files); } }}
                  onDragOver={(e) => e.preventDefault()}
                  onDrop={(e) => {e.preventDefault(); void t.editAttachments.handleFiles(Array.from(e.dataTransfer?.files || []));}}
                  value={t.editingMsgText()}
                  onInput={(e) => {
                    const value = e.currentTarget.value;
                    const pos = e.currentTarget.selectionStart;
                    lastEditInputCaret = pos;
                    batch(() => {
                      t.updateEditingMsgText(value);
                      t.editMentions.setCaret(pos);
                    });
                  }}
                  onBlur={() => {t.editMentions.setFocused(false);}}
                  onKeyDown={(e) => {
                    if (e.isComposing || t.editMentions.keyDown(e)) return;
                    if ((e.ctrlKey || e.metaKey) && e.key === "Enter") {
                      // Works on mobile too (hardware keyboards); plain Enter
                      // keeps inserting newlines there.
                      e.preventDefault();
                      t.saveEditMsg(rawIdx(), msg());
                    } else if (e.key === "Escape") {
                      e.preventDefault();
                      t.cancelEditMsg();
                    }
                  }}
                  class="w-full bg-transparent text-fg text-sm outline-none resize-y min-h-[96px] leading-relaxed"
                  rows={4}
                  ref={(el) => {
                    const active = document.activeElement;
                    if (!active || active === document.body || active === el) {
                      setTimeout(() => el?.focus(), 40);
                    }
                  }}
                />
                <div class="flex justify-end items-center gap-2 mt-2 pt-2 border-t border-border-subtle">
                  <label data-rc-tip="Attach files" class="mr-auto relative inline-flex items-center justify-center p-1.5 rounded-control cursor-pointer text-fg-muted hover:text-fg hover:bg-surface-muted has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-ring transition-colors" aria-label="Attach files">
                    <Iconify icon="iconoven:paperclip" size={16} />
                    <input type="file" multiple disabled={t.savingEdit()} class="sr-only" onChange={(e) => {void t.editAttachments.handleFiles(e.currentTarget.files || []); e.currentTarget.value="";}} />
                  </label>
                  <Btn
                    variant="outline"
                    size="sm"
                    onClick={t.cancelEditMsg}
                  >
                    Cancel
                  </Btn>
                  <Btn
                    size="sm"
                    disabled={t.savingEdit() || t.editAttachments.preparingAttachments() > 0}
                    onClick={() => t.saveEditMsg(rawIdx(), msg())}
                  >
                    Save and send
                  </Btn>
                </div>
              </div>
            </Show>
            <Show when={!isEditing()}>
              <UserMsgActions
                forking={t.forking()}
                canFork={(() => { const b = getBlock(); return (b.kind === "series" ? b.extras.at(-1) || b.msg : b.msg).srcIdx != null; })()}
                showFork={!isChildView() && !isKilledChild() && !isAppBuilder()}
                showEdit={!isKilledChild()}
                showCopy={hasNonWhitespace(textOf())}
                copied={t.copiedMsgId() === msg().id}
                timestamp={blockTimestamp(getBlock())}
                now={relativeNow}
                onFork={() => t.forkMessage(getBlock())}
                onCopy={() => t.copyMsg(msg().id, textOf())}
                onEdit={() => t.startEditMsg(rawIdx(), msg())}
              />
            </Show>
          </div>
        </Show>

        {/* ===== ASSISTANT ===== */}
        <Show when={msg().role !== "user" && !msg().goalDelivery}>
          <div class="w-full min-w-0 flex flex-col items-start">
            {/* Loading dots while the first tokens arrive */}
            <Show
              when={
                t.sessionStatus() === "running" &&
                isLast() &&
                msg().blocks.length === 0
              }
            >
              <div class="dot-typing flex items-center gap-1.5 px-1 py-2">
                <span class="w-1.5 h-1.5 bg-fg-muted rounded-full inline-block" />
                <span class="w-1.5 h-1.5 bg-fg-muted rounded-full inline-block" />
                <span class="w-1.5 h-1.5 bg-fg-muted rounded-full inline-block" />
              </div>
            </Show>

            <AssistantTurnContent ctx={renderCtx} block={getBlock()} finished={t.sessionStatus() !== "running" || !isLast()} />

            {/* Hover actions (chatbot-style) */}
            <Show when={(t.sessionStatus() !== "running" || !isLast()) && !isEditing()}>
              <AssistantMsgActions
                duration={blockTurnDuration(getBlock()) != null ? elapsedLabel(blockTurnDuration(getBlock())!) : undefined}
                timestamp={blockTimestamp(getBlock())}
                now={relativeNow}
                forking={t.forking()}
                canFork={(() => { const b = getBlock(); return (b.kind === "series" ? b.textMsg || b.extras.at(-1) || b.msg : b.msg).srcIdx != null; })()}
                showFork={!isChildView() && !isKilledChild() && !isAppBuilder()}
                showRegenerate={!isKilledChild()}
                showCopy={hasNonWhitespace(textOf())}
                copied={t.copiedMsgId() === (() => { const b = getBlock(); return b.kind === "series" && b.textMsg ? b.textMsg.id : b.msg.id; })()}
                onFork={() => t.forkMessage(getBlock())}
                onCopy={() => { const b = getBlock(); t.copyMsg(b.kind === "series" && b.textMsg ? b.textMsg.id : b.msg.id, textOf()); }}
                onRegenerate={() => t.regenerateMsg(rawIdx())}
              />
            </Show>
          </div>
        </Show>
      </div>

      {/* Persistent per-turn file-changes balloon (never deleted) */}
      <For each={balloonsForBlock(getBlock()).filter((b) => (b.files?.length || 0) > 0)}>
        {(b) => (
          <div class={`w-full ${ui.convWidthClass()} mx-auto`}>
            <TurnChangesBalloon
              balloon={b}
              expanded={tc.isExpanded(`turn-${b.turnIndex}`)}
              onToggle={() => tc.toggleExpanded(`turn-${b.turnIndex}`)}
              live={b.live}
              onReview={() => tc.requestBalloons()}
            />
          </div>
        )}
      </For>
      </>
    );
  };

  const childViewApproval = () => {
    const activeId = s.activeSessionId();
    if (!activeId) return null;
    const direct = t.pendingApproval();
    if (direct && (!direct.sessionId || direct.sessionId === activeId)) {
      return direct;
    }
    if (!sub) return null;
    const rootId = s.rootSessionId?.() || "";
    return sub.pendingChildApprovals(rootId).find((p) => p.sessionId === activeId) ?? null;
  };
  const respondChildViewApproval = (
    decision: import("../types").ApprovalDecision,
    always?: boolean,
    ruleScope?: import("../types").ApprovalRuleScope,
    feedback?: string,
  ) => {
    const pa = childViewApproval();
    if (!pa) return;
    const direct = t.pendingApproval();
    if (direct && direct.callId === pa.callId) {
      t.respondApproval(decision, always, ruleScope, feedback);
      sub?.noteApprovalResolved(pa.sessionId, pa.callId);
    } else if (sub) {
      sub.respondChildApproval(pa, decision, always, ruleScope, feedback);
      t.noteApprovalResolved(pa.sessionId, pa.callId);
    }
  };

  return (
<>


{/* Chat Stream Viewport */}
<Switch
  fallback={
<Show when={!s.draftMode()}>
<div
  ref={(el) => {
    scrollEl = el;
    t.setChatContainerRef(el);
    if (typeof ResizeObserver !== "undefined") {
      const ro = new ResizeObserver(() => scheduleStickySync("default"));
      ro.observe(el);
      onCleanup(() => ro.disconnect());
    }
    onCleanup(() => {
      if (scrollEl === el) scrollEl = null;
    });
  }}
  onScroll={() => {
    t.onChatScroll();
    scheduleStickySync();
  }}
  onClick={(e) => {
    if (!swarm) return;
    const anchor = (e.target as HTMLElement | null)?.closest?.("a[href]") as HTMLAnchorElement | null;
    if (!anchor) return;
    const rawHref = anchor.getAttribute("href") || "";
    const parsed = parseSwarmHref(rawHref);
    if (!parsed) return;
    e.preventDefault();
    e.stopPropagation();
    void swarm.openAtSeq(parsed.seq);
  }}
  onWheel={(e) => { if (e.deltaY < 0) t.transcriptScroll.detach(); }}
  onPointerDown={() => t.transcriptScroll.detach()}
  onTouchMove={() => t.transcriptScroll.detach()}
  onKeyDown={(e) => { if (["ArrowUp", "PageUp", "Home"].includes(e.key)) t.transcriptScroll.detach(); }}
  tabindex="0"
  aria-label="Conversation"
  class="rc-transcript-scroll flex-1 min-h-0 overflow-y-auto overflow-x-hidden overscroll-contain px-4 sm:px-6 lg:px-8 select-text [overflow-anchor:none]"
>
{/* Zero-height sticky prompt anchor: sticks cleanly at top: 0 when scrolled below
    a turn's user message and inherits exact conversation lane alignment. */}
<Show when={stuckTurn()}>
  {(stuck) => (
    <div class="rc-sticky-prompt-anchor">
      <div
        ref={(el) => {
          stickyShellEl = el;
          scheduleStickySync();
          onCleanup(() => { if (stickyShellEl === el) stickyShellEl = null; });
        }}
        data-sticky-prompt-shell={stuck().id}
        data-stuck="true"
        class="rc-sticky-prompt-shell -mx-4 sm:-mx-6 lg:-mx-8 px-4 sm:px-6 lg:px-8"
        style={stickyPushY() ? { transform: `translateY(${stickyPushY()}px)` } : undefined}
      >
        <div class={`w-full ${ui.convWidthClass()} mx-auto`}>
          <button
            type="button"
            data-sticky-prompt={stuck().id}
            onClick={() => scrollToUserPrompt(stuck().id)}
            aria-label="Scroll to prompt"
            class="rc-sticky-prompt-btn group/sticky pointer-events-auto w-full flex items-center gap-2.5 text-left px-3 py-1.5 sm:px-3.5 sm:py-2 rounded-control cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
          >
            <span class="min-w-0 flex-1 text-xs sm:text-[13px] leading-snug text-fg line-clamp-2 break-words [overflow-wrap:anywhere]">
              {renderUserText(stuck().preview, true)}
            </span>
            <Show when={stuck().attachmentCount > 0}>
              <span class="inline-flex items-center gap-1 shrink-0 rounded-inner border border-border bg-surface-muted px-1.5 py-0.5 text-2xs text-fg-secondary tabular-nums">
                <Iconify icon="iconoven:paperclip" size={11} class="text-fg-muted shrink-0" />
                <span>{stuck().attachmentCount}</span>
              </span>
            </Show>
            <Iconify
              icon="iconoven:arrow-up"
              size={13}
              class="shrink-0 text-fg-muted group-hover/sticky:text-fg transition-colors"
            />
          </button>
        </div>
      </div>
    </div>
  )}
</Show>
<div
  ref={(el) => {
    t.setChatContentRef(el);
    if (typeof ResizeObserver !== "undefined") {
      const ro = new ResizeObserver(() => scheduleStickySync("content"));
      ro.observe(el);
      onCleanup(() => ro.disconnect());
    }
  }}
  class="pt-6 pb-8 space-y-5"
>
  <Show when={showHarnessHero()}>
    <div class="py-8 sm:py-14">
      <HarnessAssistantHero />
    </div>
  </Show>
  {/* Conversation Messages.
      buildRenderBlocks fuses consecutive assistant messages that
      are tool-only into one "series" block. Index bookkeeping
      below stays on RAW message positions: series extras are
      skipped for actions, and the lead keeps its own raw index so
      every per-message op still maps 1:1 to the daemon
      transcript — fusing is purely visual. */}
  <Show when={t.historyHasOlder() || t.hiddenSeals() > 0}>
    <div class="flex justify-center">
      <button
        type="button"
        ref={press}
        onClick={() => t.loadOlder()}
        disabled={t.loadingOlder()}
        class="flex items-center gap-1.5 px-3 py-1 rounded-pill text-xs text-fg-secondary border border-border bg-surface-subtle hover:text-fg hover:border-border-strong transition-colors cursor-pointer disabled:opacity-60"
      >
        <Iconify icon="iconoven:chevron-up" size={13} class="text-fg-muted" />
        {/* Whole sealed blocks only: while older turns exist on the
            daemon the button fetches the next seal; otherwise it reveals
            the next hidden seal. No bubble math — seams always fall on
            turn boundaries. */}
        <span>{t.loadingOlder() ? "Loading…" : t.historyHasOlder()
          ? `Load older turns (${t.historyHiddenTurns()} hidden)`
          : `Load older turns (${t.hiddenSeals()} hidden)`}</span>
      </button>
    </div>
  </Show>
  <Show when={t.visibleBlocks().length === 0 && shouldShowCompactionBalloon()}>
    <div class={`w-full ${ui.convWidthClass()} mx-auto`}>
      <CompactionBalloon
        compaction={compaction()}
        hasOlderAbove={t.historyHasOlder() || t.hiddenSeals() > 0}
      />
    </div>
  </Show>
  <For each={turnIds()}>
    {(turnId) => {
      const slice = () => turnSliceMap().get(turnId);
      const userBlock = () => slice()?.userBlock ?? null;
      const assistantBlocks = () => slice()?.assistantBlocks ?? [];
      const startIdx = () => slice()?.startIdx ?? 0;
      return (
        <section
          data-turn-id={turnId}
          ref={(el) => {
            sectionEls.set(turnId, el);
            onCleanup(() => {
              if (sectionEls.get(turnId) === el) sectionEls.delete(turnId);
            });
          }}
          class="rc-turn-section space-y-5"
        >
          <Show when={userBlock()}>
            {(ub) => renderBlockItem(ub, startIdx, (el) => {
              userPromptEls.set(turnId, el);
              onCleanup(() => {
                if (userPromptEls.get(turnId) === el) userPromptEls.delete(turnId);
              });
            })}
          </Show>
          <For each={assistantBlocks()}>
            {(block, ai) => renderBlockItem(
              () => block,
              () => startIdx() + (userBlock() ? 1 : 0) + ai(),
            )}
          </For>
        </section>
      );
    }}
  </For>

  <Show when={s.activeSessionId() && t.pendingQuestion()?.id} keyed>{(id) =>
    <div class={`w-full ${ui.convWidthClass()} mx-auto`}>
      <QuestionPanel
        request={{ ...t.pendingQuestion()!, id }}
        connected={h.connectionState() === "connected" && h.activeHost()?.status === "online"}
        submitting={t.questionSubmitting()}
        error={t.questionError()}
        isGoalClarifying={!isChildView() && goal?.activeGoal()?.phase === "clarifying"}
        onSubmit={t.answerQuestion}
      />
    </div>
  }</Show>
  <Show
    when={isChildView()}
    fallback={
      <>
        <ApprovalCard
          pendingApproval={t.pendingApproval}
          convWidthClass={ui.convWidthClass}
          respondApproval={t.respondApproval}
          accessMode={c.accessMode}
        />
        <Show when={sub && s.activeSessionId() && sub.pendingChildApprovals().length > 0}>
          <ApprovalCard
            pendingApproval={() => sub!.pendingChildApprovals()[0] ?? null}
            convWidthClass={ui.convWidthClass}
            respondApproval={(decision, always, ruleScope, feedback) => {
              const head = sub!.pendingChildApprovals()[0];
              if (head) sub!.respondChildApproval(head, decision, always, ruleScope, feedback);
            }}
            accessMode={c.accessMode}
            queueIndex={() => 1}
            queueTotal={() => sub!.pendingChildApprovals().length}
            onInspectSession={(childSid) => s.openChildSession?.(childSid)}
          />
        </Show>
      </>
    }
  >
    <ApprovalCard
      pendingApproval={childViewApproval}
      convWidthClass={ui.convWidthClass}
      respondApproval={respondChildViewApproval}
      accessMode={c.accessMode}
    />
  </Show>
  <BackgroundCard contextKey={`${h.activeHostId()}:${s.activeSessionId()}`} />
  <QueueCard />
  <Show when={t.historyHasNewer()}>
    <div aria-hidden="true" class="h-1 shrink-0" />
  </Show>
</div>
</div>
</Show>
  }
>
  <Match when={ui.historyView()}>
    <HistoryView
      sessionFilter={s.sessionFilter}
      setSessionFilter={s.setSessionFilter}
      queueDaemonSearch={s.queueDaemonSearch}
      searchResults={s.searchResults}
      setSearchResults={s.setSearchResults}
      setHistoryView={ui.setHistoryView}
      selectSession={s.selectSession}
      sessions={s.sessions}
      matchQuery={s.matchQuery}
      matchedByCwd={s.matchedByCwd}
      sortedSessions={s.sortedSessions}
      isMobile={ui.isMobile}
      isSessionUnread={s.isSessionUnread}
      sessionAttentionLabel={s.sessionAttentionLabel}
      activeSessionId={s.activeSessionId}
      sessionStatus={t.sessionStatus}
    />
  </Match>
  <Match when={ui.pluginsView?.()}>
    <PluginsView />
  </Match>
  <Match when={isAppsOverlay()}>
    <AppsView
      fullscreen={Boolean(props.appFullscreen?.())}
      onExitFullscreen={() => props.onExitAppFullscreen?.()}
    />
  </Match>
</Switch>
</>
  );
}
