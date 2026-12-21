import { describe, expect, test } from "bun:test";
import { parse } from "acorn";

import {
  buildKitModule,
  KIT_EXPORTS,
  KIT_MODULE_SPECIFIER,
} from "../web/src/indirect-code/components/generative-ui/kit";
import { REACT_RUNTIME_JS } from "../web/src/indirect-code/components/generative-ui/react-runtime";
import {
  buildJsxImportMap,
  buildReactShimModule,
  buildRuntimeScript,
  WIDGET_BASE_CSS,
} from "../web/src/indirect-code/components/generative-ui/widget-doc";

/* ---------------- Minimal DOM + React + Kit test harness ---------------- */

type MockEl = {
  nodeType: number;
  tagName?: string;
  namespaceURI?: string;
  nodeValue?: string;
  parentNode: MockEl | null;
  parentElement: MockEl | null;
  childNodes: MockEl[];
  attrs: Record<string, string>;
  style: Record<string, string> & {
    getPropertyValue?: (k: string) => string;
    setProperty?: (k: string, v: string) => void;
    removeProperty?: (k: string) => void;
  };
  listeners: Record<string, Array<{ fn: (e: any) => void; capture: boolean }>>;
  value?: any;
  type?: string;
  min?: string;
  max?: string;
  width?: number;
  height?: number;
  clientWidth?: number;
  clientHeight?: number;
  isContentEditable?: boolean;
  firstChild: MockEl | null;
  nextSibling: MockEl | null;
  textContent: string;
  appendChild(child: MockEl): MockEl;
  insertBefore(child: MockEl, ref: MockEl | null): MockEl;
  removeChild(child: MockEl): MockEl;
  setAttribute(k: string, v: string): void;
  getAttribute(k: string): string | null;
  removeAttribute(k: string): void;
  addEventListener(type: string, fn: (e: any) => void, opts?: any): void;
  removeEventListener(type: string, fn: (e: any) => void, opts?: any): void;
  getBoundingClientRect(): { width: number; height: number };
  getContext?: (type: string) => any;
  closest?: (sel: string) => MockEl | null;
};

function makeEl(nodeType: number, init: { tagName?: string; nodeValue?: string; namespaceURI?: string } = {}): MockEl {
  const styleBag: Record<string, string> = {};
  const style: any = new Proxy(styleBag, {
    get(target, prop) {
      if (prop === "getPropertyValue") return (k: string) => target[k] ?? "";
      if (prop === "setProperty") return (k: string, v: string) => { target[k] = String(v); };
      if (prop === "removeProperty") return (k: string) => { delete target[k]; };
      return target[String(prop)];
    },
    set(target, prop, value) {
      target[String(prop)] = String(value);
      return true;
    },
  });
  const el: MockEl = {
    nodeType,
    tagName: init.tagName,
    namespaceURI: init.namespaceURI ?? "http://www.w3.org/1999/xhtml",
    nodeValue: init.nodeValue ?? "",
    parentNode: null,
    get parentElement() {
      return this.parentNode && this.parentNode.nodeType === 1 ? this.parentNode : null;
    },
    childNodes: [],
    attrs: {},
    style,
    listeners: {},
    clientWidth: 320,
    clientHeight: 200,
    get firstChild() {
      return this.childNodes[0] ?? null;
    },
    get nextSibling() {
      if (!this.parentNode) return null;
      const idx = this.parentNode.childNodes.indexOf(this);
      return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
    },
    get textContent(): string {
      if (this.nodeType === 3) return this.nodeValue ?? "";
      if (this.nodeType === 8) return "";
      return this.childNodes.map((c) => c.textContent).join("");
    },
    set textContent(v: string) {
      this.childNodes.forEach((c) => (c.parentNode = null));
      this.childNodes = [];
      if (v) this.appendChild(makeEl(3, { nodeValue: String(v) }));
    },
    appendChild(child: MockEl) {
      return this.insertBefore(child, null);
    },
    insertBefore(child: MockEl, ref: MockEl | null) {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      if (ref == null) this.childNodes.push(child);
      else {
        const idx = this.childNodes.indexOf(ref);
        if (idx === -1) this.childNodes.push(child);
        else this.childNodes.splice(idx, 0, child);
      }
      return child;
    },
    removeChild(child: MockEl) {
      const idx = this.childNodes.indexOf(child);
      if (idx >= 0) {
        this.childNodes.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    },
    setAttribute(k: string, v: string) {
      this.attrs[k] = String(v);
      if (k === "type") this.type = String(v);
      if (k === "min") this.min = String(v);
      if (k === "max") this.max = String(v);
      if (k === "value") this.value = String(v);
    },
    getAttribute(k: string) {
      return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
    },
    removeAttribute(k: string) {
      delete this.attrs[k];
    },
    addEventListener(type: string, fn: (e: any) => void, opts?: any) {
      const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
      (this.listeners[type] ||= []).push({ fn, capture });
    },
    removeEventListener(type: string, fn: (e: any) => void, opts?: any) {
      const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
      const arr = this.listeners[type];
      if (!arr) return;
      const idx = arr.findIndex((e) => e.fn === fn && e.capture === capture);
      if (idx >= 0) arr.splice(idx, 1);
    },
    getBoundingClientRect() {
      return { width: this.clientWidth ?? 320, height: this.clientHeight ?? 200 };
    },
  };
  return el;
}

function findAll(root: MockEl, pred: (el: MockEl) => boolean, out: MockEl[] = []): MockEl[] {
  if (pred(root)) out.push(root);
  for (const c of root.childNodes) findAll(c, pred, out);
  return out;
}

function createKitHarness(opts: {
  cssVars?: Record<string, string>;
  guState?: Record<string, unknown>;
  dynamicImports?: Record<string, any>;
  AudioContextCtor?: any;
} = {}) {
  const cssVars = { ...(opts.cssVars || {}) };
  const docEl = makeEl(1, { tagName: "HTML" });
  const body = makeEl(1, { tagName: "BODY" });
  const docListeners: Record<string, Array<{ fn: (e: any) => void; capture: boolean }>> = {};
  const winListeners: Record<string, Array<{ fn: (e: any) => void; capture: boolean }>> = {};

  const document: any = {
    documentElement: docEl,
    body,
    hidden: false,
    createElement: (tag: string) => makeEl(1, { tagName: tag.toUpperCase() }),
    createElementNS: (ns: string, tag: string) => makeEl(1, { tagName: tag, namespaceURI: ns }),
    createTextNode: (text: string) => makeEl(3, { nodeValue: String(text) }),
    createComment: (text: string) => makeEl(8, { nodeValue: String(text) }),
    addEventListener(type: string, fn: (e: any) => void, o?: any) {
      const capture = typeof o === "boolean" ? o : !!o?.capture;
      (docListeners[type] ||= []).push({ fn, capture });
    },
    removeEventListener(type: string, fn: (e: any) => void, o?: any) {
      const capture = typeof o === "boolean" ? o : !!o?.capture;
      const arr = docListeners[type];
      if (!arr) return;
      const idx = arr.findIndex((e) => e.fn === fn && e.capture === capture);
      if (idx >= 0) arr.splice(idx, 1);
    },
  };

  let rafSeq = 0;
  const rafQueue = new Map<number, (ts: number) => void>();
  const requestAnimationFrame = (cb: (ts: number) => void) => {
    const id = ++rafSeq;
    rafQueue.set(id, cb);
    return id;
  };
  const cancelAnimationFrame = (id: number) => {
    rafQueue.delete(id);
  };
  const stepRaf = (ts: number) => {
    const entries = [...rafQueue.entries()];
    rafQueue.clear();
    for (const [, cb] of entries) cb(ts);
  };

  const resizeObservers: Array<{ cb: () => void; targets: any[]; disconnected: boolean }> = [];
  class MockResizeObserver {
    cb: () => void;
    targets: any[] = [];
    disconnected = false;
    constructor(cb: () => void) {
      this.cb = cb;
      resizeObservers.push(this);
    }
    observe(target: any) {
      this.targets.push(target);
    }
    disconnect() {
      this.disconnected = true;
    }
  }

  const mutationObservers: Array<{ cb: () => void; disconnected: boolean }> = [];
  class MockMutationObserver {
    cb: () => void;
    disconnected = false;
    constructor(cb: () => void) {
      this.cb = cb;
      mutationObservers.push(this);
    }
    observe() {}
    disconnect() {
      this.disconnected = true;
    }
  }

  const savedStates: any[] = [];
  const reportedErrors: any[] = [];
  const win: Record<string, any> = {
    document,
    devicePixelRatio: 2,
    AudioContext: opts.AudioContextCtor,
    __gu: {
      state: opts.guState ?? {},
      saveState: (s: any) => {
        savedStates.push(JSON.parse(JSON.stringify(s)));
        return true;
      },
      reportError: (e: any) => {
        reportedErrors.push(e);
      },
    },
    addEventListener(type: string, fn: (e: any) => void, o?: any) {
      const capture = typeof o === "boolean" ? o : !!o?.capture;
      (winListeners[type] ||= []).push({ fn, capture });
    },
    removeEventListener(type: string, fn: (e: any) => void, o?: any) {
      const capture = typeof o === "boolean" ? o : !!o?.capture;
      const arr = winListeners[type];
      if (!arr) return;
      const idx = arr.findIndex((e) => e.fn === fn && e.capture === capture);
      if (idx >= 0) arr.splice(idx, 1);
    },
  };
  win.window = win;

  // Boot the real embedded React runtime into this isolated mock window.
  new Function("window", "document", REACT_RUNTIME_JS)(win, document);

  const getComputedStyle = (_el: any) => ({
    getPropertyValue: (prop: string) => cssVars[prop] ?? "",
  });

  // Transform buildKitModule() ESM source so it runs synchronously against the
  // isolated React runtime and injectable dynamic import() loader.
  const raw = buildKitModule();
  const transformed =
    raw
      .replace(
        /^import\s+React,\s*\{([^}]+)\}\s+from\s+"react";/,
        "const React = __React; const {$1} = React;",
      )
      .replace(/\bimport\(([^)]+)\)/g, "__dynImport($1)")
      .replace(/\bexport\s+function\s+/g, "function ") +
    `\nreturn { ${KIT_EXPORTS.join(", ")} };`;

  const dynImport = async (spec: string) => {
    if (opts.dynamicImports && spec in opts.dynamicImports) return opts.dynamicImports[spec];
    throw new Error(`Unexpected dynamic import in test: ${spec}`);
  };

  const kit = new Function(
    "__React",
    "__dynImport",
    "window",
    "document",
    "getComputedStyle",
    "requestAnimationFrame",
    "cancelAnimationFrame",
    "ResizeObserver",
    "MutationObserver",
    transformed,
  )(
    win.React,
    dynImport,
    win,
    document,
    getComputedStyle,
    requestAnimationFrame,
    cancelAnimationFrame,
    MockResizeObserver,
    MockMutationObserver,
  );

  const flush = async () => {
    await new Promise<void>((r) => queueMicrotask(() => queueMicrotask(r)));
    await new Promise<void>((r) => setTimeout(r, 0));
  };

  const dispatchWin = (type: string, ev: any = {}) => {
    for (const entry of [...(winListeners[type] || [])]) entry.fn(ev);
  };
  const dispatchDoc = (type: string, ev: any = {}) => {
    for (const entry of [...(docListeners[type] || [])]) entry.fn(ev);
  };

  return {
    kit,
    React: win.React,
    ReactDOMClient: win.ReactDOMClient,
    window: win,
    document,
    body,
    cssVars,
    savedStates,
    reportedErrors,
    rafQueue,
    stepRaf,
    resizeObservers,
    mutationObservers,
    winListeners,
    docListeners,
    dispatchWin,
    dispatchDoc,
    flush,
  };
}

/* ---------------- 1. Static / AST contract ---------------- */

describe("indirect/kit module contract", () => {
  test("KIT_MODULE_SPECIFIER, KIT_EXPORTS, syntax, zero heavy static imports, zero hex/Carto/localStorage", () => {
    expect(KIT_MODULE_SPECIFIER).toBe("indirect/kit");
    const src = buildKitModule();
    const ast = parse(src, { ecmaVersion: "latest", sourceType: "module" }) as {
      body: Array<any>;
    };

    const exported: string[] = [];
    const staticImports: string[] = [];
    for (const stmt of ast.body) {
      if (stmt.type === "ImportDeclaration") {
        staticImports.push(String(stmt.source?.value));
      }
      if (stmt.type === "ExportNamedDeclaration") {
        if (stmt.declaration?.id?.name) exported.push(stmt.declaration.id.name);
        for (const d of stmt.declaration?.declarations ?? []) {
          if (d.id?.name) exported.push(d.id.name);
        }
      }
    }

    expect(staticImports).toEqual(["react"]);
    expect([...exported].sort()).toEqual([...KIT_EXPORTS].sort());

    // Zero hardcoded hex colors, zero localStorage, zero eval, zero Carto tiles.
    expect(src).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
    expect(src).not.toContain("localStorage");
    expect(src).not.toContain("cartocdn");
    expect(src).not.toMatch(/\beval\s*\(/);
    expect(src).toContain("https://tile.openstreetmap.org/{z}/{x}/{y}.png");
    expect(src).toContain("World_Topo_Map");
    expect(src).toContain("World_Imagery");
  });
});

/* ---------------- 2. Hooks & helpers ---------------- */

describe("indirect/kit hooks", () => {
  test("cssVar resolves live tokens, chained var(--...), and never returns var(--...)", () => {
    const { kit, cssVars } = createKitHarness({
      cssVars: {
        "--gu-brand": "rgb(48, 194, 179)",
        "--gu-text-muted": "rgb(180, 180, 180)",
        "--gu-text-dim": "var(--gu-text-muted)",
        "--gu-broken": "var(--nonexistent)",
      },
    });
    expect(kit.cssVar("--gu-brand")).toBe("rgb(48, 194, 179)");
    expect(kit.cssVar("gu-brand")).toBe("rgb(48, 194, 179)");
    expect(kit.cssVar("--gu-text-dim")).toBe("rgb(180, 180, 180)");
    expect(kit.cssVar("--gu-broken", "rgb(1, 2, 3)")).toBe("rgb(1, 2, 3)");
    expect(kit.cssVar("--missing", "rgb(9, 9, 9)")).toBe("rgb(9, 9, 9)");
    expect(kit.cssVar("--missing")).not.toContain("var(");
    cssVars["--gu-brand"] = "rgb(200, 100, 50)";
    expect(kit.cssVar("--gu-brand")).toBe("rgb(200, 100, 50)");
  });

  test("usePersistedState hydrates safely, blocks NaN, never saves on mount, and saves explicitly", async () => {
    const h = createKitHarness({
      guState: { rate: "6.5", years: NaN, badInf: Infinity, label: "Saved", extra: "kept" },
    });
    let api!: { state: any; setState: any; save: any; setAndSave: any };

    function App(props: any) {
      const [state, setState, save, setAndSave] = h.kit.usePersistedState(
        { rate: 5, years: 10, label: "Default", active: true },
        props,
      );
      api = { state, setState, save, setAndSave };
      return h.React.createElement("div", null, `${state.rate}:${state.years}:${state.label}`);
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, { years: NaN }));
    await h.flush();

    expect(api.state).toEqual({ rate: 6.5, years: 10, label: "Saved", active: true, extra: "kept" });
    // NEVER calls saveState on mount!
    expect(h.savedStates).toHaveLength(0);

    // NaN update cannot poison numeric field; explicit save() persists latest synchronously.
    api.setState((s: any) => ({ ...s, rate: 8, years: Number("nope") }));
    const saved = api.save();
    expect(saved.rate).toBe(8);
    expect(saved.years).toBe(10);
    expect(h.savedStates).toHaveLength(1);
    expect(h.savedStates[0].rate).toBe(8);

    // Pattern: setState(prev => { const next = ...; save(next); return next; })
    api.setState((prev: any) => {
      const next = { ...prev, label: "Updated" };
      api.save(next);
      return next;
    });
    expect(h.savedStates).toHaveLength(2);
    expect(h.savedStates[1].label).toBe("Updated");

    // setAndSave updates state AND persists in one call
    api.setAndSave((prev: any) => ({ ...prev, years: 25 }));
    await h.flush();
    expect(api.state.years).toBe(25);
    expect(h.savedStates).toHaveLength(3);
    expect(h.savedStates[2].years).toBe(25);

    root.unmount();
  });

  test("useGameLoop clamps dt, keeps latest callback ref, pauses cleanly, and cancels on unmount", async () => {
    const h = createKitHarness();
    const ticks: Array<{ dt: number; elapsed: number; tag: string }> = [];
    let setPaused!: (v: boolean) => void;
    let setTag!: (v: string) => void;

    function App() {
      const [paused, _setPaused] = h.React.useState(false);
      const [tag, _setTag] = h.React.useState("v1");
      setPaused = _setPaused;
      setTag = _setTag;
      h.kit.useGameLoop((dt: number, elapsed: number) => {
        ticks.push({ dt, elapsed, tag });
      }, { active: true, paused, maxDt: 0.05 });
      return h.React.createElement("div", null, `${tag}:${paused}`);
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();
    expect(h.rafQueue.size).toBe(1);

    h.stepRaf(1000);
    h.stepRaf(1016);
    // Huge 5-second background tab jump clamps to 0.05s
    h.stepRaf(6016);
    expect(ticks.map((t) => Number(t.dt.toFixed(4)))).toEqual([0, 0.016, 0.05]);
    expect(ticks[2].elapsed).toBeCloseTo(0.066, 5);

    // Re-render with new closure tag updates tick callback WITHOUT tearing down rAF
    setTag("v2");
    await h.flush();
    h.stepRaf(6036);
    expect(ticks[3].tag).toBe("v2");
    expect(ticks[3].dt).toBeCloseTo(0.02, 5);

    // Pausing stops scheduling rAF completely
    setPaused(true);
    await h.flush();
    expect(h.rafQueue.size).toBe(0);

    // Resuming starts cleanly with fresh timestamp (no huge dt spike from pause)
    setPaused(false);
    await h.flush();
    expect(h.rafQueue.size).toBe(1);
    h.stepRaf(20000);
    expect(ticks[4].dt).toBe(0);

    root.unmount();
    expect(h.rafQueue.size).toBe(0);
  });

  test("useGameInput guards Ctrl+R and text inputs, clears on blur/visibility, and supports bindHold", async () => {
    const h = createKitHarness();
    let pauses = 0;
    let restarts = 0;
    const actions: string[] = [];
    let inputApi!: { keysRef: { current: Record<string, boolean> }; bindHold: (name: string) => any };

    function App() {
      inputApi = h.kit.useGameInput({
        onPause: () => { pauses++; },
        onRestart: () => { restarts++; },
        onAction: (k: string) => { actions.push(k); },
        active: true,
      });
      return h.React.createElement("div", null, "game");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // Ctrl+R / Cmd+R MUST be ignored (never restarts game!)
    h.dispatchWin("keydown", { key: "r", code: "KeyR", ctrlKey: true, preventDefault() {} });
    h.dispatchWin("keydown", { key: "r", code: "KeyR", metaKey: true, preventDefault() {} });
    expect(restarts).toBe(0);

    // Typing inside <input> or contentEditable MUST be ignored
    const inputEl = h.document.createElement("input");
    const editableEl = h.document.createElement("div");
    editableEl.isContentEditable = true;
    h.dispatchWin("keydown", { key: "r", code: "KeyR", target: inputEl, preventDefault() {} });
    h.dispatchWin("keydown", { key: "p", code: "KeyP", target: editableEl, preventDefault() {} });
    expect(restarts).toBe(0);
    expect(pauses).toBe(0);

    // Plain R / P / Escape trigger callbacks (ignoring repeat)
    let spacePrevented = false;
    h.dispatchWin("keydown", { key: "r", code: "KeyR", repeat: false, preventDefault() {} });
    h.dispatchWin("keydown", { key: "r", code: "KeyR", repeat: true, preventDefault() {} });
    h.dispatchWin("keydown", { key: "Escape", code: "Escape", repeat: false, preventDefault() {} });
    h.dispatchWin("keydown", { key: " ", code: "Space", repeat: false, preventDefault() { spacePrevented = true; } });
    expect(restarts).toBe(1);
    expect(pauses).toBe(1);
    expect(spacePrevented).toBe(true);
    expect(actions).toEqual(["space"]);
    expect(inputApi.keysRef.current.space).toBe(true);

    // Holding ArrowLeft + KeyA then releasing KeyA keeps left=true
    h.dispatchWin("keydown", { key: "ArrowLeft", code: "ArrowLeft", preventDefault() {} });
    h.dispatchWin("keydown", { key: "a", code: "KeyA", preventDefault() {} });
    h.dispatchWin("keyup", { key: "a", code: "KeyA" });
    expect(inputApi.keysRef.current.left).toBe(true);

    // Window blur clears ALL held keys (zero stuck keys)
    h.dispatchWin("blur");
    expect(inputApi.keysRef.current.left).toBe(false);
    expect(inputApi.keysRef.current.space).toBe(false);

    // bindHold touch button sets/clears cleanly and clears on visibilitychange
    const hold = inputApi.bindHold("boost");
    hold.onPointerDown({ preventDefault() {} });
    expect(inputApi.keysRef.current.boost).toBe(true);
    h.document.hidden = true;
    h.dispatchDoc("visibilitychange");
    expect(inputApi.keysRef.current.boost).toBe(false);

    hold.onPointerDown({ preventDefault() {} });
    expect(inputApi.keysRef.current.boost).toBe(true);
    hold.onPointerCancel();
    expect(inputApi.keysRef.current.boost).toBe(false);

    root.unmount();
  });

  test("useGameInput keeps onPause/onRestart active while active=false (paused) and clears movement keys", async () => {
    const h = createKitHarness();
    let pauses = 0;
    let restarts = 0;
    const actions: string[] = [];
    let setActive!: (v: boolean) => void;
    let inputApi!: { keysRef: { current: Record<string, boolean> } };

    function App() {
      const [active, _setActive] = h.React.useState(true);
      setActive = _setActive;
      inputApi = h.kit.useGameInput({
        onPause: () => { pauses++; },
        onRestart: () => { restarts++; },
        onAction: (k: string) => { actions.push(k); },
        active,
      });
      return h.React.createElement("div", null, active ? "play" : "paused");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    h.dispatchWin("keydown", { key: "ArrowRight", code: "ArrowRight", preventDefault() {} });
    expect(inputApi.keysRef.current.right).toBe(true);

    // Pause -> active=false must clear held movement keys immediately
    setActive(false);
    await h.flush();
    expect(inputApi.keysRef.current.right).toBe(false);

    // While paused (active=false), movement keys are ignored, but P / Escape / R still work to resume or restart!
    h.dispatchWin("keydown", { key: "ArrowLeft", code: "ArrowLeft", preventDefault() {} });
    expect(inputApi.keysRef.current.left).toBe(false);
    expect(actions).toEqual(["right"]);

    h.dispatchWin("keydown", { key: "p", code: "KeyP", repeat: false, preventDefault() {} });
    h.dispatchWin("keydown", { key: "Escape", code: "Escape", repeat: false, preventDefault() {} });
    h.dispatchWin("keydown", { key: "r", code: "KeyR", repeat: false, preventDefault() {} });
    expect(pauses).toBe(2);
    expect(restarts).toBe(1);

    root.unmount();
  });

  test("useAudioSynth lazily creates AudioContext, compresses output, mutes active voices, and closes on unmount", async () => {
    let created = 0;
    let resumed = 0;
    let closed = 0;
    let compressors = 0;
    const oscs: Array<{ started: boolean; stopped: boolean; type: string }> = [];

    class MockAudioContext {
      state = "suspended";
      currentTime = 1.0;
      destination = { kind: "dest" };
      constructor() { created++; }
      resume() { resumed++; this.state = "running"; return Promise.resolve(); }
      close() { closed++; this.state = "closed"; return Promise.resolve(); }
      createGain() {
        return {
          gain: {
            value: 1,
            setValueAtTime() {},
            linearRampToValueAtTime() {},
            exponentialRampToValueAtTime() {},
            setTargetAtTime() {},
            cancelScheduledValues() {},
          },
          connect() {},
          disconnect() {},
        };
      }
      createDynamicsCompressor() {
        compressors++;
        return {
          threshold: { value: 0 },
          knee: { value: 0 },
          ratio: { value: 0 },
          attack: { value: 0 },
          release: { value: 0 },
          connect() {},
        };
      }
      createOscillator() {
        const rec = { started: false, stopped: false, type: "sine" };
        oscs.push(rec);
        return {
          get type() { return rec.type; },
          set type(v: string) { rec.type = v; },
          frequency: { value: 440, setValueAtTime() {}, exponentialRampToValueAtTime() {} },
          connect() {},
          disconnect() {},
          start() { rec.started = true; },
          stop() { rec.stopped = true; },
          onended: null as any,
        };
      }
    }

    const h = createKitHarness({ AudioContextCtor: MockAudioContext });
    let audio!: any;

    function App() {
      audio = h.kit.useAudioSynth();
      return h.React.createElement("div", null, audio.muted ? "muted" : "live");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // Lazy: AudioContext is NOT constructed on mount!
    expect(created).toBe(0);

    expect(audio.unlock()).toBe(true);
    expect(created).toBe(1);
    expect(resumed).toBe(1);
    expect(compressors).toBe(1);

    audio.tone(440, 0.1, "sine", 0.2);
    for (const preset of ["click", "pickup", "jump", "hit", "boost", "win", "lose", "chime"]) {
      audio.sfx(preset);
    }
    expect(oscs.length).toBeGreaterThan(10);

    // Polyphonic notes silenced on mute + new notes blocked while muted
    const beforeNotes = oscs.length;
    audio.noteOn("C4", 261.63);
    audio.noteOn("E4", 329.63);
    expect(oscs.length).toBe(beforeNotes + 2);
    expect(oscs[beforeNotes].stopped).toBe(false);

    audio.toggleMuted();
    await h.flush();
    expect(audio.muted).toBe(true);
    expect(oscs[beforeNotes].stopped).toBe(true);
    expect(oscs[beforeNotes + 1].stopped).toBe(true);

    const mutedCount = oscs.length;
    audio.tone(880, 0.1);
    audio.sfx("jump");
    expect(oscs.length).toBe(mutedCount);

    // Unmount closes AudioContext cleanly
    root.unmount();
    expect(closed).toBe(1);
  });

  test("useCanvas2D resizes backing store only when size changes and applies DPR transform", async () => {
    const h = createKitHarness();
    const transforms: number[][] = [];
    const draws: Array<{ width: number; height: number; dpr: number }> = [];
    let widthSets = 0;
    let setTick!: (n: number) => void;
    let canvasEl!: any;

    function App() {
      const ref = h.React.useRef(null);
      const [tick, _setTick] = h.React.useState(0);
      setTick = _setTick;
      h.kit.useCanvas2D(ref, (_ctx: any, dims: any) => {
        draws.push(dims);
      }, [tick]);
      return h.React.createElement("canvas", {
        ref: (el: any) => {
          ref.current = el;
          if (el && !canvasEl) {
            canvasEl = el;
            let _w = 0;
            let _h = 0;
            Object.defineProperty(el, "width", {
              get: () => _w,
              set: (v) => { widthSets++; _w = v; },
            });
            Object.defineProperty(el, "height", {
              get: () => _h,
              set: (v) => { _h = v; },
            });
            el.clientWidth = 400;
            el.clientHeight = 250;
            el.getContext = () => ({
              setTransform: (...args: number[]) => transforms.push(args),
            });
          }
        },
      });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(draws).toEqual([{ width: 400, height: 250, dpr: 2 }]);
    expect(widthSets).toBe(1);
    expect(canvasEl.width).toBe(800);
    expect(canvasEl.height).toBe(500);
    expect(transforms[0]).toEqual([2, 0, 0, 2, 0, 0]);

    // Deps update redraws WITHOUT reallocating canvas backing store
    setTick(1);
    await h.flush();
    expect(draws).toHaveLength(2);
    expect(widthSets).toBe(1);

    // ResizeObserver triggers backing-store resize when CSS dims actually change
    canvasEl.clientWidth = 500;
    canvasEl.clientHeight = 300;
    h.resizeObservers[0].cb();
    expect(widthSets).toBe(2);
    expect(canvasEl.width).toBe(1000);
    expect(canvasEl.height).toBe(600);

    root.unmount();
    expect(h.resizeObservers[0].disconnected).toBe(true);
  });

  test("useThreeStage lazy-loads three, resizes camera/renderer cleanly, and recursively disposes on unmount", async () => {
    const disposed: string[] = [];
    const setSizeCalls: Array<[number, number, boolean]> = [];
    let aspectUpdates = 0;
    let userCleanups = 0;

    const mockThree = {
      Scene: class {
        children: any[] = [];
        background = { isTexture: true, dispose: () => disposed.push("bgTex") };
        add(obj: any) { this.children.push(obj); }
        traverse(fn: (o: any) => void) {
          for (const c of this.children) fn(c);
        }
      },
      PerspectiveCamera: class {
        aspect: number;
        position = { set() {} };
        constructor(_fov: number, aspect: number) { this.aspect = aspect; }
        updateProjectionMatrix() { aspectUpdates++; }
      },
      WebGLRenderer: class {
        domElement = makeEl(1, { tagName: "CANVAS" });
        pixelRatio = 1;
        renders = 0;
        setPixelRatio(r: number) { this.pixelRatio = r; }
        setSize(w: number, h: number, updateStyle: boolean) { setSizeCalls.push([w, h, updateStyle]); }
        render() { this.renders++; }
        dispose() { disposed.push("renderer"); }
      },
    };

    const h = createKitHarness({ dynamicImports: { three: mockThree } });
    let containerEl!: MockEl;

    function App() {
      const ref = h.React.useRef(null);
      h.kit.useThreeStage(ref, ({ scene }: any) => {
        scene.add({
          geometry: { dispose: () => disposed.push("geo") },
          material: [
            { map: { isTexture: true, dispose: () => disposed.push("tex") }, dispose: () => disposed.push("mat0") },
            { dispose: () => disposed.push("mat1") },
          ],
        });
        return () => { userCleanups++; };
      }, []);
      return h.React.createElement("div", {
        ref: (el: MockEl | null) => {
          ref.current = el;
          if (el) { containerEl = el; el.clientWidth = 600; el.clientHeight = 300; }
        },
      });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(containerEl.childNodes).toHaveLength(1);
    expect(containerEl.childNodes[0].style.width).toBe("100%");
    expect(setSizeCalls[0]).toEqual([600, 300, false]);

    containerEl.clientWidth = 400;
    containerEl.clientHeight = 200;
    h.resizeObservers[0].cb();
    expect(setSizeCalls[1]).toEqual([400, 200, false]);
    expect(aspectUpdates).toBe(1);

    root.unmount();
    expect(userCleanups).toBe(1);
    expect(disposed).toEqual(["geo", "tex", "mat0", "mat1", "bgTex", "renderer"]);
  });

  test("useThreeStage auto-renders initial frame, supports onFrame(dt) loop, and cancels rAF on unmount", async () => {
    let renderCalls = 0;
    const frameDts: number[] = [];
    const mockThree = {
      Scene: class { traverse() {} },
      PerspectiveCamera: class {
        aspect: number;
        position = { set() {} };
        constructor(_fov: number, aspect: number) { this.aspect = aspect; }
        updateProjectionMatrix() {}
      },
      WebGLRenderer: class {
        domElement = makeEl(1, { tagName: "CANVAS" });
        setPixelRatio() {}
        setSize() {}
        render() { renderCalls++; }
        dispose() {}
      },
    };
    const h = createKitHarness({ dynamicImports: { three: mockThree } });
    function App() {
      const ref = h.React.useRef(null);
      h.kit.useThreeStage(ref, () => ({
        onFrame(dt: number) { frameDts.push(dt); },
      }), []);
      return h.React.createElement("div", {
        ref: (el: MockEl | null) => {
          ref.current = el;
          if (el) { el.clientWidth = 320; el.clientHeight = 200; }
        },
      });
    }
    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(renderCalls).toBe(1); // initial auto-render after setup!
    h.stepRaf(1000);
    h.stepRaf(1016);
    h.stepRaf(2000); // clamped to 0.05s!
    expect(frameDts.length).toBe(3);
    expect(frameDts[1]).toBeCloseTo(0.016, 4);
    expect(frameDts[2]).toBe(0.05);
    expect(renderCalls).toBe(4);

    root.unmount();
    expect(h.rafQueue.size).toBe(0);
  });

  test("useChart creates Chart once, updates in-place with update('none') on deps/theme change, and destroys on unmount", async () => {
    let constructions = 0;
    const updates: string[] = [];
    let destroys = 0;
    const instances: MockChart[] = [];

    class MockChart {
      config: any;
      data: any;
      options: any;
      constructor(_canvas: any, cfg: any) {
        constructions++;
        this.config = { type: cfg.type };
        this.data = cfg.data;
        this.options = cfg.options;
        instances.push(this);
      }
      update(mode: string) { updates.push(mode); }
      destroy() { destroys++; }
    }

    const h = createKitHarness({
      cssVars: { "--gu-brand": "rgb(40, 180, 160)" },
      dynamicImports: { "chart.js": { Chart: MockChart, default: MockChart } },
    });
    let setVals!: (xs: number[]) => void;

    function App() {
      const ref = h.React.useRef(null);
      const [vals, _setVals] = h.React.useState([1, 2, 3]);
      setVals = _setVals;
      h.kit.useChart(ref, (colors: any) => ({
        type: "line",
        data: { labels: ["A", "B", "C"], datasets: [{ label: "S", data: vals, borderColor: colors.brand }] },
        options: { responsive: true },
      }), [vals]);
      return h.React.createElement("canvas", { ref });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(constructions).toBe(1);
    expect(instances[0].data.datasets[0].borderColor).toBe("rgb(40, 180, 160)");

    // Deps update updates in-place via update("none") — NEVER destroys/recreates!
    setVals([4, 5, 6]);
    await h.flush();
    expect(constructions).toBe(1);
    expect(updates).toEqual(["none"]);
    expect(instances[0].data.datasets[0].data).toEqual([4, 5, 6]);

    // Theme change MutationObserver updates colors in-place too
    h.cssVars["--gu-brand"] = "rgb(180, 60, 120)";
    h.mutationObservers[0].cb();
    expect(constructions).toBe(1);
    expect(updates).toEqual(["none", "none"]);
    expect(instances[0].data.datasets[0].borderColor).toBe("rgb(180, 60, 120)");

    root.unmount();
    expect(destroys).toBe(1);
  });

  test("useLeafletMap uses keyless OSM tiles, never calls fitBounds on selectedId change, and removes map on unmount", async () => {
    const tileUrls: string[] = [];
    let fitBoundsCalls = 0;
    const flyToCalls: any[] = [];
    let invalidateCalls = 0;
    let mapRemoved = false;
    const styledLayers: Array<{ style: any; front: boolean }> = [];

    const mockLeaflet = {
      map: () => ({
        getZoom: () => 12,
        setView() {},
        fitBounds() { fitBoundsCalls++; },
        flyTo(coords: any, zoom: number) { flyToCalls.push([coords, zoom]); },
        invalidateSize() { invalidateCalls++; },
        removeLayer() {},
        remove() { mapRemoved = true; },
      }),
      control: {
        zoom: () => ({ addTo() { return this; } }),
      },
      tileLayer: (url: string) => {
        tileUrls.push(url);
        return { addTo() { return this; } };
      },
      layerGroup: () => ({
        clearLayers() {},
        addTo() { return this; },
      }),
      latLngBounds: (pts: any[]) => ({ pts }),
      circleMarker: (_coords: any, style: any) => {
        const rec = { style, front: false };
        styledLayers.push(rec);
        return {
          bindPopup() { return this; },
          bindTooltip() { return this; },
          on() { return this; },
          addTo() { return this; },
          setStyle(next: any) { rec.style = next; },
          bringToFront() { rec.front = true; },
        };
      },
    };

    const h = createKitHarness({ dynamicImports: { leaflet: mockLeaflet } });
    let setSel!: (id: string | null) => void;
    let mapApi!: any;

    function App() {
      const ref = h.React.useRef(null);
      const [sel, _setSel] = h.React.useState(null);
      setSel = _setSel;
      mapApi = h.kit.useLeafletMap(ref, {
        center: [35.68, 139.76],
        zoom: 12,
        markers: [
          { id: "a", lat: 35.68, lng: 139.76, title: "Tokyo" },
          { id: "b", lat: 35.69, lng: 139.7, title: "Shinjuku" },
        ],
        selectedId: sel,
      });
      return h.React.createElement("div", { ref });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(tileUrls[0]).toBe("https://tile.openstreetmap.org/{z}/{x}/{y}.png");
    expect(fitBoundsCalls).toBe(1);

    // Changing selectedId restyles in place and NEVER calls fitBounds again!
    setSel("b");
    await h.flush();
    expect(fitBoundsCalls).toBe(1);
    expect(styledLayers[1].style.radius).toBe(10);
    expect(styledLayers[1].front).toBe(true);

    mapApi.flyTo(35.69, 139.7, 15);
    expect(flyToCalls).toEqual([[[35.69, 139.7], 15]]);

    h.resizeObservers[0].cb();
    h.stepRaf(16);
    expect(invalidateCalls).toBe(1);

    root.unmount();
    expect(mapRemoved).toBe(true);
  });

  test("useStopwatch and useCountdown use wall-clock Date.now(), proper formatting, and reload-safe snapshots", async () => {
    const h = createKitHarness();
    const realNow = Date.now;
    let fakeNow = 1_700_000_000_000;
    Date.now = () => fakeNow;
    let completed = 0;
    let sw!: any;
    let cd!: any;

    try {
      function App() {
        sw = h.kit.useStopwatch({ elapsedMs: 1840, running: false });
        cd = h.kit.useCountdown(1500, { onComplete: () => { completed++; } });
        return h.React.createElement("div", null, `${sw.display}|${cd.display}`);
      }

      const root = h.ReactDOMClient.createRoot(h.body);
      root.render(h.React.createElement(App, null));
      await h.flush();

      // Stopwatch formats with '.' decimal separator
      expect(sw.display).toBe("00:01.84");
      expect(sw.status).toBe("paused");
      expect(cd.display).toBe("25:00");
      expect(cd.status).toBe("idle");

      // Start stopwatch, advance wall clock by 2.5s, lap, pause
      sw.start();
      await h.flush();
      expect(sw.status).toBe("running");
      const runningSnap = sw.snapshot();
      expect(runningSnap.running).toBe(true);
      expect(runningSnap.startedAt).toBe(fakeNow);

      fakeNow += 2500;
      h.stepRaf(16);
      await h.flush();
      expect(sw.display).toBe("00:04.34");
      sw.lap();
      sw.pause();
      await h.flush();
      expect(sw.status).toBe("paused");
      expect(sw.laps).toEqual([4340]);

      // Start countdown, advance 1s -> "24:59", then finish -> "00:00" & onComplete once
      cd.start();
      await h.flush();
      fakeNow += 1000;
      h.stepRaf(32);
      await h.flush();
      expect(cd.display).toBe("24:59");
      expect(cd.status).toBe("running");

      fakeNow += 1_500_000;
      h.stepRaf(48);
      await h.flush();
      expect(cd.display).toBe("00:00");
      expect(cd.status).toBe("done");
      expect(completed).toBe(1);

      root.unmount();
    } finally {
      Date.now = realNow;
    }
  });
});

/* ---------------- 3. UI Components ---------------- */

describe("indirect/kit UI components", () => {
  test("GameStage renders HUD, contextual pause/mute, overlays, and touch controls only while playing", async () => {
    const h = createKitHarness();
    let setStatus!: (s: string) => void;
    let starts = 0;
    let pauses = 0;
    let mutes = 0;

    function App() {
      const [status, _setStatus] = h.React.useState("menu");
      setStatus = _setStatus;
      return h.React.createElement(
        h.kit.GameStage,
        {
          status,
          title: "Astro Drift",
          score: 42,
          best: 120,
          muted: false,
          onToggleMute: () => { mutes++; },
          onStart: () => { starts++; },
          onPause: () => { pauses++; },
          onRestart: () => { starts++; },
          touchLeft: h.React.createElement("button", { className: "gu-touch-btn" }, "L"),
          touchRight: h.React.createElement("button", { className: "gu-touch-btn-primary" }, "Fire"),
        },
        h.React.createElement("canvas", null),
      );
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // On "menu": NO Pause button, NO touch controls, Start overlay visible
    const menuBtns = findAll(h.body, (el) => el.tagName === "BUTTON");
    expect(menuBtns.some((b) => b.textContent === "Pause")).toBe(false);
    expect(menuBtns.some((b) => b.textContent === "Play")).toBe(true);
    expect(findAll(h.body, (el) => (el.attrs.class || "").includes("gu-touch-controls"))).toHaveLength(0);

    // Click Play button
    menuBtns.find((b) => b.textContent === "Play")!.listeners.click[0].fn({});
    expect(starts).toBe(1);

    // On "playing": Pause + Mute + Touch controls visible, overlays hidden
    setStatus("playing");
    await h.flush();
    const playBtns = findAll(h.body, (el) => el.tagName === "BUTTON");
    expect(playBtns.some((b) => b.textContent === "Pause")).toBe(true);
    expect(playBtns.some((b) => b.textContent === "Sound")).toBe(true);
    expect(findAll(h.body, (el) => (el.attrs.class || "").includes("gu-touch-controls"))).toHaveLength(1);
    playBtns.find((b) => b.textContent === "Pause")!.listeners.click[0].fn({});
    playBtns.find((b) => b.textContent === "Sound")!.listeners.click[0].fn({});
    expect(pauses).toBe(1);
    expect(mutes).toBe(1);

    // On "gameover": Pause button gone again, Play again visible
    setStatus("gameover");
    await h.flush();
    const overBtns = findAll(h.body, (el) => el.tagName === "BUTTON");
    expect(overBtns.some((b) => b.textContent === "Pause")).toBe(false);
    expect(overBtns.some((b) => b.textContent === "Play again")).toBe(true);

    root.unmount();
  });

  test("KpiGrid, SliderField, SegmentedTabs, and ChipGroup render semantic classes, ARIA states, and callbacks", async () => {
    const h = createKitHarness();
    const changes: number[] = [];
    const commits: number[] = [];
    let activeTab = "week";
    let activeChips = ["a"];

    function App() {
      return h.React.createElement(
        "div",
        { className: "gu-root gu-stack" },
        h.React.createElement(h.kit.KpiGrid, {
          items: [
            { label: "Growth", value: "+18%", sub: "MoM", tone: "ok" },
            { label: "Risk", value: "Low", tone: "brand" },
          ],
        }),
        h.React.createElement(h.kit.SliderField, {
          label: "Rate",
          value: 25,
          min: 0,
          max: 100,
          unit: "%",
          onChange: (n: number) => changes.push(n),
          onCommit: (n: number) => commits.push(n),
        }),
        h.React.createElement(h.kit.SegmentedTabs, {
          options: [{ value: "day", label: "Day" }, { value: "week", label: "Week" }],
          value: activeTab,
          onChange: (v: string) => { activeTab = v; },
        }),
        h.React.createElement(h.kit.ChipGroup, {
          options: ["a", "b"],
          value: activeChips,
          onChange: (v: string[]) => { activeChips = v; },
        }),
      );
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // KpiGrid
    expect(findAll(h.body, (el) => (el.attrs.class || "").includes("gu-kpi-item"))).toHaveLength(2);
    expect(h.body.textContent).toContain("+18%");
    expect(h.body.textContent).toContain("MoM");

    // SliderField
    const slider = findAll(h.body, (el) => el.tagName === "INPUT")[0];
    expect(slider.attrs.class).toBe("gu-slider");
    expect(slider.style["--p"]).toContain("25.00%");
    slider.listeners.input[0].fn({ target: { value: "60" } });
    slider.listeners.pointerup[0].fn({ target: { value: "60" } });
    expect(changes).toEqual([60]);
    expect(commits).toEqual([60]);

    // SegmentedTabs
    const tabs = findAll(h.body, (el) => el.attrs.role === "tab");
    expect(tabs).toHaveLength(2);
    expect(tabs[0].attrs["aria-selected"]).toBe("false");
    expect(tabs[1].attrs["aria-selected"]).toBe("true");
    tabs[0].listeners.click[0].fn({});
    expect(activeTab).toBe("day");

    // ChipGroup (multi-select)
    const chips = findAll(h.body, (el) => el.tagName === "BUTTON" && (el.attrs.class || "").includes("gu-chip"));
    expect(chips[0].attrs["aria-pressed"]).toBe("true");
    expect(chips[1].attrs["aria-pressed"]).toBe("false");
    chips[1].listeners.click[0].fn({});
    expect(activeChips).toEqual(["a", "b"]);

    root.unmount();
  });
});

/* ---------------- 4. widget-doc.ts P0/P1 fixes ---------------- */

describe("widget-doc.ts host, shim, and CSS fixes", () => {
  test("buildReactShimModule exports createRef/Suspense/StrictMode/useInsertionEffect/flushSync and __jsx preserves children + key", () => {
    const shimSrc = buildReactShimModule();
    const ast = parse(shimSrc, { ecmaVersion: "latest", sourceType: "module" }) as { body: any[] };
    const names = new Set<string>();
    for (const stmt of ast.body) {
      if (stmt.type !== "ExportNamedDeclaration") continue;
      for (const d of stmt.declaration?.declarations ?? []) {
        if (d.id?.name) names.add(d.id.name);
      }
    }
    for (const req of ["createRef", "Suspense", "StrictMode", "useInsertionEffect", "flushSync", "jsx", "jsxs", "jsxDEV"]) {
      expect(names.has(req)).toBe(true);
    }

    // Evaluate __jsx against the real embedded REACT_RUNTIME_JS
    const win: Record<string, any> = {};
    new Function("window", "document", REACT_RUNTIME_JS)(win, {});
    const shimBody = shimSrc
      .replace(/export\s+default\s+React;/, "")
      .replace(/\bexport\s+const\s+/g, "const ") +
      "\nreturn { jsx, jsxs, jsxDEV, createRef, Suspense, StrictMode, useInsertionEffect, flushSync };";
    const mod = new Function("window", shimBody)(win);

    // P0 #5: 3rd argument `key` MUST set element.key and NEVER overwrite props.children!
    const el1 = mod.jsx("li", { className: "row", children: "Item text" }, "row-7");
    expect(el1.key).toBe("row-7");
    expect(el1.props.children).toBe("Item text");
    expect(el1.props.className).toBe("row");

    const el2 = mod.jsxDEV("ul", { children: [el1] }, "list-0", true, { fileName: "a.tsx" }, null);
    expect(el2.key).toBe("list-0");
    expect(Array.isArray(el2.props.children)).toBe(true);
    expect(el2.props.children).toHaveLength(1);

    expect(mod.createRef()).toEqual({ current: null });
    expect(mod.Suspense).toBeDefined();
    expect(["function", "symbol"]).toContain(typeof mod.Suspense);
    expect(mod.StrictMode).toBeDefined();
    expect(typeof mod.useInsertionEffect).toBe("function");
    expect(mod.flushSync(() => 42)).toBe(42);
  });

  test("buildJsxImportMap maps indirect/kit when kit URL is provided", () => {
    const parsed = JSON.parse(
      buildJsxImportMap({
        react: "/lib/react-shim.js",
        kit: "/lib/kit.js",
        libs: { three: "/lib/three.js" },
      }),
    );
    expect(parsed.imports["indirect/kit"]).toBe("/lib/kit.js");
    expect(parsed.imports.react).toBe("/lib/react-shim.js");
  });

  test("buildRuntimeScript fixes P0 #8 ($render resize gate), P0 #3 (__syncSlider max), P0 #10 (capture gesture + bubble scroll), and P1 #19 (body observer)", () => {
    const code = buildRuntimeScript({ stateJSON: "{}", lintMode: false });
    let rect = { width: 400, height: 220 };
    const posted: any[] = [];
    const winListeners: Record<string, Array<{ fn: any; capture: boolean; once: boolean }>> = {};
    const docListeners: Record<string, Array<{ fn: any; capture: boolean }>> = {};
    const observedTargets: any[] = [];

    const sliderEl = makeEl(1, { tagName: "INPUT" });
    sliderEl.type = "range";
    sliderEl.min = "-100";
    sliderEl.max = "";
    sliderEl.value = "-50";

    const mockBody = makeEl(1, { tagName: "BODY" });
    mockBody.getBoundingClientRect = () => rect;
    const mockRoot = makeEl(1, { tagName: "DIV" });
    mockRoot.getBoundingClientRect = () => rect;

    const mockDoc: any = {
      readyState: "complete",
      documentElement: makeEl(1, { tagName: "HTML" }),
      body: mockBody,
      querySelector: (sel: string) => (sel === ".gu-root" ? mockRoot : null),
      querySelectorAll: (sel: string) => (sel.includes('type="range"') ? [sliderEl] : []),
      addEventListener(type: string, fn: any, opts?: any) {
        const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
        (docListeners[type] ||= []).push({ fn, capture });
      },
      removeEventListener(type: string, fn: any, opts?: any) {
        const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
        const arr = docListeners[type];
        if (!arr) return;
        const idx = arr.findIndex((e) => e.fn === fn && e.capture === capture);
        if (idx >= 0) arr.splice(idx, 1);
      },
    };

    const mockWin: any = {
      document: mockDoc,
      devicePixelRatio: 1,
      focus() {},
      postMessage() {},
      parent: { postMessage: (msg: any) => posted.push(msg) },
      addEventListener(type: string, fn: any, opts?: any) {
        const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
        const once = !!(opts && typeof opts === "object" && opts.once);
        (winListeners[type] ||= []).push({ fn, capture, once });
      },
      removeEventListener(type: string, fn: any, opts?: any) {
        const capture = typeof opts === "boolean" ? opts : !!opts?.capture;
        const arr = winListeners[type];
        if (!arr) return;
        const idx = arr.findIndex((e) => e.fn === fn && e.capture === capture);
        if (idx >= 0) arr.splice(idx, 1);
      },
    };
    mockWin.window = mockWin;

    class MockMO {
      observe(target: any) { observedTargets.push(target); }
      disconnect() {}
    }

    new Function(
      "window",
      "document",
      "requestAnimationFrame",
      "cancelAnimationFrame",
      "MutationObserver",
      code,
    )(mockWin, mockDoc, () => 0, () => {}, MockMO);

    // P1 #19: Both MutationObservers attach to document.body (not .gu-root)
    expect(observedTargets).toEqual([mockBody, mockBody]);

    // P0 #3: min=-100, max="" defaults max to 100 -> val=-50 is 25% (NOT 50%!)
    expect(sliderEl.style["--p"]).toContain("25.00%");

    // P0 #8: $render only calls onResize when width OR height actually changes
    const resizes: number[] = [];
    mockWin.__gu.onResize((h: number) => resizes.push(h));
    mockWin.__gu.render();
    mockWin.__gu.render();
    mockWin.__gu.render();
    expect(resizes).toEqual([220]);
    rect = { width: 500, height: 220 };
    mockWin.__gu.render();
    expect(resizes).toEqual([220, 220]);

    // P0 #10: Capture-phase keydown unlocks trusted gesture BEFORE target handlers,
    // and widget window keydown runs BEFORE runtime Space/Arrow preventDefault()!
    let sawPreventedInWidget = true;
    const widgetKeyHandler = (ev: any) => {
      sawPreventedInWidget = ev.defaultPrevented;
    };
    mockWin.addEventListener("keydown", widgetKeyHandler);

    const inputTarget = makeEl(1, { tagName: "INPUT" });
    const enterEv = {
      key: "Enter",
      isTrusted: true,
      target: inputTarget,
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; },
    };
    // Simulate DOM capture -> target -> bubble
    for (const l of [...(winListeners.keydown || [])].filter((x) => x.capture)) l.fn(enterEv);
    const gestureAttachedInTarget = mockWin.__gu.attach({ key: "k", content: "first-enter-ok" });
    expect(gestureAttachedInTarget).toBe(true);

    // Now test Space key: widget window handler sees defaultPrevented=false, then runtime prevents scroll!
    const canvasTarget = makeEl(1, { tagName: "CANVAS" });
    const spaceEv = {
      key: " ",
      isTrusted: true,
      target: canvasTarget,
      defaultPrevented: false,
      preventDefault() { this.defaultPrevented = true; },
    };
    for (const l of [...(winListeners.keydown || [])].filter((x) => x.capture)) l.fn(spaceEv);
    for (const l of [...(winListeners.keydown || [])].filter((x) => !x.capture)) l.fn(spaceEv);
    expect(sawPreventedInWidget).toBe(false);
    expect(spaceEv.defaultPrevented).toBe(true);

    // Cleanup once & signal keydown listeners cleanly
    mockWin.removeEventListener("keydown", widgetKeyHandler);
    const ac = new AbortController();
    mockWin.addEventListener("keydown", () => {}, { signal: ac.signal });
    ac.abort();
    const onceEv = { key: " ", target: mockBody, defaultPrevented: false, preventDefault() { this.defaultPrevented = true; } };
    for (const l of [...(winListeners.keydown || [])].filter((x) => !x.capture)) l.fn(onceEv);
    // All widget key listeners were removed/aborted, target is body -> no scroll block!
    expect(onceEv.defaultPrevented).toBe(false);
  });

  test("WIDGET_BASE_CSS applies zero-specificity min-width, visible vertical overflow, and script-safe fullscreen stage rule", () => {
    expect(WIDGET_BASE_CSS).toContain(":where(.gu-root *) { min-width: 0; }");
    expect(WIDGET_BASE_CSS).not.toContain(".gu-root * { min-width: 0; }");
    expect(WIDGET_BASE_CSS).toContain("overflow-x: clip;\n  overflow-y: visible;");
    expect(WIDGET_BASE_CSS).toContain(
      'html[data-fullscreen="true"] :not(:has(> :not(.gu-game-stage):not(script):not(style))) > .gu-game-stage',
    );
    expect(WIDGET_BASE_CSS).toContain(".gu-stage-overlay");
    expect(WIDGET_BASE_CSS).toContain("button.gu-hud-pill");
    expect(WIDGET_BASE_CSS).not.toMatch(/#[0-9a-fA-F]{3,8}\b/);
  });
});

/* ---------------- 5. Audit regression tests ---------------- */

describe("indirect/kit audit regression fixes", () => {
  test("useCountdown never deadlocks when onComplete immediately calls reset(10); start() or start()", async () => {
    const h = createKitHarness();
    const realNow = Date.now;
    let fakeNow = 1_700_000_000_000;
    Date.now = () => fakeNow;
    let resetCycles = 0;
    let restartCycles = 0;
    let cdReset!: any;
    let cdRestart!: any;

    try {
      function App() {
        cdReset = h.kit.useCountdown(2, {
          onComplete: () => {
            resetCycles++;
            if (resetCycles === 1) {
              cdReset.reset(10);
              cdReset.start();
            }
          },
        });
        cdRestart = h.kit.useCountdown(2, {
          onComplete: () => {
            restartCycles++;
            if (restartCycles === 1) {
              cdRestart.start();
            }
          },
        });
        return h.React.createElement("div", null, `${cdReset.display}|${cdRestart.display}`);
      }

      const root = h.ReactDOMClient.createRoot(h.body);
      root.render(h.React.createElement(App, null));
      await h.flush();

      cdReset.start();
      cdRestart.start();
      await h.flush();
      expect(cdReset.status).toBe("running");
      expect(cdRestart.status).toBe("running");

      // Advance past initial 2s so both onComplete handlers immediately restart.
      fakeNow += 2000;
      h.stepRaf(16);
      await h.flush();
      expect(resetCycles).toBe(1);
      expect(restartCycles).toBe(1);
      expect(cdReset.status).toBe("running");
      expect(cdReset.display).toBe("00:10");
      expect(cdRestart.status).toBe("running");
      expect(cdRestart.display).toBe("00:02");

      // Next rAF frames MUST keep ticking (no effect dependency deadlock!).
      fakeNow += 3000;
      h.stepRaf(32);
      await h.flush();
      expect(cdReset.display).toBe("00:07");
      expect(cdReset.status).toBe("running");
      expect(restartCycles).toBe(2);
      expect(cdRestart.status).toBe("done");

      root.unmount();
    } finally {
      Date.now = realNow;
    }
  });

  test("useChart destroys on conditional canvas unmount and creates a fresh Chart on tab remount", async () => {
    let constructions = 0;
    const updates: string[] = [];
    let destroys = 0;
    const instances: Array<{ canvas: any; destroyed: boolean; data: any }> = [];

    class MockChart {
      canvas: any;
      config: any;
      data: any;
      options: any;
      destroyed = false;
      constructor(canvas: any, cfg: any) {
        constructions++;
        this.canvas = canvas;
        this.config = { type: cfg.type };
        this.data = cfg.data;
        this.options = cfg.options;
        instances.push(this);
      }
      update(mode: string) {
        updates.push(mode);
      }
      destroy() {
        this.destroyed = true;
        destroys++;
      }
    }

    const h = createKitHarness({
      cssVars: { "--gu-brand": "rgb(40, 180, 160)" },
      dynamicImports: { "chart.js": { Chart: MockChart, default: MockChart } },
    });
    let setTab!: (t: "chart" | "table") => void;
    let setVals!: (xs: number[]) => void;
    let chartRefApi!: { current: any };

    function App() {
      const ref = h.React.useRef(null);
      const [tab, _setTab] = h.React.useState("chart");
      const [vals, _setVals] = h.React.useState([1, 2, 3]);
      setTab = _setTab;
      setVals = _setVals;
      chartRefApi = h.kit.useChart(ref, (colors: any) => ({
        type: "bar",
        data: { labels: ["A", "B", "C"], datasets: [{ label: "V", data: vals, backgroundColor: colors.brand }] },
        options: { responsive: true },
      }), [tab, vals]);
      return tab === "chart"
        ? h.React.createElement("canvas", { ref, "data-tab": "chart" })
        : h.React.createElement("table", null, "table view");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    expect(constructions).toBe(1);
    const firstCanvas = instances[0].canvas;
    expect(firstCanvas).toBeTruthy();

    // Tab switch away unmounts <canvas>: Chart MUST be destroyed immediately (no leak).
    setTab("table");
    await h.flush();
    expect(destroys).toBe(1);
    expect(instances[0].destroyed).toBe(true);
    expect(chartRefApi.current).toBeNull();

    // Tab switch back mounts a brand-new <canvas>: MUST construct fresh Chart on the new canvas!
    setTab("chart");
    await h.flush();
    expect(constructions).toBe(2);
    expect(instances[1].canvas).not.toBe(firstCanvas);
    expect(updates).toEqual([]);

    // Data update on remounted canvas updates in place via update("none").
    setVals([9, 8, 7]);
    await h.flush();
    expect(constructions).toBe(2);
    expect(updates).toEqual(["none"]);

    root.unmount();
    expect(destroys).toBe(2);
  });

  test("useCanvas2D attaches and swaps ResizeObserver/MutationObserver cleanly on conditional mount and tab remount", async () => {
    const h = createKitHarness();
    const draws: Array<{ width: number; height: number; tag: string }> = [];
    let setShow!: (b: boolean) => void;
    let setCanvasKey!: (k: string) => void;
    let curCanvas: any = null;

    function attachCanvasMocks(el: any, w: number, hh: number) {
      el.clientWidth = w;
      el.clientHeight = hh;
      el.getContext = () => ({ setTransform() {} });
    }

    function App() {
      const ref = h.React.useRef(null);
      const [show, _setShow] = h.React.useState(false);
      const [ck, _setCk] = h.React.useState("c1");
      setShow = _setShow;
      setCanvasKey = _setCk;
      h.kit.useCanvas2D(ref, (_ctx: any, dims: any) => {
        draws.push({ width: dims.width, height: dims.height, tag: ck });
      }, [show, ck]);
      return show
        ? h.React.createElement("canvas", {
            key: ck,
            ref: (el: any) => {
              ref.current = el;
              if (el) {
                curCanvas = el;
                attachCanvasMocks(el, ck === "c1" ? 300 : 420, 180);
              }
            },
          })
        : h.React.createElement("div", null, "hidden");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // Initially unmounted: zero observers attached, zero draws.
    expect(draws).toHaveLength(0);
    expect(h.resizeObservers).toHaveLength(0);

    // Conditional mount attaches observers and draws.
    setShow(true);
    await h.flush();
    expect(draws).toEqual([{ width: 300, height: 180, tag: "c1" }]);
    expect(h.resizeObservers).toHaveLength(1);
    expect(h.resizeObservers[0].disconnected).toBe(false);
    expect(h.mutationObservers).toHaveLength(1);

    // Resize & theme mutation trigger redraw on mounted canvas #1.
    curCanvas.clientWidth = 360;
    h.resizeObservers[0].cb();
    h.mutationObservers[0].cb();
    expect(draws).toHaveLength(3);
    expect(draws[1].width).toBe(360);

    // Tab switch away disconnects observers.
    setShow(false);
    await h.flush();
    expect(h.resizeObservers[0].disconnected).toBe(true);
    expect(h.mutationObservers[0].disconnected).toBe(true);

    // Tab switch back / canvas key swap re-attaches fresh observers to new canvas.
    setCanvasKey("c2");
    setShow(true);
    await h.flush();
    expect(h.resizeObservers).toHaveLength(2);
    expect(h.resizeObservers[1].disconnected).toBe(false);
    expect(draws[draws.length - 1]).toEqual({ width: 420, height: 180, tag: "c2" });

    curCanvas.clientWidth = 480;
    h.resizeObservers[1].cb();
    expect(draws[draws.length - 1].width).toBe(480);

    root.unmount();
    expect(h.resizeObservers[1].disconnected).toBe(true);
    expect(h.mutationObservers[1].disconnected).toBe(true);
  });

  test("useLeafletMap applies latest tileStyle, preserves numeric onSelect IDs, filters finite fitMarkers, and escapes tooltips as DOM nodes", async () => {
    const tileUrls: string[] = [];
    const setViewCalls: any[] = [];
    const fitBoundsCalls: any[] = [];
    const tooltipArgs: any[] = [];
    const clickHandlers: Array<() => void> = [];
    const selectedIds: any[] = [];

    let resolveLeaflet!: (mod: any) => void;
    const leafletPromise = new Promise((r) => { resolveLeaflet = r; });

    const mockLeaflet = {
      map: () => ({
        getZoom: () => 11,
        setView(coords: any, zoom: number) { setViewCalls.push([coords, zoom]); },
        fitBounds(bounds: any) { fitBoundsCalls.push(bounds); },
        flyTo() {},
        invalidateSize() {},
        removeLayer() {},
        remove() {},
      }),
      control: { zoom: () => ({ addTo() { return this; } }) },
      tileLayer: (url: string) => {
        tileUrls.push(url);
        return { addTo() { return this; } };
      },
      layerGroup: () => ({
        clearLayers() {},
        addTo() { return this; },
      }),
      latLngBounds: (pts: any[]) => ({ pts }),
      circleMarker: () => ({
        bindPopup() { return this; },
        bindTooltip(content: any) { tooltipArgs.push(content); return this; },
        on(ev: string, fn: () => void) {
          if (ev === "click") clickHandlers.push(fn);
          return this;
        },
        addTo() { return this; },
        setStyle() {},
        bringToFront() {},
      }),
    };

    const h = createKitHarness({ dynamicImports: { leaflet: leafletPromise } });
    let setStyle!: (s: "osm" | "topo" | "satellite") => void;
    let setMarkers!: (ms: any[]) => void;
    let mapApi!: any;

    function App() {
      const ref = h.React.useRef(null);
      const [tileStyle, _setStyle] = h.React.useState("osm");
      const [markers, _setMarkers] = h.React.useState([
        { id: 101, lat: NaN, lng: 10, title: "Bad" },
        { id: 42, lat: 35.68, lng: 139.76, title: "<img src=x onerror=alert(1)>" },
      ]);
      setStyle = _setStyle;
      setMarkers = _setMarkers;
      mapApi = h.kit.useLeafletMap(ref, {
        tileStyle,
        markers,
        onSelect: (id: any) => selectedIds.push(id),
      });
      return h.React.createElement("div", { ref });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // 1. Change tileStyle BEFORE dynamic import("leaflet") resolves -> must apply latest style!
    setStyle("satellite");
    await h.flush();
    resolveLeaflet(mockLeaflet);
    await h.flush();
    expect(tileUrls[0]).toContain("World_Imagery");

    // 2. Tooltip must be a DOM <span> element with textContent (NOT raw HTML string)!
    expect(tooltipArgs).toHaveLength(1);
    expect(typeof tooltipArgs[0]).toBe("object");
    expect(tooltipArgs[0].tagName).toBe("SPAN");
    expect(tooltipArgs[0].textContent).toBe("<img src=x onerror=alert(1)>");

    // 3. Clicking marker passes raw numeric id (42, NOT "42").
    expect(clickHandlers).toHaveLength(1);
    clickHandlers[0]();
    expect(selectedIds).toEqual([42]);
    expect(typeof selectedIds[0]).toBe("number");

    // 4. fitMarkers filters finite coords FIRST: 1 valid + 1 NaN -> setView (NOT fitBounds or NaN).
    expect(setViewCalls).toEqual([[[35.68, 139.76], 12]]);
    expect(fitBoundsCalls).toHaveLength(0);

    // 0 valid coords -> no-op (neither setView nor fitBounds).
    setViewCalls.length = 0;
    fitBoundsCalls.length = 0;
    setMarkers([{ id: 1, lat: NaN, lng: NaN, title: "Broken" }]);
    await h.flush();
    mapApi.fitMarkers();
    expect(setViewCalls).toHaveLength(0);
    expect(fitBoundsCalls).toHaveLength(0);

    // 2 valid + 1 invalid -> fitBounds with only the 2 valid coords.
    setMarkers([
      { id: 1, lat: NaN, lng: 0, title: "Skip" },
      { id: 2, lat: 10, lng: 20, title: "A" },
      { id: 3, lat: 30, lng: 40, title: "B" },
    ]);
    await h.flush();
    expect(fitBoundsCalls).toHaveLength(1);
    expect(fitBoundsCalls[0].pts).toEqual([[10, 20], [30, 40]]);

    root.unmount();
  });

  test("useGameInput consumes repeated Escape/P/R with preventDefault without re-firing or leaking into keysRef", async () => {
    const h = createKitHarness();
    let pauses = 0;
    let restarts = 0;
    const actions: string[] = [];
    let inputApi!: { keysRef: { current: Record<string, boolean> } };

    function App() {
      inputApi = h.kit.useGameInput({
        active: true,
        onPause: () => { pauses++; },
        onRestart: () => { restarts++; },
        onAction: (k: string) => { actions.push(k); },
      });
      return h.React.createElement("div", null, "game");
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    let escRepPrevented = false;
    let pRepPrevented = false;
    let rRepPrevented = false;

    h.dispatchWin("keydown", { key: "Escape", code: "Escape", repeat: false, preventDefault() {} });
    h.dispatchWin("keydown", { key: "Escape", code: "Escape", repeat: true, preventDefault() { escRepPrevented = true; } });
    h.dispatchWin("keydown", { key: "p", code: "KeyP", repeat: true, preventDefault() { pRepPrevented = true; } });
    h.dispatchWin("keydown", { key: "r", code: "KeyR", repeat: true, preventDefault() { rRepPrevented = true; } });

    expect(pauses).toBe(1);
    expect(restarts).toBe(0);
    expect(escRepPrevented).toBe(true);
    expect(pRepPrevented).toBe(true);
    expect(rRepPrevented).toBe(true);
    expect(actions).toEqual([]);
    expect(inputApi.keysRef.current.escape).toBeFalsy();
    expect(inputApi.keysRef.current.Escape).toBeFalsy();
    expect(inputApi.keysRef.current.p).toBeFalsy();
    expect(inputApi.keysRef.current.KeyP).toBeFalsy();
    expect(inputApi.keysRef.current.r).toBeFalsy();
    expect(inputApi.keysRef.current.KeyR).toBeFalsy();

    root.unmount();
  });

  test("SliderField suppresses spurious onCommit on Tab focus/blur and avoids double-commit on pointerUp+blur", async () => {
    const h = createKitHarness();
    const commits: number[] = [];
    const changes: number[] = [];

    function App() {
      return h.React.createElement(h.kit.SliderField, {
        label: "Speed",
        value: 30,
        min: 0,
        max: 100,
        onChange: (n: number) => changes.push(n),
        onCommit: (n: number) => commits.push(n),
      });
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    const slider = findAll(h.body, (el) => el.tagName === "INPUT")[0];

    // Focus/Tab keyUp and blur WITHOUT changing value MUST NOT fire onCommit.
    slider.listeners.keyup[0].fn({ target: { value: "30" } });
    slider.listeners.focusout[0].fn({ target: { value: "30" } });
    expect(commits).toEqual([]);

    // Drag change + pointerUp + subsequent blur commits ONCE, never twice.
    slider.listeners.input[0].fn({ target: { value: "75" } });
    slider.listeners.pointerup[0].fn({ target: { value: "75" } });
    slider.listeners.focusout[0].fn({ target: { value: "75" } });
    expect(changes).toEqual([75]);
    expect(commits).toEqual([75]);

    root.unmount();
  });

  test("SegmentedTabs and ChipGroup handle numeric options, object numeric values, and nullish entries cleanly", async () => {
    const h = createKitHarness();
    const tabChanges: any[] = [];
    const objTabChanges: any[] = [];
    const chipMultiChanges: any[] = [];
    const chipSingleChanges: any[] = [];

    function App() {
      return h.React.createElement(
        "div",
        null,
        h.React.createElement(h.kit.SegmentedTabs, {
          className: "num-tabs",
          options: [null, 7, 30, undefined, 90],
          value: 30,
          onChange: (v: any) => tabChanges.push(v),
        }),
        h.React.createElement(h.kit.SegmentedTabs, {
          className: "obj-tabs",
          options: [null, { value: 7, label: "7d" }, { value: 30, label: "30d" }, { label: "missing" }],
          value: 7,
          onChange: (v: any) => objTabChanges.push(v),
        }),
        h.React.createElement(h.kit.ChipGroup, {
          className: "multi-chips",
          options: [undefined, 7, 30, 90],
          value: [7],
          onChange: (v: any) => chipMultiChanges.push(v),
        }),
        h.React.createElement(h.kit.ChipGroup, {
          className: "single-chips",
          options: [{ value: 7, label: "7d" }, { value: 30, label: "30d" }],
          value: 7,
          onChange: (v: any) => chipSingleChanges.push(v),
        }),
      );
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    const numTabList = findAll(h.body, (el) => (el.attrs.class || "").includes("num-tabs"))[0];
    const numTabs = findAll(numTabList, (el) => el.attrs.role === "tab");
    expect(numTabs.map((t) => t.textContent)).toEqual(["7", "30", "90"]);
    expect(numTabs[1].attrs["aria-selected"]).toBe("true");
    numTabs[2].listeners.click[0].fn({});
    expect(tabChanges).toEqual([90]);
    expect(typeof tabChanges[0]).toBe("number");

    const objTabList = findAll(h.body, (el) => (el.attrs.class || "").includes("obj-tabs"))[0];
    const objTabs = findAll(objTabList, (el) => el.attrs.role === "tab");
    expect(objTabs.map((t) => t.textContent)).toEqual(["7d", "30d"]);
    expect(objTabs[0].attrs["aria-selected"]).toBe("true");
    objTabs[1].listeners.click[0].fn({});
    expect(objTabChanges).toEqual([30]);
    expect(typeof objTabChanges[0]).toBe("number");

    const multiList = findAll(h.body, (el) => (el.attrs.class || "").includes("multi-chips"))[0];
    const multiChips = findAll(multiList, (el) => el.tagName === "BUTTON");
    expect(multiChips.map((c) => c.textContent)).toEqual(["7", "30", "90"]);
    expect(multiChips[0].attrs["aria-pressed"]).toBe("true");
    multiChips[1].listeners.click[0].fn({});
    expect(chipMultiChanges).toEqual([[7, 30]]);
    expect(typeof chipMultiChanges[0][0]).toBe("number");
    expect(typeof chipMultiChanges[0][1]).toBe("number");
    multiChips[0].listeners.click[0].fn({});
    expect(chipMultiChanges[1]).toEqual([]);

    const singleList = findAll(h.body, (el) => (el.attrs.class || "").includes("single-chips"))[0];
    const singleChips = findAll(singleList, (el) => el.tagName === "BUTTON");
    singleChips[1].listeners.click[0].fn({});
    expect(chipSingleChanges).toEqual([30]);
    expect(typeof chipSingleChanges[0]).toBe("number");

    root.unmount();
  });

  test("useAudioSynth.noteOn accepts both positional args and options objects; GameStage normalizes status='play' and keeps menu overlay unobstructed", async () => {
    const oscs: Array<{ type: string; gainTarget: number }> = [];
    class MockAudioContext {
      state = "running";
      currentTime = 0;
      destination = {};
      createGain() {
        const rec = { val: 0 };
        return {
          gain: {
            get value() { return rec.val; },
            set value(v: number) { rec.val = v; },
            setValueAtTime() {},
            linearRampToValueAtTime(v: number) {
              rec.val = v;
              if (oscs.length > 0) oscs[oscs.length - 1].gainTarget = v;
            },
            setTargetAtTime() {},
            cancelScheduledValues() {},
          },
          connect() {},
          disconnect() {},
        };
      }
      createOscillator() {
        const rec = { type: "sine", gainTarget: 0 };
        oscs.push(rec);
        return {
          get type() { return rec.type; },
          set type(v: string) { rec.type = v; },
          frequency: { value: 440, setValueAtTime() {} },
          connect() {},
          disconnect() {},
          start() {},
          stop() {},
          onended: null as any,
        };
      }
    }

    const h = createKitHarness({ AudioContextCtor: MockAudioContext });
    let audio!: any;
    let setStatus!: (s: string) => void;

    function App() {
      audio = h.kit.useAudioSynth();
      const [status, _setStatus] = h.React.useState("menu");
      setStatus = _setStatus;
      return h.React.createElement(
        h.kit.GameStage,
        {
          status,
          title: "Nebula",
          onStart: () => {},
          onPause: () => {},
          touchLeft: h.React.createElement("button", null, "L"),
        },
        h.React.createElement("canvas", null),
      );
    }

    const root = h.ReactDOMClient.createRoot(h.body);
    root.render(h.React.createElement(App, null));
    await h.flush();

    // noteOn options object ({ wave, vol } and { type, gain }) AND positional args
    audio.noteOn("n1", 440, { wave: "square", vol: 0.3 });
    audio.noteOn("n2", 523.25, { type: "sawtooth", gain: 0.25 });
    audio.noteOn("n3", 659.25, "sine", 0.15);
    expect(oscs.map((o) => ({ type: o.type, gainTarget: o.gainTarget }))).toEqual([
      { type: "square", gainTarget: 0.3 },
      { type: "sawtooth", gainTarget: 0.25 },
      { type: "sine", gainTarget: 0.15 },
    ]);

    // GameStage menu overlay keeps backdrop light and unblurred over the live 3D attract scene
    const overlay = findAll(h.body, (el) => (el.attrs.class || "").includes("gu-stage-overlay"))[0];
    expect(overlay).toBeTruthy();
    expect(overlay.style.backdropFilter).toBe("none");

    // GameStage normalizes status="play" -> "playing"
    setStatus("play");
    await h.flush();
    const stage = findAll(h.body, (el) => (el.attrs.class || "").includes("gu-game-stage"))[0];
    expect(stage.attrs["data-status"]).toBe("playing");
    const btns = findAll(h.body, (el) => el.tagName === "BUTTON");
    expect(btns.some((b) => b.textContent === "Pause")).toBe(true);
    expect(findAll(h.body, (el) => (el.attrs.class || "").includes("gu-stage-overlay"))).toHaveLength(0);
    expect(findAll(h.body, (el) => (el.attrs.class || "").includes("gu-touch-controls"))).toHaveLength(1);

    root.unmount();
  });
});
