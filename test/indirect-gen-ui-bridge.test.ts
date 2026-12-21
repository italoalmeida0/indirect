import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, test } from "bun:test";

import {
  attachGuBridge,
  createWidgetPublishController,
  MAX_STATE_CHARS,
  parseSavedStateJSON,
  resolveWidgetStateJSON,
  type WidgetPublishResult,
} from "../web/src/indirect-code/components/generative-ui/bridge";
import { WIDGET_BASE_CSS } from "../web/src/indirect-code/components/generative-ui/widget-doc";

describe("gen-ui state persistence helpers", () => {
  test("parseSavedStateJSON accepts plain objects up to 64KB and rejects corrupt/non-object/oversized payloads", () => {
    expect(parseSavedStateJSON('{"level":3,"gold":120,"inv":["sword"]}')).toEqual({
      level: 3,
      gold: 120,
      inv: ["sword"],
    });
    expect(parseSavedStateJSON(null)).toBeNull();
    expect(parseSavedStateJSON("")).toBeNull();
    expect(parseSavedStateJSON("{truncated")).toBeNull();
    expect(parseSavedStateJSON("[1,2,3]")).toBeNull();
    expect(parseSavedStateJSON('"hello"')).toBeNull();
    expect(parseSavedStateJSON("42")).toBeNull();
    expect(parseSavedStateJSON("null")).toBeNull();

    const okBig = JSON.stringify({ pad: "x".repeat(MAX_STATE_CHARS - 20) });
    expect(okBig.length).toBeLessThanOrEqual(MAX_STATE_CHARS);
    expect(parseSavedStateJSON(okBig)).not.toBeNull();

    const tooBig = JSON.stringify({ pad: "x".repeat(MAX_STATE_CHARS + 10) });
    expect(tooBig.length).toBeGreaterThan(MAX_STATE_CHARS);
    expect(parseSavedStateJSON(tooBig)).toBeNull();
  });

  test("resolveWidgetStateJSON merges saved keys over fence defaults and recovers from corrupt storage", () => {
    const def = { title: "Eldoria", level: 1, gold: 50, items: ["torch"], tutorial: true };
    // Saved partial update preserves untouched defaults while overriding changed values (including falsy/empty).
    const merged = JSON.parse(
      resolveWidgetStateJSON(def, JSON.stringify({ level: 4, gold: 0, items: [], tutorial: false })),
    );
    expect(merged).toEqual({
      title: "Eldoria",
      level: 4,
      gold: 0,
      items: [],
      tutorial: false,
    });
    // Corrupt/truncated saved JSON falls back safely to defaults (never bricks publish with HTTP 400).
    expect(JSON.parse(resolveWidgetStateJSON(def, '{"level":4,'))).toEqual(def);
    expect(JSON.parse(resolveWidgetStateJSON(def, "[1,2]"))).toEqual(def);
    expect(JSON.parse(resolveWidgetStateJSON(undefined, '{"xp":99}'))).toEqual({ xp: 99 });
  });
});

describe("attachGuBridge rate isolation & state validation", () => {
  function createMockHost() {
    const listeners: Array<(ev: MessageEvent) => void> = [];
    const origWindow = (globalThis as any).window;
    const mockWin = {
      addEventListener: (type: string, fn: (ev: MessageEvent) => void) => {
        if (type === "message") listeners.push(fn);
      },
      removeEventListener: (type: string, fn: (ev: MessageEvent) => void) => {
        const idx = listeners.indexOf(fn);
        if (idx >= 0) listeners.splice(idx, 1);
      },
    };
    (globalThis as any).window = mockWin;
    const frameWin = {} as Window;
    const post = (data: unknown, source: unknown = frameWin) => {
      for (const fn of [...listeners]) fn({ data, source } as MessageEvent);
    };
    const restore = () => {
      (globalThis as any).window = origWindow;
    };
    return { frameWin, post, restore };
  }

  test("resize bursts never starve or drop saveState messages", () => {
    const host = createMockHost();
    const resizes: number[] = [];
    const states: string[] = [];
    const detach = attachGuBridge(() => host.frameWin, {
      onSendPrompt: () => {},
      onOpenLink: () => {},
      onResize: (h) => resizes.push(h),
      onState: (s) => states.push(s),
    });
    try {
      // Fire 120 resize events (well past the 60/min prompt limit).
      for (let i = 0; i < 120; i++) host.post({ __gu: "resize", height: 200 + i });
      expect(resizes.length).toBe(120);

      // Subsequent saveState MUST still succeed immediately.
      host.post({ __gu: "state", state: JSON.stringify({ level: 5, gold: 420 }) });
      expect(states).toEqual(['{"level":5,"gold":420}']);

      // Oversized, malformed, or non-object state payloads are rejected (never truncated into invalid JSON).
      host.post({ __gu: "state", state: '{"bad":' });
      host.post({ __gu: "state", state: "[1,2,3]" });
      host.post({ __gu: "state", state: JSON.stringify({ big: "a".repeat(MAX_STATE_CHARS + 50) }) });
      expect(states).toHaveLength(1);
    } finally {
      detach();
      host.restore();
    }
  });

  test("sendPrompt enforces 60/min rate cap and slash-command downgrade independently of resize/state", () => {
    const host = createMockHost();
    const sent: string[] = [];
    const prefilled: string[] = [];
    const states: string[] = [];
    const detach = attachGuBridge(() => host.frameWin, {
      onSendPrompt: (t) => sent.push(t),
      onPrefillPrompt: (t) => prefilled.push(t),
      onOpenLink: () => {},
      onResize: () => {},
      onState: (s) => states.push(s),
    });
    try {
      host.post({ __gu: "sendPrompt", text: "/full" });
      expect(sent).toEqual([]);
      expect(prefilled).toEqual(["/full"]);

      for (let i = 0; i < 70; i++) host.post({ __gu: "sendPrompt", text: `msg ${i}` });
      // 1 prefill + 59 sent = 60 action ops/min total
      expect(sent.length).toBe(59);

      // State saves still work even after prompt bucket is saturated.
      host.post({ __gu: "state", state: '{"saved":true}' });
      expect(states).toEqual(['{"saved":true}']);
    } finally {
      detach();
      host.restore();
    }
  });
});

describe("WIDGET_BASE_CSS mobile, spacing, and touch-control craft", () => {
  test("includes airy layout classes, mobile breakpoints, overflow guard, and touch controls", () => {
    expect(WIDGET_BASE_CSS).toContain("overflow-x: clip");
    expect(WIDGET_BASE_CSS).toContain(".gu-stack");
    expect(WIDGET_BASE_CSS).toContain(".gu-kpis");
    expect(WIDGET_BASE_CSS).toContain(".gu-grid");
    expect(WIDGET_BASE_CSS).toContain(".gu-grid-4");
    expect(WIDGET_BASE_CSS).toContain(".gu-tabs");
    expect(WIDGET_BASE_CSS).toContain(".gu-chips");
    expect(WIDGET_BASE_CSS).toContain("@media (max-width: 560px)");
    expect(WIDGET_BASE_CSS).toContain("@media (max-width: 420px)");
    expect(WIDGET_BASE_CSS).toContain("-webkit-touch-callout: none");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-controls");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-bar");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-btn");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-btn-primary");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-btn-round");
    expect(WIDGET_BASE_CSS).toContain(".gu-dpad");
    expect(WIDGET_BASE_CSS).toContain(".gu-game-stage");
  });

  test("fullscreen .gu-game-stage only forces 100vh when it is an :only-child so sibling touch bars stay visible", () => {
    const baseMatch = WIDGET_BASE_CSS.match(/html\[data-fullscreen="true"\]\s+\.gu-game-stage\s*\{([^}]*)\}/);
    expect(baseMatch).not.toBeNull();
    expect(baseMatch![1]).not.toContain("100vh");
    expect(baseMatch![1]).not.toContain("height: 100%");
    expect(baseMatch![1]).toContain("max-height: none !important");

    const onlyChildMatch = WIDGET_BASE_CSS.match(
      /html\[data-fullscreen="true"\]\s+\.gu-game-stage:only-child\s*\{([^}]*)\}/,
    );
    expect(onlyChildMatch).not.toBeNull();
    expect(onlyChildMatch![1]).toContain("height: 100% !important");
    expect(onlyChildMatch![1]).toContain("min-height: 100vh !important");
  });

  test("pins Three.js stage canvases to 100%x100% so setSize(w, h) inline px styles never clip or lock mobile resize", () => {
    expect(WIDGET_BASE_CSS).toContain('html, body { margin: 0; padding: 0; width: 100%; }');
    expect(WIDGET_BASE_CSS).toContain('.gu-stage canvas[data-engine^="three.js"]');
    expect(WIDGET_BASE_CSS).toContain('.gu-game-stage canvas[data-engine^="three.js"]');
    expect(WIDGET_BASE_CSS).toContain("width: 100% !important; height: 100% !important;");
  });

  test("preserves SVG presentation attributes, slider track contrast, desktop touch-control auto-hide, mobile chip targets, and game-stage HUD contrast", () => {
    expect(WIDGET_BASE_CSS).toContain(".gu-svg text:not([fill]) { fill: var(--gu-text-faint); }");
    expect(WIDGET_BASE_CSS).toContain(".gu-svg text:not([font-size]) { font-size: 11px; }");
    expect(WIDGET_BASE_CSS).toContain("color-mix(in oklab, var(--gu-text) 16%, transparent)");
    expect(WIDGET_BASE_CSS).toContain("@media (min-width: 560px) and (hover: hover) and (pointer: fine)");
    expect(WIDGET_BASE_CSS).toContain(".gu-touch-controls:not([data-always-show]) { display: none !important; }");
    expect(WIDGET_BASE_CSS).toContain(".gu-chip { min-height: 36px; padding: 6px 12px; }");
    expect(WIDGET_BASE_CSS).toContain(".gu-game-stage .gu-hud-pill");
    expect(WIDGET_BASE_CSS).toContain(".gu-game-stage .gu-touch-btn");
    expect(WIDGET_BASE_CSS).toContain(".gu-game-stage .gu-field > span");

    // Game-stage touch buttons (primary + active/pressed states) must override generic
    // var(--gu-bg) rules with dark-base oklch backgrounds placed AFTER the generic rules
    // so light mode maintains high contrast with zero hardcoded hex colors.
    const genericActiveIdx = WIDGET_BASE_CSS.indexOf(".gu-touch-btn-primary:active, .gu-touch-btn-primary.is-active");
    const stageBtnIdx = WIDGET_BASE_CSS.indexOf(".gu-game-stage .gu-touch-btn {");
    const stageBtnActiveIdx = WIDGET_BASE_CSS.indexOf(".gu-game-stage .gu-touch-btn:active,");
    const stagePrimaryIdx = WIDGET_BASE_CSS.indexOf(".gu-game-stage .gu-touch-btn-primary {");
    const stagePrimaryActiveIdx = WIDGET_BASE_CSS.indexOf(".gu-game-stage .gu-touch-btn-primary:active,");
    expect(genericActiveIdx).toBeGreaterThan(-1);
    expect(stageBtnIdx).toBeGreaterThan(genericActiveIdx);
    expect(stageBtnActiveIdx).toBeGreaterThan(stageBtnIdx);
    expect(stagePrimaryIdx).toBeGreaterThan(stageBtnActiveIdx);
    expect(stagePrimaryActiveIdx).toBeGreaterThan(stagePrimaryIdx);

    const stageTouchSlice = WIDGET_BASE_CSS.slice(stageBtnIdx, WIDGET_BASE_CSS.indexOf(".gu-touch-btn-round"));
    expect(stageTouchSlice).not.toContain("var(--gu-bg)");
    expect(stageTouchSlice).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(stageTouchSlice).toContain("oklch(14% 0.01 255 /");
  });
});

describe("createWidgetPublishController race serialization", () => {
  test("invalidate + run during an in-flight publish discards stale result and republishes fresh state", async () => {
    let key = "v1";
    let currentUrl = "";
    const errors: string[] = [];
    const resolvers: Array<(res: WidgetPublishResult) => void> = [];
    const startedKeys: string[] = [];

    const ctrl = createWidgetPublishController({
      canPublish: () => true,
      getKey: () => key,
      hasUrl: () => !!currentUrl,
      clearUrl: () => {
        currentUrl = "";
      },
      publish: () => {
        startedKeys.push(key);
        return new Promise<WidgetPublishResult>((resolve) => resolvers.push(resolve));
      },
      onSuccess: (url) => {
        currentUrl = url;
      },
      onError: (msg) => errors.push(msg),
    });

    // Publish #1 starts with v1.
    const p1 = ctrl.run();
    expect(startedKeys).toEqual(["v1"]);

    // While publish #1 is still in flight, resetState/reload invalidates and switches to v2.
    key = "v2";
    ctrl.invalidate();
    expect(currentUrl).toBe("");
    void ctrl.run();
    // Still only 1 concurrent POST in flight.
    expect(startedKeys).toEqual(["v1"]);

    // Stale publish #1 finishes (even with an old URL or error) -> must NOT overwrite v2.
    resolvers[0]({ ok: true, url: "/w/stale-v1" });
    await p1;
    // Pending v2 publish immediately launches on settlement.
    expect(startedKeys).toEqual(["v1", "v2"]);
    expect(currentUrl).toBe("");
    expect(ctrl.publishedKey).toBe("");

    // Fresh publish #2 resolves -> lands v2 cleanly.
    resolvers[1]({ ok: true, url: "/w/fresh-v2" });
    await Promise.resolve();
    await Promise.resolve();
    expect(currentUrl).toBe("/w/fresh-v2");
    expect(ctrl.publishedKey).toBe("v2");
    expect(errors).toEqual([]);

    // Identical key without invalidation is deduped (zero extra POST).
    await ctrl.run();
    expect(startedKeys).toEqual(["v1", "v2"]);
  });

  test("stale error from invalidated in-flight publish never flashes or stalls the queued republish", async () => {
    let key = "v1";
    let currentUrl = "";
    const errors: string[] = [];
    const resolvers: Array<(res: WidgetPublishResult) => void> = [];

    const ctrl = createWidgetPublishController({
      canPublish: () => true,
      getKey: () => key,
      hasUrl: () => !!currentUrl,
      clearUrl: () => {
        currentUrl = "";
      },
      publish: () => new Promise<WidgetPublishResult>((resolve) => resolvers.push(resolve)),
      onSuccess: (url) => {
        currentUrl = url;
      },
      onError: (msg) => errors.push(msg),
    });

    const p1 = ctrl.run();
    key = "v2";
    ctrl.invalidate();
    void ctrl.run();

    resolvers[0]({ ok: false, error: "stale HTTP 500" });
    await p1;
    expect(errors).toEqual([]);
    expect(resolvers.length).toBe(2);

    resolvers[1]({ ok: true, url: "/w/recovered-v2" });
    await Promise.resolve();
    await Promise.resolve();
    expect(currentUrl).toBe("/w/recovered-v2");
    expect(errors).toEqual([]);
  });
});

describe("GenerativeUiWidget fullscreen layout", () => {
  const src = readFileSync(
    path.join(import.meta.dir, "..", "web/src/indirect-code/components/generative-ui/renderer.tsx"),
    "utf8",
  );

  test("fullscreen Portal body is a flex-col container and iframe uses flex-1 so source panel and error banner stay visible", () => {
    expect(src).toContain('class="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-surface"');
    expect(src).toContain('"block min-h-0 w-full flex-1 border-0 bg-surface"');
    expect(src).not.toContain('? { height: "100%" }');
    expect(src).toContain('class="shrink-0 border-b border-border-subtle bg-surface-subtle p-3 text-fg"');
    expect(src).toContain('class="flex shrink-0 items-center gap-2 border-t border-border-subtle bg-surface-subtle px-3 py-2"');
  });

  test("docks toolbar above inline frames, allows sandbox forms, distinguishes unavailable vs missing, shows boot overlay, and adds scroll clearance", () => {
    expect(src).toContain('sandbox="allow-scripts allow-forms"');
    expect(src).toContain("gu-card-host scroll-mt-16");
    expect(src).not.toContain("gu-host-toolbar");
    expect(src).toContain("Could not load widget right now");
    expect(src).toContain("Loading interactive widget…");
    expect(src).toContain("setFrameReady(true)");
  });

  test("reload delegates to the single cancellable fetch effect, keeps source panel outside loading overlay, bounds post-load grace timer, and resets remounted frame state", () => {
    // Only the cancellable createEffect calls fetchWidgetSource (reload never fires a duplicate RPC).
    const fetchCalls = src.match(/\bfetchWidgetSource\(/g) ?? [];
    expect(fetchCalls).toHaveLength(1);
    expect(src).toContain("setRepublishSeq((n) => n + 1)");
    expect(src).toContain("setReloading(true)");

    // Source panel renders outside the relative iframe+overlay wrapper in both inline & fullscreen views.
    expect(src).toContain('{renderSourcePanel()}\n              <div class="relative bg-surface">{renderCardContents(false)}</div>');
    expect(src).toContain('{renderSourcePanel()}\n            <div class="relative flex min-h-0 flex-1 flex-col overflow-hidden bg-surface">');
    const cardContentsBody = src.slice(src.indexOf("const renderCardContents"), src.indexOf("return (\n    <>"));
    expect(cardContentsBody).not.toContain("showSource()");

    // Post-onLoad bounded grace timer prevents eternal opaque spinner on degraded frames.
    expect(src).toContain("const FRAME_LOAD_GRACE_MS = 4000;");
    expect(src).toContain("armFrameLoadGraceTimer();");
    expect(src).toContain("clearFrameLoadGraceTimer();");

    // Streaming fences never flip to static before widget_id arrives; frozen/missing never collide.
    expect(src).toContain("const isStatic = () => !streaming() && (!data().id || !props.ctx);");
    expect(src).toContain("<Show when={!frozen() && !streaming() && missing()}>");
    expect(src).toContain("if (isFrozen || isUnavailable)");

    // Freeze / unavailable MUST reset frameMountedAt = 0 so reactivate() enforces MIN_MOUNT_SETTLE_MS.
    const freezeIdx = src.indexOf("if (isFrozen || isUnavailable) {");
    expect(freezeIdx).toBeGreaterThan(-1);
    const freezeBlock = src.slice(freezeIdx, src.indexOf("}", freezeIdx) + 1);
    expect(freezeBlock).toContain("frameMountedAt = 0;");
    expect(freezeBlock).toContain("hasFrameInteracted = false;");
    expect(freezeBlock).toContain("lastFrameInteractionAt = 0;");
  });

  test("inline iframe omits CSS height transition, theme toggles live via postGuTheme without republish, and onLoad never clobbers hasFrameInteracted", () => {
    // No CSS height transition on the widget iframe (prevents intermediate resize bursts wiping canvases).
    expect(src).not.toContain("transition-[height]");

    // Publish effect and dedupe key omit theme() so dark/light toggles update live via postGuTheme
    // without republishing/reloading the iframe and wiping unsaved widget state.
    expect(src).toContain("const widgetKey = () => `${stateJSON()}\\u0000${source()}`;");
    expect(src).toContain("theme: untrack(theme),");
    expect(src).toContain(
      "() => [source(), stateJSON(), streaming(), republishSeq(), fetchingSource()] as const,",
    );
    expect(src).toContain("postGuTheme(frame.contentWindow, { theme: curTheme, accent: curAccent });");

    // iframe onLoad must NOT clobber hasFrameInteracted / lastFrameInteractionAt (reset only on finalUrl/remount).
    const onLoadIdx = src.indexOf("onLoad={() => {");
    expect(onLoadIdx).toBeGreaterThan(-1);
    const onLoadBlock = src.slice(onLoadIdx, src.indexOf("}}", onLoadIdx) + 2);
    expect(onLoadBlock).not.toContain("hasFrameInteracted = false");
    expect(onLoadBlock).not.toContain("lastFrameInteractionAt = 0");
    expect(onLoadBlock).not.toContain("aiController.abort()");
    expect(onLoadBlock).toContain("syncFrameAppearance();");
    expect(onLoadBlock).toContain("armFrameLoadGraceTimer();");
  });
});
