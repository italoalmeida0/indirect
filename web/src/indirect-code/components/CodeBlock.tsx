import { createEffect, createMemo, createSignal, Index, Show, onCleanup } from "solid-js";
import { useDisclosureActive } from "./Disclosure";
import { escapeHtml, highlightCode, splitHighlightedLines } from "../utils/lang";
import { followTail, recordToolScroll, restoreToolScroll } from "../utils/scrollMemory";

export { ShellCmd } from "./code/ShellCmd";
export { DiffView } from "./code/DiffView";

interface CodeRow {
  lineNum: string;
  lineIndex: number;
  code: string;
  html?: string;
}

/** Skip highlight.js above ~350 KB so huge source files stay 60fps. */
const HIGHLIGHT_MAX_CHARS = 350_000;

export function stripLinePrefixNotice(text: string): string {
  // Tolerate CRLF: daemon hosts on Windows echo file bytes verbatim, so
  // the notice (and every display line) may end with `\r\n`. Without the
  // `\r?`, the notice survives as a stray first line and numbered lines
  // keep a trailing `\r` that leaks into highlight/copy.
  return (text || "").replace(
    /^\[Note: The line prefix "[^"]+" is for line identification only and is not part of the file content\.\]\r?\n?/,
    "",
  );
}

/**
 * Renders code/text with syntax highlighting. When the text carries line
 * numbers (e.g. read/write tools: "<number>:<content>"), or when
 * `showLineNumbers` is enabled (file viewer), the numbers are isolated into
 * a select-none gutter so they do not contaminate syntax highlighting or
 * clipboard copy.
 */
export function CodeBlock(props: {
  text: string;
  language?: string;
  bare?: boolean;
  maxH?: string;
  scrollKey?: string;
  /** Pin to the tail while growing (streaming). Omit for static views. */
  follow?: () => boolean;
  /** false keeps every source line intact (terminal/code); scroll sideways. */
  wrap?: boolean;
  /** Plain text: no syntax highlighting (command output, logs). */
  plain?: boolean;
  /** Embedded in a scrolling tool body: no own cap or scrollbar — the body
   * wrapper is the single scroll surface (avoids nested double scrolls). */
  embedded?: boolean;
  /** Render the daemon's "N:line" numbering as a gutter. Opt-in: only file
   * reads and numbered logs are numbered — in arbitrary output (bash,
   * python, results) a leading "N:" is literal text, not a line number. */
  numbered?: boolean;
  /** Render sequential 1-based line numbers for raw file content (file viewer). */
  showLineNumbers?: boolean;
  /** Highlight a 1-based inclusive line range (e.g. from `#L10-L25`) and scroll into view. */
  highlightLines?: { start: number; end: number };
}) {
  const disclosureActive = useDisclosureActive();
  let containerRef: HTMLDivElement | null = null;
  const [rows, setRows] = createSignal<CodeRow[] | null>(null);
  const [rawHtml, setRawHtml] = createSignal<string | null>(null);

  const clean = createMemo(() => {
    const raw = props.text || "";
    if (props.showLineNumbers) return raw;
    // eslint-disable-next-line no-control-regex -- strip terminal ANSI color sequences
    return stripLinePrefixNotice(raw).replace(/\x1b\[[0-9;]*[a-zA-Z]/g, "");
  });
  // Strip a trailing `\r` per line (CRLF file read on a Windows host):
  // it would otherwise leak into highlight/copy and break gutter parsing.
  const rawLines = createMemo(() => {
    const lines = clean().split("\n").map((l) => (l.endsWith("\r") ? l.slice(0, -1) : l));
    // Avoid a stray empty numbered line after a standard POSIX trailing newline.
    if (props.showLineNumbers && lines.length > 1 && lines[lines.length - 1] === "") {
      lines.pop();
    }
    return lines;
  });
  const hasGutter = createMemo(() =>
    Boolean(props.showLineNumbers) ||
    Boolean(props.numbered && !props.bare && rawLines().some((l) => /^\d+:/.test(l))),
  );

  const gutterWidthClass = createMemo(() => {
    const count = rawLines().length;
    if (count >= 10000) return "min-w-[3.75rem]";
    if (count >= 1000) return "min-w-[3.25rem]";
    return "min-w-[2.5rem]";
  });

  const isLineHighlighted = (lineNumber: number): boolean => {
    const hl = props.highlightLines;
    if (!hl || !Number.isFinite(lineNumber) || lineNumber <= 0) return false;
    const start = Math.min(hl.start, hl.end);
    const end = Math.max(hl.start, hl.end);
    return lineNumber >= start && lineNumber <= end;
  };

  const scrollToHighlightedLine = () => {
    if (!containerRef || !props.highlightLines) return;
    const target = containerRef.querySelector<HTMLElement>('[data-line-highlighted="true"]');
    if (!target) return;
    if (typeof target.scrollIntoView === "function") {
      try {
        target.scrollIntoView({ block: "center", behavior: "smooth" });
      } catch {
        target.scrollIntoView();
      }
    }
  };

  createEffect(() => {
    if (!disclosureActive()) return;
    const text = clean();
    const lang = props.language;
    const skipHighlight = Boolean(props.plain || text.length > HIGHLIGHT_MAX_CHARS);
    let cancelled = false;
    onCleanup(() => { cancelled = true; });

    if (!hasGutter()) {
      void (skipHighlight ? Promise.resolve(escapeHtml(text)) : highlightCode(text, lang))
        .then((h) => {
          if (!cancelled) {
            setRawHtml(h);
            requestAnimationFrame(() => restoreToolScroll(props.scrollKey, containerRef));
          }
        })
        .catch(() => {
          if (!cancelled) {
            setRawHtml(escapeHtml(text));
            requestAnimationFrame(() => restoreToolScroll(props.scrollKey, containerRef));
          }
        });
      return;
    }

    const lines = rawLines();
    const parsed: CodeRow[] = props.showLineNumbers
      ? lines.map((line, i) => ({ lineNum: String(i + 1), lineIndex: i + 1, code: line }))
      : lines.map((line, i) => {
          const m = line.match(/^(\d+):(.*)$/);
          if (m) {
            const num = Number.parseInt(m[1]!, 10);
            return { lineNum: m[1]!, lineIndex: Number.isFinite(num) ? num : i + 1, code: m[2]! };
          }
          return { lineNum: "", lineIndex: i + 1, code: line };
        });

    const cleanCode = parsed.map((p) => p.code).join("\n");
    const skipRowsHighlight = Boolean(props.plain || cleanCode.length > HIGHLIGHT_MAX_CHARS);
    void (skipRowsHighlight ? Promise.resolve(escapeHtml(cleanCode)) : highlightCode(cleanCode, lang))
      .then((h) => {
        if (cancelled) return;
        const htmlLines = splitHighlightedLines(h);
        setRows(
          parsed.map((p, i) => ({
            lineNum: p.lineNum,
            lineIndex: p.lineIndex,
            code: p.code,
            html: htmlLines[i] ?? escapeHtml(p.code),
          })),
        );
        requestAnimationFrame(() => {
          if (props.highlightLines) scrollToHighlightedLine();
          else restoreToolScroll(props.scrollKey, containerRef);
        });
      })
      .catch(() => {
        if (cancelled) return;
        setRows(
          parsed.map((p) => ({
            lineNum: p.lineNum,
            lineIndex: p.lineIndex,
            code: p.code,
            html: escapeHtml(p.code),
          })),
        );
        requestAnimationFrame(() => {
          if (props.highlightLines) scrollToHighlightedLine();
          else restoreToolScroll(props.scrollKey, containerRef);
        });
      });
  });

  // Also scroll into view if highlightLines changes after content is already rendered.
  createEffect(() => {
    const hl = props.highlightLines;
    void rows();
    if (!hl) return;
    requestAnimationFrame(() => scrollToHighlightedLine());
  });

  const rowClass = (highlighted: boolean) =>
    `flex items-start px-2.5 py-0.5 leading-relaxed ${
      props.wrap === false ? "whitespace-pre" : "whitespace-pre-wrap [overflow-wrap:anywhere]"
    } ${
      highlighted
        ? "bg-accent-subtle shadow-[inset_2px_0_0_var(--accent)] text-fg"
        : "hover:bg-surface-muted/60"
    }`;

  return (
    <div
      ref={(el) => {
        containerRef = el;
        if (props.embedded) return;
        if (props.highlightLines) {
          requestAnimationFrame(() => scrollToHighlightedLine());
        } else {
          restoreToolScroll(props.scrollKey, el);
          requestAnimationFrame(() => restoreToolScroll(props.scrollKey, el));
        }
        if (props.follow) onCleanup(followTail(el, props.follow));
      }}
      onScroll={props.embedded ? undefined : (e) => recordToolScroll(props.scrollKey, e.currentTarget)}
      data-code-gutter={hasGutter() ? "true" : undefined}
      class={`font-mono text-xs leading-relaxed text-fg-secondary select-text ${
        props.embedded
          ? "overflow-visible"
          : `overflow-x-auto overflow-y-auto ${props.maxH || "max-h-56"}`
      }`}
    >
      <Show
        when={hasGutter()}
        fallback={
          <pre
            class={
              props.wrap === false
                ? "px-3 py-2 whitespace-pre"
                : "px-3 py-2 whitespace-pre-wrap [overflow-wrap:anywhere] break-words max-w-full"
            }
          >
            <Show
              when={rawHtml() !== null}
              // eslint-disable-next-line solid/no-innerhtml
              fallback={<code class="tok" innerHTML={escapeHtml(clean())} />}
            >
              {/* eslint-disable-next-line solid/no-innerhtml */}
              <code class="tok" innerHTML={rawHtml() || ""} />
            </Show>
          </pre>
        }
      >
        <div class="py-1.5 min-w-full w-fit">
          <Show
            when={rows() !== null}
            fallback={
              <Index each={rawLines()}>
                {(line, idx) => {
                  const parsed = createMemo(() => {
                    const text = line();
                    if (props.showLineNumbers) {
                      return { num: String(idx + 1), lineIndex: idx + 1, content: text };
                    }
                    const m = text.match(/^(\d+):(.*)$/);
                    if (m) {
                      const n = Number.parseInt(m[1]!, 10);
                      return {
                        num: m[1]!,
                        lineIndex: Number.isFinite(n) ? n : idx + 1,
                        content: m[2]!,
                      };
                    }
                    return { num: "", lineIndex: idx + 1, content: text };
                  });
                  const highlighted = createMemo(() => isLineHighlighted(parsed().lineIndex));
                  const contentHtml = createMemo(() => escapeHtml(parsed().content || " "));
                  return (
                    <div
                      data-line-number={parsed().num || undefined}
                      data-line-highlighted={highlighted() ? "true" : undefined}
                      class={rowClass(highlighted())}
                    >
                      <span
                        class={`rc-code-gutter select-none text-right font-mono text-2xs tabular-nums ${gutterWidthClass()} shrink-0 pr-2.5 mr-2.5 ${
                          highlighted() ? "text-accent font-medium" : ""
                        }`}
                      >
                        {parsed().num}
                      </span>
                      {/* eslint-disable-next-line solid/no-innerhtml */}
                      <code class="tok flex-1" innerHTML={contentHtml()} />
                    </div>
                  );
                }}
              </Index>
            }
          >
            <Index each={rows() ?? []}>
              {(r) => {
                const lineNum = createMemo(() => r().lineNum);
                const highlighted = createMemo(() => isLineHighlighted(r().lineIndex));
                const html = createMemo(() => r().html || " ");
                return (
                  <div
                    data-line-number={lineNum() || undefined}
                    data-line-highlighted={highlighted() ? "true" : undefined}
                    class={rowClass(highlighted())}
                  >
                    <span
                      class={`rc-code-gutter select-none text-right font-mono text-2xs tabular-nums ${gutterWidthClass()} shrink-0 pr-2.5 mr-2.5 ${
                        highlighted() ? "text-accent font-medium" : ""
                      }`}
                    >
                      {lineNum()}
                    </span>
                    {/* eslint-disable-next-line solid/no-innerhtml */}
                    <code class="tok flex-1" innerHTML={html()} />
                  </div>
                );
              }}
            </Index>
          </Show>
        </div>
      </Show>
    </div>
  );
}
