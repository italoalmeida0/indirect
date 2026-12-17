import { createSignal } from "solid-js";
import { render } from "solid-js/web";
import { createComposer } from "../../web/src/indirect-code/hooks/useComposer";
import { createTranscript } from "../../web/src/indirect-code/hooks/useTranscript";
import { createReview } from "../../web/src/indirect-code/hooks/useReview";
import { createSessionOptions } from "../../web/src/indirect-code/hooks/useSessionOptions";
import { createProjects } from "../../web/src/indirect-code/hooks/useProjects";
import { ToolbarContext } from "../../web/src/indirect-code/components/composer/ToolbarContext";
import { ToolbarModel } from "../../web/src/indirect-code/components/composer/ToolbarModel";
import { ToolbarSend } from "../../web/src/indirect-code/components/composer/ToolbarSend";
import { ComposerFooter } from "../../web/src/indirect-code/components/composer/ComposerFooter";
import { ComposerInput } from "../../web/src/indirect-code/components/composer/ComposerInput";
import { WorkspaceSidebar } from "../../web/src/indirect-code/components/WorkspaceSidebar";
import { ConfirmButton } from "../../web/src/ds/components/overlay";
import { RemoteCodeProvider } from "../../web/src/indirect-code/ctx";
import { allBaseSkillNames, baseMode, effectiveBaseSkills } from "../../web/src/indirect-code/utils/modeSkills";
import type { SkillConfig } from "../../web/src/indirect-code/types";

const api: any = { commands: [], notices: [], pluginsOpened: [] };
(window as any).modeSkillsUI = api;
render(() => {
  const [sid, setSid] = createSignal("");
  const [draftMode, setDraftMode] = createSignal(true);
  const [official, setOfficial] = createSignal<Record<string, SkillConfig>>({});
  const [loaded, setLoaded] = createSignal(false);
  const [skillErrors, setSkillErrors] = createSignal<string[]>([]);
  const [pluginErrors, setPluginErrors] = createSignal(0);
  const [isMobile, setMobile] = createSignal(false);
  const [lastSelection, setLastSelection] = createSignal<any>(undefined);
  const send = (command: any) => {
    api.commands.push(command);
  };
  const baseSession = { hostId: "host-a", model: "m", status: "idle", pinned: false, createdAt: 1 };
  const [sessions] = createSignal<any[]>([
    { ...baseSession, id: "talk-1", cwd: "/home/tester", title: "Talk about cats", updatedAt: 300, options: { effort: "medium", mode: "talk", skills: [], access: "full" }, skills: { talk: { priority: 1, active: true, usable: "" } } },
    { ...baseSession, id: "talk-2", cwd: "/home/tester", title: "Talk about rust", updatedAt: 200, options: { effort: "medium", mode: "talk", skills: [], access: "full" }, skills: { talk: { priority: 1, active: true, usable: "" } } },
    { ...baseSession, id: "agent-1", cwd: "/work/proj", title: "Build the thing", updatedAt: 100, options: { effort: "medium", mode: "agentic", skills: [], access: "ask" }, skills: { build: { priority: 1, active: true, usable: "" } } },
    // Rich session: extra skill with a usable override + a yolo approval
    // mode, used to prove a fresh draft does not inherit any of it.
    { ...baseSession, id: "agent-rich", cwd: "/work/proj", title: "Rich session", updatedAt: 150, options: { effort: "medium", mode: "agentic", skills: [], access: "ask" }, approvalMode: "yolo", skills: { build: { priority: 1, active: true, usable: "" }, custom: { priority: 2, active: true, usable: "yolo" } } },
  ]);
  const [projectsList] = createSignal<any[]>([
    { id: "home", hostId: "host-a", name: "Home", path: "/home/tester", createdAt: 1, protected: true },
    { id: "p1", hostId: "host-a", name: "Proj", path: "/work/proj", createdAt: 2 },
  ]);
  const opts = {
    send,
    toast: (message: string) => api.notices.push(message),
    isOpen: () => true,
    getSessionId: sid,
    getHostId: () => "host-a",
    getProjectId: () => "project",
    isHostOnline: () => true,
  };
  const t = createTranscript({
    ...opts,
    showChoice: async () => "resend",
    onTurnIdle: () => {},
    onUsageContext: () => {},
  });
  const review = createReview({
    ...opts,
    isSessionRunning: () => false,
    showConfirm: async () => true,
  });
  const projects = createProjects({
    send,
    isOpen: () => true,
    getHostId: () => "host-a",
    sessions,
    projects: projectsList,
    toast: () => {},
    showConfirm: async () => true,
    isHostOnline: () => true,
  });
  /** Mirrors IndirectCodePage.lockedSessionMode: an existing session's
   * mode is fixed; undefined in draft. */
  function lockedSessionMode(): "agentic" | "talk" | undefined {
    if (draftMode() || !sid()) return undefined;
    return baseMode(sessions().find((s) => s.id === sid())?.options?.mode || options.agentMode());
  }
  // Wired exactly like IndirectCodePage: strictly metadata-driven from official daemon skills.
  const options = createSessionOptions({
    send,
    getSessionId: sid,
    getSkill: (name) => {
      const real = official()[name];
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
    getSkillCatalog: () => official(),
    isSkillsLoaded: () => loaded(),
    listBaseSkills: () =>
      loaded()
        ? effectiveBaseSkills(official(), lockedSessionMode()).map((sk) => sk.name)
        : [],
    getAllBaseSkills: () => allBaseSkillNames(official()),
    getLockedMode: () => lockedSessionMode(),
    getMirrorSession: (id) => sessions().find((s) => s.id === id),
    getSavedSelection: () => lastSelection(),
  });
  const c = createComposer({
    ...opts,
    isDisposed: () => false,
    getModel: () => "m",
    getOptions: () => options.sessionOptions(),
    isSessionRunning: () => false,
    isWorkspaceBlocked: () => false,
    checkWorkspace: () => {},
    t,
    o: {
      configureSession: () => options.configureSession(),
      setActiveModel: () => {},
      setEffort: () => {},
      setModeMenuOpen: (open: boolean) => options.setModeMenuOpen(open),
    },
    onClearConversation: () => {},
    onBeginConversation: () => {},
    isCreatingSession: () => false,
  });
  function selectSession(id: string) {
    options.resetPending();
    setSid(id);
    setDraftMode(false);
    const sess = sessions().find((s) => s.id === id);
    if (sess) {
      options.applyOptions(sess.options);
      options.applyApprovalMode(sess.approvalMode);
      options.applySessionSkills(sess.skills);
    }
  }
  /** Mirrors IndirectCodePage.startNewConversation: the previous session's
   * skill state never carries over; the remembered selection seeds the
   * primary mode skill. */
  function startNewConversation(projectId?: string) {
    options.resetPendingChoice();
    options.setEffortPreviewing(false);
    if (projectId) projects.setActiveProjectId(projectId);
    setSid("");
    setDraftMode(true);
    const remembered = options.getLastLocalSelection() || lastSelection();
    if (remembered) options.applyOptions(remembered);
    options.resetDraftSkills(remembered);
  }
  Object.assign(api, { options, c, t, projects, setOfficial, setLoaded, setSid, setDraftMode, selectSession, draftMode, sid, setSkillErrors, setPluginErrors, setMobile, setLastSelection });
  const composerValue = {
    ...c,
    activeModel: options.activeModel,
    activeModelName: () => "m",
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
    effortPickerBody: () => <div>effort</div>,
    modelPickerBody: () => <div>models</div>,
    activeContext: () => ({ label: "0%", window: 0, percent: null }),
    addBtn: undefined,
    modelBtn: undefined,
  };
  const modalValue = { ...review, savedSkills: official, skillsLoaded: loaded, skillErrors, openSettings: () => {}, generatePairingToken: async () => {} };
  const sessionValue = {
    ...projects,
    sessions,
    projects: projectsList,
    activeSession: () => sessions().find((s) => s.id === sid()) ?? null,
    currentProject: () => projectsList()[0],
    activeSessionId: sid,
    draftMode,
    creatingSession: () => false,
    selectSession,
    startNewConversation,
    deleteSession: () => {},
    workspace: () => "ready",
    workspaceBlocked: () => false,
    workspacePath: () => "",
    workspaceState: () => "ready",
    checkWorkspace: () => {},
    newProjBtn: undefined,
    projBtn: undefined,
  };
  const hostValue = {
    hostMenuOpen: () => false,
    hostMenuAnchor: () => "",
    setHostMenuAnchor: () => {},
    setHostMenuOpen: () => {},
    activeHost: () => ({ name: "Test host", hostname: "test", status: "online" }),
    connectionState: () => "connected",
    hosts: () => [],
    activeHostId: () => "host-a",
    setActiveHostId: () => {},
    loadHosts: async () => {},
    removeHost: async () => {},
  };
  const [sidebarOpen, setSidebarOpen] = createSignal(true);
  api.setSidebarOpen = setSidebarOpen;
  const pluginsValue = {
    errorCount: () => pluginErrors() + skillErrors().length,
    warningCount: () => 0,
    activeCount: () => 0,
    attentionTone: () => (pluginErrors() + skillErrors().length > 0 ? "danger" : "none"),
    attentionLabel: () => {
      const n = pluginErrors() + skillErrors().length;
      return n === 1 ? "1 error" : `${n} errors`;
    },
  };
  const uiValue = {
    isMobile,
    closeMenus: () => {},
    effortMenuOpen: () => false,
    setEffortMenuOpen: () => {},
    modelMenuOpen: () => false,
    setModelMenuOpen: () => {},
    sidebarOpen,
    setSidebarOpen,
    setHistoryView: () => {},
    openPluginsView: (route?: any) => api.pluginsOpened.push(route ?? {}),
    closeSidebarOnMobile: () => {},
    daemonUpdate: { info: () => null, applying: () => false, apply: () => {} },
    usageOpen: () => false,
    setUsageOpen: () => {},
    contextBtn: undefined,
  };
  api.confirmCount = 0;
  return (
    <RemoteCodeProvider
      host={hostValue as any}
      session={sessionValue as any}
      transcript={t as any}
      turnChanges={{} as any}
      composer={composerValue as any}
      queue={{ queues: () => ({}), queueOf: () => [] } as any}
      background={{ jobs: () => [], sessionJobs: () => [], running: () => [], output: () => ({}), clock: () => 0 } as any}
      plugins={pluginsValue as any}
      modal={modalValue as any}
      ui={uiValue as any}
    >
      <div style={{ display: "flex", height: "100vh" }}>
        <WorkspaceSidebar />
        <div style={{ flex: "1", "min-width": "0", display: "flex", "flex-direction": "column", "justify-content": "flex-end", padding: "24px" }}>
          <div data-confirm-probe style={{ "margin-bottom": "12px" }}>
            <ConfirmButton
              label="Delete probe"
              question="Delete probe?"
              confirmLabel="Confirm delete"
              onConfirm={async () => {
                api.confirmCount += 1;
              }}
            />
          </div>
          <div class="rc-composer-toolbar flex items-center justify-between gap-1.5 min-w-0">
            <div class="flex items-center gap-1 min-w-0 flex-1">
              <ToolbarContext />
              <ToolbarModel />
            </div>
            <ToolbarSend />
          </div>
          <ComposerInput />
          <ComposerFooter />
        </div>
      </div>
    </RemoteCodeProvider>
  );
}, document.getElementById("root")!);
