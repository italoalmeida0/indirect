import { readFileSync } from "node:fs";
import path from "node:path";
import { afterEach, beforeEach, describe, expect, test } from "bun:test";

import { springCurve } from "../web/src/ds/motion/animate";
import { createInlineMorph } from "../web/src/ds/motion/morph";
import { setReducedMotionOverride } from "../web/src/ds/motion/reduced";
import { motionTokens } from "../web/src/ds/motion/tokens";
import { rovingIndex } from "../web/src/ds/primitives/a11y";

describe("design-system springs", () => {
  test("critically damped tokens never overshoot and settle exactly at 1", () => {
    for (const spring of [motionTokens.spring.snappy, motionTokens.spring.smooth, motionTokens.spring.morph]) {
      const curve = springCurve(spring);
      expect(curve.points[0]).toBe(0);
      expect(curve.points.at(-1)).toBe(1);
      for (let i = 1; i < curve.points.length; i++) {
        expect(curve.points[i]!).toBeGreaterThanOrEqual(curve.points[i - 1]!);
        expect(curve.points[i]!).toBeLessThanOrEqual(1);
      }
    }
  });

  test("perceived duration orders snappy < smooth <= morph and stays under a second", () => {
    const snappy = springCurve(motionTokens.spring.snappy).duration;
    const smooth = springCurve(motionTokens.spring.smooth).duration;
    const morph = springCurve(motionTokens.spring.morph).duration;
    expect(snappy).toBeLessThan(smooth);
    expect(smooth).toBeLessThanOrEqual(morph);
    expect(morph).toBeLessThan(1);
  });

  test("a playful spring overshoots, a state spring does not", () => {
    const playful = springCurve(motionTokens.spring.playful);
    expect(Math.max(...playful.points)).toBeGreaterThan(1);
    expect(Math.max(...springCurve(motionTokens.spring.smooth).points)).toBe(1);
  });

  test("curves are cached per spring shape", () => {
    expect(springCurve(motionTokens.spring.smooth)).toBe(springCurve({ visualDuration: motionTokens.spring.smooth.visualDuration, bounce: 0 }));
  });
});

describe("roving focus", () => {
  test("arrow keys move and wrap", () => {
    expect(rovingIndex("ArrowRight", 0, 3)).toBe(1);
    expect(rovingIndex("ArrowRight", 2, 3)).toBe(0);
    expect(rovingIndex("ArrowLeft", 0, 3)).toBe(2);
  });

  test("Home and End jump to the edges and skip disabled items", () => {
    const disabled = (index: number) => index === 0 || index === 3;
    expect(rovingIndex("Home", 2, 4, disabled)).toBe(1);
    expect(rovingIndex("End", 1, 4, disabled)).toBe(2);
  });

  test("orientation filters keys and non-navigation keys return undefined", () => {
    expect(rovingIndex("ArrowDown", 0, 3, undefined, { orientation: "horizontal" })).toBeUndefined();
    expect(rovingIndex("ArrowDown", 0, 3, undefined, { orientation: "vertical" })).toBe(1);
    expect(rovingIndex("Enter", 0, 3)).toBeUndefined();
  });

  test("without loop the edges hold", () => {
    expect(rovingIndex("ArrowRight", 2, 3, undefined, { loop: false })).toBe(2);
  });
});

describe("design-system warning/amber tokens", () => {
  const tokensCss = readFileSync(path.join(import.meta.dir, "..", "web/src/ds/tokens.css"), "utf8");

  function extractBlock(selector: string): string {
    const start = tokensCss.indexOf(`${selector} {`);
    expect(start).toBeGreaterThanOrEqual(0);
    const open = tokensCss.indexOf("{", start);
    const close = tokensCss.indexOf("}", open);
    return tokensCss.slice(open + 1, close);
  }

  function parseOklch(block: string, varName: string): [number, number, number] {
    const m = block.match(new RegExp(`${varName}:\\s*oklch\\(([\\d.]+)%\\s+([\\d.]+)\\s+([\\d.]+)\\);`));
    if (!m) throw new Error(`Missing oklch declaration for ${varName}`);
    return [Number(m[1]) / 100, Number(m[2]), Number(m[3])];
  }

  function oklchToRgb255([L, C, hDeg]: [number, number, number]): [number, number, number] {
    const h = (hDeg * Math.PI) / 180;
    const a = C * Math.cos(h);
    const b = C * Math.sin(h);
    const l_ = L + 0.3963377774 * a + 0.2158037573 * b;
    const m_ = L - 0.1055613458 * a - 0.0638541728 * b;
    const s_ = L - 0.0894841775 * a - 1.291485548 * b;
    const l = l_ * l_ * l_;
    const m = m_ * m_ * m_;
    const s = s_ * s_ * s_;
    const lin = [
      4.0767416621 * l - 3.3077115913 * m + 0.2309699292 * s,
      -1.2684380046 * l + 2.6097574011 * m - 0.3413193965 * s,
      -0.0041960863 * l - 0.7034186147 * m + 1.707614701 * s,
    ];
    return lin.map((c) => {
      const cl = Math.max(0, Math.min(1, c));
      const srgb = cl <= 0.0031308 ? 12.92 * cl : 1.055 * Math.pow(cl, 1 / 2.4) - 0.055;
      return Math.round(srgb * 255);
    }) as [number, number, number];
  }

  function relLum([r, g, b]: [number, number, number]): number {
    const ch = (v: number) => {
      const c = v / 255;
      return c <= 0.04045 ? c / 12.92 : Math.pow((c + 0.055) / 1.055, 2.4);
    };
    return 0.2126 * ch(r) + 0.7152 * ch(g) + 0.0722 * ch(b);
  }

  function contrast(a: [number, number, number], b: [number, number, number]): number {
    const l1 = relLum(a);
    const l2 = relLum(b);
    return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
  }

  test("preserves light and high-contrast --tone-amber while keeping dark-mode --warning calm and WCAG AA legible", () => {
    const light = extractBlock(":root");
    const dark = extractBlock(':root[data-theme="dark"]');
    const hc = extractBlock(':root[data-theme="high-contrast"]');

    expect(light).toContain("--tone-amber: oklch(55% 0.12 68);");
    expect(hc).toContain("--tone-amber: #ffd166;");

    const darkAmber = parseOklch(dark, "--tone-amber");
    const darkTextSecondary = parseOklch(dark, "--text-secondary");
    expect(darkAmber[0]).toBeLessThan(darkTextSecondary[0]);
    expect(dark).toContain("--warning-subtle: color-mix(in oklab, var(--warning) 13%, transparent);");

    const warnRgb = oklchToRgb255(darkAmber);
    const bgRgb = oklchToRgb255(parseOklch(dark, "--background"));
    const surfRgb = oklchToRgb255(parseOklch(dark, "--surface"));
    const surfRaisedRgb = oklchToRgb255(parseOklch(dark, "--surface-raised"));
    const surfMutedRgb = oklchToRgb255(parseOklch(dark, "--surface-muted"));
    const subtleOnSurf: [number, number, number] = [
      Math.round(warnRgb[0] * 0.13 + surfRgb[0] * 0.87),
      Math.round(warnRgb[1] * 0.13 + surfRgb[1] * 0.87),
      Math.round(warnRgb[2] * 0.13 + surfRgb[2] * 0.87),
    ];

    for (const surface of [bgRgb, surfRgb, surfRaisedRgb, surfMutedRgb, subtleOnSurf]) {
      expect(contrast(warnRgb, surface)).toBeGreaterThanOrEqual(4.5);
    }
  });
});

describe("inline confirm horizontal morph", () => {
  const origGetComputedStyle = globalThis.getComputedStyle;

  beforeEach(() => {
    globalThis.getComputedStyle = ((el: Element) => {
      const style = (el as HTMLElement).style as unknown as Record<string, string>;
      return new Proxy(style ?? {}, {
        get(target, prop: string) {
          return target[prop] ?? "";
        },
      }) as unknown as CSSStyleDeclaration;
    }) as typeof getComputedStyle;
  });

  afterEach(() => {
    globalThis.getComputedStyle = origGetComputedStyle;
    setReducedMotionOverride(null);
  });

  interface MockAnim {
    keyframes: Keyframe[];
    cancelled: boolean;
    onfinish: (() => void) | null;
    oncancel: (() => void) | null;
    cancel: () => void;
    finish: () => void;
  }

  function makeMockPair(initialRect: { width: number; top: number }) {
    let rect = { ...initialRect };
    const animations: MockAnim[] = [];
    const rootStyle: Record<string, string> = {};
    const trackStyle: Record<string, string> = {};
    const dataset: Record<string, string> = {};
    let probeTopOverride: ((width: string) => number) | null = null;

    const root = {
      isConnected: true,
      style: rootStyle,
      dataset,
      getBoundingClientRect() {
        const top = probeTopOverride && rootStyle.width ? probeTopOverride(rootStyle.width) : rect.top;
        return { width: rect.width, top, height: 24, left: 0, right: rect.width, bottom: top + 24 };
      },
      animate(keyframes: Keyframe[]) {
        const anim: MockAnim = {
          keyframes,
          cancelled: false,
          onfinish: null,
          oncancel: null,
          cancel() {
            anim.cancelled = true;
            anim.oncancel?.();
          },
          finish() {
            anim.onfinish?.();
          },
        };
        animations.push(anim);
        return anim as unknown as Animation;
      },
    } as unknown as HTMLElement;

    const track = {
      isConnected: true,
      style: trackStyle,
      getBoundingClientRect() {
        return { width: rect.width, top: rect.top, height: 24, left: 0, right: rect.width, bottom: rect.top + 24 };
      },
    } as unknown as HTMLElement;

    return {
      root,
      track,
      rootStyle,
      trackStyle,
      dataset,
      animations,
      setRect(next: { width: number; top: number }) {
        rect = { ...next };
      },
      setProbeTop(fn: ((width: string) => number) | null) {
        probeTopOverride = fn;
      },
    };
  }

  test("same-line morph locks inner track width during transition and cleans up on finish", async () => {
    setReducedMotionOverride(false);
    const mock = makeMockPair({ width: 44, top: 100 });
    const morph = createInlineMorph(() => mock.root, () => mock.track);

    morph.prepare();
    mock.setRect({ width: 196, top: 100 });
    await Promise.resolve();

    expect(mock.animations).toHaveLength(1);
    expect(mock.animations[0]!.keyframes).toEqual([{ width: "44px" }, { width: "196px" }]);
    expect(mock.trackStyle.width).toBe("196px");
    expect(mock.trackStyle.maxWidth).toBe("none");
    expect(mock.trackStyle.flexShrink).toBe("0");
    expect(mock.dataset.confirmMorphing).toBe("true");

    mock.animations[0]!.finish();
    await Promise.resolve();

    expect(mock.rootStyle.width).toBe("");
    expect(mock.trackStyle.width).toBe("");
    expect(mock.trackStyle.maxWidth).toBe("");
    expect(mock.trackStyle.flexShrink).toBe("");
    expect(mock.dataset.confirmMorphing).toBeUndefined();
    setReducedMotionOverride(null);
  });

  test("interrupting a running morph cancels the prior animation before measuring new resting width", async () => {
    setReducedMotionOverride(false);
    const mock = makeMockPair({ width: 44, top: 100 });
    const morph = createInlineMorph(() => mock.root, () => mock.track);

    morph.prepare();
    mock.setRect({ width: 196, top: 100 });
    await Promise.resolve();
    expect(mock.animations).toHaveLength(1);

    // Mid-flight width is 120px when user cancels back to 44px
    mock.setRect({ width: 120, top: 100 });
    morph.prepare();
    mock.setRect({ width: 44, top: 100 });
    await Promise.resolve();

    expect(mock.animations[0]!.cancelled).toBe(true);
    expect(mock.animations).toHaveLength(2);
    expect(mock.animations[1]!.keyframes).toEqual([{ width: "120px" }, { width: "44px" }]);
    expect(mock.trackStyle.width).toBe("44px");

    morph.cancel();
    expect(mock.animations[1]!.cancelled).toBe(true);
    expect(mock.rootStyle.width).toBe("");
    expect(mock.trackStyle.width).toBe("");
    expect(mock.dataset.confirmMorphing).toBeUndefined();
    setReducedMotionOverride(null);
  });

  test("flex-wrap line jump uses clip-path reveal instead of teleporting lines mid-animation", async () => {
    setReducedMotionOverride(false);
    const mock = makeMockPair({ width: 44, top: 100 });
    const morph = createInlineMorph(() => mock.root, () => mock.track);

    morph.prepare();
    // At resting width 220px, parent flex-wrap moves root onto line 2 (top: 132),
    // while setting width: 44px pulls it back to line 1 (top: 100).
    mock.setRect({ width: 220, top: 132 });
    mock.setProbeTop((w) => (w === "44px" ? 100 : 132));
    await Promise.resolve();

    expect(mock.animations).toHaveLength(1);
    expect(mock.animations[0]!.keyframes).toEqual([
      { clipPath: "inset(-6px -4px -6px 100%)", opacity: "0.2" },
      { clipPath: "inset(-6px -4px -6px 0%)", opacity: "1" },
    ]);
    expect(mock.trackStyle.width).toBe("");

    mock.animations[0]!.finish();
    await Promise.resolve();
    expect(mock.rootStyle.clipPath).toBe("");
    expect(mock.rootStyle.opacity).toBe("");
    setReducedMotionOverride(null);
  });

  test("collapsing back onto a higher shared line settles in place without crushing siblings", async () => {
    setReducedMotionOverride(false);
    const mock = makeMockPair({ width: 240, top: 140 });
    const morph = createInlineMorph(() => mock.root, () => mock.track);

    morph.prepare();
    mock.setRect({ width: 72, top: 100 });
    await Promise.resolve();

    expect(mock.animations).toHaveLength(1);
    expect(mock.animations[0]!.keyframes).toEqual([
      { opacity: "0.45", translate: "-4px 0px" },
      { opacity: "1", translate: "0px 0px" },
    ]);
    expect(mock.rootStyle.width).toBe("");

    mock.animations[0]!.finish();
    await Promise.resolve();
    expect(mock.rootStyle.opacity).toBe("");
    expect(mock.rootStyle.translate).toBe("");
    setReducedMotionOverride(null);
  });

  test("reduced motion skips animations and leaves zero inline styles", async () => {
    setReducedMotionOverride(true);
    const mock = makeMockPair({ width: 44, top: 100 });
    const morph = createInlineMorph(() => mock.root, () => mock.track);

    morph.prepare();
    mock.setRect({ width: 196, top: 100 });
    await Promise.resolve();

    expect(mock.animations).toHaveLength(0);
    expect(mock.rootStyle.width).toBe("");
    expect(mock.trackStyle.width).toBe("");
    setReducedMotionOverride(null);
  });

  test("DS and app stylesheets never re-enable flex-wrap on inline confirm elements", () => {
    const read = (rel: string) => readFileSync(path.join(import.meta.dir, "..", rel), "utf8");
    const dsCss = read("web/src/ds/components.css");
    expect(dsCss).toContain(".ui-confirm {");
    expect(dsCss).toContain(".ui-confirm-track {");
    expect(dsCss).toContain(".ui-confirm-question {");

    for (const cssPath of [
      "web/src/styles/swarm.css",
      "web/src/styles/agents.css",
      "web/src/styles/inventory.css",
    ]) {
      const css = read(cssPath);
      expect(css).not.toMatch(/(?<!:has\()\[data-confirm-phase="confirm"\](?!\))[^{]*\{[^}]*flex-wrap:\s*wrap/);
      expect(css).not.toMatch(/(?<!:has\()\[data-confirm-phase="confirm"\](?!\))[^{]*\{[^}]*white-space:\s*normal/);
    }

    const overlaySrc = read("web/src/ds/components/overlay.tsx");
    const inventorySrc = read("web/src/indirect-code/components/plugins/Inventory.tsx");
    expect(overlaySrc).toContain("createInlineMorph");
    expect(overlaySrc).not.toContain("root.scrollWidth");
    expect(inventorySrc).toContain("createInlineMorph");
    expect(inventorySrc).not.toContain("root.scrollWidth");
  });
});
