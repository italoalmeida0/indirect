import { beforeAll, describe, expect, test } from "bun:test";
import { readdirSync, readFileSync } from "fs";
import { join } from "path";
import { readFile } from "fs/promises";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRoot } from "solid-js";
import type { ToolUnit } from "../web/src/indirect-code/types";
import { groupTitle, specialTitle, talkAggregateTitle } from "../web/src/indirect-code/utils/titles";
import {
  DAEMON_BUILTIN_TOOLS,
  extractTodoItems,
  isDaemonBuiltinTool,
  resolveWidgetId,
  toolCatOf,
} from "../web/src/indirect-code/utils/tools";
import { partitionToolSegs } from "../web/src/indirect-code/utils/toolSegs";
import { synthesizeEditSectionsFromArgs } from "../web/src/indirect-code/utils/toolEdits";
import { useToolUnitModel } from "../web/src/indirect-code/components/tool/toolUnitModel";
import { decapitalizeToolTarget, isHeaderOnlySleep, toolSummary } from "../web/src/indirect-code/transcript";

/** Strip `//` and `/* ... *\/` comments while keeping string/template literals intact. */
function stripJsComments(source: string): string {
  let out = "";
  let i = 0;
  const n = source.length;
  while (i < n) {
    const ch = source[i]!;
    const next = source[i + 1];
    if (ch === "/" && next === "/") {
      i += 2;
      while (i < n && source[i] !== "\n") i++;
      continue;
    }
    if (ch === "/" && next === "*") {
      i += 2;
      while (i < n && !(source[i] === "*" && source[i + 1] === "/")) i++;
      i += 2;
      continue;
    }
    if (ch === "'" || ch === '"' || ch === "`") {
      const quote = ch;
      out += ch;
      i++;
      while (i < n) {
        const c = source[i]!;
        out += c;
        i++;
        if (c === "\\" && i < n) {
          out += source[i]!;
          i++;
          continue;
        }
        if (c === quote) break;
      }
      continue;
    }
    out += ch;
    i++;
  }
  return out;
}

/** Extract balanced `{...}` expressions from `<Show when={...}>` tags (handles `=>` and nested braces). */
function extractShowWhenExpressions(cleanSrc: string): string[] {
  const results: string[] = [];
  const tagStartRe = /<Show\b[^>]*?\bwhen=\{/g;
  let m: RegExpExecArray | null;
  while ((m = tagStartRe.exec(cleanSrc)) !== null) {
    let idx = m.index + m[0].length;
    let depth = 1;
    let expr = "";
    while (idx < cleanSrc.length && depth > 0) {
      const ch = cleanSrc[idx]!;
      if (ch === "'" || ch === '"' || ch === "`") {
        const quote = ch;
        expr += ch;
        idx++;
        while (idx < cleanSrc.length) {
          const c = cleanSrc[idx]!;
          expr += c;
          idx++;
          if (c === "\\" && idx < cleanSrc.length) {
            expr += cleanSrc[idx]!;
            idx++;
            continue;
          }
          if (c === quote) break;
        }
        continue;
      }
      if (ch === "{") depth++;
      else if (ch === "}") {
        depth--;
        if (depth === 0) break;
      }
      expr += ch;
      idx++;
    }
    results.push(expr.trim());
  }
  return results;
}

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

describe("Go daemon builtin tool catalog parity", () => {
  test("every tool Name() in indirect-code-daemon/packages/agent/tools is registered in DAEMON_BUILTIN_TOOLS", () => {
    const toolsDir = join(process.cwd(), "indirect-code-daemon", "packages", "agent", "tools");
    const goFiles = readdirSync(toolsDir).filter((f) => f.endsWith(".go") && !f.endsWith("_test.go"));
    const discovered = new Set<string>();
    const nameMethodRe = /func\s*\([^)]+\)\s*Name\(\)\s*string\s*\{\s*return\s*"([^"]+)"\s*\}/g;

    for (const file of goFiles) {
      const src = readFileSync(join(toolsDir, file), "utf8");
      for (const m of src.matchAll(nameMethodRe)) {
        discovered.add(m[1]!);
      }
    }

    // Sanity check: ensure we actually parsed the Go tool implementations
    expect(discovered.size).toBeGreaterThanOrEqual(20);
    for (const goToolName of discovered) {
      expect(isDaemonBuiltinTool(goToolName)).toBe(true);
    }

    // Legacy tool aliases are purged and no longer recognized as builtins
    expect(isDaemonBuiltinTool("checkpoint")).toBe(true);
    for (const legacy of ["patch", "exec_script", "python", "bg_list", "bg_tail", "todowrite", "todoread", "summary"]) {
      expect(isDaemonBuiltinTool(legacy)).toBe(false);
    }
    expect(isDaemonBuiltinTool("mcp__github__search")).toBe(false);
    expect(isDaemonBuiltinTool("custom_unknown_tool")).toBe(false);
  });

  test("every daemon builtin tool is either header-only or explicitly handled in a mounted Tool*Bodies.tsx without state-gated top-level guards or null active fallbacks", () => {
    const toolCompDir = join(process.cwd(), "web", "src", "indirect-code", "components", "tool");
    const toolBodySrc = stripJsComments(readFileSync(join(toolCompDir, "ToolBody.tsx"), "utf8"));
    const bodyFiles = readdirSync(toolCompDir).filter((f) => /^Tool.+Bodies\.tsx$/.test(f));
    expect(bodyFiles.length).toBeGreaterThanOrEqual(5);

    // Sanity-check comment stripping + balanced-brace `<Show when={...}>` extraction
    const sample = stripJsComments(
      `// <Show when={props.m.name() === "ghost_comment"}>\n/* <Show when={toolName() === "block_comment"}> */\n<Show when={["a"].some((x) => x === "a") && props.m.name() === "real_tool"}>`,
    );
    const sampleExprs = extractShowWhenExpressions(sample);
    expect(sampleExprs).toEqual([`["a"].some((x) => x === "a") && props.m.name() === "real_tool"`]);

    const handledInBodies = new Set<string>();
    const toolMatchRe = /(?:props\.m\.name\(\)|toolName\(\))\s*===\s*"([a-z0-9_]+)"/g;
    // Top-level tool dispatch `<Show when={...}>` must not exclude running/pending/result states.
    const stateRestrictionRe = /\b(?:props\.m\.running\(\)|props\.running|props\.active|props\.u\.result)\b/;
    // Forbid `{props.active ? "..." : null}` blank fallbacks when a call stops without result.
    const activeNullFallbackRe = /props\.(?:active|running|m\.running\(\))\s*\?[^:{}]+:\s*null\b/;

    for (const file of bodyFiles) {
      const compName = file.replace(/\.tsx$/, "");
      expect(toolBodySrc).toContain(`<${compName}`);
      const cleanSrc = stripJsComments(readFileSync(join(toolCompDir, file), "utf8"));
      expect(activeNullFallbackRe.test(cleanSrc)).toBe(false);

      for (const cond of extractShowWhenExpressions(cleanSrc)) {
        const matchedTools = [...cond.matchAll(toolMatchRe)].map((m) => m[1]!);
        if (matchedTools.length > 0) {
          if (stateRestrictionRe.test(cond)) {
            throw new Error(
              `${file}: top-level tool <Show when={${cond}}> restricts lifecycle state; dispatch by tool name only and render all states inside`,
            );
          }
          for (const t of matchedTools) handledInBodies.add(t);
        }
      }
    }

    for (const builtinName of DAEMON_BUILTIN_TOOLS) {
      const covered = isHeaderOnlySleep(builtinName, true) || handledInBodies.has(builtinName);
      if (!covered) {
        throw new Error(
          `Daemon builtin "${builtinName}" is not header-only and has no <Show when={...}> handler in any Tool*Bodies.tsx`,
        );
      }
      expect(covered).toBe(true);
    }
  });
});

describe("specialTitle and groupTitle across all daemon builtins", () => {
  test("never emits generic 'call'/'calls' or '0 files' for any daemon builtin tool", () => {
    for (const name of DAEMON_BUILTIN_TOOLS) {
      const single = specialTitle([mkUnit(name)]);
      const double = specialTitle([mkUnit(name), mkUnit(name)]);

      expect(single).not.toMatch(/\bcalls?\b/i);
      expect(double).not.toMatch(/\bcalls?\b/i);
      expect(single).not.toMatch(/\b0 files?\b/i);
      expect(double).not.toMatch(/\b0 files?\b/i);
      expect(single).not.toBe("Tools");
      expect(double).not.toBe("Tools");
    }
  });

  test("formats explore combinations naturally without 0-file prefixes", () => {
    expect(specialTitle([mkUnit("glob")])).toBe("Explored 1 search");
    expect(specialTitle([mkUnit("search"), mkUnit("glob")])).toBe("Explored 2 searches");
    expect(specialTitle([mkUnit("inspect")])).toBe("Explored 1 directory");
    expect(specialTitle([mkUnit("inspect"), mkUnit("inspect")])).toBe("Explored 2 directories");
    expect(specialTitle([mkUnit("read"), mkUnit("read"), mkUnit("glob")])).toBe("Explored 2 files, 1 search");
    expect(specialTitle([mkUnit("read"), mkUnit("search"), mkUnit("inspect")])).toBe(
      "Explored 1 file, 1 search, 1 directory",
    );

    expect(groupTitle("explore", [mkUnit("inspect")])).toBe("Explored 1 directory");
    expect(groupTitle("explore", [mkUnit("glob"), mkUnit("inspect")])).toBe("Explored 1 search, 1 directory");
    expect(groupTitle("explore", [mkUnit("read"), mkUnit("read"), mkUnit("search"), mkUnit("inspect"), mkUnit("inspect")])).toBe(
      "Explored 2 files, 1 search, 2 directories",
    );
    expect(groupTitle("explore", [mkUnit("read"), mkUnit("read"), mkUnit("session_history")])).toBe(
      "Explored 2 files, 1 history lookup",
    );
    expect(groupTitle("explore", [mkUnit("session_history"), mkUnit("session_history")])).toBe(
      "Explored 2 history lookups",
    );
    expect(groupTitle("explore", [])).toBe("Explored workspace");
    expect(groupTitle("command", [mkUnit("bash")])).toBe("Ran 1 command");
    expect(groupTitle("command", [mkUnit("bash"), mkUnit("run_code")])).toBe("Ran 2 commands");
  });

  test("summarizes task plans, skills, background jobs, widgets, MCP, and custom tools", () => {
    expect(specialTitle([mkUnit("todo")])).toBe("Updated task plan");
    expect(specialTitle([mkUnit("todo"), mkUnit("todo")])).toBe("Updated task plan");

    expect(specialTitle([mkUnit("use_skill")])).toBe("Loaded 1 skill");
    expect(specialTitle([mkUnit("use_skill"), mkUnit("use_skill")])).toBe("Loaded 2 skills");

    expect(specialTitle([mkUnit("bg_check")])).toBe("Checked 1 job");
    expect(specialTitle([mkUnit("bg_check"), mkUnit("bg_check")])).toBe("Checked 2 jobs");
    expect(specialTitle([mkUnit("bg_cancel")])).toBe("Stopped 1 job");
    expect(specialTitle([mkUnit("bg_cancel"), mkUnit("bg_cancel")])).toBe("Stopped 2 jobs");

    expect(specialTitle([mkUnit("widget_set")])).toBe("Updated 1 widget");
    expect(specialTitle([mkUnit("widget_set"), mkUnit("widget_edit")])).toBe("Updated 2 widgets");
    expect(specialTitle([mkUnit("widget_lint")])).toBe("Linted 1 widget");
    expect(specialTitle([mkUnit("widget_lint"), mkUnit("widget_lint")])).toBe("Linted 2 widgets");
    expect(specialTitle([mkUnit("widget_read")])).toBe("Inspected 1 widget");
    expect(specialTitle([mkUnit("widget_read"), mkUnit("widget_list")])).toBe("Inspected 2 widgets");

    expect(specialTitle([mkUnit("checkpoint")])).toBe("Recorded 1 checkpoint");
    expect(specialTitle([mkUnit("checkpoint"), mkUnit("checkpoint")])).toBe("Recorded 2 checkpoints");
    expect(specialTitle([mkUnit("finish_entire_request")])).toBe("Completed response");
    expect(specialTitle([mkUnit("session_history")])).toBe("Checked history");
    expect(specialTitle([mkUnit("session_history"), mkUnit("session_history")])).toBe("Checked history (2)");
    expect(specialTitle([mkUnit("explore")])).toBe("Investigated 1 area");
    expect(specialTitle([mkUnit("explore"), mkUnit("explore")])).toBe("Investigated 2 areas");

    expect(specialTitle([mkUnit("mcp__linear__list_issues")])).toBe("Used 1 MCP tool");
    expect(specialTitle([mkUnit("mcp__linear__list_issues"), mkUnit("mcp__github__pr")])).toBe("Used 2 MCP tools");

    // Unknown non-MCP tools still use generic call(s)
    expect(specialTitle([mkUnit("fetch_url"), mkUnit("mystery")])).toBe("Fetched 1 page · 1 call");
    expect(specialTitle([mkUnit("mystery_a"), mkUnit("mystery_b")])).toBe("2 calls");
  });

  test("preserves partitionToolSegs grouping contract for explore and command categories", () => {
    expect(toolCatOf("inspect")).toBe("explore");
    expect(toolCatOf("session_history")).toBe("explore");
    expect(toolCatOf("explore")).toBe("other");
    expect(toolCatOf("run_code")).toBe("command");
    expect(toolCatOf("edit")).toBe("edit");
    expect(toolCatOf("widget_set")).toBe("other");
    expect(toolCatOf("use_skill")).toBe("other");

    const segs = partitionToolSegs([
      mkUnit("inspect"),
      mkUnit("read"),
      mkUnit("session_history"),
      mkUnit("explore"),
      mkUnit("use_skill"),
      mkUnit("widget_set"),
      mkUnit("bash"),
      mkUnit("run_code"),
    ]);
    expect(segs.map((s) => s.kind)).toEqual(["group", "unit", "unit", "unit", "group"]);
    expect(isHeaderOnlySleep("bg_await", false)).toBe(true);
    expect(isHeaderOnlySleep("bg_await", true)).toBe(true);
    expect(isHeaderOnlySleep("bg_check", true)).toBe(false);
  });
});

describe("toolSummary across every daemon builtin tool", () => {
  test("never falls back to generic iconoven:wrench icon for any daemon builtin", () => {
    for (const name of DAEMON_BUILTIN_TOOLS) {
      const sum = toolSummary(mkUnit(name, {}, { text: "ok" }));
      expect(sum.icon).not.toBe("iconoven:wrench");
      expect(sum.verb.length).toBeGreaterThan(0);
    }
  });

  test("formats use_skill row headers with skill name and turn scope", () => {
    expect(toolSummary(mkUnit("use_skill", { name: "generative_ui" }))).toEqual({
      icon: "iconoven:sparkles",
      verb: "Loading skill",
      target: "generative_ui",
      stat: undefined,
    });
    expect(
      toolSummary(
        mkUnit("use_skill", { name: "generative_ui_talk", once: true }, { text: "<skill id=\"generative_ui_talk\" loaded and active>" }),
      ),
    ).toEqual({
      icon: "iconoven:sparkles",
      verb: "Loaded skill",
      target: "generative_ui_talk",
      stat: "this turn",
    });
  });

  test("formats todo with active task and completion progress", () => {
    const items = [
      { id: "1", text: "Audit Go tools", status: "completed" },
      { id: "2", text: "Update specialTitle", status: "completed" },
      { id: "3", text: "Render widget bodies", status: "in_progress" },
      { id: "4", text: "Run typecheck", status: "pending" },
    ];
    expect(toolSummary(mkUnit("todo", { items }, { text: JSON.stringify(items), details: { items, done: 2, total: 4 } }))).toEqual({
      icon: "iconoven:list-checks",
      verb: "Updated plan",
      target: "Render widget bodies",
      stat: "2/4 done",
    });
    expect(toolSummary(mkUnit("todo", { items: items.map((i) => ({ ...i, status: "completed" })) }, { text: "[]" }))).toEqual({
      icon: "iconoven:list-checks",
      verb: "Updated plan",
      target: "All tasks completed",
      stat: "4/4 done",
    });

    const parsedItems = extractTodoItems({ items: [{ content: "Verify UI", status: "in_progress" }] });
    expect(parsedItems).toEqual([{ id: "1", text: "Verify UI", status: "in_progress" }]);
  });

  test("formats bg_check, bg_await, and bg_cancel cleanly", () => {
    expect(
      toolSummary(
        mkUnit("bg_check", { job_id: "bg_js" }, { text: "1:42", details: { env: { kind: "run_code", page: "1-1/1" } } }),
      ),
    ).toEqual({
      icon: "mdi:language-javascript",
      verb: "Read",
      target: "Background task#L1-1",
    });
    expect(toolSummary(mkUnit("bg_await", { max_wait_seconds: 30, summary: "waiting for server" }, { durationMs: 12000 }))).toEqual({
      icon: "iconoven:timer",
      verb: "Waited",
      target: "12s",
    });
    expect(toolSummary(mkUnit("bg_cancel", { job_id: "bg_1" }, { text: "cancelled" }))).toEqual({
      icon: "iconoven:terminal",
      verb: "Canceled",
      target: "Terminal background task",
    });

    // Task summaries propagate to bg_check and bg_cancel (live details & WAL envelopes)
    expect(
      toolSummary(
        mkUnit(
          "bg_check",
          { job_id: "bg_dev" },
          { text: "1:listening", details: { env: { kind: "bash", summary: "Dev server startup", page: "1-20/20" } } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:terminal",
      verb: "Read",
      target: "Dev server startup#L1-20",
    });
    expect(
      toolSummary(
        mkUnit(
          "bg_check",
          { job_id: "bg_dev" },
          { text: `<tool_result type="ok" kind="bash" status="running" command="bun run dev" summary="Dev server startup" page="5-12/12">5:ready</tool_result>` },
        ),
      ),
    ).toEqual({
      icon: "iconoven:terminal",
      verb: "Read",
      target: "Dev server startup#L5-12",
    });
    expect(toolSummary(mkUnit("bg_check", { job_id: "bg_dev" }))).toEqual({
      icon: "iconoven:terminal",
      verb: "Reading",
      target: "Background task",
    });
    expect(
      toolSummary(
        mkUnit(
          "bg_check",
          { job_id: "bg_js" },
          { text: "1:ready", details: { env: { kind: "run_code", status: "running", summary: "Dataset transform", page: "10-25/25" } } },
        ),
      ),
    ).toEqual({
      icon: "mdi:language-javascript",
      verb: "Read",
      target: "Dataset transform#L10-25",
    });
    expect(
      toolSummary(
        mkUnit(
          "bg_cancel",
          { job_id: "bg_dev" },
          { text: `<tool_result type="ok" job_id="bg_dev" cancelled="true" status="cancelled" kind="bash" summary="Dev server startup"></tool_result>` },
        ),
      ),
    ).toEqual({
      icon: "iconoven:terminal",
      verb: "Canceled",
      target: "Dev server startup",
    });
    expect(
      toolSummary(
        mkUnit(
          "bg_cancel",
          { job_id: "bg_js" },
          { text: "", details: { cancelled: false, kind: "run_code", summary: "Dataset transform" } },
        ),
      ),
    ).toEqual({
      icon: "mdi:language-javascript",
      verb: "Checked",
      target: "Dataset transform",
    });
    // Multiline or giant raw scripts never leak into bg_check/bg_cancel summaries
    expect(
      toolSummary(
        mkUnit(
          "bg_check",
          { job_id: "bg_raw" },
          { text: "1:x", details: { env: { kind: "bash", summary: "for i in 1 2 3;\ndo echo $i;\ndone", page: "1-1/1" } } },
        ),
      ).target,
    ).toBe("Background task#L1-1");
    expect(
      toolSummary(
        mkUnit(
          "bg_cancel",
          { job_id: "bg_raw" },
          { text: "", details: { kind: "bash", summary: "x".repeat(180) } },
        ),
      ).target,
    ).toBe("Terminal background task");
  });

  test("decapitalizeToolTarget lowercases sentence-cased summaries while preserving acronyms, PascalCase brands, and code tokens", () => {
    // Ordinary sentence-cased phrases (including #L suffix, hyphens, Unicode accents)
    expect(decapitalizeToolTarget("Check status something")).toBe("check status something");
    expect(decapitalizeToolTarget("Git status check")).toBe("git status check");
    expect(decapitalizeToolTarget("Dev server startup#L1-20")).toBe("dev server startup#L1-20");
    expect(decapitalizeToolTarget("Build#L1-10")).toBe("build#L1-10");
    expect(decapitalizeToolTarget("Cross-tenant benchmark")).toBe("cross-tenant benchmark");
    expect(decapitalizeToolTarget("Ética e validação")).toBe("ética e validação");
    expect(decapitalizeToolTarget("already lowercase")).toBe("already lowercase");
    expect(decapitalizeToolTarget("")).toBe("");

    // Acronyms, alphanumeric tokens, PascalCase brands, paths, code tokens, standalone "I"
    expect(decapitalizeToolTarget("API health check")).toBe("API health check");
    expect(decapitalizeToolTarget("HTTP server probe")).toBe("HTTP server probe");
    expect(decapitalizeToolTarget("E2E test suite")).toBe("E2E test suite");
    expect(decapitalizeToolTarget("S3 bucket sync")).toBe("S3 bucket sync");
    expect(decapitalizeToolTarget("TypeScript typecheck")).toBe("TypeScript typecheck");
    expect(decapitalizeToolTarget("GitHub PR diff")).toBe("GitHub PR diff");
    expect(decapitalizeToolTarget("SQLite WAL verify")).toBe("SQLite WAL verify");
    expect(decapitalizeToolTarget("WebSocket relay test")).toBe("WebSocket relay test");
    expect(decapitalizeToolTarget("Wi-Fi diagnostics")).toBe("Wi-Fi diagnostics");
    expect(decapitalizeToolTarget("C:/Users/dev/app")).toBe("C:/Users/dev/app");
    expect(decapitalizeToolTarget("App.tsx")).toBe("App.tsx");
    expect(decapitalizeToolTarget("Config.load check")).toBe("Config.load check");
    expect(decapitalizeToolTarget("I/O stress test")).toBe("I/O stress test");
    expect(decapitalizeToolTarget("I checked logs")).toBe("I checked logs");
  });

  test("formats widget_set, widget_edit, widget_read, widget_lint, and widget_list with ids, src_file, and +N -M stats", () => {
    expect(resolveWidgetId({ widget_id: "revenue-chart" })).toBe("revenue-chart");

    // widget_set with content
    expect(
      toolSummary(
        mkUnit(
          "widget_set",
          { id: "revenue-chart", content: "export default function App() {\n  return <div />;\n}" },
          { text: "LINT OK: revenue-chart (14ms)", details: { id: "revenue-chart", total_lines: 3, lint_ok: true } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:layout-cards",
      verb: "Saved widget",
      target: "revenue-chart",
      stat: "3 lines",
    });

    // widget_set importing src_file
    expect(
      toolSummary(
        mkUnit(
          "widget_set",
          { widget_id: "metrics-card", src_file: "web/widgets/MetricsCard.tsx" },
          { text: "LINT OK: metrics-card (19ms)", details: { id: "metrics-card", total_lines: 48, lint_ok: true } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:layout-cards",
      verb: "Imported widget",
      target: "metrics-card ← MetricsCard.tsx",
      stat: "48 lines",
    });

    // widget_set lint failure
    expect(
      toolSummary(
        mkUnit(
          "widget_set",
          { id: "broken-widget", content: "export default () => <div" },
          { text: "[compile] line 1: Unexpected token\nLINT FAILED: broken-widget (1 error(s))", details: { lint_ok: false } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:shield-alert",
      verb: "Saved widget",
      target: "broken-widget",
      stat: "lint failed",
    });

    // widget_set delete
    expect(
      toolSummary(mkUnit("widget_set", { id: "old-widget", delete: true }, { details: { deleted: true } })),
    ).toEqual({
      icon: "iconoven:trash",
      verb: "Deleted widget",
      target: "old-widget",
    });

    // widget_edit with daemon display diff -> +N -M stats
    expect(
      toolSummary(
        mkUnit(
          "widget_edit",
          { id: "revenue-chart", edits: [{ old_text: "const a = 1;", new_text: "const a = 2;\nconst b = 3;" }] },
          { details: { display: "APPLIED\n✓ revenue-chart\n1:-const a = 1;\n1:+const a = 2;\n2:+const b = 3;\n" } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-diff",
      verb: "Edited widget",
      target: "revenue-chart",
      statAdd: 2,
      statDel: 1,
    });

    // widget_edit before result arrives still computes +N -M from args.edits
    expect(
      toolSummary(
        mkUnit("widget_edit", {
          widget_id: "revenue-chart",
          edits: [{ old_text: "line1\noldLine\nline3", new_text: "line1\nnewLineA\nnewLineB\nline3" }],
        }),
      ),
    ).toEqual({
      icon: "iconoven:file-diff",
      verb: "Editing widget",
      target: "revenue-chart",
      statAdd: 2,
      statDel: 1,
    });

    // Post-reload widget_edit with LINT OK — INTERACTIVE WARNINGS (no transient details)
    // uses editsLineStat rather than counting `- <warning>` bullets as deleted diff lines.
    expect(
      toolSummary(
        mkUnit(
          "widget_edit",
          {
            id: "racer-3d",
            edits: [{ old_text: "const speed = 1;", new_text: "const speed = 2;\nconst boost = true;" }],
          },
          {
            text: "LINT OK — INTERACTIVE WARNINGS: racer-3d (24ms)\n- warn1\n- warn2\nFix these functional/interactive warnings in ONE targeted widget_edit call (no extra polish loops), then reply.\n",
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-diff",
      verb: "Edited widget",
      target: "racer-3d",
      statAdd: 2,
      statDel: 1,
    });
    expect(
      toolSummary(
        mkUnit(
          "widget_edit",
          {
            id: "racer-3d",
            edits: [{ old_text: "const paused = false;", new_text: "const paused = true;\nconst tick = 0;\nconst hud = 1;" }],
          },
          {
            text: `<tool_result type="ok" path="racer-3d" edits="1">LINT OK — INTERACTIVE WARNINGS: racer-3d (18ms)\n- warn1\n- warn2\n</tool_result>`,
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-diff",
      verb: "Edited widget",
      target: "racer-3d",
      statAdd: 3,
      statDel: 1,
    });

    // widget_read with line range
    expect(
      toolSummary(mkUnit("widget_read", { id: "revenue-chart", offset: 10, limit: 25 }, { text: "x\ny" })),
    ).toEqual({
      icon: "iconoven:braces",
      verb: "Read widget",
      target: "revenue-chart#L10-34",
    });

    // widget_lint pass & fail
    expect(
      toolSummary(
        mkUnit(
          "widget_lint",
          { id: "revenue-chart" },
          { text: "LINT OK: revenue-chart (22ms)", details: { lint_ok: true, lint: { ok: true, durationMs: 22 } } },
        ),
      ),
    ).toEqual({
      icon: "iconoven:shield-check",
      verb: "Linted widget",
      target: "revenue-chart",
      stat: "22ms",
    });
    expect(
      toolSummary(
        mkUnit(
          "widget_lint",
          { id: "racer-3d" },
          {
            text: "LINT OK — INTERACTIVE WARNINGS: racer-3d (45ms)\n- Pause button did not freeze animation\n",
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:shield-check",
      verb: "Linted widget",
      target: "racer-3d",
      stat: "45ms",
    });
    expect(
      toolSummary(
        mkUnit(
          "widget_lint",
          { id: "revenue-chart" },
          {
            text: "[audit] forbidden global\n[render] crash\nLINT FAILED: revenue-chart (2 error(s))",
            details: { lint_ok: false, lint: { ok: false, errors: [{ phase: "audit", message: "a" }, { phase: "render", message: "b" }] } },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:shield-alert",
      verb: "Lint failed",
      target: "revenue-chart",
      stat: "2 errors",
    });

    // widget_list
    expect(
      toolSummary(
        mkUnit("widget_list", {}, { text: "widgets (2 entries)\n  a (1 kB, 10 lines)\n  b (2 kB, 20 lines)\n", details: { total: 2 } }),
      ),
    ).toEqual({
      icon: "iconoven:grid",
      verb: "Listed",
      target: "widgets",
      stat: "2 widgets",
    });
  });

  test("formats checkpoint and finish_entire_request without exposing private working_notes", () => {
    const cp = toolSummary(
      mkUnit(
        "checkpoint",
        { status: "Finished auditing daemon builtins", working_notes: "SECRET_WORKING_NOTES_DO_NOT_SHOW" },
        { text: "ok" },
      ),
    );
    expect(cp).toEqual({
      icon: "iconoven:milestone",
      verb: "Checkpoint",
      target: "Finished auditing daemon builtins",
    });
    expect(JSON.stringify(cp)).not.toContain("SECRET_WORKING_NOTES_DO_NOT_SHOW");

    // Empty status falls back cleanly without exposing working_notes
    const cpEmpty = toolSummary(
      mkUnit("checkpoint", { status: "", working_notes: "SECRET_WORKING_NOTES_DO_NOT_SHOW" }, { text: "ok" }),
    );
    expect(cpEmpty).toEqual({
      icon: "iconoven:milestone",
      verb: "Checkpoint",
      target: "Progress checkpoint",
    });
    expect(JSON.stringify(cpEmpty)).not.toContain("SECRET_WORKING_NOTES_DO_NOT_SHOW");

    expect(
      toolSummary(mkUnit("finish_entire_request", { final_message_to_user: "All checks green." }, { text: "ok" })),
    ).toEqual({
      icon: "iconoven:check-circle",
      verb: "Completed",
      target: "All checks green.",
    });
  });

  test("formats session_history (search & recall) and explore with rich stats across live and reloaded payloads", () => {
    // Pending search
    expect(toolSummary(mkUnit("session_history", { action: "search", query: "FoldBlock retire" }))).toEqual({
      icon: "iconoven:history",
      verb: "Searching history",
      target: "FoldBlock retire",
    });

    // Completed search (live details)
    expect(
      toolSummary(
        mkUnit(
          "session_history",
          { action: "search", query: "FoldBlock" },
          {
            text: 'Found 3 match(es) for "FoldBlock":\n1. [block b1 · tier 1 · msgs #0-#12] (score 4.12)\n   FoldBlock summary',
            details: { action: "search", query: "FoldBlock", hits: [{}, {}, {}], indexed: 42 },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:history",
      verb: "Searched history",
      target: "FoldBlock",
      stat: "3 matches",
    });

    // Pending & completed recall
    expect(toolSummary(mkUnit("session_history", { action: "recall", block_id: "b2", start_msg: 4, end_msg: 9 }))).toEqual({
      icon: "iconoven:history",
      verb: "Recalling history",
      target: "era b2 (msgs #4–#9)",
    });

    expect(
      toolSummary(
        mkUnit(
          "session_history",
          { action: "recall", block_id: "b2", start_msg: 4, end_msg: 9 },
          {
            text: "=== [msg #4 · user · block b2] ===\nhello\n\n[... recall paginated: offset_chars=0, next_offset=4000, total_chars=9800, truncated=true]",
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:history",
      verb: "Recalled history",
      target: "era b2 (msgs #4–#9)",
      stat: "paginated",
    });

    expect(
      toolSummary(
        mkUnit(
          "session_history",
          { action: "recall", start_msg: 12 },
          {
            text: "=== [msg #12 · assistant · block b3] ===\ndone",
            details: { env: { action: "recall", start_msg: "12", end_msg: "12", total_chars: "1450" } },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:history",
      verb: "Recalled history",
      target: "msg #12",
      stat: "1.5k chars",
    });

    // Explore pending and completed
    expect(toolSummary(mkUnit("explore", { task: "Map session actor mailbox invariants" }))).toEqual({
      icon: "iconoven:compass",
      verb: "Exploring",
      target: "Map session actor mailbox invariants",
    });

    expect(
      toolSummary(
        mkUnit(
          "explore",
          { task: "Map session actor mailbox invariants" },
          {
            text: "### Findings\nAll actors isolate state cleanly.",
            details: { turns: 4, tool_calls: 11 },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:compass",
      verb: "Explored",
      target: "Map session actor mailbox invariants",
      stat: "4 turns · 11 calls",
    });
  });
});

describe("WAL post-reload durability helpers (edit synthesis & fetchDetails)", () => {
  test("synthesizeEditSectionsFromArgs reconstructs FileEditSection diffs across array, JSON-string, object, and top-level arg shapes", () => {
    const fromArray = synthesizeEditSectionsFromArgs(
      {
        path: "src/service.ts",
        edits: [{ old_text: "const RETRIES = 2;", new_text: "const RETRIES = 4;" }],
      },
      "src/service.ts",
      "applied",
    );
    expect(fromArray).toHaveLength(1);
    expect(fromArray[0]?.file).toBe("src/service.ts");
    expect(fromArray[0]?.status).toBe("applied");
    expect(fromArray[0]?.diff).toContain("-const RETRIES = 2;");
    expect(fromArray[0]?.diff).toContain("+const RETRIES = 4;");

    const fromJsonString = synthesizeEditSectionsFromArgs(
      {
        path: "src/config.ts",
        edits: JSON.stringify([{ old_string: "timeout: 1000", new_string: "timeout: 5000" }]),
      },
      "src/config.ts",
      "dry_run",
    );
    expect(fromJsonString).toHaveLength(1);
    expect(fromJsonString[0]?.status).toBe("dry_run");
    expect(fromJsonString[0]?.diff).toContain("-timeout: 1000");
    expect(fromJsonString[0]?.diff).toContain("+timeout: 5000");

    const fromTopLevel = synthesizeEditSectionsFromArgs(
      {
        file_path: "src/index.ts",
        old_string: "foo()",
        new_string: "bar()",
      },
      "src/index.ts",
      "applied",
    );
    expect(fromTopLevel).toHaveLength(1);
    expect(fromTopLevel[0]?.diff).toContain("-foo()");
    expect(fromTopLevel[0]?.diff).toContain("+bar()");
  });

  test("useToolUnitModel.fetchDetails reconstructs url, host, title, content, and truncated from persisted WAL <tool_result> without transient toolDetails", () => {
    const walResult = `<tool_result type="ok" info="Fetched https://docs.example.com/architecture (52 chars, truncated)" url="https://docs.example.com/architecture" chars="52" truncated="true"># Architecture Guide\nSingle scroll surface contract.</tool_result>`;
    const unit = mkUnit("fetch_url", { url: "https://docs.example.com/architecture" }, { text: walResult });

    const details = createRoot((dispose) => {
      const ctx: any = {
        toolProgress: () => ({}),
        toolTick: () => 0,
        cancelBgJob: () => {},
        openFile: () => {},
      };
      const m = useToolUnitModel(ctx, "msg_wal", unit, 0, () => false, () => false);
      const fd = m.fetchDetails();
      dispose();
      return fd;
    });

    expect(details).toBeDefined();
    expect(details?.url).toBe("https://docs.example.com/architecture");
    expect(details?.host).toBe("docs.example.com");
    expect(details?.title).toBe("Architecture Guide");
    expect(details?.truncated).toBe(true);
    expect(details?.content).toContain("# Architecture Guide");
    expect(details?.content).toContain("Single scroll surface contract.");
  });
});

describe("SSR <ToolBody> state-matrix across all non-header-only builtins + MCP", () => {
  const LINE_PREFIX_NOTICE =
    '[Note: The line prefix "<number>:" is for line identification only and is not part of the file content.]\n';

  let renderToolBodySsr!: (
    u: ToolUnit,
    opts: {
      running: boolean;
      active: boolean;
      progress?: Record<string, string>;
      backgroundJobs?: Array<{ id: string; kind: string; label: string; command?: string; status: string }>;
    },
  ) => string;
  let renderToolHeaderSsr!: (
    u: ToolUnit,
    opts: {
      running: boolean;
      active: boolean;
      cwd?: string;
      backgroundJobs?: Array<{ id: string; kind: string; label: string; command?: string; status: string }>;
    },
  ) => string;
  let renderBackgroundCardSsr!: (
    jobs: Array<{ id: string; kind: string; label: string; command?: string; status: string; startedAt: number; content?: string }>,
  ) => string;
  let renderAssistantTurnSsr!: (block: any, opts: Record<string, any>) => string;
  let stripLinePrefixNoticeFn!: (text: string) => string;

  beforeAll(async () => {
    const toolDir = join(process.cwd(), "web", "src", "indirect-code", "components", "tool");
    const virtualEntryPath = join(toolDir, "__ssr_test_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js", "solid-js/web", "highlight.js", "katex"],
      plugins: [
        {
          name: "tool-body-ssr-test-plugin",
          setup(build) {
            build.onResolve({ filter: /__ssr_test_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            build.onLoad({ filter: /__ssr_test_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { ToolBody } from "./ToolBody";
                import { ToolUnitHeader } from "./ToolUnitHeader";
                import { BackgroundCard } from "../BackgroundCard";
                import { AssistantTurnContent } from "../TranscriptBlocks";
                import { BackgroundCtx, UICtx } from "../../ctx";
                import { useToolUnitModel } from "./toolUnitModel";
                export { stripLinePrefixNotice } from "../CodeBlock";

                export function renderToolBodySsr(u, opts) {
                  const ctx = {
                    toolProgress: () => opts.progress ?? {},
                    toolTick: () => 0,
                    backgroundJobs: () => opts.backgroundJobs ?? [],
                    pendingApproval: () => null,
                    pendingQuestion: () => null,
                    cancelBgJob: () => {},
                    openFile: () => {},
                  };
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_ssr", u, 0, () => opts.running, () => opts.active);
                    return <ToolBody ctx={ctx} u={u} m={m} running={opts.running} active={opts.active} />;
                  });
                }

                export function renderToolHeaderSsr(u, opts) {
                  const ctx = {
                    toolProgress: () => ({}),
                    toolTick: () => 0,
                    toolStarts: () => ({}),
                    turnClock: () => 0,
                    elapsedLabel: () => "",
                    backgroundJobs: () => opts.backgroundJobs ?? [],
                    bgOutput: () => ({}),
                    bgClock: () => 0,
                    activeSession: () => ({ cwd: opts.cwd || "" }),
                    projects: () => [],
                    pendingApproval: () => null,
                    pendingQuestion: () => null,
                    cancelBgJob: () => {},
                    openFile: () => {},
                  };
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_hdr", u, 0, () => opts.running, () => opts.active);
                    return <ToolUnitHeader ctx={ctx} msgId="msg_hdr" u={u} m={m} running={opts.running} active={opts.active} />;
                  });
                }

                export function renderBackgroundCardSsr(jobs) {
                  const bg = {
                    sessionJobs: () => jobs,
                    clock: () => Date.now(),
                    sessionContent: () => "",
                    liveTail: () => "",
                    stop: () => {},
                  };
                  const ui = {
                    convWidthClass: () => "max-w-3xl",
                  };
                  return renderToString(() => (
                    <UICtx.Provider value={ui}>
                      <BackgroundCtx.Provider value={bg}>
                        <BackgroundCard contextKey="s1" />
                      </BackgroundCtx.Provider>
                    </UICtx.Provider>
                  ));
                }

                export function renderAssistantTurnSsr(block, opts) {
                  const ctx = {
                    renderBlocks: () => [block],
                    sessionStatus: () => opts.status ?? "idle",
                    isPinned: () => true,
                    messages: () => [block.msg],
                    thinkingStart: () => opts.thinkingStart ?? null,
                    thinkingElapsed: () => opts.thinkingElapsed ?? 0,
                    toolProgress: () => opts.toolProgress ?? {},
                    elapsedLabel: () => "1s",
                    specialProgress: () => opts.specialProgress,
                    thinkingIndex: () => 0,
                    verboseChat: () => opts.verboseChat ?? true,
                    hideToolMessages: () => false,
                    setPreviewFile: () => {},
                    turnClock: () => 0,
                    toolStarts: () => opts.toolStarts ?? {},
                    activeSession: () => opts.session ?? null,
                    activeSessionId: () => opts.session?.id ?? "sess_ssr",
                    isTalkMode: opts.isTalkMode !== undefined ? () => opts.isTalkMode : undefined,
                    pendingApproval: () => null,
                    projects: () => [],
                    backgroundJobs: () => [],
                    bgOutput: () => ({}),
                    bgClock: () => 0,
                  };
                  return renderToString(() => (
                    <AssistantTurnContent ctx={ctx} block={block} finished={opts.status !== "running"} />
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

            build.onLoad({ filter: /TarnavMarkdown\.tsx$/ }, async (args) => {
              const ssrStub = `
                export function TarnavMarkdown(props: { children: string; noNestedScroll?: boolean }) {
                  return (
                    <div data-ssr-markdown={props.noNestedScroll ? "no-nested-scroll" : "default"}>
                      {props.children}
                    </div>
                  );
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
              if (args.path.endsWith("__ssr_test_entry__.tsx") || args.path.endsWith("TarnavMarkdown.tsx")) {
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
      throw new Error(`Failed to bundle SSR ToolBody test harness: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(`data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`);
    renderToolBodySsr = mod.renderToolBodySsr;
    renderToolHeaderSsr = mod.renderToolHeaderSsr;
    renderBackgroundCardSsr = mod.renderBackgroundCardSsr;
    renderAssistantTurnSsr = mod.renderAssistantTurnSsr;
    stripLinePrefixNoticeFn = mod.stripLinePrefixNotice;
  }, 20_000);

  function stripHtmlVisibleText(html: string): string {
    // Strip footer block first so `<ToolFooter>` cannot mask an empty tool body!
    const withoutFooter = html.replace(/<div[^>]*data-tool-footer[^>]*>[\s\S]*?<\/div>/g, "");
    return withoutFooter
      .replace(/<svg[\s\S]*?<\/svg>/gi, " ")
      .replace(/<[^>]+>/g, " ")
      .replace(/&nbsp;/g, " ")
      .replace(/\s+/g, " ")
      .trim();
  }

  function defaultArgsFor(tool: string): Record<string, unknown> {
    switch (tool) {
      case "bash":
        return { command: "true" };
      case "run_code":
        return { code: "const x = 1;" };
      case "read":
        return { path: "empty.txt" };
      case "write":
        return { path: "empty.txt", content: "" };
      case "edit":
        return { path: "src/app.ts", edits: [] };
      case "glob":
        return { pattern: "**/*.nonexistent" };
      case "search":
        return { pattern: "NONEXISTENT_SYMBOL" };
      case "inspect":
        return { path: "empty-dir" };
      case "web_search":
        return { query: "obscure query" };
      case "fetch_url":
        return { url: "https://docs.example.com/empty" };
      case "bg_check":
      case "bg_cancel":
        return { job_id: "1a2b3c4d5e6f7a8b_0000111122223333" };
      case "question":
        return { questions: [] };
      case "checkpoint":
        return { status: "", working_notes: "PRIVATE_CHECKPOINT_NOTES" };
      case "message_user":
        return { message: "" };
      case "finish_entire_request":
        return { final_message_to_user: "" };
      case "session_history":
        return { action: "search", query: "missing_term" };
      case "explore":
        return { task: "Check empty module" };
      case "use_skill":
        return { name: "generative_ui" };
      case "widget_set":
        return { id: "demo-widget", content: "" };
      case "widget_read":
      case "widget_lint":
        return { id: "demo-widget" };
      case "widget_edit":
        return { id: "demo-widget", edits: [] };
      default:
        return {};
    }
  }

  function populatedArgsForError(tool: string): Record<string, unknown> {
    switch (tool) {
      case "write":
        return { path: "src/secret.ts", content: "export const UNWRITTEN_PAYLOAD = 1;" };
      case "read":
        return { path: "src/secret.ts" };
      case "edit":
        return { path: "src/app.ts", edits: [{ old_text: "a = 1", new_text: "UNAPPLIED_EDIT_PAYLOAD" }] };
      case "question":
        return {
          questions: [
            {
              header: "Deploy",
              question: "Confirm production deploy?",
              options: [{ label: "Approve" }, { label: "Abort" }],
            },
          ],
        };
      case "todo":
        return {
          items: [{ id: "1", text: "Verify checklist item", status: "completed" }],
        };
      case "checkpoint":
        return { status: "UNPUBLISHED_CHECKPOINT_TEXT", working_notes: "PRIVATE_CHECKPOINT_NOTES" };
      case "message_user":
        return { message: "UNPUBLISHED_USER_MESSAGE_TEXT" };
      case "finish_entire_request":
        return { final_message_to_user: "UNPUBLISHED_FINAL_TEXT" };
      case "widget_set":
        return { id: "demo-widget", content: "export const UNWRITTEN_WIDGET_PAYLOAD = 1;" };
      case "widget_edit":
        return { id: "demo-widget", edits: [{ old_text: "oldWidget", new_text: "UNAPPLIED_WIDGET_EDIT" }] };
      default:
        return defaultArgsFor(tool);
    }
  }

  test("LINE_PREFIX_NOTICE matches Go read.go byte-for-byte and stripLinePrefixNotice strips LF + CRLF cleanly", () => {
    const goReadSrc = readFileSync(
      join(process.cwd(), "indirect-code-daemon", "packages", "agent", "tools", "read.go"),
      "utf8",
    );
    const m = goReadSrc.match(/const LinePrefixNotice = ("(?:[^"\\]|\\.)*")/);
    expect(m).toBeTruthy();
    const goConstantValue = JSON.parse(m![1]!);
    expect(LINE_PREFIX_NOTICE).toBe(goConstantValue);
    expect(stripLinePrefixNoticeFn(LINE_PREFIX_NOTICE)).toBe("");
    expect(stripLinePrefixNoticeFn(LINE_PREFIX_NOTICE.replace("\n", "\r\n"))).toBe("");
    expect(stripLinePrefixNoticeFn(`${LINE_PREFIX_NOTICE}1:export const ok = true;`)).toBe(
      "1:export const ok = true;",
    );
  });

  test("renders non-empty visible body content and zero empty <code class=\"tok\"> blocks across all 6 lifecycle states for every expandable builtin + MCP tool", () => {
    const expandableTools = [
      ...DAEMON_BUILTIN_TOOLS.filter((t) => !isHeaderOnlySleep(t, true)),
      "mcp__github__search_issues",
    ];
    expect(expandableTools.length).toBeGreaterThanOrEqual(31);

    for (const tool of expandableTools) {
      const args = defaultArgsFor(tool);

      // 1. State A: Running active with zero output/progress yet
      const htmlRunning = renderToolBodySsr(mkUnit(tool, args), { running: true, active: true });
      const textRunning = stripHtmlVisibleText(htmlRunning);
      if (!textRunning) {
        throw new Error(`Tool "${tool}" rendered empty <ToolBody> in State A (running active empty): ${htmlRunning}`);
      }
      expect(htmlRunning).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);

      // 2. State B: Stopped / cancelled without result (`!u.result && !props.active`)
      const htmlStopped = renderToolBodySsr(mkUnit(tool, args), { running: false, active: false });
      const textStopped = stripHtmlVisibleText(htmlStopped);
      if (!textStopped) {
        throw new Error(`Tool "${tool}" rendered empty <ToolBody> in State B (stopped without result): ${htmlStopped}`);
      }
      expect(htmlStopped).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);

      // 3. State C: Completed 0-match / 0-byte / empty output LIVE (including exact Go LinePrefixNotice-only display)
      const usesPrefixNotice =
        tool === "read" || tool === "write" || tool === "widget_read" || tool === "widget_set";
      const liveEmptyDetails = usesPrefixNotice ? { display: LINE_PREFIX_NOTICE, total_lines: 0 } : {};
      const htmlLiveEmpty = renderToolBodySsr(
        mkUnit(tool, args, {
          text: usesPrefixNotice ? LINE_PREFIX_NOTICE : "",
          details: liveEmptyDetails,
        }),
        { running: false, active: false },
      );
      const textLiveEmpty = stripHtmlVisibleText(htmlLiveEmpty);
      if (!textLiveEmpty) {
        throw new Error(`Tool "${tool}" rendered empty <ToolBody> in State C (completed 0-output live): ${htmlLiveEmpty}`);
      }
      expect(htmlLiveEmpty).not.toContain("for line identification only");
      expect(htmlLiveEmpty).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);

      // 4. State D: Completed 0-match / 0-byte / empty output POST-RELOAD WAL (`<tool_result type="ok"></tool_result>` without toolDetails)
      const walBody = usesPrefixNotice ? LINE_PREFIX_NOTICE : "";
      const htmlWalEmpty = renderToolBodySsr(
        mkUnit(tool, args, { text: `<tool_result type="ok">${walBody}</tool_result>` }),
        { running: false, active: false },
      );
      const textWalEmpty = stripHtmlVisibleText(htmlWalEmpty);
      if (!textWalEmpty) {
        throw new Error(`Tool "${tool}" rendered empty <ToolBody> in State D (completed 0-output WAL): ${htmlWalEmpty}`);
      }
      expect(htmlWalEmpty).not.toContain("for line identification only");
      expect(htmlWalEmpty).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);

      // 5. State E: Error (`isError: true`) with empty body + `error="..."` attr
      const htmlError = renderToolBodySsr(
        mkUnit(tool, args, { text: `<tool_result type="error" error="Execution failed"></tool_result>`, isError: true }),
        { running: false, active: false },
      );
      const textError = stripHtmlVisibleText(htmlError);
      if (!textError) {
        throw new Error(`Tool "${tool}" rendered empty <ToolBody> in State E (isError empty body): ${htmlError}`);
      }
      expect(htmlError).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);

      // 6. State F: Go `core.ErrorEnvelope(msg)` (`<tool_result type="error">permission denied (boundary check)</tool_result>`)
      //    with populated tool args -> error text MUST be visibly rendered and NEVER misparsed as files/entries or swallowed!
      const errArgs = populatedArgsForError(tool);
      const htmlErrEnvelope = renderToolBodySsr(
        mkUnit(tool, errArgs, {
          text: `<tool_result type="error">permission denied (boundary check)</tool_result>`,
          isError: true,
        }),
        { running: false, active: false },
      );
      const textErrEnvelope = stripHtmlVisibleText(htmlErrEnvelope);
      if (!textErrEnvelope.includes("permission denied (boundary check)")) {
        throw new Error(
          `Tool "${tool}" swallowed or hid core.ErrorEnvelope text in State F: visible="${textErrEnvelope}" html=${htmlErrEnvelope}`,
        );
      }
      expect(htmlErrEnvelope).not.toContain("1 file");
      expect(htmlErrEnvelope).not.toContain("1 entry");
      expect(htmlErrEnvelope).not.toContain("widgets ·");
      expect(htmlErrEnvelope).not.toContain("background jobs ·");
      expect(htmlErrEnvelope).not.toContain("UNWRITTEN_PAYLOAD");
      expect(htmlErrEnvelope).not.toContain("UNWRITTEN_WIDGET_PAYLOAD");
      expect(htmlErrEnvelope).not.toContain("UNAPPLIED_EDIT_PAYLOAD");
      expect(htmlErrEnvelope).not.toContain("UNAPPLIED_WIDGET_EDIT");
      expect(htmlErrEnvelope).not.toContain("UNPUBLISHED_CHECKPOINT_TEXT");
      expect(htmlErrEnvelope).not.toContain("PRIVATE_CHECKPOINT_NOTES");
      expect(htmlErrEnvelope).not.toContain("UNPUBLISHED_SUMMARY_TEXT");
      expect(htmlErrEnvelope).not.toContain("UNPUBLISHED_FINAL_TEXT");
      expect(htmlErrEnvelope).not.toContain("Waiting for your answers");
      expect(htmlErrEnvelope).not.toContain("1/1 completed");
      expect(htmlErrEnvelope).not.toContain("Widget saved.");
      expect(htmlErrEnvelope).not.toMatch(/<code[^>]*class="tok"[^>]*>\s*<\/code>/);
    }
  });

  test("bg_cancel renders live cancellation status while running, error envelopes never masquerade as trees/deletes, and post-reload edit + fetch_url + markdown tools preserve full fidelity", () => {
    // bg_cancel while running
    const bgRunningHtml = renderToolBodySsr(mkUnit("bg_cancel", { job_id: "job_123" }), {
      running: true,
      active: true,
    });
    expect(stripHtmlVisibleText(bgRunningHtml)).toContain("Canceling background task");

    // Single-token inspect error ("aborted") and widget_list error ("failed (timeout)") never parse as 1 entry
    const inspectSingleErr = renderToolBodySsr(
      mkUnit("inspect", { path: "secret-dir" }, { text: `<tool_result type="error">aborted</tool_result>`, isError: true }),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(inspectSingleErr)).toContain("aborted");
    expect(inspectSingleErr).not.toContain("1 entry");

    const widgetListErr = renderToolBodySsr(
      mkUnit("widget_list", {}, { text: `<tool_result type="error">failed (timeout)</tool_result>`, isError: true }),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(widgetListErr)).toContain("failed (timeout)");
    expect(widgetListErr).not.toContain("widgets ·");

    // Failed `widget_set` delete (`args.delete = true`, `isError = true`) renders error instead of "Removed from session widget store"
    const widgetDeleteErr = renderToolBodySsr(
      mkUnit(
        "widget_set",
        { id: "demo-widget", delete: true },
        { text: `<tool_result type="error">widget demo-widget does not exist</tool_result>`, isError: true },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(widgetDeleteErr)).toContain("widget demo-widget does not exist");
    expect(widgetDeleteErr).not.toContain("Removed from session widget store");

    // Post-reload WAL `edit`: empty `<tool_result>` body + `args.edits` -> renders diff, never "No changes"
    const editWalHtml = renderToolBodySsr(
      mkUnit(
        "edit",
        {
          path: "src/service.ts",
          edits: [{ old_text: "export const MAX_RETRIES = 2;", new_text: "export const MAX_RETRIES = 4;" }],
        },
        {
          text: `<tool_result type="ok" info="Successfully replaced 1 block(s) in src/service.ts." path="src/service.ts" edits="1"></tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(editWalHtml).toContain("src/service.ts");
    expect(editWalHtml).toContain("rc-diff-word-add");
    expect(editWalHtml.replace(/<[^>]+>/g, "")).toContain("export const MAX_RETRIES = 4;");
    expect(editWalHtml).not.toContain("No changes");

    // Failed `edit` (`isError: true`) -> renders error message, never "No changes" or false applied diff
    const editErrHtml = renderToolBodySsr(
      mkUnit(
        "edit",
        {
          path: "src/service.ts",
          edits: [{ old_text: "missing", new_text: "replacement" }],
        },
        {
          text: `<tool_result type="error" error="old_text not found in src/service.ts">old_text not found in src/service.ts</tool_result>`,
          isError: true,
        },
      ),
      { running: false, active: false },
    );
    expect(editErrHtml).toContain("old_text not found in src/service.ts");
    expect(editErrHtml).not.toContain("No changes");

    // Post-reload WAL `fetch_url` -> reconstructs host badge "D", host "docs.example.com", title, and noNestedScroll markdown
    const fetchWalHtml = renderToolBodySsr(
      mkUnit(
        "fetch_url",
        { url: "https://docs.example.com/guide" },
        {
          text: `<tool_result type="ok" info="Fetched https://docs.example.com/guide (44 chars)" url="https://docs.example.com/guide" chars="44"># System Guide\nClean body text</tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(fetchWalHtml).toContain("docs.example.com");
    expect(fetchWalHtml).toContain("System Guide");
    expect(fetchWalHtml).toContain(">D<");
    expect(fetchWalHtml).not.toContain(">?<");
    expect(fetchWalHtml).toContain('data-ssr-markdown="no-nested-scroll"');

    // `explore` also passes `noNestedScroll` to `<StreamingMarkdown>` and uses wrapped inner container
    const exploreWalHtml = renderToolBodySsr(
      mkUnit(
        "explore",
        { task: "Inspect architecture" },
        {
          text: `<tool_result type="ok" turns="2" tool_calls="3" duration="1.4s">### Findings\nAll good.</tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(exploreWalHtml).toContain('data-ssr-markdown="no-nested-scroll"');
    expect(exploreWalHtml).toContain("w-full min-w-0 max-w-full");

    // `checkpoint` renders user status only (never working_notes) with wrapped layout
    const checkpointHtml = renderToolBodySsr(
      mkUnit(
        "checkpoint",
        { status: "Migrated checkpoint rendering", working_notes: "SECRET_INTERNAL_NOTES" },
        { text: "Progress checkpoint recorded." },
      ),
      { running: false, active: false },
    );
    expect(checkpointHtml).toContain('data-tool-context="checkpoint"');
    expect(checkpointHtml).toContain("Migrated checkpoint rendering");
    expect(checkpointHtml).not.toContain("SECRET_INTERNAL_NOTES");
    expect(checkpointHtml).toContain("w-full min-w-0 max-w-full");
  });

  test("ToolUnitHeader omits giant command tooltips, preserves path tooltips, resolves bg summaries, and BackgroundCard drops command tooltips", () => {
    // 1. bash with summary: header renders decapitalized summary text WITHOUT any command data-rc-tip
    const bashUnit = mkUnit(
      "bash",
      { command: "git status -sb && echo " + "x".repeat(120), summary: "Git status check" },
      { text: "M src/app.ts" },
    );
    const bashHeader = renderToolHeaderSsr(bashUnit, { running: false, active: false });
    expect(bashHeader).toContain("Ran");
    expect(bashHeader).toContain("git status check");
    expect(bashHeader).not.toContain(">Git status check<");
    expect(bashHeader).not.toContain("data-rc-tip");
    expect(bashHeader).not.toContain('class="font-mono truncate min-w-0"');
    // Acronyms and PascalCase brands stay capitalized after the verb
    const apiBashHeader = renderToolHeaderSsr(
      mkUnit("bash", { command: "curl http://localhost/health", summary: "API health check" }, { text: "200" }),
      { running: false, active: false },
    );
    expect(apiBashHeader).toContain("API health check");
    const tsBashHeader = renderToolHeaderSsr(
      mkUnit("bash", { command: "bun run typecheck", summary: "TypeScript typecheck" }, { text: "ok" }),
      { running: false, active: false },
    );
    expect(tsBashHeader).toContain("TypeScript typecheck");
    // Expanded bash body STILL shows the full original command verbatim!
    const bashBody = renderToolBodySsr(bashUnit, { running: false, active: false });
    expect(bashBody).toContain("git status -sb");
    expect(bashBody).toContain("M src/app.ts");

    // 2. Legacy bash without summary falls back to ShellCmd in header (still no tooltip)
    const legacyBashHeader = renderToolHeaderSsr(
      mkUnit("bash", { command: "ls -la" }, { text: "ok" }),
      { running: false, active: false },
    );
    expect(legacyBashHeader).toContain('class="font-mono truncate min-w-0"');
    expect(legacyBashHeader).toContain("ls");
    expect(legacyBashHeader).not.toContain("data-rc-tip");

    // 3. run_code with summary: header shows decapitalized summary without command/code tooltip, body keeps full JS code
    const scriptUnit = mkUnit(
      "run_code",
      { code: "// inspect\nconst total = 40 + 2;\nconsole.log(total);", summary: "Total calculation script" },
      { text: "42" },
    );
    const scriptHeader = renderToolHeaderSsr(scriptUnit, { running: false, active: false });
    expect(scriptHeader).toContain("total calculation script");
    expect(scriptHeader).not.toContain("data-rc-tip");
    const scriptBody = renderToolBodySsr(scriptUnit, { running: false, active: false });
    expect(scriptBody).toContain("const total = 40 + 2;");
    expect(scriptBody).toContain("console.log(total);");

    // 4. File path tools STILL retain their path tooltip & exact filename casing in ToolUnitHeader
    const readHeader = renderToolHeaderSsr(
      mkUnit("read", { path: "src/README.md" }, { text: "1:export {};" }),
      { running: false, active: false, cwd: "/workspace/repo" },
    );
    expect(readHeader).toContain('data-rc-tip="/workspace/repo/src/README.md"');
    expect(readHeader).toContain("README.md#L1-1");

    // 5. bg_await and explore decapitalize sentence-cased phrases after the verb
    const awaitHeader = renderToolHeaderSsr(
      mkUnit(
        "bg_await",
        { max_wait_seconds: 60, waiting_for: "bg_1", summary: "Unit test completion" },
        { text: "done", durationMs: 8000 },
      ),
      { running: false, active: false },
    );
    expect(awaitHeader).toContain("Waited");
    expect(awaitHeader).toContain("8s · unit test completion");

    const exploreHeader = renderToolHeaderSsr(
      mkUnit("explore", { task: "Inspect auth middleware" }, { text: "Found middleware." }),
      { running: false, active: false },
    );
    expect(exploreHeader).toContain("Explored");
    expect(exploreHeader).toContain("inspect auth middleware");

    // 6. bg_check / bg_cancel resolve task summary from backgroundJobs while running or on WAL
    const bgJobs = [
      {
        id: "bg_dev",
        kind: "bash",
        label: "Dev server startup",
        command: "bun run dev --port 3000",
        status: "running",
      },
      {
        id: "bg_js",
        kind: "run_code",
        label: "Dataset transform",
        command: "console.log('transform')",
        status: "running",
      },
      {
        id: "bg_giant_legacy",
        kind: "bash",
        label: "echo line1\necho line2\n" + "z".repeat(120),
        status: "running",
      },
    ];
    const cancelRunningHdr = renderToolHeaderSsr(mkUnit("bg_cancel", { job_id: "bg_js" }), {
      running: true,
      active: true,
      backgroundJobs: bgJobs,
    });
    expect(cancelRunningHdr).toContain("Canceling");
    expect(cancelRunningHdr).toContain("dataset transform");
    expect(cancelRunningHdr).toContain('data-glyph="mdi:language-javascript"');
    expect(cancelRunningHdr).not.toContain("Terminal background task");

    // Errored bg_cancel without kind attr still resolves JS icon from linked background job
    const cancelErrHdr = renderToolHeaderSsr(
      mkUnit("bg_cancel", { job_id: "bg_js" }, { text: "failed to stop", isError: true }),
      { running: false, active: false, backgroundJobs: bgJobs },
    );
    expect(cancelErrHdr).toContain("Failed");
    expect(cancelErrHdr).toContain("dataset transform");
    expect(cancelErrHdr).toContain('data-glyph="mdi:language-javascript"');

    const checkWalHdr = renderToolHeaderSsr(
      mkUnit("bg_check", { job_id: "bg_dev" }, { text: "10:ready", details: { env: { kind: "bash", page: "10-20/20" } } }),
      { running: false, active: false, backgroundJobs: bgJobs },
    );
    expect(checkWalHdr).toContain("Read");
    expect(checkWalHdr).toContain("dev server startup#L10-20");

    const checkRunCodeSummaryHdr = renderToolHeaderSsr(
      mkUnit("bg_check", { job_id: "bg_js" }, { text: "1:ok", details: { env: { kind: "run_code", page: "1-5/5" } } }),
      { running: false, active: false, backgroundJobs: bgJobs },
    );
    expect(checkRunCodeSummaryHdr).toContain("Read");
    expect(checkRunCodeSummaryHdr).toContain("dataset transform#L1-5");
    expect(checkRunCodeSummaryHdr).not.toContain("font-mono text-xs");

    const checkGiantLegacyHdr = renderToolHeaderSsr(
      mkUnit("bg_check", { job_id: "bg_giant_legacy" }, { text: "1:x", details: { env: { kind: "bash", page: "1-1/1" } } }),
      { running: false, active: false, backgroundJobs: bgJobs },
    );
    expect(checkGiantLegacyHdr).toContain("background task#L1-1");
    expect(checkGiantLegacyHdr).not.toContain("echo line1");

    // 7. bg_check body shows compact summary caption above command CodeBlock; bg_cancel body uses WAL summary
    const checkBodyHtml = renderToolBodySsr(
      mkUnit(
        "bg_check",
        { job_id: "bg_dev" },
        {
          text: `<tool_result type="ok" kind="bash" status="running" command="bun run dev --port 3000" summary="Dev server startup" page="1-2/2">1:listening\n2:ready</tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(checkBodyHtml).toContain("data-bg-check-summary");
    expect(checkBodyHtml).toContain("Dev server startup");
    expect(checkBodyHtml).toContain("bun run dev --port 3000");

    const cancelWalBodyHtml = renderToolBodySsr(
      mkUnit(
        "bg_cancel",
        { job_id: "bg_dev" },
        {
          text: `<tool_result type="ok" job_id="bg_dev" cancelled="true" status="cancelled" kind="bash" summary="Dev server startup"></tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(cancelWalBodyHtml)).toContain("Background task canceled (Dev server startup).");

    const cancelDoneWalBodyHtml = renderToolBodySsr(
      mkUnit(
        "bg_cancel",
        { job_id: "bg_dev" },
        {
          text: `<tool_result type="ok" job_id="bg_dev" cancelled="false" status="done" kind="bash" summary="Dev server startup"></tool_result>`,
        },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(cancelDoneWalBodyHtml)).toContain("Background task already finished (Dev server startup).");

    // 8. BackgroundCard shows human summary label + command preview with ZERO command/label tooltips, keeping action tooltips
    const longCmd = "bun run dev --port 3000 --watch --host 127.0.0.1 --filter @indirect/gateway-extra-long-flag";
    const longLegacyCmd = "sleep 30 && echo very-long-legacy-command-that-exceeds-sixty-characters-easily";
    const bgHtml = renderBackgroundCardSsr([
      {
        id: "bg_new",
        kind: "bash",
        label: "Dev server startup",
        command: longCmd,
        status: "running",
        startedAt: Date.now() - 5000,
      },
      {
        id: "bg_legacy",
        kind: "bash",
        label: longLegacyCmd,
        status: "running",
        startedAt: Date.now() - 3000,
      },
    ]);
    expect(bgHtml).toContain("data-bg-label");
    expect(bgHtml).toContain("Dev server startup");
    expect(bgHtml).toContain("data-bg-command-preview");
    expect(bgHtml).not.toContain(`data-rc-tip="${longCmd}"`);
    expect(bgHtml).not.toContain(`data-rc-tip="${longLegacyCmd}"`);
    expect(bgHtml).toContain('data-rc-tip="Stop task"');
    expect(bgHtml).toContain('data-rc-tip="Show logs"');
    expect(bgHtml).toContain('data-rc-tip="Archived tasks (0)"');
    expect(stripHtmlVisibleText(bgHtml)).toContain("sleep 30");
  });

  test("Talk mode keeps turn aggregates collapsed by default and shows latest activity description", () => {
    // 1. Unit tests for talkAggregateTitle across Talk tools, explicit summaries, parallel waves, and thinking
    expect(
      talkAggregateTitle([mkUnit("web_search", { query: "React 19 compiler" })], { running: true }),
    ).toBe("Searching web: React 19 compiler");
    expect(
      talkAggregateTitle(
        [mkUnit("web_search", { query: "React 19 compiler" }, { text: "3 results" })],
        { running: false },
      ),
    ).toBe("Searched web: React 19 compiler");
    expect(
      talkAggregateTitle(
        [
          mkUnit("web_search", { query: "React 19 compiler" }, { text: "3 results" }),
          mkUnit("fetch_url", { url: "https://react.dev/learn/react-compiler" }),
        ],
        { running: true },
      ),
    ).toBe("Fetching react.dev");
    // Parallel wave: prefers the still-running call over an already-finished sibling after it
    expect(
      talkAggregateTitle(
        [
          mkUnit("fetch_url", { url: "https://react.dev/learn" }),
          mkUnit("fetch_url", { url: "https://docs.solidjs.com/concepts" }, { text: "ok" }),
        ],
        { running: true },
      ),
    ).toBe("Fetching react.dev");
    // Explicit summary / description takes precedence on non-MCP tools
    expect(
      talkAggregateTitle([mkUnit("bash", { command: "bun test", summary: "Run unit test suite" })], { running: true }),
    ).toBe("Run unit test suite");
    expect(
      talkAggregateTitle([mkUnit("widget_set", { id: "compound_growth", content: "export default () => null;" })], {
        running: true,
      }),
    ).toBe("Saving widget compound_growth");
    // Streaming placeholder guard: avoids "Saving widget widget" / "Loading skill skill" / "Asking: Questions"
    expect(talkAggregateTitle([mkUnit("widget_set", {})], { running: true })).toBe("Saving widget");
    expect(talkAggregateTitle([mkUnit("use_skill", {})], { running: true })).toBe("Loading skill");
    expect(talkAggregateTitle([mkUnit("question", {})], { running: true })).toBe("Asking questions");
    expect(
      talkAggregateTitle(
        [mkUnit("widget_set", { id: "compound_growth", content: "export default () => null;" }, { text: "saved" })],
        { running: false },
      ),
    ).toBe("Saved widget compound_growth");
    expect(
      talkAggregateTitle([mkUnit("widget_list", {})], { running: true }),
    ).toBe("Listing widgets");
    expect(
      talkAggregateTitle([mkUnit("use_skill", { name: "genui_games" }, { text: "loaded" })], { running: false }),
    ).toBe("Loaded skill genui_games");
    expect(
      talkAggregateTitle([mkUnit("mcp__github__search_code", { q: "solidjs" }, { text: "hits" })], { running: false }),
    ).toBe("Used MCP github / search_code");
    // Live thinking at the tail takes priority while active; finished thinking-only falls back to Thought
    expect(
      talkAggregateTitle([mkUnit("fetch_url", { url: "https://react.dev" }, { text: "ok" })], {
        running: true,
        thinkingLive: true,
        thinkingElapsedSecs: 4,
      }),
    ).toBe("Thinking 4s");
    expect(
      talkAggregateTitle([], { running: false, thoughts: 1, lastThinkingDurationSecs: 6 }),
    ).toBe("Thought 6s");
    expect(
      talkAggregateTitle([], { running: false, thoughts: 2 }),
    ).toBe("Thought");

    // 2. SSR render check: Talk mode stays collapsed even while running and displays latest tool title
    const searchUnit = mkUnit("web_search", { query: "SolidJS signals" }, { text: "5 results" });
    const fetchUnit = mkUnit("fetch_url", { url: "https://docs.solidjs.com/concepts/signals" });
    const msg = {
      id: "m_talk_1",
      role: "assistant",
      streaming: true,
      blocks: [
        { type: "thinking", reasoning: "Let me look up SolidJS docs." },
        searchUnit.call,
        searchUnit.result,
        fetchUnit.call,
      ],
    };
    const seriesBlock = {
      kind: "series",
      id: "series_talk_1",
      msg,
      extras: [],
      units: [searchUnit, fetchUnit],
      entries: [
        { kind: "thinking", id: "m_talk_1:t0", msg, nth: 0, isNewest: false, block: msg.blocks[0] },
        { kind: "tools", id: "m_talk_1:tools0", msg, units: [searchUnit, fetchUnit] },
      ],
    };

    const talkRunningHtml = renderAssistantTurnSsr(seriesBlock, {
      status: "running",
      session: { id: "s_talk", options: { mode: "talk" } },
      toolStarts: { [fetchUnit.call!.toolId!]: Date.now() },
    });
    expect(talkRunningHtml).toContain("data-talk-aggregate");
    expect(talkRunningHtml).toContain('aria-expanded="false"');
    expect(stripHtmlVisibleText(talkRunningHtml)).toContain("Fetching docs.solidjs.com");
    expect(stripHtmlVisibleText(talkRunningHtml)).not.toContain("Ran 1 web search");
    expect(talkRunningHtml).not.toContain("data-thinking-row");

    // 3. Finished Talk turn with trailing post-tool thinking keeps the last tool's title (not "Thought 2s")
    const fetchDoneUnit = mkUnit("fetch_url", { url: "https://docs.solidjs.com/concepts/signals" }, { text: "ok" });
    const doneMsg = {
      id: "m_talk_2",
      role: "assistant",
      thinkingDuration: 2,
      blocks: [
        searchUnit.call,
        searchUnit.result,
        fetchDoneUnit.call,
        fetchDoneUnit.result,
        { type: "thinking", reasoning: "Synthesizing answer." },
      ],
    };
    const doneSeriesBlock = {
      kind: "series",
      id: "series_talk_2",
      msg: doneMsg,
      extras: [],
      units: [searchUnit, fetchDoneUnit],
      entries: [
        { kind: "tools", id: "m_talk_2:tools0", msg: doneMsg, units: [searchUnit, fetchDoneUnit] },
        { kind: "thinking", id: "m_talk_2:t1", msg: doneMsg, nth: 0, isNewest: true, block: doneMsg.blocks[4] },
      ],
    };
    const talkDoneHtml = renderAssistantTurnSsr(doneSeriesBlock, {
      status: "idle",
      session: { id: "s_talk", options: { mode: "talk" } },
    });
    expect(talkDoneHtml).toContain('aria-expanded="false"');
    expect(stripHtmlVisibleText(talkDoneHtml)).toContain("Fetched docs.solidjs.com");
    expect(stripHtmlVisibleText(talkDoneHtml)).not.toContain("Thought 2s");

    // 4. Agentic mode remains unchanged: expanded while running with bucketed specialTitle
    const agenticRunningHtml = renderAssistantTurnSsr(seriesBlock, {
      status: "running",
      session: { id: "s_build", options: { mode: "agentic" } },
      toolStarts: { [fetchUnit.call!.toolId!]: Date.now() },
    });
    expect(agenticRunningHtml).not.toContain("data-talk-aggregate");
    expect(agenticRunningHtml).toContain('aria-expanded="true"');
    expect(stripHtmlVisibleText(agenticRunningHtml)).toContain("Ran 1 web search · Fetched 1 page");
    expect(agenticRunningHtml).toContain("data-thinking-row");
  });

  test("ToolWidgetBodies parses and renders LINT OK — INTERACTIVE WARNINGS from both structured details and WAL text fallback", () => {
    // 1. Structured details.lint.warnings on widget_lint
    const structuredLintHtml = renderToolBodySsr(
      mkUnit(
        "widget_lint",
        { id: "arcade-racer" },
        {
          text: "LINT OK — INTERACTIVE WARNINGS: arcade-racer (28ms)\n- Pause button did not freeze animation\n",
          details: {
            id: "arcade-racer",
            lint_ok: true,
            lint: {
              ok: true,
              durationMs: 28,
              warnings: ["Pause button did not freeze animation"],
            },
          },
        },
      ),
      { running: false, active: false },
    );
    expect(structuredLintHtml).toContain("bg-warning-subtle");
    expect(structuredLintHtml).toContain("text-warning");
    expect(stripHtmlVisibleText(structuredLintHtml)).toContain("1 warning");
    expect(stripHtmlVisibleText(structuredLintHtml)).toContain("28ms");
    expect(stripHtmlVisibleText(structuredLintHtml)).toContain("Pause button did not freeze animation");
    expect(stripHtmlVisibleText(structuredLintHtml)).not.toContain("Compiled and verified.");

    // 2. Plain-text WAL fallback without details on widget_lint
    const walLintHtml = renderToolBodySsr(
      mkUnit(
        "widget_lint",
        { id: "arcade-racer" },
        {
          text: [
            "LINT OK — INTERACTIVE WARNINGS: arcade-racer (45ms)",
            "- Pause button did not freeze animation",
            "- Reset button did not clear score",
            "Fix these functional/interactive warnings in ONE targeted widget_edit call (no extra polish loops), then reply.",
          ].join("\n"),
        },
      ),
      { running: false, active: false },
    );
    expect(walLintHtml).toContain("bg-warning-subtle");
    expect(walLintHtml).toContain("text-warning");
    expect(stripHtmlVisibleText(walLintHtml)).toContain("2 warnings");
    expect(stripHtmlVisibleText(walLintHtml)).toContain("45ms");
    expect(stripHtmlVisibleText(walLintHtml)).toContain("Pause button did not freeze animation");
    expect(stripHtmlVisibleText(walLintHtml)).toContain("Reset button did not clear score");
    expect(stripHtmlVisibleText(walLintHtml)).not.toContain("ONE targeted widget_edit call");
    expect(stripHtmlVisibleText(walLintHtml)).not.toContain("Compiled and verified.");

    // 3. widget_set with INTERACTIVE WARNINGS in WAL text fallback: renders warning badge + findings and never treats lint report as TSX source
    const setWarnHtml = renderToolBodySsr(
      mkUnit(
        "widget_set",
        { id: "arcade-racer", src_file: "racer.tsx" },
        {
          text: "LINT OK — INTERACTIVE WARNINGS: arcade-racer (31ms)\n- Slider did not update readout\n",
        },
      ),
      { running: false, active: false },
    );
    expect(setWarnHtml).toContain("bg-warning-subtle");
    expect(setWarnHtml).toContain("text-warning");
    expect(stripHtmlVisibleText(setWarnHtml)).toContain("lint ok · 1 warning · 31ms");
    expect(stripHtmlVisibleText(setWarnHtml)).toContain("Slider did not update readout");
    expect(stripHtmlVisibleText(setWarnHtml)).toContain("Imported widget source from racer.tsx");
    expect(setWarnHtml).not.toContain("LINT OK — INTERACTIVE WARNINGS");

    // 4. Post-reload widget_edit with LINT OK — INTERACTIVE WARNINGS: synthesizes edit diff from args
    //    AND renders WidgetLintFindings warnings alongside it (never rendering raw lint lines in DiffView).
    const editWarnHtml = renderToolBodySsr(
      mkUnit(
        "widget_edit",
        {
          id: "arcade-racer",
          edits: [{ old_text: "const paused = false;", new_text: "const paused = true;\nconst frozen = true;" }],
        },
        {
          text: [
            "LINT OK — INTERACTIVE WARNINGS: arcade-racer (27ms)",
            "- Pause button did not freeze animation",
            "- Reset button did not clear score",
            "Fix these functional/interactive warnings in ONE targeted widget_edit call (no extra polish loops), then reply.",
          ].join("\n"),
        },
      ),
      { running: false, active: false },
    );
    expect(editWarnHtml).toContain("bg-warning-subtle");
    expect(editWarnHtml).toContain("text-warning");
    expect(stripHtmlVisibleText(editWarnHtml)).toContain("Pause button did not freeze animation");
    expect(stripHtmlVisibleText(editWarnHtml)).toContain("Reset button did not clear score");
    expect(editWarnHtml).toContain("rc-diff-word-add");
    expect(editWarnHtml.replace(/<[^>]+>/g, "")).toContain("const paused = true;");
    expect(editWarnHtml.replace(/<[^>]+>/g, "")).toContain("const frozen = true;");
    expect(editWarnHtml).not.toContain("LINT OK — INTERACTIVE WARNINGS");
    expect(editWarnHtml).not.toContain("Fix these functional/interactive warnings");
    expect(editWarnHtml).not.toContain("ONE targeted widget_edit call");

    // 5. Post-reload widget_edit with clean LINT OK + DONE steering directive synthesizes diff cleanly
    //    without rendering DONE directive or lint text in DiffView.
    const editOkHtml = renderToolBodySsr(
      mkUnit(
        "widget_edit",
        {
          id: "arcade-racer",
          edits: [{ old_text: "const speed = 1;", new_text: "const speed = 2;" }],
        },
        {
          text: "LINT OK: arcade-racer (12ms)\nDONE: widget arcade-racer compiled and passed live render lint. Do NOT call widget_set again.\n",
        },
      ),
      { running: false, active: false },
    );
    expect(editOkHtml).toContain("rc-diff-word-add");
    expect(editOkHtml.replace(/<[^>]+>/g, "")).toContain("const speed = 2;");
    expect(editOkHtml).not.toContain("LINT OK:");
    expect(editOkHtml).not.toContain("DONE: widget");
    expect(editOkHtml).not.toContain("Do NOT call widget_set");

    // 6. Post-reload widget_edit with LINT FAILED renders WidgetLintFindings error alongside synthesized diff.
    const editFailHtml = renderToolBodySsr(
      mkUnit(
        "widget_edit",
        {
          id: "arcade-racer",
          edits: [{ old_text: "const x = 1;", new_text: "const x = ;" }],
        },
        {
          text: "[compile] line 4: Unexpected token\nLINT FAILED: arcade-racer (1 error(s))\n",
        },
      ),
      { running: false, active: false },
    );
    expect(editFailHtml).toContain("bg-danger-subtle");
    expect(stripHtmlVisibleText(editFailHtml)).toContain("compile");
    expect(stripHtmlVisibleText(editFailHtml)).toContain("L4");
    expect(stripHtmlVisibleText(editFailHtml)).toContain("Unexpected token");
    expect(editFailHtml.replace(/<[^>]+>/g, "")).toContain("const x = ;");
    expect(editFailHtml).not.toContain("LINT FAILED:");

    // 7. Post-reload widget_set with clean LINT OK + DONE directive strips directive (never renders CodeBlock for directive).
    const setDoneHtml = renderToolBodySsr(
      mkUnit(
        "widget_set",
        { id: "revenue-chart", src_file: "revenue.tsx" },
        {
          text: "LINT OK: revenue-chart (10ms)\nDONE: widget revenue-chart compiled and passed live render lint. Do NOT call widget_set, widget_edit, widget_read, or widget_lint again in this turn — mount it right at the top of your reply with a generative_ui fence (widget_id: revenue-chart) and answer the user now.\n",
        },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(setDoneHtml)).toContain("lint ok · 10ms");
    expect(stripHtmlVisibleText(setDoneHtml)).toContain("Imported widget source from revenue.tsx");
    expect(setDoneHtml).not.toContain("DONE: widget");
    expect(setDoneHtml).not.toContain("Do NOT call widget_set");
    expect(setDoneHtml).not.toContain("lint-frame");
    expect(setDoneHtml).not.toContain("<pre");

    // 8. Post-reload widget_set with bare `lint skipped` + `Mount in your reply...` directive strips directive cleanly.
    const setSkippedBareHtml = renderToolBodySsr(
      mkUnit(
        "widget_set",
        { id: "revenue-chart", src_file: "revenue.tsx" },
        {
          text: "lint skipped\nMount in your reply with a generative_ui fence (widget_id: revenue-chart).\n",
        },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(setSkippedBareHtml)).toContain("lint skipped");
    expect(stripHtmlVisibleText(setSkippedBareHtml)).toContain("Imported widget source from revenue.tsx");
    expect(setSkippedBareHtml).not.toContain("Mount in your reply");
    expect(setSkippedBareHtml).not.toContain("generative_ui fence");
    expect(setSkippedBareHtml).not.toContain("<pre");

    // 9. Post-reload widget_set with full daemon `lint skipped (no gateway linter): id` + `widget saved but NOT validated` + `Mount...`
    const setSkippedFullHtml = renderToolBodySsr(
      mkUnit(
        "widget_set",
        { id: "revenue-chart", content: "export default function App() { return <div />; }" },
        {
          text: "lint skipped (no gateway linter): revenue-chart\nwidget saved but NOT validated\nMount in your reply with a generative_ui fence (widget_id: revenue-chart).\n",
        },
      ),
      { running: false, active: false },
    );
    expect(stripHtmlVisibleText(setSkippedFullHtml)).toContain("lint skipped");
    expect(setSkippedFullHtml).toContain("export default function App()");
    expect(setSkippedFullHtml).not.toContain("Mount in your reply");
    expect(setSkippedFullHtml).not.toContain("widget saved but NOT validated");
    expect(setSkippedFullHtml).not.toContain("lint-frame");
  });
});
