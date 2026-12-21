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
import { compileWidgetForLint, SourceMapIndex, type SourcePosition } from "../../web/src/indirect-code/components/generative-ui/lint-compile";
import { createCodeFrame } from "../../web/src/indirect-code/components/generative-ui/code-frame";
import { auditCanvasCssVars, buildJsxModuleBody, escapeScriptClose } from "../../web/src/indirect-code/components/generative-ui/model-code";
import { buildReactShimModule, buildRuntimeScript, WIDGET_BASE_CSS } from "../../web/src/indirect-code/components/generative-ui/widget-doc";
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
export function lintPageHTML(stateJSON: string, hasTest: boolean, libEntries: Record<string, string>): string {
  return `<!doctype html>
<html><head><meta charset="utf-8"><meta http-equiv="Content-Security-Policy" content="${LINT_PAGE_CSP}"></head><body>
<style>${WIDGET_BASE_CSS}</style>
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
  // Obscura swallows uncaught exceptions in requestAnimationFrame / timer
  // callbacks without firing window "error" — wrap them so post-mount /
  // post-click rAF and timer crashes always surface as render findings.
  var origRaf = window.requestAnimationFrame;
  if (typeof origRaf === "function") {
    window.requestAnimationFrame = function (cb) {
      if (typeof cb !== "function") return origRaf.call(window, cb);
      return origRaf.call(window, function (ts) {
        try { return cb(ts); } catch (e) { window.__lint_push("render", e, "requestAnimationFrame error"); }
      });
    };
  }
  function wrapTimer(name) {
    var orig = window[name];
    if (typeof orig !== "function") return;
    window[name] = function (cb, delay) {
      if (typeof cb !== "function") return orig.apply(window, arguments);
      var extra = Array.prototype.slice.call(arguments, 2);
      return orig.call(window, function () {
        try { return cb.apply(this, extra); } catch (e) { window.__lint_push("render", e, name + " error"); }
      }, delay);
    };
  }
  wrapTimer("setTimeout");
  wrapTimer("setInterval");
  // Obscura also swallows uncaught exceptions thrown inside DOM event
  // listeners (resize, click, keydown, ...). Wrap addEventListener/removeEventListener
  // with a WeakMap so unsubscribe semantics stay intact while listener crashes
  // always surface as render findings.
  var listenerMap = new WeakMap();
  function wrapEventTarget(target) {
    if (!target || typeof target.addEventListener !== "function" || typeof target.removeEventListener !== "function") return;
    var origAdd = target.addEventListener;
    var origRemove = target.removeEventListener;
    target.addEventListener = function (type, listener, options) {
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
    target.removeEventListener = function (type, listener, options) {
      var wrapped = typeof listener === "function" ? listenerMap.get(listener) : null;
      return origRemove.call(this, type, wrapped || listener, options);
    };
  }
  var etProto = window.EventTarget && window.EventTarget.prototype;
  if (etProto) wrapEventTarget(etProto);
  if (!etProto || window.addEventListener !== etProto.addEventListener) wrapEventTarget(window);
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
  var canvasProto = window.HTMLCanvasElement && window.HTMLCanvasElement.prototype;
  if (canvasProto && typeof canvasProto.getContext === "function") {
    var origGetCtx = canvasProto.getContext;
    var patchedProtos = new WeakSet();
    function patchGrad(grad) {
      if (!grad || typeof grad !== "object") return grad;
      var gp = Object.getPrototypeOf(grad);
      var target = gp && gp !== Object.prototype && typeof gp.addColorStop === "function" ? gp : grad;
      if (patchedProtos.has(target)) return grad;
      if (typeof target.addColorStop === "function") {
        patchedProtos.add(target);
        var origStop = target.addColorStop;
        target.addColorStop = function (offset, color) {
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
      return ctx;
    }
    canvasProto.getContext = function (type) {
      var ctx = origGetCtx.apply(this, arguments);
      if (type === "2d" && ctx) return patchCtx2d(ctx);
      return ctx;
    };
  }
})();
window.__lint_result = { errors: [], output: [], notes: [], done: false, webgl: null };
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
async function phase(name, url, runFn) {
  const before = R.errors.length;
  try {
    const mod = await import(url);
    if (runFn) await runFn(mod);
  } catch (e) {
    // Through the page's reporter so the stack position is extracted and
    // mapped back to the model's source (a direct push has no position and
    // never gets a code frame).
    window.__lint_push(name, e, "phase error");
  }
  return R.errors.length === before;
}
const renderOk = await phase("render", "./widget.js");
if (renderOk) R.output.push("render: ok");
const pumpFrames = (minFrames, minMs) => new Promise((r) => {
  const t0 = Date.now();
  let frames = 0;
  const tick = () => {
    frames++;
    if (frames >= minFrames && Date.now() - t0 >= minMs) r();
    else requestAnimationFrame(tick);
  };
  requestAnimationFrame(tick);
});
// The widget mounts on the next animation frame (the runtime's $render).
// EXERCISE it then: pump real frames + timers for a while so update-phase
// bugs (game loops, setState ticks, resize handlers) land in errors too —
// a mount-only smoke render misses every "works until the first tick"
// failure.
await new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r)));
await pumpFrames(6, 350);
${hasTest ? `if (await phase("test", "./test.js", (mod) => mod.default)) R.output.push("test: ok");` : ""}
if (renderOk) {
  // Safe interaction exercise: click the first visible primary action button
  // with host side-effect hooks stubbed so click-to-play / post-start rAF
  // crashes surface in lint without triggering external host actions.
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
          ...(stubAi ? { ai: stubAi } : {}),
        });
      } catch {}
    }
    const skipRe = /reset|clear|delete|remove|attach|ai|hint|ask|send|export|stop|mute/i;
    const actionRe = /^(play|start|jogar|iniciar|run|go|launch|roll|spin|deal|step)$/i;
    const isVisibleEnabled = (el) => {
      if (!el || el.disabled || el.getAttribute("aria-disabled") === "true") return false;
      try {
        const cs = window.getComputedStyle(el);
        if (!cs || cs.display === "none" || cs.visibility === "hidden" || cs.pointerEvents === "none") return false;
        const rect = el.getBoundingClientRect();
        if (rect.width <= 0 || rect.height <= 0) return false;
      } catch {
        return false;
      }
      const label = (el.textContent || el.getAttribute("aria-label") || "").trim();
      return !skipRe.test(label);
    };
    const allButtons = Array.from(document.querySelectorAll("button"));
    const targetBtn =
      allButtons.find((b) => b.classList.contains("gu-btn-primary") && isVisibleEnabled(b)) ||
      allButtons.find((b) => {
        if (!isVisibleEnabled(b)) return false;
        const label = (b.textContent || b.getAttribute("aria-label") || "").trim();
        return actionRe.test(label);
      });
    if (targetBtn) {
      try { targetBtn.click(); } catch (e) { window.__lint_push("render", e, "click interaction error"); }
      await pumpFrames(4, 180);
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

  // Narrow mobile viewport exercise (390px): catches negative canvas radius /
  // zero-width layout crashes on mobile resize and reports wide horizontal
  // overflow as a non-fatal diagnostic note.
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
      if (scrollW > 410) {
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
  }
} catch (e) { /* stats are best-effort */ }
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
  checkCanvasCssVars = false,
): { ok: boolean; code: string; map: SourceMapIndex | null; errors: WidgetLintError[] } {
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
  if (checkCanvasCssVars) {
    for (const f of auditCanvasCssVars(compiled.code)) {
      const orig = f.line ? compiled.map.originalPositionFor(f.line, f.column ?? 0) : null;
      const pos = orig ?? (f.line ? { line: f.line, column: f.column ?? 0 } : undefined);
      const mapped = pos && remap ? remap(pos) : pos;
      errors.push({
        phase: "audit",
        line: mapped?.line,
        column: mapped?.column,
        message: withFrame(f.reason, frameSource, mapped),
      });
    }
  }
  return { ok: true, code: compiled.code, map: compiled.map, errors };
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
    return { ok: false, errors, output: "", durationMs: Date.now() - started };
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
  const notes = [...webglNotes(webgl), ...pageNotes];
  for (const e of envNotes.slice(0, 3)) {
    notes.push(`lint-browser limitation (not a widget bug): ${e.message.split("\n")[0]}`);
  }
  if (!errors.some((e) => e.phase === "render")) {
    output.push("render: ok");
    if (testModule && !errors.some((e) => e.phase === "test")) output.push("test: ok");
  }

  return { ok: errors.length === 0, errors, notes, output: output.join("\n"), durationMs: Date.now() - started };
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
type LintPageResult = { errors?: PageError[]; output?: string[]; notes?: string[]; done?: boolean; webgl?: WebGLReport | null };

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

async function runInObscura(run: ObscuraRun): Promise<{ errors: WidgetLintError[]; webgl: WebGLReport | null; notes: string[] }> {
  let binary: string;
  try {
    binary = await ensureObscuraBrowser();
  } catch (e) {
    return {
      errors: [{ phase: "render", message: `lint browser unavailable: ${e instanceof Error ? e.message : String(e)}` }],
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
    const allCode = run.widgetModule + (run.testModule ? `\n${run.testModule}` : "");
    for (const [spec, file] of referencedLibModules(allCode)) {
      const source = readVendorFile(file);
      if (source == null) continue;
      mkdirSync(path.join(dir, "lib"), { recursive: true });
      writeFileSync(path.join(dir, "lib", file), source);
      libEntries[spec] = `./lib/${file}`;
    }
    writeFileSync(path.join(dir, "lint.html"), lintPageHTML(run.stateJSON, !!run.testModule, libEntries));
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
          webgl: last?.parsed?.webgl ?? null,
          notes: [],
        };
      }
      if (attempt > 0) {
        await sleepAbortable(OBSCURA_RETRY_DELAY_MS, run.signal);
        if (run.signal?.aborted) {
          return {
            errors: [{ phase: run.testModule ? "test" : "render", message: "lint aborted" }],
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
          webgl: last?.parsed?.webgl ?? null,
          notes: [],
        };
      }
      // A binary that cannot even spawn never produces a page result: report
      // the loader diagnostic immediately instead of retrying to the deadline.
      if (last.stderr.startsWith("lint browser cannot start")) {
        return {
          errors: [{ phase: "render", message: last.stderr.trim().slice(0, 2000) }],
          webgl: null,
          notes: [],
        };
      }
      if (last.parsed && last.parsed.done) {
        return {
          errors: dedupeErrors((last.parsed.errors || []).map((e) => finalizePageError(e, run))),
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
