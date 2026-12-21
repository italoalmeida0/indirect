import { describe, expect, test } from "bun:test";
import { compactTokens, contextDisplay, groupModelsByProvider } from "../web/src/indirect-code/context";
import { createTranscriptScroll } from "../web/src/indirect-code/scroll";
import {
  CHECKPOINT_GATE_BLOCK_PREFIX,
  displayToolArgs,
  withoutTodoActivity,
  withoutContinueNudges,
  isCheckpointGateToolResult,
  isSyntheticNudge,
  sanitizeUserText,
  stripLeadingSystemPrompt,
} from "../web/src/indirect-code/live";
import { absoluteRemotePath, collapseCwd, projectForDirectory, projectsByActivity, sameRemotePath, compareSessions, sessionFinishedKey, sessionLiveKey, sessionTimeLabel } from "../web/src/indirect-code/paths";
import {
  blockTurnDuration, buildRenderBlocks, createRenderBlockBuilder, cacheHitPct, fmtUsd, isHeaderOnlySleep, isTurnStartMessage, latestShortTurnMessage, mapBalloonsToBlocks, terminalPresentation, toolSummary, usageCosts,
} from "../web/src/indirect-code/transcript";
import { specialTitle } from "../web/src/indirect-code/utils/titles";
import { partitionToolSegs } from "../web/src/indirect-code/utils/toolSegs";
import { followTail } from "../web/src/indirect-code/utils/scrollMemory";
import { parseGlobList, parseInspectTree, parseQuestionQA } from "../web/src/indirect-code/utils/toolTrees";
import { parseEditResults } from "../web/src/indirect-code/utils/toolEdits";
import { parseDaemonMessage } from "../web/src/indirect-code/daemon-protocol";
import { parseContentBlocks } from "../web/src/indirect-code/utils/wire";
import {
  appendReasoningDelta, appendTextDelta, appendToolArgsDelta, appendToolResult,
  cutTail, finishTurn, mergeUsage, normalizeSessionMessages, stampDuration, upsertToolCall,
} from "../web/src/indirect-code/transcript/updaters";
import type { ChatMessage, ContentBlock, ToolUnit, TurnBalloon } from "../web/src/indirect-code/types";
import { fileIcon } from "../web/src/indirect-code/files";

describe("Indirect Code file presentation", () => {
  test("shows absolute tool paths resolved against the remote working directory", () => {
    expect(absoluteRemotePath("src/../main.ts", "/home/user/TAP")).toBe("/home/user/TAP/main.ts");
    expect(absoluteRemotePath("/etc/config", "/home/user/TAP")).toBe("/etc/config");
    expect(absoluteRemotePath("src\\main.ts", "C:\\work\\TAP")).toBe("C:\\work\\TAP\\src\\main.ts");
    expect(absoluteRemotePath("../../config", "C:\\work")).toBe("C:\\config");
  });
  test("decodes partial tool content without leaking incomplete JSON escapes", () => {
    expect(displayToolArgs('{"path":"src/example.py","content":"print(\\"hello\\")\\nnext\\u00').content).toBe('print("hello")\nnext');
    const partialHello = displayToolArgs('{"path":"src/example.py","content":"hello\\');
    expect(partialHello.content).toBe("hello");
    expect("_raw" in partialHello).toBe(false);
    expect(displayToolArgs('{"path":"example.py","edits":[{"old_text":"old","new_text":"new').edits).toEqual([{old_text:"old",new_text:"new"}]);
    expect(displayToolArgs('null')).toEqual({});
  });
  test("supports language, document and project-specific filenames on both path styles", () => {
    expect(fileIcon("C:\\project\\main.cpp").icon).toBe("mdi:language-cpp");
    expect(fileIcon("component.tsx").icon).toBe("mdi:react");
    expect(fileIcon("main.kt").icon).toBe("mdi:language-kotlin");
    expect(fileIcon("report.pdf").icon).toBe("mdi:file-pdf-box");
    expect(fileIcon("Dockerfile.dev").icon).toBe("mdi:docker");
    expect(fileIcon(".env.local").icon).toBe("mdi:file-key");
    expect(fileIcon("api.spec.ts").icon).toBe("mdi:test-tube");
  });
});

test("nested projects own their sessions exclusively, with path boundaries", () => {
  const projects = [{id:"home",path:"/home/user/"}, {id:"tap",path:"/home/user/TAP"}];
  expect(projectForDirectory("/home/user/TAP/src", projects)?.id).toBe("tap");
  expect(projectForDirectory("/home/user/TAP-other", projects)?.id).toBe("home");
  expect(projectForDirectory("/home/user", projects)?.id).toBe("home");
  expect(projectForDirectory("/tmp/work", projects)).toBeUndefined();
  expect(projectForDirectory("/tmp", [{id:"root",path:"/"}])?.id).toBe("root");
  expect(projectForDirectory("C:\\work\\TAP\\src", [{id:"windows",path:"c:/work/tap/"}])?.id).toBe("windows");
});

test("Home groups unassigned conversations and expands host home aliases", () => {
  const projects = [{id:"home",path:"/home/user",protected:true}, {id:"work",path:"/home/user/work"}];
  for (const cwd of ["", "~", "/home/user", "/home/user/", "/tmp/unregistered"]) expect(projectForDirectory(cwd, projects)?.id).toBe("home");
  expect(projectForDirectory("~/work/src", projects)?.id).toBe("work");
});

test("orders projects by their own conversations' most recent activity", () => {
  const projects = [{id:"home",path:"/home",createdAt:1},{id:"first",path:"/home/first",createdAt:10},{id:"second",path:"/home/second",createdAt:20}];
  const ordered = projectsByActivity(projects,[{cwd:"/home/first",updatedAt:300},{cwd:"/home/second",updatedAt:100}]);
  expect(ordered.map((p) => p.id)).toEqual(["first","second","home"]);
});

test("orders live sessions first, finished sessions by last turn end", () => {
  // updatedAt churns on every event: live rows sort by the running turn's
  // start (tie-break: session creation), finished rows by the last turn's
  // end (same tie-break). Never by turn start vs turn end across groups.
  expect(sessionLiveKey({updatedAt: 500})).toBe(500);
  expect(sessionLiveKey({updatedAt: 500, lastTurnStartedAt: 0})).toBe(500);
  expect(sessionLiveKey({updatedAt: 500, lastTurnStartedAt: 120})).toBe(120);
  expect(sessionFinishedKey({updatedAt: 500})).toBe(500);
  expect(sessionFinishedKey({updatedAt: 500, lastTurnEndedAt: 0})).toBe(500);
  expect(sessionFinishedKey({updatedAt: 500, lastTurnStartedAt: 999, lastTurnEndedAt: 120})).toBe(120);
  expect(sessionTimeLabel({status: "running", updatedAt: 500, lastTurnStartedAt: 120, lastTurnEndedAt: 400})).toBe(120);
  expect(sessionTimeLabel({status: "idle", updatedAt: 500, lastTurnStartedAt: 999, lastTurnEndedAt: 400})).toBe(400);
  type Row = {id: string; status?: string; createdAt: number; updatedAt: number; lastTurnStartedAt?: number; lastTurnEndedAt?: number};
  const rows: Row[] = [
    // Live session with an older turn start than the finished one's end.
    {id: "live-old", status: "running", createdAt: 10, updatedAt: 999, lastTurnStartedAt: 100},
    // Live session with a newer turn start wins among live ones.
    {id: "live-new", status: "running", createdAt: 5, updatedAt: 100, lastTurnStartedAt: 200},
    // Same turn start as live-new: creation breaks the tie (9 > 5).
    {id: "live-tie", status: "running", createdAt: 9, updatedAt: 100, lastTurnStartedAt: 200},
    // Finished sessions order by turn end, not by start (fin-old's start
    // 950 is the newest stamp of all, its end is the oldest).
    {id: "fin-old", status: "idle", createdAt: 1, updatedAt: 50, lastTurnStartedAt: 950, lastTurnEndedAt: 60},
    {id: "fin-new", status: "idle", createdAt: 2, updatedAt: 50, lastTurnStartedAt: 300, lastTurnEndedAt: 800},
    // No recorded turn end falls back to updatedAt.
    {id: "fin-never", status: "idle", createdAt: 3, updatedAt: 700},
  ];
  expect([...rows].sort(compareSessions).map((r) => r.id)).toEqual([
    "live-tie", "live-new", "live-old", "fin-new", "fin-never", "fin-old",
  ]);
});

test("ranks projects by the session display stamp", () => {
  // Each session contributes the same stamp its sidebar row is ordered
  // and labeled by (live: turn start, finished: turn end).
  const projects = [{id:"old",path:"/old",createdAt:1},{id:"fresh",path:"/fresh",createdAt:1}];
  const sessions = [
    {cwd:"/old", status: "running", updatedAt: 900, lastTurnStartedAt: 400},
    {cwd:"/fresh", status: "idle", updatedAt: 300, lastTurnStartedAt: 500, lastTurnEndedAt: 500},
  ];
  expect(projectsByActivity(projects, sessions).map((p) => p.id)).toEqual(["fresh","old"]);
});

test("ranks a project by the newest display stamp among its recent sessions", () => {
  const projects = [{id:"many",path:"/many",createdAt:1},{id:"one",path:"/one",createdAt:1}];
  const sessions: {cwd:string; status?:string; updatedAt:number; lastTurnStartedAt?:number; lastTurnEndedAt?:number}[] = [
    // A churned updatedAt (huge) with an old turn end must not lift the
    // project: rank comes from the newest row stamp of its recent sessions.
    ...Array.from({length: 10}, (_, i) => ({cwd:"/many", status: "idle", updatedAt: 1000 - i, lastTurnStartedAt: 90 + i, lastTurnEndedAt: 100 + i})),
    {cwd:"/many", status: "idle", updatedAt: 99999, lastTurnStartedAt: 5, lastTurnEndedAt: 5},
    {cwd:"/one", status: "idle", updatedAt: 300, lastTurnStartedAt: 290, lastTurnEndedAt: 300},
  ];
  expect(projectsByActivity(projects, sessions).map((p) => p.id)).toEqual(["one","many"]);
});

test("groups a whole tool turn into one aggregate with ordered entries", () => {
  const list:ChatMessage[] = [
    {id:"one",role:"assistant",srcIdx:1,thinkingDuration:3,blocks:[{type:"reasoning",reasoning:"Inspect"},{type:"tool_call",toolId:"a",toolName:"read"}]},
    {id:"two",role:"assistant",srcIdx:3,thinkingDuration:1,blocks:[{type:"text",text:" \n "},{type:"reasoning",reasoning:"Verify"},{type:"tool_call",toolId:"b",toolName:"bash"}]},
    {id:"three",role:"assistant",srcIdx:5,blocks:[{type:"tool_call",toolId:"c",toolName:"edit"}]},
    {id:"four",role:"assistant",srcIdx:7,blocks:[{type:"reasoning",reasoning:"Testing"},{type:"tool_call",toolId:"d",toolName:"bash"}]},
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks).toHaveLength(1);
  expect(blocks[0].kind).toBe("series");
  if (blocks[0].kind === "series") {
    expect(blocks[0].units.map((u) => u.call?.toolId)).toEqual(["a","b","c","d"]);
    expect(blocks[0].extras.map((m) => m.id)).toEqual(["two","three","four"]);
    expect(blocks[0].entries.map((e) => e.kind)).toEqual(
      ["thinking","tools","thinking","tools","thinking","tools"]);
  }
  expect(list[1].blocks).toHaveLength(3);
});

test("turn aggregate combines tools and closing text message into a unified balloon", () => {
  const long = "All issues are now resolved across the workspace. " + "x".repeat(200);
  const list: ChatMessage[] = [
    {id:"one",role:"assistant",srcIdx:1,thinkingDuration:3,blocks:[{type:"reasoning",reasoning:"Inspect"},{type:"tool_call",toolId:"a",toolName:"read"}]},
    {id:"two",role:"assistant",srcIdx:3,thinkingDuration:1,blocks:[{type:"reasoning",reasoning:"Verify"},{type:"tool_call",toolId:"b",toolName:"bash"}]},
    {id:"three",role:"assistant",srcIdx:5,blocks:[{type:"tool_call",toolId:"c",toolName:"edit"}]},
    {id:"four",role:"assistant",srcIdx:7,blocks:[{type:"reasoning",reasoning:"Testing"},{type:"tool_call",toolId:"d",toolName:"bash"}]},
    {id:"five",role:"assistant",srcIdx:9,blocks:[{type:"text",text:long}]},
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks).toHaveLength(1);
  expect(blocks[0].kind).toBe("series");
  if (blocks[0].kind === "series") {
    expect(blocks[0].units.map((u) => u.call?.toolId)).toEqual(["a","b","c","d"]);
    expect(blocks[0].extras.map((m) => m.id)).toEqual(["two","three","four","five"]);
    expect(blocks[0].textMsg?.id).toBe("five");
  }
});

test("multi-step turns produce distinct balloons each with its own aggregate and message", () => {
  // Workspace turn: interim visible text is a summary projection and the
  // closing text a completion projection (live.ts stamps both flags).
  const list: ChatMessage[] = [
    {id:"one",role:"assistant",srcIdx:1,blocks:[{type:"tool_call",toolId:"a",toolName:"read"}]},
    {id:"two",role:"assistant",srcIdx:2,blocks:[{type:"tool_result",toolId:"a",toolResult:"content"}]},
    {id:"three",role:"assistant",srcIdx:3,hasSummary:true,blocks:[{type:"text",text:"Read file."}]},
    {id:"four",role:"assistant",srcIdx:4,blocks:[{type:"tool_call",toolId:"b",toolName:"edit"}]},
    {id:"five",role:"assistant",srcIdx:5,blocks:[{type:"tool_result",toolId:"b",toolResult:"ok"}]},
    {id:"six",role:"assistant",srcIdx:6,hasCompletion:true,blocks:[{type:"text",text:"Edited file."}]},
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks).toHaveLength(2);
  expect(blocks[0].kind).toBe("series");
  expect(blocks[1].kind).toBe("series");
  if (blocks[0].kind === "series" && blocks[1].kind === "series") {
    expect(blocks[0].units.map((u) => u.call?.toolId)).toEqual(["a"]);
    expect(blocks[0].textMsg?.id).toBe("three");
    expect(blocks[1].units.map((u) => u.call?.toolId)).toEqual(["b"]);
    expect(blocks[1].textMsg?.id).toBe("six");
  }
});

test("text-only turns render each message as a distinct bubble", () => {
  const list: ChatMessage[] = [
    {id:"u",role:"user",srcIdx:0,blocks:[{type:"text",text:"hi"}]},
    {id:"a",role:"assistant",srcIdx:1,blocks:[{type:"text",text:"Hello!"}]},
    {id:"b",role:"assistant",srcIdx:2,blocks:[{type:"text",text:"How can I help?"}]},
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks.map((b) => b.kind)).toEqual(["single","single","single"]);
  expect(blocks.map((b) => b.msg.id)).toEqual(["u","a","b"]);
  expect(buildRenderBlocks(list.slice(0, 2)).map((b) => b.kind)).toEqual(["single", "single"]);
});

const visibleAssistantTexts = (blocks: ReturnType<typeof buildRenderBlocks>): string[] =>
  blocks.flatMap((b) => {
    const msgs = b.kind === "series" ? (b.textMsg ? [b.textMsg] : []) : [b.msg];
    return msgs
      .filter((m) => m.role === "assistant")
      .flatMap((m) => m.blocks.flatMap((x) => (x.type === "text" && x.text ? [x.text] : [])));
  });

test("talk turns keep only the trailing plain text (interim text is ephemeral)", () => {
  const list: ChatMessage[] = [
    {id:"u",role:"user",srcIdx:0,blocks:[{type:"text",text:"hi"}]},
    {id:"a1",role:"assistant",srcIdx:1,blocks:[{type:"text",text:"Let me search that."}]},
    {id:"a2",role:"assistant",srcIdx:2,blocks:[{type:"tool_call",toolId:"s",toolName:"web_search"}]},
    {id:"t1",role:"tool",srcIdx:3,blocks:[{type:"tool_result",toolId:"s",toolResult:"results"}]},
    {id:"a3",role:"assistant",srcIdx:4,blocks:[{type:"text",text:"Final answer."}]},
  ];
  // While the interim text is the latest segment it is visible...
  expect(visibleAssistantTexts(buildRenderBlocks(list.slice(0, 2)))).toEqual(["Let me search that."]);
  // ...the arriving tool call supersedes it immediately...
  expect(visibleAssistantTexts(buildRenderBlocks(list.slice(0, 3)))).toEqual([]);
  // ...and at turn end only the trailing text remains.
  expect(visibleAssistantTexts(buildRenderBlocks(list))).toEqual(["Final answer."]);
  // Raw messages are untouched (display-only suppression).
  expect(list[1].blocks).toHaveLength(1);
});

test("new thinking supersedes earlier plain text in the same turn", () => {
  const list: ChatMessage[] = [
    {id:"u",role:"user",srcIdx:0,blocks:[{type:"text",text:"hi"}]},
    {id:"a1",role:"assistant",srcIdx:1,blocks:[{type:"text",text:"First take."}]},
    {id:"a2",role:"assistant",srcIdx:2,blocks:[{type:"reasoning",reasoning:"Reconsidering"}]},
    {id:"a3",role:"assistant",srcIdx:3,blocks:[{type:"text",text:"Revised answer."}]},
  ];
  expect(visibleAssistantTexts(buildRenderBlocks(list))).toEqual(["Revised answer."]);
});

test("StopLength continuation text is preserved across subsequent continuation thinking", () => {
  const list: ChatMessage[] = [
    {id:"u",role:"user",srcIdx:0,blocks:[{type:"text",text:"write long"}]},
    {id:"a1",role:"assistant",srcIdx:1,hasContinuationText:true,blocks:[{type:"text",text:"Part 1."}]},
    {id:"a2",role:"assistant",srcIdx:2,blocks:[{type:"reasoning",reasoning:"Continuing..."},{type:"text",text:"Part 2."}]},
  ];
  expect(visibleAssistantTexts(buildRenderBlocks(list))).toEqual(["Part 1.", "Part 2."]);
});

test("displayToolArgs extracts widget id and Talk tool targets while streaming partial JSON", () => {
  expect(displayToolArgs('{"id":"turbo_kart_gp","content":"export default')).toMatchObject({ id: "turbo_kart_gp" });
  expect(displayToolArgs('{"query":"WebGPU Safari 26","limit":5')).toMatchObject({ query: "WebGPU Safari 26" });
  expect(displayToolArgs('{"url":"https://web.dev/blog/webgpu')).toMatchObject({ url: "https://web.dev/blog/webgpu" });
  expect(displayToolArgs('{"name":"genui_games","once":tr')).toMatchObject({ name: "genui_games" });
});

test("widget_set and widget_edit do not show lint failed when gateway lint is skipped", () => {
  const skippedSet = toolSummary({
    id: "w1",
    call: { type: "tool_call", toolId: "w1", toolName: "widget_set", toolArgs: '{"id":"demo","content":"a\\nb"}' },
    result: {
      type: "tool_result",
      toolId: "w1",
      toolResult: "saved",
      toolDetails: { id: "demo", total_lines: 2, lint_ok: true, lint: { ok: false, skipped: true } },
    },
  });
  expect(skippedSet.stat).toBe("2 lines");
  expect(skippedSet.icon).toBe("iconoven:layout-cards");

  const skippedEdit = toolSummary({
    id: "w2",
    call: { type: "tool_call", toolId: "w2", toolName: "widget_edit", toolArgs: '{"id":"demo","edits":[{"old_text":"a","new_text":"b"}]}' },
    result: {
      type: "tool_result",
      toolId: "w2",
      toolResult: "edited",
      toolDetails: { id: "demo", lint_ok: true, lint: { ok: false, skipped: true } },
    },
  });
  expect(skippedEdit.stat).not.toBe("lint failed");
  expect(skippedEdit.icon).toBe("iconoven:file-diff");

  const failedEdit = toolSummary({
    id: "w3",
    call: { type: "tool_call", toolId: "w3", toolName: "widget_edit", toolArgs: '{"id":"demo","edits":[{"old_text":"a","new_text":"b"}]}' },
    result: {
      type: "tool_result",
      toolId: "w3",
      toolResult: "LINT FAILED: syntax error",
      toolDetails: { id: "demo", lint_ok: false, lint: { ok: false, skipped: false } },
    },
  });
  expect(failedEdit.stat).toBe("lint failed");
  expect(failedEdit.icon).toBe("iconoven:shield-alert");
});

test("summary and completion texts are never ephemeral", () => {
  const list: ChatMessage[] = [
    {id:"u",role:"user",srcIdx:0,blocks:[{type:"text",text:"hi"}]},
    {id:"a1",role:"assistant",srcIdx:1,hasSummary:true,blocks:[{type:"text",text:"Progress so far."}]},
    {id:"a2",role:"assistant",srcIdx:2,blocks:[{type:"tool_call",toolId:"b",toolName:"bash"}]},
    {id:"t1",role:"tool",srcIdx:3,blocks:[{type:"tool_result",toolId:"b",toolResult:"ok"}]},
    {id:"a3",role:"assistant",srcIdx:4,hasCompletion:true,blocks:[{type:"text",text:"All done."}]},
  ];
  expect(visibleAssistantTexts(buildRenderBlocks(list))).toEqual(["Progress so far.", "All done."]);
});


test("duplicate tool calls with the same id merge into one unit", () => {
  const list: ChatMessage[] = [
    {id:"one",role:"assistant",srcIdx:1,blocks:[
      {type:"tool_call",toolId:"a",toolName:"bash",toolArgs:""},
      {type:"tool_call",toolId:"a",toolName:"bash",toolArgs:'{"command":"ls"}'},
    ]},
    {id:"two",role:"assistant",srcIdx:3,blocks:[{type:"tool_result",toolId:"a",toolResult:"done"}]},
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks).toHaveLength(1);
  if (blocks[0].kind === "series") {
    expect(blocks[0].units).toHaveLength(1);
    expect(blocks[0].units[0].call?.toolArgs).toBe('{"command":"ls"}');
    expect(blocks[0].units[0].result?.toolResult).toBe("done");
    // The cross-message result pairs onto the call instead of orphaning.
    expect(blocks[0].entries.filter((e) => e.kind === "tools")).toHaveLength(1);
  } else {
    throw new Error("expected series");
  }
});

test("replayed calls and results do not create duplicate tool cards", () => {
  const call: ContentBlock = {type:"tool_call",toolId:"same",toolName:"bash",toolArgs:'{"command":"ls"}'};
  const result: ContentBlock = {type:"tool_result",toolId:"same",toolResult:"done"};
  for (const blocks of [[call,result,call,result], [result,call,result]]) {
    const rendered = buildRenderBlocks([{id:"a",role:"assistant",blocks}])[0];
    if (rendered.kind !== "series") throw new Error("Expected tool turn");
    expect(rendered.units).toHaveLength(1);
    expect(rendered.units[0].call).toEqual(call);
    expect(rendered.units[0].result).toEqual(result);
    expect(rendered.entries.flatMap((e) => e.kind === "tools" ? e.units : [])).toHaveLength(1);
  }
});

test("duration is available with or without aggregate and ignores invalid metadata", () => {
  const msg: ChatMessage = {id:"a",role:"assistant",blocks:[{type:"text",text:"Answer"}],turnDurationMs:83000};
  expect(blockTurnDuration(buildRenderBlocks([msg])[0])).toBe(83000);
  const toolMsg: ChatMessage = {id:"t",role:"assistant",blocks:[{type:"tool_call",toolId:"1",toolName:"bash"}],turnDurationMs:Infinity};
  expect(blockTurnDuration(buildRenderBlocks([toolMsg, {...toolMsg,id:"b",turnDurationMs:83000}])[0])).toBe(83000);
  expect(blockTurnDuration(buildRenderBlocks([{...msg,turnDurationMs:NaN}])[0])).toBeUndefined();
});

test("interleaving tools and text messages attaches each text to its own balloon", () => {
  const list: ChatMessage[] = [
    { id: "t1", role: "assistant", blocks: [{ type: "tool_call", toolId: "a", toolName: "read" }] },
    { id: "s1", role: "assistant", blocks: [{ type: "text", text: "Summary 1" }], hasSummary: true },
    { id: "t2", role: "assistant", blocks: [{ type: "tool_call", toolId: "b", toolName: "bash" }] },
    { id: "c1", role: "assistant", blocks: [{ type: "text", text: "Final complete" }], hasCompletion: true },
  ];
  const blocks = buildRenderBlocks(list);
  expect(blocks.map((b) => b.kind)).toEqual(["series", "series"]);
  expect(blocks.map((b) => b.msg.id)).toEqual(["t1", "t2"]);
  if (blocks[0].kind === "series" && blocks[1].kind === "series") {
    expect(blocks.map((b) => (b.kind === "series" ? b.textMsg?.id : undefined))).toEqual(["s1", "c1"]);
    expect(blocks[0].units.map((u) => u.call?.toolId)).toEqual(["a"]);
    expect(blocks[1].units.map((u) => u.call?.toolId)).toEqual(["b"]);
  }
});

test("cache hit share rounds cached input over total input", () => {
  expect(cacheHitPct({ inTok: 25, cacheTok: 75 })).toBe(75);
  expect(cacheHitPct({ inTok: 100, cacheTok: 0 })).toBe(0);
  expect(cacheHitPct({ inTok: 0, cacheTok: 0 })).toBeNull();
});

test("usage costs split output pro-rata and hide without pricing", () => {
  const c = usageCosts({ outTok: 1000, reasoningTok: 250, costUsd: 0.02, costInUsd: 0.01, costCacheUsd: 0.002, costOutUsd: 0.008 });
  expect(c).not.toBeNull();
  expect(c!.reasoning).toBeCloseTo(0.002, 9);
  expect(c!.output).toBeCloseTo(0.006, 9);
  expect(c!.total).toBe(0.02);
  expect(usageCosts({ outTok: 0, reasoningTok: 0, costUsd: 0 })).toBeNull();
  expect(fmtUsd(2.5)).toBe("2.50");
  expect(fmtUsd(0.02)).toBe("0.02");
  expect(fmtUsd(0.001)).toBe("0.00");
  expect(fmtUsd(0.009)).toBe("0.00");
});

test("aggregate title summarizes activity counts", () => {
  const unit = (toolName: string): ToolUnit => ({ call: { type: "tool_call", toolId: toolName, toolName } });
  expect(specialTitle([unit("read"), unit("read"), unit("glob")])).toBe("Explored 2 files, 1 search");
  expect(specialTitle([unit("bash"), unit("bash"), unit("edit")])).toBe("Ran 2 commands · Made 1 edit");
  expect(specialTitle([unit("fetch_url"), unit("mystery")])).toBe("Fetched 1 page · 1 call");
  expect(specialTitle([unit("read")], { texts: 2 })).toBe("Explored 1 file · 2 notes");
  expect(specialTitle([], { thoughts: 1 })).toBe("Thinking");
  expect(specialTitle([])).toBe("Tools");
});

test("followTail is inert without a DOM element", () => {
  const cleanup = followTail(null, () => true);
  expect(typeof cleanup).toBe("function");
  cleanup();
});

test("terminal footer becomes a duration without removing real output", () => {
  expect(terminalPresentation("$ printf hello\n\nhello\n\n[exit 0]  Took 2.5s")).toEqual({output:"$ printf hello\n\nhello",durationMs:2500});
  expect(terminalPresentation("output\n[exit 1] (full output: /tmp/output.log)  Took 1h2m")).toEqual({output:"output\n\nFull output: /tmp/output.log",durationMs:3720000});
  expect(terminalPresentation("The command printed [exit 0] as its output").output).toBe("The command printed [exit 0] as its output");
});

test("hides checklist calls and results while preserving text, other tools and source indices", () => {
  const messages: ChatMessage[] = [
    {id:"mixed",role:"assistant",srcIdx:1,blocks:[{type:"text",text:"Progress"},{type:"tool_call",toolId:"todo1",toolName:"todo"},{type:"tool_call",toolId:"read",toolName:"read"}]},
    {id:"results",role:"tool",srcIdx:2,blocks:[{type:"tool_result",toolId:"todo1",toolResult:"[]"},{type:"tool_result",toolId:"read",toolResult:"content"}]},
    {id:"hidden",role:"assistant",srcIdx:3,blocks:[{type:"tool_call",toolId:"todo2",toolName:"todo"},{type:"tool_result",toolId:"todo2"}]},
    {id:"loading",role:"assistant",srcIdx:4,blocks:[]},
  ];
  const visible = withoutTodoActivity(messages);
  expect(visible.map((m) => m.srcIdx)).toEqual([1,2,4]);
  expect(visible[0].blocks.map((b) => b.type)).toEqual(["text","tool_call"]);
  expect(visible[1].blocks[0].toolId).toBe("read");
  expect(messages[0].blocks).toHaveLength(3);
});

describe("Indirect Code context", () => {
  test("uses configured gateway limits and keeps context separate from cumulative usage", () => {
    const context = { usedTokens: 432500, windowTokens: 200000, model: "custom/alias", estimated: false };
    const display = contextDisplay(context, { id: context.model, name: "Alias", provider: "Test", upstreamModel: "alias", context: 1024000, output: 65536 });
    expect(display.tokensLabel).toBe("433K");
    expect(display.label).toBe("433K (42%)");
    expect(contextDisplay({ ...context, estimated: true }, { id: context.model, name: "Alias", provider: "Test", upstreamModel: "alias", context: 1024000, output: 65536 }).tokensLabel).toBe("~433K");
    expect(contextDisplay(context, { id: context.model, name: "Alias", provider: "", upstreamModel: "", context: 0, output: 0 }).percent).toBeNull();
    expect(contextDisplay(null).tokensLabel).toBe("Context —");
    expect(contextDisplay(null).label).toBe("Context —");
    expect(compactTokens(128000)).toBe("128K");
    expect(compactTokens(1000000)).toBe("1.00M");
    expect(compactTokens(125300)).toBe("125K");
    expect(compactTokens(12300000000)).toBe("12.3B");
    expect(compactTokens(5230000000000)).toBe("5.23T");
    expect(compactTokens(5e15)).toBe("999T");
  });

  test("skips encrypted-only thinking blobs (replay-only, nothing to display)", () => {
    const blocks = parseContentBlocks({
      role: "assistant",
      content: [
        { summary: "", encrypted_content: "Q-PaDgFwOh2" },
        { text: "Entendido" },
        { summary: "Checking files", encrypted_content: "" },
      ],
    });
    expect(blocks.filter((b) => b.type === "reasoning").map((b: any) => b.reasoning)).toEqual([
      "Checking files",
    ]);
    expect(blocks.some((b) => b.type === "text")).toBe(true);
  });

  test("groups models by provider in first-appearance order", () => {
    const mk = (id: string, provider: string) => ({
      id, name: id, provider, upstreamModel: id, context: 256000, output: 65536,
    });
    const groups = groupModelsByProvider([
      mk("a", "Anthropic"), mk("b", "OpenAI"), mk("c", "Anthropic"), mk("d", ""),
    ]);
    expect(groups.map((g) => g.provider)).toEqual(["Anthropic", "OpenAI", "Other"]);
    expect(groups[0]!.models.map((m) => m.id)).toEqual(["a", "c"]);
    expect(groups[1]!.models.map((m) => m.id)).toEqual(["b"]);
    expect(groupModelsByProvider([])).toEqual([]);
  });
});

describe("Indirect Code transcript following", () => {
  function harness() {
    let callback: FrameRequestCallback | undefined;
    let running = true;
    let bottom = true;
    let frames = 0;
    const el = { scrollTop: 600, clientHeight: 400, scrollHeight: 1000 };
    const scroll = createTranscriptScroll({ element: () => el, running: () => running,
      atBottom: (value) => { bottom = value; },
      frame: (cb) => { callback = cb; frames++; return frames; },
      cancelFrame: () => { callback = undefined; },
    });
    scroll.measure();
    return { el, scroll, run: (v: boolean) => { running = v; }, bottom: () => bottom,
      frames: () => frames, flush: () => { const cb = callback; callback = undefined; cb?.(0); } };
  }

  test("coalesces long streaming updates and reads the final height once per frame", () => {
    const h = harness();
    for (let i = 0; i < 100; i++) { h.el.scrollHeight += 200; h.scroll.schedule(); }
    expect(h.frames()).toBe(1);
    h.flush();
    expect(h.el.scrollTop).toBe(20600);
  });
  test("scrolling up cancels an already scheduled follow", () => {
    const h = harness();
    h.el.scrollHeight = 4000;
    h.scroll.schedule();
    h.scroll.detach();
    h.el.scrollTop = 200;
    h.scroll.measure();
    h.flush();
    expect(h.el.scrollTop).toBe(200);
    expect(h.bottom()).toBe(false);
  });
  test("measure is report-only: sitting at the bottom never re-pins", () => {
    const h = harness();
    h.scroll.detach();
    h.el.scrollTop = 600; // back at the bottom by hand (600 = 1000-400)
    h.scroll.measure();
    expect(h.bottom()).toBe(true);
    h.el.scrollHeight = 4000; // new content arrives while unpinned
    h.flush(); // any stale queued frame must be a no-op
    h.scroll.measure();
    expect(h.el.scrollTop).toBe(600);
    expect(h.bottom()).toBe(false);
  });
  test("pin() jumps to the tail and follows again", () => {
    const h = harness();
    h.scroll.detach();
    h.el.scrollHeight = 4000;
    h.scroll.pin();
    h.flush();
    expect(h.el.scrollTop).toBe(3600);
    expect(h.bottom()).toBe(true);
    h.el.scrollHeight += 200;
    h.scroll.schedule(); // streaming keeps following after an explicit pin
    h.flush();
    expect(h.el.scrollTop).toBe(3800);
  });
  test("detach() cancels an explicit jump queued before the gesture", () => {
    const h = harness();
    h.scroll.pin();
    h.scroll.detach();
    h.flush();
    expect(h.el.scrollTop).toBe(600);
  });
  test("idle layout changes and queued streaming frames never move the reader", () => {
    const h = harness();
    h.el.scrollHeight = 4000;
    h.scroll.schedule();
    h.run(false);
    h.flush();
    h.scroll.schedule();
    expect(h.el.scrollTop).toBe(600);
    expect(h.frames()).toBe(1);
    h.scroll.schedule(true); // explicit jump remains available outside a task
    h.flush();
    expect(h.el.scrollTop).toBe(3600);
  });
  test("a session switch cancels callbacks belonging to the previous transcript", () => {
    const h = harness();
    h.scroll.schedule(true);
    h.scroll.reset();
    h.el.scrollHeight = 10000;
    h.flush();
    expect(h.el.scrollTop).toBe(600);
  });
});

describe("Indirect Code toolSummary", () => {
  test("defensively handles question tool arguments of any shape", () => {
    // Array of objects with header
    expect(toolSummary({
      call: { type: "tool_call", toolId: "1", toolName: "question", toolArgs: JSON.stringify({ questions: [{ header: "Confirmation", question: "Proceed?" }] }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Confirmation" });

    // Completed question shows "Asked"
    expect(toolSummary({
      call: { type: "tool_call", toolId: "1", toolName: "question", toolArgs: JSON.stringify({ questions: [{ header: "Confirmation", question: "Proceed?" }] }) },
      result: { type: "tool_result", toolId: "1", toolResult: "yes" }
    })).toEqual({ icon: "iconoven:message", verb: "Asked", target: "Confirmation" });

    // String questions field (caused the previous TypeError: (n.questions || []).map is not a function)
    expect(toolSummary({
      call: { type: "tool_call", toolId: "2", toolName: "question", toolArgs: JSON.stringify({ questions: "How should I structure this?" }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "How should I structure this?" });

    // Singular question field as string
    expect(toolSummary({
      call: { type: "tool_call", toolId: "3", toolName: "question", toolArgs: JSON.stringify({ question: "Do you agree?" }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Do you agree?" });

    // Single object (not array)
    expect(toolSummary({
      call: { type: "tool_call", toolId: "4", toolName: "question", toolArgs: JSON.stringify({ questions: { header: "Design", question: "Pick one" } }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Design" });

    // Array of strings
    expect(toolSummary({
      call: { type: "tool_call", toolId: "5", toolName: "question", toolArgs: JSON.stringify({ questions: ["First choice", "Second choice"] }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "First choice · Second choice" });

    // Array of objects without header (uses question text)
    expect(toolSummary({
      call: { type: "tool_call", toolId: "6", toolName: "question", toolArgs: JSON.stringify({ questions: [{ question: "Is this correct?" }] }) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Is this correct?" });

    // Stringified JSON questions field (parses inner JSON and extracts header)
    expect(toolSummary({
      call: { type: "tool_call", toolId: "10", toolName: "question", toolArgs: JSON.stringify({ questions: JSON.stringify([{ header: "File", question: "Which file?", options: [] }]) }) },
      result: { type: "tool_result", toolId: "10", toolResult: "ok" }
    })).toEqual({ icon: "iconoven:message", verb: "Asked", target: "File" });

    // Truncated / malformed inner JSON string falls back cleanly to "Questions" (never raw JSON)
    expect(toolSummary({
      call: { type: "tool_call", toolId: "11", toolName: "question", toolArgs: JSON.stringify({ questions: '[{"header": "File", "options": [{"label": ' }) },
      result: { type: "tool_result", toolId: "11", toolResult: "ok" }
    })).toEqual({ icon: "iconoven:message", verb: "Asked", target: "Questions" });

    // Top-level array of questions
    expect(toolSummary({
      call: { type: "tool_call", toolId: "12", toolName: "question", toolArgs: JSON.stringify([{ header: "Destination", question: "Which folder?" }]) }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Destination" });

    // Empty or malformed arguments
    expect(toolSummary({
      call: { type: "tool_call", toolId: "7", toolName: "question", toolArgs: "{}" }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Questions" });

    expect(toolSummary({
      call: { type: "tool_call", toolId: "8", toolName: "question", toolArgs: "invalid json {" }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Questions" });

    expect(toolSummary({
      call: { type: "tool_call", toolId: "9", toolName: "question" }
    })).toEqual({ icon: "iconoven:message", verb: "Asking", target: "Questions" });
  });
  test("summarizes run_code code calls", () => {
    // Code mode shows the first meaningful line (skips blanks/comments).
    expect(toolSummary({
      call: { type: "tool_call", toolId: "p1", toolName: "run_code", toolArgs: JSON.stringify({ code: "// calc\n\nconsole.log(45)" }) }
    })).toEqual({ icon: "mdi:language-javascript", verb: "Ran", target: "console.log(45)" });
    // Empty code falls back to a clean placeholder (never blank).
    expect(toolSummary({
      call: { type: "tool_call", toolId: "p3", toolName: "run_code", toolArgs: "{}" }
    })).toEqual({ icon: "mdi:language-javascript", verb: "Ran", target: "snippet" });
    // Exit footers parse for duration, same as bash.
    expect(terminalPresentation("ok\n[exit 0]  Took 0.1s")).toEqual({ output: "ok", durationMs: 100 });
  });
  test("summarizes search/inspect/edit calls", () => {
    expect(toolSummary({
      call: { type: "tool_call", toolId: "s1", toolName: "search", toolArgs: JSON.stringify({ pattern: "from \"../", path: "web/src" }) }
    })).toEqual({ icon: "iconoven:search", verb: "Searching", target: "from \"../ in src" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "s2", toolName: "search", toolArgs: JSON.stringify({ pattern: "foo\\d" }) }
    })).toEqual({ icon: "iconoven:search", verb: "Searching", target: "foo\\d" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "i1", toolName: "inspect", toolArgs: JSON.stringify({ path: "server/routes" }) }
    })).toEqual({ icon: "iconoven:folder-tree", verb: "Inspecting", target: "server/routes" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "i2", toolName: "inspect", toolArgs: "{}" }
    })).toEqual({ icon: "iconoven:folder-tree", verb: "Inspecting", target: "workspace" });
    // Verb/target come from the details.dry_run flag (a planned/approved edit),
    // never from an argument the model could send.
    expect(toolSummary({
      call: { type: "tool_call", toolId: "e1", toolName: "edit", toolArgs: JSON.stringify({ edits: [{ file: "a.ts", old: "x", new: "y" }] }) },
      result: { type: "tool_result", toolId: "e1", toolDetails: { dry_run: true } },
    })).toEqual({ icon: "iconoven:file-diff", verb: "Preview edit", target: "a.ts" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "e2", toolName: "edit", toolArgs: JSON.stringify({ edits: [{ file: "a.ts", old: "x", new: "y" }] }) },
      result: { type: "tool_result", toolId: "e2", toolDetails: { dry_run: false } },
    })).toEqual({ icon: "iconoven:file-diff", verb: "Edited", target: "a.ts" });
  });
  test("summarizes web_search and fetch_url calls", () => {
    expect(toolSummary({
      call: { type: "tool_call", toolId: "w1", toolName: "web_search", toolArgs: JSON.stringify({ query: "golang html parser" }) }
    })).toEqual({ icon: "iconoven:globe", verb: "Searching web", target: "golang html parser" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "w1b", toolName: "web_search", toolArgs: JSON.stringify({ query: "asyncio", allowed_domains: ["https://www.docs.python.org/3/", "github.com"] }) }
    })).toEqual({ icon: "iconoven:globe", verb: "Searching web", target: "asyncio (docs.python.org, github.com)" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "w1c", toolName: "web_search", toolArgs: JSON.stringify({ query: "asyncio", allowed_domains: ["docs.python.org", "github.com", "peps.python.org"] }) }
    })).toEqual({ icon: "iconoven:globe", verb: "Searching web", target: "asyncio (docs.python.org +2)" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "w2", toolName: "fetch_url", toolArgs: JSON.stringify({ url: "https://www.example.com/post?q=1" }) }
    })).toEqual({ icon: "iconoven:link", verb: "Fetching", target: "example.com" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "w3", toolName: "fetch_url", toolArgs: "{}" }
    })).toEqual({ icon: "iconoven:link", verb: "Fetching", target: "url" });
  });
});


describe("Indirect Code tool segments", () => {
  const unit = (name: string, id: string): ToolUnit => ({
    call: { type: "tool_call", toolId: id, toolName: name, toolArgs: "{}" },
  });
  test("chunks long runs into five without moving earlier calls when appending", () => {
    const units = Array.from({length:50}, (_,i) => unit(i % 2 ? "run_code" : "bash", String(i)));
    expect(partitionToolSegs(units).map((s) => s.kind === "group" ? s.units.length : 1)).toEqual(Array(10).fill(5));
    expect(partitionToolSegs(units.slice(0, 6)).map((s) => s.kind === "group" ? s.units.length : 1)).toEqual([5, 1]);
    expect(partitionToolSegs([...units, unit("bash", "50")]).slice(0, 10)).toEqual(partitionToolSegs(units));
  });
  test("groups consecutive explore/command runs of 2+, keeps singles flat", () => {
    const segs = partitionToolSegs([unit("read", "a"), unit("glob", "b"), unit("edit", "c"), unit("bash", "d")]);
    expect(segs.length).toBe(3);
    expect(segs[0]).toEqual({ kind: "group", cat: "explore", units: [unit("read", "a"), unit("glob", "b")] });
    expect(segs[1]).toEqual({ kind: "unit", unit: unit("edit", "c"), idx: 2 });
    expect(segs[2]).toEqual({ kind: "unit", unit: unit("bash", "d"), idx: 3 });
  });
  test("splits on category change and non-groupable tools", () => {
    const segs = partitionToolSegs([unit("bash", "a"), unit("bash", "b"), unit("read", "c"), unit("read", "d"), unit("read", "e")]);
    expect(segs.length).toBe(2);
    expect(segs[0]).toEqual({ kind: "group", cat: "command", units: [unit("bash", "a"), unit("bash", "b")] });
    expect(segs[1]).toEqual({ kind: "group", cat: "explore", units: [unit("read", "c"), unit("read", "d"), unit("read", "e")] });
  });
  test("empty input yields no segments", () => {
    expect(partitionToolSegs([])).toEqual([]);
  });
});

describe("Indirect Code transcript updaters", () => {
  const asst = (blocks: ChatMessage["blocks"], extra?: Partial<ChatMessage>): ChatMessage => ({
    id: "a1", role: "assistant", blocks, time: 0, ...extra,
  });
  test("appendTextDelta merges into trailing text or opens blocks", () => {
    expect(appendTextDelta([asst([{ type: "text", text: "hi" }])], "!")[0].blocks).toEqual([{ type: "text", text: "hi!" }]);
    const afterTool = appendTextDelta([asst([{ type: "tool_call", toolId: "t", toolName: "bash", toolArgs: "" }])], "x");
    expect(afterTool[0].blocks.length).toBe(2);
    expect(appendTextDelta([], "x")[0].role).toBe("assistant");
  });
  test("appendReasoningDelta merges panels and keeps them on top", () => {
    const merged = appendReasoningDelta(
      [asst([{ type: "text", text: "done" }, { type: "reasoning", reasoning: "a" }])], "b");
    expect(merged[0].blocks[0]).toEqual({ type: "reasoning", reasoning: "ab" });
    const fresh = appendReasoningDelta([asst([{ type: "text", text: "done" }])], "b");
    expect(fresh[0].blocks[0]).toEqual({ type: "reasoning", reasoning: "b" });
  });
  test("stampDuration lands on thought-bearing messages, never mints 0s", () => {
    const thought = asst([{ type: "reasoning", reasoning: "hmm" }]);
    const empty = asst([], { id: "a2" });
    const stamped = stampDuration([thought, empty], 3);
    expect(stamped[0].thinkingDuration).toBe(3);
    expect(stamped[1].thinkingDuration).toBeUndefined();
    expect(stampDuration([thought], 0)[0].thinkingDuration).toBe(1);
    expect(stampDuration([empty], 5)[0].thinkingDuration).toBeUndefined();
    expect(stampDuration([], 5)).toEqual([]);
  });
  test("upsertToolCall finalizes pre-created cards, appends otherwise", () => {
    const pre = [asst([{ type: "tool_call", toolId: "t", toolName: "", toolArgs: "" }])];
    const done = upsertToolCall(pre, "t", "bash", { command: "ls" });
    expect(done[0].blocks[0].toolName).toBe("bash");
    expect(done[0].blocks[0].toolArgs).toContain("ls");
    const added = upsertToolCall([asst([{ type: "text", text: "x" }])], "u", "read", { path: "f" });
    expect(added[0].blocks.length).toBe(2);
    expect(appendToolArgsDelta(pre, "missing", "zzz")).toBe(pre);
  });
  test("appendToolResult carries duration only with startedAt", () => {
    const withStart = appendToolResult([], "t", "ok", false, 100, 5)[0].blocks[0];
    expect(withStart.toolDurationMs).toBe(5);
    const withoutStart = appendToolResult([], "t", "ok")[0].blocks[0];
    expect(withoutStart.toolDurationMs).toBeUndefined();
  });
  test("cutTail drops messages past the raw keep index", () => {
    const list = [asst([], { srcIdx: 1 }), asst([], { srcIdx: 3 }), asst([], { srcIdx: 5 })];
    expect(cutTail(list, 3).length).toBe(2);
    expect(cutTail(list, 9)).toBe(list);
  });
  test("mergeUsage keeps previous buckets when the payload omits them", () => {
    const prev = { s: { inTok: 1, outTok: 2, cacheTok: 3, reasoningTok: 4, costUsd: 5 } };
    const next = mergeUsage(prev, "s", { output_tokens: 9 }, null);
    // cacheTok is a kept bucket like inTok/reasoningTok/cost*: a payload with
    // NO cache fields at all must not zero it (only explicit zeros do).
    expect(next.s).toEqual({ inTok: 1, outTok: 9, cacheTok: 3, reasoningTok: 4, costUsd: 5, costInUsd: 0, costCacheUsd: 0, costOutUsd: 0 });
    const split = mergeUsage(prev, "s", { output_tokens: 9, cost_input_usd: 0.1, cost_cache_usd: 0.2, cost_output_usd: 0.3 }, null);
    expect(split.s).toMatchObject({ costInUsd: 0.1, costCacheUsd: 0.2, costOutUsd: 0.3 });
    expect(mergeUsage(prev, "", {}, null)).toBe(prev);
  });
  test("normalizeSessionMessages hoists tool results and drops image mirrors", () => {
    const raw = [
      { role: "user", content: [{ type: "text", text: "hi" }] },
      { role: "assistant", content: [{ type: "tool_use", id: "t", name: "read", input: {} }] },
      { role: "user", content: [{ type: "tool_result", tool_use_id: "t", content: "bytes" }] },
    ];
    const out = normalizeSessionMessages(raw);
    expect(out.map((m) => m.role)).toEqual(["user", "assistant"]);
    expect(out[1].blocks.some((b) => b.type === "tool_result")).toBe(true);
    expect(out[1].srcIdx).toBe(1);
  });
  test("normalizeSessionMessages carries wire turnIndex as metadata", () => {
    const raw = [
      { role: "user", turnIndex: 7, content: [{ type: "text", text: "hi" }] },
      { role: "assistant", turnIndex: 7, content: [{ type: "text", text: "yo" }] },
      { role: "tool", turnIndex: 7, content: [{ type: "tool_result", tool_use_id: "t", content: "bytes" }] },
      { role: "user", content: [{ type: "text", text: "old" }] },
    ];
    const out = normalizeSessionMessages(raw);
    expect(out.map((m) => m.turnIndex)).toEqual([7, 7, undefined]);
  });
  test("normalizeSessionMessages carries daemon turn_ms as turnDurationMs", () => {
    const raw = [
      { role: "user", turnIndex: 3, content: [{ type: "text", text: "hi" }] },
      { role: "assistant", turnIndex: 3, meta: { turn_ms: "83000" }, content: [{ type: "text", text: "yo" }] },
      { role: "assistant", turnIndex: 4, content: [{ type: "text", text: "new" }] },
    ];
    const out = normalizeSessionMessages(raw);
    expect(out[1].turnDurationMs).toBe(83000);
    expect(out[0].turnDurationMs).toBeUndefined();
    expect(out[2].turnDurationMs).toBeUndefined();
  });
  test("finishTurn closes open turns, keeps the rest", () => {
    const open = finishTurn({ startedAt: 1, status: "running" });
    expect(open?.status).toBe("completed");
    expect(typeof open?.endedAt).toBe("number");
    expect(finishTurn({ startedAt: 1, endedAt: 2, status: "completed" })?.endedAt).toBe(2);
    expect(finishTurn(null)).toBeNull();
  });
});

describe("Indirect Code daemon protocol", () => {
  test("accepts envelopes with type or numeric id, rejects the rest", () => {
    expect(parseDaemonMessage({ type: "notice", message: "hi" })).toEqual({ type: "notice", message: "hi" });
    expect(parseDaemonMessage({ id: 7, hostId: "h", items: [] })).toEqual({ id: 7, hostId: "h", items: [] });
    expect(parseDaemonMessage(null)).toBeNull();
    expect(parseDaemonMessage("ping")).toBeNull();
    expect(parseDaemonMessage({})).toBeNull();
    expect(parseDaemonMessage([])).toBeNull();
  });
});

describe("Indirect Code turn balloons anchoring", () => {
  test("isTurnStartMessage identifies turn initiation correctly", () => {
    const defaultUser: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "hi" }] };
    expect(isTurnStartMessage(defaultUser)).toBe(true);

    const explicitStart: ChatMessage = { id: "u2", role: "user", blocks: [], isTurnStart: true };
    expect(isTurnStartMessage(explicitStart)).toBe(true);

    const midTurnUser: ChatMessage = { id: "u3", role: "user", blocks: [], midTurn: true };
    expect(isTurnStartMessage(midTurnUser)).toBe(false);

    const explicitNonStart: ChatMessage = { id: "u4", role: "user", blocks: [], isTurnStart: false };
    expect(isTurnStartMessage(explicitNonStart)).toBe(false);

    const asstMsg: ChatMessage = { id: "a1", role: "assistant", blocks: [] };
    expect(isTurnStartMessage(asstMsg)).toBe(false);

    const toolMsg: ChatMessage = { id: "t1", role: "tool", blocks: [] };
    expect(isTurnStartMessage(toolMsg)).toBe(false);
  });

  test("anchors turn 1 balloon to turn 1 last block and does not jump when turn 2 starts", () => {
    const user1: ChatMessage = { id: "user_1", role: "user", blocks: [{ type: "text", text: "turn 1 prompt" }] };
    const asst1: ChatMessage = { id: "asst_1", role: "assistant", blocks: [{ type: "text", text: "turn 1 response" }] };

    const blocks1 = buildRenderBlocks([user1, asst1]).map((b) => ({ ...b, id: b.msg.id }));
    const balloon1: TurnBalloon = { turnIndex: 1, files: [{ path: "fileA.ts", status: "modified" }] };

    // Turn 1 complete: balloon is on asst_1 (the last block of turn 1)
    const map1 = mapBalloonsToBlocks(blocks1, [balloon1]);
    expect(map1.get("user_1")).toBeUndefined();
    expect(map1.get("asst_1")?.map((b) => b.turnIndex)).toEqual([1]);

    // Turn 2 user prompt arrives: balloon 1 MUST stay anchored to asst_1 (above user_2)
    const user2: ChatMessage = { id: "user_2", role: "user", blocks: [{ type: "text", text: "turn 2 prompt" }] };
    const blocks2 = buildRenderBlocks([user1, asst1, user2]).map((b) => ({ ...b, id: b.msg.id }));

    const map2 = mapBalloonsToBlocks(blocks2, [balloon1]);
    expect(map2.get("asst_1")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(map2.get("user_2")).toBeUndefined();

    // Turn 2 finishes: balloon 2 is on asst_2 (the last block of turn 2)
    const asst2: ChatMessage = { id: "asst_2", role: "assistant", blocks: [{ type: "text", text: "turn 2 response" }] };
    const blocks3 = buildRenderBlocks([user1, asst1, user2, asst2]).map((b) => ({ ...b, id: b.msg.id }));
    const balloon2: TurnBalloon = { turnIndex: 2, files: [{ path: "fileB.ts", status: "new" }] };

    const map3 = mapBalloonsToBlocks(blocks3, [balloon1, balloon2]);
    expect(map3.get("asst_1")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(map3.get("asst_2")?.map((b) => b.turnIndex)).toEqual([2]);

    // Turn 3 begins: both balloons stay on their respective turns!
    const user3: ChatMessage = { id: "user_3", role: "user", blocks: [{ type: "text", text: "turn 3 prompt" }] };
    const blocks4 = buildRenderBlocks([user1, asst1, user2, asst2, user3]).map((b) => ({ ...b, id: b.msg.id }));

    const map4 = mapBalloonsToBlocks(blocks4, [balloon1, balloon2]);
    expect(map4.get("asst_1")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(map4.get("asst_2")?.map((b) => b.turnIndex)).toEqual([2]);
    expect(map4.get("user_3")).toBeUndefined();
  });

  test("anchors balloons correctly when a turn has multiple assistant blocks or series", () => {
    const user1: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "p1" }] };
    const tool1: ChatMessage = { id: "t1", role: "assistant", blocks: [{ type: "tool_call", toolId: "call1", toolName: "bash" }] };
    const text1: ChatMessage = { id: "a1", role: "assistant", blocks: [{ type: "text", text: "done" }] };

    const blocks = buildRenderBlocks([user1, tool1, text1]).map((b) => ({ ...b, id: b.msg.id }));
    expect(blocks.length).toBe(2); // user1, unified balloon (tool series t1 + closing text a1)

    const balloon: TurnBalloon = { turnIndex: 1, files: [{ path: "test.ts", status: "modified" }] };
    const map = mapBalloonsToBlocks(blocks, [balloon]);

    // Must attach to the final block of turn 1 (the unified balloon led by t1)
    expect(map.get("t1")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(map.get("u1")).toBeUndefined();
  });

  test("anchors live balloons to active turn and deduplicates when finished", () => {
    const user1: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "p1" }] };
    const asst1: ChatMessage = { id: "a1", role: "assistant", blocks: [{ type: "text", text: "r1" }] };
    const user2: ChatMessage = { id: "u2", role: "user", blocks: [{ type: "text", text: "p2" }] };
    const asst2: ChatMessage = { id: "a2", role: "assistant", blocks: [{ type: "text", text: "r2" }] };

    const blocks = buildRenderBlocks([user1, asst1, user2, asst2]).map((b) => ({ ...b, id: b.msg.id }));
    // Turn 1 finished; Turn 2 is running live with changes
    const liveBalloons: TurnBalloon[] = [
      { turnIndex: 1, files: [{ path: "a.ts", status: "modified" }], live: false },
      { turnIndex: 2, files: [{ path: "b.ts", status: "new" }], live: true },
    ];

    const mapLive = mapBalloonsToBlocks(blocks, liveBalloons);
    expect(mapLive.get("a1")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(mapLive.get("a2")?.map((b) => b.turnIndex)).toEqual([2]);
    expect(mapLive.get("a2")?.[0].live).toBe(true);

    // When Turn 2 finishes, persistent balloon (live: false) replaces live balloon
    const finishedBalloons: TurnBalloon[] = [
      { turnIndex: 1, files: [{ path: "a.ts", status: "modified" }], live: false },
      { turnIndex: 2, files: [{ path: "b.ts", status: "new" }], live: true },
      { turnIndex: 2, files: [{ path: "b.ts", status: "new" }], live: false },
    ];
    const mapFinished = mapBalloonsToBlocks(blocks, finishedBalloons);
    expect(mapFinished.get("a2")?.length).toBe(1);
    expect(mapFinished.get("a2")?.[0].live).toBe(false);
  });

  test("ignores balloons with no files", () => {
    const user1: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "p1" }] };
    const asst1: ChatMessage = { id: "a1", role: "assistant", blocks: [{ type: "text", text: "r1" }] };
    const blocks = buildRenderBlocks([user1, asst1]).map((b) => ({ ...b, id: b.msg.id }));

    const emptyBalloons: TurnBalloon[] = [{ turnIndex: 1, files: [] }];
    const map = mapBalloonsToBlocks(blocks, emptyBalloons);
    expect(map.size).toBe(0);
  });

  test("handles mid-turn user messages without splitting the turn", () => {
    const user1: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "start" }] };
    const asst1: ChatMessage = { id: "a1", role: "assistant", blocks: [{ type: "text", text: "working" }] };
    const midUser: ChatMessage = { id: "u_mid", role: "user", blocks: [{ type: "text", text: "extra info" }], midTurn: true };
    const asst2: ChatMessage = { id: "a2", role: "assistant", blocks: [{ type: "text", text: "finished" }] };

    const blocks = buildRenderBlocks([user1, asst1, midUser, asst2]).map((b) => ({ ...b, id: b.msg.id }));
    const balloon1: TurnBalloon = { turnIndex: 1, files: [{ path: "c.ts", status: "modified" }] };

    const map = mapBalloonsToBlocks(blocks, [balloon1]);
    // The balloon belongs to Turn 1, so it anchors to a2 (the last block of Turn 1)
    expect(map.get("a2")?.map((b) => b.turnIndex)).toEqual([1]);
    expect(map.get("u_mid")).toBeUndefined();
    expect(map.get("a1")).toBeUndefined();
  });
});


describe("Tool mini-UI parsers", () => {
  test("parseInspectTree reads the daemon tree format", () => {
    const raw = "./ (6 entries)\n    bin/\n    cmd/\n[M] main.go (38B, 4 lines)\n      helper.ts (2B, 1 lines)\n";
    const t = parseInspectTree(raw);
    expect(t?.scope).toBe("./");
    expect(t?.count).toBe(6);
    expect(t?.entries.length).toBe(4);
    expect(t?.entries[0]).toMatchObject({ depth: 0, name: "bin", isDir: true, flag: "" });
    expect(t?.entries[2]).toMatchObject({ depth: 0, name: "main.go", isDir: false, flag: "M", size: "38B", lines: 4 });
    expect(t?.entries[3]).toMatchObject({ depth: 1, name: "helper.ts", flag: "" });
  });

  test("parseInspectTree handles capped headers and single files", () => {
    const capped = parseInspectTree("src/ (200 entries, capped at 200)\n    a.ts (1B, 1 lines)\n");
    expect(capped?.capped).toBe(200);
    const single = parseInspectTree("[A]   src/util.go (64B, 6 lines)\n");
    expect(single?.count).toBe(1);
    expect(single?.entries[0]).toMatchObject({ depth: 0, name: "src/util.go", flag: "A", size: "64B", lines: 6 });
    expect(parseInspectTree("garbage without structure")).toBeNull();
  });

  test("parseInspectTree reads mtimes and aggregated dir sizes", () => {
    const raw = "./ (3 entries)\n    sub/ (10B, 2026-09-16 10:00)\n    a.txt (8B, 2 lines, 2026-09-16 10:01)\n";
    const t = parseInspectTree(raw);
    expect(t?.entries[0]).toMatchObject({ name: "sub", isDir: true, size: "10B", mtime: "2026-09-16 10:00" });
    expect(t?.entries[1]).toMatchObject({ name: "a.txt", size: "8B", lines: 2, mtime: "2026-09-16 10:01" });
  });

  test("parseGlobList reads file lists and truncation", () => {
    expect(parseGlobList("No files matched the pattern.")).toMatchObject({ none: true, files: [] });
    const g = parseGlobList("g/a.ts\ng/b.ts\n\n(Truncated: showing first 500 matches)");
    expect(g).toMatchObject({ none: false, truncated: true, files: ["g/a.ts", "g/b.ts"] });
    expect(parseGlobList("")).toBeNull();
  });

  test("parseEditResults keeps windows drive letters out of the error split", () => {
    // Daemon header: `✓ C:/work/TAP/src/foo.ts (2 matches)` — the `C:`
    // colon is a drive letter, not the `path: message` error separator.
    const applied = parseEditResults("APPLIED.\n\n✓ C:/work/TAP/src/foo.ts (2 matches)\n1:+const x = 1");
    expect(applied).toHaveLength(1);
    expect(applied[0]).toMatchObject({ file: "C:/work/TAP/src/foo.ts", status: "applied", matches: 2 });
    const backslash = parseEditResults("APPLIED.\n\n✓ C:\\work\\TAP\\src\\foo.ts (1 match)\n1:+x");
    expect(backslash).toHaveLength(1);
    expect(backslash[0]).toMatchObject({ file: "C:\\work\\TAP\\src\\foo.ts", status: "applied", matches: 1 });
    // A real error (`path: message`, colon + space) still splits.
    const failed = parseEditResults("✗ src/foo.ts: old_text not found");
    expect(failed).toHaveLength(1);
    expect(failed[0]).toMatchObject({ file: "src/foo.ts", status: "error", error: "old_text not found" });
  });

  test("parseQuestionQA joins questions with recorded answers", () => {
    const args = {
      questions: [
        { header: "Theme", question: "Pick one", options: [{ label: "dark" }, { label: "light", description: "Bright" }], multiple: false },
        { header: "Scope", question: "Pick many", options: [{ label: "a" }, { label: "b" }], multiple: true },
      ],
    };
    const items = parseQuestionQA(args, JSON.stringify({ answers: [["dark"], ["a", "custom thing"]] }), undefined);
    expect(items.length).toBe(2);
    expect(items[0].answers).toEqual(["dark"]);
    expect(items[1]).toMatchObject({ multiple: true, answers: ["a", "custom thing"] });
    // Pending (no result yet) yields empty answers.
    expect(parseQuestionQA(args, "", undefined)[0].answers).toEqual([]);
    // Singular question field still parses.
    expect(parseQuestionQA({ question: "Do you agree?" }, "", undefined)[0].question).toBe("Do you agree?");
  });
});

describe("collapseCwd", () => {

  test("handles trailing slashes, windows separators and degenerate cwd", () => {
    expect(collapseCwd("cd /a/b && make", "/a/b/")).toBe("make");
    expect(collapseCwd("cd C:\\work\\TAP && build", "C:\\work\\TAP")).toBe("build");
    expect(collapseCwd("echo hi", "")).toBe("echo hi");
    expect(collapseCwd("ls /", "/")).toBe("ls /");
  });

  test("strips a redundant leading cd . && left by the collapse", () => {
    expect(collapseCwd("cd /proj && bun run dev", "/proj")).toBe("bun run dev");
    expect(collapseCwd("cd /proj && cd /proj/sub && make", "/proj")).toBe("cd ./sub && make");
    expect(collapseCwd("  cd . && echo hi", "/proj")).toBe("echo hi");
    // A cd into a DIFFERENT directory is meaningful: keep it.
    expect(collapseCwd("cd /other && ls", "/proj")).toBe("cd /other && ls");
    // Windows compares case-insensitively: casing drift must still collapse.
    expect(collapseCwd("cd c:\\work\\tap && build", "C:\\Work\\TAP")).toBe("build");
    expect(collapseCwd("cd C:/WORK/TAP && build", "c:\\work\\tap")).toBe("build");
  });

  test("compares remote paths across separator and case styles", () => {
    expect(sameRemotePath("C:\\work\\TAP", "c:/work/tap")).toBe(true);
    expect(sameRemotePath("\\\\server\\share\\dir", "//server/share/dir")).toBe(true);
    expect(sameRemotePath("/home/user/TAP", "/home/user/tap")).toBe(false);
    expect(sameRemotePath("/home/user", "/home/user")).toBe(true);
    expect(sameRemotePath("", "/home/user")).toBe(false);
  });
});

describe("pairing modal visibility", () => {
  test("silent token generation fills the card without popping the modal", async () => {
    const prevLocalStorageDesc = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
    const store = new Map<string, string>();
    (globalThis as any).localStorage ??= {
      getItem: (k: string) => (store.has(k) ? store.get(k)! : null),
      setItem: (k: string, v: string) => void store.set(k, String(v)),
      removeItem: (k: string) => void store.delete(k),
    };
    const realFetch = globalThis.fetch;
    (globalThis as any).fetch = async () =>
      new Response(JSON.stringify({ connectUrl: "http://x/pair/abc" }), { status: 200 });
    try {
      const { createModals } = await import("../web/src/indirect-code/hooks/useModals");
      const toasts: string[] = [];
      const modals = createModals({ toast: (m) => void toasts.push(m) });
      await modals.generatePairingToken({ silent: true });
      expect(modals.pairingData()).toMatchObject({ connectUrl: "http://x/pair/abc" });
      expect(modals.showPairModal()).toBe(false);

      await modals.generatePairingToken();
      expect(modals.showPairModal()).toBe(true);
      expect(toasts).toEqual([]);
    } finally {
      globalThis.fetch = realFetch;
      if (prevLocalStorageDesc) {
        Object.defineProperty(globalThis, "localStorage", prevLocalStorageDesc);
      } else {
        delete (globalThis as Record<string, unknown>).localStorage;
      }
    }
  });
});

describe("ghost session display guards", () => {
  test("timeAgo never renders epoch-scale day counts", async () => {
    const { timeAgo } = await import("../web/src/indirect-code/utils/format");
    expect(timeAgo(0)).toBe("—");
    expect(timeAgo(-5)).toBe("—");
    expect(timeAgo(NaN)).toBe("—");
    expect(timeAgo(Date.now() - 60000)).toBe("1m");
  });
});

describe("unified diff parsing (edit results and turn-change balloons)", () => {
  test("parses daemon-numbered edit rows and plain unified markers", async () => {
    const { parseDiffLine } = await import("../web/src/indirect-code/utils/diffLines");

    // Edit-tool format: "<number>:[ +-]<code>"
    expect(parseDiffLine("12:+const x = 1;")).toEqual({
      lineNum: "12", marker: "+", code: "const x = 1;", kind: "add",
    });
    expect(parseDiffLine("13:-old line")).toEqual({
      lineNum: "13", marker: "-", code: "old line", kind: "del",
    });
    expect(parseDiffLine("14: kept context")).toEqual({
      lineNum: "14", marker: " ", code: "kept context", kind: "context",
    });
    // Numbered row without a marker (read/write output) stays plain context.
    expect(parseDiffLine("7:plain numbered line")).toEqual({
      lineNum: "7", marker: "", code: "plain numbered line", kind: "context",
    });

    // Plain unified markers without numbers.
    expect(parseDiffLine("+added")).toEqual({ lineNum: "", marker: "+", code: "added", kind: "add" });
    expect(parseDiffLine("-removed")).toEqual({ lineNum: "", marker: "-", code: "removed", kind: "del" });
    expect(parseDiffLine(" unchanged")).toEqual({ lineNum: "", marker: " ", code: "unchanged", kind: "context" });
    expect(parseDiffLine("no marker at all")).toEqual({
      lineNum: "", marker: "", code: "no marker at all", kind: "context",
    });

    // Headers and hunk markers.
    expect(parseDiffLine("--- a/f.txt").kind).toBe("header");
    expect(parseDiffLine("+++ b/f.txt").kind).toBe("header");
    expect(parseDiffLine("@@ -1,3 +1,4 @@").kind).toBe("ellipsis");
    expect(parseDiffLine("...").kind).toBe("ellipsis");
  });

  test("derives line numbers from @@ hunk headers for balloon diffs", async () => {
    const { deriveDualLineNumbers, diffRows } = await import("../web/src/indirect-code/utils/diffLines");
    const primaryLineNums = (text: string) => deriveDualLineNumbers(text)?.map((d) => d.lineNum) ?? null;

    const unified = [
      "--- src/app.ts",
      "+++ src/app.ts",
      "@@ -10,7 +10,7 @@ function main() {",
      "   ctx = 1;",
      "-  old = 2;",
      "+  neu = 2;",
      "   tail = 3;",
      "@@ -40,3 +40,4 @@",
      "+  fresh = 4;",
      "   more = 5;",
      "-  gone = 6;",
    ].join("\n");

    expect(primaryLineNums(unified)).toEqual([
      "", "10", "11", "11", "12", "", "40", "40", "41",
    ]);

    // diffRows attaches the derived numbers and drops file headers.
    const rows = diffRows(unified);
    expect(rows.map((r) => r.code)).not.toContain("+++ src/app.ts");
    expect(rows.map((r) => r.lineNum)).toEqual([
      "", "10", "11", "11", "12", "", "40", "40", "41",
    ]);
    expect(rows.map((r) => r.kind)).toEqual([
      "ellipsis", "context", "del", "add", "context", "ellipsis", "add", "context", "del",
    ]);

    // New-file diffs (@@ -0,0 +1,N @@) count context from the new side.
    expect(primaryLineNums("@@ -0,0 +1,3 @@\n+first\n+second\n+third")).toEqual([
      "", "1", "2", "3",
    ]);

    // Trailing newline does not produce phantom empty line or fake line number.
    expect(primaryLineNums(unified + "\n")).toEqual(primaryLineNums(unified));
    expect(diffRows(unified + "\n")).toEqual(rows);

    // No @@ headers (edit-tool numbered format) -> null, numbers kept as parsed.
    expect(primaryLineNums("12:+const x = 1;\n13:-old")).toBeNull();
  });

  test("diffRows strips the daemon line-prefix notice", async () => {
    const { diffRows } = await import("../web/src/indirect-code/utils/diffLines");
    const rows = diffRows(
      '[Note: The line prefix "12:" is for line identification only and is not part of the file content.]\n12:+const x = 1;',
    );
    expect(rows).toHaveLength(1);
    expect(rows[0]).toEqual({ lineNum: "12", marker: "+", code: "const x = 1;", kind: "add" });
  });
});

describe("balloon tail cuts", () => {
  test("dropAbove removes balloons anchored past the kept prefix", async () => {
    const { createTurnChanges } = await import("../web/src/indirect-code/hooks/useTurnChanges");
    const tc = createTurnChanges({ send: () => {}, getSessionId: () => "s", toast: () => {} });
    tc.applySnapshot({ fileBalloons: [
      { turnIndex: 1, messageIndex: 2, files: [{ path: "a" }] },
      { turnIndex: 2, messageIndex: 4, files: [{ path: "b" }] },
      { turnIndex: 3, files: [{ path: "c" }] },
    ] });
    expect(tc.balloons().map((b) => b.turnIndex)).toEqual([1, 2, 3]);
    tc.dropAbove(2);
    // Turn 2 (anchored at 4) drops; unanchored turn 3 stays.
    expect(tc.balloons().map((b) => b.turnIndex)).toEqual([1, 3]);
    tc.dropAbove(0);
    expect(tc.balloons().map((b) => b.turnIndex)).toEqual([3]);
  });

  test("a refresh reply without a live half keeps the floating live balloon", async () => {
    const { createTurnChanges } = await import("../web/src/indirect-code/hooks/useTurnChanges");
    const tc = createTurnChanges({ send: () => {}, getSessionId: () => "s", toast: () => {} });
    // Live balloon of the running turn (from turn_file_changes live=true).
    tc.noteBalloon({ turnIndex: 5, files: [{ path: "a.ts" }] }, true);
    expect(tc.balloons().map((b) => `${b.turnIndex}:${b.live}`)).toEqual(["5:true"]);
    // Refresh reply: committed balloons only (empty mid-turn), no live half.
    // The floating balloon must survive — it used to vanish here.
    tc.noteTurnChanges({ requestId: "r1", balloons: [] });
    expect(tc.balloons().map((b) => `${b.turnIndex}:${b.live}`)).toEqual(["5:true"]);
    // A reply that DOES carry the live half replaces it.
    tc.noteTurnChanges({ requestId: "r2", balloons: [], live: { turnIndex: 5, files: [{ path: "a.ts" }, { path: "b.ts" }] } });
    expect(tc.balloons()).toHaveLength(1);
    expect(tc.balloons()[0].files).toHaveLength(2);
    // Committed balloons merge without touching the live row.
    tc.noteTurnChanges({ requestId: "r3", balloons: [{ turnIndex: 4, files: [{ path: "old.ts" }] }], live: { turnIndex: 5, files: [{ path: "a.ts" }] } });
    expect(tc.balloons().map((b) => b.turnIndex)).toEqual([4, 5]);
  });

  test("createTurnChanges exposes read-only change tracking with zero undo controls and diffStatBlocks computes 5-cell bars", async () => {
    const { createTurnChanges, diffStatBlocks } = await import("../web/src/indirect-code/hooks/useTurnChanges");
    const sent: any[] = [];
    const tc = createTurnChanges({
      send: (p) => sent.push(p),
      getSessionId: () => "sess-1",
    });
    expect("undoTurn" in tc).toBe(false);
    expect("noteUndone" in tc).toBe(false);
    expect("undoBusy" in tc).toBe(false);

    tc.applySnapshot({
      fileBalloons: [
        { turnIndex: 1, files: [{ path: "foo.ts", status: "modified", additions: 8, deletions: 2 }, { path: "bar.ts", status: "new", additions: 4, deletions: 0 }] },
      ],
    });
    expect(tc.balloons()).toHaveLength(1);
    expect(tc.balloons()[0].files).toHaveLength(2);

    tc.requestBalloons();
    expect(sent).toHaveLength(1);
    expect(sent[0].type).toBe("get_turn_changes");
    expect(sent[0].sessionId).toBe("sess-1");

    expect(diffStatBlocks(0, 0)).toEqual(["neutral", "neutral", "neutral", "neutral", "neutral"]);
    expect(diffStatBlocks(2, 1)).toEqual(["add", "add", "del", "neutral", "neutral"]);
    expect(diffStatBlocks(12, 3)).toEqual(["add", "add", "add", "add", "del"]);
    expect(diffStatBlocks(100, 1)).toEqual(["add", "add", "add", "add", "del"]);
    expect(diffStatBlocks(1, 100)).toEqual(["add", "del", "del", "del", "del"]);
    expect(diffStatBlocks(10, 0)).toEqual(["add", "add", "add", "add", "add"]);
  });
});

describe("completion signals and turn nudges", () => {
  test("withoutContinueNudges filters all synthetic nudges", () => {
    const msgs: ChatMessage[] = [
      { id: "u1", role: "user", blocks: [{ type: "text", text: "Regular message" }] },
      { id: "u2", role: "user", blocks: [{ type: "text", text: "<system-reminder>You should continue what you are doing.</system-reminder>" }] },
      { id: "u3", role: "user", blocks: [{ type: "text", text: "<system-reminder>If you have finished all requested work, call finish_entire_request...</system-reminder>" }] },
      { id: "u4", role: "user", blocks: [{ type: "text", text: "<system-reminder>The turn ends with exactly one call to finish_entire_request...</system-reminder>" }] },
      { id: "u5", role: "user", blocks: [{ type: "text", text: "  <system-reminder>custom anything</system-reminder>  " }] },
      { id: "u6", role: "user", blocks: [{ type: "text", text: "<system-reminder>## Context Summary (compacted)\n\nDid things.</system-reminder>" }] },
      { id: "u7", role: "user", blocks: [{ type: "text", text: '<system-reminder>\n<model_switch from="a" to="b">Carry over task state.</model_switch>\n</system-reminder>' }] },
      { id: "a1", role: "assistant", blocks: [{ type: "text", text: "Done" }] },
    ];
    const filtered = withoutContinueNudges(msgs);
    expect(filtered.map((m) => m.id)).toEqual(["u1", "a1"]);
  });

  test("isSyntheticNudge matches any system-reminder block after trim", () => {
    expect(isSyntheticNudge("<system-reminder>hello</system-reminder>")).toBe(true);
    expect(isSyntheticNudge("  <system-reminder>anything here</system-reminder>  ")).toBe(true);
    expect(isSyntheticNudge("<system-reminder>You should continue what you are doing.</system-reminder>")).toBe(true);
    expect(isSyntheticNudge("<system-reminder>If you have finished all requested work, call finish_entire_request.</system-reminder>")).toBe(true);
    expect(isSyntheticNudge("<system-reminder>The turn ends with exactly one call to finish_entire_request.</system-reminder>")).toBe(true);
    expect(isSyntheticNudge("<system-reminder>## Context Summary (compacted)\n\nDid things.</system-reminder>")).toBe(true);
    expect(isSyntheticNudge("Regular user message")).toBe(false);
    expect(isSyntheticNudge("hello <system-reminder>mid</system-reminder>")).toBe(false);
  });

  test("isSyntheticNudge and isCheckpointGateToolResult match checkpoint-gate refusals", () => {
    const checkpointBlock =
      `${CHECKPOINT_GATE_BLOCK_PREFIX} Call checkpoint now (status, working_notes); every other tool is blocked until checkpoint is recorded.`;

    expect(isSyntheticNudge(checkpointBlock)).toBe(true);
    expect(isSyntheticNudge("  " + checkpointBlock + "  ")).toBe(true);
    expect(isSyntheticNudge("Blocked: something else entirely")).toBe(false);

    expect(isCheckpointGateToolResult(checkpointBlock)).toBe(true);
    expect(isCheckpointGateToolResult(`<tool_result type="error">${checkpointBlock}</tool_result>`)).toBe(true);
    expect(isCheckpointGateToolResult("Blocked: something else entirely")).toBe(false);
    expect(isCheckpointGateToolResult("")).toBe(false);

    const msgs: ChatMessage[] = [
      { id: "u1", role: "user", blocks: [{ type: "text", text: "Continue" }] },
      {
        id: "a1",
        role: "assistant",
        blocks: [
          { type: "tool_call", toolId: "call_blocked_new", toolName: "bash", toolArgs: '{"command":"ls"}' },
          { type: "tool_result", toolId: "call_blocked_new", toolResult: `<tool_result type="error">${checkpointBlock}</tool_result>`, isError: true },
          { type: "tool_call", toolId: "call_ok", toolName: "read", toolArgs: '{"path":"b.go"}' },
          { type: "tool_result", toolId: "call_ok", toolResult: "package main" },
        ],
      },
      { id: "u_ms", role: "user", blocks: [{ type: "text", text: '<system-reminder>\n<model_switch from="a" to="b">Handoff notes</model_switch>\n</system-reminder>' }] },
    ];
    const filtered = withoutContinueNudges(msgs);
    expect(filtered.map((m) => m.id)).toEqual(["u1", "a1"]);
    expect(filtered[1].blocks.map((b) => b.toolId)).toEqual(["call_ok", "call_ok"]);
  });

  test("isSyntheticNudge treats skill-deactivation notices as synthetic", () => {
    const notice = "[system notice] The user deactivated the skill foo that you loaded; its instructions no longer apply.";
    expect(isSyntheticNudge(notice)).toBe(true);
    expect(isSyntheticNudge("  " + notice + "  ")).toBe(true);
    expect(isSyntheticNudge("The user deactivated the skill foo")).toBe(false);
  });

  test("sanitizeUserText removes system-reminder tags from user input", () => {
    expect(sanitizeUserText("<system-reminder>You should continue</system-reminder>")).toBe("You should continue");
    expect(sanitizeUserText("  <system-reminder>qualquer coisa</system-reminder>  ")).toBe("qualquer coisa");
    expect(sanitizeUserText("prefix <system-reminder>mid</system-reminder> suffix")).toBe("prefix mid suffix");
    expect(sanitizeUserText("Regular user message")).toBe("Regular user message");
  });

  test("stripLeadingSystemPrompt removes leading system-reminder block and preserves user text", () => {
    expect(stripLeadingSystemPrompt("<system-reminder>\nCurrent date: Monday, 2026-09-12\n</system-reminder>\n\nCan you fix the bug?")).toBe("Can you fix the bug?");
    expect(stripLeadingSystemPrompt("<system-reminder>Operational mode: Plan</system-reminder> Please inspect")).toBe("Please inspect");
    expect(stripLeadingSystemPrompt("Regular user message without tag")).toBe("Regular user message without tag");
  });

  test("withoutTodoActivity hides completion tool calls and marks hasCompletion while keeping text", () => {
    const msgs: ChatMessage[] = [
      {
        id: "a1",
        role: "assistant",
        blocks: [
          { type: "text", text: "I have finished all tasks." },
          { type: "tool_call", toolId: "call_done", toolName: "finish_entire_request", toolArgs: "{}" },
        ],
      },
      {
        id: "t1",
        role: "tool",
        blocks: [
          { type: "tool_result", toolId: "call_done", toolResult: "Task marked as complete." },
        ],
      },
    ];

    const result = withoutTodoActivity(msgs);
    // Tool result message t1 should be dropped completely
    expect(result.length).toBe(1);
    expect(result[0].id).toBe("a1");
    // tool_call block is stripped, text block is retained
    expect(result[0].blocks).toEqual([{ type: "text", text: "I have finished all tasks." }]);
    expect(result[0].hasCompletion).toBe(true);
  });

  test("withoutTodoActivity extracts final_message_to_user from finish_entire_request args into text block", () => {
    const msgs: ChatMessage[] = [
      {
        id: "a1",
        role: "assistant",
        blocks: [
          {
            type: "tool_call",
            toolId: "call_done",
            toolName: "finish_entire_request",
            toolArgs: JSON.stringify({ final_message_to_user: "All 5 endpoints implemented and tested." }),
          },
        ],
      },
      {
        id: "t1",
        role: "tool",
        blocks: [{ type: "tool_result", toolId: "call_done", toolResult: "Task marked complete." }],
      },
    ];
    const result = withoutTodoActivity(msgs);
    expect(result.length).toBe(1);
    expect(result[0].blocks).toEqual([{ type: "text", text: "All 5 endpoints implemented and tested." }]);
    expect(result[0].hasCompletion).toBe(true);
  });

  test("withoutTodoActivity extracts status from checkpoint tool and hides working_notes", () => {
    const msgs: ChatMessage[] = [
      {
        id: "a1",
        role: "assistant",
        blocks: [
          {
            type: "tool_call",
            toolId: "call_cp",
            toolName: "checkpoint",
            toolArgs: JSON.stringify({
              status: "Refactored connection pool and verifying integration tests.",
              working_notes: "PRIVATE_WORKING_NOTES: inspected db.go lines 10-80, next test postgres.",
            }),
          },
        ],
      },
      {
        id: "t1",
        role: "tool",
        blocks: [
          { type: "tool_result", toolId: "call_cp", toolResult: "Progress checkpoint recorded." },
        ],
      },
    ];
    const result = withoutTodoActivity(msgs);
    expect(result.length).toBe(1);
    expect(result[0].hasSummary).toBe(true);
    expect(result[0].blocks).toEqual([
      { type: "text", text: "Refactored connection pool and verifying integration tests." },
    ]);
    expect((result[0].blocks[0] as any).text).not.toContain("PRIVATE_WORKING_NOTES");
  });

  test("buildRenderBlocks displays text sent with completion tool even when hideToolMessages is true", () => {
    const user: ChatMessage = { id: "u1", role: "user", blocks: [{ type: "text", text: "Fix bug" }] };
    const step1: ChatMessage = {
      id: "a1",
      role: "assistant",
      blocks: [{ type: "tool_call", toolId: "call_write", toolName: "write", toolArgs: "{}" }],
    };
    const res1: ChatMessage = {
      id: "t1",
      role: "tool",
      blocks: [{ type: "tool_result", toolId: "call_write", toolResult: "written" }],
    };
    const step2: ChatMessage = {
      id: "a2",
      role: "assistant",
      blocks: [
        { type: "text", text: "Everything fixed and verified." },
        { type: "tool_call", toolId: "call_done", toolName: "finish_entire_request", toolArgs: "{}" },
      ],
    };
    const doneResult: ChatMessage = {
      id: "t2",
      role: "tool",
      blocks: [{ type: "tool_result", toolId: "call_done", toolResult: "Task marked complete." }],
    };

    const cleaned = withoutTodoActivity([user, step1, res1, step2, doneResult]);
    const blocks = buildRenderBlocks(cleaned);

    // user1, unified balloon (tool series step1+res1 with the completion text a2 attached)
    expect(blocks).toHaveLength(2);
    expect(blocks[0].kind).toBe("single");
    expect(blocks[1].kind).toBe("series");
    if (blocks[1].kind === "series") {
      expect(blocks[1].textMsg?.id).toBe("a2");
      expect(blocks[1].textMsg?.blocks[0].text).toBe("Everything fixed and verified.");
      expect(blocks[1].textMsg?.hasCompletion).toBe(true);
    }
  });

  test.each(["todo", "checkpoint", "finish_entire_request"])("hides %s throughout streaming, failures and snapshots", (name) => {
    const args = JSON.stringify({
      status: "Progress for the user",
      working_notes: "Private working notes",
      final_message_to_user: "Completed work",
    });
    const call: ChatMessage = { id: "a", role: "assistant", srcIdx: 4, streaming: true, blocks: [
      { type: "tool_call", toolId: "signal", toolName: name, toolArgs: "" },
    ] };
    const result: ChatMessage = { id: "r", role: "tool", srcIdx: 5, blocks: [
      { type: "tool_result", toolId: "signal", toolResult: "Internal validation failure", isError: true },
    ] };
    for (const toolArgs of ["", args.slice(0, 25), args]) {
      const pending: ChatMessage = { ...call, blocks: [{ ...call.blocks[0], toolArgs }] };
      expect(withoutTodoActivity([pending])).toEqual([]);
      expect(buildRenderBlocks([pending])).toEqual([]);
      expect(latestShortTurnMessage([pending])).toBe("");
      expect(withoutTodoActivity([pending, result])).toEqual([]);
      expect(buildRenderBlocks([pending, result])).toEqual([]);
      expect(latestShortTurnMessage([pending, result])).toBe("");
      // Real snapshots attach results to their original assistant carrier.
      const restored = normalizeSessionMessages([
        { id: "a", role: "assistant", content: [{ id: "signal", name, arguments: toolArgs }] },
        { id: "r", role: "tool", content: [{ call_id: "signal", content: [{ text: "Internal validation failure" }], is_error: true }] },
      ], [], 4);
      expect(buildRenderBlocks(restored)).toEqual([]);
      expect(latestShortTurnMessage(restored)).toBe("");
      expect(restored[0].srcIdx).toBe(4);
      expect(restored[0].blocks).toHaveLength(2);
    }
    // Tool-name-only results must also stay hidden, without hiding real errors.
    expect(withoutTodoActivity([{ ...result, blocks: [{ ...result.blocks[0], toolName: name }] }])).toEqual([]);
    const mixed: ChatMessage = { ...call, blocks: [
      { type: "reasoning", reasoning: "Reasoning is still available" }, ...call.blocks,
      { type: "tool_call", toolId: "read", toolName: "read", toolArgs: "{}" },
      { type: "tool_result", toolId: "read", toolResult: "File not found", isError: true },
    ] };
    const [visible] = withoutTodoActivity([mixed, result]);
    expect(visible.blocks).toEqual([mixed.blocks[0], ...mixed.blocks.slice(2)]);
    expect(visible.srcIdx).toBe(4);
    expect(visible.hasCompletion).not.toBe(true);
    expect(visible.hasSummary).not.toBe(true);
    expect(mixed.blocks).toHaveLength(4);
  });

  test("withoutTodoActivity ignores invalid checkpoint and completion text", () => {
    const pending: ChatMessage = { id: "p", role: "assistant", blocks: [
      { type: "tool_call", toolId: "pending", toolName: "checkpoint", toolArgs: JSON.stringify({ status: { bad: true } }) },
    ] };
    const failedCall: ChatMessage = { id: "f", role: "assistant", blocks: [
      { type: "tool_call", toolId: "failed", toolName: "finish_entire_request", toolArgs: JSON.stringify({ final_message_to_user: 42 }) },
    ] };
    const failedResult: ChatMessage = { id: "fr", role: "tool", blocks: [
      { type: "tool_result", toolId: "failed", toolResult: "permission denied", isError: true },
    ] };
    const cleaned = withoutTodoActivity([pending, failedCall, failedResult]);
    expect(cleaned).toEqual([]);
    const accepted: ChatMessage = { id: "accepted", role: "tool", blocks: [
      { type: "tool_result", toolId: "pending", toolResult: "ok" },
      { type: "tool_result", toolId: "failed", toolResult: "ok" },
    ] };
    expect(withoutTodoActivity([pending, failedCall, accepted])).toEqual([]);
  });


  test("latestShortTurnMessage returns the last short assistant text of the current turn", () => {
    const mk = (id: string, text: string, turnIndex?: number): ChatMessage => ({
      id, role: "assistant", blocks: [{ type: "text", text }], ...(turnIndex !== undefined ? { turnIndex } : {}),
    });
    const user: ChatMessage = { id: "u", role: "user", blocks: [{ type: "text", text: "go" }] };
    // Stamped turns: only the max turn counts, newest short text wins.
    expect(latestShortTurnMessage([
      mk("a1", "old turn", 49), user,
      mk("a2", "x".repeat(200), 50),
      mk("a3", "Checking file", 50),
    ])).toBe("Checking file");
    // Long tail falls back to the earlier short message of the same turn.
    expect(latestShortTurnMessage([mk("a1", "ok", 50), mk("a2", "y".repeat(150), 50)])).toBe("ok");
    // No short text at all -> empty.
    expect(latestShortTurnMessage([mk("a1", "z".repeat(120), 50)])).toBe("");
    // Unstamped (live streaming): tail after the last user turn-start.
    // In a tool turn with checkpoint tool, extracts status and hides working_notes:
    const checkpointMsg: ChatMessage = {
      id: "cp", role: "assistant", turnIndex: 50,
      blocks: [{
        type: "tool_call", toolId: "cp1", toolName: "checkpoint",
        toolArgs: JSON.stringify({ status: "Validating checkpoint projection and handoff.", working_notes: "PRIVATE_NOTES" }),
      }],
    };
    expect(latestShortTurnMessage([mk("a1", "chatter", 50), checkpointMsg])).toBe("");
    const checkpointResult: ChatMessage = { id: "cp-result", role: "tool", turnIndex: 50,
      blocks: [{ type: "tool_result", toolId: "cp1", toolResult: "Progress checkpoint recorded." }],
    };
    expect(latestShortTurnMessage([mk("a1", "chatter", 50), checkpointMsg, checkpointResult])).toBe("Validating checkpoint projection and handoff.");
    // In a tool turn without checkpoint, suppresses conversational chatter:
    const bashMsg: ChatMessage = {
      id: "b1", role: "assistant", turnIndex: 50,
      blocks: [{ type: "tool_call", toolId: "cmd1", toolName: "bash" }],
    };
    expect(latestShortTurnMessage([mk("a1", "chatter before bash", 50), bashMsg])).toBe("");
    expect(latestShortTurnMessage([])).toBe("");
  });
});


describe("Turn-end browser notification (useTurnNotify)", () => {
  test("turnNotifyText varies title by disposition", async () => {
    const { turnNotifyText } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    expect(turnNotifyText({ title: "Fix bug", hostName: "Mac", disposition: "done" })).toEqual({
      title: "Turn finished — Fix bug",
      body: "Mac · click to open",
    });
    expect(turnNotifyText({ title: "Fix bug", hostName: "Mac", disposition: "error" }).title).toBe(
      "Turn failed — Fix bug",
    );
    expect(turnNotifyText({ title: "Fix bug", hostName: "Mac", disposition: "cancelled" }).title).toBe(
      "Turn cancelled — Fix bug",
    );
  });

  test("noteMessage notifies only on running->idle, any host, enriched by turn_end", async () => {
    const { createTurnNotify } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    const prevNotificationDesc = Object.getOwnPropertyDescriptor(globalThis, "Notification");
    // Notification API stub: capture shows instead of OS popups.
    const shown: { title: string; body: string }[] = [];
    (globalThis as any).Notification = class {
      static permission = "granted";
      onclick: (() => void) | null = null;
      constructor(title: string, opts?: { body?: string }) {
        shown.push({ title, body: opts?.body ?? "" });
      }
      close() {}
    };
    try {
      const opened: { hostId: string; sessionId: string }[] = [];
      const n = createTurnNotify({
        hosts: () => [{ id: "h1", name: "Mac", hostname: "mac", os: "darwin", arch: "arm64", userId: "u", apiKeyId: null, status: "online", lastSeenAt: null, createdAt: 0 }],
        sessions: () => [{ id: "s1", title: "Fix bug" } as any],
        toast: () => {},
        onOpenSession: (hostId, sessionId) => opened.push({ hostId, sessionId }),
      });

      const run = (hostId: string, sessionId: string) => ({ type: "session_status", hostId, sessionId, status: "running" }) as any;
      const idle = (hostId: string, sessionId: string) => ({ type: "session_status", hostId, sessionId, status: "idle" }) as any;

      // Stray idle with no running turn: silent (reconnect replay safety).
      expect(n.noteMessage(idle("h1", "s1"))).toBe(false);
      expect(shown.length).toBe(0);

      // running -> turn_end(error) -> idle: notifies as failed.
      expect(n.noteMessage(run("h1", "s1"))).toBe(true);
      expect(n.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_end", error: "boom" } } as any)).toBe(true);
      expect(shown.length).toBe(0); // turn_end alone never notifies (per-step)
      expect(n.noteMessage(idle("h1", "s1"))).toBe(true);
      expect(shown.length).toBe(1);
      expect(shown[0]!.title).toBe("Turn failed — Fix bug");

      // Second idle without running: silent (no double notify).
      expect(n.noteMessage(idle("h1", "s1"))).toBe(false);
      expect(shown.length).toBe(1);

      // turn_start also arms (daemon live path), cancelled disposition varies text.
      expect(n.noteMessage({ type: "agent_event", hostId: "h9", sessionId: "s9", event: { type: "turn_start" } } as any)).toBe(true);
      expect(n.noteMessage({ type: "agent_event", hostId: "h9", sessionId: "s9", event: { type: "turn_end", cancelled: true } } as any)).toBe(true);
      expect(n.noteMessage(idle("h9", "s9"))).toBe(true);
      expect(shown.length).toBe(2);
      expect(shown[1]!.title).toContain("Turn cancelled");
    } finally {
      if (prevNotificationDesc) Object.defineProperty(globalThis, "Notification", prevNotificationDesc);
      else delete (globalThis as Record<string, unknown>).Notification;
    }
  });

  test("buildTurnPayload is display-only (no secrets on lock screens)", async () => {
    const { buildTurnPayload } = await import("../server/push");
    const p = JSON.parse(buildTurnPayload({ title: "Fix bug", host: "Mac", disposition: "done", url: "/#/code" }));
    expect(p.title).toBe("Turn finished — Fix bug");
    expect(p.body).toBe("Mac · tap to open");
    expect(JSON.stringify(p)).not.toMatch(/gw_|dmt_|sk-|Bearer/i);
  });
});

describe("File icon in inline code (hasFileIcon)", () => {
  test("detects files by trailing extension, even with paths", async () => {
    const { hasFileIcon } = await import("../web/src/indirect-code/files");
    expect(hasFileIcon("server.ts")).toBe(true);
    expect(hasFileIcon("seilaoq/blabla.ts")).toBe(true);
    expect(hasFileIcon("src/api/routes.py")).toBe(true);
    expect(hasFileIcon("C:\\proj\\app.go")).toBe(true);
    expect(hasFileIcon("Dockerfile")).toBe(true);
    expect(hasFileIcon("package.json")).toBe(true);
    expect(hasFileIcon("run.test.ts")).toBe(true);
    // Not files: identifiers, commands, prose with dots, unknown extensions.
    expect(hasFileIcon("useState")).toBe(false);
    expect(hasFileIcon("npm run dev")).toBe(false);
    expect(hasFileIcon("v1.0")).toBe(false);
    expect(hasFileIcon("foo.xyzabc")).toBe(false);
    expect(hasFileIcon("")).toBe(false);
    expect(hasFileIcon(".dockerignore")).toBe(false);
    // Bare extension words are not files (no dot in the basename).
    expect(hasFileIcon("ts")).toBe(false);
    expect(hasFileIcon("tsx")).toBe(false);
    expect(hasFileIcon("js")).toBe(false);
    expect(hasFileIcon("py")).toBe(false);
    expect(hasFileIcon("go")).toBe(false);
    expect(hasFileIcon("README")).toBe(false);
    // Extensionless special names and known dotfiles keep their icons.
    expect(hasFileIcon("Makefile")).toBe(true);
    expect(hasFileIcon("LICENSE")).toBe(true);
    expect(hasFileIcon(".git")).toBe(true);
    expect(hasFileIcon(".env")).toBe(true);
    expect(hasFileIcon(".env.local")).toBe(true);
    expect(hasFileIcon("bun.lock")).toBe(true);
    // Every .git* file gets the git icon.
    expect(hasFileIcon(".gitignore")).toBe(true);
    expect(hasFileIcon(".gitmodules")).toBe(true);
    expect(hasFileIcon(".gitattributes")).toBe(true);
  });

  test("commandIcon matches leading command word + space", async () => {
    const { commandIcon } = await import("../web/src/indirect-code/files");
    expect(commandIcon("git push")?.icon).toBe("mdi:git");
    expect(commandIcon("GIT STATUS")?.icon).toBe("mdi:git");
    expect(commandIcon("bun run dev")?.icon).toBe("iconoven:inference-bolt");
    expect(commandIcon("npm install")?.icon).toBe("mdi:npm");
    expect(commandIcon("docker ps")?.icon).toBe("mdi:docker");
    expect(commandIcon("ls -la")?.icon).toBe("iconoven:terminal");
    expect(commandIcon("ssh u@h")?.icon).toBe("mdi:ssh");
    expect(commandIcon("kubectl get pods")?.icon).toBe("mdi:kubernetes");
    expect(commandIcon("foobar baz")).toBeNull();
    expect(commandIcon("git")).toBeNull(); // no trailing space, not a command
    expect(commandIcon("useState x")).toBeNull();
  });
});

describe("Read tool label line range (toolSummary)", () => {
  const readUnit = (offset: number | undefined, limit: number | undefined, resultLines: number) => ({
    call: {
      type: "tool_call",
      toolId: "1",
      toolName: "read",
      toolArgs: JSON.stringify({ path: "server.ts", ...(offset !== undefined ? { offset } : {}), ...(limit !== undefined ? { limit } : {}) }),
    },
    result: { type: "tool_result", toolId: "1", toolResult: Array(resultLines).fill("x").join("\n") },
  });
  test("offset is 1-indexed: label matches the display block numbering", async () => {
    const { toolSummary } = await import("../web/src/indirect-code/transcript");
    // AI reads lines 56..115 (offset=56, limit=60): block shows 56:..115:.
    expect(toolSummary(readUnit(56, 60, 60) as any).target).toBe("server.ts#L56-115");
    // No offset: first line is L1, matching the block's 1: prefix.
    expect(toolSummary(readUnit(undefined, undefined, 10) as any).target).toBe("server.ts#L1-10");
    // Offset only: range covers the returned lines.
    expect(toolSummary(readUnit(56, undefined, 60) as any).target).toBe("server.ts#L56-115");
  });
});

describe("Turn balloons use daemon-stamped turnIndex", () => {
  test("balloon anchors by stamped turn even when local bubble count diverges", async () => {
    const { buildRenderBlocks, mapBalloonsToBlocks } = await import("../web/src/indirect-code/transcript");
    // Daemon session is at TurnSeq 10/11, but only 2 user bubbles are visible
    // (older turns compacted away). Old code counted bubbles (turns 1-2) and
    // piled balloon 10 onto the first block; stamped anchoring + backward
    // fallback must keep it near the end instead.
    const userA: ChatMessage = { id: "ua", role: "user", blocks: [{ type: "text", text: "a" }], turnIndex: 10 };
    const asstA: ChatMessage = { id: "aa", role: "assistant", blocks: [{ type: "text", text: "A" }], turnIndex: 10 };
    const userB: ChatMessage = { id: "ub", role: "user", blocks: [{ type: "text", text: "b" }], turnIndex: 11 };
    const blocks = buildRenderBlocks([userA, asstA, userB]).map((b) => ({ ...b, id: b.msg.id }));
    const balloon: TurnBalloon = { turnIndex: 10, files: [{ path: "f.ts", status: "modified" }] };
    const map = mapBalloonsToBlocks(blocks, [balloon]);
    // Turn 10's last block is asstA (right above userB's message).
    expect(map.get("aa")?.map((b) => b.turnIndex)).toEqual([10]);
    expect(map.get("ua")).toBeUndefined();
  });

  test("missing turn walks back to the nearest older rendered turn", async () => {
    const { buildRenderBlocks, mapBalloonsToBlocks } = await import("../web/src/indirect-code/transcript");
    const userA: ChatMessage = { id: "ua", role: "user", blocks: [{ type: "text", text: "a" }], turnIndex: 8 };
    const asstA: ChatMessage = { id: "aa", role: "assistant", blocks: [{ type: "text", text: "A" }], turnIndex: 8 };
    const userB: ChatMessage = { id: "ub", role: "user", blocks: [{ type: "text", text: "b" }], turnIndex: 11 };
    const asstB: ChatMessage = { id: "ab", role: "assistant", blocks: [{ type: "text", text: "B" }], turnIndex: 11 };
    const blocks = buildRenderBlocks([userA, asstA, userB, asstB]).map((b) => ({ ...b, id: b.msg.id }));
    // Balloon for pruned turn 10: must sit after turn 8 (nearest older),
    // never piled onto the first block.
    const map = mapBalloonsToBlocks(blocks, [{ turnIndex: 10, files: [{ path: "f.ts", status: "modified" }] }]);
    expect(map.get("aa")?.map((b) => b.turnIndex)).toEqual([10]);
    expect(map.get("ua")).toBeUndefined();
    // Future turn 12 (not rendered yet): pins to the end.
    const map2 = mapBalloonsToBlocks(blocks, [{ turnIndex: 12, files: [{ path: "g.ts", status: "new" }] }]);
    expect(map2.get("ab")?.map((b) => b.turnIndex)).toEqual([12]);
  });
});

describe("Wait-state notifications (approval/question/stalled error)", () => {
  test("approval/question text varies; waits dedupe per id; retry clears fatal", async () => {
    const { createTurnNotify, turnNotifyText } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    expect(turnNotifyText({ title: "Fix bug", hostName: "Mac", disposition: "approval" }).title).toBe(
      "Approval needed — Fix bug",
    );
    expect(turnNotifyText({ title: "Fix bug", hostName: "Mac", disposition: "question" }).title).toBe(
      "Your answer needed — Fix bug",
    );
    const prevNotificationDesc = Object.getOwnPropertyDescriptor(globalThis, "Notification");
    const shown: string[] = [];
    (globalThis as any).Notification = class {
      static permission = "granted";
      onclick: (() => void) | null = null;
      constructor(title: string) {
        shown.push(title);
      }
      close() {}
    };
    try {
      const n = createTurnNotify({
        hosts: () => [],
        sessions: () => [],
        toast: () => {},
        onOpenSession: () => {},
      });
      const run = { type: "session_status", hostId: "h1", sessionId: "s1", status: "running" } as any;
      expect(n.noteMessage(run)).toBe(true);
      // Approval notifies once per callId.
      const appr = { type: "tool_approval_request", hostId: "h1", sessionId: "s1", callId: "c1", tool: "bash" } as any;
      expect(n.noteMessage(appr)).toBe(true);
      expect(n.noteMessage(appr)).toBe(false);
      expect(shown.filter((t) => t.startsWith("Approval"))).toHaveLength(1);
      // Question notifies once per question id.
      const q = { type: "question_request", hostId: "h1", sessionId: "s1", question: { id: "q1" } } as any;
      expect(n.noteMessage(q)).toBe(true);
      expect(n.noteMessage(q)).toBe(false);
      expect(shown.filter((t) => t.startsWith("Your answer"))).toHaveLength(1);
      // turn_end error arms a fatal; retry clears it (no stalled notification).
      expect(n.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_end", error: "boom" } } as any)).toBe(true);
      expect(n.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "retry", attempt: 1 } } as any)).toBe(false);
      // Normal idle still notifies once as failed (no duplicate from watchdog).
      expect(n.noteMessage({ type: "session_status", hostId: "h1", sessionId: "s1", status: "idle" } as any)).toBe(true);
      expect(shown.filter((t) => t.startsWith("Turn failed"))).toHaveLength(1);
    } finally {
      if (prevNotificationDesc) Object.defineProperty(globalThis, "Notification", prevNotificationDesc);
      else delete (globalThis as Record<string, unknown>).Notification;
    }
  });
});

describe("Notification tags are unique per event", () => {
  test("notifyTag keeps prefix and appends a 6-hex suffix", async () => {
    const { notifyTag } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    const a = notifyTag("turn", "h1", "s1");
    const b = notifyTag("turn", "h1", "s1");
    expect(a).toMatch(/^turn-h1-s1-[0-9a-f]{6}$/);
    expect(b).toMatch(/^turn-h1-s1-[0-9a-f]{6}$/);
    expect(a).not.toBe(b);
    expect(notifyTag("wait", "h1", "s1")).toMatch(/^wait-h1-s1-[0-9a-f]{6}$/);
  });

  test("push payload tag is unique per event", async () => {
    const { buildTurnPayload } = await import("../server/push");
    const p1 = JSON.parse(buildTurnPayload({ title: "T", host: "H", disposition: "done", url: "/#/code" }));
    const p2 = JSON.parse(buildTurnPayload({ title: "T", host: "H", disposition: "done", url: "/#/code" }));
    expect(p1.tag).toMatch(/^turn-H-T-[0-9a-f]{6}$/);
    expect(p2.tag).toMatch(/^turn-H-T-[0-9a-f]{6}$/);
    expect(p1.tag).not.toBe(p2.tag);
  });
});

describe("Turn notifications follow the primary skill, not the collapsed mode", () => {
  test("workspace turns notify, talk/learning stay silent, unknown session still notifies", async () => {
    const { createTurnNotify } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    const prevNotificationDesc = Object.getOwnPropertyDescriptor(globalThis, "Notification");
    const shown: string[] = [];
    (globalThis as any).Notification = class {
      static permission = "granted";
      onclick: (() => void) | null = null;
      constructor(title: string) {
        shown.push(title);
      }
      close() {}
    };
    try {
      // Storage v5 collapses every workspace session to mode "agentic"; turn-end
      // silencing follows session mode "talk" OR primary skill metadata `silentNotify`.
      const skillsCatalog: Record<string, { silentNotify?: boolean }> = {
        build: {},
        plan: {},
        talk: { silentNotify: true },
        learning: { silentNotify: true },
        mentor: { silentNotify: true },
        architect: { silentNotify: false },
      };
      const mkSessions = () => [
        { id: "build-s", title: "Build", hostId: "h1", options: { mode: "agentic" }, skills: { build: { priority: 0, active: true } } },
        { id: "plan-s", title: "Plan", hostId: "h1", options: { mode: "agentic" }, skills: { plan: { priority: 0, active: true } } },
        { id: "talk-s", title: "Talk", hostId: "h1", options: { mode: "talk" }, skills: { talk: { priority: 0, active: true } } },
        { id: "learn-s", title: "Learn", hostId: "h1", options: { mode: "agentic" }, skills: { learning: { priority: 0, active: true } } },
        { id: "mentor-s", title: "Custom mentor", hostId: "h1", options: { mode: "agentic" }, skills: { mentor: { priority: 0, active: true } } },
        { id: "arch-s", title: "Custom architect", hostId: "h1", options: { mode: "agentic" }, skills: { architect: { priority: 0, active: true } } },
      ];
      const n = createTurnNotify({
        hosts: () => [],
        sessions: mkSessions as any,
        lookupSkill: (name) => skillsCatalog[name],
        toast: () => {},
        onOpenSession: () => {},
      });
      const idle = (sid: string) => ({ type: "session_status", hostId: "h1", sessionId: sid, status: "idle" }) as any;
      const run = (sid: string) => ({ type: "session_status", hostId: "h1", sessionId: sid, status: "running" }) as any;
      const ids = ["build-s", "plan-s", "talk-s", "learn-s", "mentor-s", "arch-s", "unknown-s"];
      for (const sid of ids) n.noteMessage(run(sid));
      for (const sid of ids) n.noteMessage(idle(sid));
      expect(shown.filter((t) => t.includes("Build"))).toHaveLength(1);
      expect(shown.filter((t) => t.includes("Plan"))).toHaveLength(1);
      expect(shown.filter((t) => t.includes("Talk"))).toHaveLength(0);
      expect(shown.filter((t) => t.includes("Learn"))).toHaveLength(0);
      expect(shown.filter((t) => t.includes("Custom mentor"))).toHaveLength(0);
      expect(shown.filter((t) => t.includes("Custom architect"))).toHaveLength(1);
      // Unknown sessions still notify using a clean fallback title instead of leaking raw session IDs.
      expect(shown.filter((t) => t.includes("Conversation"))).toHaveLength(1);
      expect(shown.some((t) => t.includes("unknown"))).toBe(false);
    } finally {
      if (prevNotificationDesc) Object.defineProperty(globalThis, "Notification", prevNotificationDesc);
      else delete (globalThis as Record<string, unknown>).Notification;
    }
  });

  test("notifiesOnTurnEnd resolves an inactive primary away and respects silentNotify metadata", async () => {
    const { notifiesOnTurnEnd } = await import("../web/src/indirect-code/hooks/useTurnNotify");
    const lookup = (name: string) =>
      name === "learning" || name === "coach" ? { silentNotify: true } : undefined;
    expect(notifiesOnTurnEnd(undefined, lookup)).toBe(true);
    expect(notifiesOnTurnEnd({ id: "s", title: "t" }, lookup)).toBe(true);
    // talk primary kept inactive: the agentic mode decides again.
    expect(notifiesOnTurnEnd({ id: "s", title: "t", options: { mode: "agentic" }, skills: { talk: { priority: 0, active: false } } }, lookup)).toBe(true);
    expect(notifiesOnTurnEnd({ id: "s", title: "t", options: { mode: "talk" }, skills: { build: { priority: 0, active: true } } }, lookup)).toBe(false);
    // Lowest priority wins as the primary (driven by silentNotify metadata, never hardcoded names).
    expect(notifiesOnTurnEnd({ id: "s", title: "t", options: { mode: "agentic" }, skills: { build: { priority: 2, active: true }, learning: { priority: 1, active: true } } }, lookup)).toBe(false);
    expect(notifiesOnTurnEnd({ id: "s", title: "t", options: { mode: "agentic" }, skills: { build: { priority: 2, active: true }, coach: { priority: 1, active: true } } }, lookup)).toBe(false);
  });
});

describe("Turn audit regressions", () => {
  test("live messages retain turn identity and raw position through snapshots", async () => {
    const { pushAssistantCarrier, mergeAssistantMessage } = await import("../web/src/indirect-code/transcript/updaters");
    let list = pushAssistantCarrier([], 12, 9);
    list = appendReasoningDelta(list, "Working");
    list = mergeAssistantMessage(list, {index:12,turnIndex:9,message:{role:"assistant",content:[{text:"Done"}]}});
    expect(list[0]).toMatchObject({id:"msg_12",srcIdx:12,turnIndex:9,streaming:false});
    const raw = Array.from({length:13},(_,i) => i===12 ? {role:"assistant",turnIndex:9,content:[{text:"Done"}]} : {role:"tool",content:[]});
    expect(normalizeSessionMessages(raw,list)[0].id).toBe(list[0].id);
  });

  test("short live hints never fall back into the previous turn", () => {
    const list: ChatMessage[] = [
      {id:"old",role:"assistant",turnIndex:8,blocks:[{type:"text",text:"Old hint"}]},
      {id:"user",role:"user",blocks:[{type:"text",text:"New task"}]},
      {id:"live",role:"assistant",blocks:[{type:"text",text:"Current hint"}]},
    ];
    expect(latestShortTurnMessage(list)).toBe("Current hint");
    expect(latestShortTurnMessage(list.slice(0,2))).toBe("");
    const map = mapBalloonsToBlocks(buildRenderBlocks(list),[{turnIndex:8,files:[{path:"old.ts",status:"modified"}]}]);
    expect(map.get("old")?.[0].turnIndex).toBe(8);
    expect(map.has("live")).toBe(false);
  });

  test("stamped turns cannot fuse when a user bubble is absent", () => {
    const list: ChatMessage[] = [1,2].map((turnIndex) => ({id:String(turnIndex),role:"assistant",turnIndex,blocks:[{type:"reasoning",reasoning:"Work"}]}));
    expect(buildRenderBlocks(list)).toHaveLength(2);
  });

  test("balloons normalize legacy wire keys and retain committed changes", async () => {
    const { createTurnChanges } = await import("../web/src/indirect-code/hooks/useTurnChanges");
    const tc = createTurnChanges({send:()=>{},getSessionId:()=>"s",toast:()=>{}});
    const files = [{path:"a.ts",status:"new"}];
    tc.noteBalloon({turn_index:3,message_index:6,files},false);
    expect(tc.balloons()[0]).toMatchObject({turnIndex:3,messageIndex:6,live:false});
    tc.dropAbove(5); // Raw index 5 keeps six messages, including the entire turn.
    expect(tc.balloons()).toHaveLength(1);
    tc.noteBalloon({turnIndex:3,files:[]},true);
    expect(tc.balloons()).toHaveLength(1); // Late live empty must not delete committed changes.
  });
});

describe("Background tasks (bash/run_code detach)", () => {
  test("detach placeholder rows keep their text (no fold: results live in the bg card)", () => {
    const wire: any[] = [{
      role: "assistant",
      content: [
        { name: "bash", id: "c1", arguments: { command: "sleep 15" } },
        { call_id: "c1", content: [{ text: "Command moved to background (still running)." }], is_error: false, started_at: 1000, duration_ms: 10009, details: { background_job_id: "bg_1", log_path: "/tmp/x.log" } },
      ],
    }];
    const first = normalizeSessionMessages(wire);
    const rb = first.flatMap((m) => m.blocks).find((b) => b.type === "tool_result");
    expect(rb?.toolResult).toContain("moved to background");
    // A later snapshot rebuilds from the same wire — placeholder stays.
    const again = normalizeSessionMessages(wire, first);
    expect(again.flatMap((m) => m.blocks).find((b) => b.type === "tool_result")?.toolResult).toContain("moved to background");
  });

  test("normalizeSessionMessages drops background deliveries (tagged and sanitized)", () => {
    // Live-turn shape: tags survive the quiet append.
    const tagged: any[] = [{
      role: "user",
      content: [{ type: "text", text: "<system-reminder>\nBackground task x finished.\n</system-reminder>" }],
      meta: { background_delivery: "bg_1", background_kind: "bash" },
    }];
    expect(normalizeSessionMessages(tagged)).toEqual([]);
    // Wake-up shape: SanitizeUserText stripped the tags, the meta flag remains.
    const sanitized: any[] = [{
      role: "user",
      content: [{ type: "text", text: "Background task x finished." }],
      meta: { user_text: "Background task x finished.", background_delivery: "bg_1", background_kind: "bash" },
    }];
    expect(normalizeSessionMessages(sanitized)).toEqual([]);
    // A dropped delivery must not become the carrier for later tool results.
    const withTool: any[] = [...sanitized, {
      role: "assistant", content: [{ type: "tool_result", toolId: "t", toolResult: "r" }],
    }];
    expect(normalizeSessionMessages(withTool)).toHaveLength(1);
  });

  test("normalizeSessionMessages drops skill-deactivation notices", () => {
    const raw = [{
      role: "user",
      content: [{ type: "text", text: "[system notice] The user deactivated the skill foo that you loaded; its instructions no longer apply." }],
      meta: { skill_notice: "foo" },
    }];
    expect(normalizeSessionMessages(raw)).toEqual([]);
    // The dropped notice must not become the carrier for a later result.
    const withTool = [...raw, {
      role: "tool", content: [{ type: "tool_result", call_id: "c1", content: [{ text: "real" }] }],
    }];
    const out = normalizeSessionMessages(withTool);
    expect(out).toHaveLength(1);
    expect(out[0].role).toBe("assistant");
  });

  test("normalizeSessionMessages drops model_switch handoff messages", () => {
    const raw = [{
      role: "user",
      content: [{ type: "text", text: '<system-reminder>\n<model_switch from="a" to="b">Handoff</model_switch>\n</system-reminder>' }],
      meta: { model_switch: "true" },
    }];
    expect(normalizeSessionMessages(raw)).toEqual([]);
    const withTool = [...raw, {
      role: "tool", content: [{ type: "tool_result", call_id: "c1", content: [{ text: "real" }] }],
    }];
    const out = normalizeSessionMessages(withTool);
    expect(out).toHaveLength(1);
    expect(out[0].role).toBe("assistant");
  });

  test("toolSummary reads detached runs as Background, plus bg_await/bg_cancel", () => {
    const bashBg = toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bash", toolArgs: JSON.stringify({ command: "sleep 30" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "moved to background", toolDetails: { background_job_id: "bg_1" } },
    } as any);
    expect(bashBg.verb).toBe("Background");
    const bashSync = toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bash", toolArgs: JSON.stringify({ command: "ls" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "x" },
    } as any);
    expect(bashSync.verb).toBe("Ran");
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_await", toolArgs: JSON.stringify({ max_wait_seconds: 120, waiting_for: "bg_1", summary: "waiting" }) },
    } as any).verb).toBe("Awaiting");
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_cancel", toolArgs: JSON.stringify({ job_id: "bg_9" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "cancelled" },
    } as any).verb).toBe("Canceled");
    const jsSync = toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "run_code", toolArgs: JSON.stringify({ code: "// comment\nconsole.log(42);" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "42" },
    } as any);
    expect(jsSync.icon).toBe("mdi:language-javascript");
    expect(jsSync.verb).toBe("Ran");
    expect(jsSync.target).toBe("console.log(42);");
    const jsBg = toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "run_code", toolArgs: JSON.stringify({ code: "await new Promise(r => setTimeout(r, 20000));" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "moved to background", toolDetails: { background_job_id: "bg_js" } },
    } as any);
    expect(jsBg.verb).toBe("Background");
    // Explicit summary overrides raw command/code in transcript header for both bash & run_code
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bash", toolArgs: JSON.stringify({ command: "git status -sb", summary: "Git status check" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "M a.ts" },
    } as any)).toEqual({ icon: "iconoven:terminal", verb: "Ran", target: "Git status check" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bash", toolArgs: JSON.stringify({ command: "bun run dev", summary: "Dev server startup" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "moved", toolDetails: { background_job_id: "bg_dev" } },
    } as any)).toEqual({ icon: "iconoven:terminal", verb: "Background", target: "Dev server startup" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "run_code", toolArgs: JSON.stringify({ code: "console.log(42);", summary: "JSON data parsing" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "42" },
    } as any)).toEqual({ icon: "mdi:language-javascript", verb: "Ran", target: "JSON data parsing" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_cancel", toolArgs: JSON.stringify({ job_id: "bg_js" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "Background Task (run_code) — cancelled", toolDetails: { env: { kind: "run_code" } } },
    } as any)).toMatchObject({ icon: "mdi:language-javascript", verb: "Canceled", target: "Script background task" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_check", toolArgs: JSON.stringify({ job_id: "bg_js" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "1:hello", toolDetails: { env: { kind: "run_code", page: "1-1/1" } } },
    } as any)).toMatchObject({ icon: "mdi:language-javascript", verb: "Read", target: "Background task#L1-1" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_check", toolArgs: JSON.stringify({ job_id: "bg_js" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "1:hello", toolDetails: { env: { kind: "run_code", summary: "Dataset transform", page: "1-5/5" } } },
    } as any)).toMatchObject({ icon: "mdi:language-javascript", verb: "Read", target: "Dataset transform#L1-5" });
    expect(toolSummary({
      call: { type: "tool_call", toolId: "t", toolName: "bg_cancel", toolArgs: JSON.stringify({ job_id: "bg_js" }) },
      result: { type: "tool_result", toolId: "t", toolResult: "", toolDetails: { env: { kind: "run_code", summary: "Dataset transform", cancelled: "true" } } },
    } as any)).toMatchObject({ icon: "mdi:language-javascript", verb: "Canceled", target: "Dataset transform" });
    expect(specialTitle([
      { call: { type: "tool_call", toolId: "1", toolName: "bash" } },
      { call: { type: "tool_call", toolId: "2", toolName: "run_code" } },
    ] as any)).toBe("Ran 2 commands");
    expect(partitionToolSegs([
      { call: { type: "tool_call", toolId: "1", toolName: "bash" } },
      { call: { type: "tool_call", toolId: "2", toolName: "run_code" } },
    ] as any)).toHaveLength(1);
  });

  test("bg_await rows are header-only in every state (no body, no chevron)", () => {
    expect(isHeaderOnlySleep("bg_await", false)).toBe(true);
    // A finished await is still header-only: the outcome lives in the header
    // summary ("Awaited 30s" / "Woken early …"), never in a body.
    expect(isHeaderOnlySleep("bg_await", true)).toBe(true);
    expect(isHeaderOnlySleep("bash", false)).toBe(false);
    expect(isHeaderOnlySleep("bash", true)).toBe(false);
    expect(isHeaderOnlySleep("run_code", false)).toBe(false);
  });

  test("aggregate keeps detached bash and finished bg_await units with their results", () => {
    const list: ChatMessage[] = [
      { id: "one", role: "assistant", srcIdx: 1, blocks: [
        { type: "tool_call", toolId: "b", toolName: "bash", toolArgs: JSON.stringify({ command: "sleep 30 && echo done" }) },
        { type: "tool_result", toolId: "b", toolResult: "moved to background", toolDetails: { background_job_id: "bg_1" } },
        { type: "tool_call", toolId: "s", toolName: "bg_await", toolArgs: JSON.stringify({ max_wait_seconds: 30, waiting_for: "bg_1", summary: "waiting for build" }) },
        { type: "tool_result", toolId: "s", toolResult: "Woken early after 12s: a background task finished — its completion notice is now in context." },
      ]},
    ];
    const blocks = buildRenderBlocks(list);
    expect(blocks).toHaveLength(1);
    expect(blocks[0].kind).toBe("series");
    if (blocks[0].kind === "series") {
      expect(blocks[0].units.map((u) => u.call?.toolId)).toEqual(["b", "s"]);
      // The finished await keeps its result text in the unit, but the row
      // stays header-only: the summary carries the outcome, the body gate
      // keeps it shut (no chevron, nothing to expand).
      const awaited = blocks[0].units.find((u) => u.call?.toolId === "s");
      expect(awaited?.result?.toolResult).toContain("Woken early");
      expect(isHeaderOnlySleep(awaited?.call?.toolName || "", !!awaited?.result)).toBe(true);
    }
  });
});

describe("Background hook (session-owned tasks)", () => {
  test("session tasks are the source of truth; live chunks glue after the tail", async () => {
    const { createBackground } = await import("../web/src/indirect-code/hooks/useBackground");
    const { createRoot } = await import("solid-js");
    const sent: any[] = [];
    createRoot((dispose) => {
      const bg = createBackground({
        send: (p) => { sent.push(p); },
        isOpen: () => true,
        getSessionId: () => "s1",
        toast: () => {},
      });
      // Authoritative list from session_data.
      bg.noteSessionTasks([
        { id: "bg_1", kind: "bash", label: "sleep 30", status: "running", startedAt: 1, content: "history-" },
      ]);
      expect(bg.sessionJobs().map((t) => t.id)).toEqual(["bg_1"]);
      expect(bg.running().map((t) => t.id)).toEqual(["bg_1"]);
      // Live chunks append for known jobs; unknown ids are dropped
      // (stale chunk from a session we already left).
      bg.noteOutput("bg_1", "live-1", "s1");
      expect(bg.output()["bg_1"] || "").toBe("live-1");
      bg.noteOutput("bg_2", "live-1", "s1");
      expect(bg.output()["bg_2"] || "").toBe("");
      // Numbered chunks (seq + first line) feed liveTail: only lines past
      // the snapshot total show (exact, no dup, no cut).
      bg.noteOutput("bg_1", "a\nb", "s1", 8, 2);
      expect(bg.liveTail("bg_1")).toBe("a\nb");
      // BUG 1 regression: a payload for ANOTHER session must never leak
      // into the open session's card (and vice versa) — each session owns
      // its own list, exactly like the todo list.
      bg.noteSessionTasks([{ id: "bg_B", kind: "bash", label: "other-session-task", status: "running", startedAt: 1 }], "session-B");
      expect(bg.sessionJobs().some((t) => t.id === "bg_B")).toBe(false);
      expect(bg.sessionJobs().map((t) => t.id)).toEqual(["bg_1"]);
      // A live chunk for session B's job stays in B's buffers.
      bg.noteOutput("bg_B", "leak", "session-B", 1, 1);
      expect(bg.output()["bg_B"] || "").toBe("");
      // Events for other sessions never touch the open list either.
      bg.noteSessionTaskEvent({ type: "bg_task_registered", sessionId: "session-B", jobId: "bg_B2", kind: "bash", label: "x" });
      expect(bg.sessionJobs().some((t) => t.id === "bg_B2")).toBe(false);
      // Finished tasks stay (never GCed).
      bg.noteSessionTasks([
        { id: "bg_1", kind: "bash", label: "sleep 30", status: "done", startedAt: 1, endedAt: 2, content: "history-live-1" },
      ]);
      expect(bg.sessionJobs().map((t) => t.id)).toEqual(["bg_1"]);
      expect(bg.running()).toEqual([]);
      expect(bg.sessionContent("bg_1")).toBe("history-live-1");
      // Register/finish events touch the list without a full refresh (preserving command preview alongside summary label).
      bg.noteSessionTaskEvent({ type: "bg_task_registered", sessionId: "s1", jobId: "bg_9", kind: "run_code", label: "Data parsing run", command: "console.log('parse')" });
      expect(bg.sessionJobs().find((t) => t.id === "bg_9")).toMatchObject({ label: "Data parsing run", command: "console.log('parse')" });
      bg.noteSessionTaskEvent({ type: "bg_task_finished", sessionId: "s1", jobId: "bg_9", status: "done" });
      expect(bg.sessionJobs().find((t) => t.id === "bg_9")?.status).toBe("done");
      bg.noteSessionTasks([
        { id: "bg_9", kind: "run_code", label: "Data parsing run", command: "console.log('parse')", status: "done", startedAt: 2 },
      ]);
      expect(bg.sessionJobs().find((t) => t.id === "bg_9")?.command).toBe("console.log('parse')");
      // Foreign sessions never leak in.
      bg.noteSessionTaskEvent({ type: "bg_task_registered", sessionId: "other", jobId: "bg_x", kind: "bash", label: "x" });
      expect(bg.sessionJobs().some((t) => t.id === "bg_x")).toBe(false);
      dispose();
    });
  });

  test("byte offsets overlap multibyte snapshot tails and retire acknowledged sequences", async () => {
    const { createBackground } = await import("../web/src/indirect-code/hooks/useBackground");
    const { createRoot } = await import("solid-js");
    createRoot((dispose) => {
      const bg = createBackground({ send: () => {}, isOpen: () => true, getSessionId: () => "s1", toast: () => {} });
      bg.noteSessionTasks([{ id: "j", kind: "bash", label: "x", status: "running", startedAt: 1, totalBytes: 2, seq: 0 }]);
      // Snapshot covers "hi" (2 UTF-8 bytes). Chunk starts at byte 1 and
      // repeats "i" before adding a four-byte emoji.
      bg.noteOutput("j", "i😀", "s1", 1, 1, undefined, true);
      bg.noteOutput("j", "i😀", "s1", 1, 1, undefined, true); // replay
      bg.noteOutput("j", "!\n", "s1", 6, 2, undefined, true);
      expect(bg.liveTail("j")).toBe("😀!\n");
      // The daemon snapshot now includes seq 1; only seq 2 remains live.
      bg.noteSessionTasks([{ id: "j", kind: "bash", label: "x", status: "running", startedAt: 1, totalBytes: 6, seq: 1 }]);
      expect(bg.liveTail("j")).toBe("!\n");
      bg.noteSessionTasks([{ id: "j", kind: "bash", label: "x", status: "done", startedAt: 1, totalBytes: 8, seq: 2 }]);
      expect(bg.running()).toEqual([]);
      bg.purgeSession("s1");
      expect(bg.sessionJobs()).toEqual([]);
      bg.reset();
      dispose();
    });
  });
});

describe("Tool row model", () => {
  test("builds without throwing: eager memos must not read consts declared below them", async () => {
    const { useToolUnitModel } = await import("../web/src/indirect-code/components/tool/toolUnitModel");
    const { createRoot } = await import("solid-js");
    const ctx: any = {
      toolProgress: () => ({}),
      toolStarts: () => ({ s1: 100000 }),
      turnClock: () => 105000,
      elapsedLabel: (ms: number) => `${ms}ms`,
      backgroundJobs: () => [],
      bgOutput: () => ({}),
      bgClock: () => 0,
    };
    const sleepUnit: any = {
      call: { type: "tool_call", toolId: "s1", toolName: "bg_await", toolArgs: JSON.stringify({ max_wait_seconds: 30, waiting_for: "bg_1", summary: "waiting for build" }) },
    };
    const bashUnit: any = {
      call: { type: "tool_call", toolId: "b1", toolName: "bash", toolArgs: JSON.stringify({ command: "echo hi" }) },
      result: { type: "tool_result", toolId: "b1", toolResult: "hi" },
    };
    createRoot((dispose) => {
      // Before the reorder this threw `ReferenceError: Cannot access 'name'
      // before initialization` out of the hook — the eager hasContent memo
      // read a const declared below it, breaking every tool row on expand.
      const sleep = useToolUnitModel(ctx, "m1", sleepUnit, 0, () => true, () => true);
      expect(sleep.name()).toBe("bg_await");
      expect(sleep.open()).toBe(false); // header-only while running
      expect(sleep.expandable()).toBe(false); // no chevron for bg_await
      expect(sleep.openBody()).toBe(false); // ...and never a body
      expect(sleep.sleepRemaining()).toBe("25s left");
      const bash = useToolUnitModel(ctx, "m1", bashUnit, 1, () => false, () => false);
      expect(bash.sum().verb).toBe("Ran");
      expect(bash.open()).toBe(false);
      expect(bash.expandable()).toBe(true); // normal rows keep the chevron
      // A finished await is header-only too: no chevron, no body, ever.
      const sleptUnit: any = {
        call: { type: "tool_call", toolId: "s2", toolName: "bg_await", toolArgs: JSON.stringify({ max_wait_seconds: 30, waiting_for: "bg_1", summary: "waiting for build" }) },
        result: { type: "tool_result", toolId: "s2", toolResult: "Woken early after 12s: a background task finished." },
      };
      const slept = useToolUnitModel(ctx, "m1", sleptUnit, 2, () => false, () => false);
      expect(slept.name()).toBe("bg_await");
      expect(slept.expandable()).toBe(false);
      expect(slept.openBody()).toBe(false);
      // The summary arg stays visible in the header now that no body renders it.
      expect(slept.sleepLabel()).toBe("30s · waiting for build");
      // Clicking the row toggles the disclosure state but reveals nothing.
      slept.toggle();
      expect(slept.open()).toBe(true);
      expect(slept.openBody()).toBe(false);
      // `summary` arg works on bg_await, bash, and run_code while bashHeaderCmd always preserves raw command/code.
      const awaitSummaryUnit: any = {
        call: { type: "tool_call", toolId: "s3", toolName: "bg_await", toolArgs: JSON.stringify({ max_wait_seconds: 60, waiting_for: "bg_1", summary: "Unit test completion" }) },
        result: { type: "tool_result", toolId: "s3", toolResult: "done", toolDurationMs: 12000 },
      };
      const awaitSummary = useToolUnitModel(ctx, "m1", awaitSummaryUnit, 3, () => false, () => false);
      expect(awaitSummary.sleepLabel()).toBe("12s · Unit test completion");
      const bashSummaryUnit: any = {
        call: { type: "tool_call", toolId: "b2", toolName: "bash", toolArgs: JSON.stringify({ command: "git status -sb", summary: "Git status check" }) },
        result: { type: "tool_result", toolId: "b2", toolResult: "M a.ts" },
      };
      const bashSummary = useToolUnitModel(ctx, "m1", bashSummaryUnit, 4, () => false, () => false);
      expect(bashSummary.taskSummary()).toBe("Git status check");
      expect(bashSummary.sum().target).toBe("Git status check");
      expect(bashSummary.bashHeaderCmd()).toBe("git status -sb");
      const scriptSummaryUnit: any = {
        call: { type: "tool_call", toolId: "e2", toolName: "run_code", toolArgs: JSON.stringify({ code: "// parse\nconsole.log(123);", summary: "JSON data parsing" }) },
        result: { type: "tool_result", toolId: "e2", toolResult: "123" },
      };
      const scriptSummary = useToolUnitModel(ctx, "m1", scriptSummaryUnit, 5, () => false, () => false);
      expect(scriptSummary.taskSummary()).toBe("JSON data parsing");
      expect(scriptSummary.sum().target).toBe("JSON data parsing");
      expect(scriptSummary.bashHeaderCmd()).toBe("console.log(123);");
      dispose();
    });
  });

});


test("streaming reuses unchanged historical turn derivations and invalidates edits", () => {
  const build = createRenderBlockBuilder();
  const old: ChatMessage = { id: "old", role: "assistant", turnIndex: 1, blocks: [{ type: "reasoning", reasoning: "old thought" }, { type: "text", text: "old answer" }] };
  const live: ChatMessage = { id: "live", role: "assistant", turnIndex: 2, streaming: true, blocks: [{ type: "reasoning", reasoning: "new thought" }] };
  const first = build([old, live]);
  const updated = appendReasoningDelta([old, live], " delta");
  const second = build(updated);
  expect(second).toEqual(buildRenderBlocks(updated));
  expect(second).toHaveLength(2);
  expect(second[0]).toBe(first[0]);
  expect(second[1]).not.toBe(first[1]);
  const edited = [{ ...old, blocks: [{ type: "text" as const, text: "edited" }] }, updated[1]];
  expect(build(edited)).toEqual(buildRenderBlocks(edited));
  build([]);
  expect(build([old, live])[0]).not.toBe(first[0]);
});

describe("Shared active-children helper, live session ordering, child cancellation, and folder explorer navigation", () => {
  test("activeChildren helpers treat loaded live swarm/subagents as authoritative over stale mirror counts", async () => {
    const {
      countLiveSwarmWorkersTotal,
      countWorkingSwarmWorkers,
      hasSessionActiveChildren,
      resolveActiveSubagents,
      resolveActiveSwarmWorkers,
    } = await import("../web/src/indirect-code/utils/activeChildren");

    const openSwarm = {
      phase: "open" as const,
      members: [
        { role: "coordinator" as const, killed: false, runState: "working" as const },
        { role: "monitor" as const, killed: false, runState: "working" as const },
        { role: "worker" as const, killed: false, runState: "working" as const },
        { role: "worker" as const, killed: false, runState: "waiting" as const, activeBgCount: 1 },
        { role: "worker" as const, killed: false, runState: "waiting" as const },
        { role: "worker" as const, killed: true, runState: "killed" as const },
      ],
    };

    expect(countWorkingSwarmWorkers(openSwarm)).toBe(2);
    expect(countLiveSwarmWorkersTotal(openSwarm)).toBe(3);

    // Closed swarm always resolves to 0 working even if mirror still reports active=true, working=2.
    const staleMirror = {
      swarmSummary: { active: true, working: 2 },
      subagentCount: { running: 3 },
    };
    const closedSwarm = { phase: "closed" as const, members: openSwarm.members };
    expect(countWorkingSwarmWorkers(closedSwarm)).toBe(0);
    expect(resolveActiveSwarmWorkers(staleMirror, closedSwarm)).toBe(0);

    // Open swarm with 0 working workers overrides stale mirror working=2.
    const idleOpenSwarm = {
      phase: "open" as const,
      members: [
        { role: "coordinator" as const, killed: false, runState: "working" as const },
        { role: "worker" as const, killed: false, runState: "waiting" as const },
      ],
    };
    expect(resolveActiveSwarmWorkers(staleMirror, idleOpenSwarm)).toBe(0);

    // Unloaded live swarm (null) falls back to mirror.
    expect(resolveActiveSwarmWorkers(staleMirror, null)).toBe(2);

    // Loaded subagents with 0 running override stale mirror subagentCount.running=3.
    const loadedIdleSubs = {
      subagentsOf: (sid: string) => (sid === "s1" ? [{ id: "c1", status: "done" }] : []),
      runningCount: () => 0,
    };
    expect(resolveActiveSubagents("s1", staleMirror, loadedIdleSubs)).toBe(0);
    expect(hasSessionActiveChildren("s1", staleMirror, idleOpenSwarm, loadedIdleSubs)).toBe(false);

    // Unloaded subagents (subagentsOf empty) fall back to mirror.
    expect(resolveActiveSubagents("s2", staleMirror, loadedIdleSubs)).toBe(3);
    expect(hasSessionActiveChildren("s2", staleMirror, idleOpenSwarm, loadedIdleSubs)).toBe(true);
  });

  test("isLiveSession and compareSessions keep sessions with active swarm/subagent children in the live group", async () => {
    const { isLiveSession } = await import("../web/src/indirect-code/paths");

    expect(isLiveSession({ status: "idle" })).toBe(false);
    expect(isLiveSession({ status: "running" })).toBe(true);
    expect(isLiveSession({ status: "idle", subagentCount: { running: 1 } })).toBe(true);
    expect(isLiveSession({ status: "idle", swarmSummary: { active: true, working: 1 } })).toBe(true);
    expect(isLiveSession({ status: "idle", swarmSummary: { active: true, working: 0 } })).toBe(false);
    expect(isLiveSession({ status: "idle", swarmSummary: { active: false, working: 2 } })).toBe(false);

    const rows = [
      { id: "finished", status: "idle", createdAt: 2, updatedAt: 900, lastTurnEndedAt: 900 },
      {
        id: "idle-with-swarm",
        status: "idle",
        createdAt: 1,
        updatedAt: 500,
        lastTurnStartedAt: 300,
        lastTurnEndedAt: 400,
        swarmSummary: { active: true, working: 2 },
      },
      {
        id: "idle-with-sub",
        status: "idle",
        createdAt: 1,
        updatedAt: 500,
        lastTurnStartedAt: 350,
        lastTurnEndedAt: 450,
        subagentCount: { running: 1 },
      },
    ];
    expect([...rows].sort(compareSessions).map((r) => r.id)).toEqual([
      "idle-with-sub",
      "idle-with-swarm",
      "finished",
    ]);
    expect(sessionTimeLabel(rows[1]!)).toBe(300);
  });

  test("cancelTurnForSession tracks child cancellation separately without corrupting ended turnActivity", async () => {
    const prevDocDesc = Object.getOwnPropertyDescriptor(globalThis, "document");
    const prevRafDesc = Object.getOwnPropertyDescriptor(globalThis, "requestAnimationFrame");
    const prevCafDesc = Object.getOwnPropertyDescriptor(globalThis, "cancelAnimationFrame");
    (globalThis as Record<string, unknown>).document = {
      hidden: false,
      visibilityState: "visible",
      addEventListener: () => {},
      removeEventListener: () => {},
    };
    (globalThis as Record<string, unknown>).requestAnimationFrame = () => 1;
    (globalThis as Record<string, unknown>).cancelAnimationFrame = () => {};

    try {
      const { createRoot } = await import("solid-js");
      const { createTranscript } = await import("../web/src/indirect-code/hooks/useTranscript");
      const sent: any[] = [];

      createRoot((dispose) => {
        const t = createTranscript({
          send: (cmd) => sent.push(cmd),
          isOpen: () => true,
          getSessionId: () => "s1",
          getHostId: () => "h1",
          toast: () => {},
          showChoice: async () => null,
          onTurnIdle: () => {},
          onUsageContext: () => {},
        });

        // Simulate a completed parent turn on active session s1 (now idle, e.g. swarm workers running).
        t.beginTurn();
        t.handleStatusEvent({ type: "session_status", sessionId: "s1", status: "idle" });
        expect(t.sessionStatus()).toBe("idle");
        expect(t.turnActivity()?.status).toBe("completed");
        const completedEndedAt = t.turnActivity()?.endedAt;

        // Stopping active children must NOT mutate ended turnActivity to "cancelling".
        t.cancelTurnForSession("s1");
        expect(sent).toHaveLength(1);
        expect(sent[0]).toEqual({ type: "cancel", sessionId: "s1" });
        expect(t.turnActivity()?.status).toBe("completed");
        expect(t.turnActivity()?.endedAt).toBe(completedEndedAt);
        expect(t.isCancellingChildren("s1")).toBe(true);

        // Double-click spam while stopping children is ignored.
        t.cancelTurnForSession("s1");
        expect(sent).toHaveLength(1);

        // Clearing child-cancelling allows subsequent cancels cleanly.
        t.clearCancellingChildren("s1");
        expect(t.isCancellingChildren("s1")).toBe(false);

        // Non-active session cancel also tracks independently and clears on host switch (resetCaches).
        t.cancelTurnForSession("s2");
        expect(sent).toHaveLength(2);
        expect(t.isCancellingChildren("s2")).toBe(true);
        t.resetCaches();
        expect(t.isCancellingChildren("s2")).toBe(false);

        // When the active session's own turn IS running, cancel transitions turnActivity to "cancelling".
        t.beginTurn();
        expect(t.sessionStatus()).toBe("running");
        t.cancelTurnForSession("s1");
        expect(t.turnActivity()?.status).toBe("cancelling");
        expect(t.isCancellingChildren("s1")).toBe(false);

        dispose();
      });
    } finally {
      if (prevDocDesc) Object.defineProperty(globalThis, "document", prevDocDesc);
      else delete (globalThis as Record<string, unknown>).document;
      if (prevRafDesc) Object.defineProperty(globalThis, "requestAnimationFrame", prevRafDesc);
      else delete (globalThis as Record<string, unknown>).requestAnimationFrame;
      if (prevCafDesc) Object.defineProperty(globalThis, "cancelAnimationFrame", prevCafDesc);
      else delete (globalThis as Record<string, unknown>).cancelAnimationFrame;
    }
  });

  test("useSwarm aligns workingCount and totalMemberCount with worker-only rollup while memberTabCount keeps non-monitor roster count", async () => {
    const path = await import("node:path");
    const root = path.join(import.meta.dir, "..");
    const solidClientPath = path.join(root, "node_modules", "solid-js", "dist", "solid.js");
    const entryPath = path.join(root, "web", "src", "indirect-code", "__client_swarm_counts_entry__.ts");
    const built = await Bun.build({
      entrypoints: [entryPath],
      target: "bun",
      format: "esm",
      plugins: [
        {
          name: "solid-client-swarm-counts",
          setup(build) {
            build.onResolve({ filter: /__client_swarm_counts_entry__\.ts$/ }, () => ({ path: entryPath }));
            build.onLoad({ filter: /__client_swarm_counts_entry__\.ts$/ }, () => ({
              contents: `
                export { createRoot } from "solid-js";
                export { createSwarm } from "./hooks/useSwarm";
              `,
              loader: "ts",
            }));
            build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          },
        },
      ],
    });
    expect(built.success).toBe(true);
    const js = await built.outputs[0]!.text();
    const clientMod = await import(
      `data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`
    );

    clientMod.createRoot((dispose: () => void) => {
      const swarm = clientMod.createSwarm({
        send: () => {},
        isOpen: () => true,
        getSessionId: () => "sess-coord",
        toast: () => {},
      });
      swarm.handleMessage({
        type: "swarm_state",
        sessionId: "sess-coord",
        swarm: {
          swarmId: "sw-1",
          coordinatorSessionId: "sess-coord",
          title: "Counts test",
          phase: "open",
          members: [
            { name: "coordinator", conversationId: "sess-coord", role: "coordinator", runState: "working", killed: false },
            { name: "monitor", conversationId: "conv-mon", role: "monitor", runState: "working", killed: false },
            { name: "w1", conversationId: "conv-w1", role: "worker", runState: "working", killed: false },
            { name: "w2", conversationId: "conv-w2", role: "worker", runState: "waiting", activeBgCount: 1, killed: false },
            { name: "w3", conversationId: "conv-w3", role: "worker", runState: "waiting", killed: false },
            { name: "w4", conversationId: "conv-w4", role: "worker", runState: "killed", killed: true },
          ],
          messages: [],
        },
      });

      expect(swarm.workingCount()).toBe(2);
      expect(swarm.totalMemberCount()).toBe(3);
      expect(swarm.memberTabCount()).toBe(5);
      dispose();
    });
  });

  test("folder citations open in-app file explorer on trailing slash, session_file_data isDir/directory, and streamed HEAD is-dir", async () => {
    const { createRoot } = await import("solid-js");
    const { createProjectFiles } = await import("../web/src/indirect-code/hooks/useProjectFiles");
    const { createReview } = await import("../web/src/indirect-code/hooks/useReview");

    // 1. useProjectFiles passes initialPath through to browse_project_files.
    createRoot((dispose) => {
      const sent: any[] = [];
      const pf = createProjectFiles({
        send: (cmd) => sent.push(cmd),
        isOpen: () => true,
        isHostOnline: () => true,
        getHostId: () => "h1",
        getProjectId: () => "p1",
        getSessionId: () => "s1",
        getProjectName: () => "app",
        getProjectPath: () => "/repo",
        openFile: () => {},
      });
      pf.openProjectFiles({ initialPath: "web/src/indirect-code" });
      expect(sent[0]).toMatchObject({
        type: "browse_project_files",
        path: "web/src/indirect-code",
      });
      dispose();
    });

    // 2. Trailing slash immediately calls onOpenDirectory without opening PreviewModal.
    createRoot((dispose) => {
      const sent: any[] = [];
      const openedDirs: any[] = [];
      const review = createReview({
        send: (cmd) => sent.push(cmd),
        isOpen: () => true,
        getSessionId: () => "s1",
        getHostId: () => "h1",
        getProjectId: () => "p1",
        isSessionRunning: () => false,
        toast: () => {},
        showConfirm: async () => true,
        isHostOnline: () => true,
        onOpenDirectory: (req) => openedDirs.push(req),
      });

      review.openLocalFile({ path: "web/src/" });
      expect(openedDirs).toHaveLength(1);
      expect(openedDirs[0]).toMatchObject({ path: "web/src/", sessionId: "s1", projectId: "p1" });
      expect(review.previewFile()).toBeNull();
      expect(sent).toHaveLength(0);

      // 2b. Trailing slash cancels any in-flight preview load so late data cannot pop over ProjectFilesModal.
      review.openLocalFile({ path: "slow.ts", kindHint: "text" });
      const slowReq = sent.find((c) => c.type === "get_session_file" && c.path === "slow.ts");
      expect(slowReq).toBeDefined();
      expect(review.previewFile()?.loading).toBe(true);

      review.openLocalFile({ path: "docs/" });
      expect(review.previewFile()).toBeNull();
      expect(sent.some((c) => c.type === "cancel_file_read" && c.requestId === slowReq.requestId)).toBe(true);
      expect(openedDirs).toHaveLength(2);
      expect(openedDirs[1]).toMatchObject({ path: "docs/" });
      // Late session_file_data for the cancelled preview MUST be ignored.
      expect(
        review.noteSessionFileData({
          type: "session_file_data",
          requestId: slowReq.requestId,
          kind: "code",
          text: "export const x = 1;",
        }),
      ).toBe(false);
      expect(review.previewFile()).toBeNull();

      // 3. session_file_data with isDir: true or kind: "directory" closes PreviewModal and opens directory.
      review.openLocalFile({ path: "src/components", kindHint: "text" });
      const req = sent.find((c) => c.type === "get_session_file" && c.path === "src/components");
      expect(req).toBeDefined();
      expect(review.previewFile()?.loading).toBe(true);

      review.noteSessionFileData({
        type: "session_file_data",
        requestId: req.requestId,
        kind: "directory",
        isDir: true,
        path: "/repo/src/components",
        relPath: "src/components",
      });
      expect(review.previewFile()).toBeNull();
      expect(openedDirs).toHaveLength(3);
      expect(openedDirs[2]).toMatchObject({ path: "/repo/src/components" });

      dispose();
    });

    // 4. openStreamedFile HEAD returning X-Stream-Is-Dir: 1 or "is a directory" error closes preview & calls onOpenDirectory.
    const origFetch = globalThis.fetch;
    let mode: "header" | "header_rel" | "error" = "header";
    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      if (url.includes("/file-stream-ticket")) {
        return new Response(
          JSON.stringify({
            success: true,
            url: "/api/indirect-code/hosts/h1/file-stream?t=dirprobe",
            downloadUrl: "/api/indirect-code/hosts/h1/file-stream?t=dirprobe&download=1",
            expiresAt: Date.now() + 60_000,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.includes("/file-stream") && init?.method === "HEAD") {
        if (mode === "header") {
          return new Response(null, { status: 400, headers: { "X-Stream-Is-Dir": "1" } });
        }
        if (mode === "header_rel") {
          return new Response(null, {
            status: 400,
            headers: {
              "X-Stream-Is-Dir": "1",
              "X-File-Rel-Path": encodeURIComponent("$BRAIN_DIR/my notes"),
            },
          });
        }
        return new Response(null, {
          status: 400,
          headers: { "X-Stream-Error": encodeURIComponent("path is a directory") },
        });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    }) as typeof fetch;

    try {
      await new Promise<void>((resolve, reject) => {
        createRoot(async (dispose) => {
          try {
            const openedDirs: any[] = [];
            const review = createReview({
              send: () => {},
              isOpen: () => true,
              getSessionId: () => "s1",
              getHostId: () => "h1",
              getProjectId: () => "p1",
              isSessionRunning: () => false,
              toast: () => {},
              showConfirm: async () => true,
              isHostOnline: () => true,
              onOpenDirectory: (req) => openedDirs.push(req),
            });

            mode = "header";
            review.openLocalFile({ path: "packages/agent" });
            for (let i = 0; i < 40 && openedDirs.length < 1; i++) {
              await new Promise((r) => setTimeout(r, 10));
            }
            expect(openedDirs).toHaveLength(1);
            expect(openedDirs[0]).toMatchObject({ path: "packages/agent" });
            expect(review.previewFile()).toBeNull();

            mode = "header_rel";
            review.openLocalFile({ path: "/abs/brain/my notes" });
            for (let i = 0; i < 40 && openedDirs.length < 2; i++) {
              await new Promise((r) => setTimeout(r, 10));
            }
            expect(openedDirs).toHaveLength(2);
            expect(openedDirs[1]).toMatchObject({
              path: "$BRAIN_DIR/my notes",
              relPath: "$BRAIN_DIR/my notes",
            });
            expect(review.previewFile()).toBeNull();

            mode = "error";
            review.openLocalFile({ path: "packages/core" });
            for (let i = 0; i < 40 && openedDirs.length < 3; i++) {
              await new Promise((r) => setTimeout(r, 10));
            }
            expect(openedDirs).toHaveLength(3);
            expect(openedDirs[2]).toMatchObject({ path: "packages/core" });
            expect(review.previewFile()).toBeNull();

            dispose();
            resolve();
          } catch (err) {
            dispose();
            reject(err);
          }
        });
      });
    } finally {
      globalThis.fetch = origFetch;
    }
  });
});
