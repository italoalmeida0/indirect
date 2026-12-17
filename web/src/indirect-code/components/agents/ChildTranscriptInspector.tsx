import {
  createEffect,
  createMemo,
  createSignal,
  For,
  onCleanup,
  onMount,
  Show,
  useContext,
} from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { ConfirmButton, Drawer } from "../../../ds/components/overlay";
import { press } from "../../../ds/motion/press";
import { ComposerCtx, HostCtx, ModalCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { ChatMessage, SubagentInfo, SubagentStatus } from "../../types";
import { elapsedLabel, messageText } from "../../utils/format";
import { followTail } from "../../utils/scrollMemory";
import { formatModelDisplayName, subagentStatusMeta, workspaceBadgeMeta } from "../../utils/subagentTools";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { AssistantTurnContent, type TranscriptRenderCtx } from "../TranscriptBlocks";

const STORAGE_WIDTH_KEY = "llmgw-rc-inspector-width";
const MIN_PANE_WIDTH = 360;
const MAX_PANE_WIDTH = 680;
const MIN_CHAT_WIDTH = 420;
const DEFAULT_PANE_WIDTH = 460;

function readSavedPaneWidth(): number {
  try {
    const raw = Number(localStorage.getItem(STORAGE_WIDTH_KEY));
    if (Number.isFinite(raw) && raw >= MIN_PANE_WIDTH && raw <= MAX_PANE_WIDTH) {
      return Math.round(raw);
    }
  } catch {}
  return DEFAULT_PANE_WIDTH;
}

function createMediaFlag(query: string, fallback = false): () => boolean {
  const read = () =>
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? Boolean(window.matchMedia(query)?.matches)
      : fallback;
  const [matches, setMatches] = createSignal(read());
  onMount(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mql = window.matchMedia(query);
    if (!mql) return;
    setMatches(Boolean(mql.matches));
    const onChange = () => setMatches(Boolean(mql.matches));
    if (typeof mql.addEventListener === "function") {
      mql.addEventListener("change", onChange);
      onCleanup(() => mql.removeEventListener("change", onChange));
    }
  });
  return matches;
}

function StatusGlyph(props: { status: SubagentStatus; size?: number }) {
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

export function ChildUserBubble(props: { msg: ChatMessage }) {
  const text = () => messageText(props.msg).trim();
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
 * Reusable live read-only child transcript stream shared between
 * `ChildTranscriptInspector` and `SwarmPane`'s inner worker drilldown.
 */
export function ChildInspectorTranscriptBody(props: {
  isActive: () => boolean;
  emptyTitle: () => string;
  emptySummary?: () => string | undefined;
  emptyGlyph?: () => import("solid-js").JSX.Element;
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

  const childRenderCtx = (): TranscriptRenderCtx => ({
    renderBlocks: inspector.renderBlocks,
    sessionStatus: inspector.status,
    messages: inspector.messages,
    thinkingStart: inspector.thinkingStart,
    thinkingElapsed: inspector.thinkingElapsed,
    toolProgress: inspector.toolProgress,
    elapsedLabel,
    specialProgress: () => undefined,
    thinkingIndex: () => 0,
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
    inspectSubagent: (childSid) => inspector.inspect(childSid),
    inspectedSubagentId: inspector.inspectedSessionId,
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
  });

  return (
    <div
      data-child-inspector-transcript
      ref={(el) => {
        onCleanup(followTail(el, () => inspector.status() === "running" || props.isActive()));
      }}
      class="flex-1 min-h-0 overflow-y-auto overscroll-contain px-3.5 py-4 space-y-4 select-text"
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
          {(block) => (
            <Show
              when={block.msg.role === "user"}
              fallback={
                <div class="min-w-0">
                  <AssistantTurnContent
                    ctx={childRenderCtx()}
                    block={block}
                    finished={inspector.status() !== "running"}
                  />
                </div>
              }
            >
              <ChildUserBubble msg={block.msg} />
            </Show>
          )}
        </For>
      </Show>
    </div>
  );
}

/**
 * Reusable Child Transcript Inspector (Phase 1 subagents & Phase 2 Swarm member drilldown).
 *
 * - Desktop (`>= 1024px`): docked resizable split pane beside Chat + Composer (auto-collapses
 *   left sidebar `< 1280px` so chat stays `>= 420px`; NEVER mounts `<Drawer>` when docked).
 * - Tablet / Mobile (`< 1024px`, including `390px`): `<Drawer side="right">` registered in
 *   `useBackNavigation` and `Esc` cascade (zero `data-usal`).
 */
export function ChildTranscriptInspector(props: { parentBreadcrumb?: string }) {
  const subCtx = useContext(SubagentsCtx);
  const swarmCtx = useContext(SwarmCtx);
  const ui = useContext(UICtx);
  const host = useContext(HostCtx);
  const session = useContext(SessionCtx);
  const modal = useContext(ModalCtx);
  const composer = useContext(ComposerCtx);

  if (!subCtx || !ui) return null;

  const inspector = subCtx.inspector;
  const isDesktopSplit = createMediaFlag("(min-width: 1024px)", true);
  const isCompactDesktop = createMediaFlag("(min-width: 1024px) and (max-width: 1279.98px)", false);

  const [paneWidth, setPaneWidth] = createSignal(readSavedPaneWidth());
  const [resizing, setResizing] = createSignal(false);
  const [steerText, setSteerText] = createSignal("");
  const [steering, setSteering] = createSignal(false);
  const [switcherFadeLeft, setSwitcherFadeLeft] = createSignal(false);
  const [switcherFadeRight, setSwitcherFadeRight] = createSignal(false);

  const updateSwitcherFade = (el: HTMLElement | undefined) => {
    if (!el) {
      setSwitcherFadeLeft(false);
      setSwitcherFadeRight(false);
      return;
    }
    const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth);
    if (maxScroll <= 2) {
      setSwitcherFadeLeft(false);
      setSwitcherFadeRight(false);
      return;
    }
    setSwitcherFadeLeft(el.scrollLeft > 2);
    setSwitcherFadeRight(el.scrollLeft + el.clientWidth < el.scrollWidth - 2);
  };

  const isVisible = () =>
    inspector.open() &&
    !(swarmCtx?.paneOpen() ?? false) &&
    !ui.historyView?.() &&
    !ui.pluginsView?.() &&
    !(session?.draftMode?.() ?? false);

  // Auto-collapse left sidebar on compact desktop (<1280px) when opening docked Inspector
  // so the primary Chat + Composer column always keeps >= 420px width.
  createEffect(() => {
    if (isVisible() && isDesktopSplit() && isCompactDesktop() && ui.sidebarOpen()) {
      ui.setSidebarOpen(false);
    }
  });

  // Reset steer draft when switching inspected child.
  createEffect(() => {
    void inspector.inspectedSessionId();
    setSteerText("");
    setSteering(false);
  });

  const activeSub = createMemo<SubagentInfo | undefined>(() => {
    const id = inspector.inspectedSessionId();
    return id ? subCtx.subagentById(id) : undefined;
  });

  const siblings = createMemo(() => subCtx.activeSubagents());
  const runningSiblings = createMemo(() =>
    siblings().filter((s) => s.status === "running" || s.status === "waiting").length,
  );

  const effectiveStatus = createMemo<SubagentStatus>(() => {
    const sub = activeSub();
    if (sub) return sub.status;
    return inspector.status() === "running" ? "running" : "done";
  });

  const isActiveChild = () =>
    effectiveStatus() === "running" || effectiveStatus() === "waiting";

  const roleTitle = () => activeSub()?.role || inspector.inspectedSessionId() || "Subagent";

  const wsMeta = createMemo(() => workspaceBadgeMeta(activeSub()?.workspaceMode));

  const elapsed = createMemo(() => {
    const sub = activeSub();
    if (!sub || !sub.startedAt) return "";
    if (sub.status === "running" || sub.status === "waiting") {
      return elapsedLabel(Math.max(0, subCtx.clock() - sub.startedAt));
    }
    const end = sub.finishedAt || sub.updatedAt;
    return end && end >= sub.startedAt ? elapsedLabel(Math.max(0, end - sub.startedAt)) : "";
  });

  const pendingApprovalForChild = createMemo(() => {
    const id = inspector.inspectedSessionId();
    if (!id) return undefined;
    return subCtx.pendingChildApprovals().find((p) => p.sessionId === id);
  });

  const childRenderCtx = (): TranscriptRenderCtx => ({
    renderBlocks: inspector.renderBlocks,
    sessionStatus: inspector.status,
    messages: inspector.messages,
    thinkingStart: inspector.thinkingStart,
    thinkingElapsed: inspector.thinkingElapsed,
    toolProgress: inspector.toolProgress,
    elapsedLabel,
    specialProgress: () => undefined,
    thinkingIndex: () => 0,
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
    inspectSubagent: (childSid) => inspector.inspect(childSid),
    inspectedSubagentId: inspector.inspectedSessionId,
    cancelSubagent: (childSid, opts) => subCtx.cancelSubagent(childSid, opts),
    models: composer?.models,
    send: host?.send,
  });

  function clampPaneWidth(candidate: number): number {
    const viewport = typeof window !== "undefined" ? window.innerWidth : 1440;
    const sidebarPx = ui?.sidebarOpen() && !ui.isMobile() ? 256 : 0;
    const maxByChat = Math.max(MIN_PANE_WIDTH, viewport - sidebarPx - MIN_CHAT_WIDTH);
    return Math.round(Math.min(Math.max(candidate, MIN_PANE_WIDTH), Math.min(MAX_PANE_WIDTH, maxByChat)));
  }

  function startResize(e: PointerEvent) {
    if (e.button !== 0) return;
    e.preventDefault();
    const target = e.currentTarget as HTMLElement;
    const startX = e.clientX;
    const startW = paneWidth();
    setResizing(true);
    try {
      target.setPointerCapture(e.pointerId);
    } catch {}

    const onMove = (ev: PointerEvent) => {
      const next = clampPaneWidth(startW + (startX - ev.clientX));
      setPaneWidth(next);
    };
    const onEnd = () => {
      setResizing(false);
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onEnd);
      window.removeEventListener("pointercancel", onEnd);
      try {
        localStorage.setItem(STORAGE_WIDTH_KEY, String(paneWidth()));
      } catch {}
    };
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onEnd);
    window.addEventListener("pointercancel", onEnd);
  }

  async function submitSteer(e: Event) {
    e.preventDefault();
    const childSid = inspector.inspectedSessionId();
    const text = steerText().trim();
    if (!childSid || !text || steering()) return;
    if (host && !host.wsOpen()) {
      ui?.toast("Host is offline", "err");
      return;
    }
    setSteering(true);
    try {
      const ok = await subCtx?.steerSubagent(childSid, text);
      if (ok) {
        setSteerText("");
      }
    } finally {
      setSteering(false);
    }
  }

  const inspectorBody = (isOverlay: boolean) => {
    const sub = activeSub;
    const canKillWorkspace = () =>
      Boolean(sub()?.workspaceMode === "share" || sub()?.workspaceMode === "branch");
    const statusMeta = () => subagentStatusMeta(effectiveStatus());
    const formattedModel = () =>
      sub()?.model ? formatModelDisplayName(sub()!.model, undefined, composer?.models?.()) : "";

    return (
      <div class="rc-agent-inspector-inner flex flex-col h-full min-h-0 min-w-0 bg-surface-subtle text-fg">
        {/* Header: Row 1 = breadcrumb + Stop/Kill + close; Row 2 = metadata chips */}
        <div class="rc-agent-header shrink-0 border-b border-border bg-surface px-3.5 py-2.5 space-y-2">
          <div class="flex items-center gap-1.5 min-w-0">
            <Show when={isOverlay}>
              <button
                type="button"
                ref={press}
                onClick={() => inspector.close()}
                data-child-inspector-close
                data-rc-tip="Back to conversation"
                aria-label="Back to conversation"
                class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
              >
                <Iconify icon="lucide:arrow-left" size={14} />
              </button>
            </Show>
            <nav aria-label="Inspector breadcrumb" class="flex items-center gap-1.5 min-w-0 flex-1 text-xs">
              <button
                type="button"
                onClick={() => inspector.close()}
                class="text-fg-muted hover:text-fg transition-colors truncate shrink-0 max-w-20 sm:max-w-28 cursor-pointer"
              >
                {props.parentBreadcrumb || "Conversation"}
              </button>
              <span class="text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
              <span data-child-inspector-title class="font-medium text-fg truncate min-w-0">
                {roleTitle()}
              </span>
            </nav>
            <Show when={(isActiveChild() || canKillWorkspace()) && inspector.inspectedSessionId()}>
              <div class="flex items-center gap-1.5 shrink-0">
                <Show when={isActiveChild() && inspector.inspectedSessionId()}>
                  <ConfirmButton
                    label="Stop"
                    question="Stop subagent?"
                    confirmLabel="Stop"
                    size="xs"
                    onConfirm={() => subCtx.cancelSubagent(inspector.inspectedSessionId()!)}
                  />
                </Show>
                <Show when={canKillWorkspace() && inspector.inspectedSessionId()}>
                  <ConfirmButton
                    label="Kill"
                    question="Kill & clean workspace?"
                    confirmLabel="Kill"
                    size="xs"
                    onConfirm={() =>
                      subCtx.cancelSubagent(inspector.inspectedSessionId()!, { kill: true })
                    }
                  />
                </Show>
              </div>
            </Show>
            <Show when={!isOverlay}>
              <button
                type="button"
                ref={press}
                onClick={() => inspector.close()}
                data-child-inspector-close
                data-rc-tip="Close inspector"
                aria-label="Close inspector"
                class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
              >
                <Iconify icon="lucide:panel-right-close" size={14} />
              </button>
            </Show>
          </div>

          {/* Metadata strip */}
          <div class="flex items-center gap-1.5 flex-wrap min-w-0">
            <span
              data-child-inspector-status={effectiveStatus()}
              class="inline-flex items-center gap-1.5 rounded-inner border border-border bg-surface-subtle px-2 py-0.5 text-2xs font-medium shrink-0"
            >
              <StatusGlyph status={effectiveStatus()} size={11} />
              <span class={statusMeta().toneClass}>{statusMeta().label}</span>
              <Show when={elapsed()}>
                <span class="text-fg-muted font-normal tabular-nums">· {elapsed()}</span>
              </Show>
            </span>
            <Show when={sub()?.agent}>
              <span class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 text-2xs text-fg-secondary shrink-0">
                {sub()!.agent}
              </span>
            </Show>
            <Show when={formattedModel()}>
              <span
                data-child-inspector-model
                data-rc-tip={sub()?.model && formattedModel() !== sub()!.model ? sub()!.model : undefined}
                class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-0.5 text-2xs text-fg-secondary truncate max-w-44"
              >
                {formattedModel()}
              </span>
            </Show>
            <Show when={wsMeta()}>
              {(ws) => (
                <span
                  data-rc-tip={
                    sub()?.workspacePath
                      ? `${ws().tipPrefix}: ${sub()!.workspacePath}`
                      : ws().tipPrefix
                  }
                  class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-secondary shrink-0"
                >
                  <Iconify icon={ws().icon} size={11} class="text-fg-muted shrink-0" />
                  <span>{ws().label}</span>
                </span>
              )}
            </Show>
          </div>
        </div>

        {/* Subagent sibling switcher when parent has > 1 children */}
        <Show when={siblings().length > 1}>
          <div
            data-child-inspector-switcher
            class="shrink-0 border-b border-border-subtle bg-surface px-3 py-1.5 flex items-center gap-1.5 min-w-0"
          >
            <div
              data-switcher-scroll
              data-fade-left={switcherFadeLeft() ? "true" : undefined}
              data-fade-right={switcherFadeRight() ? "true" : undefined}
              onScroll={(e) => updateSwitcherFade(e.currentTarget)}
              ref={(el) => {
                updateSwitcherFade(el);
                const raf =
                  typeof requestAnimationFrame === "function"
                    ? requestAnimationFrame(() => updateSwitcherFade(el))
                    : null;
                const ro =
                  typeof ResizeObserver !== "undefined"
                    ? new ResizeObserver(() => updateSwitcherFade(el))
                    : null;
                ro?.observe(el);
                onCleanup(() => {
                  if (raf !== null && typeof cancelAnimationFrame === "function") {
                    cancelAnimationFrame(raf);
                  }
                  ro?.disconnect();
                });
              }}
              class="rc-agent-switcher-scroll flex items-center gap-1 min-w-0 flex-1 overflow-x-auto no-scrollbar pr-2"
            >
              <For each={siblings()}>
                {(item) => {
                  const selected = () => item.sessionId === inspector.inspectedSessionId();
                  return (
                    <button
                      type="button"
                      ref={press}
                      data-subagent-tab={item.sessionId}
                      aria-current={selected() ? "page" : undefined}
                      onClick={() => inspector.inspect(item.sessionId)}
                      class={`inline-flex items-center gap-1.5 rounded-lg border px-2 py-1 text-2xs shrink-0 transition-colors cursor-pointer ${
                        selected()
                          ? "border-border-strong bg-surface-muted font-medium text-fg"
                          : "border-transparent bg-transparent text-fg-muted hover:text-fg hover:bg-surface-subtle"
                      }`}
                    >
                      <StatusGlyph status={item.status} size={11} />
                      <span class="truncate max-w-28">{item.role}</span>
                      <Show when={item.hasPendingApproval}>
                        <UnreadDot size="sm" tone="warning" label="Needs approval" />
                      </Show>
                    </button>
                  );
                }}
              </For>
            </div>
            <Show when={runningSiblings() > 1}>
              <div class="shrink-0 pl-1.5 border-l border-border-subtle">
                <ConfirmButton
                  label="Stop all"
                  question={`Stop ${runningSiblings()} running?`}
                  confirmLabel="Stop all"
                  size="xs"
                  onConfirm={() => subCtx.cancelAllSubagents()}
                />
              </div>
            </Show>
          </div>
        </Show>

        {/* Pending approval alert for this child */}
        <Show when={pendingApprovalForChild()}>
          {(pa) => (
            <div
              data-child-inspector-approval-banner
              class="shrink-0 border-b border-border-subtle bg-surface px-3.5 py-2 flex items-center gap-2 text-xs"
            >
              <UnreadDot size="sm" tone="warning" />
              <span class="text-fg-secondary min-w-0 flex-1 truncate">
                Waiting for approval on <span class="font-mono text-fg">{pa().tool}</span>
              </span>
              <button
                type="button"
                ref={press}
                onClick={() => {
                  if (isOverlay) inspector.close();
                  else {
                    const card = document.querySelector<HTMLElement>("[data-approval-card]");
                    card?.scrollIntoView({ behavior: "smooth", block: "nearest" });
                  }
                }}
                class="ui-button ui-button-secondary ui-button-xs shrink-0"
              >
                <span class="ui-button-label">Review</span>
              </button>
            </div>
          )}
        </Show>

        {/* Live read-only transcript */}
        <div
          data-child-inspector-transcript
          ref={(el) => {
            onCleanup(followTail(el, () => inspector.status() === "running" || isActiveChild()));
          }}
          class="flex-1 min-h-0 overflow-y-auto overscroll-contain px-3.5 py-4 space-y-4 select-text"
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
                      <StatusGlyph status={effectiveStatus()} size={12} />
                      <span>{isActiveChild() ? "Subagent is starting…" : "No transcript entries yet"}</span>
                    </div>
                    <Show when={sub()?.summary}>
                      <p class="text-fg-secondary leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                        {sub()!.summary}
                      </p>
                    </Show>
                  </div>
                }
              >
                <div class="flex items-center gap-2 px-1 py-2 text-xs text-fg-muted">
                  <NeuralMatrixLoader size={12} class="text-accent" />
                  <span>Loading subagent transcript…</span>
                </div>
              </Show>
            }
          >
            <For each={inspector.renderBlocks()}>
              {(block) => (
                <Show
                  when={block.msg.role === "user"}
                  fallback={
                    <div class="min-w-0">
                      <AssistantTurnContent
                        ctx={childRenderCtx()}
                        block={block}
                        finished={inspector.status() !== "running"}
                      />
                    </div>
                  }
                >
                  <ChildUserBubble msg={block.msg} />
                </Show>
              )}
            </For>
          </Show>
        </div>

        {/* Compact Steer / Message input bar */}
        <form
          data-child-steer-form
          onSubmit={(e) => void submitSteer(e)}
          class="rc-agent-steer shrink-0 border-t border-border bg-surface px-3 py-2 flex items-center gap-2"
        >
          <input
            type="text"
            data-child-steer-input
            aria-label={`Message ${roleTitle()}`}
            placeholder={`Steer or message ${roleTitle()}…`}
            value={steerText()}
            onInput={(e) => setSteerText(e.currentTarget.value)}
            disabled={steering()}
            class="flex-1 min-w-0 h-8 rounded-lg border border-border bg-surface-subtle px-2.5 text-xs text-fg placeholder:text-fg-muted focus:outline-none focus:border-accent disabled:opacity-60"
          />
          <button
            type="submit"
            ref={press}
            data-child-steer-submit
            disabled={!steerText().trim() || steering() || (host ? !host.wsOpen() : false)}
            data-rc-tip="Send follow-up to subagent"
            aria-label="Send message to subagent"
            class="rc-child-steer-send h-8 px-2.5 rounded-lg border border-transparent bg-fg text-background hover:opacity-90 active:opacity-80 disabled:border-border disabled:bg-surface-muted disabled:text-fg-muted disabled:opacity-100 disabled:cursor-not-allowed inline-flex items-center gap-1.5 text-xs font-medium transition-colors cursor-pointer shrink-0"
          >
            <Iconify icon="lucide:send" size={12} class="shrink-0" />
            <span>Send</span>
          </button>
        </form>
      </div>
    );
  };

  return (
    <Show
      when={isDesktopSplit()}
      fallback={
        <Drawer
          side="right"
          open={isVisible()}
          onClose={() => inspector.close()}
          label={`Subagent inspector: ${roleTitle()}`}
          class="rc-inspector !w-full sm:!w-[36rem]"
        >
          {inspectorBody(true)}
        </Drawer>
      }
    >
      <Show when={isVisible()}>
        <aside
          data-child-inspector="docked"
          data-resizing={resizing() ? "true" : undefined}
          aria-label={`Subagent inspector: ${roleTitle()}`}
          style={{ width: `${clampPaneWidth(paneWidth())}px` }}
          class="rc-agent-pane rc-inspector relative flex shrink-0 min-h-0 border-l border-border bg-surface-subtle"
        >
          <div
            role="separator"
            aria-orientation="vertical"
            aria-label="Resize inspector panel"
            data-child-inspector-resize
            onPointerDown={startResize}
            class="rc-agent-resize-handle"
          />
          <div class="flex-1 min-w-0 min-h-0 flex flex-col">
            {inspectorBody(false)}
          </div>
        </aside>
      </Show>
    </Show>
  );
}
