import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type {
  SwarmAntAvatarProps,
  SwarmAntPresentation,
  SwarmAntSize,
  SwarmAntState,
  SwarmAntSvgProps,
  SwarmAntTone,
  SwarmAntWorkerTone,
} from "../web/src/indirect-code/components/swarm/SwarmAntAvatar";

const ROOT = join(import.meta.dir, "..");
const TSX_PATH = join(ROOT, "web", "src", "indirect-code", "components", "swarm", "SwarmAntAvatar.tsx");
const CSS_PATH = join(ROOT, "web", "src", "indirect-code", "styles", "swarm-ant.css");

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
  renderAvatarSsr: (props: SwarmAntAvatarProps) => string;
  renderSvgSsr: (props: SwarmAntSvgProps) => string;
}

let mod: SwarmAntTestModule;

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
  });
});
