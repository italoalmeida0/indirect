/**
 * Generative UI model-code boundary (server + tests only — do NOT import from
 * SPA-bundled code; this runs where Bun and the AST libraries are available).
 *
 * The model writes ordinary React code, but it is still model-authored code
 * running in a CSP-locked sandbox document. The enforcement layer for that
 * boundary is structural, not textual:
 *
 *   Bun.Transpiler (tsx -> ESM)   [jsx-compile.ts]
 *   -> acorn parse (ESTree)       — understand the code
 *   -> acorn-walk (ancestor)      — decide what is forbidden (the audit)
 *   -> tree surgery               — remove exactly those nodes
 *   -> map-safe sanitize          — forbidden ranges replaced in place
 *                                 (magic-string: zero line movement)
 *   -> escapeScriptClose          — belt-and-braces for string literals
 *
 * A regex sanitizer is fooled by anything it was not written against: the
 * same call hidden in a computed member, split across lines, or a benign
 * string that merely LOOKS like a call ("eval(" in a code sample) gets cut.
 * With a tree, string literals are data (never touched) and forbidden
 * capabilities are matched by node shape: a `fetch(...)` CallExpression is
 * removed wherever it appears, and `window.__gu.state` reads — which the
 * contract explicitly allows — survive.
 *
 * Forbidden capabilities (the prompt forbids them too; this is the
 * enforcement layer):
 *   - dynamic code: eval, new Function, Function(), importScripts
 *   - network: fetch, XMLHttpRequest, WebSocket, EventSource, sendBeacon
 *   - navigation: location assignment/calls, window.open, history writes
 *   - HTML injection sinks: innerHTML/outerHTML/insertAdjacentHTML,
 *     document.write(writeln), setAttribute with on* / javascript: names,
 *     javascript: URLs in href/src-like props (including static template
 *     literals and `+` concatenations of string literals)
 *   - global pollution: assignment/update through window/document/globalThis,
 *     Object.assign into a global or prototype receiver, and ANY write to an
 *     identifier the module never declares (strict mode: `React = 1`,
 *     `({ window } = o)`, `for (React of xs)` all hit the global object)
 *   - reflection / prototype escapes: constructor/__proto__/prototype
 *     member chains, ownerDocument/defaultView window walk-backs, Reflect.*,
 *     Object reflection helpers plucked as values
 *   - capability member names on ANY receiver (`w.fetch`, `w["Function"]`,
 *     `w.eval`): an alias loses the global root, so the property name is the
 *     remaining evidence; a NON-NUMERIC computed link on a global chain
 *     (`document.body[k]`) is the same unauditable lookup — numeric indices
 *     behind safe heads (`document.forms[0]`) stay ordinary reads
 *   - global-object aliases (`const w = window`, `const O = Object`,
 *     `const h = window.history`, `({} = window)` — a destructuring
 *     assignment evaluates to its right side), for-in/for-of into a
 *     protected target, tagged templates
 *   - destructuring a capability name from a global/Object/Reflect source
 *     (`{ constructor }`, `{ fetch } = window`) — ordinary props of the
 *     same name stay untouched
 *   - named exports of a stripped binding (`export { f }` after the
 *     declaration was cut): the module would fail instantiation
 *   - dynamic import of anything but https://esm.sh/ string literals
 *
 * Everything else compiles through verbatim (byte-identical outside the
 * sanitized spots).
 * Unparseable code fails closed: it is rejected at compile time and dropped
 * by the sanitizer — code that cannot be parsed cannot be audited.
 */
import { parse, tokenizer, type Node } from "acorn";
import * as walk from "acorn-walk";
import MagicString from "magic-string";
import { KIT_EXPORTS, KIT_MODULE_SPECIFIER } from "./kit";
import { APP_KIT_EXPORTS, APP_KIT_MODULE_SPECIFIER } from "./app-kit";

export interface ModelModuleOptions {
  /** Allow importing from `"indirect/app"` (Personal Apps only; Talk widgets omit). */
  allowAppKit?: boolean;
  /** Allow external `https://esm.sh/` CDN imports (default `true` for Talk widgets; `false` for Personal Apps). */
  allowEsmSh?: boolean;
  /**
   * Allowed relative module specifiers (raw relative specifiers or canonical
   * POSIX file paths) for multi-file Personal Apps.
   */
  allowRelativeSpecifiers?: Set<string>;
  /**
   * Optional POSIX path of the current module (e.g. `"frontend/App.tsx"`) used
   * to resolve `./` and `../` specifiers against `allowRelativeSpecifiers`.
   */
  currentFile?: string;
}

// Loose ESTree shapes: acorn's Node union covers standard syntax, but the
// audit inspects arbitrary node fields generically.
type AnyNode = any;

/**
 * Re-escapes every "<script" / "</script" (in any case, with optional
 * whitespace) so model text spliced inside a <script> element can never
 * close it or open a sibling script.
 */
export function escapeScriptClose(raw: string): string {
  return raw.replace(/<\s*\/?\s*script/gi, "<\\/script");
}

/** Identifier name of `x` in `x.a.b[...]` (the root of a member chain). */
function rootIdentifier(node: AnyNode | null | undefined): string | null {
  const root = chainRoot(node);
  return root && root.type === "Identifier" ? root.name : null;
}

/**
 * The VALUE root of a chain, looking through the expressions that hand their
 * right/only operand over verbatim: optional chains (`window?.navigator`),
 * sequences (`(0, window)`) and assignments — `({} = window)` EVALUATES TO
 * `window`, so `({} = window).open(...)` operates on the global exactly like
 * `window.open(...)`. Without this, the destructuring assignment hid the
 * receiver from every root scan.
 */
function chainRoot(node: AnyNode | null | undefined): AnyNode | null {
  let cur: AnyNode = node;
  for (;;) {
    if (cur && cur.type === "MemberExpression") {
      cur = cur.object;
      continue;
    }
    const next = unwrapValue(cur);
    if (!next || next === cur) return cur || null;
    cur = next;
  }
}

/** Unwrap the value-preserving wrappers around an expression (one layer). */
function unwrapValue(node: AnyNode | null | undefined): AnyNode | null {
  let cur = node;
  while (cur) {
    if (cur.type === "ChainExpression") cur = cur.expression;
    else if (cur.type === "SequenceExpression") cur = cur.expressions[cur.expressions.length - 1];
    else if (cur.type === "AssignmentExpression") cur = cur.right;
    else break;
  }
  return cur || null;
}

/**
 * The string a node evaluates to at compile time, or null when it cannot be
 * known for sure: string literals, static template literals and `+`
 * concatenations of those (`"con" + "structor"` IS `"constructor"`). The
 * audit treats such an expression exactly like the literal it produces, so
 * the string-concatenated and template-literal spellings of a capability
 * name cannot hide it.
 */
function staticStringValue(node: AnyNode | null | undefined): string | null {
  if (!node) return null;
  switch (node.type) {
    case "Literal":
      return typeof node.value === "string" ? node.value : null;
    case "TemplateLiteral": {
      if (node.expressions.length !== 0 || node.quasis.length !== 1) return null;
      const q = node.quasis[0].value;
      return q.cooked ?? q.raw ?? null;
    }
    case "BinaryExpression": {
      if (node.operator !== "+") return null;
      const left = staticStringValue(node.left);
      const right = staticStringValue(node.right);
      return left !== null && right !== null ? left + right : null;
    }
    case "ParenthesizedExpression":
    case "ChainExpression":
      return staticStringValue(node.expression);
    default:
      return null;
  }
}

/**
 * Property name of `a.b` / `a["b"]` / ``a[`b`]`` / `a["b" + "c"]` when
 * statically known. A COMPUTED identifier (`a[k]`) is a dynamic lookup,
 * never the property `k` — treating it as a name would flag plain local
 * variables (`window[open]`, `arr[fetch]()`) as global property access.
 */
function propName(node: AnyNode | null | undefined, computed = false): string | null {
  if (!node) return null;
  if (node.type === "Identifier") return computed ? null : node.name;
  return staticStringValue(node);
}

/** Static member chain names: `a.b.c` -> ["b", "c"] (dynamic computed -> null). */
function memberProps(node: AnyNode | null | undefined): string[] | null {
  const props = memberLinks(node, false);
  return props ?? null;
}

/**
 * Statically named links of a chain, skipping dynamic (`a[k]`) links. Used
 * only when a dynamic link makes the full chain unauditable: the known
 * prefix still tells whether a reflection object is behind it.
 */
function staticChainNames(node: AnyNode | null | undefined): string[] {
  return memberLinks(node, true) ?? [];
}

/**
 * Links of a member chain, walking through the value-preserving wrappers
 * around its receiver (`({} = window).open`, `(0, window).open`). `skip`
 * drops dynamic computed links; without it a dynamic link means the chain
 * has no static name and the whole scan fails (`null`).
 */
function memberLinks(node: AnyNode | null | undefined, skip: boolean): string[] | null {
  const seq = memberLinkSequence(node);
  if (!seq) return null;
  if (skip) return seq.links.filter((link): link is string => link !== null);
  return seq.links.some((link) => link === null) ? null : (seq.links as string[]);
}

/**
 * The links of a member chain in source order, with `null` for a dynamic
 * computed link (`a[k]`), plus the identifier it is rooted at and whether
 * each link was a NUMERIC literal index (`a[0]`). The audit needs the
 * POSITION and the kind of a dynamic link, not just the static prefix: an
 * index into `document.body.children` is a DOM collection read, while
 * `document.body[k]` can name any property of the body element.
 */
function memberLinkSequence(
  node: AnyNode | null | undefined,
): { root: string; links: Array<string | null>; numeric: boolean[] } | null {
  const links: Array<string | null> = [];
  const numeric: boolean[] = [];
  let cur: AnyNode = node;
  for (;;) {
    if (cur && cur.type === "MemberExpression") {
      links.unshift(propName(cur.property, cur.computed));
      numeric.unshift(
        !!cur.computed && cur.property?.type === "Literal" && typeof cur.property.value === "number",
      );
      cur = cur.object;
      continue;
    }
    const next = unwrapValue(cur);
    if (!next || next === cur) break;
    cur = next;
  }
  return cur && cur.type === "Identifier" ? { root: cur.name, links, numeric } : null;
}

/** Globals a model may READ but never write (see the widget contract). */
const GLOBAL_ROOTS = new Set([
  "window", "document", "globalThis", "self", "top", "parent", "frames",
  "location", "navigator", "history", "Object",
  "React", "ReactDOM", "ReactDOMClient",
]);
/** Window-family globals: `window.self.top` only spells the same window. */
const WINDOW_ROOTS = new Set(["window", "globalThis", "self", "top", "parent", "frames"]);
/**
 * Global OBJECTS whose bare read binds the object itself — an alias the
 * audit cannot follow (`const w = window; w.fetch(...)`). Only the object
 * side of a member expression (`window.innerWidth`, `navigator.userAgent`,
 * `Object.keys(x)`) keeps the capability auditable; a destructuring source
 * (`const { width } = window`) is audited by the pattern visitor instead
 * (see isPatternSourcePosition). The same objects reached through a window
 * prefix (`const d = window.document`) are aliases too (isGlobalObjectAlias).
 */
const BARE_GLOBAL_ROOTS = new Set([
  "window", "globalThis", "self", "top", "parent", "frames",
  "document", "location", "history", "navigator", "Object",
  "React", "ReactDOM", "ReactDOMClient",
]);

/** An unshadowed global-object root: GLOBAL_ROOTS or the `Reflect` namespace. */
function isUnboundGlobalRoot(name: string | null | undefined, ancestors?: AnyNode[]): boolean {
  return !!name && (GLOBAL_ROOTS.has(name) || name === "Reflect") && !isLocallyBound(name, ancestors);
}

/**
 * First real property after any WINDOW_ROOTS prefix: `window.self.top.document`
 * -> `{ first: "document", ... }`. The prefix only spells the same window, so
 * capability checks apply to the first non-window link.
 */
function globalHead(root: string, props: string[]): { first: string | null; rest: string[] } {
  let i = 0;
  if (WINDOW_ROOTS.has(root)) {
    while (i < props.length && WINDOW_ROOTS.has(props[i])) i++;
  }
  return { first: i < props.length ? props[i] : null, rest: props.slice(i + 1) };
}

const NAVIGATION_CALLS = new Set(["assign", "replace", "reload"]);
const APP_FORBIDDEN_LOCATION_PROPS = new Set(["search", "href", "toString", "valueOf"]);
const APP_FORBIDDEN_DOCUMENT_PROPS = new Set(["URL", "documentURI", "baseURI"]);
const APP_FORBIDDEN_PATTERN_KEYS = new Set([
  ...APP_FORBIDDEN_LOCATION_PROPS,
  ...APP_FORBIDDEN_DOCUMENT_PROPS,
]);

function isForbiddenLocationProp(prop: string | undefined, options?: ModelModuleOptions): boolean {
  if (!prop) return false;
  return NAVIGATION_CALLS.has(prop) || (!!options?.allowAppKit && APP_FORBIDDEN_LOCATION_PROPS.has(prop));
}

function isForbiddenDocumentProp(prop: string | undefined, options?: ModelModuleOptions): boolean {
  if (!prop) return false;
  return FORBIDDEN_DOCUMENT_PROPS.has(prop) || (!!options?.allowAppKit && APP_FORBIDDEN_DOCUMENT_PROPS.has(prop));
}
const HISTORY_CALLS = new Set(["pushState", "replaceState", "go", "back", "forward"]);
const DOCUMENT_CALLS = new Set(["write", "writeln"]);
/** Bare-identifier call targets that are always forbidden. */
const FORBIDDEN_IDENT_CALLS = new Set([
  "eval", "Function", "importScripts", "fetch",
  "XMLHttpRequest", "WebSocket", "EventSource",
  "Worker", "SharedWorker", "BroadcastChannel",
  // `window.open` with no window prefix; a locally bound `open` prop stays
  // ordinary component code (see isLocallyBound).
  "open",
]);
/**
 * Bare reads that are always forbidden: reflection (`Reflect`) and every
 * forbidden call target plucked as a VALUE (`const f = fetch; f(...)`,
 * `const E = eval`) — the binding would launder the capability past the
 * call audit. Locally declared bindings of the same name are not globals
 * (see isLocallyBound).
 */
const FORBIDDEN_IDENTIFIERS = new Set(["Reflect", ...FORBIDDEN_IDENT_CALLS]);
/** Member call tails that are forbidden on any receiver. */
const FORBIDDEN_ANY_RECEIVER_CALLS = new Set([
  "insertAdjacentHTML",
  // Network, dynamic-eval & beacon primitives: calls like `x.fetch(...)` /
  // `x.eval(...)` are blocked on ANY receiver so aliased/walk-back windows can
  // never invoke them, while non-call property READS (`move.eval.toFixed(2)`,
  // `a.eval - b.eval`, `metrics.fetch`) stay allowed on plain data objects.
  "fetch", "eval",
  "XMLHttpRequest", "WebSocket", "EventSource",
  "Function", "sendBeacon",
]);
/**
 * Prototype-chain escape hatches: `f.constructor("code")()` rebuilds
 * `Function` from any function, and `.constructor`/`.__proto__` member
 * ACCESS is the raw material for the same escape — both are forbidden on
 * any receiver (reads included). Widgets never need them.
 *
 * `ownerDocument` / `defaultView` walk any node (or `document.body`) back to
 * the real document/window, `insertAdjacentHTML` / `sendBeacon` / `fetch` /
 * `eval` are network/sink/code-execution capabilities even when PLUCKED as
 * values (`const f = w.fetch; f(...)`, `w.eval.call(...)`), and constructors
 * / namespaces like `XMLHttpRequest` / `WebSocket` / `Function` / `Reflect`
 * are forbidden on any receiver. Only a strictly non-callable, non-computed
 * `.eval` read in a primitive consumer position (e.g. `move.eval.toFixed(2)`,
 * `a.eval - b.eval`) is exempted on non-global, non-DOM, non-tainted receivers
 * (see `isSafePrimitiveEvalRead`).
 */
const FORBIDDEN_MEMBER_PROPS = new Set([
  "constructor", "__proto__", "prototype",
  "ownerDocument", "defaultView",
  "insertAdjacentHTML", "sendBeacon",
  "fetch", "eval",
  "XMLHttpRequest", "WebSocket", "EventSource",
  "Worker", "SharedWorker", "BroadcastChannel",
  "Function", "Reflect",
]);
/**
 * Reflection primitives that rebuild the same escapes. They are forbidden
 * when the chain resolves to `Object` (root `Object` or `window.Object`):
 * `const g = Object.getOwnPropertyDescriptor` hands over the capability
 * with no call site left for the audit to inspect.
 */
const FORBIDDEN_REFLECTION_CALLS = new Set([
  "getPrototypeOf", "setPrototypeOf", "defineProperty", "defineProperties",
  "getOwnPropertyDescriptor", "getOwnPropertyDescriptors",
  "__defineGetter__", "__defineSetter__", "__lookupGetter__", "__lookupSetter__",
]);
/**
 * Navigator capabilities: plucked off the object they bypass every call
 * audit (`const { sendBeacon } = navigator`).
 */
const NAVIGATOR_CAPABILITIES = new Set([
  "sendBeacon", "serviceWorker", "clipboard", "credentials", "storage", "locks",
  "usb", "serial", "hid", "bluetooth", "geolocation", "mediaDevices",
  "permissions", "wakeLock", "share", "vibrate",
]);
/**
 * Capability properties of a window-family root, checked on the FIRST real
 * property only (`window.fetch`, `window.open`, ...). `window.__gu.state.open`
 * names none of them at that position, so the widget host surface survives.
 * `Object`, `location`, `history` and `navigator` are audited by their own
 * prefix rules (see isForbiddenGlobalMember), and `location` is intentionally
 * absent: `window.location.search` is a safe read.
 */
const FORBIDDEN_WINDOW_PROPS = new Set([
  ...FORBIDDEN_IDENTIFIERS,
  ...FORBIDDEN_ANY_RECEIVER_CALLS,
  ...FORBIDDEN_REFLECTION_CALLS,
  // History writes whose VALUE read hands over the capability. `go`/`back`/
  // `forward` are left to the call check: they are ordinary property names
  // on widget state (`window.__gu.state.back`).
  "pushState", "replaceState",
  "defaultView", "write", "writeln",
]);
/**
 * Capability properties of `document`: DOM-writing sinks, the cookie jar,
 * and the chains that reach the window back (`defaultView`, `location`).
 * `document.title`, `document.body` and `document.documentElement` stay.
 */
const FORBIDDEN_DOCUMENT_PROPS = new Set([
  ...DOCUMENT_CALLS, "open", "close", "cookie", "domain", "location", "defaultView",
]);
/**
 * Navigator capabilities that may not be READ off the object: plucking one
 * hands over the API with no call site to audit. `userAgent` (a plain
 * string) and `vibrate` (benign, gesture-gated) stay readable.
 */
const FORBIDDEN_NAVIGATOR_MEMBER_PROPS = new Set(
  [...NAVIGATOR_CAPABILITIES].filter((prop) => prop !== "vibrate" && prop !== "share"),
);
/** Attribute names that turn an element into a code/URL sink. */
const URL_ATTRS = new Set(["href", "src", "action", "formaction", "formAction", "xlink:href", "data", "poster"]);
/**
 * Destructuring keys that are always stripped: prototype escapes and the
 * DOM/HTML sinks are never legitimate props. Every other capability name is
 * only stripped when the pattern reads a protected source (see
 * PROTECTED_PATTERN_KEYS) — `{ open, location, fetch, write } = props` is
 * ordinary component code, so the network/reflection names added to
 * FORBIDDEN_MEMBER_PROPS for aliased receivers stay OUT of this set.
 */
const ALWAYS_FORBIDDEN_PATTERN_KEYS = new Set([
  "constructor", "__proto__", "prototype",
  "ownerDocument", "defaultView",
  "insertAdjacentHTML", "sendBeacon",
]);
/**
 * Capability names that must never be destructured from a global object,
 * `Object` or `Reflect`: the binding hands over the capability without any
 * member chain left to inspect. Safe names (`pathname`, `userAgent`,
 * `innerWidth`, `length`) are absent, so `const { userAgent } = navigator`
 * keeps working.
 */
const PROTECTED_PATTERN_KEYS = new Set([
  ...GLOBAL_ROOTS,
  ...FORBIDDEN_IDENTIFIERS,
  ...FORBIDDEN_ANY_RECEIVER_CALLS,
  ...FORBIDDEN_REFLECTION_CALLS,
  ...NAVIGATOR_CAPABILITIES,
  ...NAVIGATION_CALLS,
  ...HISTORY_CALLS,
  ...DOCUMENT_CALLS,
  "defaultView",
  "Worker", "SharedWorker", "BroadcastChannel",
  // `href` is deliberately absent: `location.href = ...` is already a
  // protected global WRITE (isForbiddenMemberWrite), while `const { href,
  // pathname, search } = location` is an ordinary read of plain strings.
  "open", "close", "stop", "print", "navigate",
  "localStorage", "sessionStorage",
  "indexedDB", "caches", "cookieStore", "cookie", "domain",
  "innerHTML", "outerHTML", "insertAdjacentHTML", "srcdoc",
  "write", "writeln", "setAttribute", "sendBeacon", "assign", "Object",
  "Math", "Number", "String", "parseFloat", "parseInt",
]);

/**
 * Sources whose destructured properties are capability names: a global
 * object (`window`, `navigator`, `history`, `location`, `document`, ...),
 * `Reflect`, or a member chain rooted at one of them (`window.navigator`,
 * `document.defaultView`). Only then are PROTECTED_PATTERN_KEYS stripped;
 * `const { open } = props` stays ordinary component code.
 */
const PROTECTED_PATTERN_ROOTS = new Set([...GLOBAL_ROOTS, "Reflect"]);

/** Specifiers the widget import map can resolve (see buildJsxImportMap). */
const RESOLVABLE_SPECIFIERS = new Set([
  "react",
  "react/jsx-runtime",
  "react/jsx-dev-runtime",
  "react-dom",
  "react-dom/client",
  "indirect/kit",
  "d3",
  "gsap",
  "chart",
  "chart.js",
  "chart.js/auto",
  "three",
  "three/addons/controls/OrbitControls.js",
  "three/addons/controls/OrbitControls",
  "three/examples/jsm/controls/OrbitControls.js",
  "three/examples/jsm/controls/OrbitControls",
  "three/addons/environments/RoomEnvironment.js",
  "three/addons/environments/RoomEnvironment",
  "three/examples/jsm/environments/RoomEnvironment.js",
  "three/examples/jsm/environments/RoomEnvironment",
  "three/addons/geometries/RoundedBoxGeometry.js",
  "three/addons/geometries/RoundedBoxGeometry",
  "three/examples/jsm/geometries/RoundedBoxGeometry.js",
  "three/examples/jsm/geometries/RoundedBoxGeometry",
  "leaflet",
  "cannon-es",
  "cannon",
  "matter-js",
  "matter",
  "mnemonist",
  "obliterator",
  "pandemonium",
  "graphology",
  "graphology-library",
  "talisman",
]);

/** Vendored library specifiers allowed ONLY in Personal Apps (never Talk widgets). */
const APP_ONLY_RESOLVABLE_SPECIFIERS = new Set([
  "@xterm/xterm",
  "xterm",
  "@xterm/addon-fit",
  "@xterm/addon-serialize",
  "@xterm/addon-unicode11",
]);

/** Specifiers mapped to the embedded widget react-shim.js module (see widget-doc.ts). */
const REACT_SHIM_SPECIFIERS = new Set([
  "react",
  "react/jsx-runtime",
  "react/jsx-dev-runtime",
  "react-dom",
  "react-dom/client",
]);

/** Exact named exports provided by buildReactShimModule() in widget-doc.ts. */
export const REACT_SHIM_EXPORTS = new Set([
  "Children",
  "Component",
  "PureComponent",
  "Fragment",
  "Suspense",
  "StrictMode",
  "createElement",
  "cloneElement",
  "createContext",
  "createRef",
  "isValidElement",
  "forwardRef",
  "memo",
  "useState",
  "useReducer",
  "useEffect",
  "useLayoutEffect",
  "useInsertionEffect",
  "useMemo",
  "useCallback",
  "useRef",
  "useContext",
  "useId",
  "useDebugValue",
  "useImperativeHandle",
  "useTransition",
  "useDeferredValue",
  "useSyncExternalStore",
  "startTransition",
  "jsx",
  "jsxs",
  "jsxDEV",
  "createRoot",
  "hydrateRoot",
  "render",
  "unmountComponentAtNode",
  "createPortal",
  "flushSync",
]);

const RELATIVE_MODULE_EXTS = ["", ".tsx", ".ts", ".jsx", ".js", ".json", ".css", "/index.tsx", "/index.ts", "/index.jsx", "/index.js"];

/** Resolve a POSIX relative specifier against an optional current file without allowing root escape. */
function resolveRelativePosix(spec: string, currentFile?: string): string | null {
  if (!spec.startsWith("./") && !spec.startsWith("../")) return null;
  if (spec.includes("\\") || spec.includes("\0")) return null;
  const baseParts = currentFile
    ? currentFile.replace(/\\/g, "/").split("/").filter(Boolean).slice(0, -1)
    : [];
  const rawParts = spec.split("/");
  const stack = [...baseParts];
  for (const part of rawParts) {
    if (!part || part === ".") continue;
    if (part === "..") {
      if (stack.length === 0) return null;
      stack.pop();
    } else {
      stack.push(part);
    }
  }
  return stack.length > 0 ? stack.join("/") : null;
}

function isAllowedRelativeSpecifier(spec: string, options?: ModelModuleOptions): boolean {
  const allowed = options?.allowRelativeSpecifiers;
  if (!allowed || allowed.size === 0) return false;
  if (!spec.startsWith("./") && !spec.startsWith("../")) return false;
  if (allowed.has(spec)) return true;
  const resolved = resolveRelativePosix(spec, options?.currentFile);
  if (!resolved) return false;
  for (const ext of RELATIVE_MODULE_EXTS) {
    const candidate = resolved + ext;
    if (allowed.has(candidate) || allowed.has("./" + candidate)) return true;
  }
  return false;
}

/** URL literals allowed for module specifiers: the one vetted lib CDN (+ opt-in app-mode specifiers). */
function allowedSpecifier(spec: string, options?: ModelModuleOptions): boolean {
  if (RESOLVABLE_SPECIFIERS.has(spec)) return true;
  if (options?.allowEsmSh !== false && /^https:\/\/esm\.sh\//.test(spec)) return true;
  if (options?.allowAppKit && (spec === APP_KIT_MODULE_SPECIFIER || APP_ONLY_RESOLVABLE_SPECIFIERS.has(spec))) {
    return true;
  }
  if (options?.allowRelativeSpecifiers && isAllowedRelativeSpecifier(spec, options)) return true;
  return false;
}

function isJavascriptUrl(v: AnyNode | null | undefined): boolean {
  const value = staticStringValue(v);
  return value !== null && /^\s*javascript:/i.test(value);
}

const SAFE_EVAL_BINARY_OPS = new Set([
  "+", "-", "*", "/", "%", "**",
  "<", "<=", ">", ">=",
  "==", "!=", "===", "!==",
  "&", "|", "^", "<<", ">>", ">>>",
]);
const SAFE_EVAL_UNARY_OPS = new Set(["+", "-", "!", "typeof", "~"]);
const SAFE_EVAL_FORMAT_METHODS = new Set([
  "toFixed",
  "toPrecision",
  "toExponential",
  "toLocaleString",
  "toString",
]);

/** True when `memNode` (or an enclosing member/destructuring chain) is a write/delete target. */
function isMemberChainWriteTarget(memNode: AnyNode, ancestors: AnyNode[]): boolean {
  let idx = ancestors.lastIndexOf(memNode);
  if (idx < 0) return true;
  while (idx > 0) {
    const cur = ancestors[idx];
    const parent = ancestors[idx - 1];
    if (
      (parent.type === "MemberExpression" && parent.object === cur) ||
      (parent.type === "ChainExpression" && parent.expression === cur) ||
      (parent.type === "AssignmentPattern" && parent.left === cur) ||
      parent.type === "ArrayPattern" ||
      parent.type === "ObjectPattern" ||
      (parent.type === "Property" && parent.value === cur && idx >= 2 && ancestors[idx - 2]?.type === "ObjectPattern") ||
      (parent.type === "RestElement" && parent.argument === cur)
    ) {
      idx--;
      continue;
    }
    if (parent.type === "AssignmentExpression" && parent.left === cur) return true;
    if (parent.type === "UpdateExpression" && parent.argument === cur) return true;
    if (parent.type === "UnaryExpression" && parent.operator === "delete" && parent.argument === cur) return true;
    if ((parent.type === "ForInStatement" || parent.type === "ForOfStatement") && parent.left === cur) return true;
    break;
  }
  return false;
}

/** True when `name` resolves to a default import from one of the React shim modules. */
function isReactShimDefaultImport(name: string | null | undefined, ancestors?: AnyNode[]): boolean {
  if (!name || !ancestors || ancestors.length === 0) return false;
  const program = ancestors[0];
  if (!program || program.type !== "Program") return false;
  if (bindingScopeFor(name, ancestors) !== program) return false;
  for (const stmt of program.body || []) {
    if (stmt.type !== "ImportDeclaration") continue;
    if (!REACT_SHIM_SPECIFIERS.has(String(stmt.source?.value ?? ""))) continue;
    for (const spec of stmt.specifiers || []) {
      if (
        (spec.type === "ImportDefaultSpecifier" ||
          (spec.type === "ImportSpecifier" && moduleExportName(spec.imported) === "default")) &&
        spec.local?.name === name
      ) {
        return true;
      }
    }
  }
  return false;
}

/**
 * True when an expression reading `.eval` is consumed ONLY in a strictly
 * non-callable primitive context (un-hijackable JS syntax/operators: arithmetic,
 * comparison, unary ops, untagged template interpolation, safe formatting
 * methods `.toFixed`/`.toPrecision`/`.toExponential`/`.toLocaleString`/
 * `.toString`, boolean tests, conditional/logical branches whose own parent is
 * safe, or a single non-reassigned non-exported `const` binding whose every
 * reference is safe). Global functions (`Math.*`, `Number.*`, `parseInt`,
 * `React.createElement`) are intentionally excluded so mutable globals or
 * element objects (`el.props.children`) can never receive or invoke `w.eval`.
 */
function isSafePrimitiveEvalConsumer(exprNode: AnyNode, ancestors: AnyNode[], depth = 0): boolean {
  if (depth > 8) return false;
  const enc = enclosingOf(exprNode, ancestors);
  if (!enc) return false;
  const { holder, top, parent } = enc;
  const holderIdx = ancestors.lastIndexOf(holder);
  if (holderIdx < 0) return false;
  const holderAncestors = ancestors.slice(0, holderIdx + 1);

  if (
    holder.type === "BinaryExpression" &&
    SAFE_EVAL_BINARY_OPS.has(holder.operator) &&
    (holder.left === top || holder.right === top)
  ) {
    return true;
  }

  if (
    holder.type === "UnaryExpression" &&
    SAFE_EVAL_UNARY_OPS.has(holder.operator) &&
    holder.argument === top
  ) {
    return true;
  }

  if (
    holder.type === "TemplateLiteral" &&
    parent?.type !== "TaggedTemplateExpression" &&
    (holder.expressions || []).includes(top)
  ) {
    return true;
  }

  if (
    (holder.type === "IfStatement" ||
      holder.type === "WhileStatement" ||
      holder.type === "DoWhileStatement" ||
      holder.type === "ForStatement" ||
      holder.type === "ConditionalExpression") &&
    holder.test === top
  ) {
    return true;
  }

  if (holder.type === "LogicalExpression" && holder.operator === "&&" && holder.left === top) {
    return true;
  }

  if (
    (holder.type === "ConditionalExpression" && (holder.consequent === top || holder.alternate === top)) ||
    (holder.type === "LogicalExpression" && (holder.left === top || holder.right === top))
  ) {
    return isSafePrimitiveEvalConsumer(holder, holderAncestors, depth + 1);
  }

  if (holder.type === "MemberExpression" && holder.object === top && !holder.computed) {
    const method = propName(holder.property, false);
    if (method && SAFE_EVAL_FORMAT_METHODS.has(method)) {
      const callEnc = enclosingOf(holder, holderAncestors);
      if (callEnc && callEnc.holder.type === "CallExpression" && callEnc.holder.callee === callEnc.top) {
        return true;
      }
    }
    return false;
  }

  if (
    holder.type === "VariableDeclarator" &&
    holder.init === top &&
    holder.id?.type === "Identifier" &&
    parent?.type === "VariableDeclaration" &&
    parent.kind === "const"
  ) {
    const declIdx = holderIdx - 1;
    const declParent = declIdx > 0 ? ancestors[declIdx - 1] : null;
    if (declParent?.type === "ExportNamedDeclaration") return false;

    const bindingName: string = holder.id.name;
    const scope = bindingScopeOf(holderAncestors, false);
    if (!scope) return false;
    const scopeIdx = holderAncestors.lastIndexOf(scope);
    if (scopeIdx < 0) return false;
    const enclosingNode = scopeIdx > 0 ? holderAncestors[scopeIdx - 1] : null;
    const varScope: AnyNode | null = VAR_SCOPE_TYPES.has(scope.type)
      ? scope
      : scope.type === "BlockStatement" &&
          enclosingNode &&
          VAR_SCOPE_TYPES.has(enclosingNode.type) &&
          enclosingNode.body === scope
        ? enclosingNode
        : null;
    if (varScope && Array.isArray(varScope.params)) {
      const paramNames = new Set<string>();
      for (const p of varScope.params) addBindingNames(p, paramNames);
      if (paramNames.has(bindingName)) return false;
    }
    const walkRoot = varScope ?? scope;
    const walkOuter =
      varScope && varScope !== scope ? holderAncestors.slice(0, scopeIdx - 1) : holderAncestors.slice(0, scopeIdx);
    const matchesTargetScope = (s: AnyNode | null): boolean =>
      s !== null && (s === scope || (varScope !== null && s === varScope));

    let safe = true;
    try {
      walk.ancestor(walkRoot, {
        VariableDeclarator(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || n === holder) return;
          const full = [...walkOuter, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(n.id, bound);
          if (!bound.has(bindingName)) return;
          const dScope = bindingScopeOf(full, isInVarDeclaration(full));
          if (matchesTargetScope(dScope)) safe = false;
        },
        FunctionDeclaration(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || n.id?.name !== bindingName) return;
          const pScope = innerAnc.length >= 2 ? innerAnc[innerAnc.length - 2] : null;
          if (
            pScope === scope ||
            (pScope?.type === "ExportNamedDeclaration" && innerAnc[innerAnc.length - 3] === scope)
          ) {
            safe = false;
          }
        },
        ClassDeclaration(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || n.id?.name !== bindingName) return;
          const pScope = innerAnc.length >= 2 ? innerAnc[innerAnc.length - 2] : null;
          if (
            pScope === scope ||
            (pScope?.type === "ExportNamedDeclaration" && innerAnc[innerAnc.length - 3] === scope)
          ) {
            safe = false;
          }
        },
        ExportNamedDeclaration(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || n.source || !Array.isArray(n.specifiers)) return;
          const full = [...walkOuter, ...innerAnc];
          for (const spec of n.specifiers) {
            if (spec.local?.name === bindingName && matchesTargetScope(bindingScopeFor(bindingName, full))) {
              safe = false;
            }
          }
        },
        AssignmentExpression(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe) return;
          const full = [...walkOuter, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(n.left, bound);
          if (bound.has(bindingName) && matchesTargetScope(bindingScopeFor(bindingName, full))) safe = false;
        },
        UpdateExpression(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe) return;
          if (n.argument?.type === "Identifier" && n.argument.name === bindingName) {
            const full = [...walkOuter, ...innerAnc];
            if (matchesTargetScope(bindingScopeFor(bindingName, full))) safe = false;
          }
        },
        ForInStatement(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || !n.left || n.left.type === "VariableDeclaration") return;
          const full = [...walkOuter, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(n.left, bound);
          if (bound.has(bindingName) && matchesTargetScope(bindingScopeFor(bindingName, full))) safe = false;
        },
        ForOfStatement(n: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || !n.left || n.left.type === "VariableDeclaration") return;
          const full = [...walkOuter, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(n.left, bound);
          if (bound.has(bindingName) && matchesTargetScope(bindingScopeFor(bindingName, full))) safe = false;
        },
        Identifier(id: AnyNode, innerAnc: AnyNode[]) {
          if (!safe || id.name !== bindingName) return;
          const full = [...walkOuter, ...innerAnc];
          if (!isIdentifierReference(id, full)) return;
          if (!matchesTargetScope(bindingScopeFor(bindingName, full))) return;
          if (!isSafePrimitiveEvalConsumer(id, full, depth + 1)) safe = false;
        },
      });
    } catch {
      return false;
    }
    return safe;
  }

  return false;
}

/** True when `node` is a strictly non-callable, non-computed `.eval` read on a safe non-global/non-DOM receiver. */
function isSafePrimitiveEvalRead(
  node: AnyNode,
  ancestors: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
): boolean {
  if (!node || node.type !== "MemberExpression" || node.computed) return false;
  if (propName(node.property, false) !== "eval") return false;
  const root = rootIdentifier(node);
  if (isUnboundGlobalRoot(root, ancestors) || isReactShimDefaultImport(root, ancestors)) return false;
  if (isUnboundDocumentRef(node.object, ancestors) || isDomNodeExpr(node.object, ancestors, domBindings)) return false;
  if (isMemberChainWriteTarget(node, ancestors)) return false;
  return isSafePrimitiveEvalConsumer(node, ancestors, 0);
}

/** True when any static link of a member chain names a forbidden capability or prototype escape. */
function hasForbiddenMemberProp(
  node: AnyNode | null | undefined,
  ancestors?: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
  allowSafeEval = false,
): boolean {
  let cur: AnyNode = node;
  const extraAnc: AnyNode[] = [];
  while (cur && cur.type === "MemberExpression") {
    const p = propName(cur.property, cur.computed);
    if (p && FORBIDDEN_MEMBER_PROPS.has(p)) {
      if (
        allowSafeEval &&
        p === "eval" &&
        !cur.computed &&
        ancestors &&
        isSafePrimitiveEvalRead(cur, extraAnc.length ? [...ancestors, ...extraAnc] : ancestors, domBindings)
      ) {
        // Safe non-callable primitive `.eval` read (e.g. `move.eval.toFixed(2)`).
      } else {
        return true;
      }
    }
    cur = cur.object;
    while (cur && cur.type === "ChainExpression") {
      extraAnc.push(cur);
      cur = cur.expression;
    }
    if (cur) extraAnc.push(cur);
  }
  return false;
}

/** True when a member-expression WRITE reaches a protected sink/global. */
function isForbiddenMemberWrite(node: AnyNode, right?: AnyNode, ancestors?: AnyNode[]): boolean {
  const last = propName(node.property, node.computed);
  if (last === "innerHTML" || last === "outerHTML") return true;
  if (last === "location") return true; // navigation sink: frame.location = ...
  if (last === "React" || last === "ReactDOM" || last === "ReactDOMClient") return true;
  if (last && URL_ATTRS.has(last) && isJavascriptUrl(right)) return true; // a.href = "javascript:..."
  // Any write through an UNSHADOWED global root (or imported React default
  // binding) is pollution: window.React = 1, React.useCallback = ...,
  // document.title = ..., globalThis.x = ... Reads are untouched, and a local
  // binding of the same name (`function f(window)`) is not a global.
  const root = rootIdentifier(node);
  if (isUnboundGlobalRoot(root, ancestors) || isReactShimDefaultImport(root, ancestors)) return true;
  return hasForbiddenMemberProp(node);
}

/** Parent of the current node in an acorn-walk ancestor chain. */
function parentOf(ancestors: AnyNode[] | undefined): AnyNode | null {
  return ancestors && ancestors.length >= 2 ? ancestors[ancestors.length - 2] : null;
}

/**
 * The node that CONTAINS `node` after stepping out of the optional-chain
 * wrapper around it: `window?.navigator` is one expression to its parent, so
 * an `ObjectPattern` source and a member-object check must see the same
 * holder as for `window.navigator`. `top` is that wrapper root (the node
 * itself when there is no chain), comparable with `init`/`right`.
 */
function enclosingOf(
  node: AnyNode,
  ancestors: AnyNode[] | undefined,
): { holder: AnyNode; top: AnyNode; parent: AnyNode | null } | null {
  if (!ancestors) return null;
  let i = ancestors.lastIndexOf(node) - 1;
  if (i < 0) return null;
  while (i >= 0 && ancestors[i].type === "ChainExpression" && ancestors[i].expression === ancestors[i + 1]) i--;
  if (i < 0) return null;
  return { holder: ancestors[i], top: ancestors[i + 1], parent: i > 0 ? ancestors[i - 1] : null };
}

/** True when `node` is the object side of `node.prop` (an auditable read). */
function isMemberObject(node: AnyNode, ancestors: AnyNode[] | undefined): boolean {
  const enc = enclosingOf(node, ancestors);
  return !!enc && enc.holder.type === "MemberExpression" && enc.holder.object === enc.top;
}

/**
 * True when the expression is the OPERAND of `typeof`: the operator yields a
 * type string, never the value, so `typeof window !== "undefined"` cannot
 * hand the global object over.
 */
function isTypeofOperand(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  return (
    !!enc &&
    enc.holder.type === "UnaryExpression" &&
    enc.holder.operator === "typeof" &&
    enc.holder.argument === enc.top
  );
}

/**
 * True when the expression is the RHS of a static-string `in` feature check
 * (`"ontouchstart" in window`, `"AudioContext" in window`). The `in` operator
 * returns only a boolean and never yields the global object or invokes getters.
 */
function isInOperatorProbe(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  return (
    !!enc &&
    enc.holder.type === "BinaryExpression" &&
    enc.holder.operator === "in" &&
    enc.holder.right === enc.top &&
    staticStringValue(enc.holder.left) !== null
  );
}

/**
 * True when the expression is the RHS of `instanceof` (`x instanceof Object`).
 * `instanceof` yields only a boolean and never hands over the constructor.
 */
function isInstanceofRhs(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  return (
    !!enc &&
    enc.holder.type === "BinaryExpression" &&
    enc.holder.operator === "instanceof" &&
    enc.holder.right === enc.top
  );
}

const EQUALITY_OPS = new Set(["===", "!==", "==", "!="]);
const READONLY_EQUALITY_GLOBALS = new Set(["window", "document"]);

/**
 * True when the expression is an operand of an equality comparison
 * (`e.target === document`, `target === window`). Equality yields only a
 * boolean and never aliases or mutates the global object.
 */
function isEqualityOperand(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  return (
    !!enc &&
    enc.holder.type === "BinaryExpression" &&
    EQUALITY_OPS.has(enc.holder.operator) &&
    (enc.holder.left === enc.top || enc.holder.right === enc.top)
  );
}

/**
 * DOM node properties and methods whose return value is a live DOM node or
 * DOM collection (e.g. `document.body`, `document.createElement("div")`).
 * Opaque dynamic computed reads (`el[dynamicKey]`) on expressions or local
 * bindings derived from these can spell `ownerDocument`/`defaultView` and walk
 * back to `window`, so they are blocked just like direct global lookups.
 */
const DOM_NODE_PROPS = new Set([
  "body", "documentElement", "head", "activeElement", "scrollingElement",
  "fullscreenElement", "pointerLockElement", "currentScript", "rootElement",
  "firstChild", "lastChild", "firstElementChild", "lastElementChild",
  "parentNode", "parentElement", "nextSibling", "previousSibling",
  "nextElementSibling", "previousElementSibling", "offsetParent",
  "shadowRoot", "contentDocument", "contentWindow", "frameElement",
  "children", "childNodes", "forms", "images", "links", "scripts", "all",
]);

const DOM_NODE_METHODS = new Set([
  "createElement", "createElementNS", "createTextNode", "createDocumentFragment",
  "createComment", "createProcessingInstruction", "createAttribute", "createRange",
  "createTreeWalker", "createNodeIterator",
  "querySelector", "querySelectorAll",
  "getElementById", "getElementsByClassName", "getElementsByTagName",
  "getElementsByTagNameNS", "getElementsByName",
  "elementFromPoint", "elementsFromPoint",
  "importNode", "adoptNode", "cloneNode", "closest",
  "appendChild", "insertBefore", "replaceChild", "removeChild", "getRootNode",
]);

/** True when a MemberExpression has a non-numeric dynamic computed property (`obj[k]`). */
function isNonNumericDynamicProp(node: AnyNode | null | undefined): boolean {
  if (!node || node.type !== "MemberExpression" || !node.computed) return false;
  if (propName(node.property, node.computed) !== null) return false;
  if (node.property?.type === "Literal" && typeof node.property.value === "number") return false;
  return true;
}

/** True when `node` refers directly to unbound `document` or `window.document`. */
function isUnboundDocumentRef(node: AnyNode | null | undefined, ancestors?: AnyNode[]): boolean {
  const cur = unwrapValue(node);
  if (!cur) return false;
  if (cur.type === "Identifier") {
    return cur.name === "document" && !isLocallyBound("document", ancestors);
  }
  if (cur.type === "MemberExpression") {
    const root = rootIdentifier(cur);
    if (!root || !WINDOW_ROOTS.has(root) || isLocallyBound(root, ancestors)) return false;
    const props = memberProps(cur);
    if (!props || props.length === 0) return false;
    const { first, rest } = globalHead(root, props);
    return first === "document" && rest.length === 0;
  }
  return false;
}

/** True when `node` evaluates to a DOM node / collection derived from `document`/`window`. */
function isDomNodeExpr(
  node: AnyNode | null | undefined,
  ancestors: AnyNode[] | undefined,
  domBindings: Map<string, Set<AnyNode>> | undefined,
): boolean {
  const cur = unwrapValue(node);
  if (!cur) return false;
  if (cur.type === "ConditionalExpression") {
    return (
      isDomNodeExpr(cur.consequent, ancestors, domBindings) ||
      isDomNodeExpr(cur.alternate, ancestors, domBindings)
    );
  }
  if (cur.type === "LogicalExpression") {
    return (
      isDomNodeExpr(cur.left, ancestors, domBindings) ||
      isDomNodeExpr(cur.right, ancestors, domBindings)
    );
  }
  if (cur.type === "Identifier") {
    if (!domBindings) return false;
    const scopes = domBindings.get(cur.name);
    if (!scopes) return false;
    const scope = bindingScopeFor(cur.name, ancestors);
    return !!scope && scopes.has(scope);
  }
  if (cur.type === "MemberExpression") {
    if (isUnboundDocumentRef(cur.object, ancestors)) {
      const p = propName(cur.property, cur.computed);
      return !!p && DOM_NODE_PROPS.has(p);
    }
    const root = rootIdentifier(cur);
    if (root && WINDOW_ROOTS.has(root) && !isLocallyBound(root, ancestors)) {
      const props = memberProps(cur);
      if (props && props.length > 0) {
        const { first, rest } = globalHead(root, props);
        if (first === "frameElement" && rest.length === 0) return true;
        if (first === "document" && rest.length > 0 && DOM_NODE_PROPS.has(rest[0])) {
          return rest.every((r) => DOM_NODE_PROPS.has(r));
        }
      }
    }
    if (isDomNodeExpr(cur.object, ancestors, domBindings)) {
      if (cur.computed) {
        // Numeric index into a DOM collection (`els[0]`) or dynamic lookup on a DOM node.
        return (
          (cur.property?.type === "Literal" && typeof cur.property.value === "number") ||
          isNonNumericDynamicProp(cur)
        );
      }
      const p = propName(cur.property, cur.computed);
      return !!p && DOM_NODE_PROPS.has(p);
    }
    return false;
  }
  if (cur.type === "CallExpression") {
    const callee = unwrapValue(cur.callee);
    if (callee?.type === "MemberExpression") {
      const method = propName(callee.property, callee.computed);
      if (
        method &&
        DOM_NODE_METHODS.has(method) &&
        (isUnboundDocumentRef(callee.object, ancestors) || isDomNodeExpr(callee.object, ancestors, domBindings))
      ) {
        return true;
      }
    }
    return false;
  }
  return false;
}

/** Collect lexical `(scope, name)` bindings initialized/assigned from DOM node expressions. */
function collectDomBindings(ast: Node): Map<string, Set<AnyNode>> {
  const domBindings = new Map<string, Set<AnyNode>>();
  const addDom = (name: string, scope: AnyNode | null): boolean => {
    if (!scope) return false;
    let scopes = domBindings.get(name);
    if (!scopes) {
      scopes = new Set();
      domBindings.set(name, scopes);
    }
    if (scopes.has(scope)) return false;
    scopes.add(scope);
    return true;
  };
  for (let pass = 0; pass < 4; pass++) {
    let changed = false;
    walk.ancestor(ast, {
      VariableDeclarator(node: AnyNode, ancestors: AnyNode[]) {
        if (node.id?.type !== "Identifier" || !node.init) return;
        if (isDomNodeExpr(node.init, ancestors, domBindings)) {
          const scope = bindingScopeOf(ancestors, isInVarDeclaration(ancestors));
          if (addDom(node.id.name, scope)) changed = true;
        }
      },
      AssignmentExpression(node: AnyNode, ancestors: AnyNode[]) {
        if (node.left?.type !== "Identifier" || !node.right) return;
        if (isDomNodeExpr(node.right, ancestors, domBindings)) {
          const scope = bindingScopeFor(node.left.name, ancestors);
          if (addDom(node.left.name, scope)) changed = true;
        }
      },
    });
    if (!changed) break;
  }
  return domBindings;
}

/** True when `node` is an opaque non-numeric dynamic read on a DOM-derived expression. */
function isDynamicDomMember(
  node: AnyNode | null | undefined,
  ancestors?: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
): boolean {
  if (!node || node.type !== "MemberExpression") return false;
  if (!isNonNumericDynamicProp(node)) return false;
  return isDomNodeExpr(node.object, ancestors, domBindings);
}

/**
 * Verify across `program` that every alias in `bindings` (plus any
 * `window.<checkWindowProp>` chain) is never mutated (member assignment,
 * `delete`, update, loop target), never passed to `Object.assign` /
 * `Object.defineProperty` / any function, and never bare-aliased
 * (`const r = React` / `const r = R`).
 */
function isBindingUntamperedInProgram(
  program: AnyNode,
  bindings: Array<{ name: string; expectedScope: AnyNode | null }>,
  checkWindowProp?: string,
  allowDirectCall = false,
): boolean {
  if (!program || program.type !== "Program") return false;
  const byName = new Map<string, Set<AnyNode | null>>();
  for (const b of bindings) {
    let set = byName.get(b.name);
    if (!set) {
      set = new Set();
      byName.set(b.name, set);
    }
    set.add(b.expectedScope);
  }
  let untampered = true;
  try {
    walk.ancestor(program, {
      Identifier(id: AnyNode, ancestors: AnyNode[]) {
        if (!untampered) return;
        const scopes = byName.get(id.name);
        if (!scopes) return;
        const resolvedScope = bindingScopeFor(id.name, ancestors);
        if (!scopes.has(resolvedScope)) return;

        // Direct assignment/update/loop write to the identifier itself.
        const parent = parentOf(ancestors);
        if (
          parent &&
          ((parent.type === "AssignmentExpression" && parent.left === id) ||
            (parent.type === "UpdateExpression" && parent.argument === id) ||
            ((parent.type === "ForInStatement" || parent.type === "ForOfStatement") && parent.left === id))
        ) {
          untampered = false;
          return;
        }
        if (!isIdentifierReference(id, ancestors)) return;

        const enc = enclosingOf(id, ancestors);
        if (!enc) {
          untampered = false;
          return;
        }
        if (enc.holder.type === "MemberExpression" && enc.holder.object === enc.top) {
          if (isMemberChainWriteTarget(enc.holder, ancestors)) untampered = false;
          return;
        }
        if (
          allowDirectCall &&
          (enc.holder.type === "CallExpression" || enc.holder.type === "NewExpression") &&
          enc.holder.callee === enc.top
        ) {
          return;
        }
        if (
          isTypeofOperand(id, ancestors) ||
          isInOperatorProbe(id, ancestors) ||
          isInstanceofRhs(id, ancestors) ||
          isPatternSourcePosition(id, ancestors)
        ) {
          return;
        }
        // Bare alias (`const r = React`, `const r = R`) or argument (`Object.assign(React, ...)`, `fn(R)`).
        untampered = false;
      },
      MemberExpression(mem: AnyNode, ancestors: AnyNode[]) {
        if (!untampered || !checkWindowProp) return;
        if (propName(mem.property, mem.computed) !== checkWindowProp) return;
        // Any write targeting `*.React` (even through an aliased/walk-back window `w.React = ...`)
        // marks the global binding as tampered.
        if (isMemberChainWriteTarget(mem, ancestors)) {
          untampered = false;
          return;
        }
        const root = rootIdentifier(mem);
        if (!root || !WINDOW_ROOTS.has(root) || isLocallyBound(root, ancestors)) return;
        if (isMemberObject(mem, ancestors)) return;
        if (
          isTypeofOperand(mem, ancestors) ||
          isInOperatorProbe(mem, ancestors) ||
          isInstanceofRhs(mem, ancestors) ||
          isPatternSourcePosition(mem, ancestors)
        ) {
          return;
        }
        untampered = false;
      },
    });
  } catch {
    return false;
  }
  return untampered;
}

/**
 * Verify that `React` (global and any default import from `"react"` / shim)
 * is never mutated, passed to `Object.assign`/`Object.defineProperty`, or
 * bare-aliased anywhere in `program`.
 */
function isReactBindingUntampered(program: AnyNode): boolean {
  if (!program || program.type !== "Program") return false;
  const bindings: Array<{ name: string; expectedScope: AnyNode | null }> = [
    { name: "React", expectedScope: null },
  ];
  for (const stmt of program.body || []) {
    if (stmt.type !== "ImportDeclaration") continue;
    if (!REACT_SHIM_SPECIFIERS.has(String(stmt.source?.value ?? ""))) continue;
    for (const spec of stmt.specifiers || []) {
      if (
        (spec.type === "ImportDefaultSpecifier" ||
          (spec.type === "ImportSpecifier" && moduleExportName(spec.imported) === "default")) &&
        spec.local?.name
      ) {
        bindings.push({ name: spec.local.name, expectedScope: program });
      }
    }
  }
  return isBindingUntamperedInProgram(program, bindings, "React", false);
}

/**
 * True when `callee` is a genuine React member (`useCallback`, `createElement`):
 *   - directly named-imported from `"react"` (unshadowed in `scopeAncestors`),
 *   - accessed on an `ImportNamespaceSpecifier` (`import * as React from "react"`,
 *     immutable in ESM), OR
 *   - accessed on unshadowed global `React` or an `ImportDefaultSpecifier` from
 *     `"react"` whose binding is verified untampered across `program`.
 */
function isGenuineReactMember(
  callee: AnyNode | null | undefined,
  memberName: string,
  scopeAncestors: AnyNode[],
): boolean {
  if (!callee || scopeAncestors.length === 0) return false;
  const program = scopeAncestors[0];
  if (!program || program.type !== "Program") return false;
  const programBody: AnyNode[] = program.body || [];

  if (callee.type === "Identifier") {
    if (bindingScopeFor(callee.name, scopeAncestors) !== program) return false;
    for (const stmt of programBody) {
      if (stmt.type !== "ImportDeclaration" || String(stmt.source?.value ?? "") !== "react") continue;
      for (const spec of stmt.specifiers || []) {
        if (
          spec.type === "ImportSpecifier" &&
          moduleExportName(spec.imported) === memberName &&
          spec.local?.name === callee.name
        ) {
          return true;
        }
      }
    }
    return false;
  }

  if (
    callee.type === "MemberExpression" &&
    !callee.computed &&
    callee.object?.type === "Identifier" &&
    propName(callee.property, callee.computed) === memberName
  ) {
    const objName: string = callee.object.name;
    if (objName === "React" && !isLocallyBound("React", scopeAncestors)) {
      return isReactBindingUntampered(program);
    }
    if (bindingScopeFor(objName, scopeAncestors) !== program) return false;
    for (const stmt of programBody) {
      if (stmt.type !== "ImportDeclaration" || String(stmt.source?.value ?? "") !== "react") continue;
      for (const spec of stmt.specifiers || []) {
        if (spec.type === "ImportNamespaceSpecifier" && spec.local?.name === objName) {
          return true;
        }
        if (
          (spec.type === "ImportDefaultSpecifier" ||
            (spec.type === "ImportSpecifier" && moduleExportName(spec.imported) === "default")) &&
          spec.local?.name === objName
        ) {
          return isReactBindingUntampered(program);
        }
      }
    }
  }
  return false;
}

/**
 * True when `callee` is a genuine React `useCallback` reference.
 */
function isGenuineReactUseCallback(callee: AnyNode | null | undefined, scopeAncestors: AnyNode[]): boolean {
  return isGenuineReactMember(callee, "useCallback", scopeAncestors);
}

/**
 * Locate the local function AST node declared by `name` in the enclosing
 * scopes (`function fn(...) {}`, `const fn = (...) => ...`, or
 * `const fn = useCallback((...) => ..., [...])`). Returns null unless `name` is
 * a single, never-reassigned `const` or `FunctionDeclaration` binding.
 */
function findLocalFunctionNode(name: string, ancestors?: AnyNode[]): AnyNode | null {
  if (!ancestors) return null;
  const unwrapCallback = (init: AnyNode | null | undefined, scopeAncestors: AnyNode[]): AnyNode | null => {
    if (!init) return null;
    if (init.type === "FunctionExpression" || init.type === "ArrowFunctionExpression") return init;
    if (init.type === "CallExpression" && isGenuineReactUseCallback(init.callee, scopeAncestors)) {
      const arg0 = init.arguments?.[0];
      if (arg0 && (arg0.type === "FunctionExpression" || arg0.type === "ArrowFunctionExpression")) return arg0;
    }
    return null;
  };
  for (let i = ancestors.length - 1; i >= 0; i--) {
    const scope = ancestors[i];
    if (!SCOPE_TYPES.has(scope.type) || !scopeNames(scope).has(name)) continue;
    const enclosingNode = i > 0 ? ancestors[i - 1] : null;
    const varScope: AnyNode | null = VAR_SCOPE_TYPES.has(scope.type)
      ? scope
      : scope.type === "BlockStatement" &&
          enclosingNode &&
          VAR_SCOPE_TYPES.has(enclosingNode.type) &&
          enclosingNode.body === scope
        ? enclosingNode
        : null;
    if (varScope && Array.isArray(varScope.params)) {
      const paramNames = new Set<string>();
      for (const p of varScope.params) addBindingNames(p, paramNames);
      if (paramNames.has(name)) return null;
    }
    const scopeAncestors = ancestors.slice(0, i + 1);
    const walkRoot = varScope ?? scope;
    const walkOuterAncestors =
      varScope && varScope !== scope ? ancestors.slice(0, i - 1) : ancestors.slice(0, i);
    const matchesTargetScope = (s: AnyNode | null): boolean =>
      s !== null && (s === scope || (varScope !== null && s === varScope));
    const stmts: AnyNode[] =
      scope.type === "SwitchStatement"
        ? (scope.cases || []).flatMap((c: AnyNode) => c.consequent || [])
        : Array.isArray(scope.body)
          ? scope.body
          : scope.body?.type === "BlockStatement"
            ? scope.body.body || []
            : [];

    let candidate: AnyNode | null = null;
    let candidateDecl: AnyNode | null = null;
    let declCount = 0;
    let disqualified = false;

    const inspectStmt = (stmt: AnyNode) => {
      if (!stmt || disqualified) return;
      if (stmt.type === "ExportNamedDeclaration" && stmt.declaration) {
        inspectStmt(stmt.declaration);
        return;
      }
      if (stmt.type === "ExportDefaultDeclaration" && stmt.declaration) {
        inspectStmt(stmt.declaration);
        return;
      }
      if (stmt.type === "FunctionDeclaration" && stmt.id?.name === name) {
        declCount++;
        candidate = stmt;
        candidateDecl = stmt;
        return;
      }
      if (stmt.type === "VariableDeclaration") {
        for (const decl of stmt.declarations || []) {
          const bound = new Set<string>();
          addBindingNames(decl.id, bound);
          if (!bound.has(name)) continue;
          declCount++;
          if (stmt.kind !== "const" || decl.id?.type !== "Identifier") {
            disqualified = true;
            return;
          }
          const fn = unwrapCallback(decl.init, scopeAncestors);
          if (!fn) {
            disqualified = true;
            return;
          }
          candidate = fn;
          candidateDecl = decl;
        }
        return;
      }
      if (stmt.type === "ClassDeclaration" && stmt.id?.name === name) {
        disqualified = true;
        return;
      }
      if (stmt.type === "ImportDeclaration") {
        for (const spec of stmt.specifiers || []) {
          if (spec.local?.name === name) {
            disqualified = true;
            return;
          }
        }
      }
    };

    for (const stmt of stmts) inspectStmt(stmt);
    if (disqualified || declCount !== 1 || !candidate) return null;

    // Verify zero reassignments/updates and zero duplicate hoisted var/function
    // declarations targeting `name` in `scope` (or its enclosing `varScope`).
    let mutatedOrDuplicated = false;
    try {
      walk.ancestor(walkRoot, {
        AssignmentExpression(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated) return;
          const full = [...walkOuterAncestors, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(node.left, bound);
          if (bound.has(name) && matchesTargetScope(bindingScopeFor(name, full))) mutatedOrDuplicated = true;
        },
        UpdateExpression(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated) return;
          if (node.argument?.type === "Identifier" && node.argument.name === name) {
            const full = [...walkOuterAncestors, ...innerAnc];
            if (matchesTargetScope(bindingScopeFor(name, full))) mutatedOrDuplicated = true;
          }
        },
        ForInStatement(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated || !node.left || node.left.type === "VariableDeclaration") return;
          const full = [...walkOuterAncestors, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(node.left, bound);
          if (bound.has(name) && matchesTargetScope(bindingScopeFor(name, full))) mutatedOrDuplicated = true;
        },
        ForOfStatement(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated || !node.left || node.left.type === "VariableDeclaration") return;
          const full = [...walkOuterAncestors, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(node.left, bound);
          if (bound.has(name) && matchesTargetScope(bindingScopeFor(name, full))) mutatedOrDuplicated = true;
        },
        VariableDeclarator(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated || node === candidateDecl) return;
          const full = [...walkOuterAncestors, ...innerAnc];
          const bound = new Set<string>();
          addBindingNames(node.id, bound);
          if (!bound.has(name)) return;
          const declScope = bindingScopeOf(full, isInVarDeclaration(full));
          if (matchesTargetScope(declScope)) mutatedOrDuplicated = true;
        },
        FunctionDeclaration(node: AnyNode, innerAnc: AnyNode[]) {
          if (mutatedOrDuplicated || node === candidateDecl || node.id?.name !== name) return;
          // Another FunctionDeclaration of `name` directly in `scope`.
          const parentScope = innerAnc.length >= 2 ? innerAnc[innerAnc.length - 2] : null;
          if (parentScope === scope || (parentScope?.type === "ExportNamedDeclaration" && innerAnc[innerAnc.length - 3] === scope)) {
            mutatedOrDuplicated = true;
          }
        },
      });
    } catch {
      return null;
    }
    return mutatedOrDuplicated ? null : candidate;
  }
  return null;
}

const HELPER_GLOBAL_PARAM_FORBIDDEN_PROPS = new Set([
  ...FORBIDDEN_MEMBER_PROPS,
  ...FORBIDDEN_WINDOW_PROPS,
  ...FORBIDDEN_DOCUMENT_PROPS,
  ...PROTECTED_PATTERN_KEYS,
  ...BARE_GLOBAL_ROOTS,
]);

/** Safe read-only / listener methods allowed on a `window`/`document` helper param. */
const HELPER_SAFE_GLOBAL_METHODS = new Set([
  "addEventListener",
  "removeEventListener",
  "hasFocus",
]);

/** Safe primitive viewport / scroll / metrics / status reads on a helper param. */
const HELPER_SAFE_PRIMITIVE_PROPS = new Set([
  "innerWidth", "innerHeight", "outerWidth", "outerHeight",
  "scrollX", "scrollY", "pageXOffset", "pageYOffset",
  "screenX", "screenY", "screenLeft", "screenTop",
  "devicePixelRatio", "isSecureContext", "closed", "name", "length",
  "clientWidth", "clientHeight", "clientTop", "clientLeft",
  "scrollWidth", "scrollHeight", "scrollTop", "scrollLeft",
  "offsetWidth", "offsetHeight", "offsetTop", "offsetLeft",
  "hidden", "visibilityState", "readyState", "title", "compatMode", "dir",
  "fullscreenEnabled", "pictureInPictureEnabled",
]);

/** Container sub-properties whose safe primitive metrics may be read (never returned as objects). */
const HELPER_SAFE_METRIC_HOLDERS = new Set(["documentElement", "body", "scrollingElement"]);

/** True when a parameter pattern tree contains any `AssignmentPattern` default initializer. */
function patternHasAssignmentDefault(node: AnyNode | null | undefined): boolean {
  if (!node) return false;
  switch (node.type) {
    case "AssignmentPattern":
      return true;
    case "ObjectPattern":
      return (node.properties || []).some((p: AnyNode) =>
        p.type === "RestElement"
          ? patternHasAssignmentDefault(p.argument)
          : patternHasAssignmentDefault(p.value),
      );
    case "ArrayPattern":
      return (node.elements || []).some((el: AnyNode) => patternHasAssignmentDefault(el));
    case "RestElement":
      return patternHasAssignmentDefault(node.argument);
    default:
      return false;
  }
}

/**
 * Verify that parameter `argIndex` of a local helper function `fnNode` is used
 * strictly as a read-only DOM/window target (e.g. `addEventListener`,
 * `removeEventListener`, safe primitive viewport/scroll/metrics reads,
 * equality/typeof/truthiness checks) — never mutated, never used for computed
 * or forbidden member chains, never returning sub-objects like `d.body` /
 * `d.defaultView`, and never aliased/returned/passed out.
 */
function isHelperParamReadOnlySafe(fnNode: AnyNode, argIndex: number): boolean {
  const params: AnyNode[] = fnNode.params || [];
  // Reject any helper whose parameters contain default initializers (which can
  // capture or leak earlier parameters like `(w, _ = (s = w)) => w.innerWidth`).
  if (params.some((p) => patternHasAssignmentDefault(p))) return false;
  const rawParam = params[argIndex];
  if (!rawParam || rawParam.type !== "Identifier") return false;
  // Also ensure no RestElement precedes `argIndex`.
  for (let i = 0; i < argIndex; i++) {
    if (params[i]?.type === "RestElement") return false;
  }
  const paramName: string = rawParam.name;
  let safe = true;

  const isChainWriteTarget = (memNode: AnyNode, innerAncestors: AnyNode[]): boolean => {
    let idx = innerAncestors.lastIndexOf(memNode);
    if (idx < 0) return true;
    while (idx > 0) {
      const parent = innerAncestors[idx - 1];
      if (parent.type === "MemberExpression" && parent.object === innerAncestors[idx]) {
        idx--;
        continue;
      }
      if (parent.type === "ChainExpression" && parent.expression === innerAncestors[idx]) {
        idx--;
        continue;
      }
      if (parent.type === "AssignmentExpression" && parent.left === innerAncestors[idx]) return true;
      if (parent.type === "UpdateExpression" && parent.argument === innerAncestors[idx]) return true;
      if (parent.type === "UnaryExpression" && parent.operator === "delete" && parent.argument === innerAncestors[idx]) {
        return true;
      }
      if ((parent.type === "ForInStatement" || parent.type === "ForOfStatement") && parent.left === innerAncestors[idx]) {
        return true;
      }
      break;
    }
    return false;
  };

  const inspectIdentifier = (id: AnyNode, subAncestors: AnyNode[]) => {
    if (!safe) return;
    const fullAncestors = [fnNode, ...subAncestors];
    if (id.name === "arguments" && isIdentifierReference(id, fullAncestors) && !isLocallyBound("arguments", fullAncestors)) {
      safe = false;
      return;
    }
    if (id.name !== paramName) return;
    // Shadowed by an inner declaration inside the helper body?
    if (bindingScopeFor(paramName, fullAncestors) !== fnNode) return;
    const parent = parentOf(fullAncestors);
    // Any write to the parameter itself is unsafe.
    if (
      parent &&
      ((parent.type === "AssignmentExpression" && parent.left === id) ||
        (parent.type === "UpdateExpression" && parent.argument === id) ||
        ((parent.type === "ForInStatement" || parent.type === "ForOfStatement") && parent.left === id))
    ) {
      safe = false;
      return;
    }
    if (!isIdentifierReference(id, fullAncestors)) return;
    if (
      isEqualityOperand(id, fullAncestors) ||
      isTypeofOperand(id, fullAncestors) ||
      isInOperatorProbe(id, fullAncestors)
    ) {
      return;
    }
    const enc = enclosingOf(id, fullAncestors);
    if (!enc) {
      safe = false;
      return;
    }
    // Boolean test positions (`if (!target)`, `if (target)`, `target ? ... : ...`, `target && target.foo()`).
    if (enc.holder.type === "UnaryExpression" && enc.holder.operator === "!" && enc.holder.argument === enc.top) {
      return;
    }
    if (
      (enc.holder.type === "IfStatement" ||
        enc.holder.type === "ConditionalExpression" ||
        enc.holder.type === "WhileStatement") &&
      enc.holder.test === enc.top
    ) {
      return;
    }
    if (
      enc.holder.type === "LogicalExpression" &&
      enc.holder.operator === "&&" &&
      enc.holder.left === enc.top
    ) {
      return;
    }
    if (enc.holder.type === "MemberExpression" && enc.holder.object === enc.top) {
      // Walk up the ENTIRE MemberExpression chain rooted at `paramName`:
      // reject any computed/dynamic property link anywhere in the chain and
      // only allow safe read-only leaf accesses or direct listener calls.
      const chainProps: string[] = [];
      let idx = fullAncestors.lastIndexOf(enc.holder);
      if (idx < 0) {
        safe = false;
        return;
      }
      for (;;) {
        const cur = fullAncestors[idx];
        if (cur.type === "MemberExpression") {
          if (cur.computed) {
            safe = false;
            return;
          }
          const prop = propName(cur.property, false);
          if (!prop || HELPER_GLOBAL_PARAM_FORBIDDEN_PROPS.has(prop)) {
            safe = false;
            return;
          }
          chainProps.push(prop);
        }
        if (idx <= 0) break;
        const up = fullAncestors[idx - 1];
        if (up.type === "MemberExpression" && up.object === cur) {
          idx--;
          continue;
        }
        if (up.type === "ChainExpression" && up.expression === cur) {
          idx--;
          continue;
        }
        break;
      }
      const outerTop = fullAncestors[idx];
      if (isChainWriteTarget(enc.holder, fullAncestors)) {
        safe = false;
        return;
      }
      const useParent = idx > 0 ? fullAncestors[idx - 1] : null;
      const isDirectCall =
        !!useParent && useParent.type === "CallExpression" && useParent.callee === outerTop;
      const isAnyCallLike =
        !!useParent &&
        ((useParent.type === "CallExpression" && useParent.callee === outerTop) ||
          (useParent.type === "NewExpression" && useParent.callee === outerTop) ||
          (useParent.type === "TaggedTemplateExpression" && useParent.tag === outerTop));

      if (chainProps.length === 1) {
        const leaf = chainProps[0];
        if (HELPER_SAFE_GLOBAL_METHODS.has(leaf) && isDirectCall) return;
        if (HELPER_SAFE_PRIMITIVE_PROPS.has(leaf) && !isAnyCallLike) return;
      } else if (
        chainProps.length === 2 &&
        HELPER_SAFE_METRIC_HOLDERS.has(chainProps[0]) &&
        HELPER_SAFE_PRIMITIVE_PROPS.has(chainProps[1]) &&
        !isAnyCallLike
      ) {
        return;
      }
      safe = false;
      return;
    }
    // Any other bare use (returning, aliasing, passing to another call, destructuring) is unsafe.
    safe = false;
  };

  try {
    for (const p of params) {
      if (p.type !== "Identifier") {
        walk.ancestor(p, { Identifier: inspectIdentifier });
        if (!safe) return false;
      }
    }
    walk.ancestor(fnNode.body, { Identifier: inspectIdentifier });
  } catch {
    return false;
  }
  return safe;
}

/**
 * True when `node` (`window` or `document`) is passed as a direct argument to
 * a safe local helper function defined in this module (e.g. an event-listener
 * helper `listen(window, "keydown", onKey)`).
 */
function isSafeLocalHelperArg(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  if (!enc || enc.holder.type !== "CallExpression") return false;
  const call = enc.holder;
  if (call.callee?.type !== "Identifier") return false;
  const args: AnyNode[] = call.arguments || [];
  // Spread arguments can shift runtime parameter positions past the audited slot.
  if (args.some((a) => a?.type === "SpreadElement")) return false;
  const argIdx = args.indexOf(enc.top);
  if (argIdx < 0) return false;
  const fnNode = findLocalFunctionNode(call.callee.name, ancestors);
  if (!fnNode) return false;
  return isHelperParamReadOnlySafe(fnNode, argIdx);
}

/**
 * `Object.<method>` / `window.Object.<method>` rules. `assign` is audited
 * with its first argument at the call site (a direct call is not a read);
 * every reflection helper is a capability the read would hand over.
 */
function isForbiddenObjectMethod(method: string | null, node: AnyNode, ancestors?: AnyNode[]): boolean {
  if (!method) return false;
  if (method === "assign") {
    const parent = parentOf(ancestors);
    return !(parent && parent.type === "CallExpression" && parent.callee === node);
  }
  return FORBIDDEN_REFLECTION_CALLS.has(method);
}

/**
 * The `Object.<method>` an unshadowed chain resolves to: root `Object`, or
 * the object after a window prefix (`window.Object`, `globalThis.window.Object`).
 */
function objectMethodOf(
  root: string | null,
  props: string[] | null,
  ancestors?: AnyNode[],
): string | null {
  if (!root || !props || !isUnboundGlobalRoot(root, ancestors)) return null;
  if (root === "Object") return props[0] ?? null;
  if (WINDOW_ROOTS.has(root)) {
    const { first, rest } = globalHead(root, props);
    if (first === "Object") return rest[0] ?? null;
  }
  return null;
}

/**
 * `Object.assign` / `Object.<reflection>` plucked as a VALUE. A direct
 * `Object.assign(...)` call is audited with its first argument; any other
 * read hands the method over untouched, so it must go.
 */
function isForbiddenObjectMemberRead(node: AnyNode, ancestors: AnyNode[] | undefined): boolean {
  if (node.type !== "MemberExpression") return false;
  const method = objectMethodOf(rootIdentifier(node), memberProps(node), ancestors);
  return isForbiddenObjectMethod(method, node, ancestors);
}

/**
 * True when the chain is a global OBJECT read as a value: `const w =
 * window.self`, `const d = window.document`, `const h = window.history`,
 * `const O = window.Object`. Only the object side of a member expression
 * keeps the capability auditable; an ObjectPattern source is audited by the
 * pattern visitor. Bound roots (`state.history`) are not globals.
 */
function isGlobalObjectAlias(node: AnyNode, ancestors?: AnyNode[]): boolean {
  if (node.type !== "MemberExpression") return false;
  const root = rootIdentifier(node);
  if (!isUnboundGlobalRoot(root, ancestors)) return false;
  const props = memberProps(node);
  if (!props || props.length === 0) return false;
  if (!props.every((prop) => BARE_GLOBAL_ROOTS.has(prop))) return false;
  const tail = props[props.length - 1];
  // `typeof window.document` / `"ontouchstart" in window.document` / `x instanceof window.Object`
  // / `e.target === window.document` ask for a primitive, not an alias.
  if (isTypeofOperand(node, ancestors) || isInOperatorProbe(node, ancestors)) return false;
  if (tail === "Object" && isInstanceofRhs(node, ancestors)) return false;
  if (
    READONLY_EQUALITY_GLOBALS.has(tail) &&
    (isEqualityOperand(node, ancestors) || isSafeLocalHelperArg(node, ancestors))
  ) {
    return false;
  }
  return !isMemberObject(node, ancestors) && !isPatternSourcePosition(node, ancestors);
}

/**
 * Any statically named link of a global-root chain naming a capability?
 * `window.fetch`, `document.write`, `history.pushState` — the property NAME
 * is the capability, so a bare read of the global object cannot launder it.
 * Only the FIRST real property is capacity-bearing: `window.location.search`
 * and `window.__gu.state.open` are safe reads.
 */
function isForbiddenGlobalMember(
  node: AnyNode,
  ancestors?: AnyNode[],
  options?: ModelModuleOptions,
): boolean {
  if (!node || node.type !== "MemberExpression") return false;
  const root = rootIdentifier(node);
  if (!root || !isUnboundGlobalRoot(root, ancestors)) return false;
  // Every Reflect member is the escape material, static name or not.
  if (root === "Reflect") return true;
  if (root === "Object") return isForbiddenObjectMemberRead(node, ancestors);
  const props = memberProps(node);
  if (!props) {
    // A dynamic link hides the property name. Apply the same FIRST-property
    // rules to the statically known links and, where the chain stops at a
    // capability NAMESPACE, fail closed (the dynamic name could be `back`).
    const { first, rest } = globalHead(root, staticChainNames(node));
    if (first === null) return false;
    if (first === "__gu" || first === "indirectUi") return false;
    if (first === "Reflect" || first === "Object") return true;
    if (root === "document") return isForbiddenDocumentProp(first, options);
    if (root === "location") return isForbiddenLocationProp(first, options);
    if (root === "history") return HISTORY_CALLS.has(first);
    if (root === "navigator") return FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(first);
    if (first === "document") return rest.length === 0 || isForbiddenDocumentProp(rest[0], options);
    if (first === "location") return rest.length === 0 || isForbiddenLocationProp(rest[0], options);
    if (first === "history") return rest.length === 0 || HISTORY_CALLS.has(rest[0]);
    if (first === "navigator") return rest.length === 0 || FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(rest[0]);
    return FORBIDDEN_WINDOW_PROPS.has(first);
  }
  const { first, rest } = globalHead(root, props);
  if (first === null) return false;
  if (root === "document") return isForbiddenDocumentProp(first, options);
  if (root === "location") return isForbiddenLocationProp(first, options);
  if (root === "history") return HISTORY_CALLS.has(first);
  if (root === "navigator") return FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(first);
  // Window-family roots (window, globalThis, self, top, parent, frames).
  if (first === "__gu" || first === "indirectUi") return false;
  if (first === "Reflect") return true;
  if (first === "Object") return isForbiddenObjectMemberRead(node, ancestors);
  if (first === "document") return rest.length > 0 && isForbiddenDocumentProp(rest[0], options);
  if (first === "location") return rest.length > 0 && isForbiddenLocationProp(rest[0], options);
  if (first === "history") return rest.length > 0 && HISTORY_CALLS.has(rest[0]);
  if (first === "navigator") return rest.length > 0 && FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(rest[0]);
  // Prevent model code from spoofing the widget-to-host __gu postMessage
  // channel directly (all host ops must go through window.__gu / indirectUi).
  if (
    first === "postMessage" &&
    (root === "parent" ||
      root === "top" ||
      root === "frames" ||
      props.some((p) => p === "parent" || p === "top" || p === "frames"))
  ) {
    return true;
  }
  return FORBIDDEN_WINDOW_PROPS.has(first);
}

/**
 * True when a static prefix of a global chain reads a value whose numeric
 * index is an ordinary collection/string access (`document.body.children`,
 * `document.forms`, `navigator.userAgent`). A capability at the first real
 * position (`document.defaultView`, `window.fetch`) or a namespace hop
 * (`window.document.body`) makes the indexed value unauditable instead.
 */
function staticHeadIsSafe(
  root: string,
  links: Array<string | null>,
  options?: ModelModuleOptions,
): boolean {
  const names = links.filter((link): link is string => link !== null);
  if (names.length === 0) return false;
  if (root === "Reflect" || root === "Object") return false;
  if (WINDOW_ROOTS.has(root)) {
    const { first, rest } = globalHead(root, names);
    if (first === null) return false;
    if (first === "__gu" || first === "indirectUi") return true;
    if (first === "Reflect" || first === "Object") return false;
    if (first === "document") return rest.length > 0 && !isForbiddenDocumentProp(rest[0], options);
    if (first === "location") return rest.length > 0 && !isForbiddenLocationProp(rest[0], options);
    if (first === "history") return rest.length > 0 && !HISTORY_CALLS.has(rest[0]);
    if (first === "navigator") return rest.length > 0 && !FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(rest[0]);
    return !FORBIDDEN_WINDOW_PROPS.has(first);
  }
  if (root === "document") return !isForbiddenDocumentProp(names[0], options);
  if (root === "location") return !isForbiddenLocationProp(names[0], options);
  if (root === "history") return !HISTORY_CALLS.has(names[0]);
  if (root === "navigator") return !FORBIDDEN_NAVIGATOR_MEMBER_PROPS.has(names[0]);
  return false;
}

/**
 * True when a chain's dynamic link (`a[k]`) performs an unauditable lookup
 * on a chain reached from the global object:
 *   - a dynamic link at the FIRST real position (`window[k]`,
 *     `document[k]`, `window.navigator[k]`) names a capability directly, or
 *   - any NON-NUMERIC dynamic link behind a static head
 *     (`document.body[k]`, `document.body.children[k]`) can name any
 *     property of the object it indexes — including `ownerDocument` /
 *     `defaultView` / `fetch` — so the chain must go.
 * Only a NUMERIC index behind a safe static head is an ordinary read:
 * `document.body.children[0]`, `document.forms[0]`,
 * `navigator.userAgent[0]` index a DOM collection or a string. The widget
 * host namespace (`window.__gu.state[k]`) is trusted state.
 */
function dynamicGlobalCapability(
  node: AnyNode | null | undefined,
  options?: ModelModuleOptions,
): boolean {
  const seq = memberLinkSequence(node);
  if (!seq || !seq.links.some((link) => link === null)) return false;
  if (!(GLOBAL_ROOTS.has(seq.root) || seq.root === "Reflect")) return false;
  let links = seq.links;
  let numeric = seq.numeric;
  // The window prefix only spells the same window: `window.self.document[k]`
  // must be judged like `document[k]`.
  let start = 0;
  if (WINDOW_ROOTS.has(seq.root)) {
    for (;;) {
      const name = start < links.length ? links[start] : null;
      if (name === null || !WINDOW_ROOTS.has(name)) break;
      start++;
    }
  }
  links = links.slice(start);
  numeric = numeric.slice(start);
  if (links.length === 0) return false;
  if (WINDOW_ROOTS.has(seq.root) && (links[0] === "__gu" || links[0] === "indirectUi")) return false;
  // The first real link IS the property name the lookup yields.
  if (links[0] === null) return true;
  for (let i = 1; i < links.length; i++) {
    if (links[i] !== null) continue;
    if (!numeric[i]) return true;
    if (!staticHeadIsSafe(seq.root, links.slice(0, i), options)) return true;
  }
  return false;
}

/**
 * A chain on a protected global whose property NAME is dynamic (`window[k]`,
 * `document[k]`, `globalThis[k]`) — the audit cannot know what the lookup
 * yields. The widget host namespace (`window.__gu.state[k]`) is the trusted
 * API surface, and a destructuring source is owned by the pattern visitor,
 * which strips every binding instead.
 */
function isDynamicProtectedGlobalChain(
  node: AnyNode | null | undefined,
  ancestors?: AnyNode[],
  options?: ModelModuleOptions,
): boolean {
  if (!node || node.type !== "MemberExpression") return false;
  const root = rootIdentifier(node);
  if (!root || !isUnboundGlobalRoot(root, ancestors)) return false;
  if (memberProps(node) !== null) return false; // a static chain has its own rules
  if (isPatternSourcePosition(node, ancestors)) return false;
  const head = globalHead(root, staticChainNames(node));
  if (WINDOW_ROOTS.has(root) && (head.first === "__gu" || head.first === "indirectUi")) return false;
  return dynamicGlobalCapability(node, options);
}

/**
 * The same chain READ as a value. A bare statement (`window[open];`) keeps
 * working; a call (`window[k](...)`) or any other position (`const f =
 * window[k]`, `fn(window[k])`) hands over whatever capability the dynamic
 * name resolves to.
 */
function isDynamicGlobalMember(
  node: AnyNode,
  ancestors?: AnyNode[],
  options?: ModelModuleOptions,
): boolean {
  if (!isDynamicProtectedGlobalChain(node, ancestors, options)) return false;
  const parent = parentOf(ancestors);
  return !!parent && parent.type !== "ExpressionStatement";
}

/**
 * `Object.assign` first argument: missing, a global root / `Object` /
 * `Reflect`, a prototype chain, or a spread whose target cannot be audited.
 * `Object.assign(({} = window), ...)` targets the same global: the
 * assignment evaluates to its right side.
 */
function isProtectedReceiver(node: AnyNode | null | undefined, ancestors?: AnyNode[]): boolean {
  if (!node) return true;
  const target = unwrapValue(node);
  if (!target) return true;
  if (target.type === "SpreadElement") return true;
  if (target.type === "Identifier") {
    return (
      isUnboundGlobalRoot(target.name, ancestors) ||
      isReactShimDefaultImport(target.name, ancestors) ||
      (FORBIDDEN_IDENTIFIERS.has(target.name) && !isLocallyBound(target.name, ancestors))
    );
  }
  return isForbiddenTarget(target, undefined, ancestors);
}

/** Grandparent of the current node in an acorn-walk ancestor chain. */
function grandParentOf(ancestors: AnyNode[] | undefined): AnyNode | null {
  return ancestors && ancestors.length >= 3 ? ancestors[ancestors.length - 3] : null;
}

/** Identifier names bound by a binding pattern (`{ a, b: [c] }`, `[d]`, `...e`). */
function addBindingNames(node: AnyNode | null | undefined, out: Set<string>): void {
  if (!node) return;
  switch (node.type) {
    case "Identifier":
      out.add(node.name);
      return;
    case "ObjectPattern":
      for (const prop of node.properties || []) {
        addBindingNames(prop.type === "RestElement" ? prop.argument : prop.value, out);
      }
      return;
    case "ArrayPattern":
      for (const el of node.elements || []) addBindingNames(el, out);
      return;
    case "AssignmentPattern":
      addBindingNames(node.left, out);
      return;
    case "RestElement":
      addBindingNames(node.argument, out);
      return;
  }
}

/** Node types that open a lexical scope for `isLocallyBound`. */
const SCOPE_TYPES = new Set([
  "Program", "BlockStatement", "StaticBlock", "SwitchStatement",
  "FunctionDeclaration", "FunctionExpression", "ArrowFunctionExpression",
  "ForStatement", "ForInStatement", "ForOfStatement", "CatchClause",
  "ClassDeclaration", "ClassExpression",
]);

/** Node types that host hoisted `var` declarations (ECMA-262 var scopes). */
const VAR_SCOPE_TYPES = new Set([
  "Program", "StaticBlock",
  "FunctionDeclaration", "FunctionExpression", "ArrowFunctionExpression",
]);

/**
 * Recursively collect every hoisted `var` declaration inside `node` without
 * descending into nested var-scopes (functions, arrows, static blocks) or
 * classes. Ensures `if (c) { var x = 1; } x = 2;` sees `x` as locally bound.
 */
function collectVarDeclarations(node: AnyNode | null | undefined, out: Set<string>): void {
  if (!node) return;
  switch (node.type) {
    case "VariableDeclaration":
      if (node.kind === "var") {
        for (const decl of node.declarations || []) addBindingNames(decl.id, out);
      }
      return;
    case "Program":
    case "BlockStatement":
    case "StaticBlock":
      for (const stmt of node.body || []) collectVarDeclarations(stmt, out);
      return;
    case "IfStatement":
      collectVarDeclarations(node.consequent, out);
      collectVarDeclarations(node.alternate, out);
      return;
    case "SwitchStatement":
      for (const c of node.cases || []) {
        for (const stmt of c.consequent || []) collectVarDeclarations(stmt, out);
      }
      return;
    case "ForStatement":
      collectVarDeclarations(node.init, out);
      collectVarDeclarations(node.body, out);
      return;
    case "ForInStatement":
    case "ForOfStatement":
      collectVarDeclarations(node.left, out);
      collectVarDeclarations(node.body, out);
      return;
    case "WhileStatement":
    case "DoWhileStatement":
    case "WithStatement":
    case "LabeledStatement":
      collectVarDeclarations(node.body, out);
      return;
    case "TryStatement":
      collectVarDeclarations(node.block, out);
      if (node.handler) collectVarDeclarations(node.handler.body, out);
      collectVarDeclarations(node.finalizer, out);
      return;
    case "ExportNamedDeclaration":
      collectVarDeclarations(node.declaration, out);
      return;
    // Never cross into nested functions, arrows, static blocks, or classes.
    default:
      return;
  }
}

/** Declarations a scope node contributes to its own lexical/var scope. */
function scopeDeclarations(scope: AnyNode): Set<string> {
  const out = new Set<string>();
  const isVarScope = VAR_SCOPE_TYPES.has(scope.type);
  const statement = (stmt: AnyNode) => {
    if (!stmt) return;
    switch (stmt.type) {
      case "VariableDeclaration":
        // `var` declarations hoist to the nearest enclosing VAR_SCOPE_TYPES
        // node (collected via collectVarDeclarations below), never just a block.
        if (stmt.kind === "var" && !isVarScope) return;
        for (const decl of stmt.declarations || []) addBindingNames(decl.id, out);
        return;
      case "FunctionDeclaration":
      case "ClassDeclaration":
        if (stmt.id) out.add(stmt.id.name);
        return;
      case "ImportDeclaration":
        for (const spec of stmt.specifiers || []) if (spec.local) out.add(spec.local.name);
        return;
      case "ExportNamedDeclaration":
        statement(stmt.declaration);
        return;
      case "ExportDefaultDeclaration": {
        const decl = stmt.declaration;
        if (decl && (decl.type === "FunctionDeclaration" || decl.type === "ClassDeclaration") && decl.id) {
          out.add(decl.id.name);
        }
        return;
      }
    }
  };
  switch (scope.type) {
    case "Program":
    case "StaticBlock":
      for (const stmt of scope.body || []) statement(stmt);
      collectVarDeclarations(scope, out);
      break;
    case "BlockStatement":
      for (const stmt of scope.body || []) statement(stmt);
      break;
    case "SwitchStatement":
      for (const c of scope.cases || []) for (const stmt of c.consequent || []) statement(stmt);
      break;
    case "FunctionDeclaration":
    case "FunctionExpression":
    case "ArrowFunctionExpression":
      if (scope.id) addBindingNames(scope.id, out);
      for (const param of scope.params || []) addBindingNames(param, out);
      if (scope.body?.type === "BlockStatement") collectVarDeclarations(scope.body, out);
      break;
    case "ForStatement":
      if (scope.init && scope.init.type === "VariableDeclaration" && scope.init.kind !== "var") {
        for (const decl of scope.init.declarations || []) addBindingNames(decl.id, out);
      }
      break;
    case "ForInStatement":
    case "ForOfStatement":
      if (scope.left && scope.left.type === "VariableDeclaration" && scope.left.kind !== "var") {
        for (const decl of scope.left.declarations || []) addBindingNames(decl.id, out);
      }
      break;
    case "CatchClause":
      addBindingNames(scope.param, out);
      break;
    case "ClassDeclaration":
    case "ClassExpression":
      if (scope.id) addBindingNames(scope.id, out);
      break;
  }
  return out;
}

/** Memoized binding names per scope node (the AST is immutable per parse). */
const scopeBindingCache = new WeakMap<AnyNode, Set<string>>();

function scopeNames(scope: AnyNode): Set<string> {
  let names = scopeBindingCache.get(scope);
  if (!names) {
    names = scopeDeclarations(scope);
    scopeBindingCache.set(scope, names);
  }
  return names;
}

/**
 * True when `name` is declared by any scope enclosing the node. A local
 * binding is not a global: `const top = 10` / `function App({ location })`
 * must not be treated as the write-only global of the same name.
 */
function isLocallyBound(name: string, ancestors?: AnyNode[]): boolean {
  if (!ancestors) return false;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    const scope = ancestors[i];
    if (SCOPE_TYPES.has(scope.type) && scopeNames(scope).has(name)) return true;
  }
  return false;
}

/** The innermost scope node that DECLARES `name` around the node. */
function bindingScopeFor(name: string, ancestors?: AnyNode[]): AnyNode | null {
  if (!ancestors) return null;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    const scope = ancestors[i];
    if (SCOPE_TYPES.has(scope.type) && scopeNames(scope).has(name)) return scope;
  }
  return null;
}

/**
 * The scope a declaration made here binds into: the innermost enclosing
 * scope node. A stripped destructuring registers ITS scope, so a reference
 * inside a nested function that redeclares the name (`function g(fetch)`)
 * resolves to that function's scope instead and is not cut.
 */
function bindingScopeOf(ancestors?: AnyNode[], hoistVar = false): AnyNode | null {
  if (!ancestors) return null;
  const targets = hoistVar ? VAR_SCOPE_TYPES : SCOPE_TYPES;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    if (targets.has(ancestors[i].type)) return ancestors[i];
  }
  return null;
}

/** True when the innermost enclosing VariableDeclaration for a pattern uses `var`. */
function isInVarDeclaration(ancestors?: AnyNode[]): boolean {
  if (!ancestors) return false;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    const t = ancestors[i].type;
    if (t === "VariableDeclaration") return ancestors[i].kind === "var";
    if (SCOPE_TYPES.has(t) && t !== "ForStatement" && t !== "ForInStatement" && t !== "ForOfStatement") {
      return false;
    }
  }
  return false;
}

/**
 * Guaranteed static leading prefix of a string expression (literal, template
 * head, `+` concatenation, or `.concat(...)`), or empty string if unknown.
 */
function staticStringPrefix(node: AnyNode | null | undefined): string {
  if (!node) return "";
  switch (node.type) {
    case "ParenthesizedExpression":
    case "ChainExpression":
      return staticStringPrefix(node.expression);
    case "Literal":
      return typeof node.value === "string" ? node.value : "";
    case "TemplateLiteral":
      return node.quasis?.[0]?.value?.cooked ?? node.quasis?.[0]?.value?.raw ?? "";
    case "BinaryExpression": {
      if (node.operator !== "+") return "";
      const fullLeft = staticStringValue(node.left);
      if (fullLeft !== null) return fullLeft + staticStringPrefix(node.right);
      return staticStringPrefix(node.left);
    }
    case "CallExpression": {
      if (
        node.callee?.type === "MemberExpression" &&
        propName(node.callee.property, node.callee.computed) === "concat"
      ) {
        const fullObj = staticStringValue(node.callee.object);
        if (fullObj !== null && node.arguments?.length) {
          return fullObj + staticStringPrefix(node.arguments[0]);
        }
        return staticStringPrefix(node.callee.object);
      }
      return "";
    }
    default:
      return "";
  }
}

/**
 * True when an `el.setAttribute(nameArg, valueArg)` call is safe:
 *   - static string name not starting with `on`, not `srcdoc`, and not a
 *     URL attribute with a `javascript:` value; OR
 *   - dynamic name visibly prefixed with `data-` or `aria-` (string concat,
 *     template literal, or `.concat()`).
 */
function isSafeSetAttributeCall(nameArg: AnyNode | null | undefined, valueArg: AnyNode | null | undefined): boolean {
  if (!nameArg) return false;
  let cur: AnyNode = nameArg;
  while (cur && (cur.type === "ParenthesizedExpression" || cur.type === "ChainExpression")) {
    cur = cur.expression;
  }
  if (!cur) return false;
  if (cur.type === "ConditionalExpression") {
    return isSafeSetAttributeCall(cur.consequent, valueArg) && isSafeSetAttributeCall(cur.alternate, valueArg);
  }
  const staticName = staticStringValue(cur);
  if (staticName !== null) {
    const n = staticName.trim().toLowerCase();
    if (!n) return false;
    if (n.startsWith("on") || n === "srcdoc") return false;
    if (URL_ATTRS.has(n) && isJavascriptUrl(valueArg)) return false;
    return true;
  }
  const prefix = staticStringPrefix(cur).toLowerCase();
  return prefix.startsWith("data-") || prefix.startsWith("aria-");
}

/**
 * Resolve a simple local string-literal binding (e.g. `const k = "constructor"`)
 * in enclosing scopes so computed destructuring `const { [k]: c } = obj` still
 * catches literal/concatenated escape keys while leaving genuine runtime keys
 * like `const { [id]: _, ...rest } = prev` untouched.
 */
function resolveStaticStringExpr(node: AnyNode | null | undefined, ancestors?: AnyNode[], depth = 0): string | null {
  if (!node || depth > 3) return null;
  const direct = staticStringValue(node);
  if (direct !== null) return direct;
  if (node.type === "ParenthesizedExpression" || node.type === "ChainExpression") {
    return resolveStaticStringExpr(node.expression, ancestors, depth + 1);
  }
  if (node.type === "BinaryExpression" && node.operator === "+") {
    const l = resolveStaticStringExpr(node.left, ancestors, depth + 1);
    const r = resolveStaticStringExpr(node.right, ancestors, depth + 1);
    return l !== null && r !== null ? l + r : null;
  }
  if (node.type === "Identifier" && ancestors) {
    const name: string = node.name;
    for (let i = ancestors.length - 1; i >= 0; i--) {
      const scope = ancestors[i];
      if (!SCOPE_TYPES.has(scope.type) || !scopeNames(scope).has(name)) continue;
      const stmts: AnyNode[] =
        scope.type === "SwitchStatement"
          ? (scope.cases || []).flatMap((c: AnyNode) => c.consequent || [])
          : Array.isArray(scope.body)
            ? scope.body
            : scope.body?.type === "BlockStatement"
              ? scope.body.body || []
              : [];
      for (const stmt of stmts) {
        const target = stmt?.type === "ExportNamedDeclaration" ? stmt.declaration : stmt;
        if (target?.type !== "VariableDeclaration") continue;
        for (const decl of target.declarations || []) {
          if (decl.id?.type === "Identifier" && decl.id.name === name && decl.init) {
            return resolveStaticStringExpr(decl.init, ancestors.slice(0, i + 1), depth + 1);
          }
        }
      }
      return null;
    }
  }
  return null;
}

/** True when a destructuring source directly evaluates to a function or class. */
function isFunctionOrClassSource(node: AnyNode | null | undefined, ancestors?: AnyNode[]): boolean {
  const expr = unwrapValue(node);
  if (!expr) return false;
  if (
    expr.type === "FunctionExpression" ||
    expr.type === "ArrowFunctionExpression" ||
    expr.type === "ClassExpression"
  ) {
    return true;
  }
  if (expr.type === "Identifier") {
    if (findLocalFunctionNode(expr.name, ancestors)) return true;
    // Also check local ClassDeclaration / `const C = class {}`.
    if (ancestors) {
      for (let i = ancestors.length - 1; i >= 0; i--) {
        const scope = ancestors[i];
        if (!SCOPE_TYPES.has(scope.type) || !scopeNames(scope).has(expr.name)) continue;
        const stmts: AnyNode[] = Array.isArray(scope.body)
          ? scope.body
          : scope.body?.type === "BlockStatement"
            ? scope.body.body || []
            : [];
        for (const stmt of stmts) {
          const target = stmt?.type === "ExportNamedDeclaration" ? stmt.declaration : stmt;
          if (target?.type === "ClassDeclaration" && target.id?.name === expr.name) return true;
          if (target?.type === "VariableDeclaration") {
            for (const decl of target.declarations || []) {
              if (decl.id?.type === "Identifier" && decl.id.name === expr.name && decl.init?.type === "ClassExpression") {
                return true;
              }
            }
          }
        }
        return false;
      }
    }
  }
  return false;
}

/**
 * True when `node` is READ as a value. Binding identifiers, declaration
 * names, non-computed property names, labels and assignment/loop targets are
 * not references — replacing them with `(void 0)` would break the syntax
 * (`{ (void 0) }`, `for ((void 0) of x)`) or the binding.
 */
function isIdentifierReference(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const parent = parentOf(ancestors);
  if (!parent) return false;
  switch (parent.type) {
    case "MemberExpression":
      return parent.object === node || (parent.computed && parent.property === node);
    case "Property":
      // Non-computed keys are names, not reads; shorthand values and values
      // are reads.
      if (parent.key === node && !parent.computed && parent.value !== node) return false;
      return true;
    case "PropertyDefinition":
    case "MethodDefinition":
      return parent.computed || parent.value === node;
    case "VariableDeclarator":
      return parent.init === node;
    case "FunctionDeclaration":
    case "FunctionExpression":
    case "ArrowFunctionExpression":
      return parent.body === node;
    case "ClassDeclaration":
    case "ClassExpression":
      return parent.superClass === node;
    case "AssignmentPattern":
      return parent.right === node;
    case "AssignmentExpression":
    case "UpdateExpression":
    case "ForInStatement":
    case "ForOfStatement":
      // The left side is a write target, never a read.
      return parent.right === node;
    case "CatchClause":
    case "ImportSpecifier":
    case "ImportDefaultSpecifier":
    case "ImportNamespaceSpecifier":
    case "ExportSpecifier":
    case "MetaProperty":
    case "LabeledStatement":
    case "BreakStatement":
    case "ContinueStatement":
    case "RestElement":
    case "ObjectPattern":
    case "ArrayPattern":
      return false;
    default:
      return true;
  }
}

/** True when a binding pattern declares at least one object pattern. */
function patternContainsObject(pattern: AnyNode | null | undefined): boolean {
  if (!pattern) return false;
  switch (pattern.type) {
    case "ObjectPattern":
      return true;
    case "ArrayPattern":
      return (pattern.elements || []).some((el: AnyNode) => patternContainsObject(el));
    case "AssignmentPattern":
      return patternContainsObject(pattern.left);
    case "RestElement":
      return patternContainsObject(pattern.argument);
    default:
      return false;
  }
}

/**
 * True when `node` is the expression a destructuring pattern reads: the
 * declarator init / assignment right / loop right behind an object pattern,
 * or the default of a pattern parameter (`function App({ width } = window)`).
 * The pattern visitor audits those sources (it strips capability keys and
 * reports the declaration when nothing safe remains), so a bare root there
 * is not a blind alias.
 *
 * An AssignmentExpression used as a pattern is only exempt when it is a
 * STANDALONE statement (`({ width } = window);`). Anywhere else its VALUE is
 * `window` itself, which escapes into the enclosing expression
 * (`const w = ({ } = window)`, `({ } = window).open(...)`), so it must be
 * flagged as the global read it really is. An EMPTY pattern binds nothing —
 * `const {} = window` is an alias like `const w = window`.
 */
function isPatternSourcePosition(node: AnyNode, ancestors?: AnyNode[]): boolean {
  const enc = enclosingOf(node, ancestors);
  if (!enc) return false;
  const { holder, top, parent } = enc;
  if (holder.type === "VariableDeclarator") {
    return holder.init === top && holder.id?.type === "ObjectPattern" && (holder.id.properties?.length ?? 0) > 0;
  }
  if (holder.type === "AssignmentExpression") {
    return (
      holder.right === top &&
      holder.left?.type === "ObjectPattern" &&
      (holder.left.properties?.length ?? 0) > 0 &&
      parent?.type === "ExpressionStatement"
    );
  }
  if (holder.type === "ForInStatement" || holder.type === "ForOfStatement") {
    return holder.right === top && patternContainsObject(holder.left);
  }
  if (holder.type === "AssignmentPattern") return holder.right === top && patternContainsObject(holder.left);
  return false;
}

/** What a destructuring source is: why its pattern must be stripped. */
type PatternSourceInfo = { protected: boolean; reflect: boolean; dynamic: boolean };

const NO_PATTERN_SOURCE: PatternSourceInfo = { protected: false, reflect: false, dynamic: false };

/**
 * Classify a destructuring source. A protected global / `Object` / `Reflect`
 * source strips capability keys (`window.navigator`, `document.defaultView`,
 * `globalThis.window.document`). A `Reflect` chain strips EVERY key. A chain
 * with a dynamic link (`window[k]`, `document[k]`) hides its property name,
 * so every key must go too — the pattern could otherwise bind `fetch` by
 * name. `dynamic` follows dynamicGlobalCapability: only a lookup ON the
 * global object itself counts (`window[k]`, `document[k]`), not an index
 * into a DOM collection reached from it (`document.body.children[k]`).
 */
function patternSourceInfo(
  node: AnyNode | null | undefined,
  ancestors?: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
): PatternSourceInfo {
  const expr = unwrapValue(node);
  if (!expr) return NO_PATTERN_SOURCE;
  if (expr.type === "Identifier") {
    if (isLocallyBound(expr.name, ancestors)) return NO_PATTERN_SOURCE;
    if (expr.name === "Reflect") return { protected: true, reflect: true, dynamic: false };
    if (PROTECTED_PATTERN_ROOTS.has(expr.name)) return { protected: true, reflect: false, dynamic: false };
    return NO_PATTERN_SOURCE;
  }
  if (expr.type !== "MemberExpression") return NO_PATTERN_SOURCE;
  if (isDynamicDomMember(expr, ancestors, domBindings)) {
    return { protected: true, reflect: false, dynamic: true };
  }
  const root = rootIdentifier(expr);
  if (!root || !PROTECTED_PATTERN_ROOTS.has(root) || isLocallyBound(root, ancestors)) return NO_PATTERN_SOURCE;
  const props = memberProps(expr);
  if (!props) {
    if (!dynamicGlobalCapability(expr)) return NO_PATTERN_SOURCE;
    const { first } = globalHead(root, staticChainNames(expr));
    if (WINDOW_ROOTS.has(root) && (first === "__gu" || first === "indirectUi")) return NO_PATTERN_SOURCE;
    return { protected: true, reflect: false, dynamic: true };
  }
  const { first } = globalHead(root, props);
  if (WINDOW_ROOTS.has(root) && (first === "__gu" || first === "indirectUi")) return NO_PATTERN_SOURCE;
  // Root `Reflect`, or a `Reflect` reached through a window prefix
  // (`window.Reflect`): every member would hand over the escape material.
  return { protected: true, reflect: root === "Reflect" || first === "Reflect", dynamic: false };
}

/**
 * The expressions an ObjectPattern is read from: the declarator init /
 * assignment right / loop right it is bound from, plus any `= default`
 * pattern it sits behind. `direct` marks the pattern that IS the
 * destructuring target — only that one may cut the source expression itself.
 */
function patternOrigin(node: AnyNode, ancestors?: AnyNode[]): { sources: AnyNode[]; direct: boolean } {
  if (!ancestors) return { sources: [], direct: false };
  const sources: AnyNode[] = [];
  let child: AnyNode = node;
  for (let i = ancestors.length - 2; i >= 0; i--) {
    const parent: AnyNode = ancestors[i];
    switch (parent.type) {
      case "Property":
      case "ObjectPattern":
      case "ArrayPattern":
      case "RestElement":
        child = parent;
        continue;
      case "AssignmentPattern":
        if (parent.left === child && parent.right) sources.push(parent.right);
        child = parent;
        continue;
      case "VariableDeclarator":
        if (parent.id !== child) return { sources, direct: false };
        if (parent.init) {
          sources.push(parent.init);
          return { sources, direct: parent.id === node };
        }
        child = parent;
        continue;
      case "VariableDeclaration":
        child = parent;
        continue;
      case "AssignmentExpression":
        if (parent.left !== child) return { sources, direct: false };
        if (parent.right) sources.push(parent.right);
        return { sources, direct: parent.left === node };
      case "ForInStatement":
      case "ForOfStatement":
        if (parent.left === child && parent.right) sources.push(parent.right);
        return { sources, direct: false };
      default:
        return { sources, direct: false };
    }
  }
  return { sources, direct: false };
}

/** The ObjectPattern a property value binds through (`{ a: { b } = {} }`). */
function innerObjectPattern(value: AnyNode | null | undefined): AnyNode | null {
  let cur = value;
  while (cur && cur.type === "AssignmentPattern") cur = cur.left;
  return cur && cur.type === "ObjectPattern" ? cur : null;
}

/**
 * True when an assignment/update target reaches a protected write. Targets
 * are PATTERNS: acorn-walk visits `AssignmentExpression.left` as a Pattern,
 * so a destructuring target (`[el.innerHTML] = [...]`, `({ a: window.x } = o)`)
 * never reaches the Expression visitor. This walks the pattern itself.
 *
 * An UNBOUND identifier target is NEVER a local write: a module is always
 * strict, so `React = 1`, `({ window } = o)`, `[window] = [1]` and
 * `for (React of [fake])` either throw a ReferenceError or overwrite a
 * property on the global object (`window.React`, `window.__gu`). Legitimate
 * destructuring assignments declare the local first (`let top; ({ top } =
 * rect)`), so the binding check is the whole rule.
 */
function isForbiddenTarget(
  node: AnyNode | null | undefined,
  right?: AnyNode,
  ancestors?: AnyNode[],
): boolean {
  if (!node) return false;
  switch (node.type) {
    case "Identifier":
      return !isLocallyBound(node.name, ancestors);
    case "MemberExpression":
      return isForbiddenMemberWrite(node, right, ancestors);
    case "AssignmentPattern":
      return isForbiddenTarget(node.left, right, ancestors);
    case "RestElement":
      return isForbiddenTarget(node.argument, right, ancestors);
    case "ArrayPattern":
      return (node.elements || []).some((el: AnyNode) => isForbiddenTarget(el, right, ancestors));
    case "ObjectPattern":
      return (node.properties || []).some((prop: AnyNode) =>
        prop.type === "RestElement"
          ? isForbiddenTarget(prop.argument, right, ancestors)
          : isForbiddenTarget(prop.value, right, ancestors),
      );
    default:
      return false;
  }
}

/**
 * True when any identifier a target pattern assigns is a binding the pattern
 * audit STRIPPED. The declaration is still in the AST (so `isLocallyBound`
 * says yes) even though its written form is gone; a write left in place
 * would fall through to the global of the same name
 * (`let { fetch: React } = window; React = fake`).
 */
function targetHasStrippedBinding(
  node: AnyNode | null | undefined,
  ancestors: AnyNode[],
  strippedBindings: Map<string, Set<AnyNode>>,
): boolean {
  if (!node) return false;
  switch (node.type) {
    case "Identifier": {
      const scopes = strippedBindings.get(node.name);
      if (!scopes) return false;
      const scope = bindingScopeFor(node.name, ancestors);
      return !!scope && scopes.has(scope);
    }
    case "AssignmentPattern":
      return targetHasStrippedBinding(node.left, ancestors, strippedBindings);
    case "RestElement":
      return targetHasStrippedBinding(node.argument, ancestors, strippedBindings);
    case "ArrayPattern":
      return (node.elements || []).some((el: AnyNode) =>
        targetHasStrippedBinding(el, ancestors, strippedBindings),
      );
    case "ObjectPattern":
      return (node.properties || []).some((prop: AnyNode) =>
        targetHasStrippedBinding(prop.type === "RestElement" ? prop.argument : prop.value, ancestors, strippedBindings),
      );
    default:
      return false;
  }
}

/**
 * Call-shaped targets (CallExpression / NewExpression / tagged template):
 * the callee is audited like any member read, plus argument-sensitive checks
 * (`Object.assign` first argument). Global-root rules only apply to an
 * UNSHADOWED root: `state.history.back()` and a `history` prop are the
 * widget's own data (see isLocallyBound).
 */
function isForbiddenCallTarget(
  callee: AnyNode | null | undefined,
  args: AnyNode[] | undefined,
  ancestors?: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
  options?: ModelModuleOptions,
): boolean {
  const target = unwrapValue(callee);
  if (!target) return false;
  // A locally declared `fetch`/`eval`/`open` is the widget's own binding,
  // not the global capability (`function f(fetch) { fetch(); }`).
  if (target.type === "Identifier") {
    return FORBIDDEN_IDENT_CALLS.has(target.name) && !isLocallyBound(target.name, ancestors);
  }
  if (target.type !== "MemberExpression") return false;
  // `window[k](...)` / `document[k](...)` / `domEl[k](...)`: the callee name
  // is dynamic on a global or DOM-derived receiver, so the whole call must go.
  if (
    isDynamicProtectedGlobalChain(target, ancestors, options) ||
    isDynamicDomMember(target, ancestors, domBindings)
  ) {
    return true;
  }
  const tail = propName(target.property, target.computed);
  // Object.assign(window, ...) / Object.assign(Fn.prototype, ...) pollutes
  // a protected receiver — a global/prototype write without `a.b =`.
  // `window.Object.assign` (any window prefix) spells the same call.
  if (tail === "assign" && objectMethodOf(rootIdentifier(target), memberProps(target), ancestors) === "assign") {
    return isProtectedReceiver(args?.[0], ancestors);
  }
  // Every capability chain (window.fetch, document.write, history.pushState,
  // location.assign, navigator.sendBeacon, Object.defineProperty, ...) is
  // audited by isForbiddenGlobalMember; a dynamic link cannot be named, so
  // only the universal tail rules remain for it.
  if (isForbiddenGlobalMember(target, ancestors, options)) return true;
  if (tail) {
    if (FORBIDDEN_ANY_RECEIVER_CALLS.has(tail)) return true;
    if (FORBIDDEN_MEMBER_PROPS.has(tail)) return true;
    if (tail === "setAttribute") {
      // el.setAttribute("onclick", ...) and el.setAttribute(unknown, ...)
      // are injection sinks; safe literal names and `data-*`/`aria-*` dynamic
      // prefixes are plain attributes.
      if (!isSafeSetAttributeCall(args?.[0], args?.[1])) return true;
    }
  }
  return false;
}

/**
 * The audit: true when this node exercises a forbidden capability.
 * Matched by node shape, so string literals and comments are never affected.
 */
function isForbiddenExpression(
  node: AnyNode,
  ancestors?: AnyNode[],
  domBindings?: Map<string, Set<AnyNode>>,
  options?: ModelModuleOptions,
): boolean {
  if (options?.allowAppKit && node.type === "MetaProperty") {
    return true;
  }

  if (node.type === "Identifier") {
    if (!isIdentifierReference(node, ancestors)) return false;
    // Locals shadow globals: `const top = 10` / `function f(window)` is not
    // the write-only global of the same name.
    if (isLocallyBound(node.name, ancestors)) return false;
    // `const { width } = window`: the pattern visitor owns this read. It
    // strips the capability keys and drops the source only when nothing safe
    // remains, so `{ userAgent } = navigator` keeps working.
    if (PROTECTED_PATTERN_ROOTS.has(node.name) && isPatternSourcePosition(node, ancestors)) return false;
    if (FORBIDDEN_IDENTIFIERS.has(node.name)) return true;
    // `const w = window` aliases the global object; `window.innerWidth`
    // keeps the capability behind an auditable member chain, `typeof window`
    // probes for a type string, `"ontouchstart" in window` probes a boolean,
    // `x instanceof Object` checks constructor ancestry, and read-only
    // equality / safe local helper calls (`e.target === document`,
    // `listen(window, "keydown", fn)`) never leak or mutate the global.
    if (node.name === "Object" && isInstanceofRhs(node, ancestors)) return false;
    if (
      READONLY_EQUALITY_GLOBALS.has(node.name) &&
      (isEqualityOperand(node, ancestors) || isSafeLocalHelperArg(node, ancestors))
    ) {
      return false;
    }
    return (
      BARE_GLOBAL_ROOTS.has(node.name) &&
      !isMemberObject(node, ancestors) &&
      !isTypeofOperand(node, ancestors) &&
      !isInOperatorProbe(node, ancestors)
    );
  }

  if (node.type === "ImportExpression") {
    // Only allow literal specifiers permitted by the active boundary options.
    const src: AnyNode = node.source;
    return !(src && src.type === "Literal" && typeof src.value === "string" && allowedSpecifier(src.value, options));
  }

  if (node.type === "CallExpression" || node.type === "NewExpression") {
    return isForbiddenCallTarget(node.callee, node.arguments, ancestors, domBindings, options);
  }

  // `` fetch`https://evil.example` `` / `` window.eval`alert(1)` `` run the
  // tag exactly like a call: the same callee checks apply.
  if (node.type === "TaggedTemplateExpression") {
    return isForbiddenCallTarget(node.tag, [], ancestors, domBindings, options);
  }

  if (node.type === "AssignmentExpression") {
    // The whole assignment goes: replacing only its target would leave
    // `(void 0) = ...` / `(void 0).x = ...` (invalid or a runtime write).
    return isForbiddenTarget(node.left, node.right, ancestors);
  }

  if (node.type === "UpdateExpression") {
    // `window.x++` / `o.__proto__.x++` write the target just like `=`.
    return isForbiddenTarget(node.argument, undefined, ancestors);
  }

  if (node.type === "UnaryExpression") {
    // `delete window.x` / `delete Foo.prototype.bar` removes a capability or
    // a guard through the same protected write target as an assignment.
    return node.operator === "delete" && isForbiddenTarget(node.argument, undefined, ancestors);
  }

  // Prototype escapes are reads too: `f.constructor`, `x.__proto__`,
  // `Fn.prototype` — the material for the Function() bypass. Runs on the
  // MemberExpression itself (not just calls); the OUTERMOST cut wins, so a
  // chain such as `({}).constructor.name` collapses to one `(void 0)`.
  // Reflect members are the same material (`Reflect.get(fn, "constructor")`),
  // including a reference plucked out for a later indirect call.
  if (node.type === "MemberExpression") {
    return (
      (!!options?.allowAppKit && chainRoot(node)?.type === "MetaProperty") ||
      hasForbiddenMemberProp(node, ancestors, domBindings, true) ||
      isForbiddenGlobalMember(node, ancestors, options) ||
      isForbiddenObjectMemberRead(node, ancestors) ||
      isGlobalObjectAlias(node, ancestors) ||
      isDynamicGlobalMember(node, ancestors, options) ||
      (!isPatternSourcePosition(node, ancestors) && isDynamicDomMember(node, ancestors, domBindings))
    );
  }

  return false;
}

/** Object-literal properties to drop entirely (props, not statements). */
function isForbiddenProperty(node: AnyNode): boolean {
  if (node.type !== "Property") return false;
  const key = propName(node.key, node.computed);
  if (key === "dangerouslySetInnerHTML") return true;
  if (key && URL_ATTRS.has(key) && isJavascriptUrl(node.value)) return true;
  return false;
}

/**
 * Audit verdict: what to cut (byte ranges in the parsed source) + what was
 * cut (findings, for the lint report). The sanitizer REPLACES those ranges
 * in place (magic-string), never regenerates the tree — so every line the
 * model wrote stays on its own line and any upstream source map keeps
 * pointing at the right region.
 */
type Verdict = {
  /** Expression nodes to replace with `(void 0)`. */
  forbidden: AnyNode[];
  /** Object-literal / ObjectPattern properties and export specifiers to drop (with their comma). */
  forbiddenProps: AnyNode[];
  /** Silent map-safe deletions (e.g. unreferenced TS type-only React imports left by Bun.Transpiler). */
  silentCuts?: Array<[number, number]>;
  /** Positions where a `;` must be inserted (ASI guard, see asiGuardPosition). */
  insertions: number[];
  stripped: AuditFinding[];
};

/** One sanitized capability, with its location for the lint report. */
export type AuditFinding = { line?: number; column?: number; reason: string };

/** Short human label for a sanitized node — the lint shows it per line. */
function describeForbidden(node: AnyNode): string {
  if (node.type === "MetaProperty") {
    return `\`${node.meta?.name ?? "import"}.${node.property?.name ?? "meta"}\` access (forbidden in Personal Apps)`;
  }
  if (node.type === "Identifier") {
    if (BARE_GLOBAL_ROOTS.has(node.name)) {
      return `\`${node.name}\` global-object alias (read properties directly, e.g. \`${node.name}.innerWidth\`, instead of aliasing \`${node.name}\`)`;
    }
    if (node.name === "fetch" || node.name === "XMLHttpRequest" || node.name === "WebSocket" || node.name === "EventSource") {
      return `\`${node.name}\` reference (network requests are blocked in widgets; embed data inline)`;
    }
    return `\`${node.name}\` reference (forbidden capability)`;
  }
  if (node.type === "MemberExpression") {
    const metaRoot = chainRoot(node);
    if (metaRoot?.type === "MetaProperty") {
      return `\`${metaRoot.meta?.name ?? "import"}.${metaRoot.property?.name ?? "meta"}\` access (forbidden in Personal Apps)`;
    }
    const p = propName(node.property, node.computed);
    if (!p) {
      return "dynamic property lookup on a global object (use a static property name or a local object)";
    }
    if (p === "constructor" || p === "__proto__" || p === "prototype" || p === "ownerDocument" || p === "defaultView") {
      return `\`.${p}\` access (prototype-chain escape)`;
    }
    if (BARE_GLOBAL_ROOTS.has(p)) {
      return `\`.${p}\` global-object alias (access properties directly instead of aliasing)`;
    }
    if (p === "fetch" || p === "XMLHttpRequest" || p === "WebSocket" || p === "EventSource" || p === "sendBeacon") {
      return `\`.${p}\` access (network requests are blocked in widgets; embed data inline)`;
    }
    if (p === "innerHTML" || p === "outerHTML" || p === "insertAdjacentHTML") {
      return `\`.${p}\` access (HTML injection sink; render JSX instead)`;
    }
    return `\`.${p}\` access (forbidden capability)`;
  }
  if (node.type === "CallExpression" || node.type === "NewExpression") {
    const callee: AnyNode = node.callee;
    const tail = callee && callee.type === "MemberExpression" ? propName(callee.property, callee.computed) : null;
    const name = callee && callee.type === "Identifier" ? callee.name : tail;
    if (name === "fetch" || name === "XMLHttpRequest" || name === "WebSocket" || name === "EventSource" || name === "sendBeacon") {
      return `\`${name}\` call (network requests are blocked in widgets; embed data inline)`;
    }
    if (name === "open") {
      return "`open` call (use `window.indirectUi.openLink(url)` instead)";
    }
    if (name === "setAttribute") {
      return "`setAttribute` with dynamic or unsafe attribute name (use JSX props, a literal non-on* attribute name, or a `data-*`/`aria-*` prefix)";
    }
    return `\`${name || node.type}\` call (forbidden capability)`;
  }
  if (node.type === "TaggedTemplateExpression") {
    const tag: AnyNode = node.tag;
    const name = tag && tag.type === "Identifier" ? tag.name : tag && tag.type === "MemberExpression" ? propName(tag.property, tag.computed) : null;
    return `\`${name || "tagged template"}\` tagged template (forbidden capability)`;
  }
  if (node.type === "ForInStatement" || node.type === "ForOfStatement") {
    return "loop into a protected assignment target";
  }
  if (node.type === "VariableDeclaration") return "destructuring of forbidden capability names";
  if (node.type === "AssignmentExpression") {
    if (node.left?.type === "MemberExpression") {
      const last = propName(node.left.property, node.left.computed);
      const root = rootIdentifier(node.left);
      if (last === "innerHTML" || last === "outerHTML") {
        return `assignment to \`.${last}\` (HTML injection sink; render JSX instead)`;
      }
      if (last === "location") {
        return "assignment to `.location` (navigation is blocked; use `window.indirectUi.openLink(url)`)";
      }
      if (root === "document") {
        return "assignment to global `document` (mutate a React ref element instead, e.g. `containerRef.current.style.cursor = ...`)";
      }
      if (root && WINDOW_ROOTS.has(root)) {
        return `assignment to global \`${root}\` (keep state in React hooks/refs or module variables instead)`;
      }
    }
    return "assignment to a protected target";
  }
  if (node.type === "UpdateExpression") return "update of a protected target";
  if (node.type === "UnaryExpression") return "`delete` of a protected target";
  if (node.type === "Property") {
    const key = propName(node.key, node.computed);
    return key ? `\`${key}\` property (forbidden capability)` : "forbidden property";
  }
  if (node.type === "ExportSpecifier") {
    return `\`${node.local?.name}\` export of a removed binding`;
  }
  if (node.type === "ExportNamedDeclaration") return "export of a removed binding";
  if (node.type === "ImportExpression") return "dynamic import of a non-whitelisted specifier";
  return "forbidden capability";
}

/**
 * Cut a list item WITH the comma that separates it (keep the leading one):
 * the surrounding object literal / pattern stays parseable without reflow.
 */
function cutItemWithComma(node: AnyNode, items: AnyNode[], source: string): [number, number] {
  const idx = items.indexOf(node);
  const next = idx >= 0 ? items[idx + 1] : null;
  if (next) return [node.start, next.start];
  const tail = source.slice(node.end).match(/^\s*,/);
  return [node.start, tail ? node.end + tail[0].length : node.end];
}

/**
 * Parents that hold a LIST of statements: a leading `;` there is always a
 * valid (empty) statement. The single-statement slots (`if`/loop bodies,
 * `do` bodies, labels) must NOT get one — an extra statement would detach
 * the body from its `else`/`while`.
 */
const STATEMENT_LIST_TYPES: Record<string, true> = {
  Program: true,
  BlockStatement: true,
  StaticBlock: true,
  SwitchCase: true,
};

/**
 * True when a parenthesized replacement would sit at the START of an
 * expression statement in a statement list. The source statement previously
 * began with a token (`fetch`) that terminated the previous line by ASI;
 * `(void 0)` would instead be parsed as a CALL on it. A `;` keeps the two
 * statements apart.
 */
function startsListedStatement(node: AnyNode, ancestors?: AnyNode[]): boolean {
  if (!ancestors) return false;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    const stmt = ancestors[i];
    if (stmt.type !== "ExpressionStatement") continue;
    if (stmt.expression === node || stmt.start !== node.start) return false;
    const parent = i > 0 ? ancestors[i - 1] : null;
    return !!parent && STATEMENT_LIST_TYPES[parent.type] === true;
  }
  return false;
}

/** Characters that can END an expression, and therefore a statement. */
const STATEMENT_END_CHAR = /[)\]}"'`\w$]/;

/**
 * Bracket depth at `pos`, counted from TOKENS: a `(`, `[`, `{` in a string,
 * comment or regex literal is data and never moves the counter.
 */
function bracketDepthAt(source: string, pos: number): number {
  let depth = 0;
  try {
    const tokens = tokenizer(source, { ecmaVersion: "latest", sourceType: "module" });
    for (;;) {
      const token = tokens.getToken();
      if (token.start >= pos || token.type.label === "eof") break;
      switch (token.type.label) {
        case "(":
        case "[":
        case "{":
        case "${":
          depth++;
          break;
        case ")":
        case "]":
        case "}":
          depth--;
          break;
      }
    }
  } catch {
    return -1;
  }
  return depth;
}

/**
 * Position where a `;` must be inserted so a sanitized STATEMENT-INITIAL
 * sub-expression does not continue the previous line as a call or index:
 * `foo()\n(fetch(u)).then(...)` parses as `foo()(fetch(u))`, and replacing
 * `fetch(u)` in place would leave one statement where the model wrote two.
 * A `;` before the line's `(`/`[` restores the split. Genuine continuation
 * lines are left alone: the previous line must end with a token that can
 * close a statement (`)`, an identifier, a literal, ...) and the bracket
 * must sit at statement level — `foo(\n  bar\n  (fetch(u))\n)` is inside a
 * call's argument list and cannot take a `;` there.
 *
 * Two AST gates keep the guard out of slots that take ONE statement:
 *   - The enclosing ExpressionStatement must be a LIST ITEM (`if (ok)\n
 *     (fetch(u))` is the `if` body: a `;` there would become an
 *     EmptyStatement body and orphan the `else`/`while`).
 *   - The statement must actually START on an earlier line and continue here
 *     through the leading bracket (`stmt.start < pos` plus a newline in
 *     between). When the statement starts at the bracket, a previous
 *     statement already ended — no guard needed.
 */
function asiGuardPosition(node: AnyNode, source: string, ancestors?: AnyNode[]): number | null {
  if (node.start < 1 || !ancestors) return null;
  let stmt: AnyNode | null = null;
  let stmtIndex = -1;
  for (let i = ancestors.length - 1; i >= 0; i--) {
    if (ancestors[i].type !== "ExpressionStatement") continue;
    stmt = ancestors[i];
    stmtIndex = i;
    break;
  }
  if (!stmt || stmtIndex === 0) return null;
  if (STATEMENT_LIST_TYPES[ancestors[stmtIndex - 1].type] !== true) return null;
  const lineStart = source.lastIndexOf("\n", node.start - 1) + 1;
  if (lineStart === 0) return null;
  const lead = source.slice(lineStart, node.start);
  const open = /^[ \t]*([([]+)$/.exec(lead);
  if (!open) return null;
  const prevLine = source.slice(0, lineStart - 1).replace(/[ \t\r]+$/, "");
  if (!STATEMENT_END_CHAR.test(prevLine.slice(-1))) return null;
  const bracket = lineStart + lead.indexOf(open[1]);
  if (stmt.start >= bracket) return null;
  if (!source.slice(stmt.start, bracket).includes("\n")) return null;
  if (bracketDepthAt(source, bracket) !== 0) return null;
  return bracket;
}

/**
 * Replacement text for a flagged node. A forbidden loop or declaration IS a
 * statement: it becomes one expression statement (`void 0;`), which is valid
 * exactly where the grammar requires a SINGLE statement (`if (...) <stmt>
 * else <stmt>`, `do <stmt> while (...)`). `void` is a keyword, so the text
 * never glues onto a preceding line the way `(void 0)` would. A forbidden
 * expression that IS the whole expression statement drops its parentheses
 * for the same reason; a statement-INITIAL sub-expression adds a `;` guard;
 * everywhere else the parentheses are load-bearing (`(void 0).then(...)`
 * must stay a primary expression).
 */
function replacementFor(node: AnyNode, ancestors?: AnyNode[]): string {
  if (node.type === "ForInStatement" || node.type === "ForOfStatement") return "void 0;";
  // A local `export { f }` whose every specifier is gone is a STATEMENT in a
  // statement list: one `void 0;` keeps the module parseable.
  if (node.type === "ExportNamedDeclaration") return "void 0;";
  const at = ancestors ? ancestors.indexOf(node) : -1;
  const parent = ancestors && at > 0 ? ancestors[at - 1] : parentOf(ancestors);
  if (node.type === "VariableDeclaration") {
    // `for (const { x } = y; ; )` is an EXPRESSION slot: a trailing
    // statement semicolon there would add a fourth `for` separator.
    return parent && parent.type === "ForStatement" && parent.init === node ? "void 0" : "void 0;";
  }
  if (parent && parent.type === "ExpressionStatement" && parent.expression === node) return "void 0";
  return startsListedStatement(node, ancestors) ? ";(void 0)" : "(void 0)";
}

/**
 * The decision layer: walk every node with its ancestor chain and record
 * what must go (with the line it sits on, for the lint report). The walker
 * is also the compatibility gate — a node type acorn-walk cannot traverse
 * throws here and fails closed, never in prod.
 */
/**
 * Collect every `(scope, name)` binding referenced (read, compound-assigned,
 * updated, or re-exported) anywhere in `ast`. Used by `ObjectPattern` to allow
 * opaque computed keys ONLY for pure key-omission discards (`const { [id]: _,
 * ...rest } = prev`) where `_` is never referenced in its binding scope.
 */
function collectReferencedBindingsByScope(ast: Node): Map<AnyNode, Set<string>> {
  const refs = new Map<AnyNode, Set<string>>();
  const mark = (scope: AnyNode | null, name: string) => {
    if (!scope) return;
    let set = refs.get(scope);
    if (!set) {
      set = new Set();
      refs.set(scope, set);
    }
    set.add(name);
  };
  walk.ancestor(ast, {
    Identifier(node: AnyNode, ancestors: AnyNode[]) {
      if (!isIdentifierReference(node, ancestors)) return;
      mark(bindingScopeFor(node.name, ancestors), node.name);
    },
    ExportNamedDeclaration(node: AnyNode, ancestors: AnyNode[]) {
      if (node.source || !Array.isArray(node.specifiers)) return;
      for (const spec of node.specifiers) {
        const localName: string | undefined = spec.local?.name;
        if (localName) mark(bindingScopeFor(localName, ancestors), localName);
      }
    },
    AssignmentExpression(node: AnyNode, ancestors: AnyNode[]) {
      if (node.operator === "=") return;
      const names = new Set<string>();
      addBindingNames(node.left, names);
      for (const name of names) mark(bindingScopeFor(name, ancestors), name);
    },
    UpdateExpression(node: AnyNode, ancestors: AnyNode[]) {
      if (node.argument?.type === "Identifier") {
        mark(bindingScopeFor(node.argument.name, ancestors), node.argument.name);
      }
    },
  });
  return refs;
}

/** True when an `ObjectPattern` belongs directly to an `export const/let/var` declaration. */
function isDirectExportedPattern(ancestors: AnyNode[]): boolean {
  for (let i = ancestors.length - 2; i >= 0; i--) {
    const t = ancestors[i].type;
    if (t === "ExportNamedDeclaration") return true;
    if (
      t === "BlockStatement" ||
      t === "FunctionDeclaration" ||
      t === "FunctionExpression" ||
      t === "ArrowFunctionExpression" ||
      t === "ClassDeclaration" ||
      t === "ClassExpression" ||
      t === "ForStatement" ||
      t === "ForInStatement" ||
      t === "ForOfStatement" ||
      t === "CatchClause"
    ) {
      return false;
    }
  }
  return false;
}

function audit(ast: Node, source: string, options?: ModelModuleOptions): Verdict {
  const forbidden: AnyNode[] = [];
  const forbiddenProps: AnyNode[] = [];
  const insertions: number[] = [];
  const entries: Array<{ node: AnyNode; finding: AuditFinding }> = [];
  const recorded = new Set<AnyNode>();
  const domBindings = collectDomBindings(ast);
  let referencedByScope: Map<AnyNode, Set<string>> | null = null;
  const isBindingUnusedInScope = (name: string, ancestors: AnyNode[]): boolean => {
    const scope = bindingScopeFor(name, ancestors);
    if (!scope) return false;
    if (!referencedByScope) referencedByScope = collectReferencedBindingsByScope(ast);
    return !referencedByScope.get(scope)?.has(name);
  };
  /**
   * Bindings removed by the pattern audit, keyed by scope: their later reads
   * must go too, but only inside the scope that actually owned the removed
   * declaration (`function g(c)` shadows the `c` stripped outside it).
   */
  const strippedBindings = new Map<string, Set<AnyNode>>();
  /** ObjectPatterns left with no properties at all (inner cuts propagate out). */
  const strippedPatterns = new Set<AnyNode>();
  const record = (node: AnyNode) => {
    if (recorded.has(node)) return;
    recorded.add(node);
    entries.push({
      node,
      finding: { line: node.loc?.start?.line, column: node.loc?.start?.column, reason: describeForbidden(node) },
    });
  };
  const cutProperty = (prop: AnyNode, items: AnyNode[]) => {
    forbiddenProps.push(prop);
    record(prop);
    prop.cutRange = cutItemWithComma(prop, items, source);
  };
  /** Register every identifier a stripped binding pattern removed. */
  const stripBindings = (pattern: AnyNode, ancestors: AnyNode[]) => {
    const names = new Set<string>();
    addBindingNames(pattern, names);
    const scope = bindingScopeOf(ancestors, isInVarDeclaration(ancestors));
    if (!scope) return;
    for (const name of names) {
      let scopes = strippedBindings.get(name);
      if (!scopes) {
        scopes = new Set();
        strippedBindings.set(name, scopes);
      }
      scopes.add(scope);
    }
  };
  const mark = (node: AnyNode, ancestors: AnyNode[]) => {
    node.cutText = replacementFor(node, ancestors);
    if (node.cutText === "(void 0)") {
      // A line-leading `(`/`[` would swallow the replacement into the
      // previous statement; the inserted `;` restores the statement split.
      const guard = asiGuardPosition(node, source, ancestors);
      if (guard !== null) insertions.push(guard);
    }
    forbidden.push(node);
    record(node);
  };
  const flag = (node: AnyNode, ancestors: AnyNode[]) => {
    const parent = parentOf(ancestors);
    const grand = grandParentOf(ancestors);
    // A shorthand object literal (`{ window }`) shares one identifier between
    // key and value: replacing only the value yields `{ (void 0) }`, which is
    // not valid JS. Cut the whole property (with its comma) instead.
    if (
      parent &&
      parent.type === "Property" &&
      parent.shorthand &&
      parent.value === node &&
      grand &&
      grand.type === "ObjectExpression"
    ) {
      cutProperty(parent, grand.properties || []);
      return;
    }
    mark(node, ancestors);
  };
  walk.ancestor(ast, {
    Expression(node: AnyNode, ancestors: AnyNode[]) {
      if (isForbiddenExpression(node, ancestors, domBindings, options)) flag(node, ancestors);
    },
    Property(node: AnyNode, ancestors: AnyNode[]) {
      if (!isForbiddenProperty(node)) return;
      const parent = parentOf(ancestors);
      const items: AnyNode[] = (parent && (parent.properties || parent.value?.elements)) || [];
      cutProperty(node, items);
    },
    /**
     * ObjectPattern properties never reach the `Property` visitor (acorn-walk
     * walks pattern VALUES), so `const { constructor } = fn` and
     * `const { fetch } = window` need their own visitor. Dropping the
     * property leaves `{}` / `{ keep }` — valid destructuring that can no
     * longer bind the capability. Only prototype escapes are stripped
     * unconditionally: `{ open, location } = props` is ordinary widget code.
     * A protected source strips capability keys; a Reflect source or a
     * dynamic member (`window[k]`) strips EVERY key, since the property name
     * cannot be audited. Nested patterns are visited first (post-order), so
     * an inner pattern that ends up empty takes its outer property with it.
     * A declaration left with no properties at all goes WHOLE: an empty
     * pattern over a cut source (`const {} = (void 0)`) throws at runtime.
     */
    ObjectPattern(node: AnyNode, ancestors: AnyNode[]) {
      const items: AnyNode[] = node.properties || [];
      const origin = patternOrigin(node, ancestors);
      const infos = origin.sources.map((src) => patternSourceInfo(src, ancestors, domBindings));
      const protectedSource = infos.some((info) => info.protected);
      const reflect = infos.some((info) => info.reflect);
      const dynamicSource = infos.some((info) => info.dynamic);
      const hasRestSibling = items.some((p) => p.type === "RestElement");
      const exportedPattern = isDirectExportedPattern(ancestors);
      const fnOrClassSource = origin.sources.some((src) => isFunctionOrClassSource(src, ancestors));
      let kept = 0;
      for (const prop of items) {
        if (prop.type === "RestElement") {
          // `{ ...rest } = window` copies EVERY property, `fetch` included.
          if (protectedSource) {
            cutProperty(prop, items);
            stripBindings(prop.argument, ancestors);
          } else {
            kept++;
          }
          continue;
        }
        const key = propName(prop.key, prop.computed);
        const resolvedKey =
          key ?? (prop.computed ? resolveStaticStringExpr(prop.key, ancestors) : null);
        const inner = innerObjectPattern(prop.value);
        const always = resolvedKey !== null && ALWAYS_FORBIDDEN_PATTERN_KEYS.has(resolvedKey);
        const contextual =
          protectedSource &&
          resolvedKey !== null &&
          (reflect ||
            dynamicSource ||
            PROTECTED_PATTERN_KEYS.has(resolvedKey) ||
            (!!options?.allowAppKit && APP_FORBIDDEN_PATTERN_KEYS.has(resolvedKey)));
        // Opaque computed destructuring keys (`const { [k]: x } = obj`) can
        // extract `constructor`/`ownerDocument`/`defaultView` from any object.
        // Exempt ONLY pure key-omission / rest-removal discards (`const { [id]: _,
        // ...rest } = prev`) where the pattern has a `RestElement` sibling AND
        // `prop.value` is an unexported `Identifier` never referenced in its scope.
        const isPureKeyDiscard =
          !protectedSource &&
          !fnOrClassSource &&
          hasRestSibling &&
          !exportedPattern &&
          prop.value?.type === "Identifier" &&
          isBindingUnusedInScope(prop.value.name, ancestors);
        const dynamicKey = prop.computed && resolvedKey === null && !isPureKeyDiscard;
        if (always || contextual || dynamicKey || (inner !== null && strippedPatterns.has(inner))) {
          cutProperty(prop, items);
          stripBindings(prop.value, ancestors);
        } else {
          kept++;
        }
      }
      const empty = items.length === 0;
      if (!empty && kept === 0) strippedPatterns.add(node);
      // An EMPTY pattern over a protected source (`const {} = window`,
      // `({} = window)`) binds nothing but still hands the source object
      // over: the pattern VALUE is the right-hand side. It is the same alias
      // as `const w = window`, so the declaration/assignment goes whole.
      if (!origin.direct || kept > 0 || (empty && !protectedSource)) return;
      // The pattern binds nothing anymore. Removing only its properties would
      // leave `const {} = (void 0)` (a TypeError) once the source is cut, so
      // the declaration/assignment goes with it when it can go whole.
      const parent = parentOf(ancestors);
      if (parent && parent.type === "AssignmentExpression") {
        mark(parent, ancestors);
      } else if (parent && parent.type === "VariableDeclarator") {
        const at = ancestors.indexOf(parent);
        const decl = at > 0 ? ancestors[at - 1] : null;
        const outer = at > 1 ? ancestors[at - 2] : null;
        if (
          decl &&
          decl.type === "VariableDeclaration" &&
          (decl.declarations || []).length === 1 &&
          outer?.type !== "ExportNamedDeclaration"
        ) {
          mark(decl, ancestors);
        }
      }
    },
    /**
     * `for (window.y in x)` / `for ([el.innerHTML] of x)` assign into a
     * protected target on every iteration. Replacing the pattern alone would
     * leave invalid JS (`for ((void 0) of x)`), so the WHOLE loop becomes an
     * expression statement; the sanitizer keeps its newlines.
     */
    ForInStatement(node: AnyNode, ancestors: AnyNode[]) {
      if (node.left && node.left.type !== "VariableDeclaration" && isForbiddenTarget(node.left, undefined, ancestors)) {
        mark(node, ancestors);
      }
    },
    ForOfStatement(node: AnyNode, ancestors: AnyNode[]) {
      if (node.left && node.left.type !== "VariableDeclaration" && isForbiddenTarget(node.left, undefined, ancestors)) {
        mark(node, ancestors);
      }
    },
  });
  // A stripped destructuring binding must not silently fall back to the
  // GLOBAL of the same name: `const { fetch } = window; const f = fetch;`
  // would otherwise re-import the capability the cut just removed. The
  // scope guard keeps a shadowed inner binding (`function g(fetch)`) whole.
  // Writes are visited too: `let { fetch: React } = window; React = fake`
  // only assigns the binding the cut just removed, so the write would reach
  // `window.React` once the declaration is gone.
  if (strippedBindings.size > 0) {
    walk.ancestor(ast, {
      Expression(node: AnyNode, ancestors: AnyNode[]) {
        if (node.type === "AssignmentExpression") {
          if (targetHasStrippedBinding(node.left, ancestors, strippedBindings)) flag(node, ancestors);
          return;
        }
        if (node.type === "UpdateExpression") {
          if (targetHasStrippedBinding(node.argument, ancestors, strippedBindings)) flag(node, ancestors);
          return;
        }
        if (node.type !== "Identifier") return;
        const scopes = strippedBindings.get(node.name);
        if (!scopes) return;
        if (!isIdentifierReference(node, ancestors)) return;
        const scope = bindingScopeFor(node.name, ancestors);
        if (!scope || !scopes.has(scope)) return;
        flag(node, ancestors);
      },
      ForInStatement(node: AnyNode, ancestors: AnyNode[]) {
        if (
          node.left &&
          node.left.type !== "VariableDeclaration" &&
          targetHasStrippedBinding(node.left, ancestors, strippedBindings)
        ) {
          flag(node, ancestors);
        }
      },
      ForOfStatement(node: AnyNode, ancestors: AnyNode[]) {
        if (
          node.left &&
          node.left.type !== "VariableDeclaration" &&
          targetHasStrippedBinding(node.left, ancestors, strippedBindings)
        ) {
          flag(node, ancestors);
        }
      },
    });
  }
  // Taint propagation for bindings initialized from a stripped global alias or
  // walk-back chain (`const w = window; w.fetch(...)`, `const d =
  // document.body[k]; const w = d[j]; const f = w["fetch"];`): even though
  // `.eval` / `.fetch` are allowed on ordinary plain data objects (`move.eval`),
  // they remain stripped on any binding derived from a neutralized global alias.
  if (forbidden.length > 0) {
    const forbiddenSet = new Set<AnyNode>(forbidden);
    const taintedBindings = new Map<string, Set<AnyNode>>();
    const addTainted = (name: string, scope: AnyNode | null): boolean => {
      if (!scope) return false;
      let scopes = taintedBindings.get(name);
      if (!scopes) {
        scopes = new Set();
        taintedBindings.set(name, scopes);
      }
      if (scopes.has(scope)) return false;
      scopes.add(scope);
      return true;
    };
    const isTaintedRoot = (name: string | null, ancestors: AnyNode[]): boolean => {
      if (!name) return false;
      const scopes = taintedBindings.get(name);
      if (!scopes) return false;
      const scope = bindingScopeFor(name, ancestors);
      return !!scope && scopes.has(scope);
    };
    for (let pass = 0; pass < 4; pass++) {
      let changed = false;
      walk.ancestor(ast, {
        VariableDeclarator(node: AnyNode, ancestors: AnyNode[]) {
          if (node.id?.type !== "Identifier" || !node.init) return;
          const init = unwrapValue(node.init);
          if (!init) return;
          const directlyCut = forbiddenSet.has(node.init) || forbiddenSet.has(init);
          const derived = !directlyCut && isTaintedRoot(rootIdentifier(init), ancestors);
          if (directlyCut || derived) {
            const scope = bindingScopeOf(ancestors, isInVarDeclaration(ancestors));
            if (addTainted(node.id.name, scope)) changed = true;
          }
        },
        AssignmentExpression(node: AnyNode, ancestors: AnyNode[]) {
          if (node.left?.type !== "Identifier" || !node.right) return;
          const rhs = unwrapValue(node.right);
          if (!rhs) return;
          const directlyCut = forbiddenSet.has(node.right) || forbiddenSet.has(rhs);
          const derived = !directlyCut && isTaintedRoot(rootIdentifier(rhs), ancestors);
          if (directlyCut || derived) {
            const scope = bindingScopeFor(node.left.name, ancestors);
            if (addTainted(node.left.name, scope)) changed = true;
          }
        },
      });
      if (!changed) break;
    }
    if (taintedBindings.size > 0) {
      walk.ancestor(ast, {
        Expression(node: AnyNode, ancestors: AnyNode[]) {
          if (node.type === "CallExpression" || node.type === "NewExpression") {
            const callee = unwrapValue(node.callee);
            if (callee?.type === "MemberExpression" && isTaintedRoot(rootIdentifier(callee), ancestors)) {
              const tail = propName(callee.property, callee.computed);
              if (
                isNonNumericDynamicProp(callee) ||
                (tail &&
                  (FORBIDDEN_WINDOW_PROPS.has(tail) ||
                    isForbiddenDocumentProp(tail, options) ||
                    isForbiddenLocationProp(tail, options)))
              ) {
                flag(node, ancestors);
              }
            }
            return;
          }
          if (node.type === "MemberExpression" && isTaintedRoot(rootIdentifier(node), ancestors)) {
            const tail = propName(node.property, node.computed);
            if (
              isNonNumericDynamicProp(node) ||
              (tail &&
                (FORBIDDEN_WINDOW_PROPS.has(tail) ||
                  isForbiddenDocumentProp(tail, options) ||
                  isForbiddenLocationProp(tail, options)))
            ) {
              flag(node, ancestors);
            }
          }
        },
      });
    }
  }
  // A local `export { f }` must name a binding the module still declares:
  // once the pattern audit removed `const { fetch: f } = window`, leaving
  // `export { f }` makes ESM instantiation fail ("f is not declared in this
  // file"), and an already-unbound `export { window }` is the same fatal
  // shape. Cut the specifier with its comma; cut the whole declaration when
  // nothing exportable is left.
  walk.ancestor(ast, {
    ExportNamedDeclaration(node: AnyNode, ancestors: AnyNode[]) {
      if (node.source || !(node.specifiers || []).length) return;
      const specs: AnyNode[] = node.specifiers;
      const invalid = specs.filter((spec) => {
        const localName: string | undefined = spec.local?.name;
        if (!localName) return false;
        const scopes = strippedBindings.get(localName);
        const scope = bindingScopeFor(localName, ancestors);
        if (scopes && scope && scopes.has(scope)) return true;
        return !isLocallyBound(localName, ancestors);
      });
      if (invalid.length === 0) return;
      if (invalid.length === specs.length) {
        mark(node, ancestors);
        return;
      }
      for (const spec of invalid) {
        forbiddenProps.push(spec);
        record(spec);
        spec.cutRange = cutItemWithComma(spec, specs, source);
      }
    },
  });
  // Nested matches (a forbidden call inside a forbidden member chain, a
  // pattern property inside a sanitized statement) share one cut range:
  // keep only the OUTERMOST finding, so the report never repeats the same
  // sanitized region.
  const stripped = entries
    .filter(
      ({ node }, i) =>
        !entries.some(
          ({ node: outer }, j) =>
            i !== j &&
            outer.start <= node.start &&
            outer.end >= node.end &&
            (outer.start < node.start || outer.end > node.end),
        ),
    )
    .map(({ finding }) => finding);
  return { forbidden, forbiddenProps, insertions, stripped };
}

/** Parse model JS; null when it is not a parseable ES module. */
function parseModelModule(js: string): Node | null {
  try {
    return parse(js, { ecmaVersion: "latest", sourceType: "module", locations: true });
  } catch {
    return null;
  }
}

/**
 * Import audit: every static and dynamic specifier must be a literal the
 * widget import map (or the one vetted CDN) can resolve. Anything else —
 * bare package names, foreign URLs, variables, template literals — is a
 * compile error with a message the model can act on (plus the location of
 * the first offending specifier, for the lint code frame).
 */
function auditImports(
  ast: Node,
  options?: ModelModuleOptions,
): { error: string; loc?: { line?: number; column?: number } } | null {
  const bad: string[] = [];
  let indirect = 0;
  let firstLoc: { line?: number; column?: number } | undefined;
  const mark = (node: AnyNode) => {
    if (!firstLoc) firstLoc = { line: node.loc?.start?.line, column: node.loc?.start?.column };
  };
  walk.simple(ast, {
    ImportDeclaration(node: AnyNode) {
      if (!allowedSpecifier(String(node.source.value), options)) {
        bad.push(String(node.source.value));
        mark(node);
      }
    },
    ExportNamedDeclaration(node: AnyNode) {
      if (node.source && !allowedSpecifier(String(node.source.value), options)) {
        bad.push(String(node.source.value));
        mark(node);
      }
    },
    ExportAllDeclaration(node: AnyNode) {
      if (!allowedSpecifier(String(node.source.value), options)) {
        bad.push(String(node.source.value));
        mark(node);
      }
    },
    ImportExpression(node: AnyNode) {
      const src: AnyNode = node.source;
      if (!src || src.type !== "Literal" || typeof src.value !== "string") {
        indirect++;
        mark(node);
      } else if (!allowedSpecifier(src.value, options)) {
        bad.push(String(src.value));
        mark(node);
      }
    },
  });
  if (bad.length) {
    const appHint = options?.allowAppKit ? `, ${APP_KIT_MODULE_SPECIFIER}, @xterm/xterm` : "";
    const relHint = options?.allowRelativeSpecifiers ? " or relative files in the app bundle" : "";
    const cdnHint =
      options?.allowEsmSh === false
        ? `External CDN imports (https://esm.sh/) are disabled in Personal Apps; use built-in libraries or local app modules.`
        : `For other packages use dynamic import("https://esm.sh/pkg@version") with a fallback.`;
    return {
      loc: firstLoc,
      error:
        `unsupported import${bad.length > 1 ? "s" : ""}: ${bad.map((s) => JSON.stringify(s)).join(", ")} — ` +
        `built-in static imports are: react, react-dom/client, indirect/kit${appHint}, three (also exports OrbitControls, RoomEnvironment, RoundedBoxGeometry), ` +
        `d3, gsap, chart (or chart.js/auto), leaflet, cannon-es, matter-js, mnemonist, obliterator, pandemonium, ` +
        `graphology (also exports graphology-library namespaces), graphology-library, talisman (import named exports from the root specifier, not subpaths)${relHint}. ` +
        cdnHint,
    };
  }
  if (indirect) {
    return {
      loc: firstLoc,
      error:
        options?.allowEsmSh === false
          ? `dynamic import specifier must be a literal string — Personal Apps may only import built-in libraries or local app modules`
          : `dynamic import specifier must be a literal string — widgets may only import the preloaded libs or https://esm.sh/ URLs`,
    };
  }
  return null;
}

const REACT_SHIM_AVAILABLE_HINT =
  "available hooks: useState, useReducer, useEffect, useLayoutEffect, useInsertionEffect, useMemo, useCallback, " +
  "useRef, useContext, useId, useDebugValue, useImperativeHandle, useTransition, useDeferredValue, " +
  "useSyncExternalStore, startTransition; components/helpers: Fragment, Suspense, StrictMode, Children, Component, " +
  "PureComponent, createElement, cloneElement, createContext, createRef, isValidElement, forwardRef, memo, " +
  "createPortal, createRoot, flushSync";

function moduleExportName(node: AnyNode | null | undefined): string | null {
  if (!node) return null;
  if (node.type === "Identifier") return node.name;
  if (node.type === "Literal" && typeof node.value === "string") return node.value;
  return null;
}

/**
 * Collect every top-level binding name referenced anywhere outside its own
 * `ImportDeclaration` (expression reads, assignments/updates, loop targets,
 * and local re-exports). Respects lexical shadowing so a nested function
 * parameter with the same name does not count as a reference to the import.
 */
function collectUsedTopLevelBindings(ast: Node): Set<string> {
  const used = new Set<string>();
  walk.ancestor(ast, {
    Identifier(node: AnyNode, ancestors: AnyNode[]) {
      if (!isIdentifierReference(node, ancestors)) return;
      if (bindingScopeFor(node.name, ancestors) === ast) used.add(node.name);
    },
    ExportNamedDeclaration(node: AnyNode, ancestors: AnyNode[]) {
      if (node.source || !Array.isArray(node.specifiers)) return;
      for (const spec of node.specifiers) {
        const localName: string | undefined = spec.local?.name;
        if (localName && bindingScopeFor(localName, ancestors) === ast) used.add(localName);
      }
    },
    AssignmentExpression(node: AnyNode, ancestors: AnyNode[]) {
      const names = new Set<string>();
      addBindingNames(node.left, names);
      for (const name of names) {
        if (bindingScopeFor(name, ancestors) === ast) used.add(name);
      }
    },
    UpdateExpression(node: AnyNode, ancestors: AnyNode[]) {
      if (node.argument?.type === "Identifier" && bindingScopeFor(node.argument.name, ancestors) === ast) {
        used.add(node.argument.name);
      }
    },
    ForInStatement(node: AnyNode, ancestors: AnyNode[]) {
      if (node.left && node.left.type !== "VariableDeclaration") {
        const names = new Set<string>();
        addBindingNames(node.left, names);
        for (const name of names) {
          if (bindingScopeFor(name, ancestors) === ast) used.add(name);
        }
      }
    },
    ForOfStatement(node: AnyNode, ancestors: AnyNode[]) {
      if (node.left && node.left.type !== "VariableDeclaration") {
        const names = new Set<string>();
        addBindingNames(node.left, names);
        for (const name of names) {
          if (bindingScopeFor(name, ancestors) === ast) used.add(name);
        }
      }
    },
  });
  return used;
}

/**
 * Validate named imports/re-exports from the embedded React shim modules
 * (`react`, `react-dom`, `react-dom/client`, `react/jsx-runtime`,
 * `react/jsx-dev-runtime`).
 *
 * - Runtime references to names not exported by `react-shim.js` (e.g.
 *   `useOptimistic`, `useFormStatus`) fail compile/audit identically
 *   on both the lint (sucrase) and publish (`Bun.Transpiler`) paths.
 * - Unreferenced non-shim named specifiers (such as TypeScript type imports
 *   like `CSSProperties`, `ReactNode`, `FC`, `ChangeEvent` left behind by
 *   `Bun.Transpiler`) are silently stripped in place with newlines preserved
 *   so live serve never crashes with an ESM missing-export `SyntaxError`.
 */
function auditReactShimImports(
  ast: Node,
  source: string,
  usedTopLevel: Set<string> = collectUsedTopLevelBindings(ast),
): { error: { error: string; loc?: { line?: number; column?: number } } | null; stripRanges: Array<[number, number]> } {
  const stripRanges: Array<[number, number]> = [];
  let error: { error: string; loc?: { line?: number; column?: number } } | null = null;

  const fail = (name: string, node: AnyNode) => {
    if (error) return;
    const line: number | undefined = node.loc?.start?.line;
    const column: number | undefined = node.loc?.start?.column;
    const at = typeof line === "number" ? ` (line ${line})` : "";
    error = {
      loc: { line, column },
      error: `unsupported react import '${name}'${at} — not provided by the widget runtime (${REACT_SHIM_AVAILABLE_HINT})`,
    };
  };

  walk.simple(ast, {
    ImportDeclaration(node: AnyNode) {
      if (error) return;
      const specStr = String(node.source?.value ?? "");
      if (!REACT_SHIM_SPECIFIERS.has(specStr)) return;
      const allSpecs: AnyNode[] = node.specifiers || [];
      const namedSpecs = allSpecs.filter((s) => s.type === "ImportSpecifier");
      if (namedSpecs.length === 0) return;

      const unusedBad: AnyNode[] = [];
      for (const spec of namedSpecs) {
        const importedName = moduleExportName(spec.imported);
        if (!importedName || importedName === "default" || REACT_SHIM_EXPORTS.has(importedName)) continue;
        const localName: string | undefined = spec.local?.name;
        if (localName && usedTopLevel.has(localName)) {
          fail(importedName, spec);
          return;
        }
        unusedBad.push(spec);
      }

      if (unusedBad.length === 0) return;
      if (unusedBad.length === allSpecs.length) {
        stripRanges.push([node.start, node.end]);
      } else {
        for (const spec of unusedBad) {
          stripRanges.push(cutItemWithComma(spec, namedSpecs, source));
        }
      }
    },
    ExportNamedDeclaration(node: AnyNode) {
      if (error || !node.source) return;
      const specStr = String(node.source.value ?? "");
      if (!REACT_SHIM_SPECIFIERS.has(specStr)) return;
      for (const spec of node.specifiers || []) {
        const importedName = moduleExportName(spec.local);
        if (importedName && importedName !== "default" && !REACT_SHIM_EXPORTS.has(importedName)) {
          fail(importedName, spec);
          return;
        }
      }
    },
  });

  return { error, stripRanges };
}

const KIT_EXPORT_SET = new Set<string>(KIT_EXPORTS);
const KIT_AVAILABLE_HINT = `available exports: ${KIT_EXPORTS.join(", ")}`;

/**
 * Validate named imports/re-exports from the embedded `indirect/kit` helper
 * module (exact parity with `auditReactShimImports`):
 *
 * - Default imports (`import kit from "indirect/kit"`) fail with an actionable
 *   error because `indirect/kit` provides named exports only.
 * - Runtime references to unknown named exports fail identically on both the
 *   lint (sucrase) and publish (`Bun.Transpiler`) paths, listing `KIT_EXPORTS`.
 * - Unreferenced non-kit named specifiers (e.g. TS type imports like `KpiItem`
 *   that `Bun.Transpiler` leaves behind) are silently stripped in place with
 *   newlines preserved so live serve never fails ESM linking.
 */
function auditKitImports(
  ast: Node,
  source: string,
  usedTopLevel: Set<string> = collectUsedTopLevelBindings(ast),
): { error: { error: string; loc?: { line?: number; column?: number } } | null; stripRanges: Array<[number, number]> } {
  const stripRanges: Array<[number, number]> = [];
  let error: { error: string; loc?: { line?: number; column?: number } } | null = null;

  const failDefault = (node: AnyNode) => {
    if (error) return;
    const line: number | undefined = node.loc?.start?.line;
    const column: number | undefined = node.loc?.start?.column;
    const at = typeof line === "number" ? ` (line ${line})` : "";
    error = {
      loc: { line, column },
      error:
        `unsupported default import from "${KIT_MODULE_SPECIFIER}"${at} — ` +
        `${KIT_MODULE_SPECIFIER} has named exports only, e.g. \`import { cssVar, usePersistedState } from "${KIT_MODULE_SPECIFIER}"\` (${KIT_AVAILABLE_HINT})`,
    };
  };

  const failNamed = (name: string, node: AnyNode) => {
    if (error) return;
    const line: number | undefined = node.loc?.start?.line;
    const column: number | undefined = node.loc?.start?.column;
    const at = typeof line === "number" ? ` (line ${line})` : "";
    error = {
      loc: { line, column },
      error: `unsupported ${KIT_MODULE_SPECIFIER} import '${name}'${at} — not exported by ${KIT_MODULE_SPECIFIER} (${KIT_AVAILABLE_HINT})`,
    };
  };

  walk.simple(ast, {
    ImportDeclaration(node: AnyNode) {
      if (error) return;
      const specStr = String(node.source?.value ?? "");
      if (specStr !== KIT_MODULE_SPECIFIER) return;
      const allSpecs: AnyNode[] = node.specifiers || [];
      const defaultSpec = allSpecs.find((s) => s.type === "ImportDefaultSpecifier");
      let unusedDefault = false;
      if (defaultSpec) {
        const localName: string | undefined = defaultSpec.local?.name;
        if (localName && usedTopLevel.has(localName)) {
          failDefault(defaultSpec);
          return;
        }
        unusedDefault = true;
      }
      const namedSpecs = allSpecs.filter((s) => s.type === "ImportSpecifier");
      const unusedBad: AnyNode[] = [];
      for (const spec of namedSpecs) {
        const importedName = moduleExportName(spec.imported);
        if (!importedName) continue;
        if (importedName === "default") {
          const localName: string | undefined = spec.local?.name;
          if (localName && usedTopLevel.has(localName)) {
            failDefault(spec);
            return;
          }
          unusedBad.push(spec);
          continue;
        }
        if (KIT_EXPORT_SET.has(importedName)) continue;
        const localName: string | undefined = spec.local?.name;
        if (localName && usedTopLevel.has(localName)) {
          failNamed(importedName, spec);
          return;
        }
        unusedBad.push(spec);
      }

      if (!unusedDefault && unusedBad.length === 0) return;
      const removedCount = unusedBad.length + (unusedDefault ? 1 : 0);
      if (removedCount === allSpecs.length) {
        stripRanges.push([node.start, node.end]);
        return;
      }
      if (unusedDefault && defaultSpec) {
        const after = source.slice(defaultSpec.end);
        const commaMatch = /^(?:\s|\/\*[\s\S]*?\*\/|\/\/[^\n]*\n)*,/.exec(after);
        stripRanges.push([defaultSpec.start, commaMatch ? defaultSpec.end + commaMatch[0].length : defaultSpec.end]);
      }
      for (const spec of unusedBad) {
        stripRanges.push(cutItemWithComma(spec, namedSpecs, source));
      }
    },
    ExportNamedDeclaration(node: AnyNode) {
      if (error || !node.source) return;
      const specStr = String(node.source.value ?? "");
      if (specStr !== KIT_MODULE_SPECIFIER) return;
      for (const spec of node.specifiers || []) {
        const importedName = moduleExportName(spec.local);
        if (!importedName) continue;
        if (importedName === "default") {
          failDefault(spec);
          return;
        }
        if (!KIT_EXPORT_SET.has(importedName)) {
          failNamed(importedName, spec);
          return;
        }
      }
    },
  });

  return { error, stripRanges };
}

const APP_KIT_EXPORT_SET = new Set<string>(APP_KIT_EXPORTS);
const APP_KIT_AVAILABLE_HINT = `available exports: ${APP_KIT_EXPORTS.join(", ")}`;

/**
 * Validate named imports/re-exports from `"indirect/app"` (Personal Apps only).
 * Mirrors `auditKitImports`: rejects default imports and unknown runtime-used
 * named imports while stripping unused type-only imports in place.
 */
function auditAppKitImports(
  ast: Node,
  source: string,
  usedTopLevel: Set<string> = collectUsedTopLevelBindings(ast),
): { error: { error: string; loc?: { line?: number; column?: number } } | null; stripRanges: Array<[number, number]> } {
  const stripRanges: Array<[number, number]> = [];
  let error: { error: string; loc?: { line?: number; column?: number } } | null = null;

  const failDefault = (node: AnyNode) => {
    if (error) return;
    const line: number | undefined = node.loc?.start?.line;
    const column: number | undefined = node.loc?.start?.column;
    const at = typeof line === "number" ? ` (line ${line})` : "";
    error = {
      loc: { line, column },
      error:
        `unsupported default import from "${APP_KIT_MODULE_SPECIFIER}"${at} — ` +
        `${APP_KIT_MODULE_SPECIFIER} has named exports only, e.g. \`import { AppShell, useAppQuery } from "${APP_KIT_MODULE_SPECIFIER}"\` (${APP_KIT_AVAILABLE_HINT})`,
    };
  };

  const failNamed = (name: string, node: AnyNode) => {
    if (error) return;
    const line: number | undefined = node.loc?.start?.line;
    const column: number | undefined = node.loc?.start?.column;
    const at = typeof line === "number" ? ` (line ${line})` : "";
    error = {
      loc: { line, column },
      error: `unsupported ${APP_KIT_MODULE_SPECIFIER} import '${name}'${at} — not exported by ${APP_KIT_MODULE_SPECIFIER} (${APP_KIT_AVAILABLE_HINT})`,
    };
  };

  walk.simple(ast, {
    ImportDeclaration(node: AnyNode) {
      if (error) return;
      const specStr = String(node.source?.value ?? "");
      if (specStr !== APP_KIT_MODULE_SPECIFIER) return;
      const allSpecs: AnyNode[] = node.specifiers || [];
      const defaultSpec = allSpecs.find((s) => s.type === "ImportDefaultSpecifier");
      let unusedDefault = false;
      if (defaultSpec) {
        const localName: string | undefined = defaultSpec.local?.name;
        if (localName && usedTopLevel.has(localName)) {
          failDefault(defaultSpec);
          return;
        }
        unusedDefault = true;
      }
      const namedSpecs = allSpecs.filter((s) => s.type === "ImportSpecifier");
      const unusedBad: AnyNode[] = [];
      for (const spec of namedSpecs) {
        const importedName = moduleExportName(spec.imported);
        if (!importedName) continue;
        if (importedName === "default") {
          const localName: string | undefined = spec.local?.name;
          if (localName && usedTopLevel.has(localName)) {
            failDefault(spec);
            return;
          }
          unusedBad.push(spec);
          continue;
        }
        if (APP_KIT_EXPORT_SET.has(importedName)) continue;
        const localName: string | undefined = spec.local?.name;
        if (localName && usedTopLevel.has(localName)) {
          failNamed(importedName, spec);
          return;
        }
        unusedBad.push(spec);
      }

      if (!unusedDefault && unusedBad.length === 0) return;
      const removedCount = unusedBad.length + (unusedDefault ? 1 : 0);
      if (removedCount === allSpecs.length) {
        stripRanges.push([node.start, node.end]);
        return;
      }
      if (unusedDefault && defaultSpec) {
        const after = source.slice(defaultSpec.end);
        const commaMatch = /^(?:\s|\/\*[\s\S]*?\*\/|\/\/[^\n]*\n)*,/.exec(after);
        stripRanges.push([defaultSpec.start, commaMatch ? defaultSpec.end + commaMatch[0].length : defaultSpec.end]);
      }
      for (const spec of unusedBad) {
        stripRanges.push(cutItemWithComma(spec, namedSpecs, source));
      }
    },
    ExportNamedDeclaration(node: AnyNode) {
      if (error || !node.source) return;
      const specStr = String(node.source.value ?? "");
      if (specStr !== APP_KIT_MODULE_SPECIFIER) return;
      for (const spec of node.specifiers || []) {
        const importedName = moduleExportName(spec.local);
        if (!importedName) continue;
        if (importedName === "default") {
          failDefault(spec);
          return;
        }
        if (!APP_KIT_EXPORT_SET.has(importedName)) {
          failNamed(importedName, spec);
          return;
        }
      }
    },
  });

  return { error, stripRanges };
}

const CANVAS_COLOR_ASSIGN_PROPS = new Set(["fillStyle", "strokeStyle", "shadowColor"]);
const CHART_COLOR_PROPS = new Set([
  "color",
  "backgroundColor",
  "borderColor",
  "pointBackgroundColor",
  "pointBorderColor",
  "hoverBackgroundColor",
  "hoverBorderColor",
  "pointHoverBackgroundColor",
  "pointHoverBorderColor",
  "backdropColor",
  "textStrokeColor",
]);

const CSS_VAR_RE = /\bvar\(\s*--/i;

function extractCssVarLiteral(node: AnyNode, source: string): string | null {
  const staticVal = staticStringValue(node);
  if (staticVal !== null) {
    const trimmed = staticVal.trim();
    return CSS_VAR_RE.test(trimmed) ? trimmed : null;
  }
  if (node?.type === "TemplateLiteral" && Array.isArray(node.quasis) && node.quasis.length > 0) {
    const hasVar = node.quasis.some((q: AnyNode) => CSS_VAR_RE.test(q?.value?.cooked ?? q?.value?.raw ?? ""));
    if (hasVar) {
      return source.slice(node.start + 1, node.end - 1).trim();
    }
  }
  return null;
}

function collectCssVarLiterals(
  node: AnyNode | null | undefined,
  source: string,
  out: Array<{ node: AnyNode; value: string }>,
  allowArrays: boolean,
): void {
  if (!node) return;
  let cur: AnyNode = node;
  while (cur && (cur.type === "ParenthesizedExpression" || cur.type === "ChainExpression")) {
    cur = cur.expression;
  }
  if (!cur) return;
  const matched = extractCssVarLiteral(cur, source);
  if (matched !== null) {
    out.push({ node: cur, value: matched });
    return;
  }
  if (cur.type === "ConditionalExpression") {
    collectCssVarLiterals(cur.consequent, source, out, allowArrays);
    collectCssVarLiterals(cur.alternate, source, out, allowArrays);
    return;
  }
  if (cur.type === "LogicalExpression") {
    collectCssVarLiterals(cur.left, source, out, allowArrays);
    collectCssVarLiterals(cur.right, source, out, allowArrays);
    return;
  }
  if (allowArrays && cur.type === "ArrayExpression") {
    for (const el of cur.elements || []) {
      if (el) collectCssVarLiterals(el, source, out, allowArrays);
    }
  }
}

/**
 * Static lint check for CSS custom properties (`var(--...)`) passed directly
 * into Canvas 2D APIs (`addColorStop`, `fillStyle`, `strokeStyle`,
 * `shadowColor`) or Chart.js configuration objects (`new Chart(...)`,
 * `Chart.defaults.*`).
 *
 * Canvas 2D cannot resolve CSS variables — `addColorStop` throws `SyntaxError`,
 * while `fillStyle`/`strokeStyle` and Chart.js colors silently ignore them or
 * render pitch black. Intentionally excludes React JSX inline `style={{...}}`,
 * SVG attributes, and `<style>` CSS strings where `var(--...)` is valid.
 */
export function auditCanvasCssVars(compiledCode: string): AuditFinding[] {
  const ast = parseModelModule(compiledCode);
  if (!ast) return [];
  const hits: Array<{ node: AnyNode; value: string }> = [];
  try {
    walk.simple(ast, {
      CallExpression(node: AnyNode) {
        if (
          node.callee?.type === "MemberExpression" &&
          propName(node.callee.property, node.callee.computed) === "addColorStop"
        ) {
          collectCssVarLiterals(node.arguments?.[1], compiledCode, hits, false);
        }
      },
      AssignmentExpression(node: AnyNode) {
        if (node.left?.type !== "MemberExpression") return;
        const prop = propName(node.left.property, node.left.computed);
        if (!prop) return;
        if (CANVAS_COLOR_ASSIGN_PROPS.has(prop)) {
          collectCssVarLiterals(node.right, compiledCode, hits, false);
          return;
        }
        if (CHART_COLOR_PROPS.has(prop)) {
          const root = rootIdentifier(node.left);
          const props = memberProps(node.left);
          const isChartDefaults =
            (root === "Chart" && !!props && props[0] === "defaults") ||
            (!!props && props.includes("Chart") && props.includes("defaults"));
          if (isChartDefaults) {
            collectCssVarLiterals(node.right, compiledCode, hits, true);
          }
        }
      },
      NewExpression(node: AnyNode) {
        const callee = node.callee;
        const isChartCtor =
          (callee?.type === "Identifier" && callee.name === "Chart") ||
          (callee?.type === "MemberExpression" && propName(callee.property, callee.computed) === "Chart");
        if (!isChartCtor || !node.arguments?.[1]) return;
        walk.simple(node.arguments[1], {
          ObjectExpression(obj: AnyNode) {
            for (const p of obj.properties || []) {
              if (p.type !== "Property") continue;
              const key = propName(p.key, p.computed);
              if (key && CHART_COLOR_PROPS.has(key)) {
                collectCssVarLiterals(p.value, compiledCode, hits, true);
              }
            }
          },
        });
      },
    });
  } catch {
    return [];
  }
  const seen = new Set<number>();
  const findings: AuditFinding[] = [];
  for (const hit of hits) {
    const start: number = typeof hit.node.start === "number" ? hit.node.start : -1;
    if (start >= 0) {
      if (seen.has(start)) continue;
      seen.add(start);
    }
    findings.push({
      line: hit.node.loc?.start?.line,
      column: hit.node.loc?.start?.column,
      reason:
        `Canvas 2D / Chart.js cannot parse CSS custom property '${hit.value}' — ` +
        `read the resolved color via getComputedStyle(document.documentElement).getPropertyValue('--gu-...').trim() instead`,
    });
  }
  return findings;
}

export type WidgetBehaviorAudit = {
  errors: AuditFinding[];
  warnings: AuditFinding[];
};

const BORDER_COLOR_STYLE_PROPS = new Set([
  "borderColor",
  "borderTopColor",
  "borderRightColor",
  "borderBottomColor",
  "borderLeftColor",
]);

const MATH_ROUNDING_FNS = new Set(["round", "floor", "ceil", "trunc", "abs"]);

function unwrapSyntax(node: AnyNode | null | undefined): AnyNode | null {
  let cur = node;
  while (cur && (cur.type === "ParenthesizedExpression" || cur.type === "ChainExpression")) {
    cur = cur.expression;
  }
  return cur || null;
}

class ScopedBindingSet {
  private map = new Map<string, Set<AnyNode>>();
  add(name: string, scope: AnyNode | null): void {
    if (!scope) return;
    let scopes = this.map.get(name);
    if (!scopes) {
      scopes = new Set();
      this.map.set(name, scopes);
    }
    scopes.add(scope);
  }
  has(name: string, ancestors: AnyNode[]): boolean {
    const scopes = this.map.get(name);
    if (!scopes) return false;
    const scope = bindingScopeFor(name, ancestors);
    return !!scope && scopes.has(scope);
  }
}

class ScopedBindingMap<V> {
  private map = new Map<string, Map<AnyNode, V>>();
  set(name: string, scope: AnyNode | null, value: V): void {
    if (!scope) return;
    let scopes = this.map.get(name);
    if (!scopes) {
      scopes = new Map();
      this.map.set(name, scopes);
    }
    scopes.set(scope, value);
  }
  get(name: string, ancestors: AnyNode[]): V | undefined {
    const scopes = this.map.get(name);
    if (!scopes) return undefined;
    const scope = bindingScopeFor(name, ancestors);
    return scope ? scopes.get(scope) : undefined;
  }
}

function isHostBridgeExpr(
  node: AnyNode | null | undefined,
  hostAliases: ScopedBindingSet,
  ancestors: AnyNode[],
): boolean {
  const cur = unwrapSyntax(node);
  if (!cur) return false;
  if (cur.type === "LogicalExpression" && (cur.operator === "||" || cur.operator === "??")) {
    return (
      isHostBridgeExpr(cur.left, hostAliases, ancestors) ||
      isHostBridgeExpr(cur.right, hostAliases, ancestors)
    );
  }
  if (cur.type === "ConditionalExpression") {
    return (
      isHostBridgeExpr(cur.consequent, hostAliases, ancestors) ||
      isHostBridgeExpr(cur.alternate, hostAliases, ancestors)
    );
  }
  if (cur.type === "Identifier") {
    return cur.name === "__gu" || cur.name === "indirectUi" || hostAliases.has(cur.name, ancestors);
  }
  if (cur.type === "MemberExpression") {
    const p = propName(cur.property, cur.computed);
    if (p === "__gu" || p === "indirectUi") return true;
  }
  return false;
}

function isPerformanceNowCall(node: AnyNode | null | undefined): boolean {
  const cur = unwrapSyntax(node);
  if (!cur || cur.type !== "CallExpression") return false;
  const callee = unwrapSyntax(cur.callee);
  if (!callee || callee.type !== "MemberExpression") return false;
  if (propName(callee.property, callee.computed) !== "now") return false;
  const obj = unwrapSyntax(callee.object);
  if (!obj) return false;
  if (obj.type === "Identifier" && obj.name === "performance") return true;
  if (obj.type === "MemberExpression" && propName(obj.property, obj.computed) === "performance") return true;
  return false;
}

function isRawPerfNowExpr(
  node: AnyNode | null | undefined,
  perfNowVars: ScopedBindingSet,
  perfNowRefs: ScopedBindingSet,
  perfNowMemberPaths: Map<AnyNode, Set<string>>,
  ancestors: AnyNode[],
): boolean {
  const cur = unwrapSyntax(node);
  if (!cur) return false;
  if (isPerformanceNowCall(cur)) return true;
  if (cur.type === "Identifier") return perfNowVars.has(cur.name, ancestors);
  if (cur.type === "MemberExpression") {
    const p = propName(cur.property, cur.computed);
    const obj = unwrapSyntax(cur.object);
    if (p === "current" && obj?.type === "Identifier" && perfNowRefs.has(obj.name, ancestors)) return true;
    const root = rootIdentifier(cur);
    const props = memberProps(cur);
    if (root && props && props.length > 0) {
      const rootScope = bindingScopeFor(root, ancestors);
      if (rootScope && perfNowMemberPaths.get(rootScope)?.has(`${root}.${props.join(".")}`)) return true;
    }
    return false;
  }
  if (cur.type === "BinaryExpression") {
    // `performance.now() - t0` computes an elapsed duration (safe to persist),
    // while `performance.now() + 5000` is still a page-relative deadline.
    if (cur.operator === "-") return false;
    if (cur.operator === "+") {
      return (
        isRawPerfNowExpr(cur.left, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors) ||
        isRawPerfNowExpr(cur.right, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)
      );
    }
    return false;
  }
  if (cur.type === "CallExpression") {
    const callee = unwrapSyntax(cur.callee);
    if (callee?.type === "Identifier" && callee.name === "Number") {
      return isRawPerfNowExpr(cur.arguments?.[0], perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors);
    }
    if (
      callee?.type === "MemberExpression" &&
      callee.object?.type === "Identifier" &&
      callee.object.name === "Math" &&
      MATH_ROUNDING_FNS.has(propName(callee.property, callee.computed) ?? "")
    ) {
      return isRawPerfNowExpr(cur.arguments?.[0], perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors);
    }
    return false;
  }
  if (cur.type === "ConditionalExpression") {
    return (
      isRawPerfNowExpr(cur.consequent, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors) ||
      isRawPerfNowExpr(cur.alternate, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)
    );
  }
  if (cur.type === "LogicalExpression") {
    return (
      isRawPerfNowExpr(cur.left, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors) ||
      isRawPerfNowExpr(cur.right, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)
    );
  }
  return false;
}

function resolveDefaultExportFn(ast: Node): AnyNode | null {
  const body: AnyNode[] = (ast as AnyNode).body || [];
  const topFns = new Map<string, AnyNode>();
  const unwrapComponentExpr = (expr: AnyNode | null | undefined): AnyNode | null => {
    const cur = unwrapSyntax(expr);
    if (!cur) return null;
    if (
      cur.type === "FunctionDeclaration" ||
      cur.type === "FunctionExpression" ||
      cur.type === "ArrowFunctionExpression"
    ) {
      return cur;
    }
    if (cur.type === "CallExpression") {
      const callee = unwrapSyntax(cur.callee);
      const name =
        callee?.type === "Identifier"
          ? callee.name
          : callee?.type === "MemberExpression"
            ? propName(callee.property, callee.computed)
            : null;
      if (name === "memo" || name === "forwardRef") {
        return unwrapComponentExpr(cur.arguments?.[0]);
      }
    }
    return null;
  };
  for (const stmt of body) {
    const target = stmt?.type === "ExportNamedDeclaration" ? stmt.declaration : stmt;
    if (!target) continue;
    if (target.type === "FunctionDeclaration" && target.id?.name) {
      topFns.set(target.id.name, target);
    } else if (target.type === "VariableDeclaration") {
      for (const decl of target.declarations || []) {
        if (decl.id?.type === "Identifier") {
          const fn = unwrapComponentExpr(decl.init);
          if (fn) topFns.set(decl.id.name, fn);
        }
      }
    }
  }
  const def = body.find((n) => n.type === "ExportDefaultDeclaration");
  if (def) {
    const decl = unwrapSyntax(def.declaration);
    if (decl?.type === "Identifier") return topFns.get(decl.name) ?? null;
    const direct = unwrapComponentExpr(decl);
    if (direct) return direct;
    if (decl?.type === "CallExpression") {
      const arg0 = unwrapSyntax(decl.arguments?.[0]);
      if (arg0?.type === "Identifier") return topFns.get(arg0.name) ?? null;
    }
    return null;
  }
  for (const stmt of body) {
    if (stmt.type !== "ExportNamedDeclaration" || stmt.source || !Array.isArray(stmt.specifiers)) continue;
    const spec = stmt.specifiers.find(
      (s: AnyNode) =>
        s?.type === "ExportSpecifier" &&
        (s.exported?.name === "default" || s.exported?.value === "default"),
    );
    if (spec?.local?.name) return topFns.get(spec.local.name) ?? null;
  }
  return null;
}

function functionUsesArguments(fnNode: AnyNode): boolean {
  let used = false;
  try {
    walk.ancestor(fnNode.body, {
      Identifier(id: AnyNode, ancestors: AnyNode[]) {
        if (used || id.name !== "arguments") return;
        const full = [fnNode, ...ancestors];
        if (!isIdentifierReference(id, full)) return;
        // Only counts if not inside a nested non-arrow function.
        for (let i = ancestors.length - 2; i >= 0; i--) {
          const t = ancestors[i].type;
          if (t === "FunctionDeclaration" || t === "FunctionExpression") return;
        }
        used = true;
      },
    });
  } catch {
    return false;
  }
  return used;
}

/**
 * Zero-cost static interactive-bug checks run on compiled widget ESM during
 * lint (positions map back through the sucrase+sanitize source map to the
 * model's original TSX lines):
 *
 *  - Save-without-hydrate (`error`): calls `saveState(...)`, yet default-
 *    exported `App` takes 0 parameters and never reads `__gu.state` /
 *    `indirectUi.state`.
 *  - `performance.now()` persisted in `saveState` (`error`): `performance.now()`
 *    resets to 0 on reload; use `Date.now()` for reload-safe timestamps.
 *  - `saveState(...)` or `attach(...)` directly inside `useEffect` /
 *    `useLayoutEffect` body (`error`): overwrites persisted state on mount or
 *    violates the user-gesture requirement (event listener callbacks registered
 *    inside `useEffect` are allowed).
 *  - Inline `border` shorthand after `borderColor` in the same style object
 *    (`warning`): `border` overwrites `borderColor`.
 */
export function auditWidgetBehavior(compiledCode: string): WidgetBehaviorAudit {
  const ast = parseModelModule(compiledCode);
  if (!ast) return { errors: [], warnings: [] };

  const errors: AuditFinding[] = [];
  const warnings: AuditFinding[] = [];
  const seenErrorPos = new Set<string>();
  const seenWarnPos = new Set<string>();
  const pushError = (node: AnyNode, key: string, reason: string) => {
    const sig = `${key}:${node?.start ?? -1}`;
    if (seenErrorPos.has(sig)) return;
    seenErrorPos.add(sig);
    errors.push({ line: node?.loc?.start?.line, column: node?.loc?.start?.column, reason });
  };
  const pushWarning = (node: AnyNode, key: string, reason: string) => {
    const sig = `${key}:${node?.start ?? -1}`;
    if (seenWarnPos.has(sig)) return;
    seenWarnPos.add(sig);
    warnings.push({ line: node?.loc?.start?.line, column: node?.loc?.start?.column, reason });
  };

  // Pass 1: collect lexically scoped host bridge aliases (`const gu = window.__gu`),
  // destructured host methods (`const { saveState, attach, state } = window.__gu`),
  // `performance.now()` timestamp bindings/refs, and local object snapshots.
  const hostAliases = new ScopedBindingSet();
  const saveStateAliases = new ScopedBindingSet();
  const attachAliases = new ScopedBindingSet();
  const perfNowVars = new ScopedBindingSet();
  const perfNowRefs = new ScopedBindingSet();
  const perfNowMemberPaths = new Map<AnyNode, Set<string>>();
  const stateSetterToVar = new ScopedBindingMap<{ varName: string; scope: AnyNode }>();
  const localObjectExprs = new ScopedBindingMap<{ expr: AnyNode; ancestors: AnyNode[] }>();
  let readsHostState = false;

  const isHookCall = (node: AnyNode | null | undefined, hookName: string): boolean => {
    const cur = unwrapSyntax(node);
    if (!cur || cur.type !== "CallExpression") return false;
    const callee = unwrapSyntax(cur.callee);
    if (callee?.type === "Identifier" && callee.name === hookName) return true;
    if (callee?.type === "MemberExpression" && propName(callee.property, callee.computed) === hookName) return true;
    return false;
  };

  try {
    walk.ancestor(ast, {
      ImportDeclaration(node: AnyNode) {
        if (String(node.source?.value ?? "") !== KIT_MODULE_SPECIFIER) return;
        for (const spec of node.specifiers || []) {
          if (spec.type === "ImportNamespaceSpecifier") {
            readsHostState = true;
          } else if (spec.type === "ImportSpecifier" && moduleExportName(spec.imported) === "usePersistedState") {
            readsHostState = true;
          }
        }
      },
      VariableDeclarator(node: AnyNode, ancestors: AnyNode[]) {
        if (!node.init) return;
        const init = unwrapSyntax(node.init);
        if (!init) return;
        const declScope = bindingScopeOf(ancestors, isInVarDeclaration(ancestors));
        if (node.id?.type === "Identifier") {
          const name: string = node.id.name;
          if (isHostBridgeExpr(init, hostAliases, ancestors)) {
            hostAliases.add(name, declScope);
          } else if (init.type === "MemberExpression" && isHostBridgeExpr(init.object, hostAliases, ancestors)) {
            const p = propName(init.property, init.computed);
            if (p === "saveState") saveStateAliases.add(name, declScope);
            else if (p === "attach") attachAliases.add(name, declScope);
            else if (p === "state") readsHostState = true;
          }
          if (init.type === "ObjectExpression") {
            localObjectExprs.set(name, declScope, { expr: init, ancestors: [...ancestors] });
          }
          if (isRawPerfNowExpr(init, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)) {
            perfNowVars.add(name, declScope);
          }
          if (
            isHookCall(init, "useRef") &&
            isRawPerfNowExpr(init.arguments?.[0], perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)
          ) {
            perfNowRefs.add(name, declScope);
          }
        } else if (node.id?.type === "ObjectPattern" && isHostBridgeExpr(init, hostAliases, ancestors)) {
          for (const prop of node.id.properties || []) {
            if (prop.type !== "Property") continue;
            const k = propName(prop.key, prop.computed);
            const localName = prop.value?.type === "Identifier" ? prop.value.name : null;
            if (k === "saveState" && localName) saveStateAliases.add(localName, declScope);
            else if (k === "attach" && localName) attachAliases.add(localName, declScope);
            else if (k === "state") readsHostState = true;
          }
        } else if (node.id?.type === "ArrayPattern" && isHookCall(init, "useState")) {
          const els: AnyNode[] = node.id.elements || [];
          const valName = els[0]?.type === "Identifier" ? els[0].name : null;
          const setName = els[1]?.type === "Identifier" ? els[1].name : null;
          if (valName && setName && declScope) {
            stateSetterToVar.set(setName, declScope, { varName: valName, scope: declScope });
          }
          const arg0 = unwrapSyntax(init.arguments?.[0]);
          if (valName && arg0) {
            if (isRawPerfNowExpr(arg0, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)) {
              perfNowVars.add(valName, declScope);
            } else if (
              (arg0.type === "ArrowFunctionExpression" || arg0.type === "FunctionExpression") &&
              arg0.body &&
              arg0.body.type !== "BlockStatement" &&
              isRawPerfNowExpr(arg0.body, perfNowVars, perfNowRefs, perfNowMemberPaths, [...ancestors, arg0])
            ) {
              perfNowVars.add(valName, declScope);
            }
          }
        }
      },
      AssignmentExpression(node: AnyNode, ancestors: AnyNode[]) {
        if (!isRawPerfNowExpr(node.right, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)) return;
        if (node.left?.type === "Identifier") {
          perfNowVars.add(node.left.name, bindingScopeFor(node.left.name, ancestors));
        } else if (node.left?.type === "MemberExpression") {
          const root = rootIdentifier(node.left);
          const props = memberProps(node.left);
          if (root && props && props.length > 0) {
            const rootScope = bindingScopeFor(root, ancestors);
            if (props.length === 1 && props[0] === "current") {
              perfNowRefs.add(root, rootScope);
            } else if (rootScope) {
              let set = perfNowMemberPaths.get(rootScope);
              if (!set) {
                set = new Set();
                perfNowMemberPaths.set(rootScope, set);
              }
              set.add(`${root}.${props.join(".")}`);
            }
          }
        }
      },
      CallExpression(node: AnyNode, ancestors: AnyNode[]) {
        const callee = unwrapSyntax(node.callee);
        if (callee?.type === "Identifier") {
          const stateInfo = stateSetterToVar.get(callee.name, ancestors);
          if (
            stateInfo &&
            isRawPerfNowExpr(node.arguments?.[0], perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)
          ) {
            perfNowVars.add(stateInfo.varName, stateInfo.scope);
          }
        }
      },
      MemberExpression(node: AnyNode, ancestors: AnyNode[]) {
        if (propName(node.property, node.computed) === "state" && isHostBridgeExpr(node.object, hostAliases, ancestors)) {
          readsHostState = true;
        }
      },
    });
  } catch {
    return { errors: [], warnings: [] };
  }

  const hostCallKind = (callNode: AnyNode, ancestors: AnyNode[]): "saveState" | "attach" | null => {
    const callee = unwrapSyntax(callNode?.callee);
    if (!callee) return null;
    if (callee.type === "MemberExpression") {
      const tail = propName(callee.property, callee.computed);
      if ((tail === "saveState" || tail === "attach") && isHostBridgeExpr(callee.object, hostAliases, ancestors)) {
        return tail;
      }
      return null;
    }
    if (callee.type === "Identifier") {
      if (saveStateAliases.has(callee.name, ancestors)) return "saveState";
      if (attachAliases.has(callee.name, ancestors)) return "attach";
      if (callee.name === "saveState" && !isLocallyBound("saveState", ancestors)) return "saveState";
    }
    return null;
  };

  // Pass 2: collect saveState calls, check performance.now() in saveState,
  // check direct saveState/attach inside useEffect/useLayoutEffect bodies,
  // and check inline style `border` shorthand after `borderColor`.
  const saveStateCalls: AnyNode[] = [];

  const checkPerfNowInSaveArg = (
    expr: AnyNode | null | undefined,
    ancestors: AnyNode[],
    visitedExprs: Set<AnyNode>,
  ): void => {
    const cur = unwrapSyntax(expr);
    if (!cur) return;
    if (isRawPerfNowExpr(cur, perfNowVars, perfNowRefs, perfNowMemberPaths, ancestors)) {
      pushError(
        cur,
        "perf-now-save",
        "performance.now() is relative to page load and resets to 0 on reload — do not persist it in saveState(); use Date.now() for reload-safe wall-clock timestamps",
      );
      return;
    }
    if (cur.type === "Identifier") {
      const objEntry = localObjectExprs.get(cur.name, ancestors);
      if (objEntry && !visitedExprs.has(objEntry.expr)) {
        visitedExprs.add(objEntry.expr);
        checkPerfNowInSaveArg(objEntry.expr, objEntry.ancestors, visitedExprs);
      }
      return;
    }
    if (cur.type === "ObjectExpression") {
      for (const prop of cur.properties || []) {
        if (prop.type === "SpreadElement") {
          checkPerfNowInSaveArg(prop.argument, ancestors, visitedExprs);
        } else if (prop.type === "Property") {
          checkPerfNowInSaveArg(prop.value, ancestors, visitedExprs);
        }
      }
      return;
    }
    if (cur.type === "ArrayExpression") {
      for (const el of cur.elements || []) {
        if (el) checkPerfNowInSaveArg(el.type === "SpreadElement" ? el.argument : el, ancestors, visitedExprs);
      }
    }
  };

  const walkEffectDirectBody = (node: AnyNode | null | undefined, ancestors: AnyNode[]): void => {
    if (!node || typeof node !== "object") return;
    const nextAncestors = [...ancestors, node];
    switch (node.type) {
      // Never descend into nested non-IIFE function/class declarations or
      // callbacks (e.g. `window.addEventListener("keydown", () => saveState(...))`
      // or cleanup `return () => ...`).
      case "FunctionDeclaration":
      case "FunctionExpression":
      case "ArrowFunctionExpression":
      case "ClassDeclaration":
      case "ClassExpression":
        return;
      case "CallExpression": {
        const kind = hostCallKind(node, nextAncestors);
        if (kind === "saveState") {
          pushError(
            node,
            "effect-save",
            "saveState() called directly inside useEffect/useLayoutEffect — reactive saving overwrites persisted state on mount; call saveState() only from explicit user action handlers",
          );
        } else if (kind === "attach") {
          pushError(
            node,
            "effect-attach",
            "attach() called directly inside useEffect/useLayoutEffect — host attachments require an explicit user gesture (click/submit handler), not mount/effect execution",
          );
        }
        const unwrappedCallee = unwrapSyntax(node.callee);
        if (
          unwrappedCallee &&
          (unwrappedCallee.type === "ArrowFunctionExpression" || unwrappedCallee.type === "FunctionExpression")
        ) {
          walkEffectDirectBody(unwrappedCallee.body, [...nextAncestors, unwrappedCallee]);
        } else {
          walkEffectDirectBody(node.callee, nextAncestors);
        }
        for (const arg of node.arguments || []) {
          walkEffectDirectBody(arg, nextAncestors);
        }
        return;
      }
      case "BlockStatement":
        for (const stmt of node.body || []) walkEffectDirectBody(stmt, nextAncestors);
        return;
      case "ExpressionStatement":
        walkEffectDirectBody(node.expression, nextAncestors);
        return;
      case "ReturnStatement":
        walkEffectDirectBody(node.argument, nextAncestors);
        return;
      case "IfStatement":
        walkEffectDirectBody(node.test, nextAncestors);
        walkEffectDirectBody(node.consequent, nextAncestors);
        walkEffectDirectBody(node.alternate, nextAncestors);
        return;
      case "SwitchStatement":
        walkEffectDirectBody(node.discriminant, nextAncestors);
        for (const c of node.cases || []) {
          for (const stmt of c.consequent || []) walkEffectDirectBody(stmt, nextAncestors);
        }
        return;
      case "ForStatement":
        walkEffectDirectBody(node.init, nextAncestors);
        walkEffectDirectBody(node.test, nextAncestors);
        walkEffectDirectBody(node.update, nextAncestors);
        walkEffectDirectBody(node.body, nextAncestors);
        return;
      case "ForInStatement":
      case "ForOfStatement":
        walkEffectDirectBody(node.right, nextAncestors);
        walkEffectDirectBody(node.body, nextAncestors);
        return;
      case "WhileStatement":
      case "DoWhileStatement":
        walkEffectDirectBody(node.test, nextAncestors);
        walkEffectDirectBody(node.body, nextAncestors);
        return;
      case "TryStatement":
        walkEffectDirectBody(node.block, nextAncestors);
        if (node.handler) walkEffectDirectBody(node.handler.body, nextAncestors);
        walkEffectDirectBody(node.finalizer, nextAncestors);
        return;
      case "LabeledStatement":
        walkEffectDirectBody(node.body, nextAncestors);
        return;
      case "VariableDeclaration":
        for (const decl of node.declarations || []) walkEffectDirectBody(decl.init, nextAncestors);
        return;
      case "ChainExpression":
      case "ParenthesizedExpression":
        walkEffectDirectBody(node.expression, nextAncestors);
        return;
      case "LogicalExpression":
      case "BinaryExpression":
      case "AssignmentExpression":
        walkEffectDirectBody(node.left, nextAncestors);
        walkEffectDirectBody(node.right, nextAncestors);
        return;
      case "ConditionalExpression":
        walkEffectDirectBody(node.test, nextAncestors);
        walkEffectDirectBody(node.consequent, nextAncestors);
        walkEffectDirectBody(node.alternate, nextAncestors);
        return;
      case "SequenceExpression":
        for (const ex of node.expressions || []) walkEffectDirectBody(ex, nextAncestors);
        return;
      case "UnaryExpression":
      case "AwaitExpression":
      case "SpreadElement":
        walkEffectDirectBody(node.argument, nextAncestors);
        return;
      case "ArrayExpression":
        for (const el of node.elements || []) walkEffectDirectBody(el, nextAncestors);
        return;
      case "ObjectExpression":
        for (const prop of node.properties || []) {
          if (prop.type === "SpreadElement") walkEffectDirectBody(prop.argument, nextAncestors);
          else if (prop.type === "Property") walkEffectDirectBody(prop.value, nextAncestors);
        }
        return;
      case "NewExpression":
        walkEffectDirectBody(node.callee, nextAncestors);
        for (const arg of node.arguments || []) walkEffectDirectBody(arg, nextAncestors);
        return;
      default:
        return;
    }
  };

  try {
    walk.ancestor(ast, {
      CallExpression(node: AnyNode, ancestors: AnyNode[]) {
        const kind = hostCallKind(node, ancestors);
        if (kind === "saveState") {
          saveStateCalls.push(node);
          if (node.arguments?.[0]) {
            checkPerfNowInSaveArg(node.arguments[0], ancestors, new Set());
          }
        }
        if (isHookCall(node, "useEffect") || isHookCall(node, "useLayoutEffect")) {
          const cb = unwrapSyntax(node.arguments?.[0]);
          if (cb && (cb.type === "ArrowFunctionExpression" || cb.type === "FunctionExpression")) {
            walkEffectDirectBody(cb.body, [...ancestors, cb]);
          }
        }
      },
      ObjectExpression(node: AnyNode) {
        let seenBorderColor = false;
        for (const prop of node.properties || []) {
          if (prop.type !== "Property") continue;
          const key = propName(prop.key, prop.computed);
          if (!key) continue;
          if (BORDER_COLOR_STYLE_PROPS.has(key)) {
            seenBorderColor = true;
          } else if (key === "border" && seenBorderColor) {
            pushWarning(
              prop,
              "style-border-shorthand",
              "inline style sets `border` shorthand after `borderColor` in the same object — `border` overwrites `borderColor`; put `border` before `borderColor` or use `borderWidth`/`borderStyle`",
            );
          }
        }
      },
    });
  } catch {
    return { errors, warnings };
  }

  // Check 1: saveState called, yet default export takes 0 params and module never reads host state.
  if (saveStateCalls.length > 0 && !readsHostState) {
    const defaultFn = resolveDefaultExportFn(ast);
    if (defaultFn && (defaultFn.params?.length ?? 0) === 0 && !functionUsesArguments(defaultFn)) {
      pushError(
        saveStateCalls[0],
        "save-without-hydrate",
        "saveState() is called, but the default-exported component takes 0 parameters and never reads window.__gu.state / window.indirectUi.state — saved state will be lost on reload (accept props in App(props) or read window.__gu.state)",
      );
    }
  }

  return { errors, warnings };
}

export type ModelModuleResult =
  | { ok: true; code: string; stripped: AuditFinding[]; map: object }
  | { ok: false; error: string; errorLoc?: { line?: number; column?: number } };

/**
 * Sanitize + report (the audit boundary's main entry): the returned `code`
 * is the input with forbidden ranges replaced in place — line numbers and
 * upstream source maps stay valid. Fails closed on anything unparseable.
 */
export function sanitizeModelModule(compiledCode: string, options?: ModelModuleOptions): ModelModuleResult {
  const ast = parseModelModule(compiledCode);
  if (!ast) return { ok: false, error: "invalid widget code: not parseable as an ES module" };
  const importError = auditImports(ast, options);
  if (importError) return { ok: false, error: importError.error, errorLoc: importError.loc };
  try {
    const usedTopLevel = collectUsedTopLevelBindings(ast);
    const reactAudit = auditReactShimImports(ast, compiledCode, usedTopLevel);
    if (reactAudit.error) {
      return { ok: false, error: reactAudit.error.error, errorLoc: reactAudit.error.loc };
    }
    const kitAudit = auditKitImports(ast, compiledCode, usedTopLevel);
    if (kitAudit.error) {
      return { ok: false, error: kitAudit.error.error, errorLoc: kitAudit.error.loc };
    }
    const appKitAudit = options?.allowAppKit
      ? auditAppKitImports(ast, compiledCode, usedTopLevel)
      : { error: null, stripRanges: [] as Array<[number, number]> };
    if (appKitAudit.error) {
      return { ok: false, error: appKitAudit.error.error, errorLoc: appKitAudit.error.loc };
    }
    const verdict = audit(ast, compiledCode, options);
    const silentCuts = [...reactAudit.stripRanges, ...kitAudit.stripRanges, ...appKitAudit.stripRanges];
    if (silentCuts.length > 0) verdict.silentCuts = silentCuts;
    const { code, map } = sanitizeCode(compiledCode, verdict);
    return { ok: true, code, map, stripped: verdict.stripped };
  } catch {
    // acorn-walk could not process a node type: fail closed.
    return { ok: false, error: "invalid widget code: unsupported syntax" };
  }
}

/**
 * Map-safe sanitize: replaces the forbidden ranges with `(void 0)` / deletes
 * forbidden properties IN PLACE (magic-string). Each node carries the text
 * chosen by `replacementFor`: a single `void 0;` expression statement where
 * the grammar requires one statement (`if/else`, `do/while`) or a whole
 * declaration/assignment goes, a bare `void 0` for a whole expression
 * statement (a keyword cannot glue onto the previous line), and the
 * parenthesized `(void 0)` only for sub-expressions — the parentheses are
 * load-bearing there (`fetch(u).then(...)`, while bare `void 0.then(...)`
 * lexes as `0.` + identifier). Every replacement carries the newlines the
 * removed text spanned, so ALL lines the model wrote stay on their own line
 * — source maps survive the sanitize.
 */
function sanitizeCode(code: string, verdict: Verdict): { code: string; map: object } {
  const ms = new MagicString(code);
  // Forbidden ranges can nest (a `.constructor` call inside a forbidden
  // `fetch`, say). magic-string cannot overwrite overlapping ranges, so
  // apply the OUTERMOST cut first and drop every edit that overlaps one
  // already applied — the outer replacement covers the inner escape anyway.
  type Cut = { a: number; b: number; text: string };
  const cuts: Cut[] = [];
  for (const prop of verdict.forbiddenProps) {
    const [a, b] = prop.cutRange ?? [prop.start, prop.end];
    cuts.push({ a, b, text: "" });
  }
  for (const [a, b] of verdict.silentCuts ?? []) {
    cuts.push({ a, b, text: "" });
  }
  for (const node of verdict.forbidden) {
    cuts.push({ a: node.start, b: node.end, text: node.cutText ?? "(void 0)" });
  }
  cuts.sort((x, y) => x.a - y.a || y.b - x.b);
  // Apply the OUTERMOST non-overlapping cuts; nested edits are dropped.
  const applied: Cut[] = [];
  let lastEnd = -1;
  for (const cut of cuts) {
    if (cut.a < lastEnd) continue; // nested/overlapping: outer cut wins
    lastEnd = cut.b;
    applied.push(cut);
  }
  // ASI guards: a `;` that starts a statement-continuation line. A guard
  // inside an applied cut is moot (that text is replaced anyway); one AT the
  // cut start prefixes the replacement, because magic-string drops an
  // insertion made exactly where an overwrite begins.
  for (const pos of new Set(verdict.insertions)) {
    const host = applied.find((cut) => cut.a <= pos && pos < cut.b);
    if (!host) ms.appendLeft(pos, ";");
    else if (host.a === pos && host.text && !host.text.startsWith(";")) host.text = `;${host.text}`;
  }
  for (const cut of applied) {
    const newlines = (code.slice(cut.a, cut.b).match(/\n/g) || []).length;
    ms.overwrite(cut.a, cut.b, cut.text + "\n".repeat(newlines));
  }
  return {
    code: ms.toString(),
    // source-map from the sanitized text back to the text being sanitized —
    // the lint chains this with the transpile map (remapping) so frames
    // survive BOTH stages.
    map: ms.generateMap({ source: "widget.js", includeContent: false, hires: true }) as unknown as object,
  };
}

/**
 * The full model-code boundary on compiled (post-Bun) module code: parse,
 * audit imports, sanitize forbidden capabilities, regenerate. Returns the
 * final module source (plus the sanitized findings, with lines, for lint
 * reporting), or a compile error the model can act on. This is the entry
 * point compileJsxModule uses.
 */
export function enforceModelModule(compiledCode: string, options?: ModelModuleOptions): ModelModuleResult {
  return sanitizeModelModule(compiledCode, options);
}

/**
 * Sanitize model-authored module code (belt-and-braces entry point used by
 * the module-body builder): forbidden capability ranges are replaced in
 * place, everything else is untouched. Unparseable input passes through
 * unchanged — by this point the code already compiled, so anything odd
 * here must NOT shift a single line of the model's source.
 */
export function sanitizeModelJS(js: string): string {
  const ast = parseModelModule(js);
  if (!ast) return js;
  try {
    return sanitizeCode(js, audit(ast, js)).code;
  } catch {
    return js;
  }
}

/**
 * The widget module body: the compiled ESM source plus the auto-mount
 * glue — the App root (`export default function App`, or the default
 * export) rendered into document.body with the `state` header as props.
 * The module is stored and served whole (text/javascript), so model code
 * never lives inside the HTML document.
 */
export function buildJsxModuleBody(compiledCode: string): string {
  const sanitized = escapeScriptClose(sanitizeModelJS(compiledCode));
  let code = sanitized;
  let defaultRef = "App";
  const ast = parseModelModule(sanitized);
  if (ast) {
    const body: AnyNode[] = (ast as AnyNode).body || [];
    const def = body.find((n) => n.type === "ExportDefaultDeclaration");
    if (def) {
      const decl = def.declaration;
      if (decl?.type === "Identifier" && decl.name) {
        defaultRef = decl.name;
      } else if (
        (decl?.type === "FunctionDeclaration" || decl?.type === "ClassDeclaration") &&
        decl.id?.name
      ) {
        defaultRef = decl.id.name;
      } else if (decl && typeof def.start === "number" && typeof decl.start === "number") {
        // Anonymous default export (`export default () => ...`, `export default (() => ...)`,
        // `export default function() {}`, `export default memo(...)`): rewrite ONLY the
        // `export ... default` keyword span in place (preserving parentheses, comments, and
        // all line numbers for source maps) and re-export at the tail.
        const ms = new MagicString(sanitized);
        const prefix = sanitized.slice(def.start, decl.start);
        const kwMatch = /^export(?:[\s\uFEFF\xA0]|\/\/[^\r\n]*(?:\r?\n|$)|\/\*[\s\S]*?\*\/)+default\b/.exec(prefix);
        const kwEnd = kwMatch ? def.start + kwMatch[0].length : decl.start;
        const replaced = sanitized.slice(def.start, kwEnd);
        const nl = (replaced.match(/\n/g) || []).length;
        const spacer = kwEnd === decl.start ? " " : "";
        ms.overwrite(def.start, kwEnd, "const __guDefaultExport =" + "\n".repeat(nl) + spacer);
        if (typeof def.end === "number" && sanitized[def.end - 1] !== ";") {
          ms.appendRight(def.end, ";");
        }
        code = ms.toString() + "\nexport default __guDefaultExport;";
        defaultRef = "__guDefaultExport";
      }
    } else {
      for (const n of body) {
        if (n.type !== "ExportNamedDeclaration" || n.source || !Array.isArray(n.specifiers)) continue;
        const spec = n.specifiers.find(
          (s: AnyNode) =>
            s?.type === "ExportSpecifier" &&
            (s.exported?.name === "default" || s.exported?.value === "default"),
        );
        if (spec?.local?.name) {
          defaultRef = spec.local.name;
          break;
        }
      }
    }
  }
  const fallbackAppCheck =
    defaultRef !== "App"
      ? `if (!__app) { try { __app = App; } catch (err) { __app = null; } }\n  `
      : "";
  return `${code}
;
(function () {
  "use strict";
  var __app = null;
  try {
    // Module-scope binding: default export (named or anonymous), or fallback App.
    __app = ${defaultRef};
  } catch (err) { __app = null; }
  ${fallbackAppCheck}try {
    if (!__app && typeof window.App === "function") __app = window.App;
    if (!__app) {
      if (window.__gu && window.__gu.reportError) window.__gu.reportError(new Error("widget: export a default React component (e.g. export default function App)"));
      return;
    }
    var root = window.ReactDOMClient.createRoot(document.body);
    root.render(window.React.createElement(__app, (window.__gu && window.__gu.state) || {}));
    if (window.__gu && window.__gu.onDestroy) window.__gu.onDestroy(function () { root.unmount(); });
  } catch (err) {
    try { if (window.__gu && window.__gu.reportError) window.__gu.reportError(err); else if (window.__gu) window.__gu.error = String(err); } catch {}
  }
})();
`;
}
