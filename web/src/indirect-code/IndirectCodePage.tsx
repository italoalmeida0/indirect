import {
  createSignal,
  createEffect,
  createMemo,
  batch,
  untrack,
  onMount,
  onCleanup,
  For,
  Show,
  useContext,
  type JSX,
} from "solid-js";
import { Portal } from "solid-js/web";
import { useUI, useHost, useSession, HostCtx, ModalCtx, TranscriptCtx, SubagentsCtx, SwarmCtx } from "./ctx";
import { SidebarToggle } from "./components/SidebarToggle";
import { Icon as Iconify } from "../components/icon";
import { ConfirmButton } from "../ds/components/overlay";
import { press } from "../ds/motion/press";
import { FloatMenu } from "./components/FloatMenu";
import { IndirectBrand } from "./components/IndirectBrand";
import { HostCard } from "./components/HostCard";
import { NeuralMatrixLoader, UnreadDot } from "./components/LiveIndicators";
import { SwarmPane } from "./components/swarm/SwarmPane";
import { SwarmAntAvatar, type SwarmAntState } from "./components/swarm/SwarmAntAvatar";
import { elapsedLabel, normalizeEffort } from "./utils/format";
import {
  countLiveSwarmWorkersTotal,
  resolveActiveSubagents,
  resolveActiveSwarmWorkers,
} from "./utils/activeChildren";
import { subagentStatusMeta, workspaceBadgeMeta } from "./utils/subagentTools";
import { swarmMemberStatusMeta } from "./utils/swarmTools";
import { projectForDirectory } from "./paths";
import { createMobileFlag } from "./utils/mobileFlag";
import { useIndirectCodeDocumentScope } from "./utils/documentScope";
import { normalizeMidTurnSend } from "./utils/settingsValidation";
import { contextDisplay, type GatewayModel } from "./context";
import { api, currentSession } from "../api";
import { Onboarding } from "./components/Onboarding";
import { WorkspaceSidebar } from "./components/WorkspaceSidebar";
import { TranscriptView } from "./components/TranscriptView";
import { Composer } from "./components/Composer";
import { AppWorkspaceHeader } from "./components/apps/AppWorkspaceHeader";
import { AppInspectorDrawer, ClearAppConversationDialog } from "./components/apps/AppInspectorDrawer";
import { EffortPickerBody } from "./components/EffortPickerBody";
import { ModelPickerBody } from "./components/ModelPickerBody";
import {
  NewProjectModal, ChoiceModal, ConfirmModal, PairModal,
} from "./modals/SimpleModals";
import {
  SecretVaultUnlockModal,
  type SecretVaultUnlockRequest,
} from "./components/SecretVaultUnlockModal";
import { extractSecretPlaceholderNames } from "./utils/secrets";
import { PreviewModal } from "./modals/PreviewModal";
import { ProjectFilesModal } from "./modals/ProjectFilesModal";
import { GlobalImageLightbox } from "./components/ImageLightbox";
import { createImageLightbox } from "./hooks/useImageLightbox";
import { noteWidgetData, invalidateWidgetSources, failWidgetFetch } from "./components/generative-ui/widget-source";
import { closeTopFullscreenWidget, hasFullscreenWidget } from "./components/generative-ui/fullscreen-state";
import { createBackNavigation } from "./hooks/useBackNavigation";
import { sharedBlobUrlCache } from "./utils/blobUrlCache";
import { SettingsModal } from "./modals/SettingsModal";
import { InstallPluginModal } from "./modals/InstallPluginModal";
import { EditMcpServerModal } from "./modals/EditMcpServerModal";
import { EditSkillModal } from "./modals/EditSkillModal";
import { StartGoalModal } from "./modals/StartGoalModal";
import {
  RemoteCodeProvider,
  type ComposerCtxValue, type HostCtxValue, type ModalCtxValue,
  type SessionCtxValue, type SubagentsCtxValue, type TranscriptCtxValue, type UICtxValue,
} from "./ctx";
import type { AppsRouteState, HarnessStarterSource, PluginScope, PluginsRouteState, SessionSummary, SubagentStatus } from "./types";
import { parseDaemonMessage, type DaemonMessage, type WireSessionOptions } from "./daemon-protocol";
import { createNotice } from "./hooks/useNotice";
import { createTurnNotify } from "./hooks/useTurnNotify";
import { createPushSubscription } from "./hooks/usePushSubscription";
import { createConvert } from "./hooks/useConvert";
import { createQueue } from "./hooks/useQueue";
import { createBackground } from "./hooks/useBackground";
import { createSubagents } from "./hooks/useSubagents";
import { createChildInspector } from "./hooks/useChildInspector";
import { createSwarm } from "./hooks/useSwarm";
import { createGoal } from "./hooks/useGoal";
import { createDaemonUpdate } from "./hooks/useDaemonUpdate";
import { createModals } from "./hooks/useModals";
import { createRelay } from "./hooks/useRelay";
import { createMirror } from "./hooks/useMirror";
import { resolveDefaultAccess } from "./utils/settingsValidation";
import { createTranscript } from "./hooks/useTranscript";
import { createSessionOptions } from "./hooks/useSessionOptions";
import { createReview } from "./hooks/useReview";
import { createProjectFiles } from "./hooks/useProjectFiles";
import { createTurnChanges } from "./hooks/useTurnChanges";
import { createComposer } from "./hooks/useComposer";
import { createProjects } from "./hooks/useProjects";
import { createWorkspace } from "./hooks/useWorkspace";
import { createHosts } from "./hooks/useHosts";
import { createSettings } from "./hooks/useSettings";
import { createPlugins } from "./hooks/usePlugins";
import { createApps } from "./hooks/useApps";
import { createSessionAttention, type LiveSessionAttentionOverlay } from "./hooks/useSessionAttention";
import { createActivePresence } from "./utils/activePresence";
import { isAppBuilderSession, isChildSessionKind, isHarnessAssistantSession, normalizeAttentionKind, normalizeSession, type SessionKind } from "./store/sessions";
import { allBaseSkillNames, baseMode, effectiveBaseSkills } from "./utils/modeSkills";
import { createVoiceController } from "./voice/useVoice";
import { VoiceProvider } from "./voice/VoiceContext";

function createNarrowViewportFlag(): () => boolean {
  const read = () =>
    typeof window !== "undefined" && typeof window.matchMedia === "function"
      ? Boolean(window.matchMedia("(max-width: 767.98px)")?.matches)
      : false;
  const [narrow, setNarrow] = createSignal(read());
  onMount(() => {
    if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
    const mql = window.matchMedia("(max-width: 767.98px)");
    if (!mql) return;
    setNarrow(Boolean(mql.matches));
    const onChange = () => setNarrow(Boolean(mql.matches));
    if (typeof mql.addEventListener === "function") {
      mql.addEventListener("change", onChange);
      onCleanup(() => mql.removeEventListener("change", onChange));
    }
  });
  return narrow;
}

function HeaderSubagentStatusGlyph(props: { status: SubagentStatus; size?: number }) {
  const meta = () => subagentStatusMeta(props.status);
  return (
    <Show
      when={props.status === "running"}
      fallback={<Iconify icon={meta().icon} size={props.size ?? 12} class={`shrink-0 ${meta().toneClass}`} />}
    >
      <NeuralMatrixLoader size={props.size ? props.size - 1 : 11} class="text-accent shrink-0" />
    </Show>
  );
}

/** The workspace header becomes the native titlebar when WCO is enabled. */
function WorkspaceHeader() {
  const ui = useUI();
  const session = useSession();
  const host = useContext(HostCtx);
  const modal = useContext(ModalCtx);
  const transcript = useContext(TranscriptCtx);
  const subagents = useContext(SubagentsCtx);
  const swarm = useContext(SwarmCtx);
  const [subMenuOpen, setSubMenuOpen] = createSignal(false);
  let subPillRef: HTMLButtonElement | undefined;

  const isHistory = () => Boolean(ui.historyView?.());
  const isPlugins = () => Boolean(ui.pluginsView?.());
  const isApps = () => Boolean(ui.appsView?.());
  const isChild = () =>
    !isHistory() && !isPlugins() && !isApps() && !session.draftMode() && Boolean(session.isChildView?.());
  const rootId = () => session.rootSessionId?.() || session.activeSessionId();
  const pluginsTab = () => ui.pluginsRoute?.().tab ?? "plugins";
  const pluginsTitle = () =>
    pluginsTab() === "mcps"
      ? "MCP"
      : pluginsTab() === "skills"
        ? "Skills"
        : pluginsTab() === "secrets"
          ? "Secrets"
          : "Plugins";
  const pluginsHeaderIcon = () =>
    pluginsTab() === "mcps"
      ? "iconoven:plug"
      : pluginsTab() === "skills"
        ? "iconoven:sparkles"
        : pluginsTab() === "secrets"
          ? "iconoven:key"
          : "iconoven:puzzle";
  const title = () => isHistory() ? "Conversation history"
    : isPlugins() ? pluginsTitle()
    : isApps() ? "Apps"
    : session.draftMode()
      ? (session.isHarnessAssistant?.() ? "Harness Assistant" : "New conversation")
      : session.activeSession()?.title || "Conversation";
  const project = () => (!isHistory() && !isPlugins() && !isApps() ? session.currentProject?.() : null);
  const running = () => !isHistory() && !isPlugins() && !isApps() && !session.draftMode() && transcript?.sessionStatus?.() === "running";

  createEffect(() => {
    void session.activeSessionId();
    void isHistory();
    void isPlugins();
    void isApps();
    setSubMenuOpen(false);
  });

  const activeSubs = () =>
    !isHistory() && !isPlugins() && !isApps() && !session.draftMode() && subagents
      ? subagents.activeSubagents()
      : [];
  const subRunningCount = () => {
    if (isHistory() || isPlugins() || isApps() || session.draftMode()) return 0;
    return resolveActiveSubagents(
      rootId(),
      session.parentSession?.() ?? session.activeSession(),
      subagents,
    );
  };
  const subNeedsYou = () => (subagents ? subagents.needsYouCount() : 0);

  const activeSwarm = () =>
    !isHistory() && !isPlugins() && !isApps() && !session.draftMode() && swarm
      ? swarm.activeSwarm()
      : null;
  const sessionSwarmSummary = () =>
    !isHistory() && !isPlugins() && !isApps() && !session.draftMode()
      ? (session.parentSession?.()?.swarmSummary ?? session.activeSession()?.swarmSummary)
      : undefined;
  const hasSwarm = () =>
    Boolean(activeSwarm() || (sessionSwarmSummary() && (sessionSwarmSummary()!.active || sessionSwarmSummary()!.total > 0)));
  const swarmWorking = () => {
    if (isHistory() || isPlugins() || isApps() || session.draftMode()) return 0;
    return resolveActiveSwarmWorkers(
      session.parentSession?.() ?? session.activeSession(),
      activeSwarm(),
    );
  };
  const swarmTotal = () => {
    const sw = activeSwarm();
    return sw ? (swarm?.totalMemberCount() ?? countLiveSwarmWorkersTotal(sw)) : (sessionSwarmSummary()?.total ?? 0);
  };
  const headerRunning = () =>
    running() || (!isChild() && (swarmWorking() > 0 || subRunningCount() > 0));
  const swarmStalled = () =>
    Boolean(activeSwarm() ? swarm?.isStalled() : sessionSwarmSummary()?.stalled);
  const swarmNeedsYou = () => {
    const sw = activeSwarm();
    const sumNeeds = sessionSwarmSummary()?.needsYou ?? 0;
    if (!sw) return sumNeeds;
    const replyAskCount = sw.replyAsk ? 1 : 0;
    const quotaCount = sw.members.filter((m) => !m.killed && m.lastErrorKind === "quota").length;
    const memberIds = new Set(sw.members.map((m) => m.conversationId).filter(Boolean));
    const approvalCount = subagents
      ? subagents
          .pendingChildApprovals()
          .filter((p) => p.source === "swarm" || (p.sessionId ? memberIds.has(p.sessionId) : false)).length
      : 0;
    return Math.max(sumNeeds, replyAskCount + quotaCount + approvalCount);
  };

  const activeSwarmMember = createMemo(() => {
    if (!isChild() || !swarm) return null;
    const cid = session.activeSessionId();
    const sw = activeSwarm();
    if (!sw || !cid) return null;
    return sw.members.find((m) => m.conversationId === cid && m.role !== "coordinator") ?? null;
  });
  const isSwarmWorkerView = () =>
    isChild() && (session.activeSession()?.kind === "swarm_worker" || Boolean(activeSwarmMember()));
  const activeSubagentInfo = createMemo(() => {
    if (!isChild() || !subagents) return null;
    const cid = session.activeSessionId();
    return cid ? (subagents.subagentById(cid, rootId()) ?? null) : null;
  });
  const parentTitle = () => session.parentSession?.()?.title || "Conversation";
  const childTitle = () =>
    activeSwarmMember()?.name ||
    activeSubagentInfo()?.role ||
    session.activeSession()?.agentName ||
    session.activeSession()?.title ||
    "Subagent";
  const childRoleLabel = () => {
    if (isSwarmWorkerView()) {
      return activeSwarmMember()?.role === "monitor" ? "Monitor" : "Swarm worker";
    }
    return activeSubagentInfo()?.agent || session.activeSession()?.agentRole || "general";
  };
  const childWorkspaceMode = () =>
    activeSwarmMember()?.workspaceMode ??
    activeSubagentInfo()?.workspaceMode ??
    session.activeSession()?.workspaceMode;
  const childWorkspacePath = () =>
    activeSwarmMember()?.workspacePath ??
    activeSubagentInfo()?.workspacePath ??
    session.activeSession()?.cwd;
  const childWsMeta = createMemo(() => workspaceBadgeMeta(childWorkspaceMode()));
  const childKilled = () =>
    Boolean(
      session.activeSession()?.swarmKilled ||
        session.activeSession()?.subagentKilled ||
        (isSwarmWorkerView() && activeSwarmMember()?.killed) ||
        (!isSwarmWorkerView() && activeSubagentInfo()?.killed),
    );
  const childSubRunning = () => {
    if (!isChild() || isSwarmWorkerView()) return false;
    const sub = activeSubagentInfo();
    if (sub) return sub.status === "running" || sub.status === "waiting";
    return running();
  };
  const canKillSubagent = () =>
    isChild() &&
    !isSwarmWorkerView() &&
    !childKilled() &&
    Boolean(subagents && session.activeSessionId()) &&
    (childSubRunning() || childWorkspaceMode() === "share" || childWorkspaceMode() === "branch");
  const canKillSwarmWorker = () =>
    isSwarmWorkerView() &&
    Boolean(
      swarm &&
        activeSwarmMember() &&
        activeSwarmMember()!.role === "worker" &&
        !activeSwarmMember()!.killed &&
        !session.activeSession()?.swarmKilled,
    );
  const childSwarmAntState = (): SwarmAntState => {
    if (childKilled()) return "killed";
    const member = activeSwarmMember();
    if (member) {
      if (member.lastError) return "error";
      return swarmMemberStatusMeta(member).effectiveState;
    }
    return running() ? "working" : "waiting";
  };
  const headerSwarmAntState = (): SwarmAntState => {
    if (swarmStalled() || swarmNeedsYou() > 0) return "error";
    if (swarmWorking() > 0) return "working";
    const sw = activeSwarm();
    if (sw) return sw.phase === "closed" ? "idle" : "waiting";
    return sessionSwarmSummary()?.active ? "waiting" : "idle";
  };
  const showSubagentsPill = () => activeSubs().length > 0 && !isSwarmWorkerView();

  const toggleSwarmPane = () => {
    if (!swarm) return;
    const targetRoot = rootId();
    if (!swarm.activeSwarm() && targetRoot) {
      swarm.fetchSwarm(targetRoot);
    }
    swarm.togglePane();
  };

  const formatSubElapsed = (item: { status: SubagentStatus; startedAt: number; updatedAt: number; finishedAt?: number }) => {
    if (!item.startedAt) return "";
    if (item.status === "running" || item.status === "waiting") {
      const now = subagents ? subagents.clock() : Date.now();
      return elapsedLabel(Math.max(0, now - item.startedAt));
    }
    const end = item.finishedAt || item.updatedAt;
    return end && end >= item.startedAt ? elapsedLabel(Math.max(0, end - item.startedAt)) : "";
  };

  return (
    <header class="rc-workspace-header rc-window-header shrink-0 border-b border-border bg-background">
      <div class="rc-window-content flex h-full min-w-0 items-center gap-1.5 min-[480px]:gap-2">
        <Show when={!ui.sidebarOpen()}><SidebarToggle /></Show>
        <div class="flex min-w-0 flex-1 items-center gap-1.5">
          <Show
            when={isChild()}
            fallback={
              <>
                <Show when={project()?.name}>
                  <button
                    type="button"
                    ref={press}
                    data-project-files-trigger
                    data-rc-tip={`Browse project files · ${project()!.path}`}
                    data-rc-tip-placement="bottom"
                    aria-label={`Browse ${project()!.name} files`}
                    onClick={() =>
                      modal?.openProjectFiles?.({
                        projectId: project()!.id,
                        sessionId: session.draftMode() ? undefined : session.activeSessionId() || undefined,
                        rootName: project()!.name,
                        rootPath: project()!.path,
                      })
                    }
                    class="inline-flex h-7 w-7 min-[480px]:h-auto min-[480px]:w-auto min-[480px]:max-w-28 sm:max-w-44 shrink-0 items-center justify-center min-[480px]:justify-start gap-1.5 rounded-md min-[480px]:px-1.5 min-[480px]:py-0.5 text-[12.5px] text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer select-none"
                  >
                    <Iconify icon="iconoven:folder" size={13} class="shrink-0" />
                    <span class="hidden min-[480px]:inline truncate">{project()!.name}</span>
                  </button>
                  <span class="hidden min-[480px]:inline text-xs text-fg-muted/50 select-none" aria-hidden="true">/</span>
                </Show>
                <Show when={isHistory()}>
                  <Iconify icon="iconoven:history" size={13} class="shrink-0 text-fg-muted" />
                </Show>
                <Show when={isPlugins() && ui.sidebarOpen()}>
                  <Iconify icon={pluginsHeaderIcon()} size={13} class="shrink-0 text-fg-muted" />
                </Show>
                <Show when={isApps() && ui.sidebarOpen()}>
                  <Iconify icon="iconoven:grid" size={13} class="shrink-0 text-fg-muted" />
                </Show>
                <Show when={!isHistory() && !isPlugins() && !isApps() && session.draftMode() && session.isHarnessAssistant?.()}>
                  <Iconify icon="iconoven:wrench" size={13} class="shrink-0 text-accent" />
                </Show>
                <span class={`min-w-0 truncate text-[12.5px] select-none ${session.draftMode() && !session.isHarnessAssistant?.() && !isHistory() && !isPlugins() && !isApps() ? "text-fg-muted" : "font-medium text-fg"}`}>
                  {title()}
                </span>
                <Show when={headerRunning()}>
                  <span class="hidden min-[480px]:inline-flex shrink-0 items-center gap-1.5 pl-1 text-2xs text-fg-muted select-none">
                    <span class="text-fg-muted/60" aria-hidden="true">·</span>
                    <span>Running</span>
                  </span>
                </Show>
              </>
            }
          >
            <button
              type="button"
              ref={press}
              data-child-back-to-parent
              data-rc-tip="Return to parent conversation"
              data-rc-tip-placement="bottom"
              aria-label={`Return to ${parentTitle()}`}
              onClick={() => session.returnToParentSession?.()}
              class="inline-flex h-7 w-7 sm:h-auto sm:w-auto sm:max-w-40 shrink-0 items-center justify-center sm:justify-start gap-1 rounded-md px-0 sm:px-1.5 sm:py-0.5 -ml-1 sm:-ml-1.5 text-[12.5px] text-fg-muted hover:text-fg hover:bg-surface-muted transition-colors cursor-pointer select-none"
            >
              <Iconify icon="iconoven:arrow-left" size={13} class="shrink-0" />
              <span class="hidden sm:inline truncate">{parentTitle()}</span>
            </button>
            <span class="hidden sm:inline text-xs text-fg-muted/50 select-none shrink-0" aria-hidden="true">/</span>
            <Show
              when={isSwarmWorkerView()}
              fallback={<Iconify icon="iconoven:git-fork" size={12} class="shrink-0 text-accent" />}
            >
              <SwarmAntAvatar
                name={childTitle()}
                isCoordinator={activeSwarmMember()?.role === "coordinator"}
                state={childSwarmAntState()}
                variant="inline"
                size="sm"
                showStatusDot
              />
            </Show>
            <span
              data-child-header-title
              class="min-w-0 truncate text-[12.5px] font-medium text-fg select-none"
            >
              {childTitle()}
            </span>
            <span
              data-child-header-role
              class="hidden sm:inline-flex items-center rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px text-2xs text-fg-secondary shrink-0 select-none"
            >
              {childRoleLabel()}
            </span>
            <Show when={childWsMeta()}>
              {(ws) => (
                <span
                  data-child-header-workspace={childWorkspaceMode()}
                  data-rc-tip={
                    childWorkspacePath()
                      ? `${ws().tipPrefix}: ${childWorkspacePath()}`
                      : ws().tipPrefix
                  }
                  data-rc-tip-placement="bottom"
                  class="hidden md:inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0 select-none"
                >
                  <Iconify icon={ws().icon} size={10} class="text-fg-muted shrink-0" />
                  <span>{ws().label}</span>
                </span>
              )}
            </Show>
            <Show when={childKilled()}>
              <span
                data-child-killed-badge
                class="inline-flex items-center rounded-inner border border-border bg-surface-muted px-1.5 py-px text-2xs font-medium text-fg-muted shrink-0 select-none"
              >
                Killed
              </span>
            </Show>
          </Show>
        </div>

        {/* Inline child Stop / Kill actions */}
        <Show when={isChild() && !isSwarmWorkerView() && (childSubRunning() || canKillSubagent())}>
          <div class="rc-child-header-actions flex items-center gap-1 min-w-0 max-w-full">
            <Show when={childSubRunning() && subagents && session.activeSessionId()}>
              <ConfirmButton
                label="Stop"
                question="Stop subagent?"
                confirmLabel="Stop"
                size="xs"
                disabled={host ? !host.wsOpen() : false}
                onConfirm={() => subagents!.cancelSubagent(session.activeSessionId())}
              />
            </Show>
            <Show when={canKillSubagent()}>
              <span class={childSubRunning() ? "hidden sm:inline-flex min-w-0" : "inline-flex min-w-0"}>
                <ConfirmButton
                  label="Kill"
                  question="Kill subagent?"
                  confirmLabel="Kill"
                  size="xs"
                  disabled={host ? !host.wsOpen() : false}
                  onConfirm={() => subagents!.cancelSubagent(session.activeSessionId(), { kill: true })}
                />
              </span>
            </Show>
          </div>
        </Show>

        <Show when={canKillSwarmWorker()}>
          <div class="rc-child-header-actions flex items-center gap-1 min-w-0 max-w-full">
            <ConfirmButton
              label="Kill"
              question={`Kill ${activeSwarmMember()!.name}?`}
              confirmLabel="Kill"
              size="xs"
              disabled={host ? !host.wsOpen() : false}
              onConfirm={() => swarm!.killMember(activeSwarmMember()!.name)}
            />
          </div>
        </Show>

        <Show when={hasSwarm()}>
          <button
            type="button"
            data-swarm-header-pill
            aria-expanded={swarm?.paneOpen() ?? false}
            aria-label={`Swarm (${swarmWorking()}/${swarmTotal()})`}
            data-rc-tip={
              swarmStalled()
                ? "Swarm stalled — click to inspect"
                : swarmNeedsYou() > 0
                  ? `Swarm needs your attention (${swarmNeedsYou()})`
                  : swarm?.paneOpen()
                    ? "Hide Swarm panel"
                    : "Open Swarm panel"
            }
            data-rc-tip-placement="bottom"
            onClick={toggleSwarmPane}
            class={`rc-header-swarm-pill inline-flex shrink-0 items-center gap-1 min-[480px]:gap-1.5 rounded-pill border px-1.5 min-[480px]:px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
              swarm?.paneOpen()
                ? "border-border-strong bg-surface-muted text-fg"
                : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
            }`}
          >
            <SwarmAntAvatar
              name="coordinator"
              isCoordinator
              state={headerSwarmAntState()}
              variant="inline"
              size="xs"
            />
            <span class="hidden sm:inline">Swarm</span>
            <span class="tabular-nums font-mono text-fg">
              {swarmWorking()}/{swarmTotal()}
            </span>
            <Show when={swarmStalled() || swarmNeedsYou() > 0}>
              <UnreadDot size="sm" tone="warning" />
            </Show>
          </button>
        </Show>

        <Show when={showSubagentsPill()}>
          <div class="shrink-0">
            <button
              type="button"
              ref={(el) => {
                subPillRef = el;
                press(el);
              }}
              data-subagents-header-pill
              data-menubtn
              aria-haspopup="menu"
              aria-expanded={subMenuOpen()}
              aria-label={
                subRunningCount() > 0
                  ? `Subagents (${subRunningCount()} running)`
                  : `Subagents (${activeSubs().length})`
              }
              data-rc-tip={
                subNeedsYou() > 0
                  ? `${subNeedsYou()} subagent permission ${subNeedsYou() === 1 ? "request" : "requests"} pending`
                  : "Switch between subagents"
              }
              data-rc-tip-placement="bottom"
              onClick={(e) => {
                e.stopPropagation();
                const next = !subMenuOpen();
                if (next) ui.closeMenus?.();
                setSubMenuOpen(next);
              }}
              class={`rc-header-agent-pill inline-flex shrink-0 items-center gap-1 min-[480px]:gap-1.5 rounded-pill border px-1.5 min-[480px]:px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
                subMenuOpen()
                  ? "border-border-strong bg-surface-muted text-fg"
                  : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
              }`}
            >
              <Iconify icon="iconoven:git-fork" size={12} class="text-accent shrink-0" />
              <span class="tabular-nums">
                {subRunningCount() > 0 ? subRunningCount() : activeSubs().length}
              </span>
              <span class="hidden sm:inline text-fg-muted font-normal">
                {subRunningCount() > 0 ? "running" : activeSubs().length === 1 ? "subagent" : "subagents"}
              </span>
              <Show when={subNeedsYou() > 0}>
                <UnreadDot size="sm" tone="warning" />
              </Show>
              <Iconify
                icon="iconoven:chevron-down"
                size={10}
                class={`text-fg-muted shrink-0 transition-transform duration-150 ${subMenuOpen() ? "rotate-180" : ""}`}
              />
            </button>
            <FloatMenu
              anchor={() => subPillRef}
              open={subMenuOpen()}
              onClose={() => setSubMenuOpen(false)}
              placement="bottom-end"
              width="min(19.5rem, calc(100vw - 1rem))"
              aria-label="Subagents"
            >
              <div data-subagents-switcher-menu class="space-y-0.5">
                <Show when={isChild()}>
                  <button
                    type="button"
                    role="menuitem"
                    data-subagent-switcher-parent
                    onClick={() => {
                      setSubMenuOpen(false);
                      session.returnToParentSession?.();
                    }}
                    class="ui-menu-item w-full rounded-lg px-2.5 py-1.5 text-xs text-fg hover:bg-surface-muted"
                  >
                    <Iconify icon="iconoven:arrow-left" size={12} class="text-fg-muted shrink-0" />
                    <span class="min-w-0 flex-1 truncate font-medium text-left">{parentTitle()}</span>
                    <span class="text-2xs text-fg-muted shrink-0">Parent</span>
                  </button>
                  <div role="separator" class="my-1 border-t border-border-subtle" />
                </Show>
                <div class="flex items-center justify-between px-2.5 py-1 text-2xs font-medium text-fg-muted select-none">
                  <span>Subagents</span>
                  <span class="font-mono tabular-nums">
                    {subRunningCount() > 0 ? `${subRunningCount()} running` : `${activeSubs().length}`}
                  </span>
                </div>
                <div class="max-h-72 overflow-y-auto overscroll-contain space-y-0.5">
                  <For each={activeSubs()}>
                    {(item) => {
                      const active = () => item.sessionId === session.activeSessionId();
                      const elapsed = () => formatSubElapsed(item);
                      return (
                        <button
                          type="button"
                          role="menuitem"
                          data-subagent-switcher-item={item.sessionId}
                          aria-current={active() ? "page" : undefined}
                          onClick={() => {
                            setSubMenuOpen(false);
                            session.openChildSession?.(item.sessionId);
                          }}
                          class={`ui-menu-item w-full rounded-lg px-2.5 py-1.5 text-xs transition-colors ${
                            active()
                              ? "bg-surface-muted font-medium text-fg"
                              : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                          }`}
                        >
                          <HeaderSubagentStatusGlyph status={item.status} size={12} />
                          <span class="min-w-0 flex-1 truncate text-left">{item.role}</span>
                          <span class="rounded-inner border border-border-subtle bg-surface-subtle px-1 py-px text-2xs text-fg-muted shrink-0">
                            {item.agent}
                          </span>
                          <Show when={elapsed()}>
                            <span class="font-mono text-2xs text-fg-muted tabular-nums shrink-0">
                              {elapsed()}
                            </span>
                          </Show>
                          <Show when={item.hasPendingApproval}>
                            <UnreadDot size="sm" tone="warning" label="Needs approval" />
                          </Show>
                          <Show when={active()}>
                            <Iconify icon="iconoven:check" size={12} class="text-accent shrink-0" />
                          </Show>
                        </button>
                      );
                    }}
                  </For>
                </div>
                <Show when={subRunningCount() > 1 && subagents}>
                  <div role="separator" class="my-1 border-t border-border-subtle" />
                  <div class="flex items-center justify-end px-2 py-1">
                    <ConfirmButton
                      label="Stop all"
                      question={`Stop ${subRunningCount()} running?`}
                      confirmLabel="Stop all"
                      size="xs"
                      disabled={host ? !host.wsOpen() : false}
                      onConfirm={() => {
                        setSubMenuOpen(false);
                        return subagents!.cancelAllSubagents();
                      }}
                    />
                  </div>
                </Show>
              </div>
            </FloatMenu>
          </div>
        </Show>

      </div>
    </header>
  );
}

/** Edge-to-edge background with native mobile safe-area padding. */
export function WorkspaceShell(props: { children: JSX.Element }) {
  useIndirectCodeDocumentScope();
  return (
    <div data-density="compact" class="rc-app-shell fixed inset-0 w-full h-dvh flex flex-col bg-background text-fg overflow-hidden font-sans select-none">
      {props.children}
    </div>
  );
}

const SIDEBAR_WIDTH_STORAGE_KEY = "ic:sidebarWidth";
const SIDEBAR_WIDTH_DEFAULT = 268;
const SIDEBAR_WIDTH_MIN = 220;
const SIDEBAR_WIDTH_MAX = 460;

function maxSidebarWidthForViewport(viewportWidth?: number): number {
  const vw =
    typeof viewportWidth === "number" && Number.isFinite(viewportWidth) && viewportWidth > 0
      ? viewportWidth
      : typeof window !== "undefined" && Number.isFinite(window.innerWidth) && window.innerWidth > 0
        ? window.innerWidth
        : 1440;
  return Math.max(SIDEBAR_WIDTH_MIN, Math.min(SIDEBAR_WIDTH_MAX, Math.floor(vw * 0.45)));
}

function clampSidebarWidth(width: number, viewportWidth?: number): number {
  if (!Number.isFinite(width)) return SIDEBAR_WIDTH_DEFAULT;
  return Math.round(
    Math.max(SIDEBAR_WIDTH_MIN, Math.min(maxSidebarWidthForViewport(viewportWidth), width)),
  );
}

function readPersistedSidebarWidth(): number {
  try {
    if (typeof localStorage === "undefined") return SIDEBAR_WIDTH_DEFAULT;
    const raw = localStorage.getItem(SIDEBAR_WIDTH_STORAGE_KEY);
    if (!raw) return SIDEBAR_WIDTH_DEFAULT;
    const parsed = Number(raw);
    if (!Number.isFinite(parsed)) return SIDEBAR_WIDTH_DEFAULT;
    return Math.round(Math.max(SIDEBAR_WIDTH_MIN, Math.min(SIDEBAR_WIDTH_MAX, parsed)));
  } catch {
    return SIDEBAR_WIDTH_DEFAULT;
  }
}

function persistSidebarWidth(width: number): void {
  try {
    if (typeof localStorage !== "undefined") {
      localStorage.setItem(SIDEBAR_WIDTH_STORAGE_KEY, String(Math.round(width)));
    }
  } catch {}
}

/** One layout in browser and installed modes; WCO only changes header insets. */
export function WorkspaceLayout(props: { sidebar: JSX.Element; children: JSX.Element; rightPane?: JSX.Element; header?: JSX.Element }) {
  const ui = useUI();
  const narrowViewport = createNarrowViewportFlag();
  const overlaySidebar = () => ui.isMobile() || narrowViewport();
  const [preferredWidth, setPreferredWidth] = createSignal(readPersistedSidebarWidth());
  const [viewportWidth, setViewportWidth] = createSignal(
    typeof window !== "undefined" && Number.isFinite(window.innerWidth) ? window.innerWidth : 1440,
  );
  const [resizing, setResizing] = createSignal(false);

  const effectiveSidebarWidth = () => clampSidebarWidth(preferredWidth(), viewportWidth());
  const desktopSidebarOpen = () => ui.sidebarOpen() && !overlaySidebar();

  let stopDragListeners: (() => void) | null = null;
  const finishSidebarResize = (commitWidth?: number) => {
    stopDragListeners?.();
    stopDragListeners = null;
    setResizing(false);
    if (typeof document !== "undefined") {
      document.body.style.userSelect = "";
      document.body.style.cursor = "";
    }
    if (typeof commitWidth === "number" && Number.isFinite(commitWidth)) {
      persistSidebarWidth(commitWidth);
    }
  };

  onMount(() => {
    if (typeof window === "undefined") return;
    const onResize = () => {
      if (Number.isFinite(window.innerWidth) && window.innerWidth > 0) {
        setViewportWidth(window.innerWidth);
      }
    };
    window.addEventListener("resize", onResize);
    onCleanup(() => {
      window.removeEventListener("resize", onResize);
      finishSidebarResize();
    });
  });

  const startSidebarResize = (e: PointerEvent) => {
    if (e.button !== 0 || !desktopSidebarOpen() || typeof window === "undefined") return;
    e.preventDefault();
    e.stopPropagation();
    finishSidebarResize();

    const startX = e.clientX;
    const startW = effectiveSidebarWidth();
    let latestW = startW;

    setResizing(true);
    if (typeof document !== "undefined") {
      document.body.style.userSelect = "none";
      document.body.style.cursor = "col-resize";
    }

    const onMove = (ev: PointerEvent) => {
      latestW = clampSidebarWidth(startW + (ev.clientX - startX), viewportWidth());
      setPreferredWidth(latestW);
    };
    const onEnd = () => finishSidebarResize(latestW);

    window.addEventListener("pointermove", onMove);
    window.addEventListener("pointerup", onEnd);
    window.addEventListener("pointercancel", onEnd);
    stopDragListeners = () => {
      window.removeEventListener("pointermove", onMove);
      window.removeEventListener("pointerup", onEnd);
      window.removeEventListener("pointercancel", onEnd);
    };
  };

  const resetSidebarWidth = (e: MouseEvent) => {
    e.preventDefault();
    e.stopPropagation();
    const clamped = clampSidebarWidth(SIDEBAR_WIDTH_DEFAULT, viewportWidth());
    setPreferredWidth(clamped);
    persistSidebarWidth(clamped);
  };

  const onResizeHandleKeyDown = (e: KeyboardEvent) => {
    if (!desktopSidebarOpen()) return;
    const step = e.shiftKey ? 32 : 16;
    if (e.key === "ArrowLeft") {
      e.preventDefault();
      const next = clampSidebarWidth(effectiveSidebarWidth() - step, viewportWidth());
      setPreferredWidth(next);
      persistSidebarWidth(next);
    } else if (e.key === "ArrowRight") {
      e.preventDefault();
      const next = clampSidebarWidth(effectiveSidebarWidth() + step, viewportWidth());
      setPreferredWidth(next);
      persistSidebarWidth(next);
    } else if (e.key === "Home") {
      e.preventDefault();
      const next = clampSidebarWidth(SIDEBAR_WIDTH_DEFAULT, viewportWidth());
      setPreferredWidth(next);
      persistSidebarWidth(next);
    }
  };

  const sidebarWidthCss = () => (desktopSidebarOpen() ? `${effectiveSidebarWidth()}px` : "0px");

  return (
    <div
      class="rc-wco-layout flex-1 flex min-h-0 overflow-hidden relative"
      data-sidebar-resizing={resizing() ? "true" : undefined}
      style={{
        "--rc-sidebar-w": sidebarWidthCss(),
        "--rc-sidebar-width": sidebarWidthCss(),
      }}
    >
      {props.sidebar}
      <Show when={desktopSidebarOpen()}>
        <div
          role="separator"
          aria-orientation="vertical"
          aria-label="Resize sidebar"
          aria-valuemin={SIDEBAR_WIDTH_MIN}
          aria-valuemax={maxSidebarWidthForViewport(viewportWidth())}
          aria-valuenow={effectiveSidebarWidth()}
          tabIndex={0}
          data-sidebar-resize-handle
          data-resizing={resizing() ? "true" : undefined}
          onPointerDown={startSidebarResize}
          onDblClick={resetSidebarWidth}
          onKeyDown={onResizeHandleKeyDown}
          class="rc-sidebar-resize-handle"
        />
      </Show>
      <main
        inert={(overlaySidebar() && ui.sidebarOpen()) || undefined}
        class="rc-wco-main flex-1 flex flex-col min-w-0 min-h-0 bg-background relative"
      >
        {props.header ?? <WorkspaceHeader />}
        <div class="flex-1 flex min-h-0 min-w-0 relative">
          <div class="flex-1 flex flex-col min-w-0 min-h-0 relative">
            {props.children}
          </div>
          {props.rightPane}
        </div>
      </main>
    </div>
  );
}

/** Full-screen OS-style update screen (same look as Onboarding): while a
 * host reports status updating (the relay says so — the naive updater owns
 * the host), take over the whole page with the big Indirect brand and a
 * progress line. Updating is per-host: the overlay follows the host that
 * is really updating, and host switching keeps working through the same
 * host card + menu as the sidebar (WorkspaceSidebar, bottom card):
 * select / refresh / connect / remove.
 * PairModal/ConfirmModal/SettingsModal keep rendering above (z-50 modal
 * layer > overlay z-40), so pairing + remove-confirm never hide behind.
 *
 * Exported for the overlay fixture test (same component, real browser).
 */
export function UpdateFreezeOverlay() {
  const ui = useUI();
  const hosts = useHost();
  // Overlay is per-ACTIVE-host: visible only while the host you are ON
  // reports status updating (the relay is the source of truth — the naive
  // updater owns the host until --update-end promotes). Switching to a
  // non-updating host hides the overlay so you can keep working there;
  // switching back re-shows it. (Scanning all hosts here would pin the
  // overlay on screen forever — the exact bug where switching hosts never
  // dismissed it.)
  const updatingHostId = () => {
    const aid = hosts.activeHostId();
    if (!aid) return "";
    if (hosts.hosts().find((h) => h.id === aid)?.status === "updating") return aid;
    return "";
  };
  const updating = () => updatingHostId() !== "";
  const updatingHost = () => hosts.hosts().find((h) => h.id === updatingHostId());
  const hostName = () => updatingHost()?.name || updatingHost()?.hostname || "this host";
  const upd = () => {
    const hid = updatingHostId();
    return hid ? ui.daemonUpdate.stateFor(hid) : null;
  };
  const versionTransition = () => {
    const info = upd();
    if (!info) return "";
    if (info.current && info.target && info.current !== info.target) {
      return `${info.current} → ${info.target}`;
    }
    return info.target || "";
  };
  return (
    <Show when={updating()}>
      <Portal>
        <div
          data-density="compact"
          class="rc-update-screen fixed inset-0 z-[45] flex flex-col items-center overflow-y-auto bg-background p-4 text-center sm:p-6"
        >
          <div class="mx-auto my-auto w-full max-w-xl space-y-6 py-8">
            <div>
              <IndirectBrand />
              <h2 class="mt-5 text-lg font-medium text-fg">
                Updating {hostName()}
              </h2>
              <p class="mx-auto mt-2 max-w-sm text-[13px] leading-relaxed text-fg-secondary">
                Your conversations and files are safe. This workspace will reconnect automatically.
              </p>
            </div>
            <div class="mx-auto max-w-sm space-y-3 rounded-panel border border-border bg-surface p-4 text-left">
              <div class="flex items-center justify-between gap-3 text-xs">
                <div class="flex items-center gap-2.5 min-w-0">
                  <span aria-hidden="true" class="ui-spinner w-3.5 h-3.5 text-fg-secondary shrink-0" />
                  <span class="font-medium text-fg truncate">Installing update</span>
                </div>
                <Show when={versionTransition()}>
                  <span class="font-mono text-2xs text-fg-muted tabular-nums shrink-0">
                    {versionTransition()}
                  </span>
                </Show>
              </div>
              <div class="h-1 overflow-hidden rounded-full bg-surface-muted">
                <div class="h-full w-1/3 animate-[rc-update-slide_1.2s_ease-in-out_infinite_alternate] rounded-full bg-fg" />
              </div>
            </div>
            {/* Shared HostCard (same component as the sidebar):
                per-instance anchor ref + opener gating, so the menu can
                never jump to the hidden card. */}
            <div class="mx-auto w-full max-w-sm space-y-1.5 text-left">
              <Show when={hosts.hosts().length > 1}>
                <p class="px-1 text-2xs text-fg-muted">Switch to another host</p>
              </Show>
              <div class="rounded-panel border border-border bg-surface p-1.5">
                <HostCard id="overlay" />
              </div>
            </div>
          </div>
        </div>
      </Portal>
    </Show>
  );
}

export default function IndirectCodePage() {
  // --- Domains (each hook owns its state; the page orchestrates) ---
  const notice = createNotice();
  const modals = createModals({ toast: notice.toast });
  // Created early: only needs `send`, wired to the relay below.
  let relaySend: (payload: any) => void = () => {};
  const convert = createConvert({ send: (payload) => relaySend(payload) });

  const [draftMode, setDraftMode] = createSignal(true);
  const [draftKind, setDraftKind] = createSignal<"normal" | "harness_assistant">("normal");
  const [draftHarnessSource, setDraftHarnessSource] = createSignal<HarnessStarterSource>("settings");
  const [creatingSession, setCreatingSession] = createSignal(false);
  let creationRequestId = "";
  let pendingCreateKind: "normal" | "harness_assistant" = "normal";
  let pendingHarnessSource: HarnessStarterSource = "settings";
  const [activeSessionId, setActiveSessionId] = createSignal<string>("");
  const [activeChildSession, setActiveChildSession] = createSignal<SessionSummary | null>(null);
  const [activeChildParentId, setActiveChildParentId] = createSignal<string>("");
  const [liveCreatedSession, setLiveCreatedSession] = createSignal<SessionSummary | null>(null);
  const [harnessStarterState, setHarnessStarterState] = createSignal<{
    sessionId: string;
    source: HarnessStarterSource;
  } | null>(null);
  let subscribedChildSid = "";
  let restoredHostId = "";
  let restoringSessionId = "";
  let restoreTimeout: ReturnType<typeof setTimeout> | undefined;
  const [hostSyncSettled, setHostSyncSettled] = createSignal("");
  onCleanup(() => {
    clearTimeout(restoreTimeout);
    restoreTimeout = undefined;
  });

  const hosts = createHosts({
    toast: notice.toast,
    showConfirm: modals.showConfirm,
    onHostRemoved: (id) => { void mirror.dataLayer.disposeHost(id); daemonUpdate.forgetHost(id); },
    reconnect: (id) => { relay.resetBackoff(); relay.connect(id); },
  });

  let causalClock = 0;
  const confirmedPullClocks: { sessions: number; config: number } = { sessions: 0, config: 0 };
  const inFlightPullClocks = new Map<
    number,
    { hostId: string; collection: "sessions" | "config"; clockAtSend: number }
  >();
  const syncedOnlineHosts = new Set<string>();

  const localRequestIds = new Set<string>();
  function rememberLocalRequestId(payload: unknown) {
    if (!payload || typeof payload !== "object") return;
    const rid = (payload as { requestId?: unknown }).requestId;
    if (typeof rid !== "string" || !rid) return;
    localRequestIds.add(rid);
    while (localRequestIds.size > 256) {
      const oldest = localRequestIds.values().next().value;
      if (oldest === undefined) break;
      localRequestIds.delete(oldest);
    }
  }

  const relay = createRelay({
    getHostId: () => hosts.activeHostId(),
    onMessage: (data) => {
      const msg = parseDaemonMessage(data);
      if (!msg) {
        console.warn("[rc] ignoring malformed relay message");
        return;
      }
      batch(() => handleIncomingMessage(msg));
    },
    onOpen: (hostId) => {
      void loadGatewayModels();
      // Fresh state for THIS host on every (re)connect: the daemon
      // re-checks + broadcasts on reconnect, and announceUpdateDone()
      // reports a just-promoted version even if WS was down at boot.
      // Without this, F5 during an update shows a stale idle card.
      daemonUpdate.checkNow(hostId);
      syncedOnlineHosts.add(hostId);
      mirror.dataLayer.storeFor(hostId).syncAll().then(() => {
        if (hosts.activeHostId() === hostId && isHostOnline()) setHostSyncSettled(hostId);
        const hid = hosts.activeHostId();
        if (hid === hostId && restoredHostId !== hid) {
          let saved: string | null = null;
          try { saved = localStorage.getItem(`llmgw-rc-session:${hid}`); } catch {}
          if (saved && saved !== "new") {
            const fresh = mirror.sessions();
            clearTimeout(restoreTimeout);
            restoreTimeout = undefined;
            const matchedSaved = fresh.find((s) => s.id === saved);
            const savedIsApp =
              isAppBuilderSession(matchedSaved) ||
              apps.apps().some((a) => a.sessionId === saved);
            if (savedIsApp) {
              restoredHostId = hid;
              restoringSessionId = "";
              startNewConversation(undefined, { preserveView: true });
            } else if (matchedSaved) {
              restoredHostId = hid;
              restoringSessionId = "";
              selectSession(saved, undefined, { preserveView: true });
            } else if (isHostOnline() && relay.wsOpen()) {
              // Saved session may be outside the initial mirror page; probe the
              // daemon directly instead of wiping localStorage. If deleted, the
              // daemon's "Session not found" reply falls back cleanly without a toast.
              restoredHostId = hid;
              restoringSessionId = saved;
              selectSession(saved, undefined, { preserveView: true });
            } else {
              // Host is offline or host list has not loaded yet: leave
              // restoredHostId unset so online sync / reconnect can restore it.
              startNewConversation(undefined, { preserveView: true, preserveSavedSession: true });
            }
          }
        }
      }).catch((e) => console.warn("[rc-sync] syncAll:", e));
      for (const h of hosts.hosts()) {
        if (h.id && h.id !== hostId && h.status === "online") {
          syncedOnlineHosts.add(h.id);
          mirror.dataLayer.storeFor(h.id).syncAll().catch((e) => console.warn("[rc-sync] syncAll:", e));
        }
      }
      if (activeSessionId()) {
        if (isChildView()) ensureChildSubscribed(activeSessionId(), true);
        transcript.fetchSession(activeSessionId());
        childInspector.resubscribe();
        turnChanges.requestBalloons();
        const rSid = rootSessionId();
        if (rSid) swarm.fetchSwarm(rSid);
      }
    },
    onClose: () => {
      subscribedChildSid = "";
      localRequestIds.clear();
      setHostSyncSettled("");
      inFlightPullClocks.clear();
      syncedOnlineHosts.clear();
      options.resetPendingChoice();
      transcript.clearForkRequest();
      transcript.setForking(false);
      pendingDiscardReloadSid = null;
      pendingCreateKind = "normal";
      setCreatingSession(false);
      projects.setFolderLoading(false);
      projects.setCreatingProject(false);
      projectFiles.onProjectFilesDisconnected();
      review.failPreview(undefined, "Host disconnected. Reconnect to view this file.");
      failWidgetFetch(undefined, "offline");
      plugins.onDisconnected();
      apps.onDisconnected();
      dismissSecretUnlockLocal();
      goal.onDisconnected();
      mirror.dataLayer.disconnect();
      transcript.stopThinkingTimer();
      composer.cancelUploads();
      transcript.editAttachments.cancelUploads();
    },
    ensureAuth: () => hosts.loadHosts(),
    isActiveHost: (hostId) => hosts.activeHostId() === hostId,
  });
  const rawRelaySend = relay.send;
  relay.send = (payload) => {
    rememberLocalRequestId(payload);
    rawRelaySend(payload);
  };
  const wsOpen = () => relay.wsOpen();
  relaySend = (payload) => relay.send(payload);
  const isHostOnline = () => hosts.activeHost()?.status === "online";

  const mirror = createMirror({
    send: (payload) => {
      if (
        payload.type === "pull" &&
        typeof (payload as any).id === "number" &&
        (payload.collection === "sessions" || payload.collection === "config")
      ) {
        inFlightPullClocks.set((payload as any).id, {
          hostId: String((payload as any).hostId || hosts.activeHostId() || ""),
          collection: payload.collection,
          clockAtSend: causalClock,
        });
      }
      relay.send(payload);
    },
    isOpen: () => relay.wsOpen(),
    getHostId: () => hosts.activeHostId(),
  });

  const activeSession = createMemo<SessionSummary | null>(() => {
    const sid = activeSessionId();
    if (!sid) return null;
    return (
      mirror.sessions().find((s) => s.id === sid) ??
      (activeChildSession()?.id === sid ? activeChildSession() : null) ??
      (liveCreatedSession()?.id === sid ? liveCreatedSession() : null)
    );
  });

  const rootSessionId = createMemo<string>(() => {
    const s = activeSession();
    return s?.rootSessionId || s?.parentSessionId || activeChildParentId() || activeSessionId();
  });

  const parentSession = createMemo<SessionSummary | null>(() => {
    const rootId = rootSessionId();
    const curId = activeSessionId();
    if (!rootId || rootId === curId) return null;
    return mirror.sessions().find((s) => s.id === rootId) ?? null;
  });

  const [verboseChat, setVerboseChat] = createSignal(
    (() => {
      try {
        return localStorage.getItem("llmgw-rc-verbose") !== "0";
      } catch {
        return true;
      }
    })(),
  );
  const [hideToolMessages, setHideToolMessages] = createSignal(
    (() => {
      try {
        return localStorage.getItem("llmgw-rc-hide-tool-messages") !== "0";
      } catch {
        return true;
      }
    })(),
  );

  const [secretUnlockRequest, setSecretUnlockRequest] = createSignal<SecretVaultUnlockRequest | null>(null);
  let secretUnlockResolver: ((unlocked: boolean) => void) | null = null;
  let pendingSecretRetry: { hostId: string; sessionId: string; run: () => void } | null = null;

  function registerSecretRetry(hostId: string, sessionId: string, run: () => void) {
    pendingSecretRetry = { hostId, sessionId, run };
  }

  function dismissSecretUnlockLocal() {
    const resolve = secretUnlockResolver;
    secretUnlockResolver = null;
    pendingSecretRetry = null;
    setSecretUnlockRequest(null);
    if (resolve) resolve(false);
  }

  function handleSecretUnlockSucceeded() {
    const resolve = secretUnlockResolver;
    secretUnlockResolver = null;
    const retry = pendingSecretRetry;
    pendingSecretRetry = null;
    setSecretUnlockRequest(null);
    if (resolve) resolve(true);
    if (
      retry &&
      retry.hostId === untrack(() => hosts.activeHostId()) &&
      retry.sessionId === untrack(() => activeSessionId())
    ) {
      queueMicrotask(() => retry.run());
    }
  }

  function handleSecretUnlockCancelled() {
    const req = untrack(secretUnlockRequest);
    const resolve = secretUnlockResolver;
    secretUnlockResolver = null;
    pendingSecretRetry = null;
    setSecretUnlockRequest(null);
    if (req?.reason === "tool" && relay.wsOpen()) {
      relay.send({
        type: "secrets_unlock_cancel",
        ...(req.requestId ? { requestId: req.requestId } : {}),
        ...(req.sessionId ? { sessionId: req.sessionId } : {}),
      });
    }
    if (resolve) resolve(false);
  }

  function handleSecretUnlockResetComplete() {
    const resolve = secretUnlockResolver;
    secretUnlockResolver = null;
    setSecretUnlockRequest(null);
    if (resolve) resolve(false);
  }

  function ensureSecretsUnlocked(text: string): Promise<boolean> {
    if (!plugins.secretsConfigured() || !plugins.secretsLocked()) {
      return Promise.resolve(true);
    }
    const secretNames = extractSecretPlaceholderNames(text);
    if (secretNames.length === 0) {
      return Promise.resolve(true);
    }
    // Cancel any stale prior prompt gate cleanly before opening a new modal.
    dismissSecretUnlockLocal();
    return new Promise<boolean>((resolve) => {
      secretUnlockResolver = resolve;
      setSecretUnlockRequest({
        reason: "prompt",
        secretNames,
        sessionId: activeSessionId() || undefined,
      });
    });
  }

  const transcript = createTranscript({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => activeSessionId(),
    isChildView: () => isChildView(),
    isAppBuilderSession: () => isAppBuilder(),
    getHostId: () => hosts.activeHostId(),
    getProjectId: () => projects.activeProject()?.id || "",
    getOptions: () => options.sessionOptions(),
    toast: notice.toast,
    showChoice: modals.showChoice,
    onTurnIdle: () => turnChanges.requestBalloons(),
    onUsageContext: (ctx) => {
      const configured = gatewayModels().find((m) => m.id === ctx.model)?.context ?? 0;
      if (configured !== ctx.windowTokens) void loadGatewayModels();
    },
    onDiscardResendOrRegenerate: (sid: string) => {
      pendingDiscardReloadSid = sid;
    },
    ensureSecretsUnlocked,
    onSecretsLockedReject: registerSecretRetry,
  });

  const daemonUpdate = createDaemonUpdate({
    send: (payload) => relay.send(payload),
    toast: notice.toast,
    getHostId: () => hosts.activeHostId(),
    getHostStatus: (hid) => hosts.hosts().find((h) => h.id === hid)?.status,
  });

  const background = createBackground({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => activeSessionId(),
    toast: notice.toast,
  });

  const subagents = createSubagents({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => rootSessionId(),
    toast: notice.toast,
    onChildApprovalResolved: (childSid) => swarm.noteMemberApprovalResolved(childSid),
  });

  const childInspector = createChildInspector({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getActiveSessionId: () => activeSessionId(),
  });

  const swarm = createSwarm({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => rootSessionId(),
    toast: notice.toast,
    onInspectMemberSession: (convId) => childInspector.inspect(convId),
    onCloseMemberSession: () => childInspector.close(),
    onPruneMemberApprovals: (ownerSid, childIds) => subagents.clearChildApprovals(ownerSid, childIds),
    onClearSwarmApprovals: (ownerSid) => subagents.clearSwarmApprovals(ownerSid),
  });

  const isChildView = createMemo<boolean>(() => {
    const sid = activeSessionId();
    if (!sid) return false;
    if (mirror.sessions().some((s) => s.id === sid)) return false;
    return (
      activeChildSession()?.id === sid ||
      Boolean(activeChildParentId()) ||
      subagents.isKnownChildSession(sid) ||
      swarm.isKnownSwarmWorkerSession(sid)
    );
  });

  const isHarnessDraft = createMemo<boolean>(
    () => draftMode() && draftKind() === "harness_assistant",
  );

  const isHarnessAssistant = createMemo<boolean>(() => {
    if (isChildView()) return false;
    if (draftMode()) return draftKind() === "harness_assistant";
    return isHarnessAssistantSession(activeSession());
  });

  const isAppBuilder = createMemo<boolean>(() => {
    if (draftMode() || isChildView()) return false;
    return isAppBuilderSession(activeSession());
  });

  const harnessStarterSource = createMemo<HarnessStarterSource>(() => {
    if (isHarnessDraft()) return draftHarnessSource();
    const sid = activeSessionId();
    const st = harnessStarterState();
    if (sid && st && st.sessionId === sid) return st.source;
    return "settings";
  });

  createEffect(() => {
    const live = liveCreatedSession();
    if (!live) return;
    if (activeSessionId() !== live.id || mirror.sessions().some((s) => s.id === live.id)) {
      setLiveCreatedSession(null);
    }
  });

  createEffect(() => {
    const st = harnessStarterState();
    if (!st) return;
    if (activeSessionId() !== st.sessionId || transcript.messages().length > 0) {
      setHarnessStarterState(null);
    }
  });

  function ensureChildSubscribed(sid: string, force = false) {
    if (!sid || !relay.wsOpen()) return;
    if (subscribedChildSid && subscribedChildSid !== sid) {
      relay.send({ type: "unsubscribe_session", sessionId: subscribedChildSid });
    }
    if (force || subscribedChildSid !== sid) {
      subscribedChildSid = sid;
      relay.send({ type: "subscribe_session", sessionId: sid });
    }
  }

  createEffect(() => {
    const open = wsOpen();
    const child = isChildView();
    const sid = activeSessionId();
    const target = open && child && sid ? sid : "";
    if (subscribedChildSid === target) return;
    const prev = subscribedChildSid;
    subscribedChildSid = target;
    if (prev && open) {
      relay.send({ type: "unsubscribe_session", sessionId: prev });
    }
    if (target) {
      relay.send({ type: "subscribe_session", sessionId: target });
    }
  });
  onCleanup(() => {
    if (subscribedChildSid && wsOpen()) {
      relay.send({ type: "unsubscribe_session", sessionId: subscribedChildSid });
    }
    subscribedChildSid = "";
  });

  const queue = createQueue({
    send: (payload) => relay.send(payload),
    getSessionId: () => activeSessionId(),
    isOpen: () => relay.wsOpen(),
    isHostOnline: () => hosts.activeHost()?.status === "online",
    isSessionRunning: () => transcript.sessionStatus() === "running",
    toast: notice.toast,
  });

  const settings = createSettings({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isHostOnline,
    toast: notice.toast,
    getConfigDoc: () => mirror.configDoc(),
    getHostId: () => hosts.activeHostId(),
    refreshConfig: () => mirror.dataLayer.storeFor(hosts.activeHostId()).syncAll(),
  });

  /** An existing session's mode is FIXED (the mode it was created with):
   * the wire must always carry it, and the mode picker only offers skills
   * of that same base mode. Undefined in draft, where the primary skill
   * still decides. */
  function lockedSessionMode(): "agentic" | "talk" | undefined {
    if (isHarnessDraft()) return "agentic";
    if (draftMode() || !activeSessionId()) return undefined;
    if (isHarnessAssistant() || isAppBuilder()) return "agentic";
    return baseMode(activeSession()?.options?.mode || options.agentMode());
  }
  const options = createSessionOptions({
    send: (payload) => relay.send(payload),
    getSessionId: () => activeSessionId(),
    getSkill: (name) => {
      const real = settings.savedSkills()[name];
      if (!real) return undefined;
      return {
        mode: real.mode,
        usable: real.usable,
        approvalMode: real.approvalMode,
        base: real.base,
        enabled: real.enabled,
        icon: real.icon,
        displayName: real.displayName,
      };
    },
    getSkillCatalog: () => settings.savedSkills(),
    isSkillsLoaded: () => settings.skillsLoaded(),
    listBaseSkills: () =>
      effectiveBaseSkills(settings.savedSkills(), lockedSessionMode()).map((sk) => sk.name),
    getAllBaseSkills: () => allBaseSkillNames(settings.savedSkills()),
    getLockedMode: () => lockedSessionMode(),
    getMirrorSession: (sid) => mirror.sessions().find((x) => x.id === sid),
    getSavedSelection: () => mirror.configDoc()?.lastSelection,
    getDefaultAccess: () => resolveDefaultAccess(mirror.configDoc()?.settings),
    isChildSession: () => isChildView(),
    isHarnessAssistantSession: () => isHarnessAssistant(),
    isAppBuilderSession: () => isAppBuilder(),
    causalPullClock: {
      nextClock: () => ++causalClock,
      confirmedClock: (collection) => confirmedPullClocks[collection],
    },
  });

  const imageLightbox = createImageLightbox();

  const review = createReview({
    getHostId: () => hosts.activeHostId(),
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => activeSessionId(),
    getProjectId: () => currentProject()?.id || projects.activeProject()?.id,
    isSessionRunning: () => transcript.sessionStatus() === "running",
    toast: notice.toast,
    showConfirm: modals.showConfirm,
    isHostOnline,
    lightbox: imageLightbox,
    onOpenDirectory: (req) =>
      projectFiles.openProjectFiles({
        projectId: req.projectId,
        sessionId: req.sessionId,
        initialPath: req.path,
      }),
  });

  const turnChanges = createTurnChanges({
    send: (payload) => relay.send(payload),
    getSessionId: () => activeSessionId(),
  });

  const goal = createGoal({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isHostOnline,
    getSessionId: () => activeSessionId(),
    isChildView: () => isChildView(),
    getModel: () => options.activeModel(),
    getOptions: () => options.sessionOptions(),
    getMirrorGoal: (sid) => mirror.sessions().find((s) => s.id === sid)?.goal,
    toast: notice.toast,
  });

  const composer = createComposer({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isDisposed: () => relay.isDisposed(),
    getSessionId: () => activeSessionId(),
    getHostId: () => hosts.activeHostId(),
    getProjectId: () => currentProject()?.id || projects.activeProject()?.id || "",
    getModel: () => options.activeModel(),
    getAvailableModels: () => gatewayModels().map((m) => m.id),
    getSkills: () => {
      const doc = mirror.configDoc();
      return doc?.hostId === hosts.activeHostId() ? doc.skills || {} : {};
    },
    getDefaultMidTurnSend: () =>
      normalizeMidTurnSend(mirror.configDoc()?.settings?.mid_turn_send),
    getOptions: () => options.sessionOptions(),
    isSessionRunning: () => transcript.sessionStatus() === "running",
    isWorkspaceBlocked: () => workspace.workspaceBlocked(),
    checkWorkspace: () => workspace.checkWorkspace(),
    isHostOnline,
    isHarnessAssistantSession: () => isHarnessAssistant(),
    isAppBuilderSession: () => isAppBuilder(),
    toast: notice.toast,
    t: transcript,
    o: {
      configureSession: () => options.configureSession(),
      setActiveModel: (v: string) => options.setActiveModel(v),
      setEffort: (v: string) => options.setEffort(v),
      setModeMenuOpen: (open: boolean) => options.setModeMenuOpen(open),
      openPluginsView: (route?: Partial<PluginsRouteState>) => openPluginsView(route),
    },
    onClearConversation: () => {
      if (appsView() && activeAppRecord()) {
        setClearAppConvOpen(true);
        return;
      }
      startNewConversation();
    },
    onBeginConversation: () => beginConversationWith(),
    isCreatingSession: () => creatingSession(),
    onGoalZeroArg: () => {
      if (!goal.activeGoal()) return false;
      goal.openDetails();
      return true;
    },
    ensureSecretsUnlocked,
    onSecretsLockedReject: registerSecretRetry,
  });

  // Mobile = the pre-paint html.mobile flag (web/index.html script): the
  // single source of truth (viewport heuristics mislabel touch laptops and
  // small desktop windows). The script keeps the class in sync on
  // resize/orientationchange — this signal just follows it.
  const isMobile = createMobileFlag();
  const isNarrowViewport = createNarrowViewportFlag();
  const overlaySidebar = () => isMobile() || isNarrowViewport();
  const [sidebarOpen, setSidebarOpen] = createSignal(!overlaySidebar());
  createEffect(() => {
    if (overlaySidebar()) setSidebarOpen(false);
    else setSidebarOpen(!isMobile());
  });

  const [mainView, setMainViewSignal] = createSignal<"chat" | "history" | "plugins" | "apps">("chat");
  const [pluginsRoute, setPluginsRoute] = createSignal<PluginsRouteState>({ tab: "plugins" });
  const [appsRoute, setAppsRoute] = createSignal<AppsRouteState>({
    appId: "",
    viewMode: "app",
    inspectorOpen: false,
    inspectorTab: "status",
    draftNew: false,
  });
  const [appFullscreen, setAppFullscreen] = createSignal(false);
  const [clearAppConvOpen, setClearAppConvOpen] = createSignal(false);
  const historyView = () => mainView() === "history";
  const pluginsView = () => mainView() === "plugins";
  const appsView = () => mainView() === "apps";
  const isAppWorkspaceActive = () =>
    appsView() && Boolean(appsRoute().appId || appsRoute().draftNew);
  const isAppsOverlayView = () =>
    appsView() && !(appsRoute().appId && appsRoute().viewMode === "session");
  const pluginsDetailOpen = () =>
    Boolean(pluginsRoute().pluginDir || pluginsRoute().mcpServerId || pluginsRoute().skillName || pluginsRoute().skillStem);
  const pluginsMcpDrillOpen = () =>
    Boolean((pluginsRoute().mcpServerId || pluginsRoute().skillName || pluginsRoute().skillStem) && pluginsRoute().backToPlugin);
  let previousActiveElement: HTMLElement | null = null;
  function setMainView(next: "chat" | "history" | "plugins" | "apps") {
    const prev = mainView();
    if (next !== "chat") {
      if (overlaySidebar()) setSidebarOpen(false);
    }
    if (next !== "apps") {
      setAppFullscreen(false);
      setClearAppConvOpen(false);
    }
    if (next !== "chat" && prev === "chat") {
      if (document.activeElement instanceof HTMLElement && document.activeElement !== document.body) {
        previousActiveElement = document.activeElement;
      }
    } else if (next === "chat" && prev !== "chat") {
      const el = previousActiveElement;
      previousActiveElement = null;
      queueMicrotask(() => {
        if (el && document.contains(el)) {
          el.focus();
        } else {
          const composerEl = document.querySelector<HTMLElement>('textarea[aria-label="Prompt"], textarea, input[type="text"]');
          composerEl?.focus();
        }
      });
    }
    setMainViewSignal(next);
  }
  function setHistoryView(v: boolean | ((p: boolean) => boolean)) {
    const next = typeof v === "function" ? v(historyView()) : v;
    setMainView(next ? "history" : mainView() === "history" ? "chat" : mainView());
  }
  function setPluginsView(v: boolean | ((p: boolean) => boolean)) {
    const next = typeof v === "function" ? v(pluginsView()) : v;
    if (!next && mainView() === "plugins") {
      setMainView("chat");
    } else if (next) {
      setMainView("plugins");
    }
  }
  function setAppsView(v: boolean | ((p: boolean) => boolean)) {
    const next = typeof v === "function" ? v(appsView()) : v;
    if (!next && mainView() === "apps") {
      setMainView("chat");
    } else if (next) {
      setMainView("apps");
    }
  }
  function openAppsView(route?: Partial<AppsRouteState>) {
    closeMenus();
    setAppsRoute((prev) => {
      if (!route) {
        return {
          appId: "",
          viewMode: "app",
          inspectorOpen: false,
          inspectorTab: "status",
          draftNew: false,
        };
      }
      return {
        appId: route.appId !== undefined ? route.appId : prev.appId,
        viewMode: route.viewMode !== undefined ? route.viewMode : prev.viewMode,
        inspectorOpen: route.inspectorOpen !== undefined ? route.inspectorOpen : prev.inspectorOpen,
        inspectorTab: route.inspectorTab !== undefined ? route.inspectorTab : prev.inspectorTab,
        draftNew: route.draftNew !== undefined ? route.draftNew : prev.draftNew,
      };
    });
    setMainView("apps");
  }
  function openPluginsView(route?: Partial<PluginsRouteState>) {
    closeMenus();
    setPluginsRoute((prev) => {
      const nextTab: PluginsRouteState["tab"] =
        route?.tab ??
        (route?.mcpServerId
          ? "mcps"
          : route?.skillName || route?.skillStem
            ? "skills"
            : prev.tab);
      return {
        tab: nextTab,
        ...(route?.pluginDir !== undefined ? { pluginDir: route.pluginDir } : {}),
        ...(route?.pluginScope !== undefined ? { pluginScope: route.pluginScope } : {}),
        ...(route?.pluginWorkspacePath !== undefined ? { pluginWorkspacePath: route.pluginWorkspacePath } : {}),
        ...(route?.mcpServerId !== undefined ? { mcpServerId: route.mcpServerId } : {}),
        ...(route?.skillName !== undefined ? { skillName: route.skillName } : {}),
        ...(route?.skillStem !== undefined ? { skillStem: route.skillStem } : {}),
        ...(route?.backToPlugin !== undefined ? { backToPlugin: route.backToPlugin } : {}),
        ...(route?.scrollToVariables !== undefined ? { scrollToVariables: route.scrollToVariables } : {}),
      };
    });
    setMainView("plugins");
  }
  function closePluginsDetail() {
    setPluginsRoute((prev) => ({ tab: prev.tab }));
  }
  function stepBackPluginMcp() {
    const back = pluginsRoute().backToPlugin;
    if (!back) {
      closePluginsDetail();
      return;
    }
    setPluginsRoute((prev) => ({
      tab: prev.tab,
      pluginDir: back.dir,
      pluginTab: prev.mcpServerId ? "mcps" : "skills",
      pluginScope: back.scope,
      pluginWorkspacePath: back.workspacePath,
    }));
  }

  const plugins = createPlugins({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isHostOnline,
    getHostId: () => hosts.activeHostId(),
    plugins: () => mirror.plugins(),
    mcps: () => mirror.mcps(),
    skills: () => settings.savedSkills(),
    skillErrors: () => settings.skillErrors(),
    skillFileErrors: () => settings.skillFileErrors(),
    skillTemplates: () => settings.skillTemplates(),
    secretsConfigured: () => mirror.configDoc()?.secretsConfigured,
    secretsLocked: () => mirror.configDoc()?.secretsLocked,
    secretsCount: () => mirror.configDoc()?.secretsCount ?? 0,
    secretsRev: () => mirror.configDoc()?.secretsRev,
    refreshConfig: () => mirror.dataLayer.storeFor(hosts.activeHostId()).syncAll(),
    toast: notice.toast,
  });

  const apps = createApps({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isHostOnline,
    getHostId: () => hosts.activeHostId(),
    apps: () => mirror.apps(),
    toast: notice.toast,
    ensureSecretsUnlocked,
    startGoal: goal.startSessionGoal,
  });

  const activeAppRecord = createMemo(() => {
    const id = appsRoute().appId;
    return id ? apps.appById(id) : null;
  });

  createEffect(() => {
    if (!appsView()) return;
    const app = activeAppRecord();
    if (!app?.sessionId) return;
    if (untrack(activeSessionId) !== app.sessionId) {
      untrack(() => selectSession(app.sessionId, undefined, { preserveView: true }));
    }
  });

  createEffect(() => {
    if (!appsView() || appsRoute().viewMode !== "app" || !appsRoute().appId) {
      if (appFullscreen()) setAppFullscreen(false);
    }
  });

  // If an open app disappears from the mirror (deleted here or on another device),
  // return smoothly to the Apps Store without leaving a ghost workspace.
  let knownAppIds = new Set<string>();
  createEffect(() => {
    const cur = new Set(apps.apps().map((a) => a.id));
    const curRoute = untrack(appsRoute);
    if (curRoute.appId && knownAppIds.has(curRoute.appId) && !cur.has(curRoute.appId)) {
      batch(() => {
        setAppFullscreen(false);
        setClearAppConvOpen(false);
        setAppsRoute({
          appId: "",
          viewMode: "app",
          inspectorOpen: false,
          inspectorTab: "status",
          draftNew: false,
        });
      });
    }
    knownAppIds = cur;
  });

  // If the vault becomes unlocked from another tab/view while the unlock modal
  // is open, close it and allow the held prompt or tool to proceed.
  createEffect(() => {
    const locked = plugins.secretsLocked();
    const configured = plugins.secretsConfigured();
    if (!untrack(secretUnlockRequest)) return;
    if (configured && !locked) {
      handleSecretUnlockSucceeded();
    } else if (!configured) {
      dismissSecretUnlockLocal();
    }
  });

  const [liveSessionAttention, setLiveSessionAttention] = createSignal<LiveSessionAttentionOverlay | null>(null);
  const isActiveHostUpdating = () => {
    const aid = hosts.activeHostId();
    return Boolean(aid && hosts.hosts().find((h) => h.id === aid)?.status === "updating");
  };

  const activePresence = createActivePresence();

  const sessionAttention = createSessionAttention({
    send: (payload) => relay.send(payload),
    wsOpen,
    isHostOnline,
    activeHostId: () => hosts.activeHostId(),
    activeSessionId: () => (isAppBuilderSession(activeSession()) ? "" : activeSessionId()),
    activeSession: () => (isAppBuilderSession(activeSession()) ? null : activeSession()),
    draftMode,
    historyView,
    pluginsView: () => pluginsView() || isAppsOverlayView(),
    updating: isActiveHostUpdating,
    isMobile,
    overlaySidebar,
    sidebarOpen,
    hosts: () => hosts.hosts(),
    sessions: () => mirror.sessions().filter((s) => !isAppBuilderSession(s)),
    sessionsForHost: (hid) => mirror.sessionsForHost(hid).filter((s) => !isAppBuilderSession(s)),
    liveSessionAttention: () => {
      const live = liveSessionAttention();
      if (!live) return null;
      const cur = activeSession();
      if (cur && cur.id === live.sessionId && isAppBuilderSession(cur)) return null;
      return live;
    },
    activePresence,
  });

  // Sync newly discovered online background hosts so cross-host unread badges stay current.
  createEffect(() => {
    if (!wsOpen()) return;
    for (const h of hosts.hosts()) {
      if (h.id && h.status === "online" && !syncedOnlineHosts.has(h.id)) {
        syncedOnlineHosts.add(h.id);
        mirror.dataLayer.storeFor(h.id).syncAll().catch((e) => console.warn("[rc-sync] syncAll:", e));
      }
    }
  });

  const projects = createProjects({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getHostId: () => hosts.activeHostId(),
    sessions: () => mirror.sessions(),
    projects: () => mirror.projects(),
    toast: notice.toast,
    showConfirm: modals.showConfirm,
    isHostOnline,
    isSessionUnread: (s) => !isAppBuilderSession(s) && sessionAttention.isSessionUnread(s),
  });

  const currentProject = createMemo(() => {
    if (activeSessionId()) {
      return projectForDirectory(
        activeSession()?.sourceCwd || activeSession()?.cwd || parentSession()?.cwd || "",
        mirror.projects(),
      );
    }
    if (isHarnessDraft()) {
      return mirror.projects().find((p) => p.protected) ?? projects.activeProject();
    }
    return projects.activeProject();
  });

  const projectFiles = createProjectFiles({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    isHostOnline,
    getHostId: () => hosts.activeHostId(),
    getProjectId: () => currentProject()?.id || projects.activeProject()?.id,
    getSessionId: () => (draftMode() ? undefined : activeSessionId() || undefined),
    getProjectName: () => currentProject()?.name || projects.activeProject()?.name,
    getProjectPath: () => currentProject()?.path || projects.activeProject()?.path,
    openFile: (req) => review.openLocalFile(req),
  });

  const workspace = createWorkspace({
    send: (payload) => relay.send(payload),
    isOpen: () => relay.wsOpen(),
    getSessionId: () => activeSessionId(),
    getSessionCwd: () => activeSession()?.cwd || parentSession()?.cwd || "",
    getProjectPath: () => currentProject()?.path || projects.activeProject()?.path || "",
    getProjectId: () => currentProject()?.id || projects.activeProject()?.id,
    getFolderStatus: () => currentProject()?.folderStatus ?? projects.activeProject()?.folderStatus,
    getHostId: () => hosts.activeHostId(),
    isConnected: () => relay.connectionState() === "connected",
  });
  transcript.setWorkspaceSink(workspace.setWorkspace);

  // Turn-end notifications (Camada A: tab open). Fed BEFORE the
  // active-host filter below so turns on any host/session notify.
  const isSessionViewBlocked = () =>
    draftMode() ||
    historyView() ||
    pluginsView() ||
    isAppsOverlayView() ||
    isActiveHostUpdating() ||
    (overlaySidebar() && sidebarOpen());

  const turnNotify = createTurnNotify({
    hosts: () => hosts.hosts(),
    sessions: () => mirror.sessions(),
    sessionsForHost: (hid) => mirror.sessionsForHost(hid),
    sessionById: (hid, sid) => mirror.sessionById(hid, sid),
    lookupSkill: (name, hostId) => {
      const targetHost = hostId || hosts.activeHostId();
      if (targetHost && targetHost !== hosts.activeHostId()) {
        return mirror.configForHost(targetHost)?.skills?.[name];
      }
      return settings.savedSkills()[name];
    },
    toast: notice.toast,
    activeHostId: () => hosts.activeHostId(),
    activeSessionId: () => (isSessionViewBlocked() ? "" : activeSessionId()),
    activePresence,
    isActivelyViewingSession: (hostId, sessionId) =>
      activePresence.isActivelyViewingSession(hostId, sessionId, {
        activeHostId: () => hosts.activeHostId(),
        activeSessionId,
        isViewBlocked: isSessionViewBlocked,
      }),
    isChildSession: (_hostId, sessionId) =>
      subagents.isKnownChildSession(sessionId) ||
      swarm.isKnownSwarmWorkerSession(sessionId) ||
      (isChildView() && activeSessionId() === sessionId) ||
      childInspector.inspectedSessionId() === sessionId,
    onOpenSession: (hostId, sessionId) => {
      try { window.focus(); } catch {}
      if (hostId !== hosts.activeHostId()) hosts.setActiveHostId(hostId);
      const hostSessions =
        hostId === hosts.activeHostId() ? mirror.sessions() : mirror.sessionsForHost(hostId);
      const targetSess = hostSessions.find((s) => s.id === sessionId);
      const linkedAppId =
        targetSess?.appId ||
        (hostId === hosts.activeHostId()
          ? apps.apps().find((a) => a.sessionId === sessionId)?.id
          : "") ||
        "";
      if (linkedAppId || isAppBuilderSession(targetSess)) {
        selectSession(sessionId, undefined, { preserveView: true });
        if (linkedAppId) {
          openAppsView({
            appId: linkedAppId,
            viewMode: "session",
            inspectorOpen: false,
            inspectorTab: "status",
            draftNew: false,
          });
        } else {
          openAppsView();
        }
      } else {
        selectSession(sessionId);
      }
      try {
        if (location.hash !== "#/code") location.hash = "#/code";
      } catch {}
    },
  });
  const pushSub = createPushSubscription({
    enabled: () => turnNotify.notifyOn(),
    toast: notice.toast,
  });

  // Register the push Service Worker once (Camada B: all tabs closed).
  // Registration is idempotent; failures degrade to Camada A only.
  // After registration, auto-sync the subscription (farm-game style): if
  // the master toggle is ON and permission is granted, ensure the server
  // knows this browser — no manual toggle dance required.
  onMount(() => {
    try {
      if ("serviceWorker" in navigator && "PushManager" in window) {
        void navigator.serviceWorker
          .register("/push-sw.js")
          .then(() => {
            if (turnNotify.notifyOn()) void pushSub.sync();
          })
          .catch((e) => {
            console.warn("[push] service worker registration failed:", e);
          });
      }
    } catch {}
  });

  // --- Page's own state (orchestration + view) ---
  // Gateway Models (Fetched live from /api/me/models)
  const [gatewayModels, setGatewayModels] = createSignal<GatewayModel[]>([]);
  const activeModelObj = createMemo(() =>
    gatewayModels().find((model) => model.id === options.activeModel()),
  );
  const activeModelName = createMemo(() => {
    const found = activeModelObj();
    if (found?.name) return found.name;
    const raw = options.activeModel();
    if (!raw) return "Select model";
    return raw.split("/").pop() || raw;
  });
  const activeContext = createMemo(() => contextDisplay(
    transcript.sessionContexts()[activeSessionId()] ?? null,
    activeModelObj(),
  ));


  const [convWidth, setConvWidth] = createSignal<"narrow" | "default" | "wide">(
    (() => {
      try {
        return (localStorage.getItem("llmgw-rc-width") as any) || "default";
      } catch {
        return "default";
      }
    })(),
  );
  const convWidthClass = createMemo(() => {
    const w = convWidth();
    if (w === "narrow") return "max-w-xl";
    if (w === "wide") return "max-w-5xl";
    return "max-w-3xl";
  });

  // Composer + task plan minimized for short viewports. A single global
  // preference (not per conversation): whoever runs out of vertical room
  // wants it quiet everywhere until they choose otherwise. New conversations
  // are never collapsible (draftMode).
  const [composerCollapsed, setComposerCollapsedSignal] = createSignal(
    (() => {
      try {
        return localStorage.getItem("llmgw-rc-composer-collapsed") === "1";
      } catch {
        return false;
      }
    })(),
  );
  const setComposerCollapsed = (v: boolean | ((p: boolean) => boolean)) => {
    const next = typeof v === "function" ? v(untrack(composerCollapsed)) : v;
    setComposerCollapsedSignal(next);
    try {
      localStorage.setItem("llmgw-rc-composer-collapsed", next ? "1" : "0");
    } catch {}
  };
  const voice = createVoiceController({
    getHostId: () => hosts.activeHostId(),
    getSessionId: () => activeSessionId(),
    getInputPrompt: () => composer.inputPrompt(),
    setInputPrompt: (value) => {
      composer.setInputPrompt(value);
    },
    setCaret: (pos) => composer.mentions.setCaret(pos),
    onBeforeStart: () => {
      closeMenus();
      if (composerCollapsed()) {
        setComposerCollapsed(false);
        try {
          localStorage.setItem("llmgw-rc-composer-collapsed", "0");
        } catch {}
      }
    },
    onToast: notice.toast,
    isMobile,
    getAuthToken: () => currentSession()?.accessToken,
  });
  let lastVoiceScope = `${untrack(() => hosts.activeHostId())}\0${untrack(() => activeSessionId())}`;
  createEffect(() => {
    const scope = `${hosts.activeHostId()}\0${activeSessionId()}`;
    if (scope !== lastVoiceScope) {
      lastVoiceScope = scope;
      untrack(() => {
        if (voice.isActive()) voice.cancel();
        else voice.clearReveal();
      });
    }
  });
  createEffect(() => {
    if (historyView() || pluginsView() || isAppsOverlayView() || workspace.workspaceBlocked()) {
      untrack(() => {
        if (voice.isActive()) voice.cancel();
        else voice.clearReveal();
      });
    }
  });
  const toggleComposerCollapsed = () => {
    if (voice.isActive()) return;
    const next = !composerCollapsed();
    setComposerCollapsed(next);
    try {
      localStorage.setItem("llmgw-rc-composer-collapsed", next ? "1" : "0");
    } catch {}
  };

  const [effortMenuOpen, setEffortMenuOpen] = createSignal(false);
  const [modelMenuOpen, setModelMenuOpen] = createSignal(false);
  const [modelFromEffort, setModelFromEffort] = createSignal(false);
  createEffect(() => {
    if (!effortMenuOpen() && !modelMenuOpen()) setModelFromEffort(false);
  });
  const [usageOpen, setUsageOpen] = createSignal(false);
  const [modelFilter, setModelFilter] = createSignal("");
  /** Fresh snapshot on every open: stale scroll position/filter never linger. */
  createEffect(() => {
    if (modelMenuOpen() || composer.addContextOpen()) setModelFilter("");
  });
  const filteredGatewayModels = createMemo(() => {
    const q = modelFilter().trim().toLowerCase();
    const all = gatewayModels();
    if (!q) return all;
    return all.filter(
      (m) =>
        m.id.toLowerCase().includes(q) ||
        (m.name || "").toLowerCase().includes(q) ||
        (m.provider || "").toLowerCase().includes(q) ||
        (m.upstreamModel || "").toLowerCase().includes(q),
    );
  });

  // Anchor refs for floating menus (floating-ui positions them in a Portal).
  let newProjBtn: HTMLButtonElement | undefined;
  let modelBtn: HTMLButtonElement | undefined;
  let projBtn: HTMLButtonElement | undefined;
  let addBtn: HTMLButtonElement | undefined;
  let contextBtn: HTMLButtonElement | undefined;

  let pendingDiscardReloadSid: string | null = null;
  // In-flight widget_set/widget_edit calls (tool_call → tool_result
  // pairing): toolId → the widget id they mutate, so a store change
  // invalidates exactly that widget's cached source.
  const widgetToolCalls = new Map<string, string>();
  function reloadSessionFromDaemon(sid: string) {
    if (!sid || sid !== activeSessionId()) return;
    const s = activeSession();
    if (s) {
      transcript.setSessionStatus(s.status);
      if (s.model) options.setActiveModel(s.model);
      if (s.options) options.applyOptions(s.options);
      options.applyApprovalMode(s.approvalMode);
      options.applySessionSkills(s.skills);
      if (typeof s.todosOpen === "boolean") transcript.applyTodosOpenFromRemote(s.todosOpen);
    }
    transcript.fetchSession(sid);
    turnChanges.requestBalloons();
  }

  // --- Fetch Gateway Models ---
  async function loadGatewayModels() {
    try {
      const res = await api<{ models: GatewayModel[] }>("GET", "/api/me/models");
      if (relay.isDisposed()) return;
      const models = res.models || [];
      setGatewayModels(models);
      if (!models.some((m) => m.id === options.activeModel())) {
        options.setActiveModel(models[0]?.id || "");
      }
    } catch {
      notice.toast("Could not refresh models.", "err");
    }
  }

  function closeSidebarOnMobile() {
    if (overlaySidebar()) setSidebarOpen(false);
  }

  // --- Session orchestration (composes the domains) ---
  function selectSession(id: string, messageIdx?: number, opts?: { preserveView?: boolean }) {
    if (creatingSession()) return;
    if (id !== restoringSessionId) restoringSessionId = "";
    const activeHid = hosts.activeHostId();
    if (activeHid) {
      restoredHostId = activeHid;
      clearTimeout(restoreTimeout);
      restoreTimeout = undefined;
    }
    if (!opts?.preserveView && mainView() !== "chat") setMainView("chat");
    if (activeSessionId() === id && !draftMode() && !isChildView()) {
      closeMenus();
      if (typeof messageIdx === "number") {
        transcript.jumpToMessage(messageIdx);
      }
      return;
    }
    const prevSessionId = untrack(activeSessionId);
    const prevRootId = untrack(rootSessionId);
    if (prevSessionId !== id) {
      setLiveSessionAttention(null);
      childInspector.close();
      if (prevRootId !== id) {
        swarm.closePane();
      }
    }
    closeMenus();
    options.resetPending();
    batch(() => {
      setActiveChildSession(null);
      setActiveChildParentId("");
      setLiveCreatedSession(null);
      setDraftKind("normal");
      setDraftMode(false);
    });
    transcript.resetForSession();
    // Evict widget sources on the departing session so switching conversations
    // never leaks cached TSX sources in widget-source.ts.
    if (prevSessionId && prevSessionId !== id) {
      invalidateWidgetSources(prevSessionId);
    }
    turnChanges.reset();
    transcript.beginLoad(id, messageIdx);
    setActiveSessionId(id);
    const s = mirror.sessions().find((x) => x.id === id);
    const isAppSess =
      isAppBuilderSession(s) || apps.apps().some((a) => a.sessionId === id);
    try {
      const hid = hosts.activeHostId();
      if (hid && !opts?.preserveView && !isAppSess) {
        localStorage.setItem(`llmgw-rc-session:${hid}`, id);
      }
    } catch {}
    projects.setSearchResults([]);
    composer.clearAttachments();
    if (s) {
      transcript.setSessionStatus(s.status);
      if (s.model) options.setActiveModel(s.model);
      if (s.options) options.applyOptions(s.options);
      options.applyApprovalMode(s.approvalMode);
      options.applySessionSkills(s.skills);
      if (typeof s.todosOpen === "boolean") transcript.applyTodosOpenFromRemote(s.todosOpen);
    }
    transcript.fetchSession(id, typeof messageIdx === "number" ? { aroundMsgIdx: messageIdx } : undefined);
    turnChanges.requestBalloons();
    swarm.fetchSwarm(id);
  }

  function openChildSession(
    childSessionId: string,
    opts?: { parentSessionId?: string; closeSwarmPane?: boolean },
  ) {
    const cid = (childSessionId || "").trim();
    if (!cid || creatingSession()) return;
    if (mainView() !== "chat") setMainView("chat");
    closeMenus();
    childInspector.close();
    if (opts?.closeSwarmPane !== false) {
      swarm.closePane();
    }
    if (activeSessionId() === cid && !draftMode()) {
      return;
    }

    const knownSub = subagents.subagentById(cid, opts?.parentSessionId);
    let swarmParentId = "";
    for (const [coordSid, sw] of Object.entries(swarm.bySession())) {
      if (sw.members.some((m) => m.conversationId === cid && m.role !== "coordinator")) {
        swarmParentId = coordSid;
        break;
      }
    }
    const parentId =
      opts?.parentSessionId ||
      knownSub?.rootSessionId ||
      knownSub?.parentSessionId ||
      swarmParentId ||
      rootSessionId() ||
      activeSessionId();
    const sw = (parentId ? swarm.swarmOf(parentId) : null) ?? swarm.activeSwarm();
    const member = sw?.members.find((m) => m.conversationId === cid && m.role !== "coordinator");
    const parentRec = mirror.sessions().find((x) => x.id === parentId) ?? null;

    const hid = hosts.activeHostId();
    const now = Date.now();
    const isSwarmWorker = Boolean(member);
    const seededKind: SessionKind = isSwarmWorker ? "swarm_worker" : "subagent";
    const seededTitle = (isSwarmWorker ? member!.name : knownSub?.role) || cid;
    const seededRole = isSwarmWorker ? member!.role : knownSub?.agent || "general";
    const seededProfile = isSwarmWorker
      ? member!.role === "monitor"
        ? "swarm_monitor"
        : "swarm_worker"
      : knownSub?.agent === "explore"
        ? "subagent_explore"
        : "subagent_general";
    const seededModel =
      (isSwarmWorker ? member!.model : knownSub?.model) ||
      parentRec?.model ||
      options.activeModel() ||
      "";
    const seededStatus: "idle" | "running" = isSwarmWorker
      ? member!.runState === "working"
        ? "running"
        : "idle"
      : knownSub && (knownSub.status === "running" || knownSub.status === "waiting")
        ? "running"
        : "idle";
    const seededAccess = parentRec?.options?.access ?? resolveDefaultAccess(mirror.configDoc()?.settings);
    const optimistic: SessionSummary = {
      id: cid,
      hostId: hid,
      cwd: (isSwarmWorker ? member!.workspacePath : knownSub?.workspacePath) || parentRec?.cwd || "",
      sourceCwd: parentRec?.cwd || "",
      title: seededTitle,
      model: seededModel,
      status: seededStatus,
      pinned: false,
      createdAt: (isSwarmWorker ? member!.createdAt : knownSub?.startedAt) || now,
      updatedAt: (isSwarmWorker ? now : knownSub?.updatedAt) || now,
      kind: seededKind,
      parentSessionId: knownSub?.parentSessionId || parentId || undefined,
      rootSessionId: parentId || undefined,
      ...(isSwarmWorker && sw?.swarmId ? { swarmId: sw.swarmId } : {}),
      agentName: seededTitle,
      agentRole: seededRole,
      agentProfile: seededProfile,
      workspaceMode: isSwarmWorker ? member!.workspaceMode : knownSub?.workspaceMode,
      ...(isSwarmWorker ? { swarmKilled: Boolean(member!.killed) } : {}),
      ...(!isSwarmWorker && knownSub?.killed ? { subagentKilled: true } : {}),
      ...(knownSub?.depth !== undefined ? { depth: knownSub.depth } : {}),
      options: {
        effort: parentRec?.options?.effort || "medium",
        mode: "agentic",
        skills: [{ name: seededProfile }],
        access: seededAccess,
      },
      skills: {
        [seededProfile]: { priority: 0, active: true, usable: "inherit" },
      },
    };

    const prevSessionId = untrack(activeSessionId);
    if (prevSessionId && prevSessionId !== cid) {
      setLiveSessionAttention(null);
      invalidateWidgetSources(prevSessionId);
    }
    options.resetPendingChoice();
    options.setEffortPreviewing(false);
    transcript.resetForSession();
    turnChanges.reset();
    transcript.beginLoad(cid);
    batch(() => {
      setDraftKind("normal");
      setDraftMode(false);
      setLiveCreatedSession(null);
      setActiveChildParentId(parentId);
      setActiveChildSession(optimistic);
      setActiveSessionId(cid);
    });
    // Keep parentId persisted so F5 always restores cleanly to the mirrored parent.
    if (parentId && hid) {
      try {
        localStorage.setItem(`llmgw-rc-session:${hid}`, parentId);
      } catch {}
    }
    projects.setSearchResults([]);
    composer.clearAttachments();
    transcript.setSessionStatus(optimistic.status);
    if (optimistic.model) options.setActiveModel(optimistic.model);
    if (optimistic.options) options.applyOptions(optimistic.options);
    options.applyApprovalMode(undefined);
    options.applySessionSkills(optimistic.skills);
    ensureChildSubscribed(cid);
    transcript.fetchSession(cid);
    turnChanges.requestBalloons();
  }

  function returnToParentSession() {
    const parentId = rootSessionId();
    if (!parentId || parentId === activeSessionId()) {
      batch(() => {
        setActiveChildSession(null);
        setActiveChildParentId("");
      });
      return;
    }
    selectSession(parentId);
  }

  // Open a centered draft without creating a conversation on the host.
  function startNewConversation(projectId?: string, opts?: { preserveView?: boolean; preserveSavedSession?: boolean }) {
    if (creatingSession()) return;
    restoringSessionId = "";
    const prevSessionId = untrack(activeSessionId);
    if (voice.isActive()) voice.cancel();
    else voice.clearReveal();
    childInspector.close();
    swarm.closePane();
    closeMenus();
    options.resetPendingChoice();
    options.setEffortPreviewing(false);
    transcript.resetForSession();
    if (prevSessionId) {
      invalidateWidgetSources(prevSessionId);
    }
    setLiveSessionAttention(null);
    batch(() => {
      setActiveChildSession(null);
      setActiveChildParentId("");
      setLiveCreatedSession(null);
      setHarnessStarterState(null);
      setDraftKind("normal");
      setDraftMode(true);
    });
    if (!opts?.preserveView) setMainView("chat");
    setActiveSessionId("");
    if (!opts?.preserveSavedSession) {
      try {
        const hid = hosts.activeHostId();
        if (hid) {
          restoredHostId = hid;
          clearTimeout(restoreTimeout);
          restoreTimeout = undefined;
          localStorage.setItem(`llmgw-rc-session:${hid}`, "new");
        }
      } catch {}
    }
    turnChanges.reset();
    const remembered = options.getLastLocalSelection() || mirror.configDoc()?.lastSelection;
    const catalog = gatewayModels();
    options.setActiveModel(catalog.find((m) => m.id === remembered?.model)?.id || catalog[0]?.id || "");
    options.applyOptions(remembered);
    // Draft bootstrap: a clean skill slate (nothing from the session that
    // was on screen carries over — selection, usable overrides, approval
    // mode), seeded with the remembered primary skill; a mode skill is
    // mandatory when one exists, even before the official skill list
    // arrives (cache answers).
    options.resetDraftSkills(remembered);
    composer.clearAttachments();
    if (projectId) projects.setActiveProjectId(projectId);
    if (!opts?.preserveView && overlaySidebar()) setSidebarOpen(false);
    if (!opts?.preserveView || mainView() === "chat") {
      requestAnimationFrame(() => document.querySelector<HTMLTextAreaElement>("#rc-composer")?.focus());
    }
  }

  // No session is ever a dead end: typing + Enter auto-starts a
  // conversation inside the active project (or Home for Harness Assistant),
  // then the text is delivered.
  function beginConversationWith() {
    activePresence.noteActivity();
    const harness = isHarnessDraft();
    // Talk sessions have no project: they are born in the default Home
    // project (empty cwd — the daemon falls back to the home directory).
    const talk = !harness && options.pendingMode() === "talk";
    const proj = projects.activeProject();
    if (!harness && !talk && !proj) {
      notice.toast("Create a project first", "err");
      return;
    }
    if (!relay.wsOpen() || !isHostOnline()) {
      notice.toast("Not connected to host yet. Wait for online status", "err");
      return;
    }
    if (creatingSession()) return;
    pendingCreateKind = harness ? "harness_assistant" : "normal";
    if (harness) {
      pendingHarnessSource = draftHarnessSource();
    }
    setCreatingSession(true);
    creationRequestId = crypto.randomUUID();
    const sessOpts = options.sessionOptions();
    if (harness) {
      const homeProject = mirror.projects().find((p) => p.protected);
      const homePath = homeProject?.path || "~";
      const harnessOpts: WireSessionOptions = {
        effort: sessOpts.effort,
        mode: "agentic",
        skills: [{ name: "harness_assistant" }],
        access: sessOpts.access,
      };
      relay.send({
        type: "create_session",
        requestId: creationRequestId,
        cwd: homePath,
        title: "",
        model: options.activeModel(),
        yolo: harnessOpts.access === "full",
        sessionKind: "harness_assistant",
        options: harnessOpts,
      });
      return;
    }
    relay.send({
      type: "create_session",
      requestId: creationRequestId,
      cwd: talk ? "" : proj!.path,
      title: "",
      model: options.activeModel(),
      yolo: sessOpts.access === "full",
      options: sessOpts,
    });
  }

  // Open a centered Harness Assistant draft without creating a session on the
  // host until the user actually sends their first message.
  function createHarnessAssistantSession(source?: HarnessStarterSource) {
    activePresence.noteActivity();
    if (!hosts.activeHostId()) {
      notice.toast("Connect a host first", "err");
      return;
    }
    if (!relay.wsOpen() || !isHostOnline()) {
      notice.toast("Host is offline. Reconnect before opening Harness Assistant.", "err");
      return;
    }
    if (creatingSession()) return;
    if (settings.showConfigModal()) {
      settings.cancelSettings();
    }
    closeMenus();
    if (mainView() !== "chat") {
      setMainView("chat");
    }
    if (overlaySidebar()) {
      setSidebarOpen(false);
    }

    const starterSource: HarnessStarterSource = source ?? "settings";
    restoringSessionId = "";
    const prevSessionId = untrack(activeSessionId);
    if (voice.isActive()) voice.cancel();
    else voice.clearReveal();
    childInspector.close();
    swarm.closePane();
    options.resetPendingChoice();
    options.setEffortPreviewing(false);
    transcript.resetForSession();
    if (prevSessionId) {
      invalidateWidgetSources(prevSessionId);
    }
    turnChanges.reset();
    setLiveSessionAttention(null);

    const remembered = options.getLastLocalSelection() || mirror.configDoc()?.lastSelection;
    const catalog = gatewayModels();
    const currentModel = options.activeModel();
    const model =
      (currentModel && (catalog.length === 0 || catalog.some((m) => m.id === currentModel))
        ? currentModel
        : "") ||
      (remembered?.model && catalog.some((m) => m.id === remembered.model) ? remembered.model : "") ||
      catalog[0]?.id ||
      "";
    const effort = normalizeEffort(options.effort() || remembered?.effort || "") || "medium";
    const access =
      options.approvalMode() === "yolo"
        ? resolveDefaultAccess(mirror.configDoc()?.settings)
        : options.accessMode();

    batch(() => {
      setActiveChildSession(null);
      setActiveChildParentId("");
      setLiveCreatedSession(null);
      setHarnessStarterState(null);
      setDraftHarnessSource(starterSource);
      setDraftKind("harness_assistant");
      setDraftMode(true);
      setActiveSessionId("");
    });

    try {
      const hid = hosts.activeHostId();
      if (hid) {
        restoredHostId = hid;
        clearTimeout(restoreTimeout);
        restoreTimeout = undefined;
        localStorage.setItem(`llmgw-rc-session:${hid}`, "new");
      }
    } catch {}

    composer.clearAttachments();
    composer.setInputPrompt("");
    if (model) options.setActiveModel(model);
    options.applyOptions({
      effort,
      mode: "agentic",
      access,
    });
    options.applyApprovalMode("ask");
    options.applySessionSkills({
      harness_assistant: { priority: 0, active: true, usable: "inherit" },
    });
    if (composerCollapsed()) {
      setComposerCollapsed(false);
    }
    requestAnimationFrame(() => {
      document.querySelector<HTMLTextAreaElement>("#rc-composer")?.focus();
    });
  }

  async function deleteSession(id: string, e?: MouseEvent) {
    e?.stopPropagation();
    const ok = await modals.showConfirm({
      title: "Delete conversation?",
      message: "This conversation will be permanently deleted from the host.\n\nThis action cannot be undone.",
      confirmText: "Delete",
      danger: true,
    });
    if (ok) relay.send({ type: "delete_session", sessionId: id });
  }

  /** Removes local leftovers of a session (and its child/worker descendants) that vanished from the mirror. */
  function purgeSessionTrace(id: string) {
    const descendantIds = new Set<string>();
    for (const child of subagents.subagentsOf(id)) {
      if (child.sessionId) descendantIds.add(child.sessionId);
    }
    const sw = swarm.swarmOf(id);
    if (sw) {
      for (const member of sw.members) {
        if (member.conversationId && member.conversationId !== id) {
          descendantIds.add(member.conversationId);
        }
      }
    }
    const inspected = childInspector.inspectedSessionId();
    if (
      inspected &&
      (id === activeSessionId() ||
        id === rootSessionId() ||
        inspected === id ||
        descendantIds.has(inspected))
    ) {
      childInspector.close();
    }
    const allIds = [id, ...descendantIds];
    const hid = hosts.activeHostId();
    for (const sid of allIds) {
      transcript.purgeSession(sid);
      background.purgeSession(sid);
      review.purgeSessionFiles(sid);
      queue.purgeQueue(sid);
      invalidateWidgetSources(sid);
      sharedBlobUrlCache.evictSession(sid);
    }
    subagents.purgeSession(id);
    swarm.purgeSession(id);
    goal.purgeSession(id);
    mirror.clearSessionTitleOverride(hid, id);
    // Local drafts (composer + inline edits) live only in this browser:
    // drop them together with the session trace (including child/worker descendants).
    try {
      const keys: string[] = [];
      for (let i = 0; i < localStorage.length; i++) {
        const k = localStorage.key(i);
        if (!k) continue;
        for (const sid of allIds) {
          if (k === `llmgw-draft:${hid}:${sid}` || k.startsWith(`llmgw-edit:${hid}:${sid}:`)) {
            keys.push(k);
            break;
          }
        }
      }
      for (const k of keys) localStorage.removeItem(k);
    } catch {}
  }

  // --- Message dispatcher (delegation by domain) ---
  // The daemon speaks two dialects on the wire: Anthropic-style blocks
  // ({type:"text"|"tool_use"|"tool_result"}) and raw Go structs
  // ({text}, {id,name,arguments}, {call_id,content,is_error},
  // {reasoning_id,summary}, {mime_type,data}). Parse both (utils/wire,
  // transcript/updaters).
  function handleIncomingMessage(msg: DaemonMessage) {
    const replyId = (msg as { id?: unknown }).id;
    if (typeof replyId === "number" && inFlightPullClocks.has(replyId)) {
      const req = inFlightPullClocks.get(replyId)!;
      const replyCol = (msg as { collection?: unknown }).collection;
      if (msg.hostId === req.hostId && (typeof replyCol !== "string" || replyCol === req.collection)) {
        inFlightPullClocks.delete(replyId);
        if (
          req.hostId === hosts.activeHostId() &&
          Array.isArray((msg as { items?: unknown }).items) &&
          !(msg as { error?: unknown }).error &&
          msg.type !== "error"
        ) {
          confirmedPullClocks[req.collection] = Math.max(confirmedPullClocks[req.collection], req.clockAtSend);
          if (req.collection === "config") {
            const c0 = (msg as { items?: any[] }).items?.[0];
            const pulledSaved = c0 ? (c0.lastSelection ?? c0.last_selection) : undefined;
            if (pulledSaved !== undefined) {
              const curSaved = untrack(() => mirror.configDoc()?.lastSelection);
              if (curSaved === undefined || options.matchesDraftChoice(pulledSaved, curSaved)) {
                options.reconcileSavedSelection(curSaved ?? pulledSaved);
              }
            }
          }
        }
      }
    }
    // SignalDB sync protocol messages (pull responses / change pings) are
    // owned by the data layer; everything else is event-driven below.
    if (mirror.dataLayer.handleMessage(msg)) return;
    // Turn-end notifier sees every host/session (any-host coverage),
    // before the foreground-only filter below.
    turnNotify.noteMessage(msg);
    // The relay fans out every host; foreground events belong to the selected host only.
    if (msg.type !== "host_status" && msg.hostId && msg.hostId !== hosts.activeHostId()) return;
    if (settings.handleSettingsMessage(msg)) return;
    if (
      msg.type === "error" &&
      msg.message === "Remote host is offline" &&
      (msg.replyTo === "get_secrets" ||
        msg.replyTo === "set_secrets" ||
        msg.replyTo === "secrets_setup" ||
        msg.replyTo === "secrets_unlock" ||
        msg.replyTo === "secrets_lock" ||
        msg.replyTo === "secrets_change_password" ||
        msg.replyTo === "secrets_recover" ||
        msg.replyTo === "secrets_reset" ||
        msg.replyTo === "secrets_key_exchange" ||
        msg.replyTo === "secrets_sealed")
    ) {
      hosts.markActiveHostOffline();
    }
    if (plugins.handleMessage(msg)) return;
    if (apps.handleMessage(msg as unknown as Record<string, unknown>)) return;
    if (msg.type === "secrets_unlock_required") {
      plugins.noteSecretsLockedFromDaemon();
      const reason = msg.reason === "tool" ? "tool" : "prompt";
      const secretNames = Array.isArray(msg.secretNames)
        ? msg.secretNames.filter((s): s is string => typeof s === "string" && s.trim().length > 0)
        : [];
      const cur = untrack(secretUnlockRequest);
      if (
        !cur ||
        (reason === "tool" && cur.requestId !== msg.requestId)
      ) {
        if (cur && secretUnlockResolver) {
          dismissSecretUnlockLocal();
        }
        setSecretUnlockRequest({
          reason,
          secretNames,
          ...(typeof msg.toolName === "string" && msg.toolName ? { toolName: msg.toolName } : {}),
          ...(typeof msg.requestId === "string" && msg.requestId ? { requestId: msg.requestId } : {}),
          ...(typeof msg.sessionId === "string" && msg.sessionId ? { sessionId: msg.sessionId } : {}),
        });
      }
      return;
    }
    if (msg.type === "secrets_unlock_resolved") {
      const cur = untrack(secretUnlockRequest);
      if (cur && (!msg.requestId || !cur.requestId || cur.requestId === msg.requestId)) {
        if (msg.outcome === "unlocked") handleSecretUnlockSucceeded();
        else dismissSecretUnlockLocal();
      }
      return;
    }
    // Intercept inspected-child session_data/session_content/agent_event/session_status
    // BEFORE transcript.noteSessionDataRequestGuard so parent transcript never touches them.
    if (childInspector.handleMessage(msg)) return;
    if (swarm.handleMessage(msg)) return;
    if (goal.handleMessage(msg)) return;
    if ((msg as { type?: string }).type === "system_notice") {
      const sn = msg as {
        sessionId?: unknown;
        parentSessionId?: unknown;
        rootSessionId?: unknown;
        agentName?: unknown;
        agentRole?: unknown;
        text?: unknown;
        message?: unknown;
        level?: unknown;
      };
      const curSid = activeSessionId();
      const noticeSid = typeof sn.sessionId === "string" ? sn.sessionId.trim() : "";
      const noticeParent = typeof sn.parentSessionId === "string" ? sn.parentSessionId.trim() : "";
      const noticeRoot = typeof sn.rootSessionId === "string" ? sn.rootSessionId.trim() : "";
      const matchesActive =
        !noticeSid ||
        noticeSid === curSid ||
        (Boolean(curSid) && (noticeParent === curSid || noticeRoot === curSid));
      if (!matchesActive) {
        return;
      }
      const rawText =
        typeof sn.text === "string" && sn.text.trim()
          ? sn.text.trim()
          : typeof sn.message === "string" && sn.message.trim()
            ? sn.message.trim()
            : "";
      if (rawText) {
        let text = rawText
          .replace(/^#{1,6}\s+/gm, "")
          .replace(/\*\*([^*]+)\*\*/g, "$1")
          .replace(/`([^`]+)`/g, "$1")
          .replace(/\r?\n+/g, " · ")
          .replace(/\s{2,}/g, " ")
          .trim();
        if (text && noticeSid && curSid && noticeSid !== curSid) {
          const agentLabel =
            (typeof sn.agentName === "string" && sn.agentName.trim()) ||
            (typeof sn.agentRole === "string" && sn.agentRole.trim()) ||
            "Subagent";
          text = `${agentLabel}: ${text}`;
        }
        const level = typeof sn.level === "string" ? sn.level.toLowerCase() : "";
        const kind: "ok" | "err" =
          level === "warn" ||
          level === "warning" ||
          level === "error" ||
          level === "err" ||
          /\b(?:timed out|cancelled|canceled|failed|blocked|stopped as blocked|maximum Judge round limit)\b/i.test(
            text,
          )
            ? "err"
            : "ok";
        if (text) notice.toast(text, kind);
      }
      return;
    }
    switch (msg.type) {
      case "relay_connected":
        break;
      case "host_status": {
        if (msg.hostId) {
          if (msg.status === "online") {
            syncedOnlineHosts.add(msg.hostId);
            const onlineHid = msg.hostId;
            mirror.dataLayer.storeFor(onlineHid).syncAll().then(() => {
              if (hosts.activeHostId() === onlineHid && isHostOnline()) setHostSyncSettled(onlineHid);
            }).catch((e) => console.warn("[rc-sync] syncAll:", e));
            if (msg.hostId === hosts.activeHostId() && activeSessionId()) {
              if (isChildView()) ensureChildSubscribed(activeSessionId(), true);
              transcript.fetchSession(activeSessionId());
              childInspector.resubscribe();
              const rSid = rootSessionId();
              if (rSid) swarm.fetchSwarm(rSid);
            }
          } else {
            syncedOnlineHosts.delete(msg.hostId);
            if (hosts.activeHostId() === msg.hostId) setHostSyncSettled("");
          }
        }
        // The overlay reads host status directly (updating = naive
        // updater owns the host). No per-host frozen flag needed.
        hosts.noteHostStatus(msg.hostId, msg.status);
        break;
      }

      // NOTE: sessions/projects/config lists never arrive as events — the
      // SignalDB sync owns them (daemon change ping → pull → collection).
      // The events below are action acks that drive local continuation.

      case "session_forked": {
        if (!transcript.forking() || !transcript.forkAckMatches(msg) || !msg.session?.id) break;
        transcript.noteForkSessionResult(msg);
        mirror.dataLayer.storeFor(hosts.activeHostId()).syncAll().catch((e) => console.warn("[rc-sync] syncAll:", e));
        selectSession(msg.session.id);
        setLiveCreatedSession(normalizeSession(msg.session, hosts.activeHostId()));
        if (msg.session.skills) options.applySessionSkills(msg.session.skills);
        if (msg.resent) {
          transcript.setSessionStatus("running");
        } else {
          notice.toast("Switched to forked conversation", "ok");
        }
        break;
      }
      case "session_created": {
        if (!creatingSession() || msg.requestId !== creationRequestId) break;
        const r = msg.session;
        if (!r?.id) break;
        const wasHarnessCreate =
          pendingCreateKind === "harness_assistant" || isHarnessAssistantSession(r);
        const starterSrc = pendingHarnessSource;
        pendingCreateKind = "normal";
        const hid = hosts.activeHostId();
        const prevSessionId = untrack(activeSessionId);
        closeMenus();
        options.setEffortPreviewing(false);
        setCreatingSession(false);
        if (wasHarnessCreate) {
          const firstDraft = composer.inputPrompt();
          if (voice.isActive()) voice.cancel();
          else voice.clearReveal();
          childInspector.close();
          swarm.closePane();
          options.resetPendingChoice();
          transcript.resetForSession();
          if (prevSessionId && prevSessionId !== r.id) {
            invalidateWidgetSources(prevSessionId);
          }
          turnChanges.reset();
          const normalized = normalizeSession(
            {
              ...r,
              kind:
                (r as any).kind ??
                (r as any).sessionKind ??
                (r as any).session_kind ??
                "harness_assistant",
              options: {
                ...(r.options || {}),
                mode: "agentic",
              },
              skills: r.skills ?? {
                harness_assistant: { priority: 0, active: true, usable: "inherit" },
              },
            },
            hid,
          );
          batch(() => {
            setActiveChildSession(null);
            setActiveChildParentId("");
            setLiveCreatedSession(normalized);
            setDraftKind("normal");
            setDraftMode(false);
            setLiveSessionAttention(null);
            setActiveSessionId(r.id);
            setHarnessStarterState({ sessionId: r.id, source: starterSrc });
          });
          if (mainView() !== "chat") setMainView("chat");
          try {
            if (hid) {
              localStorage.setItem(`llmgw-rc-session:${hid}`, r.id);
              localStorage.removeItem(`llmgw-draft:${hid}:harness_assistant`);
            }
          } catch {}
          composer.setInputPrompt(firstDraft);
          if (normalized.model) options.setActiveModel(normalized.model);
          options.applyOptions(
            normalized.options || {
              effort: options.effort(),
              mode: "agentic",
              access: resolveDefaultAccess(mirror.configDoc()?.settings),
            },
          );
          options.applyApprovalMode(normalized.approvalMode);
          options.applySessionSkills(normalized.skills);
          const homeProj = mirror.projects().find((p) => p.protected);
          if (homeProj) {
            if (projects.sidebarView() !== "projects") {
              projects.setSidebarView("projects");
            }
            if (!projects.isProjectExpanded(homeProj)) {
              projects.toggleProjectExpanded(homeProj.id);
            }
          }
          if (hid) {
            mirror.dataLayer.storeFor(hid).syncAll().catch((e) => console.warn("[rc-sync] syncAll:", e));
          }
          if (composerCollapsed()) {
            setComposerCollapsed(false);
          }
          // Attachments stay in the draft until upload succeeds on this new session.
          void composer.sendPrompt();
          break;
        }
        setDraftMode(false);
        setLiveSessionAttention(null);
        const firstDraft = composer.inputPrompt();
        setActiveSessionId(r.id);
        try {
          if (hid) localStorage.setItem(`llmgw-rc-session:${hid}`, r.id);
        } catch {}
        composer.setInputPrompt(firstDraft);
        try { localStorage.removeItem(`llmgw-draft:${hid}:new`); } catch {}
        options.applyOptions(options.getLastLocalSelection() || r.options);
        if (r.approvalMode) options.applyApprovalMode(r.approvalMode);
        options.applySessionSkills(r.skills);
        // Attachments stay in the draft until upload succeeds on this new session.
        voice.clearReveal();
        void composer.sendPrompt();
        break;
      }
      case "project_created": {
        const p = projects.noteProjectCreated(msg);
        if (!p) break;
        mirror.dataLayer.storeFor(hosts.activeHostId()).syncAll().catch((e) => console.warn("[rc-sync] syncAll:", e));
        break;
      }
      case "folders": {
        projects.noteFolders(msg);
        break;
      }
      case "project_files": {
        projectFiles.noteProjectFiles(msg);
        break;
      }
      case "session_file_data": {
        review.noteSessionFileData(msg);
        break;
      }
      case "session_file_chunk": {
        review.noteSessionFileChunk(msg);
        break;
      }
      case "turn_file_changes": {
        // Single event for both states: live=true while the turn runs
        // (balloon floats above the composer), live=false once finished
        // (balloon sits below its turn). The frontend only reads changes.
        if (msg.sessionId && msg.sessionId === activeSessionId() && msg.balloon) {
          turnChanges.noteBalloon(msg.balloon, msg.live === true);
        }
        break;
      }
      case "turn_changes": {
        if (msg.sessionId && msg.sessionId === activeSessionId()) {
          turnChanges.noteTurnChanges(msg);
        }
        break;
      }

      case "attachment_uploaded": {
        const a = msg.attachment;
        if (!a?.id) break;
        if (msg.sessionId) review.addSessionFile(msg.sessionId, a);
        composer.noteAttachmentUploaded(msg.requestId, a, msg.sessionId);
        transcript.editAttachments.noteAttachmentUploaded(msg.requestId, a, msg.sessionId);
        queue.editDraft.noteAttachmentUploaded(msg.requestId, a, msg.sessionId);
        break;
      }

      case "search_results": {
        projects.noteSearchResults(msg);
        break;
      }

      case "notice": {
        if (msg.message) {
          const level = (msg.level || "").toLowerCase();
          const explicitErr = level === "warn" || level === "warning" || level === "error" || level === "err";
          const explicitOk = level === "ok" || level === "info" || level === "success";
          const inferredErr =
            !explicitOk &&
            /\b(?:not enough|failed|cannot|unable)\b|(?<!\b(?:0|no|zero)\s)\berrors?\b/i.test(msg.message);
          const kind: "ok" | "err" = explicitErr || inferredErr ? "err" : "ok";
          notice.toast(msg.message, kind);
        }
        break;
      }

      case "file_matches": {
        composer.mentions.noteMatches(msg);
        transcript.editMentions.noteMatches(msg);
        break;
      }
      case "attachment_data": {
        review.noteAttachmentData(msg);
        break;
      }

      case "widget_data": {
        noteWidgetData(msg);
        break;
      }

      case "session_renamed": {
        if (msg.sessionId && typeof msg.title === "string" && msg.title.trim()) {
          mirror.patchSessionTitle(msg.hostId || hosts.activeHostId(), msg.sessionId, msg.title);
        }
        break;
      }

      case "session_data": {
        if (transcript.noteSessionDataRequestGuard(msg.requestId)) break;
        // Historic full-record shape; render it like session_content.
        const r = msg.session;
        if (!r) break;
        const sid = r.id || msg.sessionId;
        if (sid) {
          const atts = r.attachments || r.Attachments || [];
          review.noteSessionFiles(sid, atts);
          queue.noteQueue(sid, r.queue);
          if (r.bgTasks) background.noteSessionTasks(r.bgTasks, sid);
          const rawSubagents = (msg as any).subagents ?? (r as any).subagents;
          if (Array.isArray(rawSubagents)) subagents.noteSessionSubagents(sid, rawSubagents);
          const snapKind = (r as any).kind ?? (r as any).sessionKind ?? (r as any).session_kind;
          if (!isChildSessionKind(snapKind)) {
            goal.noteSessionSnapshot(sid, (r as any).goal);
          }
        }
        if (sid && sid === activeSessionId()) {
          const wasRestoring = restoringSessionId === sid;
          if (wasRestoring) restoringSessionId = "";
          if (wasRestoring && !appsView() && isAppBuilderSession(r)) {
            startNewConversation(undefined, { preserveView: true });
            break;
          }
          const rawKind = (r as any).kind ?? (r as any).sessionKind ?? (r as any).session_kind;
          if (isChildSessionKind(rawKind) || isChildView()) {
            const prevChild = untrack(activeChildSession);
            const normalized = normalizeSession(r, msg.hostId || hosts.activeHostId());
            const inferredParent =
              normalized.parentSessionId ||
              prevChild?.parentSessionId ||
              untrack(activeChildParentId) ||
              undefined;
            const inferredRoot =
              normalized.rootSessionId ||
              prevChild?.rootSessionId ||
              inferredParent ||
              undefined;
            setActiveChildSession({
              ...normalized,
              kind: normalized.kind ?? prevChild?.kind ?? "subagent",
              parentSessionId: inferredParent,
              rootSessionId: inferredRoot,
              swarmId: normalized.swarmId ?? prevChild?.swarmId,
              agentName: normalized.agentName ?? prevChild?.agentName,
              agentRole: normalized.agentRole ?? prevChild?.agentRole,
              agentProfile: normalized.agentProfile ?? prevChild?.agentProfile,
              workspaceMode: normalized.workspaceMode ?? prevChild?.workspaceMode,
              sourceCwd: normalized.sourceCwd ?? prevChild?.sourceCwd,
              swarmKilled: normalized.swarmKilled ?? prevChild?.swarmKilled,
              subagentKilled: normalized.subagentKilled ?? prevChild?.subagentKilled,
              depth: normalized.depth ?? prevChild?.depth,
            });
            if (inferredRoot && !untrack(activeChildParentId)) {
              setActiveChildParentId(inferredRoot);
            }
            if (inferredRoot) {
              if (!r.pendingApproval) {
                subagents.clearChildApprovals(inferredRoot, [sid]);
                swarm.noteMemberApprovalResolved(sid);
              } else {
                subagents.noteChildApprovalRequest({
                  ...(r.pendingApproval as Record<string, unknown>),
                  type: "tool_approval_request",
                  sessionId: sid,
                  parentSessionId: inferredParent || inferredRoot,
                  rootSessionId: inferredRoot,
                } as Extract<DaemonMessage, { type: "tool_approval_request" }>);
              }
            }
          } else if (!mirror.sessions().some((s) => s.id === sid)) {
            setLiveCreatedSession(normalizeSession(r, msg.hostId || hosts.activeHostId()));
          }
          const rawAttSeq = (r as any).attentionSeq ?? (r as any).attention_seq;
          const rawSeenSeq = (r as any).seenSeq ?? (r as any).seen_seq;
          const rawAttKind = (r as any).attentionKind ?? (r as any).attention_kind;
          setLiveSessionAttention({
            hostId: msg.hostId || hosts.activeHostId(),
            sessionId: sid,
            attentionSeq: typeof rawAttSeq === "number" && Number.isFinite(rawAttSeq) && rawAttSeq > 0 ? Math.floor(rawAttSeq) : undefined,
            seenSeq: typeof rawSeenSeq === "number" && Number.isFinite(rawSeenSeq) && rawSeenSeq > 0 ? Math.floor(rawSeenSeq) : undefined,
            attentionKind: normalizeAttentionKind(rawAttKind),
          });
          const catalog = gatewayModels();
          const modelIds = catalog.map((m) => m.id);
          const fallbackModelId = catalog[0]?.id || "";
          options.reconcileLiveSelection(sid, r.model, r.options, modelIds, fallbackModelId, r.updatedAt);
          options.applyLiveSessionSkills(sid, r.skills, r.approvalMode, r.updatedAt);
          transcript.applySnapshot(
            sid,
            r,
            () => {
              turnChanges.applySnapshot(r);
            },
            { requestId: msg.requestId },
          );
        }
        break;
      }

      case "session_truncated": {
        // Authoritative tail cut after edit/regenerate (daemon broadcast).
        const keep = typeof msg.keepIndex === "number" ? msg.keepIndex : -1;
        transcript.handleTruncated(msg.sessionId, keep, msg.transcript, () => turnChanges.dropAbove(keep));
        break;
      }
      case "session_content": {
        if (msg.sessionId !== activeSessionId()) break;
        if (restoringSessionId === msg.sessionId) restoringSessionId = "";
        if ((msg as any).page) {
          transcript.noteHistoryPage(
            msg.messages || [],
            (msg as any).history,
            (msg as any).requestId,
            () => {
              if ((msg as any).fileBalloons) turnChanges.noteHistoryBalloons((msg as any).fileBalloons);
            },
            (msg as any).direction,
          );
          break;
        }
        // Tail events (end-of-turn tail, edit/slash/truncate tail,
        // single-message notice) carry the same history cursor as
        // session_data: replace the authoritative tail and retain older pages.
        if ((msg as any).bgTasks) background.noteSessionTasks((msg as any).bgTasks, msg.sessionId);
        // Full tail refresh (e.g. after a transient WS reconnect): invalidate
        // cached widget sources so any widget edited while disconnected re-fetches.
        invalidateWidgetSources(msg.sessionId);
        transcript.applySessionContent(msg.sessionId, msg.messages || [], msg.compaction, (msg as any).history, msg);
        break;
      }

      case "blob_data": {
        sharedBlobUrlCache.noteBlobData(msg as any);
        break;
      }

      case "session_image_data": {
        sharedBlobUrlCache.noteSessionImageData(msg as any);
        break;
      }

      case "bg_task_registered":
      case "bg_task_finished": {
        background.noteSessionTaskEvent(msg);
        break;
      }

      case "subagent_registered":
      case "subagent_update":
      case "subagent_finished": {
        subagents.noteSubagentEvent(msg);
        break;
      }

      case "subagent_action_result": {
        subagents.noteActionResult(msg);
        break;
      }

      case "discard_and_resend_result":
      case "edit_message_result": {
        // Atomic resend/save ACK: on ok the daemon committed the operation;
        // transcript replacement still arrives through its ordered events.
        // On error the user's edit text stays on screen.
        transcript.noteResendResult(msg);
        break;
      }
      case "fork_and_resend_result": {
        if (!transcript.noteForkAndResendResult(msg)) break;
        if (msg.ok && msg.newSessionId) {
          mirror.dataLayer.storeFor(hosts.activeHostId()).syncAll().catch(() => {});
          selectSession(msg.newSessionId);
        }
        break;
      }

      case "daemon_update": {
        // Per-host: the relay fans out every host, but the foreground
        // filter above already dropped other hosts — msg.hostId is ours.
        // Persisted lifecycle (pending/updating/done/failed) survives
        // F5 + reconnect + host switch; the daemon stays the source of
        // truth for versions, the hook owns the per-host lifecycle.
        const hid = (msg as any).hostId || hosts.activeHostId();
        daemonUpdate.noteUpdate(hid, msg);
        break;
      }

      case "update_failed": {
        daemonUpdate.noteFailed((msg as any).hostId || hosts.activeHostId(), String((msg as any).reason ?? "unknown error"));
        break;
      }
      case "update_done": {
        daemonUpdate.noteDone((msg as any).hostId || hosts.activeHostId(), String((msg as any).version ?? ""));
        break;
      }

      case "bg_output": {
        // Live stream: glued after the session tail in the bg card.
        // Scoped by sessionId so a stale chunk never lands on the open session.
        if (typeof msg.jobId === "string") background.noteOutput(
          msg.jobId,
          typeof msg.text === "string" ? msg.text : "",
          msg.sessionId,
          typeof (msg as any).fromByte === "number" ? (msg as any).fromByte : (typeof (msg as any).from === "number" ? (msg as any).from : undefined),
          typeof (msg as any).seq === "number" ? (msg as any).seq : undefined,
          typeof (msg as any).totalBytes === "number" ? (msg as any).totalBytes : undefined,
          typeof (msg as any).fromByte === "number",
        );
        break;
      }

      case "session_queue": {
        queue.noteQueue(msg.sessionId, msg.queue);
        break;
      }

      case "session_status": {
        if (
          pendingDiscardReloadSid &&
          pendingDiscardReloadSid === msg.sessionId &&
          msg.status === "running" &&
          msg.turn?.status !== "cancelling"
        ) {
          const sid = pendingDiscardReloadSid;
          pendingDiscardReloadSid = null;
          reloadSessionFromDaemon(sid);
        }
        transcript.handleStatusEvent(msg);
        break;
      }

      case "session_compacted": {
        const sid = msg.sessionId;
        if (sid !== activeSessionId()) break;
        transcript.clearCompacting();
        transcript.applySessionContent(sid, msg.messages || [], msg.compaction, (msg as any).history, {...msg, applyMetadata: () => {
        transcript.setSessionContexts((prev) => ({ ...prev, [sid]: msg.context ?? null }));
        if (msg.usage) transcript.applyUsage(sid, msg.usage, null);
        }});
        break;
      }

      case "workspace_status": {
        workspace.noteWorkspaceStatus(msg);
        break;
      }
      case "question_request": {
        if (msg.sessionId === activeSessionId()) transcript.showQuestion(msg.question);
        break;
      }
      case "question_resolved": {
        transcript.noteQuestionResolved(msg.sessionId, msg.questionId);
        break;
      }
      case "question_error": {
        transcript.noteQuestionError(msg.sessionId, msg.questionId, msg.message);
        break;
      }
      case "tool_approval_request": {
        const tracked = subagents.noteChildApprovalRequest(msg);
        if (!tracked || msg.sessionId === activeSessionId()) {
          transcript.noteApprovalRequest(msg);
        }
        break;
      }
      case "approval_resolved": {
        const subHandled = subagents.noteApprovalResolved(msg.sessionId, msg.callId, msg.error);
        if (msg.sessionId) {
          swarm.noteMemberApprovalResolved(msg.sessionId);
        }
        transcript.noteApprovalResolved(msg.sessionId, msg.callId, subHandled ? undefined : msg.error);
        break;
      }
      case "convert_request": {
        convert.handleConvertRequest(msg);
        break;
      }
      case "convert_resolved": {
        break;
      }

      case "agent_event": {
        if (msg.sessionId !== activeSessionId()) break;
        if (pendingDiscardReloadSid && pendingDiscardReloadSid === msg.sessionId && msg.event?.type === "turn_start") {
          const sid = pendingDiscardReloadSid;
          pendingDiscardReloadSid = null;
          reloadSessionFromDaemon(sid);
        }
        // Widget STORE changes (widget_set / widget_edit — read-only tools
        // must not invalidate anything) drop the cached source of the one
        // widget they touched, so a fence referencing that id re-publishes
        // with the fresh source on the next render.
        if (msg.event?.type === "tool_call") {
          const ev = msg.event as any;
          const evName = String(ev.name || "");
          if (evName === "widget_set" || evName === "widget_edit") {
            let wid = "";
            const a = ev.args;
            if (a && typeof a === "object" && typeof (a as any).id === "string") wid = (a as any).id;
            else if (typeof a === "string") {
              try {
                const p = JSON.parse(a);
                if (p && typeof p.id === "string") wid = p.id;
              } catch {}
            }
            widgetToolCalls.set(String(ev.id), wid);
          }
        } else if (msg.event?.type === "tool_result" && widgetToolCalls.has(String((msg.event as any).id))) {
          const ev = msg.event as any;
          const toolId = String(ev.id);
          let wid = widgetToolCalls.get(toolId) || "";
          widgetToolCalls.delete(toolId);
          // The tool result carries the authoritative widget id (Details.id).
          const det = ev.details;
          if ((!det || typeof det !== "object" || typeof (det as any).id !== "string") && typeof det === "string") {
            try {
              const p = JSON.parse(det);
              if (p && typeof p.id === "string") wid = p.id;
            } catch {}
          } else if (det && typeof det === "object" && typeof (det as any).id === "string") {
            wid = (det as any).id;
          }
          invalidateWidgetSources(msg.sessionId, wid || undefined);
        }
        transcript.handleAgentEvent(msg.sessionId, msg.event, msg.transcript);
        break;
      }

      case "prompt_accepted": {
        composer.notePromptReply(msg.requestId, undefined, {
          queued: msg.queued,
          delivery: msg.delivery,
          interrupting: msg.interrupting,
        });
        break;
      }
      case "error": {
        if (
          composer.notePromptReply(
            msg.requestId,
            msg.message || msg.error || "Could not send message",
            false,
            msg.code === "secrets_locked",
          )
        )
          break;
        if (msg.requestId === creationRequestId) {
          pendingCreateKind = "normal";
          setCreatingSession(false);
        }
        if (projects.isFolderRequest(msg.requestId)) { projects.noteFolderRequestFailed(); projects.setFolderLoading(false); projects.setFolderError(msg.message || "Could not browse folders"); break; }
        if (msg.replyTo === "browse_project_files" || projectFiles.isProjectFilesRequest(msg.requestId)) {
          if (msg.message === "Remote host is offline") hosts.markActiveHostOffline();
          projectFiles.failProjectFiles(
            msg.requestId,
            msg.message === "Remote host is offline"
              ? "The host went offline. Reconnect to browse project files."
              : msg.message || "Could not browse project files",
          );
          break;
        }
        if (msg.replyTo === "get_session_file" || review.isSessionFileRequest(msg.requestId)) {
          if (msg.message === "Remote host is offline") hosts.markActiveHostOffline();
          review.failPreview(
            msg.requestId,
            msg.message === "Remote host is offline"
              ? "The host went offline. Reconnect to view this file."
              : msg.message || "Could not open file",
          );
          break;
        }
        if (msg.replyTo === "get_widget") {
          const isOffline = msg.message === "Remote host is offline";
          if (isOffline) hosts.markActiveHostOffline();
          failWidgetFetch(msg.requestId, isOffline ? "offline" : "busy");
          break;
        }
        if (msg.requestId && failWidgetFetch(msg.requestId, msg.message === "Remote host is offline" ? "offline" : "busy")) {
          if (msg.message === "Remote host is offline") hosts.markActiveHostOffline();
          break;
        }
        if (projects.isProjectCreation(msg.requestId)) {
          projects.setCreatingProject(false);
          if (projects.showNewProjectModal()) { projects.setFolderError(msg.message || "Could not create project"); break; }
        }
        if (transcript.forkAckMatches(msg)) {
          transcript.clearForkRequest();
          transcript.setForking(false);
        }
        if (msg.sessionId && msg.sessionId !== activeSessionId()) break;
        if (transcript.editAttachments.failUpload(msg.requestId, msg.message || "Upload failed")) break;
        if (queue.editDraft.failUpload(msg.requestId, msg.message || "Upload failed")) break;
        if (review.failPreview(msg.requestId, msg.message || "Preview failed")) break;
        if (composer.failUpload(msg.requestId, msg.message || "Upload failed")) break;
        // replyTo is emitted by the GATEWAY relay on its offline/updating
        // errors (relay.ts:222,246) — the daemon's own error emitter has no
        // replyTo (audit bug 51 is daemon-side only).
        if (msg.replyTo === "create_session") {
          pendingCreateKind = "normal";
          setCreatingSession(false);
        }
        if (msg.message === "Remote host is offline") {
          hosts.markActiveHostOffline();
          if (msg.replyTo === "browse_folders") { projects.noteFolderRequestFailed(); projects.setFolderLoading(false); projects.setFolderError("The host went offline. Reconnect to browse its folders."); }
          break;
        }
        // Sync pulls on an offline host are expected background noise.
        if (msg.replyTo === "pull") break;

        if (msg.message === "Session not found") {
          const isForeignReq = Boolean(msg.requestId && !localRequestIds.has(msg.requestId));
          if (msg.requestId) localRequestIds.delete(msg.requestId);
          // Relay fans out all daemon messages for this host to every tab:
          // ignore foreign-client "Session not found" errors (including
          // empty-sessionId errors like ws_server.go:2663) or errors when we
          // have no active session open.
          if (isForeignReq || (!msg.sessionId && !activeSessionId())) break;
          // If an optimistic saved-session restore failed because the session
          // was deleted on the daemon, silently return to a fresh draft.
          if (restoringSessionId && (!msg.sessionId || msg.sessionId === restoringSessionId)) {
            restoringSessionId = "";
            startNewConversation(undefined, { preserveView: true });
            break;
          }
        } else if (msg.requestId) {
          localRequestIds.delete(msg.requestId);
        }

        transcript.clearCompacting();
        notice.toast(msg.message || "Host returned an error", "err");
        if (activeSessionId()) transcript.fetchSession(activeSessionId());
        break;
      }
    }
  }

  function effortPickerBody(onOpenModelPicker?: () => void) {
    return (
      <EffortPickerBody
        effort={options.effort}
        effortPreviewing={options.effortPreviewing}
        activeModelName={activeModelName}
        autoFocus={!isMobile()}
        onEffortPreviewChange={(active) => {
          options.setEffortPreviewing(active);
        }}
        onEffortPreview={(lvl) => {
          options.setEffort(lvl);
        }}
        onEffortCommit={(lvl) => {
          options.setEffort(lvl);
          options.configureSession();
        }}
        onOpenModelPicker={
          onOpenModelPicker ??
          (() => {
            batch(() => {
              setModelFromEffort(true);
              setEffortMenuOpen(false);
              setModelMenuOpen(true);
            });
          })
        }
      />
    );
  }

  /** Session choices, also remembered by the daemon for the next draft. */
  function modelPickerBody(withBackToEffort = false) {
    return (
      <ModelPickerBody
        models={gatewayModels}
        filtered={filteredGatewayModels}
        filter={modelFilter}
        setFilter={setModelFilter}
        activeModelId={options.activeModel}
        autoFocus={!isMobile()}
        onBackToEffort={
          withBackToEffort && modelFromEffort()
            ? () => {
                batch(() => {
                  setModelMenuOpen(false);
                  setEffortMenuOpen(true);
                });
              }
            : undefined
        }
        onPick={(id) => {
          const changed = options.activeModel() !== id;
          options.setActiveModel(id);
          if (changed) options.configureSession();
          setModelMenuOpen(false);
          composer.setAddContextOpen(false);
        }}
        onRefresh={async () => {
          await loadGatewayModels();
        }}
      />
    );
  }

  // Mount logic
  onMount(() => {
    // Post-update reload toast (set by noteDone before location.reload;
    // consumed once here so no stale notice survives to the next update).
    daemonUpdate.consumePostReloadToast();
    void Promise.allSettled([loadGatewayModels(), hosts.loadHosts()]).then(() => {
      if (!relay.isDisposed() && hosts.hosts().length === 0) modals.generatePairingToken({ silent: true });
    });
    // Optional deep-link into Plugins view (#/code?view=plugins&tab=mcps&server=<id>&plugin=<dir>).
    try {
      const rawHash = location.hash || "";
      const qIdx = rawHash.indexOf("?");
      if (qIdx >= 0) {
        const params = new URLSearchParams(rawHash.slice(qIdx + 1));
        if (params.get("view") === "plugins") {
          const tabParam = params.get("tab");
          const tab: PluginsRouteState["tab"] =
            tabParam === "mcps" || tabParam === "skills" || tabParam === "secrets"
              ? tabParam
              : "plugins";
          const serverId = params.get("server") || undefined;
          const pluginDir = params.get("plugin") || undefined;
          const scopeParam = params.get("scope");
          const pluginScope: PluginScope | undefined =
            scopeParam === "builtin" || scopeParam === "global" || scopeParam === "workspace"
              ? scopeParam
              : undefined;
          const pluginWorkspacePath = params.get("workspace") || undefined;
          openPluginsView({
            tab: serverId ? "mcps" : tab,
            ...(serverId ? { mcpServerId: serverId } : {}),
            ...(pluginDir
              ? {
                  pluginDir,
                  pluginScope: pluginScope ?? (pluginWorkspacePath ? "workspace" : "global"),
                  ...(pluginWorkspacePath ? { pluginWorkspacePath } : {}),
                }
              : {}),
          });
        } else if (params.get("view") === "apps") {
          const appId = params.get("app") || "";
          const modeParam = params.get("mode");
          openAppsView({
            appId,
            viewMode: modeParam === "session" && appId ? "session" : "app",
            inspectorOpen: false,
            inspectorTab: "status",
            draftNew: false,
          });
        }
      }
    } catch {}
    // Sidebar starts closed on mobile or narrow (<768px) viewports.
    if (overlaySidebar()) setSidebarOpen(false);
    // The html.mobile flag (web/index.html) tracks resize/orientationchange
    // itself; isMobile follows it via the MutationObserver in
    // createMobileFlag — no window resize handler needed here.
    // Shortcuts: Ctrl/Cmd+K search, Ctrl/Cmd+N new conversation (chatbot).
    // Esc cascades: menus -> overlay drawer -> history -> editor -> preview -> confirm.
    const onKey = (e: KeyboardEvent) => {
      const mod = e.ctrlKey || e.metaKey;
      const modalBlocking = () =>
        Boolean(
          document.querySelector('[role="dialog"]:not([data-state="closing"]):not([data-floatmenu])') ||
            modals.confirmState() ||
            modals.choiceState(),
        );
      if (mod && e.key.toLowerCase() === "k") {
        if (modalBlocking()) return;
        e.preventDefault();
        setHistoryView((prev) => !prev);
        return;
      }
      if (mod && e.key.toLowerCase() === "n") {
        if (modalBlocking()) return;
        e.preventDefault();
        startNewConversation();
        return;
      }
      if (
        e.key === "Enter" &&
        !e.isComposing &&
        !e.shiftKey &&
        !e.altKey &&
        !e.ctrlKey &&
        !e.metaKey &&
        voice.state() === "listening"
      ) {
        const target = e.target as HTMLElement | null;
        if (target && target.closest("button, a, [role='button'], [role='menuitem']")) {
          return;
        }
        e.preventDefault();
        voice.confirm();
        return;
      }
      if (e.key === "Escape") {
        if (e.defaultPrevented) return;
        if (voice.isActive()) {
          e.preventDefault();
          voice.cancel();
          return;
        }
        if (document.querySelector('[role="dialog"]:not([data-state="closing"]):not([data-floatmenu])')) return;
        if (document.querySelector("[data-floatmenu]")) {
          closeMenus();
          return;
        }
        if (sidebarOpen() && projects.renamingId() !== null) {
          e.preventDefault();
          projects.setRenamingId(null);
          return;
        }
        if (sidebarOpen() && projects.selectionMode()) {
          e.preventDefault();
          projects.exitSelectionMode();
          return;
        }
        if (overlaySidebar() && sidebarOpen()) {
          e.preventDefault();
          setSidebarOpen(false);
          return;
        }
        if (modals.confirmState()) {
          modals.confirmState()?.resolve(false);
          modals.setConfirmState(null);
          return;
        }
        if (transcript.editingMsgIdx() != null) {
          e.preventDefault();
          transcript.cancelEditMsg();
          return;
        }
        if (queue.editingQueueId() != null) {
          e.preventDefault();
          queue.setEditingQueueId(null);
          queue.editDraft.clearAttachments();
          return;
        }
        if (goal.editing()) {
          e.preventDefault();
          goal.closeEdit();
          return;
        }
        if (goal.drawerOpen()) {
          e.preventDefault();
          goal.closeDetails();
          return;
        }
        if (imageLightbox.isOpen()) {
          e.preventDefault();
          imageLightbox.closeLightbox();
          return;
        }
        if (review.previewFile()) {
          e.preventDefault();
          review.closePreviewFile();
          return;
        }
        if (projectFiles.showProjectFilesModal()) {
          e.preventDefault();
          projectFiles.closeProjectFiles();
          return;
        }
        if (swarm.lightboxIndex() !== null) {
          e.preventDefault();
          swarm.closeLightbox();
          return;
        }
        if (swarm.inspectedMemberName() !== null) {
          e.preventDefault();
          swarm.closeMemberInspector();
          return;
        }
        if (swarm.paneOpen()) {
          e.preventDefault();
          swarm.closePane();
          return;
        }
        if (appFullscreen()) {
          e.preventDefault();
          setAppFullscreen(false);
          return;
        }
        if (historyView()) {
          e.preventDefault();
          setHistoryView(false);
          return;
        }
        if (pluginsView()) {
          const active = document.activeElement as HTMLElement | null;
          if (
            active &&
            (active.tagName === "INPUT" ||
              active.tagName === "TEXTAREA" ||
              active.tagName === "SELECT" ||
              active.isContentEditable)
          ) {
            active.blur();
            return;
          }
          e.preventDefault();
          if (pluginsMcpDrillOpen()) stepBackPluginMcp();
          else if (pluginsDetailOpen()) closePluginsDetail();
          else setPluginsView(false);
          return;
        }
        if (appsView()) {
          const active = document.activeElement as HTMLElement | null;
          if (
            active &&
            (active.tagName === "INPUT" ||
              active.tagName === "TEXTAREA" ||
              active.tagName === "SELECT" ||
              active.isContentEditable)
          ) {
            active.blur();
            return;
          }
          e.preventDefault();
          const cur = appsRoute();
          if (cur.inspectorOpen) {
            setAppsRoute((prev) => ({ ...prev, inspectorOpen: false }));
          } else if (cur.appId && cur.viewMode === "session") {
            setAppsRoute((prev) => ({ ...prev, viewMode: "app" }));
          } else if (cur.appId || cur.draftNew) {
            openAppsView();
          } else {
            setAppsView(false);
          }
          return;
        }
        closeMenus();
      }
    };
    window.addEventListener("keydown", onKey);
    onCleanup(() => window.removeEventListener("keydown", onKey));
  });

  let prevHostId = "";
  createEffect(() => {
    const hid = hosts.activeHostId();
    const switchingHosts = Boolean(prevHostId && prevHostId !== hid);
    prevHostId = hid;
    clearTimeout(restoreTimeout);
    restoreTimeout = undefined;
    restoredHostId = "";
    restoringSessionId = "";
    setHostSyncSettled("");
    localRequestIds.clear();
    knownSessionIds = new Set();
    knownAppIds = new Set();
    {
      // Switching hosts swaps the whole world: nothing from the previous
      // daemon may bleed through (frontend = dumb monitor).
      untrack(() => {
        closeMenus();
        causalClock = 0;
        confirmedPullClocks.sessions = 0;
        confirmedPullClocks.config = 0;
        inFlightPullClocks.clear();
        options.resetPending();
        options.resetSkillState();
        transcript.clearForkRequest(); transcript.setForking(false);
        setDraftKind("normal");
        setDraftMode(true);
        pendingCreateKind = "normal";
        setCreatingSession(false);
        creationRequestId = "";
        setLiveCreatedSession(null);
        setHarnessStarterState(null);
        turnChanges.reset();
        transcript.resetForSession();
        transcript.resetCaches();
        background.reset();
        childInspector.close();
        subagents.reset();
        swarm.reset();
        goal.reset();
        if (switchingHosts) {
          plugins.reset();
          apps.reset();
          setAppFullscreen(false);
          setClearAppConvOpen(false);
          setAppsRoute({
            appId: "",
            viewMode: "app",
            inspectorOpen: false,
            inspectorTab: "status",
            draftNew: false,
          });
          dismissSecretUnlockLocal();
          closePluginsDetail();
        }
        sharedBlobUrlCache.clear();
        setLiveSessionAttention(null);
        setActiveChildSession(null);
        setActiveChildParentId("");
        setActiveSessionId("");
        projects.setActiveProjectId("");
        composer.clearAttachments();
        relay.resetBackoff();
        mirror.dataLayer.disconnect();
        relay.connect(hid);
      });
    }
  });

  createEffect(() => {
    const id = projects.pendingProjectId();
    if (id && mirror.projects().some((p) => p.id === id)) untrack(() => {
      projects.setPendingProjectId("");
      if (draftMode() && !isHarnessDraft()) projects.setActiveProjectId(id);
      else startNewConversation(id);
    });
  });

  createEffect(() => {
    const list = mirror.projects();
    if (list.length === 0) {
      if (projects.activeProjectId()) projects.setActiveProjectId("");
      return;
    }
    if (!list.some((p) => p.id === projects.activeProjectId())) {
      const fallback = projects.newestSessionProjectId();
      projects.setActiveProjectId(list.some((p) => p.id === fallback) ? fallback : list[0].id);
    }
  });

  // A conversation that vanished from the mirror (deleted here or on
  // another device) must leave no trace: close the transcript, purge its
  // usage/files/draft leftovers and drop it from bulk selection.
  let knownSessionIds = new Set<string>();
  createEffect(() => {
    const cur = new Set(mirror.sessions().map((s) => s.id));
    for (const id of knownSessionIds) {
      if (cur.has(id)) continue;
      purgeSessionTrace(id);
      if (activeSessionId() === id || (isChildView() && rootSessionId() === id)) {
        setActiveChildSession(null);
        setActiveChildParentId("");
        startNewConversation(undefined, { preserveView: true });
      }
      projects.dropVanishedSession(id);
    }
    knownSessionIds = cur;
  });

  // Restore saved session from localStorage (wait for initial sync before falling back)
  createEffect(() => {
    const hid = hosts.activeHostId();
    if (!hid) return;
    if (restoredHostId === hid) return;
    // Track online status while restore is still pending so offline -> online
    // transitions (or delayed host list loads) re-attempt restore cleanly.
    void isHostOnline();

    let saved: string | null = null;
    try {
      saved = localStorage.getItem(`llmgw-rc-session:${hid}`);
    } catch {}

    if (!saved || saved === "new") {
      restoredHostId = hid;
      clearTimeout(restoreTimeout);
      restoreTimeout = undefined;
      startNewConversation(undefined, { preserveView: true });
      return;
    }

    const all = mirror.sessions();
    const matchedSaved = all.find((s) => s.id === saved);
    if (isAppBuilderSession(matchedSaved) || apps.apps().some((a) => a.sessionId === saved)) {
      restoredHostId = hid;
      restoringSessionId = "";
      clearTimeout(restoreTimeout);
      restoreTimeout = undefined;
      startNewConversation(undefined, { preserveView: true });
      return;
    }
    if (matchedSaved) {
      restoredHostId = hid;
      restoringSessionId = "";
      clearTimeout(restoreTimeout);
      restoreTimeout = undefined;
      selectSession(saved, undefined, { preserveView: true });
      return;
    }

    let cancelled = false;
    onCleanup(() => {
      cancelled = true;
      clearTimeout(restoreTimeout);
      restoreTimeout = undefined;
    });

    const st = mirror.store();
    if (st) {
      void st.sessions.isReady().then(() => {
        if (cancelled || restoredHostId === hid) return;
        const fresh = mirror.sessions();
        const found = fresh.find((s) => s.id === saved);
        if (isAppBuilderSession(found) || apps.apps().some((a) => a.sessionId === saved)) {
          restoredHostId = hid;
          restoringSessionId = "";
          clearTimeout(restoreTimeout);
          restoreTimeout = undefined;
          startNewConversation(undefined, { preserveView: true });
        } else if (found) {
          restoredHostId = hid;
          restoringSessionId = "";
          clearTimeout(restoreTimeout);
          restoreTimeout = undefined;
          selectSession(saved, undefined, { preserveView: true });
        } else if (
          !isHostOnline() &&
          hosts.hosts().length > 0 &&
          relay.connectionState() === "disconnected"
        ) {
          // Host is offline and IndexedDB has no copy of `saved`: open draft
          // view WITHOUT wiping localStorage so reconnect restores cleanly.
          clearTimeout(restoreTimeout);
          restoreTimeout = undefined;
          startNewConversation(undefined, { preserveView: true, preserveSavedSession: true });
        }
      });
    }

    clearTimeout(restoreTimeout);
    restoreTimeout = setTimeout(() => {
      if (cancelled || restoredHostId === hid) return;
      const fresh = mirror.sessions();
      const found = fresh.find((s) => s.id === saved);
      if (isAppBuilderSession(found) || apps.apps().some((a) => a.sessionId === saved)) {
        restoredHostId = hid;
        restoringSessionId = "";
        startNewConversation(undefined, { preserveView: true });
      } else if (found) {
        restoredHostId = hid;
        restoringSessionId = "";
        selectSession(saved, undefined, { preserveView: true });
      } else if (isHostOnline() && relay.wsOpen()) {
        // Host is online & connected: probe `saved` directly instead of
        // destructively wiping localStorage to "new".
        restoredHostId = hid;
        restoringSessionId = saved;
        selectSession(saved, undefined, { preserveView: true });
      } else if (isHostOnline() && hostSyncSettled() === hid && fresh.length > 0) {
        restoredHostId = hid;
        startNewConversation(undefined, { preserveView: true, preserveSavedSession: true });
      } else {
        // Still syncing/connecting or offline: show draft without overwriting localStorage.
        startNewConversation(undefined, { preserveView: true, preserveSavedSession: true });
      }
    }, 12000);
  });

  // Sync active session state (todosOpen, options) from mirror to UI
  createEffect(() => {
    if (isChildView()) return;
    const s = activeSession();
    const catalog = gatewayModels();
    if (!s) return;
    if (typeof s.todosOpen === "boolean") {
      transcript.applyTodosOpenFromRemote(s.todosOpen);
    }
    if (s.model || s.options) {
      options.reconcileMirrorSelection(
        s.id,
        s.model,
        s.options,
        catalog.map((m) => m.id),
        catalog[0]?.id || "",
        { rowRef: s, updatedAt: s.updatedAt },
      );
    }
    options.applyMirrorSessionSkills(s.id, s.skills, s.approvalMode, { rowRef: s, updatedAt: s.updatedAt });
  });

  createEffect(() => {
    const catalog = gatewayModels();
    const saved = mirror.configDoc()?.lastSelection;
    void resolveDefaultAccess(mirror.configDoc()?.settings);
    void settings.skillsLoaded();
    void settings.savedSkills();
    const selection = options.reconcileSavedSelection(saved);
    if (activeSessionId()) return;
    if (isHarnessDraft()) {
      untrack(() => {
        if (!options.activeModel() && catalog.length > 0) {
          const fallback = catalog.find((m) => m.id === selection?.model)?.id || catalog[0]?.id || "";
          if (fallback) options.setActiveModel(fallback);
        }
        options.ensureSelection();
      });
      return;
    }
    untrack(() => {
      options.setActiveModel(catalog.find((m) => m.id === selection?.model)?.id || catalog[0]?.id || "");
      options.applyOptions(selection);
      // Draft bootstrap (same as startNewConversation): the remembered
      // primary skill seeds a draft nobody settled yet; an in-draft pick is
      // never undone by a later config refresh.
      options.resetDraftSkills(selection, false);
    });
  });

  // Auto-poll hosts while waiting for initial daemon pairing
  createEffect(() => {
    if (hosts.hosts().length === 0 || modals.showPairModal()) {
      const interval = setInterval(() => {
        hosts.loadHosts();
      }, 3000);
      onCleanup(() => clearInterval(interval));
    }
  });

  // Close popover menus on outside click / Escape.
  function closeMenus() {
    options.setModeMenuOpen(false);
    options.setAccessMenuOpen(false);
    hosts.setHostMenuOpen(false);
    projects.setNewProjectMenuOpen(false);
    composer.setAddContextOpen(false);
    setEffortMenuOpen(false);
    setModelMenuOpen(false);
    projects.setProjectMenuOpen(false);
    setUsageOpen(false);
    projects.setSessionMenu(null);
    projects.setProjectMenu(null);
    composer.mentions.dismiss();
    transcript.editMentions.dismiss();
    goal.closeDetails();
    if (composer.slashMatches().length > 0) {
      composer.dismissSlash();
    }
  }

  createBackNavigation({
    readState: () => ({
      hostsCount: hosts.hosts().length,
      hasPairingData: modals.pairingData() !== null,
      overlaySidebar: overlaySidebar(),
      updating: isActiveHostUpdating(),
      sidebarOpen: sidebarOpen(),
      historyView: historyView(),
      pluginsView: pluginsView() || appsView(),
      pluginsDetailOpen: pluginsView()
        ? pluginsDetailOpen()
        : appsView()
          ? Boolean(appsRoute().appId || appsRoute().draftNew)
          : false,
      pluginsMcpDrillOpen: pluginsView()
        ? pluginsMcpDrillOpen()
        : appsView()
          ? Boolean(appsRoute().inspectorOpen || (appsRoute().appId && appsRoute().viewMode === "session"))
          : false,
      selectionMode: projects.selectionMode(),
      renamingId: projects.renamingId(),
      editingMsgIdx: transcript.editingMsgIdx(),
      editingQueueId: queue.editingQueueId(),
      childSessionOpen: isChildView(),
      swarmPaneOpen: swarm.paneOpen(),
      swarmInspectorOpen: swarm.inspectedMemberName() !== null,
      swarmLightboxOpen: swarm.lightboxIndex() !== null,
      fullscreenWidget: hasFullscreenWidget() || appFullscreen(),
      showConfigModal: settings.showConfigModal(),
      showNewProjectModal: projects.showNewProjectModal(),
      folderNavDepth: projects.folderNavStack().length,
      showPairModal: modals.showPairModal(),
      showInstallPluginModal: plugins.showInstallPluginModal(),
      showEditMcpModal: plugins.mcpModal() !== null,
      showEditSkillModal: plugins.editingSkill() !== null,
      showStartGoalModal: goal.startModalOpen(),
      showPluginFolderModal: plugins.showPluginFolderModal(),
      showProjectFilesModal: projectFiles.showProjectFilesModal(),
      projectFilesNavDepth: projectFiles.projectFilesNavStack().length,
      hasPreviewFile: review.previewFile() !== null,
      imageLightboxOpen: imageLightbox.isOpen(),
      hasChoiceModal: modals.choiceState() !== null,
      hasConfirmModal: modals.confirmState() !== null,
      modeMenuOpen: options.modeMenuOpen(),
      accessMenuOpen: options.accessMenuOpen(),
      hostMenuOpen: hosts.hostMenuOpen(),
      newProjectMenuOpen: projects.newProjectMenuOpen(),
      addContextOpen: composer.addContextOpen(),
      isMobile: isMobile(),
      addContextSubView: composer.addContextSubView(),
      effortMenuOpen: effortMenuOpen(),
      modelMenuOpen: modelMenuOpen(),
      modelFromEffort: modelFromEffort(),
      projectMenuOpen: projects.projectMenuOpen(),
      usageOpen: usageOpen(),
      hasSessionMenu: projects.sessionMenu() !== null,
      hasProjectMenu: projects.projectMenu() !== null,
      mentionsOpen: composer.mentions.open(),
      editMentionsOpen: transcript.editMentions.open(),
      slashOpen: composer.slashMatches().length > 0,
      voiceActive: voice.isActive(),
    }),
    actions: {
      clearPairingData: () => modals.setPairingData(null),
      openSidebar: () => setSidebarOpen(true),
      closeSidebar: () => setSidebarOpen(false),
      closeHistoryView: () => setHistoryView(false),
      openHistoryView: () => setHistoryView(true),
      closePluginsView: () => {
        if (appsView()) setAppsView(false);
        else setPluginsView(false);
      },
      openPluginsView: () => openPluginsView(),
      closePluginsDetail: () => {
        if (appsView()) openAppsView();
        else closePluginsDetail();
      },
      stepBackPluginMcp: () => {
        if (appsView()) {
          if (appsRoute().inspectorOpen) {
            setAppsRoute((prev) => ({ ...prev, inspectorOpen: false }));
          } else {
            setAppsRoute((prev) => ({ ...prev, viewMode: "app" }));
          }
          return;
        }
        stepBackPluginMcp();
      },
      exitSelectionMode: () => projects.exitSelectionMode(),
      cancelRename: () => projects.setRenamingId(null),
      cancelEditMsg: () => transcript.cancelEditMsg(),
      cancelEditQueue: () => {
        queue.setEditingQueueId(null);
        queue.editDraft.clearAttachments();
      },
      returnToParentSession: () => returnToParentSession(),
      closeSwarmPane: () => swarm.closePane(),
      closeSwarmInspector: () => swarm.closeMemberInspector(),
      closeSwarmLightbox: () => swarm.closeLightbox(),
      closeFullscreenWidget: () => {
        if (appFullscreen()) {
          setAppFullscreen(false);
          return;
        }
        closeTopFullscreenWidget();
      },
      closeSettingsModal: () => {
        if (settings.savingSettings()) return false;
        settings.cancelSettings();
        return !settings.showConfigModal();
      },
      openSettingsModal: () => {
        batch(() => {
          settings.openSettings();
          if (settings.showConfigModal() && overlaySidebar()) setSidebarOpen(false);
        });
        return settings.showConfigModal();
      },
      closeNewProjectModal: () => projects.setShowNewProjectModal(false),
      stepBackNewProjectFolder: () => {
        projects.stepBackFolder();
      },
      closePairModal: () => modals.setShowPairModal(false),
      closeInstallPluginModal: () => plugins.closeInstallPluginModal(),
      closeEditMcpModal: () => plugins.closeEditMcpModal(),
      closeEditSkillModal: () => plugins.closeEditSkillModal(),
      closeStartGoalModal: () => goal.closeStartModal(),
      closePluginFolderModal: () => plugins.closePluginFolderBrowser(),
      closeProjectFilesModal: () => projectFiles.closeProjectFiles(),
      stepBackProjectFilesFolder: () => {
        projectFiles.stepBackProjectFilesFolder();
      },
      closePreviewModal: () => review.closePreviewFile(),
      closeImageLightbox: () => imageLightbox.closeLightbox(),
      cancelChoiceModal: () => modals.choiceState()?.resolve(null),
      cancelConfirmModal: () => {
        modals.confirmState()?.resolve(false);
        modals.setConfirmState(null);
      },
      closeModeMenu: () => options.setModeMenuOpen(false),
      closeAccessMenu: () => options.setAccessMenuOpen(false),
      closeHostMenu: () => hosts.setHostMenuOpen(false),
      closeNewProjectMenu: () => projects.setNewProjectMenuOpen(false),
      closeAddContextMenu: () => composer.setAddContextOpen(false),
      setAddContextSubView: (view) => composer.setAddContextSubView(view),
      closeEffortMenu: () => setEffortMenuOpen(false),
      closeModelMenu: () => setModelMenuOpen(false),
      closeModelAndEffortMenus: () => {
        batch(() => {
          setModelFromEffort(false);
          setModelMenuOpen(false);
          setEffortMenuOpen(false);
        });
      },
      stepBackModelToEffort: () => {
        batch(() => {
          setModelMenuOpen(false);
          setEffortMenuOpen(true);
        });
      },
      closeProjectPickerMenu: () => projects.setProjectMenuOpen(false),
      closeUsageMenu: () => setUsageOpen(false),
      closeSessionContextMenu: () => projects.setSessionMenu(null),
      closeProjectActionsMenu: () => projects.setProjectMenu(null),
      dismissMentions: () => composer.mentions.dismiss(),
      dismissEditMentions: () => transcript.editMentions.dismiss(),
      dismissSlash: () => composer.dismissSlash(),
      cancelVoice: () => voice.cancel(),
    },
  });

  // --- Contexts (the page assembles from hooks; components
  // consume per slice — without prop-drilling) ---
  const hostValue: HostCtxValue = {
    ...hosts,
    connectionState: relay.connectionState,
    wsOpen,
    send: (payload) => relay.send(payload),
    hostHasUnread: (hostId) => sessionAttention.hostHasUnread(hostId),
    anyOtherHostHasUnread: sessionAttention.anyOtherHostHasUnread,
  };
  const sessionValue: SessionCtxValue = {
    ...projects,
    sessions: mirror.sessions,
    projects: mirror.projects,
    activeSession,
    currentProject,
    activeSessionId,
    isHarnessAssistant,
    harnessStarterSource,
    createHarnessAssistantSession,
    isChildView,
    rootSessionId,
    parentSession,
    openChildSession,
    returnToParentSession,
    draftMode,
    creatingSession,
    selectSession,
    startNewConversation,
    deleteSession,
    isSessionUnread: (s) => !isAppBuilderSession(s) && sessionAttention.isSessionUnread(s),
    sessionAttentionLabel: (s) => sessionAttention.labelForSession(s),
    pendingProjectId: projects.pendingProjectId,
    setPendingProjectId: projects.setPendingProjectId,
    newestSessionProjectId: projects.newestSessionProjectId,
    workspace: workspace.workspace,
    workspaceBlocked: workspace.workspaceBlocked,
    workspacePath: workspace.workspacePath,
    workspaceState: workspace.workspaceState,
    checkWorkspace: workspace.checkWorkspace,
    newProjBtn,
    projBtn,
  };
  const transcriptValue: TranscriptCtxValue = {
    ...transcript,
    saveEditMsg: (idx, m) => transcript.saveEditMsg(idx, m, options.activeModel, options.sessionOptions),
    regenerateMsg: (idx) => transcript.regenerateMsg(idx, options.activeModel, options.sessionOptions),
  };
  const composerValue: ComposerCtxValue = {
    ...composer,
    sendPrompt: () => {
      activePresence.noteActivity();
      voice.clearReveal();
      return composer.sendPrompt();
    },
    sendGoalPrompt: (text: string, sendOpts?: { prefilledDraft?: string }) => {
      activePresence.noteActivity();
      voice.clearReveal();
      return composer.sendGoalPrompt(text, sendOpts);
    },
    activeModel: options.activeModel,
    activeModelName,
    models: gatewayModels,
    refreshModels: loadGatewayModels,
    effort: options.effort,
    agentMode: options.agentMode,
    setAgentMode: options.setAgentMode,
    selectedSkills: options.selectedSkills,
    setSelectedSkills: options.setSelectedSkills,
    syncSkills: options.syncSkills,
    pendingMode: options.pendingMode,
    approvalMode: options.approvalMode,
    skillUsables: options.skillUsables,
    accessMode: options.accessMode,
    setAccessMode: options.setAccessMode,
    isFullAccess: options.isFullAccess,
    modeMenuOpen: options.modeMenuOpen,
    setModeMenuOpen: options.setModeMenuOpen,
    accessMenuOpen: options.accessMenuOpen,
    setAccessMenuOpen: options.setAccessMenuOpen,
    modeBtn: options.modeBtn,
    accessBtn: options.accessBtn,
    configureSession: options.configureSession,
    effortPickerBody,
    modelPickerBody,
    modelFilter,
    setModelFilter,
    activeContext,
    addBtn,
    modelBtn,
  };
  const modalValue: ModalCtxValue = {
    ...modals,
    ...review,
    ...projectFiles,
    ...settings,
    lightboxOpen: imageLightbox.isOpen,
    lightboxItems: imageLightbox.items,
    lightboxIndex: imageLightbox.index,
    lightboxCompareEnabled: imageLightbox.compareEnabled,
    lightboxDataSwarm: imageLightbox.dataSwarmLightbox,
    openLightbox: imageLightbox.openLightbox,
    setLightboxIndex: imageLightbox.setIndex,
    closeLightbox: imageLightbox.closeLightbox,
    openSettings: (sectionId) => {
      batch(() => {
        settings.openSettings(sectionId);
        if (settings.showConfigModal() && overlaySidebar()) setSidebarOpen(false);
      });
    },
  };
  const subagentsValue: SubagentsCtxValue = {
    ...subagents,
    inspector: childInspector,
  };
  const uiValue: UICtxValue = {
    ...notice,
    daemonUpdate,
    turnNotify,
    pushSub,
    anyOnlineHostHasUnread: sessionAttention.anyOnlineHostHasUnread,
    sidebarOpen,
    setSidebarOpen,
    isMobile,
    historyView,
    setHistoryView,
    pluginsView,
    setPluginsView,
    openPluginsView,
    pluginsRoute,
    setPluginsRoute,
    appsView,
    setAppsView,
    openAppsView,
    appsRoute,
    setAppsRoute,
    closeSidebarOnMobile,
    closeMenus,
    verboseChat,
    setVerboseChat,
    hideToolMessages,
    setHideToolMessages,
    convWidth,
    setConvWidth,
    convWidthClass,
    composerCollapsed,
    setComposerCollapsed,
    toggleComposerCollapsed,
    effortMenuOpen,
    setEffortMenuOpen,
    modelMenuOpen,
    setModelMenuOpen,
    modelFromEffort,
    setModelFromEffort,
    usageOpen,
    setUsageOpen,
    contextBtn,
  };

  return (
    <VoiceProvider value={voice}>
    <RemoteCodeProvider
      host={hostValue}
      session={sessionValue}
      transcript={transcriptValue}
      turnChanges={turnChanges}
      composer={composerValue}
      queue={queue}
      background={background}
      subagents={subagentsValue}
      swarm={swarm}
      goal={goal}
      plugins={plugins}
      apps={apps}
      modal={modalValue}
      ui={uiValue}
    >
    <WorkspaceShell>
      {/* Main Workspace Layout or Connect Host Onboarding */}
      <Show
        when={hosts.hosts().length > 0}
        fallback={<Onboarding />}
      >
        <WorkspaceLayout
          sidebar={<WorkspaceSidebar />}
          rightPane={<SwarmPane />}
          header={
            <Show when={isAppWorkspaceActive()} fallback={<WorkspaceHeader />}>
              <AppWorkspaceHeader
                fullscreen={appFullscreen()}
                onToggleFullscreen={() => setAppFullscreen((v) => !v)}
                onRequestClearConversation={() => setClearAppConvOpen(true)}
              />
            </Show>
          }
        >
          <TranscriptView
            appFullscreen={appFullscreen}
            onExitAppFullscreen={() => setAppFullscreen(false)}
          />
          <Composer />
        </WorkspaceLayout>
      </Show>

      <AppInspectorDrawer onRequestClearConversation={() => setClearAppConvOpen(true)} />
      <ClearAppConversationDialog
        open={clearAppConvOpen()}
        app={activeAppRecord()}
        onClose={() => setClearAppConvOpen(false)}
      />

      <NewProjectModal />
      <ProjectFilesModal />
      <PreviewModal />
      <GlobalImageLightbox />
      <ChoiceModal />
      <ConfirmModal />
      <SecretVaultUnlockModal
        request={secretUnlockRequest()}
        onUnlocked={handleSecretUnlockSucceeded}
        onCancel={handleSecretUnlockCancelled}
        onResetComplete={handleSecretUnlockResetComplete}
      />
      <PairModal />
      <SettingsModal />
      <InstallPluginModal />
      <EditMcpServerModal />
      <EditSkillModal />
      <StartGoalModal />
      <UpdateFreezeOverlay />
    </WorkspaceShell>
    </RemoteCodeProvider>
    </VoiceProvider>
  );
}
