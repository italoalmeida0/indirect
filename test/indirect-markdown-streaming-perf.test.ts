import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRelayInbox } from "../web/src/indirect-code/relayInbox";
import { createTranscriptOrder } from "../web/src/indirect-code/transcript/order";
import { createTurnNotify } from "../web/src/indirect-code/hooks/useTurnNotify";
import {
  splitGenerativeUiSegments,
} from "../web/src/indirect-code/components/generative-ui/dsl";
import {
  CHECKPOINT_GATE_BLOCK_PREFIX,
  hasNonWhitespace,
  isCheckpointGateToolResult,
  withoutContinueNudges,
} from "../web/src/indirect-code/live";
import {
  createRenderBlockBuilder,
  latestShortTurnMessage,
} from "../web/src/indirect-code/transcript";
import {
  highlightCodeSync,
  isPlainCodeLanguage,
  preloadCodeHighlight,
} from "../web/src/indirect-code/utils/lang";
import { appendTextDelta } from "../web/src/indirect-code/transcript/updaters";
import type { ChatMessage } from "../web/src/indirect-code/types";
import type { mountTarnavMarkdownHost as MountTarnavFn } from "../web/src/indirect-code/components/TarnavMarkdown";
import type { createReconciledRenderBlocks as CreateReconciledFn } from "../web/src/indirect-code/hooks/createReconciledRenderBlocks";

const ROOT = path.join(import.meta.dir, "..");

/* -------------------------------------------------------------------------- */
/* Minimal DOM harness for TarnavMarkdown + real highlight.js + real KaTeX    */
/* -------------------------------------------------------------------------- */

class PerfNode {
  nodeType: number;
  parentNode: PerfNode | null = null;
  childNodes: PerfNode[] = [];
  nodeValue: string | null = null;
  constructor(nodeType: number, nodeValue: string | null = null) {
    this.nodeType = nodeType;
    this.nodeValue = nodeValue;
  }
  get parentElement(): PerfElement | null {
    return this.parentNode instanceof PerfElement ? this.parentNode : null;
  }
  get firstChild(): PerfNode | null {
    return this.childNodes[0] ?? null;
  }
  get lastChild(): PerfNode | null {
    return this.childNodes[this.childNodes.length - 1] ?? null;
  }
  get nextSibling(): PerfNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
  }
  get nodeName(): string {
    return this.nodeType === 3 ? "#text" : this.nodeType === 11 ? "#document-fragment" : "";
  }
  get textContent(): string {
    if (this.nodeType === 3) return this.nodeValue ?? "";
    let out = "";
    for (let i = 0; i < this.childNodes.length; i++) out += this.childNodes[i]!.textContent;
    return out;
  }
  set textContent(v: string) {
    if (this.nodeType === 3) {
      this.nodeValue = String(v);
      return;
    }
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    if (v) this.appendChild(new PerfText(String(v)));
  }
  appendChild<T extends PerfNode>(child: T): T {
    return this.insertBefore(child, null);
  }
  insertBefore<T extends PerfNode>(child: T, ref: PerfNode | null): T {
    if (child.nodeType === 11) {
      for (const grand of [...child.childNodes]) this.insertBefore(grand, ref);
      return child;
    }
    if (child.parentNode) child.parentNode.removeChild(child);
    child.parentNode = this;
    if (!ref) {
      this.childNodes.push(child);
    } else {
      const idx = this.childNodes.indexOf(ref);
      if (idx === -1) this.childNodes.push(child);
      else this.childNodes.splice(idx, 0, child);
    }
    return child;
  }
  removeChild<T extends PerfNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChild<T extends PerfNode>(next: PerfNode, old: T): T {
    this.insertBefore(next, old);
    this.removeChild(old);
    return old;
  }
  remove(): void {
    this.parentNode?.removeChild(this);
  }
  contains(target: PerfNode | null): boolean {
    let cur: PerfNode | null = target;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
}

class PerfText extends PerfNode {
  constructor(text: string) {
    super(3, text);
  }
  appendData(s: string) {
    this.nodeValue = (this.nodeValue ?? "") + s;
  }
  deleteData(offset: number, count: number) {
    const v = this.nodeValue ?? "";
    this.nodeValue = v.slice(0, offset) + v.slice(offset + count);
  }
}

class PerfFragment extends PerfNode {
  constructor() {
    super(11, null);
  }
}

class PerfElement extends PerfNode {
  tagName: string;
  attrs = new Map<string, string>();
  style: Record<string, string> = {};
  hidden = false;
  dataset: Record<string, string>;
  private _rawInnerHtml = "";

  constructor(tag: string) {
    super(1, null);
    this.tagName = tag.toUpperCase();
    this.dataset = new Proxy(
      {},
      {
        get: (_t, prop) => {
          if (typeof prop !== "string") return undefined;
          const attr = `data-${prop.replace(/[A-Z]/g, (m) => `-${m.toLowerCase()}`)}`;
          return this.attrs.get(attr);
        },
        set: (_t, prop, val) => {
          if (typeof prop !== "string") return false;
          const attr = `data-${prop.replace(/[A-Z]/g, (m) => `-${m.toLowerCase()}`)}`;
          this.attrs.set(attr, String(val));
          return true;
        },
        deleteProperty: (_t, prop) => {
          if (typeof prop !== "string") return false;
          const attr = `data-${prop.replace(/[A-Z]/g, (m) => `-${m.toLowerCase()}`)}`;
          this.attrs.delete(attr);
          return true;
        },
      },
    );
  }
  override get nodeName(): string {
    return this.tagName;
  }
  get className(): string {
    return this.attrs.get("class") ?? "";
  }
  set className(v: string) {
    this.attrs.set("class", v);
  }
  get classList() {
    const getList = () => (this.attrs.get("class") ?? "").split(/\s+/).filter(Boolean);
    return {
      contains: (c: string) => getList().includes(c),
      add: (...cs: string[]) => {
        const s = new Set(getList());
        for (const c of cs) s.add(c);
        this.attrs.set("class", [...s].join(" "));
      },
      remove: (...cs: string[]) => {
        const s = new Set(getList());
        for (const c of cs) s.delete(c);
        this.attrs.set("class", [...s].join(" "));
      },
    };
  }
  get children(): PerfElement[] {
    return this.childNodes.filter((c): c is PerfElement => c instanceof PerfElement);
  }
  get firstElementChild(): PerfElement | null {
    return this.children[0] ?? null;
  }
  get lastElementChild(): PerfElement | null {
    const cs = this.children;
    return cs[cs.length - 1] ?? null;
  }
  get innerHTML(): string {
    return this._rawInnerHtml || this.textContent;
  }
  set innerHTML(v: string) {
    this._rawInnerHtml = String(v);
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    if (v) this.appendChild(new PerfText(String(v)));
  }
  getAttribute(k: string): string | null {
    return this.attrs.has(k) ? this.attrs.get(k)! : null;
  }
  setAttribute(k: string, v: string): void {
    this.attrs.set(k, String(v));
  }
  removeAttribute(k: string): void {
    this.attrs.delete(k);
  }
  hasAttribute(k: string): boolean {
    return this.attrs.has(k);
  }
  prepend(node: PerfNode): void {
    this.insertBefore(node, this.firstChild);
  }
  replaceChildren(...nodes: PerfNode[]): void {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) this.appendChild(n);
  }
  addEventListener() {}
  removeEventListener() {}
  matches(sel: string): boolean {
    const t = sel.trim();
    if (t === "code[data-hl]") return this.tagName === "CODE" && this.hasAttribute("data-hl");
    if (t === 'code[data-streamdown="inline-code"]') {
      return this.tagName === "CODE" && this.getAttribute("data-streamdown") === "inline-code";
    }
    if (t === 'a[data-streamdown="link"]:not([href])') {
      return (
        this.tagName === "A" &&
        this.getAttribute("data-streamdown") === "link" &&
        !this.hasAttribute("href")
      );
    }
    if (t.startsWith(".")) return this.classList.contains(t.slice(1));
    return this.tagName.toLowerCase() === t.toLowerCase();
  }
  closest(sel: string): PerfElement | null {
    if (this.matches(sel)) return this;
    let cur: PerfElement | null = this.parentElement;
    while (cur) {
      if (cur.matches(sel)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }
  querySelectorAll(sel: string): PerfElement[] {
    const out: PerfElement[] = [];
    const directScope = sel.startsWith(":scope > ");
    const rest = directScope ? sel.slice(":scope > ".length).trim() : sel.trim();
    const parts = rest.split(/\s+/);
    const matchesChain = (el: PerfElement): boolean => {
      if (parts.length === 1) return el.matches(parts[0]!);
      if (!el.matches(parts[parts.length - 1]!)) return false;
      let cur = el.parentElement;
      let pi = parts.length - 2;
      while (cur && pi >= 0) {
        if (cur.matches(parts[pi]!)) pi--;
        cur = cur.parentElement;
      }
      return pi < 0;
    };
    if (directScope && parts.length === 1) {
      for (const c of this.children) {
        if (c.matches(parts[0]!)) out.push(c);
      }
      return out;
    }
    const walk = (el: PerfElement) => {
      for (const c of el.children) {
        if (matchesChain(c)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel: string): PerfElement | null {
    return this.querySelectorAll(sel)[0] ?? null;
  }
}

class PerfAnchorElement extends PerfElement {
  constructor() {
    super("a");
  }
}

function createPerfDocument() {
  const documentElement = new PerfElement("html");
  documentElement.setAttribute("data-theme", "dark");
  const head = new PerfElement("head");
  const body = new PerfElement("body");
  documentElement.appendChild(head);
  documentElement.appendChild(body);
  return {
    hidden: false,
    compatMode: "CSS1Compat",
    documentElement,
    head,
    body,
    createElement(tag: string) {
      return tag.toLowerCase() === "a" ? new PerfAnchorElement() : new PerfElement(tag);
    },
    createElementNS(_ns: string, tag: string) {
      return new PerfElement(tag);
    },
    createTextNode(text: string) {
      return new PerfText(text);
    },
    createDocumentFragment() {
      return new PerfFragment();
    },
    getElementById: () => null,
    addEventListener() {},
    removeEventListener() {},
  };
}

interface ClientHarness {
  createRoot: typeof import("solid-js").createRoot;
  createSignal: typeof import("solid-js").createSignal;
  mountTarnavMarkdownHost: typeof MountTarnavFn;
  createReconciledRenderBlocks: typeof CreateReconciledFn;
  preloadCodeHighlight: () => Promise<void>;
  mermaidCalls: Array<{ id: string; text: string }>;
  hljsSpy: { highlightCalls: Array<{ lang: string; len: number }>; highlightAutoCalls: number };
  katexSpy: { renderCalls: Array<{ tex: string; displayMode: boolean }>; throws: number };
}

let harness: ClientHarness;
const SAVED_GLOBAL_KEYS = [
  "window",
  "document",
  "Node",
  "Element",
  "HTMLElement",
  "HTMLAnchorElement",
  "requestAnimationFrame",
  "cancelAnimationFrame",
] as const;
const savedGlobals = new Map<string, PropertyDescriptor | undefined>();

function installPerfDom() {
  const doc = createPerfDocument();
  const g = globalThis as Record<string, unknown>;
  g.window = { document: doc };
  g.document = doc;
  g.Node = { TEXT_NODE: 3, ELEMENT_NODE: 1 };
  g.Element = PerfElement;
  g.HTMLElement = PerfElement;
  g.HTMLAnchorElement = PerfAnchorElement;
  g.requestAnimationFrame = () => 1;
  g.cancelAnimationFrame = () => {};
  return doc;
}

beforeAll(async () => {
  for (const key of SAVED_GLOBAL_KEYS) {
    savedGlobals.set(key, Object.getOwnPropertyDescriptor(globalThis, key));
  }
  installPerfDom();
  await preloadCodeHighlight();

  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const solidStorePath = path.join(ROOT, "node_modules", "solid-js", "store", "dist", "store.js");
  const solidWebPath = path.join(ROOT, "node_modules", "solid-js", "web", "dist", "web.js");
  const realHljsPath = path.join(ROOT, "node_modules", "highlight.js", "lib", "common.js");
  const realKatexPath = path.join(ROOT, "node_modules", "katex", "dist", "katex.mjs");
  const entryPath = path.join(ROOT, "web/src/indirect-code/__streaming_perf_entry__.tsx");

  const buildRes = await Bun.build({
    entrypoints: [entryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "streaming-perf-harness",
        setup(build) {
          build.onResolve({ filter: /__streaming_perf_entry__\.tsx$/ }, () => ({ path: entryPath }));
          build.onLoad({ filter: /__streaming_perf_entry__\.tsx$/ }, async () => {
            const code = `
              export { createRoot, createSignal } from "solid-js";
              export { mountTarnavMarkdownHost } from "./components/TarnavMarkdown";
              export { createReconciledRenderBlocks } from "./hooks/createReconciledRenderBlocks";
              export { preloadCodeHighlight } from "./utils/lang";
              export { mermaidCalls } from "mermaid";
              export { hljsSpy } from "highlight.js/lib/common";
              export { katexSpy } from "katex";
            `;
            const out = await transformAsync(code, {
              filename: entryPath,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? code, loader: "js" };
          });
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^solid-js\/store$/ }, () => ({ path: solidStorePath }));
          build.onResolve({ filter: /^solid-js\/web$/ }, () => ({ path: solidWebPath }));
          // Spy wrapper around REAL highlight.js/lib/common
          build.onResolve({ filter: /^highlight\.js\/lib\/common$/ }, () => ({
            path: "spy:hljs-common",
            namespace: "spy-hljs",
          }));
          build.onLoad({ filter: /.*/, namespace: "spy-hljs" }, () => ({
            contents: `
              import realCommon from ${JSON.stringify(realHljsPath)};
              export const hljsSpy = { highlightCalls: [], highlightAutoCalls: 0 };
              const origHighlight = realCommon.highlight.bind(realCommon);
              const origHighlightAuto = realCommon.highlightAuto.bind(realCommon);
              const wrapped = Object.create(realCommon);
              wrapped.highlight = (code, opts) => {
                hljsSpy.highlightCalls.push({ lang: String(opts?.language ?? ""), len: String(code ?? "").length });
                return origHighlight(code, opts);
              };
              wrapped.highlightAuto = (code, subset) => {
                hljsSpy.highlightAutoCalls++;
                return origHighlightAuto(code, subset);
              };
              wrapped.getLanguage = realCommon.getLanguage.bind(realCommon);
              wrapped.registerLanguage = realCommon.registerLanguage.bind(realCommon);
              export default wrapped;
            `,
            loader: "js",
          }));
          // Spy wrapper around REAL katex
          build.onResolve({ filter: /^katex$/ }, () => ({
            path: "spy:katex",
            namespace: "spy-katex",
          }));
          build.onLoad({ filter: /.*/, namespace: "spy-katex" }, () => ({
            contents: `
              import realKatex from ${JSON.stringify(realKatexPath)};
              export const katexSpy = { renderCalls: [], throws: 0 };
              export default {
                ...realKatex,
                render(tex, el, opts) {
                  katexSpy.renderCalls.push({ tex: String(tex), displayMode: Boolean(opts?.displayMode) });
                  try {
                    return realKatex.render(tex, el, opts);
                  } catch (err) {
                    katexSpy.throws++;
                    throw err;
                  }
                },
              };
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^mermaid$/ }, () => ({
            path: "spy:mermaid",
            namespace: "spy-mermaid",
          }));
          build.onLoad({ filter: /.*/, namespace: "spy-mermaid" }, () => ({
            contents: `
              export const mermaidCalls = [];
              export default {
                initialize() {},
                async render(id, text) {
                  mermaidCalls.push({ id, text });
                  return { svg: '<svg data-mmd="' + id + '"><g></g></svg>' };
                },
              };
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "stub-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-icons" }, () => ({
            contents:
              "export const registry = new Proxy({}, { get: () => ({ width: 16, height: 16, body: '<path />' }) }); export default registry;",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__streaming_perf_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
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
    throw new Error(`Failed to bundle streaming perf harness: ${JSON.stringify(buildRes.logs)}`);
  }
  const js = await buildRes.outputs[0]!.text();
  harness = await import(`data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`);
  await harness.preloadCodeHighlight();
});

afterAll(() => {
  const g = globalThis as Record<string, unknown>;
  for (const [key, desc] of savedGlobals.entries()) {
    if (desc) Object.defineProperty(globalThis, key, desc);
    else delete g[key];
  }
});

/* -------------------------------------------------------------------------- */
/* 1. relayInbox coalescing + createTranscriptOrder                           */
/* -------------------------------------------------------------------------- */

describe("1. relayInbox sequenced coalescing & createTranscriptOrder correctness", () => {
  test("coalesces contiguous sequenced text_delta/reasoning_delta/tool_use_args and advances transcriptOrder cleanly", () => {
    const received: any[] = [];
    const inbox = createRelayInbox({
      apply: (msgs) => received.push(...msgs),
      schedule: () => 1 as unknown as ReturnType<typeof setTimeout>,
      cancel: () => {},
    });

    // Contiguous text_delta seq 1..5 on same host/session/message/index
    for (let seq = 1; seq <= 5; seq++) {
      inbox.push({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s1",
        transcript: { stream: "st1", seq },
        event: { type: "text_delta", index: 1, messageId: "m1", delta: `t${seq}` },
      });
    }
    // Contiguous reasoning_delta seq 6..8
    for (let seq = 6; seq <= 8; seq++) {
      inbox.push({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s1",
        transcript: { stream: "st1", seq },
        event: { type: "reasoning_delta", index: 1, messageId: "m1", delta: `r${seq}` },
      });
    }
    // Contiguous tool_use_args seq 9..10 (same tool id) + seq 11 (different tool id -> must NOT coalesce)
    inbox.push({
      type: "agent_event",
      hostId: "h1",
      sessionId: "s1",
      transcript: { stream: "st1", seq: 9 },
      event: { type: "tool_use_args", index: 1, messageId: "m1", id: "tc1", delta: '{"a":' },
    });
    inbox.push({
      type: "agent_event",
      hostId: "h1",
      sessionId: "s1",
      transcript: { stream: "st1", seq: 10 },
      event: { type: "tool_use_args", index: 1, messageId: "m1", id: "tc1", delta: "1}" },
    });
    inbox.push({
      type: "agent_event",
      hostId: "h1",
      sessionId: "s1",
      transcript: { stream: "st1", seq: 11 },
      event: { type: "tool_use_args", index: 1, messageId: "m1", id: "tc2", delta: "{}" },
    });
    inbox.flush();

    expect(received).toHaveLength(4);
    expect(received[0].transcript).toEqual({ stream: "st1", firstSeq: 1, seq: 5 });
    expect(received[0].event.delta).toBe("t1t2t3t4t5");
    expect(received[1].transcript).toEqual({ stream: "st1", firstSeq: 6, seq: 8 });
    expect(received[1].event.delta).toBe("r6r7r8");
    expect(received[2].transcript).toEqual({ stream: "st1", firstSeq: 9, seq: 10 });
    expect(received[2].event.delta).toBe('{"a":1}');
    expect(received[3].transcript).toEqual({ stream: "st1", seq: 11 });

    // Feed coalesced frames into createTranscriptOrder: zero false gaps!
    let resyncs = 0;
    let applied = "";
    const order = createTranscriptOrder(() => { resyncs++; });
    for (const m of received) {
      order.event(m.transcript, () => { applied += m.event.delta + "|"; });
    }
    expect(resyncs).toBe(0);
    expect(applied).toBe('t1t2t3t4t5|r6r7r8|{"a":1}|{}|');

    // Follow-up single event at seq 12 advances seamlessly.
    order.event({ stream: "st1", seq: 12 }, () => { applied += "end"; });
    expect(resyncs).toBe(0);
    expect(applied).toBe('t1t2t3t4t5|r6r7r8|{"a":1}|{}|end');
  });

  test("never coalesces non-contiguous seqs, different index/messageId/stream, and preserves gap/out-of-order resync", () => {
    const received: any[] = [];
    const inbox = createRelayInbox({
      apply: (msgs) => received.push(...msgs),
      schedule: () => 1 as unknown as ReturnType<typeof setTimeout>,
      cancel: () => {},
    });

    // Gap between seq 2 and seq 4 -> must NOT coalesce!
    inbox.push({
      type: "agent_event", hostId: "h1", sessionId: "s1",
      transcript: { stream: "st1", seq: 2 },
      event: { type: "text_delta", index: 1, messageId: "m1", delta: "A" },
    });
    inbox.push({
      type: "agent_event", hostId: "h1", sessionId: "s1",
      transcript: { stream: "st1", seq: 4 },
      event: { type: "text_delta", index: 1, messageId: "m1", delta: "C" },
    });
    // Contiguous seq 5 but different messageId -> must NOT coalesce!
    inbox.push({
      type: "agent_event", hostId: "h1", sessionId: "s1",
      transcript: { stream: "st1", seq: 5 },
      event: { type: "text_delta", index: 1, messageId: "m2", delta: "D" },
    });
    // Contiguous seq 6 but different index -> must NOT coalesce!
    inbox.push({
      type: "agent_event", hostId: "h1", sessionId: "s1",
      transcript: { stream: "st1", seq: 6 },
      event: { type: "text_delta", index: 2, messageId: "m2", delta: "E" },
    });
    inbox.flush();
    expect(received).toHaveLength(4);

    // Gap detection & out-of-order replay with coalesced range
    let resyncs = 0;
    let out = "";
    const order = createTranscriptOrder(() => { resyncs++; });
    expect(order.snapshot({ stream: "st1", seq: 1 })).toEqual([]);
    // Coalesced [3..5] arrives before seq 2 -> triggers resync and buffers!
    order.event({ stream: "st1", firstSeq: 3, seq: 5 }, () => { out += "CDE"; });
    order.event({ stream: "st1", seq: 6 }, () => { out += "F"; });
    expect(out).toBe("");
    expect(resyncs).toBe(1);
    // Authoritative snapshot at seq 2 replays [3..5] and [6]!
    out = "AB";
    const replay = order.snapshot({ stream: "st1", seq: 2 });
    expect(replay).not.toBeNull();
    for (const fn of replay!) fn();
    expect(out).toBe("ABCDEF");

    // Delayed snapshot landing inside coalesced range [3..5] (e.g. seq 4) requests a fresh snapshot cleanly.
    const splitSnap = order.snapshot({ stream: "st1", seq: 4 });
    expect(splitSnap).toBeNull();
    expect(resyncs).toBe(2);
    // Fresh snapshot at seq 6 succeeds cleanly.
    expect(order.snapshot({ stream: "st1", seq: 6 })).toEqual([]);
  });
});

/* -------------------------------------------------------------------------- */
/* 2. useTurnNotify O(1) short-circuit & fatal clearing                       */
/* -------------------------------------------------------------------------- */

describe("2. useTurnNotify streaming short-circuit & fatal clearing", () => {
  test("never calls sessionsForHost on streaming events when pendingFatal is empty, yet still clears pendingFatal on activity", () => {
    let sessionsForHostCalls = 0;
    let sessionsCalls = 0;
    const toasts: string[] = [];

    const notify = createTurnNotify({
      hosts: () => [],
      sessions: () => {
        sessionsCalls++;
        return [{ id: "s1", hostId: "h1", title: "Main chat" }];
      },
      sessionsForHost: () => {
        sessionsForHostCalls++;
        return [{ id: "s1", hostId: "h1", title: "Main chat" }];
      },
      toast: (msg) => toasts.push(msg),
      onOpenSession: () => {},
    });

    try {
      // Start turn (1 lookup allowed on turn_start)
      expect(
        notify.noteMessage({ type: "agent_event", hostId: "h1", sessionId: "s1", event: { type: "turn_start" } } as any),
      ).toBe(true);
      const callsAfterStart = sessionsForHostCalls + sessionsCalls;

      // Stream 2,000 high-frequency events: ZERO session lookups!
      const hotTypes = [
        "text_delta",
        "reasoning_delta",
        "tool_use_args",
        "tool_progress",
        "tool_use_start",
        "tool_use_end",
        "tool_execution_start",
        "usage",
        "assistant_start",
      ];
      for (let i = 0; i < 2000; i++) {
        const type = hotTypes[i % hotTypes.length]!;
        expect(
          notify.noteMessage({
            type: "agent_event",
            hostId: "h1",
            sessionId: "s1",
            event: { type, delta: "x" },
          } as any),
        ).toBe(false);
      }
      expect(sessionsForHostCalls + sessionsCalls).toBe(callsAfterStart);

      // Error on turn_end arms pendingFatal watchdog; text_delta on another session still does ZERO lookups.
      expect(
        notify.noteMessage({
          type: "agent_event",
          hostId: "h1",
          sessionId: "s1",
          event: { type: "turn_end", error: "transient 502" },
        } as any),
      ).toBe(true);
      const callsAfterErr = sessionsForHostCalls + sessionsCalls;
      notify.noteMessage({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s_other",
        event: { type: "text_delta", delta: "unrelated" },
      } as any);
      expect(sessionsForHostCalls + sessionsCalls).toBe(callsAfterErr);

      // A child-session text_delta carrying parentSessionId must NOT clear s1's pendingFatal.
      notify.noteMessage({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s1",
        sessionKind: "subagent",
        event: { type: "text_delta", delta: "child" },
      } as any);

      // Real forward progress on s1 clears pendingFatal; subsequent text_deltas return to ZERO lookups!
      notify.noteMessage({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s1",
        event: { type: "text_delta", delta: "recovered" },
      } as any);
      const callsAfterClear = sessionsForHostCalls + sessionsCalls;
      for (let i = 0; i < 50; i++) {
        notify.noteMessage({
          type: "agent_event",
          hostId: "h1",
          sessionId: "s1",
          event: { type: "text_delta", delta: "ok" },
        } as any);
      }
      expect(sessionsForHostCalls + sessionsCalls).toBe(callsAfterClear);
      expect(toasts).toHaveLength(0);
    } finally {
      notify.dispose();
    }
  });
});

/* -------------------------------------------------------------------------- */
/* 3. TarnavMarkdown correctness (syntax highlighting, mermaid, KaTeX, edits) */
/* -------------------------------------------------------------------------- */

describe("3. TarnavMarkdown & lang.ts correctness", () => {
  test("highlightCodeSync highlights JS/TS/Go/Python and never runs highlightAuto for plain/mermaid/untagged/unknown", () => {
    for (const [lang, sample] of [
      ["javascript", "export const x = 42;"],
      ["typescript", "interface Foo { bar: number }"],
      ["go", "package main\nfunc main() {}"],
      ["python", "def greet(name):\n    return name"],
    ] as const) {
      const html = highlightCodeSync(sample, lang);
      expect(html).not.toBeNull();
      expect(html!).toContain("tok-kw");
    }

    for (const plain of ["", "mermaid", "text", "txt", "plain", "plaintext", "log", "csv", "ascii", "output", "nonexistent_lang_xyz"]) {
      expect(highlightCodeSync("const x = 1; def foo(): pass", plain)).toBeNull();
    }
    expect(isPlainCodeLanguage("mermaid")).toBe(true);
    expect(isPlainCodeLanguage("plaintext")).toBe(true);
    expect(isPlainCodeLanguage("typescript")).toBe(false);
  });

  test("TarnavMarkdown skips highlightAuto on mermaid/plain fences, renders mermaid & highlighted TS, repairs closed LaTeX, avoids open-math throws, and handles edits/rewrites", async () => {
    const doc = installPerfDom();
    harness.mermaidCalls.length = 0;
    harness.hljsSpy.highlightCalls.length = 0;
    harness.hljsSpy.highlightAutoCalls = 0;
    harness.katexSpy.renderCalls.length = 0;
    harness.katexSpy.throws = 0;

    const host = doc.createElement("div");
    doc.body.appendChild(host);

    // Part A: Streaming an open equation MUST NOT call katex.render or throw ParseError!
    let cur = "Before:\n\n$$\n\\begin{aligned}\nx &= \\frac{1}{2";
    let streaming = true;
    let disposeRoot!: () => void;
    let ctrl!: ReturnType<typeof harness.mountTarnavMarkdownHost>;

    harness.createRoot((dispose) => {
      disposeRoot = dispose;
      ctrl = harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
        children: cur,
        streaming,
      }));
      // Stream 30 more tokens inside the open equation
      for (let i = 0; i < 30; i++) {
        cur += ` + \\frac{${i}}{10%}`;
        ctrl.update(false);
      }
    });

    expect(harness.katexSpy.renderCalls).toHaveLength(0);
    expect(harness.katexSpy.throws).toBe(0);
    expect(host.querySelector(".rc-math-pending")).not.toBeNull();

    // Close the equation (with unescaped `%` so repairLatexForKatex is exercised once on close!)
    cur += "}\n\\end{aligned}\n$$\n\n";
    // Add mermaid, untagged plain fence, and TypeScript fence
    cur += [
      "```mermaid",
      "graph TD",
      "  A --> B",
      "```",
      "",
      "```",
      "plain untagged block with const and return",
      "```",
      "",
      "```typescript",
      "export const answer: number = 42;",
      "```",
      "",
      "Inline repair: $2 × 3 = 6$ and digit-start $9+50=59$ and [Placeholder].",
    ].join("\n");
    streaming = false;
    ctrl.update(true);
    await new Promise((r) => setTimeout(r, 15));

    // Mermaid rendered, ZERO highlightAuto calls, TS highlighted!
    expect(harness.hljsSpy.highlightAutoCalls).toBe(0);
    expect(harness.hljsSpy.highlightCalls.some((c) => c.lang === "typescript")).toBe(true);
    expect(harness.hljsSpy.highlightCalls.some((c) => c.lang === "mermaid")).toBe(false);
    expect(harness.mermaidCalls).toHaveLength(1);
    expect(host.querySelector(".rc-mermaid-preview")?.innerHTML).toContain("<svg");
    expect(host.querySelectorAll(".katex-holder").length).toBeGreaterThanOrEqual(3);
    expect(host.textContent).toContain("[Placeholder]");

    // Part B: Mid-string edit/rewrite (both short and >256-char docs) MUST reset and re-render cleanly!
    const longPrefix = "A".repeat(400);
    cur = `${longPrefix}\n\nOriginal tail.`;
    streaming = false;
    ctrl.update(true);
    expect(host.textContent).toContain("Original tail.");

    // Edit middle of >256-char string with same length -> must re-render!
    cur = `${"A".repeat(180)}EDITED${"A".repeat(214)}\n\nOriginal tail.`;
    ctrl.update(true);
    expect(host.textContent).toContain("EDITED");

    // Truncation / replacement -> must re-render!
    cur = "Completely replaced short text.";
    ctrl.update(true);
    expect(host.textContent).toBe("Completely replaced short text.");

    disposeRoot();
  });
});

/* -------------------------------------------------------------------------- */
/* 4. O(1) string helpers, splitGenerativeUiSegments, withoutContinueNudges   */
/* -------------------------------------------------------------------------- */

describe("4. O(1) helpers, withoutContinueNudges WeakMap caching, and reconciled tail skip", () => {
  test("hasNonWhitespace and splitGenerativeUiSegments fast-paths preserve exact semantics", () => {
    expect(hasNonWhitespace("")).toBe(false);
    expect(hasNonWhitespace("   \t\n\r \u00a0\u2003 ")).toBe(false);
    expect(hasNonWhitespace("   a")).toBe(true);
    expect(hasNonWhitespace("\u0000")).toBe(true);

    expect(splitGenerativeUiSegments("")).toEqual([]);
    expect(splitGenerativeUiSegments("plain markdown\n```ts\nconst a = 1;\n```")).toEqual([
      { kind: "md", text: "plain markdown\n```ts\nconst a = 1;\n```" },
    ]);
    // Mentioning generative_ui in prose without a fence stays single md segment
    expect(splitGenerativeUiSegments("Mentioning generative_ui in prose.")).toEqual([
      { kind: "md", text: "Mentioning generative_ui in prose." },
    ]);
    // Case-insensitive widget fence still splits properly
    const mixed = splitGenerativeUiSegments("Hi\n```GENERATIVE_UI\nwidget_id: w1\n```\nBye");
    expect(mixed.map((s) => s.kind)).toEqual(["md", "widget", "md"]);
  });

  test("latestShortTurnMessage bounded extractor matches exact 99/100/101 boundaries", () => {
    const mk = (text: string, extra: Partial<ChatMessage> = {}): ChatMessage => ({
      id: "a1",
      role: "assistant",
      turnIndex: 1,
      blocks: [{ type: "text", text }],
      ...extra,
    });
    expect(latestShortTurnMessage([mk("a".repeat(99))])).toBe("a".repeat(99));
    expect(latestShortTurnMessage([mk("a".repeat(100))])).toBe("");
    expect(latestShortTurnMessage([mk("  hello\n\tworld  ")])).toBe("hello world");
    expect(latestShortTurnMessage([mk("a".repeat(100), { hasSummary: true })])).toBe("a".repeat(100));
    expect(latestShortTurnMessage([mk("a".repeat(101), { hasSummary: true })])).toBe("a".repeat(99) + "…");
    expect(latestShortTurnMessage([mk("a".repeat(99) + " b", { hasSummary: true })])).toBe("a".repeat(99) + "…");
    expect(latestShortTurnMessage([mk("x".repeat(100_000))])).toBe("");
  });

  test("withoutContinueNudges strips nudges & blocked checkpoint calls while preserving stable object identity across calls", () => {
    expect(isCheckpointGateToolResult("x".repeat(2000))).toBe(false);
    expect(isCheckpointGateToolResult(CHECKPOINT_GATE_BLOCK_PREFIX)).toBe(true);
    expect(isCheckpointGateToolResult(`<tool_result ok="false">${CHECKPOINT_GATE_BLOCK_PREFIX}</tool_result>`)).toBe(true);

    const msgs: ChatMessage[] = [
      { id: "nudge", role: "user", blocks: [{ type: "text", text: "<system-reminder>continue</system-reminder>" }] },
      { id: "u1", role: "user", turnIndex: 1, blocks: [{ type: "text", text: "Build feature" }] },
      {
        id: "a1",
        role: "assistant",
        turnIndex: 1,
        blocks: [
          { type: "tool_call", toolId: "blocked_1", toolName: "bash", toolArgs: "{}" },
          { type: "tool_result", toolId: "blocked_1", toolName: "bash", toolResult: CHECKPOINT_GATE_BLOCK_PREFIX },
          { type: "tool_call", toolId: "ok_1", toolName: "bash", toolArgs: "{}" },
          { type: "tool_result", toolId: "ok_1", toolName: "bash", toolResult: "done" },
          { type: "text", text: "Finished" },
        ],
      },
    ];

    const first = withoutContinueNudges(msgs);
    const second = withoutContinueNudges(msgs);
    expect(first.map((m) => m.id)).toEqual(["u1", "a1"]);
    expect(first[1]!.blocks.some((b) => b.toolId === "blocked_1")).toBe(false);
    expect(first[1]!.blocks.some((b) => b.toolId === "ok_1")).toBe(true);
    // Exact identity preserved for BOTH untouched and stripped messages (prevents RenderCache busting!)
    expect(second[0]).toBe(first[0]);
    expect(second[1]).toBe(first[1]);

    // If a new checkpoint-gate refusal later blocks ok_1, cache invalidates cleanly!
    const withSecondBlock: ChatMessage[] = [
      ...msgs,
      {
        id: "a2",
        role: "assistant",
        turnIndex: 1,
        blocks: [{ type: "tool_result", toolId: "ok_1", toolName: "bash", toolResult: CHECKPOINT_GATE_BLOCK_PREFIX }],
      },
    ];
    const third = withoutContinueNudges(withSecondBlock);
    expect(third[1]!.blocks.some((b) => b.toolId === "ok_1")).toBe(false);
    expect(third[1]!.blocks).toEqual([{ type: "text", text: "Finished" }]);
  });

  test("createReconciledRenderBlocks skips onBeforeApply when only the tail block streams, but invokes it on non-tail edits", () => {
    installPerfDom();
    harness.createRoot((dispose) => {
      const [messages, setMessages] = harness.createSignal<ChatMessage[]>([
        { id: "u1", role: "user", turnIndex: 1, srcIdx: 0, blocks: [{ type: "text", text: "Hi" }] },
        { id: "a1", role: "assistant", turnIndex: 1, srcIdx: 1, blocks: [{ type: "text", text: "Hello" }] },
        { id: "u2", role: "user", turnIndex: 2, srcIdx: 2, blocks: [{ type: "text", text: "Stream" }] },
        { id: "a2", role: "assistant", turnIndex: 2, srcIdx: 3, streaming: true, blocks: [{ type: "text", text: "A" }] },
      ]);
      let beforeApplyCalls = 0;
      const reconciled = harness.createReconciledRenderBlocks(messages, {
        onBeforeApply: () => { beforeApplyCalls++; },
      });
      expect(reconciled.blocks()).toHaveLength(4);
      const callsAfterInit = beforeApplyCalls;

      // 50 streaming deltas on ONLY the tail block a2 -> ZERO onBeforeApply calls!
      for (let i = 0; i < 50; i++) {
        setMessages((prev) => appendTextDelta(prev, ` chunk${i}`, "a2"));
      }
      expect(beforeApplyCalls).toBe(callsAfterInit);

      // Editing an earlier non-tail block (a1) MUST invoke onBeforeApply!
      setMessages((prev) => appendTextDelta(prev, " updated", "a1"));
      expect(beforeApplyCalls).toBe(callsAfterInit + 1);
      dispose();
    });
  });
});

/* -------------------------------------------------------------------------- */
/* 5. End-to-end streaming microbenchmarks (millisecond-class throughput)     */
/* -------------------------------------------------------------------------- */

describe("5. Long-stream throughput microbenchmarks", () => {
  test("5,000 sequenced tokens through relayInbox + useTurnNotify + createTranscriptOrder finishes in milliseconds with zero session fetches", () => {
    const fakeSessions = Array.from({ length: 200 }, (_, i) => ({
      id: `s${i}`,
      hostId: "h1",
      title: `Session ${i}`,
    }));
    let sessionsForHostCalls = 0;
    let deliveredFrames = 0;
    const notify = createTurnNotify({
      hosts: () => [],
      sessions: () => fakeSessions,
      sessionsForHost: () => {
        sessionsForHostCalls++;
        return structuredClone(fakeSessions);
      },
      toast: () => {},
      onOpenSession: () => {},
    });
    const order = createTranscriptOrder(() => {});
    const inbox = createRelayInbox({
      apply: (msgs) => {
        deliveredFrames += msgs.length;
        for (const m of msgs as any[]) {
          notify.noteMessage(m);
          order.event(m.transcript, () => {});
        }
      },
      schedule: () => 1 as unknown as ReturnType<typeof setTimeout>,
      cancel: () => {},
    });

    const t0 = performance.now();
    for (let seq = 1; seq <= 5000; seq++) {
      inbox.push({
        type: "agent_event",
        hostId: "h1",
        sessionId: "s0",
        transcript: { stream: "st-bench", seq },
        event: { type: "text_delta", index: 1, messageId: "m1", delta: "tok " },
      });
      if (seq % 20 === 0) inbox.flush();
    }
    inbox.flush();
    const dt = performance.now() - t0;
    notify.dispose();

    expect(sessionsForHostCalls).toBe(0);
    expect(deliveredFrames).toBe(250);
    expect(dt).toBeLessThan(250);
  });

  test("14KB untagged, mermaid, and TS fences + 70KB prose + 2.3KB streaming LaTeX complete in milliseconds without highlightAuto or open-math throws", () => {
    const doc = installPerfDom();
    harness.hljsSpy.highlightCalls.length = 0;
    harness.hljsSpy.highlightAutoCalls = 0;
    harness.katexSpy.renderCalls.length = 0;
    harness.katexSpy.throws = 0;

    const streamDoc = (content: string, chunkSize: number) => {
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      let cur = "";
      let streaming = true;
      const t0 = performance.now();
      harness.createRoot((dispose) => {
        const ctrl = harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: cur,
          streaming,
        }));
        for (let i = chunkSize; i < content.length; i += chunkSize) {
          cur = content.slice(0, i);
          ctrl.update(false);
        }
        cur = content;
        streaming = false;
        ctrl.update(true);
        dispose();
      });
      return { dt: performance.now() - t0, host };
    };

    // 14KB untagged fence
    const untagged = "```\n" + Array.from({ length: 300 }, (_, i) => `item_${i}: value_${i} = foo(bar, baz) # note ${i}`).join("\n") + "\n```\n";
    const untaggedRes = streamDoc(untagged, 100);
    expect(untaggedRes.dt).toBeLessThan(400);

    // 14KB mermaid fence
    const mermaid = "```mermaid\ngraph TD\n" + Array.from({ length: 350 }, (_, i) => `  N${i}[Node ${i}] --> N${i + 1}[Node ${i + 1}]`).join("\n") + "\n```\n";
    const mermaidRes = streamDoc(mermaid, 100);
    expect(mermaidRes.dt).toBeLessThan(400);

    // 14KB TypeScript fence
    const tsFence = "```typescript\n" + Array.from({ length: 220 }, (_, i) => `export function compute_${i}(x: number, y: string): boolean { return x > ${i} && y.length > 0; }`).join("\n") + "\n```\n";
    const tsRes = streamDoc(tsFence, 100);
    expect(tsRes.dt).toBeLessThan(500);
    // Throttled live streaming + 1 final pass (not 200+ redundant highlights!)
    expect(harness.hljsSpy.highlightCalls.length).toBeLessThan(15);
    expect(harness.hljsSpy.highlightAutoCalls).toBe(0);

    // 2.3KB streaming LaTeX block: ZERO katex calls while open, 1 render on close!
    const eq = "$$\n\\begin{aligned}\n" + Array.from({ length: 35 }, (_, i) => `f_{${i}}(x) &= \\frac{\\sum_{k=1}^{${i + 1}} x^k}{\\sqrt{1 + k^2}} + \\alpha_{${i}} \\\\`).join("\n") + "\n\\end{aligned}\n$$\n";
    const katexHost = doc.createElement("div");
    doc.body.appendChild(katexHost);
    let curEq = "";
    let streamingEq = true;
    let streamEqMs = 0;
    harness.createRoot((dispose) => {
      const ctrl = harness.mountTarnavMarkdownHost(katexHost as unknown as HTMLDivElement, () => ({
        children: curEq,
        streaming: streamingEq,
      }));
      const t0 = performance.now();
      for (let i = 10; i < eq.length - 4; i += 10) {
        curEq = eq.slice(0, i);
        ctrl.update(false);
      }
      streamEqMs = performance.now() - t0;
      expect(harness.katexSpy.renderCalls).toHaveLength(0);
      expect(harness.katexSpy.throws).toBe(0);
      curEq = eq;
      streamingEq = false;
      ctrl.update(true);
      dispose();
    });
    expect(streamEqMs).toBeLessThan(200);
    expect(harness.katexSpy.renderCalls).toHaveLength(1);
    expect(katexHost.querySelector(".katex-holder")).not.toBeNull();

    // 70KB prose through splitGenerativeUiSegments + latestShortTurnMessage (500 flushes)
    const prose = Array.from({ length: 700 }, (_, i) => `Paragraph ${i}: Streaming markdown pipelines should handle large multi-section answers smoothly at 60fps.`).join("\n\n");
    const step = Math.ceil(prose.length / 500);
    const tProse = performance.now();
    for (let i = step; i <= prose.length; i += step) {
      const slice = prose.slice(0, i);
      splitGenerativeUiSegments(slice);
      latestShortTurnMessage([
        { id: "u1", role: "user", turnIndex: 1, blocks: [{ type: "text", text: "explain" }] },
        { id: "a1", role: "assistant", turnIndex: 1, streaming: true, blocks: [{ type: "text", text: slice }] },
      ]);
    }
    expect(performance.now() - tProse).toBeLessThan(200);
  });

  test("40-turn 1.6MB history with checkpoint refusal maintains 100% RenderCache hit rate in milliseconds", () => {
    const history: ChatMessage[] = [];
    const bigOutput = "output line ".repeat(3400); // ~40KB/turn -> ~1.6MB total
    for (let turn = 1; turn <= 40; turn++) {
      history.push({
        id: `u_${turn}`,
        role: "user",
        turnIndex: turn,
        srcIdx: turn * 2,
        blocks: [{ type: "text", text: `Prompt ${turn}` }],
      });
      const blocks: ChatMessage["blocks"] = [
        { type: "tool_call", toolId: `call_${turn}`, toolName: "bash", toolArgs: '{"command":"ls"}' },
        { type: "tool_result", toolId: `call_${turn}`, toolName: "bash", toolResult: bigOutput },
        { type: "text", text: `Answer ${turn}` },
      ];
      if (turn === 5) {
        blocks.unshift(
          { type: "tool_call", toolId: "blocked_5", toolName: "bash", toolArgs: '{"command":"rm"}' },
          { type: "tool_result", toolId: "blocked_5", toolName: "bash", toolResult: CHECKPOINT_GATE_BLOCK_PREFIX },
        );
      }
      history.push({
        id: `a_${turn}`,
        role: "assistant",
        turnIndex: turn,
        srcIdx: turn * 2 + 1,
        blocks,
      });
    }

    const build = createRenderBlockBuilder();
    const baseline = build(history);
    const t0 = performance.now();
    for (let i = 0; i < 200; i++) {
      const next = build([
        ...history,
        { id: "u_41", role: "user", turnIndex: 41, blocks: [{ type: "text", text: "next" }] },
        { id: "a_41", role: "assistant", turnIndex: 41, streaming: true, blocks: [{ type: "text", text: `tok ${i}` }] },
      ]);
      for (let k = 0; k < baseline.length; k++) {
        expect(next[k]).toBe(baseline[k]);
      }
    }
    expect(performance.now() - t0).toBeLessThan(300);
  });
});
