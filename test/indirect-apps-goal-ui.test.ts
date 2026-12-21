import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import solidPlugin from "../plugins/solid-plugin";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import type { AppRecord, GoalPhase, GoalState, GoalSummary } from "../web/src/indirect-code/types";
import {
  APP_GOAL_TIME_PRESETS,
  appGoalPresetHint,
  appGoalPresetLabel,
  GOAL_TIME_PRESETS,
  validateGoalTimeSpec,
} from "../web/src/indirect-code/utils/goalEvents";

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

const FORBIDDEN_JARGON_RE =
  /\b(?:Goal Judge|goal judge|distiller|sessionKind|skill policy|round\s+\d+)\b/i;
const RAW_TAILWIND_PALETTE_RE =
  /\b(?:bg|text|border|ring|from|to|via|fill|stroke)-(?:emerald|rose|amber|sky|blue|purple|teal|indigo|pink|violet|green|orange|red|yellow|cyan|fuchsia|lime|slate|gray|zinc|stone)-(?:50|100|200|300|400|500|600|700|800|900|950)\b/;
const HEX_COLOR_RE = /#[0-9a-fA-F]{3,8}\b/;

function makeApp(overrides: Partial<AppRecord> = {}): AppRecord {
  return {
    id: "app-1",
    hostId: "h1",
    name: "Habit Studio",
    description: "Daily habit tracker with streaks and weekly reflection.",
    category: "productivity",
    phase: "building",
    runtimeStatus: "stopped",
    hasBackend: true,
    backendMode: "on-demand",
    buildHash: "",
    sessionId: "sess-app-1",
    pendingApproval: false,
    schedules: [],
    capabilities: {
      ai: false,
      notifications: false,
      runCommands: false,
      allowAllWebsites: false,
      allowedDomains: [],
      allowLocalNetwork: false,
      fsMode: "sandbox",
      fsPaths: [],
      secrets: [],
    },
    createdAt: 1000,
    updatedAt: 2000,
    ...overrides,
  };
}

let clientMod: {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createGoal: typeof import("../web/src/indirect-code/hooks/useGoal").createGoal;
  createApps: typeof import("../web/src/indirect-code/hooks/useApps").createApps;
};

let ssrMod: {
  renderAppWorkspaceSsr: (opts: {
    app: AppRecord | null;
    goal?: GoalState | null;
    mirrorGoal?: GoalSummary;
    hasGoalCtx?: boolean;
    sessionStatus?: "idle" | "running";
    activeSessionId?: string;
    pendingQuestion?: {
      id: string;
      questions: Array<{
        header: string;
        question: string;
        options: Array<{ label: string; description?: string }>;
      }>;
    } | null;
    initialEditOpen?: boolean;
    fullscreen?: boolean;
    online?: boolean;
  }) => string;
  renderAppHeaderSsr: (opts: {
    app: AppRecord | null;
    goal?: GoalState | null;
    mirrorGoal?: GoalSummary;
    hasGoalCtx?: boolean;
    activeSessionId?: string;
    viewMode?: "app" | "session";
  }) => string;
  renderToolbarAppBuilderSsr: (opts: {
    goalPhase?: GoalPhase | null;
    hasGoalCtx?: boolean;
    addContextOpen?: boolean;
  }) => string;
  renderAppsStoreSsr: (opts: { apps: AppRecord[]; online?: boolean }) => string;
};

beforeAll(async () => {
  // 1. Client bundle for hook lifecycle tests (useGoal + useApps)
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const clientEntryPath = path.join(ROOT, "web", "src", "indirect-code", "__client_apps_goal_entry__.ts");
  const clientBundle = await Bun.build({
    entrypoints: [clientEntryPath],
    target: "browser",
    format: "esm",
    plugins: [
      {
        name: "solid-client-apps-goal",
        setup(build) {
          build.onResolve({ filter: /__client_apps_goal_entry__\.ts$/ }, () => ({
            path: clientEntryPath,
          }));
          build.onLoad({ filter: /__client_apps_goal_entry__\.ts$/ }, () => ({
            contents: `
              export { createRoot, createSignal } from "solid-js";
              export { createGoal } from "./hooks/useGoal";
              export { createApps } from "./hooks/useApps";
            `,
            loader: "ts",
          }));
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "stub-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-icons" }, () => ({
            contents: "export const registry = {};",
            loader: "js",
          }));
        },
      },
      solidPlugin,
    ],
  });
  if (!clientBundle.success) {
    throw new Error(clientBundle.logs.map(String).join("\n"));
  }
  const clientCode = await clientBundle.outputs[0]!.text();
  const blobUrl = URL.createObjectURL(new Blob([clientCode], { type: "text/javascript" }));
  const g = globalThis as Record<string, any>;
  const hadWindow = "window" in g;
  const prevWindow = g.window;
  const hadDocument = "document" in g;
  const prevDocument = g.document;
  if (!g.document) {
    g.document = {
      compatMode: "CSS1Compat",
      hidden: false,
      documentElement: { dataset: {}, style: {} },
      addEventListener() {},
      removeEventListener() {},
    };
  }
  if (!g.window || typeof g.window !== "object") {
    g.window = {
      document: g.document,
      matchMedia: () => ({ matches: false, addEventListener() {}, removeEventListener() {} }),
      addEventListener() {},
      removeEventListener() {},
    };
  }
  try {
    clientMod = await import(blobUrl);
  } finally {
    URL.revokeObjectURL(blobUrl);
    if (!hadWindow) delete g.window;
    else g.window = prevWindow;
    if (!hadDocument) delete g.document;
    else g.document = prevDocument;
  }

  // 2. SSR bundle for AppWorkspaceView, AppWorkspaceHeader, and ToolbarContext
  const icDir = path.join(ROOT, "web", "src", "indirect-code");
  const ssrEntryPath = path.join(icDir, "__ssr_apps_goal_entry__.tsx");
  const realSolidWebServer = path.join(ROOT, "node_modules", "solid-js", "web", "dist", "server.js");

  const ssrBundle = await Bun.build({
    entrypoints: [ssrEntryPath],
    target: "bun",
    format: "esm",
    external: ["solid-js"],
    plugins: [
      {
        name: "apps-goal-ssr-plugin",
        setup(build) {
          build.onResolve({ filter: /__ssr_apps_goal_entry__\.tsx$/ }, () => ({
            path: ssrEntryPath,
          }));
          build.onResolve({ filter: /^solid-js\/web$/ }, (args) => {
            if (args.namespace === "solid-web-ssr-shim") {
              return { path: realSolidWebServer };
            }
            return { path: "solid-js/web", namespace: "solid-web-ssr-shim" };
          });
          build.onLoad({ filter: /.*/, namespace: "solid-web-ssr-shim" }, () => ({
            contents: `
              export * from ${JSON.stringify(realSolidWebServer)};
              export function Portal(props) { return props.children; }
            `,
            loader: "js",
          }));
          // Stub AppRuntimeFrame for pure SSR rendering without iframe/network side effects
          build.onResolve({ filter: /AppRuntimeFrame$/ }, () => ({
            path: "stub-app-runtime-frame",
            namespace: "stub-runtime-frame",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-runtime-frame" }, () => ({
            contents: `export function AppRuntimeFrame(props) { return null; }`,
            loader: "js",
          }));
          build.onLoad({ filter: /__ssr_apps_goal_entry__\.tsx$/ }, async () => {
            const entryCode = `
              import { renderToString } from "solid-js/web";
              import {
                AppsCtx,
                ComposerCtx,
                GoalCtx,
                HostCtx,
                ModalCtx,
                SessionCtx,
                TranscriptCtx,
                UICtx,
              } from "./ctx";
              import { AppWorkspaceView } from "./components/apps/AppWorkspaceView";
              import { AppWorkspaceHeader } from "./components/apps/AppWorkspaceHeader";
              import { AppsStoreView } from "./components/apps/AppsStoreView";
              import { ToolbarContext } from "./components/composer/ToolbarContext";

              function makeGoalCtx(goalObj, sid) {
                return {
                  goalBySession: () => (sid ? { [sid]: goalObj ?? null } : {}),
                  activeGoal: () => goalObj ?? null,
                  visibleGoal: () => goalObj ?? null,
                  goalForSession: (id) => (id === sid ? (goalObj ?? null) : null),
                  goalSummaryFor: () => undefined,
                  pendingOp: () => null,
                  startModalOpen: () => false,
                  openStartModal: () => {},
                  closeStartModal: () => {},
                  pauseGoal: async () => ({ ok: true }),
                  resumeGoal: async () => ({ ok: true }),
                  extendGoal: async () => ({ ok: true }),
                  clearGoal: async () => ({ ok: true }),
                };
              }

              export function renderAppWorkspaceSsr(opts) {
                const app = opts.app ?? null;
                const sid = app?.sessionId || "";
                const activeSid = opts.activeSessionId !== undefined ? opts.activeSessionId : sid;
                const online = opts.online !== false;
                const hostCtx = {
                  wsOpen: () => online,
                  activeHost: () => ({ id: "h1", status: online ? "online" : "offline" }),
                };
                const sessionsList = sid
                  ? [{ id: sid, kind: "app_builder", goal: opts.mirrorGoal }]
                  : [];
                const sessionCtx = {
                  activeSessionId: () => activeSid,
                  activeSession: () => sessionsList.find((x) => x.id === activeSid) ?? null,
                  sessions: () => sessionsList,
                  selectSession: () => {},
                };
                const transcriptCtx = {
                  sessionStatus: () => opts.sessionStatus ?? "idle",
                  pendingQuestion: () => opts.pendingQuestion ?? null,
                  pendingApproval: () => null,
                  questionSubmitting: () => false,
                  questionError: () => "",
                  answerQuestion: () => {},
                  respondApproval: () => {},
                  cancelCurrentTurn: () => {},
                };
                const composerCtx = {
                  activeModel: () => "claude-sonnet-4",
                  models: () => [{ id: "claude-sonnet-4", name: "Claude Sonnet 4", provider: "anthropic" }],
                  effort: () => "medium",
                  accessMode: () => "auto",
                  refreshModels: async () => {},
                };
                const appsCtx = {
                  apps: () => (app ? [app] : []),
                  appById: (id) => (app && app.id === id ? app : null),
                  createApp: async () => ({ app, sessionId: sid }),
                  updateSettings: async () => app,
                  markAppBuilding: () => {},
                  sendAppPrompt: async () => ({ accepted: true }),
                  startAppGoal: async () => ({ accepted: true }),
                };
                const uiCtx = {
                  isMobile: () => false,
                  toast: () => {},
                  openAppsView: () => {},
                  setAppsRoute: () => {},
                };
                const goalCtx = opts.hasGoalCtx === false ? undefined : makeGoalCtx(opts.goal ?? null, sid);
                const inner = () => (
                  <HostCtx.Provider value={hostCtx}>
                    <SessionCtx.Provider value={sessionCtx}>
                      <TranscriptCtx.Provider value={transcriptCtx}>
                        <ComposerCtx.Provider value={composerCtx}>
                          <AppsCtx.Provider value={appsCtx}>
                            <UICtx.Provider value={uiCtx}>
                              <AppWorkspaceView
                                app={app}
                                fullscreen={Boolean(opts.fullscreen)}
                                onExitFullscreen={() => {}}
                                initialEditOpen={Boolean(opts.initialEditOpen)}
                              />
                            </UICtx.Provider>
                          </AppsCtx.Provider>
                        </ComposerCtx.Provider>
                      </TranscriptCtx.Provider>
                    </SessionCtx.Provider>
                  </HostCtx.Provider>
                );
                return renderToString(() =>
                  goalCtx ? <GoalCtx.Provider value={goalCtx}>{inner()}</GoalCtx.Provider> : inner(),
                );
              }

              export function renderAppHeaderSsr(opts) {
                const app = opts.app ?? null;
                const sid = app?.sessionId || "";
                const activeSid = opts.activeSessionId !== undefined ? opts.activeSessionId : sid;
                const sessionsList = sid
                  ? [{ id: sid, kind: "app_builder", goal: opts.mirrorGoal }]
                  : [];
                const sessionCtx = {
                  activeSessionId: () => activeSid,
                  activeSession: () => sessionsList.find((x) => x.id === activeSid) ?? null,
                  sessions: () => sessionsList,
                  selectSession: () => {},
                };
                const appsCtx = {
                  apps: () => (app ? [app] : []),
                  appById: (id) => (app && app.id === id ? app : null),
                };
                const uiCtx = {
                  sidebarOpen: () => true,
                  appsRoute: () => ({
                    appId: app?.id || "",
                    viewMode: opts.viewMode ?? "app",
                    inspectorOpen: false,
                    inspectorTab: "status",
                    draftNew: !app,
                  }),
                  openAppsView: () => {},
                  setAppsRoute: () => {},
                };
                const goalCtx = opts.hasGoalCtx === false ? undefined : makeGoalCtx(opts.goal ?? null, sid);
                const inner = () => (
                  <SessionCtx.Provider value={sessionCtx}>
                    <AppsCtx.Provider value={appsCtx}>
                      <UICtx.Provider value={uiCtx}>
                        <AppWorkspaceHeader
                          fullscreen={false}
                          onToggleFullscreen={() => {}}
                          onRequestClearConversation={() => {}}
                        />
                      </UICtx.Provider>
                    </AppsCtx.Provider>
                  </SessionCtx.Provider>
                );
                return renderToString(() =>
                  goalCtx ? <GoalCtx.Provider value={goalCtx}>{inner()}</GoalCtx.Provider> : inner(),
                );
              }

              export function renderAppsStoreSsr(opts) {
                const list = opts.apps ?? [];
                const online = opts.online !== false;
                const hostCtx = {
                  wsOpen: () => online,
                  activeHost: () => ({ id: "h1", name: "My PC", status: online ? "online" : "offline" }),
                };
                const appsCtx = {
                  apps: () => list,
                  runningCount: () =>
                    list.filter((a) => a.runtimeStatus === "running" || a.runtimeStatus === "starting").length,
                  isAppBusy: () => false,
                  startApp: async () => {},
                  stopApp: async () => {},
                  deleteApp: async () => {},
                };
                const modalCtx = {
                  showConfirm: async () => false,
                };
                const uiCtx = {
                  toast: () => {},
                };
                return renderToString(() => (
                  <HostCtx.Provider value={hostCtx}>
                    <AppsCtx.Provider value={appsCtx}>
                      <ModalCtx.Provider value={modalCtx}>
                        <UICtx.Provider value={uiCtx}>
                          <AppsStoreView onNewApp={() => {}} onOpenApp={() => {}} />
                        </UICtx.Provider>
                      </ModalCtx.Provider>
                    </AppsCtx.Provider>
                  </HostCtx.Provider>
                ));
              }

              export function renderToolbarAppBuilderSsr(opts) {
                const goalObj = opts.goalPhase
                  ? { id: "g-app", revision: 1, phase: opts.goalPhase, objective: "Build app" }
                  : null;
                const goalCtx =
                  opts.hasGoalCtx === false
                    ? undefined
                    : {
                        startModalOpen: () => false,
                        openStartModal: () => {},
                        closeStartModal: () => {},
                        activeGoal: () => goalObj,
                        visibleGoal: () => goalObj,
                      };
                const composerCtx = {
                  addContextOpen: () => opts.addContextOpen !== false,
                  setAddContextOpen: () => {},
                  modeMenuOpen: () => false,
                  setModeMenuOpen: () => {},
                  accessMenuOpen: () => false,
                  setAccessMenuOpen: () => {},
                  selectedSkills: () => ["app_builder"],
                  setSelectedSkills: () => {},
                  syncSkills: () => {},
                  skillUsables: () => ({}),
                  agentMode: () => "agentic",
                  setAgentMode: () => {},
                  pendingMode: () => "agentic",
                  approvalMode: () => "ask",
                  accessMode: () => "auto",
                  setAccessMode: () => {},
                  isFullAccess: () => false,
                  configureSession: () => {},
                  inputPrompt: () => "",
                  setInputPrompt: () => {},
                  mentions: { begin: () => {} },
                };
                const modalCtx = {
                  savedSkills: () => ({
                    build: { name: "build", description: "Build", body: "", enabled: true, base: true, mode: "agentic" },
                    app_builder: { name: "app_builder", description: "App Builder", body: "", enabled: true, base: true, mode: "agentic", usable: "never" },
                  }),
                  skillsLoaded: () => true,
                };
                const sessionCtx = {
                  draftMode: () => false,
                  isChildView: () => false,
                  activeSessionId: () => "sess-app-1",
                  activeSession: () => ({ id: "sess-app-1", kind: "app_builder" }),
                };
                const uiCtx = {
                  isMobile: () => false,
                  closeMenus: () => {},
                  toast: () => {},
                };
                const inner = () => (
                  <UICtx.Provider value={uiCtx}>
                    <ModalCtx.Provider value={modalCtx}>
                      <SessionCtx.Provider value={sessionCtx}>
                        <ComposerCtx.Provider value={composerCtx}>
                          <ToolbarContext />
                        </ComposerCtx.Provider>
                      </SessionCtx.Provider>
                    </ModalCtx.Provider>
                  </UICtx.Provider>
                );
                return renderToString(() =>
                  goalCtx ? <GoalCtx.Provider value={goalCtx}>{inner()}</GoalCtx.Provider> : inner(),
                );
              }
            `;
            const transformed = await transformAsync(entryCode, {
              filename: ssrEntryPath,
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
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_apps_goal_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const isTs = args.path.endsWith(".tsx") || args.path.endsWith(".ts");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
                ...(isTs ? [[tsPreset, { isTSX: true, allExtensions: true }]] : []),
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
  if (!ssrBundle.success || ssrBundle.outputs.length === 0) {
    throw new Error(`Failed to bundle Apps Goal SSR: ${JSON.stringify(ssrBundle.logs)}`);
  }
  const ssrJs = await ssrBundle.outputs[0]!.text();
  ssrMod = await import(
    `data:text/javascript;base64,${Buffer.from(ssrJs, "utf8").toString("base64")}`
  );
});

describe("APP_GOAL_TIME_PRESETS & duration validation", () => {
  test("defines Personal Apps presets without altering standard GOAL_TIME_PRESETS", () => {
    expect([...APP_GOAL_TIME_PRESETS]).toEqual(["quick", "15m", "30m", "1h", "custom"]);
    expect(GOAL_TIME_PRESETS.map((p) => p.id)).toEqual([
      "none",
      "30m",
      "1h",
      "2h",
      "4h",
      "custom",
    ]);

    expect(appGoalPresetLabel("quick")).toBe("Quick");
    expect(appGoalPresetLabel("15m")).toBe("15m");
    expect(appGoalPresetLabel("30m")).toBe("30m");
    expect(appGoalPresetLabel("1h")).toBe("1h");
    expect(appGoalPresetLabel("custom")).toBe("Custom");

    expect(appGoalPresetHint("quick")).toBe("Fast direct build without a time budget.");
    expect(appGoalPresetHint("15m")).toBe(
      "Plans requirements first and uses the full 15 min to build, test, and polish.",
    );
    expect(appGoalPresetHint("30m")).toBe(
      "Deep multi-pass build — uses the full 30 min for complex apps and thorough polish.",
    );
    expect(appGoalPresetHint("1h")).toBe(
      "Plans requirements first and uses the full allocated time to build and refine.",
    );
    expect(appGoalPresetHint("custom")).toBe(
      "Plans requirements first and uses the full allocated time to build and refine.",
    );

    for (const preset of APP_GOAL_TIME_PRESETS) {
      expect(appGoalPresetHint(preset)).not.toMatch(FORBIDDEN_JARGON_RE);
    }
  });

  test("validates custom build durations cleanly", () => {
    const now = Date.UTC(2026, 11, 21, 12, 0, 0);
    for (const [raw, norm, ms] of [
      ["15m", "15m", 15 * 60_000],
      ["20m", "20m", 20 * 60_000],
      ["45m", "45m", 45 * 60_000],
      ["1h30m", "1h30m", 90 * 60_000],
    ] as const) {
      const res = validateGoalTimeSpec(raw, now);
      expect(res.ok).toBe(true);
      if (res.ok) {
        expect(res.normalized).toBe(norm);
        expect(res.durationMs).toBe(ms);
      }
    }

    for (const bad of ["", "   ", "0m", "-15m", "25x", "15m10m"]) {
      expect(validateGoalTimeSpec(bad, now).ok).toBe(false);
    }
  });
});

describe("useGoal & useApps timed app goal dispatch and correlation", () => {
  test("apps.startAppGoal wired to goal.startSessionGoal sends replace:true with app_builder options and resolves cleanly via goal.handleMessage", async () => {
    const { createRoot, createSignal, createGoal, createApps } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const [activeSid] = createSignal("other-session");
          const goal = createGoal({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getSessionId: activeSid,
            getModel: () => "claude-sonnet-4",
            toast: () => {},
          });
          const apps = createApps({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getHostId: () => "h1",
            apps: () => [makeApp()],
            toast: () => {},
            startGoal: goal.startSessionGoal,
          });

          const startPromise = apps.startAppGoal("sess-app-1", "Build a habit tracker", {
            timeSpec: "15m",
            model: "claude-sonnet-4",
            effort: "high",
          });

          const cmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(cmd.type).toBe("set_goal");
          expect(cmd.sessionId).toBe("sess-app-1");
          expect(cmd.prompt).toBe("Build a habit tracker");
          expect(cmd.timeSpec).toBe("15m");
          expect(cmd.replace).toBe(true);
          expect(cmd.model).toBe("claude-sonnet-4");
          expect(cmd.options).toEqual({
            effort: "high",
            mode: "agentic",
            skills: [{ name: "app_builder" }],
            access: "auto",
          });

          const deadlineAt = Date.now() + 15 * 60_000;
          const goalDataMsg = {
            type: "goal_data" as const,
            hostId: "h1",
            requestId: cmd.requestId,
            sessionId: "sess-app-1",
            op: "set",
            goal: {
              id: "g-app-1",
              revision: 1,
              phase: "clarifying",
              rawPrompt: "Build a habit tracker",
              deadlineAt,
              totalDurationMs: 15 * 60_000,
            },
          };

          // IndirectCodePage runs apps.handleMessage BEFORE goal.handleMessage:
          // apps must NOT swallow goal_data when wired through goal.startSessionGoal.
          expect(apps.handleMessage(goalDataMsg as unknown as Record<string, unknown>)).toBe(false);
          expect(goal.handleMessage(goalDataMsg)).toBe(true);

          const res = await startPromise;
          expect(res.accepted).toBe(true);
          expect(res.goal?.id).toBe("g-app-1");
          expect(res.goal?.phase).toBe("clarifying");
          expect(goal.goalForSession("sess-app-1")?.id).toBe("g-app-1");

          // Explicit sessionId pause / resume / extend / clear work for the linked app_builder session
          const pauseP = goal.pauseGoal("sess-app-1");
          const pauseCmd = sent.at(-1) as Extract<DaemonCommand, { type: "pause_goal" }>;
          expect(pauseCmd.type).toBe("pause_goal");
          expect(pauseCmd.sessionId).toBe("sess-app-1");
          goal.handleMessage({
            type: "goal_data",
            requestId: pauseCmd.requestId,
            sessionId: "sess-app-1",
            goal: { id: "g-app-1", revision: 2, phase: "paused", deadlineAt, totalDurationMs: 15 * 60_000 },
          });
          expect((await pauseP).ok).toBe(true);
          expect(goal.goalForSession("sess-app-1")?.phase).toBe("paused");

          const extendP = goal.extendGoal(15 * 60_000, "sess-app-1");
          const extendCmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(extendCmd.type).toBe("set_goal");
          expect(extendCmd.sessionId).toBe("sess-app-1");
          expect(extendCmd.deadlineAt).toBe(deadlineAt + 15 * 60_000);
          expect(extendCmd.totalDurationMs).toBe(30 * 60_000);
          goal.handleMessage({
            type: "goal_data",
            requestId: extendCmd.requestId,
            sessionId: "sess-app-1",
            goal: {
              id: "g-app-1",
              revision: 3,
              phase: "active",
              deadlineAt: extendCmd.deadlineAt,
              totalDurationMs: extendCmd.totalDurationMs,
            },
          });
          expect((await extendP).ok).toBe(true);

          const resumeP = goal.resumeGoal("sess-app-1");
          const resumeCmd = sent.at(-1) as Extract<DaemonCommand, { type: "resume_goal" }>;
          expect(resumeCmd.type).toBe("resume_goal");
          expect(resumeCmd.sessionId).toBe("sess-app-1");
          goal.handleMessage({
            type: "goal_data",
            requestId: resumeCmd.requestId,
            sessionId: "sess-app-1",
            goal: { id: "g-app-1", revision: 4, phase: "active", deadlineAt: extendCmd.deadlineAt },
          });
          expect((await resumeP).ok).toBe(true);

          const clearP = goal.clearGoal("sess-app-1");
          const clearCmd = sent.at(-1) as Extract<DaemonCommand, { type: "clear_goal" }>;
          expect(clearCmd.type).toBe("clear_goal");
          expect(clearCmd.sessionId).toBe("sess-app-1");
          goal.handleMessage({
            type: "goal_data",
            requestId: clearCmd.requestId,
            sessionId: "sess-app-1",
            goal: null,
          });
          expect((await clearP).ok).toBe(true);
          expect(goal.goalForSession("sess-app-1")).toBeNull();

          dispose();
          resolveTest();
        } catch (err) {
          dispose();
          rejectTest(err);
        }
      });
    });
  });

  test("standalone createApps.startAppGoal correlates goal_data and error frames directly and respects secrets unlock", async () => {
    const { createRoot, createApps } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          let allowUnlock = false;
          const apps = createApps({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getHostId: () => "h1",
            apps: () => [makeApp()],
            toast: () => {},
            ensureSecretsUnlocked: async () => allowUnlock,
          });

          // Cancelled by secrets unlock prompt
          const cancelled = await apps.startAppGoal("sess-app-1", "Use {{API_KEY}}", {
            timeSpec: "30m",
            model: "claude-sonnet-4",
          });
          expect(cancelled).toEqual({ accepted: false, cancelled: true });
          expect(sent).toHaveLength(0);

          // Accepted via standalone goal_data
          allowUnlock = true;
          const okPromise = apps.startAppGoal("sess-app-1", "Add weekly charts", {
            timeSpec: "30m",
            model: "claude-sonnet-4",
            effort: "medium",
          });
          await Promise.resolve();
          const cmd1 = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(cmd1.type).toBe("set_goal");
          expect(cmd1.replace).toBe(true);
          expect(cmd1.timeSpec).toBe("30m");
          expect(
            apps.handleMessage({
              type: "goal_data",
              hostId: "h1",
              requestId: cmd1.requestId,
              sessionId: "sess-app-1",
              goal: { id: "g2", revision: 1, phase: "active" },
            }),
          ).toBe(true);
          const okRes = await okPromise;
          expect(okRes.accepted).toBe(true);
          expect(okRes.goal?.id).toBe("g2");

          // Rejected via correlated error frame (preserving error code)
          const failPromise = apps.startAppGoal("sess-app-1", "Add export", {
            timeSpec: "1h",
            model: "claude-sonnet-4",
          });
          await Promise.resolve();
          const cmd2 = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(
            apps.handleMessage({
              type: "error",
              hostId: "h1",
              requestId: cmd2.requestId,
              code: "secrets_locked",
              message: "Secrets vault is locked",
            }),
          ).toBe(true);
          let caught: (Error & { code?: string }) | null = null;
          try {
            await failPromise;
          } catch (e) {
            caught = e as Error & { code?: string };
          }
          expect(caught?.message).toBe("Secrets vault is locked");
          expect(caught?.code).toBe("secrets_locked");

          dispose();
          resolveTest();
        } catch (err) {
          dispose();
          rejectTest(err);
        }
      });
    });
  });
});

describe("Personal Apps Timed Build Goals SSR & Design Hygiene", () => {
  test("AppWorkspaceView Draft screen renders Quick / 15m / 30m / 1h / Custom (defaulting to 15m) with zero jargon or raw colors", () => {
    const html = ssrMod.renderAppWorkspaceSsr({ app: null });

    expect(html).toContain("data-app-draft-time-budget");
    expect(html).toContain("Build time budget");
    for (const preset of APP_GOAL_TIME_PRESETS) {
      expect(html).toContain(`data-app-draft-time-preset="${preset}"`);
    }
    // 15m is selected by default
    expect(html).toMatch(/aria-checked="true"[^>]*data-app-draft-time-preset="15m"|data-app-draft-time-preset="15m"[^>]*aria-checked="true"/);
    expect(html).toMatch(/aria-checked="false"[^>]*data-app-draft-time-preset="quick"|data-app-draft-time-preset="quick"[^>]*aria-checked="false"/);
    expect(html).toContain(
      "Plans requirements first and uses the full 15 min to build, test, and polish.",
    );

    expect(html).not.toMatch(FORBIDDEN_JARGON_RE);
    expect(html).not.toMatch(RAW_TAILWIND_PALETTE_RE);
    expect(html).not.toMatch(HEX_COLOR_RE);
  });

  test("AppWorkspaceView Draft screen renders recovery bar if an existing draft app has a paused or time_limited goal", () => {
    const draftApp = makeApp({ phase: "draft" });
    const html = ssrMod.renderAppWorkspaceSsr({
      app: draftApp,
      goal: {
        id: "g-draft",
        revision: 2,
        phase: "time_limited",
        objective: "Build Habit Studio",
      },
    });
    expect(html).toContain('data-app-goal-recovery="time_limited"');
    expect(html).toContain("Time reached");
    expect(html).toContain("+15m");
    expect(html).toContain("View session");
    expect(html).not.toMatch(FORBIDDEN_JARGON_RE);
  });

  test("AppWorkspaceView Ready App edit bar renders compact time presets defaulting to Quick", () => {
    const readyApp = makeApp({ phase: "ready", runtimeStatus: "running" });
    const html = ssrMod.renderAppWorkspaceSsr({
      app: readyApp,
      initialEditOpen: true,
    });

    expect(html).toContain("data-app-edit-time-budget");
    expect(html).toContain("Time budget");
    for (const preset of APP_GOAL_TIME_PRESETS) {
      expect(html).toContain(`data-app-edit-time-preset="${preset}"`);
    }
    // Quick is selected by default for edits
    expect(html).toMatch(/aria-checked="true"[^>]*data-app-edit-time-preset="quick"|data-app-edit-time-preset="quick"[^>]*aria-checked="true"/);
    expect(html).toContain("Fast direct build without a time budget.");
    expect(html).not.toMatch(FORBIDDEN_JARGON_RE);
    expect(html).not.toMatch(RAW_TAILWIND_PALETTE_RE);
  });

  test("AppWorkspaceView Focused Build Stage renders clarifying, active countdown, and paused/blocked recovery states cleanly", () => {
    const buildingApp = makeApp({
      phase: "building",
      buildProgress: { stage: "frontend", label: "Designing dashboard cards", percent: 65, updatedAt: Date.now() },
    });

    // 1. Clarifying state with pending question from distiller
    const clarifyingHtml = ssrMod.renderAppWorkspaceSsr({
      app: buildingApp,
      goal: {
        id: "g-clarify",
        revision: 1,
        phase: "clarifying",
        deadlineAt: Date.now() + 14 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
      pendingQuestion: {
        id: "q-1",
        questions: [
          {
            header: "Layout",
            question: "Which layout do you prefer?",
            options: [{ label: "Compact cards" }, { label: "Calendar grid" }],
          },
        ],
      },
    });
    expect(clarifyingHtml).toContain("Planning your app…");
    expect(clarifyingHtml).toContain("data-app-clarifying-caption");
    expect(clarifyingHtml).toContain("Quick questions to tailor your app");
    expect(clarifyingHtml).toContain("Which layout do you prefer?");
    expect(clarifyingHtml).toContain("data-app-goal-countdown");
    expect(clarifyingHtml).toContain("data-app-goal-pause");
    expect(clarifyingHtml).toContain("data-app-goal-extend");
    expect(clarifyingHtml).not.toMatch(FORBIDDEN_JARGON_RE);

    // 2. Active timed build state
    const activeHtml = ssrMod.renderAppWorkspaceSsr({
      app: buildingApp,
      sessionStatus: "running",
      goal: {
        id: "g-active",
        revision: 2,
        phase: "active",
        deadlineAt: Date.now() + 12 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(activeHtml).toContain("data-app-build-goal-bar");
    expect(activeHtml).toContain("data-app-goal-countdown");
    expect(activeHtml).toContain("Pause");
    expect(activeHtml).toContain("+15m");
    expect(activeHtml).not.toContain("data-app-goal-recovery");
    expect(activeHtml).not.toMatch(FORBIDDEN_JARGON_RE);

    // 3. Paused state -> recovery bar with countdown, Resume, +15m, View session
    const pausedHtml = ssrMod.renderAppWorkspaceSsr({
      app: buildingApp,
      goal: {
        id: "g-paused",
        revision: 3,
        phase: "paused",
        pausedByHuman: true,
        deadlineAt: Date.now() + 10 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(pausedHtml).toContain('data-app-goal-recovery="paused"');
    expect(pausedHtml).toContain("Build paused");
    expect(pausedHtml).toContain("data-app-goal-countdown");
    expect(pausedHtml).toContain("data-app-goal-resume");
    expect(pausedHtml).toContain("Resume");
    expect(pausedHtml).toContain("+15m");
    expect(pausedHtml).toContain("View session");
    expect(pausedHtml).not.toMatch(FORBIDDEN_JARGON_RE);

    // 4. Mirror fallback when GoalCtx is absent
    const mirrorHtml = ssrMod.renderAppWorkspaceSsr({
      app: buildingApp,
      hasGoalCtx: false,
      mirrorGoal: {
        id: "g-mirror",
        revision: 1,
        phase: "active",
        deadlineAt: Date.now() + 9 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(mirrorHtml).toContain("data-app-build-goal-bar");
    expect(mirrorHtml).toContain("data-app-goal-countdown");
    expect(mirrorHtml).not.toMatch(FORBIDDEN_JARGON_RE);
  });

  test("AppWorkspaceView Ready App top update strip stays visible for live goals and paused updates with controls and floating clarification", () => {
    const readyApp = makeApp({ phase: "ready", runtimeStatus: "running" });

    // Live goal active (even while sessionStatus is idle between passes)
    const liveHtml = ssrMod.renderAppWorkspaceSsr({
      app: readyApp,
      sessionStatus: "idle",
      goal: {
        id: "g-edit",
        revision: 2,
        phase: "active",
        deadlineAt: Date.now() + 18 * 60_000,
        totalDurationMs: 30 * 60_000,
      },
    });
    expect(liveHtml).toContain("data-app-ready-update-strip");
    expect(liveHtml).toContain("Updating your app");
    expect(liveHtml).toContain("data-app-goal-countdown");
    expect(liveHtml).toContain("data-app-goal-pause");
    expect(liveHtml).toContain("+15m");
    expect(liveHtml).toContain("View session");
    expect(liveHtml).not.toMatch(FORBIDDEN_JARGON_RE);

    // Clarifying during follow-up edit keeps update strip AND floats QuestionPanel with caption
    const editClarifyHtml = ssrMod.renderAppWorkspaceSsr({
      app: readyApp,
      sessionStatus: "running",
      goal: {
        id: "g-edit-c",
        revision: 1,
        phase: "clarifying",
        deadlineAt: Date.now() + 29 * 60_000,
        totalDurationMs: 30 * 60_000,
      },
      pendingQuestion: {
        id: "q-edit-1",
        questions: [
          {
            header: "Export format",
            question: "Which export formats should be included?",
            options: [{ label: "CSV" }, { label: "JSON" }],
          },
        ],
      },
    });
    expect(editClarifyHtml).toContain("Updating your app");
    expect(editClarifyHtml).toContain("Quick questions to tailor your app");
    expect(editClarifyHtml).toContain("Which export formats should be included?");
    expect(editClarifyHtml).toContain("Stop");

    // Paused ready-app update keeps Resume + +15m accessible
    const pausedReadyHtml = ssrMod.renderAppWorkspaceSsr({
      app: readyApp,
      sessionStatus: "idle",
      goal: {
        id: "g-edit-p",
        revision: 3,
        phase: "paused",
        deadlineAt: Date.now() + 10 * 60_000,
        totalDurationMs: 30 * 60_000,
      },
    });
    expect(pausedReadyHtml).toContain("Update paused");
    expect(pausedReadyHtml).toContain("data-app-goal-resume");
    expect(pausedReadyHtml).toContain("Resume");
    expect(pausedReadyHtml).toContain("+15m");
  });

  test("AppWorkspaceHeader renders live countdown badge when goal is live with deadline and Planning label when clarifying", () => {
    const buildingApp = makeApp({ phase: "building" });

    const activeHtml = ssrMod.renderAppHeaderSsr({
      app: buildingApp,
      goal: {
        id: "g-h1",
        revision: 1,
        phase: "active",
        deadlineAt: Date.now() + 14 * 60_000 + 22_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(activeHtml).toContain("data-app-header-goal-countdown");
    expect(activeHtml).toContain("Building");
    expect(activeHtml).not.toMatch(FORBIDDEN_JARGON_RE);
    expect(activeHtml).not.toMatch(RAW_TAILWIND_PALETTE_RE);

    const clarifyingHtml = ssrMod.renderAppHeaderSsr({
      app: buildingApp,
      goal: {
        id: "g-h2",
        revision: 1,
        phase: "clarifying",
        deadlineAt: Date.now() + 14 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(clarifyingHtml).toContain("Planning");
    expect(clarifyingHtml).toContain("data-app-header-goal-countdown");

    // Paused goal hides live header countdown and shows Paused
    const pausedHtml = ssrMod.renderAppHeaderSsr({
      app: buildingApp,
      goal: {
        id: "g-h3",
        revision: 2,
        phase: "paused",
        deadlineAt: Date.now() + 10 * 60_000,
        totalDurationMs: 15 * 60_000,
      },
    });
    expect(pausedHtml).toContain("Paused");
    expect(pausedHtml).not.toContain("data-app-header-goal-countdown");
  });

  test("AppWorkspaceHeader hides Running/Ready status badge, uses icon+Edit switch, and renders icon-only Clear conversation", () => {
    // 1. Running app hides the status pill cleanly and renders App / Edit switch (with sparkles icon)
    const runningApp = makeApp({ phase: "ready", runtimeStatus: "running", hasBackend: true });
    const runningHtml = ssrMod.renderAppHeaderSsr({ app: runningApp, viewMode: "app" });
    expect(runningHtml).not.toContain("data-app-header-status");
    expect(runningHtml).not.toContain(">Running<");
    expect(runningHtml).toContain('aria-label="Edit"');
    expect(runningHtml).toContain('data-glyph="iconoven:sparkles"');
    expect(runningHtml).toContain(">Edit<");
    expect(runningHtml).not.toContain(">Session<");

    // 2. Frontend-only ready app also hides the healthy status pill
    const feOnlyReady = makeApp({ phase: "ready", runtimeStatus: "stopped", hasBackend: false });
    const feOnlyHtml = ssrMod.renderAppHeaderSsr({ app: feOnlyReady, viewMode: "app" });
    expect(feOnlyHtml).not.toContain("data-app-header-status");
    expect(feOnlyHtml).not.toContain(">Ready<");

    // 3. Non-running backend states still show status badge (Stopped, Sleeping, Error)
    const stoppedBackend = makeApp({ phase: "ready", runtimeStatus: "stopped", hasBackend: true });
    expect(ssrMod.renderAppHeaderSsr({ app: stoppedBackend })).toContain("Stopped");
    const sleepingApp = makeApp({ phase: "ready", runtimeStatus: "sleeping", hasBackend: true });
    expect(ssrMod.renderAppHeaderSsr({ app: sleepingApp })).toContain("Sleeping");
    const erroredApp = makeApp({ phase: "ready", runtimeStatus: "error", hasBackend: true });
    expect(ssrMod.renderAppHeaderSsr({ app: erroredApp })).toContain("Needs attention");

    // 4. Edit (session) mode renders icon-only Clear conversation button (no text label)
    const sessionModeHtml = ssrMod.renderAppHeaderSsr({ app: runningApp, viewMode: "session" });
    expect(sessionModeHtml).toContain("data-app-header-clear-conversation");
    expect(sessionModeHtml).toContain('aria-label="Clear conversation"');
    expect(sessionModeHtml).toContain('data-glyph="iconoven:eraser"');
    expect(sessionModeHtml).not.toContain(">Clear conversation<");
  });

  test("AppWorkspaceView ready viewport omits floating Edit app button and makes fullscreen exit icon-only hover-revealed", () => {
    const readyApp = makeApp({ phase: "ready", runtimeStatus: "running" });

    // Ready viewport has zero floating Edit app button at the bottom
    const normalHtml = ssrMod.renderAppWorkspaceSsr({ app: readyApp, fullscreen: false });
    expect(normalHtml).not.toContain("Edit app");

    // Fullscreen mode renders icon-only exit button hidden by default (opacity-0, group-hover:opacity-100)
    const fsHtml = ssrMod.renderAppWorkspaceSsr({ app: readyApp, fullscreen: true });
    expect(fsHtml).toContain("data-app-fullscreen-exit-zone");
    expect(fsHtml).toContain("data-app-fullscreen-exit");
    expect(fsHtml).toContain('aria-label="Exit full screen"');
    expect(fsHtml).toContain('data-glyph="iconoven:minimize"');
    expect(fsHtml).toContain("opacity-0");
    expect(fsHtml).toContain("group-hover:opacity-100");
    expect(fsHtml).not.toContain(">Exit full screen<");
  });

  test("AppsStoreView moves Running filter beside New app without dots, colors three-dots green on running tiles, and WorkspaceSidebar removes running dot/count", () => {
    const runningApp = makeApp({
      id: "app-run",
      name: "VoxelCraft",
      phase: "ready",
      runtimeStatus: "running",
      hasBackend: true,
    });
    const stoppedApp = makeApp({
      id: "app-stop",
      name: "Files",
      phase: "ready",
      runtimeStatus: "stopped",
      hasBackend: true,
    });
    const html = ssrMod.renderAppsStoreSsr({ apps: [runningApp, stoppedApp] });

    // No Running tab inside #rc-apps-store-tabs and no circular green status beacons
    expect(html).not.toContain("rc-apps-store-tabs-tab-running");
    expect(html).not.toContain("rc-status-beacon");
    expect(html).not.toContain('aria-label="Running"');

    // Highlighted Running toggle button sits beside New app
    expect(html).toContain("data-apps-running-filter");
    expect(html).toContain(">Running<");
    expect(html).toContain(">New app<");

    // Running tile highlights the three-dots menu button green with data-running="true"
    expect(html).toContain('data-running="true"');
    expect(html).toContain("bg-success-subtle");
    expect(html).toContain("text-success");

    // WorkspaceSidebar Apps nav row omits running dot and running count
    const sidebarSrc = readWeb("web/src/indirect-code/components/WorkspaceSidebar.tsx");
    const appsBtnStart = sidebarSrc.indexOf('data-nav="apps"');
    expect(appsBtnStart).toBeGreaterThan(-1);
    const appsBtnEnd = sidebarSrc.indexOf("</button>", appsBtnStart);
    const appsBtnSnippet = sidebarSrc.slice(appsBtnStart, appsBtnEnd);
    expect(appsBtnSnippet).not.toContain("rc-status-beacon");
    expect(appsBtnSnippet).not.toContain("runningCount");
  });

  test("ToolbarContext exposes Set goal on app_builder sessions while keeping data-mode-locked='app_builder'", () => {
    const idleHtml = ssrMod.renderToolbarAppBuilderSsr({ goalPhase: null });
    expect(idleHtml).toContain('data-mode-locked="app_builder"');
    expect(idleHtml).toContain("data-add-context-set-goal");
    expect(idleHtml).toContain("Set goal");
    expect(idleHtml).not.toContain("data-access-mode=");

    const completeHtml = ssrMod.renderToolbarAppBuilderSsr({ goalPhase: "complete" });
    expect(completeHtml).toContain('data-mode-locked="app_builder"');
    expect(completeHtml).toContain("data-add-context-set-goal");

    // Hidden while a live goal is already active in GoalBar
    const activeHtml = ssrMod.renderToolbarAppBuilderSsr({ goalPhase: "active" });
    expect(activeHtml).toContain('data-mode-locked="app_builder"');
    expect(activeHtml).not.toContain("data-add-context-set-goal");
  });

  test("AppWorkspaceView and AppWorkspaceHeader avoid throwing <Show> accessor callbacks, missing icons, and raw colors", () => {
    const viewSrc = readWeb("web/src/indirect-code/components/apps/AppWorkspaceView.tsx");
    const headerSrc = readWeb("web/src/indirect-code/components/apps/AppWorkspaceHeader.tsx");

    // No non-keyed <Show when={...}>{(val) => ...}</Show> accessor callbacks that risk "Stale read from <Show>."
    const unsafeShowFnChildRe =
      /<Show(?![^>]*\bkeyed\b)[^>]*>\s*\{\s*\(\s*[a-zA-Z_$][\w$]*(?:\s*:[^)]*)?\)\s*=>/g;
    expect(viewSrc.match(unsafeShowFnChildRe)).toBeNull();
    expect(headerSrc.match(unsafeShowFnChildRe)).toBeNull();

    // No raw Tailwind color palettes or hex colors
    expect(viewSrc).not.toMatch(RAW_TAILWIND_PALETTE_RE);
    expect(headerSrc).not.toMatch(RAW_TAILWIND_PALETTE_RE);
    expect(viewSrc).not.toMatch(HEX_COLOR_RE);
    expect(headerSrc).not.toMatch(HEX_COLOR_RE);

    // Every iconoven:* icon referenced in both files exists and is non-hidden
    const iconJson = JSON.parse(
      readFileSync(require.resolve("@iconify-json/iconoven/icons.json"), "utf8"),
    ) as {
      icons: Record<string, { hidden?: boolean }>;
      aliases?: Record<string, { parent: string }>;
    };
    const resolveIcon = (name: string): boolean => {
      const direct = iconJson.icons[name];
      if (direct) return !direct.hidden;
      const alias = iconJson.aliases?.[name];
      return alias ? resolveIcon(alias.parent) : false;
    };
    for (const src of [viewSrc, headerSrc]) {
      for (const m of src.matchAll(/["']iconoven:([a-z0-9-]+)["']/g)) {
        const iconName = m[1]!;
        expect(resolveIcon(iconName)).toBe(true);
      }
    }
  });
});
