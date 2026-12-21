import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRoot, createSignal } from "solid-js";
import { isChildRelayFrame } from "../server/routes/relay";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import { createComposer } from "../web/src/indirect-code/hooks/useComposer";
import { createProjects } from "../web/src/indirect-code/hooks/useProjects";
import { createSessionOptions } from "../web/src/indirect-code/hooks/useSessionOptions";
import { createTranscript } from "../web/src/indirect-code/hooks/useTranscript";
import { createTurnNotify } from "../web/src/indirect-code/hooks/useTurnNotify";
import {
  isChildSessionKind,
  isHarnessAssistantSession,
  normalizeSession,
} from "../web/src/indirect-code/store/sessions";
import type {
  HarnessStarterSource,
  Project,
  SessionSummary,
  SkillConfig,
} from "../web/src/indirect-code/types";
import {
  HARNESS_ASSISTANT_SUBTITLE,
  harnessStartersFor,
} from "../web/src/indirect-code/utils/harnessAssistant";
import { effectiveBaseSkills } from "../web/src/indirect-code/utils/modeSkills";

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

function makeCatalog(): Record<string, SkillConfig> {
  return {
    build: {
      name: "build",
      displayName: "Build",
      description: "Implement and edit code in the workspace",
      body: "",
      enabled: true,
      base: true,
      mode: "agentic",
      icon: "iconoven:hammer",
      order: 10,
      usable: "deny",
      source: "builtin",
    },
    plan: {
      name: "plan",
      displayName: "Plan",
      description: "Design plans before editing",
      body: "",
      enabled: true,
      base: true,
      mode: "agentic",
      icon: "iconoven:list-checks",
      order: 20,
      usable: "deny",
      source: "builtin",
    },
    talk: {
      name: "talk",
      displayName: "Talk",
      description: "Conversational assistant",
      body: "",
      enabled: true,
      base: true,
      mode: "talk",
      icon: "iconoven:messages",
      approvalMode: "yolo",
      order: 40,
      usable: "deny",
      source: "builtin",
    },
    harness_assistant: {
      name: "harness_assistant",
      displayName: "Harness Assistant",
      description: "Configure host settings, plugins, skills, MCPs, and recover sessions",
      body: "",
      enabled: true,
      base: true,
      mode: "agentic",
      icon: "iconoven:wrench",
      usable: "never",
      source: "builtin",
    },
  };
}

describe("Harness Assistant session kind propagation & Home visibility", () => {
  test("normalizeSession preserves harness_assistant kind from kind / sessionKind / session_kind", () => {
    const a = normalizeSession({ id: "s1", cwd: "/home/alice", kind: "harness_assistant" }, "h1");
    const b = normalizeSession({ id: "s2", cwd: "/home/alice", sessionKind: "harness_assistant" }, "h1");
    const c = normalizeSession({ id: "s3", cwd: "/home/alice", session_kind: "harness_assistant" }, "h1");
    expect(a.kind).toBe("harness_assistant");
    expect(b.kind).toBe("harness_assistant");
    expect(c.kind).toBe("harness_assistant");
  });

  test("isChildSessionKind treats ONLY subagent and swarm_worker as child sessions (never harness_assistant)", () => {
    expect(isChildSessionKind("subagent")).toBe(true);
    expect(isChildSessionKind("swarm_worker")).toBe(true);
    expect(isChildSessionKind("harness_assistant")).toBe(false);
    expect(isChildSessionKind("main")).toBe(false);
    expect(isChildSessionKind(undefined)).toBe(false);
  });

  test("isHarnessAssistantSession detects kind, sessionKind, session_kind, active primary skill, and options fallback", () => {
    expect(isHarnessAssistantSession({ kind: "harness_assistant" })).toBe(true);
    expect(isHarnessAssistantSession({ sessionKind: "harness_assistant" })).toBe(true);
    expect(isHarnessAssistantSession({ session_kind: "harness_assistant" })).toBe(true);
    expect(
      isHarnessAssistantSession({
        kind: "main",
        skills: {
          harness_assistant: { priority: 0, active: true },
          extra: { priority: 1, active: true },
        },
      }),
    ).toBe(true);
    expect(
      isHarnessAssistantSession({
        skills: {
          build: { priority: 0, active: true },
          harness_assistant: { priority: 1, active: true },
        },
      }),
    ).toBe(false);
    expect(
      isHarnessAssistantSession({
        skills: {
          harness_assistant: { priority: 0, active: false },
          build: { priority: 1, active: true },
        },
      }),
    ).toBe(false);
    expect(
      isHarnessAssistantSession({
        options: { skills: [{ name: "harness_assistant" }] },
      }),
    ).toBe(true);
    expect(
      isHarnessAssistantSession({
        kind: "main",
        options: { skills: [{ name: "build" }] },
      }),
    ).toBe(false);
    expect(isHarnessAssistantSession(null)).toBe(false);
    expect(isHarnessAssistantSession(undefined)).toBe(false);
  });

  test("harness_assistant sessions appear in Projects -> Home (not hidden, not in Talk)", () => {
    const projectsList: Project[] = [
      { id: "home", hostId: "h1", name: "Home", path: "/home/alice", createdAt: 1, protected: true },
      { id: "app", hostId: "h1", name: "my-app", path: "/home/alice/my-app", createdAt: 2 },
    ];
    const harnessSess = normalizeSession(
      {
        id: "ha-1",
        cwd: "/home/alice",
        title: "Fix MCP server",
        model: "gpt-5",
        status: "idle",
        createdAt: 100,
        updatedAt: 200,
        kind: "harness_assistant",
        options: { effort: "medium", mode: "agentic", skills: [{ name: "harness_assistant" }], access: "auto" },
        skills: { harness_assistant: { priority: 0, active: true, usable: "inherit" } },
      },
      "h1",
    );
    const talkSess = normalizeSession(
      {
        id: "talk-1",
        cwd: "/home/alice",
        title: "Casual chat",
        model: "gpt-5",
        status: "idle",
        createdAt: 90,
        updatedAt: 150,
        kind: "main",
        options: { effort: "medium", mode: "talk", skills: [{ name: "talk" }], access: "full" },
      },
      "h1",
    );
    const appSess = normalizeSession(
      {
        id: "app-1",
        cwd: "/home/alice/my-app",
        title: "Build feature",
        model: "gpt-5",
        status: "idle",
        createdAt: 80,
        updatedAt: 120,
        kind: "main",
        options: { effort: "medium", mode: "agentic", skills: [{ name: "build" }], access: "auto" },
      },
      "h1",
    );

    const visibleMirrorRows = [harnessSess, talkSess, appSess].filter(
      (s) => !isChildSessionKind(s.kind),
    );
    expect(visibleMirrorRows.map((s) => s.id)).toContain("ha-1");

    let disposeRoot = () => {};
    const proj = createRoot((dispose) => {
      disposeRoot = dispose;
      return createProjects({
        send: () => {},
        isOpen: () => true,
        getHostId: () => "h1",
        sessions: () => visibleMirrorRows,
        projects: () => projectsList,
        toast: () => {},
        showConfirm: async () => true,
        isHostOnline: () => true,
      });
    });

    try {
      expect(proj.isTalkSession(harnessSess)).toBe(false);
      expect(proj.projectSessions("home").map((s) => s.id)).toEqual(["ha-1"]);
      expect(proj.projectSessions("app").map((s) => s.id)).toEqual(["app-1"]);
      expect(proj.talkSessions().map((s) => s.id)).toEqual(["talk-1"]);
    } finally {
      disposeRoot();
    }
  });

  test("turn notifications treat harness_assistant as a regular user session (not a suppressed child)", () => {
    const toasts: string[] = [];
    const sess: SessionSummary = normalizeSession(
      {
        id: "ha-notify",
        cwd: "/home/alice",
        title: "Host health check",
        kind: "harness_assistant",
        options: { effort: "medium", mode: "agentic", skills: [], access: "auto" },
        skills: { harness_assistant: { priority: 0, active: true, usable: "inherit" } },
      },
      "h1",
    );

    let disposeRoot = () => {};
    const notify = createRoot((dispose) => {
      disposeRoot = dispose;
      return createTurnNotify({
        hosts: () => [{ id: "h1", name: "Workstation", status: "online" } as any],
        sessions: () => [sess],
        toast: (msg) => toasts.push(msg),
        onOpenSession: () => {},
        activeHostId: () => "h1",
        activeSessionId: () => "other-session",
        isActivelyViewingSession: () => false,
        playSound: () => {},
      });
    });

    try {
      notify.setEnabled(true);
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "ha-notify",
        status: "running",
        sessionKind: "harness_assistant",
      });
      notify.noteMessage({
        type: "session_status",
        hostId: "h1",
        sessionId: "ha-notify",
        status: "idle",
        sessionKind: "harness_assistant",
      });
      expect(toasts.some((t) => t.includes("Host health check"))).toBe(true);
    } finally {
      disposeRoot();
    }
  });

  test("relay isChildRelayFrame returns false for harness_assistant (preserving Web Push) and true for subagent/swarm_worker", () => {
    expect(
      isChildRelayFrame({
        type: "session_status",
        sessionId: "ha-1",
        sessionKind: "harness_assistant",
        status: "idle",
      }),
    ).toBe(false);
    expect(
      isChildRelayFrame({
        type: "agent_event",
        sessionId: "ha-1",
        kind: "harness_assistant",
        event: { type: "turn_end" },
      }),
    ).toBe(false);
    expect(
      isChildRelayFrame({
        type: "session_data",
        session: {
          id: "ha-1",
          title: "Harness Assistant",
          sessionKind: "harness_assistant",
          kind: "harness_assistant",
        },
      }),
    ).toBe(false);

    expect(
      isChildRelayFrame({
        type: "session_status",
        sessionId: "sub-1",
        sessionKind: "subagent",
        status: "idle",
      }),
    ).toBe(true);
    expect(
      isChildRelayFrame({
        type: "session_status",
        sessionId: "sw-1",
        sessionKind: "swarm_worker",
        status: "idle",
      }),
    ).toBe(true);
    expect(
      isChildRelayFrame({
        type: "session_data",
        session: { id: "sub-1", sessionKind: "subagent" },
      }),
    ).toBe(true);
    expect(
      isChildRelayFrame({
        type: "session_data",
        session: { id: "sw-1", sessionKind: "swarm_worker" },
      }),
    ).toBe(true);
  });
});

describe("Harness Assistant locked mode & useSessionOptions invariants", () => {
  test("harness_assistant (usable: never) stays excluded from normal effectiveBaseSkills", () => {
    const catalog = makeCatalog();
    expect(effectiveBaseSkills(catalog).map((s) => s.name)).toEqual(["build", "plan", "talk"]);
    expect(effectiveBaseSkills(catalog, "agentic").map((s) => s.name)).toEqual(["build", "plan"]);
    expect(effectiveBaseSkills(catalog, "talk").map((s) => s.name)).toEqual(["talk"]);
  });

  test("useSessionOptions preserves harness_assistant primary skill, blocks mode/skill changes, and still allows Model/Effort/Access", () => {
    const catalog = makeCatalog();
    const sent: DaemonCommand[] = [];
    const [sid, setSid] = createSignal("ha-session-1");
    const [locked, setLocked] = createSignal(true);

    let disposeRoot = () => {};
    const opts = createRoot((dispose) => {
      disposeRoot = dispose;
      return createSessionOptions({
        send: (cmd) => sent.push(cmd),
        getSessionId: sid,
        getSkill: (name) => catalog[name],
        getSkillCatalog: () => catalog,
        isSkillsLoaded: () => true,
        listBaseSkills: () => effectiveBaseSkills(catalog, "agentic").map((s) => s.name),
        getAllBaseSkills: () => new Set(Object.keys(catalog)),
        getLockedMode: () => "agentic",
        getDefaultAccess: () => "auto",
        isHarnessAssistantSession: locked,
      });
    });

    try {
      // Loading a harness_assistant session keeps harness_assistant untouched (never replaces with build)
      opts.applySessionSkills({
        harness_assistant: { priority: 0, active: true, usable: "inherit" },
      });
      expect(opts.selectedSkills()).toEqual(["harness_assistant"]);
      expect(opts.agentMode()).toBe("agentic");
      expect(opts.pendingMode()).toBe("agentic");

      // Attempting to switch base skill, switch mode, or open mode menu are all blocked no-ops
      opts.syncSkills(["build"]);
      opts.setAgentMode("talk");
      opts.setModeMenuOpen(true);
      expect(opts.selectedSkills()).toEqual(["harness_assistant"]);
      expect(opts.agentMode()).toBe("agentic");
      expect(opts.modeMenuOpen()).toBe(false);
      expect(sent.filter((c) => c.type === "update_skills")).toHaveLength(0);

      // Model, Effort, and Access changes still persist via configure_session without polluting LastSelection
      opts.setActiveModel("claude-sonnet");
      opts.setEffort("high");
      opts.setAccessMode("ask");
      opts.configureSession();

      const cfg = sent.find((c) => c.type === "configure_session") as
        | Extract<DaemonCommand, { type: "configure_session" }>
        | undefined;
      expect(cfg).toBeDefined();
      expect(cfg?.sessionId).toBe("ha-session-1");
      expect(cfg?.model).toBe("claude-sonnet");
      expect(cfg?.options.mode).toBe("agentic");
      expect(cfg?.options.effort).toBe("high");
      expect(cfg?.options.access).toBe("ask");
      expect(cfg?.options.skills).toEqual([{ name: "harness_assistant" }]);
      expect(opts.getLastLocalSelection()).toBeUndefined();

      // Leaving harness_assistant back to a normal draft unlocks mode switching cleanly
      setLocked(false);
      setSid("");
      opts.resetDraftSkills({ mode: "agentic", skills: [{ name: "build" }] });
      expect(opts.selectedSkills()).toEqual(["build"]);
      opts.setModeMenuOpen(true);
      expect(opts.modeMenuOpen()).toBe(true);
    } finally {
      disposeRoot();
    }
  });

  test("useSessionOptions in Harness Assistant draft (empty sessionId) keeps local Model/Effort/Access without sending configure_session", () => {
    const catalog = makeCatalog();
    const sent: DaemonCommand[] = [];
    const [sid] = createSignal("");
    const [locked] = createSignal(true);

    let disposeRoot = () => {};
    const opts = createRoot((dispose) => {
      disposeRoot = dispose;
      return createSessionOptions({
        send: (cmd) => sent.push(cmd),
        getSessionId: sid,
        getSkill: (name) => catalog[name],
        getSkillCatalog: () => catalog,
        isSkillsLoaded: () => true,
        listBaseSkills: () => effectiveBaseSkills(catalog, "agentic").map((s) => s.name),
        getAllBaseSkills: () => new Set(Object.keys(catalog)),
        getLockedMode: () => "agentic",
        getDefaultAccess: () => "auto",
        isHarnessAssistantSession: locked,
      });
    });

    try {
      opts.applySessionSkills({
        harness_assistant: { priority: 0, active: true, usable: "inherit" },
      });
      opts.setActiveModel("claude-sonnet");
      opts.setEffort("high");
      opts.setAccessMode("ask");
      opts.configureSession();

      // Must NEVER send configure_session with empty sessionId (which would overwrite host lastSelection)
      expect(sent.filter((c) => c.type === "configure_session")).toHaveLength(0);
      expect(opts.getLastLocalSelection()).toBeUndefined();
      // Local draft options still reflect the user's choices for when create_session fires on first send
      expect(opts.activeModel()).toBe("claude-sonnet");
      expect(opts.sessionOptions()).toEqual({
        effort: "high",
        mode: "agentic",
        skills: [{ name: "harness_assistant" }],
        access: "ask",
      });
    } finally {
      disposeRoot();
    }
  });
});

describe("Contextual starter chips catalog & IconOven icon validation", () => {
  test("every HarnessStarterSource maps to exact contextual starter labels and non-empty prompts", () => {
    const expectedLabels: Record<HarnessStarterSource, string[]> = {
      plugins: [
        "Create a new plugin",
        "Troubleshoot a plugin error",
        "Add a hook or rule to a plugin",
        "Validate & reload installed plugins",
      ],
      mcps: [
        "Install & test an MCP server",
        "Fix a failing MCP connection",
        "Inspect MCP tools & permissions",
      ],
      skills: [
        "Create a custom JS skill",
        "Extend build mode with a skill",
        "Fix a skill load error",
      ],
      secrets: [
        "Help set up secrets safely",
        "Troubleshoot vault or secret placeholders",
      ],
      settings: [
        "Run a full host health check",
        "Diagnose or recover a broken session",
        "Configure permissions & settings",
        "Create a plugin or install an MCP",
      ],
    };

    for (const [src, labels] of Object.entries(expectedLabels) as Array<[HarnessStarterSource, string[]]>) {
      const chips = harnessStartersFor(src);
      expect(chips.map((c) => c.label)).toEqual(labels);
      for (const chip of chips) {
        expect(chip.id.length).toBeGreaterThan(0);
        expect(chip.prompt.trim().length).toBeGreaterThan(20);
        expect(chip.icon.startsWith("iconoven:")).toBe(true);
      }
    }

    // Undefined source falls back to settings defaults
    expect(harnessStartersFor(undefined)).toEqual(harnessStartersFor("settings"));
    expect(HARNESS_ASSISTANT_SUBTITLE).toContain("Configure host settings");
  });

  test("every iconoven:* icon used by Harness Assistant UI files resolves non-hidden in @iconify-json/iconoven", () => {
    const iconovenRaw = JSON.parse(
      readFileSync(path.join(ROOT, "node_modules/@iconify-json/iconoven/icons.json"), "utf8"),
    ) as {
      icons: Record<string, { body: string; hidden?: boolean }>;
      aliases?: Record<string, { parent: string }>;
    };
    const resolves = (name: string, seen = new Set<string>()): boolean => {
      if (seen.has(name) || name.endsWith("-sharp")) return false;
      seen.add(name);
      if (iconovenRaw.icons[name]) return !iconovenRaw.icons[name]!.hidden;
      const alias = iconovenRaw.aliases?.[name];
      return alias?.parent ? resolves(alias.parent, seen) : false;
    };

    const files = [
      "web/src/indirect-code/utils/harnessAssistant.ts",
      "web/src/indirect-code/components/HarnessAssistantHero.tsx",
      "web/src/indirect-code/components/plugins/PluginsView.tsx",
      "web/src/indirect-code/modals/SettingsModal.tsx",
      "web/src/indirect-code/components/composer/ToolbarContext.tsx",
    ];
    const invalid: string[] = [];
    for (const rel of files) {
      const src = readWeb(rel);
      for (const m of src.matchAll(/iconoven:([a-z0-9-]+)/g)) {
        if (!resolves(m[1]!)) invalid.push(`${rel}:iconoven:${m[1]}`);
      }
    }
    expect(invalid).toEqual([]);
  });
});

interface HarnessSsrBundle {
  renderPluginsViewSsr: (opts: {
    tab: "plugins" | "mcps" | "skills" | "secrets";
    online?: boolean;
  }) => string;
  renderSettingsModalSsr: (opts: {
    open?: boolean;
    online?: boolean;
    saving?: boolean;
    dirty?: boolean;
  }) => string;
  renderToolbarContextSsr: (opts: {
    harness: boolean;
    mobile?: boolean;
    draftMode?: boolean;
  }) => string;
  renderHarnessHeroSsr: (opts: {
    source: HarnessStarterSource;
  }) => string;
  renderTranscriptEmptySsr: (opts: {
    harness: boolean;
    source?: HarnessStarterSource;
    hasMessages?: boolean;
    sessionLoaded?: boolean;
  }) => string;
  renderStatusBannersDraftSsr: (opts: {
    harness: boolean;
    source?: HarnessStarterSource;
  }) => string;
  renderComposerFooterDraftSsr: (opts: {
    harness: boolean;
  }) => string;
}

describe("Harness Assistant SSR rendering (PluginsView, SettingsModal, ToolbarContext, Hero)", () => {
  let ssr: HarnessSsrBundle;

  beforeAll(async () => {
    const virtualEntryPath = path.join(ROOT, "web/src/indirect-code/__ssr_harness_ui_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      plugins: [
        {
          name: "solid-ssr-harness-ui",
          setup(build) {
            build.onResolve({ filter: /__ssr_harness_ui_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));

            build.onLoad({ filter: /__ssr_harness_ui_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { RemoteCodeProvider } from "./ctx";
                import { PluginsView } from "./components/plugins/PluginsView";
                import { SettingsModal } from "./modals/SettingsModal";
                import { ToolbarContext } from "./components/composer/ToolbarContext";
                import { StatusBanners } from "./components/composer/StatusBanners";
                import { ComposerFooter } from "./components/composer/ComposerFooter";
                import { HarnessAssistantHero } from "./components/HarnessAssistantHero";
                import { TranscriptView } from "./components/TranscriptView";

                const CATALOG = {
                  build: { name: "build", displayName: "Build", description: "Build code", body: "", enabled: true, base: true, mode: "agentic", icon: "iconoven:hammer", order: 10, usable: "deny", source: "builtin" },
                  talk: { name: "talk", displayName: "Talk", description: "Chat", body: "", enabled: true, base: true, mode: "talk", icon: "iconoven:messages", approvalMode: "yolo", order: 40, usable: "deny", source: "builtin" },
                  harness_assistant: { name: "harness_assistant", displayName: "Harness Assistant", description: "Configure host", body: "", enabled: true, base: true, mode: "agentic", icon: "iconoven:wrench", usable: "never", source: "builtin" },
                };

                function baseProvider(overrides = {}) {
                  const online = overrides.online ?? true;
                  const host = {
                    activeHost: () => ({ id: "h1", name: "Workstation", status: online ? "online" : "offline" }),
                    activeHostId: () => "h1",
                    hosts: () => [{ id: "h1", name: "Workstation", status: online ? "online" : "offline" }],
                    connectionState: () => (online ? "connected" : "disconnected"),
                    wsOpen: () => online,
                    send: () => {},
                    ...overrides.host,
                  };
                  const session = {
                    sessions: () => [],
                    projects: () => [{ id: "home", hostId: "h1", name: "Home", path: "/home/alice", createdAt: 1, protected: true }],
                    activeSession: () => overrides.activeSession ?? null,
                    currentProject: () => ({ id: "home", hostId: "h1", name: "Home", path: "/home/alice", createdAt: 1, protected: true }),
                    activeProject: () => ({ id: "home", hostId: "h1", name: "Home", path: "/home/alice", createdAt: 1, protected: true }),
                    activeSessionId: () => overrides.activeSession?.id ?? "",
                    isHarnessAssistant: () => Boolean(overrides.harness),
                    harnessStarterSource: () => overrides.source ?? "settings",
                    createHarnessAssistantSession: () => {},
                    isChildView: () => false,
                    draftMode: () => Boolean(overrides.draftMode),
                    creatingSession: () => false,
                    selectSession: () => {},
                    startNewConversation: () => {},
                    deleteSession: () => {},
                    newestSessionProjectId: () => "home",
                    workspace: () => null,
                    workspaceBlocked: () => false,
                    workspacePath: () => "/home/alice",
                    workspaceState: () => "available",
                    checkWorkspace: () => {},
                    sessionFilter: () => "",
                    setSessionFilter: () => {},
                    queueDaemonSearch: () => {},
                    searchResults: () => [],
                    setSearchResults: () => {},
                    matchQuery: () => true,
                    matchedByCwd: () => false,
                    sortedSessions: (x) => x,
                    projectMenuOpen: () => false,
                    setProjectMenuOpen: () => {},
                    pickProject: () => {},
                    openNewProjectModal: () => {},
                    ...overrides.session,
                  };
                  const transcript = {
                    messages: () => overrides.messages ?? [],
                    sessionLoaded: () => overrides.sessionLoaded ?? true,
                    setSessionLoaded: () => {},
                    renderBlocks: () => overrides.renderBlocks ?? [],
                    visibleBlocks: () => overrides.renderBlocks ?? [],
                    lastVisibleBlockId: () => "",
                    blockRawIdx: () => 0,
                    highlightedMsgIdx: () => null,
                    sessionStatus: () => "idle",
                    sessionCompaction: () => null,
                    historyHasOlder: () => false,
                    historyHasNewer: () => false,
                    historyOldestTurn: () => 0,
                    historyHiddenTurns: () => 0,
                    hiddenSeals: () => 0,
                    loadingOlder: () => false,
                    loadOlder: () => {},
                    turnActivity: () => null,
                    turnClock: () => 0,
                    turnHint: () => "",
                    turnLabel: () => "",
                    todos: () => [],
                    todosOpen: () => false,
                    pendingApproval: () => null,
                    respondApproval: () => {},
                    pendingQuestion: () => null,
                    questionSubmitting: () => false,
                    questionError: () => "",
                    answerQuestion: () => {},
                    editingMsgIdx: () => null,
                    editingMsgText: () => "",
                    editingAttachments: () => [],
                    savingEdit: () => false,
                    forking: () => false,
                    copiedMsgId: () => null,
                    thinkingStart: () => null,
                    thinkingElapsed: () => 0,
                    thinkingIndex: () => 0,
                    toolProgress: () => ({}),
                    toolStarts: () => ({}),
                    specialProgress: () => ({}),
                    setChatContainerRef: () => {},
                    setChatContentRef: () => {},
                    onChatScroll: () => {},
                    transcriptScroll: { isPinned: () => true, detach: () => {}, pin: () => {} },
                    ...overrides.transcript,
                  };
                  const composer = {
                    inputPrompt: () => "",
                    setInputPrompt: () => {},
                    sendPrompt: async () => {},
                    activeModel: () => "gpt-5",
                    activeModelName: () => "GPT-5",
                    effort: () => "medium",
                    agentMode: () => "agentic",
                    setAgentMode: () => {},
                    selectedSkills: () => overrides.selectedSkills ?? (overrides.harness ? ["harness_assistant"] : ["build"]),
                    setSelectedSkills: () => {},
                    syncSkills: () => {},
                    pendingMode: () => "agentic",
                    skillUsables: () => ({}),
                    approvalMode: () => "ask",
                    accessMode: () => "auto",
                    setAccessMode: () => {},
                    isFullAccess: () => false,
                    modeMenuOpen: () => false,
                    setModeMenuOpen: () => {},
                    accessMenuOpen: () => false,
                    setAccessMenuOpen: () => {},
                    addContextOpen: () => false,
                    setAddContextOpen: () => {},
                    configureSession: () => {},
                    activeContext: () => ({ percent: 0, label: "0%", tokensLabel: "0" }),
                    mentions: { begin: () => {}, open: () => false },
                    ...overrides.composer,
                  };
                  const modal = {
                    showConfigModal: () => Boolean(overrides.settingsOpen),
                    savingSettings: () => Boolean(overrides.saving),
                    settingsDirty: () => Boolean(overrides.dirty),
                    settingsChanged: () => false,
                    settingsError: () => "",
                    configLoaded: () => true,
                    daemonSettings: () => ({
                      autoCompactPercent: 80,
                      noAutoTitle: false,
                      defaultAccess: "auto",
                      jailByDefault: true,
                      permissionRules: [],
                      insecureTls: false,
                      httpProxy: "",
                      midTurnSend: "queue",
                    }),
                    setDaemonSettings: () => {},
                    cancelSettings: () => {},
                    saveDaemonConfig: () => {},
                    reloadSettings: () => {},
                    savedSkills: () => CATALOG,
                    skillsLoaded: () => true,
                    skillErrors: () => [],
                    setPreviewFile: () => {},
                    openLightbox: () => {},
                    ...overrides.modal,
                  };
                  const plugins = {
                    plugins: () => [],
                    mcps: () => [],
                    skills: () => CATALOG,
                    skillErrors: () => [],
                    skillFileErrors: () => [],
                    skillTemplates: () => [],
                    skillErrorCount: () => 0,
                    errorCount: () => 0,
                    isPluginEnabled: () => true,
                    isSkillEnabled: () => true,
                    isSkillSavedEnabled: () => true,
                    isSkillToggling: () => false,
                    isPluginSkillsBusy: () => false,
                    secretsConfigured: () => true,
                    secretsLocked: () => false,
                    secretsCount: () => 2,
                    secretsLoading: () => false,
                    secretsLoaded: () => true,
                    secretsSaving: () => false,
                    secrets: () => [],
                    secretsError: () => "",
                    secretAddTrigger: () => 0,
                    fetchSecrets: async () => {},
                    saveSecrets: async () => true,
                    setupSecretsVault: async () => ({ ok: true }),
                    unlockSecretsVault: async () => true,
                    lockSecretsVault: async () => true,
                    changeSecretsPassword: async () => true,
                    resetSecretsVault: async () => true,
                    toast: () => {},
                    refreshingAll: () => false,
                    showPluginFolderModal: () => false,
                    pluginFolderCurrent: () => "",
                    pluginFolderParent: () => "",
                    pluginFolderLoading: () => false,
                    pluginFolderError: () => "",
                    pluginFolderEntries: () => [],
                    closePluginFolderBrowser: () => {},
                    confirmPluginFolderPick: () => {},
                    browsePluginFolders: () => {},
                    openInstallPluginModal: () => {},
                    openAddMcpModal: () => {},
                    openEditSkillModal: () => {},
                    requestAddSecret: () => {},
                    refreshPlugins: async () => {},
                    refreshMcpServer: async () => {},
                    refreshSkills: async () => {},
                    refreshSecrets: async () => {},
                    getLogoDataUrl: () => undefined,
                    pluginDetails: () => ({}),
                    pluginDetailLoading: () => ({}),
                    pluginDetailErrors: () => ({}),
                    mcpDetails: () => ({}),
                    mcpDetailLoading: () => ({}),
                    mcpDetailErrors: () => ({}),
                    skillDetails: () => ({}),
                    skillDetailLoading: () => ({}),
                    skillDetailErrors: () => ({}),
                    addSecretNonce: () => 0,
                    ...overrides.plugins,
                  };
                  const ui = {
                    isMobile: () => Boolean(overrides.mobile),
                    composerCollapsed: () => false,
                    toggleComposerCollapsed: () => {},
                    usageOpen: () => false,
                    setUsageOpen: () => {},
                    closeMenus: () => {},
                    historyView: () => false,
                    setHistoryView: () => {},
                    pluginsView: () => Boolean(overrides.pluginsView),
                    setPluginsView: () => {},
                    openPluginsView: () => {},
                    pluginsRoute: () => ({ tab: overrides.tab ?? "plugins" }),
                    setPluginsRoute: () => {},
                    closeSidebarOnMobile: () => {},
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
                    toast: () => {},
                    turnNotify: {
                      notifyOn: () => false,
                      setEnabled: () => {},
                      soundOn: () => false,
                      setSound: () => {},
                      permission: () => "default",
                      testNotify: () => {},
                    },
                    pushSub: { supported: () => false, state: () => "off", sync: async () => {} },
                    daemonUpdate: {
                      info: () => null,
                      toggle: () => {},
                      checkNow: () => {},
                      applying: () => false,
                      apply: () => {},
                    },
                    ...overrides.ui,
                  };
                  const goal = {
                    activeGoal: () => null,
                    visibleGoal: () => null,
                    openStartModal: () => {},
                  };
                  return {
                    host,
                    session,
                    transcript,
                    turnChanges: { balloons: () => [], isExpanded: () => false, toggleExpanded: () => {}, requestBalloons: () => {} },
                    composer,
                    queue: { queues: () => ({}), queueOf: () => [], passiveItems: () => [] },
                    background: { jobs: () => [], sessionJobs: () => [], running: () => [], output: () => ({}), clock: () => 0 },
                    goal,
                    plugins,
                    modal,
                    ui,
                  };
                }

                export function renderPluginsViewSsr(opts) {
                  const p = baseProvider({ tab: opts.tab, online: opts.online ?? true, pluginsView: true });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <PluginsView />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderSettingsModalSsr(opts) {
                  const p = baseProvider({
                    settingsOpen: opts.open ?? true,
                    online: opts.online ?? true,
                    saving: opts.saving ?? false,
                    dirty: opts.dirty ?? false,
                  });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <SettingsModal />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderToolbarContextSsr(opts) {
                  const activeSession = opts.draftMode
                    ? null
                    : {
                        id: opts.harness ? "ha-1" : "main-1",
                        hostId: "h1",
                        cwd: "/home/alice",
                        title: opts.harness ? "Harness Assistant" : "Main chat",
                        model: "gpt-5",
                        status: "idle",
                        pinned: false,
                        createdAt: 1,
                        updatedAt: 1,
                        kind: opts.harness ? "harness_assistant" : "main",
                        options: { effort: "medium", mode: "agentic", skills: [], access: "auto" },
                        skills: opts.harness
                          ? { harness_assistant: { priority: 0, active: true, usable: "inherit" } }
                          : { build: { priority: 0, active: true, usable: "inherit" } },
                      };
                  const p = baseProvider({
                    harness: opts.harness,
                    mobile: opts.mobile ?? false,
                    draftMode: opts.draftMode ?? false,
                    activeSession,
                  });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <ToolbarContext />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderHarnessHeroSsr(opts) {
                  const p = baseProvider({ harness: true, source: opts.source });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <HarnessAssistantHero />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderTranscriptEmptySsr(opts) {
                  const msg = {
                    id: "m1",
                    role: "user",
                    srcIdx: 0,
                    blocks: [{ type: "text", text: "Hello" }],
                  };
                  const activeSession = {
                    id: opts.harness ? "ha-1" : "main-1",
                    hostId: "h1",
                    cwd: "/home/alice",
                    title: "Session",
                    model: "gpt-5",
                    status: "idle",
                    pinned: false,
                    createdAt: 1,
                    updatedAt: 1,
                    kind: opts.harness ? "harness_assistant" : "main",
                    options: { effort: "medium", mode: "agentic", skills: [], access: "auto" },
                  };
                  const p = baseProvider({
                    harness: opts.harness,
                    source: opts.source ?? "settings",
                    activeSession,
                    sessionLoaded: opts.sessionLoaded ?? true,
                    messages: opts.hasMessages ? [msg] : [],
                    renderBlocks: opts.hasMessages ? [{ kind: "single", id: "b1", turnKey: "t1", msg }] : [],
                  });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <TranscriptView />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderStatusBannersDraftSsr(opts) {
                  const p = baseProvider({
                    harness: opts.harness,
                    source: opts.source ?? "settings",
                    draftMode: true,
                    activeSession: null,
                  });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <StatusBanners />
                    </RemoteCodeProvider>
                  ));
                }

                export function renderComposerFooterDraftSsr(opts) {
                  const p = baseProvider({
                    harness: opts.harness,
                    draftMode: true,
                    activeSession: null,
                  });
                  return renderToString(() => (
                    <RemoteCodeProvider {...p}>
                      <ComposerFooter />
                    </RemoteCodeProvider>
                  ));
                }
              `;
              const transformed = await transformAsync(entryCode, {
                filename: virtualEntryPath,
                presets: [[solidPreset, { generate: "ssr", hydratable: false }]],
                babelrc: false,
                configFile: false,
              });
              return { contents: transformed?.code ?? entryCode, loader: "js" };
            });

            build.onResolve({ filter: /^virtual:icons$/ }, () => ({
              path: "virtual:icons",
              namespace: "virtual-icons",
            }));
            build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
              contents: `
                export const registry = new Proxy({}, {
                  get(_target, prop) {
                    if (typeof prop !== "string") return undefined;
                    return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                  }
                });
                export const icons = registry;
                export default registry;
              `,
              loader: "js",
            }));

            build.onLoad({ filter: /\.css$/ }, () => ({
              contents: "",
              loader: "js",
            }));

            build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
              if (args.path.endsWith("__ssr_harness_ui_entry__.tsx")) {
                return undefined;
              }
              let code = await readFile(args.path, "utf8");
              // Render <Portal> children inline during SSR so modal footer markup is verifiable.
              if (args.path.endsWith("dialog.tsx")) {
                code = code.replace(
                  'import { Portal } from "solid-js/web";',
                  "const Portal = (p: { children: any }) => p.children;",
                );
              }
              const out = await transformAsync(code, {
                filename: args.path,
                presets: [
                  [solidPreset, { generate: "ssr", hydratable: false }],
                  [tsPreset, { isTSX: true, allExtensions: true }],
                ],
                sourceMaps: false,
                babelrc: false,
                configFile: false,
              });
              return { contents: out?.code ?? code, loader: "js" };
            });
          },
        },
      ],
    });

    if (!buildRes.success || buildRes.outputs.length === 0) {
      throw new Error(
        `Failed to bundle SSR Harness Assistant UI test harness: ${JSON.stringify(buildRes.logs)}`,
      );
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(
      `data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`
    );
    ssr = mod as HarnessSsrBundle;
  }, 20_000);

  test("PluginsView renders data-harness-assistant-trigger='addons' beside primary CTA across all tabs", () => {
    const cases: Array<{
      tab: "plugins" | "mcps" | "skills" | "secrets";
      expectedAssistantLabel: string;
      expectedPrimaryText: string;
    }> = [
      { tab: "plugins", expectedAssistantLabel: "Create", expectedPrimaryText: "Install" },
      { tab: "mcps", expectedAssistantLabel: "Create", expectedPrimaryText: "Add" },
      { tab: "skills", expectedAssistantLabel: "Create", expectedPrimaryText: "New" },
      { tab: "secrets", expectedAssistantLabel: "Assistant", expectedPrimaryText: "Add" },
    ];

    for (const c of cases) {
      const html = ssr.renderPluginsViewSsr({ tab: c.tab, online: true });
      expect(html).toContain('data-harness-assistant-trigger="addons"');
      expect(html).toContain('data-glyph="iconoven:wrench"');
      expect(html).toContain(`<span class="hidden sm:inline">${c.expectedAssistantLabel}</span>`);
      expect(html).toContain(`>${c.expectedAssistantLabel}<`);
      expect(html).toContain(c.expectedPrimaryText);
      // Trigger sits immediately before the primary CTA button
      const triggerIdx = html.indexOf('data-harness-assistant-trigger="addons"');
      const primaryIdx = html.indexOf("ui-button-primary", triggerIdx);
      expect(triggerIdx).toBeGreaterThan(-1);
      expect(primaryIdx).toBeGreaterThan(triggerIdx);
    }

    const offlineHtml = ssr.renderPluginsViewSsr({ tab: "plugins", online: false });
    const offlineBtn = offlineHtml.match(/<button[^>]*data-harness-assistant-trigger="addons"[^>]*>/);
    expect(offlineBtn).not.toBeNull();
    expect(offlineBtn![0]).toContain("disabled");
  });

  test("SettingsModal renders data-harness-assistant-trigger='settings' in footer and disables when offline or saving", () => {
    const html = ssr.renderSettingsModalSsr({ open: true, online: true, saving: false });
    expect(html).toContain('data-harness-assistant-trigger="settings"');
    expect(html).toContain('data-glyph="iconoven:wrench"');
    expect(html).toContain(">Harness Assistant<");
    expect(html).toContain(
      'data-rc-tip="Open a Harness Assistant session to configure host settings or troubleshoot sessions"',
    );
    const activeBtn = html.match(/<button[^>]*data-harness-assistant-trigger="settings"[^>]*>/);
    expect(activeBtn).not.toBeNull();
    expect(activeBtn![0]).not.toContain("disabled");

    const offlineHtml = ssr.renderSettingsModalSsr({ open: true, online: false, saving: false });
    const offlineBtn = offlineHtml.match(/<button[^>]*data-harness-assistant-trigger="settings"[^>]*>/);
    expect(offlineBtn![0]).toContain("disabled");

    const savingHtml = ssr.renderSettingsModalSsr({ open: true, online: true, saving: true });
    const savingBtn = savingHtml.match(/<button[^>]*data-harness-assistant-trigger="settings"[^>]*>/);
    expect(savingBtn![0]).toContain("disabled");
  });

  test("ToolbarContext renders locked mode pill on harness_assistant sessions and normal picker on standard sessions", () => {
    const lockedHtml = ssr.renderToolbarContextSsr({ harness: true, mobile: false });
    expect(lockedHtml).toContain('data-mode-locked="harness_assistant"');
    expect(lockedHtml).toContain('data-glyph="iconoven:wrench"');
    expect(lockedHtml).toContain("Harness Assistant");
    expect(lockedHtml).toContain('data-glyph="iconoven:lock"');
    expect(lockedHtml).toContain("opacity-65");
    expect(lockedHtml).toContain('data-rc-tip="Mode is locked for Harness Assistant sessions"');
    // Interactive mode picker button is absent while locked
    expect(lockedHtml).not.toContain("rc-mode-trigger-pill");
    // Access selector remains functional
    expect(lockedHtml).toContain('data-access-mode="auto"');

    const normalHtml = ssr.renderToolbarContextSsr({ harness: false, mobile: false });
    expect(normalHtml).not.toContain('data-mode-locked="harness_assistant"');
    expect(normalHtml).toContain("rc-mode-trigger-pill");
    expect(normalHtml).toContain(">Build<");
    expect(normalHtml).not.toContain("Harness Assistant");

    // In Harness Assistant draft mode (before first message), the mode pill stays locked too
    const draftLockedHtml = ssr.renderToolbarContextSsr({ harness: true, mobile: false, draftMode: true });
    expect(draftLockedHtml).toContain('data-mode-locked="harness_assistant"');
    expect(draftLockedHtml).not.toContain("rc-mode-trigger-pill");
    expect(draftLockedHtml).toContain('data-access-mode="auto"');

    const draftNormalHtml = ssr.renderToolbarContextSsr({ harness: false, mobile: false, draftMode: true });
    expect(draftNormalHtml).not.toContain('data-mode-locked="harness_assistant"');
    expect(draftNormalHtml).toContain("rc-mode-trigger-pill");
  });

  test("StatusBanners and ComposerFooter adapt cleanly for Harness Assistant draft mode", () => {
    const harnessDraftBanner = ssr.renderStatusBannersDraftSsr({ harness: true, source: "mcps" });
    expect(harnessDraftBanner).toContain("data-harness-assistant-hero");
    expect(harnessDraftBanner).toContain('data-harness-starter-source="mcps"');
    expect(harnessDraftBanner).toContain("Install &amp; test an MCP server");

    const normalDraftBanner = ssr.renderStatusBannersDraftSsr({ harness: false });
    expect(normalDraftBanner).not.toContain("data-harness-assistant-hero");

    const harnessDraftFooter = ssr.renderComposerFooterDraftSsr({ harness: true });
    expect(harnessDraftFooter).not.toContain("data-draft-project");

    const normalDraftFooter = ssr.renderComposerFooterDraftSsr({ harness: false });
    expect(normalDraftFooter).toContain("data-draft-project");
  });

  test("HarnessAssistantHero and empty TranscriptView render contextual starter chips per source and hide once messages exist", () => {
    const sources: HarnessStarterSource[] = ["plugins", "mcps", "skills", "secrets", "settings"];
    for (const source of sources) {
      const html = ssr.renderHarnessHeroSsr({ source });
      expect(html).toContain("data-harness-assistant-hero");
      expect(html).toContain(`data-harness-starter-source="${source}"`);
      expect(html).toContain('data-glyph="iconoven:wrench"');
      expect(html).toContain(HARNESS_ASSISTANT_SUBTITLE.replaceAll("&", "&amp;"));
      for (const chip of harnessStartersFor(source)) {
        expect(html).toContain(`data-harness-starter-chip="${chip.id}"`);
        expect(html).toContain(`>${chip.label.replaceAll("&", "&amp;")}<`);
      }
    }

    const emptyHarnessHtml = ssr.renderTranscriptEmptySsr({
      harness: true,
      source: "mcps",
      hasMessages: false,
      sessionLoaded: true,
    });
    expect(emptyHarnessHtml).toContain("data-harness-assistant-hero");
    expect(emptyHarnessHtml).toContain("Install &amp; test an MCP server");

    // Switching to / reloading an existing harness session must NOT flash the empty hero while unloaded.
    const loadingHarnessHtml = ssr.renderTranscriptEmptySsr({
      harness: true,
      source: "mcps",
      hasMessages: false,
      sessionLoaded: false,
    });
    expect(loadingHarnessHtml).not.toContain("data-harness-assistant-hero");

    const nonEmptyHarnessHtml = ssr.renderTranscriptEmptySsr({
      harness: true,
      source: "mcps",
      hasMessages: true,
      sessionLoaded: true,
    });
    expect(nonEmptyHarnessHtml).not.toContain("data-harness-assistant-hero");

    const emptyNormalHtml = ssr.renderTranscriptEmptySsr({
      harness: false,
      source: "plugins",
      hasMessages: false,
      sessionLoaded: true,
    });
    expect(emptyNormalHtml).not.toContain("data-harness-assistant-hero");
  });
});

describe("Harness Assistant wiring & click behavior contracts", () => {
  test("HarnessAssistantHero chip click fills draft without auto-sending, expands collapsed composer, and focuses #rc-composer", () => {
    const heroSrc = readWeb("web/src/indirect-code/components/HarnessAssistantHero.tsx");
    expect(heroSrc).toContain("c.setInputPrompt(chip.prompt)");
    expect(heroSrc).toContain("if (ui.composerCollapsed?.())");
    expect(heroSrc).toContain("ui.setComposerCollapsed?.(false)");
    expect(heroSrc).toContain("requestAnimationFrame");
    expect(heroSrc).toContain('document.querySelector<HTMLTextAreaElement>("#rc-composer")');
    expect(heroSrc).toContain("el.focus()");
    expect(heroSrc).not.toContain("sendPrompt");
  });

  test("useComposer /skills shows locked toast in harness_assistant sessions instead of opening mode picker", async () => {
    const toasts: Array<{ message: string; kind?: string }> = [];
    let modeMenuOpened = false;
    let disposeRoot = () => {};
    const prevDoc = (globalThis as any).document;
    const prevWin = (globalThis as any).window;
    const prevRaf = (globalThis as any).requestAnimationFrame;
    const prevCaf = (globalThis as any).cancelAnimationFrame;
    if (typeof prevDoc === "undefined") {
      (globalThis as any).document = {
        hidden: false,
        addEventListener() {},
        removeEventListener() {},
      };
    }
    if (typeof prevRaf === "undefined") {
      (globalThis as any).requestAnimationFrame = () => 1;
    }
    if (typeof prevCaf === "undefined") {
      (globalThis as any).cancelAnimationFrame = () => {};
    }
    try {
      await new Promise<void>((resolve, reject) => {
        createRoot(async (dispose) => {
          disposeRoot = dispose;
          try {
            const transcript = createTranscript({
              send: () => {},
              isOpen: () => true,
              getSessionId: () => "ha-1",
              getHostId: () => "h1",
              toast: () => {},
              showChoice: async () => null,
              onTurnIdle: () => {},
              onUsageContext: () => {},
            });
            expect(transcript.sessionLoaded()).toBe(false);
            transcript.applySnapshot("ha-1", { id: "ha-1", status: "idle", messages: [] });
            expect(transcript.sessionLoaded()).toBe(true);
            transcript.resetForSession();
            expect(transcript.sessionLoaded()).toBe(false);

            const composer = createComposer({
              send: () => {},
              isOpen: () => true,
              isDisposed: () => false,
              getSessionId: () => "ha-1",
              getHostId: () => "h1",
              getProjectId: () => "home",
              getModel: () => "gpt-5",
              getOptions: () => ({
                effort: "medium",
                mode: "agentic",
                skills: [{ name: "harness_assistant" }],
                access: "auto",
              }),
              isSessionRunning: () => false,
              isWorkspaceBlocked: () => false,
              checkWorkspace: () => {},
              isHostOnline: () => true,
              isHarnessAssistantSession: () => true,
              toast: (message, kind) => toasts.push({ message, kind }),
              t: transcript,
              o: {
                configureSession: () => {},
                setActiveModel: () => {},
                setEffort: () => {},
                setModeMenuOpen: (open) => {
                  if (open) modeMenuOpened = true;
                },
              },
              onClearConversation: () => {},
              onBeginConversation: () => {},
              isCreatingSession: () => false,
            });

            composer.setInputPrompt("/skills");
            await composer.sendPrompt();
            expect(modeMenuOpened).toBe(false);
            expect(toasts).toEqual([
              {
                message: "Mode and skills are locked for Harness Assistant sessions",
                kind: "err",
              },
            ]);
            expect(composer.inputPrompt()).toBe("");
            resolve();
          } catch (err) {
            reject(err);
          }
        });
      });
    } finally {
      disposeRoot();
      if (prevDoc === undefined) delete (globalThis as any).document;
      if (prevWin === undefined) delete (globalThis as any).window;
      if (prevRaf === undefined) delete (globalThis as any).requestAnimationFrame;
      if (prevCaf === undefined) delete (globalThis as any).cancelAnimationFrame;
    }
  });

  test("PluginsView & SettingsModal wire triggers cleanly (including dirty discard confirmation in Settings)", () => {
    const pluginsViewSrc = readWeb("web/src/indirect-code/components/plugins/PluginsView.tsx");
    expect(pluginsViewSrc).toContain("s.createHarnessAssistantSession?.(activeTab())");
    expect(pluginsViewSrc).toContain('data-harness-assistant-trigger="addons"');

    const settingsSrc = readWeb("web/src/indirect-code/modals/SettingsModal.tsx");
    expect(settingsSrc).toContain('data-harness-assistant-trigger="settings"');
    expect(settingsSrc).toContain("m.settingsDirty()");
    expect(settingsSrc).toContain("m.cancelSettings()");
    expect(settingsSrc).toContain('session?.createHarnessAssistantSession?.("settings")');
  });

  test("IndirectCodePage opens Harness Assistant in lazy draft mode and creates the session only on first send", () => {
    const pageSrc = readWeb("web/src/indirect-code/IndirectCodePage.tsx");
    expect(pageSrc).toContain("function createHarnessAssistantSession(source?: HarnessStarterSource)");
    expect(pageSrc).toContain('sessionKind: "harness_assistant"');
    expect(pageSrc).toContain("setHarnessStarterState({ sessionId: r.id, source: starterSrc })");
    expect(pageSrc).toContain("isHarnessAssistantSession: () => isHarnessAssistant()");
    expect(pageSrc).toContain('document.querySelector<HTMLTextAreaElement>("#rc-composer")?.focus()');

    // createHarnessAssistantSession opens draft mode locally and NEVER sends create_session eagerly
    const openFnSlice = pageSrc.slice(
      pageSrc.indexOf("function createHarnessAssistantSession(source?: HarnessStarterSource)"),
      pageSrc.indexOf("async function deleteSession("),
    );
    expect(openFnSlice).toContain('setDraftKind("harness_assistant")');
    expect(openFnSlice).toContain("setDraftMode(true)");
    expect(openFnSlice).toContain('composer.setInputPrompt("")');
    expect(openFnSlice).not.toContain('type: "create_session"');

    // beginConversationWith lazily sends create_session with sessionKind: "harness_assistant" when sending in harness draft
    const beginFnSlice = pageSrc.slice(
      pageSrc.indexOf("function beginConversationWith()"),
      pageSrc.indexOf("function createHarnessAssistantSession("),
    );
    expect(beginFnSlice).toContain("const harness = isHarnessDraft();");
    expect(beginFnSlice).toContain('sessionKind: "harness_assistant"');

    // session_created preserves firstDraft & attachments and delivers sendPrompt()
    const createdSlice = pageSrc.slice(
      pageSrc.indexOf('case "session_created":'),
      pageSrc.indexOf('case "project_created":'),
    );
    const harnessBranch = createdSlice.slice(
      createdSlice.indexOf("if (wasHarnessCreate)"),
      createdSlice.indexOf("setDraftMode(false);\n        setLiveSessionAttention(null);\n        const firstDraft = composer.inputPrompt();"),
    );
    expect(harnessBranch).toContain("const firstDraft = composer.inputPrompt();");
    expect(harnessBranch).toContain('setDraftKind("normal")');
    expect(harnessBranch).toContain("composer.setInputPrompt(firstDraft)");
    expect(harnessBranch).toContain("void composer.sendPrompt();");
    expect(harnessBranch).not.toContain("composer.clearAttachments()");
    expect(harnessBranch).toContain("break;");

    const forkedSlice = pageSrc.slice(
      pageSrc.indexOf('case "session_forked":'),
      pageSrc.indexOf('case "session_created":'),
    );
    expect(forkedSlice).toContain("setLiveCreatedSession(normalizeSession(msg.session, hosts.activeHostId()))");
  });

  test("useComposer isolates Harness Assistant draft text from normal new-conversation drafts", async () => {
    const storage = new Map<string, string>();
    const prevStorage = (globalThis as any).localStorage;
    (globalThis as any).localStorage = {
      getItem: (k: string) => storage.get(k) ?? null,
      setItem: (k: string, v: string) => storage.set(k, v),
      removeItem: (k: string) => storage.delete(k),
    };
    let disposeRoot = () => {};
    try {
      const [isHarness, setIsHarness] = createSignal(false);
      await new Promise<void>((resolve, reject) => {
        createRoot((dispose) => {
          disposeRoot = dispose;
          try {
            const composer = createComposer({
              send: () => {},
              isOpen: () => true,
              isDisposed: () => false,
              getSessionId: () => "",
              getHostId: () => "h1",
              getProjectId: () => "home",
              getModel: () => "gpt-5",
              getOptions: () => ({
                effort: "medium",
                mode: "agentic",
                skills: [{ name: isHarness() ? "harness_assistant" : "build" }],
                access: "auto",
              }),
              isSessionRunning: () => false,
              isWorkspaceBlocked: () => false,
              checkWorkspace: () => {},
              isHostOnline: () => true,
              isHarnessAssistantSession: isHarness,
              toast: () => {},
              t: {
                transcriptScroll: { pin: () => {} },
                fetchSession: () => {},
              } as any,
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

            // Normal draft text goes to :new
            composer.setInputPrompt("refactor normal project");
            expect(composer.inputPrompt()).toBe("refactor normal project");

            // Switching to Harness Assistant draft flushes :new and isolates :harness_assistant
            setIsHarness(true);
            composer.setInputPrompt("");
            expect(storage.get("llmgw-draft:h1:new")).toBe("refactor normal project");
            expect(composer.inputPrompt()).toBe("");

            composer.setInputPrompt("inspect my plugins");
            expect(composer.inputPrompt()).toBe("inspect my plugins");

            // Leaving back to normal draft flushes :harness_assistant and reads :new via draftScope()
            setIsHarness(false);
            composer.setInputPrompt((prev) => prev);
            expect(composer.inputPrompt()).toBe("refactor normal project");
            expect(storage.get("llmgw-draft:h1:harness_assistant")).toBe("inspect my plugins");
            resolve();
          } catch (err) {
            reject(err);
          }
        });
      });
    } finally {
      disposeRoot();
      if (prevStorage === undefined) delete (globalThis as any).localStorage;
      else (globalThis as any).localStorage = prevStorage;
    }
  });

  test("ToolbarContext blocks base skill and add-on edits while isHarnessAssistant() or isAppBuilder() is true", () => {
    const toolbarSrc = readWeb("web/src/indirect-code/components/composer/ToolbarContext.tsx");
    expect(toolbarSrc).toContain("const isLockedRole = () => isHarnessAssistant() || isAppBuilder();");
    expect(toolbarSrc).toContain("if (isLockedRole()) return;");
    expect(toolbarSrc).toContain("if (isChildSession() || isLockedRole() || !skillsLoaded()) return [];");
    expect(toolbarSrc).toContain('data-mode-locked={isAppBuilder() ? "app_builder" : "harness_assistant"}');
  });
});
