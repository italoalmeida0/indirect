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
import { escapeHtml, highlightCodeSync, languageForPath, preloadCodeHighlight } from "../utils/lang";
import {
  parseLocalMarkdownFileHref,
  parseLocalMarkdownImagePath,
  parseSwarmHref,
  safeMarkdownUrl,
  type LocalFileLinkRef,
} from "../utils/swarmTools";
import { createSwarmAntSvgElement } from "./swarm/SwarmAntAvatar";
import { useDisclosureActive } from "./Disclosure";

// Only trusted, build-time icon data is interpolated into SVG markup.
function iconSvg(name: string, size = 12): string {
  const d = registry[name];
  if (!d) return "";
  return `<svg xmlns="http://www.w3.org/2000/svg" width="${size}" height="${size}" viewBox="0 0 ${d.width} ${d.height}" class="inline-block shrink-0" style="width:${size}px;height:${size}px" aria-hidden="true">${d.body}</svg>`;
}

function safeUrl(value: string, image: boolean): string | null {
  return safeMarkdownUrl(value, image);
}

// Rendered gutter/highlight markup must never become parser input or copy text.
const codeSource = new WeakMap<Element, string>();
const closedNodes = new WeakSet<Element>();
const validCodeSpans = new WeakSet<Element>();
const tableAlignments = new WeakMap<Element, string[]>();
const highlightedAt = new WeakMap<Element, number>();
const sourceCode = (code: Element) => codeSource.get(code) ?? code.textContent ?? "";
const copyCode = (code: Element) => sourceCode(code).split("\n").map((line) => line.replace(/^\d+:/, "")).join("\n");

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
  cleanup: (() => void)[];
}

/** Copy-button SVG (Lucide copy). */
const COPY_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><rect width="14" height="14" x="8" y="8" rx="2" ry="2"/><path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/></svg>';

const CHECK_SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="m5 12 4 4L19 6"/></svg>';

const DOWNLOAD_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M21 15v4a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2v-4"/><polyline points="7 10 12 15 17 10"/><line x1="12" x2="12" y1="15" y2="3"/></svg>';

const EXPAND_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="13" height="13" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><polyline points="15 3 21 3 21 9"/><polyline points="9 21 3 21 3 15"/><line x1="21" x2="14" y1="3" y2="10"/><line x1="3" x2="10" y1="21" y2="14"/></svg>';

const IMAGE_OFF_SVG =
  '<svg xmlns="http://www.w3.org/2000/svg" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><line x1="2" x2="22" y1="2" y2="22"/><path d="M10.41 10.41a2 2 0 1 1-2.83-2.83"/><line x1="13.5" x2="6" y1="13.5" y2="21"/><line x1="18" x2="21" y1="12" y2="15"/><path d="M3.59 3.59A1.99 1.99 0 0 0 3 5v14a2 2 0 0 0 2 2h14c.55 0 1.052-.22 1.41-.59"/><path d="M21 15V5a2 2 0 0 0-2-2H9"/></svg>';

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
  icon.innerHTML = DOWNLOAD_SVG;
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
  icon.innerHTML = COPY_SVG;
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
    icon.innerHTML = success ? CHECK_SVG : COPY_SVG;
    status.textContent = success ? "Copied to clipboard" : "Copy failed. Try again.";
    btn.setAttribute("data-rc-tip", success ? "Copied" : "Copy failed. Try again.");
    timer = setTimeout(() => {
      delete btn.dataset.copyState; icon.innerHTML = COPY_SVG;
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
  const spec = isDir ? { icon: "lucide:folder", class: "text-fg-muted" } : fileIcon(filePath);
  const svg = iconSvg(spec.icon, 12) || iconSvg("lucide:file-text", 12);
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
  const data: NodeStack = { nodes: [root], index: 0, dirty: new Set(), cleanup: [] };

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
        const copy = header.appendChild(makeCopyButton(() => copyCode(code), "Copy code", data.cleanup));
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
      if (spec.tag === "equation-block" && opts.noNestedScroll) {
        el.style.overflowX = "visible";
        el.style.overflowWrap = "anywhere";
      }
      if (spec.tag === "a") {
        el.setAttribute("target", "_blank");
        el.setAttribute("rel", "noopener noreferrer");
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
        const state = data.parser;
        if (current().matches('code[data-streamdown="inline-code"]') && state &&
            state.pending.trim().length === state.fence_start && /^ *`+$/.test(state.pending)) validCodeSpans.add(current());
        closedNodes.add(current()); data.dirty.add(current());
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
      if ((type === Attr.Href || type === Attr.Src) && safeUrl(value, type === Attr.Src) === null) return;
      if (type === Attr.Href && el.tagName === "A") {
        el.setAttribute("href", value);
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
  link.href = new URL("katex/dist/katex.min.css", import.meta.url).href;
  document.head.appendChild(link);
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
    if (!seed.trim()) return;
    host.setAttribute("data-latex", seed);
  } else {
    let extra = "";
    for (const n of host.childNodes) {
      if (n.nodeType === 3) extra += n.textContent ?? "";
    }
    if (extra) seed = seed + extra;
  }
  const tex = seed;
  if (!tex.trim()) return;
  if (host.getAttribute("data-katex-tex") === tex) return;
  host.setAttribute("data-latex", tex);
  host.setAttribute("data-katex-tex", tex);
  // Drop consumed raw text nodes (keep only the rendered span + future input).
  for (const n of [...host.childNodes]) {
    if (n.nodeType === 3) host.removeChild(n);
  }
  // NOTE: no data-katex-done flag — data-katex-tex IS the guard.
  const span = document.createElement("span");
  span.className = "katex-holder";
  host.replaceChildren(span);
  ensureKatexCss();
  try {
    katex.render(tex, span, {
      throwOnError: false,
      displayMode: host.tagName === "EQUATION-BLOCK",
    });
  } catch {
    span.textContent = tex;
  }
}

/** Map a fence language to an hljs id (same rules as the app's CodeBlock). */
function hljsLang(fenceLang: string): string | undefined {
  const l = fenceLang.toLowerCase();
  if (!l) return undefined;
  return (
    languageForPath(`file.${l}`) ??
    (l === "ts" ? "typescript"
    : l === "js" ? "javascript"
    : l === "yml" ? "yaml"
    : l === "shell" || l === "sh" ? "bash"
    : l === "c++" ? "cpp"
    : l === "c#" ? "csharp"
    : l)
  );
}

/**
 * Put highlighted HTML into the fence <code>, adding the gutter when lines
 * carry `<number>:` prefixes (same split as the app's CodeBlock).
 */
function applyCodeHtml(code: HTMLElement, text: string, html: string, noNestedScroll?: boolean) {
  const lines = text.split("\n");
  const hasGutter = lines.some((l) => /^\d+:/.test(l));
  if (!hasGutter) {
    code.innerHTML = html;
    return;
  }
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
    iconSpan.innerHTML = IMAGE_OFF_SVG;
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
    btn.innerHTML = EXPAND_SVG;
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
  for (const el of dirties) {
    if (!host.contains(el)) continue;
    if (el.tagName === "P") decorateCallout(el);
    else if (el.tagName === "IMG") hydrateMarkdownImage(el as HTMLImageElement, host, opts, data.cleanup);
    else if ((el.tagName === "EQUATION-INLINE" || el.tagName === "EQUATION-BLOCK") && opts.math !== false) katexOne(el as HTMLElement);
    else if (el.matches("code[data-hl]") && opts.highlight !== false) {
      const code = el as HTMLElement;
      const text = sourceCode(code);
      // Keep large fences live without repeatedly highlighting their entire
      // growing source at display refresh rate. Completion always flushes.
      const remaining = 120 - (performance.now() - (highlightedAt.get(code) ?? -Infinity));
      if (text.length > 16384 && !closedNodes.has(code) && remaining > 0) {
        data.dirty.add(code); retryIn = Math.min(retryIn, remaining); continue;
      }
      const html = highlightCodeSync(copyCode(code), hljsLang(code.parentElement?.getAttribute("data-language") ?? ""));
      if (html != null) { applyCodeHtml(code, text, html, opts.noNestedScroll); highlightedAt.set(code, performance.now()); }
      else data.dirty.add(el); // The initial async language load retries this set.
    } else if (el.matches('code[data-streamdown="inline-code"]')) {
      unwrapBogusInlineCode(el);
      if (opts.fileIcons !== false && host.contains(el)) iconOne(el as HTMLElement);
    } else if (el.tagName === "TR" && closedNodes.has(el)) {
      normalizeTableRow(el, opts.noNestedScroll);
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
  let fed = "";
  let previousCR = false;
  let sourceLine = "";
  let ended = false;
  let frame = 0;
  let highlightTimer: ReturnType<typeof setTimeout> | undefined;
  let mounted = Boolean(initialHost);
  let lastBasic: boolean | undefined;
  let lastMath: boolean | undefined;
  const isMathEnabled = (props: TarnavMarkdownProps) =>
    typeof props.math === "boolean" ? props.math : !props.mode || props.mode === "full";
  const renderOpts = (): TarnavRendererOptions => {
    const props = getProps();
    return {
      highlight: true,
      fileIcons: true,
      math: isMathEnabled(props),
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
    view.data.parser = p; fed = ""; previousCR = false; sourceLine = ""; ended = false;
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
    if (!p || curBasic !== lastBasic || curMath !== lastMath || !full.startsWith(fed) || (ended && full !== fed)) reset();
    const end = syncFull ? full.length : Math.min(full.length, fed.length + 8192);
    if (end > fed.length) {
      const appended = full.slice(fed.length, end);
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
    fed = full.slice(0, end);
    if (end === full.length && !props.streaming && !ended) {
      parser_end(p!);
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
    if (!props.streaming && !ended && fed.length === 0 && visible() && (props.children || "").length > 0) {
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
