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
}

interface TarnavDomModule {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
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

              export {
                SWARM_ANT_SIZE_PX,
                SWARM_ANT_WORKER_TONES,
                SWARM_ANT_TONES,
                isCoordinatorAnt,
                getSwarmAntTone,
                normalizeSwarmAntState,
                getSwarmAntPresentation,
                createSwarmAntSvgElement,
              };

              export function renderAvatarSsr(props) {
                return renderToString(() => <SwarmAntAvatar {...props} />);
              }

              export function renderSvgSsr(props) {
                return renderToString(() => <SwarmAntSvg {...props} />);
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
              export { createRoot, createSignal } from "solid-js";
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
          build.onResolve({ filter: /^(highlight\.js|katex)/ }, (args) => ({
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
    expect(toolSwarmSrc).not.toContain('icon="lucide:network"');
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
