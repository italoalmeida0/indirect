import { createEffect, createMemo, createSignal, Match, onCleanup, onMount, Show, Switch, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Badge } from "../../../ds/components/controls";
import { ConfirmButton, Drawer } from "../../../ds/components/overlay";
import { Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { ComposerCtx, HostCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { SwarmMember, SwarmTab } from "../../types";
import { formatModelDisplayName } from "../../utils/subagentTools";
import { swarmMemberStatusMeta, swarmWorkspaceMeta } from "../../utils/swarmTools";
import { SwarmWorkerTranscriptBody } from "./SwarmWorkerPreview";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { SwarmBoardTab } from "./SwarmBoardTab";
import { SwarmAntAvatar, type SwarmAntState } from "./SwarmAntAvatar";
import { SwarmGraphTab } from "./SwarmGraphTab";
import { SwarmLightbox } from "./SwarmLightbox";
import { SwarmMembersTab } from "./SwarmMembersTab";
import { SwarmOverviewTab } from "./SwarmOverviewTab";

const STORAGE_SWARM_WIDTH_KEY = "llmgw-rc-swarm-pane-width";
const MIN_PANE_WIDTH = 420;
const MAX_PANE_WIDTH = 1040;
const EXPANDED_MAX_WIDTH = 1280;
const MIN_CHAT_WIDTH = 360;
const DEFAULT_PANE_WIDTH = 660;

function readSavedSwarmWidth(): number {
  try {
    const raw = Number(localStorage.getItem(STORAGE_SWARM_WIDTH_KEY));
    if (Number.isFinite(raw) && raw >= MIN_PANE_WIDTH && raw <= MAX_PANE_WIDTH) {
      return Math.round(raw);
    }
  } catch {}
  if (typeof window !== "undefined" && Number.isFinite(window.innerWidth)) {
    return Math.round(Math.min(DEFAULT_PANE_WIDTH, Math.max(MIN_PANE_WIDTH, window.innerWidth * 0.44)));
  }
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

function SwarmWorkerPreview(props: {
  member: SwarmMember;
  isOverlay: boolean;
  onBack: () => void;
  onClosePane: () => void;
}) {
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const composer = useContext(ComposerCtx);
  const host = useContext(HostCtx);
  const session = useContext(SessionCtx);

  const statusMeta = () => swarmMemberStatusMeta(props.member);
  const wsMeta = () => swarmWorkspaceMeta(props.member.workspaceMode);
  const isActive = () =>
    statusMeta().effectiveState === "working" || statusMeta().effectiveState === "waiting";
  const canKill = () =>
    props.member.role === "worker" && !props.member.killed;

  const formattedModel = () =>
    formatModelDisplayName(
      props.member.model,
      props.member.modelDisplayName,
      composer?.models?.(),
    );

  const pendingApprovalForMember = createMemo(() => {
    if (!sub || props.member.killed) return undefined;
    const cid = props.member.conversationId;
    const lower = props.member.name.toLowerCase();
    return sub
      .pendingChildApprovals()
      .find(
        (p) =>
          (cid && p.sessionId === cid) ||
          (p.agentName && p.agentName.toLowerCase() === lower),
      );
  });

  const needsApproval = () =>
    !props.member.killed && Boolean(pendingApprovalForMember() || props.member.hasPendingApproval);

  return (
    <div data-swarm-member-drilldown={props.member.name} class="flex flex-col flex-1 min-h-0 min-w-0">
      {/* Simplified Read-Only Preview Header: Swarm / Members / <name> + Open session + Kill + close */}
      <div class="rc-swarm-drill-header shrink-0 border-b border-border bg-surface px-3.5 py-2.5 space-y-2">
        <div class="flex items-center gap-1.5 min-w-0">
          <button
            type="button"
            ref={press}
            data-swarm-drill-back
            data-rc-tip="Back to Swarm panel"
            aria-label="Back to Swarm panel"
            onClick={() => props.onBack()}
            class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
          >
            <Iconify icon="iconoven:arrow-left" size={14} />
          </button>
          <nav aria-label="Swarm member breadcrumb" class="flex items-center gap-1.5 min-w-0 flex-1 text-xs">
            <button
              type="button"
              onClick={() => props.onBack()}
              class="hidden sm:inline text-fg-muted hover:text-fg transition-colors shrink-0 cursor-pointer"
            >
              Swarm
            </button>
            <span class="hidden sm:inline text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
            <button
              type="button"
              onClick={() => {
                props.onBack();
                swarm?.setActiveTab("members");
              }}
              class="hidden sm:inline text-fg-muted hover:text-fg transition-colors shrink-0 cursor-pointer"
            >
              Members
            </button>
            <span class="hidden sm:inline text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
            <SwarmAntAvatar
              name={props.member.name}
              isCoordinator={props.member.role === "coordinator"}
              state={
                props.member.killed
                  ? "killed"
                  : props.member.lastError
                    ? "error"
                    : statusMeta().effectiveState
              }
              variant="inline"
              size="sm"
              showStatusDot
            />
            <span data-swarm-drill-name class="font-medium text-fg truncate min-w-0">
              {props.member.name}
            </span>
          </nav>
          <Show
            when={
              props.member.conversationId &&
              session?.openChildSession &&
              props.member.conversationId !== session?.activeSessionId?.()
            }
          >
            <button
              type="button"
              ref={press}
              data-swarm-open-full-session={props.member.conversationId}
              data-rc-tip={`Open ${props.member.name} in full screen`}
              aria-label={`Open ${props.member.name} session`}
              onClick={() => session!.openChildSession!(props.member.conversationId)}
              class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1 shrink-0"
            >
              <Iconify icon="iconoven:arrow-up-right" size={11} class="shrink-0" />
              <span class="ui-button-label sm:hidden">Open</span>
              <span class="ui-button-label hidden sm:inline">Open session</span>
            </button>
          </Show>
          <Show when={canKill()}>
            <ConfirmButton
              label="Kill"
              question={`Kill ${props.member.name}?`}
              confirmLabel="Kill"
              size="xs"
              disabled={host ? !host.wsOpen() : false}
              onConfirm={() => swarm?.killMember(props.member.name)}
            />
          </Show>
          <button
            type="button"
            ref={press}
            data-swarm-pane-close
            data-rc-tip="Close Swarm panel"
            aria-label="Close Swarm panel"
            onClick={() => props.onClosePane()}
            class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
          >
            <Iconify icon={props.isOverlay ? "iconoven:close" : "iconoven:arrow-right-to-line"} size={14} />
          </button>
        </div>

        {/* Metadata chips */}
        <div class="flex items-center gap-1.5 flex-wrap text-2xs">
          <span
            class={`inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle px-2 py-0.5 font-medium shrink-0 ${statusMeta().toneClass}`}
          >
            <Show
              when={statusMeta().effectiveState === "working"}
              fallback={<Iconify icon={statusMeta().icon} size={11} class="shrink-0" />}
            >
              <NeuralMatrixLoader size={10} class="text-accent shrink-0" />
            </Show>
            <span>{statusMeta().label}</span>
          </span>
          <Show when={needsApproval()}>
            <span
              data-swarm-drill-approval-badge
              class="inline-flex items-center gap-1 rounded-inner border border-warning/35 bg-warning-subtle/70 px-1.5 py-0.5 font-medium text-warning shrink-0"
            >
              <UnreadDot size="sm" tone="warning" />
              <span>Approval</span>
            </span>
          </Show>
          <Show when={formattedModel()}>
            <span
              data-swarm-drill-model
              data-rc-tip={
                props.member.model && formattedModel() !== props.member.model
                  ? props.member.model
                  : undefined
              }
              class="inline-flex items-center rounded-inner border border-border-subtle bg-surface-muted px-1.5 py-0.5 text-fg-secondary truncate max-w-44"
            >
              {formattedModel()}
            </span>
          </Show>
          <span
            data-rc-tip={
              props.member.workspacePath
                ? `${wsMeta().tipPrefix}: ${props.member.workspacePath}`
                : wsMeta().tipPrefix
            }
            class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 font-mono text-fg-secondary shrink-0"
          >
            <Iconify icon={wsMeta().icon} size={10} class="text-fg-muted shrink-0" />
            <span>{wsMeta().label}</span>
          </span>
        </div>
      </div>

      {/* Simplified live read-only transcript preview */}
      <Show
        when={sub}
        fallback={
          <div class="flex-1 p-4 text-xs text-fg-muted">
            Preview unavailable.
          </div>
        }
      >
        <SwarmWorkerTranscriptBody
          isActive={isActive}
          emptyTitle={() =>
            statusMeta().effectiveState === "working"
              ? `${props.member.name} is starting…`
              : "No transcript entries yet"
          }
          emptyGlyph={() =>
            statusMeta().effectiveState === "working" ? (
              <NeuralMatrixLoader size={12} class="text-accent shrink-0" />
            ) : (
              <Iconify icon={statusMeta().icon} size={12} class={statusMeta().toneClass} />
            )
          }
          loadingLabel={`Loading ${props.member.name} transcript…`}
        />
      </Show>
    </div>
  );
}

/**
 * Native 4-Tab Swarm Orchestrator Panel (Overview · Board · Members · Graph).
 *
 * - Desktop (`>= 1024px`): docked resizable split pane (default `44vw` capped at `660px`,
 *   resizable up to `1040px` / expanded `64vw` up to `1280px`, auto-collapses left sidebar `< 1280px`
 *   so Chat + Composer stay `>= 360px`, NEVER `<Drawer>`!).
 * - Tablet / Mobile (`< 1024px`, including `390px`): `<Drawer side="right">` with zero `data-usal`.
 */
export function SwarmPane() {
  const swarm = useContext(SwarmCtx);
  const ui = useContext(UICtx);
  const session = useContext(SessionCtx);

  if (!swarm || !ui) return null;

  const isDesktopSplit = createMediaFlag("(min-width: 1024px)", true);
  const isCompactDesktop = createMediaFlag("(min-width: 1024px) and (max-width: 1279.98px)", false);

  const [paneWidth, setPaneWidth] = createSignal(readSavedSwarmWidth());
  const [resizing, setResizing] = createSignal(false);
  const [viewportWidth, setViewportWidth] = createSignal(
    typeof window !== "undefined" && Number.isFinite(window.innerWidth) ? window.innerWidth : 1440,
  );
  let activeResizeAbort: (() => void) | null = null;

  onMount(() => {
    if (typeof window === "undefined") return;
    const onResize = () => setViewportWidth(window.innerWidth);
    window.addEventListener("resize", onResize);
    onCleanup(() => window.removeEventListener("resize", onResize));
  });

  onCleanup(() => {
    activeResizeAbort?.();
    activeResizeAbort = null;
  });

  const snap = () => swarm.activeSwarm();

  const isVisible = createMemo(() =>
    swarm.paneOpen() &&
    Boolean(snap()) &&
    !ui.historyView?.() &&
    !ui.pluginsView?.() &&
    !(session?.draftMode?.() ?? false),
  );

  // Auto-collapse left sidebar on compact desktop (< 1280px) when opening docked SwarmPane
  // so Chat + Composer always preserve >= 360px width.
  createEffect(() => {
    if (isVisible() && isDesktopSplit() && isCompactDesktop() && ui.sidebarOpen()) {
      ui.setSidebarOpen(false);
    }
  });

  function clampWidth(candidate: number): number {
    const viewport = viewportWidth();
    const sidebarPx = ui?.sidebarOpen() && !ui.isMobile() ? 256 : 0;
    const maxCap = swarm?.paneExpanded() ? EXPANDED_MAX_WIDTH : MAX_PANE_WIDTH;
    const maxByChat = Math.max(MIN_PANE_WIDTH, viewport - sidebarPx - MIN_CHAT_WIDTH);
    return Math.round(Math.min(Math.max(candidate, MIN_PANE_WIDTH), Math.min(maxCap, maxByChat)));
  }

  function effectiveDesktopWidth(): number {
    const viewport = viewportWidth();
    if (swarm?.paneExpanded()) {
      return clampWidth(Math.round(viewport * 0.64));
    }
    return clampWidth(paneWidth());
  }

  function startResize(e: PointerEvent) {
    if (e.button !== 0) return;
    e.preventDefault();
    activeResizeAbort?.();
    const target = e.currentTarget as HTMLElement;
    const startX = e.clientX;
    const startW = effectiveDesktopWidth();
    setResizing(true);
    try {
      target.setPointerCapture(e.pointerId);
    } catch {}

    const onMove = (ev: PointerEvent) => {
      const next = clampWidth(startW + (startX - ev.clientX));
      if (swarm?.paneExpanded()) swarm.setPaneExpanded(false);
      setPaneWidth(next);
    };
    const cleanup = () => {
      setResizing(false);
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onEnd);
      window.removeEventListener("pointercancel", onEnd);
      if (activeResizeAbort === cleanup) activeResizeAbort = null;
    };
    const onEnd = () => {
      cleanup();
      try {
        localStorage.setItem(STORAGE_SWARM_WIDTH_KEY, String(paneWidth()));
      } catch {}
    };
    activeResizeAbort = cleanup;
    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onEnd);
    window.addEventListener("pointercancel", onEnd);
  }

  const statusPill = createMemo<{ label: string; tone: "accent" | "success" | "warning" }>(() => {
    const sw = snap();
    if (!sw) return { label: "Live", tone: "accent" };
    if (sw.phase === "closed") return { label: "Done", tone: "success" };
    if (swarm.isStalled()) return { label: "Stalled", tone: "warning" };
    return { label: "Live", tone: "accent" };
  });

  const foremanAntState = createMemo<SwarmAntState>(() => {
    const sw = snap();
    if (!sw || sw.phase === "closed") return "idle";
    if (swarm.isStalled()) return "error";
    if (swarm.workingCount() > 0) return "working";
    return "waiting";
  });

  const tabItems = createMemo(() => [
    {
      value: "overview" as SwarmTab,
      label: "Overview",
    },
    {
      value: "board" as SwarmTab,
      label: (
        <span class="inline-flex items-center gap-1.5">
          <span>Board</span>
          <Show when={swarm.unreadCount() > 0 && swarm.activeTab() !== "board"}>
            <UnreadDot size="sm" tone="accent" label={`${swarm.unreadCount()} unread board posts`} />
          </Show>
        </span>
      ),
    },
    {
      value: "members" as SwarmTab,
      label: (
        <span class="inline-flex items-center gap-1.5">
          <span>Members</span>
          <span class="font-mono text-2xs text-fg-muted tabular-nums">
            {swarm.memberTabCount()}
          </span>
        </span>
      ),
    },
    {
      value: "graph" as SwarmTab,
      label: "Graph",
    },
  ]);

  const paneContent = (isOverlay: boolean) => (
    <div class="rc-swarm-pane-inner flex flex-col h-full min-h-0 min-w-0 bg-surface-subtle text-fg">
      <Show
        when={swarm.inspectedMember()}
        fallback={
          <>
            {/* Swarm Header + Hairline Tabs */}
            <header class="rc-swarm-header shrink-0 border-b border-border bg-surface px-3.5 pt-2.5">
              <div class="flex items-center gap-2 min-w-0 pb-2">
                <SwarmAntAvatar
                  name="coordinator"
                  isCoordinator
                  state={foremanAntState()}
                  variant="tile"
                  size="sm"
                />
                <h2 data-swarm-pane-title class="text-xs font-medium text-fg truncate min-w-0 flex-1">
                  {snap()?.title || "Swarm"}
                </h2>
                <Badge tone={statusPill().tone} size="sm" dot>
                  {statusPill().label}
                </Badge>
                <span
                  data-swarm-pane-counts
                  data-rc-tip={`${swarm.workingCount()} working of ${swarm.totalMemberCount()} ${swarm.totalMemberCount() === 1 ? "worker" : "workers"}`}
                  class="font-mono text-2xs text-fg-muted tabular-nums shrink-0"
                >
                  {swarm.workingCount()}/{swarm.totalMemberCount()}
                </span>
                <Show when={!isOverlay}>
                  <button
                    type="button"
                    ref={press}
                    data-swarm-pane-expand
                    data-rc-tip={swarm.paneExpanded() ? "Restore split width" : "Expand Swarm panel"}
                    aria-label={swarm.paneExpanded() ? "Restore split width" : "Expand Swarm panel"}
                    onClick={() => swarm.togglePaneExpanded()}
                    class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
                  >
                    <Iconify icon={swarm.paneExpanded() ? "iconoven:minimize" : "iconoven:maximize"} size={13} />
                  </button>
                </Show>
                <button
                  type="button"
                  ref={press}
                  data-swarm-pane-close
                  data-rc-tip="Close Swarm panel"
                  aria-label="Close Swarm panel"
                  onClick={() => swarm.closePane()}
                  class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
                >
                  <Iconify icon={isOverlay ? "iconoven:close" : "iconoven:arrow-right-to-line"} size={14} />
                </button>
              </div>

              <Tabs<SwarmTab>
                id="rc-swarm-tabs"
                variant="line"
                label="Swarm views"
                value={swarm.activeTab()}
                onChange={(next) => swarm.setActiveTab(next)}
                items={tabItems()}
                class="rc-swarm-tabs"
              />
            </header>

            {/* Active Tab Body */}
            <div class="flex-1 flex flex-col min-h-0 min-w-0 overflow-hidden">
              <Switch>
                <Match when={swarm.activeTab() === "overview"}>
                  <div class="flex-1 min-h-0 overflow-y-auto overscroll-contain">
                    <SwarmOverviewTab />
                  </div>
                </Match>
                <Match when={swarm.activeTab() === "board"}>
                  <SwarmBoardTab />
                </Match>
                <Match when={swarm.activeTab() === "members"}>
                  <div class="flex-1 min-h-0 overflow-y-auto overscroll-contain">
                    <SwarmMembersTab />
                  </div>
                </Match>
                <Match when={swarm.activeTab() === "graph"}>
                  <SwarmGraphTab />
                </Match>
              </Switch>
            </div>
          </>
        }
      >
        {(member) => (
          <SwarmWorkerPreview
            member={member()}
            isOverlay={isOverlay}
            onBack={() => swarm.closeMemberInspector()}
            onClosePane={() => swarm.closePane()}
          />
        )}
      </Show>
    </div>
  );

  return (
    <>
      <Show
        when={isDesktopSplit()}
        fallback={
          <Drawer
            side="right"
            open={isVisible()}
            onClose={() => {
              if (swarm.inspectedMemberName() !== null) {
                swarm.closeMemberInspector();
              } else {
                swarm.closePane();
              }
            }}
            label={`Swarm panel: ${snap()?.title || "Swarm"}`}
            class="rc-inspector !w-full !rounded-none !border-0 sm:!w-[min(44rem,100vw)] sm:!rounded-l-[var(--radius-panel)] sm:!border"
          >
            {paneContent(true)}
          </Drawer>
        }
      >
        <Show when={isVisible()}>
          <aside
            data-swarm-pane="docked"
            data-resizing={resizing() ? "true" : undefined}
            aria-label={`Swarm panel: ${snap()?.title || "Swarm"}`}
            style={{ width: `${effectiveDesktopWidth()}px` }}
            class="rc-swarm-pane rc-inspector relative flex shrink-0 min-h-0 border-l border-border bg-surface-subtle"
          >
            <div
              role="separator"
              aria-orientation="vertical"
              aria-label="Resize Swarm panel"
              data-swarm-pane-resize
              onPointerDown={startResize}
              class="rc-swarm-resize-handle"
            />
            <div class="flex-1 min-w-0 min-h-0 flex flex-col">
              {paneContent(false)}
            </div>
          </aside>
        </Show>
      </Show>

      {/* Dialog-based Screenshot Lightbox */}
      <SwarmLightbox />
    </>
  );
}
