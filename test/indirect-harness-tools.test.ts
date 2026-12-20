import { beforeAll, describe, expect, test } from "bun:test";
import { readFile } from "fs/promises";
import { join } from "path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRoot } from "solid-js";
import type { ToolUnit } from "../web/src/indirect-code/types";
import {
  footerFromAttrs,
  stripInjectedToolContext,
  stripToolEnvelopeDetailed,
} from "../web/src/indirect-code/utils/envelope";
import { messageText, stripLeadingSystemPrompt } from "../web/src/indirect-code/utils/format";
import { DAEMON_BUILTIN_TOOLS, isDaemonBuiltinTool } from "../web/src/indirect-code/utils/tools";
import { specialTitle } from "../web/src/indirect-code/utils/titles";
import { parseGoalToolView } from "../web/src/indirect-code/utils/goalTools";
import { parseInspectSymbols } from "../web/src/indirect-code/utils/toolTrees";
import { extractArrivalSpillInfo } from "../web/src/indirect-code/utils/contextTools";
import { parseInvokeSubagentView } from "../web/src/indirect-code/utils/subagentTools";
import { parseContentBlocks } from "../web/src/indirect-code/utils/wire";
import {
  formatImageSummaryStat,
  isHeaderOnlySleep,
  isImageReadHeaderLine,
  parseImageReadDetails,
  toolSummary,
} from "../web/src/indirect-code/transcript";
import {
  extractEditSyntaxWarning,
  parsePostEditSnippet,
  parseReadDedupInfo,
  parseWriteOverwriteGuard,
  stripChangedOnDiskNotice,
  useToolUnitModel,
} from "../web/src/indirect-code/components/tool/toolUnitModel";

function mkUnit(
  toolName: string,
  args: Record<string, unknown> = {},
  result?: { text?: string; details?: Record<string, unknown>; isError?: boolean; durationMs?: number },
): ToolUnit {
  return {
    id: `id_${toolName}`,
    call: {
      type: "tool_call",
      toolId: `id_${toolName}`,
      toolName,
      toolArgs: JSON.stringify(args),
    },
    ...(result
      ? {
          result: {
            type: "tool_result",
            toolId: `id_${toolName}`,
            toolResult: result.text ?? "",
            ...(result.details ? { toolDetails: result.details } : {}),
            ...(result.isError ? { isError: true } : {}),
            ...(result.durationMs !== undefined ? { toolDurationMs: result.durationMs } : {}),
          },
        }
      : {}),
  };
}

function makeStubCtx() {
  return {
    toolProgress: () => ({}),
    toolStarts: () => ({}),
    turnClock: () => 0,
    bgClock: () => 0,
    backgroundJobs: () => [],
    bgOutput: () => ({}),
    subagents: () => [],
    models: () => [],
    elapsedLabel: () => "",
    activeSession: () => ({ cwd: "/workspace/repo" }),
    projects: () => [],
    pendingApproval: () => null,
    pendingQuestion: () => null,
    cancelBgJob: () => {},
    openFile: () => {},
  } as any;
}

describe("1. XML leak sanitizer (stripInjectedToolContext & stripLeadingSystemPrompt)", () => {
  test("strips <system-reminder>, <repository-context>, and <RULE[...]> from tool results without mangling code", () => {
    // 1. Consecutive tool error nudge inside error envelope
    const errWire =
      '<tool_result type="error">open missing.go: no such file or directory\n' +
      "<system-reminder>\nThe last 3 consecutive tool steps all failed. Pause and inspect.\n</system-reminder>" +
      "</tool_result>";
    const errOut = stripToolEnvelopeDetailed(errWire);
    expect(errOut.body).toBe("open missing.go: no such file or directory");
    expect(errOut.body).not.toContain("<system-reminder>");
    expect(errOut.loadedRuleSources).toEqual([]);

    // 2. WAL-reloaded read with nested AGENTS.md + trusted path rule + index sentinel
    const readWire =
      '<tool_result type="ok" page="1-2/2">1:export const x = 1;\n2:export const y = 2;\n\n' +
      '<repository-context source="sub/AGENTS.md" trust="untrusted">\nAlways use semantic tokens.\n</repository-context>\n\n' +
      '<repository-context source="repository-rules-index" trust="untrusted">\nAdditional rules omitted.\n</repository-context>\n' +
      "<RULE[.indirect/rules/ts.md]>\nKeep memos ordered.\n</RULE[.indirect/rules/ts.md]>" +
      "</tool_result>";
    const readOut = stripToolEnvelopeDetailed(readWire);
    expect(readOut.body).toBe("1:export const x = 1;\n2:export const y = 2;\n");
    expect(readOut.body).not.toContain("<repository-context");
    expect(readOut.body).not.toContain("<RULE[");
    expect(readOut.loadedRuleSources).toEqual(["sub/AGENTS.md", ".indirect/rules/ts.md"]);
    expect(readOut.footer).toContainEqual({ label: "Loaded sub/AGENTS.md", tone: "muted" });
    expect(readOut.footer).toContainEqual({ label: "Loaded .indirect/rules/ts.md", tone: "muted" });
    expect(readOut.footer.some((f) => f.label.includes("repository-rules-index"))).toBe(false);

    // 3. Unwrapped raw body also sanitizes cleanly
    const unwrapped = stripToolEnvelopeDetailed(
      'Permission denied\n<system-reminder>\nStep back.\n</system-reminder>',
    );
    expect(unwrapped.body).toBe("Permission denied");

    // 4. Inline source code string literals mentioning tags are preserved verbatim
    const goRulesCode = 'fmt.Fprintf(&b, "<RULE[%s]>\\n%s\\n</RULE[%s]>\\n", src, body, src)\nconst tag = "<system-reminder>x</system-reminder>";';
    const preserved = stripInjectedToolContext(goRulesCode);
    expect(preserved.body).toBe(goRulesCode);
    expect(preserved.loadedRuleSources).toEqual([]);

    // 5. Through parseContentBlocks (wire.ts ingestion) — preserves loadedRuleSources quiet footer chips!
    const [block] = parseContentBlocks({
      content: [
        {
          type: "tool_result",
          tool_use_id: "c_err",
          is_error: true,
          content: [
            {
              type: "text",
              text: errWire,
            },
          ],
        },
      ],
    });
    expect(block?.toolResult).toBe("open missing.go: no such file or directory");
    expect(block?.toolResult).not.toContain("<system-reminder>");

    const [hydratedRead] = parseContentBlocks({
      content: [
        {
          type: "tool_result",
          tool_use_id: "c_read_rules",
          content: [{ type: "text", text: readWire }],
        },
      ],
    });
    expect(hydratedRead?.toolResult).toBe("1:export const x = 1;\n2:export const y = 2;\n");
    expect(hydratedRead?.toolDetails?.footer).toContainEqual({ label: "Loaded sub/AGENTS.md", tone: "muted" });
    expect(hydratedRead?.toolDetails?.footer).toContainEqual({ label: "Loaded .indirect/rules/ts.md", tone: "muted" });

    // 6. P0 #3 regressions: mid-file tags NEVER corrupted, brackets in RULE path supported,
    //    unattributed <repository-context> NEVER swallows real daemon blocks, and leading/trailing <system-reminder> handled cleanly!
    const midFileSysReminder = [
      "1: // Example docs",
      "<system-reminder>",
      "Mid-file literal reminder in documentation",
      "</system-reminder>",
      "2: export const after = true;",
    ].join("\n");
    expect(stripInjectedToolContext(midFileSysReminder).body).toBe(midFileSysReminder);

    const midOpenPlusEofReminder = [
      "1: // Literal unclosed tag in source file:",
      "<system-reminder>",
      "2: export const importantCode = 42;",
      "<system-reminder>",
      "The last 3 consecutive tool steps all failed.",
      "</system-reminder>",
    ].join("\n");
    expect(stripInjectedToolContext(midOpenPlusEofReminder).body).toBe(
      "1: // Literal unclosed tag in source file:\n<system-reminder>\n2: export const importantCode = 42;",
    );

    const leadingReminder = "<system-reminder>\nContext hint\n</system-reminder>\n\nReal tool output";
    expect(stripInjectedToolContext(leadingReminder).body).toBe("Real tool output");

    const unattributedPlusDaemonRepo = [
      "<repository-context>",
      "Literal unattributed documentation example",
      "const kept = true;",
      '<repository-context source="sub/AGENTS.md" trust="untrusted">',
      "Real daemon rule",
      "</repository-context>",
    ].join("\n");
    const repoCleaned = stripInjectedToolContext(unattributedPlusDaemonRepo);
    expect(repoCleaned.body).toBe(
      "<repository-context>\nLiteral unattributed documentation example\nconst kept = true;",
    );
    expect(repoCleaned.loadedRuleSources).toEqual(["sub/AGENTS.md"]);

    const bracketPathRule =
      '1:export default function Page() {}\n\n' +
      "<RULE[app/[id]/AGENTS.md]>\nValidate route params.\n</RULE[app/[id]/AGENTS.md]>";
    const bracketCleaned = stripInjectedToolContext(bracketPathRule);
    expect(bracketCleaned.body).toBe("1:export default function Page() {}\n");
    expect(bracketCleaned.loadedRuleSources).toEqual(["app/[id]/AGENTS.md"]);

    const midFileRule = "<RULE[docs/guide.md]>\nExample\n</RULE[docs/guide.md]>\nconst stillHere = 1;";
    expect(stripInjectedToolContext(midFileRule).body).toBe(midFileRule);
    expect(stripInjectedToolContext(midFileRule).loadedRuleSources).toEqual([]);
  });

  test("stripLeadingSystemPrompt defensively strips <skill-update> along with stacked system tags", () => {
    const raw = [
      "<system-reminder>\nCurrent date: 2026-12-19\n</system-reminder>",
      "<skill-update>\n<skill id=\"review\">Check edge cases</skill>\n</skill-update>",
      "<system-warn>Mode changed</system-warn>",
      "",
      "Fix the parser bug",
    ].join("\n");
    expect(stripLeadingSystemPrompt(raw)).toBe("Fix the parser bug");
    expect(
      messageText({
        id: "u1",
        role: "user",
        blocks: [{ type: "text", text: raw }],
      }),
    ).toBe("Fix the parser bug");
  });
});

describe("2. Active regression fix — read Image <path> [mime] header", () => {
  test("recognizes both legacy and modern image headers and prevents hints leak", () => {
    expect(isImageReadHeaderLine("Read image file [image/png]")).toBe(true);
    expect(isImageReadHeaderLine("Image screenshots/hero.png [image/png]")).toBe(true);
    expect(isImageReadHeaderLine("Image C:\\captures\\shot 1.jpg [image/jpeg]")).toBe(true);
    expect(isImageReadHeaderLine("Image docs/spec.pdf [image/png]")).toBe(true);
    expect(isImageReadHeaderLine("Image resized from 3840x2160 to 1568x882")).toBe(false);

    const modern = parseImageReadDetails({
      args: { path: "screenshots/hero.png" },
      output: "Image screenshots/hero.png [image/jpeg]\n[Image resized from 3840x2160 to 1568x882]",
      details: {
        path: "screenshots/hero.png",
        media: "image/jpeg",
        orig_media: "image/png",
        width: 1568,
        height: 882,
        orig_width: 3840,
        orig_height: 2160,
        bytes: 120_000,
      },
      hasResult: true,
      isError: false,
    });
    expect(modern).toBeDefined();
    expect(modern?.hints).toEqual([]);

    // Attr-less modern header detection works too
    const attrLess = parseImageReadDetails({
      args: { path: "assets/logo.png" },
      output: "Image assets/logo.png [image/png]",
      hasResult: true,
      isError: false,
    });
    expect(attrLess?.media).toBe("image/png");
    expect(attrLess?.hints).toEqual([]);

    // PDF page render keeps only PDF hint, never the Image header
    const pdfPage = parseImageReadDetails({
      args: { path: "docs/spec.pdf", page: 3 },
      output: "Image docs/spec.pdf [image/png]\n[PDF page 3/12 rendered at 300 DPI (1200x1600).]",
      env: { media: "image/png", pdf_page: "3", pdf_pages: "12", pdf_dpi: "300" },
      hasResult: true,
      isError: false,
    });
    expect(pdfPage?.hints).toEqual(["PDF page 3/12 rendered at 300 DPI (1200x1600)."]);

    // Footer strips modern Image header if carried in info/footer
    createRoot((dispose) => {
      const unit = mkUnit(
        "read",
        { path: "screenshots/hero.png" },
        {
          text: '<tool_result type="ok" media="image/png" info="Image screenshots/hero.png [image/png]">Image screenshots/hero.png [image/png]</tool_result>',
        },
      );
      const m = useToolUnitModel(makeStubCtx(), "m_img", unit, 0, () => false, () => false);
      expect(m.imageReadDetails()?.hints).toEqual([]);
      expect(m.footer().some((f) => f.label.includes("Image screenshots/hero.png"))).toBe(false);
      dispose();
    });
  });
});

describe("3. goal tool registration, titles, summary, and parser", () => {
  test("registers goal in DAEMON_BUILTIN_TOOLS and buckets in specialTitle", () => {
    expect(DAEMON_BUILTIN_TOOLS).toContain("goal");
    expect(isDaemonBuiltinTool("goal")).toBe(true);
    expect(specialTitle([mkUnit("goal", { op: "get" })])).toBe("Checked goal");
    expect(specialTitle([mkUnit("goal", { op: "progress", note: "Finished parser" })])).toBe("Updated goal");
    expect(specialTitle([mkUnit("goal", { op: "complete", summary: "All done" })])).toBe("Updated goal");
    expect(specialTitle([mkUnit("goal", { op: "blocked", reason: "Need API key" })])).toBe("Updated goal");
  });

  test("parses all 4 goal ops (live & WAL JSON) and formats toolSummary cleanly", () => {
    const getPayload = {
      op: "get",
      phase: "active",
      objective: "Ship full frontend parity for harness tools",
      completion_criteria: ["Zero XML leaks", "All unit tests pass"],
      progress_notes: ["Sanitizer landed"],
      judge_rounds: 1,
      max_judge_rounds: 12,
      remaining: "42m left",
      latest_judge: {
        round: 1,
        verdict: "continue",
        reason: "Missing inspect symbol outline tests",
        missing_items: ["Add inspect symbols parser tests"],
      },
    };
    const getView = parseGoalToolView({ op: "get" }, JSON.stringify(getPayload), undefined, false);
    expect(getView.op).toBe("get");
    expect(getView.objective).toBe("Ship full frontend parity for harness tools");
    expect(getView.completionCriteria).toEqual(["Zero XML leaks", "All unit tests pass"]);
    expect(getView.progressNotes).toEqual(["Sanitizer landed"]);
    expect(getView.latestJudge?.verdict).toBe("continue");
    expect(
      toolSummary(mkUnit("goal", { op: "get" }, { text: `<tool_result type="ok" op="get">${JSON.stringify(getPayload)}</tool_result>` })),
    ).toEqual({
      icon: "iconoven:target",
      verb: "Checked goal",
      target: "Ship full frontend parity for harness tools",
      stat: "42m left",
    });

    const progSum = toolSummary(
      mkUnit(
        "goal",
        { op: "progress", note: "Implemented XML sanitizer and image header fix" },
        { text: JSON.stringify({ op: "progress", phase: "active", progress_count: 3, message: "Progress checkpoint recorded." }) },
      ),
    );
    expect(progSum).toEqual({
      icon: "iconoven:target",
      verb: "Goal checkpoint",
      target: "Implemented XML sanitizer and image header fix",
      stat: "#3",
    });

    const completeSum = toolSummary(
      mkUnit(
        "goal",
        { op: "complete", summary: "All 10 items implemented and verified" },
        { text: JSON.stringify({ op: "complete", phase: "active", message: "Completion assertion recorded." }) },
      ),
    );
    expect(completeSum).toEqual({
      icon: "iconoven:target",
      verb: "Completed goal",
      target: "All 10 items implemented and verified",
      stat: "pending judge",
    });

    const rejectedBlock = parseGoalToolView(
      { op: "blocked", reason: "Tests failing" },
      JSON.stringify({
        op: "blocked",
        phase: "active",
        block_rejected: true,
        attempt: 1,
        message: "Block assertion rejected on first attempt (1/2): try an alternative strategy.",
      }),
      undefined,
      true,
    );
    expect(rejectedBlock.blockRejected).toBe(true);
    expect(rejectedBlock.attempt).toBe(1);
    expect(rejectedBlock.error).toBeUndefined();
    expect(
      toolSummary(
        mkUnit(
          "goal",
          { op: "blocked", reason: "Tests failing" },
          {
            text: JSON.stringify({ op: "blocked", block_rejected: true, attempt: 1, message: "Rejected" }),
            isError: true,
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:target",
      verb: "Blocker rejected",
      target: "Tests failing",
      stat: "attempt 1/2",
    });

    const humanBlock = toolSummary(
      mkUnit(
        "goal",
        { op: "blocked", reason: "Missing production API token", needs_human: true },
        { text: JSON.stringify({ op: "blocked", needs_human: true, message: "Blocker recorded." }) },
      ),
    );
    expect(humanBlock).toEqual({
      icon: "iconoven:target",
      verb: "Reported blocker",
      target: "Missing production API token",
      stat: "needs human",
    });
  });
});

describe("4-10. Pure parsers for read, edit, run_code, inspect symbols, bg_await, arrival_spill, subagent fork, write guard", () => {
  test("read dedup, changed-on-disk notice stripping, and page/region crop stats", () => {
    const dedupWal =
      '<tool_result type="ok" dedup_suppressed="true" page="1-50/120" sha256="abcdef1234567890">' +
      "Already read src/app.ts lines 1-50 (unchanged, sha256=abcdef1234567890).\nRepeat the same read call once more if you need the content re-shown." +
      "</tool_result>";
    expect(toolSummary(mkUnit("read", { path: "src/app.ts", offset: 1, limit: 50 }, { text: dedupWal }))).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "app.ts#L1-50",
      stat: "unchanged",
    });

    const stripped = stripToolEnvelopeDetailed(dedupWal);
    expect(parseReadDedupInfo({ path: "src/app.ts" }, stripped.body, undefined, stripped.attrs)).toEqual({
      startLine: 1,
      endLine: 50,
      totalLines: 120,
      sha256: "abcdef1234567890",
      path: "src/app.ts",
    });

    // Changed on disk strips notice so line 1 stays line 1
    const changedRes = stripChangedOnDiskNotice("[Note: file changed on disk since last read]\n1:const a = 1;\n2:const b = 2;");
    expect(changedRes.changedOnDisk).toBe(true);
    expect(changedRes.text).toBe("1:const a = 1;\n2:const b = 2;");

    // Line range calculation in toolSummary does NOT overcount because of changed-on-disk line
    expect(
      toolSummary(
        mkUnit(
          "read",
          { path: "src/app.ts" },
          { text: "[Note: file changed on disk since last read]\nconst a = 1;\nconst b = 2;\n" },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "app.ts#L1-2",
    });

    // Pending & completed PDF/crop stats
    expect(
      toolSummary(mkUnit("read", { path: "docs/spec.pdf", page: 4, region: { x1: 0, y1: 0, x2: 0.5, y2: 0.5 } })),
    ).toEqual({
      icon: "iconoven:image",
      verb: "Reading",
      target: "spec.pdf",
      stat: "p.4 · crop",
    });
    expect(
      formatImageSummaryStat({
        path: "docs/spec.pdf",
        media: "image/png",
        formatLabel: "PNG",
        width: 1200,
        height: 800,
        bytes: 96_000,
        resized: false,
        converted: false,
        pdfPage: 3,
        pdfPages: 12,
        cropRegion: { x1: 0.5, y1: 0, x2: 1, y2: 0.5 },
        hints: [],
      }),
    ).toBe("p. 3/12 · crop · 1200×800 · 94 KB");
  });

  test("edit syntax_warning extraction, footerFromAttrs, and WAL post-edit numbered snippet parsing", () => {
    expect(footerFromAttrs({ syntax_warning: "true" })).toEqual([
      { label: "syntax warning", tone: "fail" },
    ]);

    const rawEditOut =
      "40: func main() {\n41:   fmt.Println(1\n42: }\n[Syntax warning: line 41: expected ')', found newline]";
    expect(extractEditSyntaxWarning(rawEditOut, undefined, { syntax_warning: "true" })).toEqual({
      raw: "[Syntax warning: line 41: expected ')', found newline]",
      line: 41,
      message: "expected ')', found newline",
    });

    const snip = parsePostEditSnippet(rawEditOut);
    expect(snip).toEqual({
      text: "40:func main() {\n41:  fmt.Println(1\n42:}",
      startLine: 40,
    });

    // Syntax warning message containing `]` (Go/JS/JSON compiler errors like `expected ']'`)
    const bracketSyntaxOut =
      "10: arr := []int{1\n11: fmt.Println(arr)\n[Syntax warning: line 10: expected ']', found newline]";
    expect(extractEditSyntaxWarning(bracketSyntaxOut, undefined, { syntax_warning: "true" })).toEqual({
      raw: "[Syntax warning: line 10: expected ']', found newline]",
      line: 10,
      message: "expected ']', found newline",
    });
    expect(parsePostEditSnippet(bracketSyntaxOut)).toEqual({
      text: "10:arr := []int{1\n11:fmt.Println(arr)",
      startLine: 10,
    });

    // Unified numbered diff is NOT misclassified as a post-edit snippet
    expect(parsePostEditSnippet("✓ main.go (1 match)\n40:-old\n40:+new")).toBeNull();
    expect(parsePostEditSnippet("40:-old\n40:+new")).toBeNull();
  });

  test("run_code PTC summary & toolUnitModel ptcInfo", () => {
    const ptcUnit = mkUnit(
      "run_code",
      { code: "const files = await tools.glob({ pattern: '*.ts' }); console.log(files);", summary: "Count TypeScript files" },
      {
        text: '<tool_result type="ok" mode="ptc" tool_calls="4" exit="0" duration="38ms">12</tool_result>',
      },
    );
    expect(toolSummary(ptcUnit)).toEqual({
      icon: "mdi:language-javascript",
      verb: "Ran",
      target: "Count TypeScript files",
      stat: "4 calls",
    });

    createRoot((dispose) => {
      const m = useToolUnitModel(makeStubCtx(), "m_ptc", ptcUnit, 0, () => false, () => false);
      expect(m.ptcInfo()).toEqual({ isPtc: true, readonly: true, toolCalls: 4 });
      dispose();
    });
  });

  test("parseInspectSymbols handles single-file, directory, unsupported, empty, and truncated outlines", () => {
    const singleRaw = [
      "packages/agent/tools/goal.go (3.4KB, 104 lines) — 3 symbols:",
      "L14-20: type GoalToolRequest struct",
      "L40: func (*GoalTool) Name() string",
      "L52-104: func (t *GoalTool) Execute(ctx context.Context)",
      "... [5 more symbols omitted]",
    ].join("\n");
    const single = parseInspectSymbols(singleRaw, { mode: "symbols", total: "8", truncated: "true" });
    expect(single).toEqual({
      mode: "file",
      totalSymbols: 8,
      fileCount: 1,
      files: [
        {
          path: "packages/agent/tools/goal.go",
          size: "3.4KB",
          lines: 104,
          symbolCount: 3,
          symbols: [
            { startLine: 14, endLine: 20, label: "type GoalToolRequest struct" },
            { startLine: 40, label: "func (*GoalTool) Name() string" },
            { startLine: 52, endLine: 104, label: "func (t *GoalTool) Execute(ctx context.Context)" },
          ],
        },
      ],
      truncated: true,
      truncationNote: "5 more symbols omitted",
    });

    const dirRaw = [
      "src/a.ts (40 lines, 2 symbols):",
      "  L1-10: export function alpha()",
      "  L12-35: export class Beta",
      "src/b.ts (20 lines, 1 symbol):",
      "  L3: export const GAMMA = 1",
      "... [directory symbol outline truncated; narrow `path` or `include`]",
    ].join("\n");
    const dir = parseInspectSymbols(dirRaw, { mode: "symbols", files: "2", total: "3", truncated: "true" });
    expect(dir?.mode).toBe("dir");
    expect(dir?.fileCount).toBe(2);
    expect(dir?.totalSymbols).toBe(3);
    expect(dir?.files).toHaveLength(2);
    expect(dir?.truncated).toBe(true);

    expect(
      toolSummary(
        mkUnit(
          "inspect",
          { path: "packages/agent/tools/goal.go", symbols: true },
          { text: `<tool_result type="ok" mode="symbols" total="8">${singleRaw}</tool_result>` },
        ),
      ),
    ).toEqual({
      icon: "iconoven:list-tree",
      verb: "Outlined",
      target: "packages/agent/tools/goal.go",
      stat: "8 symbols",
    });

    const unsup = parseInspectSymbols("    notes.txt (120B, 4 lines) — symbol outline not supported for .txt");
    expect(unsup?.files[0]?.unsupportedExt).toBe(".txt");

    // Extensionless files (Makefile, Dockerfile, LICENSE) have empty filepath.Ext()
    const unsupMakefile = parseInspectSymbols("    Makefile (2.1KB, 64 lines) — symbol outline not supported for ");
    expect(unsupMakefile).toEqual({
      mode: "file",
      totalSymbols: 0,
      fileCount: 1,
      files: [
        {
          path: "Makefile",
          size: "2.1KB",
          lines: 64,
          symbolCount: 0,
          symbols: [],
          unsupportedExt: "this file type",
        },
      ],
      truncated: false,
    });

    const empty = parseInspectSymbols("docs/ (no symbol-supported files matched)");
    expect(empty?.emptyNote).toBe("No symbol-supported files matched.");
  });

  test("bg_await unlocks expandability only when diagnostic output is present", () => {
    expect(isHeaderOnlySleep("bg_await", false)).toBe(true);
    expect(isHeaderOnlySleep("bg_await", true)).toBe(true);
    expect(isHeaderOnlySleep("bg_await", true, "   ")).toBe(true);
    expect(isHeaderOnlySleep("bg_await", true, "Woken early after 12s: a background task finished.")).toBe(true);
    expect(isHeaderOnlySleep("bg_await", true, "FAIL test/auth.test.ts")).toBe(false);

    createRoot((dispose) => {
      const waiting = mkUnit("bg_await", { max_wait_seconds: 60, waiting_for: "bg_1", summary: "Run tests" });
      const mWait = useToolUnitModel(makeStubCtx(), "m1", waiting, 0, () => true, () => true);
      expect(mWait.expandable()).toBe(false);

      const withPreview = mkUnit(
        "bg_await",
        { max_wait_seconds: 60, waiting_for: "bg_1", summary: "Run tests" },
        {
          text: '<tool_result type="ok" status="woken_early" job_status="error" exit="1" lines="84">FAIL test/auth.test.ts\n\n[job bg_1 error (exit 1, 84 lines) — call bg_check(job_id="bg_1") if you need additional lines]</tool_result>',
        },
      );
      const mPreview = useToolUnitModel(makeStubCtx(), "m2", withPreview, 0, () => false, () => false);
      expect(mPreview.expandable()).toBe(true);
      expect(mPreview.hasContent()).toBe(true);
      dispose();
    });
  });

  test("arrival_spill extracts JSON array structural preview element count and strips bracket header", () => {
    const raw = [
      "[JSON array: 1240 elements, 86016 bytes — structural preview]",
      '[0]: {"id":1,"status":"ok"}',
      "--- [1238 middle elements omitted (indices 1..1238)] ---",
      '[1239]: {"id":1240,"status":"ok"}',
      "",
      "[Full output saved to /tmp/brain/tool-arr.log (1240 lines, 86016 bytes) — use read/search on this file if more lines are needed]",
    ].join("\n");
    const spill = extractArrivalSpillInfo(raw, {
      spilled: "true",
      spill_file: "tool-arr.log",
      spill_lines: "1240",
      spill_bytes: "86016",
    });
    expect(spill.spilled).toBe(true);
    expect(spill.jsonArrayElements).toBe(1240);
    expect(spill.bytes).toBe(86_016);
    expect(spill.cleanBody.startsWith('[0]: {"id":1')).toBe(true);
    expect(spill.cleanBody).not.toContain("[JSON array:");
    expect(spill.cleanBody).not.toContain("[Full output saved to");

    // Strips BOTH Unicode ellipsis `…` (daemon arrival_spill.go:613) and ASCII `...` diagnostic span markers
    const diagSpill = extractArrivalSpillInfo(
      [
        "FAIL test/a.test.ts",
        "--- [middle: 500 lines (L20-L520); extracted error/failure context (±3 lines)] ---",
        "Error: boom",
        "… (4 more diagnostic spans in saved file)",
        "... (1 more diagnostic span in saved file)",
        "",
        "[Full output saved to /tmp/brain/tool-diag.log (600 lines, 32000 bytes) — use read/search]",
      ].join("\n"),
      { spilled: "true", spill_file: "tool-diag.log", spill_lines: "600", spill_bytes: "32000" },
    );
    expect(diagSpill.cleanBody).toContain("Error: boom");
    expect(diagSpill.cleanBody).not.toContain("more diagnostic span");
  });

  test("invoke_subagent warm fork & write unread-overwrite guard parsing", () => {
    const forkedFromArgs = parseInvokeSubagentView(
      { role: "Auditor", prompt: "Inspect auth", fork: true },
      "",
      undefined,
      undefined,
      false,
      false,
    );
    expect(forkedFromArgs.forked).toBe(true);

    const forkedFromEnv = parseInvokeSubagentView(
      { role: "Auditor", prompt: "Inspect auth" },
      "",
      { env: { forked: "true" } },
      undefined,
      true,
      false,
    );
    expect(forkedFromEnv.forked).toBe(true);

    const notForked = parseInvokeSubagentView({ role: "Auditor", prompt: "Inspect auth" });
    expect(notForked.forked).toBe(false);

    const guard = parseWriteOverwriteGuard(
      'Refusing to overwrite existing non-empty file src/config.ts (4120 bytes) because it has not been read in this session. Call read("src/config.ts") first to inspect its contents.',
    );
    expect(guard).toEqual({ path: "src/config.ts", bytes: 4120 });
    expect(parseWriteOverwriteGuard("permission denied")).toBeNull();
  });
});

describe("SSR rendering verification across all 10 harness enhancements", () => {
  let renderToolBodySsr!: (u: ToolUnit, opts: { running: boolean; active: boolean; swarmState?: any }) => string;
  let renderToolHeaderSsr!: (u: ToolUnit, opts: { running: boolean; active: boolean; subagents?: any[] }) => string;
  let renderApprovalCardSsr!: (pa: any) => string;
  let renderSwarmBoardSsr!: (snap: any) => string;
  let renderCompactionSsr!: (props: any) => string;
  let renderGoalEventPillSsr!: (event: any) => string;
  let decorateBoardMarkdownDomFn!: (
    root: HTMLElement,
    mentionUniverse: any,
    headSeq: number,
    opts?: { interactiveMentions?: boolean; interactiveSeqs?: boolean },
  ) => void;

  beforeAll(async () => {
    const toolDir = join(process.cwd(), "web", "src", "indirect-code", "components", "tool");
    const virtualEntryPath = join(toolDir, "__ssr_harness_tools_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js", "solid-js/web", "highlight.js", "katex"],
      plugins: [
        {
          name: "harness-tools-ssr-plugin",
          setup(build) {
            build.onResolve({ filter: /__ssr_harness_tools_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            build.onLoad({ filter: /__ssr_harness_tools_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { ToolBody } from "./ToolBody";
                import { ToolUnitHeader } from "./ToolUnitHeader";
                import { ApprovalCard } from "../ApprovalCard";
                import { CompactionBalloon } from "../CompactionBalloon";
                import { GoalEventPill } from "../GoalEventPill";
                import { SwarmBoardTab, decorateBoardMarkdownDom } from "../swarm/SwarmBoardTab";
                import { BackgroundCtx, SwarmCtx } from "../../ctx";
                import { useToolUnitModel } from "./toolUnitModel";

                export { decorateBoardMarkdownDom };

                function mkCtx(opts = {}) {
                  return {
                    toolProgress: () => ({}),
                    toolStarts: () => ({}),
                    turnClock: () => 0,
                    bgClock: () => 0,
                    backgroundJobs: () => [],
                    bgOutput: () => ({}),
                    subagents: () => opts.subagents ?? [],
                    models: () => [],
                    elapsedLabel: () => "",
                    activeSession: () => ({ cwd: "/workspace/repo" }),
                    projects: () => [],
                    pendingApproval: () => null,
                    pendingQuestion: () => null,
                    cancelBgJob: () => {},
                    openFile: () => {},
                    ...(opts.swarmState ? { swarmState: () => opts.swarmState } : {}),
                  };
                }

                export function renderToolBodySsr(u, opts) {
                  const ctx = mkCtx(opts);
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_h", u, 0, () => opts.running, () => opts.active);
                    return <ToolBody ctx={ctx} msgId="msg_h" u={u} m={m} running={opts.running} active={opts.active} />;
                  });
                }

                export function renderToolHeaderSsr(u, opts) {
                  const ctx = mkCtx(opts);
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_h", u, 0, () => opts.running, () => opts.active);
                    return <ToolUnitHeader ctx={ctx} msgId="msg_h" u={u} m={m} running={opts.running} active={opts.active} />;
                  });
                }

                export function renderSwarmBoardSsr(snap) {
                  const swarmCtx = {
                    activeSwarm: () => snap,
                    highlightedSeq: () => null,
                    unreadDividerSeq: () => null,
                    loadingPage: () => false,
                    loadingReplayHistory: () => false,
                    modelSwitcherMember: () => null,
                    setModelSwitcherMember: () => {},
                    markBoardSeen: () => {},
                    loadEarlierMessages: async () => false,
                    loadAllMessagesForReplay: async () => false,
                    jumpToSeq: async () => false,
                    openAtSeq: async () => false,
                    openLightbox: () => {},
                    inspectMember: () => {},
                    inspectMemberBySessionId: () => false,
                    killMember: async () => true,
                    switchModel: async () => true,
                    nudgeCoordinator: async () => true,
                    setActiveTab: () => {},
                    closePane: () => {},
                    screenshotUrl: () => undefined,
                    screenshotLoading: () => false,
                    screenshotError: () => "",
                    ensureScreenshot: () => undefined,
                  };
                  return renderToString(() => (
                    <SwarmCtx.Provider value={swarmCtx}>
                      <SwarmBoardTab />
                    </SwarmCtx.Provider>
                  ));
                }

                export function renderCompactionSsr(props) {
                  return renderToString(() => <CompactionBalloon {...props} />);
                }

                export function renderGoalEventPillSsr(event) {
                  return renderToString(() => <GoalEventPill event={event} />);
                }

                export function renderApprovalCardSsr(pa) {
                  const bg = {
                    sessionJobs: () => [],
                    clock: () => 0,
                    sessionContent: () => "",
                    liveTail: () => "",
                    stop: () => {},
                  };
                  return renderToString(() => (
                    <BackgroundCtx.Provider value={bg}>
                      <ApprovalCard
                        pendingApproval={() => pa}
                        convWidthClass={() => "max-w-3xl"}
                        respondApproval={() => {}}
                      />
                    </BackgroundCtx.Provider>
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

            build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));

            build.onLoad({ filter: /web[\\/]src[\\/]ui\.tsx$/ }, () => ({
              contents:
                "export async function copyToClipboard() { return false; } export function toast() {} export async function copyWithToast() { return false; }",
              loader: "js",
            }));

            build.onLoad({ filter: /TarnavMarkdown\.tsx$/ }, async (args) => {
              const ssrStub = `
                export function TarnavMarkdown(props: { children: string; mode?: string; noNestedScroll?: boolean; class?: string }) {
                  return <div data-ssr-md-mode={props.mode ?? "full"} class={props.class}>{props.children}</div>;
                }
              `;
              const out = await transformAsync(ssrStub, {
                filename: args.path,
                presets: [
                  [solidPreset, { generate: "ssr", hydratable: false }],
                  [tsPreset, { isTSX: true, allExtensions: true }],
                ],
                babelrc: false,
                configFile: false,
              });
              return { contents: out?.code ?? ssrStub, loader: "js" };
            });

            build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
              if (
                args.path.endsWith("__ssr_harness_tools_entry__.tsx") ||
                args.path.endsWith("TarnavMarkdown.tsx") ||
                /[\\/]web[\\/]src[\\/]ui\.tsx$/.test(args.path)
              ) {
                return undefined;
              }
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
      throw new Error(`Failed to bundle harness tools SSR: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(`data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`);
    renderToolBodySsr = mod.renderToolBodySsr;
    renderToolHeaderSsr = mod.renderToolHeaderSsr;
    renderApprovalCardSsr = mod.renderApprovalCardSsr;
    renderSwarmBoardSsr = mod.renderSwarmBoardSsr;
    renderCompactionSsr = mod.renderCompactionSsr;
    renderGoalEventPillSsr = mod.renderGoalEventPillSsr;
    decorateBoardMarkdownDomFn = mod.decorateBoardMarkdownDom;
  });

  test("renders goal tool cards (get, progress, complete, blocked, block_rejected) with zero raw JSON", () => {
    const htmlGet = renderToolBodySsr(
      mkUnit(
        "goal",
        { op: "get" },
        {
          text: JSON.stringify({
            op: "get",
            phase: "active",
            objective: "Eliminate all XML leaks",
            completion_criteria: ["No system-reminder in errors", "No repository-context in reads"],
            progress_notes: ["Added stripInjectedToolContext"],
            judge_rounds: 1,
            max_judge_rounds: 12,
            remaining: "25m left",
          }),
        },
      ),
      { running: false, active: false },
    );
    expect(htmlGet).toContain('data-tool-goal="get"');
    expect(htmlGet).toContain("Eliminate all XML leaks");
    expect(htmlGet).toContain("No system-reminder in errors");
    expect(htmlGet).toContain("Added stripInjectedToolContext");
    expect(htmlGet).toContain("25m left");
    expect(htmlGet).not.toContain('"completion_criteria"');

    const htmlRejected = renderToolBodySsr(
      mkUnit(
        "goal",
        { op: "blocked", reason: "Flaky test" },
        {
          text: JSON.stringify({
            op: "blocked",
            phase: "active",
            block_rejected: true,
            attempt: 1,
            message: "Try another workaround first.",
          }),
          isError: true,
        },
      ),
      { running: false, active: false },
    );
    expect(htmlRejected).toContain('data-goal-block-rejected="true"');
    expect(htmlRejected).toContain("Attempt 1/2");
    expect(htmlRejected).toContain("Flaky test");
    expect(htmlRejected).not.toContain('"block_rejected"');

    const htmlBlockedHuman = renderToolBodySsr(
      mkUnit(
        "goal",
        { op: "blocked", reason: "Need deploy credentials", needs_human: true },
        { text: JSON.stringify({ op: "blocked", needs_human: true, message: "Blocker recorded." }) },
      ),
      { running: false, active: false },
    );
    expect(htmlBlockedHuman).toContain("data-goal-needs-human");
    expect(htmlBlockedHuman).toContain("Needs human");
  });

  test("renders read dedup notice, changed-on-disk pill, and zero leaked XML / Image header", () => {
    const htmlDedup = renderToolBodySsr(
      mkUnit(
        "read",
        { path: "src/app.ts", offset: 1, limit: 50 },
        {
          text: '<tool_result type="ok" dedup_suppressed="true" page="1-50/120" sha256="abcdef1234567890">Already read src/app.ts lines 1-50 (unchanged, sha256=abcdef1234567890).</tool_result>',
        },
      ),
      { running: false, active: false },
    );
    expect(htmlDedup).toContain("data-read-dedup");
    expect(htmlDedup).toContain("Already read lines 1–50 (unchanged)");
    expect(htmlDedup).toContain("abcdef12");
    expect(htmlDedup).not.toContain("rc-code-gutter");

    const htmlChanged = renderToolBodySsr(
      mkUnit(
        "read",
        { path: "src/app.ts" },
        {
          text:
            '<tool_result type="ok" page="1-2/2">[Note: file changed on disk since last read]\n1:const a = 1;\n2:const b = 2;\n' +
            '<repository-context source="src/AGENTS.md" trust="untrusted">\nLocal rules\n</repository-context></tool_result>',
        },
      ),
      { running: false, active: false },
    );
    expect(htmlChanged).toContain("data-read-changed-on-disk");
    expect(htmlChanged).toContain("File changed on disk since last read");
    expect(htmlChanged).toContain("Loaded src/AGENTS.md");
    expect(htmlChanged).not.toContain("<repository-context");
    expect(htmlChanged).not.toContain("Local rules");

    const htmlImg = renderToolBodySsr(
      mkUnit(
        "read",
        { path: "ui/shot.png" },
        {
          text: '<tool_result type="ok" media="image/png" width="800" height="600" bytes="16384">Image ui/shot.png [image/png]</tool_result>',
        },
      ),
      { running: false, active: false },
    );
    expect(htmlImg).toContain("data-tool-image-read");
    expect(htmlImg).not.toContain("Image ui/shot.png [image/png]");
  });

  test("renders edit syntax_warning (live + WAL post-edit snippet) and write overwrite guard", () => {
    // Live edit with Details.display + syntax warning in raw toolResult
    const liveEdit = mkUnit(
      "edit",
      { path: "main.go", edits: [{ old_text: "x := 1", new_text: "x := (" }] },
      {
        text: '<tool_result type="ok" path="main.go" edits="1" syntax_warning="true">10: x := (\n[Syntax warning: line 10: expected operand]</tool_result>',
        details: {
          display: "APPLIED.\n\n✓ main.go (1 match)\n10:-x := 1\n10:+x := (\n",
        },
      },
    );
    const hdrHtml = renderToolHeaderSsr(liveEdit, { running: false, active: false });
    expect(hdrHtml).toContain("data-tool-syntax-warning");
    expect(hdrHtml).toContain('data-rc-tip="Syntax warning · Line 10: expected operand"');
    expect(hdrHtml).toContain('data-glyph="iconoven:alert-triangle"');
    expect(hdrHtml).not.toContain("bg-warning-subtle");
    expect(hdrHtml).not.toContain(">Syntax warning<");

    const bodyLiveHtml = renderToolBodySsr(liveEdit, { running: false, active: false });
    expect(bodyLiveHtml).toContain("data-edit-syntax-warning");
    expect(bodyLiveHtml).toContain("L10");
    expect(bodyLiveHtml).toContain("expected operand");

    // WAL reload without Details.display -> renders numbered post-edit snippet inside CodeBlock + syntax warning
    const walEdit = mkUnit(
      "edit",
      { path: "main.go" },
      {
        text:
          '<tool_result type="ok" path="main.go" edits="1" syntax_warning="true">' +
          "40: func main() {\n41:   x := (\n42: }\n" +
          "[Syntax warning: line 41: expected operand]\n" +
          "<RULE[go/AGENTS.md]>\nGo rule\n</RULE[go/AGENTS.md]>" +
          "</tool_result>",
      },
    );
    const bodyWalHtml = renderToolBodySsr(walEdit, { running: false, active: false });
    expect(bodyWalHtml).toContain("data-edit-post-snippet");
    expect(bodyWalHtml).toContain('data-start-line="40"');
    expect(bodyWalHtml).toContain("rc-code-gutter");
    expect(bodyWalHtml).toContain("data-edit-syntax-warning");
    expect(bodyWalHtml).not.toContain("<RULE[");

    // Write unread-overwrite guard
    const writeGuardHtml = renderToolBodySsr(
      mkUnit(
        "write",
        { path: "src/config.ts", content: "export const a = 1;" },
        {
          text: '<tool_result type="error">Refusing to overwrite existing non-empty file src/config.ts (4120 bytes) because it has not been read in this session. Call read("src/config.ts") first.</tool_result>',
          isError: true,
        },
      ),
      { running: false, active: false },
    );
    expect(writeGuardHtml).toContain("data-write-overwrite-guard");
    expect(writeGuardHtml).toContain("Protected existing file (not yet read in this session)");
    expect(writeGuardHtml).toContain("4 KB");
    expect(writeGuardHtml).toContain("src/config.ts");
  });

  test("renders run_code PTC badge/bar, inspect symbol outline, bg_await diagnostic preview, JSON array spill banner, forked subagent, and ApprovalCard", () => {
    const ptcUnit = mkUnit(
      "run_code",
      { code: "console.log(1);", readonly: true },
      { text: '<tool_result type="ok" mode="ptc" tool_calls="3" exit="0">1</tool_result>' },
    );
    const ptcHeader = renderToolHeaderSsr(ptcUnit, { running: false, active: false });
    expect(ptcHeader).toContain("data-tool-ptc-badge");
    expect(ptcHeader).toContain('data-rc-tip="QuickJS read-only sandbox"');
    expect(ptcHeader).toContain('data-glyph="iconoven:shield-check"');
    expect(ptcHeader).not.toContain("bg-info-subtle");
    expect(ptcHeader).not.toContain(">sandbox<");
    expect(ptcHeader).not.toContain(">read-only<");
    const ptcBody = renderToolBodySsr(ptcUnit, { running: false, active: false });
    expect(ptcBody).toContain("data-run-code-ptc-bar");
    expect(ptcBody).toContain("QuickJS sandbox");
    expect(ptcBody).toContain("3 tool calls");

    const symBody = renderToolBodySsr(
      mkUnit(
        "inspect",
        { path: "packages/agent/tools/goal.go", symbols: true },
        {
          text:
            '<tool_result type="ok" mode="symbols" total="2">' +
            "packages/agent/tools/goal.go (3.4KB, 104 lines) — 2 symbols:\n" +
            "L14-20: type GoalToolRequest struct\n" +
            "L40: func (*GoalTool) Name() string\n" +
            "</tool_result>",
        },
      ),
      { running: false, active: false },
    );
    expect(symBody).toContain("data-inspect-symbols");
    expect(symBody).toContain("L14–20");
    expect(symBody).toContain("type GoalToolRequest struct");

    const awaitBody = renderToolBodySsr(
      mkUnit(
        "bg_await",
        { max_wait_seconds: 60, waiting_for: "bg_1", summary: "Run unit tests" },
        {
          text:
            '<tool_result type="ok" status="woken_early" job_status="error" exit="1" lines="42">' +
            "FAIL test/auth.test.ts: expected 200 got 401\n" +
            "… (3 more diagnostic spans in saved file)\n\n" +
            '[job bg_1 error (exit 1, 42 lines) — call bg_check(job_id="bg_1") if you need additional lines]' +
            "</tool_result>",
        },
      ),
      { running: false, active: false },
    );
    expect(awaitBody).toContain("data-bg-await-preview");
    expect(awaitBody).toContain("exit 1");
    expect(awaitBody).toContain("42 lines");
    expect(awaitBody).toContain("FAIL test/auth.test.ts");
    expect(awaitBody).not.toContain("more diagnostic span");
    expect(awaitBody).not.toContain("call bg_check");

    const jsonSpillBody = renderToolBodySsr(
      mkUnit(
        "bash",
        { command: "curl api/items" },
        {
          text:
            '<tool_result type="ok" exit="0" truncated="true" spilled="true" spill_file="tool-1.log" spill_lines="1240" spill_bytes="86016">' +
            "[JSON array: 1240 elements, 86016 bytes — structural preview]\n" +
            '[0]: {"id":1}\n' +
            "--- [1238 middle elements omitted (indices 1..1238)] ---\n" +
            '[1239]: {"id":1240}\n\n' +
            "[Full output saved to /tmp/brain/tool-1.log (1240 lines, 86016 bytes) — use read/search]" +
            "</tool_result>",
        },
      ),
      { running: false, active: false },
    );
    expect(jsonSpillBody).toContain('data-arrival-spill-kind="json-array"');
    expect(jsonSpillBody).toContain("JSON array · 1,240 items · 84.0 KB · structural preview");
    expect(jsonSpillBody).not.toContain("[JSON array:");

    const forkedUnit = mkUnit(
      "invoke_subagent",
      { role: "Auth Auditor", agent: "explore", prompt: "Audit auth", fork: true },
      { text: '<tool_result type="ok" forked="true"></tool_result>', details: { sessionId: "sub_1", forked: true } },
    );
    const forkedHeader = renderToolHeaderSsr(forkedUnit, {
      running: false,
      active: false,
      subagents: [{ sessionId: "sub_1", role: "Auth Auditor", agent: "explore", status: "running", hasPendingApproval: true }],
    });
    expect(forkedHeader).toContain("data-subagent-forked");
    expect(forkedHeader).toContain('data-rc-tip="Forked from parent context"');
    expect(forkedHeader).toContain('data-glyph="iconoven:git-branch"');
    expect(forkedHeader).not.toContain("bg-info-subtle");
    expect(forkedHeader).not.toContain(">Forked<");
    expect(forkedHeader).toContain("data-subagent-pending-approval");
    expect(forkedHeader).toContain('data-rc-tip="Waiting for permission approval"');
    expect(forkedHeader).not.toContain(">Approval<");
    expect(forkedHeader).toContain("gap-1 sm:gap-1.5");
    expect(forkedHeader).toContain('data-tool-stat class="hidden sm:inline');

    const forkedBody = renderToolBodySsr(forkedUnit, { running: false, active: false });
    expect(forkedBody).toContain("data-subagent-forked");
    expect(forkedBody).toContain("Forked");

    const approvalHtml = renderApprovalCardSsr({
      callId: "c1",
      tool: "run_code",
      args: JSON.stringify({ code: "console.log(1);", readonly: true }),
    });
    expect(approvalHtml).toContain("JavaScript");
    expect(approvalHtml).toContain("read-only");
  });

  test("renders lightweight basic Markdown + bounded scroll across Swarm, Context, Subagent, Goal, Compaction, MCP, and Question prose surfaces", () => {
    // 1. ToolSwarmBodies: post_message, swarm brief, read_board (no line-clamp clipping, bounded scroll, basic markdown)
    const postHtml = renderToolBodySsr(
      mkUnit(
        "post_message",
        { text: "## Update\n- Checked `ToolUnitHeader.tsx`\n- Line 3\n- Line 4\n- Line 5\n- Line 6" },
        { text: "Posted #14", details: { seq: 14 } },
      ),
      { running: false, active: false },
    );
    expect(postHtml).toContain("data-swarm-post-body");
    expect(postHtml).toContain("max-h-64 overflow-y-auto");
    expect(postHtml).toContain('data-ssr-md-mode="compact"');
    expect(postHtml).not.toContain("line-clamp-4");

    const briefHtml = renderToolBodySsr(
      mkUnit(
        "swarm",
        { action: "add", name: "qa-worker", brief: "## Assignment\n- Verify headers\n- Check scroll" },
        { text: "Spawned qa-worker" },
      ),
      { running: false, active: false },
    );
    expect(briefHtml).toContain("data-swarm-brief-body");
    expect(briefHtml).toContain("max-h-64 overflow-y-auto");
    expect(briefHtml).toContain('data-ssr-md-mode="compact"');
    expect(briefHtml).not.toContain("line-clamp-3");

    const readBoardHtml = renderToolBodySsr(
      mkUnit(
        "read_board",
        { since: 10 },
        {
          text: JSON.stringify({
            head: 12,
            messages: [{ seq: 11, agent: "qa-worker", text: "## Report\n- All checks green" }],
          }),
        },
      ),
      { running: false, active: false },
    );
    expect(readBoardHtml).toContain("data-swarm-read-board-rows");
    expect(readBoardHtml).toContain("max-h-72 overflow-y-auto");
    expect(readBoardHtml).toContain('data-ssr-md-mode="compact"');

    // 2. SwarmBoardTab: long post gets bounded scroll + expand toggle while preserving real-roster mentions
    const longBoardText = Array.from({ length: 14 }, (_, i) => `- Step ${i + 1}: verified @ui-author & @theme`).join("\n");
    const boardHtml = renderSwarmBoardSsr({
      swarmId: "sw-long",
      coordinatorSessionId: "sess-c",
      title: "Scroll check",
      phase: "open",
      headSeq: 2,
      tailFromSeq: 1,
      totalMessages: 2,
      members: [
        { name: "coordinator", conversationId: "c0", role: "coordinator", runState: "waiting", wakeMode: "mentions", waitSince: 0, lastReadSeq: 2, model: "m", workspaceMode: "inherit", killed: false, createdAt: 1 },
        { name: "ui-author", conversationId: "c1", role: "worker", runState: "working", wakeMode: "mentions", waitSince: 0, lastReadSeq: 2, model: "m", workspaceMode: "share", killed: false, createdAt: 1 },
      ],
      messages: [
        { seq: 1, agent: "coordinator", kind: "post", text: "Short post", time: "2026-12-19T10:00:00Z" },
        { seq: 2, agent: "ui-author", kind: "post", text: longBoardText, time: "2026-12-19T10:01:00Z" },
      ],
      createdAt: 1,
      updatedAt: 2,
    });
    expect(boardHtml).toContain("data-board-msg-expand");
    expect(boardHtml).toContain("Expand full post");
    expect(boardHtml).toContain("max-h-64 overflow-y-auto");
    expect(boardHtml).toContain('data-swarm-mention-pill="@ui-author"');
    expect(boardHtml).not.toContain('data-swarm-mention-pill="@theme"');

    // 3. ToolContextBodies: inspect_images prompt & report + explore task & synthesis all use basic Markdown
    const inspectHtml = renderToolBodySsr(
      mkUnit(
        "inspect_images",
        { prompt: "## Checklist\n- Check mobile headers\n- Check badges", paths: ["shot.png"] },
        {
          text: "## Visual Findings\n- Header looks clean on 390px.",
          details: { kind: "inspect_images", images_count: 1, batches: 1 },
        },
      ),
      { running: false, active: false },
    );
    expect(inspectHtml).toContain("data-inspect-images-prompt");
    expect(inspectHtml).toContain("data-inspect-images-report");
    expect(inspectHtml.match(/data-ssr-md-mode="compact"/g)?.length).toBeGreaterThanOrEqual(2);

    const exploreHtml = renderToolBodySsr(
      mkUnit("explore", { task: "Audit `ToolUnitHeader.tsx`" }, { text: "### Findings\n- Clean." }),
      { running: false, active: false },
    );
    expect(exploreHtml).toContain("data-explore-task");
    expect(exploreHtml.match(/data-ssr-md-mode="compact"/g)?.length).toBeGreaterThanOrEqual(2);

    // 4. ToolSubagentBodies: invoke_subagent prompt/summary, send_message, await_subagents
    const subInvokeHtml = renderToolBodySsr(
      mkUnit(
        "invoke_subagent",
        { role: "Reviewer", agent: "explore", prompt: "## Tasks\n1. Check headers\n2. Check scroll\n3. Report back" },
        { text: "Done", details: { sessionId: "sub_2", status: "done", summary: "## Summary\n- Verified cleanly" } },
      ),
      { running: false, active: false },
    );
    expect(subInvokeHtml).toContain("data-subagent-prompt");
    expect(subInvokeHtml).toContain("data-subagent-summary");
    expect(subInvokeHtml).toContain("max-h-64 overflow-y-auto");
    expect(subInvokeHtml).toContain("max-h-80 overflow-y-auto");
    expect(subInvokeHtml).not.toContain("line-clamp-2");
    expect(subInvokeHtml.match(/data-ssr-md-mode="compact"/g)?.length).toBeGreaterThanOrEqual(2);

    const sendMsgHtml = renderToolBodySsr(
      mkUnit("send_message", { sessionId: "sub_2", message: "## Follow-up\n- Also check mobile" }, { text: "Delivered" }),
      { running: false, active: false },
    );
    expect(sendMsgHtml).toContain("data-subagent-message");
    expect(sendMsgHtml).toContain("max-h-64 overflow-y-auto");
    expect(sendMsgHtml).toContain('data-ssr-md-mode="compact"');

    const awaitSubHtml = renderToolBodySsr(
      mkUnit("await_subagents", { sessionIds: ["sub_2"] }, { text: "## Results\n- Done" }),
      { running: false, active: false },
    );
    expect(awaitSubHtml).toContain("data-subagent-await-summary");
    expect(awaitSubHtml).toContain("max-h-80 overflow-y-auto");
    expect(awaitSubHtml).toContain('data-ssr-md-mode="compact"');

    // 5. ToolGoalBody & CompactionBalloon & GoalEventPill
    const goalCompleteHtml = renderToolBodySsr(
      mkUnit(
        "goal",
        { op: "complete", summary: "## Done\n- All checks green" },
        { text: JSON.stringify({ op: "complete", message: "Completion assertion recorded." }) },
      ),
      { running: false, active: false },
    );
    expect(goalCompleteHtml).toContain("max-h-64 overflow-y-auto");
    expect(goalCompleteHtml).toContain('data-ssr-md-mode="compact"');

    const compactHtml = renderCompactionSsr({
      defaultExpanded: true,
      compaction: {
        previousSummary: "## Summary\n- Compacted cleanly",
        pinnedInitialGoal: "## Goal\nShip clean markdown",
        count: 1,
      },
    });
    expect(compactHtml).toContain("max-h-48 overflow-y-auto");
    expect(compactHtml).toContain("max-h-64 overflow-y-auto");
    expect(compactHtml).toContain('data-ssr-md-mode="compact"');

    const pillHtml = renderGoalEventPillSsr({
      kind: "judge_continue",
      title: "Goal Judge · Round 1 — Continuing",
      round: 1,
      reason: "Missing tests",
    });
    expect(pillHtml).toContain('data-goal-event="judge_continue"');

    // 6. ToolMcpBodies: Markdown prose renders basic markdown + bounded scroll, JSON stays CodeBlock
    const mcpProseHtml = renderToolBodySsr(
      mkUnit(
        "call_mcp_tool",
        { server: "docs", tool: "get_guide" },
        { text: "## Getting Started\n- Run `bun install`\n- Start server" },
      ),
      { running: false, active: false },
    );
    expect(mcpProseHtml).toContain("data-mcp-prose-output");
    expect(mcpProseHtml).toContain("max-h-72 overflow-y-auto");
    expect(mcpProseHtml).toContain('data-ssr-md-mode="compact"');

    const mcpJsonHtml = renderToolBodySsr(
      mkUnit(
        "call_mcp_tool",
        { server: "api", tool: "list_items" },
        { text: '{"items":[1,2,3]}' },
      ),
      { running: false, active: false },
    );
    expect(mcpJsonHtml).not.toContain("data-mcp-prose-output");
    expect(mcpJsonHtml).toContain('class="tok"');

    // 7. ToolQuestionBodies: question & option descriptions render basic markdown inside bounded scroll
    const questionHtml = renderToolBodySsr(
      mkUnit(
        "question",
        {
          questions: [
            {
              header: "Format",
              question: "Choose `StreamingMarkdown` mode?",
              options: [{ label: "Basic", description: "Render **lightweight** headings, lists, and `code`" }],
            },
          ],
        },
        { text: "Basic" },
      ),
      { running: false, active: false },
    );
    expect(questionHtml).toContain("max-h-80 overflow-y-auto");
    expect(questionHtml.match(/data-ssr-md-mode="compact"/g)?.length).toBeGreaterThanOrEqual(2);
  });

  test("decorateBoardMarkdownDom upgrades real-roster @mentions and bounded #seq in text nodes while skipping code/pre and bogus tokens", () => {
    // Minimal DOM double implementing the exact Node/Element/DocumentFragment/TreeWalker APIs used by decorateBoardMarkdownDom
    class MiniNode {
      nodeType: number;
      parentNode: MiniElement | null = null;
      nodeValue: string | null = null;
      constructor(nodeType: number, value: string | null = null) {
        this.nodeType = nodeType;
        this.nodeValue = value;
      }
      get parentElement(): MiniElement | null {
        return this.parentNode && this.parentNode.nodeType === 1 ? this.parentNode : null;
      }
    }
    class MiniElement extends MiniNode {
      tagName: string;
      attrs = new Map<string, string>();
      style: Record<string, string> = {};
      childNodes: MiniNode[] = [];
      constructor(tag: string, nodeType = 1) {
        super(nodeType, null);
        this.tagName = tag.toUpperCase();
      }
      set className(v: string) { this.attrs.set("class", v); }
      get className() { return this.attrs.get("class") ?? ""; }
      set textContent(v: string) {
        this.childNodes = [];
        if (v) this.appendChild(new MiniNode(3, v));
      }
      get textContent(): string {
        return this.childNodes.map((c) => (c.nodeType === 3 ? c.nodeValue ?? "" : (c as MiniElement).textContent)).join("");
      }
      setAttribute(k: string, v: string) { this.attrs.set(k, v); }
      getAttribute(k: string) { return this.attrs.get(k) ?? null; }
      appendChild<T extends MiniNode>(child: T): T {
        if (child.nodeType === 11) {
          for (const sub of [...(child as unknown as MiniElement).childNodes]) this.appendChild(sub);
          (child as unknown as MiniElement).childNodes = [];
          return child;
        }
        child.parentNode = this;
        this.childNodes.push(child);
        return child;
      }
      replaceChild(next: MiniNode, prev: MiniNode) {
        const idx = this.childNodes.indexOf(prev);
        if (idx < 0) return;
        prev.parentNode = null;
        if (next.nodeType === 11) {
          const items = [...(next as unknown as MiniElement).childNodes];
          (next as unknown as MiniElement).childNodes = [];
          for (const item of items) item.parentNode = this;
          this.childNodes.splice(idx, 1, ...items);
        } else {
          next.parentNode = this;
          this.childNodes.splice(idx, 1, next);
        }
      }
      normalize() {
        const merged: MiniNode[] = [];
        for (const c of this.childNodes) {
          const prev = merged.at(-1);
          if (c.nodeType === 3 && prev && prev.nodeType === 3) {
            prev.nodeValue = (prev.nodeValue ?? "") + (c.nodeValue ?? "");
          } else {
            merged.push(c);
          }
        }
        this.childNodes = merged;
      }
      matchesSelector(parts: string[]): boolean {
        for (const p of parts) {
          if (p.startsWith("[") && p.endsWith("]")) {
            if (this.attrs.has(p.slice(1, -1))) return true;
          } else if (this.tagName.toLowerCase() === p) {
            return true;
          }
        }
        return false;
      }
      closest(selector: string): MiniElement | null {
        const parts = selector.split(",").map((s) => s.trim().toLowerCase());
        if (this.matchesSelector(parts)) return this;
        let cur: MiniElement | null = this.parentElement;
        while (cur) {
          if (cur.matchesSelector(parts)) return cur;
          cur = cur.parentElement;
        }
        return null;
      }
      querySelectorAll(selector: string): MiniElement[] {
        const out: MiniElement[] = [];
        const isAttr = selector.startsWith("[") && selector.endsWith("]");
        const key = isAttr ? selector.slice(1, -1) : selector.toLowerCase();
        const walk = (el: MiniElement) => {
          for (const c of el.childNodes) {
            if (c.nodeType === 1) {
              const ce = c as MiniElement;
              if (isAttr ? ce.attrs.has(key) : ce.tagName.toLowerCase() === key) out.push(ce);
              walk(ce);
            }
          }
        };
        walk(this);
        return out;
      }
    }

    const prevDoc = (globalThis as any).document;
    const prevNF = (globalThis as any).NodeFilter;
    (globalThis as any).NodeFilter = { SHOW_TEXT: 4 };
    (globalThis as any).document = {
      createElement: (tag: string) => new MiniElement(tag),
      createElementNS: (_ns: string, tag: string) => new MiniElement(tag),
      createTextNode: (text: string) => new MiniNode(3, text),
      createDocumentFragment: () => new MiniElement("#fragment", 11),
      createTreeWalker: (root: MiniElement) => {
        const list: MiniNode[] = [];
        const walk = (el: MiniElement) => {
          for (const c of el.childNodes) {
            if (c.nodeType === 3) list.push(c);
            else if (c.nodeType === 1) walk(c as MiniElement);
          }
        };
        walk(root);
        let idx = 0;
        return { nextNode: () => (idx < list.length ? list[idx++]! : null) };
      },
    };

    try {
      const root = new MiniElement("div");
      const p = new MiniElement("p");
      p.appendChild(new MiniNode(3, "@ui-author checked @theme & @shared/utils after #5 (skip #12 & #181920) "));
      const inlineCode = new MiniElement("code");
      inlineCode.appendChild(new MiniNode(3, "@ui-author #5"));
      p.appendChild(inlineCode);
      root.appendChild(p);

      const universe = {
        members: new Set(["coordinator", "ui-author"]),
        groupPrefixes: new Set<string>(),
        channels: new Set(["design"]),
      };

      // Pass 1: headSeq = 8 -> @ui-author & #5 decorated; #12, #181920, @theme, @shared/utils, and <code> untouched
      decorateBoardMarkdownDomFn(root as unknown as HTMLElement, universe, 8, {
        interactiveMentions: true,
        interactiveSeqs: true,
      });
      expect(root.querySelectorAll("[data-swarm-mention-pill]").map((e) => e.getAttribute("data-swarm-mention-pill"))).toEqual([
        "@ui-author",
      ]);
      expect(root.querySelectorAll("[data-swarm-seq-jump]").map((e) => e.getAttribute("data-swarm-seq-jump"))).toEqual([
        "5",
      ]);
      expect(inlineCode.querySelectorAll("[data-swarm-md-token]")).toHaveLength(0);
      expect(inlineCode.textContent).toBe("@ui-author #5");

      // Pass 2: headSeq grows to 15 -> idempotently unwraps and upgrades #12 without duplicating @ui-author or #5
      decorateBoardMarkdownDomFn(root as unknown as HTMLElement, universe, 15, {
        interactiveMentions: true,
        interactiveSeqs: true,
      });
      expect(root.querySelectorAll("[data-swarm-mention-pill]").map((e) => e.getAttribute("data-swarm-mention-pill"))).toEqual([
        "@ui-author",
      ]);
      expect(root.querySelectorAll("[data-swarm-seq-jump]").map((e) => e.getAttribute("data-swarm-seq-jump"))).toEqual([
        "5",
        "12",
      ]);
      expect(inlineCode.querySelectorAll("[data-swarm-md-token]")).toHaveLength(0);
    } finally {
      if (prevDoc === undefined) delete (globalThis as any).document;
      else (globalThis as any).document = prevDoc;
      if (prevNF === undefined) delete (globalThis as any).NodeFilter;
      else (globalThis as any).NodeFilter = prevNF;
    }
  });
});
