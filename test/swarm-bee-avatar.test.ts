import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type {
  SwarmBeeAvatarProps,
  SwarmBeePresentation,
  SwarmBeeSize,
  SwarmBeeState,
  SwarmBeeSvgProps,
  SwarmBeeTone,
  SwarmBeeWorkerTone,
} from "../web/src/indirect-code/components/swarm/SwarmBeeAvatar";

const ROOT = join(import.meta.dir, "..");
const TSX_PATH = join(ROOT, "web", "src", "indirect-code", "components", "swarm", "SwarmBeeAvatar.tsx");
const CSS_PATH = join(ROOT, "web", "src", "indirect-code", "styles", "swarm-bee.css");

interface SwarmBeeTestModule {
  SWARM_BEE_SIZE_PX: Record<SwarmBeeSize, number>;
  SWARM_BEE_WORKER_TONES: readonly SwarmBeeWorkerTone[];
  SWARM_BEE_TONES: readonly SwarmBeeTone[];
  isCoordinatorBee: (name: string, isCoordinator?: boolean) => boolean;
  getSwarmBeeTone: (name: string, isCoordinator?: boolean) => SwarmBeeTone;
  normalizeSwarmBeeState: (state?: string | null) => SwarmBeeState;
  getSwarmBeePresentation: (input: {
    name: string;
    isCoordinator?: boolean;
    state?: SwarmBeeState | string | null;
    variant?: "inline" | "tile";
    size?: SwarmBeeSize;
    showStatusDot?: boolean;
  }) => SwarmBeePresentation;
  renderAvatarSsr: (props: SwarmBeeAvatarProps) => string;
  renderSvgSsr: (props: SwarmBeeSvgProps) => string;
}

let mod: SwarmBeeTestModule;

beforeAll(async () => {
  const virtualEntryPath = join(ROOT, "web/src/indirect-code/__ssr_swarm_bee_entry__.tsx");

  const buildRes = await Bun.build({
    entrypoints: [virtualEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-swarm-bee",
        setup(build) {
          build.onResolve({ filter: /__ssr_swarm_bee_entry__\.tsx$/ }, () => ({
            path: virtualEntryPath,
          }));

          build.onLoad({ filter: /__ssr_swarm_bee_entry__\.tsx$/ }, async () => {
            const entryCode = `
              import { renderToString } from "solid-js/web";
              import {
                SWARM_BEE_SIZE_PX,
                SWARM_BEE_WORKER_TONES,
                SWARM_BEE_TONES,
                isCoordinatorBee,
                getSwarmBeeTone,
                normalizeSwarmBeeState,
                getSwarmBeePresentation,
                SwarmBeeAvatar,
                SwarmBeeSvg,
              } from "./components/swarm/SwarmBeeAvatar";

              export {
                SWARM_BEE_SIZE_PX,
                SWARM_BEE_WORKER_TONES,
                SWARM_BEE_TONES,
                isCoordinatorBee,
                getSwarmBeeTone,
                normalizeSwarmBeeState,
                getSwarmBeePresentation,
              };

              export function renderAvatarSsr(props) {
                return renderToString(() => <SwarmBeeAvatar {...props} />);
              }

              export function renderSvgSsr(props) {
                return renderToString(() => <SwarmBeeSvg {...props} />);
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
            if (args.path.endsWith("__ssr_swarm_bee_entry__.tsx")) {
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
    throw new Error(`Failed to bundle SwarmBeeAvatar SSR harness: ${JSON.stringify(buildRes.logs)}`);
  }

  const js = await buildRes.outputs[0]!.text();
  mod = (await import(
    `data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`
  )) as SwarmBeeTestModule;
});

describe("SwarmBeeAvatar deterministic tone hashing", () => {
  test("coordinator always resolves to honey Queen Bee tone regardless of case or whitespace", () => {
    expect(mod.isCoordinatorBee("coordinator")).toBe(true);
    expect(mod.isCoordinatorBee("  COORDINATOR  ")).toBe(true);
    expect(mod.isCoordinatorBee("api-author", true)).toBe(true);
    expect(mod.isCoordinatorBee("api-author")).toBe(false);

    expect(mod.getSwarmBeeTone("coordinator")).toBe("honey");
    expect(mod.getSwarmBeeTone("Coordinator")).toBe("honey");
    expect(mod.getSwarmBeeTone("  COORDINATOR  ")).toBe("honey");
    expect(mod.getSwarmBeeTone("custom-lead", true)).toBe("honey");
  });

  test("workers map deterministically across all 8 vibrant tones with case and whitespace stability", () => {
    const expectedWorkerTones: SwarmBeeWorkerTone[] = [
      "coral",
      "cobalt",
      "emerald",
      "orchid",
      "tangerine",
      "teal",
      "berry",
      "indigo",
    ];
    const expectedAllTones: SwarmBeeTone[] = ["honey", ...expectedWorkerTones];
    expect([...mod.SWARM_BEE_WORKER_TONES]).toEqual(expectedWorkerTones);
    expect([...mod.SWARM_BEE_TONES]).toEqual(expectedAllTones);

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

    const seen = new Set<SwarmBeeTone>();
    for (const name of samples) {
      const tone = mod.getSwarmBeeTone(name);
      expect(tone).not.toBe("honey");
      expect(expectedWorkerTones as readonly SwarmBeeTone[]).toContain(tone);
      // Determinism & case/whitespace invariance
      expect(mod.getSwarmBeeTone(name)).toBe(tone);
      expect(mod.getSwarmBeeTone(name.toUpperCase())).toBe(tone);
      expect(mod.getSwarmBeeTone(`  ${name}  `)).toBe(tone);
      seen.add(tone);
    }

    // All 8 worker tones should be represented across typical worker names
    expect(seen.size).toBe(8);
  });
});

describe("SwarmBeeAvatar state normalization and presentation flags", () => {
  test("normalizes canonical and alias states cleanly", () => {
    expect(mod.normalizeSwarmBeeState("working")).toBe("working");
    expect(mod.normalizeSwarmBeeState("  ACTIVE  ")).toBe("working");
    expect(mod.normalizeSwarmBeeState("running")).toBe("working");
    expect(mod.normalizeSwarmBeeState("waiting")).toBe("waiting");
    expect(mod.normalizeSwarmBeeState("idle")).toBe("idle");
    expect(mod.normalizeSwarmBeeState("stopped")).toBe("stopped");
    expect(mod.normalizeSwarmBeeState("killed")).toBe("killed");
    expect(mod.normalizeSwarmBeeState("error")).toBe("error");
    expect(mod.normalizeSwarmBeeState("blocked")).toBe("error");
    expect(mod.normalizeSwarmBeeState("failed")).toBe("error");
    expect(mod.normalizeSwarmBeeState(undefined)).toBe("idle");
    expect(mod.normalizeSwarmBeeState("unknown-state")).toBe("idle");
  });

  test("maps states to flutter, sleep z, retired muted, alert, and dot flags", () => {
    const working = mod.getSwarmBeePresentation({
      name: "api-author",
      state: "working",
      variant: "tile",
      showStatusDot: true,
    });
    expect(working.state).toBe("working");
    expect(working.hasFlutter).toBe(true);
    expect(working.eyesClosed).toBe(false);
    expect(working.showSleepZzz).toBe(false);
    expect(working.isRetired).toBe(false);
    expect(working.hasAlert).toBe(false);
    expect(working.showDot).toBe(true);
    expect(working.rootClass).toContain("rc-bee-state-working");
    expect(working.rootClass).toContain("rc-bee-variant-tile");
    expect(working.rootClass).not.toContain("rc-bee-retired");

    const waiting = mod.getSwarmBeePresentation({
      name: "api-author",
      state: "waiting",
      showStatusDot: true,
    });
    expect(waiting.state).toBe("waiting");
    expect(waiting.hasFlutter).toBe(false);
    expect(waiting.eyesClosed).toBe(true);
    expect(waiting.showSleepZzz).toBe(true);
    expect(waiting.isRetired).toBe(false);
    expect(waiting.showDot).toBe(true);

    const idle = mod.getSwarmBeePresentation({
      name: "api-author",
      state: "idle",
      showStatusDot: true,
    });
    expect(idle.state).toBe("idle");
    expect(idle.hasFlutter).toBe(false);
    expect(idle.eyesClosed).toBe(false);
    expect(idle.showSleepZzz).toBe(false);
    expect(idle.isRetired).toBe(false);
    expect(idle.showDot).toBe(true);

    for (const retiredState of ["stopped", "killed"] as const) {
      const retired = mod.getSwarmBeePresentation({
        name: "api-author",
        state: retiredState,
        variant: "tile",
        showStatusDot: true,
      });
      expect(retired.isRetired).toBe(true);
      expect(retired.eyesClosed).toBe(true);
      expect(retired.showSleepZzz).toBe(false);
      expect(retired.hasFlutter).toBe(false);
      expect(retired.showDot).toBe(false);
      expect(retired.rootClass).toContain("rc-bee-retired");
      expect(retired.rootClass).toContain(`rc-bee-state-${retiredState}`);
    }

    const errored = mod.getSwarmBeePresentation({
      name: "api-author",
      state: "error",
      showStatusDot: true,
    });
    expect(errored.hasAlert).toBe(true);
    expect(errored.eyesClosed).toBe(false);
    expect(errored.isRetired).toBe(false);
    expect(errored.showDot).toBe(true);
  });

  test("resolves all 5 size tokens accurately for inline and tile variants", () => {
    expect(mod.SWARM_BEE_SIZE_PX).toEqual({
      xs: 16,
      sm: 20,
      md: 28,
      lg: 36,
      xl: 44,
    });

    const defaultInline = mod.getSwarmBeePresentation({ name: "qa-1" });
    expect(defaultInline.variant).toBe("inline");
    expect(defaultInline.size).toBe("sm");
    expect(defaultInline.sizePx).toBe(20);
    expect(defaultInline.svgSizePx).toBe(20);

    const defaultTile = mod.getSwarmBeePresentation({ name: "qa-1", variant: "tile" });
    expect(defaultTile.variant).toBe("tile");
    expect(defaultTile.size).toBe("md");
    expect(defaultTile.sizePx).toBe(28);
    expect(defaultTile.svgSizePx).toBeLessThan(28);
    expect(defaultTile.svgSizePx).toBeGreaterThanOrEqual(20);
  });
});

describe("SwarmBeeAvatar & SwarmBeeSvg SSR markup", () => {
  test("renders honey Queen Bee with 3-point crown for coordinator", () => {
    const html = mod.renderAvatarSsr({
      name: "coordinator",
      state: "working",
      variant: "tile",
      size: "lg",
      showStatusDot: true,
      title: "Coordinator (working)",
    });

    expect(html).toContain('data-bee-tone="honey"');
    expect(html).toContain('data-bee-coordinator="true"');
    expect(html).toContain('data-bee-crown="true"');
    expect(html).toContain('data-bee-eyes="open"');
    expect(html).toContain('data-bee-status-dot="working"');
    expect(html).toContain('data-rc-tip="Coordinator (working)"');
    expect(html).toContain('aria-label="Coordinator (working)"');
    expect(html).toContain('viewBox="0 0 36 36"');
    expect(html).toContain("rc-bee-wing-front");
    expect(html).toContain("rc-bee-wing-back");
    expect(html).not.toContain("data-bee-sleep-zzz");
    expect(html).not.toContain(' title="');
  });

  test("renders waiting bee with closed eyes and floating sleep z indicator", () => {
    const html = mod.renderAvatarSsr({
      name: "ui-author",
      state: "waiting",
      variant: "tile",
      showStatusDot: true,
    });

    expect(html).not.toContain('data-bee-crown="true"');
    expect(html).toContain('data-bee-state="waiting"');
    expect(html).toContain('data-bee-eyes="closed"');
    expect(html).toContain('data-bee-sleep-zzz="true"');
    expect(html).toContain('data-bee-status-dot="waiting"');
  });

  test("renders killed and stopped bees as retired with closed eyes, no sleep z, and no status dot", () => {
    for (const state of ["killed", "stopped"] as const) {
      const html = mod.renderAvatarSsr({
        name: "legacy-worker",
        state,
        variant: "tile",
        showStatusDot: true,
      });

      expect(html).toContain(`data-bee-state="${state}"`);
      expect(html).toContain('data-bee-retired="true"');
      expect(html).toContain('data-bee-eyes="closed"');
      expect(html).not.toContain("data-bee-sleep-zzz");
      expect(html).not.toContain("data-bee-status-dot");
    }
  });

  test("SwarmBeeSvg supports nested x/y placement inside parent SVG graph canvases", () => {
    const svg = mod.renderSvgSsr({
      name: "verifier",
      state: "working",
      x: 14,
      y: 22,
      size: 26,
      decorative: true,
    });

    expect(svg).toContain('viewBox="0 0 36 36"');
    expect(svg).toContain('x="14"');
    expect(svg).toContain('y="22"');
    expect(svg).toContain('width="26"');
    expect(svg).toContain('height="26"');
    expect(svg).toContain('aria-hidden="true"');
    expect(svg).toContain('data-bee-state="working"');
  });
});

describe("SwarmBeeAvatar design-token and accessibility hygiene", () => {
  const tsxSrc = readFileSync(TSX_PATH, "utf8");
  const cssSrc = readFileSync(CSS_PATH, "utf8");

  test("TSX and CSS contain zero data-usal attributes and zero hardcoded hex colors", () => {
    expect(tsxSrc).not.toContain("data-usal");
    expect(cssSrc).not.toContain("data-usal");

    const hexRe = /#[0-9a-fA-F]{3,8}\b/g;
    // Strip comment lines just like scripts/check-design-tokens.ts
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

  test("CSS defines all 9 tones in light & dark themes and honors prefers-reduced-motion", () => {
    const allTones = [
      "honey",
      "coral",
      "cobalt",
      "emerald",
      "orchid",
      "tangerine",
      "teal",
      "berry",
      "indigo",
    ];
    for (const tone of allTones) {
      const lightRe = new RegExp(`\\.rc-bee-root\\[data-bee-tone="${tone}"\\]\\s*\\{([\\s\\S]*?)\\}`);
      const darkRe = new RegExp(
        `:root\\[data-theme="dark"\\]\\s*\\.rc-bee-root\\[data-bee-tone="${tone}"\\]\\s*\\{([\\s\\S]*?)\\}`,
      );
      const lightMatch = cssSrc.match(lightRe);
      const darkMatch = cssSrc.match(darkRe);
      expect(lightMatch).not.toBeNull();
      expect(darkMatch).not.toBeNull();

      for (const prop of [
        "--bee-body:",
        "--bee-body-hi:",
        "--bee-stripe:",
        "--bee-tile-bg:",
        "--bee-tile-border:",
        "--bee-glow:",
      ]) {
        expect(lightMatch![1]).toContain(prop);
        expect(darkMatch![1]).toContain(prop);
      }
    }

    expect(cssSrc).toMatch(/@media\s*\(\s*prefers-reduced-motion\s*:\s*reduce\s*\)/);
    expect(cssSrc).toContain("animation: none !important");
  });
});
