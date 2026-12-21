import { beforeAll, describe, expect, test } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import path from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import { createRoot } from "solid-js";
import { shouldCompressRelayEvent } from "../server/routes/relay";
import type { DaemonCommand, ProjectFileEntry } from "../web/src/indirect-code/daemon-protocol";
import {
  projectNavLayers,
  type NavLayerActions,
  type NavProjectionState,
} from "../web/src/indirect-code/hooks/useBackNavigation";
import { createProjectFiles } from "../web/src/indirect-code/hooks/useProjectFiles";
import { createReview } from "../web/src/indirect-code/hooks/useReview";
import {
  createSessionFileLoader,
  inferPreviewKind,
} from "../web/src/indirect-code/utils/sessionFileLoader";
import {
  parseLocalMarkdownFileHref,
  safeMarkdownUrl,
  type LocalFileLinkRef,
} from "../web/src/indirect-code/utils/swarmTools";
import type { PreviewFile } from "../web/src/indirect-code/types";

const ROOT = path.resolve(import.meta.dir, "..");
const readRepo = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

function bytesToBase64(bytes: Uint8Array): string {
  return Buffer.from(bytes).toString("base64");
}

function makeMinimalDomDocument() {
  class MiniNode {
    nodeType = 1;
    parentNode: MiniElement | null = null;
    childNodes: MiniNode[] = [];
    textContentValue = "";
    get parentElement(): MiniElement | null {
      return this.parentNode;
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
      return idx >= 0 ? this.parentNode.childNodes[idx + 1] ?? null : null;
    }
    remove() {
      if (!this.parentNode) return;
      const idx = this.parentNode.childNodes.indexOf(this);
      if (idx >= 0) this.parentNode.childNodes.splice(idx, 1);
      this.parentNode = null;
    }
  }

  class MiniText extends MiniNode {
    override nodeType = 3;
    constructor(text: string) {
      super();
      this.textContentValue = text;
    }
    get textContent(): string {
      return this.textContentValue;
    }
    set textContent(v: string) {
      this.textContentValue = v;
    }
    appendData(text: string) {
      this.textContentValue += text;
    }
    deleteData(offset: number, count: number) {
      this.textContentValue =
        this.textContentValue.slice(0, offset) + this.textContentValue.slice(offset + count);
    }
  }

  class MiniElement extends MiniNode {
    tagName: string;
    attrs = new Map<string, string>();
    dataset: Record<string, string> = {};
    style: Record<string, string> = {};
    listeners = new Map<string, Array<(e: any) => void>>();
    alt = "";
    innerHtmlValue = "";
    constructor(tag: string) {
      super();
      this.tagName = tag.toUpperCase();
    }
    get className(): string {
      return this.attrs.get("class") ?? "";
    }
    set className(v: string) {
      this.attrs.set("class", v);
    }
    get classList() {
      return {
        add: (...cls: string[]) => {
          const cur = new Set(this.className.split(/\s+/).filter(Boolean));
          for (const c of cls) cur.add(c);
          this.className = [...cur].join(" ");
        },
      };
    }
    get innerHTML(): string {
      return this.innerHtmlValue;
    }
    set innerHTML(v: string) {
      this.innerHtmlValue = v;
    }
    get textContent(): string {
      if (this.childNodes.length === 0) return this.textContentValue;
      return this.childNodes.map((c: any) => c.textContent ?? "").join("");
    }
    set textContent(v: string) {
      this.childNodes = [];
      this.textContentValue = v;
    }
    get children(): MiniElement[] {
      return this.childNodes.filter((c): c is MiniElement => c instanceof MiniElement);
    }
    get firstElementChild(): MiniElement | null {
      return this.children[0] ?? null;
    }
    get lastElementChild(): MiniElement | null {
      const ch = this.children;
      return ch[ch.length - 1] ?? null;
    }
    setAttribute(k: string, v: string) {
      this.attrs.set(k, String(v));
    }
    getAttribute(k: string): string | null {
      return this.attrs.has(k) ? this.attrs.get(k)! : null;
    }
    hasAttribute(k: string): boolean {
      return this.attrs.has(k);
    }
    removeAttribute(k: string) {
      this.attrs.delete(k);
    }
    appendChild<T extends MiniNode>(child: T): T {
      child.remove();
      child.parentNode = this;
      this.childNodes.push(child);
      return child;
    }
    prepend(child: MiniNode) {
      child.remove();
      child.parentNode = this;
      this.childNodes.unshift(child);
    }
    removeChild<T extends MiniNode>(child: T): T {
      const idx = this.childNodes.indexOf(child);
      if (idx >= 0) {
        this.childNodes.splice(idx, 1);
        child.parentNode = null;
      }
      return child;
    }
    replaceChildren(...nodes: MiniNode[]) {
      for (const c of this.childNodes) c.parentNode = null;
      this.childNodes = [];
      for (const n of nodes) this.appendChild(n);
    }
    insertAdjacentHTML(_pos: string, html: string) {
      this.innerHtmlValue = html + this.innerHtmlValue;
    }
    contains(node: MiniNode | null): boolean {
      let cur: MiniNode | null = node;
      while (cur) {
        if (cur === this) return true;
        cur = cur.parentNode;
      }
      return false;
    }
    matches(selector: string): boolean {
      const s = selector.trim();
      if (s === "a[data-local-file-path]") {
        return this.tagName === "A" && this.hasAttribute("data-local-file-path");
      }
      if (s === "a[href]") {
        return this.tagName === "A" && this.hasAttribute("href");
      }
      if (s === "code[data-hl]") {
        return this.tagName === "CODE" && this.hasAttribute("data-hl");
      }
      if (s === 'code[data-streamdown="inline-code"]') {
        return this.tagName === "CODE" && this.getAttribute("data-streamdown") === "inline-code";
      }
      if (s === "[data-md-image-frame]") return this.hasAttribute("data-md-image-frame");
      if (s === "[data-local-file-icon]") return this.hasAttribute("data-local-file-icon");
      if (s === "[data-swarm-link-icon]") return this.hasAttribute("data-swarm-link-icon");
      if (s === "table") return this.tagName === "TABLE";
      if (s === "thead") return this.tagName === "THEAD";
      if (s === ".tarnav-codeblock") return this.className.split(/\s+/).includes("tarnav-codeblock");
      return this.tagName === s.toUpperCase();
    }
    closest(selector: string): MiniElement | null {
      if (this.matches(selector)) return this;
      let cur: MiniElement | null = this.parentNode;
      while (cur) {
        if (cur.matches(selector)) return cur;
        cur = cur.parentNode;
      }
      return null;
    }
    querySelectorAll(selector: string): MiniElement[] {
      const out: MiniElement[] = [];
      const cleanSel = selector.replace(/^:scope\s*>\s*/, "");
      const directOnly = selector.startsWith(":scope >");
      const walk = (node: MiniElement) => {
        for (const child of node.children) {
          if (child.matches(cleanSel)) out.push(child);
          if (!directOnly) walk(child);
        }
      };
      walk(this);
      return out;
    }
    querySelector(selector: string): MiniElement | null {
      return this.querySelectorAll(selector)[0] ?? null;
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
    dispatchClick(target: MiniElement = this) {
      let prevented = false;
      let stopped = false;
      const ev = {
        target,
        preventDefault() {
          prevented = true;
        },
        stopPropagation() {
          stopped = true;
        },
      };
      for (const fn of [...(this.listeners.get("click") ?? [])]) {
        fn(ev);
      }
      return { prevented, stopped };
    }
  }

  const doc = {
    hidden: false,
    head: new MiniElement("head"),
    createElement: (tag: string) => new MiniElement(tag),
    createElementNS: (_ns: string, tag: string) => new MiniElement(tag),
    createTextNode: (text: string) => new MiniText(text),
    createDocumentFragment: () => new MiniElement("fragment"),
    addEventListener() {},
    removeEventListener() {},
  };

  return { doc, MiniElement, MiniText };
}

interface SsrHarnessMod {
  renderPreviewSsr: (file: PreviewFile) => string;
  renderCodeBlockSsr: (props: {
    text: string;
    language?: string;
    showLineNumbers?: boolean;
    highlightLines?: { start: number; end: number };
  }) => string;
  renderProjectFilesSsr: (opts: {
    open: boolean;
    root?: string;
    rootName?: string;
    path?: string;
    relPath?: string;
    parent?: string;
    entries?: ProjectFileEntry[];
    truncated?: boolean;
    showHidden?: boolean;
    loading?: boolean;
    error?: string;
  }) => string;
  mountTarnavMarkdownHost: typeof import("../web/src/indirect-code/components/TarnavMarkdown").mountTarnavMarkdownHost;
}

let ssrMod!: SsrHarnessMod;

beforeAll(async () => {
  const virtualEntryPath = path.join(ROOT, "web/src/indirect-code/__ssr_file_viewer_entry__.tsx");
  const realSolidWebServer = path.join(ROOT, "node_modules/solid-js/web/dist/server.js");

  const buildRes = await Bun.build({
    entrypoints: [virtualEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-file-viewer",
        setup(build) {
          build.onResolve({ filter: /__ssr_file_viewer_entry__\.tsx$/ }, () => ({
            path: virtualEntryPath,
          }));

          // Inline <Portal> children during SSR so Dialog/Modal contents render into HTML string.
          build.onResolve({ filter: /^solid-js\/web$/ }, (args) => {
            if (args.namespace === "solid-web-ssr-shim") {
              return { path: realSolidWebServer };
            }
            return { path: "solid-js/web", namespace: "solid-web-ssr-shim" };
          });
          build.onLoad({ filter: /.*/, namespace: "solid-web-ssr-shim" }, () => ({
            contents: `
              export * from ${JSON.stringify(realSolidWebServer)};
              export function Portal(props) { return props.children; }
            `,
            loader: "js",
          }));

          build.onResolve({ filter: /^virtual:icons$/ }, () => ({
            path: "virtual:icons",
            namespace: "virtual-icons",
          }));
          build.onLoad({ filter: /.*/, namespace: "virtual-icons" }, () => ({
            contents: `
              export const registry = new Proxy({}, {
                get(_target, prop) {
                  if (typeof prop !== "string") return undefined;
                  return { width: 24, height: 24, body: '<g data-glyph="' + prop + '"></g>' };
                }
              });
              export const icons = registry;
              export default registry;
            `,
            loader: "js",
          }));

          build.onResolve({ filter: /^mermaid$/ }, (args) => ({
            path: args.path,
            namespace: "stub-mermaid",
          }));
          build.onLoad({ filter: /.*/, namespace: "stub-mermaid" }, () => ({
            contents: "export default { initialize() {}, async render() { return { svg: '<svg></svg>' }; } };",
            loader: "js",
          }));
          build.onLoad({ filter: /\.css$/ }, () => ({ contents: "", loader: "js" }));

          build.onLoad({ filter: /__ssr_file_viewer_entry__\.tsx$/ }, async () => {
            const entryCode = `
              import { createSignal } from "solid-js";
              import { renderToString } from "solid-js/web";
              import { ModalCtx } from "./ctx";
              import { PreviewModal } from "./modals/PreviewModal";
              import { ProjectFilesModal } from "./modals/ProjectFilesModal";
              import { CodeBlock } from "./components/CodeBlock";
              export { mountTarnavMarkdownHost } from "./components/TarnavMarkdown";

              function baseModalCtx(overrides) {
                const [copied, setCopied] = createSignal(false);
                return {
                  previewFile: () => null,
                  setPreviewFile: () => {},
                  closePreviewFile: () => {},
                  previewCopied: copied,
                  setPreviewCopied: setCopied,
                  downloadPreviewFile: () => {},
                  openLocalFile: () => {},
                  openLightbox: () => {},
                  showProjectFilesModal: () => false,
                  openProjectFiles: () => {},
                  closeProjectFiles: () => {},
                  projectFilesLoading: () => false,
                  projectFilesError: () => "",
                  projectFilesRoot: () => "/work/repo",
                  projectFilesRootName: () => "repo",
                  projectFilesPath: () => "/work/repo",
                  projectFilesRelPath: () => "",
                  projectFilesParent: () => "",
                  projectFilesEntries: () => [],
                  projectFilesTruncated: () => false,
                  projectFilesShowHidden: () => false,
                  projectFilesNavStack: () => [],
                  navigateProjectDir: () => {},
                  stepBackProjectFilesFolder: () => false,
                  goProjectFilesParent: () => {},
                  goProjectFilesRoot: () => {},
                  toggleProjectFilesHidden: () => {},
                  openProjectFileEntry: () => {},
                  ...overrides,
                };
              }

              export function renderPreviewSsr(file) {
                return renderToString(() => (
                  <ModalCtx.Provider value={baseModalCtx({ previewFile: () => file })}>
                    <PreviewModal />
                  </ModalCtx.Provider>
                ));
              }

              export function renderCodeBlockSsr(props) {
                return renderToString(() => (
                  <CodeBlock
                    text={props.text}
                    language={props.language}
                    showLineNumbers={props.showLineNumbers}
                    highlightLines={props.highlightLines}
                  />
                ));
              }

              export function renderProjectFilesSsr(opts) {
                return renderToString(() => (
                  <ModalCtx.Provider
                    value={baseModalCtx({
                      showProjectFilesModal: () => opts.open,
                      projectFilesRoot: () => opts.root ?? "/work/repo",
                      projectFilesRootName: () => opts.rootName ?? "repo",
                      projectFilesPath: () => opts.path ?? opts.root ?? "/work/repo",
                      projectFilesRelPath: () => opts.relPath ?? "",
                      projectFilesParent: () => opts.parent ?? "",
                      projectFilesEntries: () => opts.entries ?? [],
                      projectFilesTruncated: () => Boolean(opts.truncated),
                      projectFilesShowHidden: () => Boolean(opts.showHidden),
                      projectFilesLoading: () => Boolean(opts.loading),
                      projectFilesError: () => opts.error ?? "",
                    })}
                  >
                    <ProjectFilesModal />
                  </ModalCtx.Provider>
                ));
              }
            `;
            const transformed = await transformAsync(entryCode, {
              filename: virtualEntryPath,
              presets: [[solidPreset, { generate: "ssr", hydratable: false }]],
              babelrc: false,
              configFile: false,
            });
            return { contents: transformed?.code ?? entryCode, loader: "js" };
          });

          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_file_viewer_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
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
    throw new Error(`Failed to bundle SSR file-viewer harness: ${JSON.stringify(buildRes.logs)}`);
  }
  const jsText = await buildRes.outputs[0]!.text();
  ssrMod = await import(
    `data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`
  );
}, 30_000);

describe("parseLocalMarkdownFileHref & safeMarkdownUrl", () => {
  test("recognizes relative paths, file:// URLs, Windows/POSIX paths, $BRAIN_DIR, bare filenames, and #L line ranges", () => {
    expect(parseLocalMarkdownFileHref("./foo/bar.ts")).toEqual({ path: "./foo/bar.ts" });
    expect(parseLocalMarkdownFileHref("../docs/plan.md#L10-L25")).toEqual({
      path: "../docs/plan.md",
      lineStart: 10,
      lineEnd: 25,
    });
    expect(parseLocalMarkdownFileHref("src/app.tsx#L42")).toEqual({
      path: "src/app.tsx",
      lineStart: 42,
      lineEnd: 42,
    });
    expect(parseLocalMarkdownFileHref("docs/plan.md#L30-12")).toEqual({
      path: "docs/plan.md",
      lineStart: 12,
      lineEnd: 30,
    });
    expect(parseLocalMarkdownFileHref("file:///C:/Users/dev/My%20Project/main.go#L5-L9")).toEqual({
      path: "C:/Users/dev/My Project/main.go",
      lineStart: 5,
      lineEnd: 9,
    });
    expect(parseLocalMarkdownFileHref("file:///home/user/notes%201.md")).toEqual({
      path: "/home/user/notes 1.md",
    });
    expect(parseLocalMarkdownFileHref("file://localhost/tmp/out.txt")).toEqual({
      path: "/tmp/out.txt",
    });
    expect(parseLocalMarkdownFileHref("C:\\work\\repo\\index.ts#L1-L2")).toEqual({
      path: "C:\\work\\repo\\index.ts",
      lineStart: 1,
      lineEnd: 2,
    });
    expect(parseLocalMarkdownFileHref("/home/user/report.pdf")).toEqual({
      path: "/home/user/report.pdf",
    });
    expect(parseLocalMarkdownFileHref("$BRAIN_DIR/analysis.md")).toEqual({
      path: "$BRAIN_DIR/analysis.md",
    });
    expect(parseLocalMarkdownFileHref("$SWARM_SCRATCH/notes.txt")).toEqual({
      path: "$SWARM_SCRATCH/notes.txt",
    });
    // Trailing-slash directory paths & bare $BRAIN_DIR / $SWARM_SCRATCH
    expect(parseLocalMarkdownFileHref("src/")).toEqual({ path: "src/" });
    expect(parseLocalMarkdownFileHref("./src/")).toEqual({ path: "./src/" });
    expect(parseLocalMarkdownFileHref("src/components/")).toEqual({ path: "src/components/" });
    expect(parseLocalMarkdownFileHref("web/")).toEqual({ path: "web/" });
    expect(parseLocalMarkdownFileHref("docs/")).toEqual({ path: "docs/" });
    expect(parseLocalMarkdownFileHref("/abs/dir/")).toEqual({ path: "/abs/dir/" });
    expect(parseLocalMarkdownFileHref("C:/dir/")).toEqual({ path: "C:/dir/" });
    expect(parseLocalMarkdownFileHref("C:\\work\\dir\\")).toEqual({ path: "C:\\work\\dir\\" });
    expect(parseLocalMarkdownFileHref("$BRAIN_DIR/")).toEqual({ path: "$BRAIN_DIR/" });
    expect(parseLocalMarkdownFileHref("$SWARM_SCRATCH/")).toEqual({ path: "$SWARM_SCRATCH/" });
    expect(parseLocalMarkdownFileHref("$BRAIN_DIR")).toEqual({ path: "$BRAIN_DIR" });
    expect(parseLocalMarkdownFileHref("$SWARM_SCRATCH")).toEqual({ path: "$SWARM_SCRATCH" });
    expect(parseLocalMarkdownFileHref("README.md")).toEqual({ path: "README.md" });
    expect(parseLocalMarkdownFileHref("package.json")).toEqual({ path: "package.json" });
    expect(parseLocalMarkdownFileHref("Makefile")).toEqual({ path: "Makefile" });
    expect(parseLocalMarkdownFileHref("Dockerfile")).toEqual({ path: "Dockerfile" });
    expect(parseLocalMarkdownFileHref("go.mod")).toEqual({ path: "go.mod" });
    expect(parseLocalMarkdownFileHref("Cargo.toml")).toEqual({ path: "Cargo.toml" });
  });

  test("strictly rejects external URLs, dangerous schemes, pure anchors, bare root/dot paths, and web domains", () => {
    for (const bad of [
      "",
      "   ",
      "#section",
      "#L10",
      "http://example.com/a.ts",
      "https://example.com/docs/readme.md",
      "mailto:user@example.com",
      "tel:+1234567890",
      "javascript:alert(1)",
      "vbscript:msgbox(1)",
      "data:text/plain;base64,SGVsbG8=",
      "blob:https://example.com/123",
      "swarm:board",
      "swarm:board/42",
      "//example.com/foo.ts",
      "\\\\server\\share\\file.txt",
      "file://evil.com/share/a.ts",
      "/",
      "\\",
      ".",
      "..",
      "./",
      ".\\",
      "../",
      "..\\",
      "example.com",
      "example.com/",
      "docs.example.org",
      "docs.github.com/en/",
      "example.com/path/to/page",
      "plainword",
    ]) {
      expect(parseLocalMarkdownFileHref(bad)).toBeNull();
    }
  });

  test("safeMarkdownUrl permits validated local file links alongside standard web and swarm links", () => {
    expect(safeMarkdownUrl("file:///C:/work/app.ts#L10-L25", false)).toBe(
      "file:///C:/work/app.ts#L10-L25",
    );
    expect(safeMarkdownUrl("src/app.tsx#L5", false)).toBe("src/app.tsx#L5");
    expect(safeMarkdownUrl("C:\\repo\\README.md", false)).toBe("C:\\repo\\README.md");
    expect(safeMarkdownUrl("swarm:board/7", false)).toBe("swarm:board/7");
    expect(safeMarkdownUrl("https://example.com/x", false)).toBe("https://example.com/x");
    expect(safeMarkdownUrl("javascript:alert(1)", false)).toBeNull();
    expect(safeMarkdownUrl("data:text/html,<script>", false)).toBeNull();
    expect(safeMarkdownUrl("vbscript:evil", false)).toBeNull();
  });
});

describe("Relay compression whitelist for project_files & session_file_data", () => {
  test("compresses project_files and unchunked text session_file_data only", () => {
    expect(shouldCompressRelayEvent({ type: "project_files", entries: [] })).toBe(true);
    expect(
      shouldCompressRelayEvent({
        type: "session_file_data",
        chunked: false,
        text: "const x = 1;",
      }),
    ).toBe(true);
    expect(
      shouldCompressRelayEvent({
        type: "session_file_data",
        text: "const x = 1;",
      }),
    ).toBe(true);
    expect(
      shouldCompressRelayEvent({
        type: "session_file_data",
        chunked: true,
        text: "ignored",
      }),
    ).toBe(false);
    expect(
      shouldCompressRelayEvent({
        type: "session_file_data",
        chunked: false,
        data: "iVBORw0KGgo=",
      }),
    ).toBe(false);
    expect(
      shouldCompressRelayEvent({
        type: "session_file_chunk",
        chunkIndex: 0,
        totalChunks: 2,
        data: "AAAA",
      }),
    ).toBe(false);
  });
});

describe("createSessionFileLoader — single-frame, chunked reassembly, cancel, and errors", () => {
  test("reassembles chunked UTF-8 text (including multi-byte split across chunks) with progress", () => {
    const sent: DaemonCommand[] = [];
    const updates: PreviewFile[] = [];
    const loader = createSessionFileLoader({
      send: (c) => sent.push(c),
      isOpen: () => true,
      isHostOnline: () => true,
      onUpdate: (f) => updates.push(f),
    });

    const reqId = loader.openFile({
      path: "docs/notes.md",
      sessionId: "s1",
      highlightLines: { start: 3, end: 5 },
    });
    expect(sent).toHaveLength(1);
    expect(sent[0]).toMatchObject({
      type: "get_session_file",
      requestId: reqId,
      sessionId: "s1",
      path: "docs/notes.md",
    });
    expect(updates[updates.length - 1]?.loading).toBe(true);

    const fullText = "Hello 🌍 world — café 🚀 line 2\nline 3";
    const fullBytes = new TextEncoder().encode(fullText);
    const splitAt = 8;
    const part0 = fullBytes.slice(0, splitAt);
    const part1 = fullBytes.slice(splitAt);

    loader.noteFileData({
      type: "session_file_data",
      requestId: reqId,
      name: "notes.md",
      path: "/proj/docs/notes.md",
      relPath: "docs/notes.md",
      kind: "markdown",
      mediaType: "text/markdown",
      size: fullBytes.byteLength,
      totalBytes: fullBytes.byteLength,
      streamBytes: fullBytes.byteLength,
      chunked: true,
      encoding: "utf8-base64",
      totalChunks: 2,
    });
    expect(updates[updates.length - 1]?.loading).toBe(true);
    expect(updates[updates.length - 1]?.loadProgress).toEqual({
      loadedBytes: 0,
      totalBytes: fullBytes.byteLength,
    });

    loader.noteFileChunk({
      type: "session_file_chunk",
      requestId: reqId,
      chunkIndex: 0,
      totalChunks: 2,
      data: bytesToBase64(part0),
      done: false,
    });
    expect(updates[updates.length - 1]?.loading).toBe(true);
    expect(updates[updates.length - 1]?.loadProgress?.loadedBytes).toBe(part0.byteLength);

    loader.noteFileChunk({
      type: "session_file_chunk",
      requestId: reqId,
      chunkIndex: 1,
      totalChunks: 2,
      data: bytesToBase64(part1),
      done: true,
    });
    const finalFile = updates[updates.length - 1]!;
    expect(finalFile.loading).toBe(false);
    expect(finalFile.text).toBe(fullText);
    expect(finalFile.kind).toBe("markdown");
    expect(finalFile.highlightLines).toEqual({ start: 3, end: 5 });
    loader.dispose();
  });

  test("reassembles chunked binary payload (PDF/video) byte-for-byte into Uint8Array + Blob", async () => {
    const sent: DaemonCommand[] = [];
    const updates: PreviewFile[] = [];
    const loader = createSessionFileLoader({
      send: (c) => sent.push(c),
      isOpen: () => true,
      isHostOnline: () => true,
      onUpdate: (f) => updates.push(f),
    });

    const reqId = loader.openFile({ path: "manual.pdf", projectId: "p1" });
    const raw = new Uint8Array([0x25, 0x50, 0x44, 0x46, 0x2d, 0x31, 0x2e, 0x37, 0x0a, 0x00, 0xff]);
    loader.noteFileData({
      type: "session_file_data",
      requestId: reqId,
      name: "manual.pdf",
      kind: "pdf",
      mediaType: "application/pdf",
      size: raw.byteLength,
      totalBytes: raw.byteLength,
      streamBytes: raw.byteLength,
      chunked: true,
      encoding: "base64",
      totalChunks: 2,
    });
    loader.noteFileChunk({
      type: "session_file_chunk",
      requestId: reqId,
      chunkIndex: 1,
      totalChunks: 2,
      data: bytesToBase64(raw.slice(5)),
      done: false,
    });
    loader.noteFileChunk({
      type: "session_file_chunk",
      requestId: reqId,
      chunkIndex: 0,
      totalChunks: 2,
      data: bytesToBase64(raw.slice(0, 5)),
      done: true,
    });

    const finalFile = updates[updates.length - 1]!;
    expect(finalFile.loading).toBe(false);
    expect(finalFile.kind).toBe("pdf");
    expect(finalFile.bytes).toEqual(raw);
    expect(finalFile.blob).toBeInstanceOf(Blob);
    expect(new Uint8Array(await finalFile.blob!.arrayBuffer())).toEqual(raw);
    loader.dispose();
  });

  test("preserves both text and raw bytes for single-frame SVG and decodes chunked base64 text", () => {
    const sent: DaemonCommand[] = [];
    const updates: PreviewFile[] = [];
    const loader = createSessionFileLoader({
      send: (c) => sent.push(c),
      isOpen: () => true,
      isHostOnline: () => true,
      onUpdate: (f) => updates.push(f),
    });

    const svgReq = loader.openFile({ path: "assets/logo.svg", sessionId: "s1" });
    const svgText = '<svg xmlns="http://www.w3.org/2000/svg"><circle r="4"/></svg>';
    const svgBytes = new TextEncoder().encode(svgText);
    loader.noteFileData({
      type: "session_file_data",
      requestId: svgReq,
      name: "logo.svg",
      kind: "image",
      mediaType: "image/svg+xml",
      size: svgBytes.byteLength,
      chunked: false,
      text: svgText,
      data: bytesToBase64(svgBytes),
    });
    const svgFile = updates[updates.length - 1]!;
    expect(svgFile.loading).toBe(false);
    expect(svgFile.kind).toBe("image");
    expect(svgFile.text).toBe(svgText);
    expect(svgFile.bytes).toEqual(svgBytes);
    expect(svgFile.blob).toBeInstanceOf(Blob);

    const logReq = loader.openFile({ path: "large.log", sessionId: "s1" });
    const logText = "chunked daemon text payload\nline 2";
    const logBytes = new TextEncoder().encode(logText);
    loader.noteFileData({
      type: "session_file_data",
      requestId: logReq,
      name: "large.log",
      kind: "text",
      mediaType: "text/plain",
      size: logBytes.byteLength,
      totalBytes: logBytes.byteLength * 2,
      streamBytes: logBytes.byteLength,
      truncated: true,
      chunked: true,
      encoding: "base64",
      totalChunks: 1,
    });
    loader.noteFileChunk({
      type: "session_file_chunk",
      requestId: logReq,
      chunkIndex: 0,
      totalChunks: 1,
      data: bytesToBase64(logBytes),
      done: true,
    });
    const logFile = updates[updates.length - 1]!;
    expect(logFile.loading).toBe(false);
    expect(logFile.text).toBe(logText);
    expect(logFile.serverTruncated).toBe(true);
    expect(logFile.totalBytes).toBe(logBytes.byteLength * 2);
    loader.dispose();
  });

  test("sends cancel_file_read on cancel or superseded request and handles offline errors", () => {
    const sent: DaemonCommand[] = [];
    const updates: PreviewFile[] = [];
    let online = true;
    const loader = createSessionFileLoader({
      send: (c) => sent.push(c),
      isOpen: () => online,
      isHostOnline: () => online,
      onUpdate: (f) => updates.push(f),
    });

    const req1 = loader.openFile({ path: "big.mp4" });
    loader.cancelActive(true);
    expect(sent.some((c) => c.type === "cancel_file_read" && c.requestId === req1)).toBe(true);

    const countAfterCancel = updates.length;
    expect(
      loader.noteFileChunk({
        type: "session_file_chunk",
        requestId: req1,
        chunkIndex: 0,
        totalChunks: 1,
        data: "AAAA",
        done: true,
      }),
    ).toBe(false);
    expect(updates.length).toBe(countAfterCancel);

    online = false;
    loader.openFile({ path: "offline.ts" });
    expect(updates[updates.length - 1]?.loading).toBe(false);
    expect(updates[updates.length - 1]?.loadError).toContain("offline");
    loader.dispose();
  });

  test("inferPreviewKind classifies all supported file types", () => {
    expect(inferPreviewKind(undefined, "guide.md")).toBe("markdown");
    expect(inferPreviewKind(undefined, "app.tsx")).toBe("code");
    expect(inferPreviewKind(undefined, "doc.pdf", "application/pdf")).toBe("pdf");
    expect(inferPreviewKind(undefined, "clip.mp4", "video/mp4")).toBe("video");
    expect(inferPreviewKind(undefined, "track.mp3", "audio/mpeg")).toBe("audio");
    expect(inferPreviewKind(undefined, "hero.png", "image/png")).toBe("image");
    expect(inferPreviewKind(undefined, "archive.zip", "application/zip")).toBe("binary");
  });
});

describe("createProjectFiles domain logic", () => {
  test("browses project root, subfolders, toggles hidden files, blocks protected files, and opens preview", () => {
    const sent: DaemonCommand[] = [];
    const opened: any[] = [];
    createRoot((dispose) => {
      const pf = createProjectFiles({
        send: (c) => sent.push(c),
        isOpen: () => true,
        isHostOnline: () => true,
        getHostId: () => "h1",
        getProjectId: () => "proj-1",
        getSessionId: () => "sess-1",
        getProjectName: () => "my-app",
        getProjectPath: () => "/work/my-app",
        openFile: (req) => opened.push(req),
      });

      pf.openProjectFiles();
      expect(pf.showProjectFilesModal()).toBe(true);
      expect(pf.projectFilesLoading()).toBe(true);
      const firstReq = sent[0]!;
      expect(firstReq).toMatchObject({
        type: "browse_project_files",
        projectId: "proj-1",
        sessionId: "sess-1",
        showHidden: false,
      });

      const entries: ProjectFileEntry[] = [
        { name: "src", path: "/work/my-app/src", relPath: "src", isDir: true, kind: "dir" },
        {
          name: "README.md",
          path: "/work/my-app/README.md",
          relPath: "README.md",
          isDir: false,
          size: 512,
          kind: "markdown",
        },
        {
          name: ".env",
          path: "/work/my-app/.env",
          relPath: ".env",
          isDir: false,
          size: 64,
          kind: "code",
          protected: true,
        },
      ];
      pf.noteProjectFiles({
        type: "project_files",
        requestId: firstReq.requestId,
        root: "/work/my-app",
        rootName: "my-app",
        path: "/work/my-app",
        relPath: "",
        parent: "",
        entries,
      });
      expect(pf.projectFilesLoading()).toBe(false);
      expect(pf.projectFilesEntries()).toHaveLength(3);
      expect(pf.projectFilesParent()).toBe("");

      pf.openProjectFileEntry(entries[2]!);
      expect(opened).toHaveLength(0);

      pf.openProjectFileEntry(entries[1]!);
      expect(opened).toHaveLength(1);
      expect(opened[0]).toMatchObject({
        path: "README.md",
        name: "README.md",
        kindHint: "markdown",
        projectId: "proj-1",
        sessionId: "sess-1",
      });
      expect(pf.showProjectFilesModal()).toBe(true);

      pf.openProjectFileEntry(entries[0]!);
      const subReq = sent[1]!;
      expect(subReq).toMatchObject({ type: "browse_project_files", path: "src", showHidden: false });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: subReq.requestId,
        root: "/work/my-app",
        rootName: "my-app",
        path: "/work/my-app/src",
        relPath: "src",
        parent: "/work/my-app",
        entries: [],
      });
      expect(pf.projectFilesRelPath()).toBe("src");
      expect(pf.projectFilesParent()).toBe("/work/my-app");

      pf.toggleProjectFilesHidden();
      expect(sent[2]).toMatchObject({
        type: "browse_project_files",
        path: "src",
        showHidden: true,
      });

      dispose();
    });
  });

  test("keeps virtual session roots ($BRAIN_DIR, $SWARM_SCRATCH) and pdf_cache inside their roots on goRoot, goParent, and openEntry", () => {
    const sent: DaemonCommand[] = [];
    const opened: any[] = [];
    createRoot((dispose) => {
      const pf = createProjectFiles({
        send: (c) => sent.push(c),
        isOpen: () => true,
        isHostOnline: () => true,
        getHostId: () => "h1",
        getProjectId: () => "proj-1",
        getSessionId: () => "sess-1",
        getProjectName: () => "my-app",
        getProjectPath: () => "/work/my-app",
        openFile: (req) => opened.push(req),
      });

      // 1. $BRAIN_DIR subdir -> goRoot() navigates to "$BRAIN_DIR" (never ""), goParent() at root is a no-op
      pf.openProjectFiles({ initialPath: "$BRAIN_DIR/notes" });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: (sent[0] as any).requestId,
        root: "/data/sessions/sess-1/brain",
        rootName: "$BRAIN_DIR",
        path: "/data/sessions/sess-1/brain/notes",
        relPath: "$BRAIN_DIR/notes",
        parent: "/data/sessions/sess-1/brain",
        entries: [],
      });
      pf.goProjectFilesRoot();
      expect(sent[1]).toMatchObject({ type: "browse_project_files", path: "$BRAIN_DIR" });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: (sent[1] as any).requestId,
        root: "/data/sessions/sess-1/brain",
        rootName: "$BRAIN_DIR",
        path: "/data/sessions/sess-1/brain",
        relPath: "$BRAIN_DIR",
        parent: "",
        entries: [],
      });
      const countAtBrainRoot = sent.length;
      pf.goProjectFilesParent();
      expect(sent.length).toBe(countAtBrainRoot);

      // 2. $SWARM_SCRATCH -> goRoot() stays in "$SWARM_SCRATCH"
      pf.openProjectFiles({ initialPath: "$SWARM_SCRATCH/artifacts" });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: (sent[sent.length - 1] as any).requestId,
        root: "/data/sessions/sess-1/scratch",
        rootName: "$SWARM_SCRATCH",
        path: "/data/sessions/sess-1/scratch/artifacts",
        relPath: "$SWARM_SCRATCH/artifacts",
        parent: "/data/sessions/sess-1/scratch",
        entries: [],
      });
      pf.goProjectFilesRoot();
      expect(sent[sent.length - 1]).toMatchObject({
        type: "browse_project_files",
        path: "$SWARM_SCRATCH",
      });

      // 3. pdf_cache: openEntry uses entry.path when entry.relPath is empty, preserving leading "/",
      //    and goParent() navigates to listing.parent (or root at root) without ever sending ""!
      pf.openProjectFiles({ initialPath: "/data/pdf_cache/doc123" });
      const pdfReq = sent[sent.length - 1] as any;
      pf.noteProjectFiles({
        type: "project_files",
        requestId: pdfReq.requestId,
        root: "/data/pdf_cache",
        rootName: "pdf_cache",
        path: "/data/pdf_cache/doc123",
        relPath: "doc123",
        parent: "/data/pdf_cache",
        entries: [
          {
            name: "pages",
            path: "/data/pdf_cache/doc123/pages",
            relPath: "",
            isDir: true,
            kind: "dir",
          },
          {
            name: "index.md",
            path: "/data/pdf_cache/doc123/index.md",
            relPath: "",
            isDir: false,
            kind: "markdown",
          },
        ],
      });

      pf.openProjectFileEntry(pf.projectFilesEntries()[1]!);
      expect(opened[0]).toMatchObject({ path: "/data/pdf_cache/doc123/index.md", name: "index.md" });

      pf.openProjectFileEntry(pf.projectFilesEntries()[0]!);
      const pagesReq = sent[sent.length - 1] as any;
      expect(pagesReq).toMatchObject({
        type: "browse_project_files",
        path: "/data/pdf_cache/doc123/pages",
      });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: pagesReq.requestId,
        root: "/data/pdf_cache",
        rootName: "pdf_cache",
        path: "/data/pdf_cache/doc123/pages",
        relPath: "doc123/pages",
        parent: "/data/pdf_cache/doc123",
        entries: [],
      });

      pf.goProjectFilesParent();
      const parentReq = sent[sent.length - 1] as any;
      expect(parentReq).toMatchObject({
        type: "browse_project_files",
        path: "/data/pdf_cache/doc123",
      });
      pf.noteProjectFiles({
        type: "project_files",
        requestId: parentReq.requestId,
        root: "/data/pdf_cache",
        rootName: "pdf_cache",
        path: "/data/pdf_cache",
        relPath: "",
        parent: "",
        entries: [],
      });

      // At pdf_cache root (parent === ""), goParent() delegates to goRoot() sending "/data/pdf_cache", never ""
      pf.goProjectFilesParent();
      expect(sent[sent.length - 1]).toMatchObject({
        type: "browse_project_files",
        path: "/data/pdf_cache",
      });

      dispose();
    });
  });
});

describe("PreviewModal & ProjectFilesModal SSR/DOM verification", () => {
  test("PreviewModal removes Limit preview and renders chromeless Markdown, #L highlight, PDF, video, audio, image, binary, loading, error, and server-truncated states", () => {
    const src = readRepo("web/src/indirect-code/modals/PreviewModal.tsx");
    const reviewSrc = readRepo("web/src/indirect-code/hooks/useReview.ts");
    expect(src).not.toContain("Limit preview");
    expect(src).not.toContain("Preview limits only affect");
    expect(src).not.toContain("truncatePreviewFile");
    expect(reviewSrc).not.toContain("truncatePreviewFile");
    expect(reviewSrc).not.toContain("showTruncateInput");
    expect(src).toContain("chromeless");

    const mdHtml = ssrMod.renderPreviewSsr({
      name: "README.md",
      relPath: "docs/README.md",
      mime: "text/markdown",
      kind: "markdown",
      text: "# Title\n\nHello markdown",
      size: 24,
    });
    expect(mdHtml).not.toContain("Limit preview");
    expect(mdHtml).toContain("README.md");
    expect(mdHtml).toContain("data-viewer-mode-toggle");
    expect(mdHtml).toContain("Preview");
    expect(mdHtml).toContain("Source");
    expect(mdHtml).toContain("data-markdown-preview");

    // Markdown file WITH highlightLines defaults immediately to Source mode so target lines are highlighted!
    const mdCitedHtml = ssrMod.renderPreviewSsr({
      name: "README.md",
      mime: "text/markdown",
      kind: "markdown",
      text: "# Line 1\nLine 2\nLine 3",
      highlightLines: { start: 2, end: 3 },
      size: 22,
    });
    expect(mdCitedHtml).toContain("data-viewer-mode-toggle");
    expect(mdCitedHtml).toContain('data-line-number="2"');
    expect(mdCitedHtml).toContain('data-line-highlighted="true"');
    expect(mdCitedHtml).not.toContain("data-markdown-preview");

    const codeLines = Array.from({ length: 15 }, (_, i) => `const line${i + 1} = ${i + 1};`).join(
      "\n",
    );
    const codeHtml = ssrMod.renderCodeBlockSsr({
      text: codeLines,
      language: "typescript",
      showLineNumbers: true,
      highlightLines: { start: 10, end: 12 },
    });
    expect(codeHtml).toContain('data-line-number="10"');
    expect(codeHtml).toContain('data-line-highlighted="true"');
    expect(codeHtml).toContain('data-line-number="12"');

    const videoHtml = ssrMod.renderPreviewSsr({
      name: "demo.mp4",
      mime: "video/mp4",
      kind: "video",
      dataUrl: "blob:demo-video",
      size: 2048,
    });
    expect(videoHtml).toContain("data-video-viewer");
    expect(videoHtml).toContain("<video");

    const audioHtml = ssrMod.renderPreviewSsr({
      name: "voice.mp3",
      mime: "audio/mpeg",
      kind: "audio",
      dataUrl: "blob:demo-audio",
      size: 1024,
    });
    expect(audioHtml).toContain("data-audio-viewer");
    expect(audioHtml).toContain("<audio");

    const pdfHtml = ssrMod.renderPreviewSsr({
      name: "spec.pdf",
      mime: "application/pdf",
      kind: "pdf",
      bytes: new Uint8Array([0x25, 0x50, 0x44, 0x46]),
      size: 4096,
    });
    expect(pdfHtml).toContain("data-pdf-viewer");
    expect(pdfHtml).toContain("Fit width");

    const imageHtml = ssrMod.renderPreviewSsr({
      name: "screen.png",
      mime: "image/png",
      kind: "image",
      dataUrl: "blob:screen",
      width: 1280,
      height: 720,
      size: 50_000,
    });
    expect(imageHtml).toContain("Fullscreen");
    expect(imageHtml).toContain("1280×720");

    const binaryHtml = ssrMod.renderPreviewSsr({
      name: "app.wasm",
      mime: "application/wasm",
      kind: "binary",
      bytes: new Uint8Array([0x00, 0x61, 0x73, 0x6d]),
      size: 4,
    });
    expect(binaryHtml).toContain("data-binary-viewer");
    expect(binaryHtml).toContain("Download file");

    const loadingHtml = ssrMod.renderPreviewSsr({
      name: "movie.mp4",
      mime: "video/mp4",
      kind: "video",
      loading: true,
      loadProgress: { loadedBytes: 5 * 1024 * 1024, totalBytes: 10 * 1024 * 1024 },
    });
    expect(loadingHtml).toContain("data-file-viewer-loading");
    expect(loadingHtml).toContain("Cancel");

    const errorHtml = ssrMod.renderPreviewSsr({
      name: ".env",
      mime: "text/plain",
      kind: "text",
      loadError: "Protected file cannot be read",
    });
    expect(errorHtml).toContain("data-file-viewer-error");
    expect(errorHtml).toContain("Protected file cannot be read");

    const truncatedHtml = ssrMod.renderPreviewSsr({
      name: "huge.log",
      mime: "text/plain",
      kind: "text",
      text: "line 1\nline 2",
      size: 4 * 1024 * 1024,
      totalBytes: 14 * 1024 * 1024,
      serverTruncated: true,
      highlightLines: { start: 1, end: 2 },
    });
    expect(truncatedHtml).toContain("data-server-truncated-banner");
    expect(truncatedHtml).toContain("data-highlight-lines-pill");
    expect(truncatedHtml).toContain("L1–L2");
  });

  test("ProjectFilesModal renders folders, files, disabled root parent button, hidden toggle, and protected lock rows", () => {
    const entries: ProjectFileEntry[] = [
      { name: "src", path: "/work/repo/src", relPath: "src", isDir: true, kind: "dir" },
      {
        name: "README.md",
        path: "/work/repo/README.md",
        relPath: "README.md",
        isDir: false,
        size: 1400,
        kind: "markdown",
      },
      {
        name: ".env",
        path: "/work/repo/.env",
        relPath: ".env",
        isDir: false,
        size: 120,
        kind: "code",
        protected: true,
      },
    ];

    const rootHtml = ssrMod.renderProjectFilesSsr({
      open: true,
      rootName: "my-project",
      relPath: "",
      parent: "",
      entries,
      truncated: true,
    });

    expect(rootHtml).toContain("data-project-files-modal");
    expect(rootHtml).toContain("my-project");
    expect(rootHtml).toContain("src");
    expect(rootHtml).toContain("README.md");
    expect(rootHtml).toContain(".env");
    expect(rootHtml).toContain('data-entry-protected="true"');
    expect(rootHtml).toContain("Protected file — cannot be previewed");
    expect(rootHtml).toContain("data-project-hidden-toggle");
    expect(rootHtml).toContain("data-project-files-truncated");
    expect(rootHtml).toContain("Read-only");
    expect(rootHtml).toMatch(
      /disabled[^>]*aria-label="Parent folder"|aria-label="Parent folder"[^>]*disabled/,
    );

    // Virtual session root ($BRAIN_DIR) breadcrumbs MUST NOT duplicate "$BRAIN_DIR / $BRAIN_DIR".
    const brainSubHtml = ssrMod.renderProjectFilesSsr({
      open: true,
      root: "/data/sessions/s1/brain",
      rootName: "$BRAIN_DIR",
      path: "/data/sessions/s1/brain/notes",
      relPath: "$BRAIN_DIR/notes",
      parent: "/data/sessions/s1/brain",
      entries: [],
    });
    expect(brainSubHtml.match(/>\$BRAIN_DIR</g)?.length).toBe(1);
    expect(brainSubHtml).toContain(">notes<");
    expect(brainSubHtml).toContain('data-rc-tip="$BRAIN_DIR/notes"');

    const brainRootHtml = ssrMod.renderProjectFilesSsr({
      open: true,
      root: "/data/sessions/s1/brain",
      rootName: "$BRAIN_DIR",
      path: "/data/sessions/s1/brain",
      relPath: "$BRAIN_DIR",
      parent: "",
      entries: [],
    });
    expect(brainRootHtml.match(/>\$BRAIN_DIR</g)?.length).toBe(1);
  });
});

describe("TarnavMarkdown clickable local file links DOM behavior", () => {
  test("tags local file links without target=_blank, triggers onOpenLocalFile on click, and preserves external/swarm/image behavior", () => {
    const g = globalThis as Record<string, any>;
    const prevDoc = g.document;
    const prevNode = g.Node;
    const prevElement = g.Element;
    const prevAnchor = g.HTMLAnchorElement;
    const prevRaf = g.requestAnimationFrame;
    const prevCaf = g.cancelAnimationFrame;
    const { doc, MiniElement } = makeMinimalDomDocument();

    g.document = doc;
    g.Node = { TEXT_NODE: 3 };
    g.Element = MiniElement;
    g.HTMLAnchorElement = MiniElement;
    g.requestAnimationFrame = () => 1;
    g.cancelAnimationFrame = () => {};

    const opened: LocalFileLinkRef[] = [];
    try {
      const host = doc.createElement("div") as any;
      createRoot((dispose) => {
        const ctrl = ssrMod.mountTarnavMarkdownHost(
          host,
          () => ({
            children: [
              "Check [PreviewModal.tsx](web/src/indirect-code/modals/PreviewModal.tsx#L10-L25),",
              "[brain]($BRAIN_DIR),",
              "[external](https://example.com),",
              "[board](swarm:board/5), and ![chart](out/chart.png).",
            ].join(" "),
            streaming: false,
            active: true,
            onOpenLocalFile: (ref) => opened.push(ref),
          }),
          () => true,
        );
        ctrl.update(true);

        const anchors = host.querySelectorAll("a[href]");
        const localAnchor = anchors.find((a: any) => a.hasAttribute("data-local-file-path"));
        expect(localAnchor).toBeDefined();
        expect(localAnchor.getAttribute("data-local-file-path")).toBe(
          "web/src/indirect-code/modals/PreviewModal.tsx",
        );
        expect(localAnchor.getAttribute("data-local-file-lines")).toBe("L10-L25");
        expect(localAnchor.getAttribute("target")).toBeNull();
        expect(localAnchor.className).toContain("rc-md-file-link");

        const clickRes = host.dispatchClick(localAnchor);
        expect(clickRes.prevented).toBe(true);
        expect(clickRes.stopped).toBe(true);
        expect(opened).toEqual([
          {
            path: "web/src/indirect-code/modals/PreviewModal.tsx",
            lineStart: 10,
            lineEnd: 25,
          },
        ]);

        const brainAnchor = anchors.find((a: any) => a.getAttribute("data-local-file-path") === "$BRAIN_DIR");
        expect(brainAnchor).toBeDefined();
        const brainIcon = brainAnchor.querySelector(":scope > [data-local-file-icon]");
        expect(brainIcon).not.toBeNull();
        expect(brainIcon.className).toContain("text-fg-muted");

        const extAnchor = anchors.find((a: any) => a.getAttribute("href") === "https://example.com");
        expect(extAnchor).toBeDefined();
        expect(extAnchor.getAttribute("target")).toBe("_blank");
        expect(extAnchor.hasAttribute("data-local-file-path")).toBe(false);

        const swarmAnchor = anchors.find((a: any) => a.getAttribute("data-swarm-link") === "swarm:board/5");
        expect(swarmAnchor).toBeDefined();
        expect(swarmAnchor.hasAttribute("data-local-file-path")).toBe(false);

        const imgs = host.querySelectorAll("img");
        expect(imgs.some((img: any) => img.getAttribute("data-local-image-path") === "out/chart.png")).toBe(true);

        dispose();
      });

      // Verify compact & basic modes disable LaTeX/KaTeX so $SWARM_SCRATCH / $BRAIN_DIR never mangle into math/red errors
      const compactHost = doc.createElement("div") as any;
      createRoot((dispose) => {
        const ctrl = ssrMod.mountTarnavMarkdownHost(
          compactHost,
          () => ({
            mode: "compact",
            children:
              'OWN ONLY: **"$SWARM_SCRATCH/game-blueprint.md"** (write "$SWARM_SCRATCH/tech-recon.md") and $$x^2$$ plus \\(a+b\\).',
            streaming: false,
            active: true,
          }),
          () => true,
        );
        ctrl.update(true);
        expect(compactHost.querySelectorAll("equation-inline")).toHaveLength(0);
        expect(compactHost.querySelectorAll("equation-block")).toHaveLength(0);
        expect(compactHost.textContent).toContain('"$SWARM_SCRATCH/game-blueprint.md"');
        expect(compactHost.textContent).toContain('"$SWARM_SCRATCH/tech-recon.md"');
        expect(compactHost.textContent).toContain("$$x^2$$");
        expect(doc.head.children).toHaveLength(0);
        dispose();
      });

      const fullHost = doc.createElement("div") as any;
      createRoot((dispose) => {
        const ctrl = ssrMod.mountTarnavMarkdownHost(
          fullHost,
          () => ({
            mode: "full",
            children: "Formula: $x^2 + 1$.",
            streaming: false,
            active: true,
          }),
          () => true,
        );
        ctrl.update(true);
        expect(fullHost.querySelectorAll("equation-inline").length).toBe(1);
        dispose();
      });
    } finally {
      if (prevDoc === undefined) delete g.document;
      else g.document = prevDoc;
      if (prevNode === undefined) delete g.Node;
      else g.Node = prevNode;
      if (prevElement === undefined) delete g.Element;
      else g.Element = prevElement;
      if (prevAnchor === undefined) delete g.HTMLAnchorElement;
      else g.HTMLAnchorElement = prevAnchor;
      if (prevRaf === undefined) delete g.requestAnimationFrame;
      else g.requestAnimationFrame = prevRaf;
      if (prevCaf === undefined) delete g.cancelAnimationFrame;
      else g.cancelAnimationFrame = prevCaf;
    }
  });
});

describe("Header trigger & back-navigation layering", () => {
  test("WorkspaceHeader exposes clickable project explorer trigger with mobile icon support", () => {
    const pageSrc = readRepo("web/src/indirect-code/IndirectCodePage.tsx");
    expect(pageSrc).toContain("data-project-files-trigger");
    expect(pageSrc).toContain("Browse project files");
    expect(pageSrc).toContain('class="hidden min-[480px]:inline truncate"');
    expect(pageSrc).toContain("<ProjectFilesModal />");
  });

  test("projectNavLayers orders ProjectFilesModal < PreviewModal < ImageLightbox", () => {
    const popped: string[] = [];
    const noop = () => {};
    const state: NavProjectionState = {
      hostsCount: 1,
      hasPairingData: false,
      overlaySidebar: false,
      updating: false,
      sidebarOpen: true,
      historyView: false,
      selectionMode: false,
      renamingId: null,
      editingMsgIdx: null,
      editingQueueId: null,
      fullscreenWidget: false,
      showConfigModal: false,
      showNewProjectModal: false,
      folderNavDepth: 0,
      showPairModal: false,
      showProjectFilesModal: true,
      projectFilesNavDepth: 1,
      hasPreviewFile: true,
      imageLightboxOpen: true,
      hasChoiceModal: false,
      hasConfirmModal: false,
      modeMenuOpen: false,
      accessMenuOpen: false,
      hostMenuOpen: false,
      newProjectMenuOpen: false,
      addContextOpen: false,
      isMobile: false,
      addContextSubView: "main",
      effortMenuOpen: false,
      modelMenuOpen: false,
      modelFromEffort: false,
      projectMenuOpen: false,
      usageOpen: false,
      hasSessionMenu: false,
      hasProjectMenu: false,
      mentionsOpen: false,
      editMentionsOpen: false,
      slashOpen: false,
    };
    const actions: NavLayerActions = {
      clearPairingData: noop,
      openSidebar: noop,
      closeSidebar: noop,
      closeHistoryView: noop,
      openHistoryView: noop,
      exitSelectionMode: noop,
      cancelRename: noop,
      cancelEditMsg: noop,
      cancelEditQueue: noop,
      closeFullscreenWidget: noop,
      closeSettingsModal: () => true,
      openSettingsModal: () => true,
      closeNewProjectModal: noop,
      stepBackNewProjectFolder: noop,
      closePairModal: noop,
      closeProjectFilesModal: () => popped.push("modal:project-files"),
      stepBackProjectFilesFolder: () => popped.push("modal:project-files:dir"),
      closePreviewModal: () => popped.push("modal:preview"),
      closeImageLightbox: () => popped.push("image-lightbox"),
      cancelChoiceModal: noop,
      cancelConfirmModal: noop,
      closeModeMenu: noop,
      closeAccessMenu: noop,
      closeHostMenu: noop,
      closeNewProjectMenu: noop,
      closeAddContextMenu: noop,
      setAddContextSubView: noop,
      closeEffortMenu: noop,
      closeModelMenu: noop,
      closeModelAndEffortMenus: noop,
      stepBackModelToEffort: noop,
      closeProjectPickerMenu: noop,
      closeUsageMenu: noop,
      closeSessionContextMenu: noop,
      closeProjectActionsMenu: noop,
      dismissMentions: noop,
      dismissEditMentions: noop,
      dismissSlash: noop,
    };
    const layers = projectNavLayers(state, actions);
    expect(layers.map((l) => l.key)).toEqual([
      "modal:project-files",
      "modal:project-files:dir:0",
      "modal:preview",
      "image-lightbox",
    ]);
    for (let i = layers.length - 1; i >= 0; i--) {
      layers[i]!.pop();
    }
    expect(popped).toEqual([
      "image-lightbox",
      "modal:preview",
      "modal:project-files:dir",
      "modal:project-files",
    ]);
  });

  test("createReview wires openLocalFile and closePreviewFile with cancel_file_read", () => {
    const sent: DaemonCommand[] = [];
    createRoot((dispose) => {
      const review = createReview({
        send: (c) => sent.push(c),
        isOpen: () => true,
        getSessionId: () => "s1",
        getHostId: () => "h1",
        getProjectId: () => "p1",
        isSessionRunning: () => false,
        toast: () => {},
        showConfirm: async () => true,
        isHostOnline: () => true,
      });

      review.openLocalFile({
        path: "src/index.ts",
        highlightLines: { start: 4, end: 8 },
      });
      const req = sent.find((c) => c.type === "get_session_file");
      expect(req).toBeDefined();
      expect(review.previewFile()?.loading).toBe(true);
      expect(review.isSessionFileRequest(req!.requestId)).toBe(true);

      review.closePreviewFile();
      expect(review.previewFile()).toBeNull();
      expect(
        sent.some((c) => c.type === "cancel_file_read" && c.requestId === req!.requestId),
      ).toBe(true);
      dispose();
    });
  });

  test("createReview HEAD isDir probe on pdf_cache prefers X-File-Path and never overwrites path with pdf_cache/ relPath", async () => {
    const g = globalThis as Record<string, any>;
    const prevFetch = g.fetch;
    const prevWindow = g.window;
    const openedDirs: Array<{ path: string; relPath?: string }> = [];

    // Helper that serves ticket + configurable HEAD isDir headers
    let headHeaders: Record<string, string> = {};
    g.window = { location: { origin: "http://localhost" } };
    g.fetch = async (url: string, init?: RequestInit) => {
      if (String(url).includes("/file-stream-ticket")) {
        return new Response(
          JSON.stringify({
            success: true,
            url: "/api/indirect-code/file-stream?t=tok",
            downloadUrl: "/api/indirect-code/file-stream?t=tok&download=1",
            expiresAt: Date.now() + 60_000,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if ((init?.method || "GET").toUpperCase() === "HEAD") {
        return new Response(null, { status: 400, headers: headHeaders });
      }
      return new Response(null, { status: 404 });
    };

    try {
      await new Promise<void>((resolve, reject) => {
        createRoot((dispose) => {
          const review = createReview({
            send: () => {},
            isOpen: () => true,
            getSessionId: () => "s1",
            getHostId: () => "h1",
            getProjectId: () => "p1",
            isSessionRunning: () => false,
            toast: () => {},
            showConfirm: async () => true,
            isHostOnline: () => true,
            onOpenDirectory: (req) => {
              openedDirs.push({ path: req.path, relPath: req.relPath });
            },
          });

          (async () => {
            // Case 1: Gateway emits X-File-Path + X-File-Rel-Path: pdf_cache/doc123
            headHeaders = {
              "X-Stream-Is-Dir": "1",
              "X-Stream-Error": "path is a directory",
              "X-File-Path": encodeURIComponent("/data/pdf_cache/doc123"),
              "X-File-Rel-Path": encodeURIComponent("pdf_cache/doc123"),
            };
            review.openLocalFile({ path: "/data/pdf_cache/doc123", name: "doc123.pdf" });
            await Bun.sleep(20);
            expect(openedDirs[0]).toEqual({
              path: "/data/pdf_cache/doc123",
              relPath: "pdf_cache/doc123",
            });

            // Case 2: Older gateway without X-File-Path but with X-File-Rel-Path: pdf_cache/doc123
            // MUST retain original req.path instead of overwriting with non-project-relative pdf_cache/doc123
            headHeaders = {
              "X-Stream-Is-Dir": "1",
              "X-Stream-Error": "path is a directory",
              "X-File-Rel-Path": encodeURIComponent("pdf_cache/doc123"),
            };
            review.openLocalFile({ path: "/data/pdf_cache/doc123", name: "doc123.pdf" });
            await Bun.sleep(20);
            expect(openedDirs[1]).toEqual({
              path: "/data/pdf_cache/doc123",
              relPath: "pdf_cache/doc123",
            });
          })()
            .then(() => {
              dispose();
              resolve();
            })
            .catch((err) => {
              dispose();
              reject(err);
            });
        });
      });
    } finally {
      g.fetch = prevFetch;
      if (prevWindow === undefined) delete g.window;
      else g.window = prevWindow;
    }
  });
});
