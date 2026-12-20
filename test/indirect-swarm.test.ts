import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { beforeAll, describe, expect, mock, test } from "bun:test";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type { DaemonCommand, DaemonMessage } from "../web/src/indirect-code/daemon-protocol";
import type {
  SwarmBoardMessage,
  SwarmMember,
  SwarmStateSnapshot,
} from "../web/src/indirect-code/types";

mock.module("virtual:icons", () => ({ registry: {} }));

const { DAEMON_BUILTIN_TOOLS, isDaemonBuiltinTool, toolCatOf } = await import(
  "../web/src/indirect-code/utils/tools"
);
const {
  SWARM_TOOL_NAMES,
  arrayShallowEqual,
  authorToneVar,
  buildGraphSnapshotAtSeq,
  buildSwarmMentionUniverse,
  classifyBoardMessage,
  deriveSwarmProgress,
  extractSwarmMentions,
  formatBoardTimestampFull,
  formatProgressTimestamp,
  hexAxialSpiral,
  isSwarmToolName,
  isValidSwarmMention,
  memberDeliveredDone,
  parseBoardMessageBody,
  parsePostMessageView,
  parseReadBoardView,
  parseSwarmHref,
  parseSwarmPlanView,
  parseSwarmToolView,
  parseSwarmWaitView,
  safeMarkdownUrl,
  swarmMemberStatusMeta,
  swarmMentionUniverseEqual,
  tasksDoneAtSeq,
} = await import("../web/src/indirect-code/utils/swarmTools");
const { SLASH_COMMANDS } = await import("../web/src/indirect-code/constants");
const { toolSummary } = await import("../web/src/indirect-code/transcript");
const { specialTitle } = await import("../web/src/indirect-code/utils/titles");
const { projectNavLayers } = await import("../web/src/indirect-code/hooks/useBackNavigation");

const ROOT = path.join(import.meta.dir, "..");

let clientMod: {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createMemo: typeof import("solid-js").createMemo;
  mapArray: typeof import("solid-js").mapArray;
  createSwarm: typeof import("../web/src/indirect-code/hooks/useSwarm").createSwarm;
  createBlobUrlCache: typeof import("../web/src/indirect-code/utils/blobUrlCache").createBlobUrlCache;
  normalizeSwarmSnapshot: typeof import("../web/src/indirect-code/hooks/useSwarm").normalizeSwarmSnapshot;
  swarmScreenshotCacheKey: typeof import("../web/src/indirect-code/hooks/useSwarm").swarmScreenshotCacheKey;
};
let membersSsrMod: {
  buildMemberHierarchy: typeof import("../web/src/indirect-code/components/swarm/SwarmMembersTab").buildMemberHierarchy;
  renderMembersTabSsr: (snap: SwarmStateSnapshot) => string;
};

beforeAll(async () => {
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const entryPath = path.join(ROOT, "web", "src", "indirect-code", "__client_swarm_entry__.ts");
  const res = await Bun.build({
    entrypoints: [entryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-client-swarm",
        setup(build) {
          build.onResolve({ filter: /__client_swarm_entry__\.ts$/ }, () => ({ path: entryPath }));
          build.onLoad({ filter: /__client_swarm_entry__\.ts$/ }, () => ({
            contents: `
              export { createRoot, createSignal, createMemo, mapArray } from "solid-js";
              export { createSwarm, normalizeSwarmSnapshot, swarmScreenshotCacheKey } from "./hooks/useSwarm";
              export { createBlobUrlCache } from "./utils/blobUrlCache";
            `,
            loader: "ts",
          }));
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
        },
      },
    ],
  });
  if (!res.success || res.outputs.length === 0) {
    throw new Error(`Failed to bundle client Solid swarm harness: ${JSON.stringify(res.logs)}`);
  }
  const js = await res.outputs[0]!.text();
  clientMod = await import(
    `data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`
  );

  // SSR bundle for SwarmMembersTab tiering & buildMemberHierarchy unit tests
  const membersEntryPath = path.join(ROOT, "web", "src", "indirect-code", "__ssr_swarm_members_entry__.tsx");
  const membersEntryCode = `
    import { renderToString } from "solid-js/web";
    import { SwarmCtx } from "./ctx";
    import { SwarmMembersTab, buildMemberHierarchy } from "./components/swarm/SwarmMembersTab";
    export { buildMemberHierarchy };
    export function renderMembersTabSsr(snap) {
      const mockSwarm = {
        activeSwarm: () => snap,
        modelSwitcherMember: () => null,
        setModelSwitcherMember: () => {},
        inspectMember: () => {},
        killMember: async () => true,
        switchModel: async () => true,
      };
      return renderToString(() => (
        <SwarmCtx.Provider value={mockSwarm}>
          <SwarmMembersTab />
        </SwarmCtx.Provider>
      ));
    }
  `;
  const membersBuild = await Bun.build({
    entrypoints: [membersEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-swarm-members",
        setup(build) {
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({ path: "virtual:icons", namespace: "virt" }));
          build.onLoad({ filter: /.*/, namespace: "virt" }, () => ({
            contents: "export const registry = {};",
            loader: "js",
          }));
          build.onResolve({ filter: /__ssr_swarm_members_entry__\.tsx$/ }, () => ({ path: membersEntryPath }));
          build.onLoad({ filter: /__ssr_swarm_members_entry__\.tsx$/ }, async () => {
            const out = await transformAsync(membersEntryCode, {
              filename: membersEntryPath,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? membersEntryCode, loader: "js" };
          });
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_swarm_members_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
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
  if (!membersBuild.success || membersBuild.outputs.length === 0) {
    throw new Error(`Failed to bundle SSR SwarmMembersTab harness: ${JSON.stringify(membersBuild.logs)}`);
  }
  const membersJs = await membersBuild.outputs[0]!.text();
  membersSsrMod = await import(
    `data:text/javascript;base64,${Buffer.from(membersJs, "utf8").toString("base64")}`
  );
});

function makeMember(over: Partial<SwarmMember> & { name: string }): SwarmMember {
  return {
    conversationId: `conv-${over.name}`,
    role: over.name === "coordinator" ? "coordinator" : over.name === "monitor" ? "monitor" : "worker",
    runState: "waiting",
    wakeMode: "mentions",
    waitSince: 1,
    lastReadSeq: 1,
    model: "claude-sonnet-4-6",
    workspaceMode: "inherit",
    killed: false,
    createdAt: 1_700_000_000_000,
    ...over,
  };
}

function makeSnapshot(over: Partial<SwarmStateSnapshot> = {}): SwarmStateSnapshot {
  const messages: SwarmBoardMessage[] = over.messages ?? [
    { seq: 1, agent: "coordinator", kind: "brief", text: "@api-author Build REST endpoints", time: "2026-12-17T09:00:00Z" },
    { seq: 2, agent: "coordinator", kind: "brief", text: "@ui-author Build dashboard UI", time: "2026-12-17T09:00:05Z" },
    { seq: 3, agent: "coordinator", kind: "brief", text: "@verifier Verify endpoints and UI", time: "2026-12-17T09:00:10Z" },
    { seq: 4, agent: "api-author", kind: "post", text: "@verifier Endpoints ready for review", time: "2026-12-17T09:02:00Z" },
    { seq: 5, agent: "verifier", kind: "post", text: "@coordinator [done] Verified API suite (12 tests green)", time: "2026-12-17T09:03:00Z" },
  ];
  return {
    swarmId: "sw-1",
    coordinatorSessionId: "sess-coord",
    title: "Ship Swarm Dashboard",
    phase: "open",
    headSeq: messages[messages.length - 1]?.seq ?? 0,
    tailFromSeq: messages[0]?.seq ?? 1,
    totalMessages: messages.length,
    members: over.members ?? [
      makeMember({ name: "coordinator", role: "coordinator", runState: "waiting", lastReadSeq: 5 }),
      makeMember({ name: "api-author", runState: "killed", killed: true, workspaceMode: "share", lastReadSeq: 5, lastPostSeq: 4 }),
      makeMember({ name: "ui-author", runState: "working", workspaceMode: "share", activeBgCount: 1, activeBgLabel: "bun test", lastReadSeq: 5 }),
      makeMember({ name: "verifier", runState: "killed", killed: true, workspaceMode: "inherit", lastReadSeq: 5, lastPostSeq: 5 }),
    ],
    messages,
    plan: over.plan ?? {
      goal: { title: "Ship Swarm Dashboard", line: "API + SolidJS UI + verification" },
      tasks: {
        "api-author": "Implement Swarm WS protocol",
        "ui-author": "Implement 4-tab Swarm panel",
        verifier: "Run full integration & Playwright checks",
      },
      threads: [
        { id: "th-api", title: "Backend API", goal: "Wire handlers", tasks: ["api-author"] },
        { id: "th-ui", title: "Frontend UI", goal: "4-tab panel", tasks: ["ui-author"] },
        { id: "th-qa", title: "Verification", goal: "Regression checks", tasks: ["verifier"] },
      ],
    },
    screenshots: over.screenshots,
    stallBanner: over.stallBanner ?? null,
    replyAsk: over.replyAsk,
    createdAt: 1_700_000_000_000,
    updatedAt: 1_700_000_050_000,
    ...over,
  };
}

describe("Swarm tool registration, parsers & TarnavMarkdown swarm: links", () => {
  test("all 5 Swarm tools are registered builtins in toolCatOf -> other", () => {
    for (const name of SWARM_TOOL_NAMES) {
      expect(DAEMON_BUILTIN_TOOLS).toContain(name);
      expect(isDaemonBuiltinTool(name)).toBe(true);
      expect(isSwarmToolName(name)).toBe(true);
      expect(toolCatOf(name)).toBe("other");
    }
    expect(isSwarmToolName("bash")).toBe(false);
  });

  test("toolSummary and specialTitle produce concise Swarm labels", () => {
    expect(
      toolSummary({
        call: { type: "tool_call", toolName: "swarm", toolArgs: JSON.stringify({ action: "add", name: "ui-author" }) },
        result: { type: "tool_result", toolResult: "Added ui-author" },
      }),
    ).toMatchObject({ icon: "iconoven:network", verb: "Spawned", target: "ui-author" });

    expect(
      toolSummary({
        call: { type: "tool_call", toolName: "post_message", toolArgs: JSON.stringify({ text: "@verifier Ready" }) },
        result: { type: "tool_result", toolResult: "Posted #14", toolDetails: { seq: 14 } },
      }),
    ).toMatchObject({ icon: "iconoven:at-sign", verb: "Posted", stat: "#14" });

    expect(
      toolSummary({
        call: { type: "tool_call", toolName: "swarm_wait", toolArgs: JSON.stringify({ since: 14, mentions_only: true }) },
      }),
    ).toMatchObject({ icon: "iconoven:moon", verb: "Waiting on board", target: "after #14", stat: "mentions" });

    const titleA = specialTitle([
      { call: { type: "tool_call", toolName: "swarm" } },
      { call: { type: "tool_call", toolName: "post_message" } },
      { call: { type: "tool_call", toolName: "read_board" } },
    ]);
    expect(titleA).toBe("Coordinated swarm · Posted 1 board update · Read board");

    const titleB = specialTitle([
      { call: { type: "tool_call", toolName: "swarm_plan" } },
      { call: { type: "tool_call", toolName: "swarm_wait" } },
    ]);
    expect(titleB).toBe("Updated swarm plan · Waited on board");
    expect(titleA).not.toContain("call");
    expect(titleB).not.toContain("call");
  });

  test("specialTitle caps collapsed turn activity summary to top 3 highest-count buckets while preserving <=3 canonical order", () => {
    const mk = (toolName: string, n = 1) =>
      Array.from({ length: n }, () => ({ call: { type: "tool_call" as const, toolName } }));

    // 7 distinct activity buckets: must select ONLY top 3 highest-count buckets ordered descending
    const busyTurn = [
      ...mk("read", 26),
      ...mk("bash", 148),
      ...mk("edit", 5),
      ...mk("swarm", 1),
      ...mk("post_message", 1),
      ...mk("read_board", 11),
      ...mk("swarm_wait", 1),
    ];
    expect(specialTitle(busyTurn)).toBe("Ran 148 commands · Explored 26 files · Read board (11)");

    // <= 3 buckets preserves existing canonical order even when a later bucket has a larger count
    expect(specialTitle([...mk("read", 1), ...mk("bash", 12), ...mk("edit", 3)])).toBe(
      "Explored 1 file · Ran 12 commands · Made 3 edits",
    );

    // Tie-breaking on equal counts uses canonical order
    const tiedFive = [
      ...mk("swarm", 1),
      ...mk("post_message", 1),
      ...mk("read_board", 1),
      ...mk("swarm_plan", 1),
      ...mk("swarm_wait", 1),
    ];
    expect(specialTitle(tiedFive)).toBe("Coordinated swarm · Posted 1 board update · Read board");

    // Non-numbered labels carry their real call counts so high-frequency waits beat smaller buckets
    const waitHeavyTurn = [
      ...mk("read", 2),
      ...mk("edit", 4),
      ...mk("read_board", 3),
      ...mk("swarm_wait", 9),
      ...mk("todo", 6),
    ];
    expect(specialTitle(waitHeavyTurn)).toBe("Waited on board · Updated task plan · Made 4 edits");
  });

  test("tool card parsers extract structured Swarm args and details", () => {
    const swView = parseSwarmToolView(
      { action: "add", name: "qa", n: 2, workspace: "share", model: "anthropic/claude-opus-4-6", fork: "coordinator", brief: "Verify UI" },
      "Spawned qa-1, qa-2",
      undefined,
      false,
    );
    expect(swView.names).toEqual(["qa-1", "qa-2"]);
    expect(swView.workspace).toBe("share");
    expect(swView.fork).toBe("coordinator");

    const postView = parsePostMessageView(
      { text: "@coordinator [done] All checks green #12", channel: "qa" },
      "Posted #19",
      undefined,
      false,
    );
    expect(postView.seq).toBe(19);
    expect(postView.kind).toBe("done");
    expect(postView.mentions).toEqual(["@coordinator"]);
    expect(postView.channel).toBe("qa");

    const readView = parseReadBoardView(
      { since: 10 },
      JSON.stringify({ head: 14, messages: [{ seq: 11, agent: "qa", text: "ok" }] }),
      undefined,
      false,
    );
    expect(readView.mode).toBe("since");
    expect(readView.rows).toHaveLength(1);
    expect(readView.head).toBe(14);

    const waitView = parseSwarmWaitView({ since: 14, mentions_only: false }, "", undefined, false);
    expect(waitView).toMatchObject({ since: 14, mentionsOnly: false });

    const planView = parseSwarmPlanView(
      { goal: { title: "Release v2", line: "Ship cleanly" }, threads: [{ id: "t1", title: "Core", tasks: ["w1"] }] },
      "",
      undefined,
      false,
    );
    expect(planView.goalTitle).toBe("Release v2");
    expect(planView.threadTitles).toEqual(["Core"]);
  });

  test("TarnavMarkdown safeUrl whitelists non-image swarm:board links and rejects unsafe or image swarm: URLs", () => {
    expect(parseSwarmHref("swarm:board")).toEqual({ kind: "board" });
    expect(parseSwarmHref("swarm:board/42")).toEqual({ kind: "board", seq: 42 });
    expect(parseSwarmHref("swarm:board/0")).toBeNull();
    expect(parseSwarmHref("swarm:board/-5")).toBeNull();
    expect(parseSwarmHref("swarm:other/1")).toBeNull();

    expect(safeMarkdownUrl("swarm:board", false)).toBe("swarm:board");
    expect(safeMarkdownUrl("swarm:board/42", false)).toBe("swarm:board/42");
    expect(safeMarkdownUrl("swarm:board", true)).toBeNull();
    expect(safeMarkdownUrl("swarm:board/42", true)).toBeNull();
    expect(safeMarkdownUrl("swarm:javascript:alert(1)", false)).toBeNull();
    expect(safeMarkdownUrl("javascript:alert(1)", false)).toBeNull();
    expect(safeMarkdownUrl("https://example.com", false)).toBe("https://example.com");
    const tarnavSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/TarnavMarkdown.tsx"), "utf8");
    expect(tarnavSrc).toContain("safeMarkdownUrl(value, image)");
    expect(tarnavSrc).toContain('el.setAttribute("data-swarm-link", value.trim())');
  });

  test("mention parser, message classification, and deterministic author tones", () => {
    expect(extractSwarmMentions("@qa-1 @all @#design contact user@qa.com @verifier")).toEqual([
      "@qa-1",
      "@all",
      "@#design",
      "@verifier",
    ]);
    expect(classifyBoardMessage({ seq: 1, agent: "c", kind: "brief", text: "hi", time: "" })).toBe("brief");
    expect(classifyBoardMessage({ seq: 2, agent: "w", text: "@coordinator [done] finished", time: "" })).toBe("done");
    expect(classifyBoardMessage({ seq: 3, agent: "monitor", text: "@coordinator [stall] stuck at #2", time: "" })).toBe("stall");
    expect(classifyBoardMessage({ seq: 4, agent: "c", kind: "control", text: "", time: "" })).toBe("control");
    expect(authorToneVar("coordinator")).toBe("--accent");
    expect(authorToneVar("ui-author")).toBe(authorToneVar("ui-author"));

    const parsedDone = parseBoardMessageBody(
      "@ui-author [done] Verified tokens. Screenshot: C:/work/shots/board.png | Filtered board stream",
      "done",
    );
    expect(parsedDone.text).toBe("@ui-author Verified tokens.");
    expect(parsedDone.screenshots).toEqual([
      { path: "C:/work/shots/board.png", caption: "Filtered board stream" },
    ]);

    const parsedStall = parseBoardMessageBody(
      "@coordinator [stall] api-author hit 429 on #5; switch model.",
      "stall",
    );
    expect(parsedStall.text).toBe("@coordinator api-author hit 429 on #5; switch model.");
    expect(parsedStall.screenshots).toEqual([]);
  });

  test("real-roster SwarmMentionUniverse rejects bogus @tokens and /-prefixed scoped paths while keeping active, killed, shard, and channel mentions", () => {
    const snap = makeSnapshot({
      members: [
        makeMember({ name: "coordinator", role: "coordinator", runState: "waiting" }),
        makeMember({ name: "api-author", runState: "killed", killed: true }),
        makeMember({ name: "ui-author", runState: "working" }),
        makeMember({ name: "qa-1", runState: "waiting" }),
        makeMember({ name: "qa-2", runState: "waiting" }),
        makeMember({ name: "monitor", role: "monitor", runState: "waiting" }),
      ],
      messages: [
        { seq: 1, agent: "coordinator", kind: "brief", text: "@qa Check build", time: "2026-12-17T09:00:00Z" },
        { seq: 2, agent: "legacy-worker", kind: "post", text: "Earlier note", time: "2026-12-17T09:01:00Z" },
      ],
      channels: [
        { name: "main", createdBy: "coordinator", createdSeq: 0, members: ["coordinator"] },
        { name: "design", topic: "Tokens", createdBy: "coordinator", createdSeq: 1, members: ["ui-author"] },
        { name: "old-ops", createdBy: "coordinator", createdSeq: 1, archivedSeq: 2, members: ["coordinator"] },
      ],
    });

    const universe = buildSwarmMentionUniverse(snap);
    expect(universe.members.has("coordinator")).toBe(true);
    expect(universe.members.has("api-author")).toBe(true);
    expect(universe.members.has("ui-author")).toBe(true);
    expect(universe.members.has("qa-1")).toBe(true);
    expect(universe.members.has("qa-2")).toBe(true);
    expect(universe.members.has("monitor")).toBe(true);
    expect(universe.members.has("legacy-worker")).toBe(true);
    expect(universe.groupPrefixes.has("qa")).toBe(true);
    expect(universe.groupPrefixes.has("ui")).toBe(false);
    expect(universe.channels.has("design")).toBe(true);
    expect(universe.channels.has("old-ops")).toBe(true);
    expect(universe.channels.has("main")).toBe(false);

    // Null/empty snapshots always include coordinator and allow @all
    const emptyUniverse = buildSwarmMentionUniverse(null);
    expect(isValidSwarmMention("@coordinator", emptyUniverse)).toBe(true);
    expect(isValidSwarmMention("@all", emptyUniverse)).toBe(true);
    expect(isValidSwarmMention("@shared", emptyUniverse)).toBe(false);

    // Real roster + retired + shard prefix + @all + real channels (active & archived)
    for (const valid of [
      "@coordinator",
      "@COORDINATOR",
      "@all",
      "@ALL",
      "@ui-author",
      "@api-author",
      "@qa-1",
      "@qa",
      "@monitor",
      "@legacy-worker",
      "@#design",
      "@#old-ops",
    ]) {
      expect(isValidSwarmMention(valid, universe)).toBe(true);
    }

    // Bogus CSS/TS/package/nonexistent tokens MUST be rejected
    for (const invalid of [
      "@shared",
      "@theme",
      "@types",
      "@media",
      "@layer",
      "@tailwindcss",
      "@shared/types",
      "@types/node",
      "@vitejs/plugin-react",
      "@ui-author/subpath",
      "@#main",
      "@#nonexistent",
      "ui-author",
      "",
    ]) {
      expect(isValidSwarmMention(invalid, universe)).toBe(false);
    }

    // Path-suffix guard applies even WITHOUT a universe (never backtracks @qa-1/foo -> @qa!)
    expect(
      extractSwarmMentions(
        "Import @shared/types, @types/node, @vitejs/plugin-react, @qa-1/path and notify @ui-author.",
      ),
    ).toEqual(["@ui-author"]);

    // With universe: ONLY real mentions survive
    const prose =
      "Check @shared @theme @types @media @layer @tailwindcss @shared/utils @types/node @ui-author/branch @#main @#ghost — cc @coordinator @ui-author @api-author @qa @monitor @all @#design @#old-ops";
    expect(extractSwarmMentions(prose, universe)).toEqual([
      "@coordinator",
      "@ui-author",
      "@api-author",
      "@qa",
      "@monitor",
      "@all",
      "@#design",
      "@#old-ops",
    ]);

    // parsePostMessageView filters bogus mentions when universe is passed
    const filteredPost = parsePostMessageView(
      { text: "Updated @theme and @shared/types; @ui-author and @qa please verify @#design" },
      "Posted #9",
      undefined,
      false,
      universe,
    );
    expect(filteredPost.mentions).toEqual(["@ui-author", "@qa", "@#design"]);

    // deriveSwarmProgress resolves shard prefix @qa -> qa-1 and qa-2 latestSeq while ignoring bogus @tokens
    const shardSnap = makeSnapshot({
      members: [
        makeMember({ name: "coordinator", role: "coordinator" }),
        makeMember({ name: "qa-1", runState: "waiting" }),
        makeMember({ name: "qa-2", runState: "waiting" }),
      ],
      messages: [
        { seq: 1, agent: "coordinator", kind: "brief", text: "@qa Run smoke checks on @theme @shared/types", time: "2026-12-17T09:00:00Z" },
      ],
      plan: {
        goal: { title: "Shard QA" },
        threads: [{ id: "th-qa", title: "QA", tasks: ["qa-1", "qa-2"] }],
      },
    });
    const shardProgress = deriveSwarmProgress(shardSnap);
    expect(shardProgress.workerOutcomes.get("qa-1")?.latestSeq).toBe(1);
    expect(shardProgress.workerOutcomes.get("qa-2")?.latestSeq).toBe(1);
    expect(shardProgress.workerOutcomes.has("theme")).toBe(false);
    expect(shardProgress.workerOutcomes.has("shared")).toBe(false);

    // Structural helpers for keyed Solid memos & exact tooltip timestamp formatting
    expect(arrayShallowEqual(["a", "b"], ["a", "b"])).toBe(true);
    expect(arrayShallowEqual(["a", "b"], ["a", "c"])).toBe(false);
    expect(arrayShallowEqual(["a"], ["a", "b"])).toBe(false);
    expect(swarmMentionUniverseEqual(universe, buildSwarmMentionUniverse(snap))).toBe(true);
    expect(swarmMentionUniverseEqual(universe, emptyUniverse)).toBe(false);
    expect(formatBoardTimestampFull("2026-12-17T09:03:45Z")).toMatch(/2026/);
    expect(formatBoardTimestampFull("invalid")).toBe("invalid");
    expect(formatBoardTimestampFull("")).toBe("");
  });
});

describe("stopped vs done classification & active background task immunity", () => {
  test("explicitly distinguishes killed-without-delivery stopped workers from done workers", () => {
    const snap = makeSnapshot();
    const prog = deriveSwarmProgress(snap);
    // verifier posted [done] then was killed -> DONE
    expect(prog.workerOutcomes.get("verifier")?.outcome).toBe("done");
    // api-author was killed WITHOUT posting [done] -> STOPPED (not done!)
    expect(prog.workerOutcomes.get("api-author")?.outcome).toBe("stopped");
    // ui-author is working with activeBgCount=1 -> ACTIVE
    expect(prog.workerOutcomes.get("ui-author")?.outcome).toBe("active");

    expect(prog.doneCount).toBe(1);
    expect(prog.stoppedCount).toBe(1);
    expect(prog.activeCount).toBe(1);
    expect(prog.totalCount).toBe(3);
    expect(prog.percent).toBe(33);
    expect(memberDeliveredDone("verifier", snap.messages)).toBe(true);
    expect(memberDeliveredDone("api-author", snap.messages)).toBe(false);
  });

  test("workers with activeBgCount > 0 display as Working even when runState is waiting", () => {
    const meta = swarmMemberStatusMeta({ runState: "waiting", killed: false, activeBgCount: 2 });
    expect(meta.effectiveState).toBe("working");
    expect(meta.label).toBe("Working");
    expect(meta.bgActive).toBe(true);
  });
});

describe("Deterministic Hive & Mentions graph replay computation", () => {
  test("hexAxialSpiral generates unique coordinates with (0,0) center", () => {
    const seen = new Set<string>();
    expect(hexAxialSpiral(0)).toEqual({ q: 0, r: 0 });
    for (let i = 0; i < 19; i++) {
      const c = hexAxialSpiral(i);
      const k = `${c.q},${c.r}`;
      expect(seen.has(k)).toBe(false);
      seen.add(k);
    }
  });

  test("scrubbing timeline reconstructs Hive cells & Mentions edges deterministically and ignores control rows", () => {
    const snap = makeSnapshot({
      messages: [
        { seq: 1, agent: "coordinator", kind: "brief", text: "@api-author Start API", time: "2026-12-17T09:00:00Z" },
        { seq: 2, agent: "coordinator", kind: "control", text: "", channel: "ops", control: { op: "create", channel: "ops" }, time: "2026-12-17T09:00:02Z" },
        { seq: 3, agent: "coordinator", kind: "brief", text: "@verifier Prepare QA", time: "2026-12-17T09:00:04Z" },
        { seq: 4, agent: "api-author", kind: "post", text: "@verifier Ready for QA", time: "2026-12-17T09:01:00Z" },
        { seq: 5, agent: "verifier", kind: "post", text: "@coordinator [done] Verified", time: "2026-12-17T09:02:00Z" },
      ],
    });

    const atSeq1 = buildGraphSnapshotAtSeq(snap, 1);
    expect(atSeq1.isLive).toBe(false);
    expect(atSeq1.latestMessage?.seq).toBe(1);
    expect(atSeq1.mentionEdges).toHaveLength(1);
    expect(atSeq1.mentionEdges[0]).toMatchObject({ from: "coordinator", to: "api-author", weight: 1, isLatest: true });
    expect(atSeq1.hiveCells[0]?.isCoordinator).toBe(true);
    expect(atSeq1.hiveCells[0]?.doneCount).toBe(0);

    // Seq 2 is a control row: graph ignores it cleanly
    const atSeq2 = buildGraphSnapshotAtSeq(snap, 2);
    expect(atSeq2.mentionEdges).toHaveLength(1);
    expect(atSeq2.latestMessage?.seq).toBe(1);

    // At Seq 4: api-author mentioned verifier (wait arrow from Backend API -> Verification!)
    const atSeq4 = buildGraphSnapshotAtSeq(snap, 4);
    expect(atSeq4.mentionEdges.some((e) => e.from === "api-author" && e.to === "verifier" && e.isLatest)).toBe(true);
    expect(atSeq4.hiveWaitArrows.some((a) => a.fromCellId === "th-api" && a.toCellId === "th-qa")).toBe(true);
    // Coordinator replay status is Waiting/Working — never "review"
    expect(atSeq4.mentionNodes.find((n) => n.name === "coordinator")?.status).toBe("waiting");

    // At Seq 5 (live): verifier answered with [done], wait arrow clears, verifier cell is done, replay preview strips [done]
    const atSeq5 = buildGraphSnapshotAtSeq(snap, 5);
    expect(atSeq5.isLive).toBe(true);
    expect(atSeq5.hiveWaitArrows.some((a) => a.fromCellId === "th-api" && a.toCellId === "th-qa")).toBe(false);
    expect(atSeq5.hiveCells.find((c) => c.id === "th-qa")?.status).toBe("done");
    expect(atSeq5.latestMessage?.preview).not.toContain("[done]");
  });
});

describe("useSwarm hook: hydration, dedup, gap recovery, pagination, jumpToSeq, screenshots & actions", () => {
  test("handles full wire lifecycle cleanly", async () => {
    const sent: DaemonCommand[] = [];
    const toasts: Array<{ msg: string; kind?: string }> = [];
    const revoked: string[] = [];
    let urlSeq = 0;

    let dispose!: () => void;
    const harness = clientMod.createRoot((d) => {
      dispose = d;
      const [sid, setSid] = clientMod.createSignal("sess-coord");
      const blobCache = clientMod.createBlobUrlCache({
        createObjectURL: () => `blob:mock-${++urlSeq}`,
        revokeObjectURL: (u) => revoked.push(u),
      });
      const inspected: string[] = [];
      const swarm = clientMod.createSwarm({
        send: (cmd) => sent.push(cmd),
        isOpen: () => true,
        getSessionId: sid,
        toast: (msg, kind) => toasts.push({ msg, kind }),
        onInspectMemberSession: (convId) => inspected.push(convId),
        onCloseMemberSession: () => inspected.push("CLOSED"),
        blobCache,
      });
      return { swarm, setSid, blobCache, inspected };
    });

    try {
      const { swarm, blobCache, inspected } = harness;

      // 1. Hydration via get_swarm (tail 200)
      swarm.fetchSwarm("sess-coord");
      expect(sent.at(-1)).toMatchObject({ type: "get_swarm", sessionId: "sess-coord", tail: 200 });

      swarm.handleMessage({
        type: "swarm_state",
        sessionId: "sess-coord",
        swarm: makeSnapshot({
          headSeq: 205,
          tailFromSeq: 201,
          totalMessages: 205,
          messages: [
            { seq: 201, agent: "coordinator", kind: "brief", text: "@ui-author polish", time: "2026-12-17T09:10:00Z" },
            { seq: 205, agent: "ui-author", kind: "post", text: "In progress", time: "2026-12-17T09:11:00Z" },
          ],
          screenshots: [
            { id: "sh-1", seq: 205, agent: "ui-author", path: "C:/work/shot1.png", caption: "Dark overview", time: "2026-12-17T09:11:00Z" },
          ],
        }),
      } as DaemonMessage);

      expect(swarm.activeSwarm()?.headSeq).toBe(205);
      expect(swarm.activeSwarm()?.tailFromSeq).toBe(201);
      expect(swarm.unreadCount()).toBe(0);

      // 2. Monotonic dedup + gap recovery when seq jumps 205 -> 208
      swarm.handleMessage({
        type: "swarm_board_message",
        sessionId: "sess-coord",
        swarmId: "sw-1",
        headSeq: 208,
        message: { seq: 208, agent: "ui-author", kind: "post", text: "@verifier Ready", time: "2026-12-17T09:12:00Z" },
        screenshots: [
          { id: "sh-2", seq: 208, agent: "ui-author", path: "C:/work/shot2.png", caption: "Light overview", time: "2026-12-17T09:12:00Z" },
        ],
      } as DaemonMessage);

      expect(swarm.activeSwarm()?.headSeq).toBe(208);
      expect(swarm.activeSwarm()?.screenshots).toHaveLength(2);
      expect(swarm.unreadCount()).toBe(3);

      // Verify automatic gap recovery sent get_swarm_board { since: 205 }
      const gapCmd = sent.find((c) => c.type === "get_swarm_board" && c.since === 205);
      expect(gapCmd).toBeDefined();

      // Reply to gap recovery with missing #206, #207 + duplicate #208
      swarm.handleMessage({
        type: "swarm_board_page",
        requestId: gapCmd?.requestId,
        sessionId: "sess-coord",
        swarmId: "sw-1",
        hasMore: true,
        earliestSeq: 201,
        headSeq: 208,
        messages: [
          { seq: 206, agent: "ui-author", kind: "post", text: "Step A", time: "2026-12-17T09:11:20Z" },
          { seq: 207, agent: "ui-author", kind: "post", text: "Step B", time: "2026-12-17T09:11:40Z" },
          { seq: 208, agent: "ui-author", kind: "post", text: "@verifier Ready", time: "2026-12-17T09:12:00Z" },
        ],
      } as DaemonMessage);

      expect(swarm.activeSwarm()?.messages.map((m) => m.seq)).toEqual([201, 205, 206, 207, 208]);

      // 3. Load earlier page (beforeSeq: 201, limit: 200)
      const pagePromise = swarm.loadEarlierMessages(200);
      const earlierCmd = sent.find((c) => c.type === "get_swarm_board" && c.beforeSeq === 201);
      expect(earlierCmd).toBeDefined();
      swarm.handleMessage({
        type: "swarm_board_page",
        requestId: earlierCmd?.requestId,
        sessionId: "sess-coord",
        swarmId: "sw-1",
        hasMore: false,
        earliestSeq: 1,
        headSeq: 208,
        messages: [
          { seq: 1, agent: "coordinator", kind: "brief", text: "Kickoff", time: "2026-12-17T09:00:00Z" },
        ],
      } as DaemonMessage);
      expect(await pagePromise).toBe(true);
      expect(swarm.activeSwarm()?.tailFromSeq).toBe(1);
      expect(swarm.activeSwarm()?.messages[0]?.seq).toBe(1);

      // 4. jumpToSeq for unloaded seq triggers fromSeq fetch
      const jumpPromise = swarm.jumpToSeq(50);
      const jumpCmd = sent.find((c) => c.type === "get_swarm_board" && c.fromSeq === 30);
      expect(jumpCmd).toBeDefined();
      swarm.handleMessage({
        type: "swarm_board_page",
        requestId: jumpCmd?.requestId,
        sessionId: "sess-coord",
        swarmId: "sw-1",
        hasMore: true,
        earliestSeq: 1,
        headSeq: 208,
        messages: [
          { seq: 50, agent: "api-author", kind: "post", text: "Midpoint update", time: "2026-12-17T09:05:00Z" },
        ],
      } as DaemonMessage);
      expect(await jumpPromise).toBe(true);
      expect(swarm.highlightedSeq()).toBe(50);

      // 5. Incremental roster, plan, and stall updates
      swarm.handleMessage({
        type: "swarm_roster_update",
        sessionId: "sess-coord",
        swarmId: "sw-1",
        title: "Ship Swarm Dashboard v2",
        phase: "open",
        replyAsk: "Should we keep the light mode border subtle?",
        members: [
          makeMember({ name: "coordinator", role: "coordinator", runState: "waiting" }),
          makeMember({ name: "ui-author", runState: "working", lastErrorKind: "quota", lastError: "429 quota" }),
        ],
      } as DaemonMessage);
      expect(swarm.activeSwarm()?.title).toBe("Ship Swarm Dashboard v2");
      expect(swarm.activeSwarm()?.replyAsk).toContain("light mode");

      swarm.handleMessage({
        type: "swarm_stall",
        sessionId: "sess-coord",
        swarmId: "sw-1",
        stallBanner: { seq: 208, agent: "monitor", target: "coordinator", text: "[stall] Waiting on @ui-author", time: "2026-12-17T09:15:00Z" },
      } as DaemonMessage);
      expect(swarm.isStalled()).toBe(true);

      // 6. Lazy screenshot fetching cached in blobCache + evicted on purgeSession
      expect(swarm.ensureScreenshot("C:/work/shot1.png")).toBeUndefined();
      const shotCmd = sent.find((c) => c.type === "get_swarm_screenshot" && c.path === "C:/work/shot1.png");
      expect(shotCmd).toBeDefined();
      swarm.handleMessage({
        type: "swarm_screenshot_data",
        requestId: shotCmd?.requestId,
        sessionId: "sess-coord",
        swarmId: "sw-1",
        path: "C:/work/shot1.png",
        ok: true,
        mediaType: "image/png",
        data: "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=",
      } as DaemonMessage);
      const blobUrl = swarm.screenshotUrl("C:/work/shot1.png");
      expect(blobUrl).toBe("blob:mock-1");
      expect(blobCache.peek(clientMod.swarmScreenshotCacheKey("sess-coord", "C:/work/shot1.png"))).toBe("blob:mock-1");

      // 7. Inner member drilldown & Lightbox state
      swarm.openPane("members");
      swarm.inspectMember("ui-author");
      expect(swarm.inspectedMemberName()).toBe("ui-author");
      expect(inspected).toEqual(["conv-ui-author"]);
      swarm.closeMemberInspector();
      expect(swarm.inspectedMemberName()).toBeNull();
      expect(swarm.activeTab()).toBe("members");
      expect(inspected).toEqual(["conv-ui-author", "CLOSED"]);

      swarm.openLightbox(1);
      expect(swarm.lightboxIndex()).toBe(1);
      swarm.closeLightbox();
      expect(swarm.lightboxIndex()).toBeNull();

      // 8. Swarm actions & action result resolution
      const killP = swarm.killMember("ui-author");
      const killCmd = sent.find((c) => c.type === "swarm_kill_member" && c.name === "ui-author");
      expect(killCmd).toBeDefined();
      swarm.handleMessage({ type: "swarm_action_result", requestId: killCmd?.requestId, ok: true } as DaemonMessage);
      expect(await killP).toBe(true);

      const switchP = swarm.switchModel("ui-author", "gpt-5.4");
      const switchCmd = sent.find((c) => c.type === "swarm_switch_model" && c.model === "gpt-5.4");
      expect(switchCmd).toBeDefined();
      swarm.handleMessage({ type: "swarm_action_result", requestId: switchCmd?.requestId, ok: false, error: "Worker is busy" } as DaemonMessage);
      expect(await switchP).toBe(false);
      expect(toasts.at(-1)).toEqual({ msg: "Worker is busy", kind: "err" });

      const steerP = swarm.steerMember("ui-author", "Check 390px overflow");
      const steerCmd = sent.find((c) => c.type === "swarm_steer_member" && c.message === "Check 390px overflow");
      expect(steerCmd).toBeDefined();
      swarm.handleMessage({ type: "swarm_action_result", requestId: steerCmd?.requestId, ok: true } as DaemonMessage);
      expect(await steerP).toBe(true);

      const nudgeP = swarm.nudgeCoordinator("Unblock stall #208");
      const nudgeCmd = sent.find((c) => c.type === "swarm_nudge_coordinator" && c.text === "Unblock stall #208");
      expect(nudgeCmd).toBeDefined();
      swarm.handleMessage({ type: "swarm_action_result", requestId: nudgeCmd?.requestId, ok: true } as DaemonMessage);
      expect(await nudgeP).toBe(true);

      // 9. Session purge auto-evicts Swarm state AND screenshot blob URLs
      swarm.purgeSession("sess-coord");
      expect(swarm.activeSwarm()).toBeNull();
      expect(swarm.paneOpen()).toBe(false);
      expect(revoked).toContain("blob:mock-1");
    } finally {
      dispose();
    }
  });
});

describe("useBackNavigation Swarm layer stack (child-session -> swarm-pane -> swarm-inspector -> swarm-lightbox)", () => {
  test("projects Swarm layers in exact unwind order on parent and full-screen worker views", () => {
    const popped: string[] = [];
    const baseState = {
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
      childSessionOpen: false,
      swarmPaneOpen: true,
      swarmInspectorOpen: true,
      swarmLightboxOpen: true,
      fullscreenWidget: false,
      showConfigModal: false,
      showNewProjectModal: false,
      folderNavDepth: 0,
      showPairModal: false,
      hasPreviewFile: false,
      hasChoiceModal: false,
      hasConfirmModal: false,
      modeMenuOpen: false,
      accessMenuOpen: false,
      hostMenuOpen: false,
      newProjectMenuOpen: false,
      addContextOpen: false,
      isMobile: false,
      addContextSubView: "main" as const,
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
    const actions = {
      clearPairingData: noop,
      openSidebar: noop,
      closeSidebar: noop,
      closeHistoryView: noop,
      openHistoryView: noop,
      exitSelectionMode: noop,
      cancelRename: noop,
      cancelEditMsg: noop,
      cancelEditQueue: noop,
      returnToParentSession: () => popped.push("child-session"),
      closeSwarmPane: () => popped.push("swarm-pane"),
      closeSwarmInspector: () => popped.push("swarm-inspector"),
      closeSwarmLightbox: () => popped.push("swarm-lightbox"),
      closeFullscreenWidget: noop,
      closeSettingsModal: () => true,
      openSettingsModal: () => true,
      closeNewProjectModal: noop,
      stepBackNewProjectFolder: noop,
      closePairModal: noop,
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

    // Parent view: swarm-pane -> swarm-inspector -> swarm-lightbox
    const layers = projectNavLayers(baseState, actions);
    expect(layers.map((l) => l.key)).toEqual([
      "swarm-pane",
      "swarm-inspector",
      "swarm-lightbox",
    ]);

    layers[2]!.pop();
    layers[1]!.pop();
    layers[0]!.pop();
    expect(popped).toEqual(["swarm-lightbox", "swarm-inspector", "swarm-pane"]);

    // Full-screen worker view with SwarmPane open: overlays unwind BEFORE returning to parent!
    popped.length = 0;
    const workerLayers = projectNavLayers({ ...baseState, childSessionOpen: true }, actions);
    expect(workerLayers.map((l) => l.key)).toEqual([
      "child-session",
      "swarm-pane",
      "swarm-inspector",
      "swarm-lightbox",
    ]);
    for (let i = workerLayers.length - 1; i >= 0; i--) {
      workerLayers[i]!.pop();
    }
    expect(popped).toEqual(["swarm-lightbox", "swarm-inspector", "swarm-pane", "child-session"]);
  });

  test("Swarm UI files contain zero data-usal on overlays and simplified preview has no steer/duplicate approval", () => {
    const swarmFiles = [
      "web/src/indirect-code/components/swarm/SwarmPane.tsx",
      "web/src/indirect-code/components/swarm/SwarmWorkerPreview.tsx",
      "web/src/indirect-code/components/swarm/SwarmOverviewTab.tsx",
      "web/src/indirect-code/components/swarm/SwarmBoardTab.tsx",
      "web/src/indirect-code/components/swarm/SwarmMembersTab.tsx",
      "web/src/indirect-code/components/swarm/SwarmGraphTab.tsx",
      "web/src/indirect-code/components/swarm/SwarmLightbox.tsx",
      "web/src/indirect-code/components/tool/ToolSwarmBodies.tsx",
    ];
    for (const rel of swarmFiles) {
      const src = readFileSync(path.join(ROOT, rel), "utf8");
      expect(src).not.toMatch(/\bdata-usal\s*=/);
    }
    const paneSrc = readFileSync(
      path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmPane.tsx"),
      "utf8",
    );
    expect(paneSrc).not.toContain("data-swarm-steer-form");
    expect(paneSrc).not.toContain("data-swarm-drill-approval-banner");
    expect(paneSrc).toContain("data-swarm-open-full-session");
  });

  test("normalizes SwarmControlPayload prev/next maps and hardens Swarm tabs, sidebar sync, and mobile drawers", () => {
    const snap = clientMod.normalizeSwarmSnapshot({
      swarmId: "sw-ctrl",
      coordinatorSessionId: "sess-coord",
      title: "Control wire check",
      phase: "open",
      members: [],
      messages: [
        {
          seq: 1,
          agent: "coordinator",
          kind: "control",
          channel: "main",
          text: "subscribed ui-author on #design",
          time: "2026-12-17T09:00:00Z",
          control: {
            op: "subscribe",
            channel: "design",
            members: ["ui-author"],
            prev: { "ui-author": ["main"] },
            next: { "ui-author": ["main", "design"] },
          },
        },
        {
          seq: 2,
          agent: "coordinator",
          kind: "control",
          channel: "main",
          text: "updated topic",
          time: "2026-12-17T09:01:00Z",
          control: {
            op: "topic",
            channel: "design",
            prev: "Old",
            next: "New",
          },
        },
      ],
    });
    expect(snap?.messages[0]?.control).toEqual({
      op: "subscribe",
      channel: "design",
      members: ["ui-author"],
      prev: { "ui-author": ["main"] },
      next: { "ui-author": ["main", "design"] },
    });
    expect(snap?.messages[1]?.control?.prev).toBe("Old");
    expect(snap?.messages[1]?.control?.next).toBe("New");

    const boardSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmBoardTab.tsx"), "utf8");
    expect(boardSrc).toContain('case "subscribe":');
    expect(boardSrc).toContain('case "unsubscribe":');
    expect(boardSrc).toContain("All channels");
    expect(boardSrc).toContain('ch.name.toLowerCase() !== "main"');
    expect(boardSrc).toContain("buildSwarmMentionUniverse");
    expect(boardSrc).toContain("isValidSwarmMention");
    expect(boardSrc).toContain("prevTailSeq");
    expect(boardSrc).not.toContain("prevMsgLen");
    expect(boardSrc).toContain("createMemo(() => parseBoardMessageBody(props.msg.text, kind()))");
    expect(boardSrc).toContain("data-rc-tip={formatBoardTimestampFull(props.msg.time)}");

    const overviewSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmOverviewTab.tsx"), "utf8");
    expect(overviewSrc).toContain('data-no-drag=""');
    expect(overviewSrc).toContain("tryParseArgs(pa.args)");
    expect(overviewSrc).toContain("session.returnToParentSession?.()");
    expect(overviewSrc).toContain("ui?.setComposerCollapsed?.(false)");
    expect(overviewSrc).toContain("swarm.closePane()");
    expect(overviewSrc).toContain("when={canInspect()}");
    expect(overviewSrc).toContain("equals: arrayShallowEqual");
    expect(overviewSrc).toContain("threadIds()");
    expect(overviewSrc).toContain("threadById()");
    expect(overviewSrc).not.toContain('icon="iconoven:sidebar-right"');
    expect(overviewSrc).not.toContain(">Inspect<");

    const graphSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmGraphTab.tsx"), "utf8");
    expect(graphSrc).toContain('data-no-drag=""');
    expect(graphSrc).toContain("prevSwarmId");
    expect(graphSrc).toContain("useContext(SessionCtx)");
    expect(graphSrc).toContain("data-graph-mention-viewing");
    expect(graphSrc).toContain("data-graph-hive-viewing");
    expect(graphSrc).toContain("Already open in main view");
    expect(graphSrc).toContain("hiveCellIds()");
    expect(graphSrc).toContain("mentionNodeNames()");
    expect(graphSrc).toContain("mentionEdgeIds()");
    expect(graphSrc).toContain("equals: arrayShallowEqual");

    const membersSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmMembersTab.tsx"), "utf8");
    expect(membersSrc).toContain("Wait until idle to switch model");
    expect(membersSrc).toContain("composer?.refreshModels");
    expect(membersSrc).toContain("data-member-viewing");
    expect(membersSrc).toContain("scrollIntoView");
    expect(membersSrc).toContain("useContext(SubagentsCtx)");
    expect(membersSrc).toContain("data-swarm-model-tip");
    expect(membersSrc).toContain("disabled:pointer-events-none");
    expect(membersSrc).toContain("!props.member.killed && Boolean(pendingApprovalForMember() || props.member.hasPendingApproval)");
    expect(membersSrc).toContain('const isWorking = () => statusMeta().effectiveState === "working"');
    expect(membersSrc).not.toContain('props.member.role !== "coordinator" && statusMeta().effectiveState === "working"');
    expect(membersSrc).toContain("workingNames()");
    expect(membersSrc).toContain("waitingNames()");
    expect(membersSrc).toContain("retiredNames()");
    expect(membersSrc).toContain("data-swarm-retired-toggle");
    expect(membersSrc).toContain("aria-expanded={retiredOpen()}");
    expect(membersSrc).toContain("const [retiredOpen, setRetiredOpen] = createSignal(false)");
    expect(membersSrc).toContain("iconoven:chevron-right");
    expect(membersSrc).toContain("entryByName()");
    expect(membersSrc).toContain("equals: arrayShallowEqual");

    const paneSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/swarm/SwarmPane.tsx"), "utf8");
    expect(paneSrc).toContain("Math.min(DEFAULT_PANE_WIDTH, Math.max(MIN_PANE_WIDTH, window.innerWidth * 0.44))");
    expect(paneSrc).toContain("MAX_PANE_WIDTH = 1040");
    expect(paneSrc).toContain("EXPANDED_MAX_WIDTH = 1280");
    expect(overviewSrc).toContain("data-swarm-progress-scrubber");
    expect(overviewSrc).toContain("Compare with now");
    expect(overviewSrc).toContain("tasksDoneAtSeq");

    const slashSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/composer/ScrollOverlays.tsx"), "utf8");
    expect(slashSrc).toContain("data-slash-menu");
    expect(slashSrc).toContain("matchWidth");
    expect(slashSrc).not.toContain(">Slash commands<");

    const swarmCss = readFileSync(path.join(ROOT, "web/src/styles/swarm.css"), "utf8");
    const coarseIdx = swarmCss.indexOf("@media (pointer: coarse)");
    expect(coarseIdx).toBeGreaterThan(-1);
    const coarseBlock = swarmCss.slice(coarseIdx);
    expect(coarseBlock).toContain(".rc-lightbox-compare-hover");
    expect(coarseBlock).toContain(".rc-lightbox-compare-hover::after");

    const sidebarSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/WorkspaceSidebar.tsx"), "utf8");
    expect(sidebarSrc).toContain("liveSwarmSummary:");

    // Animated Swarm pixel-art hard-hat Ant mascot wired into stylesheet, Swarm tabs, transcript, header, and sidebar
    const twCss = readFileSync(path.join(ROOT, "web/style.tailwindcss.css"), "utf8");
    expect(twCss).toContain('@import "./src/indirect-code/styles/swarm-ant.css";');
    expect(graphSrc).toContain("<SwarmAntSvg");
    expect(graphSrc).toContain("<SwarmAntAvatar");
    expect(membersSrc).toContain("<SwarmAntAvatar");
    expect(boardSrc).toContain("<SwarmAntAvatar");
    expect(overviewSrc).toContain("<SwarmAntAvatar");
    expect(paneSrc).toContain("<SwarmAntAvatar");
    const toolSwarmSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/tool/ToolSwarmBodies.tsx"), "utf8");
    expect(toolSwarmSrc).toContain("<SwarmAntAvatar");
    expect(toolSwarmSrc).toContain("OpenSwarmBoardButton");
    expect(toolSwarmSrc).toContain(">Open Swarm Board<");
    expect(toolSwarmSrc).not.toContain(">Open Board<");
    expect(toolSwarmSrc).toContain(">Open Overview<");
    expect(toolSwarmSrc).not.toContain('icon="iconoven:sidebar-right"');
    expect(toolSwarmSrc).toContain(">Preview {primaryTarget()}<");
    expect(toolSwarmSrc).toContain("props.ctx.activeSessionId?.()");
    const pageSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/IndirectCodePage.tsx"), "utf8");
    expect(pageSrc).toContain("<SwarmAntAvatar");
    const sessSidebarSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/SessionSidebar.tsx"), "utf8");
    expect(sessSidebarSrc).toContain("<SwarmAntAvatar");
  });
});

describe("SwarmMembersTab tiers (Working -> Waiting -> collapsible Retired) & keyed stability", () => {
  test("buildMemberHierarchy splits workers into Working, Waiting, and Retired tiers and restricts helper indentation to same-tier parents", () => {
    const members: SwarmMember[] = [
      makeMember({ name: "coordinator", role: "coordinator", runState: "working" }),
      makeMember({ name: "monitor", role: "monitor", runState: "waiting" }),
      // Working root + same-tier working helper -> helper gets depth 1
      makeMember({ name: "ui-author", runState: "working" }),
      makeMember({ name: "ui-helper", runState: "working", addedBy: "ui-author" }),
      // Waiting worker with activeBgCount > 0 -> effectiveState is "working", lands in Working tier
      makeMember({ name: "bg-runner", runState: "waiting", activeBgCount: 1, activeBgLabel: "bun test" }),
      // Waiting root + working helper -> cross-tier helper gets depth 0 in Working!
      makeMember({ name: "api-author", runState: "waiting" }),
      makeMember({ name: "api-helper", runState: "working", addedBy: "api-author" }),
      // Stopped non-killed worker -> Waiting tier; helper whose parent is waiting -> depth 1
      makeMember({ name: "qa-stopped", runState: "stopped" }),
      makeMember({ name: "wait-helper", runState: "waiting", addedBy: "api-author" }),
      // Killed workers -> Retired tier; same-tier killed helper -> depth 1; waiting helper of killed parent -> depth 0
      makeMember({ name: "old-author", runState: "killed", killed: true }),
      makeMember({ name: "old-helper", runState: "killed", killed: true, addedBy: "old-author" }),
      makeMember({ name: "orphan-wait", runState: "waiting", addedBy: "old-author" }),
    ];

    const h = membersSsrMod.buildMemberHierarchy(members);
    expect(h.coordinator?.name).toBe("coordinator");
    expect(h.monitor?.name).toBe("monitor");

    expect(h.working.map((e) => [e.member.name, e.depth])).toEqual([
      ["ui-author", 0],
      ["ui-helper", 1],
      ["bg-runner", 0],
      ["api-helper", 0],
    ]);
    expect(h.waiting.map((e) => [e.member.name, e.depth])).toEqual([
      ["api-author", 0],
      ["wait-helper", 1],
      ["qa-stopped", 0],
      ["orphan-wait", 0],
    ]);
    expect(h.retired.map((e) => [e.member.name, e.depth])).toEqual([
      ["old-author", 0],
      ["old-helper", 1],
    ]);
  });

  test("SwarmMembersTab SSR renders Coordinator -> Working -> Waiting -> collapsed Retired toggle with zero retired rows mounted by default, and keeps empty state for 0 workers", () => {
    const snap = makeSnapshot({
      members: [
        makeMember({ name: "coordinator", role: "coordinator", runState: "working" }),
        makeMember({ name: "ui-author", runState: "working" }),
        makeMember({ name: "qa-wait", runState: "waiting" }),
        makeMember({ name: "api-done", runState: "killed", killed: true }),
        makeMember({ name: "verifier-done", runState: "killed", killed: true }),
      ],
    });

    const html = membersSsrMod.renderMembersTabSsr(snap);
    const coordIdx = html.indexOf('data-swarm-member-row="coordinator"');
    const workingTierIdx = html.indexOf('data-swarm-member-tier="working"');
    const waitingTierIdx = html.indexOf('data-swarm-member-tier="waiting"');
    const retiredTierIdx = html.indexOf('data-swarm-member-tier="retired"');

    expect(coordIdx).toBeGreaterThan(-1);
    expect(workingTierIdx).toBeGreaterThan(coordIdx);
    expect(waitingTierIdx).toBeGreaterThan(workingTierIdx);
    expect(retiredTierIdx).toBeGreaterThan(waitingTierIdx);

    // Active rows rendered in their tiers; retired rows hidden by default behind aria-expanded="false" toggle
    expect(html).toContain('data-swarm-member-row="ui-author"');
    expect(html).toContain('data-swarm-member-row="qa-wait"');
    expect(html).toContain("data-swarm-retired-toggle");
    expect(html).toContain('aria-expanded="false"');
    expect(html).toContain('data-swarm-tier-count="working"');
    expect(html).toContain('data-swarm-tier-count="waiting"');
    expect(html).toContain('data-swarm-tier-count="retired"');
    expect(html).not.toContain('data-swarm-member-row="api-done"');
    expect(html).not.toContain('data-swarm-member-row="verifier-done"');

    // Empty state preserved when 0 non-coordinator workers exist
    const emptySnap = makeSnapshot({
      members: [makeMember({ name: "coordinator", role: "coordinator", runState: "waiting" })],
    });
    const emptyHtml = membersSsrMod.renderMembersTabSsr(emptySnap);
    expect(emptyHtml).toContain("No workers spawned yet.");
    expect(emptyHtml).not.toContain('data-swarm-member-tier="working"');
    expect(emptyHtml).not.toContain('data-swarm-member-tier="waiting"');
    expect(emptyHtml).not.toContain("data-swarm-retired-toggle");
  });

  test("tiered workingNames/waitingNames/retiredNames memos with arrayShallowEqual preserve MemberRow mounts across board updates", () => {
    let dispose!: () => void;
    clientMod.createRoot((d) => {
      dispose = d;
      const [snap, setSnap] = clientMod.createSignal(
        makeSnapshot({
          members: [
            makeMember({ name: "coordinator", role: "coordinator", runState: "working", lastReadSeq: 5 }),
            makeMember({ name: "ui-author", runState: "working", lastReadSeq: 5 }),
            makeMember({ name: "qa-1", runState: "waiting", lastReadSeq: 5 }),
            makeMember({ name: "api-old", runState: "killed", killed: true, lastReadSeq: 5 }),
          ],
        }),
      );

      const hierarchy = clientMod.createMemo(() => membersSsrMod.buildMemberHierarchy(snap().members));
      const workingNames = clientMod.createMemo(
        () => hierarchy().working.map((e) => e.member.name),
        undefined,
        { equals: arrayShallowEqual },
      );
      const waitingNames = clientMod.createMemo(
        () => hierarchy().waiting.map((e) => e.member.name),
        undefined,
        { equals: arrayShallowEqual },
      );
      const retiredNames = clientMod.createMemo(
        () => hierarchy().retired.map((e) => e.member.name),
        undefined,
        { equals: arrayShallowEqual },
      );
      const entryByName = clientMod.createMemo(() => {
        const map = new Map<string, ReturnType<typeof hierarchy>["working"][number]>();
        const h = hierarchy();
        for (const e of [...h.working, ...h.waiting, ...h.retired]) map.set(e.member.name, e);
        return map;
      });

      let mounts = 0;
      const mkTier = (names: () => string[]) =>
        clientMod.mapArray(names, (name) => {
          mounts++;
          return { name, lastReadSeq: () => entryByName().get(name)?.member.lastReadSeq ?? 0 };
        });

      const workingRows = mkTier(workingNames);
      const waitingRows = mkTier(waitingNames);
      const retiredRows = mkTier(retiredNames);

      const w0 = workingRows()[0]!;
      const wt0 = waitingRows()[0]!;
      const r0 = retiredRows()[0]!;
      expect(mounts).toBe(3);

      // Push a new board post cloning all members with updated lastReadSeq -> ZERO remounts!
      setSnap(
        makeSnapshot({
          headSeq: 6,
          members: snap().members.map((m) => ({ ...m, lastReadSeq: 6 })),
        }),
      );
      expect(mounts).toBe(3);
      expect(workingRows()[0]).toBe(w0);
      expect(waitingRows()[0]).toBe(wt0);
      expect(retiredRows()[0]).toBe(r0);
      expect(w0.lastReadSeq()).toBe(6);
      expect(wt0.lastReadSeq()).toBe(6);
      expect(r0.lastReadSeq()).toBe(6);
    });
    dispose();
  });

  test("Progress screenshot helpers compute historical tasksDoneAtSeq accurately on full and paginated boards, and SLASH_COMMANDS carry icons", () => {
    const fullSnap = makeSnapshot({
      messages: [
        { seq: 1, agent: "coordinator", kind: "brief", text: "@w1 start", time: "2026-12-20T15:00:00Z" },
        { seq: 5, agent: "w1", kind: "post", text: "[done] finished w1", time: "2026-12-20T15:10:00Z" },
        { seq: 12, agent: "w2", kind: "post", text: "[done] finished w2", time: "2026-12-20T15:20:00Z" },
        { seq: 20, agent: "w3", kind: "post", text: "[done] finished w3", time: "2026-12-20T15:30:00Z" },
      ],
    });
    expect(tasksDoneAtSeq(fullSnap, 4, 3, 5)).toBe(0);
    expect(tasksDoneAtSeq(fullSnap, 8, 3, 5)).toBe(1);
    expect(tasksDoneAtSeq(fullSnap, 15, 3, 5)).toBe(2);
    expect(tasksDoneAtSeq(fullSnap, 25, 3, 5)).toBe(3);

    // Paginated tail: seq 1..9 trimmed away, currentDone=3, only seq 12 & 20 loaded
    const paginatedSnap = makeSnapshot({
      tailFromSeq: 10,
      messages: [
        { seq: 10, agent: "w2", kind: "post", text: "working", time: "2026-12-20T15:18:00Z" },
        { seq: 12, agent: "w2", kind: "post", text: "[done] finished w2", time: "2026-12-20T15:20:00Z" },
        { seq: 13, agent: "stranger-bot", kind: "post", text: "[done] noise", time: "2026-12-20T15:21:00Z" },
        { seq: 20, agent: "w3", kind: "post", text: "[done] finished w3", time: "2026-12-20T15:30:00Z" },
      ],
    });
    const roster = new Set(["w1", "w2", "w3", "w4", "w5"]);
    expect(tasksDoneAtSeq(paginatedSnap, 11, 3, 5, roster)).toBe(1);
    expect(tasksDoneAtSeq(paginatedSnap, 15, 3, 5, roster)).toBe(2);
    expect(tasksDoneAtSeq(paginatedSnap, 22, 3, 5, roster)).toBe(3);

    const formatted = formatProgressTimestamp("2026-12-20T15:48:00Z");
    expect(formatted.length).toBeGreaterThan(3);
    expect(formatProgressTimestamp("")).toBe("");

    for (const sc of SLASH_COMMANDS) {
      expect(sc.icon).toMatch(/^iconoven:[a-z0-9-]+$/);
      expect(sc.desc.trim().length).toBeGreaterThan(0);
    }
  });
});
