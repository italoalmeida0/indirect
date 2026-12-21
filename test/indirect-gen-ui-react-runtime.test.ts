import { describe, expect, test } from "bun:test";
import { REACT_RUNTIME_JS } from "../web/src/indirect-code/components/generative-ui/react-runtime";

type MockListenerEntry = { fn: (e: unknown) => void; capture: boolean };

type MockNode = {
  nodeType: number;
  tagName?: string;
  namespaceURI?: string;
  nodeValue?: string;
  parentNode: MockNode | null;
  childNodes: MockNode[];
  attrs: Record<string, string>;
  nsAttrs: Record<string, { ns: string; value: string }>;
  style: Record<string, string>;
  listeners: Record<string, Array<(e: unknown) => void>>;
  listenerEntries: Record<string, MockListenerEntry[]>;
  firstChild: MockNode | null;
  nextSibling: MockNode | null;
  isConnected: boolean;
  textContent: string;
  innerHTML: string;
  value: any;
  checked?: boolean;
  selected?: boolean;
  multiple?: boolean;
  muted?: boolean;
  type?: string;
  selectionStart: number;
  selectionEnd: number;
  valueWrites: number;
  focusCount: number;
  __guKeyCount?: number;
  __guHasKey?: boolean;
  focus(): void;
  appendChild(child: MockNode): MockNode;
  insertBefore(child: MockNode, ref: MockNode | null): MockNode;
  removeChild(child: MockNode): MockNode;
  getAttribute(k: string): string | null;
  setAttribute(k: string, v: string): void;
  removeAttribute(k: string): void;
  setAttributeNS(ns: string, qname: string, v: string): void;
  removeAttributeNS(ns: string, local: string): void;
  addEventListener(type: string, fn: (e: unknown) => void, capture?: boolean): void;
  removeEventListener(type: string, fn: (e: unknown) => void, capture?: boolean): void;
};

function makeNode(
  nodeType: number,
  init: { tagName?: string; namespaceURI?: string; nodeValue?: string; doc?: { body: MockNode; activeElement: MockNode | null } } = {},
): MockNode {
  let _value: any = undefined;
  const node: MockNode = {
    nodeType,
    tagName: init.tagName,
    namespaceURI: init.namespaceURI ?? "http://www.w3.org/1999/xhtml",
    nodeValue: init.nodeValue ?? "",
    parentNode: null,
    childNodes: [],
    attrs: {},
    nsAttrs: {},
    style: {},
    listeners: {},
    listenerEntries: {},
    selectionStart: 0,
    selectionEnd: 0,
    valueWrites: 0,
    focusCount: 0,
    get isConnected(): boolean {
      let cur: MockNode | null = node;
      while (cur) {
        if (init.doc && cur === init.doc.body) return true;
        if (cur.tagName === "BODY") return true;
        cur = cur.parentNode;
      }
      return false;
    },
    get value() {
      return _value;
    },
    set value(v: any) {
      this.valueWrites++;
      let s = String(v);
      // Simulate real browser <input type="range"> clamping when min/max/step are absent or set.
      const isRange = (this.tagName === "INPUT") && ((this.attrs.type || this.type) === "range");
      if (isRange) {
        const min = this.attrs.min !== undefined ? Number(this.attrs.min) : 0;
        const max = this.attrs.max !== undefined ? Number(this.attrs.max) : 100;
        const step = this.attrs.step !== undefined && this.attrs.step !== "any" ? Number(this.attrs.step) : 1;
        let num = Number(s);
        if (!Number.isFinite(num)) num = (min + max) / 2;
        if (num < min) num = min;
        if (num > max) num = max;
        if (Number.isFinite(step) && step > 0) {
          num = min + Math.round((num - min) / step) * step;
          num = Number(num.toFixed(10));
        }
        s = String(num);
      }
      _value = s;
      // Simulate browser resetting text cursor to end whenever .value is assigned!
      this.selectionStart = s.length;
      this.selectionEnd = s.length;
    },
    focus() {
      this.focusCount++;
      if (init.doc) init.doc.activeElement = this;
    },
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
      if (v) this.appendChild(makeNode(3, { nodeValue: String(v), doc: init.doc }));
    },
    get innerHTML(): string {
      return this.textContent;
    },
    set innerHTML(_v: string) {
      this.childNodes.forEach((c) => (c.parentNode = null));
      this.childNodes = [];
    },
    appendChild(child: MockNode) {
      return this.insertBefore(child, null);
    },
    insertBefore(child: MockNode, ref: MockNode | null) {
      if (child.parentNode) child.parentNode.removeChild(child);
      child.parentNode = this;
      if (ref == null) {
        this.childNodes.push(child);
      } else {
        const idx = this.childNodes.indexOf(ref);
        if (idx === -1) this.childNodes.push(child);
        else this.childNodes.splice(idx, 0, child);
      }
      return child;
    },
    removeChild(child: MockNode) {
      const idx = this.childNodes.indexOf(child);
      if (idx >= 0) {
        this.childNodes.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    },
    getAttribute(k: string) {
      return Object.prototype.hasOwnProperty.call(this.attrs, k) ? this.attrs[k] : null;
    },
    setAttribute(k: string, v: string) {
      this.attrs[k] = String(v);
      if (k === "type") this.type = String(v);
    },
    removeAttribute(k: string) {
      delete this.attrs[k];
      if (k === "type") delete this.type;
    },
    setAttributeNS(ns: string, qname: string, v: string) {
      this.nsAttrs[qname] = { ns, value: String(v) };
    },
    removeAttributeNS(ns: string, local: string) {
      for (const k of Object.keys(this.nsAttrs)) {
        if (this.nsAttrs[k].ns === ns && (k === local || k.endsWith(":" + local))) {
          delete this.nsAttrs[k];
        }
      }
    },
    addEventListener(type: string, fn: (e: unknown) => void, capture = false) {
      (this.listeners[type] ||= []).push(fn);
      (this.listenerEntries[type] ||= []).push({ fn, capture: !!capture });
    },
    removeEventListener(type: string, fn: (e: unknown) => void, capture = false) {
      const entries = this.listenerEntries[type];
      if (entries) {
        const ei = entries.findIndex((e) => e.fn === fn && e.capture === !!capture);
        if (ei >= 0) entries.splice(ei, 1);
      }
      const arr = this.listeners[type];
      if (!arr) return;
      const idx = arr.indexOf(fn);
      if (idx >= 0) arr.splice(idx, 1);
    },
  };
  return node;
}

function dispatchMockEvent(target: MockNode, type: string, init: Record<string, any> = {}) {
  const bubbles = init.bubbles !== undefined ? !!init.bubbles : true;
  let stopped = false;
  let defaultPrevented = false;
  const ev: Record<string, any> = {
    type,
    bubbles,
    target,
    currentTarget: target,
    get defaultPrevented() {
      return defaultPrevented;
    },
    preventDefault() {
      defaultPrevented = true;
    },
    stopPropagation() {
      stopped = true;
    },
    stopImmediatePropagation() {
      stopped = true;
    },
    ...init,
  };
  // Build propagation path from root -> target.
  const path: MockNode[] = [];
  for (let cur: MockNode | null = target; cur; cur = cur.parentNode) path.push(cur);
  // Capture phase (root -> target)
  for (let i = path.length - 1; i >= 0 && !stopped; i--) {
    const node = path[i];
    const entries = [...(node.listenerEntries[type] ?? [])];
    for (const entry of entries) {
      if (!entry.capture) continue;
      ev.currentTarget = node;
      entry.fn.call(node, ev);
      if (stopped) break;
    }
  }
  // Bubble phase (target -> root)
  for (let i = 0; i < path.length && !stopped; i++) {
    if (i > 0 && !bubbles) break;
    const node = path[i];
    const entries = [...(node.listenerEntries[type] ?? [])];
    for (const entry of entries) {
      if (entry.capture) continue;
      ev.currentTarget = node;
      entry.fn.call(node, ev);
      if (stopped) break;
    }
  }
  return ev;
}

function bootRuntime() {
  const docRef: { body: MockNode; activeElement: MockNode | null } = {
    body: null as any,
    activeElement: null,
  };
  const body = makeNode(1, { tagName: "BODY", doc: docRef });
  docRef.body = body;
  const document = {
    body,
    get activeElement() {
      return docRef.activeElement;
    },
    createElement: (tag: string) => makeNode(1, { tagName: tag.toUpperCase(), doc: docRef }),
    createElementNS: (ns: string, tag: string) => makeNode(1, { tagName: tag, namespaceURI: ns, doc: docRef }),
    createTextNode: (text: string) => makeNode(3, { nodeValue: String(text), doc: docRef }),
    createComment: (text: string) => makeNode(8, { nodeValue: String(text), doc: docRef }),
  };
  const win: Record<string, any> = {
    document,
    __gu: { reportError: (e: unknown) => { throw e; } },
  };
  // Evaluate embedded runtime in an isolated function scope with mock window/document.
  const fn = new Function("window", "document", REACT_RUNTIME_JS);
  fn(win, document);
  const flush = () => new Promise<void>((resolve) => queueMicrotask(() => queueMicrotask(resolve)));
  return {
    React: win.React as any,
    ReactDOM: win.ReactDOM as any,
    ReactDOMClient: win.ReactDOMClient as any,
    win,
    document,
    body,
    flush,
  };
}

describe("generative-ui embedded React runtime", () => {
  test("createContext / useContext propagates provider updates through deep descendants and React.memo boundaries", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, createContext, useContext, useState, memo } = React;

    const ThemeCtx = createContext("default");
    let memoRenders = 0;
    let setTheme!: (v: string) => void;
    let setUnrelated!: (n: number) => void;

    function Leaf() {
      const val = useContext(ThemeCtx);
      return h("span", null, `leaf:${val}`);
    }

    const MemoMid = memo(function MemoMid() {
      memoRenders++;
      return h("div", null, h(Leaf, null));
    });

    function App() {
      const [theme, _setTheme] = useState("one");
      const [other, _setOther] = useState(0);
      setTheme = _setTheme;
      setUnrelated = _setOther;
      return h(
        ThemeCtx.Provider,
        { value: theme },
        h(MemoMid, null),
        h(ThemeCtx.Consumer, null, (v: string) => h("em", null, `|consumer:${v}`)),
        h("b", null, `|other:${other}`),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("leaf:one|consumer:one|other:0");
    expect(memoRenders).toBe(1);

    // Unrelated state update keeps Provider value unchanged -> React.memo bails out cleanly.
    setUnrelated(1);
    await flush();
    expect(body.textContent).toBe("leaf:one|consumer:one|other:1");
    expect(memoRenders).toBe(1);

    // Updating Provider value MUST propagate through MemoMid and Consumer.
    setTheme("two");
    await flush();
    expect(body.textContent).toBe("leaf:two|consumer:two|other:1");
    expect(memoRenders).toBe(2);

    setTheme("three");
    await flush();
    expect(body.textContent).toBe("leaf:three|consumer:three|other:1");
    expect(memoRenders).toBe(3);

    root.unmount();
  });

  test("React.memo and PureComponent allow internal and descendant useState updates without freezing", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState, memo, PureComponent } = React;

    let incMemo!: () => void;
    let incNested!: () => void;
    let setParentTick!: (n: number) => void;
    let memoCount = 0;

    const MemoCounter = memo(function MemoCounter({ label }: { label: string }) {
      memoCount++;
      const [n, setN] = useState(0);
      incMemo = () => setN((x: number) => x + 1);
      return h("span", null, `${label}:${n}`);
    });

    function DeepChild() {
      const [v, setV] = useState(10);
      incNested = () => setV((x: number) => x + 5);
      return h("span", null, `|deep:${v}`);
    }

    class PureWrapper extends PureComponent {
      render() {
        return h("div", null, h(DeepChild, null));
      }
    }

    function App() {
      const [tick, setTick] = useState(0);
      setParentTick = setTick;
      return h("div", null, h(MemoCounter, { label: "cnt" }), h(PureWrapper, { fixed: 1 }), h("i", null, `|t:${tick}`));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("cnt:0|deep:10|t:0");
    expect(memoCount).toBe(1);

    // Parent re-render with unchanged props: MemoCounter skips render.
    setParentTick(1);
    await flush();
    expect(body.textContent).toBe("cnt:0|deep:10|t:1");
    expect(memoCount).toBe(1);

    // Own useState inside React.memo MUST update DOM.
    incMemo();
    await flush();
    expect(body.textContent).toBe("cnt:1|deep:10|t:1");
    expect(memoCount).toBe(2);

    // Descendant useState inside PureComponent MUST update DOM.
    incNested();
    await flush();
    expect(body.textContent).toBe("cnt:1|deep:15|t:1");

    root.unmount();
  });

  test("unkeyed conditional siblings match positionally and never steal hooks or DOM; keyed items never match unkeyed", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState, useEffect } = React;

    const setters: Record<string, (v: string) => void> = {};
    const unmounted: string[] = [];
    let setShowA!: (v: boolean) => void;

    function Panel({ name }: { name: string }) {
      const [text, setText] = useState(`${name}_init`);
      setters[name] = setText;
      useEffect(() => {
        return () => {
          unmounted.push(name);
        };
      }, [name]);
      return h("p", null, `${name}=${text};`);
    }

    function App() {
      const [showA, _setShowA] = useState(true);
      setShowA = _setShowA;
      return h("section", null, showA ? h(Panel, { name: "A" }) : null, h(Panel, { name: "B" }));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("A=A_init;B=B_init;");

    setters.A("A_edited");
    setters.B("B_edited");
    await flush();
    expect(body.textContent).toBe("A=A_edited;B=B_edited;");

    // Hiding A must unmount A and keep B's own state intact (NOT steal A's state).
    setShowA(false);
    await flush();
    expect(body.textContent).toBe("B=B_edited;");
    expect(unmounted).toEqual(["A"]);

    // Showing A again mounts fresh A without disturbing B.
    setShowA(true);
    await flush();
    expect(body.textContent).toBe("A=A_init;B=B_edited;");

    root.unmount();
  });

  test("unmatched keyed sibling never steals an unkeyed sibling, and dynamic keyed arrays preserve trailing sibling state", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState } = React;

    let setFooterVal!: (v: string) => void;
    let setItems!: (xs: string[]) => void;

    function Footer() {
      const [val, setVal] = useState("foot0");
      setFooterVal = setVal;
      return h("footer", null, val);
    }

    function App() {
      const [items, _setItems] = useState(["x", "y"]);
      setItems = _setItems;
      return h(
        "div",
        null,
        items.map((id: string) => h("span", { key: id }, `${id},`)),
        h(Footer, null),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("x,y,foot0");

    setFooterVal("foot_kept");
    await flush();
    expect(body.textContent).toBe("x,y,foot_kept");

    // Growing and reordering the keyed list must keep Footer mounted with its state intact.
    setItems(["y", "z", "x"]);
    await flush();
    expect(body.textContent).toBe("y,z,x,foot_kept");

    root.unmount();
  });

  test("unmatched keyed sibling of same type never falls through and steals an unkeyed sibling", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState } = React;

    const setters: Record<string, (v: string) => void> = {};
    let setKey!: (k: string) => void;

    function Box({ id }: { id: string }) {
      const [val, setVal] = useState(`${id}:0`);
      setters[id] = setVal;
      return h("span", null, `${val}|`);
    }

    function App() {
      const [k, _setKey] = useState("k1");
      setKey = _setKey;
      return h("div", null, h(Box, { key: k, id: k }), h(Box, { id: "unkeyed" }));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    setters.k1("k1:edited");
    setters.unkeyed("unkeyed:edited");
    await flush();
    expect(body.textContent).toBe("k1:edited|unkeyed:edited|");

    // Changing k1 -> k2 must mount fresh k2 and NEVER steal unkeyed's fiber/hooks.
    setKey("k2");
    await flush();
    expect(body.textContent).toBe("k2:0|unkeyed:edited|");

    root.unmount();
  });

  test("findDomParent uses root.__container (not undefined root.dom) for custom mount containers", () => {
    const { React, ReactDOMClient, document } = bootRuntime();
    const { createElement: h } = React;

    const svgContainer = document.createElementNS("http://www.w3.org/2000/svg", "svg");
    const root = ReactDOMClient.createRoot(svgContainer);
    root.render(h(React.Fragment, null, h("a", null, "svg-link")));

    // Because svgContainer is in the SVG namespace, a tag-local <a> directly
    // inside a top-level Fragment resolves its namespace through findDomParent ->
    // root.__container (SVG_NS) instead of falling back to HTML document.body.
    const anchor = svgContainer.childNodes.find((n: MockNode) => n.nodeType === 1);
    expect(anchor?.namespaceURI).toBe("http://www.w3.org/2000/svg");
    root.unmount();
  });

  test("imperative ref.current.textContent updates survive unchanged re-renders and cleanly reset on prop change (zero doubling)", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let displayRef!: { current: MockNode | null };
    let setLaps!: (n: number) => void;
    let setInitial!: (v: string) => void;

    function Stopwatch() {
      const ref = useRef(null);
      displayRef = ref;
      const [laps, _setLaps] = useState(0);
      const [initial, _setInitial] = useState("00:00.00");
      setLaps = _setLaps;
      setInitial = _setInitial;
      return h(
        "div",
        null,
        h("div", { ref, id: "timer" }, initial),
        h("span", null, `laps:${laps}`),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Stopwatch, null));
    expect(displayRef.current?.textContent).toBe("00:00.00");

    // Imperative rAF update detaches any previous TextNode and replaces with "00:01.69".
    displayRef.current!.textContent = "00:01.69";
    expect(displayRef.current?.textContent).toBe("00:01.69");

    // Unrelated parent re-render (clicking Lap) keeps the same JSX child "00:00.00":
    // React 18 single-text-child reconciliation preserves "00:01.69" with zero doubling.
    setLaps(1);
    await flush();
    expect(displayRef.current?.textContent).toBe("00:01.69");
    expect(displayRef.current?.childNodes).toHaveLength(1);

    // Changing the JSX text prop cleanly replaces imperative textContent with zero doubling.
    setInitial("00:00.01");
    await flush();
    expect(displayRef.current?.textContent).toBe("00:00.01");
    expect(displayRef.current?.childNodes).toHaveLength(1);

    // Imperative update followed by reset to "00:00.00" also produces exact single text.
    displayRef.current!.textContent = "00:04.20";
    setInitial("00:00.00");
    await flush();
    expect(displayRef.current?.textContent).toBe("00:00.00");
    expect(displayRef.current?.childNodes).toHaveLength(1);

    root.unmount();
  });

  test("transitions between single-text, element children, and empty preserve exact DOM and unmount child hooks", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState, useEffect } = React;

    let setMode!: (m: "text" | "el" | "empty") => void;
    let unmounted = 0;

    function Inner() {
      useEffect(() => () => { unmounted++; }, []);
      return h("strong", null, "rich");
    }

    function App() {
      const [mode, _setMode] = useState("text");
      setMode = _setMode;
      return h(
        "div",
        null,
        mode === "text" ? "plain" : mode === "el" ? h(Inner, null) : null,
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("plain");

    setMode("el");
    await flush();
    expect(body.textContent).toBe("rich");

    setMode("text");
    await flush();
    expect(body.textContent).toBe("plain");
    expect(unmounted).toBe(1);

    setMode("empty");
    await flush();
    expect(body.textContent).toBe("");

    setMode("text");
    await flush();
    expect(body.textContent).toBe("plain");

    root.unmount();
  });

  test("empty ref container keeps imperatively mounted Leaflet/Three.js DOM children untouched across re-renders", async () => {
    const { React, ReactDOMClient, document, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let mapRef!: { current: MockNode | null };
    let setZoom!: (z: number) => void;

    function MapWidget() {
      const ref = useRef(null);
      mapRef = ref;
      const [zoom, _setZoom] = useState(12);
      setZoom = _setZoom;
      return h("div", null, h("div", { ref, "data-zoom": String(zoom) }), h("span", null, `z:${zoom}`));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(MapWidget, null));
    const leafletPane = document.createElement("canvas");
    leafletPane.setAttribute("data-engine", "three.js");
    mapRef.current!.appendChild(leafletPane);

    setZoom(15);
    await flush();
    expect(mapRef.current?.childNodes).toEqual([leafletPane]);
    expect(mapRef.current?.attrs["data-zoom"]).toBe("15");

    root.unmount();
  });

  test("mixed text + element siblings prune stray detached text nodes on imperative textContent overwrite", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let boxRef!: { current: MockNode | null };
    let setLabel!: (v: string) => void;

    function Mixed() {
      const ref = useRef(null);
      boxRef = ref;
      const [label, _setLabel] = useState("00:00");
      setLabel = _setLabel;
      return h("div", { ref }, h("span", null, "Time:"), label);
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Mixed, null));
    expect(boxRef.current?.textContent).toBe("Time:00:00");

    // Imperative textContent wipes the managed span and text node, leaving a stray TextNode.
    boxRef.current!.textContent = "00:01";
    expect(boxRef.current?.textContent).toBe("00:01");

    // Next React render must NOT keep the stray "00:01" alongside the managed nodes.
    setLabel("00:02");
    await flush();
    expect(boxRef.current?.textContent).toBe("Time:00:02");

    root.unmount();
  });

  test("mixed-sibling detached text node is pruned cleanly when that text sibling unmounts", async () => {
    const { React, ReactDOMClient, document, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let boxRef!: { current: MockNode | null };
    let unmanagedRef!: { current: MockNode | null };
    let setShow!: (v: boolean) => void;

    function ConditionalMixed() {
      const ref = useRef(null);
      const mapRef = useRef(null);
      boxRef = ref;
      unmanagedRef = mapRef;
      const [show, _setShow] = useState(true);
      setShow = _setShow;
      return h(
        "section",
        null,
        h("div", { ref }, show ? "00:00" : null, h("span", null, "badge")),
        h("div", { ref: mapRef }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(ConditionalMixed, null));
    expect(boxRef.current?.textContent).toBe("00:00badge");

    // Mount an imperative child inside the empty unmanaged container too.
    const imperativeEl = document.createElement("canvas");
    const imperativeText = document.createTextNode("custom");
    unmanagedRef.current!.appendChild(imperativeEl);
    unmanagedRef.current!.appendChild(imperativeText);

    // Imperative textContent detaches the managed "00:00" text node and leaves a stray "00:01".
    boxRef.current!.textContent = "00:01";
    expect(boxRef.current?.textContent).toBe("00:01");

    // Unmounting the conditional text sibling must prune the stray "00:01" text node
    // and restore only <span>badge</span>, while leaving empty unmanaged containers intact.
    setShow(false);
    await flush();
    expect(boxRef.current?.textContent).toBe("badge");
    expect(boxRef.current?.childNodes).toHaveLength(1);
    expect(boxRef.current?.childNodes[0]?.tagName).toBe("SPAN");
    expect(unmanagedRef.current?.childNodes).toEqual([imperativeEl, imperativeText]);

    root.unmount();
  });

  test("controlled inputs preserve cursor position, restore rejected/clamped edits and locked checkboxes", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let textRef!: { current: MockNode | null };
    let noDigitsRef!: { current: MockNode | null };
    let lockedBoxRef!: { current: MockNode | null };
    let fixedRef!: { current: MockNode | null };

    function Form() {
      const tRef = useRef(null);
      const ndRef = useRef(null);
      const lbRef = useRef(null);
      const fRef = useRef(null);
      textRef = tRef;
      noDigitsRef = ndRef;
      lockedBoxRef = lbRef;
      fixedRef = fRef;

      const [text, setText] = useState("hello world");
      const [alpha, setAlpha] = useState("abc");
      return h(
        "div",
        null,
        h("input", {
          ref: tRef,
          value: text,
          onChange: (e: any) => setText(e.target.value),
        }),
        h("input", {
          ref: ndRef,
          value: alpha,
          onChange: (e: any) => {
            if (!/\d/.test(e.target.value)) setAlpha(e.target.value);
          },
        }),
        h("input", {
          ref: lbRef,
          type: "checkbox",
          checked: true,
          onChange: () => {},
        }),
        h("input", {
          ref: fRef,
          value: "fixed",
        }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Form, null));

    // Typing in the middle of a controlled input must NOT overwrite dom.value when equal, keeping selectionStart intact.
    const input = textRef.current!;
    const writesBefore = input.valueWrites;
    input.value = "hello! world";
    input.selectionStart = 6;
    input.selectionEnd = 6;
    const writesAfterUserEdit = input.valueWrites;
    expect(writesAfterUserEdit).toBe(writesBefore + 1);
    dispatchMockEvent(input, "input");
    await flush();
    expect(input.value).toBe("hello! world");
    expect(input.valueWrites).toBe(writesAfterUserEdit);
    expect(input.selectionStart).toBe(6);

    // Rejected edit (digits blocked, state unchanged) restores DOM back to React state.
    const nd = noDigitsRef.current!;
    nd.value = "abc9";
    dispatchMockEvent(nd, "input");
    await flush();
    expect(nd.value).toBe("abc");

    // Locked controlled checkbox restores checked=true when user clicks it.
    const cb = lockedBoxRef.current!;
    expect(cb.checked).toBe(true);
    cb.checked = false;
    dispatchMockEvent(cb, "input");
    dispatchMockEvent(cb, "change");
    await flush();
    expect(cb.checked).toBe(true);

    // Controlled input without an onChange handler still restores DOM value.
    const fixed = fixedRef.current!;
    fixed.value = "tampered";
    dispatchMockEvent(fixed, "input");
    await flush();
    expect(fixed.value).toBe("fixed");

    root.unmount();
  });

  test("range value applies after type/min/max/step, select/select-multiple apply after options mount, muted & autoFocus work", async () => {
    const { React, ReactDOMClient, body, document, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let rangeRef1!: { current: MockNode | null };
    let rangeRef2!: { current: MockNode | null };
    let selectRef!: { current: MockNode | null };
    let multiRef!: { current: MockNode | null };
    let videoRef!: { current: MockNode | null };
    let focusRef!: { current: MockNode | null };
    let setMulti!: (v: string[]) => void;
    let setMuted!: (m: boolean) => void;

    function Controls() {
      rangeRef1 = useRef(null);
      rangeRef2 = useRef(null);
      selectRef = useRef(null);
      multiRef = useRef(null);
      videoRef = useRef(null);
      focusRef = useRef(null);
      const [multi, _setMulti] = useState(["a", "c"]);
      const [muted, _setMuted] = useState(true);
      setMulti = _setMulti;
      setMuted = _setMuted;
      return h(
        "div",
        null,
        // Value listed BEFORE min/max/step and even before type="range"!
        h("input", { ref: rangeRef1, type: "range", value: 0.25, min: 0, max: 1, step: 0.01 }),
        h("input", { ref: rangeRef2, value: 0.75, min: 0, max: 1, step: 0.01, type: "range" }),
        h(
          "select",
          { ref: selectRef, value: "b" },
          h("option", { value: "a" }, "A"),
          h("option", { value: "b" }, "B"),
        ),
        h(
          "select",
          { ref: multiRef, multiple: true, value: multi },
          h("option", { value: "a" }, "A"),
          h(
            "optgroup",
            { label: "Group" },
            h("option", { value: "b" }, "B"),
            h("option", { value: "c" }, "C"),
          ),
        ),
        h("video", { ref: videoRef, muted }),
        h("input", { ref: focusRef, autoFocus: true }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Controls, null));

    expect(rangeRef1.current?.value).toBe("0.25");
    expect(rangeRef2.current?.value).toBe("0.75");
    expect(selectRef.current?.value).toBe("b");

    const optA = multiRef.current!.childNodes[0];
    const optGroup = multiRef.current!.childNodes[1];
    const optB = optGroup.childNodes[0];
    const optC = optGroup.childNodes[1];
    expect(optA.selected).toBe(true);
    expect(optB.selected).toBe(false);
    expect(optC.selected).toBe(true);

    expect(videoRef.current?.muted).toBe(true);
    expect(focusRef.current?.focusCount).toBe(1);
    expect(document.activeElement).toBe(focusRef.current);

    setMulti(["b"]);
    setMuted(false);
    await flush();
    expect(optA.selected).toBe(false);
    expect(optB.selected).toBe(true);
    expect(optC.selected).toBe(false);
    expect(videoRef.current?.muted).toBe(false);
    // autoFocus only fires on mount, never again on update.
    expect(focusRef.current?.focusCount).toBe(1);

    root.unmount();
  });

  test("enumerated attrs, boolean attrs, className/htmlFor/aria/data null & false hygiene", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let cardRef!: { current: MockNode | null };
    let btnRef!: { current: MockNode | null };
    let labelRef!: { current: MockNode | null };
    let setFlag!: (v: boolean) => void;

    function Hygiene() {
      cardRef = useRef(null);
      btnRef = useRef(null);
      labelRef = useRef(null);
      const [flag, _setFlag] = useState(false);
      setFlag = _setFlag;
      return h(
        "div",
        null,
        h("div", {
          ref: cardRef,
          draggable: flag,
          contentEditable: flag,
          spellCheck: flag,
          translate: flag,
          className: flag && "active",
          "aria-label": flag ? "open" : null,
          "aria-pressed": flag,
          "data-id": flag ? "123" : undefined,
          "data-empty": null,
        }),
        h("button", {
          ref: btnRef,
          disabled: flag ? 1 : 0,
          readOnly: flag ? "yes" : "",
          hidden: 0,
          required: "",
          open: 0,
          loop: 0,
          controls: 0,
          playsInline: 0,
          noValidate: 0,
          formNoValidate: 0,
          reversed: 0,
          allowFullScreen: 0,
        }),
        h("label", { ref: labelRef, htmlFor: flag ? "field-1" : null }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Hygiene, null));

    // Enumerated attributes MUST be explicit "false" (never removed or "")
    expect(cardRef.current?.attrs.draggable).toBe("false");
    expect(cardRef.current?.attrs.contenteditable).toBe("false");
    expect(cardRef.current?.attrs.spellcheck).toBe("false");
    expect(cardRef.current?.attrs.translate).toBe("false");
    // Hygiene: false/null/undefined never serialize as "false"/"null"/"undefined"
    expect("class" in cardRef.current!.attrs).toBe(false);
    expect("aria-label" in cardRef.current!.attrs).toBe(false);
    expect(cardRef.current?.attrs["aria-pressed"]).toBe("false");
    expect("data-id" in cardRef.current!.attrs).toBe(false);
    expect("data-empty" in cardRef.current!.attrs).toBe(false);
    expect("for" in labelRef.current!.attrs).toBe(false);
    // Boolean attrs coerce truthiness: 0 and "" remove the attribute
    expect("disabled" in btnRef.current!.attrs).toBe(false);
    expect("readonly" in btnRef.current!.attrs).toBe(false);
    expect("hidden" in btnRef.current!.attrs).toBe(false);
    expect("required" in btnRef.current!.attrs).toBe(false);
    expect("playsinline" in btnRef.current!.attrs).toBe(false);

    setFlag(true);
    await flush();
    expect(cardRef.current?.attrs.draggable).toBe("true");
    expect(cardRef.current?.attrs.contenteditable).toBe("true");
    expect(cardRef.current?.attrs.spellcheck).toBe("true");
    expect(cardRef.current?.attrs.translate).toBe("true");
    expect(cardRef.current?.attrs.class).toBe("active");
    expect(cardRef.current?.attrs["aria-label"]).toBe("open");
    expect(cardRef.current?.attrs["aria-pressed"]).toBe("true");
    expect(cardRef.current?.attrs["data-id"]).toBe("123");
    expect(labelRef.current?.attrs.for).toBe("field-1");
    expect(btnRef.current?.attrs.disabled).toBe("");
    expect(btnRef.current?.attrs.readonly).toBe("");

    setFlag(false);
    await flush();
    expect(cardRef.current?.attrs.draggable).toBe("false");
    expect("class" in cardRef.current!.attrs).toBe(false);
    expect("aria-label" in cardRef.current!.attrs).toBe(false);
    expect("data-id" in cardRef.current!.attrs).toBe(false);
    expect("for" in labelRef.current!.attrs).toBe(false);
    expect("disabled" in btnRef.current!.attrs).toBe(false);

    root.unmount();
  });

  test("refs detach old before attaching new on key/type swaps, callback refs see connected DOM, class ref receives instance", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState, Component, createRef } = React;

    const events: string[] = [];
    let setLevel!: (n: number) => void;
    let setMode!: (m: "input" | "textarea") => void;
    let sharedObjRef!: { current: MockNode | null };
    let swapObjRef!: { current: MockNode | null };
    const classRef = createRef();

    class WidgetClass extends Component {
      ping() {
        return "pong";
      }
      render() {
        return h("span", null, "cls");
      }
    }

    function App() {
      const [level, _setLevel] = useState(1);
      const [mode, _setMode] = useState("input");
      setLevel = _setLevel;
      setMode = _setMode;
      const cRef = useRef(null);
      const sRef = useRef(null);
      sharedObjRef = cRef;
      swapObjRef = sRef;

      return h(
        "div",
        null,
        h("canvas", {
          key: level,
          "data-level": String(level),
          ref: (el: MockNode | null) => {
            cRef.current = el;
            events.push(el ? `attach:${el.attrs["data-level"]}:connected=${el.isConnected}` : "detach");
          },
        }),
        mode === "input"
          ? h("input", { ref: sRef, "data-kind": "input" })
          : h("textarea", { ref: sRef, "data-kind": "textarea" }),
        h(WidgetClass, { ref: classRef }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));

    expect(events).toEqual(["attach:1:connected=true"]);
    expect(sharedObjRef.current?.attrs["data-level"]).toBe("1");
    expect(swapObjRef.current?.attrs["data-kind"]).toBe("input");
    expect(classRef.current).toBeInstanceOf(WidgetClass);
    expect(classRef.current.ping()).toBe("pong");

    // Key change MUST detach old canvas ref BEFORE attaching new canvas ref (never wipes to null).
    setLevel(2);
    setMode("textarea");
    await flush();

    expect(events).toEqual([
      "attach:1:connected=true",
      "detach",
      "attach:2:connected=true",
    ]);
    expect(sharedObjRef.current?.attrs["data-level"]).toBe("2");
    expect(swapObjRef.current?.attrs["data-kind"]).toBe("textarea");
    expect(swapObjRef.current?.isConnected).toBe(true);

    root.unmount();
    expect(classRef.current).toBeNull();
  });

  test("subtree-scoped leaf setState never re-runs App/sibling/React.memo, ignores unmounted setState, and memo(forwardRef) tracks ref", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useState, memo, forwardRef, createRef } = React;

    let appRenders = 0;
    let stageRenders = 0;
    let memoBoxRenders = 0;
    let fwdRenders = 0;
    let setHud!: (n: number) => void;
    let setShowLeaf!: (b: boolean) => void;
    let setUseRefB!: (b: boolean) => void;
    let staleLeafSetter!: (n: number) => void;

    const refA = createRef();
    const refB = createRef();

    function CanvasStage() {
      stageRenders++;
      return h("canvas", null);
    }

    function LeafHud() {
      const [score, _setScore] = useState(0);
      setHud = _setScore;
      staleLeafSetter = _setScore;
      return score === 0 ? h("b", null, "score:0") : [h("b", { key: "s" }, `score:${score}`), h("i", { key: "x" }, "!")];
    }

    const MemoContainer = memo(function MemoContainer() {
      memoBoxRenders++;
      return h("section", null, h(LeafHud, null));
    });

    const MemoForward = memo(
      forwardRef(function MemoForward(props: { label: string }, ref: any) {
        fwdRenders++;
        return h("input", { ref, "data-label": props.label });
      }),
    );

    function App() {
      appRenders++;
      const [showLeaf, _setShowLeaf] = useState(true);
      const [useRefB, _setUseRefB] = useState(false);
      setShowLeaf = _setShowLeaf;
      setUseRefB = _setUseRefB;
      return h(
        "div",
        null,
        h(CanvasStage, null),
        showLeaf ? h(MemoContainer, null) : null,
        h(MemoForward, { label: "fixed", ref: useRefB ? refB : refA }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    expect(body.textContent).toBe("score:0");
    expect(appRenders).toBe(1);
    expect(stageRenders).toBe(1);
    expect(memoBoxRenders).toBe(1);
    expect(fwdRenders).toBe(1);
    expect(refA.current?.attrs["data-label"]).toBe("fixed");

    // Leaf setState updates DOM (even adding sibling nodes) WITHOUT re-running App, CanvasStage, or MemoContainer!
    setHud(42);
    await flush();
    expect(body.textContent).toBe("score:42!");
    expect(appRenders).toBe(1);
    expect(stageRenders).toBe(1);
    expect(memoBoxRenders).toBe(1);
    expect(fwdRenders).toBe(1);

    // Changing only ref on memo(forwardRef(...)) MUST re-render and switch refA -> refB.
    setUseRefB(true);
    await flush();
    expect(fwdRenders).toBe(2);
    expect(refA.current).toBeNull();
    expect(refB.current?.attrs["data-label"]).toBe("fixed");

    // Unmounting LeafHud ignores stale async setState without re-rendering App.
    setShowLeaf(false);
    await flush();
    const rendersAfterUnmount = appRenders;
    staleLeafSetter(999);
    await flush();
    expect(appRenders).toBe(rendersAfterUnmount);
    expect(body.textContent).toBe("");

    root.unmount();
  });

  test("createPortal preserves document.body siblings, propagates Context, and unmounts only its own nodes with effect cleanups", async () => {
    const { React, ReactDOM, ReactDOMClient, body, document, flush } = bootRuntime();
    const { createElement: h, createContext, useContext, useEffect, useState } = React;

    const Ctx = createContext("init");
    let setTheme!: (t: string) => void;
    let setOpen!: (o: boolean) => void;
    let portalCleaned = 0;

    // Pre-existing sibling in document.body (e.g. another host node) must NEVER be wiped.
    const preexisting = document.createElement("aside");
    preexisting.textContent = "HOST";
    body.appendChild(preexisting);

    function ModalBody() {
      const val = useContext(Ctx);
      useEffect(() => () => { portalCleaned++; }, []);
      return h("div", { id: "modal" }, `modal:${val}`);
    }

    function App() {
      const [theme, _setTheme] = useState("dark");
      const [open, _setOpen] = useState(true);
      setTheme = _setTheme;
      setOpen = _setOpen;
      return h(
        Ctx.Provider,
        { value: theme },
        h("main", null, `app:${theme}`),
        open ? ReactDOM.createPortal(h(ModalBody, null), body) : null,
      );
    }

    const appMount = document.createElement("div");
    body.appendChild(appMount);

    const root = ReactDOMClient.createRoot(appMount);
    root.render(h(App, null));

    expect(preexisting.parentNode).toBe(body);
    expect(appMount.textContent).toBe("app:dark");
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "modal" && n.textContent === "modal:dark")).toBe(true);

    // Context updates propagate into the portal without disturbing host siblings.
    setTheme("light");
    await flush();
    expect(appMount.textContent).toBe("app:light");
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "modal" && n.textContent === "modal:light")).toBe(true);
    expect(preexisting.parentNode).toBe(body);

    // Unmounting portal runs child cleanup and removes ONLY portal nodes (body & preexisting stay intact!).
    setOpen(false);
    await flush();
    expect(portalCleaned).toBe(1);
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "modal")).toBe(false);
    expect(preexisting.parentNode).toBe(body);
    expect(appMount.parentNode).toBe(body);

    root.unmount();
  });

  test("events: focusin/focusout bubbling, SyntheticEvent wrapper, frozen handlers, onChange/onInput isolation, programmatic change, and __guKeyCount", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    const log: string[] = [];
    let inputRef!: { current: MockNode | null };
    let keyBoxRef!: { current: MockNode | null };
    let setDropInput!: (b: boolean) => void;
    let setDropKeyDown!: (b: boolean) => void;

    const sharedFrozenHandler = Object.freeze((e: any) => {
      log.push(`shared:${e.type}:native=${e.nativeEvent.type}`);
    });
    const keyDownFn = Object.freeze(() => log.push("kd"));
    const keyUpFn = Object.freeze(() => log.push("ku"));

    function EventBox() {
      inputRef = useRef(null);
      keyBoxRef = useRef(null);
      const [dropInput, _setDropInput] = useState(false);
      const [dropKeyDown, _setDropKeyDown] = useState(false);
      setDropInput = _setDropInput;
      setDropKeyDown = _setDropKeyDown;

      return h(
        "div",
        {
          onFocus: (e: any) => {
            e.persist();
            e.preventDefault();
            e.stopPropagation();
            log.push(`parentFocus:${e.isDefaultPrevented()}:${e.isPropagationStopped()}:${e.nativeEvent.type}`);
          },
          onBlur: (e: any) => log.push(`parentBlur:${e.nativeEvent.type}`),
        },
        h("input", {
          ref: inputRef,
          onChange: sharedFrozenHandler,
          onInput: dropInput ? undefined : sharedFrozenHandler,
        }),
        h("div", {
          ref: keyBoxRef,
          onKeyDown: dropKeyDown ? undefined : keyDownFn,
          onKeyUp: keyUpFn,
        }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(EventBox, null));

    // Focus/blur map to focusin/focusout and bubble from child input to parent div.
    dispatchMockEvent(inputRef.current!, "focusin");
    dispatchMockEvent(inputRef.current!, "focusout");
    expect(log).toEqual([
      "parentFocus:true:true:focusin",
      "parentBlur:focusout",
    ]);

    // User input followed by browser commit change with same value fires onChange ONCE (no double-fire).
    log.length = 0;
    inputRef.current!.value = "abc";
    dispatchMockEvent(inputRef.current!, "input");
    dispatchMockEvent(inputRef.current!, "change");
    // sharedFrozenHandler fired once for onChange(input) + once for onInput(input), NOT again on change.
    expect(log).toEqual([
      "shared:input:native=input",
      "shared:input:native=input",
    ]);

    // Removing onInput MUST NOT detach onChange even though they shared the exact same frozen function!
    setDropInput(true);
    await flush();
    log.length = 0;
    inputRef.current!.value = "xyz";
    dispatchMockEvent(inputRef.current!, "change");
    expect(log).toEqual(["shared:change:native=change"]);

    // Transitioning onKeyDown from fn -> explicit undefined must decrement __guKeyCount only ONCE.
    expect(keyBoxRef.current?.__guKeyCount).toBe(2);
    expect(keyBoxRef.current?.__guHasKey).toBe(true);
    setDropKeyDown(true);
    await flush();
    expect(keyBoxRef.current?.__guKeyCount).toBe(1);
    expect(keyBoxRef.current?.__guHasKey).toBe(true);

    root.unmount();
  });

  test("bottom-up effects (all cleanups before all setups), synchronous useLayoutEffect flush before useEffect, and flushSync", async () => {
    const { React, ReactDOM, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useEffect, useLayoutEffect, useState } = React;

    const order: string[] = [];
    let setTick!: (n: number) => void;
    let setSyncVal!: (v: string) => void;

    function Child({ tick }: { tick: number }) {
      const [measured, setMeasured] = useState(0);
      useLayoutEffect(() => {
        order.push(`layout-setup:child:${tick}`);
        if (tick === 1 && measured === 0) setMeasured(100);
        return () => order.push(`layout-cleanup:child:${tick}`);
      }, [tick]);
      useEffect(() => {
        order.push(`effect-setup:child:${tick}:dom=${body.textContent}`);
        return () => order.push(`effect-cleanup:child:${tick}`);
      }, [tick]);
      return h("span", null, `m:${measured}`);
    }

    function Parent() {
      const [tick, _setTick] = useState(1);
      const [syncVal, _setSyncVal] = useState("init");
      setTick = _setTick;
      setSyncVal = _setSyncVal;
      useLayoutEffect(() => {
        order.push(`layout-setup:parent:${tick}`);
        return () => order.push(`layout-cleanup:parent:${tick}`);
      }, [tick]);
      useEffect(() => {
        order.push(`effect-setup:parent:${tick}`);
        return () => order.push(`effect-cleanup:parent:${tick}`);
      }, [tick]);
      return h("div", null, h(Child, { tick }), h("em", null, `|${syncVal}`));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(Parent, null));

    // Layout runs bottom-up (child before parent), setState inside useLayoutEffect flushes synchronously
    // BEFORE useEffect runs (so useEffect already observes m:100 in the DOM!), then useEffect runs bottom-up.
    expect(order).toEqual([
      "layout-setup:child:1",
      "layout-setup:parent:1",
      "effect-setup:child:1:dom=m:100|init",
      "effect-setup:parent:1",
    ]);

    // On update: ALL cleanups run before ALL setups in bottom-up order!
    order.length = 0;
    setTick(2);
    await flush();
    expect(order).toEqual([
      "layout-cleanup:child:1",
      "layout-cleanup:parent:1",
      "layout-setup:child:2",
      "layout-setup:parent:2",
      "effect-cleanup:child:1",
      "effect-cleanup:parent:1",
      "effect-setup:child:2:dom=m:100|init",
      "effect-setup:parent:2",
    ]);

    // flushSync commits synchronously without awaiting a microtask.
    ReactDOM.flushSync(() => setSyncVal("now"));
    expect(body.textContent).toBe("m:100|now");

    root.unmount();
  });

  test("SVG xlinkHref/tabIndex/foreignObject>a/HTML_TAGS, UNITLESS_CSS webkit props, and iterable children", () => {
    const { React, ReactDOMClient, body } = bootRuntime();
    const { createElement: h, useRef } = React;

    let svgRef!: { current: MockNode | null };
    let useElRef!: { current: MockNode | null };
    let foLinkRef!: { current: MockNode | null };
    let foOutputRef!: { current: MockNode | null };
    let svgLinkRef!: { current: MockNode | null };
    let clampRef!: { current: MockNode | null };

    function* genItems() {
      yield h("li", { key: "g1" }, "G1");
      yield h("li", { key: "g2" }, "G2");
    }

    function App() {
      svgRef = useRef(null);
      useElRef = useRef(null);
      foLinkRef = useRef(null);
      foOutputRef = useRef(null);
      svgLinkRef = useRef(null);
      clampRef = useRef(null);

      const map = new Map([
        ["a", h("b", { key: "a" }, "MA")],
        ["b", h("b", { key: "b" }, "MB")],
      ]);

      return h(
        "div",
        null,
        h(
          "svg",
          { ref: svgRef, tabIndex: 0 },
          h("use", { ref: useElRef, xlinkHref: "#icon-star" }),
          h("a", { ref: svgLinkRef, href: "#svg" }),
          h(
            "foreignObject",
            null,
            h("a", { ref: foLinkRef, href: "#html" }, "link"),
            h("output", { ref: foOutputRef }, "42"),
          ),
        ),
        h("p", {
          ref: clampRef,
          style: {
            WebkitLineClamp: 3,
            WebkitFlex: 1,
            WebkitFlexGrow: 2,
            WebkitFlexShrink: 0,
            WebkitOrder: 4,
            WebkitColumnCount: 2,
            MozColumnCount: 2,
            width: 120,
          },
        }),
        h("ul", null, new Set([h("li", { key: "s1" }, "S1"), h("li", { key: "s2" }, "S2")])),
        h("div", null, map.values()),
        h("ol", null, genItems()),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));

    expect(svgRef.current?.attrs.tabindex).toBe("0");
    expect("tab-index" in svgRef.current!.attrs).toBe(false);
    expect(useElRef.current?.nsAttrs["xlink:href"]).toEqual({
      ns: "http://www.w3.org/1999/xlink",
      value: "#icon-star",
    });
    expect(svgLinkRef.current?.namespaceURI).toBe("http://www.w3.org/2000/svg");
    expect(foLinkRef.current?.namespaceURI).toBe("http://www.w3.org/1999/xhtml");
    expect(foOutputRef.current?.namespaceURI).toBe("http://www.w3.org/1999/xhtml");

    expect(clampRef.current?.style.WebkitLineClamp).toBe("3");
    expect(clampRef.current?.style.WebkitFlex).toBe("1");
    expect(clampRef.current?.style.WebkitFlexGrow).toBe("2");
    expect(clampRef.current?.style.WebkitFlexShrink).toBe("0");
    expect(clampRef.current?.style.WebkitOrder).toBe("4");
    expect(clampRef.current?.style.WebkitColumnCount).toBe("2");
    expect(clampRef.current?.style.MozColumnCount).toBe("2");
    expect(clampRef.current?.style.width).toBe("120px");

    expect(body.textContent).toContain("S1S2");
    expect(body.textContent).toContain("MAMB");
    expect(body.textContent).toContain("G1G2");

    root.unmount();
  });

  test("useSyncExternalStore re-reads getSnapshot on render and catches pre-subscribe mutations", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useLayoutEffect, useState, useSyncExternalStore } = React;

    let store = { a: 1, b: 10 };
    const subs = new Set<() => void>();
    const subscribe = (fn: () => void) => {
      subs.add(fn);
      return () => subs.delete(fn);
    };
    const emit = () => {
      for (const fn of subs) fn();
    };

    let setKey!: (k: "a" | "b") => void;

    function Mutator() {
      useLayoutEffect(() => {
        // Mutate store AFTER Consumer rendered but BEFORE Consumer's useEffect subscribes!
        store = { ...store, a: 2 };
      }, []);
      return null;
    }

    function Consumer({ k }: { k: "a" | "b" }) {
      const val = useSyncExternalStore(subscribe, () => store[k]);
      return h("span", null, `${k}=${val}`);
    }

    function App() {
      const [k, _setKey] = useState("a");
      setKey = _setKey;
      return h("div", null, h(Consumer, { k }), h(Mutator, null));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    await flush();
    // Caught mutation that occurred before useEffect subscribed!
    expect(body.textContent).toBe("a=2");

    // Switching selector prop re-reads getSnapshot immediately on render!
    setKey("b");
    await flush();
    expect(body.textContent).toBe("b=10");

    // External notification updates subscribed consumer.
    store = { ...store, b: 25 };
    emit();
    await flush();
    expect(body.textContent).toBe("b=25");

    root.unmount();
  });

  test("React.Children filters null/undefined/boolean, Context value={undefined} & React 19 <Ctx value> shorthand", () => {
    const { React, ReactDOMClient, body } = bootRuntime();
    const { createElement: h, Children, createContext, useContext } = React;

    const sample = [null, undefined, false, true, h("span", null, "A"), new Set([h("b", null, "B"), false])];
    expect(Children.count(sample)).toBe(2);
    expect(Children.toArray(sample)).toHaveLength(2);
    const seen: number[] = [];
    Children.forEach(sample, (_c: any, idx: number) => seen.push(idx));
    expect(seen).toEqual([0, 1]);
    expect(Children.map(sample, (c: any) => c.type)).toEqual(["span", "b"]);
    expect(Children.only([false, null, h("em", null, "solo"), undefined]).type).toBe("em");

    const Ctx = createContext("fallback");
    function Reader() {
      const v = useContext(Ctx);
      return h("span", null, v === undefined ? "is-undef" : String(v));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(
      h(
        "div",
        null,
        h(Ctx.Provider, { value: undefined }, h(Reader, null)),
        "|",
        h(Ctx, { value: "react19" }, h(Reader, null)),
      ),
    );
    expect(body.textContent).toBe("is-undef|react19");

    root.unmount();
  });

  test("class components: queued setState batching + callbacks, shouldComponentUpdate, contextType, and Error Boundaries", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, Component, createContext } = React;

    const ThemeCtx = createContext("light");
    const log: string[] = [];
    const counterRef = React.createRef();
    let triggerCrash!: () => void;
    let scuRenders = 0;

    class Counter extends Component {
      static contextType = ThemeCtx;
      constructor(props: any, ctx: any) {
        super(props, ctx);
        this.state = { a: 0, b: 0 };
      }
      shouldComponentUpdate(_nextProps: any, nextState: any) {
        return nextState.a !== this.state.a || nextState.b !== this.state.b;
      }
      render() {
        scuRenders++;
        return h("span", null, `${this.context}:${this.state.a}:${this.state.b}`);
      }
    }

    class Boundary extends Component {
      constructor(props: any) {
        super(props);
        this.state = { err: null };
      }
      static getDerivedStateFromError(error: Error) {
        return { err: error.message };
      }
      componentDidCatch(error: Error) {
        log.push(`caught:${error.message}`);
      }
      render() {
        if (this.state.err) return h("div", null, `fallback:${this.state.err}`);
        return this.props.children;
      }
    }

    function Bomb() {
      const [boom, setBoom] = React.useState(false);
      triggerCrash = () => setBoom(true);
      if (boom) throw new Error("kaboom");
      return h("i", null, "|ok");
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(
      h(
        ThemeCtx.Provider,
        { value: "ocean" },
        h(Counter, { ref: counterRef }),
        h(Boundary, null, h(Bomb, null)),
      ),
    );
    expect(body.textContent).toBe("ocean:0:0|ok");
    expect(scuRenders).toBe(1);

    // Queue multiple setState calls in the same tick: none must overwrite earlier ones, and callbacks run after commit!
    counterRef.current.setState({ a: 1 }, () => log.push(`cb1:${body.textContent}`));
    counterRef.current.setState((prev: any) => ({ a: prev.a + 2, b: 5 }), () => log.push("cb2"));
    await flush();
    expect(body.textContent).toBe("ocean:3:5|ok");
    expect(log).toEqual(["cb1:ocean:3:5|ok", "cb2"]);
    expect(scuRenders).toBe(2);

    // shouldComponentUpdate returning false skips render!
    counterRef.current.setState({ a: 3, b: 5 });
    await flush();
    expect(scuRenders).toBe(2);

    // Leaf error bubbles to Error Boundary (even during subtree-scoped setState!)
    log.length = 0;
    triggerCrash();
    await flush();
    expect(body.textContent).toBe("ocean:3:5fallback:kaboom");
    expect(log).toEqual(["caught:kaboom"]);

    root.unmount();
  });

  test("jsx/jsxs/jsxDEV/__jsx preserve props.children with 3rd-arg key; exports createRef, Suspense, StrictMode, useInsertionEffect, flushSync", async () => {
    const { React, ReactDOM, ReactDOMClient, body, flush } = bootRuntime();

    expect(typeof React.createRef).toBe("function");
    expect(typeof React.useInsertionEffect).toBe("function");
    expect(typeof ReactDOM.flushSync).toBe("function");
    expect(React.Suspense).toBeDefined();
    expect(React.StrictMode).toBeDefined();
    expect(React.__jsx).toBe(React.jsx);

    // jsx(type, { children }, key) must NOT overwrite props.children with key!
    const el = React.jsx("li", { children: "hello", className: "item" }, "row-1");
    expect(el.key).toBe("row-1");
    expect(el.props.children).toBe("hello");
    expect(el.props.className).toBe("item");

    const el2 = React.jsxs("ul", { children: [el] }, 0);
    expect(el2.key).toBe("0");
    expect(el2.props.children).toEqual([el]);

    // StrictMode + Suspense with a thrown promise resolving asynchronously.
    let ready = false;
    let resolvePromise!: () => void;
    const promise = new Promise<void>((r) => { resolvePromise = r; });

    function Lazy() {
      if (!ready) throw promise;
      return React.jsx("b", { children: "loaded" });
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(
      React.jsx(React.StrictMode, {
        children: React.jsx(React.Suspense, {
          fallback: React.jsx("span", { children: "loading..." }),
          children: React.jsx(Lazy, {}),
        }),
      }),
    );
    expect(body.textContent).toBe("loading...");

    ready = true;
    resolvePromise();
    await flush();
    expect(body.textContent).toBe("loaded");

    root.unmount();
  });

  test("controlled inline onChange closures never double-fire on text blur, slider release, or flushSync checkbox toggle", async () => {
    const { React, ReactDOM, ReactDOMClient, body, flush } = bootRuntime();
    const { createElement: h, useRef, useState } = React;

    let textRef!: { current: MockNode | null };
    let sliderRef!: { current: MockNode | null };
    let checkRef!: { current: MockNode | null };
    const textEvents: string[] = [];
    const sliderEvents: number[] = [];
    const checkEvents: boolean[] = [];

    function ControlledForm() {
      textRef = useRef(null);
      sliderRef = useRef(null);
      checkRef = useRef(null);
      const [text, setText] = useState("");
      const [slider, setSlider] = useState(20);
      const [checked, setChecked] = useState(false);

      // Fresh inline closures on every render!
      return h(
        "div",
        null,
        h("input", {
          ref: textRef,
          type: "text",
          value: text,
          onChange: (e: any) => {
            textEvents.push(`${text}->${e.target.value}`);
            setText(e.target.value);
          },
        }),
        h("input", {
          ref: sliderRef,
          type: "range",
          min: 0,
          max: 100,
          value: slider,
          onChange: (e: any) => {
            const next = Number(e.target.value);
            sliderEvents.push(next);
            setSlider(next);
          },
        }),
        h("input", {
          ref: checkRef,
          type: "checkbox",
          checked,
          onChange: (e: any) => {
            const next = Boolean(e.target.checked);
            checkEvents.push(next);
            ReactDOM.flushSync(() => setChecked(next));
          },
        }),
      );
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(ControlledForm, null));

    // 1. Text input: input -> re-render (new inline closure) -> change on blur must fire ONCE.
    textRef.current!.value = "abc";
    dispatchMockEvent(textRef.current!, "input");
    await flush();
    dispatchMockEvent(textRef.current!, "change");
    await flush();
    expect(textEvents).toEqual(["->abc"]);

    // Subsequent edit must invoke the UPDATED closure (seeing text === "abc").
    textRef.current!.value = "abcd";
    dispatchMockEvent(textRef.current!, "input");
    await flush();
    dispatchMockEvent(textRef.current!, "change");
    await flush();
    expect(textEvents).toEqual(["->abc", "abc->abcd"]);

    // 2. Range slider: input -> re-render -> release change must fire ONCE.
    sliderRef.current!.value = "65";
    dispatchMockEvent(sliderRef.current!, "input");
    await flush();
    dispatchMockEvent(sliderRef.current!, "change");
    await flush();
    expect(sliderEvents).toEqual([65]);

    // 3. Checkbox with synchronous flushSync inside inline onChange: input -> sync re-render -> change fires ONCE.
    checkRef.current!.checked = true;
    dispatchMockEvent(checkRef.current!, "input");
    dispatchMockEvent(checkRef.current!, "change");
    await flush();
    expect(checkEvents).toEqual([true]);
    expect(checkRef.current!.checked).toBe(true);

    root.unmount();
  });

  test("aborted reconcileChildren under ErrorBoundary and Suspense cleans up sibling effects, refs, and portals", async () => {
    const { React, ReactDOM, ReactDOMClient, body, document, flush } = bootRuntime();
    const { createElement: h, Component, useEffect, useLayoutEffect, Suspense } = React;

    const leaked: string[] = [];
    const mountHost = document.createElement("div");
    body.appendChild(mountHost);

    class Boundary extends Component {
      constructor(props: any) {
        super(props);
        this.state = { err: null };
      }
      static getDerivedStateFromError(error: Error) {
        return { err: error.message };
      }
      render() {
        if (this.state.err) return h("p", null, `caught:${this.state.err}`);
        return this.props.children;
      }
    }

    function SiblingWithSideEffects({ id }: { id: string }) {
      useLayoutEffect(() => {
        leaked.push(`layout:${id}`);
        return () => leaked.push(`layout-cleanup:${id}`);
      }, []);
      useEffect(() => {
        leaked.push(`effect:${id}`);
        return () => leaked.push(`effect-cleanup:${id}`);
      }, []);
      return h(
        "div",
        {
          ref: (node: MockNode | null) => {
            if (node) leaked.push(`ref:${id}`);
          },
        },
        h("span", null, `sib:${id}`),
        ReactDOM.createPortal(h("aside", { id: `portal-${id}` }, `portal:${id}`), body),
      );
    }

    function AlwaysThrows() {
      throw new Error("sibling-crash");
    }

    // 1. ErrorBoundary case: Sibling1 renders before Sibling2 throws.
    // Neither effects, layout effects, refs, nor portal DOM nodes may leak!
    const root1 = ReactDOMClient.createRoot(mountHost);
    root1.render(
      h(
        Boundary,
        null,
        h(SiblingWithSideEffects, { id: "err" }),
        h(AlwaysThrows, null),
      ),
    );
    await flush();
    expect(mountHost.textContent).toBe("caught:sibling-crash");
    expect(leaked).toEqual([]);
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "portal-err")).toBe(false);
    expect(body.childNodes).toEqual([mountHost]);
    root1.unmount();

    // 2. Suspense case: Sibling1 renders before Sibling2 suspends on a promise.
    // Nothing leaks while suspended; once resolved, Sibling1 mounts cleanly once.
    let ready = false;
    let resolveSusp!: () => void;
    const suspPromise = new Promise<void>((r) => { resolveSusp = r; });

    function AsyncSibling() {
      if (!ready) throw suspPromise;
      return h("em", null, "|resolved");
    }

    const root2 = ReactDOMClient.createRoot(mountHost);
    root2.render(
      h(
        Suspense,
        { fallback: h("span", null, "waiting...") },
        h(SiblingWithSideEffects, { id: "susp" }),
        h(AsyncSibling, null),
      ),
    );
    await flush();
    expect(mountHost.textContent).toBe("waiting...");
    expect(leaked).toEqual([]);
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "portal-susp")).toBe(false);
    expect(body.childNodes).toEqual([mountHost]);

    ready = true;
    resolveSusp();
    await flush();
    expect(mountHost.textContent).toBe("sib:susp|resolved");
    expect(leaked).toEqual(["ref:susp", "layout:susp", "effect:susp"]);
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "portal-susp")).toBe(true);

    root2.unmount();
    expect(body.childNodes.some((n: MockNode) => n.attrs.id === "portal-susp")).toBe(false);
  });

  test("depsChanged handles null deps safely and useImperativeHandle rebinds on ref swap", async () => {
    const { React, ReactDOMClient, body, flush } = bootRuntime();
    const {
      createElement: h,
      forwardRef,
      useCallback,
      useEffect,
      useImperativeHandle,
      useLayoutEffect,
      useMemo,
      useState,
      createRef,
    } = React;

    let memoRuns = 0;
    let effectRuns = 0;
    let layoutRuns = 0;
    let setTick!: (n: number) => void;
    let setUseB!: (b: boolean) => void;
    const refA = createRef();
    const refB = createRef();

    const HandleBox = forwardRef(function HandleBox({ label }: { label: string }, ref: any) {
      useImperativeHandle(ref, () => ({ read: () => label }), [label]);
      return h("span", null, label);
    });

    function App() {
      const [tick, _setTick] = useState(0);
      const [useB, _setUseB] = useState(false);
      setTick = _setTick;
      setUseB = _setUseB;

      const computed = useMemo(() => {
        memoRuns++;
        return `m:${tick}`;
      }, null);
      const cb = useCallback(() => computed, null);
      useLayoutEffect(() => {
        layoutRuns++;
      }, null);
      useEffect(() => {
        effectRuns++;
      }, null);

      return h("div", null, cb(), "|", h(HandleBox, { label: "fixed", ref: useB ? refB : refA }));
    }

    const root = ReactDOMClient.createRoot(body);
    root.render(h(App, null));
    await flush();

    expect(body.textContent).toBe("m:0|fixed");
    expect(memoRuns).toBe(1);
    expect(layoutRuns).toBe(1);
    expect(effectRuns).toBe(1);
    expect(refA.current?.read()).toBe("fixed");
    expect(refB.current).toBeNull();

    // Null deps re-run cleanly without throwing on update.
    setTick(1);
    await flush();
    expect(body.textContent).toBe("m:1|fixed");
    expect(memoRuns).toBe(2);
    expect(layoutRuns).toBe(2);
    expect(effectRuns).toBe(2);

    // Swapping ref prop with unchanged [label] deps detaches refA and attaches refB!
    setUseB(true);
    await flush();
    expect(refA.current).toBeNull();
    expect(refB.current?.read()).toBe("fixed");

    root.unmount();
    expect(refB.current).toBeNull();
  });

  test("window.React, window.ReactDOM, and window.ReactDOMClient are frozen against runtime tampering", () => {
    const { win, React, ReactDOM, ReactDOMClient } = bootRuntime();

    expect(Object.isFrozen(win.React)).toBe(true);
    expect(Object.isFrozen(win.ReactDOM)).toBe(true);
    expect(Object.isFrozen(win.ReactDOMClient)).toBe(true);
    for (const name of ["React", "ReactDOM", "ReactDOMClient"]) {
      const desc = Object.getOwnPropertyDescriptor(win, name);
      expect(desc?.writable).toBe(false);
      expect(desc?.configurable).toBe(false);
    }
    expect(() => {
      "use strict";
      win.React = { useCallback: () => "tampered" };
    }).toThrow(TypeError);

    const origUseCallback = React.useCallback;
    const origRender = ReactDOM.render;
    const origCreateRoot = ReactDOMClient.createRoot;

    // Strict mode mutation throws TypeError.
    expect(() => {
      "use strict";
      React.useCallback = () => "tampered";
    }).toThrow(TypeError);
    expect(() => {
      "use strict";
      ReactDOM.render = () => "tampered";
    }).toThrow(TypeError);
    expect(() => {
      "use strict";
      ReactDOMClient.createRoot = () => "tampered";
    }).toThrow(TypeError);

    // Sloppy mode mutation silently fails without mutating exported APIs.
    new Function("R", "RD", "RDC", "R.useCallback = null; RD.render = null; RDC.createRoot = null;")(
      React,
      ReactDOM,
      ReactDOMClient,
    );
    expect(React.useCallback).toBe(origUseCallback);
    expect(ReactDOM.render).toBe(origRender);
    expect(ReactDOMClient.createRoot).toBe(origCreateRoot);
  });
});
