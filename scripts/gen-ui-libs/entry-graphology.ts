/* eslint-disable @typescript-eslint/no-require-imports -- graphology-library sub-packages are CommonJS and require explicit browser-safe / non-Worker entrypoints. */
import Graph, {
  DirectedGraph,
  UndirectedGraph,
  MultiGraph,
  MultiDirectedGraph,
  MultiUndirectedGraph,
  InvalidArgumentsGraphError,
  NotFoundGraphError,
  UsageGraphError,
} from "graphology";

// Base GraphError constructor (parent class of InvalidArgumentsGraphError,
// NotFoundGraphError, UsageGraphError in graphology/dist/graphology.mjs).
const GraphError: typeof Error = Object.getPrototypeOf(InvalidArgumentsGraphError);
const from = Graph.from;

// Graphology standard library namespaces (synchronous, browser-safe, CSP-safe:
// NO Web Worker modules and NO Node fs / @xmldom dependencies).
const assertions = require("graphology-assertions");
const canvasCore = require("graphology-canvas");
const canvasBrowser = require("graphology-canvas/browser");
const canvas = { ...canvasCore, ...canvasBrowser };
const communitiesLouvain = require("graphology-communities-louvain");
const components = require("graphology-components");
const generators = require("graphology-generators");
const indices = require("graphology-indices");
const layout = require("graphology-layout");
// Direct import avoids upstream graphology-library@0.8.0's layout-force.js re-export bug.
const layoutForce = require("graphology-layout-force");
const layoutForceAtlas2 = require("graphology-layout-forceatlas2");
const layoutNoverlap = require("graphology-layout-noverlap");
const metrics = require("graphology-metrics");
const operators = require("graphology-operators");
const shortestPath = require("graphology-shortest-path");
const simplePath = require("graphology-simple-path");
const traversal = require("graphology-traversal");
const utils = require("graphology-utils");

// Browser-native XML parsers (DOMParser + Document) initialized lazily on first call
// so module evaluation never depends on global DOMParser existing at import time.
// Uses native browser DOMParser when it parses XML namespaces cleanly, falling back
// to a compact built-in XML DOM reader in headless/non-XML DOM environments (zero @xmldom).
function decodeXmlEntities(raw: string): string {
  return raw.replace(/&(#x[0-9a-fA-F]+|#[0-9]+|lt|gt|amp|quot|apos);/g, (_m, ent: string) => {
    if (ent === "lt") return "<";
    if (ent === "gt") return ">";
    if (ent === "amp") return "&";
    if (ent === "quot") return '"';
    if (ent === "apos") return "'";
    if (ent.startsWith("#x")) return String.fromCodePoint(Number.parseInt(ent.slice(2), 16));
    if (ent.startsWith("#")) return String.fromCodePoint(Number.parseInt(ent.slice(1), 10));
    return _m;
  });
}

class MinimalXmlElement {
  readonly nodeType = 1;
  readonly tagName: string;
  readonly nodeName: string;
  readonly childNodes: Array<MinimalXmlElement | { nodeType: 3; nodeName: "#text"; textContent: string }> = [];
  private readonly attrs: Map<string, string>;
  private readonly lowerAttrs: Map<string, string>;

  constructor(tagName: string, attrs = new Map<string, string>()) {
    this.tagName = tagName;
    this.nodeName = tagName;
    this.attrs = attrs;
    this.lowerAttrs = new Map<string, string>();
    for (const [key, value] of attrs) {
      const lower = key.toLowerCase();
      if (!this.lowerAttrs.has(lower)) this.lowerAttrs.set(lower, value);
    }
  }

  getAttribute(name: string): string | null {
    const exact = this.attrs.get(name);
    if (exact !== undefined) return exact;
    const lower = this.lowerAttrs.get(name.toLowerCase());
    return lower !== undefined ? lower : null;
  }

  appendChild<T extends MinimalXmlElement | { nodeType: 3; nodeName: "#text"; textContent: string }>(child: T): T {
    this.childNodes.push(child);
    return child;
  }

  get textContent(): string {
    let out = "";
    for (const child of this.childNodes) {
      out += child.textContent;
    }
    return out;
  }

  getElementsByTagName(name: string): MinimalXmlElement[] {
    const out: MinimalXmlElement[] = [];
    const wantAll = name === "*";
    const lower = name.toLowerCase();
    const visit = (node: MinimalXmlElement) => {
      for (const child of node.childNodes) {
        if (child.nodeType !== 1) continue;
        if (wantAll || child.tagName === name || child.tagName.toLowerCase() === lower) {
          out.push(child);
        }
        visit(child);
      }
    };
    visit(this);
    return out;
  }

  getElementsByTagNameNS(ns: string, local: string): MinimalXmlElement[] {
    const prefixed = `${ns}:${local}`.toLowerCase();
    const suffix = `:${local}`.toLowerCase();
    const out: MinimalXmlElement[] = [];
    const visit = (node: MinimalXmlElement) => {
      for (const child of node.childNodes) {
        if (child.nodeType !== 1) continue;
        const t = child.tagName.toLowerCase();
        if (t === prefixed || t.endsWith(suffix)) out.push(child);
        visit(child);
      }
    };
    visit(this);
    return out;
  }
}

class MinimalXmlDocument extends MinimalXmlElement {
  constructor() {
    super("#document");
  }

  createElement(tagName: string): MinimalXmlElement {
    return new MinimalXmlElement(tagName);
  }
}

function parseMinimalXml(xml: string): MinimalXmlDocument {
  const doc = new MinimalXmlDocument();
  const stack: MinimalXmlElement[] = [doc];
  const tokenRe =
    /<!\[CDATA\[([\s\S]*?)\]\]>|<!--[\s\S]*?-->|<\?[\s\S]*?\?>|<!DOCTYPE[\s\S]*?>|<(\/)?([A-Za-z_][\w:.-]*)((?:\s+[A-Za-z_][\w:.-]*(?:\s*=\s*(?:"[^"]*"|'[^']*'))?)*)\s*(\/)?>|([^<]+)/g;
  const attrRe = /([A-Za-z_][\w:.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)')/g;
  let m: RegExpExecArray | null;
  while ((m = tokenRe.exec(xml)) !== null) {
    const parent = stack[stack.length - 1];
    if (m[1] !== undefined) {
      parent.appendChild({ nodeType: 3, nodeName: "#text", textContent: m[1] });
    } else if (m[6] !== undefined) {
      parent.appendChild({ nodeType: 3, nodeName: "#text", textContent: decodeXmlEntities(m[6]) });
    } else if (m[3] !== undefined) {
      const isClosing = Boolean(m[2]);
      const tagName = m[3];
      const rawAttrs = m[4] || "";
      const selfClosing = Boolean(m[5]);
      if (isClosing) {
        for (let i = stack.length - 1; i > 0; i--) {
          if (stack[i].tagName === tagName) {
            stack.length = i;
            break;
          }
        }
      } else {
        const attrs = new Map<string, string>();
        attrRe.lastIndex = 0;
        let am: RegExpExecArray | null;
        while ((am = attrRe.exec(rawAttrs)) !== null) {
          attrs.set(am[1], decodeXmlEntities(am[2] ?? am[3] ?? ""));
        }
        const el = new MinimalXmlElement(tagName, attrs);
        parent.appendChild(el);
        if (!selfClosing) stack.push(el);
      }
    }
  }
  return doc;
}

class BrowserXmlDOMParser {
  parseFromString(source: string, mimeType: string): any {
    const NativeParser = (globalThis as any).DOMParser;
    if (typeof NativeParser === "function") {
      try {
        const doc = new NativeParser().parseFromString(source, mimeType);
        const rootTag = doc?.documentElement?.tagName;
        if (
          doc &&
          typeof doc.getElementsByTagName === "function" &&
          (typeof rootTag !== "string" || rootTag.toUpperCase() !== "HTML") &&
          doc.getElementsByTagName("parsererror").length === 0 &&
          doc.getElementsByTagName("graph").length > 0
        ) {
          return doc;
        }
      } catch {}
    }
    return parseMinimalXml(source);
  }
}

const XmlDocumentCheck = {
  [Symbol.hasInstance](value: unknown): boolean {
    if (!value || typeof value !== "object") return false;
    if (value instanceof MinimalXmlDocument) return true;
    const DocCtor = (globalThis as any).Document;
    if (typeof DocCtor === "function" && value instanceof DocCtor) return true;
    const XmlDocCtor = (globalThis as any).XMLDocument;
    if (typeof XmlDocCtor === "function" && value instanceof XmlDocCtor) return true;
    return typeof (value as any).getElementsByTagName === "function";
  },
};

const createGexfParser = require("graphology-gexf/common/parser.js");
const gexfWrite = require("graphology-gexf/common/writer.js");
const gexfParse = createGexfParser(BrowserXmlDOMParser, XmlDocumentCheck);
const gexf = {
  parse: gexfParse,
  write: gexfWrite,
};

const createGraphmlParser = require("graphology-graphml/common/parser.js");
const graphmlParse = createGraphmlParser(BrowserXmlDOMParser, XmlDocumentCheck);
const graphml = {
  parse: graphmlParse,
};

// Browser-safe SVG string renderer (graphology-svg/index.js requires Node `fs`).
const svgRenderer = require("graphology-svg/renderer.js");
const svgDefaults = require("graphology-svg/defaults.js");
const resolveGraphDefaults = require("graphology-utils/defaults");
function renderSvg(graph: any, settings?: any): string {
  return svgRenderer(graph, resolveGraphDefaults(settings || {}, svgDefaults.DEFAULTS));
}
const svg = Object.assign(renderSvg, {
  render: renderSvg,
  DEFAULTS: svgDefaults.DEFAULTS,
  DEFAULT_NODE_REDUCER: svgDefaults.DEFAULT_NODE_REDUCER,
  DEFAULT_EDGE_REDUCER: svgDefaults.DEFAULT_EDGE_REDUCER,
});

const Graphology = {
  Graph,
  DirectedGraph,
  UndirectedGraph,
  MultiGraph,
  MultiDirectedGraph,
  MultiUndirectedGraph,
  GraphError,
  InvalidArgumentsGraphError,
  NotFoundGraphError,
  UsageGraphError,
  from,
  assertions,
  canvas,
  communitiesLouvain,
  components,
  generators,
  gexf,
  graphml,
  indices,
  layout,
  layoutForce,
  layoutForceAtlas2,
  layoutNoverlap,
  metrics,
  operators,
  shortestPath,
  simplePath,
  svg,
  traversal,
  utils,
  default: Graph,
};

(globalThis as any).Graph = Graph;
(globalThis as any).graphology = Graphology;

export {
  Graph,
  DirectedGraph,
  UndirectedGraph,
  MultiGraph,
  MultiDirectedGraph,
  MultiUndirectedGraph,
  GraphError,
  InvalidArgumentsGraphError,
  NotFoundGraphError,
  UsageGraphError,
  from,
  assertions,
  canvas,
  communitiesLouvain,
  components,
  generators,
  gexf,
  graphml,
  indices,
  layout,
  layoutForce,
  layoutForceAtlas2,
  layoutNoverlap,
  metrics,
  operators,
  shortestPath,
  simplePath,
  svg,
  traversal,
  utils,
};

export default Graph;
