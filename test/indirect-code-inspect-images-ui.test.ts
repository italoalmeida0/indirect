import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { beforeAll, describe, expect, test } from "bun:test";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRoot } from "solid-js";
import iconifyPlugin from "../plugins/iconify-solid-plugin";
import solidPlugin from "../plugins/solid-plugin";
import { useToolUnitModel } from "../web/src/indirect-code/components/tool/toolUnitModel";
import type { TranscriptRenderCtx } from "../web/src/indirect-code/components/TranscriptBlocks";
import {
  formatInspectImagesSummaryStat,
  latestReadProgress,
  latestToolProgress,
  parseInspectImagesView,
  toolSummary,
} from "../web/src/indirect-code/transcript";
import { normalizeSessionMessages } from "../web/src/indirect-code/transcript/updaters";
import type { ToolUnit } from "../web/src/indirect-code/types";
import { elapsedLabel } from "../web/src/indirect-code/utils/format";
import { specialTitle } from "../web/src/indirect-code/utils/titles";
import {
  DAEMON_BUILTIN_TOOLS,
  isDaemonBuiltinTool,
  toolCatOf,
} from "../web/src/indirect-code/utils/tools";

function makeStubRenderCtx(overrides: Partial<TranscriptRenderCtx> = {}): TranscriptRenderCtx {
  return {
    renderBlocks: () => [],
    sessionStatus: () => "idle",
    isPinned: () => true,
    messages: () => [],
    thinkingStart: () => null,
    thinkingElapsed: () => 0,
    toolProgress: () => ({}),
    elapsedLabel,
    specialProgress: () => ({}),
    thinkingIndex: () => 0,
    verboseChat: () => true,
    hideToolMessages: () => false,
    setPreviewFile: () => {},
    turnClock: () => 0,
    toolStarts: () => ({}),
    activeSession: () => undefined,
    pendingApproval: () => null,
    projects: () => [],
    backgroundJobs: () => [],
    bgOutput: () => ({}),
    bgClock: () => 0,
    ...overrides,
  } as TranscriptRenderCtx;
}

function mkInspectImagesUnit(
  args: Record<string, unknown>,
  result?: { text?: string; details?: Record<string, unknown>; isError?: boolean; durationMs?: number },
): ToolUnit {
  return {
    id: "id_inspect_images",
    call: {
      type: "tool_call",
      toolId: "id_inspect_images",
      toolName: "inspect_images",
      toolArgs: JSON.stringify(args),
    },
    ...(result
      ? {
          result: {
            type: "tool_result",
            toolId: "id_inspect_images",
            toolResult: result.text ?? "",
            ...(result.details ? { toolDetails: result.details } : {}),
            ...(result.isError ? { isError: true } : {}),
            ...(result.durationMs !== undefined ? { toolDurationMs: result.durationMs } : {}),
          },
        }
      : {}),
  };
}

describe("inspect_images builtin registration & toolSummary formatting", () => {
  const sampleReport = [
    "## Findings",
    "",
    "- **screen-04.png**: Overlapping header label at 375px viewport.",
    "- **screen-19.png**: Modal close icon clips against the top border.",
  ].join("\n");

  test("registers inspect_images as a daemon builtin with non-generic specialTitle", () => {
    expect(DAEMON_BUILTIN_TOOLS).toContain("inspect_images");
    expect(isDaemonBuiltinTool("inspect_images")).toBe(true);
    expect(toolCatOf("inspect_images")).toBe("other");
    expect(specialTitle([mkInspectImagesUnit({ prompt: "Check layout" })])).toBe("Inspected images");
    expect(
      specialTitle([
        mkInspectImagesUnit({ prompt: "Check light theme" }),
        mkInspectImagesUnit({ prompt: "Check dark theme" }),
      ]),
    ).toBe("Inspected images (2)");
  });

  test("formats running, live completed, single-batch, singular, fallback target, and error states", () => {
    // Running (pending result) -> trimmed prompt, no stat
    expect(
      toolSummary(
        mkInspectImagesUnit({
          prompt: "  Find visual regressions\n  across checkout screenshots  ",
          glob: "screenshots/*.png",
        }),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspecting images",
      target: "Find visual regressions across checkout screenshots",
    });

    // Multi-batch live details -> "24 images · 2 batches"
    expect(
      toolSummary(
        mkInspectImagesUnit(
          { prompt: "Check mobile spacing issues", glob: "qa/**/*.png", contact_sheet: true },
          {
            text: sampleReport,
            details: {
              kind: "inspect_images",
              images_count: 24,
              batches: 2,
              contact_sheets: 2,
              prompt: "Check mobile spacing issues",
            },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Check mobile spacing issues",
      stat: "24 images · 2 batches",
    });

    // Single-batch live details -> omits redundant "1 batch"
    expect(
      toolSummary(
        mkInspectImagesUnit(
          { prompt: "Verify dark theme contrast", paths: ["a.png", "b.png"] },
          {
            text: sampleReport,
            details: {
              kind: "inspect_images",
              images_count: 8,
              batches: 1,
            },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Verify dark theme contrast",
      stat: "8 images",
    });

    // Singular image count -> "1 image"
    expect(
      toolSummary(
        mkInspectImagesUnit(
          { prompt: "Read error toast", paths: ["screenshots/toast.png"] },
          {
            text: sampleReport,
            details: { kind: "inspect_images", images_count: 1, batches: 1 },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Read error toast",
      stat: "1 image",
    });

    // Long prompt truncation (> 90 chars)
    const longPrompt = "A".repeat(110);
    expect(toolSummary(mkInspectImagesUnit({ prompt: longPrompt }))).toEqual({
      icon: "iconoven:images",
      verb: "Inspecting images",
      target: `${"A".repeat(90)}…`,
    });

    // Target fallbacks when prompt is empty/missing
    expect(toolSummary(mkInspectImagesUnit({ glob: "captures/*.webp" })).target).toBe("captures/*.webp");
    expect(toolSummary(mkInspectImagesUnit({ paths: ["captures/hero.png"] })).target).toBe("hero.png");
    expect(
      toolSummary(mkInspectImagesUnit({ paths: ["captures/1.png", "captures/2.png", "captures/3.png"] })).target,
    ).toBe("3 paths");
    expect(toolSummary(mkInspectImagesUnit({})).target).toBe("images");

    // Error -> omits stat
    expect(
      toolSummary(
        mkInspectImagesUnit(
          { prompt: "Check missing folder", glob: "missing/*.png" },
          {
            text: '<tool_result type="error">No images matched glob "missing/*.png"</tool_result>',
            isError: true,
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Check missing folder",
    });
  });

  test("preserves summary stat and Markdown body across WAL-reloaded <tool_result> envelopes and normalizeSessionMessages", () => {
    const rawWalEnvelope =
      `<tool_result type="ok" format="inspect_images" images="24" batches="2">${sampleReport}</tool_result>`;

    expect(
      toolSummary(
        mkInspectImagesUnit({ prompt: "Find broken cards" }, { text: rawWalEnvelope }),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Find broken cards",
      stat: "24 images · 2 batches",
    });

    const singleBatchWal =
      `<tool_result type="ok" format="inspect_images" images="6" batches="1">${sampleReport}</tool_result>`;
    expect(
      toolSummary(
        mkInspectImagesUnit({ prompt: "Audit header icons" }, { text: singleBatchWal }),
      ),
    ).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Audit header icons",
      stat: "6 images",
    });

    // Full wire reload path via normalizeSessionMessages
    const reloadedMsgs = normalizeSessionMessages([
      {
        id: "a_img_wal",
        role: "assistant",
        content: [
          {
            id: "call_img_wal",
            name: "inspect_images",
            arguments: {
              prompt: "Audit every modal screenshot for clipped text",
              glob: "qa/modals/*.png",
              contact_sheet: true,
            },
          },
        ],
      },
      {
        id: "t_img_wal",
        role: "tool",
        content: [
          {
            call_id: "call_img_wal",
            content: [
              {
                text: `<tool_result type="ok" format="inspect_images" images="24" batches="2" duration="4.8s">${sampleReport}</tool_result>`,
              },
            ],
          },
        ],
      },
    ]);

    const reloadedUnit: ToolUnit = {
      id: "call_img_wal",
      call: reloadedMsgs[0]!.blocks[0],
      result: reloadedMsgs[0]!.blocks[1],
    };
    expect(toolSummary(reloadedUnit)).toEqual({
      icon: "iconoven:images",
      verb: "Inspected images",
      target: "Audit every modal screenshot for clipped text",
      stat: "24 images · 2 batches",
    });

    const parsed = parseInspectImagesView(
      { prompt: "Audit every modal screenshot for clipped text", glob: "qa/modals/*.png" },
      reloadedUnit.result?.toolResult || "",
      reloadedUnit.result?.toolDetails,
    );
    expect(parsed.imagesCount).toBe(24);
    expect(parsed.batches).toBe(2);
    expect(parsed.report).toBe(sampleReport);
    expect(formatInspectImagesSummaryStat(reloadedUnit.result?.toolDetails)).toBe("24 images · 2 batches");
  });
});

describe("latestToolProgress & useToolUnitModel integration", () => {
  test("extracts latest inspect_images status from single, concatenated, newline-delimited, and heartbeat chunks", () => {
    expect(latestToolProgress(undefined)).toBe("");
    expect(latestToolProgress("")).toBe("");
    expect(latestToolProgress("   \n\t  ")).toBe("");

    expect(latestToolProgress("Inspecting 24 images · batch 1/2")).toBe(
      "Inspecting 24 images · batch 1/2",
    );

    // Concatenated without newline + empty heartbeats
    const concatenated =
      "Inspecting 24 images · batch 1/2" +
      "" +
      "Inspecting 24 images · batch 2/2" +
      "" +
      "Inspecting 24 images · synthesizing" +
      "";
    expect(latestToolProgress(concatenated)).toBe("Inspecting 24 images · synthesizing");

    // Newline-delimited with blank heartbeat lines
    expect(
      latestToolProgress(
        "Inspecting 24 images · batch 1/2\n\nInspecting 24 images · batch 2/2\n   \nInspecting 24 images · synthesizing\n",
      ),
    ).toBe("Inspecting 24 images · synthesizing");

    // Singular image status
    expect(
      latestToolProgress("Inspecting 1 image · preparingInspecting 1 image · analyzing"),
    ).toBe("Inspecting 1 image · analyzing");

    // Generic newline fallback
    expect(latestToolProgress("Loading contact sheets…\nSynthesizing report…\n")).toBe(
      "Synthesizing report…",
    );

    // Preserves PDF progress parsing
    expect(
      latestReadProgress("PDF · rendering 1/48PDF · transcribing 13-18/48"),
    ).toBe("PDF · transcribing 13-18/48");
    expect(
      latestToolProgress("PDF · rendering 1/48PDF · transcribing 13-18/48"),
    ).toBe("PDF · transcribing 13-18/48");
  });

  test("useToolUnitModel surfaces live progress, completion stat, and header duration without duplicate footer", () => {
    createRoot((dispose) => {
      const runningUnit = mkInspectImagesUnit({ prompt: "Check responsive breakpoints" });
      const liveCtx = makeStubRenderCtx({
        toolProgress: () => ({
          id_inspect_images:
            "Inspecting 24 images · batch 1/2Inspecting 24 images · batch 2/2Inspecting 24 images · synthesizing",
        }),
      });
      const liveModel = useToolUnitModel(liveCtx, "m1", runningUnit, 0, () => true, () => true);
      expect(liveModel.name()).toBe("inspect_images");
      expect(latestToolProgress(liveModel.prog())).toBe("Inspecting 24 images · synthesizing");
      expect(liveModel.sum()).toEqual({
        icon: "iconoven:images",
        verb: "Inspecting images",
        target: "Check responsive breakpoints",
      });

      const doneUnit = mkInspectImagesUnit(
        { prompt: "Check responsive breakpoints" },
        {
          text: '<tool_result type="ok" format="inspect_images" images="24" batches="2" duration="5.4s">## Summary\nAll clean.</tool_result>',
          durationMs: 5400,
        },
      );
      const doneModel = useToolUnitModel(makeStubRenderCtx(), "m1", doneUnit, 0, () => false, () => false);
      expect(doneModel.sum()).toEqual({
        icon: "iconoven:images",
        verb: "Inspected images",
        target: "Check responsive breakpoints",
        stat: "24 images · 2 batches",
      });
      expect(doneModel.elapsed()).toBeTruthy();
      expect(doneModel.footer().some((f) => /^Took\s+/i.test(f.label))).toBe(false);
      dispose();
    });
  });

  test("ToolUnitHeader and ToolContextBodies expose inspect_images hooks and compile cleanly", async () => {
    const repoRoot = path.join(import.meta.dir, "..");
    const headerSrc = readFileSync(
      path.join(repoRoot, "web/src/indirect-code/components/tool/ToolUnitHeader.tsx"),
      "utf8",
    );
    const contextBodiesSrc = readFileSync(
      path.join(repoRoot, "web/src/indirect-code/components/tool/ToolContextBodies.tsx"),
      "utf8",
    );
    expect(headerSrc).toContain("data-inspect-images-progress");
    expect(headerSrc).toContain("latestToolProgress");
    expect(contextBodiesSrc).toContain('data-tool-context="inspect-images"');

    const bundle = await Bun.build({
      entrypoints: [
        fileURLToPath(
          new URL("../web/src/indirect-code/components/tool/ToolUnitHeader.tsx", import.meta.url),
        ),
        fileURLToPath(
          new URL("../web/src/indirect-code/components/tool/ToolBody.tsx", import.meta.url),
        ),
      ],
      target: "browser",
      plugins: [iconifyPlugin, solidPlugin],
    });
    if (!bundle.success) {
      throw new Error(bundle.logs.map(String).join("\n"));
    }
    expect(bundle.outputs.length).toBeGreaterThanOrEqual(2);
  });
});

describe("SSR <ToolUnitHeader> & <ToolBody> rendering for inspect_images", () => {
  let renderHeaderSsr!: (
    u: ToolUnit,
    opts: { running: boolean; active: boolean; progress?: Record<string, string> },
  ) => string;
  let renderBodySsr!: (
    u: ToolUnit,
    opts: { running: boolean; active: boolean; progress?: Record<string, string> },
  ) => string;

  beforeAll(async () => {
    const toolDir = path.join(process.cwd(), "web", "src", "indirect-code", "components", "tool");
    const virtualEntryPath = path.join(toolDir, "__inspect_images_ssr_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js", "solid-js/web", "highlight.js", "katex"],
      plugins: [
        {
          name: "inspect-images-ssr-plugin",
          setup(build) {
            build.onResolve({ filter: /__inspect_images_ssr_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            build.onLoad({ filter: /__inspect_images_ssr_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { ToolUnitHeader } from "./ToolUnitHeader";
                import { ToolBody } from "./ToolBody";
                import { useToolUnitModel } from "./toolUnitModel";

                function makeCtx(opts) {
                  return {
                    toolProgress: () => opts.progress ?? {},
                    toolTick: () => 0,
                    toolStarts: () => ({}),
                    turnClock: () => 0,
                    elapsedLabel: () => "",
                    backgroundJobs: () => [],
                    bgOutput: () => ({}),
                    bgClock: () => 0,
                    activeSession: () => ({ cwd: "/repo" }),
                    projects: () => [],
                    pendingApproval: () => null,
                    pendingQuestion: () => null,
                    cancelBgJob: () => {},
                    openFile: () => {},
                  };
                }

                export function renderHeaderSsr(u, opts) {
                  const ctx = makeCtx(opts);
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_img_hdr", u, 0, () => opts.running, () => opts.active);
                    return <ToolUnitHeader ctx={ctx} msgId="msg_img_hdr" u={u} m={m} running={opts.running} active={opts.active} />;
                  });
                }

                export function renderBodySsr(u, opts) {
                  const ctx = makeCtx(opts);
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_img_body", u, 0, () => opts.running, () => opts.active);
                    return <ToolBody ctx={ctx} msgId="msg_img_body" u={u} m={m} running={opts.running} active={opts.active} />;
                  });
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
              if (
                args.path.endsWith("__inspect_images_ssr_entry__.tsx") ||
                args.path.endsWith("TarnavMarkdown.tsx")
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
      throw new Error(`Failed to bundle SSR inspect_images harness: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(`data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`);
    renderHeaderSsr = mod.renderHeaderSsr;
    renderBodySsr = mod.renderBodySsr;
  });

  test("renders live inspect_images progress pill while running and hides it on empty/inactive/finished states", () => {
    const runningInspect = mkInspectImagesUnit({
      prompt: "Find layout overlap in checkout captures",
      glob: "captures/*.png",
    });

    // Running + active + concatenated progress -> shows latest progress pill
    const htmlLive = renderHeaderSsr(runningInspect, {
      running: true,
      active: true,
      progress: {
        id_inspect_images:
          "Inspecting 24 images · batch 1/2Inspecting 24 images · synthesizing",
      },
    });
    expect(htmlLive).toContain("data-inspect-images-progress");
    expect(htmlLive).toContain("Inspecting 24 images · synthesizing");
    expect(htmlLive).toContain("Inspecting images");
    expect(htmlLive).toContain("Find layout overlap in checkout captures");
    expect(htmlLive).not.toContain("data-read-progress");
    expect(htmlLive).not.toContain("data-explore-step");

    // Empty heartbeat progress -> no empty pill rendered
    const htmlHeartbeat = renderHeaderSsr(runningInspect, {
      running: true,
      active: true,
      progress: { id_inspect_images: "" },
    });
    expect(htmlHeartbeat).not.toContain("data-inspect-images-progress");

    // Inactive / stopped turn -> pill hidden even if progress buffer lingers
    const htmlInactive = renderHeaderSsr(runningInspect, {
      running: false,
      active: false,
      progress: { id_inspect_images: "Inspecting 24 images · batch 1/2" },
    });
    expect(htmlInactive).not.toContain("data-inspect-images-progress");

    // Completed live -> renders stat summary, hides progress pill
    const doneLive = mkInspectImagesUnit(
      { prompt: "Find layout overlap in checkout captures" },
      {
        text: "## Findings\n- All screens passed.",
        details: {
          kind: "inspect_images",
          images_count: 24,
          batches: 2,
          contact_sheets: 2,
        },
      },
    );
    const htmlDone = renderHeaderSsr(doneLive, {
      running: true,
      active: true,
      progress: { id_inspect_images: "Inspecting 24 images · synthesizing" },
    });
    expect(htmlDone).not.toContain("data-inspect-images-progress");
    expect(htmlDone).toContain("Inspected images");
    expect(htmlDone).toContain("24 images · 2 batches");

    // Completed WAL reload (attrs only, no toolDetails) -> renders stat summary
    const doneWal = mkInspectImagesUnit(
      { prompt: "Find layout overlap in checkout captures" },
      {
        text: '<tool_result type="ok" format="inspect_images" images="18" batches="2">## Findings\nOK</tool_result>',
      },
    );
    const htmlWal = renderHeaderSsr(doneWal, { running: false, active: false });
    expect(htmlWal).toContain("Inspected images");
    expect(htmlWal).toContain("18 images · 2 batches");
  });

  test("renders readable Markdown body with metadata chips, overflow path badge, live progress, and error state", () => {
    // Completed live with Markdown report, glob, >6 paths, and contact_sheets chip
    const manyPaths = Array.from({ length: 8 }, (_, i) => `qa/shot-${i + 1}.png`);
    const doneUnit = mkInspectImagesUnit(
      {
        prompt: "Identify misaligned badges across all views",
        glob: "qa/shot-*.png",
        paths: manyPaths,
        contact_sheet: true,
      },
      {
        text: "## Visual Audit\n\n- **shot-3.png**: Badge overflows right edge.\n- `shot-7.png`: Clean alignment.",
        details: {
          kind: "inspect_images",
          images_count: 24,
          batches: 2,
          contact_sheets: 2,
        },
      },
    );
    const htmlDoneBody = renderBodySsr(doneUnit, { running: false, active: false });
    expect(htmlDoneBody).toContain('data-tool-context="inspect-images"');
    expect(htmlDoneBody).toContain("rc-markdown");
    expect(htmlDoneBody).toContain("Visual Audit");
    expect(htmlDoneBody).toContain("shot-3.png");
    expect(htmlDoneBody).toContain("24 images · 2 batches");
    expect(htmlDoneBody).toContain("2 contact sheets");
    expect(htmlDoneBody).toContain("qa/shot-*.png");
    expect(htmlDoneBody).toContain("+2 more");
    // Must not fall through to the generic fallback CodeBlock
    expect(htmlDoneBody).not.toContain('class="tok"');

    // Completed WAL reload (attrs only, no toolDetails) -> renders Markdown body, stat, and contact_sheets chip
    const walBody = renderBodySsr(
      mkInspectImagesUnit(
        { prompt: "Compare desktop and mobile headers", glob: "qa/*.png" },
        {
          text: '<tool_result type="ok" format="inspect_images" images="18" batches="2" contact_sheets="2">## WAL Report\n- No regressions.</tool_result>',
        },
      ),
      { running: false, active: false },
    );
    expect(walBody).toContain('data-tool-context="inspect-images"');
    expect(walBody).toContain('data-ssr-markdown="no-nested-scroll"');
    expect(walBody).toContain("WAL Report");
    expect(walBody).toContain("18 images · 2 batches");
    expect(walBody).toContain("2 contact sheets");

    // Running body shows latest live progress
    const runningBody = renderBodySsr(
      mkInspectImagesUnit({ prompt: "Check screenshots" }),
      {
        running: true,
        active: true,
        progress: { id_inspect_images: "Inspecting 24 images · batch 1/2" },
      },
    );
    expect(runningBody).toContain("Inspecting 24 images · batch 1/2");

    // Stopped without result shows clean fallback
    const stoppedBody = renderBodySsr(
      mkInspectImagesUnit({ prompt: "Check screenshots" }),
      { running: false, active: false },
    );
    expect(stoppedBody).toContain("Image inspection did not complete.");

    // Error state shows error text cleanly
    const errorBody = renderBodySsr(
      mkInspectImagesUnit(
        { prompt: "Check screenshots" },
        { text: '<tool_result type="error">Vision model unavailable</tool_result>', isError: true },
      ),
      { running: false, active: false },
    );
    expect(errorBody).toContain("Vision model unavailable");
  });
});
