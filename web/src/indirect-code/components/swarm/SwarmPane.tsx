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
import { ChildInspectorTranscriptBody } from "../agents/ChildTranscriptInspector";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { SwarmBoardTab } from "./SwarmBoardTab";
import { SwarmGraphTab } from "./SwarmGraphTab";
import { SwarmLightbox } from "./SwarmLightbox";
import { SwarmMembersTab } from "./SwarmMembersTab";
import { SwarmOverviewTab } from "./SwarmOverviewTab";

const STORAGE_SWARM_WIDTH_KEY = "llmgw-rc-swarm-pane-width";
const MIN_PANE_WIDTH = 400;
const MAX_PANE_WIDTH = 704;
const EXPANDED_MAX_WIDTH = 896;
const MIN_CHAT_WIDTH = 420;
const DEFAULT_PANE_WIDTH = 520;

function readSavedSwarmWidth(): number {
  try {
    const raw = Number(localStorage.getItem(STORAGE_SWARM_WIDTH_KEY));
    if (Number.isFinite(raw) && raw >= MIN_PANE_WIDTH && raw <= MAX_PANE_WIDTH) {
      return Math.round(raw);
    }
  } catch {}
  if (typeof window !== "undefined" && Number.isFinite(window.innerWidth)) {
    return Math.round(Math.min(MAX_PANE_WIDTH, Math.max(MIN_PANE_WIDTH, window.innerWidth * 0.44)));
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

function SwarmMemberDrilldown(props: {
  member: SwarmMember;
  isOverlay: boolean;
  onBack: () => void;
  onClosePane: () => void;
}) {
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const composer = useContext(ComposerCtx);
  const host = useContext(HostCtx);
  const ui = useContext(UICtx);
  const [steerText, setSteerText] = createSignal("");
  const [steering, setSteering] = createSignal(false);

  createEffect(() => {
    void props.member.name;
    setSteerText("");
    setSteering(false);
  });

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
    if (!sub) return undefined;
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
    Boolean(pendingApprovalForMember() || (!props.member.killed && props.member.hasPendingApproval));

  const submitSteer = async (e: Event) => {
    e.preventDefault();
    const text = steerText().trim();
    if (!text || steering() || !swarm) return;
    if (host && !host.wsOpen()) {
      ui?.toast("Host is offline", "err");
      return;
    }
    setSteering(true);
    try {
      const ok = await swarm.steerMember(props.member.name, text);
      if (ok) setSteerText("");
    } finally {
      setSteering(false);
    }
  };

  return (
    <div data-swarm-member-drilldown={props.member.name} class="flex flex-col flex-1 min-h-0 min-w-0">
      {/* Drilldown Header with Breadcrumb: Swarm / Members / <name> */}
      <div class="rc-swarm-drill-header shrink-0 border-b border-border bg-surface px-3.5 py-2.5 space-y-2">
        <div class="flex items-center gap-2 min-w-0">
          <button
            type="button"
            ref={press}
            data-swarm-drill-back
            data-rc-tip="Back to Swarm panel"
            aria-label="Back to Swarm panel"
            onClick={() => props.onBack()}
            class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-muted shrink-0"
          >
            <Iconify icon="lucide:arrow-left" size={14} />
          </button>
          <nav aria-label="Swarm member breadcrumb" class="flex items-center gap-1.5 min-w-0 flex-1 text-xs">
            <button
              type="button"
              onClick={() => props.onBack()}
              class="text-fg-muted hover:text-fg transition-colors shrink-0 cursor-pointer"
            >
              Swarm
            </button>
            <span class="text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
            <button
              type="button"
              onClick={() => {
                props.onBack();
                swarm?.setActiveTab("members");
              }}
              class="text-fg-muted hover:text-fg transition-colors shrink-0 cursor-pointer"
            >
              Members
            </button>
            <span class="text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
            <span data-swarm-drill-name class="font-medium text-fg truncate min-w-0">
              {props.member.name}
            </span>
          </nav>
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
            <Iconify icon={props.isOverlay ? "lucide:x" : "lucide:panel-right-close"} size={14} />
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

      {/* Pending approval alert for this worker (matches ChildTranscriptInspector) */}
      <Show when={needsApproval()}>
        <div
          data-swarm-drill-approval-banner
          class="shrink-0 border-b border-border-subtle bg-surface px-3.5 py-2 flex items-center gap-2 text-xs"
        >
          <UnreadDot size="sm" tone="warning" />
          <span class="text-fg-secondary min-w-0 flex-1 truncate">
            <Show
              when={pendingApprovalForMember()}
              fallback={<span>Waiting for your permission approval</span>}
            >
              {(pa) => (
                <>
                  Waiting for approval on <span class="font-mono text-fg">{pa().tool}</span>
                </>
              )}
            </Show>
          </span>
          <button
            type="button"
            ref={press}
            data-swarm-drill-approval-review
            data-rc-tip="Review permission prompt in chat"
            onClick={() => {
              if (props.isOverlay) {
                props.onClosePane();
              } else {
                const card = document.querySelector<HTMLElement>("[data-approval-card]");
                card?.scrollIntoView({ behavior: "smooth", block: "nearest" });
              }
            }}
            class="ui-button ui-button-secondary ui-button-xs shrink-0"
          >
            <span class="ui-button-label">Review</span>
          </button>
        </div>
      </Show>

      {/* Embedded live read-only ChildTranscriptInspector body */}
      <Show
        when={sub}
        fallback={
          <div class="flex-1 p-4 text-xs text-fg-muted">
            Inspector unavailable.
          </div>
        }
      >
        <ChildInspectorTranscriptBody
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

      {/* Bottom Steer bar (routes through swarm_steer_member) */}
      <Show when={!props.member.killed && props.member.role !== "monitor"}>
        <form
          data-swarm-steer-form
          onSubmit={(e) => void submitSteer(e)}
          class="rc-swarm-bottom-bar shrink-0 border-t border-border bg-surface px-3 py-2 flex items-center gap-2"
        >
          <input
            type="text"
            data-swarm-steer-input
            aria-label={`Steer ${props.member.name}`}
            placeholder={`Steer or message ${props.member.name}…`}
            value={steerText()}
            onInput={(e) => setSteerText(e.currentTarget.value)}
            disabled={steering()}
            class="flex-1 min-w-0 h-8 rounded-lg border border-border bg-surface-subtle px-2.5 text-xs text-fg placeholder:text-fg-muted focus:outline-none focus:border-accent disabled:opacity-60"
          />
          <button
            type="submit"
            ref={press}
            data-swarm-steer-submit
            disabled={!steerText().trim() || steering() || (host ? !host.wsOpen() : false)}
            data-rc-tip={`Send guidance to ${props.member.name}`}
            aria-label={`Send guidance to ${props.member.name}`}
            class="rc-child-steer-send h-8 px-2.5 rounded-lg border border-transparent bg-fg text-background hover:opacity-90 active:opacity-80 disabled:border-border disabled:bg-surface-muted disabled:text-fg-muted disabled:opacity-100 disabled:cursor-not-allowed inline-flex items-center gap-1.5 text-xs font-medium transition-colors cursor-pointer shrink-0"
          >
            <Iconify icon="lucide:send" size={12} class="shrink-0" />
            <span>Send</span>
          </button>
        </form>
      </Show>
    </div>
  );
}

/**
 * Native 4-Tab Swarm Orchestrator Panel (Overview · Board · Members · Graph).
 *
 * - Desktop (`>= 1024px`): docked resizable split pane (`w-[clamp(25rem,44vw,44rem)]`,
 *   auto-collapses left sidebar `< 1280px` so Chat + Composer stay `>= 420px`, NEVER `<Drawer>`!).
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

  const snap = () => swarm.activeSwarm();

  const isVisible = () =>
    swarm.paneOpen() &&
    Boolean(snap()) &&
    !ui.historyView?.() &&
    !ui.pluginsView?.() &&
    !(session?.draftMode?.() ?? false);

  // Auto-collapse left sidebar on compact desktop (< 1280px) when opening docked SwarmPane
  // so Chat + Composer always preserve >= 420px width.
  createEffect(() => {
    if (isVisible() && isDesktopSplit() && isCompactDesktop() && ui.sidebarOpen()) {
      ui.setSidebarOpen(false);
    }
  });

  function clampWidth(candidate: number): number {
    const viewport = typeof window !== "undefined" ? window.innerWidth : 1440;
    const sidebarPx = ui?.sidebarOpen() && !ui.isMobile() ? 256 : 0;
    const maxCap = swarm?.paneExpanded() ? EXPANDED_MAX_WIDTH : MAX_PANE_WIDTH;
    const maxByChat = Math.max(MIN_PANE_WIDTH, viewport - sidebarPx - MIN_CHAT_WIDTH);
    return Math.round(Math.min(Math.max(candidate, MIN_PANE_WIDTH), Math.min(maxCap, maxByChat)));
  }

  function effectiveDesktopWidth(): number {
    const viewport = typeof window !== "undefined" ? window.innerWidth : 1440;
    if (swarm?.paneExpanded()) {
      return clampWidth(Math.round(viewport * 0.56));
    }
    return clampWidth(paneWidth());
  }

  function startResize(e: PointerEvent) {
    if (e.button !== 0) return;
    e.preventDefault();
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
    const onEnd = () => {
      setResizing(false);
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onEnd);
      window.removeEventListener("pointercancel", onEnd);
      try {
        localStorage.setItem(STORAGE_SWARM_WIDTH_KEY, String(paneWidth()));
      } catch {}
    };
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
            {swarm.totalMemberCount()}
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
                <Iconify icon="lucide:network" size={14} class="text-accent shrink-0" />
                <h2 data-swarm-pane-title class="text-xs font-medium text-fg truncate min-w-0 flex-1">
                  {snap()?.title || "Swarm"}
                </h2>
                <Badge tone={statusPill().tone} size="sm" dot>
                  {statusPill().label}
                </Badge>
                <span
                  data-swarm-pane-counts
                  data-rc-tip={`${swarm.workingCount()} working of ${swarm.totalMemberCount()} members`}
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
                    <Iconify icon={swarm.paneExpanded() ? "lucide:minimize-2" : "lucide:maximize-2"} size={13} />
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
                  <Iconify icon={isOverlay ? "lucide:x" : "lucide:panel-right-close"} size={14} />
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
          <SwarmMemberDrilldown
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
            class="rc-inspector !w-full !rounded-none !border-0 sm:!w-[38rem] sm:!rounded-l-[var(--radius-panel)] sm:!border"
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
