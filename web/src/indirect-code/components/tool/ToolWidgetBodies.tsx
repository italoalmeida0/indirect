import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { CodeBlock, DiffView, stripLinePrefixNotice } from "../CodeBlock";
import { diffStat } from "../../transcript";
import { parseEditResults, synthesizeEditSectionsFromArgs, type FileEditSection } from "../../utils/toolEdits";
import { extractTodoItems, resolveWidgetId } from "../../utils/tools";
import type { ToolPartProps } from "./toolUnitModel";

interface ParsedWidgetLintError {
  phase: string;
  message: string;
  line?: number;
}

interface ParsedWidgetLint {
  id: string;
  ok: boolean;
  skipped: boolean;
  durationMs?: number;
  errors: ParsedWidgetLintError[];
  warnings: string[];
  notes: string[];
  output: string;
}

interface ParsedWidgetListItem {
  id: string;
  size?: string;
  lines?: number;
  placeholder?: string;
  mtime?: string;
}

interface ParsedWidgetList {
  total: number;
  entries: ParsedWidgetListItem[];
}

function isLintReportText(raw: string): boolean {
  const t = (raw || "").trim();
  if (!t) return false;
  return (
    /^lint skipped\b/im.test(t) ||
    /^LINT (?:OK(?:\s*—\s*INTERACTIVE WARNINGS)?|FAILED):/im.test(t) ||
    /^\[(?:compile|audit|render|test|lint|note)\]\s+/im.test(t)
  );
}

function parseWidgetLint(details: any, rawText: string, fallbackId: string): ParsedWidgetLint | null {
  const lintObj = details?.lint;
  if (lintObj && typeof lintObj === "object") {
    const errors: ParsedWidgetLintError[] = Array.isArray(lintObj.errors)
      ? lintObj.errors
          .filter((e: any) => e && typeof e === "object")
          .map((e: any) => ({
            phase: String(e.phase || "lint"),
            message: String(e.message || "").trim(),
            ...(typeof e.line === "number" && e.line > 0 ? { line: e.line } : {}),
          }))
      : [];
    const warnings: string[] = Array.isArray(lintObj.warnings)
      ? lintObj.warnings.map((w: any) => String(w || "").trim()).filter(Boolean)
      : [];
    const notes: string[] = Array.isArray(lintObj.notes)
      ? lintObj.notes.map((n: any) => String(n || "").trim()).filter(Boolean)
      : [];
    const skipped = Boolean(lintObj.skipped);
    const ok = skipped ? true : Boolean(lintObj.ok ?? details?.lint_ok ?? errors.length === 0);
    return {
      id: String(details?.id || fallbackId || "widget"),
      ok,
      skipped,
      ...(typeof lintObj.durationMs === "number" ? { durationMs: lintObj.durationMs } : {}),
      errors,
      warnings,
      notes,
      output: String(lintObj.output || "").trimEnd(),
    };
  }

  const trimmed = (rawText || "").trim();
  if (!trimmed) {
    if (typeof details?.lint_ok === "boolean") {
      return {
        id: String(details?.id || fallbackId || "widget"),
        ok: details.lint_ok,
        skipped: false,
        errors: [],
        warnings: [],
        notes: [],
        output: "",
      };
    }
    return null;
  }

  const lines = trimmed.split(/\r?\n/);
  const errors: ParsedWidgetLintError[] = [];
  const warnings: string[] = [];
  const notes: string[] = [];
  const frameLines: string[] = [];
  let skipped = false;
  let ok: boolean | undefined = typeof details?.lint_ok === "boolean" ? details.lint_ok : undefined;
  let durationMs: number | undefined;
  let parsedId = String(details?.id || fallbackId || "widget");
  let sawStructuredLine = false;
  let inWarnings = false;

  for (const line of lines) {
    const trimmedLine = line.trim();
    const skipMatch = /^lint skipped\b[^:]*(?::\s*(.*))?$/i.exec(trimmedLine);
    if (skipMatch) {
      inWarnings = false;
      skipped = true;
      ok = true;
      sawStructuredLine = true;
      if (skipMatch[1]?.trim()) parsedId = skipMatch[1].trim();
      continue;
    }
    if (/^widget saved but NOT validated$/i.test(trimmedLine)) {
      inWarnings = false;
      sawStructuredLine = true;
      continue;
    }
    if (
      /^DONE:\s+widget\b/i.test(trimmedLine) ||
      /^Mount in your reply with a generative_ui fence\b/i.test(trimmedLine) ||
      /^Fix these functional\/interactive warnings\b/i.test(trimmedLine)
    ) {
      inWarnings = false;
      continue;
    }
    const okMatch = /^LINT OK(?:\s*—\s*INTERACTIVE WARNINGS)?:\s*(\S+)(?:\s*\((\d+)ms\))?/i.exec(trimmedLine);
    if (okMatch) {
      ok = true;
      sawStructuredLine = true;
      inWarnings = /INTERACTIVE WARNINGS/i.test(trimmedLine);
      if (okMatch[1]) parsedId = okMatch[1];
      if (okMatch[2] !== undefined) durationMs = Number(okMatch[2]);
      continue;
    }
    if (/^INTERACTIVE WARNINGS:\s*$/i.test(trimmedLine)) {
      sawStructuredLine = true;
      inWarnings = true;
      continue;
    }
    const failMatch = /^LINT FAILED:\s*(\S+)/i.exec(trimmedLine);
    if (failMatch) {
      inWarnings = false;
      ok = false;
      sawStructuredLine = true;
      if (failMatch[1]) parsedId = failMatch[1];
      continue;
    }
    const noteMatch = /^\[note\]\s*(.+)$/i.exec(line);
    if (noteMatch) {
      inWarnings = false;
      notes.push(noteMatch[1].trim());
      sawStructuredLine = true;
      continue;
    }
    const errMatch = /^\[([a-zA-Z0-9_-]+)\]\s*(?:line\s+(\d+):\s*)?(.+)$/.exec(line);
    if (errMatch) {
      inWarnings = false;
      errors.push({
        phase: errMatch[1].toLowerCase(),
        ...(errMatch[2] ? { line: Number(errMatch[2]) } : {}),
        message: errMatch[3].trim(),
      });
      sawStructuredLine = true;
      continue;
    }
    if (inWarnings) {
      const warnMatch = /^-\s+(.+)$/.exec(trimmedLine);
      if (warnMatch) {
        const msg = warnMatch[1]!.trim();
        if (msg) warnings.push(msg);
        continue;
      }
      if (!trimmedLine) continue;
      inWarnings = false;
    }
    frameLines.push(line);
  }

  if (!sawStructuredLine && ok === undefined) return null;
  const resolvedOk = skipped ? true : ok !== undefined ? ok : errors.length === 0;
  return {
    id: parsedId,
    ok: resolvedOk,
    skipped,
    ...(durationMs !== undefined ? { durationMs } : {}),
    errors,
    warnings,
    notes,
    output: frameLines.join("\n").trimEnd(),
  };
}

function parseWidgetList(rawText: string, details: any): ParsedWidgetList | null {
  if (Array.isArray(details?.widgets)) {
    const entries: ParsedWidgetListItem[] = details.widgets
      .filter((w: any) => w && typeof w === "object")
      .map((w: any) => ({
        id: String(w.id || w.widget_id || "widget"),
        ...(w.size != null ? { size: typeof w.size === "number" ? `${w.size} B` : String(w.size) } : {}),
        ...(typeof w.lines === "number" ? { lines: w.lines } : {}),
        ...(w.placeholder ? { placeholder: String(w.placeholder) } : {}),
        ...(w.mtime ? { mtime: String(w.mtime) } : {}),
      }));
    return {
      total: typeof details.total === "number" ? details.total : entries.length,
      entries,
    };
  }

  const trimmed = (rawText || "").trim();
  if (!trimmed && typeof details?.total !== "number") return null;

  const lines = trimmed ? trimmed.split(/\r?\n/) : [];
  let headerTotal: number | undefined = typeof details?.total === "number" ? details.total : undefined;
  const entries: ParsedWidgetListItem[] = [];
  let sawHeaderOrEmpty = false;

  for (let i = 0; i < lines.length; i++) {
    const ln = lines[i];
    const t = ln.trim();
    if (!t) continue;
    if (i === 0) {
      const hm = /^widgets\s*\((\d+)\s+entr(?:y|ies)\)/i.exec(t);
      if (hm) {
        sawHeaderOrEmpty = true;
        if (headerTotal === undefined) headerTotal = Number(hm[1]);
        continue;
      }
    }
    if (/^\(none\b/i.test(t) || /^no widgets\b/i.test(t)) {
      sawHeaderOrEmpty = true;
      continue;
    }
    const rowMatch = /^([^\s(]+)\s*\((.+)\)\s*$/.exec(t);
    if (!rowMatch) continue;
    const id = rowMatch[1];
    const metaRaw = rowMatch[2];
    const parts: string[] = [];
    let cur = "";
    let inQuotes = false;
    for (let c = 0; c < metaRaw.length; c++) {
      const ch = metaRaw[c];
      if (ch === "\"" && metaRaw[c - 1] !== "\\") {
        inQuotes = !inQuotes;
        cur += ch;
      } else if (ch === "," && !inQuotes) {
        parts.push(cur.trim());
        cur = "";
      } else {
        cur += ch;
      }
    }
    if (cur.trim()) parts.push(cur.trim());

    let size: string | undefined;
    let lineCount: number | undefined;
    let placeholder: string | undefined;
    let mtime: string | undefined;

    for (const p of parts) {
      const lm = /^(\d+)\s+lines?$/i.exec(p);
      if (lm) {
        lineCount = Number(lm[1]);
        continue;
      }
      if (p.startsWith("\"") && p.endsWith("\"") && p.length >= 2) {
        placeholder = p.slice(1, -1).replace(/\\"/g, "\"");
        continue;
      }
      if (/^\d{4}-\d{2}-\d{2}/.test(p)) {
        mtime = p;
        continue;
      }
      if (!size) {
        size = p;
      } else if (!mtime) {
        mtime = p;
      }
    }
    entries.push({ id, size, lines: lineCount, placeholder, mtime });
  }

  if (!sawHeaderOrEmpty && entries.length === 0) return null;
  return {
    total: headerTotal !== undefined ? headerTotal : entries.length,
    entries,
  };
}

function WidgetEditCard(props: { sec: FileEditSection; scrollKey?: string; hideHeader?: boolean }) {
  const [open, setOpen] = createSignal(true);
  const stat = () => diffStat(props.sec.diff);
  const highlightName = () => (props.sec.file.includes(".") ? props.sec.file : `${props.sec.file || "widget"}.tsx`);
  const effectiveOpen = () => (props.hideHeader ? true : open());

  return (
    <div data-edit-widget={props.sec.file || undefined} class="border-b border-border-subtle last:border-b-0">
      <Show when={!props.hideHeader}>
        <button
          type="button"
          ref={press}
          aria-expanded={open()}
          onClick={() => setOpen(!open())}
          class="group/file flex w-full items-center justify-between gap-2 px-3 py-1.5 bg-surface-subtle hover:bg-surface-muted/60 text-xs text-left cursor-pointer transition-colors select-none"
        >
          <div class="flex items-center gap-2 min-w-0 flex-1">
            <Iconify
              icon="iconoven:chevron-right"
              size={12}
              class={`shrink-0 text-fg-muted transition-transform duration-150 ease-out ${open() ? "rotate-90" : ""}`}
            />
            <Iconify icon="iconoven:layout-cards" size={13} class="shrink-0 text-accent" />
            <span class="font-mono font-medium text-fg truncate">{props.sec.file || "widget"}</span>
            <span class="shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary">
              tsx
            </span>
            <Show when={props.sec.status === "error"}>
              <span class="text-2xs px-1.5 py-0.5 rounded-xs bg-danger-subtle text-danger font-mono">
                failed
              </span>
            </Show>
            <Show when={stat().add > 0 || stat().del > 0}>
              <span class="font-mono text-2xs shrink-0 tabular-nums ml-auto">
                <Show when={stat().add > 0}>
                  <span class="text-success">+{stat().add}</span>
                </Show>
                <Show when={stat().add > 0 && stat().del > 0}>
                  <span class="text-fg-muted"> </span>
                </Show>
                <Show when={stat().del > 0}>
                  <span class="text-danger">-{stat().del}</span>
                </Show>
              </span>
            </Show>
          </div>
        </button>
      </Show>
      <Show when={effectiveOpen()}>
        <Show when={props.sec.error}>
          <div class={`px-3 py-2 text-xs text-danger font-mono bg-danger-subtle ${props.hideHeader ? "" : "border-t border-border-subtle"}`}>
            {props.sec.error}
          </div>
        </Show>
        <Show when={props.sec.diff}>
          <div class={props.hideHeader ? "" : "border-t border-border-subtle"}>
            <DiffView text={props.sec.diff} max={60} name={highlightName()} scrollKey={props.scrollKey} embedded />
          </div>
        </Show>
      </Show>
    </div>
  );
}

function WidgetLintFindings(props: { lint: ParsedWidgetLint; scrollKey: string }) {
  return (
    <>
      <Show when={props.lint.errors.length > 0}>
        <ul class="border-b border-border-subtle last:border-b-0 bg-danger-subtle px-3 py-2 space-y-1.5">
          <For each={props.lint.errors}>
            {(err) => (
              <li class="flex items-start gap-2 text-xs leading-snug">
                <span class="shrink-0 rounded-xs border border-border-subtle bg-surface px-1.5 py-px font-mono text-2xs text-danger">
                  {err.phase}
                </span>
                <Show when={err.line && err.line > 0}>
                  <span class="shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary tabular-nums">
                    L{err.line}
                  </span>
                </Show>
                <span class="min-w-0 flex-1 font-mono text-fg break-words">{err.message}</span>
              </li>
            )}
          </For>
        </ul>
      </Show>
      <Show when={props.lint.warnings.length > 0}>
        <ul class="border-b border-border-subtle last:border-b-0 bg-warning-subtle px-3 py-2 space-y-1.5">
          <For each={props.lint.warnings}>
            {(warn) => (
              <li class="flex items-start gap-2 text-xs leading-snug">
                <span class="shrink-0 rounded-xs border border-border-subtle bg-surface px-1.5 py-px font-mono text-2xs text-warning">
                  warning
                </span>
                <span class="min-w-0 flex-1 font-mono text-fg break-words">{warn}</span>
              </li>
            )}
          </For>
        </ul>
      </Show>
      <Show when={(props.lint.output || "").trim().length > 0}>
        <div class="border-b border-border-subtle last:border-b-0 bg-surface">
          <CodeBlock
            embedded
            text={props.lint.output!}
            language={undefined}
            plain
            wrap={false}
            scrollKey={`${props.scrollKey}:lint-frame`}
          />
        </div>
      </Show>
      <Show when={props.lint.notes.length > 0}>
        <ul class="border-b border-border-subtle last:border-b-0 bg-surface-subtle px-3 py-1.5 space-y-1">
          <For each={props.lint.notes}>
            {(note) => (
              <li class="flex items-start gap-1.5 text-xs leading-snug text-fg-secondary">
                <Iconify icon="iconoven:info" size={12} class="mt-0.5 shrink-0 text-fg-muted" />
                <span class="min-w-0 flex-1">{note}</span>
              </li>
            )}
          </For>
        </ul>
      </Show>
    </>
  );
}

/**
 * Bespoke expanded tool bodies for Generative UI widgets (`widget_*`),
 * session task checklists (`todo`), and skill
 * activations (`use_skill`). All inner blocks stay `overflow-visible` /
 * `embedded` so `ToolBody` remains the single scroll surface.
 */
export function ToolWidgetBodies(props: ToolPartProps) {
  const toolName = () => props.m.name();
  const details = () => (props.u.result?.toolDetails as any) || undefined;
  const widgetId = () => resolveWidgetId(props.m.args(), details()) || "widget";

  const parsedLint = createMemo<ParsedWidgetLint | null>(() => {
    const n = toolName();
    if (n !== "widget_lint" && n !== "widget_set" && n !== "widget_edit") return null;
    const raw =
      n === "widget_lint"
        ? String(details()?.display ?? props.m.output() ?? props.m.prog() ?? "")
        : String(props.m.output() || "");
    return parseWidgetLint(details(), raw, widgetId());
  });

  const widgetEditLint = createMemo<ParsedWidgetLint | null>(() => {
    if (toolName() !== "widget_edit") return null;
    const lint = parsedLint();
    if (!lint) return null;
    if (!lint.ok || lint.errors.length > 0 || lint.warnings.length > 0) return lint;
    return null;
  });

  const widgetSetSource = createMemo(() => {
    if (toolName() !== "widget_set") return "";
    const d = details();
    if (d?.deleted || props.m.args().delete) return "";
    if (props.u.result?.isError && !parsedLint()) return "";
    if (typeof d?.display === "string") {
      const cleaned = stripLinePrefixNotice(d.display);
      if (cleaned.trim()) return cleaned;
    }
    const argContent = props.m.args().content;
    if (typeof argContent === "string") {
      const cleaned = stripLinePrefixNotice(argContent);
      if (cleaned.trim()) return cleaned;
    }
    const prog = props.m.prog();
    if (prog) {
      const cleaned = stripLinePrefixNotice(prog);
      if (cleaned.trim()) return cleaned;
    }
    const out = stripLinePrefixNotice(props.m.output() || "");
    if (out.trim() && !isLintReportText(out)) return out;
    return "";
  });

  const widgetReadText = createMemo(() => {
    if (toolName() !== "widget_read" || props.u.result?.isError) return "";
    return stripLinePrefixNotice(String((details()?.display ?? props.m.output()) || props.m.prog() || ""));
  });

  const widgetEditSections = createMemo<FileEditSection[]>(() => {
    if (toolName() !== "widget_edit") return [];
    const d = details();
    const rawOut = String(props.m.output() || "");
    const raw = String(d?.display ?? d?.diff ?? (isLintReportText(rawOut) ? "" : rawOut));
    const parsed = raw.trim() ? parseEditResults(raw, widgetId()) : [];
    if (parsed.length > 0) {
      if (props.u.result?.isError) {
        return parsed.map((sec) =>
          sec.status === "error"
            ? sec
            : {
                ...sec,
                status: "error",
                error: sec.error || sec.diff || "Widget edit failed.",
                diff: sec.error ? sec.diff : "",
              },
        );
      }
      return parsed;
    }
    if (props.u.result?.isError) {
      const errMsg =
        raw.trim() ||
        String(props.m.mergedEnv()?.error || props.m.mergedEnv()?.info || "").trim() ||
        "Widget edit failed.";
      return [
        {
          file: widgetId(),
          status: "error",
          error: errMsg,
          diff: "",
        },
      ];
    }
    return synthesizeEditSectionsFromArgs(props.m.args(), widgetId(), "applied");
  });

  const widgetList = createMemo<ParsedWidgetList | null>(() => {
    if (toolName() !== "widget_list" || props.u.result?.isError) return null;
    const raw = String(details()?.display ?? props.m.output() ?? "");
    return parseWidgetList(raw, details());
  });

  const todoItems = createMemo(() => {
    if (toolName() !== "todo" || props.u.result?.isError) return [];
    return extractTodoItems(props.m.args(), props.m.output(), details());
  });

  return (
    <>
      {/* widget_set */}
      <Show when={toolName() === "widget_set"}>
        <Show
          when={!(props.m.args().delete || details()?.deleted) || Boolean(props.u.result?.isError)}
          fallback={
            <div class="flex items-center gap-2 px-3 py-2 text-xs min-w-0">
              <Iconify icon="iconoven:trash" size={13} class="shrink-0 text-fg-muted" />
              <span class="font-mono font-medium text-fg truncate">{widgetId()}</span>
              <span class="text-fg-muted truncate">Widget removed</span>
            </div>
          }
        >
          <div class="flex flex-wrap items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs">
            <div class="flex items-center gap-1.5 min-w-0">
              <Iconify icon="iconoven:layout-cards" size={13} class="shrink-0 text-accent" />
              <span class="font-mono font-medium text-fg truncate">{widgetId()}</span>
              <span class="shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary">
                tsx
              </span>
              <Show when={props.m.args().src_file}>
                <span class="inline-flex items-center gap-1 truncate font-mono text-2xs text-fg-muted">
                  <Iconify icon="iconoven:arrow-left" size={10} class="shrink-0" />
                  {String(props.m.args().src_file)}
                </span>
              </Show>
            </div>
            <div class="flex items-center gap-2 shrink-0">
              <Show when={Number(details()?.total_lines || 0) > 0}>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {Number(details()?.total_lines)} {Number(details()?.total_lines) === 1 ? "line" : "lines"}
                </span>
              </Show>
              <Show when={props.u.result && parsedLint()}>
                {(lint) => (
                  <Show
                    when={!lint().skipped}
                    fallback={
                      <span class="inline-flex items-center gap-1 rounded-xs border border-border bg-surface-muted px-1.5 py-px font-mono text-2xs text-fg-muted">
                        lint skipped
                      </span>
                    }
                  >
                    <Show
                      when={lint().ok}
                      fallback={
                        <span class="inline-flex items-center gap-1 rounded-xs border border-border-subtle bg-danger-subtle px-1.5 py-px font-mono text-2xs text-danger">
                          <Iconify icon="iconoven:shield-alert" size={11} />
                          lint failed{lint().errors.length > 0 ? ` · ${lint().errors.length}` : ""}
                        </span>
                      }
                    >
                      <Show
                        when={lint().warnings.length === 0}
                        fallback={
                          <span class="inline-flex items-center gap-1 rounded-xs border border-border-subtle bg-warning-subtle px-1.5 py-px font-mono text-2xs text-warning">
                            <Iconify icon="iconoven:alert-circle" size={11} />
                            lint ok · {lint().warnings.length} {lint().warnings.length === 1 ? "warning" : "warnings"}
                            {lint().durationMs !== undefined ? ` · ${lint().durationMs}ms` : ""}
                          </span>
                        }
                      >
                        <span class="inline-flex items-center gap-1 rounded-xs border border-border-subtle bg-success-subtle px-1.5 py-px font-mono text-2xs text-success">
                          <Iconify icon="iconoven:shield-check" size={11} />
                          lint ok{lint().durationMs !== undefined ? ` · ${lint().durationMs}ms` : ""}
                        </span>
                      </Show>
                    </Show>
                  </Show>
                )}
              </Show>
            </div>
          </div>
          <Show when={parsedLint()}>
            {(lint) => <WidgetLintFindings lint={lint()} scrollKey={props.m.key()} />}
          </Show>
          <Show when={props.u.result?.isError && !parsedLint()}>
            <div class="border-b border-border-subtle last:border-b-0 bg-danger-subtle px-3 py-2 text-xs font-mono text-danger whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
              {(props.m.output() || "").trim() ||
                props.m.mergedEnv()?.error ||
                props.m.mergedEnv()?.info ||
                "Widget save failed."}
            </div>
          </Show>
          <Show
            when={widgetSetSource().trim().length > 0}
            fallback={
              <Show when={!props.u.result?.isError}>
                <div class="px-3 py-2 text-xs text-fg-muted">
                  {props.m.args().src_file
                    ? `Imported widget source from ${String(props.m.args().src_file)}`
                    : !props.u.result
                      ? props.active
                        ? "Saving widget…"
                        : "Widget save did not complete."
                      : "Widget saved."}
                </div>
              </Show>
            }
          >
            <CodeBlock
              embedded
              numbered
              follow={() => props.m.open() && props.running}
              text={widgetSetSource()}
              language="tsx"
              wrap={false}
              scrollKey={props.m.key()}
            />
          </Show>
        </Show>
      </Show>

      {/* widget_read */}
      <Show when={toolName() === "widget_read"}>
        <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs">
          <div class="flex items-center gap-1.5 min-w-0">
            <Iconify icon="iconoven:braces" size={13} class="shrink-0 text-fg-muted" />
            <span class="font-mono font-medium text-fg truncate">{widgetId()}</span>
            <span class="shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary">
              tsx
            </span>
          </div>
          <Show when={Number(details()?.total_lines || 0) > 0}>
            <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
              {Number(details()?.total_lines)} {Number(details()?.total_lines) === 1 ? "line" : "lines"}
            </span>
          </Show>
        </div>
        <Show
          when={!props.u.result?.isError}
          fallback={
            <div class="px-3 py-2 text-xs font-mono text-danger bg-danger-subtle whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
              {(props.m.output() || "").trim() ||
                props.m.mergedEnv()?.error ||
                props.m.mergedEnv()?.info ||
                "Failed to read widget."}
            </div>
          }
        >
          <Show
            when={widgetReadText().trim().length > 0}
            fallback={
              <div class="px-3 py-2 text-xs text-fg-muted">
                {!props.u.result
                  ? props.active
                    ? "Reading widget…"
                    : "Widget read did not complete."
                  : "Empty widget source."}
              </div>
            }
          >
            <CodeBlock
              embedded
              numbered
              follow={() => props.m.open() && props.running}
              text={widgetReadText()}
              language="tsx"
              wrap={false}
              scrollKey={props.m.key()}
            />
          </Show>
        </Show>
      </Show>

      {/* widget_edit */}
      <Show when={toolName() === "widget_edit"}>
        <Show when={widgetEditLint()}>
          {(lint) => <WidgetLintFindings lint={lint()} scrollKey={props.m.key()} />}
        </Show>
        <Show
          when={widgetEditSections().length > 0}
          fallback={
            <Show
              when={!props.u.result?.isError}
              fallback={
                <div class="px-3 py-2 text-xs font-mono text-danger bg-danger-subtle whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {(props.m.output() || "").trim() ||
                    props.m.mergedEnv()?.error ||
                    props.m.mergedEnv()?.info ||
                    "Widget edit failed."}
                </div>
              }
            >
              <div class="px-3 py-2 text-xs text-fg-muted">
                {!props.u.result
                  ? props.active
                    ? "Applying widget edit…"
                    : "Widget edit did not complete."
                  : props.m.mergedEnv()?.info || "No changes"}
              </div>
            </Show>
          }
        >
          <For each={widgetEditSections()}>
            {(sec) => (
              <WidgetEditCard
                sec={sec}
                scrollKey={`${props.m.key()}:${sec.file}`}
                hideHeader={widgetEditSections().length === 1 && Boolean(sec.diff || sec.error)}
              />
            )}
          </For>
        </Show>
      </Show>

      {/* widget_lint */}
      <Show when={toolName() === "widget_lint"}>
        <Show
          when={parsedLint()}
          fallback={
            <Show
              when={!props.u.result?.isError}
              fallback={
                <div class="px-3 py-2 text-xs font-mono text-danger bg-danger-subtle whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {(props.m.output() || "").trim() ||
                    props.m.mergedEnv()?.error ||
                    props.m.mergedEnv()?.info ||
                    "Widget lint failed."}
                </div>
              }
            >
              <Show
                when={String(details()?.display || props.m.output() || props.m.prog() || "").trim().length > 0}
                fallback={
                  <div class="px-3 py-2 text-xs text-fg-muted">
                    {!props.u.result
                      ? props.active
                        ? "Linting widget…"
                        : "Widget lint did not complete."
                      : props.m.mergedEnv()?.info || "Lint finished with no output."}
                  </div>
                }
              >
                <CodeBlock
                  embedded
                  follow={() => props.m.open() && props.running}
                  text={String(details()?.display || props.m.output() || props.m.prog() || "")}
                  language={undefined}
                  plain
                  wrap={false}
                  scrollKey={props.m.key()}
                />
              </Show>
            </Show>
          }
        >
          {(lint) => (
            <>
              <div class="flex flex-wrap items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs">
                <div class="flex items-center gap-2 min-w-0">
                  <Show
                    when={!lint().skipped}
                    fallback={<Iconify icon="iconoven:shield" size={14} class="shrink-0 text-fg-muted" />}
                  >
                    <Iconify
                      icon={lint().ok ? "iconoven:shield-check" : "iconoven:shield-alert"}
                      size={14}
                      class={`shrink-0 ${lint().ok ? "text-success" : "text-danger"}`}
                    />
                  </Show>
                  <span class={`font-medium ${lint().skipped ? "text-fg-secondary" : lint().ok ? "text-success" : "text-danger"}`}>
                    {lint().skipped ? "Lint skipped" : lint().ok ? "Lint passed" : "Lint failed"}
                  </span>
                  <span class="font-mono text-fg truncate">{lint().id}</span>
                </div>
                <div class="flex items-center gap-2 shrink-0">
                  <Show when={!lint().ok && lint().errors.length > 0}>
                    <span class="rounded-xs border border-border-subtle bg-danger-subtle px-1.5 py-px font-mono text-2xs text-danger tabular-nums">
                      {lint().errors.length} {lint().errors.length === 1 ? "error" : "errors"}
                    </span>
                  </Show>
                  <Show when={lint().warnings.length > 0}>
                    <span class="rounded-xs border border-border-subtle bg-warning-subtle px-1.5 py-px font-mono text-2xs text-warning tabular-nums">
                      {lint().warnings.length} {lint().warnings.length === 1 ? "warning" : "warnings"}
                    </span>
                  </Show>
                  <Show when={lint().durationMs !== undefined}>
                    <span class="font-mono text-2xs text-fg-muted tabular-nums">{lint().durationMs}ms</span>
                  </Show>
                </div>
              </div>
              <WidgetLintFindings lint={lint()} scrollKey={props.m.key()} />
              <Show when={lint().errors.length === 0 && lint().warnings.length === 0 && !lint().output && lint().notes.length === 0}>
                <div class="px-3 py-2 text-xs text-fg-secondary">
                  {lint().skipped
                    ? "Validation skipped · widget saved."
                    : "Compiled and verified."}
                </div>
              </Show>
              <Show when={typeof props.m.args().test === "string" && String(props.m.args().test).trim().length > 0}>
                <div class="border-t border-border-subtle">
                  <div class="px-3 py-1.5 bg-surface-subtle border-b border-border-subtle font-mono text-2xs text-fg-muted">
                    test module
                  </div>
                  <CodeBlock
                    embedded
                    text={String(props.m.args().test)}
                    language="tsx"
                    wrap={false}
                    scrollKey={`${props.m.key()}:test`}
                  />
                </div>
              </Show>
            </>
          )}
        </Show>
      </Show>

      {/* widget_list */}
      <Show when={toolName() === "widget_list"}>
        <Show
          when={!props.u.result?.isError}
          fallback={
            <div class="px-3 py-2 text-xs font-mono text-danger bg-danger-subtle whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
              {(props.m.output() || "").trim() ||
                props.m.mergedEnv()?.error ||
                props.m.mergedEnv()?.info ||
                "Failed to list widgets."}
            </div>
          }
        >
          <Show
            when={widgetList()}
            fallback={
              <Show
                when={(props.m.output() || props.m.prog() || "").trim().length > 0}
                fallback={
                  <div class="px-3 py-2 text-xs text-fg-muted">
                    {!props.u.result
                      ? props.active
                        ? "Listing widgets…"
                        : "Widget list did not complete."
                      : "No widgets stored in this session."}
                  </div>
                }
              >
                <CodeBlock
                  embedded
                  follow={() => props.m.open() && props.running}
                  text={props.m.output() || props.m.prog() || ""}
                  language={undefined}
                  plain
                  wrap={false}
                  scrollKey={props.m.key()}
                />
              </Show>
            }
          >
            {(wl) => (
              <>
                <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle font-mono text-xs text-fg-muted tabular-nums">
                  widgets · {wl().total} {wl().total === 1 ? "entry" : "entries"}
                </div>
                <Show
                  when={wl().entries.length > 0}
                  fallback={<div class="px-3 py-2 text-xs text-fg-muted">No widgets stored in this session.</div>}
                >
                  <ul class="px-1.5 py-1">
                    <For each={wl().entries}>
                      {(item) => (
                        <li class="flex items-center justify-between gap-2 rounded-inner px-1.5 py-1 hover:bg-surface-muted/60 text-xs transition-colors">
                          <div class="flex items-center gap-1.5 min-w-0 flex-1">
                            <Iconify icon="iconoven:layout-cards" size={13} class="shrink-0 text-accent" />
                            <span class="font-mono font-medium text-fg shrink-0">{item.id}</span>
                            <Show when={item.placeholder}>
                              <span class="truncate text-xs text-fg-muted">· {item.placeholder}</span>
                            </Show>
                          </div>
                          <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
                            {[
                              item.size,
                              item.lines !== undefined ? `${item.lines} ${item.lines === 1 ? "line" : "lines"}` : undefined,
                            ]
                              .filter(Boolean)
                              .join(" · ")}
                            <Show when={item.mtime}>
                              <span class="hidden sm:inline">{" · " + item.mtime}</span>
                            </Show>
                          </span>
                        </li>
                      )}
                    </For>
                  </ul>
                </Show>
              </>
            )}
          </Show>
        </Show>
      </Show>

      {/* todo */}
      <Show when={toolName() === "todo"}>
        {(() => {
          const total = () => todoItems().length;
          const done = () => todoItems().filter((it) => it.status === "completed").length;
          const pct = () => (total() > 0 ? Math.round((done() * 100) / total()) : 0);
          return (
            <>
              <div class="flex items-center justify-between gap-3 border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs">
                <div class="flex items-center gap-2 min-w-0">
                  <Iconify icon="iconoven:list-checks" size={13} class="shrink-0 text-fg-muted" />
                  <span class="font-medium text-fg-secondary">Task plan</span>
                </div>
                <Show when={total() > 0}>
                  <div class="flex items-center gap-2 shrink-0">
                    <div class="h-1.5 w-16 overflow-hidden rounded-pill bg-surface-muted">
                      <div
                        class="h-full rounded-pill bg-success transition-all"
                        style={{ width: `${pct()}%` }}
                      />
                    </div>
                    <span class="font-mono text-2xs text-fg-muted tabular-nums">{pct()}%</span>
                  </div>
                </Show>
              </div>
              <Show when={props.u.result?.isError}>
                <div class="border-b border-border-subtle last:border-b-0 bg-danger-subtle px-3 py-2 text-xs font-mono text-danger whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {(props.m.output() || "").trim() ||
                    props.m.mergedEnv()?.error ||
                    props.m.mergedEnv()?.info ||
                    "Task checklist failed."}
                </div>
              </Show>
              <Show
                when={todoItems().length > 0}
                fallback={
                  <Show when={!props.u.result?.isError}>
                    <div class="px-3 py-2 text-xs text-fg-muted">
                      {!props.u.result
                        ? props.active
                          ? "Updating task checklist…"
                          : "Task checklist update did not complete."
                        : "No tasks in checklist."}
                    </div>
                  </Show>
                }
              >
                <ul class="px-1.5 py-1.5 space-y-0.5">
                  <For each={todoItems()}>
                    {(item) => (
                      <li class="flex items-start gap-2 rounded-inner px-1.5 py-1 text-xs leading-snug">
                        <Iconify
                          icon={
                            item.status === "completed"
                              ? "iconoven:check-circle"
                              : item.status === "in_progress"
                                ? "iconoven:record"
                                : "iconoven:bullet-sign"
                          }
                          size={13}
                          class={`mt-0.5 shrink-0 ${
                            item.status === "completed"
                              ? "text-success"
                              : item.status === "in_progress"
                                ? "text-accent"
                                : "text-fg-muted"
                          }`}
                        />
                        <span
                          class={`min-w-0 flex-1 [overflow-wrap:anywhere] break-words ${
                            item.status === "completed"
                              ? "text-fg-muted line-through"
                              : item.status === "in_progress"
                                ? "font-medium text-fg"
                                : "text-fg-secondary"
                          }`}
                        >
                          {item.text}
                        </span>
                        <Show when={item.status === "in_progress"}>
                          <span class="shrink-0 rounded-xs border border-border-subtle bg-accent-subtle px-1.5 py-px font-mono text-2xs text-accent">
                            active
                          </span>
                        </Show>
                      </li>
                    )}
                  </For>
                </ul>
              </Show>
            </>
          );
        })()}
      </Show>

      {/* use_skill */}
      <Show when={toolName() === "use_skill"}>
        {(() => {
          const once = () => Boolean(props.m.args().once);
          const rawBody = () => (props.m.output() || "").trim();
          return (
            <Show
              when={!props.u.result?.isError}
              fallback={
                <div class="px-3 py-2 text-xs font-mono text-danger bg-danger-subtle whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {rawBody() ||
                    props.m.mergedEnv()?.error ||
                    props.m.mergedEnv()?.info ||
                    "Skill activation failed."}
                </div>
              }
            >
              <div class="flex items-center justify-between gap-2 px-3 py-2 text-xs text-fg-secondary">
                <span>
                  {!props.u.result
                    ? props.active
                      ? "Loading skill…"
                      : "Skill activation did not complete."
                    : once()
                      ? "Active for this turn."
                      : "Active in this session."}
                </span>
              </div>
            </Show>
          );
        })()}
      </Show>
    </>
  );
}
