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
import { latestReadProgress, toolSummary } from "../web/src/indirect-code/transcript";
import { normalizeSessionMessages } from "../web/src/indirect-code/transcript/updaters";
import type { ToolUnit } from "../web/src/indirect-code/types";
import { elapsedLabel } from "../web/src/indirect-code/utils/format";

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

function mkReadUnit(
  args: Record<string, unknown>,
  result?: { text?: string; details?: Record<string, unknown>; isError?: boolean },
): ToolUnit {
  return {
    id: "id_read_pdf",
    call: {
      type: "tool_call",
      toolId: "id_read_pdf",
      toolName: "read",
      toolArgs: JSON.stringify(args),
    },
    ...(result
      ? {
          result: {
            type: "tool_result",
            toolId: "id_read_pdf",
            toolResult: result.text ?? "",
            ...(result.details ? { toolDetails: result.details } : {}),
            ...(result.isError ? { isError: true } : {}),
          },
        }
      : {}),
  };
}

describe("PDF ingestion read toolSummary formatting", () => {
  const samplePdfBody = [
    "PDF ingested (14 pages, mode: vision, cache: hit)",
    "Cache dir: /home/dev/.indirect/pdf_cache/abc123",
    "Files:",
    "- index.md",
    "- content.md",
  ].join("\n");

  test("formats live details.kind === 'pdf_ingest' across all mode and cache states without #L ranges", () => {
    // Running (pending result) -> clean filename, no #L range, no stat
    expect(toolSummary(mkReadUnit({ path: "docs/Desafio-MighT-Briefing-PT.pdf" }))).toEqual({
      icon: "iconoven:file-text",
      verb: "Reading",
      target: "Desafio-MighT-Briefing-PT.pdf",
    });

    // vision + hit -> "14 pages · vision · cached"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/Desafio-MighT-Briefing-PT.pdf" },
          {
            text: samplePdfBody,
            details: {
              kind: "pdf_ingest",
              pages: 14,
              mode: "vision",
              cache: "hit",
              cache_dir: "/home/dev/.indirect/pdf_cache/abc123",
            },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "Desafio-MighT-Briefing-PT.pdf",
      stat: "14 pages · vision · cached",
    });

    // vision + miss -> "14 pages · vision"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "vision", cache: "miss" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · vision",
    });

    // vision + upgraded -> "14 pages · vision · upgraded"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "vision", cache: "upgraded" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · vision · upgraded",
    });

    // vision + coalesced -> "14 pages · vision · shared"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "vision", cache: "coalesced" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · vision · shared",
    });

    // text + coalesced -> "14 pages · text · shared"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "text", cache: "coalesced" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · text · shared",
    });

    // text + hit -> "14 pages · text · cached"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "text", cache: "hit" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · text · cached",
    });

    // text + miss -> "14 pages · text"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/spec.pdf" },
          {
            text: samplePdfBody,
            details: { kind: "pdf_ingest", pages: 14, mode: "text", cache: "miss" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "spec.pdf",
      stat: "14 pages · text",
    });

    // Singular page count -> "1 page · vision"
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/invoice.pdf" },
          {
            text: "one-page pdf summary\nline 2\nline 3",
            details: { kind: "pdf_ingest", pages: 1, mode: "vision", cache: "miss" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "invoice.pdf",
      stat: "1 page · vision",
    });

    // Minimal details with missing optional fields -> still omits #L1-N
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/minimal.pdf", offset: 1, limit: 50 },
          {
            text: "line 1\nline 2\nline 3",
            details: { kind: "pdf_ingest" },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "minimal.pdf",
    });

    // Error reading a PDF -> keeps clean filename without fake stats or #L range
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/huge.pdf" },
          {
            text: '<tool_result type="error">docs/huge.pdf exceeds 250 MiB PDF limit</tool_result>',
            isError: true,
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "huge.pdf",
    });
  });

  test("preserves PDF ingestion summary across WAL-reloaded <tool_result> envelopes and normalizeSessionMessages", () => {
    const rawWalEnvelope =
      `<tool_result type="ok" format="pdf" mode="vision" cache="hit" pages="48" sha256="deadbeef" cache_dir="/tmp/pdf_cache/deadbeef">` +
      `${samplePdfBody}</tool_result>`;

    expect(
      toolSummary(mkReadUnit({ path: "reports/annual-2026.pdf" }, { text: rawWalEnvelope })),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "annual-2026.pdf",
      stat: "48 pages · vision · cached",
    });

    const rawWalCoalesced =
      `<tool_result type="ok" format="pdf" mode="vision" cache="coalesced" pages="48" sha256="deadbeef" cache_dir="/tmp/pdf_cache/deadbeef">` +
      `${samplePdfBody}</tool_result>`;
    expect(
      toolSummary(mkReadUnit({ path: "reports/annual-2026.pdf" }, { text: rawWalCoalesced })),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "annual-2026.pdf",
      stat: "48 pages · vision · shared",
    });

    // Hydrated through normalizeSessionMessages (wire reload path)
    const reloadedMsgs = normalizeSessionMessages([
      {
        id: "a_pdf",
        role: "assistant",
        content: [
          {
            id: "call_pdf_wal",
            name: "read",
            arguments: { path: "reports/annual-2026.pdf" },
          },
        ],
      },
      {
        id: "t_pdf",
        role: "tool",
        content: [
          {
            call_id: "call_pdf_wal",
            content: [
              {
                text: `<tool_result type="ok" format="pdf" mode="vision" cache="upgraded" pages="48" sha256="deadbeef">${samplePdfBody}</tool_result>`,
              },
            ],
          },
        ],
      },
    ]);
    const reloadedUnit: ToolUnit = {
      id: "call_pdf_wal",
      call: reloadedMsgs[0]!.blocks[0],
      result: reloadedMsgs[0]!.blocks[1],
    };
    expect(toolSummary(reloadedUnit)).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "annual-2026.pdf",
      stat: "48 pages · vision · upgraded",
    });
  });

  test("leaves standard text, paginated, image, and legacy browser-converted read formatting untouched", () => {
    // Plain text file -> #L1-N line range
    expect(
      toolSummary(
        mkReadUnit(
          { path: "src/app.ts" },
          { text: "const a = 1;\nconst b = 2;\nconst c = 3;\n" },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "app.ts#L1-3",
    });

    // Paginated text read -> #Lfrom-to from envelope page attr
    expect(
      toolSummary(
        mkReadUnit(
          { path: "src/app.ts", offset: 10, limit: 20 },
          { text: '<tool_result type="ok" page="10-29/120">hello</tool_result>' },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "app.ts#L10-29",
    });

    // Legacy browser-converted .pdf (no pdf_ingest kind / no format="pdf") -> keeps normal text pagination
    expect(
      toolSummary(
        mkReadUnit(
          { path: "docs/legacy.pdf" },
          { text: '<tool_result type="ok" page="1-40/120">Legacy converted text</tool_result>' },
        ),
      ),
    ).toEqual({
      icon: "iconoven:file-text",
      verb: "Read",
      target: "legacy.pdf#L1-40",
    });

    // Image read -> keeps iconoven:image + image stat
    expect(
      toolSummary(
        mkReadUnit(
          { path: "assets/chart.png" },
          {
            text: "Read image file [image/png]",
            details: { path: "assets/chart.png", media: "image/png", width: 800, height: 600, bytes: 40960 },
          },
        ),
      ),
    ).toEqual({
      icon: "iconoven:image",
      verb: "Read",
      target: "chart.png",
      stat: "800×600 · 40 KB",
    });
  });
});

describe("latestReadProgress & live ToolUnitHeader integration", () => {
  test("extracts latest PDF ingestion status from single, newline-delimited, and concatenated chunks", () => {
    expect(latestReadProgress(undefined)).toBe("");
    expect(latestReadProgress("")).toBe("");
    expect(latestReadProgress("   \n  ")).toBe("");

    expect(latestReadProgress("PDF · rendering 12/48")).toBe("PDF · rendering 12/48");
    expect(
      latestReadProgress(
        "PDF · rendering 1/48PDF · rendering 12/48PDF · transcribing 13-18/48",
      ),
    ).toBe("PDF · transcribing 13-18/48");
    expect(
      latestReadProgress(
        "PDF · rendering 1/48\nPDF · rendering 12/48\nPDF · transcribing 13-18/48\n",
      ),
    ).toBe("PDF · transcribing 13-18/48");
    expect(latestReadProgress("Converting document…\nExtracting text…")).toBe("Extracting text…");
  });

  test("useToolUnitModel surfaces live read progress while running and PDF stat on completion", () => {
    createRoot((dispose) => {
      const runningUnit = mkReadUnit({ path: "docs/briefing.pdf" });
      const ctx = makeStubRenderCtx({
        toolProgress: () => ({
          id_read_pdf: "PDF · rendering 1/48PDF · rendering 12/48PDF · transcribing 13-18/48",
        }),
      });
      const liveModel = useToolUnitModel(ctx, "m1", runningUnit, 0, () => true, () => true);
      expect(liveModel.name()).toBe("read");
      expect(latestReadProgress(liveModel.prog())).toBe("PDF · transcribing 13-18/48");
      expect(liveModel.sum()).toEqual({
        icon: "iconoven:file-text",
        verb: "Reading",
        target: "briefing.pdf",
      });

      const doneUnit = mkReadUnit(
        { path: "docs/briefing.pdf" },
        {
          text: "PDF ingested",
          details: { kind: "pdf_ingest", pages: 48, mode: "vision", cache: "miss" },
        },
      );
      const doneModel = useToolUnitModel(makeStubRenderCtx(), "m1", doneUnit, 0, () => false, () => false);
      expect(doneModel.sum()).toEqual({
        icon: "iconoven:file-text",
        verb: "Read",
        target: "briefing.pdf",
        stat: "48 pages · vision",
      });
      dispose();
    });
  });

  test("ToolUnitHeader renders both explore and read live progress hooks and compiles cleanly", async () => {
    const repoRoot = path.join(import.meta.dir, "..");
    const headerSrc = readFileSync(
      path.join(repoRoot, "web/src/indirect-code/components/tool/ToolUnitHeader.tsx"),
      "utf8",
    );
    expect(headerSrc).toContain("data-explore-step");
    expect(headerSrc).toContain("data-read-progress");
    expect(headerSrc).toContain("latestReadProgress");

    const bundle = await Bun.build({
      entrypoints: [
        fileURLToPath(
          new URL("../web/src/indirect-code/components/tool/ToolUnitHeader.tsx", import.meta.url),
        ),
      ],
      target: "browser",
      plugins: [iconifyPlugin, solidPlugin],
    });
    if (!bundle.success) {
      throw new Error(bundle.logs.map(String).join("\n"));
    }
    expect(bundle.outputs.length).toBeGreaterThanOrEqual(1);
  });
});

describe("SSR <ToolUnitHeader> PDF ingestion & live progress rendering", () => {
  let renderHeaderSsr!: (
    u: ToolUnit,
    opts: { running: boolean; active: boolean; progress?: Record<string, string> },
  ) => string;

  beforeAll(async () => {
    const toolDir = path.join(process.cwd(), "web", "src", "indirect-code", "components", "tool");
    const virtualEntryPath = path.join(toolDir, "__pdf_header_ssr_entry__.tsx");

    const buildRes = await Bun.build({
      entrypoints: [virtualEntryPath],
      target: "bun",
      format: "esm",
      external: ["solid-js", "solid-js/web", "highlight.js", "katex"],
      plugins: [
        {
          name: "pdf-header-ssr-plugin",
          setup(build) {
            build.onResolve({ filter: /__pdf_header_ssr_entry__\.tsx$/ }, () => ({
              path: virtualEntryPath,
            }));
            build.onLoad({ filter: /__pdf_header_ssr_entry__\.tsx$/ }, async () => {
              const entryCode = `
                import { renderToString } from "solid-js/web";
                import { ToolUnitHeader } from "./ToolUnitHeader";
                import { useToolUnitModel } from "./toolUnitModel";

                export function renderHeaderSsr(u, opts) {
                  const ctx = {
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
                  return renderToString(() => {
                    const m = useToolUnitModel(ctx, "msg_pdf_hdr", u, 0, () => opts.running, () => opts.active);
                    return <ToolUnitHeader ctx={ctx} msgId="msg_pdf_hdr" u={u} m={m} running={opts.running} active={opts.active} />;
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
            build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
              if (args.path.endsWith("__pdf_header_ssr_entry__.tsx")) return undefined;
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
      throw new Error(`Failed to bundle SSR ToolUnitHeader harness: ${JSON.stringify(buildRes.logs)}`);
    }
    const jsText = await buildRes.outputs[0]!.text();
    const mod = await import(`data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`);
    renderHeaderSsr = mod.renderHeaderSsr;
  });

  test("renders live PDF progress pill while read is running and hides it on empty/inactive/finished states", () => {
    const runningPdf = mkReadUnit({ path: "docs/Desafio-MighT-Briefing-PT.pdf" });

    // Running + active + concatenated PDF progress chunks -> shows latest progress pill
    const htmlLive = renderHeaderSsr(runningPdf, {
      running: true,
      active: true,
      progress: {
        id_read_pdf: "PDF · rendering 12/48PDF · transcribing 13-18/48",
      },
    });
    expect(htmlLive).toContain("data-read-progress");
    expect(htmlLive).toContain("PDF · transcribing 13-18/48");
    expect(htmlLive).toContain("Desafio-MighT-Briefing-PT.pdf");
    expect(htmlLive).not.toContain("data-explore-step");

    // Empty heartbeat progress -> no empty pill rendered
    const htmlHeartbeat = renderHeaderSsr(runningPdf, {
      running: true,
      active: true,
      progress: { id_read_pdf: "" },
    });
    expect(htmlHeartbeat).not.toContain("data-read-progress");

    // Inactive / stopped turn -> pill hidden even if progress buffer lingers
    const htmlInactive = renderHeaderSsr(runningPdf, {
      running: false,
      active: false,
      progress: { id_read_pdf: "PDF · rendering 12/48" },
    });
    expect(htmlInactive).not.toContain("data-read-progress");

    // Completed PDF ingest -> renders stat summary, hides progress pill, no #L range
    const donePdf = mkReadUnit(
      { path: "docs/Desafio-MighT-Briefing-PT.pdf" },
      {
        text: "PDF ingested\nline 2\nline 3",
        details: { kind: "pdf_ingest", pages: 14, mode: "vision", cache: "hit" },
      },
    );
    const htmlDone = renderHeaderSsr(donePdf, {
      running: true,
      active: true,
      progress: { id_read_pdf: "PDF · transcribing 13-14/14" },
    });
    expect(htmlDone).not.toContain("data-read-progress");
    expect(htmlDone).toContain("14 pages · vision · cached");
    expect(htmlDone).toContain("Desafio-MighT-Briefing-PT.pdf");
    expect(htmlDone).not.toContain("#L1-");
  });

  test("preserves explore live progress pill intact alongside read progress support", () => {
    const runningExplore: ToolUnit = {
      id: "id_exp_1",
      call: {
        type: "tool_call",
        toolId: "id_exp_1",
        toolName: "explore",
        toolArgs: JSON.stringify({ task: "Trace PDF pipeline" }),
      },
    };
    const htmlExplore = renderHeaderSsr(runningExplore, {
      running: true,
      active: true,
      progress: { id_exp_1: "step 1 · glob **/*.gostep 2 · read pkg/router.go" },
    });
    expect(htmlExplore).toContain("data-explore-step");
    expect(htmlExplore).toContain("step 2 · read pkg/router.go");
    expect(htmlExplore).not.toContain("data-read-progress");
  });
});
