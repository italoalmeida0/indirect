/** Pure parsers for the transcript mini-UIs (question/inspect/glob).
 * Framework-free so bun:test can cover them directly. */

export interface QAOption {
  label: string;
  description?: string;
}

export interface QAItem {
  header: string;
  question: string;
  options: QAOption[];
  multiple: boolean;
  /** Selected labels (custom answers included), in question order. */
  answers: string[];
}

function asQArray(raw: any): any[] {
  if (!raw) return [];
  if (Array.isArray(raw)) return raw;
  if (typeof raw === "string") {
    const t = raw.trim();
    if ((t.startsWith("[") || t.startsWith("{")) && t.length > 1) {
      try {
        const p = JSON.parse(t);
        if (Array.isArray(p)) return p;
        if (p && typeof p === "object") return [p];
      } catch {
        return [{ question: t }];
      }
    }
    return [{ question: t }];
  }
  if (typeof raw === "object") {
    if (Array.isArray((raw as any).questions)) return (raw as any).questions;
    if (Array.isArray((raw as any).question)) return (raw as any).question;
    return [raw];
  }
  return [];
}

function normQ(q: any): { header: string; question: string; options: QAOption[]; multiple: boolean } {
  if (typeof q === "string") return { header: "", question: q, options: [], multiple: false };
  const o = q && typeof q === "object" ? q : {};
  const opts = Array.isArray(o.options)
    ? o.options
        .map((x: any) => (typeof x === "string" ? { label: x } : { label: String(x?.label ?? ""), description: x?.description ? String(x.description) : undefined }))
        .filter((x: QAOption) => x.label)
    : [];
  return {
    header: typeof o.header === "string" ? o.header : "",
    question: typeof o.question === "string" ? o.question : "",
    options: opts,
    multiple: o.multiple === true,
  };
}

function asAnswers(details: any, resultText: string, n: number): string[][] {
  let raw: any = details && Array.isArray((details as any).answers) ? (details as any).answers : undefined;
  if (raw === undefined && resultText) {
    try {
      const p = JSON.parse(resultText);
      if (p && Array.isArray(p.answers)) raw = p.answers;
    } catch {
      /* not JSON — unanswered */
    }
  }
  const out: string[][] = [];
  for (let i = 0; i < n; i++) {
    const a = Array.isArray(raw) ? raw[i] : undefined;
    out.push(Array.isArray(a) ? a.map(String) : []);
  }
  return out;
}

/** Join daemon question args with the recorded answers (question order). */
export function parseQuestionQA(args: any, resultText: string, details: any): QAItem[] {
  const qs = asQArray(args?.questions ?? args?.question).map(normQ);
  const answers = asAnswers(details, resultText || "", qs.length);
  return qs.map((q, i) => ({ ...q, answers: answers[i] }));
}

export interface InspectEntry {
  depth: number;
  name: string;
  isDir: boolean;
  /** Git flag as printed: M, A, D, R, ??, • or "". */
  flag: string;
  size?: string;
  lines?: number;
  /** Modification time as printed ("2006-01-02 15:04"). */
  mtime?: string;
}

export interface InspectTree {
  /** Scope as printed in the header ("" for single-file results). */
  scope: string;
  count: number;
  capped?: number;
  entries: InspectEntry[];
}

const inspectMeta = /^([^,()]+?)(?:,\s*(\d+)\s*lines?)?(?:,\s*(\d{4}-\d{2}-\d{2} \d{2}:\d{2}))?$/;

function parseEntryLine(line: string, forceDepthZero: boolean): InspectEntry | null {
  // Support Unicode box-drawing tree prefixes emitted by modern inspect (`├── `, `└── `, `│   `).
  const treeMatch = /^((?:│ {3}| {4})*)(?:├── |└── )(.*)$/.exec(line);
  if (treeMatch) {
    const treeDepth = forceDepthZero ? 0 : Math.floor(treeMatch[1].length / 4);
    const afterBranch = treeMatch[2];
    const flagMatch = /^(?:\[([^\]]*)\] ?)?(.*)$/.exec(afterBranch);
    if (!flagMatch) return null;
    const rest = flagMatch[2].trim();
    if (!rest) return null;
    const b = rest.match(/^(.*?)(\/)?(?: \((.*)\))?$/);
    if (!b) return null;
    const name = b[1].trim();
    if (!name) return null;
    const entry: InspectEntry = {
      depth: treeDepth,
      name,
      isDir: b[2] === "/",
      flag: (flagMatch[1] || "").trim(),
    };
    if (b[3] !== undefined) {
      const mm = b[3].trim().match(inspectMeta);
      if (mm) {
        entry.size = mm[1].trim();
        if (mm[2] !== undefined) entry.lines = parseInt(mm[2], 10);
        if (mm[3] !== undefined) entry.mtime = mm[3];
      } else {
        entry.size = b[3].trim();
      }
    }
    return entry;
  }

  const m = line.match(/^( *)(?:\[([^\]]*)\] ?)?(.*)$/);
  if (!m) return null;
  const leading = m[1].length;
  const hasFlag = m[2] !== undefined;
  const rest = m[3].trim();
  if (!rest) return null;
  // Daemon prints indent BEFORE the flag; an empty flag still occupies 4
  // columns ("    "). Single-file results carry no indent at all. The -4
  // for the no-flag case compensates those 4 flag columns (real daemon
  // format: "    bin/" is depth 0, "      helper.ts" is depth 1 — verified
  // against the shipped test fixtures; a naive leading/2 would flatten it).
  const depth = forceDepthZero ? 0 : hasFlag ? Math.floor(leading / 2) : Math.max(0, Math.floor((leading - 4) / 2));
  const b = rest.match(/^(.*?)(\/)?(?: \((.*)\))?$/);
  if (!b) return null;
  const name = b[1].trim();
  if (!name) return null;
  const entry: InspectEntry = {
    depth,
    name,
    isDir: b[2] === "/",
    flag: (m[2] || "").trim(),
  };
  if (b[3] !== undefined) {
    const mm = b[3].trim().match(inspectMeta);
    if (mm) {
      entry.size = mm[1].trim();
      if (mm[2] !== undefined) entry.lines = parseInt(mm[2], 10);
      if (mm[3] !== undefined) entry.mtime = mm[3];
    } else {
      entry.size = b[3].trim();
    }
  }
  return entry;
}

/** Parse the AI-visible inspect tree text. Null when unparseable. */
export function parseInspectTree(raw: string, env?: Record<string, string>): InspectTree | null {
  const text = (raw || "").replace(/\n+$/, "");
  if (!text) return null;
  const lines = text.split("\n");
  const head = lines[0].match(/^(.*) \((\d+) entr(?:y|ies)(.*)\)$/);
  if (head) {
    const cap = head[3].match(/capped at (\d+)/);
    const entries: InspectEntry[] = [];
    for (const ln of lines.slice(1)) {
      if (!ln.trim()) continue;
      const e = parseEntryLine(ln, false);
      if (e) entries.push(e);
    }
    if (entries.length === 0) return null;
    return {
      scope: head[1],
      count: parseInt(head[2], 10),
      capped: cap ? parseInt(cap[1], 10) : undefined,
      entries,
    };
  }
  // Modern daemon header: bare directory line (`./`, `src/`, `web/src/indirect-code/`)
  // followed by 0 or more indented / box-drawing entries.
  const one = lines[0].trim();
  const isBareDirHeader = !one.startsWith("[") && /^[^\s(]+\/$/.test(one);
  if (isBareDirHeader) {
    const entries: InspectEntry[] = [];
    for (const ln of lines.slice(1)) {
      if (!ln.trim()) continue;
      const e = parseEntryLine(ln, false);
      if (e) entries.push(e);
    }
    const envTotal = env?.total !== undefined ? Number(env.total) : NaN;
    const count = Number.isFinite(envTotal) && envTotal >= 0 ? Math.trunc(envTotal) : entries.length;
    const envCap = env?.truncated === "true" && entries.length > 0 ? entries.length : undefined;
    return {
      scope: one,
      count,
      capped: envCap,
      entries,
    };
  }
  // Single-file form: one line, no header. Valid as a tree when it looks
  // like an entry: a flagged row ("[A]   src/util.go (...)") or a path
  // with an optional "(meta)" tail ("file.txt", "file.txt (4.2 kB, 10
  // lines)") — audit bug 38 accepts the bare form too. A prose line
  // ("garbage without structure") is not a tree.
  const looksLikeEntry = one.startsWith("[") || /^\S+(?:\s+\(.*\))?$/.test(one);
  if (lines.length === 1 && looksLikeEntry) {
    const e = parseEntryLine(lines[0], true);
    if (!e) return null;
    return { scope: "", count: 1, entries: [e] };
  }
  return null;
}

export interface GlobList {
  none: boolean;
  files: string[];
  truncated: boolean;
  timedOut?: boolean;
}

const GLOB_TIMEOUT_RE = /^\[glob reached its \d+s time budget[^\]]*\]$/i;

/** Parse the AI-visible glob result text. Null when unparseable. */
export function parseGlobList(raw: string): GlobList | null {
  const text = (raw || "").trim();
  if (!text) return null;
  if (text === "No files matched the pattern.") return { none: true, files: [], truncated: false };
  const lines = text.split("\n");
  let truncated = false;
  let timedOut = false;
  while (lines.length > 0) {
    const last = lines[lines.length - 1].trim();
    if (/^\(Truncated: showing first \d+ matches\)$/.test(last)) {
      truncated = true;
      lines.pop();
    } else if (GLOB_TIMEOUT_RE.test(last)) {
      truncated = true;
      timedOut = true;
      lines.pop();
    } else {
      break;
    }
  }
  const files = lines.map((l) => l.trim()).filter((l) => Boolean(l) && !GLOB_TIMEOUT_RE.test(l));
  if (files.length === 0) return timedOut ? { none: true, files: [], truncated: true, timedOut: true } : null;
  // The truncation marker was already detected and popped above (exact
  // regex) — the old startsWith("(") heuristic rejected any legit filename
  // beginning with "(" (audit bug 39), and a split line can never contain
  // "\n". Real filenames pass through untouched.
  return { none: false, files, truncated, ...(timedOut ? { timedOut: true } : {}) };
}

export interface InspectSymbolItem {
  startLine: number;
  endLine?: number;
  label: string;
}

export interface InspectSymbolFile {
  path: string;
  size?: string;
  lines?: number;
  symbolCount: number;
  symbols: InspectSymbolItem[];
  unsupportedExt?: string;
}

export interface InspectSymbolOutline {
  mode: "file" | "dir";
  scope?: string;
  totalSymbols: number;
  fileCount: number;
  files: InspectSymbolFile[];
  truncated: boolean;
  truncationNote?: string;
  emptyNote?: string;
}

const SINGLE_FILE_UNSUPPORTED_RE =
  /^(?:\[[^\]]*\]\s+)?(.+?)\s+\(([^,()]+),\s*(\d+)\s+lines?\)\s+(?:—|--|-)\s+symbol outline not supported for(?:\s+(\S+))?\s*$/;
const SINGLE_FILE_SYMBOLS_HEAD_RE =
  /^(?:\[[^\]]*\]\s+)?(.+?)\s+\(([^,()]+),\s*(\d+)\s+lines?\)\s+(?:—|--|-)\s+(\d+)\s+symbols?:\s*$/;
const DIR_SYMBOLS_FILE_HEAD_RE =
  /^(.+?)\s+\((\d+)\s+lines?,\s*(\d+)\s+symbols?\):\s*$/;
const DIR_SYMBOLS_EMPTY_RE =
  /^(.+?)\s+\(no symbol-supported files matched\)\s*$/;
const SYMBOL_ITEM_RE = /^\s*L(\d+)(?:-(\d+))?:\s*(.+)$/;
const MORE_SYMBOLS_OMITTED_RE = /^\.\.\.\s*\[(\d+)\s+more symbols? omitted\]$/;
const DIR_SYMBOLS_TRUNCATED_RE = /^\.\.\.\s*\[directory symbol outline truncated[^\]]*\]$/;

/**
 * Parses `inspect` symbol outline output (`symbols: true` or `mode: "symbols"`)
 * across both single-file and directory modes. Returns null for standard tree
 * listings or unparseable output.
 */
export function parseInspectSymbols(
  raw: string,
  env?: Record<string, string>,
): InspectSymbolOutline | null {
  const text = (raw || "").replace(/\r\n/g, "\n").trim();
  if (!text) return null;

  const lines = text.split("\n").map((l) => l.trimEnd());
  const first = lines[0]?.trim() || "";
  const envTruncated = env?.truncated === "true";
  const envTotal = env?.total !== undefined && env.total !== "" && Number.isFinite(Number(env.total))
    ? Math.max(0, Math.trunc(Number(env.total)))
    : undefined;

  // 1. Single-file unsupported extension
  const unsup = SINGLE_FILE_UNSUPPORTED_RE.exec(first);
  if (unsup && lines.length === 1) {
    return {
      mode: "file",
      totalSymbols: 0,
      fileCount: 1,
      files: [
        {
          path: unsup[1]!.trim(),
          size: unsup[2]!.trim(),
          lines: Number(unsup[3]),
          symbolCount: 0,
          symbols: [],
          unsupportedExt: unsup[4]?.trim() || "this file type",
        },
      ],
      truncated: false,
    };
  }

  // 2. Directory empty (no symbol-supported files matched)
  const dirEmpty = DIR_SYMBOLS_EMPTY_RE.exec(first);
  if (dirEmpty && lines.length === 1) {
    return {
      mode: "dir",
      scope: dirEmpty[1]!.trim(),
      totalSymbols: 0,
      fileCount: 0,
      files: [],
      truncated: false,
      emptyNote: "No symbol-supported files matched.",
    };
  }

  // 3. Single-file symbol outline
  const singleHead = SINGLE_FILE_SYMBOLS_HEAD_RE.exec(first);
  if (singleHead) {
    const filePath = singleHead[1]!.trim();
    const size = singleHead[2]!.trim();
    const lineCount = Number(singleHead[3]);
    const declaredCount = Number(singleHead[4]);
    const symbols: InspectSymbolItem[] = [];
    let truncated = envTruncated;
    let truncationNote: string | undefined;

    for (let i = 1; i < lines.length; i++) {
      const ln = lines[i]!.trim();
      if (!ln) continue;
      const omitted = MORE_SYMBOLS_OMITTED_RE.exec(ln);
      if (omitted) {
        truncated = true;
        const n = Number(omitted[1]);
        truncationNote = `${n} more ${n === 1 ? "symbol" : "symbols"} omitted`;
        continue;
      }
      const sym = SYMBOL_ITEM_RE.exec(ln);
      if (!sym) return null;
      const startLine = Number(sym[1]);
      const endLine = sym[2] ? Number(sym[2]) : undefined;
      symbols.push({
        startLine,
        ...(endLine !== undefined && endLine > startLine ? { endLine } : {}),
        label: sym[3]!.trim(),
      });
    }

    const totalSymbols = envTotal ?? Math.max(declaredCount, symbols.length);
    return {
      mode: "file",
      totalSymbols,
      fileCount: 1,
      files: [
        {
          path: filePath,
          size,
          lines: lineCount,
          symbolCount: declaredCount,
          symbols,
        },
      ],
      truncated,
      ...(truncationNote ? { truncationNote } : {}),
    };
  }

  // 4. Directory multi-file symbol outline
  if (DIR_SYMBOLS_FILE_HEAD_RE.test(first)) {
    const files: InspectSymbolFile[] = [];
    let current: InspectSymbolFile | null = null;
    let truncated = envTruncated;
    let truncationNote: string | undefined;

    for (const rawLine of lines) {
      const trimmed = rawLine.trim();
      if (!trimmed) continue;
      if (DIR_SYMBOLS_TRUNCATED_RE.test(trimmed)) {
        truncated = true;
        truncationNote = "Directory outline truncated — narrow path or include filter for more.";
        continue;
      }
      const omitted = MORE_SYMBOLS_OMITTED_RE.exec(trimmed);
      if (omitted) {
        truncated = true;
        const n = Number(omitted[1]);
        truncationNote = `${n} more ${n === 1 ? "symbol" : "symbols"} omitted`;
        continue;
      }
      // File headers are unindented; symbols are indented by two spaces in dir mode
      if (!/^\s/.test(rawLine)) {
        const fh = DIR_SYMBOLS_FILE_HEAD_RE.exec(trimmed);
        if (fh) {
          current = {
            path: fh[1]!.trim(),
            lines: Number(fh[2]),
            symbolCount: Number(fh[3]),
            symbols: [],
          };
          files.push(current);
          continue;
        }
      }
      const sym = SYMBOL_ITEM_RE.exec(rawLine);
      if (sym && current) {
        const startLine = Number(sym[1]);
        const endLine = sym[2] ? Number(sym[2]) : undefined;
        current.symbols.push({
          startLine,
          ...(endLine !== undefined && endLine > startLine ? { endLine } : {}),
          label: sym[3]!.trim(),
        });
        continue;
      }
      return null;
    }

    if (files.length === 0) return null;
    const sumShown = files.reduce((acc, f) => acc + f.symbols.length, 0);
    const totalSymbols = envTotal ?? sumShown;
    const envFiles = env?.files !== undefined && env.files !== "" && Number.isFinite(Number(env.files))
      ? Math.max(0, Math.trunc(Number(env.files)))
      : undefined;

    return {
      mode: "dir",
      totalSymbols,
      fileCount: envFiles ?? files.length,
      files,
      truncated,
      ...(truncationNote ? { truncationNote } : {}),
    };
  }

  return null;
}
