import { describe, expect, test } from "bun:test";
import { SIGNAL_TOOL_NAMES, withoutTodoActivity } from "../web/src/indirect-code/live";
import { createRenderBlockBuilder, latestShortTurnMessage, toolSummary } from "../web/src/indirect-code/transcript";
import { parseManageSubagentsView } from "../web/src/indirect-code/utils/subagentTools";
import type { ChatMessage, SubagentInfo } from "../web/src/indirect-code/types";

describe("message_user transcript projection & transcript tool summaries", () => {
  test("message_user renders as a normal assistant message and survives subsequent tool calls in the same turn", () => {
    expect(SIGNAL_TOOL_NAMES.has("message_user")).toBe(true);

    const messages: ChatMessage[] = [
      {
        id: "u1",
        role: "user",
        turnIndex: 1,
        isTurnStart: true,
        blocks: [{ type: "text", text: "Why did X fail? Tell me first, then fix it." }],
      },
      {
        id: "a1",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          { type: "tool_call", toolId: "tc_read", toolName: "read", toolArgs: '{"path":"src/x.ts"}' },
          { type: "tool_result", toolId: "tc_read", toolName: "read", toolResult: "const x = 1;" },
        ],
      },
      {
        id: "a2",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          {
            type: "tool_call",
            toolId: "tc_mu",
            toolName: "message_user",
            toolArgs: JSON.stringify({
              message: "I found why X failed: missing null guard in `src/x.ts:12`. I am patching it now.",
            }),
          },
          {
            type: "tool_result",
            toolId: "tc_mu",
            toolName: "message_user",
            toolResult: "Message delivered to the user.",
          },
        ],
      },
      {
        id: "a3",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          { type: "tool_call", toolId: "tc_edit", toolName: "edit", toolArgs: '{"path":"src/x.ts"}' },
          { type: "tool_result", toolId: "tc_edit", toolName: "edit", toolResult: "Edited src/x.ts" },
        ],
      },
      {
        id: "a4",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          {
            type: "tool_call",
            toolId: "tc_fin",
            toolName: "finish_entire_request",
            toolArgs: JSON.stringify({ final_message_to_user: "All done — fixed and verified." }),
          },
          {
            type: "tool_result",
            toolId: "tc_fin",
            toolName: "finish_entire_request",
            toolResult: "Request finished; final_message_to_user is the only text the user reads.",
          },
        ],
      },
    ];

    const projected = withoutTodoActivity(messages);
    const msgMid = projected.find((m) => m.id === "a2");
    expect(msgMid).toBeDefined();
    expect(msgMid!.hasUserMessage).toBe(true);
    expect(msgMid!.blocks).toEqual([
      {
        type: "text",
        text: "I found why X failed: missing null guard in `src/x.ts:12`. I am patching it now.",
      },
    ]);

    // Build render blocks — mid-turn message_user MUST stay visible even though edit + finish ran after it!
    const buildBlocks = createRenderBlockBuilder();
    const blocks = buildBlocks(messages);
    const renderedTexts: string[] = [];
    for (const blk of blocks) {
      const textMsg = blk.kind === "series" ? blk.textMsg : blk.msg;
      if (!textMsg || textMsg.role !== "assistant") continue;
      for (const b of textMsg.blocks) {
        if (b.type === "text" && b.text?.trim()) renderedTexts.push(b.text.trim());
      }
      // No message_user tool call should ever appear as a visible tool unit.
      if (blk.kind === "series") {
        for (const u of blk.units) {
          expect(u.call?.toolName).not.toBe("message_user");
        }
      }
    }
    expect(renderedTexts).toEqual([
      "I found why X failed: missing null guard in `src/x.ts:12`. I am patching it now.",
      "All done — fixed and verified.",
    ]);
  });

  test("failed or pending message_user calls do not leak into transcript", () => {
    const messages: ChatMessage[] = [
      {
        id: "a_err",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          {
            type: "tool_call",
            toolId: "tc_mu_err",
            toolName: "message_user",
            toolArgs: JSON.stringify({ message: "Should not appear" }),
          },
          {
            type: "tool_result",
            toolId: "tc_mu_err",
            toolName: "message_user",
            toolResult: "message is required",
            isError: true,
          },
        ],
      },
      {
        id: "a_pending",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          {
            type: "tool_call",
            toolId: "tc_mu_pending",
            toolName: "message_user",
            toolArgs: JSON.stringify({ message: "Streaming partial" }),
          },
        ],
      },
    ];
    expect(withoutTodoActivity(messages)).toEqual([]);
  });

  test("latestShortTurnMessage surfaces mid-turn message_user updates", () => {
    const messages: ChatMessage[] = [
      { id: "u1", role: "user", turnIndex: 1, isTurnStart: true, blocks: [{ type: "text", text: "Check X" }] },
      {
        id: "a1",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          {
            type: "tool_call",
            toolId: "tc_mu",
            toolName: "message_user",
            toolArgs: JSON.stringify({ message: "Found root cause in auth.ts; patching now." }),
          },
          { type: "tool_result", toolId: "tc_mu", toolName: "message_user", toolResult: "Message delivered." },
        ],
      },
    ];
    expect(latestShortTurnMessage(messages)).toBe("Found root cause in auth.ts; patching now.");
  });

  test("toolSummary formats manage_subagents and swarm transcript actions cleanly", () => {
    const subSummary = toolSummary({
      id: "m1",
      call: {
        type: "tool_call",
        toolId: "m1",
        toolName: "manage_subagents",
        toolArgs: JSON.stringify({ action: "transcript", sessionIds: ["child_1"] }),
      },
      result: { type: "tool_result", toolId: "m1", toolName: "manage_subagents", toolResult: "=== Transcript ===" },
    });
    expect(subSummary.verb).toBe("Read transcript");
    expect(subSummary.target).toBe("subagent transcript");

    const swarmSummary = toolSummary({
      id: "s1",
      call: {
        type: "tool_call",
        toolId: "s1",
        toolName: "swarm",
        toolArgs: JSON.stringify({ action: "transcript", name: "researcher" }),
      },
      result: { type: "tool_result", toolId: "s1", toolName: "swarm", toolResult: "=== Transcript ===" },
    });
    expect(swarmSummary.verb).toBe("Read transcript");
    expect(swarmSummary.target).toBe("researcher");
  });

  test("parseManageSubagentsView matches singular sessionId instead of falling back to all subagents", () => {
    const all: SubagentInfo[] = [
      {
        sessionId: "child_a",
        parentSessionId: "parent_1",
        rootSessionId: "parent_1",
        role: "Alpha",
        agent: "general",
        workspaceMode: "inherit",
        status: "done",
        depth: 1,
        startedAt: 1000,
        updatedAt: 2000,
        recentSteps: [],
      },
      {
        sessionId: "child_b",
        parentSessionId: "parent_1",
        rootSessionId: "parent_1",
        role: "Beta",
        agent: "explore",
        workspaceMode: "inherit",
        status: "done",
        depth: 1,
        startedAt: 1000,
        updatedAt: 2000,
        recentSteps: [],
      },
    ];
    const view = parseManageSubagentsView(
      { action: "transcript", sessionId: "child_b" },
      "=== Transcript: Beta ===",
      { action: "transcript" },
      all,
      false,
    );
    expect(view.sessionIds).toEqual(["child_b"]);
    expect(view.matched.map((m) => m.sessionId)).toEqual(["child_b"]);
  });
});
