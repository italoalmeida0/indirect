import { createEffect, createMemo, createSignal, For, onCleanup, onMount, Show, useContext, type JSX } from "solid-js";
import { handleBackToGatewayClick } from "../../route-nav";
import { Icon as Iconify } from "../../components/icon";
import { SegmentedControl } from "../../ds/components/segmented";
import { press } from "../../ds/motion/press";
import { copyWithToast, Kbd } from "../../ui";
import { AppsCtx, PluginsCtx, SubagentsCtx, SwarmCtx, useHost, useModal, useSession, useTranscriptCtx, useUI } from "../ctx";
import {
  countLiveSwarmWorkersTotal,
  countWorkingSwarmWorkers,
  hasSessionActiveChildren,
  resolveActiveSubagents,
} from "../utils/activeChildren";
import { SessionRow, type SessionRowCtx } from "./SessionSidebar";
import { FloatMenu } from "./FloatMenu";
import { HostCard } from "./HostCard";
import { SidebarToggle } from "./SidebarToggle";
import { RadialSpokeSpinner, UnreadDot, type UnreadDotTone } from "./LiveIndicators";
import type { Project, SessionSummary } from "../types";

function isApplePlatform(): boolean {
  try {
    return typeof navigator !== "undefined" && /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent || "");
  } catch {
    return false;
  }
}

function rollupUnreadTone(list: SessionSummary[], isUnread: (s: SessionSummary) => boolean): UnreadDotTone {
  let hasError = false;
  for (const item of list) {
    if (!isUnread(item)) continue;
    if (item.attentionKind === "approval" || item.attentionKind === "question") return "warning";
    if (item.attentionKind === "error") hasError = true;
  }
  return hasError ? "danger" : "accent";
}

function sameStringList(a: readonly string[], b: readonly string[]): boolean {
  if (a === b) return true;
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

function KeyedSessionList(props: {
  sessions: () => SessionSummary[];
  fallback?: JSX.Element;
  renderRow: (session: () => SessionSummary | undefined) => JSX.Element;
}) {
  const byId = createMemo(() => {
    const map = new Map<string, SessionSummary>();
    for (const item of props.sessions()) {
      map.set(item.id, item);
    }
    return map;
  });
  const ids = createMemo(
    () => props.sessions().map((item) => item.id),
    [],
    { equals: sameStringList },
  );
  return (
    <For each={ids()} fallback={props.fallback}>
      {(id) => {
        const item = createMemo(() => byId().get(id));
        return props.renderRow(item);
      }}
    </For>
  );
}

interface SessionMenuState {
  sessionId: string;
  anchor: HTMLElement;
  fallback: SessionSummary;
}

interface ProjectMenuState {
  projectId: string;
  anchor: HTMLElement;
  fallback: Project;
}

export function WorkspaceSidebar() {
  const hosts = useHost();
  const s = useSession();
  const t = useTranscriptCtx();
  const m = useModal();
  const ui = useUI();
  const plugins = useContext(PluginsCtx);
  const apps = useContext(AppsCtx);
  const subagents = useContext(SubagentsCtx);
  const swarm = useContext(SwarmCtx);
  const [narrowViewport, setNarrowViewport] = createSignal(
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? Boolean(window.matchMedia("(max-width: 767.98px)")?.matches)
      : false,
  );
  onMount(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mql = window.matchMedia("(max-width: 767.98px)");
    if (!mql) return;
    setNarrowViewport(Boolean(mql.matches));
    const onChange = () => setNarrowViewport(Boolean(mql.matches));
    if (typeof mql.addEventListener === "function") {
      mql.addEventListener("change", onChange);
      onCleanup(() => mql.removeEventListener("change", onChange));
    }
  });
  const overlaySidebar = () => ui.isMobile() || narrowViewport();

  const [localSessionMenu, setLocalSessionMenu] = createSignal<SessionMenuState | null>(null);
  const [localProjectMenu, setLocalProjectMenu] = createSignal<ProjectMenuState | null>(null);
  const sessionMenu = () => (s.sessionMenu ? s.sessionMenu() : localSessionMenu());
  const setSessionMenu = (
    v: SessionMenuState | null | ((prev: SessionMenuState | null) => SessionMenuState | null),
  ) => (s.setSessionMenu ? s.setSessionMenu(v as any) : setLocalSessionMenu(v as any));
  const projectMenu = () => (s.projectMenu ? s.projectMenu() : localProjectMenu());
  const setProjectMenu = (
    v: ProjectMenuState | null | ((prev: ProjectMenuState | null) => ProjectMenuState | null),
  ) => (s.setProjectMenu ? s.setProjectMenu(v as any) : setLocalProjectMenu(v as any));
  let activeLongPressCancel: (() => void) | null = null;
  const cancelActiveLongPress = () => {
    activeLongPressCancel?.();
    activeLongPressCancel = null;
  };
  const closeSessionMenu = () => setSessionMenu(null);
  const closeProjectMenu = () => setProjectMenu(null);
  const openSessionMenu = (sess: SessionSummary, anchor: HTMLElement) => {
    ui.closeMenus?.();
    setProjectMenu(null);
    setSessionMenu({ sessionId: sess.id, anchor, fallback: sess });
  };
  const sessionById = createMemo(() => {
    const map = new Map<string, SessionSummary>();
    for (const item of s.sessions?.() ?? []) map.set(item.id, item);
    return map;
  });
  const projectById = createMemo(() => {
    const map = new Map<string, Project>();
    for (const item of s.projects?.() ?? []) map.set(item.id, item);
    return map;
  });
  const projectIds = createMemo(
    () => (s.projects?.() ?? []).map((item) => item.id),
    [],
    { equals: sameStringList },
  );
  const resolveMenuSession = (menu: SessionMenuState): SessionSummary =>
    sessionById().get(menu.sessionId) ?? menu.fallback;
  const resolveMenuProject = (menu: ProjectMenuState): Project =>
    projectById().get(menu.projectId) ?? menu.fallback;

  createEffect(() => {
    if (!ui.sidebarOpen()) {
      cancelActiveLongPress();
      setSessionMenu(null);
      setProjectMenu(null);
      if (overlaySidebar() && s.renamingId()) {
        s.setRenamingId(null);
      }
    }
  });

  const rowCtxObj: SessionRowCtx = {
    isMobile: ui.isMobile,
    isOverlay: overlaySidebar,
    activeSessionId: () => s.rootSessionId?.() || s.activeSessionId(),
    selectedSessions: s.selectedSessions,
    selectionMode: s.selectionMode,
    renamingId: s.renamingId,
    renameText: s.renameText,
    setRenameText: s.setRenameText,
    setRenamingId: s.setRenamingId,
    submitRename: s.submitRename,
    toggleSessionSelect: s.toggleSessionSelect,
    selectSession: (id) => {
      if (s.isChildView?.() && id === (s.rootSessionId?.() || "")) {
        s.returnToParentSession?.();
        return;
      }
      s.selectSession(id);
    },
    setHistoryView: ui.setHistoryView,
    setPluginsView: ui.setPluginsView,
    setAppsView: ui.setAppsView,
    closeSidebarOnMobile: ui.closeSidebarOnMobile,
    togglePin: s.togglePin,
    deleteSession: (id, e) => void s.deleteSession(id, e),
    sessionStatus: () => (s.isChildView?.() ? (s.parentSession?.()?.status ?? "idle") : t.sessionStatus()),
    turnActivity: () => (s.isChildView?.() ? null : t.turnActivity()),
    cancelTurnForSession: t.cancelTurnForSession,
    isCancellingChildren: (id) => Boolean(t.isCancellingChildren?.(id)),
    clearCancellingChildren: (id) => t.clearCancellingChildren?.(id),
    isSessionUnread: (sess) => Boolean(s.isSessionUnread?.(sess)),
    sessionAttentionLabel: (sess) => s.sessionAttentionLabel?.(sess) ?? "Unread update",
    liveSubagentCount: subagents
      ? (sess) => {
          const list = subagents.subagentsOf(sess.id);
          const needsYou = subagents.needsYouCount(sess.id);
          if (list.length === 0 && needsYou === 0) return undefined;
          return {
            running: resolveActiveSubagents(sess.id, sess, subagents),
            needsYou,
          };
        }
      : undefined,
    liveSwarmSummary: swarm
      ? (sess) => {
          const sw = swarm.swarmOf(sess.id);
          if (!sw) return undefined;
          const working = countWorkingSwarmWorkers(sw);
          const total = countLiveSwarmWorkersTotal(sw);
          const stalled = sw.phase === "open" && Boolean(sw.stallBanner && !sw.stallBanner.resolved);
          const replyAskCount = sw.replyAsk ? 1 : 0;
          const quotaCount = sw.members.filter((m) => !m.killed && m.lastErrorKind === "quota").length;
          const memberIds = new Set(sw.members.map((m) => m.conversationId).filter(Boolean));
          const approvalCount = subagents
            ? subagents
                .pendingChildApprovals(sess.id)
                .filter((p) => p.source === "swarm" || (p.sessionId ? memberIds.has(p.sessionId) : false)).length
            : 0;
          return {
            active: sw.phase === "open" && total > 0,
            working,
            total,
            needsYou: replyAskCount + quotaCount + approvalCount,
            stalled,
          };
        }
      : undefined,
    openContextMenu: openSessionMenu,
    contextMenuSessionId: () => sessionMenu()?.sessionId ?? null,
    registerLongPressCancel: (cancel) => {
      activeLongPressCancel = cancel;
    },
  };
  const renderRow = (sess: SessionSummary | (() => SessionSummary | undefined)) => SessionRow(rowCtxObj, sess);
  const renderListToggle = (key: string, count: number) => (
    <Show when={count > 10}>
      <button
        type="button"
        data-session-list-toggle={key}
        class="inline-flex items-center gap-1.5 px-2.5 py-1 text-2xs text-fg-muted hover:text-fg transition-colors cursor-pointer rounded-md"
        aria-expanded={Boolean(s.isSessionListExpanded?.(key))}
        onClick={() => s.toggleSessionListExpanded?.(key)}
      >
        <span>{s.isSessionListExpanded?.(key) ? "Show less" : `See all (${count})`}</span>
        <Show when={Boolean(s.hasHiddenUnreadSessions?.(key))}>
          <UnreadDot size="sm" label="Unread conversations hidden" />
        </Show>
      </button>
    </Show>
  );
  const currentView = () => s.sidebarView?.() ?? "projects";
  const isRegularProjectSession = (item: SessionSummary) =>
    !(s.isTalkSession?.(item) ?? false) && !item.appId && item.kind !== "app_builder";
  const tabSessions = () =>
    currentView() === "talk"
      ? (s.talkSessions?.() ?? [])
      : (s.sessions?.() ?? []).filter(isRegularProjectSession);
  const allTabSelected = () => {
    const list = tabSessions();
    return list.length > 0 && list.every((item) => s.selectedSessions().has(item.id));
  };
  const shortcutLabel = isApplePlatform() ? "⌘K" : "Ctrl K";
  const projectsTabUnread = () =>
    currentView() === "talk" &&
    (s.sessions?.() ?? []).some(
      (item) => isRegularProjectSession(item) && Boolean(s.isSessionUnread?.(item)),
    );
  const talkTabUnread = () =>
    currentView() === "projects" &&
    (s.talkSessions?.() ?? []).some((item) => Boolean(s.isSessionUnread?.(item)));
  return (
<>
<Show when={overlaySidebar() && ui.sidebarOpen()}>
  <div
    class="fixed inset-0 z-30 bg-(--overlay-scrim) transition-opacity"
    onClick={() => ui.setSidebarOpen(false)}
  />
</Show>
<aside
  inert={!ui.sidebarOpen() || undefined}
  aria-hidden={!ui.sidebarOpen() || undefined}
  class={`rc-sidebar bg-surface-subtle border-r border-border flex flex-col shrink-0 transition-all duration-200 ${
    ui.sidebarOpen()
      ? overlaySidebar()
        ? "fixed inset-y-0 left-0 z-40 w-[85vw] max-w-xs shadow-floating"
        : "w-64"
      : "w-0 overflow-hidden border-r-0 pointer-events-none"
  }`}
>
  {/* Brand Header */}
  <div class="rc-workspace-header rc-sidebar-header flex items-center justify-between gap-2 px-3.5 shrink-0 border-b border-border/60 select-none">
    <div class="flex items-center gap-2.5 min-w-0">
      <img
        src="/indirect-icon.svg"
        alt="Indirect"
        class="w-5 h-5 shrink-0 object-contain rounded"
      />
      <span class="brand-wordmark text-[13px] tracking-tight text-fg truncate">
        INDIRECT CODE
      </span>
    </div>
    <Show when={ui.sidebarOpen()}><SidebarToggle /></Show>
  </div>

  {/* Primary Navigation — single strict optical grid */}
  <nav aria-label="Workspace navigation" class="px-2.5 pt-2 pb-1.5 space-y-0.5 shrink-0">
    <a
      href="#/"
      onClick={handleBackToGatewayClick}
      ref={press}
      class="rc-nav-row text-fg-muted hover:text-fg hover:bg-surface-muted/75"
    >
      <span aria-hidden="true" class="rc-nav-icon">
        <Iconify icon="iconoven:arrow-left" size={14} />
      </span>
      <span class="truncate">Back to gateway</span>
    </a>
    <button
      type="button"
      ref={press}
      onClick={() => {
        s.startNewConversation();
        ui.closeSidebarOnMobile();
      }}
      class={`rc-nav-row text-left cursor-pointer ${
        s.draftMode?.() &&
        !s.isHarnessAssistant?.() &&
        !ui.historyView?.() &&
        !ui.pluginsView?.() &&
        !ui.appsView?.()
          ? "bg-surface-strong/70 font-medium text-fg"
          : "text-fg-secondary hover:text-fg hover:bg-surface-muted/75"
      }`}
    >
      <span aria-hidden="true" class="rc-nav-icon text-fg-muted">
        <Iconify icon="iconoven:pen-paper" size={14} />
      </span>
      <span class="truncate">New conversation</span>
    </button>
    <button
      type="button"
      ref={press}
      onClick={() => {
        ui.setHistoryView(true);
        ui.closeSidebarOnMobile();
      }}
      class={`rc-nav-row text-left cursor-pointer ${
        ui.historyView?.()
          ? "bg-surface-strong/70 font-medium text-fg"
          : "text-fg-secondary hover:text-fg hover:bg-surface-muted/75"
      }`}
    >
      <span aria-hidden="true" class="rc-nav-icon text-fg-muted">
        <Iconify icon="iconoven:history" size={14} />
      </span>
      <span class="min-w-0 flex-1 truncate">Conversation history</span>
      <Show when={!overlaySidebar()}>
        <Kbd class="shrink-0">{shortcutLabel}</Kbd>
      </Show>
    </button>
    <button
      type="button"
      ref={press}
      data-nav="plugins"
      aria-current={ui.pluginsView?.() ? "page" : undefined}
      aria-label={
        plugins && plugins.attentionTone() !== "none"
          ? `Addons (${plugins.attentionLabel()})`
          : "Addons"
      }
      data-rc-tip={
        plugins && plugins.attentionTone() !== "none"
          ? plugins.attentionLabel()
          : undefined
      }
      onClick={() => {
        ui.openPluginsView?.();
        ui.closeSidebarOnMobile();
      }}
      class={`rc-nav-row text-left cursor-pointer ${
        ui.pluginsView?.()
          ? "bg-surface-strong/70 font-medium text-fg"
          : "text-fg-secondary hover:text-fg hover:bg-surface-muted/75"
      }`}
    >
      <span aria-hidden="true" class="rc-nav-icon text-fg-muted">
        <Iconify icon="iconoven:puzzle" size={14} />
      </span>
      <span class="min-w-0 flex-1 truncate">Addons</span>
      <Show when={plugins && plugins.attentionTone() === "danger"}>
        <UnreadDot size="sm" tone="danger" label={plugins!.attentionLabel()} />
      </Show>
      <Show when={plugins && plugins.attentionTone() === "warning"}>
        <UnreadDot size="sm" tone="warning" label={plugins!.attentionLabel()} />
      </Show>
      <Show when={plugins && plugins.attentionTone() === "initializing"}>
        <RadialSpokeSpinner size={12} class="text-fg-muted" />
      </Show>
      <Show
        when={
          plugins &&
          plugins.attentionTone() === "none" &&
          plugins.activeCount() > 0
        }
      >
        <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
          {plugins!.activeCount()}
        </span>
      </Show>
    </button>
    <button
      type="button"
      ref={press}
      data-nav="apps"
      aria-current={ui.appsView?.() ? "page" : undefined}
      aria-label={
        apps && apps.runningCount() > 0
          ? `Apps (${apps.runningCount()} running)`
          : "Apps"
      }
      onClick={() => {
        ui.openAppsView?.();
        ui.closeSidebarOnMobile();
      }}
      class={`rc-nav-row text-left cursor-pointer ${
        ui.appsView?.()
          ? "bg-surface-strong/70 font-medium text-fg"
          : "text-fg-secondary hover:text-fg hover:bg-surface-muted/75"
      }`}
    >
      <span aria-hidden="true" class="rc-nav-icon text-fg-muted">
        <Iconify icon="iconoven:grid" size={14} />
      </span>
      <span class="min-w-0 flex-1 truncate">Apps</span>
      <Show when={apps && apps.pendingApprovalCount() > 0}>
        <UnreadDot size="sm" tone="warning" label="App waiting for approval" />
      </Show>
      <Show when={apps && apps.pendingApprovalCount() === 0 && apps.buildingCount() > 0}>
        <RadialSpokeSpinner size={12} class="text-accent" />
      </Show>
      <Show
        when={
          apps &&
          apps.pendingApprovalCount() === 0 &&
          apps.buildingCount() === 0 &&
          apps.runningCount() > 0
        }
      >
        <span class="inline-flex shrink-0 items-center gap-1.5">
          <span class="rc-status-beacon" aria-hidden="true" />
          <span class="font-mono text-2xs text-fg-muted tabular-nums">
            {apps!.runningCount()}
          </span>
        </span>
      </Show>
      <Show
        when={
          apps &&
          apps.pendingApprovalCount() === 0 &&
          apps.buildingCount() === 0 &&
          apps.runningCount() === 0 &&
          apps.apps().length > 0
        }
      >
        <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
          {apps!.apps().length}
        </span>
      </Show>
    </button>
  </nav>

  <div class="mx-2.5 border-t border-border-subtle shrink-0" />

  {/* Projects & Sessions */}
  <div
    onScroll={() => {
      cancelActiveLongPress();
      if (sessionMenu()) setSessionMenu(null);
      if (projectMenu()) setProjectMenu(null);
    }}
    class="flex-1 overflow-y-auto px-2.5 pt-2 pb-2 space-y-2 min-h-0"
  >
      <div class="flex items-center justify-between gap-1.5 pb-0.5">
        <Show
          when={s.selectionMode()}
          fallback={
            <SegmentedControl
              size="sm"
              label="Sidebar list view"
              class="rc-sidebar-view-switch"
              value={currentView()}
              onChange={(next) => s.setSidebarView?.(next)}
              options={[
                {
                  value: "projects" as const,
                  label: (
                    <>
                      <span>Projects</span>
                      <Show when={projectsTabUnread()}>
                        <UnreadDot size="sm" label="Unread project conversations" />
                      </Show>
                    </>
                  ),
                },
                {
                  value: "talk" as const,
                  label: (
                    <>
                      <span>Talk</span>
                      <Show when={talkTabUnread()}>
                        <UnreadDot size="sm" label="Unread talk conversations" />
                      </Show>
                    </>
                  ),
                },
              ]}
            />
          }
        >
          <div class="flex items-center gap-2 min-w-0">
            <span class="text-2xs font-medium text-fg-secondary truncate">
              Select conversations
            </span>
            <button
              type="button"
              onClick={() => s.selectAllSessions()}
              class="px-2 py-0.5 rounded-md text-2xs font-medium text-fg-muted hover:text-fg hover:bg-surface-muted cursor-pointer transition-colors shrink-0"
            >
              {allTabSelected() ? "Deselect all" : "Select all"}
            </button>
          </div>
        </Show>
        <div class="flex items-center gap-0.5 shrink-0">
          {/* Selection mode toggle */}
          <button
            type="button"
            onClick={() => {
              if (s.selectionMode()) s.exitSelectionMode();
              else s.setSelectionMode(true);
            }}
            class={`ui-icon-button h-6.5 w-6.5 rounded-md ${s.selectionMode() ? "bg-surface-muted text-fg" : "text-fg-muted hover:text-fg hover:bg-surface-muted"}`}
            data-rc-tip={s.selectionMode() ? "Exit selection mode" : "Select conversations"} aria-label={s.selectionMode() ? "Exit selection mode" : "Select conversations"}
          >
            <Iconify icon={s.selectionMode() ? "iconoven:close" : "iconoven:list-checks"} size={14} />
          </button>
          <Show when={currentView() === "projects"}>
            <div>
              <button
                type="button"
                ref={(el) => (s.newProjBtn = el)}
                data-menubtn
                aria-expanded={s.newProjectMenuOpen()}
                onClick={(e) => {
                  e.stopPropagation();
                  const next = !s.newProjectMenuOpen();
                  ui.closeMenus?.();
                  s.setNewProjectMenuOpen(next);
                }}
                class="ui-icon-button h-6.5 w-6.5 rounded-md text-fg-muted hover:text-fg hover:bg-surface-muted"
                data-rc-tip="Create new project" aria-label="Create new project"
              >
                <Iconify icon="iconoven:folder-plus" size={14} />
              </button>
              <FloatMenu
                anchor={() => s.newProjBtn}
                open={s.newProjectMenuOpen()}
                onClose={() => s.setNewProjectMenuOpen(false)}
                placement="bottom-end"
                width="11.5rem"
              >
                <button
                  type="button"
                  onClick={() => {
                    s.newProjBtn?.focus();
                    s.setNewProjectMenuOpen(false);
                    s.openNewProjectModal();
                  }}
                  class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
                >
                  <Iconify icon="iconoven:folder-plus" size={13} class="text-fg-muted shrink-0" />
                  <span>New project</span>
                </button>
                <button
                  type="button"
                  data-rc-tip="Start in your home directory (~)"
                  onClick={() => {
                    s.newProjBtn?.focus();
                    s.setNewProjectMenuOpen(false);
                    s.quickStartProject();
                  }}
                  class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg-secondary hover:text-fg hover:bg-surface-muted"
                >
                  <Iconify icon="iconoven:inference-bolt" size={13} class="text-warning shrink-0" />
                  <span>Quick start (~)</span>
                </button>
              </FloatMenu>
            </div>
          </Show>
        </div>
      </div>
      <Show when={(s.sidebarView?.() ?? "projects") === "talk"}>
        <div class="space-y-0.5">
          <KeyedSessionList
            sessions={() => s.visibleSessions("talk", s.talkSessions?.() ?? [])}
            fallback={<div class="px-2.5 py-2 text-xs text-fg-muted">No talk conversations yet.</div>}
            renderRow={renderRow}
          />
          {renderListToggle("talk", (s.talkSessions?.() ?? []).length)}
        </div>
      </Show>
      <Show when={(s.sidebarView?.() ?? "projects") === "projects"}>
      <Show
        when={s.projects().length > 0}
        fallback={
          <button
            type="button"
            ref={press}
            onClick={s.openNewProjectModal}
            class="w-full flex items-center gap-1.5 text-left px-2.5 py-2 rounded-lg border border-dashed border-border text-xs text-fg-muted hover:text-fg hover:border-border-strong transition-colors cursor-pointer"
          >
            <Iconify icon="iconoven:folder-plus" size={13} class="shrink-0" />
            <span>Add project folder</span>
          </button>
        }
      >
       <div class="space-y-1">
            <For each={projectIds()}>
              {(projectId) => {
                let lastProj: Project | undefined = projectById().get(projectId);
                const currentProj = createMemo(() => {
                  const next = projectById().get(projectId);
                  if (next) lastProj = next;
                  return next ?? lastProj!;
                });
                const p = new Proxy({} as Project, {
                  get(_target, prop) {
                    return Reflect.get(currentProj(), prop);
                  },
                  has(_target, prop) {
                    return prop in currentProj();
                  },
                  ownKeys() {
                    return Reflect.ownKeys(currentProj());
                  },
                  getOwnPropertyDescriptor(_target, prop) {
                    return Object.getOwnPropertyDescriptor(currentProj(), prop);
                  },
                });
                const list = () => s.projectSessions(projectId);
                const activeProj = () => {
                  if (s.draftMode?.()) {
                    const draftProjId = s.currentProject?.()?.id || s.activeProjectId() || s.activeProject()?.id || "";
                    return draftProjId === p.id;
                  }
                  return (s.currentProject?.()?.id || "") === p.id;
                };
                const folderHasUnread = () =>
                  !s.isProjectExpanded(p) && list().some((sess) => Boolean(s.isSessionUnread?.(sess)));
                const folderUnreadTone = () =>
                  rollupUnreadTone(list(), (sess) => Boolean(s.isSessionUnread?.(sess)));
                const folderHasRunning = () =>
                  !s.isProjectExpanded(p) &&
                  list().some(
                    (sess) =>
                      sess.status === "running" ||
                      (!s.isChildView?.() && sess.id === s.activeSessionId() && t.sessionStatus() === "running") ||
                      hasSessionActiveChildren(sess.id, sess, swarm?.swarmOf(sess.id), subagents),
                  );
                return (
                  <div data-project-id={p.id}>
                    <div
                      class={`group flex h-7.5 items-center gap-0.5 pr-1 rounded-lg text-[12.5px] transition-colors ${
                        activeProj()
                          ? "bg-surface-strong/70 font-medium text-fg"
                          : folderHasUnread()
                            ? "font-medium text-fg hover:bg-surface-muted/75"
                            : "font-normal text-fg-secondary hover:bg-surface-muted/75 hover:text-fg"
                      }`}
                      data-rc-tip={p.path}
                    >
                      <button
                        type="button"
                        aria-label={s.isProjectExpanded(p) ? `Collapse ${p.name}` : `Expand ${p.name}`}
                        aria-expanded={s.isProjectExpanded(p)}
                        data-rc-tip={s.isProjectExpanded(p) ? "Collapse" : "Expand"}
                        ref={press}
                        onClick={(e) => {
                          e.stopPropagation();
                          s.toggleProjectExpanded(p.id);
                        }}
                        class="ml-1 inline-flex h-6 w-5 shrink-0 items-center justify-center rounded-md text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
                      >
                        <Iconify
                          icon="iconoven:chevron-right"
                          size={12}
                          class={`shrink-0 transition-transform ${s.isProjectExpanded(p) ? "rotate-90" : ""}`}
                        />
                      </button>
                      <button
                        type="button"
                        ref={press}
                        onClick={() => {
                          s.pickProject(p.id);
                          if (!s.isProjectExpanded(p)) {
                            s.toggleProjectExpanded(p.id);
                          }
                        }}
                        class="flex items-center gap-1.5 min-w-0 flex-1 h-7.5 pr-1 text-left cursor-pointer rounded-lg"
                      >
                        <Iconify icon="iconoven:folder" size={13} class="shrink-0 text-fg-muted" />
                        <span class={`truncate flex-1 ${activeProj() || folderHasUnread() ? "font-medium text-fg" : "font-normal"}`}>{p.name}</span>
                      </button>
                      <div class="flex items-center justify-end gap-0.5 shrink-0">
                        <Show when={folderHasUnread() || folderHasRunning()}>
                          {/* The roll-up stays visible while the row is hovered or focused:
                              desktop row actions slide in to its left so the glyph never moves. */}
                          <span
                            data-project-collapsed-status={folderHasUnread() ? "unread" : "running"}
                            class={`pointer-events-none flex h-6 w-6 items-center justify-center ${
                              !overlaySidebar() ? "order-last" : ""
                            }`}
                          >
                            <Show
                              when={folderHasUnread()}
                              fallback={<RadialSpokeSpinner size={12} class="text-fg-muted" />}
                            >
                              <UnreadDot tone={folderUnreadTone()} label="Unread conversation in project" />
                            </Show>
                          </span>
                        </Show>
                        <Show
                          when={!overlaySidebar()}
                          fallback={
                            <button
                              type="button"
                              data-project-menubtn
                              aria-label={`Project actions for ${p.name}`}
                              aria-haspopup="menu"
                              aria-expanded={projectMenu()?.projectId === p.id}
                              onClick={(e) => {
                                e.stopPropagation();
                                ui.closeMenus?.();
                                setSessionMenu(null);
                                setProjectMenu((prev) =>
                                  prev?.projectId === p.id
                                    ? null
                                    : { projectId: p.id, anchor: e.currentTarget, fallback: currentProj() },
                                );
                              }}
                              class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-subtle"
                            >
                              <Iconify icon="iconoven:more-horizontal" size={14} />
                            </button>
                          }
                        >
                          <div class="rc-row-actions hidden group-hover:flex group-focus-within:flex items-center gap-0.5">
                            <button
                              type="button"
                              aria-label={`Copy path for ${p.name}`}
                              data-rc-tip="Copy project path"
                              onClick={(e) => {
                                e.stopPropagation();
                                void copyWithToast(p.path);
                              }}
                              class="rc-row-action flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
                            >
                              <Iconify icon="iconoven:copy" size={12} />
                            </button>
                            <button
                              type="button"
                              aria-label={`New conversation in ${p.name}`}
                              data-rc-tip="New conversation in this project"
                              onClick={(e) => { e.stopPropagation(); s.startNewConversation(p.id); }}
                              class="rc-row-action flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
                            >
                              <Iconify icon="iconoven:plus" size={13} />
                            </button>
                            <Show when={!p.protected}>
                              <button
                                type="button"
                                onClick={(e) => s.deleteProject(p.id, e)}
                                class="rc-row-action flex h-6 w-6 items-center justify-center rounded-md text-fg-muted hover:text-danger hover:bg-danger-subtle cursor-pointer shrink-0"
                                data-rc-tip="Delete project" aria-label={`Delete ${p.name}`}
                              >
                                <Iconify icon="iconoven:trash" size={12} />
                              </button>
                            </Show>
                          </div>
                        </Show>
                      </div>
                    </div>
                    <Show when={s.isProjectExpanded(p)}>
                      <div class="ml-[17.5px] mt-0.5 space-y-0.5 border-l border-border pl-2">
                        <KeyedSessionList
                          sessions={() => s.visibleSessions(projectId, list())}
                          fallback={
                            <div class="px-2 py-1 text-2xs text-fg-muted select-none">
                              No conversations yet
                            </div>
                          }
                          renderRow={renderRow}
                        />
                        {renderListToggle(p.id, list().length)}
                      </div>
                    </Show>
                  </div>
                );
              }}
            </For>
            <Show when={s.looseSessions().length > 0}>
              <div class="pt-2 mt-1.5 border-t border-border-subtle">
                <div class="px-2.5 pb-1 text-2xs font-medium text-fg-muted select-none">
                  Other
                </div>
                <div class="space-y-0.5">
                  <KeyedSessionList
                    sessions={() => s.visibleSessions("loose", s.looseSessions())}
                    renderRow={renderRow}
                  />
                  {renderListToggle("loose", s.looseSessions().length)}
                </div>
              </div>
            </Show>
          </div>
      </Show>
      </Show>
    </div>
  {/* Mobile project actions FloatMenu */}
  <Show when={projectMenu()} keyed>
    {(menu) => {
      const proj = () => resolveMenuProject(menu);
      return (
        <FloatMenu
          anchor={() => (menu.anchor.isConnected ? menu.anchor : undefined)}
          open={true}
          placement="bottom-end"
          width="13rem"
          aria-label="Project actions"
          onClose={closeProjectMenu}
        >
          <div class="px-2.5 py-1.5 mb-0.5 border-b border-border-subtle text-2xs font-medium text-fg-muted truncate select-none">
            {proj().name}
          </div>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              const target = proj();
              closeProjectMenu();
              s.startNewConversation(target.id);
              ui.closeSidebarOnMobile();
            }}
            class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
          >
            <Iconify icon="iconoven:plus" size={13} class="text-fg-muted shrink-0" />
            <span>New conversation</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              const target = proj();
              closeProjectMenu();
              void copyWithToast(target.path);
            }}
            class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
          >
            <Iconify icon="iconoven:copy" size={13} class="text-fg-muted shrink-0" />
            <span>Copy project path</span>
          </button>
          <Show when={!proj().protected}>
            <div role="separator" class="my-1 border-t border-border-subtle" />
            <button
              type="button"
              role="menuitem"
              onClick={(e) => {
                const target = proj();
                closeProjectMenu();
                s.deleteProject(target.id, e);
              }}
              class="ui-menu-item ui-menu-item-danger rounded-lg px-2.5 py-1.5 text-xs hover:bg-danger-subtle"
            >
              <Iconify icon="iconoven:trash" size={13} class="shrink-0" />
              <span>Delete project</span>
            </button>
          </Show>
        </FloatMenu>
      );
    }}
  </Show>
  {/* Session long-press / right-click context menu */}
  <Show when={sessionMenu()} keyed>
    {(menu) => {
      const target = () => resolveMenuSession(menu);
      return (
        <FloatMenu
          anchor={() => (menu.anchor.isConnected ? menu.anchor : undefined)}
          containAnchor={false}
          open={true}
          placement="bottom-start"
          width="13.5rem"
          aria-label="Conversation actions"
          onClose={closeSessionMenu}
        >
          <div
            data-session-menu-header
            class="px-2.5 py-1.5 mb-0.5 border-b border-border-subtle text-2xs font-medium text-fg-muted truncate select-none"
          >
            {target().title}
          </div>
          <button
            type="button"
            role="menuitem"
            onClick={(e) => {
              const sess = target();
              closeSessionMenu();
              s.togglePin(sess.id, e);
            }}
            class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
          >
            <Iconify
              icon={target().pinned ? "iconoven:pin-off" : "iconoven:pin"}
              size={13}
              class="text-fg-muted shrink-0"
            />
            <span>{target().pinned ? "Unpin conversation" : "Pin conversation"}</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              const sess = target();
              closeSessionMenu();
              s.setRenameText(sess.title);
              s.setRenamingId(sess.id);
            }}
            class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
          >
            <Iconify icon="iconoven:pencil" size={13} class="text-fg-muted shrink-0" />
            <span>Rename</span>
          </button>
          <button
            type="button"
            role="menuitem"
            onClick={() => {
              const sess = target();
              closeSessionMenu();
              if (!s.selectionMode()) s.setSelectionMode?.(true);
              s.toggleSessionSelect(sess.id);
            }}
            class="ui-menu-item rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
          >
            <Iconify icon="iconoven:checkbox" size={13} class="text-fg-muted shrink-0" />
            <span>Select</span>
          </button>
          <div role="separator" class="my-1 border-t border-border-subtle" />
          <button
            type="button"
            role="menuitem"
            onClick={(e) => {
              const sess = target();
              closeSessionMenu();
              void s.deleteSession(sess.id, e);
            }}
            class="ui-menu-item ui-menu-item-danger rounded-lg px-2.5 py-1.5 text-xs hover:bg-danger-subtle"
          >
            <Iconify icon="iconoven:trash" size={13} class="shrink-0" />
            <span>Delete</span>
          </button>
        </FloatMenu>
      );
    }}
  </Show>
  {/* Batch bar (selection mode) */}
  <Show when={s.selectionMode()}>
    <div class="px-2.5 py-2 border-t border-border bg-surface">
      <div class="flex items-center justify-between gap-2">
        <span class="text-2xs text-fg-muted truncate tabular-nums">
          {s.selectedSessions().size > 0
            ? `${s.selectedSessions().size} selected`
            : "None selected"}
        </span>
        <div class="flex items-center gap-1.5 shrink-0">
          <button
            type="button"
            onClick={s.pinSelected}
            disabled={s.selectedSessions().size === 0}
            class={`px-2 py-1 rounded-lg text-2xs font-medium border border-border transition-colors ${
              s.selectedSessions().size > 0
                ? "bg-surface-subtle text-fg-secondary hover:text-fg hover:bg-surface-muted cursor-pointer"
                : "opacity-50 cursor-not-allowed bg-surface-subtle text-fg-muted"
            }`}
          >
            Pin / unpin
          </button>
          <button
            type="button"
            onClick={s.deleteSelected}
            disabled={s.selectedSessions().size === 0}
            class={`px-2 py-1 rounded-lg text-2xs font-medium border transition-colors ${
              s.selectedSessions().size > 0
                ? "bg-danger-subtle border-danger/35 text-danger hover:opacity-90 cursor-pointer"
                : "opacity-50 cursor-not-allowed bg-surface-subtle border-border text-fg-muted"
            }`}
          >
            Delete
          </button>
        </div>
      </div>
    </div>
  </Show>

  <div class="px-2.5 py-2 border-t border-border space-y-0.5 bg-surface-subtle shrink-0">
    {/* Host update: primary concentric rounded-lg button above host selector */}
    <Show when={(() => { const i = ui.daemonUpdate.info(); return !!i && !!i.available && i.available !== i.current; })()}>{(() => {
      const i = ui.daemonUpdate.info()!;
      const busy = ui.daemonUpdate.applying() || hosts.activeHost()?.status === "updating";
      return (
        <div class="pb-1.5">
          <button
            type="button"
            ref={press}
            onClick={() => ui.daemonUpdate.apply()}
            disabled={busy}
            data-rc-tip={i.current ? `Update to ${i.available} (from ${i.current})` : `Update to ${i.available}`}
            class="ui-button ui-button-primary w-full rounded-lg h-7 min-h-7 py-0 px-3 text-xs gap-1.5"
          >
            <Iconify icon="iconoven:arrow-down-to-line" size={13} />
            <span>{busy ? "Updating…" : `Update to ${i.available}`}</span>
          </button>
        </div>
      );
    })()}</Show>
    <HostCard id="sidebar" />
    {/* () => … — openSettings takes an optional section id; passing it
        directly would feed the MouseEvent in as the section. */}
    <button
      type="button"
      ref={press}
      onClick={() => {
        m.openSettings?.();
      }}
      data-rc-tip="Host & agent settings"
      aria-label="Host & agent settings: Settings"
      class="rc-nav-row text-left text-fg-secondary hover:text-fg hover:bg-surface-muted/75 cursor-pointer"
    >
      <span aria-hidden="true" class="rc-nav-icon text-fg-muted">
        <Iconify icon="iconoven:settings" size={14} />
      </span>
      <span class="truncate">Settings</span>
    </button>
  </div>
</aside>
</>
  );
}
