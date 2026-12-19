import { For, Show, createMemo, onCleanup } from "solid-js";
import { followTail } from "../../utils/scrollMemory";
import { StreamingMarkdown } from "../StreamingMarkdown";
import { Icon as Iconify } from "../../../components/icon";
import { CodeBlock } from "../CodeBlock";
import { FileIcon } from "../../presentation";
import { extractArrivalSpillInfo, formatSpillBytes, type ArrivalSpillInfo } from "../../utils/contextTools";
import { parseGlobList, parseInspectSymbols, parseInspectTree } from "../../utils/toolTrees";
import { isDaemonBuiltinTool } from "../../utils/tools";
import { isMcpToolName } from "../../utils/mcpTools";
import { bgJobSummary, conciseBgSummary } from "../../transcript";
import type { ToolPartProps } from "./toolUnitModel";

function isHttpUrl(raw: string): boolean {
  try {
    const url = new URL(raw);
    return url.protocol === "http:" || url.protocol === "https:";
  } catch {
    return false;
  }
}

interface ParsedBgJobItem {
  id: string;
  kind: "bash" | "run_code" | "exec_script" | "python";
  status: string;
  label: string;
  exitCode?: number;
}

function normalizeBgKind(raw: unknown): "bash" | "run_code" | "exec_script" | "python" {
  const k = String(raw || "").trim().toLowerCase();
  if (k === "run_code" || k === "javascript" || k === "js") return "run_code";
  if (k === "exec_script") return "exec_script";
  if (k === "python" || k === "py") return "python";
  return "bash";
}

function parseBgListJobs(rawText: string, details: any): { jobs: ParsedBgJobItem[] } | null {
  const fromObjArray = (arr: unknown[]): { jobs: ParsedBgJobItem[] } => ({
    jobs: arr
      .filter((it): it is Record<string, any> => Boolean(it && typeof it === "object"))
      .map((it, idx) => ({
        id: String(it.id ?? it.job_id ?? idx + 1),
        kind: normalizeBgKind(it.kind),
        status: String(it.status || "running").toLowerCase(),
        label: String(it.label ?? it.command ?? it.code ?? it.id ?? it.job_id ?? "Background task").trim(),
        ...(typeof it.exit_code === "number"
          ? { exitCode: it.exit_code }
          : typeof it.exitCode === "number"
            ? { exitCode: it.exitCode }
            : {}),
      })),
  });

  if (Array.isArray(details?.jobs)) return fromObjArray(details.jobs);
  if (Array.isArray(details?.tasks)) return fromObjArray(details.tasks);

  const trimmed = (rawText || "").trim();
  if (!trimmed) return null;
  if (/^(?:\(none\b|no (?:active |running )?background\b)/i.test(trimmed)) {
    return { jobs: [] };
  }
  if (trimmed.startsWith("[") || trimmed.startsWith("{")) {
    try {
      const parsed = JSON.parse(trimmed);
      if (Array.isArray(parsed)) return fromObjArray(parsed);
      if (parsed && typeof parsed === "object") {
        if (Array.isArray(parsed.jobs)) return fromObjArray(parsed.jobs);
        if (Array.isArray(parsed.tasks)) return fromObjArray(parsed.tasks);
      }
    } catch {
      // fall through to line parser
    }
  }

  const lines = trimmed.split(/\r?\n/).map((l) => l.trim()).filter(Boolean);
  const jobs: ParsedBgJobItem[] = [];
  let sawHeader = false;
  for (let i = 0; i < lines.length; i++) {
    const ln = lines[i];
    if (i === 0 && /^(?:background (?:jobs|tasks)|jobs|tasks)\b/i.test(ln)) {
      sawHeader = true;
      continue;
    }
    if (/^\(none\b/i.test(ln)) {
      sawHeader = true;
      continue;
    }
    const bracketMatch = /^(?:[-*•]\s*)?\[([a-z_-]+)\]\s*(\S+)(?:\s*\((bash|run_code|exec_script|python)\))?(?:\s*[—:-]\s*(.+))?$/i.exec(ln);
    if (bracketMatch) {
      jobs.push({
        status: bracketMatch[1].toLowerCase(),
        id: bracketMatch[2],
        kind: normalizeBgKind(bracketMatch[3]),
        label: (bracketMatch[4] || bracketMatch[2]).trim(),
      });
      continue;
    }
    const parenMatch = /^(?:[-*•]\s*)?(\S+)\s*\(([^)]+)\)(?:\s*[:—-]\s*(.+))?$/.exec(ln);
    if (parenMatch) {
      const meta = parenMatch[2].split(",").map((s) => s.trim());
      const kindPart = meta.find((m) => /^(?:bash|run_code|exec_script|python)$/i.test(m));
      const statusPart = meta.find((m) => /^(?:running|completed|done|failed|exited|cancelled|canceled|stopped)$/i.test(m));
      const exitMatch = meta.map((m) => /^exit\s+(-?\d+)$/i.exec(m)).find(Boolean);
      if (statusPart || kindPart) {
        jobs.push({
          id: parenMatch[1],
          kind: normalizeBgKind(kindPart),
          status: (statusPart || "running").toLowerCase(),
          label: (parenMatch[3] || parenMatch[1]).trim(),
          ...(exitMatch ? { exitCode: Number(exitMatch[1]) } : {}),
        });
        continue;
      }
    }
    return null;
  }
  if (!sawHeader && jobs.length === 0) return null;
  return { jobs };
}

function looksLikeJsonPayload(raw: string): boolean {
  const t = (raw || "").trim();
  if (!(t.startsWith("{") && t.endsWith("}")) && !(t.startsWith("[") && t.endsWith("]"))) return false;
  try {
    JSON.parse(t);
    return true;
  } catch {
    return false;
  }
}

function flagBadge(flag: string) {
  if (!flag || flag === "•") return null;
  const color =
    flag === "M"
      ? "bg-warning-subtle text-warning"
      : flag === "A"
        ? "bg-success-subtle text-success"
        : flag === "D" || flag === "R"
          ? "bg-danger-subtle text-danger"
          : "bg-surface-muted text-fg-secondary";
  return (
    <span class={`shrink-0 rounded px-1 py-px font-mono text-2xs ${color}`}>{flag}</span>
  );
}

const BG_AWAIT_JOB_TRAILER_RE =
  /(?:\r?\n)*\[job\s+[^\]]+—\s*call bg_check\([^\]]+\]\s*$/i;

function cleanBgAwaitPreviewBody(raw: string): string {
  return (raw || "")
    .replace(BG_AWAIT_JOB_TRAILER_RE, "")
    .replace(/(?:\r?\n)*--- \[\d+ earlier lines omitted[^\]]*\] ---(?:\r?\n)*/gi, "\n…\n")
    .replace(/(?:\r?\n)*--- \[(?:middle|tail):[^\]]+\] ---(?:\r?\n)*/g, "\n…\n")
    .replace(/(?:\r?\n)*(?:…|\.\.\.) \(\d+ more diagnostic span(?:\(s\)|s?) in saved file\)(?:\r?\n)*/gi, "\n")
    .replace(/\n{3,}/g, "\n\n")
    .trimEnd();
}

export function ArrivalSpillBanner(props: { spill: ArrivalSpillInfo }) {
  const isJsonArray = () => props.spill.jsonArrayElements !== undefined;
  const jsonArrayLabel = () => {
    const count = props.spill.jsonArrayElements;
    if (count === undefined) return "";
    const parts = [
      "JSON array",
      `${count.toLocaleString("en-US")} ${count === 1 ? "item" : "items"}`,
    ];
    const bytesLabel = formatSpillBytes(props.spill.bytes);
    if (bytesLabel) parts.push(bytesLabel);
    parts.push("structural preview");
    return parts.join(" · ");
  };
  const sizeBadge = () => {
    const parts: string[] = [];
    if (props.spill.lines !== undefined) {
      parts.push(`${props.spill.lines.toLocaleString("en-US")} ${props.spill.lines === 1 ? "line" : "lines"}`);
    }
    const bytesLabel = formatSpillBytes(props.spill.bytes);
    if (bytesLabel) parts.push(bytesLabel);
    return parts.join(" · ");
  };

  return (
    <div
      data-arrival-spill
      data-arrival-spill-kind={isJsonArray() ? "json-array" : "text"}
      class="bg-accent-subtle border-b border-border-subtle px-3 py-1.5 text-xs flex items-center justify-between gap-2 flex-wrap"
    >
      <div class="flex items-center gap-1.5 min-w-0">
        <Iconify
          icon={isJsonArray() ? "lucide:brackets" : "lucide:hard-drive-download"}
          size={13}
          class="shrink-0 text-accent"
        />
        <span class="text-fg-secondary truncate tabular-nums">
          {isJsonArray() ? jsonArrayLabel() : "Large output · full log saved"}
        </span>
      </div>
      <Show when={!isJsonArray() && sizeBadge()}>
        <span class="ml-auto shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums">
          {sizeBadge()}
        </span>
      </Show>
      <Show when={isJsonArray() && props.spill.fileName}>
        <span class="ml-auto shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted">
          full log saved
        </span>
      </Show>
    </div>
  );
}

export function ToolSearchBodies(props: ToolPartProps) {
  const inspectSymbols = createMemo(() => {
    if (props.m.name() !== "inspect" || props.u.result?.isError) return null;
    return parseInspectSymbols(props.m.terminal().output || props.m.output() || "", props.m.mergedEnv());
  });
  const inspectTree = createMemo(() => {
    if (props.m.name() !== "inspect" || props.u.result?.isError || inspectSymbols()) return null;
    return parseInspectTree(props.m.terminal().output || props.m.output() || "", props.m.mergedEnv());
  });
  const globList = createMemo(() => {
    if (props.m.name() !== "glob" || props.u.result?.isError) return null;
    return parseGlobList(props.m.output() || "");
  });
  const bgListParsed = createMemo(() => {
    if (props.m.name() !== "bg_list" || props.u.result?.isError) return null;
    return parseBgListJobs(props.m.output() || "", props.u.result?.toolDetails);
  });
  return (
<>
        <Show when={props.m.name() === "search"}>
          {(() => {
            const searchOut = () => props.m.terminal().output || props.m.output() || props.m.prog() || "";
            return (
              <>
                <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle text-xs text-fg-muted font-mono flex flex-wrap items-center gap-1.5">
                  <span class="text-fg">/{String(props.m.args().pattern || "")}/</span>
                  <span class="rounded-xs border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary">regex</span>
                  {props.m.args().path && String(props.m.args().path) !== "." ? <span>in {String(props.m.args().path)}</span> : null}
                  {props.m.args().only_matching ? <span class="rounded-xs border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary">only-matching</span> : null}
                  {props.m.args().count ? <span class="rounded-xs border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary">count</span> : null}
                  {props.m.args().files_only ? <span class="rounded-xs border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary">files-only</span> : null}
                </div>
                <Show
                  when={!props.u.result?.isError}
                  fallback={
                    <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {searchOut().trim() || String(props.m.mergedEnv()?.error || "Search failed.")}
                    </div>
                  }
                >
                  <Show
                    when={searchOut().trim().length > 0}
                    fallback={
                      <div class="px-3 py-2 text-xs text-fg-muted">
                        {!props.u.result
                          ? props.active
                            ? "Searching…"
                            : "Search did not complete."
                          : "No matches found."}
                      </div>
                    }
                  >
                    <CodeBlock embedded follow={() => props.m.open() && props.running} text={searchOut()} language={undefined} plain wrap={false} scrollKey={props.m.key()} />
                  </Show>
                </Show>
              </>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "inspect"}>
          {(() => {
            const inspectOut = () => props.m.terminal().output || props.m.output() || props.m.prog() || "";
            return (
              <Show
                when={!props.u.result?.isError}
                fallback={
                  <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                    {inspectOut().trim() || String(props.m.mergedEnv()?.error || "Failed to inspect directory.")}
                  </div>
                }
              >
                <Show
                  when={inspectOut().trim().length > 0}
                  fallback={
                    <div class="px-3 py-2 text-xs text-fg-muted">
                      {!props.u.result
                        ? props.active
                          ? "Listing…"
                          : "Directory listing did not complete."
                        : "Empty directory."}
                    </div>
                  }
                >
                  <Show
                    when={inspectSymbols()}
                    fallback={
                      <Show
                        when={inspectTree()}
                        fallback={
                          <CodeBlock embedded follow={() => props.m.open() && props.running} text={inspectOut()} language={undefined} plain wrap={false} scrollKey={props.m.key()} />
                        }
                      >
                        {(t) => (
                          <>
                            <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle font-mono text-xs text-fg-muted tabular-nums">
                              {t().scope && t().scope !== "./" ? t().scope : "workspace"} · {t().count} {t().count === 1 ? "entry" : "entries"}
                              {t().capped ? ` (capped at ${t().capped})` : ""}
                            </div>
                            <Show
                              when={t().entries.length > 0}
                              fallback={<div class="px-3 py-2 text-xs text-fg-muted">Empty directory.</div>}
                            >
                              <ul class="px-1.5 py-1">
                                <For each={t().entries}>
                                  {(e) => (
                                    <li class="flex items-center gap-1.5 rounded-inner px-1.5 py-[3px] hover:bg-surface-muted/60 text-xs transition-colors">
                                      <span style={{ "padding-left": `${e.depth * 14}px` }} class="flex min-w-0 flex-1 items-center gap-1.5">
                                        <Show
                                          when={e.isDir}
                                          fallback={<FileIcon path={e.name} size={13} />}
                                        >
                                          <Iconify icon="lucide:folder" size={13} class="shrink-0 text-fg-muted" />
                                        </Show>
                                        <span class="truncate font-mono text-fg">
                                          {e.name}
                                          {e.isDir ? "/" : ""}
                                        </span>
                                      </span>
                                      {flagBadge(e.flag)}
                                      <Show when={e.flag === "•"}>
                                        <span class="h-1 w-1 shrink-0 rounded-full bg-fg-muted" />
                                      </Show>
                                      <Show when={e.size}>
                                        <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
                                          {e.size}
                                          {e.lines !== undefined ? ` · ${e.lines} ${e.lines === 1 ? "line" : "lines"}` : ""}
                                          <Show when={e.mtime}>
                                            <span class="hidden sm:inline">{" · " + e.mtime}</span>
                                          </Show>
                                        </span>
                                      </Show>
                                    </li>
                                  )}
                                </For>
                              </ul>
                            </Show>
                          </>
                        )}
                      </Show>
                    }
                  >
                    {(outline) => (
                      <div data-inspect-symbols class="min-w-full">
                        <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle flex items-center justify-between gap-2 font-mono text-xs text-fg-muted tabular-nums">
                          <span>
                            {outline().mode === "dir"
                              ? `${outline().fileCount} ${outline().fileCount === 1 ? "file" : "files"} · ${outline().totalSymbols} ${outline().totalSymbols === 1 ? "symbol" : "symbols"}`
                              : `${outline().totalSymbols} ${outline().totalSymbols === 1 ? "symbol" : "symbols"}`}
                          </span>
                          <Show when={outline().truncated}>
                            <span class="rounded-xs border border-border bg-surface px-1.5 py-px text-2xs text-fg-secondary">
                              truncated
                            </span>
                          </Show>
                        </div>
                        <Show
                          when={outline().files.length > 0}
                          fallback={
                            <div class="px-3 py-2 text-xs text-fg-muted">
                              {outline().emptyNote || "No symbol-supported files matched."}
                            </div>
                          }
                        >
                          <div class="divide-y divide-border-subtle">
                            <For each={outline().files}>
                              {(file) => (
                                <div data-inspect-symbol-file={file.path} class="py-1">
                                  <div class="px-3 py-1 flex items-center justify-between gap-2 text-xs">
                                    <span class="flex items-center gap-1.5 min-w-0">
                                      <FileIcon path={file.path} size={13} />
                                      <span class="font-mono font-medium text-fg truncate">{file.path}</span>
                                    </span>
                                    <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">
                                      {file.size ? `${file.size} · ` : ""}
                                      {file.lines !== undefined ? `${file.lines} ${file.lines === 1 ? "line" : "lines"}` : ""}
                                      {!file.unsupportedExt
                                        ? `${file.lines !== undefined ? " · " : ""}${file.symbolCount} ${file.symbolCount === 1 ? "symbol" : "symbols"}`
                                        : ""}
                                    </span>
                                  </div>
                                  <Show
                                    when={!file.unsupportedExt}
                                    fallback={
                                      <div class="px-3 pb-1 text-2xs text-fg-muted">
                                        Symbol outline not supported for {file.unsupportedExt}.
                                      </div>
                                    }
                                  >
                                    <Show
                                      when={file.symbols.length > 0}
                                      fallback={
                                        <div class="px-3 pb-1 text-2xs text-fg-muted">
                                          No top-level symbols found.
                                        </div>
                                      }
                                    >
                                      <ul class="px-2 pb-1 space-y-0.5">
                                        <For each={file.symbols}>
                                          {(sym) => (
                                            <li class="flex items-center gap-2 rounded-inner px-1.5 py-[2px] hover:bg-surface-muted/60 text-xs transition-colors">
                                              <span class="shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums">
                                                {sym.endLine ? `L${sym.startLine}–${sym.endLine}` : `L${sym.startLine}`}
                                              </span>
                                              <span class="font-mono text-xs text-fg truncate">{sym.label}</span>
                                            </li>
                                          )}
                                        </For>
                                      </ul>
                                    </Show>
                                  </Show>
                                </div>
                              )}
                            </For>
                          </div>
                        </Show>
                        <Show when={outline().truncationNote}>
                          {(note) => (
                            <p class="border-t border-border-subtle px-3 py-1.5 text-2xs text-fg-muted">
                              {note()}
                            </p>
                          )}
                        </Show>
                      </div>
                    )}
                  </Show>
                </Show>
              </Show>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "glob"}>
          {(() => {
            const globOut = () => props.m.output() || props.m.prog() || "";
            return (
              <Show
                when={!props.u.result?.isError}
                fallback={
                  <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                    {globOut().trim() || String(props.m.mergedEnv()?.error || "Glob search failed.")}
                  </div>
                }
              >
                <Show
                  when={globOut().trim().length > 0}
                  fallback={
                    <div class="px-3 py-2 text-xs text-fg-muted">
                      {!props.u.result
                        ? props.active
                          ? "Finding files…"
                          : "File search did not complete."
                        : "No files matched the pattern."}
                    </div>
                  }
                >
                  <Show
                    when={globList()}
                    fallback={
                      <CodeBlock embedded follow={() => props.m.open() && props.running} text={globOut()} language={undefined} plain wrap={false} scrollKey={props.m.key()} />
                    }
                  >
                    {(g) => (
                      <Show
                        when={!g().none}
                        fallback={<div class="px-3 py-2 text-xs text-fg-muted">No files matched the pattern.</div>}
                      >
                        <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle font-mono text-xs text-fg-muted tabular-nums">
                          {g().files.length} {g().files.length === 1 ? "file" : "files"}
                        </div>
                        <ul ref={(el) => onCleanup(followTail(el, () => props.m.open() && props.running))} class="px-1.5 py-1">
                          <For each={g().files}>
                            {(f) => (
                              <li class="flex items-center gap-1.5 rounded-inner px-1.5 py-[3px] hover:bg-surface-muted/60 text-xs transition-colors">
                                <Show when={f.endsWith("/")} fallback={<FileIcon path={f} size={13} />}>
                                  <Iconify icon="lucide:folder" size={13} class="shrink-0 text-fg-muted" />
                                </Show>
                                <span class="truncate font-mono text-fg">{f}</span>
                              </li>
                            )}
                          </For>
                        </ul>
                        <Show when={g().truncated}>
                          <p class="px-3 pb-2 text-2xs text-fg-muted">
                            {g().timedOut
                              ? `Timed out after 90s · showing ${g().files.length} partial ${g().files.length === 1 ? "match" : "matches"}`
                              : `Showing first ${g().files.length} ${g().files.length === 1 ? "match" : "matches"}`}
                          </p>
                        </Show>
                      </Show>
                    )}
                  </Show>
                </Show>
              </Show>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "search_web"}>
          {(() => {
            const webResults = () => props.m.webDetails()?.results || [];
            const webOut = () => props.m.terminal().output || props.m.output() || props.m.prog() || "";
            const queryStr = () => String(props.m.args().query || props.m.webDetails()?.query || "").trim();
            return (
              <>
                <Show when={queryStr().length > 0}>
                  <div class="px-3 pt-2 pb-1.5 text-xs text-fg-muted">
                    <span class="font-mono text-fg">“{queryStr()}”</span>
                    <Show when={props.m.webDetails()?.cached}><span class="ml-1.5 rounded-xs border border-border bg-surface-muted px-1.5 py-px text-2xs text-fg-secondary">cached</span></Show>
                  </div>
                </Show>
                <Show
                  when={!props.u.result?.isError}
                  fallback={
                    <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {webOut().trim() || String(props.m.mergedEnv()?.error || "Web search failed.")}
                    </div>
                  }
                >
                  <Show
                    when={webResults().length > 0}
                    fallback={
                      <Show
                        when={webOut().trim().length > 0}
                        fallback={
                          <div class="px-3 py-2 text-xs text-fg-muted">
                            {!props.u.result
                              ? props.active
                                ? "Searching the web…"
                                : "Web search did not complete."
                              : "No results found."}
                          </div>
                        }
                      >
                        <CodeBlock embedded follow={() => props.m.open() && props.running} text={webOut()} language={undefined} plain wrap={false} scrollKey={`${props.m.key()}:results`} />
                      </Show>
                    }
                  >
                    <ol class="px-3 pb-2 space-y-1.5">
                      <For each={webResults().slice(0, 10)}>{(r: any, i: () => number) => {
                        const resultUrl = String(r.url || "");
                        const resultLabel = String(r.title || r.url || "");
                        return (
                          <li class="group rounded-inner border border-border bg-surface px-2.5 py-1.5 transition-colors hover:border-border-strong">
                            <Show
                              when={isHttpUrl(resultUrl)}
                              fallback={
                                <span class="flex items-baseline gap-1.5 text-xs leading-snug">
                                  <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">{i() + 1}.</span>
                                  <span class="font-medium text-fg line-clamp-1">{resultLabel}</span>
                                </span>
                              }
                            >
                              <a
                                href={resultUrl}
                                target="_blank"
                                rel="noopener noreferrer"
                                class="flex items-baseline gap-1.5 text-xs leading-snug"
                              >
                                <span class="shrink-0 font-mono text-2xs text-fg-muted tabular-nums">{i() + 1}.</span>
                                <span class="font-medium text-fg group-hover:text-accent group-hover:underline line-clamp-1">{resultLabel}</span>
                              </a>
                            </Show>
                            <div class="mt-0.5 truncate font-mono text-2xs text-fg-muted">{resultUrl}</div>
                            <Show when={r.snippet}><p class="mt-0.5 text-xs leading-snug text-fg-secondary line-clamp-2">{String(r.snippet)}</p></Show>
                          </li>
                        );
                      }}</For>
                    </ol>
                    <Show when={webResults().length > 10}>
                      <p class="px-3 pb-2 text-2xs text-fg-muted">+{webResults().length - 10} more matches</p>
                    </Show>
                  </Show>
                </Show>
              </>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "fetch_url"}>
          {(() => {
            const fd = () => props.m.fetchDetails();
            const targetUrl = () => String(fd()?.url || props.m.args().url || "");
            const hostLabel = () => String(fd()?.host || "");
            const badgeChar = () =>
              (
                hostLabel().replace(/^www\./i, "") ||
                targetUrl().replace(/^https?:\/\/(?:www\.)?/i, "") ||
                "?"
              )
                .slice(0, 1)
                .toUpperCase();
            const titleLabel = () => String(fd()?.title || hostLabel() || targetUrl() || "Fetched page");
            const articleMd = () => extractArrivalSpillInfo(String(fd()?.content || "")).cleanBody.trim();
            const rawFetchText = () => (props.m.terminal().output || props.m.output() || props.m.prog() || "").trim();
            return (
              <Show
                when={Boolean(props.u.result) || rawFetchText().length > 0 || props.m.spill().spilled}
                fallback={
                  <div class="px-3 py-2 text-xs text-fg-muted">
                    {props.active
                      ? `Fetching ${String(props.m.args().url || "URL")}…`
                      : `Fetch did not complete${props.m.args().url ? ` (${String(props.m.args().url)})` : "."}`}
                  </div>
                }
              >
                <Show when={props.m.spill().spilled}>
                  <ArrivalSpillBanner spill={props.m.spill()} />
                </Show>
                <div class="px-3 pt-2">
                  <Show
                    when={isHttpUrl(targetUrl())}
                    fallback={
                      <span class="flex items-center gap-2 rounded-inner border border-border bg-surface px-2.5 py-2">
                        <span class="inline-flex shrink-0 items-center justify-center rounded-xs border border-border-subtle bg-accent-subtle px-1.5 py-0.5 font-mono text-2xs font-medium text-accent">
                          {badgeChar()}
                        </span>
                        <span class="min-w-0">
                          <span class="block truncate text-xs font-medium text-fg">{titleLabel()}</span>
                          <Show when={hostLabel()}>
                            <span class="block truncate font-mono text-2xs text-fg-muted">{hostLabel()}</span>
                          </Show>
                        </span>
                      </span>
                    }
                  >
                    <a
                      href={targetUrl()}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="flex items-center gap-2 rounded-inner border border-border bg-surface px-2.5 py-2 transition-colors hover:border-border-strong"
                    >
                      <span class="inline-flex shrink-0 items-center justify-center rounded-xs border border-border-subtle bg-accent-subtle px-1.5 py-0.5 font-mono text-2xs font-medium text-accent">
                        {badgeChar()}
                      </span>
                      <span class="min-w-0">
                        <span class="block truncate text-xs font-medium text-fg">{titleLabel()}</span>
                        <Show when={hostLabel()}>
                          <span class="block truncate font-mono text-2xs text-fg-muted">{hostLabel()}</span>
                        </Show>
                      </span>
                      <Iconify icon="lucide:external-link" size={12} class="ml-auto shrink-0 text-fg-muted" />
                    </a>
                  </Show>
                </div>
                <Show
                  when={!props.u.result?.isError}
                  fallback={
                    <div class="border-t border-border-subtle mt-2 px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere]">
                      {rawFetchText() || String(props.m.mergedEnv()?.error || "Failed to fetch URL.")}
                    </div>
                  }
                >
                  <Show
                    when={articleMd().length > 0}
                    fallback={
                      <Show
                        when={rawFetchText().length > 0}
                        fallback={
                          <div class="border-t border-border-subtle mt-2 px-3 py-2 text-xs text-fg-muted">
                            Empty response body.
                          </div>
                        }
                      >
                        <div class="border-t border-border-subtle mt-2">
                          <CodeBlock embedded follow={() => props.m.open() && props.running} text={rawFetchText()} language="markdown" plain wrap={false} scrollKey={`${props.m.key()}:content`} />
                        </div>
                      </Show>
                    }
                  >
                    <div class="px-3 py-2 text-xs leading-relaxed text-fg article-body rc-markdown min-w-0 max-w-full [overflow-wrap:anywhere] break-words">
                      <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">{articleMd()}</StreamingMarkdown>
                    </div>
                  </Show>
                </Show>
              </Show>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "bg_check" || props.m.name() === "bg_tail"}>
          {(() => {
            const bgEnv = () => props.m.mergedEnv();
            const bgJobId = () =>
              String(
                props.m.args().job_id ||
                  props.m.args().id ||
                  (props.u.result?.toolDetails as any)?.background_job_id ||
                  "",
              ).trim();
            const bgLinkedJob = () =>
              bgJobId() ? props.ctx.backgroundJobs?.().find((j) => j.id === bgJobId()) : undefined;
            const bgSummary = () =>
              conciseBgSummary(bgEnv()?.summary ?? (props.u.result?.toolDetails as any)?.summary) ||
              bgJobSummary(bgLinkedJob());
            const bgCmd = () => String(bgEnv()?.command || bgLinkedJob()?.command || "").trim();
            const bgKind = () => String(bgEnv()?.kind || bgLinkedJob()?.kind || "");
            const bgStatus = () => String(bgEnv()?.status || "");
            const bgLog = () => props.m.output() || props.m.prog() || "";
            return (
              <>
                <Show
                  when={bgCmd().length > 0}
                  fallback={
                    <Show when={bgSummary() || props.m.args().job_id || bgStatus()}>
                      <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs">
                        <span class={`${bgSummary() ? "font-medium" : "font-mono"} text-fg-secondary truncate`}>
                          {bgSummary() || String(props.m.args().job_id || "background task")}
                        </span>
                        <Show when={bgStatus()}>
                          <span class="shrink-0 rounded-xs border border-border bg-surface-muted px-1.5 py-px font-mono text-2xs text-fg-secondary">
                            {bgStatus()}
                          </span>
                        </Show>
                      </div>
                    </Show>
                  }
                >
                  <Show when={bgSummary() && bgSummary() !== bgCmd()}>
                    <div
                      data-bg-check-summary
                      class="border-b border-border-subtle bg-surface-subtle px-3 py-1.5 text-xs font-medium text-fg-secondary truncate"
                    >
                      {bgSummary()}
                    </div>
                  </Show>
                  <div class="border-b border-border-subtle bg-surface">
                    <CodeBlock
                      embedded
                      text={bgCmd()}
                      language={bgKind() === "run_code" || bgKind() === "exec_script" ? "javascript" : bgKind() === "python" ? "python" : "bash"}
                      wrap={false}
                      scrollKey={`${props.m.key()}:cmd`}
                    />
                  </div>
                </Show>
                <Show
                  when={!props.u.result?.isError}
                  fallback={
                    <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {bgLog().trim() || String(bgEnv()?.error || "Failed to read background task.")}
                    </div>
                  }
                >
                  <Show
                    when={bgLog().trim().length > 0}
                    fallback={
                      <div class="px-3 py-2 text-xs text-fg-muted">
                        {String(bgEnv()?.info || "") ||
                          (!props.u.result
                            ? props.active
                              ? "Reading background task…"
                              : "Background check did not complete."
                            : "No log output yet.")}
                      </div>
                    }
                  >
                    <CodeBlock embedded numbered follow={() => props.m.open() && props.running} text={bgLog()} language={undefined} plain wrap={false} scrollKey={props.m.key()} />
                  </Show>
                </Show>
              </>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "bg_list"}>
          {(() => {
            const bgListRaw = () => props.m.output() || props.m.prog() || "";
            return (
              <Show
                when={!props.u.result?.isError}
                fallback={
                  <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                    {bgListRaw().trim() || String(props.m.mergedEnv()?.error || "Failed to list background jobs.")}
                  </div>
                }
              >
                <Show
                  when={bgListParsed()}
                  fallback={
                    <Show
                      when={bgListRaw().trim().length > 0}
                      fallback={
                        <div class="px-3 py-2 text-xs text-fg-muted">
                          {!props.u.result
                            ? props.active
                              ? "Checking background jobs…"
                              : "Background job check did not complete."
                            : "No background jobs in this session."}
                        </div>
                      }
                    >
                      <CodeBlock
                        embedded
                        follow={() => props.m.open() && props.running}
                        text={bgListRaw()}
                        language={undefined}
                        plain
                        wrap={false}
                        scrollKey={props.m.key()}
                      />
                    </Show>
                  }
                >
                {(list) => (
                  <>
                    <div class="px-3 py-1.5 border-b border-border-subtle bg-surface-subtle font-mono text-xs text-fg-muted tabular-nums">
                      background jobs · {list().jobs.length} {list().jobs.length === 1 ? "job" : "jobs"}
                    </div>
                    <Show
                      when={list().jobs.length > 0}
                      fallback={<div class="px-3 py-2 text-xs text-fg-muted">No background jobs in this session.</div>}
                    >
                      <ul class="px-1.5 py-1">
                        <For each={list().jobs}>
                          {(job) => {
                            const isRunning = () => job.status === "running";
                            const isFailed = () =>
                              job.status === "failed" ||
                              (typeof job.exitCode === "number" && job.exitCode !== 0 && !isRunning());
                            const isDone = () =>
                              job.status === "completed" || job.status === "done" || (job.status === "exited" && !isFailed());
                            return (
                              <li class="flex items-center justify-between gap-2 rounded-inner px-1.5 py-1 hover:bg-surface-muted/60 text-xs transition-colors">
                                <div class="flex items-center gap-1.5 min-w-0 flex-1">
                                  <Iconify
                                    icon={
                                      job.kind === "run_code" || job.kind === "exec_script"
                                        ? "mdi:language-javascript"
                                        : job.kind === "python"
                                          ? "mdi:language-python"
                                          : "lucide:terminal"
                                    }
                                    size={13}
                                    class="shrink-0 text-fg-muted"
                                  />
                                  <span class="truncate font-mono text-fg">{job.label}</span>
                                </div>
                                <div class="flex items-center gap-1.5 shrink-0">
                                  <Show when={typeof job.exitCode === "number" && !isRunning()}>
                                    <span class="font-mono text-2xs text-fg-muted tabular-nums">exit {job.exitCode}</span>
                                  </Show>
                                  <span
                                    class={`rounded-xs border px-1.5 py-px font-mono text-2xs ${
                                      isRunning()
                                        ? "border-border-subtle bg-accent-subtle text-accent"
                                        : isFailed()
                                          ? "border-border-subtle bg-danger-subtle text-danger"
                                          : isDone()
                                            ? "border-border-subtle bg-success-subtle text-success"
                                            : "border-border bg-surface-muted text-fg-secondary"
                                    }`}
                                  >
                                    {job.status}
                                  </span>
                                </div>
                              </li>
                            );
                          }}
                        </For>
                      </ul>
                    </Show>
                  </>
                )}
                </Show>
              </Show>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "bg_await"}>
          {(() => {
            const env = () => props.m.mergedEnv();
            const jobId = () => String(props.m.args().waiting_for || env()?.job_id || "").trim();
            const linkedJob = () =>
              jobId() ? props.ctx.backgroundJobs?.().find((j) => j.id === jobId()) : undefined;
            const summaryLabel = () =>
              conciseBgSummary(env()?.summary ?? props.m.args().summary ?? props.m.args().reason) ||
              bgJobSummary(linkedJob()) ||
              "Background task preview";
            const jobStatus = () => String(env()?.job_status || env()?.status || "").trim().toLowerCase();
            const exitCode = () => env()?.exit;
            const totalLines = () => {
              const raw = env()?.lines;
              if (!raw) return undefined;
              const n = Number(raw);
              return Number.isFinite(n) && n > 0 ? Math.trunc(n) : undefined;
            };
            const statusToneClass = () => {
              const s = jobStatus();
              if (s === "done" || s === "completed" || s === "already_done") {
                return "border-border-subtle bg-success-subtle text-success";
              }
              if (s === "error" || s === "failed" || s === "already_error" || (exitCode() && exitCode() !== "0")) {
                return "border-border-subtle bg-danger-subtle text-danger";
              }
              if (s === "timeout") {
                return "border-border-subtle bg-warning-subtle text-warning";
              }
              return "border-border bg-surface-muted text-fg-secondary";
            };
            const previewText = () => cleanBgAwaitPreviewBody(props.m.output() || "");
            return (
              <div data-bg-await-preview class="min-w-full">
                <Show when={props.m.spill().spilled}>
                  <ArrivalSpillBanner spill={props.m.spill()} />
                </Show>
                <div class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap text-xs">
                  <div class="flex items-center gap-1.5 min-w-0">
                    <Iconify icon="lucide:timer" size={12} class="shrink-0 text-fg-muted" />
                    <span class="font-medium text-fg-secondary truncate">{summaryLabel()}</span>
                  </div>
                  <div class="flex items-center gap-1.5 shrink-0 font-mono text-2xs tabular-nums ml-auto">
                    <Show when={totalLines()}>
                      {(n) => (
                        <span class="text-fg-muted">
                          {n().toLocaleString("en-US")} {n() === 1 ? "line" : "lines"}
                        </span>
                      )}
                    </Show>
                    <Show when={exitCode() !== undefined && exitCode() !== ""}>
                      <span
                        class={`rounded-xs border px-1.5 py-px ${
                          exitCode() === "0"
                            ? "border-border bg-surface text-fg-muted"
                            : "border-border-subtle bg-danger-subtle text-danger"
                        }`}
                      >
                        exit {exitCode()}
                      </span>
                    </Show>
                    <Show when={jobStatus()}>
                      <span class={`rounded-xs border px-1.5 py-px ${statusToneClass()}`}>
                        {jobStatus().replace(/_/g, " ")}
                      </span>
                    </Show>
                  </div>
                </div>
                <Show
                  when={!props.u.result?.isError}
                  fallback={
                    <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {props.m.output().trim() || String(env()?.error || "Wait failed.")}
                    </div>
                  }
                >
                  <Show
                    when={previewText().trim().length > 0}
                    fallback={
                      <div class="px-3 py-2 text-xs text-fg-muted">
                        {!props.u.result
                          ? props.active
                            ? "Waiting for background task…"
                            : "Wait did not complete."
                          : String(env()?.info || "No diagnostic output.")}
                      </div>
                    }
                  >
                    <CodeBlock
                      embedded
                      follow={() => props.m.open() && props.running}
                      text={previewText()}
                      language={undefined}
                      plain
                      wrap={false}
                      scrollKey={props.m.key()}
                    />
                  </Show>
                </Show>
              </div>
            );
          })()}
        </Show>
        <Show when={props.m.name() === "bg_cancel"}>
          {(() => {
            const jobLabel = () => {
              const fromResult = conciseBgSummary(
                props.m.mergedEnv()?.summary ?? (props.u.result?.toolDetails as any)?.summary,
              );
              if (fromResult) return fromResult;
              const id = String(props.m.args().job_id || "").trim();
              if (!id) return "";
              const found = props.ctx.backgroundJobs?.().find((j) => j.id === id);
              return bgJobSummary(found);
            };
            return (
              <Show
                when={!props.m.running() && Boolean(props.u.result)}
                fallback={
                  <div class="flex items-center gap-2 px-3 py-2 text-xs min-w-0">
                    <Show
                      when={props.active}
                      fallback={<Iconify icon="lucide:square" size={13} class="shrink-0 text-fg-muted" />}
                    >
                      <span class="w-3.5 h-3.5 ui-spinner text-accent shrink-0" />
                    </Show>
                    <span class="truncate text-fg-secondary">
                      {props.active
                        ? `Canceling background task${jobLabel() ? ` (${jobLabel()})` : ""}…`
                        : `Background cancellation did not complete${jobLabel() ? ` (${jobLabel()})` : ""}.`}
                    </span>
                  </div>
                }
              >
                {(() => {
                  const isErr = () => Boolean(props.u.result?.isError || props.m.mergedEnv()?.error);
                  const alreadyDone = () =>
                    Boolean(
                      (props.u.result?.toolDetails as any)?.cancelled === false ||
                        (props.u.result?.toolDetails as any)?.env?.cancelled === false ||
                        props.m.mergedEnv()?.cancelled === "false",
                    );
                  return (
                    <div class="flex items-center gap-2 px-3 py-2 text-xs min-w-0">
                      <Iconify
                        icon={isErr() ? "lucide:alert-circle" : alreadyDone() ? "lucide:info" : "lucide:square"}
                        size={13}
                        class={`shrink-0 ${isErr() ? "text-danger" : "text-fg-muted"}`}
                      />
                      <span class={isErr() ? "text-danger break-words [overflow-wrap:anywhere] min-w-0" : "truncate text-fg-secondary"}>
                        {isErr()
                          ? props.m.output() || String(props.m.mergedEnv()?.error || "Failed to cancel background task.")
                          : alreadyDone()
                            ? props.m.output() || `Background task already finished${jobLabel() ? ` (${jobLabel()})` : ""}.`
                            : `Background task canceled${jobLabel() ? ` (${jobLabel()})` : ""}.`}
                      </span>
                    </div>
                  );
                })()}
              </Show>
            );
          })()}
        </Show>
        <Show when={(props.m.name() === "run_code" || props.m.name() === "exec_script" || props.m.name() === "python") && props.m.spill().spilled && !props.m.bgRunning()}>
          <ArrivalSpillBanner spill={props.m.spill()} />
        </Show>
        <Show when={props.m.name() === "bash"}>
          {(() => {
            const cmdHeader = () => props.m.bashHeaderCmd().trim();
            const bashOut = () =>
              props.m.isDetachedBg()
                ? props.m.bgDisplayOutput()
                : props.m.output() || props.m.prog() || "";
            const detachedFallback = () => {
              const job = props.m.bgJob();
              if (!job || job.status === "running") return "Running in background…";
              if (job.status === "cancelled") return "Canceled in background (no output).";
              if (job.status === "error") {
                return typeof job.exitCode === "number"
                  ? `Failed in background with exit code ${job.exitCode} (no output).`
                  : "Failed in background (no output).";
              }
              return "Completed in background (no output).";
            };
            return (
              <>
                <Show when={props.m.spill().spilled && !props.m.bgRunning()}>
                  <ArrivalSpillBanner spill={props.m.spill()} />
                </Show>
                <Show when={cmdHeader().length > 0}>
                  <div class="border-b border-border-subtle bg-surface">
                    <CodeBlock embedded text={cmdHeader()} language="bash" wrap={false} maxH="max-h-40" scrollKey={`${props.m.key()}:cmd`} />
                  </div>
                </Show>
                <Show
                  when={bashOut().trim().length > 0}
                  fallback={
                    <div class={`px-3 py-2 text-2xs ${props.u.result?.isError ? "text-danger font-mono whitespace-pre-wrap" : "text-fg-muted"}`}>
                      {props.m.isDetachedBg()
                        ? detachedFallback()
                        : !props.u.result
                          ? props.active
                            ? "Running…"
                            : "Command did not complete."
                          : props.u.result.isError
                            ? String(
                                props.m.mergedEnv()?.error ||
                                  (props.m.exitCode()
                                    ? `Command exited with code ${props.m.exitCode()} (no output).`
                                    : "Command failed with no output."),
                              )
                            : "No output."}
                    </div>
                  }
                >
                  <CodeBlock
                    embedded
                    follow={() => props.m.open() && (props.running || props.m.bgRunning())}
                    text={bashOut()}
                    language={undefined}
                    plain
                    wrap={false}
                    scrollKey={`${props.m.key()}:out`}
                  />
                </Show>
              </>
            );
          })()}
        </Show>
        <Show when={!isDaemonBuiltinTool(props.m.name()) && !isMcpToolName(props.m.name())}>
          {(() => {
            const mcpOut = () =>
              props.m.isDetachedBg()
                ? props.m.bgDisplayOutput()
                : props.m.output() || props.m.prog() || "";
            const isJson = () => looksLikeJsonPayload(mcpOut());
            return (
              <Show
                when={mcpOut().trim().length > 0}
                fallback={
                  <div class={`px-3 py-2 text-2xs ${props.u.result?.isError ? "text-danger font-mono whitespace-pre-wrap" : "text-fg-muted"}`}>
                    {props.ctx.pendingApproval()?.callId === props.u.call?.toolId
                      ? "Waiting for approval…"
                      : props.m.bgRunning()
                        ? "Running in background…"
                        : !props.u.result
                          ? props.active
                            ? "Running…"
                            : "Tool call did not complete."
                          : props.u.result.isError
                            ? String(props.m.mergedEnv()?.error || "Tool call failed.")
                            : String(props.m.mergedEnv()?.info || "Completed (no output).")}
                  </div>
                }
              >
                <CodeBlock
                  embedded
                  follow={() => props.m.open() && props.running}
                  text={mcpOut()}
                  language={isJson() ? "json" : undefined}
                  plain={!isJson()}
                  wrap={false}
                  scrollKey={props.m.key()}
                />
              </Show>
            );
          })()}
        </Show>
</>
  );
}
