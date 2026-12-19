import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import solidPlugin from "../plugins/solid-plugin";
import { SLASH_COMMANDS } from "../web/src/indirect-code/constants";
import { slashCommand } from "../web/src/indirect-code/utils/composerTokens";
import { normalizeGoalSummary, normalizeSession } from "../web/src/indirect-code/store/sessions";
import {
  areGoalSummariesEqual,
  areSessionsEqual,
  reconcileSessionTitleOverrides,
} from "../web/src/indirect-code/hooks/useMirror";
import {
  formatGoalCompactRemaining,
  formatGoalRemaining,
  goalPhaseLabel,
  goalRemainingFraction,
  goalStateToSummary,
  isGoalDeadlineWarning,
  isGoalLivePhase,
  isHiddenGoalDelivery,
  normalizeGoalState,
  parseGoalDeliveryEvent,
} from "../web/src/indirect-code/utils/goalEvents";
import { normalizeSessionMessages } from "../web/src/indirect-code/transcript/updaters";
import { withoutContinueNudges } from "../web/src/indirect-code/live";
import { buildRenderBlocks, isTurnStartMessage } from "../web/src/indirect-code/transcript";
import { createTurnNotify, turnNotifyText } from "../web/src/indirect-code/hooks/useTurnNotify";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import type { GoalSummary } from "../web/src/indirect-code/types";

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, "web/src", rel), "utf8");

let clientMod: {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createGoal: typeof import("../web/src/indirect-code/hooks/useGoal").createGoal;
  createComposer: typeof import("../web/src/indirect-code/hooks/useComposer").createComposer;
  resolveCompactionViewModel: typeof import("../web/src/indirect-code/components/CompactionBalloon").resolveCompactionViewModel;
  groupBlocksIntoTurns: typeof import("../web/src/indirect-code/components/TranscriptView").groupBlocksIntoTurns;
};

beforeAll(async () => {
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const entryPath = path.join(ROOT, "web", "src", "indirect-code", "__client_goal_entry__.ts");
  const bundle = await Bun.build({
    entrypoints: [entryPath],
    target: "browser",
    format: "esm",
    plugins: [
      {
        name: "solid-client-goal",
        setup(build) {
          build.onResolve({ filter: /__client_goal_entry__\.ts$/ }, () => ({ path: entryPath }));
          build.onLoad({ filter: /__client_goal_entry__\.ts$/ }, () => ({
            contents: `
              export { createRoot, createSignal } from "solid-js";
              export { createGoal } from "./hooks/useGoal";
              export { createComposer } from "./hooks/useComposer";
              export { resolveCompactionViewModel } from "./components/CompactionBalloon";
              export { groupBlocksIntoTurns } from "./components/TranscriptView";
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
  const fakeDoc = {
    compatMode: "CSS1Compat",
    hidden: false,
    documentElement: { dataset: {}, style: {} },
    addEventListener() {},
    removeEventListener() {},
  };
  if (!g.document) g.document = fakeDoc;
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

describe("Goal Mode slash command & tokens", () => {
  test("recognizes /goal cleanly without consuming paths or unrelated words", () => {
    expect(slashCommand("/goal")).toBe("/goal");
    expect(slashCommand("/GOAL 1h ship feature")).toBe("/goal");
    expect(slashCommand("/goal\tpause")).toBe("/goal");
    expect(slashCommand("/goal\nline 2")).toBe("/goal");
    expect(slashCommand("/goal.ts")).toBeUndefined();
    expect(slashCommand("/goals/list")).toBeUndefined();
    expect(SLASH_COMMANDS.some((c) => c.cmd === "/goal")).toBe(true);
  });
});

describe("Goal Mode mirror normalization & structural equality", () => {
  test("normalizeSession preserves valid GoalSummary and drops malformed payloads", () => {
    const s = normalizeSession(
      {
        id: "s1",
        title: "Build auth",
        status: "running",
        updatedAt: 1000,
        createdAt: 900,
        goal: {
          id: "goal_abc12345",
          revision: 3,
          phase: "active",
          pausedByHuman: false,
          objective: "Ship OAuth2 login with tests",
          deadlineAt: 5000000,
          totalDurationMs: 3600000,
          judgeRounds: 2,
          maxJudgeRounds: 40,
        },
      },
      "h1",
    );
    expect(s.goal).toEqual({
      id: "goal_abc12345",
      revision: 3,
      phase: "active",
      pausedByHuman: false,
      objective: "Ship OAuth2 login with tests",
      deadlineAt: 5000000,
      totalDurationMs: 3600000,
      judgeRounds: 2,
      maxJudgeRounds: 40,
    });

    expect(normalizeGoalSummary({ id: "g1", phase: "bogus" })).toBeUndefined();
    expect(normalizeGoalSummary({ phase: "active" })).toBeUndefined();
    expect(normalizeGoalSummary(null)).toBeUndefined();
  });

  test("areGoalSummariesEqual and areSessionsEqual detect every GoalSummary change", () => {
    const base = normalizeSession(
      {
        id: "s1",
        title: "Auth",
        updatedAt: 1000,
        createdAt: 900,
        goal: {
          id: "g1",
          revision: 1,
          phase: "active",
          objective: "Build auth",
          deadlineAt: 20000,
          totalDurationMs: 10000,
          judgeRounds: 0,
          maxJudgeRounds: 40,
        },
      },
      "h1",
    );
    const same = { ...base, goal: { ...base.goal! } };
    expect(areGoalSummariesEqual(base.goal, same.goal)).toBe(true);
    expect(areSessionsEqual(base, same)).toBe(true);

    const paused = { ...base, goal: { ...base.goal!, phase: "paused" as const, pausedByHuman: true } };
    expect(areGoalSummariesEqual(base.goal, paused.goal)).toBe(false);
    expect(areSessionsEqual(base, paused)).toBe(false);

    const revBumped = { ...base, goal: { ...base.goal!, revision: 2 } };
    expect(areSessionsEqual(base, revBumped)).toBe(false);

    const cleared = { ...base, goal: undefined };
    expect(areSessionsEqual(base, cleared)).toBe(false);
  });

  test("reconcileSessionTitleOverrides never locks stale provisional titles when baseTitle is empty and prunes settled overrides", () => {
    const mkSession = (title: string) =>
      normalizeSession({ id: "s1", title, updatedAt: 1000, createdAt: 900 }, "h1");

    // 1. Provisional session_renamed arrived before session existed in mirror (baseTitle: "")
    const provOverride = { "h1:s1": { title: "Fix login timeout...", baseTitle: "" } };

    // Replaces empty or "New conversation" placeholder without pruning yet
    const rEmpty = reconcileSessionTitleOverrides("h1", [mkSession("")], provOverride);
    expect(rEmpty.sessions[0]!.title).toBe("Fix login timeout...");
    expect(rEmpty.pruneKeys).toEqual([]);

    const rNew = reconcileSessionTitleOverrides("h1", [mkSession("New conversation")], provOverride);
    expect(rNew.sessions[0]!.title).toBe("Fix login timeout...");
    expect(rNew.pruneKeys).toEqual([]);

    // Once authoritative mirror arrives with LLM-generated title -> mirror wins & prunes stale override!
    const rAuth = reconcileSessionTitleOverrides("h1", [mkSession("Resolve OAuth timeout race")], provOverride);
    expect(rAuth.sessions[0]!.title).toBe("Resolve OAuth timeout race");
    expect(rAuth.pruneKeys).toEqual(["h1:s1"]);

    // Once mirror catches up to exact override title -> settled & pruned!
    const rMatch = reconcileSessionTitleOverrides("h1", [mkSession("Fix login timeout...")], provOverride);
    expect(rMatch.sessions[0]!.title).toBe("Fix login timeout...");
    expect(rMatch.pruneKeys).toEqual(["h1:s1"]);

    // 2. Non-empty baseTitle replaces prior title, then yields & prunes when renamed elsewhere
    const renameOverride = { "h1:s1": { title: "Local Rename", baseTitle: "Original" } };
    const rPrior = reconcileSessionTitleOverrides("h1", [mkSession("Original")], renameOverride);
    expect(rPrior.sessions[0]!.title).toBe("Local Rename");
    expect(rPrior.pruneKeys).toEqual([]);

    const rRemote = reconcileSessionTitleOverrides("h1", [mkSession("Renamed On Phone")], renameOverride);
    expect(rRemote.sessions[0]!.title).toBe("Renamed On Phone");
    expect(rRemote.pruneKeys).toEqual(["h1:s1"]);
  });
});

describe("Goal Mode formatting & goal_delivery transcript parsing", () => {
  test("remaining duration formatting & deadline warning thresholds match daemon semantics", () => {
    expect(formatGoalRemaining(0)).toBe("0s");
    expect(formatGoalRemaining(45_000)).toBe("45s");
    expect(formatGoalRemaining(125_000)).toBe("2m5s");
    expect(formatGoalRemaining(30 * 60_000)).toBe("30m");
    expect(formatGoalRemaining(90 * 60_000)).toBe("1h30m");
    expect(formatGoalRemaining(26 * 3600_000)).toBe("1d2h");

    expect(formatGoalCompactRemaining(45_000)).toBe("45s");
    expect(formatGoalCompactRemaining(42 * 60_000)).toBe("42m");
    expect(formatGoalCompactRemaining(3 * 3600_000)).toBe("3h");

    expect(isGoalLivePhase("active")).toBe(true);
    expect(isGoalLivePhase("clarifying")).toBe(true);
    expect(isGoalLivePhase("paused")).toBe(false);
    expect(isGoalLivePhase("blocked")).toBe(false);
    expect(isGoalLivePhase("time_limited")).toBe(false);
    expect(isGoalLivePhase("complete")).toBe(false);

    expect(goalPhaseLabel("active", false)).toBe("Active goal");
    expect(goalPhaseLabel("active", true)).toBe("Wrapping up");
    expect(goalPhaseLabel("time_limited")).toBe("Time limit reached");

    expect(goalRemainingFraction(2000, 1000, 1500)).toBeCloseTo(0.5);
    expect(isGoalDeadlineWarning(1_000_000, 1_000_000, 850_000)).toBe(true); // 15% left
    expect(isGoalDeadlineWarning(1_000_000, 1_000_000, 500_000)).toBe(false); // 50% left
  });

  test("parseGoalDeliveryEvent strips all XML across every delivery kind and hides reanchor/reminder", () => {
    expect(isHiddenGoalDelivery("compaction_reanchor")).toBe(true);
    expect(isHiddenGoalDelivery("reminder")).toBe(true);
    expect(
      parseGoalDeliveryEvent({
        role: "user",
        meta: { goal_delivery: "compaction_reanchor" },
        content: [{ type: "text", text: "<system-reminder>[Goal Re-Anchor]</system-reminder>" }],
      }),
    ).toBeNull();

    const judgeMsg = {
      role: "user",
      meta: { goal_delivery: "judge_continue", goal_round: "2" },
      content: [
        {
          type: "text",
          text:
            "<system-reminder>\n[Goal Time Reminder — 25%]\nRemaining time: 15m (deadline: 2026-12-19T12:00:00Z).\n</system-reminder>\n\n" +
            '<system-reminder>\n<goal-judge-feedback round="2">\nObjective: Ship API v2\nVerdict: continue\n' +
            "Reason: Missing integration test coverage for rate limiting\nMissing items:\n- Add 429 retry-after test\n- Verify token bucket reset\n" +
            "Feedback: Implement both unit and route tests before claiming completion.\n" +
            "Continue working to complete and verify the missing items above.\n</goal-judge-feedback>\n</system-reminder>",
        },
      ],
    };
    const judgeEv = parseGoalDeliveryEvent(judgeMsg)!;
    expect(judgeEv.kind).toBe("judge_continue");
    expect(judgeEv.round).toBe(2);
    expect(judgeEv.title).toBe("Goal Judge · Round 2 — Continuing");
    expect(judgeEv.reason).toBe("Missing integration test coverage for rate limiting");
    expect(judgeEv.missingItems).toEqual([
      "Add 429 retry-after test",
      "Verify token bucket reset",
    ]);
    expect(judgeEv.feedback).toContain("Implement both unit and route tests");
    expect(JSON.stringify(judgeEv)).not.toContain("<system-reminder>");
    expect(JSON.stringify(judgeEv)).not.toContain("<goal-judge-feedback");

    const msEv = parseGoalDeliveryEvent({
      role: "user",
      meta: { goal_delivery: "milestone", goal_milestone: "50%" },
      content: [
        {
          type: "text",
          text: "<system-reminder>\n[Goal Time Reminder — 50%]\nRemaining time: 30m (deadline: 2026-12-19T12:00:00Z).\nGuidance: Halfway through the time budget.\nObjective: Ship API v2\n</system-reminder>",
        },
      ],
    })!;
    expect(msEv.kind).toBe("milestone");
    expect(msEv.title).toBe("50% time remaining · 30m left");
    expect(msEv.guidance).toBe("Halfway through the time budget.");

    const wrapEv = parseGoalDeliveryEvent({
      role: "user",
      meta: { goal_delivery: "wrap_up" },
      content: [
        {
          type: "text",
          text: "<system-reminder>\n[GOAL DEADLINE EXPIRED — MANDATORY FINAL WRAP-UP]\nObjective: Ship API v2\n</system-reminder>",
        },
      ],
    })!;
    expect(wrapEv.kind).toBe("wrap_up");
    expect(wrapEv.title).toBe("Goal deadline reached — final wrap-up");

    const bootEv = parseGoalDeliveryEvent({
      role: "user",
      meta: { goal_delivery: "boot_recover" },
      content: [
        {
          type: "text",
          text: "<system-reminder>\n[Goal Auto-Recovery After Daemon Restart]\nObjective: Ship API v2\nThe daemon restarted while this Goal was active.\n</system-reminder>",
        },
      ],
    })!;
    expect(bootEv.kind).toBe("boot_recover");
    expect(bootEv.title).toBe("Goal auto-recovered after daemon restart");
    expect(bootEv.detail).toContain("The daemon restarted");

    // Mid-turn activation steer concatenates initReminder + "\n\n" + rawPrompt (goal_driver.go:830).
    const midTurnActivate = parseGoalDeliveryEvent({
      role: "user",
      meta: { goal_delivery: "updated" },
      content: [
        {
          type: "text",
          text: "<system-reminder>\n[Goal Mode Active]\nObjective: Add rate limiter\n</system-reminder>\n\nadd rate limiting to /v1/chat",
        },
      ],
    })!;
    expect(midTurnActivate.kind).toBe("updated");
    expect(midTurnActivate.title).toBe("Goal activated");
    expect(midTurnActivate.userUpdate).toBe("add rate limiting to /v1/chat");
    expect(JSON.stringify(midTurnActivate)).not.toContain("<system-reminder>");
  });

  test("normalizeSessionMessages hides compaction_reanchor, preserves carrier, and survives withoutContinueNudges + buildRenderBlocks", () => {
    const raw = [
      { id: "u1", role: "user", turnIndex: 1, content: [{ type: "text", text: "Build API" }] },
      {
        id: "a1",
        role: "assistant",
        turnIndex: 1,
        content: [{ type: "tool_use", id: "c1", name: "read", input: { path: "main.go" } }],
      },
      {
        id: "g_reanchor",
        role: "user",
        turnIndex: 1,
        meta: { goal_delivery: "compaction_reanchor" },
        content: [{ type: "text", text: "<system-reminder>[Goal Re-Anchor]</system-reminder>" }],
      },
      {
        id: "t1",
        role: "tool",
        turnIndex: 1,
        content: [{ type: "tool_result", tool_use_id: "c1", content: '<tool_result type="ok">package main</tool_result>' }],
      },
      {
        id: "g_judge",
        role: "user",
        turnIndex: 2,
        meta: { goal_delivery: "judge_continue", goal_round: "1" },
        content: [
          {
            type: "text",
            text: '<system-reminder>\n<goal-judge-feedback round="1">\nReason: Tests not run yet\n</goal-judge-feedback>\n</system-reminder>',
          },
        ],
      },
      {
        id: "a2",
        role: "assistant",
        turnIndex: 2,
        content: [{ type: "text", text: "Running tests now." }],
      },
    ];

    const normalized = normalizeSessionMessages(raw, [], 0);
    // compaction_reanchor dropped; tool_result hoisted onto a1 cleanly!
    expect(normalized.map((m) => m.id)).toEqual(["u1", "a1", "g_judge", "a2"]);
    expect(normalized[1]!.blocks.some((b) => b.type === "tool_result" && b.toolId === "c1")).toBe(true);

    const judgeRow = normalized[2]!;
    expect(judgeRow.goalDelivery?.kind).toBe("judge_continue");
    expect(judgeRow.goalDelivery?.round).toBe(1);
    expect(isTurnStartMessage(judgeRow)).toBe(false);

    // Survives withoutContinueNudges and renders as its own RenderBlockSingle.
    const visible = withoutContinueNudges(normalized);
    expect(visible.map((m) => m.id)).toEqual(["u1", "a1", "g_judge", "a2"]);
    const blocks = buildRenderBlocks(visible);
    const judgeBlock = blocks.find((b) => b.id === "g_judge");
    expect(judgeBlock?.kind).toBe("single");
    expect(judgeBlock?.msg.goalDelivery?.kind).toBe("judge_continue");
  });
});

describe("useGoal domain hook lifecycle, optimistic clear, single-flight & timer hygiene", () => {
  test("hydrates mirror + snapshot, enforces revision order, handles optimistic clear rollback & single-flight guard", async () => {
    const { createRoot, createSignal, createGoal } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const toasts: Array<{ msg: string; kind?: string }> = [];
          const [sid, setSid] = createSignal("s1");
          const [mirrorGoal, setMirrorGoal] = createSignal<GoalSummary | undefined>({
            id: "g1",
            revision: 1,
            phase: "active",
            objective: "Mirror objective",
            deadlineAt: Date.now() + 600_000,
            totalDurationMs: 600_000,
          });

          const goal = createGoal({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getSessionId: sid,
            getMirrorGoal: (id) => (id === "s1" ? mirrorGoal() : undefined),
            toast: (msg, kind) => toasts.push({ msg, kind }),
          });

          // Zero-flicker mirror fallback before session_data arrives
          expect(goal.visibleGoal()?.objective).toBe("Mirror objective");
          expect(goal.isGoalLive()).toBe(true);
          expect(goal.hasLiveDeadline()).toBe(true);

          // Full snapshot hydration replaces summary with rich fields
          goal.noteSessionSnapshot("s1", {
            id: "g1",
            revision: 2,
            phase: "active",
            objective: "Distilled objective",
            completionCriteria: ["Unit tests pass", "Build green"],
            deadlineAt: Date.now() + 300_000,
            totalDurationMs: 600_000,
            judgeHistory: [
              {
                round: 1,
                at: 1000,
                verdict: "continue",
                reason: "Missing build check",
                checkedFiles: ["web/src/app.tsx"],
              },
            ],
          });
          expect(goal.visibleGoal()?.objective).toBe("Distilled objective");
          expect(goal.visibleGoal()?.completionCriteria).toEqual(["Unit tests pass", "Build green"]);
          expect(goal.visibleGoal()?.judgeHistory?.length).toBe(1);

          // Stale out-of-order goal_updated (revision 1 < 2) must be ignored
          goal.handleMessage({
            type: "goal_updated",
            sessionId: "s1",
            goal: { id: "g1", revision: 1, phase: "paused", objective: "Stale" },
          });
          expect(goal.visibleGoal()?.phase).toBe("active");
          expect(goal.visibleGoal()?.revision).toBe(2);

          // Live transition to paused stops live beam and 1s countdown timer
          goal.handleMessage({
            type: "goal_updated",
            sessionId: "s1",
            goal: { id: "g1", revision: 3, phase: "paused", pausedByHuman: true, objective: "Distilled objective" },
          });
          expect(goal.isGoalLive()).toBe(false);
          expect(goal.hasLiveDeadline()).toBe(false);

          // Optimistic Clear hides goal immediately, blocks concurrent double-click, and rolls back on error!
          const clearPromise = goal.clearGoal();
          expect(goal.visibleGoal()).toBeNull();
          expect(goal.pendingOp()).toBe("clear");

          // Second concurrent op blocked by synchronous single-flight guard
          const second = await goal.pauseGoal();
          expect(second.ok).toBe(false);
          expect(sent.filter((c) => c.type === "pause_goal")).toHaveLength(0);

          const clearCmd = sent.find((c) => c.type === "clear_goal")!;
          expect(clearCmd).toBeDefined();
          // Simulate correlated daemon error -> rollback optimistic clear!
          const handled = goal.handleMessage({
            type: "error",
            requestId: clearCmd.requestId,
            sessionId: "s1",
            message: "Storage locked",
          });
          expect(handled).toBe(true);
          const clearRes = await clearPromise;
          expect(clearRes.ok).toBe(false);
          expect(goal.visibleGoal()?.id).toBe("g1");
          expect(goal.mutationError()).toBe("Storage locked");

          // Complete phase + local dismiss per id:revision
          goal.handleMessage({
            type: "goal_updated",
            sessionId: "s1",
            goal: { id: "g1", revision: 4, phase: "complete", objective: "Distilled objective" },
          });
          expect(goal.visibleGoal()?.phase).toBe("complete");
          expect(goal.isGoalLive()).toBe(false);
          goal.dismissCompleted();
          expect(goal.visibleGoal()).toBeNull();

          // Switching sessions resets drawer/edit/error cleanly
          setMirrorGoal(undefined);
          setSid("s2");
          expect(goal.visibleGoal()).toBeNull();
          expect(goal.hasLiveDeadline()).toBe(false);
          expect(goal.mutationError()).toBe("");

          // Sidebar summary projection reflects live state
          const sum = goal.goalSummaryFor("s1");
          expect(sum?.phase).toBe("complete");
          expect(goalStateToSummary(normalizeGoalState({ id: "g2", revision: 1, phase: "active", rawPrompt: "Ship" })!).objective).toBe("Ship");

          dispose();
          resolveTest();
        } catch (err) {
          dispose();
          rejectTest(err);
        }
      });
    });
  });

  test("extendGoal(deltaMs) adds to an active 3h deadline (3h -> 3h30m) instead of replacing with now + 30m", async () => {
    const { createRoot, createGoal } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const goal = createGoal({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getSessionId: () => "s1",
            toast: () => {},
          });

          const now = Date.now();
          const threeHours = 3 * 60 * 60_000;
          const thirtyMin = 30 * 60_000;
          const origDeadline = now + threeHours;
          goal.noteSessionSnapshot("s1", {
            id: "g1",
            revision: 1,
            phase: "active",
            objective: "Long migration",
            createdAt: now - 60_000,
            deadlineAt: origDeadline,
            totalDurationMs: threeHours,
          });

          const extPromise = goal.extendGoal(thirtyMin);
          const cmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(cmd.type).toBe("set_goal");
          expect(cmd.timeSpec).toBeUndefined();
          expect(cmd.deadlineAt).toBe(origDeadline + thirtyMin);
          expect(cmd.totalDurationMs).toBe(threeHours + thirtyMin);

          goal.handleMessage({
            type: "goal_data",
            requestId: cmd.requestId,
            sessionId: "s1",
            goal: { id: "g1", revision: 2, phase: "active", deadlineAt: cmd.deadlineAt, totalDurationMs: cmd.totalDurationMs },
          });
          expect((await extPromise).ok).toBe(true);

          // Unbounded goal: extendGoal(1h) sets a fresh 1h deadline from now
          goal.noteSessionSnapshot("s1", {
            id: "g2",
            revision: 1,
            phase: "active",
            objective: "Open ended",
          });
          const beforeSet = Date.now();
          const setPromise = goal.extendGoal(60 * 60_000);
          const setCmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(setCmd.timeSpec).toBeUndefined();
          expect(setCmd.deadlineAt).toBeGreaterThanOrEqual(beforeSet + 60 * 60_000);
          expect(setCmd.totalDurationMs).toBe(60 * 60_000);
          goal.handleMessage({ type: "goal_data", requestId: setCmd.requestId, sessionId: "s1", goal: null });
          await setPromise;

          // Expired time_limited goal: extendGoal(30m) restarts from now + 30m
          goal.noteSessionSnapshot("s1", {
            id: "g3",
            revision: 2,
            phase: "time_limited",
            objective: "Expired",
            deadlineAt: Date.now() - 60_000,
            totalDurationMs: threeHours,
          });
          const beforeExpired = Date.now();
          const expPromise = goal.extendGoal(thirtyMin);
          const expCmd = sent.at(-1) as Extract<DaemonCommand, { type: "set_goal" }>;
          expect(expCmd.deadlineAt).toBeGreaterThanOrEqual(beforeExpired + thirtyMin);
          expect(expCmd.totalDurationMs).toBe(thirtyMin);
          goal.handleMessage({ type: "goal_data", requestId: expCmd.requestId, sessionId: "s1", goal: null });
          await expPromise;

          dispose();
          resolveTest();
        } catch (err) {
          dispose();
          rejectTest(err);
        }
      });
    });
  });

  test("cross-session mutationError isolation: late RPC error from session A never leaks onto session B", async () => {
    const { createRoot, createSignal, createGoal } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const [sid, setSid] = createSignal("s1");
          const goal = createGoal({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isHostOnline: () => true,
            getSessionId: sid,
            toast: () => {},
          });

          goal.noteSessionSnapshot("s1", { id: "g1", revision: 1, phase: "active", objective: "Session A goal" });
          goal.noteSessionSnapshot("s2", { id: "g2", revision: 1, phase: "active", objective: "Session B goal" });

          const p = goal.pauseGoal();
          const pauseCmd = sent.at(-1)!;
          // User switches to Session B before Session A's RPC fails
          setSid("s2");
          expect(goal.mutationError()).toBe("");

          goal.handleMessage({
            type: "error",
            requestId: pauseCmd.requestId,
            sessionId: "s1",
            message: "Session A lock failure",
          });
          const res = await p;
          expect(res.ok).toBe(false);
          expect(res.error).toBe("Session A lock failure");
          // Session B's GoalBar must remain completely clean!
          expect(goal.mutationError()).toBe("");

          dispose();
          resolveTest();
        } catch (err) {
          dispose();
          rejectTest(err);
        }
      });
    });
  });

  test("timer hygiene: 1s tick for active/clarifying, lightweight 15s tick for paused/blocked future deadline, 0 for expired/complete/unbounded", async () => {
    const { createRoot, createGoal } = clientMod;
    const origSetInterval = globalThis.setInterval;
    const origClearInterval = globalThis.clearInterval;
    let activeIntervals = 0;
    let nextId = 1;
    const liveIntervals = new Map<number, number>();

    (globalThis as any).setInterval = (_fn: () => void, ms?: number) => {
      const id = nextId++;
      liveIntervals.set(id, ms ?? 0);
      activeIntervals++;
      return id;
    };
    (globalThis as any).clearInterval = (id: number) => {
      if (liveIntervals.delete(id)) activeIntervals--;
    };

    const flush = () => new Promise<void>((r) => queueMicrotask(r));

    try {
      let disposeRef: () => void = () => {};
      let goal!: ReturnType<typeof createGoal>;
      createRoot((dispose) => {
        disposeRef = dispose;
        goal = createGoal({
          send: () => {},
          isOpen: () => true,
          getSessionId: () => "s1",
          toast: () => {},
        });
      });

      await flush();
      // No goal -> 0 intervals
      expect(activeIntervals).toBe(0);

      // Active unlimited goal -> 0 intervals
      goal.noteSessionSnapshot("s1", { id: "g1", revision: 1, phase: "active", objective: "Unlimited" });
      await flush();
      expect(activeIntervals).toBe(0);

      // Active bounded goal -> 1s interval
      goal.handleMessage({
        type: "goal_updated",
        sessionId: "s1",
        goal: { id: "g1", revision: 2, phase: "active", objective: "Bounded", deadlineAt: Date.now() + 120_000, totalDurationMs: 120_000 },
      });
      await flush();
      expect(activeIntervals).toBe(1);
      expect([...liveIntervals.values()]).toEqual([1000]);

      // Paused with future deadline -> switches cleanly to lightweight 15s tick (never frozen)
      goal.handleMessage({
        type: "goal_updated",
        sessionId: "s1",
        goal: { id: "g1", revision: 3, phase: "paused", objective: "Bounded", deadlineAt: Date.now() + 120_000, totalDurationMs: 120_000 },
      });
      await flush();
      expect(activeIntervals).toBe(1);
      expect([...liveIntervals.values()]).toEqual([15_000]);

      // Complete or expired deadline -> 0 intervals
      goal.handleMessage({
        type: "goal_updated",
        sessionId: "s1",
        goal: { id: "g1", revision: 4, phase: "complete", objective: "Bounded", deadlineAt: Date.now() + 120_000, totalDurationMs: 120_000 },
      });
      await flush();
      expect(activeIntervals).toBe(0);

      // Resumed active -> 1s interval again, then cleaned up on dispose()
      goal.handleMessage({
        type: "goal_updated",
        sessionId: "s1",
        goal: { id: "g1", revision: 5, phase: "active", objective: "Bounded", deadlineAt: Date.now() + 120_000, totalDurationMs: 120_000 },
      });
      await flush();
      expect(activeIntervals).toBe(1);
      expect([...liveIntervals.values()]).toEqual([1000]);
      disposeRef();
      expect(activeIntervals).toBe(0);
    } finally {
      globalThis.setInterval = origSetInterval;
      globalThis.clearInterval = origClearInterval;
    }
  });

  test("useComposer allows /goal while session is running (mid-turn live edit) and routes bare /goal to zero-arg handler", async () => {
    const { createRoot, createComposer } = clientMod;
    await new Promise<void>((resolveTest, rejectTest) => {
      createRoot(async (dispose) => {
        try {
          const sent: DaemonCommand[] = [];
          const toasts: Array<{ msg: string; kind?: string }> = [];
          let zeroArgCalled = 0;

          const composer = createComposer({
            send: (cmd) => sent.push(cmd),
            isOpen: () => true,
            isDisposed: () => false,
            getSessionId: () => "s1",
            getHostId: () => "h1",
            getProjectId: () => "p1",
            getModel: () => "claude-sonnet",
            getOptions: () => ({ effort: "medium", mode: "agentic", skills: [], access: "auto" }),
            isSessionRunning: () => true,
            isWorkspaceBlocked: () => false,
            checkWorkspace: () => {},
            isHostOnline: () => true,
            toast: (msg, kind) => toasts.push({ msg, kind }),
            t: { transcriptScroll: { pin() {} }, fetchSession() {} } as any,
            o: {
              configureSession: () => {},
              setActiveModel: () => {},
              setEffort: () => {},
              setModeMenuOpen: () => {},
            },
            onClearConversation: () => {},
            onBeginConversation: () => {},
            isCreatingSession: () => false,
            onGoalZeroArg: () => {
              zeroArgCalled++;
              return true;
            },
          });

          // 1. Bare /goal AND /goal status both open Goal details drawer without starting a turn
          composer.setInputPrompt("/goal");
          await composer.sendPrompt();
          expect(zeroArgCalled).toBe(1);
          expect(composer.inputPrompt()).toBe("");
          expect(sent).toHaveLength(0);

          composer.setInputPrompt("/goal status");
          await composer.sendPrompt();
          expect(zeroArgCalled).toBe(2);
          expect(composer.inputPrompt()).toBe("");
          expect(sent).toHaveLength(0);

          // 2. Mid-turn `/goal 1h also add rate limiting` succeeds while session is running!
          composer.setInputPrompt("/goal 1h also add rate limiting");
          const p = composer.sendPrompt();
          const promptCmd = sent.find((c) => c.type === "prompt") as Extract<DaemonCommand, { type: "prompt" }>;
          expect(promptCmd).toBeDefined();
          expect(promptCmd.text).toBe("/goal 1h also add rate limiting");
          expect(promptCmd.requestId).toBeTruthy();
          composer.notePromptReply(promptCmd.requestId, undefined, { queued: false });
          await p;
          expect(composer.inputPrompt()).toBe("");

          // 3. Regular slash command like /compact is still rejected while running
          composer.setInputPrompt("/compact");
          await composer.sendPrompt();
          expect(toasts.at(-1)?.msg).toContain("Stop the current turn");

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

describe("useTurnNotify Goal Mode terminal transitions", () => {
  test("notifies on complete, blocked, and time_limited transitions with deduplication", () => {
    expect(
      turnNotifyText({ title: "API Rewrite", hostName: "devbox", disposition: "goal_complete" }).title,
    ).toBe("Goal completed — API Rewrite");
    expect(
      turnNotifyText({ title: "API Rewrite", hostName: "devbox", disposition: "goal_blocked" }).title,
    ).toBe("Goal blocked — API Rewrite");
    expect(
      turnNotifyText({ title: "API Rewrite", hostName: "devbox", disposition: "goal_time_limited" }).title,
    ).toBe("Goal time limit reached — API Rewrite");

    const { createRoot } = clientMod;
    createRoot((dispose) => {
      const toasts: Array<{ message: string; kind?: string }> = [];
      let chimes = 0;
      const notify = createTurnNotify({
        hosts: () => [
          {
            id: "h1",
            name: "devbox",
            hostname: "devbox",
            os: "linux",
            arch: "x64",
            userId: "u1",
            apiKeyId: null,
            status: "online",
            lastSeenAt: null,
            createdAt: 0,
          },
        ],
        sessions: () => [{ id: "s1", hostId: "h1", title: "API Rewrite", options: { mode: "talk" } }],
        toast: (message, kind) => toasts.push({ message, kind }),
        onOpenSession: () => {},
        isActivelyViewingSession: () => false,
        playSound: () => {
          chimes++;
        },
      });

      // Active/paused transitions stay silent
      expect(
        notify.noteMessage({
          type: "goal_updated",
          hostId: "h1",
          sessionId: "s1",
          goal: { id: "g1", revision: 1, phase: "active" },
        }),
      ).toBe(false);
      expect(toasts).toHaveLength(0);

      // Transition into blocked fires notification
      expect(
        notify.noteMessage({
          type: "goal_updated",
          hostId: "h1",
          sessionId: "s1",
          goal: { id: "g1", revision: 2, phase: "blocked" },
        }),
      ).toBe(true);
      expect(toasts.at(-1)).toEqual({ message: "Goal blocked: API Rewrite", kind: "err" });

      // Duplicate blocked event without phase change does not spam
      expect(
        notify.noteMessage({
          type: "goal_updated",
          hostId: "h1",
          sessionId: "s1",
          goal: { id: "g1", revision: 2, phase: "blocked" },
        }),
      ).toBe(false);

      // Resume -> complete fires success notification
      notify.noteMessage({
        type: "goal_updated",
        hostId: "h1",
        sessionId: "s1",
        goal: { id: "g1", revision: 3, phase: "active" },
      });
      expect(
        notify.noteMessage({
          type: "goal_updated",
          hostId: "h1",
          sessionId: "s1",
          goal: { id: "g1", revision: 4, phase: "complete" },
        }),
      ).toBe(true);
      expect(toasts.at(-1)).toEqual({ message: "Goal completed: API Rewrite", kind: "ok" });
      expect(chimes).toBeGreaterThanOrEqual(2);

      dispose();
    });
  });

  test("suppresses redundant 'Turn finished' notifications during active Goal Judge rounds and after Goal terminal settlement", () => {
    const { createRoot } = clientMod;
    createRoot((dispose) => {
      const toasts: Array<{ message: string; kind?: string }> = [];
      const notify = createTurnNotify({
        hosts: () => [
          {
            id: "h1",
            name: "devbox",
            hostname: "devbox",
            os: "linux",
            arch: "x64",
            userId: "u1",
            apiKeyId: null,
            status: "online",
            lastSeenAt: null,
            createdAt: 0,
          },
        ],
        sessions: () => [
          {
            id: "s1",
            hostId: "h1",
            title: "Build Goal",
            options: { mode: "agentic" },
            goal: { id: "g1", phase: "active" },
          },
        ],
        toast: (message, kind) => toasts.push({ message, kind }),
        onOpenSession: () => {},
        isActivelyViewingSession: () => false,
        playSound: () => {},
      });

      // Round 1 finishes while goal is active -> Judge will evaluate next -> NO "Turn finished"!
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "running" });
      notify.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_start" } });
      notify.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_end" } });
      expect(
        notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "idle" }),
      ).toBe(false);
      expect(toasts).toHaveLength(0);

      // Provider error on active Goal still notifies "Turn failed"
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "running" });
      notify.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_end", error: "502" } });
      expect(
        notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "idle" }),
      ).toBe(true);
      expect(toasts.at(-1)).toEqual({ message: "Turn failed: Build Goal", kind: "err" });

      // Goal finishes before trailing session_status: idle -> ONLY Goal completed fires (no duplicate Turn finished!)
      toasts.length = 0;
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "running" });
      notify.noteMessage({
        type: "goal_updated",
        hostId: "h1",
        sessionId: "s1",
        goal: { id: "g1", revision: 2, phase: "complete" },
      });
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "idle" });
      expect(toasts).toEqual([{ message: "Goal completed: Build Goal", kind: "ok" }]);

      // Later normal chat turn after Goal completed still fires normal "Turn finished"
      toasts.length = 0;
      notify.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_start" } });
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "running" });
      notify.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "idle" });
      expect(toasts).toEqual([{ message: "Turn finished: Build Goal", kind: "ok" }]);

      dispose();
    });
  });
});

describe("Goal Mode CSS & Component 10/10 craft invariants", () => {
  test("code.css declares --rc-goal-angle cleanly with unified focus ring, integer inset, high-contrast and reduced-motion symmetry", () => {
    const css = readWeb("styles/code.css");
    expect(css).toContain("@property --rc-goal-angle");
    expect(css).toContain("--rc-goal-angle: 0deg;");
    expect(css).toContain("var(--rc-goal-angle, 0deg)");
    expect(css).toContain(".rc-composer-goal-wrap[data-goal-active=\"true\"] .rc-composer");
    expect(css).toContain('.rc-composer-goal-wrap[data-goal-active="true"]:focus-within');
    expect(css).toContain('.rc-composer[data-queue-docked="true"]:focus-within');
    expect(css).toContain("inset: -2px;");
    expect(css).toContain(".rc-composer-goal-beam");
    expect(css).toContain(".rc-composer-goal-halo");
    expect(css).toContain(':root[data-theme="high-contrast"] .rc-composer-goal-beam');
    expect(css).toContain(':root[data-theme="high-contrast"] .rc-composer-goal-halo');
    expect(css).toContain(':root[data-reduced-motion="reduce"] .rc-composer-goal-beam');
    expect(css).toContain("@media (prefers-reduced-motion: reduce)");
    expect(css).not.toContain("#000");
  });

  test("CompactionBalloon pinnedInitialGoal & TranscriptView groupBlocksIntoTurns exclude goalDelivery from user turns", () => {
    const vm = clientMod.resolveCompactionViewModel({
      previousSummary: "Summary body",
      pinnedInitialGoal: "  Build a complete Goal Mode UI with zero layout shift  ",
    });
    expect(vm.pinnedInitialGoal).toBe("Build a complete Goal Mode UI with zero layout shift");

    const normalized = normalizeSessionMessages(
      [
        { id: "u1", role: "user", turnIndex: 1, content: [{ type: "text", text: "Ship Goal UI" }] },
        { id: "a1", role: "assistant", turnIndex: 1, content: [{ type: "text", text: "Working on it." }] },
        {
          id: "g_judge",
          role: "user",
          turnIndex: 2,
          meta: { goal_delivery: "judge_continue", goal_round: "1" },
          content: [{ type: "text", text: '<system-reminder><goal-judge-feedback round="1">Reason: Add tests</goal-judge-feedback></system-reminder>' }],
        },
        { id: "a2", role: "assistant", turnIndex: 2, content: [{ type: "text", text: "Added tests." }] },
      ],
      [],
      0,
    );
    const blocks = buildRenderBlocks(withoutContinueNudges(normalized));
    const turns = clientMod.groupBlocksIntoTurns(blocks);
    // Only 1 real user turn ("u1"); g_judge stays inside assistantBlocks so sticky user header stays pinned to "u1"!
    expect(turns).toHaveLength(1);
    expect(turns[0]!.userBlock?.id).toBe("u1");
    expect(turns[0]!.assistantBlocks.map((b) => b.id)).toEqual(["a1", "g_judge", "a2"]);
  });

  test("GoalBar enforces tucked 30px tab height, progressOverride collapse, clarifying pause, clear deadline toggle, mobile icon-only phase badge, clean decluttered SessionSidebar, and resizable sidebar", () => {
    const goalBar = readWeb("indirect-code/components/composer/GoalBar.tsx");
    const goalPill = readWeb("indirect-code/components/GoalEventPill.tsx");
    const composer = readWeb("indirect-code/components/Composer.tsx");
    const sidebar = readWeb("indirect-code/components/SessionSidebar.tsx");
    const qModal = readWeb("indirect-code/components/QuestionModal.tsx");
    const compaction = readWeb("indirect-code/components/CompactionBalloon.tsx");
    const page = readWeb("indirect-code/IndirectCodePage.tsx");
    const codeCss = readWeb("styles/code.css");

    expect(goalBar).toContain("h-[30px]");
    expect(goalBar).toContain("data-goal-bar-strip");
    expect(codeCss).toContain("height: calc(30px + var(--radius-surface))");
    expect(codeCss).toContain("rc-goal-emerge");
    expect(goalBar).toContain("overflow-hidden");
    expect(goalBar).toContain("data-goal-phase-icon");
    expect(goalBar).toContain("hidden min-[480px]:inline");
    expect(goalBar).toContain("formatGoalCompactRemaining");
    expect(goalBar).toContain("data-goal-extend-30m");
    expect(goalBar).toContain("data-goal-edit-clear-deadline");
    expect(goalBar).toContain("progressOverride");
    expect(goalBar).toContain("isProgressOpen()");
    expect(goalBar).toContain('g().phase === "active" || g().phase === "clarifying"');
    expect(goalBar).toContain('"Set 30m"');
    expect(goalBar).toContain('"Set 1h"');
    expect(goalBar).toContain('role="alert"');
    expect(goalBar).toContain("bottom-[calc(100%+6px)]");
    expect(goalBar).toContain("data-goal-drawer");
    expect(composer).toContain("<GoalBar />");
    expect(composer).toContain("rc-composer-goal-wrap");
    expect(composer).toContain("rc-composer-goal-beam");
    expect(composer).toContain("rc-composer-goal-halo");
    expect(composer).toContain("min-[480px]:px-4");
    // Decluttered sidebar rows: zero inline goal/swarm/subagent chips; rich metadata lives in the floating hover card
    expect(sidebar).not.toContain("data-session-goal={s.id}");
    expect(sidebar).not.toContain("data-session-swarm={s.id}");
    expect(sidebar).not.toContain("data-session-subagents={s.id}");
    expect(sidebar).not.toContain("min-w-[4rem]");
    expect(sidebar).toContain("rc-session-row-overlay");
    expect(sidebar).toContain("data-session-hover-card={s.id}");
    expect(sidebar).toContain("formatSessionUpdated");
    expect(sidebar).toContain("<Portal>");
    expect(sidebar).not.toMatch(/\bdata-usal\s*=/);
    // Desktop resizable sidebar width & handle
    expect(page).toContain("--rc-sidebar-w");
    expect(page).toContain("ic:sidebarWidth");
    expect(page).toContain("data-sidebar-resize-handle");
    expect(page).toContain("onDblClick={resetSidebarWidth}");
    expect(codeCss).toContain("--rc-sidebar-w: 268px;");
    expect(codeCss).toContain(".rc-sidebar-resize-handle");
    expect(codeCss).toContain(".rc-session-row-overlay");
    expect(goalBar).toContain("max-h-80");
    expect(goalBar).toContain("pb-3");
    expect(qModal).toContain("Clarifying your goal");
    expect(compaction).toContain("data-compaction-initial-goal");
    expect(goalPill).toContain("data-goal-event={props.event.kind}");
    expect(goalPill).toContain("data-goal-event-time");
    expect(page).toContain("maximum Judge round limit");
    expect(page).toContain("stopped as blocked");
  });

  test("GoalBar & GoalEventPill SSR: progress checkpoints <=3 vs >3 default state, Set 30m/1h, clarifying Pause, inline Clear deadline toggle, and timestamp", async () => {
    const icDir = path.join(ROOT, "web", "src", "indirect-code");
    const virtualEntryPath = path.join(icDir, "__ssr_goal_ui_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js", "solid-js/web"],
      plugins: [
        {
          name: "goal-ui-ssr-plugin",
          setup(build) {
            build.onResolve({ filter: /__ssr_goal_ui_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            build.onLoad({ filter: /__ssr_goal_ui_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { GoalCtx, HostCtx, SessionCtx } from "./ctx";
                import { GoalBar } from "./components/composer/GoalBar";
                import { GoalEventPill } from "./components/GoalEventPill";
                import { formatSessionUpdated, SessionRow } from "./components/SessionSidebar";
                export { formatSessionUpdated };

                export function renderGoalBarSsr(opts) {
                  const goal = opts.goal;
                  const goalCtx = {
                    visibleGoal: () => goal,
                    activeGoal: () => goal,
                    pendingOp: () => null,
                    remainingMs: () => goal?.deadlineAt ? Math.max(0, goal.deadlineAt - Date.now()) : 0,
                    nowMs: () => Date.now(),
                    drawerOpen: () => Boolean(opts.drawerOpen),
                    editing: () => Boolean(opts.editing),
                    mutationError: () => "",
                    setMutationError: () => {},
                    closeDetails: () => {},
                    toggleDetails: () => {},
                    openEdit: () => {},
                    closeEdit: () => {},
                    setGoal: async () => ({ ok: true }),
                    pauseGoal: async () => ({ ok: true }),
                    resumeGoal: async () => ({ ok: true }),
                    clearGoal: async () => ({ ok: true }),
                    extendGoal: async () => ({ ok: true }),
                    removeDeadline: async () => ({ ok: true }),
                    dismissCompleted: () => {},
                  };
                  const hostCtx = {
                    wsOpen: () => true,
                    activeHost: () => ({ id: "h1", status: "online" }),
                  };
                  const sessionCtx = {
                    draftMode: () => false,
                    isChildView: () => false,
                  };
                  return renderToString(() => (
                    <HostCtx.Provider value={hostCtx}>
                      <SessionCtx.Provider value={sessionCtx}>
                        <GoalCtx.Provider value={goalCtx}>
                          <GoalBar />
                        </GoalCtx.Provider>
                      </SessionCtx.Provider>
                    </HostCtx.Provider>
                  ));
                }

                export function renderGoalPillSsr(event, timestamp) {
                  return renderToString(() => <GoalEventPill event={event} timestamp={timestamp} />);
                }

                export function renderDeclutteredSessionRowSsr(session) {
                  const ctx = {
                    isMobile: () => false,
                    isOverlay: () => false,
                    activeSessionId: () => null,
                    selectedSessions: () => new Set(),
                    selectionMode: () => false,
                    renamingId: () => null,
                    renameText: () => "",
                    setRenameText: () => {},
                    setRenamingId: () => {},
                    submitRename: () => {},
                    toggleSessionSelect: () => {},
                    selectSession: () => {},
                    setHistoryView: () => {},
                    closeSidebarOnMobile: () => {},
                    togglePin: () => {},
                    deleteSession: () => {},
                    sessionStatus: () => "idle",
                    turnActivity: () => null,
                    cancelTurnForSession: () => {},
                    isSessionUnread: () => false,
                  };
                  return renderToString(() => SessionRow(ctx, session));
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
              if (args.path.endsWith("__ssr_goal_ui_entry__.tsx")) return undefined;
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
      throw new Error(`Failed to bundle GoalBar SSR: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const ssrMod = await import(
      `data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`
    );

    // 1. progressNotes.length === 3 -> starts open with aria-expanded="true", rotate-90, and rendered list!
    //    Also unbounded goal shows "Set 30m" / "Set 1h" (not "+30m" / "+1h").
    const htmlThree = ssrMod.renderGoalBarSsr({
      drawerOpen: true,
      goal: {
        id: "g_3",
        revision: 1,
        phase: "active",
        objective: "Unbounded task",
        progressNotes: ["Step 1", "Step 2", "Step 3"],
      },
    });
    expect(htmlThree).toContain('aria-expanded="true"');
    expect(htmlThree).toContain("rotate-90");
    expect(htmlThree).toContain("data-goal-progress-list");
    expect(htmlThree).toContain("Set 30m");
    expect(htmlThree).toContain("Set 1h");
    expect(htmlThree).not.toContain(">+30m<");

    // 2. progressNotes.length === 4 (or judgeHistory.length > 0 even with <=3 notes) -> starts collapsed with aria-expanded="false" and omits list!
    const htmlFour = ssrMod.renderGoalBarSsr({
      drawerOpen: true,
      goal: {
        id: "g_4",
        revision: 1,
        phase: "active",
        objective: "Bounded task",
        deadlineAt: Date.now() + 3600_000,
        totalDurationMs: 3600_000,
        progressNotes: ["Step 1", "Step 2", "Step 3", "Step 4"],
      },
    });
    expect(htmlFour).toContain('data-goal-progress-toggle');
    expect(htmlFour).not.toContain("data-goal-progress-list");
    expect(htmlFour).toContain("+30m");
    expect(htmlFour).toContain("+1h");

    const htmlWithJudge = ssrMod.renderGoalBarSsr({
      drawerOpen: true,
      goal: {
        id: "g_judge",
        revision: 2,
        phase: "active",
        objective: "Task with judge history",
        progressNotes: ["Step 1", "Step 2"],
        judgeHistory: [{ round: 1, at: Date.now(), verdict: "continue", reason: "Need tests" }],
      },
    });
    expect(htmlWithJudge).toContain("data-goal-progress-toggle");
    expect(htmlWithJudge).not.toContain("data-goal-progress-list");

    // 3. Clarifying phase renders Pause button cleanly
    const htmlClarifying = ssrMod.renderGoalBarSsr({
      goal: {
        id: "g_clarify",
        revision: 1,
        phase: "clarifying",
        objective: "Clarify scope",
      },
    });
    expect(htmlClarifying).toContain("data-goal-pause");
    expect(htmlClarifying).toContain("Clarifying");

    // 4. Inline edit on bounded goal exposes compact Clear deadline toggle
    const htmlEdit = ssrMod.renderGoalBarSsr({
      editing: true,
      goal: {
        id: "g_edit",
        revision: 1,
        phase: "active",
        objective: "Ship release",
        deadlineAt: Date.now() + 3600_000,
        totalDurationMs: 3600_000,
      },
    });
    expect(htmlEdit).toContain("data-goal-edit-clear-deadline");

    // 5. GoalEventPill renders subtle timestamp when provided
    const pillHtml = ssrMod.renderGoalPillSsr(
      {
        kind: "judge_continue",
        title: "Goal Judge · Round 1 — Continuing",
        round: 1,
        reason: "Add remaining test",
      },
      Date.UTC(2026, 11, 19, 10, 30, 0),
    );
    expect(pillHtml).toContain("data-goal-event-time");

    // 6. GoalBar mobile (<480px) hides "Active goal" text in favor of colored phase icon + tooltip, and shows compact countdown
    expect(htmlFour).toContain("data-goal-phase-icon");
    expect(htmlFour).toContain('data-rc-tip="Active goal"');
    expect(htmlFour).toContain("data-goal-phase-label");
    expect(htmlFour).toContain("hidden min-[480px]:inline");
    expect(htmlFour).toContain("min-[480px]:hidden");

    // 7. Decluttered SessionRow omits goal/swarm/subagent/pin chips on the row and uses zero-reflow overlay actions
    const rowHtml = ssrMod.renderDeclutteredSessionRowSsr({
      id: "s-clean",
      hostId: "h1",
      cwd: "/repo/app",
      title: "Long conversation title that should never be crowded by secondary badges",
      pinned: true,
      status: "idle",
      createdAt: 1000,
      updatedAt: Date.now() - 2 * 3600_000,
      goal: { id: "g1", revision: 1, phase: "active", objective: "Ship", deadlineAt: Date.now() + 3600_000 },
      swarmSummary: { active: true, working: 2, total: 3, needsYou: 0, stalled: false },
      subagentCount: { running: 2, total: 2, needsYou: 0 },
    });
    expect(rowHtml).toContain("Long conversation title that should never be crowded by secondary badges");
    expect(rowHtml).toContain("rc-session-row-overlay");
    expect(rowHtml).not.toContain("data-session-goal");
    expect(rowHtml).not.toContain("data-session-swarm");
    expect(rowHtml).not.toContain("data-session-subagents");

    // 8. formatSessionUpdated formats deterministic `Updated DD Mon, HH:MM` labels
    const sampleDate = new Date(2026, 11, 19, 14, 5, 0).getTime();
    expect(ssrMod.formatSessionUpdated(sampleDate)).toBe("Updated 19 Dec, 14:05");
    expect(ssrMod.formatSessionUpdated(0)).toBe("");
    expect(ssrMod.formatSessionUpdated(Number.NaN)).toBe("");
  });
});
