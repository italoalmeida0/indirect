/**
 * Generative UI widget lint runner (server side).
 *
 * Pipeline: compile (sucrase + the model-code audit — line-preserving, so
 * every finding maps back to the MODEL's source) → smoke render in the
 * Obscura lint browser (a REAL isolated browser process: no `process`, no
 * `require`, no gateway access from widget code) → optional test code run
 * against the widget module's exports. Errors carry a code frame of the
 * original source (createCodeFrame), pointing at the exact region to fix.
 *
 * There is NO fallback browser: obscura is fetched/installed on demand
 * (see obscura.ts) and a lint without it fails loudly. One obscura process
 * per lint (spawns in ~50ms) — a widget that spins forever is killed with
 * the process, never with the gateway.
 */
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";
import { compileWidgetForLint, SourceMapIndex, type SourcePosition } from "../../web/src/indirect-code/components/generative-ui/lint-compile";
import { createCodeFrame } from "../../web/src/indirect-code/components/generative-ui/code-frame";
import { auditCanvasCssVars, auditWidgetBehavior, buildJsxModuleBody, escapeScriptClose } from "../../web/src/indirect-code/components/generative-ui/model-code";
import { buildReactShimModule, buildRuntimeScript, WIDGET_BASE_CSS } from "../../web/src/indirect-code/components/generative-ui/widget-doc";
import { buildKitModule, KIT_MODULE_SPECIFIER } from "../../web/src/indirect-code/components/generative-ui/kit";
import { REACT_RUNTIME_JS } from "../../web/src/indirect-code/components/generative-ui/react-runtime";
import { WEBGL_POLYFILL_JS } from "../../web/src/indirect-code/components/generative-ui/webgl-polyfill";
import { SVG_METRICS_POLYFILL_JS } from "../../web/src/indirect-code/components/generative-ui/svg-metrics-polyfill";
import { BROWSER_SHIMS_JS } from "../../web/src/indirect-code/components/generative-ui/browser-shims";
import { ensureObscuraBrowser } from "./obscura";
import { readVendorFile, referencedLibModules } from "./gen-ui-libs";

export type WidgetLintError = {
  phase: "compile" | "audit" | "render" | "test";
  message: string;
  line?: number;
  column?: number;
};

/** One error as the lint page reports it (file + compiled position). */
type PageError = WidgetLintError & { file?: string };

/** Appends an original-source code frame to a lint message. */
function withFrame(message: string, source: string, pos?: SourcePosition): string {
  if (!pos?.line || !source) return message;
  return `${message}
${createCodeFrame(source, { line: pos.line, column: pos.column >= 0 ? pos.column + 1 : undefined })}`;
}

export type WidgetLintResult = {
  ok: boolean;
  errors: WidgetLintError[];
  /** Actionable non-fatal static & interactive warnings (shown to the agent). */
  warnings?: string[];
  output: string;
  durationMs: number;
  /** Non-fatal observations (3D/WebGL exercise stats, polyfill notes). */
  notes?: string[];
};

export type WidgetLintRequest = {
  id: string;
  source: string;
  test?: string;
  state?: string;
  signal?: AbortSignal;
};

export class WidgetLintBusyError extends Error {
  readonly status = 503;
  constructor(message = "widget lint queue is full, retry shortly") {
    super(message);
    this.name = "WidgetLintBusyError";
  }
}

/** Hard ceiling for one lint (browser navigation deadline, seconds). */
const LINT_TIMEOUT_S = 30;
/** Extra test code gets a tighter budget so a hanging test can't stall. */
const TEST_TIMEOUT_S = 10;
/** Bounded Obscura concurrency: production defaults to 2 active and 8 queued.
 *  Tests may raise concurrency via GEN_UI_LINT_CONCURRENCY (clamped 1..8). */
const DEFAULT_MAX_CONCURRENT_OBSCURA = 2;
const DEFAULT_MAX_OBSCURA_QUEUE = 8;

function maxConcurrentObscura(): number {
  const raw = Number.parseInt(process.env.GEN_UI_LINT_CONCURRENCY ?? "", 10);
  return Number.isFinite(raw) && raw >= 1 ? Math.min(8, raw) : DEFAULT_MAX_CONCURRENT_OBSCURA;
}

function maxObscuraQueue(maxConcurrent = maxConcurrentObscura()): number {
  return process.env.GEN_UI_LINT_CONCURRENCY
    ? Math.max(DEFAULT_MAX_OBSCURA_QUEUE, maxConcurrent * 8)
    : DEFAULT_MAX_OBSCURA_QUEUE;
}

/** Cap on obscura polling retries to prevent tight spawn loops on broken runs. */
const MAX_OBSCURA_ATTEMPTS = 20;
const OBSCURA_RETRY_DELAY_MS = 150;

export const LINT_PAGE_CSP =
  "default-src 'none'; script-src 'unsafe-inline' blob: data:; style-src 'unsafe-inline'; img-src data: blob:; font-src data:; connect-src 'none'; form-action 'none';";

type QueueWaiter = {
  resolve: () => void;
  reject: (err: Error) => void;
  cleanup: () => void;
};

let activeObscura = 0;
const obscuraQueue: QueueWaiter[] = [];

function acquireObscuraSlot(signal?: AbortSignal): Promise<() => void> {
  if (signal?.aborted) {
    return Promise.reject(new Error("lint aborted"));
  }
  const maxConcurrent = maxConcurrentObscura();
  const maxQueue = maxObscuraQueue(maxConcurrent);
  const makeRelease = () => {
    let released = false;
    return () => {
      if (released) return;
      released = true;
      const next = obscuraQueue.shift();
      if (next) {
        next.cleanup();
        next.resolve();
      } else {
        activeObscura = Math.max(0, activeObscura - 1);
      }
    };
  };
  if (activeObscura < maxConcurrent) {
    activeObscura++;
    return Promise.resolve(makeRelease());
  }
  if (obscuraQueue.length >= maxQueue) {
    return Promise.reject(new WidgetLintBusyError());
  }
  return new Promise<() => void>((resolve, reject) => {
    const onAbort = () => {
      const idx = obscuraQueue.indexOf(waiter);
      if (idx >= 0) obscuraQueue.splice(idx, 1);
      waiter.cleanup();
      reject(new Error("lint aborted"));
    };
    const waiter: QueueWaiter = {
      resolve: () => resolve(makeRelease()),
      reject,
      cleanup: () => {
        signal?.removeEventListener("abort", onAbort);
      },
    };
    obscuraQueue.push(waiter);
    signal?.addEventListener("abort", onAbort, { once: true });
    if (signal?.aborted) onAbort();
  });
}

/** @test-hook Observability hook for the Obscura concurrency limiter. */
export function widgetLintConcurrencyStats() {
  const maxConcurrent = maxConcurrentObscura();
  return {
    active: activeObscura,
    queued: obscuraQueue.length,
    maxConcurrent,
    maxQueue: maxObscuraQueue(maxConcurrent),
  };
}

async function sleepAbortable(ms: number, signal?: AbortSignal): Promise<void> {
  if (!signal) {
    await Bun.sleep(ms);
    return;
  }
  if (signal.aborted) return;
  await new Promise<void>((resolve) => {
    const onAbort = () => {
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal.addEventListener("abort", onAbort, { once: true });
  });
}

/* ---------------- reporting contract (the lint page) ---------------- */

/**
 * The lint page sets `window.__lint_result` as the work progresses and
 * freezes it (`done: true`) when finished. The runner evals the JSON of it;
 * errors that escape the harness land in `errors` via the page's error
 * hooks.
 */
export function lintPageHTML(
  stateJSON: string,
  hasTest: boolean,
  libEntries: Record<string, string>,
  kitSpecifierUrl = "./kit.js",
): string {
  return `<!doctype html>
<html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${LINT_PAGE_CSP}"><style>${WIDGET_BASE_CSS}</style></head><body>
<script>${escapeScriptClose(REACT_RUNTIME_JS)}</script>
<script>${escapeScriptClose(WEBGL_POLYFILL_JS)}</script>
<script>${escapeScriptClose(SVG_METRICS_POLYFILL_JS)}</script>
<script>${escapeScriptClose(BROWSER_SHIMS_JS)}</script>
<script type="importmap">${JSON.stringify({
    imports: {
      react: "./react-shim.js",
      "react/jsx-runtime": "./react-shim.js",
      "react/jsx-dev-runtime": "./react-shim.js",
      "react-dom": "./react-shim.js",
      "react-dom/client": "./react-shim.js",
      [KIT_MODULE_SPECIFIER]: kitSpecifierUrl,
      widget: "./widget.js",
      "./widget": "./widget.js",
      "./widget.js": "./widget.js",
      // Vendored lib bundles the module references (d3, three, …) — same
      // files the served widget docs map, written next to the lint page.
      ...libEntries,
    },
  })}</script>
<script>${escapeScriptClose(buildRuntimeScript({ stateJSON, lintMode: true }))}</script>
<script>
// Match the production sandbox="allow-scripts" opaque-origin iframe where
// localStorage / sessionStorage throw SecurityError: unguarded usage must fail
// lint immediately with a clear pointer to window.indirectUi.saveState().
(function () {
  var origRaf = window.requestAnimationFrame;
  var origCancelRaf = window.cancelAnimationFrame;
  var origSetTimeout = window.setTimeout;
  var origSetInterval = window.setInterval;
  var origClearInterval = window.clearInterval;
  var canvasProto = window.HTMLCanvasElement && window.HTMLCanvasElement.prototype;
  var origGetCtx = canvasProto && typeof canvasProto.getContext === "function" ? canvasProto.getContext : null;
  var activeIntervals = new Set();
  var activeRafs = new Set();
  var openAudioContexts = new Set();
  var H = {
    origRaf: origRaf,
    origCancelRaf: origCancelRaf,
    origSetTimeout: origSetTimeout,
    origSetInterval: origSetInterval,
    origClearInterval: origClearInterval,
    origGetCtx: origGetCtx,
    activeIntervals: activeIntervals,
    activeRafs: activeRafs,
    openAudioContexts: openAudioContexts,
    trackResources: false,
    phase: "mount",
    unmounted: false,
    trackedSaveState: null,
    initialState: {},
    saveState: { mountCalled: false, savedSnap: null, calls: 0 }
  };
  window.__lint_harness = H;

  function blockStorage(name) {
    try {
      Object.defineProperty(window, name, {
        configurable: true,
        get: function () {
          var msg = name + " is blocked in the sandboxed widget iframe — use window.indirectUi.saveState(snapshot) to persist state (or guard with try/catch)";
          if (typeof DOMException === "function") throw new DOMException(msg, "SecurityError");
          throw new Error(msg);
        }
      });
    } catch (_) {}
  }
  blockStorage("localStorage");
  blockStorage("sessionStorage");

  // Capture console.error during mount & interaction: ignore benign headless/WebGL
  // software info while surfacing React key/prop warnings and severe runtime/Three errors.
  var origConsoleError = console.error;
  if (typeof origConsoleError === "function") {
    console.error = function () {
      try {
        var parts = [];
        var firstErrObj = null;
        for (var i = 0; i < arguments.length; i++) {
          var a = arguments[i];
          if (a instanceof Error) {
            if (!firstErrObj) firstErrObj = a;
            parts.push(a.message || String(a));
          } else if (typeof a === "string") {
            parts.push(a);
          } else {
            try { parts.push(JSON.stringify(a)); } catch (_) { parts.push(String(a)); }
          }
        }
        var msg = parts.join(" ").trim();
        if (msg) {
          var benign = /webgl|software rasterizer|swiftshader|devtools|download the react devtools|deprecated/i.test(msg)
            && !/THREE\\.|shader|program|compile|link|React|key prop|invalid prop|Maximum update depth|Cannot update|Hook|unmount|TypeError|ReferenceError|RangeError|SyntaxError/i.test(msg);
          if (!benign) {
            var isSevere = !!firstErrObj || /Maximum update depth|Invalid hook call|Rendered more hooks|Rendered fewer hooks|Objects are not valid as a React child|Cannot update a component|TypeError:|ReferenceError:|RangeError:|SyntaxError:|THREE\\.[^\\n]*Error/i.test(msg);
            if (isSevere && typeof window.__lint_push === "function") {
              window.__lint_push("render", firstErrObj || { message: "console.error: " + msg.slice(0, 600) }, "console.error");
            } else if (typeof window.__lint_warn === "function") {
              window.__lint_warn("console.error: " + msg.slice(0, 400));
            }
          }
        }
      } catch (_) {}
      return origConsoleError.apply(this, arguments);
    };
  }

  // Obscura swallows uncaught exceptions in requestAnimationFrame / timer
  // callbacks without firing window "error" — wrap them so post-mount /
  // post-click rAF and timer crashes always surface as render findings, while
  // tracking active widget rAF/interval IDs for unmount leak detection.
  if (typeof origRaf === "function") {
    window.requestAnimationFrame = function (cb) {
      if (typeof cb !== "function") return origRaf.call(window, cb);
      var track = H.trackResources && cb.name !== "__flushHeight";
      var idRef = 0;
      idRef = origRaf.call(window, function (ts) {
        if (track) activeRafs.delete(idRef);
        try { return cb(ts); } catch (e) { window.__lint_push("render", e, "requestAnimationFrame error"); }
      });
      if (track) activeRafs.add(idRef);
      return idRef;
    };
  }
  if (typeof origCancelRaf === "function") {
    window.cancelAnimationFrame = function (id) {
      activeRafs.delete(id);
      return origCancelRaf.call(window, id);
    };
  }
  if (typeof origSetTimeout === "function") {
    window.setTimeout = function (cb, delay) {
      if (typeof cb !== "function") return origSetTimeout.apply(window, arguments);
      var extra = Array.prototype.slice.call(arguments, 2);
      return origSetTimeout.call(window, function () {
        try { return cb.apply(this, extra); } catch (e) { window.__lint_push("render", e, "setTimeout error"); }
      }, delay);
    };
  }
  if (typeof origSetInterval === "function") {
    window.setInterval = function (cb, delay) {
      var id;
      if (typeof cb !== "function") {
        id = origSetInterval.apply(window, arguments);
      } else {
        var extra = Array.prototype.slice.call(arguments, 2);
        id = origSetInterval.call(window, function () {
          try { return cb.apply(this, extra); } catch (e) { window.__lint_push("render", e, "setInterval error"); }
        }, delay);
      }
      if (H.trackResources) activeIntervals.add(id);
      return id;
    };
  }
  if (typeof origClearInterval === "function") {
    window.clearInterval = function (id) {
      activeIntervals.delete(id);
      return origClearInterval.call(window, id);
    };
  }
  function wrapAudioCtor(name) {
    var Orig = window[name];
    if (typeof Orig !== "function" || Orig.__lintWrapped) return;
    try {
      if (Orig.prototype && typeof Orig.prototype.close === "function" && !Orig.prototype.close.__lintWrapped) {
        var origProtoClose = Orig.prototype.close;
        var wrappedProtoClose = function () {
          openAudioContexts.delete(this);
          return origProtoClose.apply(this, arguments);
        };
        wrappedProtoClose.__lintWrapped = true;
        Orig.prototype.close = wrappedProtoClose;
      }
      var Wrapped = new Proxy(Orig, {
        construct: function (target, args, newTarget) {
          var ctx = Reflect.construct(target, args, newTarget === Wrapped ? target : newTarget);
          if (H.trackResources && ctx) {
            openAudioContexts.add(ctx);
            if (typeof ctx.close === "function" && !ctx.close.__lintWrapped) {
              var origClose = ctx.close;
              var wrappedClose = function () {
                openAudioContexts.delete(ctx);
                return origClose.apply(this, arguments);
              };
              wrappedClose.__lintWrapped = true;
              try { ctx.close = wrappedClose; } catch (_) {}
            }
          }
          return ctx;
        }
      });
      Wrapped.__lintWrapped = true;
      window[name] = Wrapped;
    } catch (_) {}
  }
  wrapAudioCtor("AudioContext");
  wrapAudioCtor("webkitAudioContext");

  // Obscura also swallows uncaught exceptions thrown inside DOM event
  // listeners (resize, click, keydown, ...). Wrap addEventListener/removeEventListener
  // with a WeakMap so unsubscribe semantics stay intact while listener crashes
  // always surface as render findings.
  var listenerMap = new WeakMap();
  var wrappedAddFns = new Set();
  function wrapEventTarget(target) {
    if (!target || typeof target.addEventListener !== "function" || typeof target.removeEventListener !== "function") return;
    if (wrappedAddFns.has(target.addEventListener)) return;
    var origAdd = target.addEventListener;
    var origRemove = target.removeEventListener;
    var wrappedAdd = function (type, listener, options) {
      if (type === "error" || type === "unhandledrejection" || typeof listener !== "function") {
        return origAdd.call(this, type, listener, options);
      }
      var wrapped = listenerMap.get(listener);
      if (!wrapped) {
        wrapped = function () {
          try {
            return listener.apply(this, arguments);
          } catch (e) {
            window.__lint_push("render", e, type + " listener error");
          }
        };
        listenerMap.set(listener, wrapped);
      }
      return origAdd.call(this, type, wrapped, options);
    };
    wrappedAddFns.add(wrappedAdd);
    target.addEventListener = wrappedAdd;
    target.removeEventListener = function (type, listener, options) {
      var wrapped = typeof listener === "function" ? listenerMap.get(listener) : null;
      return origRemove.call(this, type, wrapped || listener, options);
    };
  }
  var targetCandidates = [
    window.EventTarget && window.EventTarget.prototype,
    window.Node && window.Node.prototype,
    window.Element && window.Element.prototype,
    window.HTMLElement && window.HTMLElement.prototype,
    window.SVGElement && window.SVGElement.prototype,
    window.Document && window.Document.prototype,
    window,
    document
  ];
  for (var ti = 0; ti < targetCandidates.length; ti++) wrapEventTarget(targetCandidates[ti]);
  // Match Chrome/HTML5 Canvas 2D spec exceptions that headless software
  // canvas implementations may silently ignore (negative arc/ellipse/radial
  // radius IndexSizeError and CanvasGradient.addColorStop var(--...) SyntaxError).
  // Patch via HTMLCanvasElement.prototype.getContext("2d") because Obscura's
  // 2D context does not share window.CanvasRenderingContext2D.prototype.
  function throwDomErr(msg, name) {
    if (typeof DOMException === "function") throw new DOMException(msg, name);
    var err = new Error(msg);
    err.name = name;
    throw err;
  }
  if (canvasProto && origGetCtx) {
    var patchedProtos = new WeakSet();
    function ensureCanvasObjectProto(ctorName, tagName) {
      var ctor = typeof window[ctorName] === "function" ? window[ctorName] : null;
      var proto = ctor && ctor.prototype && ctor.prototype !== Object.prototype ? ctor.prototype : null;
      if (!proto) {
        ctor = function () {};
        proto = ctor.prototype;
        try {
          Object.defineProperty(proto, "constructor", { value: ctor, writable: true, configurable: true, enumerable: false });
        } catch (_) {}
        try { window[ctorName] = ctor; } catch (_) {}
      }
      var tagVal = "[object " + tagName + "]";
      try {
        if (typeof Symbol === "function" && Symbol.toStringTag && proto[Symbol.toStringTag] !== tagName) {
          Object.defineProperty(proto, Symbol.toStringTag, { value: tagName, configurable: true, enumerable: false });
        }
      } catch (_) {}
      try {
        var curTag = "";
        try { curTag = Object.prototype.toString.call(Object.create(proto)); } catch (_) {}
        if (curTag !== tagVal || typeof proto.toString !== "function" || proto.toString() !== tagVal) {
          Object.defineProperty(proto, "toString", {
            value: function () { return tagVal; },
            writable: true,
            configurable: true,
            enumerable: false
          });
        }
      } catch (_) {}
      return proto;
    }
    var canvasGradProto = ensureCanvasObjectProto("CanvasGradient", "CanvasGradient");
    var canvasPatProto = ensureCanvasObjectProto("CanvasPattern", "CanvasPattern");
    function patchGrad(grad) {
      if (!grad || typeof grad !== "object") return grad;
      var gp = Object.getPrototypeOf(grad);
      if (!gp || gp === Object.prototype) {
        try { Object.setPrototypeOf(grad, canvasGradProto); gp = canvasGradProto; } catch (_) {}
      }
      var target = gp && gp !== Object.prototype && typeof gp.addColorStop === "function" ? gp : grad;
      if (patchedProtos.has(target)) return grad;
      if (typeof target.addColorStop === "function") {
        patchedProtos.add(target);
        var gradTag = "";
        try { gradTag = typeof grad.toString === "function" ? String(grad.toString()) : ""; } catch (_) {}
        if (gradTag !== "[object CanvasGradient]") {
          var gradToStr = function () { return "[object CanvasGradient]"; };
          try {
            Object.defineProperty(target, "toString", { value: gradToStr, writable: true, configurable: true, enumerable: false });
          } catch (_) {}
          try {
            if (grad.toString() !== "[object CanvasGradient]") {
              Object.defineProperty(grad, "toString", { value: gradToStr, writable: true, configurable: true, enumerable: false });
            }
          } catch (_) {}
        }
        var origStop = target.addColorStop;
        var wrappedStop = function (offset, color) {
          if (typeof offset === "number" && !Number.isFinite(offset)) {
            throw new TypeError("Failed to execute 'addColorStop' on 'CanvasGradient': The provided double value is non-finite.");
          }
          if (typeof offset === "number" && (offset < 0 || offset > 1)) {
            throwDomErr("Failed to execute 'addColorStop' on 'CanvasGradient': The provided value (" + offset + ") is outside the range (0.0, 1.0).", "IndexSizeError");
          }
          if (typeof color === "string" && /\\bvar\\(\\s*--/i.test(color)) {
            throwDomErr("Failed to execute 'addColorStop' on 'CanvasGradient': The string '" + color + "' could not be parsed as a color (resolve CSS custom properties via getComputedStyle first).", "SyntaxError");
          }
          return origStop.apply(this, arguments);
        };
        try {
          Object.defineProperty(target, "addColorStop", { value: wrappedStop, writable: true, configurable: true, enumerable: false });
        } catch (_) {
          target.addColorStop = wrappedStop;
        }
      }
      return grad;
    }
    function patchCtx2d(ctx) {
      if (!ctx || typeof ctx !== "object") return ctx;
      var cp = Object.getPrototypeOf(ctx);
      var target = cp && cp !== Object.prototype && typeof cp.arc === "function" ? cp : ctx;
      if (patchedProtos.has(target)) return ctx;
      patchedProtos.add(target);
      if (typeof target.arc === "function") {
        var origArc = target.arc;
        target.arc = function (x, y, radius) {
          if (typeof radius === "number" && radius < 0) {
            throwDomErr("Failed to execute 'arc' on 'CanvasRenderingContext2D': The radius provided (" + radius + ") is negative.", "IndexSizeError");
          }
          return origArc.apply(this, arguments);
        };
      }
      if (typeof target.arcTo === "function") {
        var origArcTo = target.arcTo;
        target.arcTo = function (x1, y1, x2, y2, radius) {
          if (typeof radius === "number" && radius < 0) {
            throwDomErr("Failed to execute 'arcTo' on 'CanvasRenderingContext2D': The radius provided (" + radius + ") is negative.", "IndexSizeError");
          }
          return origArcTo.apply(this, arguments);
        };
      }
      if (typeof target.ellipse === "function") {
        var origEllipse = target.ellipse;
        target.ellipse = function (x, y, rx, ry) {
          if ((typeof rx === "number" && rx < 0) || (typeof ry === "number" && ry < 0)) {
            throwDomErr("Failed to execute 'ellipse' on 'CanvasRenderingContext2D': The major/minor radius provided is negative.", "IndexSizeError");
          }
          return origEllipse.apply(this, arguments);
        };
      }
      if (typeof target.createRadialGradient === "function") {
        var origRadial = target.createRadialGradient;
        target.createRadialGradient = function (x0, y0, r0, x1, y1, r1) {
          if ((typeof r0 === "number" && r0 < 0) || (typeof r1 === "number" && r1 < 0)) {
            throwDomErr("Failed to execute 'createRadialGradient' on 'CanvasRenderingContext2D': The r0/r1 provided is negative.", "IndexSizeError");
          }
          return patchGrad(origRadial.apply(this, arguments));
        };
      }
      if (typeof target.createLinearGradient === "function") {
        var origLinear = target.createLinearGradient;
        target.createLinearGradient = function () {
          return patchGrad(origLinear.apply(this, arguments));
        };
      }
      if (typeof target.createConicGradient === "function") {
        var origConic = target.createConicGradient;
        target.createConicGradient = function () {
          return patchGrad(origConic.apply(this, arguments));
        };
      }
      if (typeof target.createPattern === "function") {
        var origPattern = target.createPattern;
        target.createPattern = function () {
          var pat = origPattern.apply(this, arguments);
          if (pat && typeof pat === "object") {
            var pp = Object.getPrototypeOf(pat);
            if (!pp || pp === Object.prototype) {
              try { Object.setPrototypeOf(pat, canvasPatProto); } catch (_) {}
            }
            var patTag = "";
            try { patTag = typeof pat.toString === "function" ? String(pat.toString()) : ""; } catch (_) {}
            if (patTag !== "[object CanvasPattern]") {
              try {
                Object.defineProperty(pat, "toString", {
                  value: function () { return "[object CanvasPattern]"; },
                  writable: true,
                  configurable: true,
                  enumerable: false
                });
              } catch (_) {}
            }
          }
          return pat;
        };
      }
      return ctx;
    }
    canvasProto.getContext = function (type) {
      var ctx = origGetCtx.apply(this, arguments);
      if (ctx) {
        try { this.__lintCtxType = type; } catch (_) {}
      }
      if (type === "2d" && ctx) return patchCtx2d(ctx);
      return ctx;
    };
  }
})();
window.__lint_result = { errors: [], warnings: [], output: [], notes: [], done: false, webgl: null };
window.__lint_warn = function (msg) {
  var s = String(msg || "").trim().slice(0, 600);
  if (!s) return;
  var list = window.__lint_result.warnings;
  if (list.length >= 24 || list.indexOf(s) >= 0) return;
  list.push(s);
};
// WebGL availability for the 3D path: the polyfill installs before any
// widget code runs and reports what it did (contexts, programs, draws).
(function () {
  var pf = window.__guWebglPolyfill;
  window.__lint_result.webgl = {
    installed: !!(pf && pf.installed),
    native: !!(pf && pf.reason === "native-webgl-available"),
    summary: pf && pf.summary ? pf.summary() : null
  };
})();
// Best-effort position extraction from a runtime error (widget.js:12:5 …).
window.__lint_pos = function (e) {
  var s = ((e && e.stack) || "") + "";
  var m = /((?:widget|test)\\.js):(\\d+):(\\d+)/.exec(s);
  if (m) return { file: m[1], line: parseInt(m[2], 10), column: parseInt(m[3], 10) };
  var l = /(\\d+)/.exec(s);
  return { file: "widget.js", line: (e && e.lineno) || undefined, column: undefined };
};
window.__lint_push = function (phase, e, fallback) {
  var p = window.__lint_pos(e);
  window.__lint_result.errors.push({
    phase: phase,
    message: String((e && e.message) || e || fallback).slice(0, 2000),
    line: p.line,
    column: p.column,
    file: p.file
  });
};
// Wrap window.__gu.saveState and window.indirectUi.saveState to detect
// mount-time reactive saves and capture user-triggered snapshots for the
// reload hydration probe.
(function () {
  var H = window.__lint_harness;
  try {
    var initSt = window.__gu && window.__gu.state;
    H.initialState = initSt && typeof initSt === "object" && !Array.isArray(initSt)
      ? JSON.parse(JSON.stringify(initSt))
      : {};
  } catch (_) {
    H.initialState = {};
  }
  var origSave = window.__gu && window.__gu.saveState;
  if (typeof origSave !== "function") return;
  var trackedSave = function (snap) {
    H.saveState.calls++;
    if (H.phase === "mount") {
      if (!H.saveState.mountCalled) {
        H.saveState.mountCalled = true;
        window.__lint_push(
          "render",
          { message: "saveState() was called on mount/useEffect; call saveState() only from explicit user actions" },
          "saveState on mount"
        );
      }
    } else if (H.phase === "interact") {
      if (snap && typeof snap === "object" && !Array.isArray(snap)) {
        try {
          var serialized = JSON.stringify(snap);
          if (typeof serialized === "string") {
            if (serialized.length > 65536) {
              window.__lint_push(
                "render",
                { message: "saveState() payload exceeded 65536-byte limit (" + serialized.length + " bytes)" },
                "saveState size limit"
              );
            } else {
              H.saveState.savedSnap = JSON.parse(serialized);
            }
          }
        } catch (e) {
          window.__lint_push("render", e, "saveState serialization error");
        }
      }
    }
    return origSave.apply(this, arguments);
  };
  H.trackedSaveState = trackedSave;
  window.__gu.saveState = trackedSave;
  if (window.indirectUi && typeof window.indirectUi === "object") {
    try {
      window.indirectUi = Object.freeze(Object.assign({}, window.indirectUi, { saveState: trackedSave }));
    } catch (_) {}
  }
})();
// The REAL widget runtime reports through $onError (full error object,
// stack included — the lint extracts positions from it) and through
// { __gu: "error" } host messages (same channel production uses; message
// only). Host bridge calls (sendPrompt/openLink/resize/saveState) are the
// contract itself, not findings.
window.__gu.onError(function (e) { window.__lint_push("render", e, "widget error"); });
window.addEventListener("message", function (ev) {
  var d = ev.data;
  if (d && d.__gu === "error") window.__lint_push("render", { message: d.message }, "widget error");
});
window.addEventListener("error", function (ev) {
  window.__lint_push("render", ev.error || ev, ev.message || "uncaught error");
});
window.addEventListener("unhandledrejection", function (ev) {
  window.__lint_push("render", ev.reason || ev, "unhandled rejection");
});
</script>
<script type="module">
const R = window.__lint_result;
const H = window.__lint_harness;
let widgetModule = null;
async function phase(name, url, runFn) {
  const before = R.errors.length;
  try {
    const mod = await import(url);
    if (name === "render") widgetModule = mod;
    if (runFn) await runFn(mod);
  } catch (e) {
    // Through the page's reporter so the stack position is extracted and
    // mapped back to the model's source (a direct push has no position and
    // never gets a code frame).
    window.__lint_push(name, e, "phase error");
  }
  return R.errors.length === before;
}
H.trackResources = true;
const renderOk = await phase("render", "./widget.js");
if (renderOk) R.output.push("render: ok");
const pumpFrames = (minFrames, minMs) => new Promise((r) => {
  const t0 = Date.now();
  let frames = 0;
  let settled = false;
  const finish = () => { if (!settled) { settled = true; r(); } };
  const guard = H.origSetTimeout.call(window, finish, Math.max(minMs + 400, 500));
  const tick = () => {
    if (settled) return;
    frames++;
    if (frames >= minFrames && Date.now() - t0 >= minMs) {
      clearTimeout(guard);
      finish();
    } else {
      H.origRaf.call(window, tick);
    }
  };
  H.origRaf.call(window, tick);
});
const visibleBodyText = () => {
  if (!document.body) return "";
  if (typeof document.body.innerText === "string") return document.body.innerText;
  let out = "";
  const walk = (n) => {
    if (!n) return;
    if (n.nodeType === 3) { out += n.nodeValue || ""; return; }
    if (n.nodeType !== 1) return;
    const tag = n.tagName;
    if (tag === "SCRIPT" || tag === "STYLE" || tag === "NOSCRIPT") return;
    for (let c = n.firstChild; c; c = c.nextSibling) walk(c);
  };
  walk(document.body);
  return out;
};
const badVisibleTextRe = /\\bNaN\\b|\\bundefined\\b|\\[object Object\\]/;
const badSliderTextRe = /\\bNaN\\b|\\bundefined\\b|\\bInfinity\\b|\\[object Object\\]/;
const checkBadVisibleText = (stage, includeInfinity = false) => {
  try {
    const txt = visibleBodyText();
    const re = includeInfinity ? badSliderTextRe : badVisibleTextRe;
    const m = re.exec(txt);
    if (m) {
      const idx = m.index;
      const snippet = txt.slice(Math.max(0, idx - 30), Math.min(txt.length, idx + m[0].length + 30)).replace(/\\s+/g, " ").trim();
      window.__lint_push(
        "render",
        { message: 'visible UI rendered "' + m[0] + '" (' + stage + '): "...' + snippet + '..."' },
        "broken visible text",
      );
      return true;
    }
  } catch {}
  return false;
};
const snapshotHudText = () => {
  try {
    const nodes = document.querySelectorAll('.gu-hud-pill, [role="timer"]');
    const parts = [];
    for (let i = 0; i < nodes.length; i++) {
      const t = (nodes[i].innerText || nodes[i].textContent || "").replace(/\\s+/g, " ").trim();
      if (t) parts.push(t);
    }
    return parts.join(" | ");
  } catch {
    return "";
  }
};
const snapshotCanvasSig = () => {
  const sigs = [];
  try {
    const pf = window.__guWebglPolyfill;
    const glSum = pf && pf.summary ? pf.summary() : null;
    if (glSum && glSum.contexts > 0) sigs.push("gl:" + (glSum.drawCalls || 0));
  } catch {}
  try {
    const canvases = document.querySelectorAll("canvas");
    const sampleAnchors = [[0, 0], [0.2, 0.2], [0.8, 0.2], [0.5, 0.5], [0.2, 0.8], [0.8, 0.8]];
    for (let i = 0; i < canvases.length && i < 2; i++) {
      const c = canvases[i];
      if (c.__lintCtxType === "2d" && c.width > 0 && c.height > 0 && H.origGetCtx) {
        const ctx = H.origGetCtx.call(c, "2d");
        if (ctx && typeof ctx.getImageData === "function") {
          const pw = Math.max(1, Math.min(c.width, 16));
          const ph = Math.max(1, Math.min(c.height, 16));
          let h = 2166136261;
          for (let a = 0; a < sampleAnchors.length; a++) {
            const fx = sampleAnchors[a][0];
            const fy = sampleAnchors[a][1];
            const sx = fx === 0 ? 0 : Math.max(0, Math.min(c.width - pw, Math.floor(c.width * fx - pw / 2)));
            const sy = fy === 0 ? 0 : Math.max(0, Math.min(c.height - ph, Math.floor(c.height * fy - ph / 2)));
            const d = ctx.getImageData(sx, sy, pw, ph).data;
            for (let j = 0; j < d.length; j += 4) {
              h ^= d[j] ^ (d[j + 1] << 8) ^ (d[j + 2] << 16) ^ (d[j + 3] << 24);
              h = Math.imul(h, 16777619);
            }
          }
          sigs.push("2d:" + c.width + "x" + c.height + ":" + (h >>> 0));
        }
      }
    }
  } catch {}
  return sigs.join("|");
};
// The widget mounts on the next animation frame (the runtime's $render).
// EXERCISE it then: pump real frames + timers for a while so update-phase
// bugs (game loops, setState ticks, resize handlers) land in errors too —
// a mount-only smoke render misses every "works until the first tick"
// failure.
await new Promise((r) => H.origRaf.call(window, () => H.origRaf.call(window, r)));
await pumpFrames(6, 350);
if (renderOk) checkBadVisibleText("after mount", false);
H.phase = "test";
${hasTest ? `if (await phase("test", "./test.js", (mod) => mod.default)) R.output.push("test: ok");` : ""}
if (renderOk) {
  H.phase = "interact";
  // Safe interaction exercise: click primary CTA, probe game liveness & keyboard,
  // exercise tabs/chips/sliders/forms/role-buttons with host side-effect hooks stubbed
  // so interactive bugs surface in lint without triggering external host actions.
  const origGu = window.__gu ? {
    ai: window.__gu.ai,
    attach: window.__gu.attach,
    detach: window.__gu.detach,
    sendPrompt: window.__gu.sendPrompt,
    prefillPrompt: window.__gu.prefillPrompt,
    openLink: window.__gu.openLink,
  } : null;
  const origIndirectUi = window.indirectUi;
  try {
    const noopAiCall = () => {
      const p = new Promise(() => {});
      p.abort = () => {};
      p.requestId = "lint_click_noop";
      return p;
    };
    const stubAi = origGu && origGu.ai ? Object.freeze({
      getContext: origGu.ai.getContext,
      onContextChange: origGu.ai.onContextChange,
      listModels: origGu.ai.listModels,
      complete: noopAiCall,
      stream: noopAiCall,
      json: noopAiCall,
      abort: () => {},
    }) : undefined;
    if (window.__gu) {
      window.__gu.sendPrompt = () => {};
      window.__gu.prefillPrompt = () => {};
      window.__gu.openLink = () => {};
      window.__gu.attach = () => true;
      window.__gu.detach = () => true;
      if (H.trackedSaveState) window.__gu.saveState = H.trackedSaveState;
      if (stubAi) window.__gu.ai = stubAi;
    }
    if (origIndirectUi && typeof origIndirectUi === "object") {
      try {
        window.indirectUi = Object.freeze({
          ...origIndirectUi,
          sendPrompt: () => {},
          prefillPrompt: () => {},
          openLink: () => {},
          attach: () => true,
          detach: () => true,
          ...(H.trackedSaveState ? { saveState: H.trackedSaveState } : {}),
          ...(stubAi ? { ai: stubAi } : {}),
        });
      } catch {}
    }
    const skipRe = /reset|clear|delete|remove|attach|ai|hint|ask|send|export|stop|mute/i;
    const actionRe = /^(play|start|jogar|iniciar|run|go|launch|roll|spin|deal|step|begin|new game)$/i;
    const isElementVisible = (el) => {
      if (!el || el.disabled || el.getAttribute("aria-disabled") === "true") return false;
      try {
        const cs = window.getComputedStyle(el);
        if (!cs || cs.display === "none" || cs.visibility === "hidden" || cs.pointerEvents === "none") return false;
        const rect = el.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return false;
      } catch {
        return false;
      }
      return true;
    };
    const isVisibleEnabled = (el) => {
      if (!isElementVisible(el)) return false;
      const label = (el.textContent || el.getAttribute("aria-label") || "").trim();
      return !skipRe.test(label);
    };
    const setNativeInputValue = (el, val) => {
      try {
        const desc = Object.getOwnPropertyDescriptor(window.HTMLInputElement.prototype, "value");
        if (desc && typeof desc.set === "function") desc.set.call(el, String(val));
        else el.value = String(val);
      } catch {
        el.value = String(val);
      }
    };
    const makePointerEvent = (type, el) => {
      const rect = el.getBoundingClientRect();
      const opts = {
        bubbles: true,
        cancelable: true,
        pointerId: 1,
        clientX: rect.left + rect.width / 2,
        clientY: rect.top + rect.height / 2,
      };
      try {
        if (typeof PointerEvent === "function") return new PointerEvent(type, opts);
      } catch {}
      return new MouseEvent(type, opts);
    };

    // 1. Primary CTA + 550ms liveness check
    const allButtons = Array.from(document.querySelectorAll("button"));
    const targetBtn =
      allButtons.find((b) => {
        if (!b.classList.contains("gu-btn-primary") || !isVisibleEnabled(b)) return false;
        const label = (b.textContent || b.getAttribute("aria-label") || "").trim();
        return actionRe.test(label);
      }) ||
      allButtons.find((b) => b.classList.contains("gu-btn-primary") && isVisibleEnabled(b)) ||
      allButtons.find((b) => {
        if (!isVisibleEnabled(b)) return false;
        const label = (b.textContent || b.getAttribute("aria-label") || "").trim();
        return actionRe.test(label);
      });
    let pumpedLong = false;
    if (targetBtn) {
      try { targetBtn.click(); } catch (e) { window.__lint_push("render", e, "click interaction error"); }
      const hasLiveSurface = !!(document.querySelector(".gu-game-stage") || document.querySelector('[role="timer"]'));
      if (hasLiveSurface) {
        await pumpFrames(2, 60);
        const hudT0 = snapshotHudText();
        const canvasT0 = snapshotCanvasSig();
        await pumpFrames(6, 490);
        pumpedLong = true;
        let hudT1 = snapshotHudText();
        let canvasT1 = snapshotCanvasSig();
        const hudEls = document.querySelectorAll('.gu-hud-pill, [role="timer"]');
        const timerEls = Array.from(document.querySelectorAll('[role="timer"]'));
        let canvasAnimated = !!(canvasT0 && canvasT1 && canvasT0 !== canvasT1);
        if (hudEls.length > 0 && hudT0.length > 0 && hudT0 === hudT1) {
          // Animated arcade games with score-only .gu-hud-pill (no [role="timer"])
          // naturally stay at Score 0 across 500ms without player input.
          const scoreOnlyAlive = timerEls.length === 0 && canvasAnimated;
          if (!scoreOnlyAlive) {
            // Whole-second MM:SS timers (e.g. kit.ts useCountdown) tick once per
            // 1000ms: extend the observation window past 1100ms before warning so
            // genuine 1Hz clocks never false-positive while frozen 00:00 clocks still warn.
            const hasWholeSecondTimer = timerEls.some((el) => {
              const txt = (el.innerText || el.textContent || "").replace(/\\s+/g, " ").trim();
              return /(?:^|\\s)(?:\\d{1,2}:)?\\d{1,2}:\\d{2}(?:\\s|$)/.test(txt) && !/\\d{1,2}:\\d{2}\\.\\d/.test(txt);
            });
            if (hasWholeSecondTimer) {
              await pumpFrames(4, 650);
              hudT1 = snapshotHudText();
              canvasT1 = snapshotCanvasSig();
              canvasAnimated = !!(canvasT0 && canvasT1 && canvasT0 !== canvasT1);
            }
            if (hudT0 === hudT1) {
              window.__lint_warn(
                "HUD/timer text stayed static across 500ms after starting — verify score/clock/HUD updates during gameplay",
              );
            }
          }
        }
        if (canvasAnimated) {
          R.notes.push("interactive liveness: canvas updated across 500ms");
        } else if (document.querySelector(".gu-game-stage") && canvasT0 && canvasT1 && canvasT0 === canvasT1) {
          window.__lint_warn(
            "Game canvas stayed completely frozen across 500ms after starting (" +
              canvasT0 +
              ") — ensure your game loop calls renderer.render(scene, camera) or redraws the canvas every frame",
          );
        }
      } else {
        await pumpFrames(4, 180);
      }
      checkBadVisibleText("after primary CTA click", false);
    }

    // 2. Game Keyboard Probe (KeyP pause-vs-Game-Over + resume + Space + Arrows)
    const gameStage = document.querySelector(".gu-game-stage");
    if (gameStage) {
      if (!pumpedLong) await pumpFrames(4, 280);
      const beforePauseText = visibleBodyText();
      const wasGameOver = /game\\s*over|fim\\s*de\\s*jogo/i.test(beforePauseText);
      const keyTarget = gameStage.querySelector("canvas") || gameStage;
      const fireKey = (key, code) => {
        try {
          keyTarget.dispatchEvent(new KeyboardEvent("keydown", { key, code, bubbles: true, cancelable: true }));
          keyTarget.dispatchEvent(new KeyboardEvent("keyup", { key, code, bubbles: true, cancelable: true }));
        } catch (e) {
          window.__lint_push("render", e, "keyboard probe error");
        }
      };
      fireKey("p", "KeyP");
      await pumpFrames(1, 16);
      const afterPauseText = visibleBodyText();
      if (!wasGameOver && /game\\s*over|fim\\s*de\\s*jogo/i.test(afterPauseText)) {
        window.__lint_push("render", { message: "Pressing P (pause) triggered Game Over instead of Pause" }, "pause bug");
      }
      const enteredPause =
        !/\\bpausad[oa]?\\b|\\bpaused\\b/i.test(beforePauseText) &&
        /\\bpausad[oa]?\\b|\\bpaused\\b/i.test(afterPauseText);
      // Resume + gameplay keys
      fireKey("p", "KeyP");
      await pumpFrames(2, 50);
      if (enteredPause && /\\bpausad[oa]?\\b|\\bpaused\\b/i.test(visibleBodyText())) {
        window.__lint_warn(
          "Pressing P a second time did not resume from Pause — keep your pause key handler active while paused",
        );
      }
      fireKey(" ", "Space");
      fireKey("ArrowLeft", "ArrowLeft");
      fireKey("ArrowRight", "ArrowRight");
      await pumpFrames(2, 60);
      checkBadVisibleText("after keyboard probe", false);
    }

    // 3. Multi-Control Interactive Exercise
    // 3a. Click up to 3 inactive tabs / chips / choices
    const inactiveControls = Array.from(
      document.querySelectorAll('[role="tab"]:not([aria-selected="true"]), .gu-chip[aria-pressed="false"], .gu-choice[aria-pressed="false"]'),
    ).filter((el) => el !== targetBtn && isVisibleEnabled(el)).slice(0, 3);
    for (const ctrl of inactiveControls) {
      if (!ctrl.isConnected || !isVisibleEnabled(ctrl)) continue;
      const prevSel = ctrl.getAttribute("aria-selected");
      const prevPressed = ctrl.getAttribute("aria-pressed");
      const prevClass = ctrl.className;
      const prevBody = visibleBodyText();
      try { ctrl.click(); } catch (e) { window.__lint_push("render", e, "tab/chip click error"); }
      await pumpFrames(2, 30);
      if (
        ctrl.isConnected &&
        ctrl.getAttribute("aria-selected") === prevSel &&
        ctrl.getAttribute("aria-pressed") === prevPressed &&
        ctrl.className === prevClass &&
        visibleBodyText() === prevBody
      ) {
        const lbl = (ctrl.textContent || ctrl.getAttribute("aria-label") || "control").trim().slice(0, 40);
        window.__lint_warn('interactive control "' + lbl + '" did not respond to click (attribute and DOM stayed unchanged)');
      }
      checkBadVisibleText("after tab/chip click", false);
    }

    // 3b. Exercise up to 3 visible range sliders at both min and max extremes
    const sliders = Array.from(document.querySelectorAll('input[type="range"]')).filter(isElementVisible).slice(0, 3);
    const hadInfinityBeforeSliders = /\\bInfinity\\b/.test(visibleBodyText());
    for (const slider of sliders) {
      if (!slider.isConnected || !isElementVisible(slider)) continue;
      const origVal = slider.value;
      const minVal = slider.min !== "" && Number.isFinite(Number(slider.min)) ? slider.min : "0";
      const maxVal = slider.max !== "" && Number.isFinite(Number(slider.max)) ? slider.max : "100";
      for (const extreme of [minVal, maxVal]) {
        if (!slider.isConnected || !isElementVisible(slider)) break;
        try {
          setNativeInputValue(slider, extreme);
          slider.dispatchEvent(new Event("input", { bubbles: true }));
          slider.dispatchEvent(new Event("change", { bubbles: true }));
          slider.dispatchEvent(makePointerEvent("pointerup", slider));
        } catch (e) {
          window.__lint_push("render", e, "slider interaction error");
        }
        await pumpFrames(2, 30);
        checkBadVisibleText("after slider extreme (" + extreme + ")", !hadInfinityBeforeSliders);
      }
      if (slider.isConnected) {
        try {
          setNativeInputValue(slider, origVal);
          slider.dispatchEvent(new Event("input", { bubbles: true }));
          slider.dispatchEvent(new Event("change", { bubbles: true }));
        } catch {}
        await pumpFrames(1, 20);
      }
    }

    // 3c. Fill & submit first visible <form> with a text/number/email/search input
    const forms = Array.from(document.querySelectorAll("form")).filter(isElementVisible);
    for (const form of forms) {
      const inp = form.querySelector('input:not([type]), input[type="text"], input[type="search"], input[type="email"], input[type="number"]');
      if (!inp || !isElementVisible(inp) || inp.readOnly) continue;
      const submitBtn = form.querySelector('button[type="submit"], button:not([type]), input[type="submit"]');
      const submitLabel = submitBtn ? (submitBtn.textContent || submitBtn.value || "").trim() : "";
      if (/delete|remove|reset|clear/i.test(submitLabel)) continue;
      const sample = inp.type === "number" ? "42" : inp.type === "email" ? "test@example.com" : "Lint item";
      try {
        setNativeInputValue(inp, sample);
        inp.dispatchEvent(new Event("input", { bubbles: true }));
        inp.dispatchEvent(new Event("change", { bubbles: true }));
        await pumpFrames(1, 20);
        form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
      } catch (e) {
        window.__lint_push("render", e, "form submit error");
      }
      await pumpFrames(2, 40);
      checkBadVisibleText("after form submit", false);
      break;
    }

    // 3d. Dispatch pointerdown + pointerup on up to 2 visible [role="button"] elements
    const roleButtons = Array.from(document.querySelectorAll('[role="button"]'))
      .filter((el) => el.tagName !== "BUTTON" && isVisibleEnabled(el))
      .slice(0, 2);
    for (const rb of roleButtons) {
      try {
        rb.dispatchEvent(makePointerEvent("pointerdown", rb));
        await pumpFrames(1, 25);
        rb.dispatchEvent(makePointerEvent("pointerup", rb));
      } catch (e) {
        window.__lint_push("render", e, "role=button pointer error");
      }
      await pumpFrames(2, 30);
      checkBadVisibleText("after role=button press", false);
    }
  } catch (e) {
    window.__lint_push("render", e, "interaction exercise error");
  } finally {
    if (window.__gu && origGu) {
      window.__gu.ai = origGu.ai;
      window.__gu.attach = origGu.attach;
      window.__gu.detach = origGu.detach;
      window.__gu.sendPrompt = origGu.sendPrompt;
      window.__gu.prefillPrompt = origGu.prefillPrompt;
      window.__gu.openLink = origGu.openLink;
    }
    try { window.indirectUi = origIndirectUi; } catch {}
  }

  // 4. Desktop layout defect checks
  try {
    const hudPills = document.querySelectorAll(".gu-hud-pill");
    for (let i = 0; i < hudPills.length; i++) {
      const pill = hudPills[i];
      const cs = window.getComputedStyle(pill);
      if (!cs || cs.display === "none" || cs.visibility === "hidden") continue;
      const cw = pill.clientWidth || 0;
      const ch = pill.clientHeight || 0;
      if (cw <= 0 || ch <= 0) continue;
      let clipped = pill.scrollHeight > ch + 3 || pill.scrollWidth > cw + 3;
      let measuredW = pill.scrollWidth || cw;
      if (!clipped && (cs.overflow === "hidden" || cs.overflowX === "hidden")) {
        const txt = (pill.innerText || pill.textContent || "").replace(/\\s+/g, " ").trim();
        if (txt.length > 0 && cs.whiteSpace === "nowrap") {
          const fs = parseFloat(cs.fontSize);
          const fontPx = Number.isFinite(fs) && fs > 0 ? fs : 11.5;
          const padL = parseFloat(cs.paddingLeft) || 0;
          const padR = parseFloat(cs.paddingRight) || 0;
          const innerAvail = Math.max(0, cw - padL - padR);
          const estW = Math.ceil(txt.length * fontPx * 0.55);
          if (estW > innerAvail + 8) {
            clipped = true;
            measuredW = Math.ceil(estW + padL + padR);
          }
        }
      }
      if (clipped) {
        window.__lint_warn(
          "layout defect: .gu-hud-pill text is clipped (" + measuredW + "x" + pill.scrollHeight + " > " + cw + "x" + ch + ") — widen the pill or allow wrapping",
        );
        break;
      }
    }
    const stageHuds = document.querySelectorAll(".gu-stage-hud");
    const zoomControls = document.querySelectorAll(".leaflet-control-zoom");
    if (stageHuds.length > 0 && zoomControls.length > 0) {
      let overlaps = false;
      for (let i = 0; i < stageHuds.length && !overlaps; i++) {
        const hud = stageHuds[i];
        const hcs = window.getComputedStyle(hud);
        if (hcs && (hcs.display === "none" || hcs.visibility === "hidden")) continue;
        const hudChildren = Array.from(hud.children || []);
        const hudTargets = hudChildren.length > 0 ? hudChildren : [hud];
        for (let k = 0; k < hudTargets.length && !overlaps; k++) {
          const target = hudTargets[k];
          const tcs = window.getComputedStyle(target);
          if (tcs && (tcs.display === "none" || tcs.visibility === "hidden")) continue;
          const hr = target.getBoundingClientRect();
          if (hr.width <= 0 || hr.height <= 0) continue;
          for (let j = 0; j < zoomControls.length; j++) {
            const zr = zoomControls[j].getBoundingClientRect();
            if (zr.width <= 0 || zr.height <= 0) continue;
            if (hr.left < zr.right && hr.right > zr.left && hr.top < zr.bottom && hr.bottom > zr.top) {
              overlaps = true;
              break;
            }
          }
        }
      }
      if (overlaps) {
        window.__lint_warn(
          "layout defect: .gu-stage-hud overlaps .leaflet-control-zoom — reposition the HUD or Leaflet zoom controls",
        );
      }
    }
    if (document.querySelector(".gu-kpi.gu-kpi-item")) {
      window.__lint_warn(
        "layout defect: .gu-kpi and .gu-kpi-item combined on the same element — .gu-kpi is the grid wrapper and .gu-kpi-item is each child cell",
      );
    }
  } catch {}

  // 5. Narrow mobile viewport exercise (390px): catches negative canvas radius /
  // zero-width layout crashes on mobile resize and flags severe horizontal
  // overflow (> 420px) as an actionable warning.
  try {
    const prevHtmlW = document.documentElement.style.width;
    const prevBodyW = document.body.style.width;
    try {
      document.documentElement.style.width = "390px";
      document.body.style.width = "390px";
      window.dispatchEvent(new Event("resize"));
      await pumpFrames(3, 100);
      const rootEl =
        document.querySelector(".gu-root") ||
        Array.from(document.body.children).find((el) => el.tagName !== "SCRIPT" && el.tagName !== "STYLE");
      const scrollW = rootEl
        ? Math.max(rootEl.scrollWidth || 0, Math.ceil(rootEl.getBoundingClientRect().width || 0))
        : 0;
      if (scrollW > 420) {
        window.__lint_warn(
          "mobile layout warning (390px): horizontal overflow detected (scrollWidth=" +
            scrollW +
            "px > 420px) — check fixed widths, wide tables (.gu-table-wrap), or unwrapped controls",
        );
      } else if (scrollW > 410) {
        R.notes.push(
          "mobile layout note (390px): horizontal overflow detected (scrollWidth=" +
            scrollW +
            "px > 410px) — check fixed widths, wide tables (.gu-table-wrap), or unwrapped controls",
        );
      }
    } finally {
      document.documentElement.style.width = prevHtmlW;
      document.body.style.width = prevBodyW;
      try { window.dispatchEvent(new Event("resize")); } catch {}
    }
  } catch (e) {
    window.__lint_push("render", e, "mobile resize exercise error");
  }

  // 6. Persistence Lifecycle Reload Hydration Probe: if saveState(snap) ran
  // during interaction, unmount and re-mount <App {...hydrated} /> (merging
  // initial fence state with saved snap) to verify clean reload hydration
  // with zero errors and zero NaN/undefined.
  const AppComp = (widgetModule && widgetModule.default) || (typeof window.App === "function" ? window.App : null);
  if (H.saveState.savedSnap && AppComp) {
    H.phase = "reload";
    try {
      if (window.__gu && typeof window.__gu.destroy === "function") window.__gu.destroy();
      const hydrated = Object.assign({}, H.initialState, H.saveState.savedSnap);
      if (window.__gu) window.__gu.state = hydrated;
      const reloadRoot = window.ReactDOMClient.createRoot(document.body);
      reloadRoot.render(window.React.createElement(AppComp, hydrated));
      if (window.__gu && window.__gu.onDestroy) window.__gu.onDestroy(function () { reloadRoot.unmount(); });
      await pumpFrames(3, 120);
      checkBadVisibleText("after reload hydration", false);
    } catch (e) {
      window.__lint_push("render", e, "reload hydration error");
    }
  }
}
try {
  var pf = window.__guWebglPolyfill;
  if (pf && pf.summary) {
    R.webgl = { installed: !!pf.installed, native: pf.reason === "native-webgl-available", summary: pf.summary() };
    // Shader compile/link diagnostics are REAL widget bugs (a driver reports
    // them the same way) — surface them as render findings.
    var se = (R.webgl.summary && R.webgl.summary.shaderErrors) || [];
    for (var wi = 0; wi < se.length; wi++) {
      R.errors.push({ phase: "render", message: "WebGL shader compile/link failed: " + se[wi], file: "widget.js" });
    }
    var hasMountedWebglCanvas = Array.from(document.querySelectorAll("canvas")).some(function (c) {
      return c.__lintCtxType === "webgl" || c.__lintCtxType === "webgl2" || c.__lintCtxType === "experimental-webgl";
    });
    if (
      renderOk &&
      R.errors.length === 0 &&
      hasMountedWebglCanvas &&
      R.webgl.summary &&
      R.webgl.summary.contexts > 0 &&
      R.webgl.summary.drawCalls === 0 &&
      R.webgl.summary.programs === 0 &&
      R.webgl.summary.shaders === 0
    ) {
      R.errors.push({
        phase: "render",
        message:
          "WebGL canvas is completely blank: " +
          R.webgl.summary.contexts +
          " WebGL context(s) created but 0 shaders/programs/draw calls ran — call renderer.render(scene, camera) on mount and inside your animation loop",
        file: "widget.js",
      });
    }
  }
} catch (e) { /* stats are best-effort */ }
// 7. Unmount & Resource Leak Probe: unmount the React root, tick 100ms, and
// warn if intervals, rAF loops, or AudioContexts leaked after unmount.
if (renderOk) {
  H.phase = "unmount";
  H.unmounted = true;
  try {
    if (window.__gu && typeof window.__gu.destroy === "function") window.__gu.destroy();
  } catch (e) {
    window.__lint_push("render", e, "unmount cleanup error");
  }
  try {
    const g = window.gsap;
    if (g && g.ticker && typeof g.ticker.sleep === "function") {
      const activeTweens =
        g.globalTimeline && typeof g.globalTimeline.getChildren === "function"
          ? g.globalTimeline.getChildren(true, true, false).filter((t) => t && typeof t.isActive === "function" && t.isActive()).length
          : 0;
      if (activeTweens === 0) g.ticker.sleep();
    }
  } catch {}
  await new Promise((r) => H.origSetTimeout.call(window, r, 100));
  const leakedIntervals = H.activeIntervals.size;
  const leakedRafs = H.activeRafs.size;
  let leakedAudio = 0;
  for (const ac of H.openAudioContexts) {
    if (!ac || ac.state !== "closed") leakedAudio++;
  }
  if (leakedIntervals > 0) {
    window.__lint_warn(
      "resource leak after unmount: " + leakedIntervals + " active setInterval timer(s) were not cleared in useEffect cleanup (call clearInterval on unmount)",
    );
  }
  if (leakedAudio > 0) {
    window.__lint_warn(
      "resource leak after unmount: " + leakedAudio + " AudioContext instance(s) were not closed in useEffect cleanup (call ctx.close() on unmount)",
    );
  }
  if (leakedRafs > 0) {
    window.__lint_warn(
      "resource leak after unmount: " + leakedRafs + " active requestAnimationFrame loop(s) were not cancelled in useEffect cleanup (call cancelAnimationFrame on unmount)",
    );
  }
  for (const id of Array.from(H.activeIntervals)) { try { H.origClearInterval.call(window, id); } catch {} }
  for (const id of Array.from(H.activeRafs)) { try { H.origCancelRaf.call(window, id); } catch {} }
}
R.done = true;
</script>
</body></html>`;
}

/** The test module: the model's test code plus the exported fn runner. */
function testModuleSource(testCode: string): string {
  // escapeScriptClose is belt-and-braces: the test code is model-authored
  // and the module is inlined into a <script type="module"> tag.
  return `${escapeScriptClose(testCode)}
;export default (async () => {
  if (typeof test === "function") { await test(); }
  else if (typeof run === "function") { await run(); }
})();`;
}

/* ---------------- phases ---------------- */

/**
 * Replace the widget import specifier with an audit-allowed placeholder
 * without losing the model's positions: the rewrite keeps every line and
 * only shifts columns on the lines it touches, so a position maps back by
 * the replaced span's length delta. Frames and findings must always show
 * the model's own `test` text, never the internal placeholder.
 */
function rewriteWidgetSpecifier(test: string, placeholder: string): {
  src: string;
  toOriginal: (pos: SourcePosition) => SourcePosition;
} {
  const spec = /(from\s*|\bimport\s*(?:\(\s*)?)(["'])(\.\/)?widget(\.tsx)?\2/g;
  const rewrites: { line: number; start: number; end: number; original: number }[] = [];
  let src = "";
  let line = 1;
  let lineStart = 0;
  const append = (text: string) => {
    src += text;
    const nl = text.lastIndexOf("\n");
    if (nl >= 0) {
      line += text.split("\n").length - 1;
      lineStart = src.length - (text.length - nl - 1);
    }
  };
  let copied = 0;
  for (const m of test.matchAll(spec)) {
    const at = m.index ?? 0;
    append(test.slice(copied, at));
    append(m[1]);
    const replacement = `${m[2]}${placeholder}${m[2]}`;
    rewrites.push({
      line,
      start: src.length - lineStart,
      end: src.length - lineStart + replacement.length,
      original: m[0].length - m[1].length,
    });
    append(replacement);
    copied = at + m[0].length;
  }
  append(test.slice(copied));
  return {
    src,
    toOriginal: (pos) => {
      let shift = 0;
      for (const r of rewrites) {
        if (r.line !== pos.line) continue;
        if (pos.column >= r.end) shift += r.end - r.start - r.original;
        else if (pos.column > r.start) {
          return { line: pos.line, column: r.start - shift + Math.min(pos.column - r.start, r.original) };
        }
      }
      return { line: pos.line, column: pos.column - shift };
    },
  };
}

function compilePhase(
  source: string,
  frameSource: string = source,
  remap?: (pos: SourcePosition) => SourcePosition,
  checkWidgetStatic = false,
): { ok: boolean; code: string; map: SourceMapIndex | null; errors: WidgetLintError[]; warnings: string[] } {
  const compiled = compileWidgetForLint(source);
  if (!compiled.ok) {
    const pos = compiled.pos && remap ? remap(compiled.pos) : compiled.pos;
    const auditLike = /import|specifier|parseable|unsupported syntax|forbidden/i.test(compiled.error);
    return {
      ok: false,
      code: "",
      map: null,
      errors: [{
        phase: auditLike ? "audit" : "compile",
        message: withFrame(compiled.error, frameSource, pos),
        line: pos?.line,
        column: pos?.column,
      }],
      warnings: [],
    };
  }
  // Capabilities the boundary stripped are lint findings too (with the
  // ORIGINAL line they sit on): the widget saved WITHOUT them, and the
  // model needs to know why its code behaves differently.
  const errors: WidgetLintError[] = compiled.findings.map((f) => {
    const pos = f.line ? { line: f.line, column: f.column ?? 0 } : undefined;
    const mapped = pos && remap ? remap(pos) : pos;
    return {
      phase: "audit" as const,
      line: mapped?.line,
      column: mapped?.column,
      message: withFrame(`${f.reason} — removed from the module (the widget runs without it)`, frameSource, mapped),
    };
  });
  const warnings: string[] = [];
  if (checkWidgetStatic) {
    const mapStaticPos = (f: { line?: number; column?: number }) => {
      const orig = f.line ? compiled.map.originalPositionFor(f.line, f.column ?? 0) : null;
      const pos = orig ?? (f.line ? { line: f.line, column: f.column ?? 0 } : undefined);
      return pos && remap ? remap(pos) : pos;
    };
    for (const f of auditCanvasCssVars(compiled.code)) {
      const mapped = mapStaticPos(f);
      errors.push({
        phase: "audit",
        line: mapped?.line,
        column: mapped?.column,
        message: withFrame(f.reason, frameSource, mapped),
      });
    }
    const behavior = auditWidgetBehavior(compiled.code);
    for (const f of behavior.errors) {
      const mapped = mapStaticPos(f);
      errors.push({
        phase: "audit",
        line: mapped?.line,
        column: mapped?.column,
        message: withFrame(f.reason, frameSource, mapped),
      });
    }
    for (const w of behavior.warnings) {
      const mapped = mapStaticPos(w);
      warnings.push(mapped?.line ? `line ${mapped.line}: ${w.reason}` : w.reason);
    }
  }
  return { ok: true, code: compiled.code, map: compiled.map, errors, warnings };
}

/* ---------------- entry ---------------- */

export async function runWidgetLint(req: WidgetLintRequest): Promise<WidgetLintResult> {
  try {
    return await runWidgetLintInner(req);
  } catch (e) {
    if (e instanceof WidgetLintBusyError) throw e;
    // The lint is the model's feedback loop: an internal failure must come
    // back as a finding with the real message, never as a thrown error.
    return {
      ok: false,
      errors: [{ phase: "compile", message: `internal lint error: ${e instanceof Error ? e.message : String(e)}` }],
      warnings: [],
      output: "",
      durationMs: 0,
    };
  }
}

async function runWidgetLintInner(req: WidgetLintRequest): Promise<WidgetLintResult> {
  const started = Date.now();
  const errors: WidgetLintError[] = [];
  const output: string[] = [];

  const compiled = compilePhase(req.source, req.source, undefined, true);
  if (!compiled.ok) {
    errors.push(...compiled.errors);
    return { ok: false, errors, warnings: compiled.warnings, output: "", durationMs: Date.now() - started };
  }
  // Stripped-capability findings are reported WITH the render (the module
  // was sanitized, so it still runs — but the model must know what went).
  errors.push(...compiled.errors);

  let stateJSON = "{}";
  const rawState = typeof req.state === "string" ? req.state.trim() : "";
  if (rawState) {
    try {
      stateJSON = JSON.stringify(JSON.parse(rawState));
    } catch {
      errors.push({ phase: "render", message: `state header is not valid JSON: ${rawState.slice(0, 120)}` });
    }
  }

  let testModule: string | null = null;
  let testMap: SourceMapIndex | null = null;
  let testRemap: ((pos: SourcePosition) => SourcePosition) | undefined;
  const testSource = req.test ?? "";
  if (req.test && req.test.trim()) {
    // The test imports the widget module with the "widget" specifier —
    // route it through an allowed placeholder for the audit, then back to
    // the colocated ./widget.js the lint page maps. Compilation still
    // reports positions and frames in the MODEL's test source.
    const placeholder = "https://esm.sh/__widget__";
    const rewritten = rewriteWidgetSpecifier(req.test, placeholder);
    if (!rewritten.src.includes(placeholder)) {
      errors.push({ phase: "test", message: `test code must import the widget module ("widget" or "./widget") to exercise its exports` });
    } else {
      testRemap = rewritten.toOriginal;
      const compiledTest = compilePhase(rewritten.src, req.test, rewritten.toOriginal);
      if (!compiledTest.ok) {
        // The test-code boundary failure keeps the historical "audit"
        // phase label (the boundary = transform + audit).
        for (const e of compiledTest.errors) {
          errors.push({ ...e, phase: e.phase === "compile" ? "audit" : e.phase });
        }
      } else {
        for (const f of compiledTest.errors) errors.push(f);
        testMap = compiledTest.map;
        testModule = testModuleSource(compiledTest.code.split(placeholder).join("./widget.js"));
      }
    }
  }

  const releaseSlot = await acquireObscuraSlot(req.signal);
  let renderErrors: WidgetLintError[];
  let webgl: WebGLReport | null;
  let pageNotes: string[];
  let pageWarnings: string[];
  try {
    const out = await runInObscura({
      widgetModule: buildJsxModuleBody(compiled.code),
      testModule,
      stateJSON,
      timeoutS: testModule ? Math.min(LINT_TIMEOUT_S, TEST_TIMEOUT_S + 5) : LINT_TIMEOUT_S,
      widgetMap: compiled.map,
      testMap: testMap,
      testRemap,
      widgetSource: req.source,
      testSource: testSource,
      signal: req.signal,
    });
    renderErrors = out.errors;
    webgl = out.webgl;
    pageNotes = out.notes;
    pageWarnings = out.warnings;
  } finally {
    releaseSlot();
  }
  // Shader compile/link failures reported by the WebGL polyfill are real
  // widget bugs (a driver reports them identically) — fail the lint with
  // them. Environment limitations of the lint browser (software
  // rasterization, no MSAA resolve, …) are NOT widget bugs: production
  // browsers have real WebGL. They surface as notes instead of failing.
  const isShaderBug = (m: string) => m.startsWith("WebGL shader compile/link failed:");
  const shaderBugs = renderErrors.filter((e) => isShaderBug(e.message));
  const real = renderErrors.filter((e) => !isLintEnvLimitation(e.message) && !isShaderBug(e.message));
  const envNotes = renderErrors.filter((e) => isLintEnvLimitation(e.message) && !isShaderBug(e.message));
  errors.push(...real, ...shaderBugs);
  const warnings = Array.from(
    new Set([...compiled.warnings, ...pageWarnings].filter((w): w is string => typeof w === "string" && w.length > 0)),
  );
  const notes = [...webglNotes(webgl), ...pageNotes];
  for (const e of envNotes.slice(0, 3)) {
    notes.push(`lint-browser limitation (not a widget bug): ${e.message.split("\n")[0]}`);
  }
  if (!errors.some((e) => e.phase === "render")) {
    output.push("render: ok");
    if (testModule && !errors.some((e) => e.phase === "test")) output.push("test: ok");
  }

  return { ok: errors.length === 0, errors, warnings, notes, output: output.join("\n"), durationMs: Date.now() - started };
}

type ObscuraRun = {
  widgetModule: string;
  testModule: string | null;
  stateJSON: string;
  timeoutS: number;
  /** Original-source mapping + text for code frames (widget / test). */
  widgetMap: SourceMapIndex | null;
  testMap: SourceMapIndex | null;
  /** Rewritten-test → model-test positions (widget placeholder subst.). */
  testRemap?: (pos: SourcePosition) => SourcePosition;
  widgetSource: string;
  testSource: string;
  signal?: AbortSignal;
};
type LintPageResult = {
  errors?: PageError[];
  warnings?: string[];
  output?: string[];
  notes?: string[];
  done?: boolean;
  webgl?: WebGLReport | null;
};

/** WebGL availability + exercise stats reported by the lint page polyfill. */
type WebGLReport = {
  installed?: boolean;
  native?: boolean;
  summary?: {
    contexts?: number;
    programs?: number;
    shaders?: number;
    drawCalls?: number;
    clearCalls?: number;
    compileErrors?: number;
    linkErrors?: number;
    uniformsSet?: number;
    textures?: number;
    buffers?: number;
    warnings?: string[];
    shaderErrors?: string[];
  } | null;
};

/**
 * Turns the WebGL report into non-fatal notes: how much of the 3D path the
 * smoke render actually exercised. Only widgets that actually used WebGL
 * get a note (that it was tested on the polyfill); a 2D widget says nothing.
 */
function webglNotes(webgl: WebGLReport | null | undefined): string[] {
  if (!webgl) return [];
  const s = webgl.summary;
  if (!s) return [];
  if ((s.contexts ?? 0) === 0) return []; // never exercised: nothing to report
  const via = webgl.native ? "WebGL" : "WebGL polyfill (software)";
  const notes: string[] = [];
  notes.push(
    `3D exercised via ${via}: ${s.contexts} context(s), ${s.programs} program(s), ` +
      `${s.shaders} shader(s), ${s.drawCalls} draw call(s), ${s.uniformsSet} uniform(s), ` +
      `${s.textures} texture(s), ${s.buffers} buffer(s)`,
  );
  if (s.warnings && s.warnings.length > 0) notes.push(`3D notes: ${s.warnings.slice(0, 6).join("; ")}`);
  return notes;
}

/**
 * The lint browser ships no GPU. The WebGL polyfill makes the whole
 * three.js/WebGL API work in software, so 3D widgets ARE exercised there —
 * only things a polyfill cannot faithfully emulate (real rasterization,
 * MSAA resolve, GPU sync timing) may remain as environment limitations.
 * They surface as notes; every other render error is a finding.
 */
function isLintEnvLimitation(message: string): boolean {
  return /no 3d support|GPU device (?:lost|removed)|Error creating (?:GL|WebGL|a WebGL)|software-simplified by the (?:software )?polyfill/i.test(
    message,
  );
}

/** Same phase + same first line = the same finding (dual reporting paths). */
function dedupeErrors(errors: WidgetLintError[]): WidgetLintError[] {
  const seen = new Set<string>();
  return errors.filter((e) => {
    const key = e.phase + "\u0000" + e.message.split("\n")[0];
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

/**
 * Maps one page error (compiled position inside widget.js/test.js) back to
 * the MODEL's source and appends a code frame pointing at the region to fix.
 */
function finalizePageError(e: PageError, run: ObscuraRun): WidgetLintError {
  const isTest = e.file === "test.js" || e.phase === "test";
  const map = isTest ? run.testMap : run.widgetMap;
  const source = isTest ? run.testSource : run.widgetSource;
  let pos: SourcePosition | undefined;
  if (e.line && map) {
    const orig = map.originalPositionFor(e.line, typeof e.column === "number" && e.column > 0 ? e.column - 1 : 0);
    if (orig) pos = isTest && run.testRemap ? run.testRemap(orig) : orig;
    else pos = { line: e.line, column: 0 };
  } else if (e.line) {
    pos = { line: e.line, column: 0 };
  }
  return {
    phase: e.phase,
    line: pos?.line,
    column: pos?.column,
    message: withFrame(String(e.message || "").slice(0, 2000), source, pos),
  };
}

/**
 * One obscura attempt. The `--eval` snapshot is taken when the page load
 * settles, which happens EARLY when the harness is blocked on a hanging
 * test — so a "not done" result is inconclusive and the runner retries
 * until the deadline.
 */
async function obscuraOnce(
  binary: string,
  dir: string,
  timeoutS: number,
  signal?: AbortSignal,
): Promise<{ parsed: LintPageResult | null; raw: string; stderr: string; aborted?: boolean }> {
  if (signal?.aborted) {
    return { parsed: null, raw: "", stderr: "", aborted: true };
  }
  let proc;
  try {
    proc = Bun.spawn(
      [binary, "fetch", `file://${path.join(dir, "lint.html")}`, "--eval", "JSON.stringify(window.__lint_result)", "--quiet", "--timeout", String(timeoutS)],
      { stdout: "pipe", stderr: "pipe" },
    );
  } catch (e) {
    // posix_spawn ENOENT on an existing file = the dynamic loader is
    // missing (glibc binary on a musl/distroless image).
    return {
      parsed: null,
      raw: "",
      stderr:
        `lint browser cannot start (${e instanceof Error ? e.message : String(e)}) — ` +
        `obscura needs glibc: run the gateway on a glibc base image (e.g. debian:slim), ` +
        `install gcompat on Alpine, or set OBSCURA_PATH to a working binary`,
    };
  }
  const killProc = () => {
    try {
      proc.kill();
    } catch {}
  };
  const killer = setTimeout(killProc, timeoutS * 1000 + 2000);
  const onAbort = () => killProc();
  signal?.addEventListener("abort", onAbort, { once: true });
  if (signal?.aborted) killProc();
  let stdout: string;
  let stderr: string;
  try {
    [stdout, stderr] = await Promise.all([
      new Response(proc.stdout).text(),
      new Response(proc.stderr).text(),
    ]);
  } finally {
    clearTimeout(killer);
    signal?.removeEventListener("abort", onAbort);
  }
  if (signal?.aborted) {
    return { parsed: null, raw: "", stderr: "", aborted: true };
  }
  const out = stdout.trim();
  let parsed: LintPageResult | null;
  try {
    parsed = out ? JSON.parse(out) : null;
  } catch {
    parsed = null;
  }
  return { parsed, raw: out, stderr };
}

async function runInObscura(run: ObscuraRun): Promise<{ errors: WidgetLintError[]; warnings: string[]; webgl: WebGLReport | null; notes: string[] }> {
  let binary: string;
  try {
    binary = await ensureObscuraBrowser();
  } catch (e) {
    return {
      errors: [{ phase: "render", message: `lint browser unavailable: ${e instanceof Error ? e.message : String(e)}` }],
      warnings: [],
      webgl: null,
      notes: [],
    };
  }

  const dir = mkdtempSync(path.join(tmpdir(), "gen-ui-lint-"));
  try {
    // Vendored lib bundles the widget (or test) references — a lib global
    // like `d3` lands here as an appended side-effect import. Missing
    // bundles stay missing on purpose: the import error is a real finding.
    const libEntries: Record<string, string> = {};
    const kitSource = buildKitModule();
    const allCode =
      run.widgetModule +
      (run.testModule ? `\n${run.testModule}` : "") +
      (run.widgetModule.includes(KIT_MODULE_SPECIFIER) || run.testModule?.includes(KIT_MODULE_SPECIFIER)
        ? `\n${kitSource}`
        : "");
    for (const [spec, file] of referencedLibModules(allCode)) {
      const source = readVendorFile(file);
      if (source == null) continue;
      mkdirSync(path.join(dir, "lib"), { recursive: true });
      writeFileSync(path.join(dir, "lib", file), source);
      libEntries[spec] = `./lib/${file}`;
    }
    const kitPath = path.join(dir, "kit.js");
    writeFileSync(kitPath, kitSource);
    const kitUrl = pathToFileURL(kitPath).href;
    writeFileSync(path.join(dir, "lint.html"), lintPageHTML(run.stateJSON, !!run.testModule, libEntries, kitUrl));
    writeFileSync(path.join(dir, "react-shim.js"), buildReactShimModule());
    writeFileSync(path.join(dir, "widget.js"), run.widgetModule);
    if (run.testModule) writeFileSync(path.join(dir, "test.js"), run.testModule);

    // The page is a file:// document with no gateway access — the browser
    // process IS the sandbox. `window.__lint_result.done` carries the
    // verdict; a hanging render/test never sets it, and the deadline below
    // is what turns that into a "timed out" lint error.
    const deadline = Date.now() + run.timeoutS * 1000;
    let last: Awaited<ReturnType<typeof obscuraOnce>> | null = null;
    for (let attempt = 0; attempt < MAX_OBSCURA_ATTEMPTS && Date.now() < deadline; attempt++) {
      if (run.signal?.aborted) {
        return {
          errors: [{ phase: run.testModule ? "test" : "render", message: "lint aborted" }],
          warnings: [],
          webgl: last?.parsed?.webgl ?? null,
          notes: [],
        };
      }
      if (attempt > 0) {
        await sleepAbortable(OBSCURA_RETRY_DELAY_MS, run.signal);
        if (run.signal?.aborted) {
          return {
            errors: [{ phase: run.testModule ? "test" : "render", message: "lint aborted" }],
            warnings: [],
            webgl: last?.parsed?.webgl ?? null,
            notes: [],
          };
        }
        if (Date.now() >= deadline) break;
      }
      last = await obscuraOnce(binary, dir, Math.max(2, Math.ceil((deadline - Date.now()) / 1000)), run.signal);
      if (last.aborted || run.signal?.aborted) {
        return {
          errors: [{ phase: run.testModule ? "test" : "render", message: "lint aborted" }],
          warnings: [],
          webgl: last?.parsed?.webgl ?? null,
          notes: [],
        };
      }
      // A binary that cannot even spawn never produces a page result: report
      // the loader diagnostic immediately instead of retrying to the deadline.
      if (last.stderr.startsWith("lint browser cannot start")) {
        return {
          errors: [{ phase: "render", message: last.stderr.trim().slice(0, 2000) }],
          warnings: [],
          webgl: null,
          notes: [],
        };
      }
      if (last.parsed && last.parsed.done) {
        return {
          errors: dedupeErrors((last.parsed.errors || []).map((e) => finalizePageError(e, run))),
          warnings: Array.isArray(last.parsed.warnings)
            ? last.parsed.warnings.filter((w): w is string => typeof w === "string" && w.length > 0)
            : [],
          webgl: last.parsed.webgl ?? null,
          notes: Array.isArray(last.parsed.notes)
            ? last.parsed.notes.filter((n): n is string => typeof n === "string" && n.length > 0)
            : [],
        };
      }
    }

    // Deadline passed without a finished result: a hang somewhere. Errors
    // recorded before the hang are real findings — keep them, append the
    // timeout verdict.
    const found = dedupeErrors((last?.parsed?.errors || []).map((e) => finalizePageError(e, run)));
    return {
      errors: [...found, { phase: run.testModule ? "test" : "render", message: `lint timed out after ${run.timeoutS}s` }],
      warnings: Array.isArray(last?.parsed?.warnings)
        ? last.parsed.warnings.filter((w): w is string => typeof w === "string" && w.length > 0)
        : [],
      webgl: last?.parsed?.webgl ?? null,
      notes: Array.isArray(last?.parsed?.notes)
        ? last.parsed.notes.filter((n): n is string => typeof n === "string" && n.length > 0)
        : [],
    };
  } finally {
    try {
      rmSync(dir, { recursive: true, force: true });
    } catch {}
  }
}
