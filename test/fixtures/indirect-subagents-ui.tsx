import { batch, createEffect, createMemo, createSignal, onCleanup, onMount, untrack } from "solid-js";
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
import type { DaemonCommand } from "../../web/src/indirect-code/daemon-protocol";
import { WorkspaceLayout, WorkspaceShell } from "../../web/src/indirect-code/IndirectCodePage";
import { WorkspaceSidebar } from "../../web/src/indirect-code/components/WorkspaceSidebar";
import { TranscriptView } from "../../web/src/indirect-code/components/TranscriptView";
import { Composer } from "../../web/src/indirect-code/components/Composer";
import { EffortPickerBody } from "../../web/src/indirect-code/components/EffortPickerBody";
import { ModelPickerBody } from "../../web/src/indirect-code/components/ModelPickerBody";
import { createSubagents } from "../../web/src/indirect-code/hooks/useSubagents";
import { createChildInspector } from "../../web/src/indirect-code/hooks/useChildInspector";
import { createSessionOptions } from "../../web/src/indirect-code/hooks/useSessionOptions";
import { createBackground } from "../../web/src/indirect-code/hooks/useBackground";
import { createProjects } from "../../web/src/indirect-code/hooks/useProjects";
import { createQueue } from "../../web/src/indirect-code/hooks/useQueue";
import { createReview } from "../../web/src/indirect-code/hooks/useReview";
import { createTurnChanges } from "../../web/src/indirect-code/hooks/useTurnChanges";
import { createComposer } from "../../web/src/indirect-code/hooks/useComposer";
import { createTranscript } from "../../web/src/indirect-code/hooks/useTranscript";
import { createDaemonUpdate } from "../../web/src/indirect-code/hooks/useDaemonUpdate";
import { contextDisplay, type GatewayModel } from "../../web/src/indirect-code/context";
import { normalizeSession } from "../../web/src/indirect-code/store/sessions";
import type { Project, SessionSummary, SkillConfig } from "../../web/src/indirect-code/types";

const sent: DaemonCommand[] = [];
(window as any).__sent = sent;

const GATEWAY_MODELS: GatewayModel[] = [
  { id: "claude-sonnet-4-6", name: "Claude Sonnet 4.6", provider: "anthropic", upstreamModel: "claude-sonnet-4-6", context: 200_000, output: 16_000 },
  { id: "gpt-5.4", name: "GPT-5.4", provider: "openai", upstreamModel: "gpt-5.4", context: 256_000, output: 32_000 },
  { id: "claude-haiku-4-5", name: "Claude Haiku 4.5", provider: "anthropic", upstreamModel: "claude-haiku-4-5", context: 200_000, output: 8_192 },
];

const SAVED_SKILLS: Record<string, SkillConfig> = {
  build: {
    name: "build",
    displayName: "Build",
    description: "Ship code edits and tests directly in the workspace.",
    body: "",
    enabled: true,
    base: true,
    mode: "agentic",
    order: 10,
    icon: "iconoven:hammer",
    usable: "deny",
    source: "builtin",
  },
  plan: {
    name: "plan",
    displayName: "Plan",
    description: "Design architecture before touching code.",
    body: "",
    enabled: true,
    base: true,
    mode: "agentic",
    order: 20,
    icon: "iconoven:map",
    usable: "deny",
    source: "builtin",
  },
  subagents: {
    name: "subagents",
    displayName: "Subagents",
    description: "Delegate parallel research and scoped tasks to child sessions.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    order: 30,
    icon: "iconoven:git-fork",
    usable: "auto",
    source: "builtin",
  },
  security_audit: {
    name: "security_audit",
    displayName: "Security Audit",
    description: "Audit authentication, permissions, and boundary enforcement.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    order: 40,
    icon: "iconoven:shield",
    usable: "ask",
    source: "global",
  },
  subagent_explore: {
    name: "subagent_explore",
    displayName: "Explore",
    description: "Read-only exploration profile for subagents.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    usable: "never",
    source: "builtin",
  },
  subagent_general: {
    name: "subagent_general",
    displayName: "General",
    description: "General execution profile for subagents.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    usable: "never",
    source: "builtin",
  },
};

function FixtureApp() {
  const hostId = "host-1";
  const parentId = "sess-parent";
  const now = Date.now();

  const [sidebarOpen, setSidebarOpen] = createSignal(window.innerWidth >= 768);
  const [isMobile, setIsMobile] = createSignal(window.innerWidth < 768);
  const [historyView, setHistoryView] = createSignal(false);
  const [pluginsView, setPluginsView] = createSignal(false);
  const [composerCollapsed, setComposerCollapsed] = createSignal(false);
  const [effortMenuOpen, setEffortMenuOpen] = createSignal(false);
  const [modelMenuOpen, setModelMenuOpen] = createSignal(false);
  const [modelFilter, setModelFilter] = createSignal("");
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
        skills: {
          build: { priority: 0, active: true, usable: "deny" },
          subagents: { priority: 1, active: true, usable: "auto" },
        },
      },
      hostId,
    ),
    normalizeSession(
      {
        id: "sess-bg",
        cwd: "/workspace/indirect",
        title: "Background session with live subagent",
        model: "claude-sonnet-4-6",
        status: "idle",
        createdAt: now - 400_000,
        updatedAt: now - 40_000,
        kind: "main",
        options: { effort: "medium", mode: "agentic", skills: [{ name: "build" }], access: "ask" },
      },
      hostId,
    ),
    normalizeSession(
      {
        id: "sub-auth",
        cwd: "/cache/ic-sw/ab12/auth-auditor",
        sourceCwd: "/workspace/indirect",
        title: "Auth Auditor",
        model: "claude-sonnet-4-6",
        status: "running",
        createdAt: now - 60_000,
        updatedAt: now - 1_000,
        kind: "subagent",
        parentSessionId: parentId,
        rootSessionId: parentId,
        agentName: "Auth Auditor",
        agentRole: "explore",
        agentProfile: "subagent_explore",
        workspaceMode: "share",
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
        rootSessionId: parentId,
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

  const [activeSessionId, setActiveSessionId] = createSignal(parentId);
  const [activeChildSession, setActiveChildSession] = createSignal<SessionSummary | null>(null);
  const [activeChildParentId, setActiveChildParentId] = createSignal("");

  const activeSession = createMemo<SessionSummary | null>(() => {
    const sid = activeSessionId();
    const mirrored = sessions().find((s) => s.id === sid);
    if (mirrored) return mirrored;
    const child = activeChildSession();
    return child && child.id === sid ? child : null;
  });
  const rootSessionId = createMemo(() => {
    const s = activeSession();
    return s?.rootSessionId || s?.parentSessionId || activeChildParentId() || activeSessionId();
  });
  const parentSession = createMemo<SessionSummary | null>(() => {
    const rid = rootSessionId();
    if (!rid || rid === activeSessionId()) return null;
    return sessions().find((s) => s.id === rid) ?? null;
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
      content: [{ type: "text", text: '<subagent_result sessionId="sub-schema">done</subagent_result>' }],
    },
    {
      id: "m-a2",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "I launched **Auth Auditor** and **Migration Writer** in isolated workspaces while **Schema Check** already completed. Review the pending permission prompt below or open any subagent in full screen.",
        },
      ],
    },
  ];

  function buildSessionPayload(sid: string) {
    if (sid === parentId) {
      return {
        id: parentId,
        cwd: "/workspace/indirect",
        title: "Harden auth & write parallel tests",
        model: "claude-sonnet-4-6",
        status: "idle",
        kind: "main",
        options: { effort: "medium", mode: "agentic", skills: [{ name: "build" }, { name: "subagents" }], access: "ask" },
        skills: {
          build: { priority: 0, active: true, usable: "deny" },
          subagents: { priority: 1, active: true, usable: "auto" },
        },
        messages: rawParentMessages,
      };
    }
    const isAuth = sid === "sub-auth";
    const isMig = sid === "sub-mig";
    const isKilledSub = sid === "sub-killed";
    const profile = isMig ? "subagent_general" : "subagent_explore";
    const role = isAuth ? "Auth Auditor" : isMig ? "Migration Writer" : isKilledSub ? "Killed Auditor" : "Schema Check";
    const model = isAuth ? "claude-sonnet-4-6" : isMig ? "gpt-5.4" : "claude-haiku-4-5";
    return {
      id: sid,
      cwd: isAuth ? "/cache/ic-sw/ab12/auth-auditor" : isMig ? "/cache/ic-sw/ab12/migration-writer" : "/workspace/indirect",
      sourceCwd: "/workspace/indirect",
      title: role,
      model,
      status: isAuth ? "running" : "idle",
      kind: "subagent",
      parentSessionId: parentId,
      rootSessionId: parentId,
      agentName: role,
      agentRole: isMig ? "general" : "explore",
      agentProfile: profile,
      workspaceMode: isAuth ? "share" : isMig ? "branch" : "inherit",
      subagentKilled: isKilledSub,
      options: { effort: "medium", mode: "agentic", skills: [{ name: profile }], access: "ask" },
      skills: { [profile]: { priority: 0, active: true, usable: "never" } },
      messages: [
        {
          id: `${sid}-u0`,
          role: "user",
          content: [
            {
              type: "text",
              text: isAuth
                ? "Audit JWT verification and session cookie handling."
                : isMig
                  ? "Write unit tests for workspace isolation."
                  : "Verify shared TypeScript interfaces remain backwards compatible.",
            },
          ],
        },
        {
          id: `${sid}-a1`,
          role: "assistant",
          content: [
            {
              type: "tool_use",
              id: `${sid}-t1`,
              name: "read",
              input: { path: isAuth ? "server/auth.ts" : isMig ? "test/workspace.test.ts" : "types/schema.ts" },
            },
          ],
        },
        {
          id: `${sid}-tr1`,
          role: "tool",
          content: [
            {
              type: "tool_result",
              tool_use_id: `${sid}-t1`,
              content: "export function verifySession() { return true; }",
            },
          ],
        },
        {
          id: `${sid}-a2`,
          role: "assistant",
          content: [
            {
              type: "text",
              text: isAuth
                ? "Reviewed `server/auth.ts`. Checking token rotation next."
                : isMig
                  ? "Added 6 workspace isolation tests; all passing."
                  : "Schema types are backwards compatible with zero breaking column changes.",
            },
          ],
        },
      ],
    };
  }

  const send = (payload: DaemonCommand) => {
    sent.push(payload);
    if (payload.type === "get_session") {
      queueMicrotask(() => {
        const snap = buildSessionPayload(payload.sessionId);
        if (payload.sessionId === activeSessionId()) {
          if (snap.kind === "subagent") {
            const norm = normalizeSession(snap as any, hostId);
            setActiveChildSession((prev) => ({
              ...norm,
              parentSessionId: norm.parentSessionId || prev?.parentSessionId || parentId,
              rootSessionId: norm.rootSessionId || prev?.rootSessionId || parentId,
            }));
          }
          transcriptHook.applySnapshot(payload.sessionId, snap as any);
          if (snap.model) options.setActiveModel(snap.model);
          if (snap.options) options.applyOptions(snap.options as any);
          if (snap.skills) options.applySessionSkills(snap.skills as any);
        }
      });
    } else if (payload.type === "prompt") {
      queueMicrotask(() => {
        composerHook.notePromptReply(payload.requestId);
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

  const subagents = createSubagents({
    send,
    isOpen: () => true,
    getSessionId: () => rootSessionId(),
    toast,
  });

  const isChildView = createMemo(() => {
    const sid = activeSessionId();
    if (!sid) return false;
    if (sessions().some((s) => s.id === sid)) return false;
    return (
      activeChildSession()?.id === sid ||
      Boolean(activeChildParentId()) ||
      subagents.isKnownChildSession(sid)
    );
  });

  // Reactive subscribe_session / unsubscribe_session for full-screen child view
  let subscribedChildId = "";
  const ensureChildSubscribed = (sid: string) => {
    if (!sid || subscribedChildId === sid) return;
    if (subscribedChildId) {
      send({ type: "unsubscribe_session", sessionId: subscribedChildId });
    }
    subscribedChildId = sid;
    send({ type: "subscribe_session", sessionId: sid });
  };
  createEffect(() => {
    const sid = isChildView() ? activeSessionId() : "";
    if (sid) {
      ensureChildSubscribed(sid);
    } else if (subscribedChildId) {
      const prev = subscribedChildId;
      subscribedChildId = "";
      send({ type: "unsubscribe_session", sessionId: prev });
    }
  });
  onCleanup(() => {
    if (subscribedChildId) {
      const prev = subscribedChildId;
      subscribedChildId = "";
      send({ type: "unsubscribe_session", sessionId: prev });
    }
  });

  const childInspector = createChildInspector({
    send,
    isOpen: () => true,
    getActiveSessionId: activeSessionId,
  });

  const bg = createBackground({
    send,
    isOpen: () => true,
    getSessionId: activeSessionId,
    toast,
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

  const options = createSessionOptions({
    send,
    getSessionId: activeSessionId,
    isChildSession: () => isChildView(),
    getDefaultAccess: () => "ask",
    getSkill: (name) => SAVED_SKILLS[name],
    getSkillCatalog: () => SAVED_SKILLS,
    isSkillsLoaded: () => true,
    listBaseSkills: () =>
      Object.values(SAVED_SKILLS)
        .filter((s) => s.base && s.enabled !== false)
        .map((s) => s.name),
    getAllBaseSkills: () =>
      new Set(
        Object.values(SAVED_SKILLS)
          .filter((s) => s.base)
          .map((s) => s.name),
      ),
  });
  options.setActiveModel("claude-sonnet-4-6");
  options.applyOptions({ effort: "medium", mode: "agentic", skills: [{ name: "build" }, { name: "subagents" }], access: "ask" });
  options.applySessionSkills({
    build: { priority: 0, active: true, usable: "deny" },
    subagents: { priority: 1, active: true, usable: "auto" },
  });

  const transcriptHook = createTranscript({
    send,
    isOpen: () => true,
    getSessionId: activeSessionId,
    isChildView: () => isChildView(),
    getHostId: () => hostId,
    getProjectId: () => "proj-1",
    toast,
    showChoice: async () => null,
    onTurnIdle: () => {},
    onUsageContext: () => {},
  });

  const queueHook = createQueue({
    send,
    getSessionId: activeSessionId,
    isOpen: () => true,
    isHostOnline: () => true,
    isSessionRunning: () => transcriptHook.sessionStatus() === "running",
    toast,
  });

  const reviewHook = createReview({
    getHostId: () => hostId,
    send,
    isOpen: () => true,
    getSessionId: activeSessionId,
    isSessionRunning: () => transcriptHook.sessionStatus() === "running",
    toast,
    showConfirm: async () => true,
    isHostOnline: () => true,
  });

  const turnChangesHook = createTurnChanges({
    send,
    getSessionId: activeSessionId,
  });

  const composerHook = createComposer({
    send,
    isOpen: () => true,
    isDisposed: () => false,
    getSessionId: activeSessionId,
    getHostId: () => hostId,
    getProjectId: () => "proj-1",
    getModel: options.activeModel,
    getOptions: options.sessionOptions,
    isSessionRunning: () => transcriptHook.sessionStatus() === "running",
    isWorkspaceBlocked: () => false,
    checkWorkspace: () => {},
    isHostOnline: () => true,
    toast,
    t: transcriptHook,
    o: {
      configureSession: options.configureSession,
      setActiveModel: options.setActiveModel,
      setEffort: options.setEffort,
      setModeMenuOpen: options.setModeMenuOpen,
    },
    onClearConversation: () => {},
    onBeginConversation: () => {},
    isCreatingSession: () => false,
  });

  function closeMenus() {
    options.setModeMenuOpen(false);
    options.setAccessMenuOpen(false);
    setEffortMenuOpen(false);
    setModelMenuOpen(false);
  }

  function selectSession(id: string) {
    if (activeSessionId() === id && !isChildView()) {
      closeMenus();
      return;
    }
    closeMenus();
    options.resetPendingChoice();
    batch(() => {
      setActiveChildSession(null);
      setActiveChildParentId("");
    });
    transcriptHook.resetForSession();
    transcriptHook.beginLoad(id);
    setActiveSessionId(id);
    const s = sessions().find((x) => x.id === id);
    if (s) {
      transcriptHook.setSessionStatus(s.status);
      if (s.model) options.setActiveModel(s.model);
      if (s.options) options.applyOptions(s.options);
      options.applySessionSkills(s.skills);
    }
    transcriptHook.fetchSession(id);
  }

  function openChildSession(childId: string, opts?: { parentSessionId?: string }) {
    const cid = (childId || "").trim();
    if (!cid) return;
    closeMenus();
    childInspector.close();
    if (activeSessionId() === cid) return;
    const known = subagents.subagentById(cid, opts?.parentSessionId);
    const pid = opts?.parentSessionId || known?.rootSessionId || rootSessionId() || parentId;
    const profile = known?.agent === "explore" ? "subagent_explore" : "subagent_general";
    const optimistic: SessionSummary = {
      id: cid,
      hostId,
      cwd: known?.workspacePath || "/workspace/indirect",
      sourceCwd: "/workspace/indirect",
      title: known?.role || cid,
      model: known?.model || "claude-sonnet-4-6",
      status: known && (known.status === "running" || known.status === "waiting") ? "running" : "idle",
      pinned: false,
      createdAt: known?.startedAt || now,
      updatedAt: known?.updatedAt || now,
      kind: "subagent",
      parentSessionId: pid,
      rootSessionId: pid,
      agentName: known?.role || cid,
      agentRole: known?.agent || "general",
      agentProfile: profile,
      workspaceMode: known?.workspaceMode,
      subagentKilled: Boolean(known?.killed) || cid === "sub-killed",
      options: { effort: "medium", mode: "agentic", skills: [{ name: profile }], access: "ask" },
      skills: { [profile]: { priority: 0, active: true, usable: "never" } },
    };
    options.resetPendingChoice();
    transcriptHook.resetForSession();
    transcriptHook.beginLoad(cid);
    batch(() => {
      setActiveChildParentId(pid);
      setActiveChildSession(optimistic);
      setActiveSessionId(cid);
    });
    transcriptHook.setSessionStatus(optimistic.status);
    if (optimistic.model) options.setActiveModel(optimistic.model);
    if (optimistic.options) options.applyOptions(optimistic.options);
    options.applySessionSkills(optimistic.skills);
    ensureChildSubscribed(cid);
    transcriptHook.fetchSession(cid);
  }

  function returnToParentSession() {
    const pid = untrack(rootSessionId);
    if (!pid || pid === untrack(activeSessionId)) {
      batch(() => {
        setActiveChildSession(null);
        setActiveChildParentId("");
      });
      return;
    }
    selectSession(pid);
  }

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

  transcriptHook.applySnapshot(parentId, buildSessionPayload(parentId) as any);

  onMount(() => {
    const onResize = () => setIsMobile(window.innerWidth < 768);
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        if (e.defaultPrevented) return;
        if (document.querySelector("[data-floatmenu]")) {
          closeMenus();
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
    options,
    activeSessionId,
    isChildView,
    openChildSession,
    returnToParentSession,
    composerCollapsed,
    setComposerCollapsed,
    pushActiveAgentEvent(sessionId: string, event: any) {
      if (sessionId === activeSessionId()) {
        transcriptHook.handleAgentEvent(sessionId, event);
      }
    },
    pushSubagentUpdate(sub: any, ownerSessionId = parentId) {
      subagents.noteSubagentEvent({ type: "subagent_update", sessionId: ownerSessionId, subagent: sub });
    },
    pushSubagentFinished(sub: any, ownerSessionId = parentId) {
      subagents.noteSubagentEvent({ type: "subagent_finished", sessionId: ownerSessionId, subagent: sub });
    },
    setParentSubagentCount(running: number, total: number, needsYou: number) {
      setSessions((prev) =>
        prev.map((s) =>
          s.id === parentId ? { ...s, subagentCount: { running, total, needsYou } } : s,
        ),
      );
    },
  };

  const activeModelName = createMemo(
    () => GATEWAY_MODELS.find((m) => m.id === options.activeModel())?.name || options.activeModel() || "Model",
  );

  const filteredGatewayModels = createMemo(() => {
    const q = modelFilter().trim().toLowerCase();
    if (!q) return GATEWAY_MODELS;
    return GATEWAY_MODELS.filter(
      (m) => m.name.toLowerCase().includes(q) || m.id.toLowerCase().includes(q),
    );
  });

  const effortPickerBody = (onOpenModelPicker?: () => void) => (
    <EffortPickerBody
      effort={options.effort}
      effortPreviewing={options.effortPreviewing}
      activeModelName={activeModelName}
      autoFocus={!isMobile()}
      onEffortPreviewChange={(active) => options.setEffortPreviewing(active)}
      onEffortPreview={(lvl) => options.setEffort(lvl)}
      onEffortCommit={(lvl) => {
        options.setEffort(lvl);
        options.configureSession();
      }}
      onOpenModelPicker={
        onOpenModelPicker ??
        (() => {
          batch(() => {
            setEffortMenuOpen(false);
            setModelMenuOpen(true);
          });
        })
      }
    />
  );

  const modelPickerBody = (_withBackToEffort = false) => (
    <ModelPickerBody
      models={() => GATEWAY_MODELS}
      filtered={filteredGatewayModels}
      filter={modelFilter}
      setFilter={setModelFilter}
      activeModelId={options.activeModel}
      autoFocus={!isMobile()}
      onPick={(id) => {
        const changed = options.activeModel() !== id;
        options.setActiveModel(id);
        if (changed) options.configureSession();
        setModelMenuOpen(false);
        composerHook.setAddContextOpen(false);
      }}
      onRefresh={async () => {}}
    />
  );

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
    activeSession,
    currentProject: () => projects()[0],
    activeSessionId,
    isChildView,
    rootSessionId,
    parentSession,
    openChildSession,
    returnToParentSession,
    draftMode: () => false,
    creatingSession: () => false,
    selectSession,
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
    activeModel: options.activeModel,
    activeModelName,
    models: () => GATEWAY_MODELS,
    effort: options.effort,
    agentMode: options.agentMode,
    setAgentMode: options.setAgentMode,
    selectedSkills: options.selectedSkills,
    setSelectedSkills: options.setSelectedSkills,
    syncSkills: options.syncSkills,
    pendingMode: options.pendingMode,
    skillUsables: options.skillUsables,
    approvalMode: options.approvalMode,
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
    activeContext: () =>
      contextDisplay(
        null,
        GATEWAY_MODELS.find((m) => m.id === options.activeModel()) || GATEWAY_MODELS[0]!,
      ),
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
    savedSkills: () => SAVED_SKILLS,
    skillsLoaded: () => true,
    skillErrors: () => [],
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
    closeMenus,
    verboseChat: () => true,
    setVerboseChat: () => {},
    hideToolMessages: () => false,
    setHideToolMessages: () => {},
    convWidth: () => "default",
    setConvWidth: () => {},
    convWidthClass: () => "max-w-3xl",
    composerCollapsed,
    setComposerCollapsed,
    toggleComposerCollapsed: () => setComposerCollapsed((v) => !v),
    effortMenuOpen,
    setEffortMenuOpen,
    modelMenuOpen,
    setModelMenuOpen,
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
        <WorkspaceLayout sidebar={<WorkspaceSidebar />}>
          <TranscriptView />
          <Composer />
        </WorkspaceLayout>
      </WorkspaceShell>
    </RemoteCodeProvider>
  );
}

render(() => <FixtureApp />, document.getElementById("root")!);
