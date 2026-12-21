import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type {
  CreateSwarmAntSvgOptions,
  SwarmAntAvatarProps,
  SwarmAntPresentation,
  SwarmAntSize,
  SwarmAntState,
  SwarmAntSvgProps,
  SwarmAntTone,
  SwarmAntWorkerTone,
} from "../web/src/indirect-code/components/swarm/SwarmAntAvatar";
import type { mountTarnavMarkdownHost as MountTarnavFn } from "../web/src/indirect-code/components/TarnavMarkdown";
import type { PendingApproval, SwarmStateSnapshot } from "../web/src/indirect-code/types";
import type { SwarmMentionUniverse } from "../web/src/indirect-code/utils/swarmTools";

const ROOT = join(import.meta.dir, "..");
const TSX_PATH = join(ROOT, "web", "src", "indirect-code", "components", "swarm", "SwarmAntAvatar.tsx");
const CSS_PATH = join(ROOT, "web", "src", "indirect-code", "styles", "swarm-ant.css");
const TOOL_SWARM_PATH = join(ROOT, "web", "src", "indirect-code", "components", "tool", "ToolSwarmBodies.tsx");

interface SwarmAntTestModule {
  SWARM_ANT_SIZE_PX: Record<SwarmAntSize, number>;
  SWARM_ANT_WORKER_TONES: readonly SwarmAntWorkerTone[];
  SWARM_ANT_TONES: readonly SwarmAntTone[];
  isCoordinatorAnt: (name: string, isCoordinator?: boolean) => boolean;
  getSwarmAntTone: (name: string, isCoordinator?: boolean) => SwarmAntTone;
  normalizeSwarmAntState: (state?: string | null) => SwarmAntState;
  getSwarmAntPresentation: (input: {
    name: string;
    isCoordinator?: boolean;
    state?: SwarmAntState | string | null;
    variant?: "inline" | "tile";
    size?: SwarmAntSize;
    showStatusDot?: boolean;
  }) => SwarmAntPresentation;
  createSwarmAntSvgElement: (opts?: CreateSwarmAntSvgOptions) => SVGSVGElement;
  renderAvatarSsr: (props: SwarmAntAvatarProps) => string;
  renderSvgSsr: (props: SwarmAntSvgProps) => string;
  buildSwarmMentionUniverse: (swarm: SwarmStateSnapshot | null | undefined) => SwarmMentionUniverse;
  renderBoardTextSsr: (text: string, universe: SwarmMentionUniverse, headSeq: number) => string;
  renderSwarmBoardTabSsr: (swarm: SwarmStateSnapshot) => string;
  renderSwarmOverviewTabSsr: (swarm: SwarmStateSnapshot, approvals?: PendingApproval[]) => string;
  renderToolSwarmSsr: (opts: {
    toolName: "swarm" | "post_message" | "read_board" | "swarm_wait" | "swarm_plan";
    args: Record<string, unknown>;
    output?: string;
    details?: unknown;
    swarm?: SwarmStateSnapshot | null;
    activeSessionId?: string;
    activeSession?: { id: string; kind?: string; agentName?: string } | null;
  }) => string;
}

interface TarnavDomModule {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  createMemo: typeof import("solid-js").createMemo;
  mapArray: typeof import("solid-js").mapArray;
  arrayShallowEqual: <T>(a: readonly T[], b: readonly T[]) => boolean;
  deriveSwarmProgress: typeof import("../web/src/indirect-code/utils/swarmTools").deriveSwarmProgress;
  createSwarmAntSvgElement: (opts?: CreateSwarmAntSvgOptions) => SVGSVGElement;
  mountTarnavMarkdownHost: typeof MountTarnavFn;
}

let mod: SwarmAntTestModule;
let domMod: TarnavDomModule;

beforeAll(async () => {
  const virtualEntryPath = join(ROOT, "web/src/indirect-code/__ssr_swarm_ant_entry__.tsx");

  const buildRes = await Bun.build({
    entrypoints: [virtualEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-swarm-ant",
        setup(build) {
          build.onResolve({ filter: /__ssr_swarm_ant_entry__\.tsx$/ }, () => ({
            path: virtualEntryPath,
          }));

          build.onLoad({ filter: /__ssr_swarm_ant_entry__\.tsx$/ }, async () => {
            const entryCode = `
              import { renderToString } from "solid-js/web";
              import {
                SWARM_ANT_SIZE_PX,
                SWARM_ANT_WORKER_TONES,
                SWARM_ANT_TONES,
                isCoordinatorAnt,
                getSwarmAntTone,
                normalizeSwarmAntState,
                getSwarmAntPresentation,
                createSwarmAntSvgElement,
                SwarmAntAvatar,
                SwarmAntSvg,
              } from "./components/swarm/SwarmAntAvatar";
              import { renderBoardText, SwarmBoardTab } from "./components/swarm/SwarmBoardTab";
              import { SwarmOverviewTab } from "./components/swarm/SwarmOverviewTab";
              import { ToolSwarmBodies } from "./components/tool/ToolSwarmBodies";
              import { useToolUnitModel } from "./components/tool/toolUnitModel";
              import { SubagentsCtx, SwarmCtx } from "./ctx";
              import { buildSwarmMentionUniverse } from "./utils/swarmTools";

              export {
                SWARM_ANT_SIZE_PX,
                SWARM_ANT_WORKER_TONES,
                SWARM_ANT_TONES,
                isCoordinatorAnt,
                getSwarmAntTone,
                normalizeSwarmAntState,
                getSwarmAntPresentation,
                createSwarmAntSvgElement,
                buildSwarmMentionUniverse,
              };

              export function renderAvatarSsr(props) {
                return renderToString(() => <SwarmAntAvatar {...props} />);
              }

              export function renderSvgSsr(props) {
                return renderToString(() => <SwarmAntSvg {...props} />);
              }

              export function renderBoardTextSsr(text, universe, headSeq) {
                return renderToString(() => (
                  <div>{renderBoardText(text, () => {}, () => {}, universe, headSeq)}</div>
                ));
              }

              function makeMockSwarmCtx(snap) {
                return {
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
              }

              export function renderSwarmBoardTabSsr(snap) {
                const swarmCtx = makeMockSwarmCtx(snap);
                return renderToString(() => (
                  <SwarmCtx.Provider value={swarmCtx}>
                    <SwarmBoardTab />
                  </SwarmCtx.Provider>
                ));
              }

              export function renderSwarmOverviewTabSsr(snap, approvals = []) {
                const swarmCtx = makeMockSwarmCtx(snap);
                const subCtx = {
                  pendingChildApprovals: () => approvals,
                  respondChildApproval: () => {},
                };
                return renderToString(() => (
                  <SwarmCtx.Provider value={swarmCtx}>
                    <SubagentsCtx.Provider value={subCtx}>
                      <SwarmOverviewTab />
                    </SubagentsCtx.Provider>
                  </SwarmCtx.Provider>
                ));
              }

              export function renderToolSwarmSsr(opts) {
                const u = {
                  call: {
                    type: "tool_call",
                    toolId: "tc-1",
                    toolName: opts.toolName,
                    toolArgs: JSON.stringify(opts.args ?? {}),
                  },
                  result:
                    opts.output !== undefined || opts.details !== undefined
                      ? {
                          type: "tool_result",
                          toolId: "tc-1",
                          toolResult: opts.output ?? "",
                          toolDetails: opts.details,
                        }
                      : undefined,
                };
                const ctx = {
                  renderBlocks: () => [],
                  sessionStatus: () => "idle",
                  messages: () => [],
                  thinkingStart: () => null,
                  thinkingElapsed: () => 0,
                  toolProgress: () => ({}),
                  elapsedLabel: () => "",
                  specialProgress: () => undefined,
                  thinkingIndex: () => 0,
                  verboseChat: () => false,
                  hideToolMessages: () => false,
                  setPreviewFile: () => {},
                  turnClock: () => 0,
                  toolStarts: () => ({}),
                  activeSession: () => opts.activeSession ?? null,
                  activeSessionId: opts.activeSessionId !== undefined ? () => opts.activeSessionId : undefined,
                  pendingApproval: () => null,
                  projects: () => [],
                  backgroundJobs: () => [],
                  bgOutput: () => ({}),
                  bgClock: () => 0,
                  swarmState: opts.swarm !== undefined ? () => opts.swarm : undefined,
                  openSwarmPane: () => {},
                  jumpToSwarmSeq: () => {},
                  inspectSwarmMember: () => {},
                };
                return renderToString(() => {
                  const m = useToolUnitModel(ctx, "m-1", u, 0, () => false, () => false);
                  return (
                    <ToolSwarmBodies
                      ctx={ctx}
                      msgId="m-1"
                      u={u}
                      m={m}
                      running={false}
                      active={false}
                    />
                  );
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
                get(_t, prop) {
                  if (typeof prop !== "string") return undefined;
                  return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                }
              });
              export const icons = registry;
              export default registry;
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^(highlight\.js|katex|mermaid)/ }, (args) => ({
            path: args.path,
            namespace: "stub-heavy",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-heavy" }, () => ({
            contents:
              "export default { registerLanguage() {}, highlightElement() {}, highlight() { return { value: '' }; }, getLanguage() { return null; }, renderToString(s) { return s; } };",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));

          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_swarm_ant_entry__.tsx")) {
              return undefined;
            }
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

  if (!buildRes.success || buildRes.outputs.length === 0) {
    throw new Error(`Failed to bundle SwarmAntAvatar SSR harness: ${JSON.stringify(buildRes.logs)}`);
  }

  const js = await buildRes.outputs[0]!.text();
  mod = (await import(
    `data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`
  )) as SwarmAntTestModule;

  // Client DOM harness for TarnavMarkdown + createSwarmAntSvgElement tests
  const solidClientPath = join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const solidStorePath = join(ROOT, "node_modules", "solid-js", "store", "dist", "store.js");
  const solidWebPath = join(ROOT, "node_modules", "solid-js", "web", "dist", "web.js");
  const domEntryPath = join(ROOT, "web/src/indirect-code/__dom_swarm_link_entry__.tsx");
  const domBuildRes = await Bun.build({
    entrypoints: [domEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-dom-swarm-link",
        setup(build) {
          build.onResolve({ filter: /__dom_swarm_link_entry__\.tsx$/ }, () => ({ path: domEntryPath }));
          build.onLoad({ filter: /__dom_swarm_link_entry__\.tsx$/ }, async () => {
            const entryCode = `
              export { createRoot, createSignal, createMemo, mapArray } from "solid-js";
              export { arrayShallowEqual, deriveSwarmProgress } from "./utils/swarmTools";
              export { createSwarmAntSvgElement } from "./components/swarm/SwarmAntAvatar";
              export { mountTarnavMarkdownHost } from "./components/TarnavMarkdown";
            `;
            const transformed = await transformAsync(entryCode, {
              filename: domEntryPath,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: transformed?.code ?? entryCode, loader: "js" };
          });
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^solid-js\/store$/ }, () => ({ path: solidStorePath }));
          build.onResolve({ filter: /^solid-js\/web$/ }, () => ({ path: solidWebPath }));
          build.onResolve({ filter: /^(highlight\.js|katex|mermaid)/ }, (args) => ({
            path: args.path,
            namespace: "stub-heavy",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-heavy" }, () => ({
            contents:
              "export default { registerLanguage() {}, highlightElement() {}, highlight() { return { value: '' }; }, getLanguage() { return null; }, renderToString(s) { return s; } };",
            loader: "js",
          }));
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "virtual-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
            contents: "export const registry = {}; export const icons = {}; export default registry;",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "virtual-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
            contents: `
              export const registry = new Proxy({}, {
                get(_t, prop) {
                  if (typeof prop !== "string") return undefined;
                  return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                }
              });
              export const icons = registry;
              export default registry;
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^(highlight\.js|katex|mermaid)/ }, (args) => ({
            path: args.path,
            namespace: "stub-heavy",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-heavy" }, () => ({
            contents:
              "export default { registerLanguage() {}, highlightElement() {}, highlight() { return { value: '' }; }, getLanguage() { return null; }, renderToString(s) { return s; } };",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));

          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__dom_swarm_link_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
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
  if (!domBuildRes.success || domBuildRes.outputs.length === 0) {
    throw new Error(`Failed to bundle TarnavMarkdown DOM harness: ${JSON.stringify(domBuildRes.logs)}`);
  }
  const domJs = await domBuildRes.outputs[0]!.text();
  domMod = (await withMiniDomAsync(
    () => import(`data:text/javascript;base64,${Buffer.from(domJs, "utf8").toString("base64")}`),
  )) as TarnavDomModule;
});

describe("SwarmAntAvatar deterministic tone hashing", () => {
  test("coordinator always resolves to foreman hard-hat tone regardless of case or whitespace", () => {
    expect(mod.isCoordinatorAnt("coordinator")).toBe(true);
    expect(mod.isCoordinatorAnt("  COORDINATOR  ")).toBe(true);
    expect(mod.isCoordinatorAnt("api-author", true)).toBe(true);
    expect(mod.isCoordinatorAnt("api-author")).toBe(false);

    expect(mod.getSwarmAntTone("coordinator")).toBe("foreman");
    expect(mod.getSwarmAntTone("Coordinator")).toBe("foreman");
    expect(mod.getSwarmAntTone("  COORDINATOR  ")).toBe("foreman");
    expect(mod.getSwarmAntTone("custom-lead", true)).toBe("foreman");
  });

  test("workers map deterministically across all 8 team hard-hat tones with case and whitespace stability", () => {
    const expectedWorkerTones: SwarmAntWorkerTone[] = [
      "cobalt",
      "coral",
      "emerald",
      "orchid",
      "tangerine",
      "teal",
      "berry",
      "indigo",
    ];
    const expectedAllTones: SwarmAntTone[] = ["foreman", ...expectedWorkerTones];
    expect([...mod.SWARM_ANT_WORKER_TONES]).toEqual(expectedWorkerTones);
    expect([...mod.SWARM_ANT_TONES]).toEqual(expectedAllTones);

    const samples = [
      "api-author",
      "ui-author",
      "verifier",
      "reviewer",
      "monitor",
      "qa-1",
      "qa-2",
      "impl-core",
      "impl-ui",
      "docs-writer",
      "perf-bench",
      "sec-audit",
      "worker-1",
      "worker-2",
      "worker-3",
      "worker-4",
      "worker-5",
      "worker-6",
      "worker-7",
      "worker-8",
      "worker-9",
      "worker-10",
      "worker-11",
      "worker-12",
      "alpha",
      "beta",
      "gamma",
      "delta",
      "epsilon",
      "zeta",
    ];

    const seen = new Set<SwarmAntTone>();
    for (const name of samples) {
      const tone = mod.getSwarmAntTone(name);
      expect(tone).not.toBe("foreman");
      expect(expectedWorkerTones as readonly SwarmAntTone[]).toContain(tone);
      // Determinism & case/whitespace invariance
      expect(mod.getSwarmAntTone(name)).toBe(tone);
      expect(mod.getSwarmAntTone(name.toUpperCase())).toBe(tone);
      expect(mod.getSwarmAntTone(`  ${name}  `)).toBe(tone);
      seen.add(tone);
    }

    // All 8 worker hard-hat tones should be represented across typical worker names
    expect(seen.size).toBe(8);
  });
});

describe("SwarmAntAvatar state normalization and presentation flags", () => {
  test("normalizes canonical and alias states cleanly", () => {
    expect(mod.normalizeSwarmAntState("working")).toBe("working");
    expect(mod.normalizeSwarmAntState("  ACTIVE  ")).toBe("working");
    expect(mod.normalizeSwarmAntState("running")).toBe("working");
    expect(mod.normalizeSwarmAntState("waiting")).toBe("waiting");
    expect(mod.normalizeSwarmAntState("idle")).toBe("idle");
    expect(mod.normalizeSwarmAntState("stopped")).toBe("stopped");
    expect(mod.normalizeSwarmAntState("killed")).toBe("killed");
    expect(mod.normalizeSwarmAntState("error")).toBe("error");
    expect(mod.normalizeSwarmAntState("blocked")).toBe("error");
    expect(mod.normalizeSwarmAntState("failed")).toBe("error");
    expect(mod.normalizeSwarmAntState(undefined)).toBe("idle");
    expect(mod.normalizeSwarmAntState("unknown-state")).toBe("idle");
  });

  test("maps states to marching legs, sleep zZ, resting pose, retired muted, alert, and dot flags", () => {
    const working = mod.getSwarmAntPresentation({
      name: "api-author",
      state: "working",
      variant: "tile",
      showStatusDot: true,
    });
    expect(working.state).toBe("working");
    expect(working.isMarching).toBe(true);
    expect(working.hasAntennaBob).toBe(true);
    expect(working.isRestingPose).toBe(false);
    expect(working.eyesClosed).toBe(false);
    expect(working.showSleepZzz).toBe(false);
    expect(working.isRetired).toBe(false);
    expect(working.hasAlert).toBe(false);
    expect(working.showDot).toBe(true);
    expect(working.rootClass).toContain("rc-ant-state-working");
    expect(working.rootClass).toContain("rc-ant-variant-tile");
    expect(working.rootClass).not.toContain("rc-ant-retired");

    const waiting = mod.getSwarmAntPresentation({
      name: "api-author",
      state: "waiting",
      showStatusDot: true,
    });
    expect(waiting.state).toBe("waiting");
    expect(waiting.isMarching).toBe(false);
    expect(waiting.isRestingPose).toBe(true);
    expect(waiting.eyesClosed).toBe(true);
    expect(waiting.showSleepZzz).toBe(true);
    expect(waiting.isRetired).toBe(false);
    expect(waiting.showDot).toBe(true);

    const idle = mod.getSwarmAntPresentation({
      name: "api-author",
      state: "idle",
      showStatusDot: true,
    });
    expect(idle.state).toBe("idle");
    expect(idle.isMarching).toBe(false);
    expect(idle.hasAntennaBob).toBe(true);
    expect(idle.isRestingPose).toBe(false);
    expect(idle.eyesClosed).toBe(false);
    expect(idle.showSleepZzz).toBe(false);
    expect(idle.isRetired).toBe(false);
    expect(idle.showDot).toBe(true);

    for (const retiredState of ["stopped", "killed"] as const) {
      const retired = mod.getSwarmAntPresentation({
        name: "api-author",
        state: retiredState,
        variant: "tile",
        showStatusDot: true,
      });
      expect(retired.isRetired).toBe(true);
      expect(retired.isRestingPose).toBe(true);
      expect(retired.eyesClosed).toBe(true);
      expect(retired.showSleepZzz).toBe(false);
      expect(retired.isMarching).toBe(false);
      expect(retired.hasAntennaBob).toBe(false);
      expect(retired.showDot).toBe(false);
      expect(retired.rootClass).toContain("rc-ant-retired");
      expect(retired.rootClass).toContain(`rc-ant-state-${retiredState}`);
    }

    const errored = mod.getSwarmAntPresentation({
      name: "api-author",
      state: "error",
      showStatusDot: true,
    });
    expect(errored.hasAlert).toBe(true);
    expect(errored.isMarching).toBe(false);
    expect(errored.eyesClosed).toBe(false);
    expect(errored.isRetired).toBe(false);
    expect(errored.showDot).toBe(true);
  });

  test("resolves all 5 pixel-crisp integer size tokens accurately for inline and tile variants", () => {
    expect(mod.SWARM_ANT_SIZE_PX).toEqual({
      xs: 16,
      sm: 20,
      md: 32,
      lg: 36,
      xl: 48,
    });

    const defaultInline = mod.getSwarmAntPresentation({ name: "qa-1" });
    expect(defaultInline.variant).toBe("inline");
    expect(defaultInline.size).toBe("sm");
    expect(defaultInline.sizePx).toBe(20);
    expect(defaultInline.svgSizePx).toBe(20);

    const defaultTile = mod.getSwarmAntPresentation({ name: "qa-1", variant: "tile" });
    expect(defaultTile.variant).toBe("tile");
    expect(defaultTile.size).toBe("md");
    expect(defaultTile.sizePx).toBe(32);
    expect(defaultTile.svgSizePx).toBe(24);
  });
});

describe("SwarmAntAvatar & SwarmAntSvg SSR markup", () => {
  test("renders crisp 16x16 Foreman hard-hat ant with marching legs and bobbing antennae for working coordinator", () => {
    const html = mod.renderAvatarSsr({
      name: "coordinator",
      state: "working",
      variant: "tile",
      size: "lg",
      showStatusDot: true,
      title: "Coordinator (working)",
    });

    expect(html).toContain('data-ant-tone="foreman"');
    expect(html).toContain('data-ant-coordinator="true"');
    expect(html).toContain('data-ant-hardhat="true"');
    expect(html).toContain('data-ant-pose="active"');
    expect(html).toContain('data-ant-legs-marching="true"');
    expect(html).toContain('data-ant-eyes="open"');
    expect(html).toContain('data-ant-status-dot="working"');
    expect(html).toContain('data-rc-tip="Coordinator (working)"');
    expect(html).toContain('aria-label="Coordinator (working)"');
    expect(html).toContain('viewBox="0 0 16 16"');
    expect(html).toContain('shape-rendering="crispEdges"');
    expect(html).toContain("rc-ant-legs-a");
    expect(html).toContain("rc-ant-legs-b");
    expect(html).toContain("rc-ant-antennae-a");
    expect(html).toContain("rc-ant-antennae-b");
    expect(html).toContain('fill="var(--ant-hat)"');
    expect(html).toContain('fill="var(--ant-cheek)"');
    expect(html).not.toContain("data-ant-sleep-zzz");
    expect(html).not.toContain("<defs");
    expect(html).not.toContain(' title="');
  });

  test("renders waiting ant seated with closed eyes and floating pixel z Z indicator", () => {
    const html = mod.renderAvatarSsr({
      name: "ui-author",
      state: "waiting",
      variant: "tile",
      showStatusDot: true,
    });

    expect(html).not.toContain('data-ant-coordinator="true"');
    expect(html).toContain('data-ant-state="waiting"');
    expect(html).toContain('data-ant-pose="resting"');
    expect(html).toContain('data-ant-eyes="closed"');
    expect(html).toContain('data-ant-sleep-zzz="true"');
    expect(html).toContain("rc-ant-zzz-sm");
    expect(html).toContain("rc-ant-zzz-lg");
    expect(html).toContain('data-ant-status-dot="waiting"');
    expect(html).not.toContain("rc-ant-legs-b");
  });

  test("renders idle ant with open eyes, subtle antenna bob frames, planted legs, and no z Z", () => {
    const html = mod.renderAvatarSsr({
      name: "docs-writer",
      state: "idle",
      variant: "inline",
      size: "xs",
    });

    expect(html).toContain('data-ant-state="idle"');
    expect(html).toContain('data-ant-pose="active"');
    expect(html).toContain('data-ant-eyes="open"');
    expect(html).toContain("rc-ant-antennae-a");
    expect(html).toContain("rc-ant-antennae-b");
    expect(html).not.toContain("rc-ant-legs-b");
    expect(html).not.toContain("data-ant-sleep-zzz");
  });

  test("renders killed and stopped ants as retired resting with closed eyes, no sleep z Z, and no status dot", () => {
    for (const state of ["killed", "stopped"] as const) {
      const html = mod.renderAvatarSsr({
        name: "legacy-worker",
        state,
        variant: "tile",
        showStatusDot: true,
      });

      expect(html).toContain(`data-ant-state="${state}"`);
      expect(html).toContain('data-ant-retired="true"');
      expect(html).toContain('data-ant-pose="resting"');
      expect(html).toContain('data-ant-eyes="closed"');
      expect(html).not.toContain("data-ant-sleep-zzz");
      expect(html).not.toContain("data-ant-status-dot");
      expect(html).not.toContain("rc-ant-legs-b");
    }
  });

  test("SwarmAntSvg supports nested x/y placement inside parent SVG graph canvases with crispEdges and zero defs", () => {
    const svg = mod.renderSvgSsr({
      name: "verifier",
      state: "working",
      x: 14,
      y: 22,
      size: 24,
      decorative: true,
    });

    expect(svg).toContain('viewBox="0 0 16 16"');
    expect(svg).toContain('shape-rendering="crispEdges"');
    expect(svg).toContain('x="14"');
    expect(svg).toContain('y="22"');
    expect(svg).toContain('width="24"');
    expect(svg).toContain('height="24"');
    expect(svg).toContain('aria-hidden="true"');
    expect(svg).toContain('data-ant-state="working"');
    expect(svg).not.toContain("<defs");
  });
});

describe("SwarmAntAvatar design-token and accessibility hygiene", () => {
  const tsxSrc = readFileSync(TSX_PATH, "utf8");
  const cssSrc = readFileSync(CSS_PATH, "utf8");

  test("TSX and CSS contain zero data-usal attributes and zero hardcoded hex colors", () => {
    expect(tsxSrc).not.toContain("data-usal");
    expect(cssSrc).not.toContain("data-usal");

    const hexRe = /#[0-9a-fA-F]{3,8}\b/g;
    const stripComments = (src: string) =>
      src
        .split("\n")
        .filter((ln) => {
          const t = ln.trim();
          return !t.startsWith("//") && !t.startsWith("/*") && !t.startsWith("*");
        })
        .join("\n");

    expect(stripComments(tsxSrc).match(hexRe)).toBeNull();
    expect(stripComments(cssSrc).match(hexRe)).toBeNull();
  });

  test("TSX avoids raw Tailwind palette classes, heavy font weights, uppercase class, and native title=", () => {
    expect(tsxSrc).not.toMatch(/\bfont-(?:semibold|bold|extrabold|black)\b/);
    expect(tsxSrc).not.toMatch(/class=[^\n]*\buppercase\b/);
    expect(tsxSrc).not.toMatch(/\b(?:bg|text|border)-surface-elevated\b/);
    expect(tsxSrc).not.toMatch(/<[a-z][^>]*\stitle\s*=/);
  });

  test("CSS defines all 9 hard-hat tones in light & dark themes, chitin tokens, and honors prefers-reduced-motion", () => {
    const allTones = [
      "foreman",
      "cobalt",
      "coral",
      "emerald",
      "orchid",
      "tangerine",
      "teal",
      "berry",
      "indigo",
    ];
    for (const tone of allTones) {
      const lightRe = new RegExp(`\\.rc-ant-root\\[data-ant-tone="${tone}"\\]\\s*\\{([\\s\\S]*?)\\}`);
      const darkRe = new RegExp(
        `:root\\[data-theme="dark"\\]\\s*\\.rc-ant-root\\[data-ant-tone="${tone}"\\]\\s*\\{([\\s\\S]*?)\\}`,
      );
      const lightMatch = cssSrc.match(lightRe);
      const darkMatch = cssSrc.match(darkRe);
      expect(lightMatch).not.toBeNull();
      expect(darkMatch).not.toBeNull();

      for (const prop of [
        "--ant-hat-hi:",
        "--ant-hat:",
        "--ant-hat-sh:",
        "--ant-accent:",
        "--ant-tile-bg:",
        "--ant-tile-border:",
        "--ant-dot:",
      ]) {
        expect(lightMatch![1]).toContain(prop);
        expect(darkMatch![1]).toContain(prop);
      }
    }

    for (const sharedToken of [
      "--ant-body:",
      "--ant-body-hi:",
      "--ant-body-sh:",
      "--ant-outline:",
      "--ant-eye:",
      "--ant-eye-hi:",
      "--ant-cheek:",
      "--ant-zz:",
    ]) {
      expect(cssSrc).toContain(sharedToken);
    }

    expect(cssSrc).toMatch(/@media\s*\(\s*prefers-reduced-motion\s*:\s*reduce\s*\)/);
    expect(cssSrc).toContain("animation: none !important");
    expect(cssSrc).toContain("a.rc-swarm-md-link");
    expect(cssSrc).toContain("text-decoration: none");
    expect(cssSrc).toContain("rc-ant-frame-b");

    const toolSwarmSrc = readFileSync(TOOL_SWARM_PATH, "utf8");
    expect(toolSwarmSrc).toContain("data-swarm-tool-open-board");
    expect(toolSwarmSrc).not.toContain('icon="iconoven:network"');
  });
});

// ============================================================================
// Lightweight DOM harness for createSwarmAntSvgElement & TarnavMarkdown links
// ============================================================================

class MiniNode {
  nodeType = 3;
  parentNode: MiniElement | null = null;
  private _text: string;
  constructor(text = "") {
    this._text = text;
  }
  get data() {
    return this._text;
  }
  set data(v: string) {
    this._text = String(v ?? "");
  }
  appendData(text: string) {
    this._text += String(text ?? "");
  }
  get textContent() {
    return this._text;
  }
  set textContent(v: string) {
    this._text = String(v ?? "");
  }
}

class MiniElement extends MiniNode {
  override nodeType = 1;
  tagName: string;
  namespaceURI: string;
  attributes = new Map<string, string>();
  dataset: Record<string, string> = {};
  style: Record<string, string> = {};
  childNodes: (MiniElement | MiniNode)[] = [];
  className = "";

  constructor(tagName: string, namespaceURI = "http://www.w3.org/1999/xhtml") {
    super("");
    this.tagName = namespaceURI === "http://www.w3.org/2000/svg" ? tagName.toLowerCase() : tagName.toUpperCase();
    this.namespaceURI = namespaceURI;
  }

  get children(): MiniElement[] {
    return this.childNodes.filter((n): n is MiniElement => n instanceof MiniElement);
  }
  get firstChild() {
    return this.childNodes[0] ?? null;
  }
  get lastChild() {
    return this.childNodes[this.childNodes.length - 1] ?? null;
  }
  get firstElementChild() {
    return this.children[0] ?? null;
  }
  get parentElement() {
    return this.parentNode;
  }
  override get textContent(): string {
    return this.childNodes.map((c) => c.textContent).join("");
  }
  override set textContent(v: string) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = v ? [new MiniNode(String(v))] : [];
    for (const c of this.childNodes) c.parentNode = this;
  }
  appendChild<T extends MiniElement | MiniNode>(child: T): T {
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    this.childNodes.push(child);
    return child;
  }
  prepend(...nodes: (MiniElement | MiniNode | string)[]) {
    const converted = nodes.map((n) => (typeof n === "string" ? new MiniNode(n) : n));
    for (const c of converted) {
      if (c.parentNode) c.parentNode.removeChild(c);
      c.parentNode = this;
    }
    this.childNodes.unshift(...converted);
  }
  removeChild<T extends MiniElement | MiniNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  remove() {
    this.parentNode?.removeChild(this);
  }
  replaceChildren(...nodes: (MiniElement | MiniNode | string)[]) {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) this.appendChild(typeof n === "string" ? new MiniNode(n) : n);
  }
  setAttribute(name: string, value: string) {
    if (name === "class") this.className = value;
    if (name.startsWith("data-")) {
      const camel = name.slice(5).replace(/-([a-z])/g, (_, ch: string) => ch.toUpperCase());
      this.dataset[camel] = value;
    }
    this.attributes.set(name, value);
  }
  getAttribute(name: string): string | null {
    if (name === "class") return this.attributes.get("class") ?? (this.className || null);
    return this.attributes.get(name) ?? null;
  }
  hasAttribute(name: string) {
    return this.attributes.has(name);
  }
  removeAttribute(name: string) {
    if (name === "class") this.className = "";
    this.attributes.delete(name);
  }
  addEventListener() {}
  removeEventListener() {}
  contains(target: MiniElement | MiniNode | null): boolean {
    let cur: MiniElement | MiniNode | null = target;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
  matches(selector: string): boolean {
    return selector.split(",").some((part) => this.matchesSingle(part.trim()));
  }
  private matchesSingle(sel: string): boolean {
    if (!sel) return false;
    if (sel === "*") return true;
    const classTokens = (this.getAttribute("class") || "").split(/\s+/).filter(Boolean);
    const attrRe = /\[([a-z0-9-]+)(?:="([^"]*)")?\]/gi;
    let m: RegExpExecArray | null;
    while ((m = attrRe.exec(sel)) !== null) {
      const val = this.getAttribute(m[1]!);
      if (val === null) return false;
      if (m[2] !== undefined && val !== m[2]) return false;
    }
    const withoutAttrs = sel.replace(attrRe, "");
    const tagMatch = /^([a-z0-9-]+)/i.exec(withoutAttrs);
    if (tagMatch && this.tagName.toLowerCase() !== tagMatch[1]!.toLowerCase()) return false;
    const classRe = /\.([a-z0-9_-]+)/gi;
    while ((m = classRe.exec(withoutAttrs)) !== null) {
      if (!classTokens.includes(m[1]!)) return false;
    }
    return true;
  }
  closest(selector: string): MiniElement | null {
    if (this.matches(selector)) return this;
    let cur: MiniElement | null = this.parentNode;
    while (cur) {
      if (cur.matches(selector)) return cur;
      cur = cur.parentNode;
    }
    return null;
  }
  querySelector(selector: string): MiniElement | null {
    return this.querySelectorAll(selector)[0] ?? null;
  }
  querySelectorAll(selector: string): MiniElement[] {
    const out: MiniElement[] = [];
    const walk = (el: MiniElement) => {
      for (const child of el.children) {
        if (child.matches(selector)) out.push(child);
        walk(child);
      }
    };
    walk(this);
    return out;
  }
}

function installMiniDom(): () => void {
  const g = globalThis as Record<string, any>;
  const saved = {
    Node: g.Node,
    HTMLElement: g.HTMLElement,
    Element: g.Element,
    HTMLAnchorElement: g.HTMLAnchorElement,
    document: g.document,
    window: g.window,
    requestAnimationFrame: g.requestAnimationFrame,
    cancelAnimationFrame: g.cancelAnimationFrame,
  };
  Object.assign(MiniNode, { ELEMENT_NODE: 1, TEXT_NODE: 3 });
  g.Node = MiniNode;
  g.HTMLElement = MiniElement;
  g.Element = MiniElement;
  g.HTMLAnchorElement = MiniElement;
  g.document = {
    hidden: false,
    visibilityState: "visible",
    createElement: (tag: string) => new MiniElement(tag),
    createElementNS: (ns: string, tag: string) => new MiniElement(tag, ns),
    createTextNode: (text: string) => new MiniNode(text),
    addEventListener: () => {},
    removeEventListener: () => {},
  };
  g.window = { document: g.document };
  g.requestAnimationFrame = (cb: FrameRequestCallback) => {
    cb(0);
    return 1;
  };
  g.cancelAnimationFrame = () => {};
  return () => {
    for (const [k, v] of Object.entries(saved)) {
      if (v === undefined) delete g[k];
      else g[k] = v;
    }
  };
}

function withMiniDom<T>(fn: () => T): T {
  const restore = installMiniDom();
  try {
    return fn();
  } finally {
    restore();
  }
}

async function withMiniDomAsync<T>(fn: () => Promise<T>): Promise<T> {
  const restore = installMiniDom();
  try {
    return await fn();
  } finally {
    restore();
  }
}

describe("createSwarmAntSvgElement & TarnavMarkdown swarm: links", () => {
  test("createSwarmAntSvgElement builds crisp 16x16 Foreman Ant SVG from shared pixel layers with zero defs or hex", () => {
    withMiniDom(() => {
      const svg = domMod.createSwarmAntSvgElement({ size: 16, hoverMarch: true }) as unknown as MiniElement;
      expect(svg.namespaceURI).toBe("http://www.w3.org/2000/svg");
      expect(svg.tagName).toBe("svg");
      expect(svg.getAttribute("width")).toBe("16");
      expect(svg.getAttribute("height")).toBe("16");
      expect(svg.getAttribute("viewBox")).toBe("0 0 16 16");
      expect(svg.getAttribute("shape-rendering")).toBe("crispEdges");
      expect(svg.getAttribute("aria-hidden")).toBe("true");
      expect(svg.getAttribute("data-ant-tone")).toBe("foreman");
      expect(svg.getAttribute("data-ant-coordinator")).toBe("true");
      expect(svg.getAttribute("data-ant-state")).toBe("idle");
      expect(svg.getAttribute("class")).toContain("rc-ant-svg");
      expect(svg.getAttribute("class")).toContain("rc-ant-tone-foreman");

      expect(svg.querySelector("defs")).toBeNull();
      expect(svg.querySelector(".rc-ant-hardhat")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-body")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-legs-a")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-legs-b")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-antennae-a")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-antennae-b")).not.toBeNull();
      expect(svg.querySelector(".rc-ant-eyes-open")).not.toBeNull();

      const rects = svg.querySelectorAll("rect");
      expect(rects.length).toBeGreaterThan(20);
      for (const r of rects) {
        const fill = r.getAttribute("fill") || "";
        expect(fill.startsWith("var(--ant-")).toBe(true);
        expect(fill).not.toMatch(/#[0-9a-fA-F]{3,8}/);
      }

      const workerWaiting = domMod.createSwarmAntSvgElement({
        name: "ui-author",
        state: "waiting",
        size: 20,
      }) as unknown as MiniElement;
      expect(workerWaiting.getAttribute("width")).toBe("20");
      expect(workerWaiting.getAttribute("data-ant-tone")).not.toBe("foreman");
      expect(workerWaiting.getAttribute("data-ant-coordinator")).toBeNull();
      expect(workerWaiting.querySelector('[data-ant-sleep-zzz="true"]')).not.toBeNull();
    });
  });

  test("TarnavMarkdown renders [Open Swarm Board](swarm:board) and [Open Board #7](swarm:board/7) with one Foreman Ant icon and intact text", () => {
    withMiniDom(() => {
      let dispose!: () => void;
      domMod.createRoot((d) => {
        dispose = d;
        const host = new MiniElement("div");
        const md =
          "Follow progress in [Open Swarm Board](swarm:board) or jump to [Open Board #7](swarm:board/7). See [Docs](https://example.com).";
        domMod.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: md,
          streaming: false,
        }));

        const boardLink = host.querySelector('a[data-swarm-link="swarm:board"]');
        const seqLink = host.querySelector('a[data-swarm-link="swarm:board/7"]');
        const extLink = host.querySelector('a[href="https://example.com"]');

        expect(boardLink).not.toBeNull();
        expect(seqLink).not.toBeNull();
        expect(extLink).not.toBeNull();

        for (const [link, expectedText, expectedHref] of [
          [boardLink!, "Open Swarm Board", "swarm:board"],
          [seqLink!, "Open Board #7", "swarm:board/7"],
        ] as const) {
          expect(link.getAttribute("data-swarm-link")).toBe(expectedHref);
          expect(link.getAttribute("href")).toBe(expectedHref);
          expect(link.getAttribute("target")).toBeNull();
          expect(link.getAttribute("rel")).toBeNull();
          expect(link.getAttribute("class")).toContain("rc-swarm-md-link");
          expect(link.getAttribute("class")).not.toContain("underline");
          expect(link.textContent).toBe(expectedText);

          const icons = link.querySelectorAll("[data-swarm-link-icon]");
          expect(icons).toHaveLength(1);
          expect(link.firstChild).toBe(icons[0]!);
          expect(icons[0]!.getAttribute("aria-hidden")).toBe("true");
          const svg = icons[0]!.querySelector("svg");
          expect(svg).not.toBeNull();
          expect(svg!.getAttribute("viewBox")).toBe("0 0 16 16");
          expect(svg!.getAttribute("shape-rendering")).toBe("crispEdges");
          expect(svg!.getAttribute("data-ant-tone")).toBe("foreman");
          expect(svg!.getAttribute("class")).toContain("rc-ant-svg");
          expect(svg!.querySelector(".rc-ant-legs-b")).not.toBeNull();
        }

        // Standard external link stays plain and unaffected
        expect(extLink!.getAttribute("data-swarm-link")).toBeNull();
        expect(extLink!.getAttribute("class")).not.toContain("rc-swarm-md-link");
        expect(extLink!.querySelectorAll("[data-swarm-link-icon]")).toHaveLength(0);
        expect(extLink!.getAttribute("target")).toBe("_blank");
      });
      dispose();
    });
  });

  test("TarnavMarkdown streaming swarm links remain idempotent (exactly 1 Foreman Ant icon before text)", () => {
    withMiniDom(() => {
      let dispose!: () => void;
      domMod.createRoot((d) => {
        dispose = d;
        const host = new MiniElement("div");
        const [text, setText] = domMod.createSignal("Check [Open ");
        const [streaming, setStreaming] = domMod.createSignal(true);
        const ctrl = domMod.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: text(),
          streaming: streaming(),
        }));

        const steps = [
          "Check [Open ",
          "Check [Open Board #7](swarm:bo",
          "Check [Open Board #7](swarm:board",
          "Check [Open Board #7](swarm:board/",
          "Check [Open Board #7](swarm:board/7)",
        ];
        for (const s of steps) {
          setText(s);
          ctrl.update(true);
        }
        setStreaming(false);
        ctrl.update(true);

        const seqLink = host.querySelector('a[data-swarm-link="swarm:board/7"]');
        expect(seqLink).not.toBeNull();
        expect(seqLink!.querySelectorAll("[data-swarm-link-icon]")).toHaveLength(1);
        expect(seqLink!.firstChild).toBe(seqLink!.querySelector("[data-swarm-link-icon]")!);
        expect(seqLink!.textContent).toBe("Open Board #7");
      });
      dispose();
    });
  });
});

function makeTestSwarmSnapshot(over: Partial<SwarmStateSnapshot> = {}): SwarmStateSnapshot {
  const members = over.members ?? [
    {
      name: "coordinator",
      conversationId: "sess-coord",
      role: "coordinator",
      runState: "waiting",
      wakeMode: "mentions",
      waitSince: 1,
      lastReadSeq: 12,
      model: "claude-opus-4-6",
      workspaceMode: "inherit",
      killed: false,
      createdAt: 1_700_000_000_000,
    },
    {
      name: "ui-author",
      conversationId: "conv-ui-author",
      role: "worker",
      runState: "working",
      wakeMode: "working",
      waitSince: 1,
      lastReadSeq: 12,
      model: "claude-sonnet-4-6",
      workspaceMode: "share",
      killed: false,
      createdAt: 1_700_000_000_000,
    },
    {
      name: "api-author",
      conversationId: "conv-api-author",
      role: "worker",
      runState: "killed",
      wakeMode: "mentions",
      waitSince: 1,
      lastReadSeq: 10,
      model: "claude-sonnet-4-6",
      workspaceMode: "share",
      killed: true,
      createdAt: 1_700_000_000_000,
    },
    {
      name: "qa-1",
      conversationId: "conv-qa-1",
      role: "worker",
      runState: "waiting",
      wakeMode: "mentions",
      waitSince: 1,
      lastReadSeq: 12,
      model: "claude-sonnet-4-6",
      workspaceMode: "inherit",
      killed: false,
      createdAt: 1_700_000_000_000,
    },
    {
      name: "qa-2",
      conversationId: "conv-qa-2",
      role: "worker",
      runState: "waiting",
      wakeMode: "mentions",
      waitSince: 1,
      lastReadSeq: 12,
      model: "claude-sonnet-4-6",
      workspaceMode: "inherit",
      killed: false,
      createdAt: 1_700_000_000_000,
    },
    {
      name: "monitor",
      conversationId: "conv-monitor",
      role: "monitor",
      runState: "waiting",
      wakeMode: "anything",
      waitSince: 1,
      lastReadSeq: 12,
      model: "claude-sonnet-4-6",
      workspaceMode: "inherit",
      killed: false,
      createdAt: 1_700_000_000_000,
    },
  ];
  const messages = over.messages ?? [
    {
      seq: 5,
      agent: "coordinator",
      kind: "brief",
      text: "@ui-author Update @theme tokens in @shared/utils; avoid #181920",
      time: "2026-12-17T09:05:30Z",
    },
    {
      seq: 12,
      agent: "ui-author",
      kind: "post",
      text: "@coordinator @api-author @qa @all @#design Done after #5 (not #9999 or #181920)",
      time: "2026-12-17T09:12:45Z",
    },
  ];
  return {
    swarmId: "sw-test",
    coordinatorSessionId: "sess-coord",
    title: "Swarm Polish",
    phase: "open",
    headSeq: over.headSeq ?? 12,
    tailFromSeq: 1,
    totalMessages: 12,
    members,
    messages,
    channels: over.channels ?? [
      { name: "main", createdBy: "coordinator", createdSeq: 0, members: ["coordinator"] },
      { name: "design", topic: "UI tokens", createdBy: "coordinator", createdSeq: 1, members: ["ui-author"] },
      { name: "old-ops", createdBy: "coordinator", createdSeq: 1, archivedSeq: 4, members: ["coordinator"] },
    ],
    plan: over.plan ?? {
      goal: { title: "Swarm Polish", line: "Real mentions and consistent CTAs" },
      threads: [
        { id: "th-api", title: "Backend API", tasks: ["api-author"] },
        { id: "th-ui", title: "Frontend UI", tasks: ["ui-author"] },
        { id: "th-qa", title: "QA", tasks: ["qa-1", "qa-2"] },
      ],
    },
    stallBanner: null,
    createdAt: 1_700_000_000_000,
    updatedAt: 1_700_000_050_000,
    ...over,
  };
}

describe("SwarmBoardTab real-roster @mentions, bounded #seq jumps, and timestamp tooltips", () => {
  test("renderBoardText ignores bogus @tokens, /-paths, and out-of-range #seq while rendering real roster & channel pills", () => {
    const snap = makeTestSwarmSnapshot({ headSeq: 12 });
    const universe = mod.buildSwarmMentionUniverse(snap);
    const text = [
      "Bogus: @shared @theme @types @types/node @media @layer @tailwindcss @shared/utils @ui-author/branch @#main @#ghost",
      "Real: @coordinator @ui-author @api-author @qa @monitor @all @#design @#old-ops",
      "Seqs: #1 #5 #12 #13 #0 #005 #9999 #181920",
    ].join("\n");

    const html = mod.renderBoardTextSsr(text, universe, 12);

    // Bogus tokens MUST NOT become mention pills
    for (const bogus of [
      "@shared",
      "@theme",
      "@types",
      "@media",
      "@layer",
      "@tailwindcss",
      "@#main",
      "@#ghost",
    ]) {
      expect(html).not.toContain(`data-swarm-mention-pill="${bogus}"`);
    }
    // Bogus text stays intact as plain prose
    expect(html).toContain("@shared/utils");
    expect(html).toContain("@types/node");
    expect(html).toContain("@ui-author/branch");
    expect(html).toContain("@theme");
    expect(html).toContain("@media");

    // Real roster (active + killed + coordinator + shard prefix + monitor + @all + active/archived channels) ARE pills
    for (const valid of [
      "@coordinator",
      "@ui-author",
      "@api-author",
      "@qa",
      "@monitor",
      "@all",
      "@#design",
      "@#old-ops",
    ]) {
      expect(html).toContain(`data-swarm-mention-pill="${valid}"`);
    }
    // Real member/shard mentions get inline ants; @all and @#channels do not
    expect(html).toContain('data-ant-svg="coordinator"');
    expect(html).toContain('data-ant-svg="ui-author"');
    expect(html).toContain('data-ant-svg="api-author"');
    expect(html).toContain('data-ant-svg="qa"');
    expect(html).not.toContain('data-ant-svg="all"');
    expect(html).not.toContain('data-ant-svg="#design"');
    expect(html).not.toContain('data-ant-svg="design"');

    // Bounded #seq jumps: ONLY 1 <= seq <= headSeq (12), no leading zeros, no CSS hex numbers
    expect(html).toContain('data-swarm-seq-jump="1"');
    expect(html).toContain('data-swarm-seq-jump="5"');
    expect(html).toContain('data-swarm-seq-jump="12"');
    expect(html).not.toContain('data-swarm-seq-jump="13"');
    expect(html).not.toContain('data-swarm-seq-jump="0"');
    expect(html).not.toContain('data-swarm-seq-jump="9999"');
    expect(html).not.toContain('data-swarm-seq-jump="181920"');
    // Plain text preserves #181920, #9999, #005
    expect(html).toContain("#181920");
    expect(html).toContain("#9999");
    expect(html).toContain("#005");
  });

  test("SwarmBoardTab renders exact local date/time data-rc-tip on timestamps and filters board body mentions", () => {
    const snap = makeTestSwarmSnapshot({ headSeq: 12 });
    const html = mod.renderSwarmBoardTabSsr(snap);

    expect(html).toContain('data-swarm-mention-pill="@ui-author"');
    expect(html).toContain('data-swarm-mention-pill="@api-author"');
    expect(html).toContain('data-swarm-mention-pill="@qa"');
    expect(html).not.toContain('data-swarm-mention-pill="@theme"');
    expect(html).not.toContain('data-swarm-mention-pill="@shared"');
    expect(html).toContain('data-swarm-seq-jump="5"');
    expect(html).not.toContain('data-swarm-seq-jump="181920"');
    expect(html).not.toContain('data-swarm-seq-jump="9999"');
    // Timestamps carry exact local date/time data-rc-tip tooltip (and never native title=)
    expect(html).toMatch(/data-board-msg-time[^>]*data-rc-tip="[^"]*2026[^"]*"/);
    expect(html).not.toMatch(/<[a-z][^>]*\stitle="/);
  });
});

describe("ToolSwarmBodies CTA consistency, post_message filtering, worker Preview verb & selfAgentName", () => {
  test("swarm and read_board both render identical Open Swarm Board Foreman button and swarm_plan renders Open Overview", () => {
    const snap = makeTestSwarmSnapshot();

    const swarmHtml = mod.renderToolSwarmSsr({
      toolName: "swarm",
      args: { action: "add", name: "ui-author", brief: "Polish board mentions" },
      output: "Spawned ui-author",
      swarm: snap,
    });
    expect(swarmHtml).toContain("data-swarm-tool-open-board");
    expect(swarmHtml).toContain('data-rc-tip="Open Swarm Board"');
    expect(swarmHtml).toContain(">Open Swarm Board<");
    expect(swarmHtml).toContain('data-ant-tone="foreman"');
    // Unified Preview verb + eye icon (no Inspect / panel-right-open)
    expect(swarmHtml).toContain(">Preview ui-author<");
    expect(swarmHtml).toContain('data-rc-tip="Preview ui-author transcript"');
    expect(swarmHtml).toContain('data-glyph="iconoven:eye"');
    expect(swarmHtml).not.toContain('data-glyph="iconoven:sidebar-right"');
    expect(swarmHtml).not.toContain("Inspect ui-author");

    const readHtml = mod.renderToolSwarmSsr({
      toolName: "read_board",
      args: { since: 5 },
      output: JSON.stringify({ head: 12, messages: [{ seq: 12, agent: "ui-author", text: "Done" }] }),
      swarm: snap,
    });
    expect(readHtml).toContain("data-swarm-tool-open-board");
    expect(readHtml).toContain('data-rc-tip="Open Swarm Board"');
    expect(readHtml).toContain(">Open Swarm Board<");
    expect(readHtml).not.toContain(">Open Board<");
    expect(readHtml).toContain('data-ant-tone="foreman"');

    const planHtml = mod.renderToolSwarmSsr({
      toolName: "swarm_plan",
      args: { goal: { title: "Swarm Polish" }, threads: [{ id: "th-ui", title: "UI", tasks: ["ui-author"] }] },
      output: "Updated plan",
      swarm: snap,
    });
    expect(planHtml).toContain("data-swarm-tool-open-overview");
    expect(planHtml).toContain(">Open Overview<");
    expect(planHtml).toContain('data-ant-tone="foreman"');
  });

  test("post_message filters mentions through active SwarmMentionUniverse so bogus @tokens never render pills", () => {
    const snap = makeTestSwarmSnapshot();
    const html = mod.renderToolSwarmSsr({
      toolName: "post_message",
      args: { text: "@ui-author updated @theme @shared/types @types/node @media — cc @#design" },
      output: "Posted #13",
      swarm: snap,
    });

    expect(html).toContain('data-swarm-mention-pill="@ui-author"');
    expect(html).toContain('data-swarm-mention-pill="@#design"');
    expect(html).not.toContain('data-swarm-mention-pill="@theme"');
    expect(html).not.toContain('data-swarm-mention-pill="@shared"');
    expect(html).not.toContain('data-swarm-mention-pill="@types"');
    expect(html).not.toContain('data-swarm-mention-pill="@media"');
  });

  test("swarm_wait resolves worker's own colored ant via activeSessionId inside SwarmWorkerPreview (when activeSession is null)", () => {
    const snap = makeTestSwarmSnapshot();
    const expectedWorkerTone = mod.getSwarmAntTone("ui-author");
    expect(expectedWorkerTone).not.toBe("foreman");

    const previewHtml = mod.renderToolSwarmSsr({
      toolName: "swarm_wait",
      args: { since: 12, mentions_only: true },
      swarm: snap,
      activeSession: null,
      activeSessionId: "conv-ui-author",
    });
    expect(previewHtml).toContain('data-ant-svg="ui-author"');
    expect(previewHtml).toContain(`data-ant-tone="${expectedWorkerTone}"`);
    expect(previewHtml).not.toContain('data-ant-tone="foreman"');

    const coordHtml = mod.renderToolSwarmSsr({
      toolName: "swarm_wait",
      args: { since: 12, mentions_only: true },
      swarm: snap,
      activeSession: null,
      activeSessionId: "sess-coord",
    });
    expect(coordHtml).toContain('data-ant-svg="coordinator"');
    expect(coordHtml).toContain('data-ant-tone="foreman"');
  });

  test("SwarmOverviewTab pending approval row uses unified Preview verb and eye icon", () => {
    const snap = makeTestSwarmSnapshot();
    const approval: PendingApproval = {
      callId: "call-1",
      tool: "bash",
      args: JSON.stringify({ command: "bun test" }),
      sessionId: "conv-ui-author",
      agentName: "ui-author",
      source: "swarm",
    };
    const html = mod.renderSwarmOverviewTabSsr(snap, [approval]);
    expect(html).toContain('data-swarm-approval-inspect="call-1"');
    expect(html).toContain('data-rc-tip="Preview ui-author transcript"');
    expect(html).toContain('data-glyph="iconoven:eye"');
    expect(html).toContain(">Preview<");
    expect(html).not.toContain('data-glyph="iconoven:sidebar-right"');
    expect(html).not.toContain(">Inspect<");
  });

  test("SwarmOverviewTab renders Antigravity-style Progress screenshot timeline card with counter, Compare button, tasks done, and scrubber dots", () => {
    const snap = makeTestSwarmSnapshot({
      screenshots: [
        {
          id: "shot-1",
          seq: 4,
          agent: "ui-author",
          path: "/tmp/shot-1.png",
          caption: "Initial arena layout",
          time: "2026-12-20T15:40:00Z",
        },
        {
          id: "shot-2",
          seq: 11,
          agent: "ui-author",
          path: "/tmp/shot-2.png",
          caption: "Swamp Archmage level-18 mini-boss encounter with taunt and hitsplat",
          time: "2026-12-20T15:48:00Z",
        },
      ],
    });
    const html = mod.renderSwarmOverviewTabSsr(snap, []);
    expect(html).toContain("data-swarm-screenshot-timeline");
    expect(html).toContain(">Progress<");
    expect(html).toContain("data-swarm-progress-counter");
    expect(html).toContain("2 / 2");
    expect(html).toContain("data-swarm-progress-compare");
    expect(html).toContain("data-swarm-progress-expand");
    expect(html).toContain("Swamp Archmage level-18 mini-boss encounter with taunt and hitsplat");
    expect(html).toContain("data-swarm-progress-tasks");
    expect(html).toContain("tasks done");
    expect(html).toContain("data-swarm-progress-scrubber");
    expect(html).toContain('data-swarm-shot-card="0"');
    expect(html).toContain('data-swarm-shot-card="1"');
    expect(html).toContain('data-active="true"');
  });
});

describe("Keyed MemberRow and ThreadGroupCard list stability across board updates", () => {
  test("primitive-keyed memos with arrayShallowEqual preserve item mounts and local signals across snapshot updates", () => {
    let dispose!: () => void;
    domMod.createRoot((d) => {
      dispose = d;
      const [snap, setSnap] = domMod.createSignal(makeTestSwarmSnapshot({ headSeq: 12 }));

      // Mirrors SwarmMembersTab: workerNames keyed by primitive string + entryByName lookup
      const workerNames = domMod.createMemo(
        () => snap().members.filter((m) => m.role === "worker").map((m) => m.name),
        undefined,
        { equals: domMod.arrayShallowEqual },
      );
      const memberByName = domMod.createMemo(() => {
        const map = new Map(snap().members.map((m) => [m.name, m]));
        return map;
      });
      let memberMounts = 0;
      const memberRows = domMod.mapArray(workerNames, (name) => {
        memberMounts++;
        const [modelFilter, setModelFilter] = domMod.createSignal("");
        return {
          name,
          modelFilter,
          setModelFilter,
          lastReadSeq: () => memberByName().get(name)?.lastReadSeq ?? 0,
        };
      });

      // Mirrors SwarmOverviewTab: threadIds keyed by primitive string + threadById lookup
      const progress = domMod.createMemo(() => domMod.deriveSwarmProgress(snap()));
      const threadIds = domMod.createMemo(
        () => progress().threads.map((t) => t.id),
        undefined,
        { equals: domMod.arrayShallowEqual },
      );
      const threadById = domMod.createMemo(
        () => new Map(progress().threads.map((t) => [t.id, t])),
      );
      let threadMounts = 0;
      const threadCards = domMod.mapArray(threadIds, (id) => {
        threadMounts++;
        const [open, setOpen] = domMod.createSignal(true);
        return {
          id,
          open,
          setOpen,
          latestSeq: () => threadById().get(id)?.latestSeq,
        };
      });

      // Initial mount
      const initialMembers = memberRows();
      const initialThreads = threadCards();
      expect(memberMounts).toBe(4);
      expect(threadMounts).toBe(3);

      // Simulate user typing into Model Switcher filter & collapsing a ThreadGroupCard
      const uiRow = initialMembers.find((r) => r.name === "ui-author")!;
      uiRow.setModelFilter("sonnet");
      const uiThread = initialThreads.find((t) => t.id === "th-ui")!;
      uiThread.setOpen(false);

      // Push a brand-new Swarm snapshot (new board post #13 + cloned member objects)
      setSnap(
        makeTestSwarmSnapshot({
          headSeq: 13,
          members: snap().members.map((m) => ({ ...m, lastReadSeq: 13 })),
          messages: [
            ...snap().messages,
            {
              seq: 13,
              agent: "ui-author",
              kind: "post",
              text: "@coordinator Status update",
              time: "2026-12-17T09:13:00Z",
            },
          ],
        }),
      );

      // Zero remounts! Exact same row/card instances & preserved local UI signals + live reactive values
      const updatedMembers = memberRows();
      const updatedThreads = threadCards();
      expect(memberMounts).toBe(4);
      expect(threadMounts).toBe(3);
      expect(updatedMembers.find((r) => r.name === "ui-author")).toBe(uiRow);
      expect(uiRow.modelFilter()).toBe("sonnet");
      expect(uiRow.lastReadSeq()).toBe(13);
      expect(updatedThreads.find((t) => t.id === "th-ui")).toBe(uiThread);
      expect(uiThread.open()).toBe(false);
      expect(uiThread.latestSeq()).toBe(13);
    });
    dispose();
  });
});
