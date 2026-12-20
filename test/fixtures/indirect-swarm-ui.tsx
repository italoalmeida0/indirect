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
import type { DaemonCommand, DaemonMessage } from "../../web/src/indirect-code/daemon-protocol";
import { WorkspaceLayout, WorkspaceShell } from "../../web/src/indirect-code/IndirectCodePage";
import { WorkspaceSidebar } from "../../web/src/indirect-code/components/WorkspaceSidebar";
import { TranscriptView } from "../../web/src/indirect-code/components/TranscriptView";
import { Composer } from "../../web/src/indirect-code/components/Composer";
import { SwarmPane } from "../../web/src/indirect-code/components/swarm/SwarmPane";
import { createSubagents } from "../../web/src/indirect-code/hooks/useSubagents";
import { createChildInspector } from "../../web/src/indirect-code/hooks/useChildInspector";
import { createSessionOptions } from "../../web/src/indirect-code/hooks/useSessionOptions";
import { createSwarm } from "../../web/src/indirect-code/hooks/useSwarm";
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
import type { Project, SessionSummary, SkillConfig, SwarmBoardMessage, SwarmStateSnapshot } from "../../web/src/indirect-code/types";

const sent: DaemonCommand[] = [];
(window as any).__sent = sent;

function makeSvgScreenshotBase64(title: string, subtitle: string, accent: string, bg: string, fg: string): string {
  const svg = `<svg xmlns="http://www.w3.org/2000/svg" width="960" height="580" viewBox="0 0 960 580">
    <rect width="960" height="580" rx="18" fill="${bg}"/>
    <rect x="24" y="24" width="912" height="56" rx="12" fill="${fg}" fill-opacity="0.06" stroke="${fg}" stroke-opacity="0.14"/>
    <circle cx="52" cy="52" r="7" fill="${accent}"/>
    <text x="74" y="57" font-family="system-ui, sans-serif" font-size="18" font-weight="500" fill="${fg}">${title}</text>
    <text x="908" y="57" text-anchor="end" font-family="monospace" font-size="13" fill="${fg}" fill-opacity="0.65">${subtitle}</text>
    <rect x="24" y="102" width="290" height="454" rx="14" fill="${fg}" fill-opacity="0.04" stroke="${fg}" stroke-opacity="0.12"/>
    <rect x="334" y="102" width="602" height="214" rx="14" fill="${accent}" fill-opacity="0.10" stroke="${accent}" stroke-opacity="0.38"/>
    <rect x="334" y="336" width="290" height="220" rx="14" fill="${fg}" fill-opacity="0.04" stroke="${fg}" stroke-opacity="0.12"/>
    <rect x="646" y="336" width="290" height="220" rx="14" fill="${fg}" fill-opacity="0.04" stroke="${fg}" stroke-opacity="0.12"/>
    <text x="364" y="154" font-family="system-ui, sans-serif" font-size="22" font-weight="500" fill="${fg}">${title}</text>
    <text x="364" y="186" font-family="system-ui, sans-serif" font-size="14" fill="${fg}" fill-opacity="0.72">${subtitle}</text>
    <rect x="364" y="218" width="440" height="10" rx="5" fill="${fg}" fill-opacity="0.12"/>
    <rect x="364" y="218" width="320" height="10" rx="5" fill="${accent}"/>
  </svg>`;
  return btoa(unescape(encodeURIComponent(svg)));
}

const MOCK_SHOTS: Record<string, { mediaType: string; data: string }> = {
  "C:/work/shots/overview-dark.png": {
    mediaType: "image/svg+xml",
    data: makeSvgScreenshotBase64("Swarm Overview — Dark", "1440×900 · Initial Pass", "#2dd4bf", "#161618", "#f4f4f6"),
  },
  "C:/work/shots/board-stream.png": {
    mediaType: "image/svg+xml",
    data: makeSvgScreenshotBase64("Swarm Board — Filtered Feed", "1440×900 · Channel #design", "#60a5fa", "#181920", "#f4f4f6"),
  },
  "C:/work/shots/overview-light.png": {
    mediaType: "image/svg+xml",
    data: makeSvgScreenshotBase64("Swarm Overview — Light Polish", "1440×900 · Final 10/10", "#0d9488", "#fafafa", "#18181b"),
  },
};

const GATEWAY_MODELS: GatewayModel[] = [
  { id: "anthropic/claude-opus-4-6", name: "Claude Opus 4.6", provider: "anthropic", upstreamModel: "claude-opus-4-6", context: 200_000, output: 32_000 },
  { id: "anthropic/claude-sonnet-4-6", name: "Claude Sonnet 4.6", provider: "anthropic", upstreamModel: "claude-sonnet-4-6", context: 200_000, output: 16_000 },
  { id: "openai/gpt-5.4", name: "GPT-5.4", provider: "openai", upstreamModel: "gpt-5.4", context: 256_000, output: 32_000 },
  { id: "google/gemini-2.5-pro", name: "Gemini 2.5 Pro", provider: "google", upstreamModel: "gemini-2.5-pro", context: 1_000_000, output: 64_000 },
];

const SAVED_SKILLS: Record<string, SkillConfig> = {
  build: {
    name: "build",
    displayName: "Build",
    description: "Ship production code edits, tests, and fixes directly in the workspace.",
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
    description: "Design architecture and step-by-step plans before touching code.",
    body: "",
    enabled: true,
    base: true,
    mode: "agentic",
    order: 20,
    icon: "iconoven:list-checks",
    usable: "deny",
    source: "builtin",
  },
  learning: {
    name: "learning",
    displayName: "Learning",
    description: "Explain concepts interactively and guide hands-on workspace exploration.",
    body: "",
    enabled: true,
    base: true,
    mode: "agentic",
    order: 30,
    icon: "iconoven:graduation-cap",
    usable: "deny",
    source: "builtin",
  },
  swarm: {
    name: "swarm",
    displayName: "Swarm",
    description: "Orchestrate specialized parallel workers on a shared board and isolated worktrees.",
    body: "",
    enabled: true,
    base: true,
    mode: "agentic",
    order: 35,
    icon: "iconoven:network",
    usable: "deny",
    source: "builtin",
  },
  talk: {
    name: "talk",
    displayName: "Talk",
    description: "Conversational assistant with web search and interactive widgets.",
    body: "",
    enabled: true,
    base: true,
    mode: "talk",
    order: 40,
    icon: "iconoven:messages",
    approvalMode: "yolo",
    usable: "deny",
    source: "builtin",
  },
  subagents: {
    name: "subagents",
    displayName: "Subagents",
    description: "Delegate parallel or isolated work to child subagents with live inspection.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    icon: "iconoven:git-fork",
    usable: "ask",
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
    icon: "iconoven:shield",
    usable: "ask",
    source: "global",
  },
  swarm_worker: {
    name: "swarm_worker",
    displayName: "Swarm worker",
    description: "Built-in profile for Swarm worker sessions.",
    body: "",
    enabled: true,
    base: false,
    mode: "agentic",
    usable: "never",
    source: "builtin",
  },
};

const EARLIER_MESSAGES: SwarmBoardMessage[] = [
  {
    seq: 1,
    agent: "coordinator",
    kind: "brief",
    text: "@api-author Implement Swarm WS protocol & board persistence in daemon.",
    time: "2026-12-17T09:00:00Z",
  },
  {
    seq: 2,
    agent: "coordinator",
    kind: "brief",
    text: "@ui-author Build 4-tab Swarm Panel, Lightbox, and Hive/Mentions replay graph.",
    time: "2026-12-17T09:00:05Z",
  },
  {
    seq: 3,
    agent: "coordinator",
    kind: "control",
    channel: "design",
    text: "",
    control: { op: "create", channel: "design", topic: "Visual craft & tokens" },
    time: "2026-12-17T09:00:10Z",
  },
];

const INITIAL_BOARD_MESSAGES: SwarmBoardMessage[] = [
  {
    seq: 4,
    agent: "coordinator",
    kind: "brief",
    text: "@qa-verifier Run Playwright checks across 1440px dark/light and 390px mobile.",
    time: "2026-12-17T09:01:00Z",
  },
  {
    seq: 5,
    agent: "api-author",
    kind: "post",
    text: "@qa-verifier Swarm WS handlers & board pagination landed. Ready for protocol tests.",
    time: "2026-12-17T09:04:12Z",
  },
  {
    seq: 6,
    agent: "ui-author",
    kind: "post",
    channel: "design",
    text: "@ui-helper Verified Overview progress ring and captured dark theme baseline. Screenshot: C:/work/shots/overview-dark.png | Dark overview baseline",
    time: "2026-12-17T09:06:30Z",
  },
  {
    seq: 7,
    agent: "ui-helper",
    kind: "post",
    channel: "design",
    text: "@ui-author [done] Board filters, channel pills, and categorical tones verified. Screenshot: C:/work/shots/board-stream.png | Filtered board stream",
    time: "2026-12-17T09:08:15Z",
  },
  {
    seq: 8,
    agent: "qa-verifier",
    kind: "post",
    text: "@coordinator [done] Verified Overview light/dark tokens and zero overflow at 390px. Screenshot: C:/work/shots/overview-light.png | Light overview verified",
    time: "2026-12-17T09:11:02Z",
  },
  {
    seq: 9,
    agent: "monitor",
    kind: "post",
    text: "@coordinator [stall] api-author hit 429 quota while awaiting follow-up on #5; switch model to resume.",
    time: "2026-12-17T09:14:40Z",
  },
];

function FixtureApp() {
  const hostId = "host-1";
  const coordId = "sess-swarm-coord";
  const now = Date.now();

  const [sidebarOpen, setSidebarOpen] = createSignal(window.innerWidth >= 768);
  const [isMobile, setIsMobile] = createSignal(window.innerWidth < 768);
  const [historyView, setHistoryView] = createSignal(false);
  const [pluginsView, setPluginsView] = createSignal(false);
  const [composerCollapsed, setComposerCollapsed] = createSignal(false);
  const [toasts, setToasts] = createSignal<string[]>([]);
  const toast = (msg: string) => setToasts((prev) => [...prev, msg]);

  const rawSessions = [
    normalizeSession(
      {
        id: coordId,
        cwd: "/workspace/indirect",
        title: "Ship Native Swarm Mode UI",
        model: "anthropic/claude-opus-4-6",
        status: "idle",
        pinned: true,
        createdAt: now - 600_000,
        updatedAt: now - 3_000,
        kind: "main",
        swarmSummary: { active: true, working: 2, total: 5, needsYou: 3, stalled: true },
        options: {
          effort: "high",
          mode: "agentic",
          skills: [{ name: "swarm" }, { name: "security_audit" }],
          access: "ask",
        },
      },
      hostId,
    ),
    normalizeSession(
      {
        id: "sess-regular",
        cwd: "/workspace/indirect",
        title: "Refine design tokens",
        model: "anthropic/claude-sonnet-4-6",
        status: "idle",
        createdAt: now - 900_000,
        updatedAt: now - 120_000,
        kind: "main",
        options: {
          effort: "medium",
          mode: "agentic",
          skills: [{ name: "build" }],
          access: "auto",
        },
      },
      hostId,
    ),
  ];

  const [sessions] = createSignal<SessionSummary[]>(rawSessions);
  const [projects] = createSignal<Project[]>([
    {
      id: "proj-1",
      hostId,
      name: "indirect",
      path: "/workspace/indirect",
      createdAt: now - 1_200_000,
      folderStatus: "available",
      trusted: true,
      trustState: "trusted",
    },
  ]);

  const [activeSessionId, setActiveSessionId] = createSignal(coordId);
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

  const coordMessages = [
    {
      id: "m-u1",
      role: "user",
      content: [{ type: "text", text: "Orchestrate Phase 2 Swarm Mode UI with parallel workers and verify dark, light, and mobile layouts." }],
    },
    {
      id: "m-a1",
      role: "assistant",
      content: [
        {
          type: "tool_use",
          id: "tc-sw-add",
          name: "swarm",
          input: {
            action: "add",
            name: "ui-author",
            workspace: "share",
            model: "anthropic/claude-sonnet-4-6",
            brief: "Build the 4-tab Swarm Panel, Lightbox, and Hive/Mentions replay graph.",
          },
        },
        {
          type: "tool_use",
          id: "tc-sw-plan",
          name: "swarm_plan",
          input: {
            goal: { title: "Ship Native Swarm Mode UI", line: "4-tab panel + Lightbox + Hive/Mentions replay" },
            threads: [
              { id: "th-ui", title: "Swarm Panel UI", tasks: ["ui-author", "ui-helper"] },
              { id: "th-api", title: "Daemon Protocol", tasks: ["api-author"] },
            ],
          },
        },
        {
          type: "tool_use",
          id: "tc-sw-post",
          name: "post_message",
          input: { text: "@ui-author @qa-verifier Kickoff complete — track updates on #design." },
        },
        {
          type: "tool_use",
          id: "tc-sw-read",
          name: "read_board",
          input: { since: 4 },
        },
        {
          type: "tool_use",
          id: "tc-sw-wait",
          name: "swarm_wait",
          input: { since: 8, mentions_only: true },
        },
      ],
    },
    {
      id: "m-tr1",
      role: "tool",
      content: [
        { type: "tool_result", tool_use_id: "tc-sw-add", content: "Spawned ui-author in share worktree." },
        { type: "tool_result", tool_use_id: "tc-sw-plan", content: "Updated plan.json." },
        { type: "tool_result", tool_use_id: "tc-sw-post", content: "Posted #4", details: { seq: 4 } },
        {
          type: "tool_result",
          tool_use_id: "tc-sw-read",
          content: JSON.stringify({
            head: 8,
            messages: [
              { seq: 6, agent: "ui-author", text: "Captured dark overview baseline." },
              { seq: 8, agent: "qa-verifier", text: "[done] Verified Overview light/dark tokens." },
            ],
          }),
        },
        { type: "tool_result", tool_use_id: "tc-sw-wait", content: "Woken on #9" },
      ],
    },
    {
      id: "m-a2",
      role: "assistant",
      content: [
        {
          type: "text",
          text: "Swarm is underway across **ui-author**, **api-author**, and **qa-verifier**. Follow progress in the [Open Swarm Board](swarm:board) or jump directly to [QA verification #8](swarm:board/8).",
        },
      ],
    },
  ];

  function buildWorkerPayload(convId: string) {
    if (convId === coordId) {
      return {
        id: coordId,
        cwd: "/workspace/indirect",
        title: "Ship Native Swarm Mode UI",
        model: "anthropic/claude-opus-4-6",
        status: "idle",
        kind: "main",
        options: { effort: "high", mode: "agentic", skills: [{ name: "swarm" }, { name: "security_audit" }], access: "ask" },
        skills: {
          swarm: { priority: 0, active: true, usable: "deny" },
          security_audit: { priority: 1, active: true, usable: "ask" },
        },
        messages: coordMessages,
      };
    }
    const member = swarm.activeSwarm()?.members.find((m) => m.conversationId === convId);
    const isQa = convId === "conv-qa-verifier";
    const profile = member?.role === "monitor" ? "swarm_monitor" : "swarm_worker";
    return {
      id: convId,
      cwd: member?.workspacePath || "/workspace/indirect",
      sourceCwd: "/workspace/indirect",
      title: member?.name || convId,
      model: member?.model || "anthropic/claude-sonnet-4-6",
      status: convId === "conv-ui-author" ? "running" : "idle",
      kind: "swarm_worker",
      parentSessionId: coordId,
      rootSessionId: coordId,
      swarmId: "sw-phase2",
      agentName: member?.name || convId,
      agentRole: member?.role || "worker",
      agentProfile: profile,
      workspaceMode: member?.workspaceMode,
      swarmKilled: Boolean(member?.killed),
      options: { effort: "medium", mode: "agentic", skills: [{ name: profile }], access: "ask" },
      skills: { [profile]: { priority: 0, active: true, usable: "inherit" } },
      messages: [
        {
          id: `${convId}-u1`,
          role: "user",
          content: [
            {
              type: "text",
              text: isQa
                ? "Run Playwright checks across 1440px dark/light and 390px mobile."
                : "Build the 4-tab Swarm panel with Hive & Mentions graph and verify zero overflow at 390px.",
            },
          ],
        },
        {
          id: `${convId}-a1`,
          role: "assistant",
          content: [
            {
              type: "text",
              text: isQa
                ? "Verified Overview light/dark tokens and zero overflow at 390px."
                : "Implemented `SwarmPane`, `SwarmOverviewTab`, `SwarmBoardTab`, `SwarmMembersTab`, and `SwarmGraphTab` with 100% semantic design tokens. Running `bun run build:web` now.",
            },
          ],
        },
      ],
    };
  }

  const send = (payload: DaemonCommand) => {
    sent.push(payload);
    if (payload.type === "get_swarm_screenshot") {
      const hit = MOCK_SHOTS[payload.path];
      queueMicrotask(() => {
        swarm.handleMessage({
          type: "swarm_screenshot_data",
          requestId: payload.requestId,
          sessionId: payload.sessionId,
          swarmId: "sw-phase2",
          path: payload.path,
          ok: Boolean(hit),
          ...(hit ? { mediaType: hit.mediaType, data: hit.data } : { error: "Not found" }),
        } as DaemonMessage);
      });
    } else if (payload.type === "get_swarm_board") {
      queueMicrotask(() => {
        swarm.handleMessage({
          type: "swarm_board_page",
          requestId: payload.requestId,
          sessionId: payload.sessionId,
          swarmId: "sw-phase2",
          messages: EARLIER_MESSAGES,
          hasMore: false,
          earliestSeq: 1,
          headSeq: 9,
        } as DaemonMessage);
      });
    } else if (payload.type === "get_session") {
      queueMicrotask(() => {
        const snap = buildWorkerPayload(payload.sessionId);
        const msg = {
          type: "session_data",
          requestId: payload.requestId,
          sessionId: payload.sessionId,
          session: snap,
        } as DaemonMessage;
        if (childInspector.handleMessage(msg)) return;
        if (payload.sessionId === activeSessionId()) {
          if (snap.kind === "swarm_worker") {
            const norm = normalizeSession(snap as any, hostId);
            setActiveChildSession((prev) => ({
              ...norm,
              parentSessionId: norm.parentSessionId || prev?.parentSessionId || coordId,
              rootSessionId: norm.rootSessionId || prev?.rootSessionId || coordId,
              swarmKilled: norm.swarmKilled ?? prev?.swarmKilled,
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
      payload.type === "swarm_kill_member" ||
      payload.type === "swarm_switch_model" ||
      payload.type === "swarm_steer_member" ||
      payload.type === "swarm_nudge_coordinator"
    ) {
      queueMicrotask(() => {
        swarm.handleMessage({
          type: "swarm_action_result",
          requestId: payload.requestId,
          ok: true,
        } as DaemonMessage);
      });
    }
  };

  const bg = createBackground({
    send,
    isOpen: () => true,
    getSessionId: activeSessionId,
    toast,
  });

  const subagents = createSubagents({
    send,
    isOpen: () => true,
    getSessionId: () => rootSessionId(),
    toast,
  });

  const childInspector = createChildInspector({
    send,
    isOpen: () => true,
    getActiveSessionId: activeSessionId,
  });

  const swarm = createSwarm({
    send,
    isOpen: () => true,
    getSessionId: () => rootSessionId(),
    toast,
    onInspectMemberSession: (convId) => childInspector.inspect(convId),
    onCloseMemberSession: () => childInspector.close(),
  });

  const isChildView = createMemo(() => {
    const sid = activeSessionId();
    if (!sid) return false;
    if (sessions().some((s) => s.id === sid)) return false;
    return (
      activeChildSession()?.id === sid ||
      Boolean(activeChildParentId()) ||
      subagents.isKnownChildSession(sid) ||
      swarm.isKnownSwarmWorkerSession(sid)
    );
  });

  // Reactive subscribe_session / unsubscribe_session for full-screen worker view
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
  options.setActiveModel("anthropic/claude-opus-4-6");
  options.applyOptions({
    effort: "high",
    mode: "agentic",
    skills: [{ name: "swarm" }, { name: "security_audit" }],
    access: "ask",
  });
  options.applySessionSkills({
    swarm: { priority: 0, active: true, usable: "deny" },
    security_audit: { priority: 1, active: true, usable: "ask" },
  });

  // Hydrate rich Phase 2 Swarm snapshot
  const initialSnapshot: SwarmStateSnapshot = {
    swarmId: "sw-phase2",
    coordinatorSessionId: coordId,
    title: "Native Swarm Mode UI",
    phase: "open",
    headSeq: 9,
    tailFromSeq: 4,
    totalMessages: 9,
    members: [
      {
        name: "coordinator",
        conversationId: coordId,
        role: "coordinator",
        runState: "waiting",
        wakeMode: "mentions",
        waitSince: 9,
        lastReadSeq: 9,
        lastPostSeq: 4,
        model: "anthropic/claude-opus-4-6",
        modelDisplayName: "Claude Opus 4.6",
        workspaceMode: "inherit",
        killed: false,
        createdAt: now - 600_000,
      },
      {
        name: "ui-author",
        conversationId: "conv-ui-author",
        role: "worker",
        addedBy: "coordinator",
        runState: "waiting",
        wakeMode: "mentions",
        waitSince: 6,
        lastReadSeq: 8,
        lastPostSeq: 6,
        model: "anthropic/claude-sonnet-4-6",
        modelDisplayName: "Claude Sonnet 4.6",
        workspaceMode: "share",
        workspacePath: "C:/cache/ic-sw/ab12/ui-author",
        channels: ["design"],
        activeBgCount: 1,
        activeBgLabel: "bun run build:web",
        hasPendingApproval: true,
        killed: false,
        createdAt: now - 580_000,
      },
      {
        name: "ui-helper",
        conversationId: "conv-ui-helper",
        role: "worker",
        addedBy: "ui-author",
        runState: "waiting",
        wakeMode: "mentions",
        waitSince: 7,
        lastReadSeq: 8,
        lastPostSeq: 7,
        model: "anthropic/claude-sonnet-4-6",
        modelDisplayName: "Claude Sonnet 4.6",
        workspaceMode: "inherit",
        channels: ["design"],
        killed: false,
        createdAt: now - 520_000,
      },
      {
        name: "api-author",
        conversationId: "conv-api-author",
        role: "worker",
        addedBy: "coordinator",
        runState: "waiting",
        wakeMode: "mentions",
        waitSince: 5,
        lastReadSeq: 9,
        lastPostSeq: 5,
        model: "openai/gpt-5.4",
        modelDisplayName: "GPT-5.4",
        workspaceMode: "branch",
        workspacePath: "C:/cache/ic-sw/ab12/api-author",
        lastError: "Quota limit reached (429) — switch model to resume",
        lastErrorKind: "quota",
        killed: false,
        createdAt: now - 585_000,
      },
      {
        name: "qa-verifier",
        conversationId: "conv-qa-verifier",
        role: "worker",
        addedBy: "coordinator",
        runState: "killed",
        wakeMode: "mentions",
        waitSince: 8,
        lastReadSeq: 8,
        lastPostSeq: 8,
        model: "google/gemini-2.5-pro",
        modelDisplayName: "Gemini 2.5 Pro",
        workspaceMode: "inherit",
        killed: true,
        createdAt: now - 560_000,
      },
      {
        name: "legacy-migrator",
        conversationId: "conv-legacy-migrator",
        role: "worker",
        addedBy: "coordinator",
        runState: "killed",
        wakeMode: "mentions",
        waitSince: 4,
        lastReadSeq: 4,
        model: "anthropic/claude-sonnet-4-6",
        modelDisplayName: "Claude Sonnet 4.6",
        workspaceMode: "share",
        workspacePath: "C:/cache/ic-sw/ab12/legacy-migrator",
        killed: true,
        createdAt: now - 570_000,
      },
      {
        name: "monitor",
        conversationId: "conv-monitor",
        role: "monitor",
        runState: "waiting",
        wakeMode: "anything",
        waitSince: 9,
        lastReadSeq: 9,
        lastPostSeq: 9,
        model: "anthropic/claude-sonnet-4-6",
        workspaceMode: "inherit",
        killed: false,
        createdAt: now - 595_000,
      },
    ],
    messages: INITIAL_BOARD_MESSAGES,
    channels: [
      { name: "design", topic: "Visual craft & tokens", createdBy: "coordinator", createdSeq: 3, members: ["coordinator", "ui-author", "ui-helper"] },
      { name: "qa", topic: "Browser checks", createdBy: "coordinator", createdSeq: 4, members: ["coordinator", "qa-verifier"] },
    ],
    plan: {
      goal: {
        title: "Ship Native Swarm Mode UI",
        line: "4-tab docked Swarm Panel, Lightbox compare, Hive & Mentions replay, and mobile Drawer.",
      },
      tasks: {
        "ui-author": "4-tab Swarm Panel + Hive & Mentions SVG graph",
        "ui-helper": "Board filters, channel pills, and categorical tokens",
        "api-author": "Wire protocol hydration and pagination handlers",
        "qa-verifier": "1440px dark/light + 390px mobile visual checks",
        "legacy-migrator": "Optional v1 import script (stopped early)",
      },
      threads: [
        { id: "th-ui", title: "Swarm Panel UI", goal: "Overview, Board, Members, Graph", tasks: ["ui-author", "ui-helper"] },
        { id: "th-api", title: "Daemon Protocol", goal: "Incremental delta & replay paging", tasks: ["api-author"] },
        { id: "th-qa", title: "Verification", goal: "Zero-regression browser suite", tasks: ["qa-verifier"] },
        { id: "th-legacy", title: "Legacy Cleanup", goal: "Superseded migration helper", tasks: ["legacy-migrator"] },
      ],
    },
    screenshots: [
      { id: "sh-1", seq: 6, agent: "ui-author", path: "C:/work/shots/overview-dark.png", caption: "Dark overview baseline", time: "2026-12-17T09:06:30Z" },
      { id: "sh-2", seq: 7, agent: "ui-helper", path: "C:/work/shots/board-stream.png", caption: "Filtered board stream", time: "2026-12-17T09:08:15Z" },
      { id: "sh-3", seq: 8, agent: "qa-verifier", path: "C:/work/shots/overview-light.png", caption: "Light overview verified", time: "2026-12-17T09:11:02Z" },
    ],
    stallBanner: {
      seq: 9,
      agent: "monitor",
      target: "api-author",
      text: "api-author hit 429 quota while awaiting follow-up on #5; switch model or nudge coordinator.",
      time: "2026-12-17T09:14:40Z",
    },
    replyAsk: "Should we keep the desktop docked Swarm panel expanded by default on ultrawide monitors?",
    createdAt: now - 600_000,
    updatedAt: now - 2_000,
  };

  swarm.handleMessage({
    type: "swarm_state",
    sessionId: coordId,
    swarm: initialSnapshot,
  } as DaemonMessage);

  // Set lastSeenSeq to 7 so Board tab displays unread dot & New since #7 divider
  swarm.markBoardSeen(7, coordId);
  // Force lastSeenSeq down to 7 cleanly by pushing seq 8 & 9 after baseline? Wait:
  // markBoardSeen only advances upward; let's emit seq 9 via swarm_board_message after hydrating up to 7!
  swarm.reset();
  swarm.handleMessage({
    type: "swarm_state",
    sessionId: coordId,
    swarm: {
      ...initialSnapshot,
      headSeq: 7,
      totalMessages: 7,
      messages: INITIAL_BOARD_MESSAGES.slice(0, 4),
      screenshots: initialSnapshot.screenshots?.slice(0, 2),
      stallBanner: null,
    },
  } as DaemonMessage);
  swarm.handleMessage({
    type: "swarm_board_message",
    sessionId: coordId,
    swarmId: "sw-phase2",
    headSeq: 8,
    message: INITIAL_BOARD_MESSAGES[4]!,
    screenshots: [initialSnapshot.screenshots![2]!],
  } as DaemonMessage);
  swarm.handleMessage({
    type: "swarm_board_message",
    sessionId: coordId,
    swarmId: "sw-phase2",
    headSeq: 9,
    message: INITIAL_BOARD_MESSAGES[5]!,
  } as DaemonMessage);
  swarm.handleMessage({
    type: "swarm_stall",
    sessionId: coordId,
    swarmId: "sw-phase2",
    stallBanner: initialSnapshot.stallBanner,
  } as DaemonMessage);

  // Enqueue a Swarm worker approval (source: "swarm") so it bubbles to BOTH TranscriptView & Overview "Needs you"
  subagents.noteChildApprovalRequest({
    type: "tool_approval_request",
    sessionId: "conv-ui-author",
    parentSessionId: coordId,
    rootSessionId: coordId,
    agentName: "ui-author",
    agentRole: "worker",
    source: "swarm",
    callId: "call-swarm-1",
    tool: "bash",
    args: { command: "bun scripts/check-design-tokens.ts", summary: "Verify Swarm design token hygiene" },
    capability: "exec",
    target: "bun scripts/check-design-tokens.ts",
    reason: "Validate Swarm CSS variables across all themes.",
    risk: "low",
    accessMode: "ask",
    canAllowSession: true,
    canAllowAlways: true,
    proposedRule: { id: "r-swarm-tokens", effect: "allow", kind: "exec", pattern: "bun scripts/check-design-tokens.ts" },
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

  function selectSession(id: string) {
    if (activeSessionId() === id && !isChildView()) return;
    options.setModeMenuOpen(false);
    options.setAccessMenuOpen(false);
    childInspector.close();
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

  function openChildSession(
    childId: string,
    opts?: { parentSessionId?: string; closeSwarmPane?: boolean },
  ) {
    const cid = (childId || "").trim();
    if (!cid) return;
    options.setModeMenuOpen(false);
    options.setAccessMenuOpen(false);
    childInspector.close();
    if (opts?.closeSwarmPane !== false) {
      swarm.closePane();
    }
    if (activeSessionId() === cid) return;
    const sw = swarm.activeSwarm();
    const member = sw?.members.find((m) => m.conversationId === cid && m.role !== "coordinator");
    const pid = opts?.parentSessionId || rootSessionId() || coordId;
    const profile = member?.role === "monitor" ? "swarm_monitor" : "swarm_worker";
    const optimistic: SessionSummary = {
      id: cid,
      hostId,
      cwd: member?.workspacePath || "/workspace/indirect",
      sourceCwd: "/workspace/indirect",
      title: member?.name || cid,
      model: member?.model || "anthropic/claude-sonnet-4-6",
      status: member?.runState === "working" ? "running" : "idle",
      pinned: false,
      createdAt: member?.createdAt || now,
      updatedAt: now,
      kind: "swarm_worker",
      parentSessionId: pid,
      rootSessionId: pid,
      swarmId: sw?.swarmId,
      agentName: member?.name || cid,
      agentRole: member?.role || "worker",
      agentProfile: profile,
      workspaceMode: member?.workspaceMode,
      swarmKilled: Boolean(member?.killed),
      options: { effort: "medium", mode: "agentic", skills: [{ name: profile }], access: "ask" },
      skills: { [profile]: { priority: 0, active: true, usable: "inherit" } },
    };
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

  // Coordinator transcript showcasing all 5 Swarm tools + clickable swarm:board & swarm:board/8 links
  transcriptHook.applySnapshot(coordId, buildWorkerPayload(coordId) as any);

  // Escape handler mirroring IndirectCodePage cascade
  onMount(() => {
    const onResize = () => setIsMobile(window.innerWidth < 768);
    const onKey = (e: KeyboardEvent) => {
      if (e.key !== "Escape" || e.defaultPrevented) return;
      if (document.querySelector('[role="dialog"]:not([data-state="closing"]):not([data-floatmenu])')) return;
      if (document.querySelector("[data-floatmenu]")) {
        options.setModeMenuOpen(false);
        options.setAccessMenuOpen(false);
        swarm.setModelSwitcherMember(null);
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
    };
    window.addEventListener("resize", onResize);
    window.addEventListener("keydown", onKey);
    onCleanup(() => {
      window.removeEventListener("resize", onResize);
      window.removeEventListener("keydown", onKey);
    });
  });

  (window as any).__swarmFixture = {
    sent,
    toasts,
    swarm,
    subagents,
    childInspector,
    options,
    activeSessionId,
    isChildView,
    openChildSession,
    returnToParentSession,
    setModeMenuOpen: options.setModeMenuOpen,
    composerCollapsed,
    setComposerCollapsed,
  };

  const activeModelName = createMemo(
    () => GATEWAY_MODELS.find((m) => m.id === options.activeModel())?.name || options.activeModel() || "Model",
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
    refreshModels: async () => {
      (window as any).__refreshModelsCount = ((window as any).__refreshModelsCount || 0) + 1;
    },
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
    effortPickerBody: () => null,
    modelPickerBody: () => null,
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
    closeMenus: () => {
      options.setModeMenuOpen(false);
      options.setAccessMenuOpen(false);
    },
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
      swarm={swarm}
      modal={modalValue}
      ui={uiValue}
    >
      <WorkspaceShell>
        <WorkspaceLayout
          sidebar={<WorkspaceSidebar />}
          rightPane={<SwarmPane />}
        >
          <TranscriptView />
          <Composer />
        </WorkspaceLayout>
      </WorkspaceShell>
    </RemoteCodeProvider>
  );
}

render(() => <FixtureApp />, document.getElementById("root")!);
