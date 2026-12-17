import { createSignal, onCleanup, onMount } from "solid-js";
import { render } from "solid-js/web";
import {
  RemoteCodeProvider,
  type ComposerCtxValue,
  type HostCtxValue,
  type ModalCtxValue,
  type SessionCtxValue,
  type SubagentsCtxValue,
  type TranscriptCtxValue,
  type UICtxValue,
} from "../../web/src/indirect-code/ctx";
import type { DaemonCommand, DaemonMessage } from "../../web/src/indirect-code/daemon-protocol";
import { WorkspaceLayout, WorkspaceShell } from "../../web/src/indirect-code/IndirectCodePage";
import { WorkspaceSidebar } from "../../web/src/indirect-code/components/WorkspaceSidebar";
import { TranscriptView } from "../../web/src/indirect-code/components/TranscriptView";
import { Composer } from "../../web/src/indirect-code/components/Composer";
import { ChildTranscriptInspector } from "../../web/src/indirect-code/components/agents/ChildTranscriptInspector";
import { createSubagents } from "../../web/src/indirect-code/hooks/useSubagents";
import { createChildInspector } from "../../web/src/indirect-code/hooks/useChildInspector";
import { createBackground } from "../../web/src/indirect-code/hooks/useBackground";
import { createProjects } from "../../web/src/indirect-code/hooks/useProjects";
import { createQueue } from "../../web/src/indirect-code/hooks/useQueue";
import { createReview } from "../../web/src/indirect-code/hooks/useReview";
import { createTurnChanges } from "../../web/src/indirect-code/hooks/useTurnChanges";
import { createComposer } from "../../web/src/indirect-code/hooks/useComposer";
import { createTranscript } from "../../web/src/indirect-code/hooks/useTranscript";
import { createDaemonUpdate } from "../../web/src/indirect-code/hooks/useDaemonUpdate";
import { contextDisplay } from "../../web/src/indirect-code/context";
import { normalizeSession } from "../../web/src/indirect-code/store/sessions";
import type { Project, SessionSummary } from "../../web/src/indirect-code/types";

const sent: DaemonCommand[] = [];
(window as any).__sent = sent;

function FixtureApp() {
  const hostId = "host-1";
  const parentId = "sess-parent";
  const now = Date.now();

  const [sidebarOpen, setSidebarOpen] = createSignal(window.innerWidth >= 768);
  const [isMobile, setIsMobile] = createSignal(window.innerWidth < 768);
  const [historyView, setHistoryView] = createSignal(false);
  const [pluginsView, setPluginsView] = createSignal(false);
  const [toasts, setToasts] = createSignal<string[]>([]);

  const toast = (msg: string) => setToasts((prev) => [...prev, msg]);

  // Seed raw sessions including child/worker sessions to confirm defensive filtering
  const rawSessions = [
    normalizeSession(
      {
        id: parentId,
        cwd: "/workspace/indirect",
        title: "Harden auth & write parallel tests",
        model: "claude-sonnet-4-6",
        status: "idle",
        pinned: true,
        createdAt: now - 300_000,
        updatedAt: now - 5_000,
        kind: "main",
        subagentCount: { running: 2, total: 3, needsYou: 1 },
        options: { effort: "medium", mode: "agentic", skills: [{ name: "build" }, { name: "subagents" }], access: "ask" },
      },
      hostId,
    ),
    normalizeSession(
      {
        id: "sub-auth",
        cwd: "/workspace/indirect",
        title: "Auth Auditor",
        model: "claude-sonnet-4-6",
        status: "running",
        createdAt: now - 60_000,
        updatedAt: now - 1_000,
        kind: "subagent",
        parentSessionId: parentId,
      },
      hostId,
    ),
    normalizeSession(
      {
        id: "swarm-w1",
        cwd: "/workspace/indirect",
        title: "Worker 1",
        model: "claude-sonnet-4-6",
        status: "running",
        createdAt: now - 50_000,
        updatedAt: now - 1_000,
        kind: "swarm_worker",
        parentSessionId: parentId,
      },
      hostId,
    ),
  ];

  // Mirror defensive filter (same predicate as useMirror.ts)
  const [sessions, setSessions] = createSignal<SessionSummary[]>(
    rawSessions.filter((s) => s.kind !== "subagent" && s.kind !== "swarm_worker"),
  );
  const [projects] = createSignal<Project[]>([
    {
      id: "proj-1",
      hostId,
      name: "indirect",
      path: "/workspace/indirect",
      createdAt: now - 900_000,
      folderStatus: "available",
      trusted: true,
      trustState: "trusted",
    },
  ]);

  const send = (payload: DaemonCommand) => {
    sent.push(payload);
    // Simulate daemon replies for child inspector & action ACKs
    if (payload.type === "get_session" && payload.sessionId !== parentId) {
      queueMicrotask(() => {
        const isAuth = payload.sessionId === "sub-auth";
        childInspector.handleMessage({
          type: "session_data",
          requestId: payload.requestId,
          sessionId: payload.sessionId,
          session: {
            id: payload.sessionId,
            status: isAuth ? "running" : "idle",
            messages: [
              {
                id: `${payload.sessionId}-u0`,
                role: "user",
                content: [
                  {
                    type: "text",
                    text: isAuth
                      ? "Audit JWT verification and session cookie handling."
                      : "Write unit tests for workspace isolation.",
                  },
                ],
              },
              {
                id: `${payload.sessionId}-a1`,
                role: "assistant",
                content: [
                  {
                    type: "tool_use",
                    id: `${payload.sessionId}-t1`,
                    name: "read",
                    input: { path: isAuth ? "server/auth.ts" : "test/workspace.test.ts" },
                  },
                ],
              },
              {
                id: `${payload.sessionId}-tr1`,
                role: "tool",
                content: [
                  {
                    type: "tool_result",
                    tool_use_id: `${payload.sessionId}-t1`,
                    content: "export function verifySession() { return true; }",
                  },
                ],
              },
              {
                id: `${payload.sessionId}-a2`,
                role: "assistant",
                content: [
                  {
                    type: "text",
                    text: isAuth
                      ? "Reviewed `server/auth.ts`. Checking token rotation next."
                      : "Added 6 workspace isolation tests; all passing.",
                  },
                ],
              },
            ],
          },
        } as DaemonMessage);
      });
    } else if (
      payload.type === "cancel_subagent" ||
      payload.type === "cancel_subagents" ||
      payload.type === "steer_subagent"
    ) {
      queueMicrotask(() => {
        subagents.noteActionResult({ requestId: payload.requestId, ok: true });
      });
    }
  };

  const bg = createBackground({
    send,
    isOpen: () => true,
    getSessionId: () => parentId,
    toast,
  });

  const subagents = createSubagents({
    send,
    isOpen: () => true,
    getSessionId: () => parentId,
    toast,
  });

  const childInspector = createChildInspector({
    send,
    isOpen: () => true,
    getActiveSessionId: () => parentId,
  });

  const projectsHook = createProjects({
    send,
    isOpen: () => true,
    getHostId: () => hostId,
    sessions,
    projects,
    toast,
    showConfirm: async () => true,
    isHostOnline: () => true,
  });
  projectsHook.setActiveProjectId("proj-1");

  const transcriptHook = createTranscript({
    send,
    isOpen: () => true,
    getSessionId: () => parentId,
    getHostId: () => hostId,
    getProjectId: () => "proj-1",
    toast,
    showChoice: async () => null,
    onTurnIdle: () => {},
    onUsageContext: () => {},
  });

  const queueHook = createQueue({
    send,
    getSessionId: () => parentId,
    isOpen: () => true,
    isHostOnline: () => true,
    isSessionRunning: () => false,
    toast,
  });

  const reviewHook = createReview({
    getHostId: () => hostId,
    send,
    isOpen: () => true,
    getSessionId: () => parentId,
    isSessionRunning: () => false,
    toast,
    showConfirm: async () => true,
    isHostOnline: () => true,
  });

  const turnChangesHook = createTurnChanges({
    send,
    getSessionId: () => parentId,
  });

  const composerHook = createComposer({
    send,
    isOpen: () => true,
    isDisposed: () => false,
    getSessionId: () => parentId,
    getHostId: () => hostId,
    getProjectId: () => "proj-1",
    getModel: () => "claude-sonnet-4-6",
    getOptions: () => ({
      effort: "medium",
      mode: "agentic",
      skills: [{ name: "build" }, { name: "subagents" }],
      access: "ask",
    }),
    isSessionRunning: () => false,
    isWorkspaceBlocked: () => false,
    checkWorkspace: () => {},
    isHostOnline: () => true,
    toast,
    t: transcriptHook,
    o: {
      configureSession: () => {},
      setActiveModel: () => {},
      setEffort: () => {},
      setModeMenuOpen: () => {},
    },
    onClearConversation: () => {},
    onBeginConversation: () => {},
    isCreatingSession: () => false,
  });

  // Hydrate 3 subagents (2 running + 1 done)
  subagents.noteSessionSubagents(parentId, [
    {
      sessionId: "sub-auth",
      parentSessionId: parentId,
      rootSessionId: parentId,
      role: "Auth Auditor",
      agent: "explore",
      model: "claude-sonnet-4-6",
      workspaceMode: "share",
      workspacePath: "/cache/ic-sw/ab12/auth-auditor",
      status: "running",
      currentTool: "grep",
      recentSteps: [
        { tool: "glob", summary: "server/auth*.ts", status: "done" },
        { tool: "read", summary: "server/auth.ts", status: "done" },
        { tool: "grep", summary: "verifySessionToken", status: "running" },
      ],
      startedAt: now - 14_000,
      updatedAt: now - 1_000,
      hasPendingApproval: true,
    },
    {
      sessionId: "sub-mig",
      parentSessionId: parentId,
      rootSessionId: parentId,
      role: "Migration Writer",
      agent: "general",
      model: "gpt-5.4",
      workspaceMode: "branch",
      workspacePath: "/cache/ic-sw/ab12/migration-writer",
      status: "running",
      currentTool: "edit",
      recentSteps: [
        { tool: "read", summary: "server/db.ts", status: "done" },
        { tool: "edit", summary: "server/db.ts", status: "running" },
      ],
      startedAt: now - 9_000,
      updatedAt: now - 1_000,
    },
    {
      sessionId: "sub-schema",
      parentSessionId: parentId,
      rootSessionId: parentId,
      role: "Schema Check",
      agent: "explore",
      model: "claude-haiku-4-5",
      workspaceMode: "inherit",
      status: "done",
      recentSteps: [{ tool: "read", summary: "types/schema.ts", status: "done" }],
      startedAt: now - 25_000,
      updatedAt: now - 18_000,
      finishedAt: now - 18_000,
      summary: "Schema types are backwards compatible with zero breaking column changes.",
    },
  ]);

  // Enqueue 2 FIFO child approvals
  subagents.noteChildApprovalRequest({
    type: "tool_approval_request",
    sessionId: "sub-auth",
    parentSessionId: parentId,
    rootSessionId: parentId,
    agentName: "Auth Auditor",
    agentRole: "explore",
    source: "subagent",
    callId: "call-child-1",
    tool: "bash",
    args: { command: "git log -n 5 --oneline server/auth.ts", summary: "Check recent auth commits" },
    capability: "exec",
    target: "git log -n 5 --oneline server/auth.ts",
    reason: "Inspect recent commits touching token signing.",
    risk: "low",
    accessMode: "ask",
    canAllowSession: true,
    canAllowAlways: true,
    proposedRule: { id: "r-git-log", effect: "allow", kind: "exec", pattern: "git log" },
  });
  subagents.noteChildApprovalRequest({
    type: "tool_approval_request",
    sessionId: "sub-mig",
    parentSessionId: parentId,
    rootSessionId: parentId,
    agentName: "Migration Writer",
    agentRole: "general",
    source: "subagent",
    callId: "call-child-2",
    tool: "write",
    args: { path: "server/migrations/042.sql", content: "CREATE INDEX idx_sessions_parent ON sessions(parent_id);\n" },
    capability: "fs_write",
    target: "server/migrations/042.sql",
    reason: "Create additive migration index file.",
    risk: "low",
    accessMode: "ask",
    canAllowSession: true,
    canAllowAlways: false,
    proposedRule: { id: "r-write-mig", effect: "allow", kind: "fs_write", pattern: "server/migrations/**" },
  });

  // Build parent transcript with parallel invoke_subagent + send_message + await_subagents + manage_subagents
  const rawParentMessages = [
    {
      id: "m-u1",
      role: "user",
      content: [{ type: "text", text: "Audit auth security, draft the migration, and verify schema compatibility in parallel." }],
    },
    {
      id: "m-a1",
      role: "assistant",
      content: [
        {
          type: "tool_use",
          id: "tc-auth",
          name: "invoke_subagent",
          input: {
            role: "Auth Auditor",
            agent: "explore",
            model: "claude-sonnet-4-6",
            workspace: "share",
            prompt: "Audit JWT verification, cookie flags, and session revocation paths.",
          },
        },
        {
          type: "tool_use",
          id: "tc-mig",
          name: "invoke_subagent",
          input: {
            role: "Migration Writer",
            agent: "general",
            model: "gpt-5.4",
            workspace: "branch",
            prompt: "Write additive migration and unit tests for parent/child session indexing.",
          },
        },
        {
          type: "tool_use",
          id: "tc-schema",
          name: "invoke_subagent",
          input: {
            role: "Schema Check",
            agent: "explore",
            model: "claude-haiku-4-5",
            prompt: "Verify shared TypeScript interfaces remain backwards compatible.",
          },
        },
        {
          type: "tool_use",
          id: "tc-msg",
          name: "send_message",
          input: {
            sessionId: "sub-auth",
            message: "Also verify relay token expiry edge cases.",
          },
        },
        {
          type: "tool_use",
          id: "tc-await",
          name: "await_subagents",
          input: {
            sessionIds: ["sub-schema"],
            waitFor: "all",
            timeoutSeconds: 120,
          },
        },
        {
          type: "tool_use",
          id: "tc-manage",
          name: "manage_subagents",
          input: { action: "status" },
        },
      ],
    },
    {
      id: "m-tr1",
      role: "tool",
      content: [
        { type: "tool_result", tool_use_id: "tc-auth", content: '{"sessionId":"sub-auth","status":"running"}' },
        { type: "tool_result", tool_use_id: "tc-mig", content: '{"sessionId":"sub-mig","status":"running"}' },
        { type: "tool_result", tool_use_id: "tc-schema", content: '{"sessionId":"sub-schema","status":"done"}' },
        { type: "tool_result", tool_use_id: "tc-msg", content: "Delivered follow-up to Auth Auditor." },
        { type: "tool_result", tool_use_id: "tc-await", content: "Schema Check completed." },
        { type: "tool_result", tool_use_id: "tc-manage", content: "2 running, 1 completed." },
      ],
    },
    // Internal subagent delivery fold that MUST be stripped before ensureCarrier
    {
      id: "m-delivery",
      role: "user",
      meta: { subagent_delivery: true, subagent_session_id: "sub-schema" },
      content: [{ type: "text", text: "<subagent_result sessionId=\"sub-schema\">done</subagent_result>" }],
    },
    {
      id: "m-a2",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "I launched **Auth Auditor** and **Migration Writer** in isolated workspaces while **Schema Check** already completed. Review the pending permission prompt below or inspect any subagent live.",
        },
      ],
    },
  ];

  transcriptHook.applySnapshot(parentId, {
    id: parentId,
    status: "idle",
    messages: rawParentMessages,
  });

  // Escape handler mirroring IndirectCodePage docked inspector dismissal
  onMount(() => {
    const onResize = () => setIsMobile(window.innerWidth < 768);
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        if (e.defaultPrevented) return;
        if (document.querySelector('[role="dialog"]:not([data-state="closing"]):not([data-floatmenu])')) return;
        if (childInspector.open()) {
          e.preventDefault();
          childInspector.close();
        }
      }
    };
    window.addEventListener("resize", onResize);
    window.addEventListener("keydown", onKey);
    onCleanup(() => {
      window.removeEventListener("resize", onResize);
      window.removeEventListener("keydown", onKey);
    });
  });

  // Expose deterministic test hooks on window
  (window as any).__subagentsFixture = {
    sent,
    toasts,
    subagents,
    childInspector,
    pushChildAgentEvent(sessionId: string, event: any) {
      childInspector.handleMessage({ type: "agent_event", sessionId, event } as DaemonMessage);
    },
    pushSubagentUpdate(sub: any) {
      subagents.noteSubagentEvent({ type: "subagent_update", sessionId: parentId, subagent: sub });
    },
    pushSubagentFinished(sub: any) {
      subagents.noteSubagentEvent({ type: "subagent_finished", sessionId: parentId, subagent: sub });
    },
    setParentSubagentCount(running: number, total: number, needsYou: number) {
      setSessions((prev) =>
        prev.map((s) =>
          s.id === parentId ? { ...s, subagentCount: { running, total, needsYou } } : s,
        ),
      );
    },
  };

  const hostValue: HostCtxValue = {
    hosts: () => [{ id: hostId, name: "Local Dev", hostname: "localhost", status: "online" } as any],
    activeHostId: () => hostId,
    setActiveHostId: () => {},
    activeHost: () => ({ id: hostId, name: "Local Dev", hostname: "localhost", status: "online" } as any),
    hostMenuOpen: () => false,
    setHostMenuOpen: () => {},
    loadHosts: async () => {},
    noteHostStatus: () => {},
    markActiveHostOffline: () => {},
    deleteHost: async () => {},
    connectionState: () => "connected",
    wsOpen: () => true,
    send,
  } as any;

  const sessionValue: SessionCtxValue = {
    ...projectsHook,
    sessions,
    projects,
    activeSession: () => sessions()[0] ?? null,
    currentProject: () => projects()[0],
    activeSessionId: () => parentId,
    draftMode: () => false,
    creatingSession: () => false,
    selectSession: () => {},
    startNewConversation: () => {},
    deleteSession: () => {},
    workspace: () => null,
    workspaceBlocked: () => false,
    workspacePath: () => "/workspace/indirect",
    workspaceState: () => "available",
    checkWorkspace: () => {},
    newProjBtn: undefined,
    projBtn: undefined,
  };

  const transcriptValue: TranscriptCtxValue = {
    ...transcriptHook,
    saveEditMsg: async () => {},
    regenerateMsg: async () => {},
  };

  const composerValue: ComposerCtxValue = {
    ...composerHook,
    activeModel: () => "claude-sonnet-4-6",
    activeModelName: () => "Claude Sonnet 4.6",
    models: () => [{ id: "claude-sonnet-4-6", name: "Claude Sonnet 4.6", provider: "anthropic" } as any],
    effort: () => "medium",
    agentMode: () => "agentic",
    setAgentMode: () => {},
    selectedSkills: () => ["build", "subagents"],
    setSelectedSkills: () => {},
    syncSkills: () => {},
    pendingMode: () => "agentic",
    skillUsables: () => ({}),
    approvalMode: () => "ask",
    accessMode: () => "ask",
    setAccessMode: () => {},
    isFullAccess: () => false,
    modeMenuOpen: () => false,
    setModeMenuOpen: () => {},
    accessMenuOpen: () => false,
    setAccessMenuOpen: () => {},
    modeBtn: undefined,
    accessBtn: undefined,
    configureSession: () => {},
    effortPickerBody: () => null,
    modelPickerBody: () => null,
    activeContext: () => contextDisplay(null, { id: "claude-sonnet-4-6", name: "Claude Sonnet 4.6", context: 200_000 } as any),
    addBtn: undefined,
    modelBtn: undefined,
  };

  const subagentsValue: SubagentsCtxValue = {
    ...subagents,
    inspector: childInspector,
  };

  const modalValue: ModalCtxValue = {
    ...reviewHook,
    openSettings: () => {},
    showConfirm: async () => true,
    showChoice: async () => null,
    savedSkills: () => ({}),
  } as any;

  const daemonUpdateHook = createDaemonUpdate({
    send,
    toast,
    getHostId: () => hostId,
    getHostStatus: () => "online",
  });

  const uiValue: UICtxValue = {
    toast,
    toasts,
    daemonUpdate: daemonUpdateHook,
    turnNotify: {} as any,
    pushSub: {} as any,
    sidebarOpen,
    setSidebarOpen,
    isMobile,
    historyView,
    setHistoryView,
    pluginsView,
    setPluginsView,
    openPluginsView: () => setPluginsView(true),
    pluginsRoute: () => ({ tab: "skills" }),
    setPluginsRoute: () => {},
    closeSidebarOnMobile: () => {
      if (isMobile()) setSidebarOpen(false);
    },
    closeMenus: () => {},
    verboseChat: () => true,
    setVerboseChat: () => {},
    hideToolMessages: () => false,
    setHideToolMessages: () => {},
    convWidth: () => "default",
    setConvWidth: () => {},
    convWidthClass: () => "max-w-3xl",
    composerCollapsed: () => false,
    setComposerCollapsed: () => {},
    toggleComposerCollapsed: () => {},
    effortMenuOpen: () => false,
    setEffortMenuOpen: () => {},
    modelMenuOpen: () => false,
    setModelMenuOpen: () => {},
    usageOpen: () => false,
    setUsageOpen: () => {},
    contextBtn: undefined,
  } as any;

  return (
    <RemoteCodeProvider
      host={hostValue}
      session={sessionValue}
      transcript={transcriptValue}
      turnChanges={turnChangesHook}
      composer={composerValue}
      queue={queueHook}
      background={bg}
      subagents={subagentsValue}
      modal={modalValue}
      ui={uiValue}
    >
      <WorkspaceShell>
        <WorkspaceLayout sidebar={<WorkspaceSidebar />} rightPane={<ChildTranscriptInspector />}>
          <TranscriptView />
          <Composer />
        </WorkspaceLayout>
      </WorkspaceShell>
    </RemoteCodeProvider>
  );
}

render(() => <FixtureApp />, document.getElementById("root")!);
