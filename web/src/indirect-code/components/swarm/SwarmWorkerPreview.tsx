import { createMemo, For, onCleanup, Show, useContext, type JSX } from "solid-js";
import { ComposerCtx, HostCtx, ModalCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { ChatMessage } from "../../types";
import { elapsedLabel, messageText } from "../../utils/format";
import { parseSwarmHref } from "../../utils/swarmTools";
import { NeuralMatrixLoader } from "../LiveIndicators";
import { AssistantTurnContent, type TranscriptRenderCtx } from "../TranscriptBlocks";

function PreviewUserBubble(props: { msg: ChatMessage }) {
  const text = createMemo(() => messageText(props.msg).trim());
  return (
    <Show when={text()}>
      <div class="flex justify-end min-w-0">
        <div
          data-child-user-msg
          class="max-w-[90%] rounded-panel border border-border bg-surface px-3 py-2 text-xs leading-relaxed text-fg whitespace-pre-wrap [overflow-wrap:anywhere] break-words select-text"
        >
          {text()}
        </div>
      </div>
    </Show>
  );
}

/**
 * Simplified read-only live transcript stream used inside `SwarmPane`
 * when previewing a Swarm worker. Interactive chatting, approvals, model/effort
 * switching, and add-on skills live natively in the full-screen session view.
 */
export function SwarmWorkerTranscriptBody(props: {
  isActive: () => boolean;
  emptyTitle: () => string;
  emptySummary?: () => string | undefined;
  emptyGlyph?: () => JSX.Element;
  loadingLabel?: string;
}) {
  const subCtx = useContext(SubagentsCtx);
  const ui = useContext(UICtx);
  const host = useContext(HostCtx);
  const session = useContext(SessionCtx);
  const modal = useContext(ModalCtx);
  const swarm = useContext(SwarmCtx);
  const composer = useContext(ComposerCtx);
  if (!subCtx || !ui) return null;
  const inspector = subCtx.inspector;

  const previewRenderCtx: TranscriptRenderCtx = {
    renderBlocks: inspector.renderBlocks,
    sessionStatus: inspector.status,
    isPinned: inspector.transcriptScroll.isPinned,
    messages: inspector.messages,
    thinkingStart: inspector.thinkingStart,
    thinkingElapsed: inspector.thinkingElapsed,
    toolProgress: inspector.toolProgress,
    elapsedLabel,
    specialProgress: inspector.specialProgress,
    thinkingIndex: inspector.thinkingIndex,
    verboseChat: ui.verboseChat,
    hideToolMessages: () => false,
    setPreviewFile: (file) => modal?.setPreviewFile(file),
    turnClock: inspector.turnClock,
    toolStarts: inspector.toolStarts,
    activeSession: () => null,
    activeSessionId: () => inspector.inspectedSessionId() || "",
    pendingApproval: () => null,
    projects: () => session?.projects?.() ?? [],
    backgroundJobs: () => [],
    bgOutput: () => ({}),
    bgClock: subCtx.clock,
    subagents: subCtx.activeSubagents,
    subagentClock: subCtx.clock,
    inspectSubagent: (childSid) => session?.openChildSession?.(childSid),
    cancelSubagent: (childSid, opts) => subCtx.cancelSubagent(childSid, opts),
    models: composer?.models,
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
    send: host?.send,
    openLightbox: modal?.openLightbox,
  };

  return (
    <div
      data-swarm-worker-transcript
      data-child-inspector-transcript
      ref={(el) => {
        inspector.setScrollContainerRef(el);
        if (inspector.transcriptScroll.isPinned() && inspector.renderBlocks().length > 0) {
          inspector.scrollToBottom(true);
        }
        onCleanup(() => {
          if (inspector.scrollContainerRef() === el) {
            inspector.setScrollContainerRef(null);
          }
        });
      }}
      onScroll={() => inspector.transcriptScroll.measure()}
      onWheel={(e) => {
        if (e.deltaY < 0) inspector.transcriptScroll.detach();
      }}
      onPointerDown={() => inspector.transcriptScroll.detach()}
      onTouchMove={() => inspector.transcriptScroll.detach()}
      onKeyDown={(e) => {
        if (["ArrowUp", "PageUp", "Home"].includes(e.key)) {
          inspector.transcriptScroll.detach();
        }
      }}
      onClick={(e) => {
        if (!swarm) return;
        const anchor = (e.target as HTMLElement | null)?.closest?.(
          "a[data-swarm-link], a[href]",
        ) as HTMLAnchorElement | null;
        if (!anchor) return;
        const rawHref = anchor.getAttribute("data-swarm-link") || anchor.getAttribute("href") || "";
        const parsed = parseSwarmHref(rawHref);
        if (!parsed) return;
        e.preventDefault();
        e.stopPropagation();
        void swarm.openAtSeq(parsed.seq);
      }}
      class="flex-1 min-h-0 overflow-y-auto overscroll-contain px-3.5 py-4 select-text [overflow-anchor:none]"
    >
      <div
        ref={(el) => {
          inspector.setScrollContentRef(el);
          onCleanup(() => {
            if (inspector.scrollContentRef() === el) {
              inspector.setScrollContentRef(null);
            }
          });
        }}
        class="space-y-4"
      >
        <Show when={inspector.error()}>
          <div class="rounded-panel border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger [overflow-wrap:anywhere] break-words">
            {inspector.error()}
          </div>
        </Show>

        <Show
          when={inspector.renderBlocks().length > 0}
          fallback={
            <Show
              when={inspector.loading()}
              fallback={
                <div class="rounded-panel border border-border bg-surface px-3.5 py-3 text-xs text-fg-muted space-y-1.5">
                  <div class="flex items-center gap-2 text-fg-secondary font-medium">
                    {props.emptyGlyph?.()}
                    <span>{props.emptyTitle()}</span>
                  </div>
                  <Show when={props.emptySummary?.()}>
                    <p class="text-fg-secondary leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {props.emptySummary?.()}
                    </p>
                  </Show>
                </div>
              }
            >
              <div class="flex items-center gap-2 px-1 py-2 text-xs text-fg-muted">
                <NeuralMatrixLoader size={12} class="text-accent" />
                <span>{props.loadingLabel || "Loading transcript…"}</span>
              </div>
            </Show>
          }
        >
          <For each={inspector.renderBlocks()}>
            {(block) => {
              const blockId = () => block.id || block.msg.id;
              const isLast = () => blockId() === inspector.lastBlockId();
              return (
                <div data-transcript-id={blockId()} class="min-w-0">
                  <Show
                    when={block.msg.role === "user"}
                    fallback={
                      <AssistantTurnContent
                        ctx={previewRenderCtx}
                        block={block}
                        finished={!isLast() || inspector.status() !== "running"}
                      />
                    }
                  >
                    <PreviewUserBubble msg={block.msg} />
                  </Show>
                </div>
              );
            }}
          </For>
        </Show>
      </div>
    </div>
  );
}
