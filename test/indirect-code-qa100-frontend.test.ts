import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type { mountTarnavMarkdownHost as MountTarnavFn } from "../web/src/indirect-code/components/TarnavMarkdown";

const ROOT = path.join(import.meta.dir, "..");

interface TarnavHarnessMod {
  createRoot: typeof import("solid-js").createRoot;
  mountTarnavMarkdownHost: typeof MountTarnavFn;
  mermaidCalls: Array<{ id: string; text: string; theme: string }>;
  katexCalls: Array<{ tex: string; displayMode: boolean }>;
}

let harness: TarnavHarnessMod;

class MiniNode {
  nodeType: number;
  parentNode: MiniNode | null = null;
  childNodes: MiniNode[] = [];
  nodeValue: string | null = null;

  constructor(nodeType: number, nodeValue: string | null = null) {
    this.nodeType = nodeType;
    this.nodeValue = nodeValue;
  }

  get parentElement(): MiniElement | null {
    return this.parentNode instanceof MiniElement ? this.parentNode : null;
  }
  get firstChild(): MiniNode | null {
    return this.childNodes[0] ?? null;
  }
  get lastChild(): MiniNode | null {
    return this.childNodes[this.childNodes.length - 1] ?? null;
  }
  get nextSibling(): MiniNode | null {
    if (!this.parentNode) return null;
    const idx = this.parentNode.childNodes.indexOf(this);
    return idx >= 0 ? (this.parentNode.childNodes[idx + 1] ?? null) : null;
  }
  get nodeName(): string {
    return this.nodeType === 3 ? "#text" : this.nodeType === 11 ? "#document-fragment" : "";
  }
  get textContent(): string {
    if (this.nodeType === 3) return this.nodeValue ?? "";
    return this.childNodes.map((c) => c.textContent).join("");
  }
  set textContent(v: string) {
    if (this.nodeType === 3) {
      this.nodeValue = String(v);
      return;
    }
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    if (v) this.appendChild(new MiniText(String(v)));
  }
  appendChild<T extends MiniNode>(child: T): T {
    return this.insertBefore(child, null);
  }
  insertBefore<T extends MiniNode>(child: T, ref: MiniNode | null): T {
    if (child.nodeType === 11) {
      for (const grand of [...child.childNodes]) {
        this.insertBefore(grand, ref);
      }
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
  removeChild<T extends MiniNode>(child: T): T {
    const idx = this.childNodes.indexOf(child);
    if (idx >= 0) {
      this.childNodes.splice(idx, 1);
      child.parentNode = null;
    }
    return child;
  }
  replaceChild<T extends MiniNode>(next: MiniNode, old: T): T {
    this.insertBefore(next, old);
    this.removeChild(old);
    return old;
  }
  remove(): void {
    this.parentNode?.removeChild(this);
  }
  contains(target: MiniNode | null): boolean {
    let cur: MiniNode | null = target;
    while (cur) {
      if (cur === this) return true;
      cur = cur.parentNode;
    }
    return false;
  }
}

class MiniText extends MiniNode {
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

class MiniFragment extends MiniNode {
  constructor() {
    super(11, null);
  }
}

class MiniElement extends MiniNode {
  tagName: string;
  attrs = new Map<string, string>();
  style: Record<string, string> = {};
  listeners = new Map<string, Array<(e: any) => void>>();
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
  get children(): MiniElement[] {
    return this.childNodes.filter((c): c is MiniElement => c instanceof MiniElement);
  }
  get firstElementChild(): MiniElement | null {
    return this.children[0] ?? null;
  }
  get lastElementChild(): MiniElement | null {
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
    if (v) this.appendChild(new MiniText(String(v)));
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
  prepend(node: MiniNode): void {
    this.insertBefore(node, this.firstChild);
  }
  replaceChildren(...nodes: MiniNode[]): void {
    for (const c of this.childNodes) c.parentNode = null;
    this.childNodes = [];
    for (const n of nodes) this.appendChild(n);
  }
  addEventListener(type: string, fn: (e: any) => void) {
    const list = this.listeners.get(type) ?? [];
    list.push(fn);
    this.listeners.set(type, list);
  }
  removeEventListener(type: string, fn: (e: any) => void) {
    const list = this.listeners.get(type);
    if (!list) return;
    const idx = list.indexOf(fn);
    if (idx >= 0) list.splice(idx, 1);
  }
  click() {
    for (const fn of this.listeners.get("click") ?? []) {
      fn({ stopPropagation() {}, preventDefault() {}, target: this });
    }
  }
  matches(sel: string): boolean {
    const trimmed = sel.trim();
    if (trimmed === "code[data-hl]") {
      return this.tagName === "CODE" && this.hasAttribute("data-hl");
    }
    if (trimmed === 'code[data-streamdown="inline-code"]') {
      return this.tagName === "CODE" && this.getAttribute("data-streamdown") === "inline-code";
    }
    if (trimmed === 'a[data-streamdown="link"]:not([href])') {
      return (
        this.tagName === "A" &&
        this.getAttribute("data-streamdown") === "link" &&
        !this.hasAttribute("href")
      );
    }
    if (trimmed.startsWith(".")) {
      return this.classList.contains(trimmed.slice(1));
    }
    return this.tagName.toLowerCase() === trimmed.toLowerCase();
  }
  closest(sel: string): MiniElement | null {
    if (this.matches(sel)) return this;
    let cur: MiniElement | null = this.parentElement;
    while (cur) {
      if (cur.matches(sel)) return cur;
      cur = cur.parentElement;
    }
    return null;
  }
  querySelectorAll(sel: string): MiniElement[] {
    const out: MiniElement[] = [];
    const directScope = sel.startsWith(":scope > ");
    const rest = directScope ? sel.slice(":scope > ".length).trim() : sel.trim();
    const parts = rest.split(/\s+/);
    const matchesChain = (el: MiniElement): boolean => {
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
    const walk = (el: MiniElement) => {
      for (const c of el.children) {
        if (matchesChain(c)) out.push(c);
        walk(c);
      }
    };
    walk(this);
    return out;
  }
  querySelector(sel: string): MiniElement | null {
    return this.querySelectorAll(sel)[0] ?? null;
  }
}

class MiniAnchorElement extends MiniElement {
  constructor() {
    super("a");
  }
}

function createMiniDocument() {
  const documentElement = new MiniElement("html");
  documentElement.setAttribute("data-theme", "dark");
  const head = new MiniElement("head");
  const body = new MiniElement("body");
  documentElement.appendChild(head);
  documentElement.appendChild(body);
  const byId = new Map<string, MiniElement>();
  const doc = {
    hidden: false,
    documentElement,
    head,
    body,
    createElement(tag: string) {
      if (tag.toLowerCase() === "a") return new MiniAnchorElement();
      return new MiniElement(tag);
    },
    createTextNode(text: string) {
      return new MiniText(text);
    },
    createDocumentFragment() {
      return new MiniFragment();
    },
    getElementById(id: string) {
      return byId.get(id) ?? null;
    },
    registerById(id: string, el: MiniElement) {
      byId.set(id, el);
    },
    addEventListener() {},
    removeEventListener() {},
  };
  return doc;
}

async function withMiniDom<T>(fn: (doc: ReturnType<typeof createMiniDocument>) => Promise<T> | T): Promise<T> {
  const doc = createMiniDocument();
  const prevWin = (globalThis as any).window;
  const prevDoc = (globalThis as any).document;
  const prevNode = (globalThis as any).Node;
  const prevElement = (globalThis as any).Element;
  const prevAnchor = (globalThis as any).HTMLAnchorElement;
  (globalThis as any).window = { document: doc };
  (globalThis as any).document = doc;
  (globalThis as any).Node = { TEXT_NODE: 3, ELEMENT_NODE: 1 };
  (globalThis as any).Element = MiniElement;
  (globalThis as any).HTMLAnchorElement = MiniAnchorElement;
  try {
    return await fn(doc);
  } finally {
    (globalThis as any).window = prevWin;
    (globalThis as any).document = prevDoc;
    (globalThis as any).Node = prevNode;
    (globalThis as any).Element = prevElement;
    (globalThis as any).HTMLAnchorElement = prevAnchor;
  }
}

beforeAll(async () => {
  const solidClientPath = path.join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const solidStorePath = path.join(ROOT, "node_modules", "solid-js", "store", "dist", "store.js");
  const solidWebPath = path.join(ROOT, "node_modules", "solid-js", "web", "dist", "web.js");
  const entryPath = path.join(ROOT, "web/src/indirect-code/__qa100_tarnav_entry__.tsx");

  const buildRes = await Bun.build({
    entrypoints: [entryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "qa100-tarnav-harness",
        setup(build) {
          build.onResolve({ filter: /__qa100_tarnav_entry__\.tsx$/ }, () => ({ path: entryPath }));
          build.onLoad({ filter: /__qa100_tarnav_entry__\.tsx$/ }, async () => {
            const entryCode = `
              export { createRoot } from "solid-js";
              export { mountTarnavMarkdownHost } from "./components/TarnavMarkdown";
              export { mermaidCalls } from "mermaid";
              export { katexCalls } from "katex";
            `;
            const out = await transformAsync(entryCode, {
              filename: entryPath,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? entryCode, loader: "js" };
          });
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^solid-js\/store$/ }, () => ({ path: solidStorePath }));
          build.onResolve({ filter: /^solid-js\/web$/ }, () => ({ path: solidWebPath }));
          build.onResolve({ filter: /^highlight\.js/ }, (args) => ({ path: args.path, namespace: "stub-hljs" }));
          build.onLoad({ filter: /.*/, namespace: "stub-hljs" }, () => ({
            contents:
              "export default { registerLanguage() {}, highlight(s) { return { value: s }; }, getLanguage() { return true; } };",
            loader: "js",
          }));
          build.onResolve({ filter: /^katex$/ }, () => ({ path: "katex", namespace: "stub-katex" }));
          build.onLoad({ filter: /.*/, namespace: "stub-katex" }, () => ({
            contents: `
              export const katexCalls = [];
              export default {
                render(tex, el, opts) {
                  katexCalls.push({ tex, displayMode: !!opts?.displayMode });
                  if (opts?.throwOnError && (tex.includes("\\\\invalidcmd") || tex.includes("\\\\broken") || tex.includes("UNCLOSED_BRACE{") || /(^|[^\\\\])%/.test(tex) || tex.includes("×"))) {
                    throw new Error("KaTeX parse error: " + tex);
                  }
                  el.setAttribute("data-rendered-tex", tex);
                  el.textContent = "KATEX:" + tex;
                },
              };
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^mermaid$/ }, () => ({ path: "mermaid", namespace: "stub-mermaid" }));
          build.onLoad({ filter: /.*/, namespace: "stub-mermaid" }, () => ({
            contents: `
              export const mermaidCalls = [];
              let activeTheme = "default";
              export default {
                initialize(cfg) { activeTheme = cfg?.theme || "default"; },
                async render(id, text) {
                  mermaidCalls.push({ id, text, theme: activeTheme });
                  if (text.includes("BROKEN")) {
                    const stray = document.createElement("div");
                    stray.setAttribute("id", "d" + id);
                    document.body.appendChild(stray);
                    if (typeof document.registerById === "function") document.registerById("d" + id, stray);
                    throw new Error("Syntax error in diagram");
                  }
                  return { svg: '<svg data-mmd="' + id + '"><g>' + text + '</g></svg>' };
                },
              };
            `,
            loader: "js",
          }));
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({ path: "virtual:icons", namespace: "stub-icons" }));
          build.onLoad({ filter: /.*/, namespace: "stub-icons" }, () => ({
            contents:
              "export const registry = new Proxy({}, { get: () => ({ width: 16, height: 16, body: '<path />' }) }); export default registry;",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__qa100_tarnav_entry__.tsx")) return undefined;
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
    throw new Error(`Failed to bundle TarnavMarkdown QA100 harness: ${JSON.stringify(buildRes.logs)}`);
  }
  const js = await buildRes.outputs[0]!.text();
  harness = await withMiniDom(
    () => import(`data:text/javascript;base64,${Buffer.from(js, "utf8").toString("base64")}`),
  );
});

describe("QA100 TarnavMarkdown fixes (KaTeX CSS, bare placeholders, digit-start math, Mermaid)", () => {
  test("loads KaTeX CSS from /vendor/katex/katex.min.css and hydrates digit-start inline LaTeX while preserving currency", async () => {
    await withMiniDom((doc) => {
      harness.katexCalls.length = 0;
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      harness.createRoot((dispose) => {
        harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children:
            "Formula $1000 \\times 0{,}01 = 10$ e $9+50=59$. Precos: R$ 150,00, $100 e $200, $10/mês e $10-$20.",
          streaming: false,
        }));
        dispose();
      });

      const katexLinks = doc.head.children.filter((el) => el.tagName === "LINK");
      expect(katexLinks.some((l) => (l as any).href === "/vendor/katex/katex.min.css")).toBe(true);

      const rendered = harness.katexCalls.map((c) => c.tex);
      expect(rendered).toContain("1000 \\times 0{,}01 = 10");
      expect(rendered).toContain("9+50=59");
      expect(rendered).toHaveLength(2);

      const text = host.textContent;
      expect(text).toContain("R$ 150,00");
      expect(text).toContain("$100 e $200");
      expect(text).toContain("$10/mês");
      expect(text).toContain("$10-$20");
    });
  });

  test("inline/block math never renders red katex-error, preserves $SWARM_SCRATCH & unclosed $, repairs %/Unicode, and stays calm during streaming", async () => {
    await withMiniDom((doc) => {
      harness.katexCalls.length = 0;
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      const md = [
        'Scripts under "$SWARM_SCRATCH" (write "$SWARM_SCRATCH/tech-recon.md").',
        "Linha com $VAR_UNCLOSED sem fechar",
        "Ainda funciona **negrito** e fórmula válida $E = mc^2$, reparo $taxa = 12%$ e $2 × 3 = 6$.",
        "Invalido inline $\\invalidcmd{x}$ e bloco:",
        "$$\\broken{1}$$",
      ].join("\n\n");
      harness.createRoot((dispose) => {
        harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: md,
          streaming: false,
        }));
        dispose();
      });

      const text = host.textContent;
      expect(text).toContain('"$SWARM_SCRATCH" (write "$SWARM_SCRATCH/tech-recon.md")');
      expect(text).toContain("$VAR_UNCLOSED sem fechar");
      expect(text).toContain("KATEX:E = mc^2");
      expect(text).toContain("KATEX:taxa = 12\\%");
      expect(text).toContain("KATEX:2 \\times  3 = 6");
      // Invalid inline `$...$` unwraps cleanly to literal text (never red katex-error); invalid block falls back to neutral mono.
      expect(text).toContain("$\\invalidcmd{x}$");
      expect(host.querySelector(".rc-math-fallback")?.textContent).toBe("\\broken{1}");
      expect(host.querySelector(".katex-error")).toBeNull();
    });

    // Streaming incomplete equation never produces error markup.
    await withMiniDom((doc) => {
      harness.katexCalls.length = 0;
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      harness.createRoot((dispose) => {
        const ctrl = harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: "Parcial: $UNCLOSED_BRACE{1",
          streaming: true,
        }));
        ctrl.update(false);
        dispose();
      });
      expect(host.querySelector(".katex-error")).toBeNull();
      expect(host.querySelector(".rc-math-pending")?.textContent).toBe("$UNCLOSED_BRACE{1");
    });
  });

  test("unwraps bare [placeholder] brackets to literal text while preserving real links and [!NOTE] callouts", async () => {
    await withMiniDom((doc) => {
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      const md = [
        "Ola [Nome], agende para [data]. Atenciosamente, [Seu nome].",
        "",
        "Veja [site oficial](https://example.com).",
        "",
        "> [!NOTE]",
        "> Importante ler antes.",
      ].join("\n");
      harness.createRoot((dispose) => {
        harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: md,
          streaming: false,
        }));
        dispose();
      });

      const anchors = host.querySelectorAll("a");
      expect(anchors).toHaveLength(1);
      expect(anchors[0]!.getAttribute("href")).toBe("https://example.com");
      expect(anchors[0]!.textContent).toBe("site oficial");

      expect(host.textContent).toContain("Ola [Nome], agende para [data]. Atenciosamente, [Seu nome].");

      const bq = host.querySelector("blockquote");
      expect(bq?.dataset.callout).toBe("note");
      expect(bq?.textContent).toContain("Importante ler antes.");
    });
  });

  test("renders closed mermaid fences into SVG with Code/Diagram toggle and degrades cleanly on syntax error", async () => {
    await withMiniDom(async (doc) => {
      harness.mermaidCalls.length = 0;
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      const md = [
        "```mermaid",
        "graph TD",
        "  A --> B",
        "```",
        "",
        "```mermaid",
        "BROKEN DIAGRAM",
        "```",
      ].join("\n");

      let disposeRoot!: () => void;
      harness.createRoot((dispose) => {
        disposeRoot = dispose;
        harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: md,
          streaming: false,
        }));
      });

      // Allow the serialized lazy mermaid promise queue to settle.
      await new Promise((r) => setTimeout(r, 15));

      expect(harness.mermaidCalls).toHaveLength(2);
      expect(harness.mermaidCalls[0]!.theme).toBe("dark");

      const blocks = host.querySelectorAll(".tarnav-codeblock");
      expect(blocks).toHaveLength(2);

      // Valid block renders SVG preview, hides raw code by default, and toggles cleanly.
      const validBlock = blocks[0]!;
      const preview = validBlock.querySelector(".rc-mermaid-preview");
      const toggle = validBlock.querySelector(".rc-mermaid-toggle");
      const codeBox = validBlock.querySelector(".font-mono");
      expect(preview?.innerHTML).toContain("<svg");
      expect(preview?.hidden).toBe(false);
      expect(codeBox?.hidden).toBe(true);
      expect(toggle?.textContent).toBe("Code");

      toggle!.click();
      expect(preview?.hidden).toBe(true);
      expect(codeBox?.hidden).toBe(false);
      expect(toggle?.textContent).toBe("Diagram");

      // Invalid block leaves code visible with no preview and cleans up stray body nodes.
      const brokenBlock = blocks[1]!;
      expect(brokenBlock.querySelector(".rc-mermaid-preview")).toBeNull();
      expect(brokenBlock.querySelector(".font-mono")?.hidden).toBe(false);
      expect(doc.body.children.filter((c) => (c.getAttribute("id") || "").startsWith("drc-mmd-"))).toHaveLength(0);

      // Guard against removing the rendered <svg id="rc-mmd-N"> placed inside preview,
      // and ensure transient Mermaid import errors clear cached mermaidLoader for retries.
      const tarnavSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/TarnavMarkdown.tsx"), "utf8");
      expect(tarnavSrc).toContain("if (stray && (!previewEl || !previewEl.contains(stray))) stray.remove();");
      expect(tarnavSrc).toMatch(/\.catch\(\(\)\s*=>\s*\{\s*mermaidLoader\s*=\s*null;\s*return\s+null;\s*\}\)/);

      disposeRoot();
    });
  });

  test("renders subscripted uppercase variables, multi-letter symbols, and Leibniz derivatives via KaTeX while still unwrapping shell env vars and file paths", async () => {
    await withMiniDom((doc) => {
      harness.katexCalls.length = 0;
      const host = doc.createElement("div");
      doc.body.appendChild(host);
      const md = [
        "Vars: $A_1$, $X_0$, $H_2O$, $T_1 = 300$, $V_0 \\sin(\\theta)$, $GDP = C + I + G$, $F_1 = 2\\frac{PR}{P+R}$.",
        "Derivatives & ratios: $dy/dx$, $dx/dt$, $df/dx = 2x$, $a_1/b_2$, $10/20 = 0.5$.",
        'Shell vars: "$SWARM_SCRATCH", "$SWARM_SCRATCH/out.txt", "$HOME/.config", "$HOME/foo".',
        "Path spans: $src/index.ts$ and $web/src/app$ and $docs/guide$.",
      ].join("\n\n");
      harness.createRoot((dispose) => {
        harness.mountTarnavMarkdownHost(host as unknown as HTMLDivElement, () => ({
          children: md,
          streaming: false,
        }));
        dispose();
      });

      const rendered = harness.katexCalls.map((c) => c.tex);
      for (const expectedTex of [
        "A_1",
        "X_0",
        "H_2O",
        "T_1 = 300",
        "V_0 \\sin(\\theta)",
        "GDP = C + I + G",
        "F_1 = 2\\frac{PR}{P+R}",
        "dy/dx",
        "dx/dt",
        "df/dx = 2x",
        "a_1/b_2",
        "10/20 = 0.5",
      ]) {
        expect(rendered).toContain(expectedTex);
      }

      const text = host.textContent;
      expect(text).toContain('"$SWARM_SCRATCH", "$SWARM_SCRATCH/out.txt", "$HOME/.config", "$HOME/foo"');
      expect(text).toContain("$src/index.ts$");
      expect(text).toContain("$web/src/app$");
      expect(text).toContain("$docs/guide$");
      expect(rendered.some((t) => t.includes("SWARM_SCRATCH") || t.includes("HOME") || t.includes("src/index.ts") || t.includes("web/src/app") || t.includes("docs/guide"))).toBe(false);
    });
  });

  test("widget-doc hides .gu-touch-controls inside desktop fine-pointer chat iframes (>=560px)", () => {
    const docSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/components/generative-ui/widget-doc.ts"), "utf8");
    expect(docSrc).toContain("@media (min-width: 560px) and (hover: hover) and (pointer: fine)");
  });
});

describe("QA100 SPA layout, table wrapping, session restore & foreign error isolation", () => {
  test("ScrollOverlays centers floating Jump to latest pill cleanly above the composer (justify-center)", () => {
    const src = readFileSync(path.join(ROOT, "web/src/indirect-code/components/composer/ScrollOverlays.tsx"), "utf8");
    expect(src).toContain("flex justify-center pointer-events-none");
    expect(src).not.toContain("flex justify-end pointer-events-none");
  });

  test("scrollable markdown tables keep natural word wrapping so narrow mobile viewports scroll horizontally cleanly", () => {
    const css = readFileSync(path.join(ROOT, "web/src/styles/code.css"), "utf8");
    expect(css).toContain(".rc-markdown .rc-table-scroll:not(.overflow-hidden) td");
    expect(css).toContain("word-break: normal;");
    expect(css).toContain("overflow-wrap: normal;");
    expect(css).not.toContain(".gu-host-toolbar");
  });

  test("IndirectCodePage preserves saved session during sync and ignores foreign Session not found errors", () => {
    const pageSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/IndirectCodePage.tsx"), "utf8");
    const protoSrc = readFileSync(path.join(ROOT, "web/src/indirect-code/daemon-protocol.ts"), "utf8");
    const sdkUiTestSrc = readFileSync(path.join(ROOT, "scripts/test-indirect-gen-ui-sdk-ui.ts"), "utf8");
    expect(pageSrc).not.toContain("}, 2000);");
    expect(pageSrc).toContain("}, 12000);");
    expect(pageSrc).toContain("preserveSavedSession?: boolean");
    expect(pageSrc).toContain("const isForeignReq = Boolean(msg.requestId && !localRequestIds.has(msg.requestId));");
    expect(pageSrc).toContain('if (isForeignReq || (!msg.sessionId && !activeSessionId())) break;');
    expect(pageSrc).toContain("if (restoringSessionId && (!msg.sessionId || msg.sessionId === restoringSessionId))");

    // Offline / pre-host-load restore lock-out guard: hostSyncSettled and restoredHostId
    // must only settle when the host is actually online or the saved session was found.
    expect(pageSrc).toContain("if (hosts.activeHostId() === hostId && isHostOnline()) setHostSyncSettled(hostId);");
    expect(pageSrc).toContain("} else if (isHostOnline() && hostSyncSettled() === hid && fresh.length > 0) {");
    const onOpenIdx = pageSrc.indexOf("onOpen: (hostId) => {");
    const onOpenBlock = pageSrc.slice(onOpenIdx, onOpenIdx + 1700);
    expect(onOpenBlock).not.toMatch(/restoreTimeout\s*=\s*undefined;\s*restoredHostId\s*=\s*hid;/);

    // Typed widget_data protocol + early get_widget error settlement (no toast / session refetch).
    expect(protoSrc).toMatch(/type:\s*"widget_data"[^}]*found\?:\s*boolean;\s*busy\?:\s*boolean;\s*error\?:\s*string/);
    expect(pageSrc).toContain("noteWidgetData(msg);");
    expect(pageSrc).not.toContain("noteWidgetData(msg as any)");
    expect(pageSrc).toContain('if (msg.replyTo === "get_widget")');
    expect(pageSrc).toContain("failWidgetFetch(msg.requestId");

    // SDK UI test uses token-list sandbox attribute selector matching allow-scripts allow-forms.
    expect(sdkUiTestSrc).toContain('iframe[sandbox~="allow-scripts"]');
    expect(sdkUiTestSrc).not.toContain('iframe[sandbox="allow-scripts"]');
  });
});
