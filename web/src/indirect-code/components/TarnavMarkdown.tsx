/** TarnavMarkdown from tmp/md-bench/src/tarnav/TarnavMarkdown.tsx, used by
 * parity.html. Preserve its DOM/CSS, live block highlighting, icons, KaTeX,
 * gutters, copy controls, ragged-table and loose-code-span repairs.
 * Production additions: visibility/disclosure suspension, bounded feeding,
 * final flush, safe URLs and compact controls. */
import { createEffect, on, onCleanup, onMount, untrack, useContext } from "solid-js";
import { Attr, Token, parser, parser_end, parser_write, type Any_Renderer, type Parser } from "streaming-markdown";
import katex from "katex";
import { registry } from "virtual:icons";
import { HostCtx, ModalCtx, SessionCtx } from "../ctx";
import type { DaemonCommand } from "../daemon-protocol";
import { commandIcon, fileIcon, hasFileIcon } from "../files";
import type { LightboxItem } from "../hooks/useImageLightbox";
import { sharedBlobUrlCache } from "../utils/blobUrlCache";
import {
  escapeHtml,
  highlightCodeSync,
  isCodeHighlightReady,
  isPlainCodeLanguage,
  languageForPath,
  preloadCodeHighlight,
} from "../utils/lang";
import { hasNonWhitespace } from "../live";
import {
  parseLocalMarkdownFileHref,
  parseLocalMarkdownImagePath,
  parseSwarmHref,
  safeMarkdownUrl,
  type LocalFileLinkRef,
} from "../utils/swarmTools";
import { createSwarmAntSvgElement } from "./swarm/SwarmAntAvatar";
import { useDisclosureActive } from "./Disclosure";
import { DEFAULT_ICON_STROKE_WIDTH, scopeBodyIds, strokeBody } from "../../ds/components/icon";

let mdIconUid = 0;

// Only trusted, build-time icon data is interpolated into SVG markup.
function iconSvg(name: string, size = 12): string {
  const d = registry[name] ?? registry[`iconoven:${name}`];
  if (!d) return "";
  const stroked = name.startsWith("iconoven:") || !name.includes(":") || d.body.includes("stroke=");
  const base = stroked ? strokeBody(name, d.body) : d.body;
  const body = scopeBodyIds(base, `md${++mdIconUid}`);
  const strokeAttrs = stroked
    ? ` fill="none" stroke="currentColor" stroke-width="${DEFAULT_ICON_STROKE_WIDTH}" stroke-linecap="round" stroke-linejoin="round"`
    : "";
  return `<svg xmlns="http://www.w3.org/2000/svg" width="${size}" height="${size}" viewBox="0 0 ${d.width} ${d.height}"${strokeAttrs} class="inline-block shrink-0" style="width:${size}px;height:${size}px" aria-hidden="true">${body}</svg>`;
}

function safeUrl(value: string, image: boolean): string | null {
  return safeMarkdownUrl(value, image);
}

// Rendered gutter/highlight markup must never become parser input or copy text.
const codeSource = new WeakMap<Element, string>();
const closedNodes = new WeakSet<Element>();
const validCodeSpans = new WeakSet<Element>();
const validMathNodes = new WeakSet<Element>();
const mathDelim = new WeakMap<Element, string>();
const tableAlignments = new WeakMap<Element, string[]>();
const highlightedAt = new WeakMap<Element, number>();
const highlightedSource = new WeakMap<Element, string>();
const GUTTER_LINE_RE = /^\d+:/m;
const sourceCode = (code: Element) => codeSource.get(code) ?? code.textContent ?? "";
const copyCode = (code: Element) => {
  const raw = sourceCode(code);
  return GUTTER_LINE_RE.test(raw) ? raw.replace(/^\d+:/gm, "") : raw;
};

/** Adaptive live highlight throttle while a recognized-language fence is still streaming. */
function codeHighlightThrottleMs(len: number): number {
  if (len < 512) return 100;
  if (len <= 4096) return 220;
  if (len <= 16384) return 450;
  return 800;
}

/* ------------------------------------------------------------------ */
/* Small classnames helper.      */
/* ------------------------------------------------------------------ */

function cn(...parts: Array<string | false | null | undefined>): string {
  return parts.filter(Boolean).join(" ");
}

/* ------------------------------------------------------------------ */
/* Markdown theme class/attribute map.                                   */
/* ------------------------------------------------------------------ */

/**
 * Keep the parity renderer's class strings visible to Tailwind.
 * The legacy data-streamdown attributes remain CSS hooks only.
 */
const CLS: Record<string, string> = {
  "ordered-list": "ml-4 list-outside list-decimal whitespace-normal",
  "unordered-list": "ml-4 list-outside list-disc whitespace-normal",
  "list-item": "py-1",
  "horizontal-rule": "my-6 border-border",
  strong: "font-medium",
  link: "wrap-anywhere font-medium text-accent underline underline-offset-2",
  "heading-1": "mt-6 mb-2 font-medium text-3xl",
  "heading-2": "mt-6 mb-2 font-medium text-2xl",
  "heading-3": "mt-6 mb-2 font-medium text-xl",
  "heading-4": "mt-6 mb-2 font-medium text-lg",
  "heading-5": "mt-6 mb-2 font-medium text-base",
  "heading-6": "mt-6 mb-2 font-medium text-sm",
  table: "w-full border-collapse border border-border",
  "table-header": "bg-surface-subtle",
  "table-body": "divide-y divide-border-subtle bg-surface",
  "table-row": "border-border-subtle border-b",
  "table-header-cell": "whitespace-nowrap px-4 py-2 text-left font-medium text-sm text-fg",
  "table-cell": "px-4 py-2 text-sm text-fg-secondary",
  blockquote: "my-4 border-l-2 border-border pl-4 text-fg-secondary italic",
  superscript: "text-sm",
  subscript: "text-sm",
  "inline-code": "rounded-xs bg-surface-muted px-1.5 py-0.5 font-mono text-sm text-fg",
  image: "max-h-80 max-w-full rounded-lg border border-border object-contain",
};

/** Token -> { tag, sd (data-streamdown value), cls (extra classes) }. */
function tagFor(token: number): { tag: string; sd?: string; cls?: string } | null {
  switch (token) {
    case Token.Blockquote: return { tag: "blockquote", sd: "blockquote", cls: CLS.blockquote };
    case Token.Paragraph: return { tag: "p" };
    case Token.Line_Break: return { tag: "br" };
    case Token.Rule: return { tag: "hr", sd: "horizontal-rule", cls: CLS["horizontal-rule"] };
    case Token.Heading_1: return { tag: "h1", sd: "heading-1", cls: CLS["heading-1"] };
    case Token.Heading_2: return { tag: "h2", sd: "heading-2", cls: CLS["heading-2"] };
    case Token.Heading_3: return { tag: "h3", sd: "heading-3", cls: CLS["heading-3"] };
    case Token.Heading_4: return { tag: "h4", sd: "heading-4", cls: CLS["heading-4"] };
    case Token.Heading_5: return { tag: "h5", sd: "heading-5", cls: CLS["heading-5"] };
    case Token.Heading_6: return { tag: "h6", sd: "heading-6", cls: CLS["heading-6"] };
    case Token.Italic_Ast:
    case Token.Italic_Und: return { tag: "em" };
    case Token.Strong_Ast:
    case Token.Strong_Und: return { tag: "span", sd: "strong", cls: CLS.strong };
    case Token.Strike: return { tag: "s" };
    case Token.Code_Inline: return { tag: "code", sd: "inline-code", cls: CLS["inline-code"] };
    case Token.Raw_URL:
    case Token.Link: return { tag: "a", sd: "link", cls: CLS.link };
    case Token.Image: return { tag: "img", sd: "image", cls: CLS.image };
    case Token.List_Unordered: return { tag: "ul", sd: "unordered-list", cls: CLS["unordered-list"] };
    case Token.List_Ordered: return { tag: "ol", sd: "ordered-list", cls: CLS["ordered-list"] };
    case Token.List_Item: return { tag: "li", sd: "list-item", cls: CLS["list-item"] };
    case Token.Checkbox: return { tag: "input" };
    case Token.Table: return { tag: "table", sd: "table", cls: CLS.table };
    case Token.Table_Row: return { tag: "tr", sd: "table-row", cls: CLS["table-row"] };
    case Token.Table_Cell: return { tag: "__cell" };
    case Token.Equation_Block: return { tag: "equation-block" };
    case Token.Equation_Inline: return { tag: "equation-inline" };
    case Token.Document: return null;
    default: return null;
  }
}

/* ------------------------------------------------------------------ */
/* DOM renderer over thetarnav tokens.               */
/* ------------------------------------------------------------------ */

interface TarnavRendererOptions {
  highlight?: boolean;
  fileIcons?: boolean;
  math?: boolean;
  mermaid?: boolean;
  noNestedScroll?: boolean;
  getSessionId?: () => string;
  getSend?: () => ((cmd: DaemonCommand) => void) | undefined;
  openLightbox?: (items: LightboxItem[], startIndex?: number) => void;
  onOpenLocalFile?: (ref: LocalFileLinkRef) => void;
}

interface NodeStack {
  parser?: Parser;
  nodes: Element[];
  index: number;
  dirty: Set<Element>;
  hreflessAnchors: Set<Element>;
  dollarContainers: WeakSet<Element>;
  cleanup: (() => void)[];
  endingParser?: boolean;
}

/** IconOven inline SVG helpers for markdown code/table/image controls. */
const copySvg = () => iconSvg("iconoven:copy", 14);
const checkSvg = () => iconSvg("iconoven:check", 14);
const downloadSvg = () => iconSvg("iconoven:download", 14);
const expandSvg = () => iconSvg("iconoven:maximize", 13);
const imageOffSvg = () => iconSvg("iconoven:image-x", 12);

function tableToCSV(table: HTMLTableElement): string {
  const rows = Array.from(table.querySelectorAll("tr"));
  return rows.map((tr) => {
    const cells = Array.from(tr.querySelectorAll("th, td"));
    return cells.map((c) => {
      const text = (c.textContent ?? "").trim().replace(/"/g, '""');
      return `"${text}"`;
    }).join(",");
  }).join("\n");
}

function tableToMarkdown(table: HTMLTableElement): string {
  const rows = Array.from(table.querySelectorAll("tr"));
  if (rows.length === 0) return "";
  const tableData = rows.map((tr) => Array.from(tr.querySelectorAll("th, td")).map((c) => (c.textContent ?? "").trim()));
  const colCount = Math.max(...tableData.map((r) => r.length), 0);
  if (colCount === 0) return "";
  const mdRows: string[] = [];
  tableData.forEach((row, i) => {
    const padded = [...row];
    while (padded.length < colCount) padded.push("");
    const line = `| ${padded.join(" | ")} |`;
    mdRows.push(line);
    if (i === 0) {
      const sep = `| ${padded.map(() => "---").join(" | ")} |`;
      mdRows.push(sep);
    }
  });
  return mdRows.join("\n");
}

function makeDownloadButton(getTable: () => HTMLTableElement, label: string, cleanup: (() => void)[]): HTMLButtonElement {
  const btn = document.createElement("button");
  btn.className = "rc-markdown-control";
  btn.setAttribute("data-rc-tip", label);
  btn.setAttribute("aria-label", label);
  btn.setAttribute("type", "button");
  const icon = btn.appendChild(document.createElement("span"));
  icon.setAttribute("aria-hidden", "true");
  icon.innerHTML = downloadSvg();
  let disposed = false;
  cleanup.push(() => { disposed = true; });
  btn.addEventListener("click", (e) => {
    e.stopPropagation();
    if (disposed) return;
    try {
      const csv = tableToCSV(getTable());
      const blob = new Blob([csv], { type: "text/csv;charset=utf-8;" });
      const url = URL.createObjectURL(blob);
      const a = document.createElement("a");
      a.href = url;
      a.download = "table.csv";
      document.body.appendChild(a);
      a.click();
      document.body.removeChild(a);
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    } catch { /* download fallback */ }
  });
  return btn;
}

function makeCopyButton(copyText: () => string, label: string, cleanup: (() => void)[]): HTMLButtonElement {
  const btn = document.createElement("button");
  btn.className = "rc-markdown-control";
  btn.setAttribute("data-rc-tip", label);
  btn.setAttribute("aria-label", label);
  btn.setAttribute("type", "button");
  const icon = btn.appendChild(document.createElement("span"));
  icon.setAttribute("aria-hidden", "true");
  icon.innerHTML = copySvg();
  const status = btn.appendChild(document.createElement("span"));
  status.className = "sr-only";
  status.setAttribute("role", "status");
  let timer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  let attempt = 0;
  cleanup.push(() => { disposed = true; clearTimeout(timer); });
  btn.addEventListener("click", async (event) => {
    event.stopPropagation();
    const current = ++attempt;
    let success = false;
    try { await navigator.clipboard.writeText(copyText()); success = true; } catch { /* Show feedback below. */ }
    if (disposed || current !== attempt) return;
    clearTimeout(timer);
    btn.dataset.copyState = success ? "copied" : "error";
    icon.innerHTML = success ? checkSvg() : copySvg();
    status.textContent = success ? "Copied to clipboard" : "Copy failed. Try again.";
    btn.setAttribute("data-rc-tip", success ? "Copied" : "Copy failed. Try again.");
    timer = setTimeout(() => {
      delete btn.dataset.copyState; icon.innerHTML = copySvg();
      status.textContent = ""; btn.setAttribute("data-rc-tip", label);
    }, 1800);
  });
  return btn;
}

function decorateLocalFileMarkdownLink(el: Element, filePath: string) {
  const tokens = (el.getAttribute("class") || "").split(/\s+/).filter(Boolean);
  const next = tokens.filter(
    (t) => t !== "underline" && t !== "underline-offset-2" && t !== "text-accent" && t !== "rc-swarm-md-link",
  );
  if (!next.includes("rc-md-file-link")) next.push("rc-md-file-link");
  el.setAttribute("class", next.join(" "));
  const isDir =
    filePath.endsWith("/") ||
    filePath.endsWith("\\") ||
    /^\$(?:BRAIN_DIR|SWARM_SCRATCH|\{(?:BRAIN_DIR|SWARM_SCRATCH)\})$/.test(filePath);
  const spec = isDir ? { icon: "iconoven:folder", class: "text-fg-muted" } : fileIcon(filePath);
  const svg = iconSvg(spec.icon, 12) || iconSvg("iconoven:file-text", 12);
  let iconWrap = el.querySelector(":scope > [data-local-file-icon]") as HTMLElement | null;
  if (!iconWrap && svg) {
    iconWrap = document.createElement("span");
    iconWrap.className = `rc-md-file-link-icon ${spec.class}`;
    iconWrap.setAttribute("data-local-file-icon", "");
    iconWrap.setAttribute("aria-hidden", "true");
    el.prepend(iconWrap);
  }
  if (iconWrap && svg) {
    iconWrap.className = `rc-md-file-link-icon ${spec.class}`;
    iconWrap.innerHTML = svg;
  }
}

function decorateSwarmMarkdownLink(el: Element) {
  const tokens = (el.getAttribute("class") || "").split(/\s+/).filter(Boolean);
  const next = tokens.filter(
    (t) => t !== "underline" && t !== "underline-offset-2" && t !== "text-accent",
  );
  if (!next.includes("rc-swarm-md-link")) next.push("rc-swarm-md-link");
  el.setAttribute("class", next.join(" "));
  if (!el.querySelector("[data-swarm-link-icon]")) {
    const iconWrap = document.createElement("span");
    iconWrap.className = "rc-swarm-md-link-icon";
    iconWrap.setAttribute("data-swarm-link-icon", "");
    iconWrap.setAttribute("aria-hidden", "true");
    iconWrap.appendChild(
      createSwarmAntSvgElement({
        name: "coordinator",
        isCoordinator: true,
        state: "idle",
        size: 16,
        hoverMarch: true,
      }),
    );
    el.prepend(iconWrap);
  }
}

function makeRenderer(root: HTMLElement, opts: TarnavRendererOptions) {
  const data: NodeStack = {
    nodes: [root],
    index: 0,
    dirty: new Set(),
    hreflessAnchors: new Set(),
    dollarContainers: new WeakSet(),
    cleanup: [],
  };

  function current(): Element {
    return data.nodes[data.index];
  }

  function push(el: Element) {
    // NOTE: capture parent BEFORE bumping the index — `current()` reads
    // data.nodes[data.index], so incrementing first would resolve the
    // (still empty) new slot and throw (same pattern as smd's renderer).
    const parent = current();
    data.nodes[++data.index] = parent.appendChild(el);
  }

  return {
    data,
    add_token(_data: unknown, token: number) {
      if (token === Token.Document) return;
      // Code fences use the parity page's CodeBlock DOM:
      // div.font-mono.text-[11px] > pre.whitespace-pre-wrap > code.tok —
      // Copy and the language label stay in a compact header. The app's
      // wrapper owns the border/background so scroll clipping keeps rounded
      // corners; CodeBlock max-h-56 keeps big blocks inside the balloon.
      // The fence language arrives later via set_attr(LANG) into
      // data-language (used by the highlight pass).
      if (token === Token.Code_Fence || token === Token.Code_Block) {
        const parent = current();
        // Outer wrapper keeps the header outside the scrolling code body.
        const wrap = parent.appendChild(document.createElement("div"));
        wrap.className = "tarnav-codeblock";
        wrap.style.position = "relative";
        const header = wrap.appendChild(document.createElement("div"));
        header.className = "tarnav-code-header";
        const language = header.appendChild(document.createElement("span"));
        language.className = "tarnav-code-language";
        language.textContent = "code";
        const container = wrap.appendChild(document.createElement("div"));
        container.className = opts.noNestedScroll
          ? "font-mono text-2xs text-fg-secondary overflow-visible select-text"
          : "font-mono text-2xs text-fg-secondary overflow-x-auto overflow-y-auto select-text [scrollbar-gutter:stable] max-h-56";
        const pre = container.appendChild(document.createElement("pre"));
        pre.setAttribute("data-streamdown", "code-block");
        pre.className = opts.noNestedScroll
          ? "px-3 py-2 whitespace-pre-wrap [overflow-wrap:anywhere] break-words max-w-full"
          : "px-3 py-2 whitespace-pre-wrap";
        const code = pre.appendChild(document.createElement("code"));
        code.className = "tok";
        codeSource.set(code, "");
        if (opts.highlight !== false) code.setAttribute("data-hl", "");
        // The copy control is anchored outside both scroll axes.
        const actions = header.appendChild(document.createElement("div"));
        actions.className = "tarnav-code-actions";
        const copy = actions.appendChild(makeCopyButton(() => copyCode(code), "Copy code", data.cleanup));
        copy.classList.add("tarnav-copy");
        data.nodes[++data.index] = code;
        return;
      }
      const spec = tagFor(token);
      if (!spec) return;
      // Table cells depend on the section (thead -> th, else td).
      if (spec.tag === "__cell") {
        const inHead = current().closest("thead") != null;
        const cell = document.createElement(inHead ? "th" : "td");
        cell.setAttribute("data-streamdown", inHead ? "table-header-cell" : "table-cell");
        if (opts.noNestedScroll) {
          cell.className = inHead
            ? "px-3 py-2 text-left font-medium text-sm text-fg [overflow-wrap:anywhere] break-words min-w-0"
            : cn(CLS["table-cell"], "[overflow-wrap:anywhere] break-words min-w-0");
          cell.style.minWidth = "0";
        } else {
          cell.className = inHead ? CLS["table-header-cell"] : CLS["table-cell"];
        }
        const table = current().closest("table");
        const align = table && tableAlignments.get(table)?.[current().children.length];
        if (align) cell.setAttribute("align", align);
        push(cell);
        return;
      }
      // Table rows need thead/tbody sections like the default renderer.
      if (token === Token.Table_Row) {
        const parent = current();
        let section: Element;
        if (parent.children.length === 0) {
          section = parent.appendChild(document.createElement("thead"));
          section.setAttribute("data-streamdown", "table-header");
          section.className = CLS["table-header"];
        } else if (parent.children.length === 1) {
          section = parent.appendChild(document.createElement("tbody"));
          section.setAttribute("data-streamdown", "table-body");
          section.className = CLS["table-body"];
        } else {
          section = parent.children[1];
        }
        const tr = document.createElement("tr");
        tr.setAttribute("data-streamdown", "table-row");
        tr.className = CLS["table-row"];
        data.nodes[++data.index] = section.appendChild(tr);
        return;
      }
      // Tables get a wrapper and controls row for copying and downloading.
      if (token === Token.Table) {
        const wrap = document.createElement("div");
        wrap.className = "rc-table-wrap";
        wrap.setAttribute("data-streamdown", "table-wrapper");
        const toolbar = wrap.appendChild(document.createElement("div"));
        // Coarse-pointer 44px hit areas stay inside the message width.
        toolbar.className = "flex items-center justify-end gap-1 overflow-x-clip pb-1 text-xs text-fg-muted";
        const scroller = wrap.appendChild(document.createElement("div"));
        scroller.className = opts.noNestedScroll ? "rc-table-scroll overflow-hidden" : "rc-table-scroll overflow-x-auto";
        const table = scroller.appendChild(document.createElement("table"));
        table.setAttribute("data-streamdown", "table");
        table.className = opts.noNestedScroll
          ? cn(CLS.table, "table-fixed [overflow-wrap:anywhere] break-words")
          : CLS.table;
        toolbar.appendChild(makeCopyButton(() => tableToMarkdown(table), "Copy table", data.cleanup));
        toolbar.appendChild(makeDownloadButton(() => table, "Download CSV", data.cleanup));
        current().appendChild(wrap);
        data.nodes[++data.index] = table;
        return;
      }
      const el = document.createElement(spec.tag);
      if (spec.sd) el.setAttribute("data-streamdown", spec.sd);
      if (spec.cls) el.className = spec.cls;
      if (spec.tag === "equation-block" || spec.tag === "equation-inline") {
        const delim = data.parser?.equation_end || (spec.tag === "equation-block" ? "$$" : "$");
        mathDelim.set(el, delim);
      }
      if (spec.tag === "equation-block" && opts.noNestedScroll) {
        el.style.overflowX = "visible";
        el.style.overflowWrap = "anywhere";
      }
      if (spec.tag === "a") {
        el.setAttribute("target", "_blank");
        el.setAttribute("rel", "noopener noreferrer");
        data.hreflessAnchors.add(el);
      }
      if (spec.tag === "img") {
        el.setAttribute("loading", "lazy");
        el.setAttribute("decoding", "async");
        const wrap = document.createElement("span");
        wrap.className = "rc-md-image-frame";
        wrap.setAttribute("data-md-image-frame", "");
        const surface = document.createElement("span");
        surface.className = "rc-md-image-surface";
        surface.appendChild(el);
        wrap.appendChild(surface);
        current().appendChild(wrap);
        data.nodes[++data.index] = el;
        return;
      }
      if (spec.tag === "input") {
        (el as HTMLInputElement).type = "checkbox";
        (el as HTMLInputElement).disabled = true;
      }
      push(el);
    },
    end_token() {
      // Pop one level, but never above the root (mirrors default renderer
      // semantics; guards against unbalanced streams mid-chunk).
      if (data.index > 0) {
        const cur = current();
        const state = data.parser;
        if (cur.matches('code[data-streamdown="inline-code"]') && state &&
            state.pending.trim().length === state.fence_start && /^ *`+$/.test(state.pending)) validCodeSpans.add(cur);
        if (
          (cur.tagName === "EQUATION-INLINE" || cur.tagName === "EQUATION-BLOCK") &&
          !data.endingParser &&
          state &&
          state.equation_end !== ""
        ) {
          validMathNodes.add(cur);
        }
        closedNodes.add(cur); data.dirty.add(cur);
        data.index -= 1;
      }
    },
    add_text(_data: unknown, text: string) {
      const el = current();
      if (el.tagName === "CODE" && el.hasAttribute("data-hl")) codeSource.set(el, sourceCode(el) + text);
      if (el.tagName === "IMG") { (el as HTMLImageElement).alt += text; return; }
      const last = el.lastChild;
      if (last?.nodeType === Node.TEXT_NODE) (last as Text).appendData(text);
      else el.appendChild(document.createTextNode(text));
      if (text.includes("$")) {
        for (let i = data.index; i >= 1; i--) {
          const ancestor = data.nodes[i];
          if (ancestor && DIGIT_MATH_CONTAINERS.has(ancestor.tagName)) {
            data.dollarContainers.add(ancestor);
          }
        }
      }
      data.dirty.add(el);
      // Tag code nodes touched by this push so the "block" strategy can
      // highlight/icons ONLY what changed (instead of the whole document).
      if (el.tagName === "CODE") el.setAttribute("data-dirty", "1");
    },
    set_attr(_data: unknown, type: number, value: string) {
      const el = current();
      // set_attr also mutates content (latex, href, lang) — tag dirty so the
      // "block" strategy picks it up (equations never see add_text).
      el.setAttribute("data-dirty", "1");
      data.dirty.add(el);
      if ((type === Attr.Href || type === Attr.Src) && safeUrl(value, type === Attr.Src) === null) {
        if (type === Attr.Href && el.tagName === "A") el.setAttribute("data-unsafe-href", "1");
        return;
      }
      if (type === Attr.Href && el.tagName === "A") {
        el.setAttribute("href", value);
        data.hreflessAnchors.delete(el);
        if (parseSwarmHref(value)) {
          if (el.hasAttribute("data-local-file-path")) {
            el.removeAttribute("data-local-file-path");
            el.removeAttribute("data-local-file-lines");
            el.removeAttribute("data-rc-tip");
            el.querySelector(":scope > [data-local-file-icon]")?.remove();
          }
          el.removeAttribute("target");
          el.removeAttribute("rel");
          el.setAttribute("data-swarm-link", value.trim());
          decorateSwarmMarkdownLink(el);
        } else {
          if (el.hasAttribute("data-swarm-link")) {
            el.removeAttribute("data-swarm-link");
            el.querySelector("[data-swarm-link-icon]")?.remove();
          }
          const localFile = parseLocalMarkdownFileHref(value);
          if (localFile) {
            el.removeAttribute("target");
            el.removeAttribute("rel");
            el.setAttribute("data-local-file-path", localFile.path);
            if (localFile.lineStart !== undefined) {
              const lineLabel =
                localFile.lineEnd !== undefined && localFile.lineEnd !== localFile.lineStart
                  ? `L${localFile.lineStart}-L${localFile.lineEnd}`
                  : `L${localFile.lineStart}`;
              el.setAttribute("data-local-file-lines", lineLabel);
              el.setAttribute("data-rc-tip", `Open ${localFile.path} (${lineLabel})`);
            } else {
              el.removeAttribute("data-local-file-lines");
              el.setAttribute("data-rc-tip", `Open ${localFile.path}`);
            }
            decorateLocalFileMarkdownLink(el, localFile.path);
          } else {
            if (el.hasAttribute("data-local-file-path")) {
              el.removeAttribute("data-local-file-path");
              el.removeAttribute("data-local-file-lines");
              el.removeAttribute("data-rc-tip");
              el.querySelector(":scope > [data-local-file-icon]")?.remove();
            }
            el.setAttribute("class", CLS.link);
            el.setAttribute("target", "_blank");
            el.setAttribute("rel", "noopener noreferrer");
          }
        }
      }
      else if (type === Attr.Src && el.tagName === "IMG") {
        const localPath = parseLocalMarkdownImagePath(value);
        if (localPath) {
          el.setAttribute("data-local-image-path", localPath);
        } else {
          el.setAttribute("src", value);
        }
      }
      else if (type === Attr.Lang) {
        // thetarnav reports the fence language as `class`; keep it as
        // data-language on the pre (highlight pass reads it). The `tok`
        // class on code must survive (hljs structural classes).
        const code = el.tagName === "CODE" ? el : null;
        if (code) {
          if (value) code.setAttribute("data-lang", value);
          const pre = code.parentElement;
          if (pre && pre.tagName === "PRE") pre.setAttribute("data-language", value.trim());
          const label = code.closest(".tarnav-codeblock")?.querySelector(".tarnav-code-language");
          if (label) label.textContent = value.trim() || "code";
        } else el.setAttribute("class", value);
      } else if (type === Attr.Checked && el.tagName === "INPUT") {
        (el as HTMLInputElement).checked = true;
        el.setAttribute("checked", "");
      } else if (type === (Attr as unknown as Record<string, number>).Start) {
        el.setAttribute("start", value);
      }
    },
  } satisfies Any_Renderer;
}

/* ------------------------------------------------------------------ */
/* Post-pass: KaTeX equations + code highlight + file/command icons.    */
/* Runs once per render frame, only on nodes changed by that frame.    */
/* ------------------------------------------------------------------ */

/**
 * KaTeX ships ~1.6 MB of base64 font data in its stylesheet, and only a
 * transcript that actually contains an equation needs it. The stylesheet is
 * therefore attached on first use instead of being part of the dashboard
 * entry, which removes it from every page load that never renders math.
 */
let katexCssRequested = false;
function ensureKatexCss(): void {
  if (katexCssRequested || typeof document === "undefined" || !document.head) return;
  katexCssRequested = true;
  const link = document.createElement("link");
  link.rel = "stylesheet";
  link.href = "/vendor/katex/katex.min.css";
  document.head.appendChild(link);
}

/**
 * Gentle fallback repair for common LLM LaTeX slips inside genuine math
 * (unescaped `%` comments and Unicode math operators/Greek letters). Only
 * invoked if verbatim KaTeX strict parsing throws.
 */
function repairLatexForKatex(tex: string): string {
  return tex
    .replace(/(^|[^\\])%/g, "$1\\%")
    .replace(/√([0-9]+|[a-zA-Z])/g, "\\sqrt{$1}")
    .replace(/[−–]/g, "-")
    .replace(/×/g, "\\times ")
    .replace(/÷/g, "\\div ")
    .replace(/≤/g, "\\le ")
    .replace(/≥/g, "\\ge ")
    .replace(/≠/g, "\\ne ")
    .replace(/≈/g, "\\approx ")
    .replace(/±/g, "\\pm ")
    .replace(/∞/g, "\\infty ")
    .replace(/→/g, "\\to ")
    .replace(/←/g, "\\leftarrow ")
    .replace(/↔/g, "\\leftrightarrow ")
    .replace(/⇒/g, "\\Rightarrow ")
    .replace(/·/g, "\\cdot ")
    .replace(/°/g, "^\\circ ")
    .replace(/π/g, "\\pi ")
    .replace(/α/g, "\\alpha ")
    .replace(/β/g, "\\beta ")
    .replace(/γ/g, "\\gamma ")
    .replace(/δ/g, "\\delta ")
    .replace(/Δ/g, "\\Delta ")
    .replace(/θ/g, "\\theta ")
    .replace(/λ/g, "\\lambda ")
    .replace(/μ/g, "\\mu ")
    .replace(/σ/g, "\\sigma ")
    .replace(/Σ/g, "\\Sigma ")
    .replace(/Ω/g, "\\Omega ");
}

/**
 * Render KaTeX strictly (never emitting red `.katex-error` markup). Retries
 * once with `repairLatexForKatex` when verbatim parsing fails.
 */
function renderKatexStrict(tex: string, target: HTMLElement, displayMode: boolean): boolean {
  const opts = { throwOnError: true, strict: "ignore" as const, displayMode };
  try {
    katex.render(tex, target, opts);
    return true;
  } catch {
    const repaired = repairLatexForKatex(tex);
    if (repaired !== tex) {
      try {
        target.replaceChildren();
        katex.render(repaired, target, opts);
        return true;
      } catch {
        // Fall through to clean literal fallback.
      }
    }
    return false;
  }
}

/**
 * Guard against accidental single-dollar prose / shell-variable spans
 * (e.g. `"$SWARM_SCRATCH" (write "$SWARM_SCRATCH/...")`, file paths, or plain
 * multi-word prose caught between two stray `$` signs).
 */
function looksLikeAccidentalDollarSpan(tex: string, host: HTMLElement): boolean {
  if (!tex || /^\s|\s$/.test(tex) || tex.includes("\n")) return true;
  // Unmatched double quotes strongly indicate prose/shell quoting.
  const quoteCount = (tex.match(/"/g) || []).length;
  if (quoteCount % 2 === 1) return true;
  // Leading ALL_CAPS_SNAKE or quoted/path shell/env variable token (e.g. $SWARM_SCRATCH, $HOME/.config).
  if (
    !/\\[a-zA-Z]+/.test(tex) &&
    (/^[A-Z]{2,}_[A-Z0-9_]{2,}(?:["'/\s,;:.)]|$)/.test(tex) ||
      /^[A-Z]{2}[A-Z0-9_]*["'/]/.test(tex))
  ) {
    return true;
  }
  // Immediate trailing word character after closing `$` (e.g. `"$VAR" ... "$VAR2"`).
  const nextText = host.nextSibling?.nodeType === 3 ? (host.nextSibling.textContent ?? "") : "";
  if (/^[\p{L}\p{N}_]/u.test(nextText) && (/[A-Z]{2,}_[A-Z0-9_]+/.test(tex) || tex.includes('"') || /\s/.test(tex))) {
    return true;
  }
  // File path segments like `foo/bar.md` or `a/b/c` outside explicit TeX commands.
  if (
    !/\\[a-zA-Z]+/.test(tex) &&
    (/[a-zA-Z0-9_-]{2,}\/[a-zA-Z0-9_.-]+\.[a-zA-Z]{2,5}\b/.test(tex) ||
      /[a-zA-Z0-9_.-]+\/[a-zA-Z0-9_.-]+\/[a-zA-Z0-9_.-]+/.test(tex) ||
      (!/[=^_<>±≤≥≠≈]/.test(tex) && /[a-zA-Z0-9_-]{3,}\/[a-zA-Z0-9_-]{3,}/.test(tex)))
  ) {
    return true;
  }
  // Multi-word plain prose with zero LaTeX commands and zero math operators.
  const hasTexCmd = /\\[a-zA-Z]+/.test(tex);
  const hasMathOp = /[=<>±≤≥≠≈×÷^_{}+*/|]/.test(tex);
  if (!hasTexCmd && !hasMathOp) {
    const words = tex.match(/\b[\p{L}]{3,}\b/gu) || [];
    if (words.length >= 2) return true;
  }
  return false;
}

function unwrapEquationToLiteral(host: HTMLElement, literal: string): void {
  const parent = host.parentElement;
  if (!parent) {
    host.textContent = literal;
    return;
  }
  parent.replaceChild(document.createTextNode(literal), host);
}

function katexOne(host: HTMLElement) {
  // Input/output separation: thetarnav streams latex as raw text nodes;
  // after the first render the output <span> lives in the same element, so
  // textContent is NOT a stable input (it includes rendered KaTeX text and
  // would re-trigger every push). Instead seed data-latex once and only
  // append NEW raw text nodes arrived since the last render.
  let seed = host.getAttribute("data-latex");
  if (seed == null) {
    seed = host.textContent ?? "";
    if (!hasNonWhitespace(seed)) return;
    host.setAttribute("data-latex", seed);
  } else {
    let extra = "";
    for (let i = 0; i < host.childNodes.length; i++) {
      const n = host.childNodes[i];
      if (n && n.nodeType === 3) extra += n.textContent ?? "";
    }
    if (extra) seed = seed + extra;
  }
  const tex = seed;
  if (!hasNonWhitespace(tex)) return;
  const isBlock = host.tagName === "EQUATION-BLOCK";
  const delim = mathDelim.get(host) ?? (isBlock ? "$$" : "$");
  const isClosed = closedNodes.has(host);
  const isValidClose = validMathNodes.has(host);
  const renderKey = `${isClosed ? "1" : "0"}:${isValidClose ? "1" : "0"}:${tex}`;
  if (host.getAttribute("data-katex-tex") === renderKey) return;
  host.setAttribute("data-latex", tex);
  host.setAttribute("data-katex-tex", renderKey);
  // Drop consumed raw text nodes (keep only the rendered span + future input).
  for (let i = host.childNodes.length - 1; i >= 0; i--) {
    const n = host.childNodes[i];
    if (n && n.nodeType === 3) host.removeChild(n);
  }

  // Closed single-dollar inline span that was aborted/unclosed or looks like
  // accidental prose/shell-variable syntax: restore literal text cleanly.
  if (isClosed && !isBlock && delim === "$") {
    if (!isValidClose) {
      unwrapEquationToLiteral(host, `$${tex}`);
      return;
    }
    if (looksLikeAccidentalDollarSpan(tex, host)) {
      unwrapEquationToLiteral(host, `$${tex}$`);
      return;
    }
  }

  // Still streaming: never run throwing KaTeX parses + 28-regex repairs on
  // half-typed formulas every frame. Mutate a single lightweight pending span
  // in place until the closing delimiter arrives, then render KaTeX once.
  if (!isClosed) {
    const rawPreview = !isBlock && delim === "$" ? `$${tex}` : tex;
    const existing = host.children[0] as HTMLElement | undefined;
    if (existing && existing.className === "rc-math-pending") {
      existing.textContent = rawPreview;
    } else {
      const preview = document.createElement("span");
      preview.className = "rc-math-pending";
      preview.textContent = rawPreview;
      host.replaceChildren(preview);
    }
    return;
  }

  // Closed equation: render strictly with gentle repair, falling back cleanly
  // to normal-colored text (never bright red `.katex-error` markup).
  const span = document.createElement("span");
  span.className = "katex-holder";
  if (renderKatexStrict(tex, span, isBlock)) {
    ensureKatexCss();
    host.replaceChildren(span);
    return;
  }

  if (!isBlock && delim === "$") {
    unwrapEquationToLiteral(host, `$${tex}$`);
    return;
  }
  const fallback = document.createElement("span");
  fallback.className = isBlock
    ? "rc-math-fallback block font-mono text-xs text-fg-secondary whitespace-pre-wrap py-1"
    : "rc-math-fallback font-mono text-[0.92em] text-fg";
  fallback.textContent = tex;
  host.replaceChildren(fallback);
}

/** Map a fence language to an hljs id (same rules as the app's CodeBlock). */
function hljsLang(fenceLang: string): string | undefined {
  const l = fenceLang.trim().split(/\s+/, 1)[0]?.toLowerCase() ?? "";
  if (!l || isPlainCodeLanguage(l)) return undefined;
  const mapped =
    languageForPath(`file.${l}`) ??
    (l === "ts" ? "typescript"
    : l === "js" ? "javascript"
    : l === "yml" ? "yaml"
    : l === "shell" || l === "sh" ? "bash"
    : l === "c++" ? "cpp"
    : l === "c#" ? "csharp"
    : l);
  return mapped && !isPlainCodeLanguage(mapped) ? mapped : undefined;
}

/**
 * Put highlighted HTML into the fence <code>, adding the gutter when lines
 * carry `<number>:` prefixes (same split as the app's CodeBlock).
 */
function applyCodeHtml(code: HTMLElement, text: string, html: string, noNestedScroll?: boolean) {
  if (!GUTTER_LINE_RE.test(text)) {
    code.innerHTML = html;
    return;
  }
  const lines = text.split("\n");
  const htmlLines = html.split("\n");
  const rowCls = noNestedScroll
    ? "flex items-start py-0.5 leading-relaxed whitespace-pre-wrap [overflow-wrap:anywhere] break-words hover:bg-surface-muted/40"
    : "flex items-start py-0.5 leading-relaxed whitespace-pre hover:bg-surface-muted/40";
  const rows = lines.map((line, i) => {
    const m = line.match(/^(\d+):(.*)$/);
    const num = m ? m[1] : "";
    const cell = htmlLines[i] || escapeHtml(m ? m[2] : line);
    return `<div class="${rowCls}"><span class="select-none text-right font-mono text-2xs text-fg-muted tabular-nums min-w-[2.25rem] shrink-0 pr-2 border-r border-border-subtle mr-2">${num}</span><code class="tok flex-1 min-w-0">${cell || " "}</code></div>`;
  });
  code.innerHTML = rows.join("");
}

/**
 * File/command icon for one inline <code>.
 * The <svg> is injected as a DIRECT child so the app CSS
 * `[data-streamdown="inline-code"] > svg` (baseline align + margin) applies.
 */
function iconOne(code: HTMLElement) {
  // Avoid duplicating the file icon when an inline code chip sits inside a local file link.
  if (code.closest("a[data-local-file-path]")) {
    const oldIcon = code.querySelector(":scope > svg[data-file-icon]");
    if (oldIcon) oldIcon.remove();
    return;
  }
  const text = code.textContent ?? "";
  if (code.getAttribute("data-icon-text") === text) return;
  code.setAttribute("data-icon-text", text);
  // Strip a previously injected icon (re-run on changed text).
  const old = code.querySelector(":scope > svg[data-file-icon]");
  if (old) old.remove();
  code.removeAttribute("data-cmd");
  code.removeAttribute("data-file");
  const cmd = commandIcon(text);
  if (cmd) {
    code.setAttribute("data-cmd", text.trim().split(/\s+/)[0]);
    code.insertAdjacentHTML("afterbegin", iconSvg(cmd.icon));
    code.firstElementChild?.setAttribute("data-file-icon", "");
    return;
  }
  if (!hasFileIcon(text)) return;
  const name = text.trim().split(/[\\/]/).pop() || text.trim();
  const spec = fileIcon(name);
  code.setAttribute("data-file", name);
  code.insertAdjacentHTML("afterbegin", iconSvg(spec.icon));
  // Tone class on the svg (iconSvg emits inline-block shrink-0).
  const svg = code.querySelector(":scope > svg");
  if (svg) { svg.setAttribute("class", `inline-block shrink-0 ${spec.class}`); svg.setAttribute("data-file-icon", ""); }
}

/** Match the header width once a row closes; never rescan old table rows. */
function normalizeTableRow(row: Element, noNestedScroll?: boolean) {
  if (row.parentElement?.tagName === "THEAD") return;
  const table = row.closest("table");
  const cols = table?.querySelector("thead tr")?.children.length ?? 0;
  if (!cols) return;
  while (row.children.length < cols) {
    const td = document.createElement("td");
    td.setAttribute("data-streamdown", "table-cell");
    td.className = noNestedScroll ? cn(CLS["table-cell"], "[overflow-wrap:anywhere] break-words min-w-0") : CLS["table-cell"];
    if (noNestedScroll) td.style.minWidth = "0";
    const align = table && tableAlignments.get(table)?.[row.children.length];
    if (align) td.setAttribute("align", align);
    row.appendChild(td);
  }
  while (row.children.length > cols) row.removeChild(row.lastElementChild!);
}

/**
 * Fix leaked inline-code spans: thetarnav opens a code span on ANY backtick
 * run (``` mid-sentence included) and never backtracks when it doesn't
 * close, so the whole tail lands inside one giant chip. Properly closed
 * spans can contain shorter/longer backtick runs and must remain untouched.
 *
 * Instead of blindly unwrapping, RE-PARSE the leaked text: split on
 * backticks and rebuild — odd segments become real inline-code chips
 * (`inline code` stays a chip), even segments become plain text. Chips
 * without any backtick (e.g. a leaked multi-line span) unwrap to text.
 *
 * Known cost: the opening ``` run itself was consumed by the parser and is
 * not recoverable, so it is not re-emitted.
 */
function unwrapBogusInlineCode(root: ParentNode) {
  const codes =
    root instanceof Element && root.matches('code[data-streamdown="inline-code"]')
      ? [root as HTMLElement]
      : [...(root as HTMLElement).querySelectorAll('code[data-streamdown="inline-code"]')];
  for (const code of codes) {
    if (!closedNodes.has(code) || validCodeSpans.has(code)) continue;
    const text = code.textContent ?? "";
    if (!text.includes("`") && !text.includes("\n")) continue;
    const parent = code.parentElement;
    if (!parent) continue;
    const frag = document.createDocumentFragment();
    const parts = text.split("`");
    if (parts.length >= 3) {
      parts.forEach((part, i) => {
        if (i % 2 === 1) {
          if (!part) return;
          const chip = document.createElement("code");
          chip.setAttribute("data-streamdown", "inline-code");
          chip.setAttribute("data-dirty", "1");
          chip.className = CLS["inline-code"];
          chip.textContent = part;
          iconOne(chip);
          frag.appendChild(chip);
        } else if (part) {
          frag.appendChild(document.createTextNode(part));
        }
      });
    } else if (text) {
      frag.appendChild(document.createTextNode(text));
    }
    parent.replaceChild(frag, code);
  }
}

/** GitHub-style callouts: only rewrite the marker, retaining streamed body nodes. */
function decorateCallout(paragraph: Element) {
  const quote = paragraph.parentElement;
  if (quote?.tagName !== "BLOCKQUOTE" || quote.dataset.callout || quote.firstElementChild !== paragraph) return;
  const first = paragraph.firstChild;
  // The parser represents unresolved [labels] as anchors without href.
  // Wait for the following line so the marker cannot still become a link.
  const anchor = first instanceof HTMLAnchorElement && !first.hasAttribute("href") && first.nextSibling?.nodeName === "BR";
  const marker = anchor
    ? first.textContent?.match(/^!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)$/)
    : first?.nodeType === Node.TEXT_NODE ? first.textContent?.match(/^\[!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)\](?:\s|$)/) : null;
  if (!marker) return;
  if (anchor) { first.nextSibling?.remove(); first.remove(); }
  else (first as Text).deleteData(0, marker[0].length);
  quote.dataset.callout = marker[1].toLowerCase();
  const label = document.createElement("div");
  label.className = "rc-callout-label";
  label.textContent = marker[1].charAt(0) + marker[1].slice(1).toLowerCase();
  quote.prepend(label);
}

/**
 * Unwrap bare `[placeholder]` anchors that closed without an `href` so prose
 * templates like `[Nome]` or `[data]` render as literal bracketed text instead
 * of dead styled links. GitHub callout markers (`[!NOTE]` at the start of a
 * blockquote's first paragraph) are checked with `decorateCallout` first.
 */
function unwrapHreflessAnchor(a: Element) {
  if (a.tagName !== "A" || a.getAttribute("data-streamdown") !== "link") return;
  if (!closedNodes.has(a) || a.hasAttribute("href")) return;
  const parent = a.parentElement;
  if (!parent) return;
  if (
    parent.tagName === "P" &&
    parent.parentElement?.tagName === "BLOCKQUOTE" &&
    parent.parentElement.firstElementChild === parent &&
    parent.firstChild === a &&
    /^!(NOTE|TIP|IMPORTANT|WARNING|CAUTION)$/.test(a.textContent ?? "")
  ) {
    decorateCallout(parent);
    if (!parent.contains(a)) return;
    if (!closedNodes.has(parent)) return;
  }
  const unsafeHref = a.hasAttribute("data-unsafe-href");
  const frag = document.createDocumentFragment();
  const onlyText = a.childNodes.length === 1 && a.firstChild?.nodeType === Node.TEXT_NODE;
  if (onlyText) {
    const raw = a.firstChild!.textContent ?? "";
    frag.appendChild(document.createTextNode(unsafeHref ? raw : `[${raw}]`));
  } else {
    if (!unsafeHref) frag.appendChild(document.createTextNode("["));
    while (a.firstChild) frag.appendChild(a.firstChild);
    if (!unsafeHref) frag.appendChild(document.createTextNode("]"));
  }
  parent.replaceChild(frag, a);
}

const DIGIT_MATH_CONTAINERS = new Set([
  "P", "LI", "TD", "TH", "BLOCKQUOTE", "H1", "H2", "H3", "H4", "H5", "H6",
]);
const DIGIT_MATH_SKIP_TAGS = new Set([
  "CODE", "PRE", "EQUATION-INLINE", "EQUATION-BLOCK", "A", "SCRIPT", "STYLE",
]);
const DIGIT_START_INLINE_MATH_RE = /(?<![\\$\p{L}])\$([0-9][^$\n]{1,120}?)\$(?!\d)/gu;
const DIGIT_MATH_OPERATOR_RE = /[\\^_=+×÷<>±≤≥≠≈]|(?:\s[+\-*/]\s)/;

/**
 * Hydrate single-dollar digit-start inline LaTeX (e.g. `$1000 \times 0{,}01 = 10$`,
 * `$9+50=59$`) that `streaming-markdown` leaves as literal text to protect
 * currency amounts (`R$ 150,00`, `$100 e $200`, `$10/mês`).
 */
function hydrateDigitStartInlineMath(root: Element) {
  const visit = (node: Element) => {
    for (const child of [...node.childNodes]) {
      if (child.nodeType === Node.TEXT_NODE) {
        const text = child.textContent ?? "";
        if (!text.includes("$")) continue;
        DIGIT_START_INLINE_MATH_RE.lastIndex = 0;
        let lastIdx = 0;
        let frag: DocumentFragment | null = null;
        let m: RegExpExecArray | null;
        while ((m = DIGIT_START_INLINE_MATH_RE.exec(text)) !== null) {
          const inner = m[1]!;
          if (/^\s|\s$/.test(inner)) continue;
          if (!DIGIT_MATH_OPERATOR_RE.test(inner)) continue;
          const span = document.createElement("span");
          span.className = "katex-holder";
          if (!renderKatexStrict(inner, span, false)) continue;
          if (!frag) frag = document.createDocumentFragment();
          if (m.index > lastIdx) {
            frag.appendChild(document.createTextNode(text.slice(lastIdx, m.index)));
          }
          const eq = document.createElement("equation-inline");
          eq.setAttribute("data-latex", inner);
          eq.setAttribute("data-katex-tex", `1:1:${inner}`);
          mathDelim.set(eq, "$");
          closedNodes.add(eq);
          validMathNodes.add(eq);
          ensureKatexCss();
          eq.appendChild(span);
          frag.appendChild(eq);
          lastIdx = m.index + m[0].length;
        }
        if (frag) {
          if (lastIdx < text.length) {
            frag.appendChild(document.createTextNode(text.slice(lastIdx)));
          }
          node.replaceChild(frag, child);
        }
      } else if (child.nodeType === Node.ELEMENT_NODE) {
        const el = child as Element;
        if (DIGIT_MATH_SKIP_TAGS.has(el.tagName)) continue;
        if (
          el.classList.contains("katex-holder") ||
          el.classList.contains("katex") ||
          el.classList.contains("tarnav-codeblock") ||
          el.classList.contains("rc-mermaid-preview")
        ) {
          continue;
        }
        if (DIGIT_MATH_CONTAINERS.has(el.tagName)) continue;
        visit(el);
      }
    }
  };
  visit(root);
}

type MermaidApi = {
  initialize: (config: Record<string, unknown>) => void;
  render: (id: string, text: string) => Promise<{ svg: string; bindFunctions?: (el: Element) => void }>;
};

let mermaidLoader: Promise<MermaidApi | null> | null = null;
let mermaidRenderQueue: Promise<void> = Promise.resolve();
let mermaidRenderSeq = 0;
let mermaidLastTheme: string | null = null;

function loadMermaid(): Promise<MermaidApi | null> {
  if (!mermaidLoader) {
    mermaidLoader = import("mermaid")
      .then((mod) => {
        const api = (mod as unknown as { default?: MermaidApi }).default ?? (mod as unknown as MermaidApi);
        return api && typeof api.render === "function" ? api : null;
      })
      .catch(() => {
        mermaidLoader = null;
        return null;
      });
  }
  return mermaidLoader;
}

function currentMarkdownTheme(): "dark" | "light" {
  if (typeof document === "undefined" || !document.documentElement) return "dark";
  const attr = document.documentElement.getAttribute("data-theme");
  if (attr === "light" || attr === "dark") return attr;
  return document.documentElement.classList.contains("light") ? "light" : "dark";
}

const themeListeners = new Set<() => void>();
let themeObserver: MutationObserver | null = null;

function subscribeMarkdownTheme(fn: () => void): () => void {
  if (typeof document === "undefined" || typeof MutationObserver === "undefined" || !document.documentElement) {
    return () => {};
  }
  themeListeners.add(fn);
  if (!themeObserver) {
    themeObserver = new MutationObserver(() => {
      for (const cb of [...themeListeners]) {
        try { cb(); } catch {}
      }
    });
    themeObserver.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ["data-theme", "class"],
    });
  }
  return () => {
    themeListeners.delete(fn);
    if (themeListeners.size === 0 && themeObserver) {
      themeObserver.disconnect();
      themeObserver = null;
    }
  };
}

const mermaidThemeBound = new WeakSet<Element>();

function isMermaidErrorSvg(svg: string): boolean {
  return (
    !svg ||
    !svg.includes("<svg") ||
    svg.includes('aria-roledescription="error"') ||
    svg.includes('class="error-icon"') ||
    svg.includes("syntax-error")
  );
}

function renderMermaidFence(code: HTMLElement, host: HTMLElement, cleanup: (() => void)[]) {
  if (typeof document === "undefined" || !closedNodes.has(code)) return;
  const lang = (code.parentElement?.getAttribute("data-language") ?? "").trim().toLowerCase();
  if (lang !== "mermaid") return;
  const src = copyCode(code).trim();
  if (!src) return;
  const wrap = code.closest(".tarnav-codeblock") as HTMLElement | null;
  const codeContainer = code.parentElement?.parentElement as HTMLElement | null;
  if (!wrap || !codeContainer) return;

  if (!mermaidThemeBound.has(code)) {
    mermaidThemeBound.add(code);
    cleanup.push(
      subscribeMarkdownTheme(() => {
        if (host.contains(code)) renderMermaidFence(code, host, cleanup);
      }),
    );
  }

  const theme = currentMarkdownTheme();
  const renderKey = `${theme}\u0000${src}`;
  if (code.dataset.mermaidKey === renderKey) return;
  code.dataset.mermaidKey = renderKey;

  let disposed = false;
  cleanup.push(() => { disposed = true; });

  mermaidRenderQueue = mermaidRenderQueue.then(async () => {
    if (disposed || !host.contains(code) || code.dataset.mermaidKey !== renderKey) return;
    const mermaid = await loadMermaid();
    if (!mermaid || disposed || !host.contains(code) || code.dataset.mermaidKey !== renderKey) return;
    const renderId = `rc-mmd-${++mermaidRenderSeq}`;
    let previewEl: HTMLElement | null = null;
    try {
      const mmdTheme = theme === "dark" ? "dark" : "default";
      if (mermaidLastTheme !== mmdTheme) {
        mermaid.initialize({
          startOnLoad: false,
          securityLevel: "strict",
          suppressErrorRendering: true,
          theme: mmdTheme,
          fontFamily: "inherit",
        });
        mermaidLastTheme = mmdTheme;
      }
      const res = await mermaid.render(renderId, src);
      if (disposed || !host.contains(code) || code.dataset.mermaidKey !== renderKey) return;
      if (isMermaidErrorSvg(res?.svg ?? "")) return;

      let preview = wrap.querySelector(":scope > .rc-mermaid-preview") as HTMLElement | null;
      if (!preview) {
        preview = document.createElement("div");
        preview.className = "rc-mermaid-preview";
        preview.setAttribute("data-mermaid-preview", "");
        wrap.insertBefore(preview, codeContainer);
      }
      previewEl = preview;
      preview.innerHTML = res.svg;
      if (typeof res.bindFunctions === "function") {
        try { res.bindFunctions(preview); } catch {}
      }

      const applyView = (showCode: boolean) => {
        wrap.dataset.mermaidView = showCode ? "code" : "diagram";
        preview!.hidden = showCode;
        codeContainer.hidden = !showCode;
        const btn = wrap.querySelector(":scope > .tarnav-code-header .rc-mermaid-toggle") as HTMLButtonElement | null;
        if (btn) {
          btn.textContent = showCode ? "Diagram" : "Code";
          btn.setAttribute("aria-pressed", showCode ? "true" : "false");
          btn.setAttribute("data-rc-tip", showCode ? "Show rendered diagram" : "Show Mermaid source");
        }
      };

      const actions = wrap.querySelector(":scope > .tarnav-code-header .tarnav-code-actions") as HTMLElement | null;
      if (actions && !actions.querySelector(".rc-mermaid-toggle")) {
        const toggle = document.createElement("button");
        toggle.type = "button";
        toggle.className = "rc-mermaid-toggle";
        toggle.addEventListener("click", (e) => {
          e.stopPropagation();
          applyView(wrap.dataset.mermaidView !== "code");
        });
        actions.insertBefore(toggle, actions.firstChild);
      }

      applyView(wrap.dataset.mermaidView === "code");
    } catch {
      // Syntax error or unsupported diagram: leave highlighted source visible cleanly.
    } finally {
      if (typeof document !== "undefined") {
        const stray = document.getElementById(renderId);
        if (stray && (!previewEl || !previewEl.contains(stray))) stray.remove();
        const strayHost = document.getElementById(`d${renderId}`);
        if (strayHost && (!previewEl || !previewEl.contains(strayHost))) strayHost.remove();
      }
    }
  });
}

function imageFilenameFromRaw(raw: string): string {
  const clean = (raw || "").trim().replace(/[?#].*$/, "");
  const parts = clean.split(/[\\/]/).filter(Boolean);
  const last = parts[parts.length - 1] || clean;
  try {
    return decodeURIComponent(last);
  } catch {
    return last;
  }
}

function openMarkdownImageGallery(
  clickedImg: HTMLImageElement,
  host: HTMLElement,
  openLightbox?: (items: LightboxItem[], startIndex?: number) => void,
) {
  if (!openLightbox) return;
  const scope = host.closest("[data-assistant-message]") || host;
  const candidates = Array.from(
    scope.querySelectorAll('img[data-streamdown="image"]'),
  ) as HTMLImageElement[];
  const ready = candidates.filter((img) => {
    if (img.closest("a[href]")) return false;
    const src = img.currentSrc || img.getAttribute("src") || "";
    if (!src) return false;
    return img.dataset.localImageReady === "1" || (img.complete && img.naturalWidth > 0);
  });
  const list = ready.includes(clickedImg) ? ready : [clickedImg];
  const activeIdx = Math.max(0, list.indexOf(clickedImg));
  const items: LightboxItem[] = list.map((el, idx) => {
    const rawPath = el.getAttribute("data-local-image-path") || "";
    const srcAttr = el.currentSrc || el.getAttribute("src") || "";
    const filename = imageFilenameFromRaw(rawPath || srcAttr) || "image";
    const alt = (el.alt || "").trim();
    const width = Number(el.dataset.mdImgWidth) || (el.naturalWidth > 0 ? el.naturalWidth : undefined);
    const height = Number(el.dataset.mdImgHeight) || (el.naturalHeight > 0 ? el.naturalHeight : undefined);
    const bytes = Number(el.dataset.mdImgBytes) || undefined;
    const mime = el.dataset.mdImgMime || undefined;
    return {
      id: `md-img:${idx}:${rawPath || srcAttr}`,
      title: filename,
      ...(alt && alt !== filename ? { caption: alt } : {}),
      ...(alt ? { alt } : {}),
      ...(mime ? { mime } : {}),
      ...(bytes ? { bytes } : {}),
      ...(width ? { width } : {}),
      ...(height ? { height } : {}),
      downloadName: filename,
      src: () => el.currentSrc || el.getAttribute("src") || undefined,
    };
  });
  openLightbox(items, activeIdx);
}

function renderMdImageCaption(img: HTMLImageElement, wrap: HTMLElement, rawRef: string) {
  const alt = (img.alt || "").trim();
  const filename = imageFilenameFromRaw(rawRef);
  if (!alt || alt === rawRef || alt === filename) return;
  let cap = wrap.querySelector(":scope > .rc-md-image-caption") as HTMLElement | null;
  if (!cap) {
    cap = document.createElement("span");
    cap.className = "rc-md-image-caption";
    wrap.appendChild(cap);
  }
  cap.textContent = alt;
}

function showMdImageUnavailable(wrap: HTMLElement, label: string) {
  wrap.dataset.mdImageState = "error";
  wrap.querySelector(":scope > .rc-md-image-placeholder")?.remove();
  wrap.querySelector(":scope > .rc-md-image-caption")?.remove();
  let chip = wrap.querySelector(":scope > .rc-md-image-unavailable") as HTMLElement | null;
  if (!chip) {
    chip = document.createElement("span");
    chip.className = "rc-md-image-unavailable";
    chip.setAttribute("data-md-image-unavailable", "");
    const iconSpan = document.createElement("span");
    iconSpan.className = "inline-flex shrink-0 text-fg-muted";
    iconSpan.innerHTML = imageOffSvg();
    const textSpan = document.createElement("span");
    textSpan.setAttribute("data-md-image-unavailable-text", "");
    chip.appendChild(iconSpan);
    chip.appendChild(textSpan);
    wrap.appendChild(chip);
  }
  const textNode = chip.querySelector("[data-md-image-unavailable-text]");
  if (textNode) textNode.textContent = `image unavailable: ${label}`;
}

function attachMdImageZoomControls(
  img: HTMLImageElement,
  wrap: HTMLElement,
  surface: HTMLElement,
  host: HTMLElement,
  opts: TarnavRendererOptions,
  rawRef: string,
) {
  if (img.closest("a[href]")) return;
  wrap.dataset.mdImageZoomable = "true";
  renderMdImageCaption(img, wrap, rawRef);
  if (img.dataset.mdZoomBound === "1") return;
  img.dataset.mdZoomBound = "1";
  const triggerOpen = (e: MouseEvent) => {
    if (img.closest("a[href]")) return;
    if (!img.getAttribute("src")) return;
    if (img.dataset.localImageReady !== "1" && !(img.complete && img.naturalWidth > 0)) return;
    e.preventDefault();
    e.stopPropagation();
    openMarkdownImageGallery(img, host, opts.openLightbox);
  };
  img.addEventListener("click", triggerOpen);

  if (!surface.querySelector(":scope > .rc-md-image-expand")) {
    const btn = document.createElement("button");
    btn.type = "button";
    btn.className = "rc-md-image-expand";
    btn.setAttribute("data-md-image-expand", "");
    btn.setAttribute("aria-label", "Open image fullscreen");
    btn.setAttribute("data-rc-tip", "Open fullscreen");
    btn.innerHTML = expandSvg();
    btn.addEventListener("click", triggerOpen);
    surface.appendChild(btn);
  }
}

function hydrateMarkdownImage(
  img: HTMLImageElement,
  host: HTMLElement,
  opts: TarnavRendererOptions,
  cleanup: (() => void)[],
) {
  if (!closedNodes.has(img)) return;
  const wrap = img.closest("[data-md-image-frame]") as HTMLElement | null;
  const surface = img.parentElement as HTMLElement | null;
  if (!wrap || !surface) return;

  const localPath = img.getAttribute("data-local-image-path");
  const rawSrc = img.getAttribute("src");

  if (!localPath && !rawSrc) {
    wrap.dataset.mdImageState = "hidden";
    return;
  }

  if (localPath) {
    const filename = imageFilenameFromRaw(localPath) || localPath;
    const sid = opts.getSessionId?.() || "";
    const send = opts.getSend?.();

    const applyEntry = (entry: { url: string; mediaType: string; bytes: number; width?: number; height?: number }) => {
      wrap.querySelector(":scope > .rc-md-image-placeholder")?.remove();
      wrap.querySelector(":scope > .rc-md-image-unavailable")?.remove();
      img.src = entry.url;
      img.dataset.localImageReady = "1";
      img.dataset.mdImgMime = entry.mediaType;
      if (entry.bytes > 0) img.dataset.mdImgBytes = String(entry.bytes);
      if (entry.width) img.dataset.mdImgWidth = String(entry.width);
      if (entry.height) img.dataset.mdImgHeight = String(entry.height);
      wrap.dataset.mdImageState = "ready";
      attachMdImageZoomControls(img, wrap, surface, host, opts, localPath);
    };

    if (sid) {
      const cached = sharedBlobUrlCache.getSessionImage(sid, localPath);
      if (cached) {
        img.dataset.mdHydratedKey = `${sid}:${localPath}`;
        applyEntry(cached);
        return;
      }
    }

    const desiredKey = sid && send ? `${sid}:${localPath}` : "";
    if (desiredKey && img.dataset.mdHydratedKey === desiredKey) return;

    // Show clean subtle loading frame while waiting for session/WS or daemon reply
    if (wrap.dataset.mdImageState !== "ready") {
      wrap.dataset.mdImageState = "loading";
      if (!wrap.querySelector(":scope > .rc-md-image-placeholder")) {
        const ph = document.createElement("span");
        ph.className = "rc-md-image-placeholder";
        const spin = document.createElement("span");
        spin.className = "ui-spinner text-accent shrink-0";
        spin.setAttribute("aria-hidden", "true");
        const txt = document.createElement("span");
        txt.textContent = `Loading ${filename}…`;
        ph.appendChild(spin);
        ph.appendChild(txt);
        wrap.appendChild(ph);
      }
    }

    if (!sid || !send) return;
    img.dataset.mdHydratedKey = desiredKey;
    let disposed = false;
    cleanup.push(() => {
      disposed = true;
    });
    void sharedBlobUrlCache.resolveSessionImage(sid, localPath, send).then((res) => {
      if (disposed || !host.contains(img)) return;
      if (res.ok) {
        applyEntry(res.entry);
      } else {
        showMdImageUnavailable(wrap, filename);
      }
    });
    return;
  }

  // External http(s): image
  if (rawSrc && img.dataset.mdExtBound !== "1") {
    img.dataset.mdExtBound = "1";
    const fallbackLabel = (img.alt || "").trim() || imageFilenameFromRaw(rawSrc) || "image";
    const onLoaded = () => {
      if (!host.contains(img) || img.naturalWidth <= 0) return;
      wrap.dataset.mdImageState = "ready";
      attachMdImageZoomControls(img, wrap, surface, host, opts, rawSrc);
    };
    const onFailed = () => {
      if (!host.contains(img)) return;
      showMdImageUnavailable(wrap, fallbackLabel);
    };
    img.addEventListener("load", onLoaded);
    img.addEventListener("error", onFailed);
    cleanup.push(() => {
      img.removeEventListener("load", onLoaded);
      img.removeEventListener("error", onFailed);
    });
    if (img.complete) {
      if (img.naturalWidth > 0) onLoaded();
      else onFailed();
    }
  }
}

/** Same live block strategy as parity.html, using the renderer's dirty set
 * instead of querying every previous code fence after each chunk. */
function postPassSync(host: HTMLElement, opts: TarnavRendererOptions, data: NodeStack) {
  const dirties = [...data.dirty];
  let retryIn = Infinity;
  data.dirty.clear();
  // Pass 1: GitHub callouts (`> [!NOTE]`) must run BEFORE unwrapping href-less
  // anchors so `[!NOTE]` markers are converted rather than restored to brackets.
  for (const el of dirties) {
    if (!host.contains(el)) continue;
    if (el.tagName === "P") decorateCallout(el);
  }
  for (const el of dirties) {
    if (!host.contains(el)) continue;
    if (el.tagName === "A") {
      unwrapHreflessAnchor(el);
      if (!host.contains(el) || el.hasAttribute("href")) data.hreflessAnchors.delete(el);
    }
    else if (el.tagName === "IMG") hydrateMarkdownImage(el as HTMLImageElement, host, opts, data.cleanup);
    else if ((el.tagName === "EQUATION-INLINE" || el.tagName === "EQUATION-BLOCK") && opts.math !== false) katexOne(el as HTMLElement);
    else if (el.matches("code[data-hl]") && opts.highlight !== false) {
      const code = el as HTMLElement;
      const isClosed = closedNodes.has(code);
      const rawLang = (code.parentElement?.getAttribute("data-language") ?? "").trim().split(/\s+/, 1)[0]?.toLowerCase() ?? "";
      if (rawLang === "mermaid") {
        // Never syntax-highlight mermaid fences: renderMermaidFence replaces the <pre> on close.
        if (opts.mermaid !== false && isClosed) {
          renderMermaidFence(code, host, data.cleanup);
        }
      } else {
        const lang = hljsLang(rawLang);
        const text = sourceCode(code);
        if (lang && text.length > 0) {
          const hlKey = `${lang}\0${text}`;
          if (highlightedSource.get(code) !== hlKey) {
            if (!isCodeHighlightReady()) {
              data.dirty.add(code); // Retry once async hljs preload resolves.
            } else {
              const throttleMs = codeHighlightThrottleMs(text.length);
              const now = performance.now();
              const remaining = throttleMs - (now - (highlightedAt.get(code) ?? -Infinity));
              if (!isClosed && remaining > 0) {
                data.dirty.add(code);
                retryIn = Math.min(retryIn, remaining);
              } else {
                const html = highlightCodeSync(copyCode(code), lang);
                if (html != null) {
                  applyCodeHtml(code, text, html, opts.noNestedScroll);
                  highlightedAt.set(code, now);
                  highlightedSource.set(code, hlKey);
                } else if (isClosed) {
                  if (GUTTER_LINE_RE.test(text)) {
                    applyCodeHtml(code, text, escapeHtml(copyCode(code)), opts.noNestedScroll);
                  }
                  highlightedSource.set(code, hlKey);
                }
              }
            }
          }
        } else if (isClosed && text.length > 0 && GUTTER_LINE_RE.test(text)) {
          const hlKey = `plain\0${text}`;
          if (highlightedSource.get(code) !== hlKey) {
            applyCodeHtml(code, text, escapeHtml(copyCode(code)), opts.noNestedScroll);
            highlightedSource.set(code, hlKey);
          }
        }
      }
    } else if (el.matches('code[data-streamdown="inline-code"]')) {
      unwrapBogusInlineCode(el);
      if (opts.fileIcons !== false && host.contains(el)) iconOne(el as HTMLElement);
    } else if (el.tagName === "TR" && closedNodes.has(el)) {
      normalizeTableRow(el, opts.noNestedScroll);
    }
    if (DIGIT_MATH_CONTAINERS.has(el.tagName) && closedNodes.has(el) && host.contains(el)) {
      if (data.hreflessAnchors.size > 0) {
        for (const anchor of [...data.hreflessAnchors]) {
          if (!host.contains(anchor) || anchor.hasAttribute("href")) {
            data.hreflessAnchors.delete(anchor);
            continue;
          }
          if (el.contains(anchor)) {
            unwrapHreflessAnchor(anchor);
            if (!host.contains(anchor) || anchor.hasAttribute("href")) {
              data.hreflessAnchors.delete(anchor);
            }
          }
        }
      }
      if (opts.math !== false && data.dollarContainers.has(el)) {
        hydrateDigitStartInlineMath(el);
      }
    }
    el.removeAttribute("data-dirty");
  }
  return retryIn;
}

/* ------------------------------------------------------------------ */
/* Component.                                                          */
/* ------------------------------------------------------------------ */

export interface TarnavMarkdownProps {
  children?: string;
  class?: string;
  /** The transcript already owns the rc-markdown typography container. */
  embedded?: boolean;
  /** "basic" keeps only headings, lists and code; links, LaTeX and emphasis stay literal.
   *  "compact" (tool/board/goal/drawer prose) parses lightweight Markdown with LaTeX/math disabled. */
  mode?: "full" | "mini" | "toolsearch" | "compact" | "basic";
  /** Override LaTeX/KaTeX equation parsing (defaults to enabled only in "full" mode). */
  math?: boolean;
  streaming?: boolean;
  active?: boolean;
  /** Disable inner code-fence / table scrollbars when rendered inside ToolBody's single scroll container. */
  noNestedScroll?: boolean;
  /** Explicit session scope for local Markdown images (defaults to SessionCtx.activeSessionId). */
  sessionId?: string;
  /** Optional handler when a clickable local file link (`[label](path/to/file.ts#L10-L25)`) is activated. */
  onOpenLocalFile?: (ref: LocalFileLinkRef) => void;
}

export interface TarnavMarkdownImageHooks {
  getSessionId?: () => string;
  getSend?: () => ((cmd: DaemonCommand) => void) | undefined;
  openLightbox?: (items: LightboxItem[], startIndex?: number) => void;
  onOpenLocalFile?: (ref: LocalFileLinkRef) => void;
}

/** Imperative/reactive controller for TarnavMarkdown host elements (sync Frame-0 for static historical content). */
export function mountTarnavMarkdownHost(
  initialHost: HTMLDivElement | undefined,
  getProps: () => TarnavMarkdownProps,
  disclosureActive: () => boolean = () => true,
  imageHooks?: TarnavMarkdownImageHooks,
) {
  let host = initialHost!;
  let view: ReturnType<typeof makeRenderer> | undefined;
  let p: Parser | undefined;
  let fedLen = 0;
  let lastFullRef = "";
  let fedShort = "";
  let fedHead = "";
  let fedQ1 = "";
  let fedQ1Pos = 0;
  let fedMid = "";
  let fedMidPos = 0;
  let fedQ3 = "";
  let fedQ3Pos = 0;
  let fedTail = "";
  let previousCR = false;
  let sourceLine = "";
  let ended = false;
  let frame = 0;
  let highlightTimer: ReturnType<typeof setTimeout> | undefined;
  let mounted = Boolean(initialHost);
  let lastBasic: boolean | undefined;
  let lastMath: boolean | undefined;
  function recordFedPrefix(full: string, end: number) {
    lastFullRef = full;
    fedLen = end;
    if (end <= 256) {
      fedShort = full.slice(0, end);
      fedHead = "";
      fedQ1 = "";
      fedMid = "";
      fedQ3 = "";
      fedTail = "";
      return;
    }
    fedShort = "";
    fedHead = full.slice(0, 32);
    fedTail = full.slice(end - 32, end);
    fedQ1Pos = (end >>> 2) - 8;
    fedQ1 = full.slice(fedQ1Pos, fedQ1Pos + 16);
    fedMidPos = (end >>> 1) - 16;
    fedMid = full.slice(fedMidPos, fedMidPos + 32);
    fedQ3Pos = ((end * 3) >>> 2) - 8;
    fedQ3 = full.slice(fedQ3Pos, fedQ3Pos + 16);
  }
  function matchesFedPrefix(full: string, streaming: boolean): boolean {
    if (fedLen === 0) return true;
    if (full === lastFullRef) return true;
    if (full.length < fedLen) return false;
    if (fedLen <= 256) return full.startsWith(fedShort);
    if (full.length === fedLen) {
      return full === (lastFullRef.length === fedLen ? lastFullRef : lastFullRef.slice(0, fedLen));
    }
    if (
      !full.startsWith(fedHead) ||
      full.slice(fedLen - 32, fedLen) !== fedTail ||
      full.slice(fedMidPos, fedMidPos + 32) !== fedMid ||
      full.slice(fedQ1Pos, fedQ1Pos + 16) !== fedQ1 ||
      full.slice(fedQ3Pos, fedQ3Pos + 16) !== fedQ3
    ) {
      return false;
    }
    if (!streaming) {
      return full.startsWith(lastFullRef.length === fedLen ? lastFullRef : lastFullRef.slice(0, fedLen));
    }
    return true;
  }
  const isMathEnabled = (props: TarnavMarkdownProps) =>
    typeof props.math === "boolean" ? props.math : !props.mode || props.mode === "full";
  const renderOpts = (): TarnavRendererOptions => {
    const props = getProps();
    return {
      highlight: true,
      fileIcons: true,
      math: isMathEnabled(props),
      mermaid: props.mode !== "basic",
      noNestedScroll: props.noNestedScroll,
      getSessionId: imageHooks?.getSessionId,
      getSend: imageHooks?.getSend,
      openLightbox: imageHooks?.openLightbox,
      onOpenLocalFile: props.onOpenLocalFile ?? imageHooks?.onOpenLocalFile,
    };
  };
  let clickBoundHost: HTMLDivElement | undefined;
  const onHostClick = (e: MouseEvent) => {
    const target = e.target as HTMLElement | null;
    const anchor = target?.closest?.("a[data-local-file-path]") as HTMLAnchorElement | null;
    if (!anchor || !host || !host.contains(anchor)) return;
    const filePath = anchor.getAttribute("data-local-file-path") || "";
    if (!filePath) return;
    const rawLines = anchor.getAttribute("data-local-file-lines") || "";
    const lineMatch = /^L(\d+)(?:-L?(\d+))?$/i.exec(rawLines);
    const lineStart = lineMatch ? Number.parseInt(lineMatch[1]!, 10) : undefined;
    const lineEnd = lineMatch ? Number.parseInt(lineMatch[2] || lineMatch[1]!, 10) : undefined;
    e.preventDefault();
    e.stopPropagation();
    renderOpts().onOpenLocalFile?.({
      path: filePath,
      ...(lineStart !== undefined && Number.isFinite(lineStart) ? { lineStart } : {}),
      ...(lineEnd !== undefined && Number.isFinite(lineEnd) ? { lineEnd } : {}),
    });
  };
  const detachHostClick = () => {
    if (clickBoundHost) {
      clickBoundHost.removeEventListener("click", onHostClick);
      clickBoundHost = undefined;
    }
  };
  const visible = () => (typeof document === "undefined" || !document.hidden) && disclosureActive() && getProps().active !== false;
  function disposeView() { for (const dispose of view?.data.cleanup ?? []) dispose(); }
  function reset() {
    disposeView(); host.replaceChildren();
    const props = getProps();
    lastBasic = props.mode === "basic";
    lastMath = isMathEnabled(props);
    view = makeRenderer(host, renderOpts());
    p = parser(view, { basic: lastBasic, math: lastMath });
    view.data.parser = p;
    fedLen = 0;
    lastFullRef = "";
    fedShort = "";
    fedHead = "";
    fedQ1 = "";
    fedMid = "";
    fedQ3 = "";
    fedTail = "";
    previousCR = false;
    sourceLine = "";
    ended = false;
  }
  function hydrateLocalImages() {
    if (!mounted || !host || !view) return;
    const opts = renderOpts();
    host.querySelectorAll('img[data-local-image-path]').forEach((node) => {
      hydrateMarkdownImage(node as HTMLImageElement, host, opts, view!.data.cleanup);
    });
  }
  function update(syncFull = false) {
    frame = 0;
    clearTimeout(highlightTimer); highlightTimer = undefined;
    if (!mounted || !host || !visible()) return;
    const props = getProps();
    const full = props.children || "";
    const curBasic = props.mode === "basic";
    const curMath = isMathEnabled(props);
    const needsReset =
      !p ||
      curBasic !== lastBasic ||
      curMath !== lastMath ||
      (ended
        ? full.length !== fedLen ||
          (full !== lastFullRef &&
            full !== (lastFullRef.length === fedLen ? lastFullRef : lastFullRef.slice(0, fedLen)))
        : !matchesFedPrefix(full, Boolean(props.streaming)));
    if (needsReset) reset();
    const end = syncFull ? full.length : Math.min(full.length, fedLen + 8192);
    if (end > fedLen) {
      const appended = full.slice(fedLen, end);
      // Normalize only the new slice; a CRLF pair can cross chunk boundaries.
      const chunk = previousCR && appended.startsWith("\n") ? appended.slice(1) : appended;
      previousCR = appended.endsWith("\r");
      const normalized = chunk.replace(/\r\n?/g, "\n");
      let start = 0;
      for (let newline = normalized.indexOf("\n"); newline >= 0; newline = normalized.indexOf("\n", start)) {
        sourceLine += normalized.slice(start, newline);
        parser_write(p!, normalized.slice(start, newline + 1));
        const table = view!.data.nodes[view!.data.index]?.closest("table");
        if (table && /^ {0,3}\|? *:?-{3,}:? *(?:\| *:?-{3,}:? *)+\|? *$/.test(sourceLine)) {
          const cells = sourceLine.trim().replace(/^\||\|$/g, "").split("|").map((cell) => cell.trim());
          const alignment = cells.map((cell) => cell.endsWith(":") ? cell.startsWith(":") ? "center" : "right" : "left");
          tableAlignments.set(table, alignment);
          table.querySelectorAll("thead th").forEach((cell, i) => cell.setAttribute("align", alignment[i] || "left"));
        }
        sourceLine = ""; start = newline + 1;
      }
      sourceLine += normalized.slice(start);
      parser_write(p!, normalized.slice(start));
    }
    recordFedPrefix(full, end);
    if (end === full.length && !props.streaming && !ended) {
      view!.data.endingParser = true;
      parser_end(p!);
      view!.data.endingParser = false;
      for (const el of view!.data.nodes.slice(1, view!.data.index + 1)) {
        closedNodes.add(el); view!.data.dirty.add(el);
      }
      ended = true;
    }
    const retryIn = postPassSync(host, renderOpts(), view!.data);
    if (end < full.length) schedule();
    else if (Number.isFinite(retryIn)) highlightTimer = setTimeout(schedule, retryIn);
  }
  function schedule() { if (!frame && visible() && typeof requestAnimationFrame === "function") frame = requestAnimationFrame(() => untrack(() => update(false))); }
  function bindHost(el: HTMLDivElement) {
    if (clickBoundHost && clickBoundHost !== el) detachHostClick();
    host = el;
    mounted = true;
    if (clickBoundHost !== el) {
      el.addEventListener("click", onHostClick);
      clickBoundHost = el;
    }
    const props = getProps();
    if (!props.streaming && visible() && (props.children || "").length > 0) {
      untrack(() => update(true));
    }
  }
  if (initialHost) {
    bindHost(initialHost);
  }
  createEffect(on(() => {
    const props = getProps();
    return [props.children, props.streaming, props.active, props.mode, props.math, disclosureActive()];
  }, () => {
    if (!mounted) return;
    const props = getProps();
    if (!props.streaming && !ended && fedLen === 0 && visible() && (props.children || "").length > 0) {
      untrack(() => update(true));
      return;
    }
    schedule();
  }, { defer: true }));
  onMount(() => {
    mounted = true;
    if (!ended) {
      const props = getProps();
      if (!props.streaming && visible() && (props.children || "").length > 0) untrack(() => update(true));
      else schedule();
    }
    void preloadCodeHighlight().then(() => { if (mounted) schedule(); });
    if (typeof document !== "undefined") document.addEventListener("visibilitychange", schedule);
  });
  onCleanup(() => {
    mounted = false;
    if (frame && typeof cancelAnimationFrame === "function") cancelAnimationFrame(frame);
    clearTimeout(highlightTimer);
    disposeView();
    detachHostClick();
    if (typeof document !== "undefined") document.removeEventListener("visibilitychange", schedule);
  });
  return { bindHost, update, schedule, hydrateLocalImages };
}

export function TarnavMarkdown(props: TarnavMarkdownProps) {
  const disclosureActive = useDisclosureActive();
  const hostCtx = useContext(HostCtx);
  const sessionCtx = useContext(SessionCtx);
  const modalCtx = useContext(ModalCtx);
  const effectiveSessionId = () => props.sessionId || sessionCtx?.activeSessionId?.() || "";
  const effectiveSend = () => (hostCtx?.wsOpen?.() ? hostCtx.send : undefined);
  const handleOpenLocalFile = (ref: LocalFileLinkRef) => {
    if (props.onOpenLocalFile) {
      props.onOpenLocalFile(ref);
      return;
    }
    modalCtx?.openLocalFile?.({
      path: ref.path,
      sessionId: effectiveSessionId() || undefined,
      projectId: sessionCtx?.currentProject?.()?.id || sessionCtx?.activeProject?.()?.id || undefined,
      highlightLines:
        ref.lineStart !== undefined
          ? { start: ref.lineStart, end: ref.lineEnd ?? ref.lineStart }
          : undefined,
    });
  };
  const ctrl = mountTarnavMarkdownHost(undefined, () => props, disclosureActive, {
    getSessionId: effectiveSessionId,
    getSend: effectiveSend,
    openLightbox: (items, idx) => modalCtx?.openLightbox(items, idx),
    onOpenLocalFile: handleOpenLocalFile,
  });
  createEffect(
    on(
      () => [effectiveSessionId(), Boolean(hostCtx?.wsOpen?.())] as const,
      () => {
        ctrl.hydrateLocalImages();
      },
      { defer: true },
    ),
  );
  return <div ref={ctrl.bindHost} class={cn(!props.embedded && "rc-markdown", props.class)}
    data-tarnav-markdown={props.mode ?? "full"} data-streaming-markdown />;
}
