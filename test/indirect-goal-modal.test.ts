import { beforeAll, describe, expect, test } from "bun:test";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import solidPlugin from "../plugins/solid-plugin";
import {
  buildGoalSlashCommand,
  canShowSetGoalAction,
  GOAL_TIME_PRESETS,
  hasLiveGoalInBar,
  validateGoalTimeSpec,
} from "../web/src/indirect-code/utils/goalEvents";
import {
  projectNavLayers,
  type NavLayerActions,
  type NavProjectionState,
} from "../web/src/indirect-code/hooks/useBackNavigation";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import type { GoalPhase } from "../web/src/indirect-code/types";

const ROOT = path.join(import.meta.dir, "..");

let clientMod: {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createGoal: typeof import("../web/src/indirect-code/hooks/useGoal").createGoal;
  createComposer: typeof import("../web/src/indirect-code/hooks/useComposer").createComposer;
};

beforeAll(async () => {
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const entryPath = path.join(ROOT, "web", "src", "indirect-code", "__client_goal_modal_entry__.ts");
  const bundle = await Bun.build({
    entrypoints: [entryPath],
    target: "browser",
    format: "esm",
    plugins: [
      {
        name: "solid-client-goal-modal",
        setup(build) {
          build.onResolve({ filter: /__client_goal_modal_entry__\.ts$/ }, () => ({
            path: entryPath,
          }));
          build.onLoad({ filter: /__client_goal_modal_entry__\.ts$/ }, () => ({
            contents: `
              export { createRoot, createSignal } from "solid-js";
              export { createGoal } from "./hooks/useGoal";
              export { createComposer } from "./hooks/useComposer";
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
  if (!bundle.success) {
    throw new Error(bundle.logs.map(String).join("\n"));
  }
  const code = await bundle.outputs[0]!.text();
  const blobUrl = URL.createObjectURL(new Blob([code], { type: "text/javascript" }));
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
});

describe("Start Goal duration validation (parity with Go core.ParseGoalDuration & ParseGoalTimeSpec)", () => {
  const fixedNow = Date.UTC(2026, 11, 19, 12, 0, 0);

  test("accepts valid relative durations and normalizes casing", () => {
    expect(GOAL_TIME_PRESETS.map((p) => p.id)).toEqual([
      "none",
      "30m",
      "1h",
      "2h",
      "4h",
      "custom",
    ]);

    const cases: Array<[string, string, number]> = [
      ["30s", "30s", 30_000],
      ["45m", "45m", 45 * 60_000],
      ["1h", "1h", 3_600_000],
      ["1h30m", "1h30m", 90 * 60_000],
      ["2D", "2d", 2 * 86_400_000],
      [" 1d12H ", "1d12h", 36 * 3_600_000],
      ["1.5h", "1.5h", 90 * 60_000],
      ["365d", "365d", 365 * 86_400_000],
    ];
    for (const [input, normalized, durationMs] of cases) {
      const res = validateGoalTimeSpec(input, fixedNow);
      expect(res.ok).toBe(true);
      if (res.ok) {
        expect(res.kind).toBe("duration");
        expect(res.normalized).toBe(normalized);
        expect(res.durationMs).toBe(durationMs);
      }
    }
  });

  test("accepts valid future ISO and space-separated date-times", () => {
    const utcRes = validateGoalTimeSpec("2026-12-19T18:00Z", fixedNow);
    expect(utcRes.ok).toBe(true);
    if (utcRes.ok) {
      expect(utcRes.kind).toBe("datetime");
      expect(utcRes.durationMs).toBe(6 * 3_600_000);
    }

    const offsetRes = validateGoalTimeSpec("2026-12-19T20:00:00+02:00", fixedNow);
    expect(offsetRes.ok).toBe(true);
    if (offsetRes.ok) {
      expect(offsetRes.durationMs).toBe(6 * 3_600_000);
    }

    const spaceRes = validateGoalTimeSpec("2026-12-19 18:00Z", fixedNow);
    expect(spaceRes.ok).toBe(true);
    if (spaceRes.ok) {
      expect(spaceRes.durationMs).toBe(6 * 3_600_000);
    }

    const nanoRes = validateGoalTimeSpec("2026-12-19T18:00:00.500Z", fixedNow);
    expect(nanoRes.ok).toBe(true);
  });

  test("rejects invalid durations, duplicate units, zero/over-cap values, and past/invalid dates", () => {
    const invalidInputs = [
      "",
      "   ",
      "0m",
      "0s",
      "0h0m",
      "1h2h",
      "30m15m",
      "366d",
      "1h 30m",
      "45x",
      "-1h",
      "soon",
      "2026-12-19T11:00Z", // in the past
      "2026-02-31T18:00Z", // invalid calendar day
      "2026-13-01T18:00Z", // invalid month
      "2026-12-19 18:00:00.500Z", // fractional seconds not accepted with space separator by Go
    ];
    for (const raw of invalidInputs) {
      const res = validateGoalTimeSpec(raw, fixedNow);
      expect(res.ok).toBe(false);
    }
  });
});

describe("buildGoalSlashCommand formatting & leading-token collision safety", () => {
  test("formats standard unbounded and timed goal commands cleanly", () => {
    expect(buildGoalSlashCommand({ objective: "  Implement OAuth login  " })).toBe(
      "/goal Implement OAuth login",
    );
    expect(
      buildGoalSlashCommand({ objective: "Implement OAuth login", timeSpec: "1h" }),
    ).toBe("/goal 1h Implement OAuth login");
    expect(
      buildGoalSlashCommand({ objective: "Ship release", timeSpec: "1H30M" }),
    ).toBe("/goal 1h30m Ship release");
    expect(
      buildGoalSlashCommand({
        objective: "Line 1\nLine 2",
        timeSpec: "2h",
      }),
    ).toBe("/goal 2h Line 1\nLine 2");
    expect(buildGoalSlashCommand({ objective: "   " })).toBe("");
  });

  test("guards unbounded objectives whose leading token would be misparsed by Go ParseGoalCommand", () => {
    expect(buildGoalSlashCommand({ objective: "30m sprint summary" })).toBe(
      "/goal --time none 30m sprint summary",
    );
    expect(buildGoalSlashCommand({ objective: '"30m" sprint summary' })).toBe(
      '/goal --time none "30m" sprint summary',
    );
    expect(buildGoalSlashCommand({ objective: "2026-12-19 18:00 release checklist" })).toBe(
      "/goal --time none 2026-12-19 18:00 release checklist",
    );
    expect(buildGoalSlashCommand({ objective: "2026-12-19T18:00Z database migration" })).toBe(
      "/goal --time none 2026-12-19T18:00Z database migration",
    );
    expect(buildGoalSlashCommand({ objective: "--time audit for all services" })).toBe(
      "/goal --time none --time audit for all services",
    );
    expect(buildGoalSlashCommand({ objective: "--until-time=5pm sync" })).toBe(
      "/goal --time none --until-time=5pm sync",
    );
    for (const word of ["pause", "resume", "clear", "status", "PAUSE"]) {
      expect(buildGoalSlashCommand({ objective: word })).toBe(`/goal --time none ${word}`);
    }
    // Multi-word objective starting with "pause" is NOT a single-word subcommand
    expect(buildGoalSlashCommand({ objective: "pause retries during deploy" })).toBe(
      "/goal pause retries during deploy",
    );
  });

  test("clears an expired deadline when starting an unbounded fresh goal, and never double-escapes when timed", () => {
    expect(
      buildGoalSlashCommand({
        objective: "Start a fresh task",
        clearExistingDeadline: true,
      }),
    ).toBe("/goal --time none Start a fresh task");
    expect(
      buildGoalSlashCommand({
        objective: "30m sprint summary",
        timeSpec: "2h",
      }),
    ).toBe("/goal 2h 30m sprint summary");
  });
});

describe("Add context menu Set goal visibility rules", () => {
  test("shows Set goal only in agentic root sessions without a live GoalBar goal", () => {
    expect(hasLiveGoalInBar("active")).toBe(true);
    expect(hasLiveGoalInBar("clarifying")).toBe(true);
    expect(hasLiveGoalInBar("paused")).toBe(true);
    expect(hasLiveGoalInBar("blocked")).toBe(true);
    expect(hasLiveGoalInBar("complete")).toBe(false);
    expect(hasLiveGoalInBar("time_limited")).toBe(false);
    expect(hasLiveGoalInBar(null)).toBe(false);

    // Allowed cases
    expect(
      canShowSetGoalAction({ mode: "agentic", isChildSession: false, draftMode: true }),
    ).toBe(true);
    expect(
      canShowSetGoalAction({
        mode: "agentic",
        isChildSession: false,
        draftMode: false,
        goalPhase: null,
      }),
    ).toBe(true);
    expect(
      canShowSetGoalAction({
        mode: "agentic",
        isChildSession: false,
        draftMode: false,
        goalPhase: "complete",
      }),
    ).toBe(true);
    expect(
      canShowSetGoalAction({
        mode: "agentic",
        isChildSession: false,
        draftMode: false,
        goalPhase: "time_limited",
      }),
    ).toBe(true);

    // Blocked cases: Talk mode, child/subagent/swarm-worker, or live goal in GoalBar
    expect(
      canShowSetGoalAction({ mode: "talk", isChildSession: false, draftMode: false }),
    ).toBe(false);
    expect(
      canShowSetGoalAction({ mode: "talk", isChildSession: false, draftMode: true }),
    ).toBe(false);
    expect(
      canShowSetGoalAction({ mode: "agentic", isChildSession: true, draftMode: false }),
    ).toBe(false);
    for (const livePhase of ["active", "clarifying", "paused", "blocked"] as GoalPhase[]) {
      expect(
        canShowSetGoalAction({
          mode: "agentic",
          isChildSession: false,
          draftMode: false,
          goalPhase: livePhase,
        }),
      ).toBe(false);
    }
  });
});

describe("useGoal startModalOpen, useBackNavigation, and useComposer.sendGoalPrompt", () => {
  test("useGoal manages startModalOpen and resets it on session switch or host reset", async () => {
    const { createRoot, createSignal, createGoal } = clientMod;
    let dispose!: () => void;
    const state = createRoot((d) => {
      dispose = d;
      const [sid, setSid] = createSignal("s1");
      const goal = createGoal({
        send: () => {},
        isOpen: () => true,
        getSessionId: sid,
        toast: () => {},
      });
      return { goal, setSid };
    });
    try {
      await Promise.resolve();
      expect(state.goal.startModalOpen()).toBe(false);
      state.goal.openStartModal();
      expect(state.goal.startModalOpen()).toBe(true);
      state.goal.closeStartModal();
      expect(state.goal.startModalOpen()).toBe(false);

      state.goal.openStartModal();
      expect(state.goal.startModalOpen()).toBe(true);
      state.setSid("s2");
      await Promise.resolve();
      expect(state.goal.startModalOpen()).toBe(false);

      state.goal.openStartModal();
      expect(state.goal.startModalOpen()).toBe(true);
      state.goal.reset();
      expect(state.goal.startModalOpen()).toBe(false);
    } finally {
      dispose();
    }
  });

  test("useBackNavigation registers modal:start-goal and closes it on pop", () => {
    let closed = false;
    const baseState: NavProjectionState = {
      hostsCount: 1,
      hasPairingData: false,
      overlaySidebar: false,
      updating: false,
      sidebarOpen: true,
      historyView: false,
      selectionMode: false,
      renamingId: null,
      editingMsgIdx: null,
      editingQueueId: null,
      fullscreenWidget: false,
      showConfigModal: false,
      showNewProjectModal: false,
      folderNavDepth: 0,
      showPairModal: false,
      showStartGoalModal: true,
      hasPreviewFile: false,
      hasChoiceModal: false,
      hasConfirmModal: false,
      modeMenuOpen: false,
      accessMenuOpen: false,
      hostMenuOpen: false,
      newProjectMenuOpen: false,
      addContextOpen: false,
      isMobile: false,
      addContextSubView: "main",
      effortMenuOpen: false,
      modelMenuOpen: false,
      modelFromEffort: false,
      projectMenuOpen: false,
      usageOpen: false,
      hasSessionMenu: false,
      hasProjectMenu: false,
      mentionsOpen: false,
      editMentionsOpen: false,
      slashOpen: false,
    };
    const noop = () => {};
    const actions: NavLayerActions = {
      clearPairingData: noop,
      openSidebar: noop,
      closeSidebar: noop,
      closeHistoryView: noop,
      openHistoryView: noop,
      exitSelectionMode: noop,
      cancelRename: noop,
      cancelEditMsg: noop,
      cancelEditQueue: noop,
      closeFullscreenWidget: noop,
      closeSettingsModal: () => true,
      openSettingsModal: () => true,
      closeNewProjectModal: noop,
      stepBackNewProjectFolder: noop,
      closePairModal: noop,
      closeStartGoalModal: () => {
        closed = true;
      },
      closePreviewModal: noop,
      cancelChoiceModal: noop,
      cancelConfirmModal: noop,
      closeModeMenu: noop,
      closeAccessMenu: noop,
      closeHostMenu: noop,
      closeNewProjectMenu: noop,
      closeAddContextMenu: noop,
      setAddContextSubView: noop,
      closeEffortMenu: noop,
      closeModelMenu: noop,
      closeModelAndEffortMenus: noop,
      stepBackModelToEffort: noop,
      closeProjectPickerMenu: noop,
      closeUsageMenu: noop,
      closeSessionContextMenu: noop,
      closeProjectActionsMenu: noop,
      dismissMentions: noop,
      dismissEditMentions: noop,
      dismissSlash: noop,
    };

    const layers = projectNavLayers(baseState, actions);
    expect(layers.map((l) => l.key)).toEqual(["modal:start-goal"]);
    layers[0]!.pop();
    expect(closed).toBe(true);
  });

  test("useComposer.sendGoalPrompt handles existing session admission, prefilled draft clearing, rejection preservation, and draft-mode session creation handoff", async () => {
    const { createRoot, createSignal, createComposer } = clientMod;
    await createRoot(async (dispose) => {
      try {
        const sent: DaemonCommand[] = [];
        const toasts: string[] = [];
        const [sid, setSid] = createSignal("s1");
        const [creating, setCreating] = createSignal(false);
        let beginCalls = 0;
        const autoAccept = true;
        let rejectNextMsg = "";

        const composer = createComposer({
          send: (cmd) => {
            sent.push(cmd);
            if (cmd.type === "prompt" && cmd.requestId) {
              const reqId = cmd.requestId;
              queueMicrotask(() => {
                if (rejectNextMsg) {
                  const err = rejectNextMsg;
                  rejectNextMsg = "";
                  composer.notePromptReply(reqId, err);
                } else if (autoAccept) {
                  composer.notePromptReply(reqId);
                }
              });
            }
          },
          isOpen: () => true,
          isDisposed: () => false,
          getSessionId: sid,
          getHostId: () => "h1",
          getProjectId: () => "p1",
          getModel: () => "claude-sonnet",
          getOptions: () => ({
            effort: "medium",
            mode: "agentic",
            skills: [{ name: "build" }],
            access: "auto",
          }),
          isSessionRunning: () => false,
          isWorkspaceBlocked: () => false,
          checkWorkspace: () => {},
          isHostOnline: () => true,
          toast: (msg) => toasts.push(msg),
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
          onBeginConversation: () => {
            beginCalls++;
            setCreating(true);
          },
          isCreatingSession: creating,
        });

        // 1. Existing session with prefilled draft: clears composer draft on accept
        composer.setInputPrompt("Implement OAuth login");
        const ok1 = await composer.sendGoalPrompt("/goal 1h Implement OAuth login", {
          prefilledDraft: "Implement OAuth login",
        });
        expect(ok1).toBe(true);
        expect(composer.inputPrompt()).toBe("");
        expect(sent.at(-1)).toMatchObject({
          type: "prompt",
          sessionId: "s1",
          text: "/goal 1h Implement OAuth login",
        });

        // 2. Existing session WITHOUT prefilled match (e.g. slash draft): leaves composer draft untouched
        composer.setInputPrompt("/compact");
        const ok2 = await composer.sendGoalPrompt("/goal Fix flaky test", {});
        expect(ok2).toBe(true);
        expect(composer.inputPrompt()).toBe("/compact");

        // 3. Rejection returns false and preserves draft
        composer.setInputPrompt("Keep me on error");
        rejectNextMsg = "Session busy";
        const ok3 = await composer.sendGoalPrompt("/goal Keep me on error", {
          prefilledDraft: "Keep me on error",
        });
        expect(ok3).toBe(false);
        expect(composer.inputPrompt()).toBe("Keep me on error");
        expect(toasts).toContain("Session busy");

        // 4. Draft mode (!sid): stages goal, creates session, then session_created -> sendPrompt() dispatches the staged /goal command!
        sent.length = 0;
        setSid("");
        composer.setInputPrompt("Build billing dashboard");
        const okDraft = await composer.sendGoalPrompt("/goal 2h Build billing dashboard", {
          prefilledDraft: "Build billing dashboard",
        });
        expect(okDraft).toBe(true);
        expect(beginCalls).toBe(1);
        expect(sent.length).toBe(0);

        // Simulate session_created handler in IndirectCodePage
        setCreating(false);
        setSid("s-new");
        composer.setInputPrompt("Build billing dashboard");
        await composer.sendPrompt();
        expect(sent.length).toBe(1);
        expect(sent[0]).toMatchObject({
          type: "prompt",
          sessionId: "s-new",
          text: "/goal 2h Build billing dashboard",
        });
        expect(composer.inputPrompt()).toBe("");
      } finally {
        dispose();
      }
    });
  });
});

describe("StartGoalModal & ToolbarContext Add context menu SSR", () => {
  let ssrMod: {
    renderStartGoalModalSsr: (opts: {
      open: boolean;
      inputPrompt?: string;
      attachmentCount?: number;
      online?: boolean;
    }) => string;
    renderAddContextMenuSsr: (opts: {
      mode?: "agentic" | "talk";
      isChild?: boolean;
      draftMode?: boolean;
      goalPhase?: GoalPhase | null;
      hasGoalCtx?: boolean;
    }) => string;
  };

  beforeAll(async () => {
    const icDir = path.join(ROOT, "web", "src", "indirect-code");
    const virtualEntryPath = path.join(icDir, "__ssr_start_goal_entry__.tsx");
    const realSolidWebServer = path.join(ROOT, "node_modules", "solid-js", "web", "dist", "server.js");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js"],
      plugins: [
        {
          name: "start-goal-ssr-plugin",
          setup(build) {
            build.onResolve({ filter: /__ssr_start_goal_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            // Inline <Portal> children during SSR so Dialog/FloatMenu contents render into HTML string.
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
            build.onLoad({ filter: /__ssr_start_goal_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { ComposerCtx, GoalCtx, HostCtx, ModalCtx, SessionCtx, UICtx } from "./ctx";
                import { StartGoalModal } from "./modals/StartGoalModal";
                import { ToolbarContext } from "./components/composer/ToolbarContext";

                export function renderStartGoalModalSsr(opts) {
                  const pending = Array.from({ length: opts.attachmentCount ?? 0 }, (_, i) => ({
                    key: "att-" + i,
                    name: "file-" + i + ".txt",
                    mime: "text/plain",
                    size: 12,
                    loading: false,
                  }));
                  const goalCtx = {
                    startModalOpen: () => Boolean(opts.open),
                    openStartModal: () => {},
                    closeStartModal: () => {},
                    activeGoal: () => null,
                    visibleGoal: () => null,
                  };
                  const hostCtx = {
                    wsOpen: () => opts.online !== false,
                    activeHost: () => ({ id: "h1", status: opts.online !== false ? "online" : "offline" }),
                  };
                  const composerCtx = {
                    inputPrompt: () => opts.inputPrompt ?? "",
                    setInputPrompt: () => {},
                    pendingAttachments: () => pending,
                    sending: () => false,
                    sendGoalPrompt: async () => true,
                  };
                  const sessionCtx = {
                    draftMode: () => false,
                    creatingSession: () => false,
                    activeSessionId: () => "s1",
                  };
                  return renderToString(() => (
                    <HostCtx.Provider value={hostCtx}>
                      <SessionCtx.Provider value={sessionCtx}>
                        <ComposerCtx.Provider value={composerCtx}>
                          <GoalCtx.Provider value={goalCtx}>
                            <StartGoalModal />
                          </GoalCtx.Provider>
                        </ComposerCtx.Provider>
                      </SessionCtx.Provider>
                    </HostCtx.Provider>
                  ));
                }

                export function renderAddContextMenuSsr(opts) {
                  const mode = opts.mode ?? "agentic";
                  const goalObj = opts.goalPhase
                    ? { id: "g1", revision: 1, phase: opts.goalPhase, objective: "Ship feature" }
                    : null;
                  const goalCtx = opts.hasGoalCtx === false ? undefined : {
                    startModalOpen: () => false,
                    openStartModal: () => {},
                    closeStartModal: () => {},
                    activeGoal: () => goalObj,
                    visibleGoal: () => goalObj,
                  };
                  const composerCtx = {
                    addContextOpen: () => true,
                    setAddContextOpen: () => {},
                    modeMenuOpen: () => false,
                    setModeMenuOpen: () => {},
                    accessMenuOpen: () => false,
                    setAccessMenuOpen: () => {},
                    selectedSkills: () => [mode === "talk" ? "talk" : "build"],
                    setSelectedSkills: () => {},
                    syncSkills: () => {},
                    skillUsables: () => ({}),
                    agentMode: () => mode,
                    setAgentMode: () => {},
                    pendingMode: () => mode,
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
                      talk: { name: "talk", description: "Talk", body: "", enabled: true, base: true, mode: "talk" },
                    }),
                    skillsLoaded: () => true,
                  };
                  const sessionCtx = {
                    draftMode: () => Boolean(opts.draftMode),
                    isChildView: () => Boolean(opts.isChild),
                    activeSessionId: () => (opts.draftMode ? "" : "s1"),
                    activeSession: () => (opts.draftMode ? null : { id: "s1", kind: opts.isChild ? "subagent" : "root" }),
                  };
                  const uiCtx = {
                    isMobile: () => false,
                    closeMenus: () => {},
                    toast: () => {},
                  };
                  const renderInner = () => (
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
                    goalCtx ? (
                      <GoalCtx.Provider value={goalCtx}>{renderInner()}</GoalCtx.Provider>
                    ) : (
                      renderInner()
                    ),
                  );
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
            build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
            build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
              if (args.path.endsWith("__ssr_start_goal_entry__.tsx")) return undefined;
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
    if (!buildRes.success || buildRes.outputs.length === 0) {
      throw new Error(`Failed to bundle StartGoalModal SSR: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    ssrMod = await import(
      `data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`
    );
  });

  test("StartGoalModal SSR renders header, objective, draft prefill, time presets, attachments pill, and offline banner", () => {
    const htmlClosed = ssrMod.renderStartGoalModalSsr({ open: false });
    expect(htmlClosed).not.toContain("data-start-goal-modal");

    const htmlOpen = ssrMod.renderStartGoalModalSsr({
      open: true,
      inputPrompt: "Implement OAuth login with tests",
      attachmentCount: 2,
      online: true,
    });
    expect(htmlOpen).toContain("data-start-goal-modal");
    expect(htmlOpen).toContain('data-goal-ready="true"');
    expect(htmlOpen).toContain("rc-goal-modal-dialog");
    expect(htmlOpen).toContain("rc-goal-emblem-orbit");
    expect(htmlOpen).toContain("rc-goal-launch-btn");
    expect(htmlOpen).toContain("data-start-goal-mode-pill");
    expect(htmlOpen).toContain("Autonomous");
    expect(htmlOpen).toContain("data-start-goal-target-locked");
    expect(htmlOpen).toContain("data-start-goal-pillars");
    expect(htmlOpen).toContain("data-start-goal-eta");
    expect(htmlOpen).toContain("Start Goal");
    expect(htmlOpen).toContain(
      "Keep the agent working autonomously until all criteria are met.",
    );
    expect(htmlOpen).toContain("Implement OAuth login with tests");
    expect(htmlOpen).toContain('data-start-goal-time-preset="none"');
    expect(htmlOpen).toContain('data-start-goal-time-preset="30m"');
    expect(htmlOpen).toContain('data-start-goal-time-preset="1h"');
    expect(htmlOpen).toContain('data-start-goal-time-preset="2h"');
    expect(htmlOpen).toContain('data-start-goal-time-preset="4h"');
    expect(htmlOpen).toContain('data-start-goal-time-preset="custom"');
    expect(htmlOpen).toContain("data-start-goal-attachments-pill");
    expect(htmlOpen).toContain("2 attached files will be included");
    expect(htmlOpen).toContain("Start goal");
    expect(htmlOpen).not.toContain("/goal");
    expect(htmlOpen).not.toContain("data-start-goal-offline");

    // Slash draft must NOT prefill objective; singular attachment label works
    const htmlSlashDraft = ssrMod.renderStartGoalModalSsr({
      open: true,
      inputPrompt: "/compact",
      attachmentCount: 1,
      online: false,
    });
    expect(htmlSlashDraft).not.toContain("/compact");
    expect(htmlSlashDraft).not.toContain('data-goal-ready="true"');
    expect(htmlSlashDraft).not.toContain("data-start-goal-target-locked");
    expect(htmlSlashDraft).toContain("1 attached file will be included");
    expect(htmlSlashDraft).toContain("data-start-goal-offline");
  });

  test("ToolbarContext Add context menu shows Set goal with blue Goal icon and no /goal suffix when eligible", () => {
    const htmlAgenticIdle = ssrMod.renderAddContextMenuSsr({
      mode: "agentic",
      goalPhase: null,
    });
    expect(htmlAgenticIdle).toContain("data-add-context-set-goal");
    expect(htmlAgenticIdle).toContain("Set goal");
    expect(htmlAgenticIdle).toContain("text-info");
    expect(htmlAgenticIdle).not.toContain("/goal");

    const htmlAgenticDraft = ssrMod.renderAddContextMenuSsr({
      mode: "agentic",
      draftMode: true,
    });
    expect(htmlAgenticDraft).toContain("data-add-context-set-goal");

    const htmlComplete = ssrMod.renderAddContextMenuSsr({
      mode: "agentic",
      goalPhase: "complete",
    });
    expect(htmlComplete).toContain("data-add-context-set-goal");

    const htmlExpired = ssrMod.renderAddContextMenuSsr({
      mode: "agentic",
      goalPhase: "time_limited",
    });
    expect(htmlExpired).toContain("data-add-context-set-goal");

    // Hidden cases
    for (const hiddenCase of [
      { mode: "talk" as const, goalPhase: null },
      { mode: "agentic" as const, isChild: true, goalPhase: null },
      { mode: "agentic" as const, goalPhase: "active" as const },
      { mode: "agentic" as const, goalPhase: "clarifying" as const },
      { mode: "agentic" as const, goalPhase: "paused" as const },
      { mode: "agentic" as const, goalPhase: "blocked" as const },
      { mode: "agentic" as const, hasGoalCtx: false },
    ]) {
      const html = ssrMod.renderAddContextMenuSsr(hiddenCase);
      expect(html).not.toContain("data-add-context-set-goal");
    }
  });
});
