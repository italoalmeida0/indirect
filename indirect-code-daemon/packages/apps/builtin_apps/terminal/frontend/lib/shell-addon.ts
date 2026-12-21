/**
 * Readline-grade interactive shell addon for xterm.js.
 *
 * Zero external dependencies: uses native Intl.Segmenter + built-in ANSI/East-Asian
 * visual width measurement, full Bash multiline syntax awareness, sync + async
 * Tab autocomplete, readline navigation/editing shortcuts, and safe clipboard handling.
 */

export interface Disposable {
  dispose(): void;
}

export interface TerminalLike {
  cols: number;
  rows: number;
  element?: HTMLElement;
  open(container: HTMLElement): void;
  write(data: string, callback?: () => void): void;
  clear(): void;
  reset(): void;
  focus(): void;
  paste(data: string): void;
  hasSelection(): boolean;
  getSelection(): string;
  clearSelection(): void;
  onData(listener: (data: string) => void): Disposable;
  onResize(listener: (size: { cols: number; rows: number }) => void): Disposable;
  attachCustomKeyEventHandler(handler: (event: KeyboardEvent) => boolean): void;
}

export type AutocompleteFn = (
  input: string,
  ...args: unknown[]
) => string[] | Promise<string[]>;

interface AutocompleteEntry {
  fn: AutocompleteFn;
  args: unknown[];
}

export interface ShellAddonOptions {
  historySize?: number;
  isIncomplete?: "bash" | ((input: string) => boolean);
  copyOnSelectRightClickPaste?: boolean;
  maxAutocompleteEntries?: number;
  enableAutocomplete?: boolean;
  onCopy?: (text: string) => void;
  onPasteRequest?: () => Promise<string | null | undefined> | string | null | undefined;
  onInterrupt?: () => void;
}

const ANSI_STRIP_RE =
  // eslint-disable-next-line no-control-regex
  /\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])/g;

type GraphemeSegmenter = { segment(input: string): Iterable<{ segment: string }> };

function createSegmenter(): GraphemeSegmenter {
  if (typeof Intl !== "undefined" && typeof Intl.Segmenter === "function") {
    return new Intl.Segmenter("en", { granularity: "grapheme" });
  }
  return {
    segment(input: string) {
      return Array.from(input).map((segment) => ({ segment }));
    },
  };
}

const segmenter: GraphemeSegmenter = createSegmenter();

function splitGraphemes(input: string): string[] {
  const out: string[] = [];
  for (const item of segmenter.segment(input)) {
    out.push(item.segment);
  }
  return out;
}

export function stripAnsi(input: string): string {
  return String(input || "").replace(ANSI_STRIP_RE, "");
}

function isZeroWidthCodePoint(cp: number): boolean {
  if (cp <= 0x1f || (cp >= 0x7f && cp <= 0x9f)) return true;
  if (cp === 0x00ad || cp === 0x200b || cp === 0x200c || cp === 0x200d || cp === 0xfeff) return true;
  if (cp >= 0x0300 && cp <= 0x036f) return true; // Combining Diacritical Marks
  if (cp >= 0x1ab0 && cp <= 0x1aff) return true;
  if (cp >= 0x1dc0 && cp <= 0x1dff) return true;
  if (cp >= 0x20d0 && cp <= 0x20ff) return true;
  if (cp >= 0xfe00 && cp <= 0xfe0f) return true; // Variation Selectors
  if (cp >= 0xfe20 && cp <= 0xfe2f) return true;
  if (cp >= 0xe0100 && cp <= 0xe01ef) return true;
  return false;
}

function isFullWidthCodePoint(cp: number): boolean {
  if (cp < 0x1100) return false;
  return (
    cp <= 0x115f || // Hangul Jamo init. consonants
    cp === 0x2329 ||
    cp === 0x232a ||
    (cp >= 0x2e80 && cp <= 0x3247 && cp !== 0x303f) || // CJK ... Yi
    (cp >= 0x3250 && cp <= 0x4dbf) ||
    (cp >= 0x4e00 && cp <= 0xa4c6) || // CJK Unified Ideographs
    (cp >= 0xa960 && cp <= 0xa97c) || // Hangul Jamo Extended-A
    (cp >= 0xac00 && cp <= 0xd7a3) || // Hangul Syllables
    (cp >= 0xf900 && cp <= 0xfaff) || // CJK Compatibility Ideographs
    (cp >= 0xfe10 && cp <= 0xfe19) || // Vertical Forms
    (cp >= 0xfe30 && cp <= 0xfe6b) || // CJK Compatibility Forms
    (cp >= 0xff01 && cp <= 0xff60) || // Fullwidth Forms
    (cp >= 0xffe0 && cp <= 0xffe6) ||
    (cp >= 0x1b000 && cp <= 0x1b001) || // Kana Supplement
    (cp >= 0x1f200 && cp <= 0x1f251) || // Enclosed Ideographic Supplement
    (cp >= 0x1f300 && cp <= 0x1faff) || // Pictographs & Extended Symbols
    (cp >= 0x20000 && cp <= 0x3fffd) // CJK Ext B..G
  );
}

/** Measure visual terminal cell width of a string (ANSI-stripped, Unicode/CJK aware). */
export function visualWidth(input: string): number {
  const clean = stripAnsi(input);
  if (!clean) return 0;
  let width = 0;
  for (const grapheme of splitGraphemes(clean)) {
    const firstCp = grapheme.codePointAt(0);
    if (firstCp === undefined) continue;
    if (isZeroWidthCodePoint(firstCp)) continue;
    // ZWJ sequences or variation-selector-16 presentation render as 2 cells
    if (grapheme.includes("\u200d") || grapheme.includes("\ufe0f") || isFullWidthCodePoint(firstCp)) {
      width += 2;
    } else {
      width += 1;
    }
  }
  return width;
}

function closestLeftBoundary(input: string, cursor: number): number {
  let i = Math.max(0, Math.min(cursor, input.length));
  while (i > 0 && /\s/.test(input[i - 1]!)) i--;
  while (i > 0 && !/\s/.test(input[i - 1]!)) i--;
  return i;
}

function closestRightBoundary(input: string, cursor: number): number {
  let i = Math.max(0, Math.min(cursor, input.length));
  while (i < input.length && /\s/.test(input[i]!)) i++;
  while (i < input.length && !/\s/.test(input[i]!)) i++;
  return i;
}

function getLastToken(input: string): string {
  if (!input) return "";
  let inSingle = false;
  let inDouble = false;
  let tokenStart = 0;
  for (let i = 0; i < input.length; i++) {
    const ch = input[i]!;
    if (inSingle) {
      if (ch === "'") inSingle = false;
    } else if (inDouble) {
      if (ch === "\\" && i + 1 < input.length) {
        i++;
      } else if (ch === '"') {
        inDouble = false;
      }
    } else if (ch === "'") {
      inSingle = true;
    } else if (ch === '"') {
      inDouble = true;
    } else if (/[\s|&;]/.test(ch)) {
      tokenStart = i + 1;
    }
  }
  return input.slice(tokenStart);
}

function unquoteToken(token: string): string {
  if (!token) return "";
  let out = token;
  if (out.startsWith("'")) {
    out = out.length >= 2 && out.endsWith("'") ? out.slice(1, -1) : out.slice(1);
    out = out.replace(/'\\''/g, "'");
  } else if (out.startsWith('"')) {
    out = out.length >= 2 && out.endsWith('"') ? out.slice(1, -1) : out.slice(1);
    out = out.replace(/\\(["\\$`])/g, "$1");
  } else {
    out = out.replace(/\\ /g, " ");
  }
  return out;
}

function candidateMatchesToken(candidate: string, lastToken: string): boolean {
  if (!lastToken) return true;
  if (candidate.startsWith(lastToken)) return true;
  const normCand = unquoteToken(candidate).replace(/\\/g, "/");
  const normTok = unquoteToken(lastToken).replace(/\\/g, "/");
  if (normCand.startsWith(normTok)) return true;
  return normCand.toLowerCase().startsWith(normTok.toLowerCase());
}

function getSharedFragment(input: string, candidates: string[]): string {
  const lastToken = getLastToken(input);
  if (candidates.length === 0) return "";
  let shared = candidates[0]!;
  for (let i = 1; i < candidates.length; i++) {
    const cur = candidates[i]!;
    let j = 0;
    while (j < shared.length && j < cur.length && shared[j] === cur[j]) {
      j++;
    }
    shared = shared.substring(0, j);
    if (!shared) break;
  }
  if (!shared) return "";
  return candidateMatchesToken(shared, lastToken) ? shared : "";
}

async function collectAutocompleteCandidates(
  handlers: AutocompleteEntry[],
  input: string,
): Promise<string[]> {
  const candidates: string[] = [];
  const lastToken = getLastToken(input);

  for (const handler of handlers) {
    try {
      const result = await handler.fn(input, ...handler.args);
      if (Array.isArray(result)) {
        for (const item of result) {
          if (typeof item === "string" && candidateMatchesToken(item, lastToken)) {
            candidates.push(item);
          }
        }
      }
    } catch {
      // Ignore individual handler failures so other providers still work.
    }
  }

  return Array.from(new Set(candidates));
}

function copyTextToClipboard(text: string): boolean {
  if (!text || typeof document === "undefined" || !document.body) return false;
  try {
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "true");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    ta.style.left = "-9999px";
    ta.style.top = "0";
    document.body.appendChild(ta);
    ta.focus();
    ta.select();
    const ok = typeof document.execCommand === "function" ? document.execCommand("copy") : false;
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

/**
 * Determine whether a POSIX / Bash command buffer is syntactically incomplete
 * and should continue onto a PS2 continuation line instead of executing.
 */
export function BashIsIncomplete(s: string): boolean {
  if (!s || !s.trim()) return false;

  const len = s.length;
  let i = 0;

  const CTX = {
    ROOT: 0,
    PAREN: 1,
    BRACE: 2,
    DQUOTE: 3,
    SQUOTE: 4,
    BACKTICK: 5,
    ARITH: 6,
    ARITH_CP: 7,
    COND: 8,
    CASE_HEAD: 9,
    CASE: 10,
    CASE_PAT: 11,
    CMD_SUB: 12,
    PROC_SUB: 13,
  } as const;

  const stack: Array<{ type: number; start: number }> = [{ type: CTX.ROOT, start: 0 }];
  let escaped = false;

  const current = () => stack[stack.length - 1]!;
  const push = (type: number) => stack.push({ type, start: i });
  const pop = () => {
    if (stack.length > 1) stack.pop();
  };

  // Trailing `;` and `&` terminate commands in Bash; only continuation operators require more input.
  const CHAIN_OPS = new Set(["||", "&&", "|", "|&", "\\"]);
  const REDIR_OPS = new Set([">", ">>", "<", ">&", "&>", "&>>", ">|", "<<", "<<-", "<<<"]);
  const CMD_START_OPS = new Set([
    "\n",
    ";",
    "|",
    "|&",
    "&&",
    "||",
    "&",
    "(",
    "{",
    "$(",
    "<(",
    ">(",
    ";;",
    ";;&",
    ";&",
  ]);
  const CMD_START_WORDS = new Set(["then", "do", "else", "elif", "!"]);

  const cleanTokens: Array<{
    val: string;
    isOp: boolean;
    inCasePat?: boolean;
    endsCasePat?: boolean;
    startsCasePat?: boolean;
  }> = [];
  let tokAtCmdStart = true;

  while (i < len) {
    const c = s[i]!;
    const next = s[i + 1];
    const ctx = current().type;
    let consumed = false;

    if (ctx === CTX.SQUOTE) {
      if (c === "'") {
        pop();
        cleanTokens.push({ val: "STR", isOp: false });
        tokAtCmdStart = false;
      }
      i++;
      continue;
    }

    if (escaped) {
      if (c === "\n" && i === len - 1) return true;
      escaped = false;
      i++;
      continue;
    }

    if (c === "\\") {
      if (i === len - 1) {
        cleanTokens.push({ val: "\\", isOp: true });
        i++;
        continue;
      }
      escaped = true;
      i++;
      continue;
    }

    if (ctx === CTX.DQUOTE) {
      if (c === '"') {
        pop();
        cleanTokens.push({ val: "STR", isOp: false });
        tokAtCmdStart = false;
      } else if (c === "`") {
        push(CTX.BACKTICK);
      } else if (c === "$" && next === "(") {
        if (s[i + 2] === "(") {
          push(CTX.ARITH);
          i += 2;
        } else {
          push(CTX.CMD_SUB);
          cleanTokens.push({ val: "$(", isOp: true });
          tokAtCmdStart = true;
          i++;
        }
      }
      i++;
      continue;
    }

    if (ctx === CTX.BACKTICK) {
      if (c === "`") {
        pop();
        cleanTokens.push({ val: "CMD", isOp: false });
        tokAtCmdStart = false;
      }
      i++;
      continue;
    }

    if (c === "'") {
      push(CTX.SQUOTE);
      i++;
      continue;
    }
    if (c === '"') {
      push(CTX.DQUOTE);
      i++;
      continue;
    }
    if (c === "`") {
      push(CTX.BACKTICK);
      i++;
      continue;
    }

    // Comments run until the end of the current line (not end of entire multi-line buffer).
    if (c === "#") {
      const prev = i > 0 ? s[i - 1]! : " ";
      if (/[\s;(|&<>]/.test(prev)) {
        while (i < len && s[i] !== "\n") i++;
        continue;
      }
    }

    if (c === "<" && next === "<") {
      let heredocType = "<<";
      let idx = i + 2;
      if (s[idx] === "<") {
        cleanTokens.push({ val: "<<<", isOp: true });
        tokAtCmdStart = false;
        i += 3;
        continue;
      }
      if (s[idx] === "-") {
        heredocType = "<<-";
        idx++;
      }

      while (idx < len && /\s/.test(s[idx]!) && s[idx] !== "\n") idx++;
      if (idx >= len || s[idx] === "\n") return true;

      let delim = "";
      if (s[idx] === '"' || s[idx] === "'") {
        const q = s[idx++];
        while (idx < len && s[idx] !== q) delim += s[idx++];
        if (idx >= len) return true;
        idx++;
      } else {
        while (idx < len && !/[\s<>|&;()]/.test(s[idx]!)) delim += s[idx++];
      }
      if (!delim) return true;

      const rest = s.substring(idx);
      if (rest.indexOf("\n") === -1) return true;

      const bufferLines = rest.split("\n");
      let found = false;
      let bodySize = 0;
      let started = false;

      for (let li = 0; li < bufferLines.length; li++) {
        const line = bufferLines[li]!;
        if (!started) {
          bodySize += line.length + 1;
          started = true;
          continue;
        }
        const clean = line.endsWith("\r") ? line.slice(0, -1) : line;
        const testLine = heredocType === "<<-" ? clean.replace(/^\t+/, "") : clean;
        if (testLine === delim) {
          found = true;
          bodySize += line.length;
          break;
        }
        bodySize += line.length + 1;
      }

      if (!found) return true;

      cleanTokens.push({ val: heredocType, isOp: true });
      cleanTokens.push({ val: "_HD_BODY", isOp: false });
      tokAtCmdStart = false;
      i = idx + bodySize;
      continue;
    }

    if (c === "$" && next === "(") {
      if (s[i + 2] === "(") {
        push(CTX.ARITH);
        i += 3;
        continue;
      }
      push(CTX.CMD_SUB);
      cleanTokens.push({ val: "$(", isOp: true });
      tokAtCmdStart = true;
      i += 2;
      continue;
    }
    if (c === "(" && next === "(") {
      push(CTX.ARITH_CP);
      i += 2;
      continue;
    }
    if ((c === "<" || c === ">") && next === "(") {
      push(CTX.PROC_SUB);
      cleanTokens.push({ val: c + "(", isOp: true });
      tokAtCmdStart = true;
      i += 2;
      continue;
    }
    if (c === "[" && next === "[") {
      push(CTX.COND);
      i += 2;
      continue;
    }

    if (c === ")" && next === ")") {
      if (ctx === CTX.ARITH || ctx === CTX.ARITH_CP) {
        pop();
        cleanTokens.push({ val: "))", isOp: false });
        tokAtCmdStart = false;
        i += 2;
        continue;
      }
    }

    if (c === "]" && next === "]") {
      if (ctx === CTX.COND) {
        pop();
        cleanTokens.push({ val: "]]", isOp: false });
        tokAtCmdStart = false;
        i += 2;
        continue;
      }
    }

    if (c === "(") {
      push(CTX.PAREN);
      cleanTokens.push({ val: "(", isOp: true });
      tokAtCmdStart = true;
      i++;
      continue;
    }

    if (c === ")") {
      const wasCasePat = ctx === CTX.CASE_PAT;
      if (ctx === CTX.PAREN || ctx === CTX.CMD_SUB || ctx === CTX.PROC_SUB || wasCasePat) {
        pop();
      }
      cleanTokens.push({ val: ")", isOp: true, endsCasePat: wasCasePat });
      tokAtCmdStart = wasCasePat;
      i++;
      continue;
    }

    if (c === "{") {
      push(CTX.BRACE);
      cleanTokens.push({ val: "{", isOp: true });
      tokAtCmdStart = true;
      i++;
      continue;
    }
    if (c === "}") {
      if (ctx === CTX.BRACE) pop();
      cleanTokens.push({ val: "}", isOp: true });
      tokAtCmdStart = false;
      i++;
      continue;
    }

    const ops = ["||", "&&", "|&", ">>", ">&", "&>", "&>>", ">|", ";;", ";;&", ";&"];
    let matchedOp: string | null = null;
    for (const op of ops) {
      if (s.startsWith(op, i)) {
        matchedOp = op;
        break;
      }
    }

    if (matchedOp) {
      cleanTokens.push({ val: matchedOp, isOp: true });
      if (matchedOp.startsWith(";;") || matchedOp === ";&") {
        if (ctx === CTX.CASE) push(CTX.CASE_PAT);
      }
      tokAtCmdStart = CMD_START_OPS.has(matchedOp);
      i += matchedOp.length;
      continue;
    }

    if ("|&;<>".includes(c)) {
      cleanTokens.push({ val: c, isOp: true });
      tokAtCmdStart = CMD_START_OPS.has(c);
      i++;
      continue;
    }

    if (c === "\n") {
      cleanTokens.push({ val: "\n", isOp: true });
      tokAtCmdStart = true;
      i++;
      continue;
    }

    if (/\s/.test(c)) {
      i++;
      continue;
    }

    let word = "";
    while (i < len) {
      const ch = s[i]!;
      if (/[\s|&;<>()`{}[\]\\]/.test(ch)) break;
      if ("'\"".includes(ch)) break;
      if (ch === "$" && s[i + 1] === "(") break;
      word += ch;
      i++;
      consumed = true;
    }

    if (word) {
      const inCasePat = ctx === CTX.CASE_PAT;
      const startsCasePat = word === "in" && ctx === CTX.CASE_HEAD;
      cleanTokens.push({ val: word, isOp: false, inCasePat, startsCasePat });
      if (tokAtCmdStart && !inCasePat && word === "case") {
        push(CTX.CASE_HEAD);
        tokAtCmdStart = false;
      } else if (tokAtCmdStart && word === "esac") {
        if (current().type === CTX.CASE_PAT) pop();
        if (current().type === CTX.CASE || current().type === CTX.CASE_HEAD) pop();
        tokAtCmdStart = false;
      } else if (startsCasePat) {
        pop(); // CASE_HEAD -> CASE
        push(CTX.CASE);
        push(CTX.CASE_PAT);
        tokAtCmdStart = true;
      } else if (tokAtCmdStart && !inCasePat && CMD_START_WORDS.has(word)) {
        tokAtCmdStart = true;
      } else {
        tokAtCmdStart = false;
      }
      continue;
    }

    if (!consumed) {
      i++;
    }
  }

  if (stack.length > 1) return true;

  for (let k = cleanTokens.length - 1; k >= 0; k--) {
    const last = cleanTokens[k]!;
    if (last.isOp && last.val === "\n") continue;
    if (last.isOp && (CHAIN_OPS.has(last.val) || REDIR_OPS.has(last.val))) {
      return true;
    }
    break;
  }

  const kwStack: string[] = [];
  let atCmdStart = true;
  for (const t of cleanTokens) {
    if (t.isOp) {
      atCmdStart = Boolean(t.endsCasePat) || CMD_START_OPS.has(t.val);
      continue;
    }
    const w = t.val;
    if (atCmdStart) {
      if (w === "esac") {
        if (kwStack.length > 0 && kwStack[kwStack.length - 1] === "case") kwStack.pop();
        atCmdStart = false;
      } else if (!t.inCasePat) {
        if (w === "if") {
          kwStack.push("if");
          atCmdStart = false;
        } else if (w === "for" || w === "while" || w === "until" || w === "select") {
          kwStack.push("loop");
          atCmdStart = false;
        } else if (w === "case") {
          kwStack.push("case");
          atCmdStart = false;
        } else if (w === "fi") {
          if (kwStack.length > 0 && kwStack[kwStack.length - 1] === "if") kwStack.pop();
          atCmdStart = false;
        } else if (w === "done") {
          if (kwStack.length > 0 && kwStack[kwStack.length - 1] === "loop") kwStack.pop();
          atCmdStart = false;
        } else if (CMD_START_WORDS.has(w)) {
          atCmdStart = true;
        } else {
          atCmdStart = false;
        }
      } else {
        atCmdStart = false;
      }
    } else if (t.startsCasePat) {
      atCmdStart = true;
    } else {
      atCmdStart = false;
    }
  }

  return kwStack.length > 0;
}

export class HistoryController {
  entries: string[] = [];
  cursor = 0;
  size: number;
  temp = "";

  constructor(size = 200) {
    this.size = Math.max(1, size);
  }

  push(entry: string): void {
    if (!entry || !entry.trim()) return;
    if (this.entries.length > 0 && this.entries[this.entries.length - 1] === entry) {
      this.cursor = this.entries.length;
      this.temp = "";
      return;
    }
    this.entries.push(entry);
    if (this.entries.length > this.size) {
      this.entries.shift();
    }
    this.cursor = this.entries.length;
    this.temp = "";
  }

  seed(entries: string[]): void {
    this.entries = [];
    for (const item of entries) {
      if (typeof item === "string" && item.trim()) {
        if (this.entries[this.entries.length - 1] !== item) {
          this.entries.push(item);
        }
      }
    }
    if (this.entries.length > this.size) {
      this.entries = this.entries.slice(this.entries.length - this.size);
    }
    this.rewind();
  }

  getPrevious(currentInput = ""): string {
    if (this.cursor === this.entries.length) {
      this.temp = currentInput;
    }
    if (this.cursor > 0) {
      this.cursor--;
      return this.entries[this.cursor] ?? "";
    }
    return this.entries[0] ?? currentInput;
  }

  getNext(): string {
    if (this.cursor < this.entries.length) {
      this.cursor++;
      if (this.cursor === this.entries.length) {
        return this.temp;
      }
      return this.entries[this.cursor] ?? "";
    }
    return this.temp;
  }

  rewind(): void {
    this.cursor = this.entries.length;
    this.temp = "";
  }
}

interface VisualCoords {
  rows: number;
  r: number;
  c: number;
  pendingWrap: boolean;
}

export class ShellAddon {
  history: HistoryController;
  isIncomplete: (input: string) => boolean = BashIsIncomplete;
  autocompleteHandlers: AutocompleteEntry[] = [];
  copyOnSelectRightClickPaste: boolean;
  maxAutocompleteEntries: number;
  enableAutocomplete: boolean;

  private term: TerminalLike | null = null;
  private _active = false;
  private _readingChar = false;
  private _input = "";
  private _cursor = 0;
  private _ps1 = "$ ";
  private _ps2 = "> ";
  private _renderedCursorRow = 0;
  private _resolve: ((value: string) => void) | null = null;
  private _reject: ((reason?: unknown) => void) | null = null;
  private _charPromptResolve: ((value: string) => void) | null = null;
  private _disposables: Disposable[] = [];
  private _bufferInput: string[] = [];
  private _handleDataRunning = false;
  private _initRenderPromise: Promise<void> | null = null;
  private _elementAttached = false;
  private _lastCopiedText = "";
  private _pendingSetInput: string | null = null;
  private _onCopy?: (text: string) => void;
  private _onPasteRequest?: () => Promise<string | null | undefined> | string | null | undefined;
  private _onInterrupt?: () => void;

  constructor(options: ShellAddonOptions = {}) {
    this.history = new HistoryController(options.historySize ?? 200);
    this.updateIsIncomplete(options.isIncomplete);
    this.copyOnSelectRightClickPaste = options.copyOnSelectRightClickPaste !== false;
    this.maxAutocompleteEntries = options.maxAutocompleteEntries ?? 100;
    this.enableAutocomplete = options.enableAutocomplete !== false;
    this._onCopy = options.onCopy;
    this._onPasteRequest = options.onPasteRequest;
    this._onInterrupt = options.onInterrupt;
  }

  activate(terminal: TerminalLike): void {
    this.term = terminal;
    this._elementAttached = false;

    this._disposables = [
      terminal.onData((data) => {
        if (this._charPromptResolve) {
          const resolveChar = this._charPromptResolve;
          this._charPromptResolve = null;
          resolveChar(data);
          return;
        }
        this._bufferInput.push(data);
        if (!this._handleDataRunning) {
          void this._handleData();
        }
      }),
      terminal.onResize(async () => {
        if (this._active && !this._readingChar && !this._charPromptResolve) {
          if (this._initRenderPromise) {
            await this._initRenderPromise;
          }
          if (!this._active || this._readingChar || this._charPromptResolve) return;
          // On resize, terminal reflows text; sync cursor row and redraw cleanly.
          this._renderedCursorRow = this._getVisualCoordinates(this._cursor).r;
          await this._redraw(false);
        }
      }),
    ];

    terminal.attachCustomKeyEventHandler((ev: KeyboardEvent) => {
      if (ev.type !== "keydown") return true;

      // Ctrl+C / Cmd+C: copy if there is a selection; otherwise interrupt (Ctrl+C only).
      if ((ev.ctrlKey || ev.metaKey) && !ev.altKey && (ev.code === "KeyC" || ev.key === "c" || ev.key === "C")) {
        if (terminal.hasSelection()) {
          const selected = terminal.getSelection();
          if (selected) {
            this._lastCopiedText = selected;
            copyTextToClipboard(selected);
            if (this._onCopy) this._onCopy(selected);
          }
          terminal.clearSelection();
          return false;
        }
        if (ev.metaKey || ev.shiftKey) return false;
        if (!this._active && this._onInterrupt) {
          this._onInterrupt();
          return false;
        }
        return true;
      }

      // Ctrl+V / Cmd+V: let browser native paste fire onto xterm's textarea.
      if ((ev.ctrlKey || ev.metaKey) && !ev.altKey && (ev.code === "KeyV" || ev.key === "v" || ev.key === "V")) {
        return false;
      }

      // Ctrl+Backspace: delete previous word.
      if (ev.ctrlKey && !ev.altKey && !ev.metaKey && ev.key === "Backspace") {
        this._bufferInput.push("\x17");
        if (!this._handleDataRunning) void this._handleData();
        return false;
      }

      return true;
    });

    if (terminal.element) {
      this._attachElement();
    } else {
      this._setupOpenObserver();
    }
  }

  private _setupOpenObserver(): void {
    const term = this.term;
    if (!term) return;
    const originalOpen = term.open.bind(term);
    term.open = (container: HTMLElement) => {
      originalOpen(container);
      this._attachElement();
    };
  }

  private _attachElement(): void {
    if (this._elementAttached || !this.term || !this.term.element) return;
    this._elementAttached = true;
    if (!this.copyOnSelectRightClickPaste) return;

    const element = this.term.element;
    const onContextMenu = (event: MouseEvent) => {
      void this._handleContextMenu(event);
    };
    element.addEventListener("contextmenu", onContextMenu);
    this._disposables.push({
      dispose: () => element.removeEventListener("contextmenu", onContextMenu),
    });
  }

  private async _handleContextMenu(event: MouseEvent): Promise<void> {
    const term = this.term;
    if (!term) return;
    event.preventDefault();
    if (term.hasSelection()) {
      const selected = term.getSelection();
      if (selected) {
        this._lastCopiedText = selected;
        copyTextToClipboard(selected);
        if (this._onCopy) this._onCopy(selected);
      }
      term.clearSelection();
      return;
    }

    let pastedText = "";
    if (this._onPasteRequest) {
      try {
        const res = await this._onPasteRequest();
        if (typeof res === "string" && res) pastedText = res;
      } catch {
        // Ignore paste handler failures.
      }
    }
    if (!pastedText && this._lastCopiedText) {
      pastedText = this._lastCopiedText;
    }
    if (pastedText) {
      term.paste(pastedText);
    }
  }

  updateIsIncomplete(value?: "bash" | ((input: string) => boolean)): void {
    if (typeof value === "function") {
      this.isIncomplete = value;
    } else if (!value || value === "bash") {
      this.isIncomplete = BashIsIncomplete;
    } else {
      this.isIncomplete = () => false;
    }
  }

  dispose(): void {
    if (this._charPromptResolve) {
      const resolveChar = this._charPromptResolve;
      this._charPromptResolve = null;
      resolveChar("");
    }
    this._active = false;
    this._readingChar = false;
    this._resolve = null;
    this._reject = null;
    this._bufferInput = [];
    for (const d of this._disposables) {
      try {
        d.dispose();
      } catch {
        // Ignore teardown errors.
      }
    }
    this._disposables = [];
    this.term = null;
    this._elementAttached = false;
  }

  getInput(): string {
    return this._input;
  }

  isReading(): boolean {
    return this._active && !this._readingChar;
  }

  async setInput(text: string): Promise<void> {
    const normalized = String(text ?? "").replace(/\r\n/g, "\n").replace(/\r/g, "\n");
    if (!this._active || this._readingChar) {
      this._pendingSetInput = normalized;
      return;
    }
    if (this._initRenderPromise) {
      await this._initRenderPromise;
    }
    if (!this._active || this._readingChar) {
      this._pendingSetInput = normalized;
      return;
    }
    await this._mutateInput(() => {
      this._input = normalized;
      this._cursor = normalized.length;
    });
    this.term?.focus();
  }

  read(prompt = "$ ", continuation = "> "): Promise<string> {
    if (this._readingChar) this._finishRead("");
    if (this._active) return Promise.reject(new Error("Shell is already waiting for input"));
    this._ps1 = prompt;
    this._ps2 = continuation;
    this._active = true;
    this._readingChar = false;
    this._input = "";
    this._cursor = 0;
    this._renderedCursorRow = 0;
    this.history.rewind();

    const initialInput = this._pendingSetInput;
    this._pendingSetInput = null;

    if (initialInput) {
      this._input = initialInput;
      this._cursor = initialInput.length;
    }

    const renderInitial = async () => {
      if (initialInput) {
        await this._renderInput();
      } else {
        await this.writeAsync(this._ps1);
        this._renderedCursorRow = this._getVisualCoordinates(0).r;
      }
    };
    const initPromise = renderInitial().finally(() => {
      if (this._initRenderPromise === initPromise) {
        this._initRenderPromise = null;
      }
    });
    this._initRenderPromise = initPromise;

    return new Promise<string>((resolve, reject) => {
      this._resolve = resolve;
      this._reject = reject;
      void initPromise.then(() => {
        if (this._active && this._bufferInput.length > 0 && !this._handleDataRunning) {
          void this._handleData();
        }
      });
    });
  }

  readChar(prompt = ""): Promise<string> {
    if (this._active) return Promise.reject(new Error("Shell is already waiting for input"));
    this._active = true;
    this._readingChar = true;
    if (prompt) this.term?.write(prompt);
    return new Promise<string>((resolve, reject) => {
      this._resolve = resolve;
      this._reject = reject;
      if (this._bufferInput.length > 0 && !this._handleDataRunning) {
        void this._handleData();
      }
    });
  }

  private async _promptChar(prompt: string): Promise<string> {
    await this.writeAsync(prompt);
    const ch = await new Promise<string>((resolve) => {
      this._charPromptResolve = resolve;
    });
    await this.writeAsync("\r\n");
    return ch;
  }

  writeAsync(data: string): Promise<void> {
    return new Promise<void>((resolve) => {
      if (!this.term) {
        resolve();
        return;
      }
      this.term.write(data, resolve);
    });
  }

  print(text: string): Promise<void> {
    const normalized = String(text ?? "").replace(/\r\n/g, "\n").replace(/\n/g, "\r\n");
    return this.writeAsync(normalized);
  }

  println(text = ""): Promise<void> {
    return this.print(String(text ?? "") + "\r\n");
  }

  async printWide(items: string[], padding = 2): Promise<void> {
    if (items.length === 0) {
      await this.println("");
      return;
    }
    const cols = Math.max(1, this.term?.cols || 80);
    const pad = Math.max(1, padding);
    const maxItem = items.reduce((w, item) => Math.max(w, visualWidth(item)), 0);
    const itemWidth = Math.max(1, maxItem + pad);
    const wideCols = Math.max(1, Math.floor(cols / itemWidth));
    const wideRows = Math.ceil(items.length / wideCols);
    const rows: string[] = [];
    let idx = 0;
    for (let row = 0; row < wideRows; row++) {
      let rowStr = "";
      for (let col = 0; col < wideCols; col++) {
        if (idx < items.length) {
          const item = items[idx++]!;
          const gap = col < wideCols - 1 ? Math.max(1, itemWidth - visualWidth(item)) : 0;
          rowStr += item + " ".repeat(gap);
        }
      }
      rows.push(rowStr.trimEnd());
    }
    await this.println(rows.join("\r\n"));
  }

  abort(print = true): void {
    if (this._charPromptResolve) {
      const resolveChar = this._charPromptResolve;
      this._charPromptResolve = null;
      resolveChar("");
    }
    this._bufferInput = [];
    if (this._active) {
      if (print) this.term?.write("^C\r\n");
      this._input = "";
      this._cursor = 0;
      this._renderedCursorRow = 0;
      this._finishRead("");
    }
  }

  async abortAndClear(): Promise<void> {
    if (this._charPromptResolve) {
      const resolveChar = this._charPromptResolve;
      this._charPromptResolve = null;
      resolveChar("");
    }
    this._bufferInput = [];
    if (this._initRenderPromise) {
      await this._initRenderPromise;
    }
    if (this._active) {
      if (!this._readingChar) {
        await this._clearScreenFromPrompt();
        await this.writeAsync("\x1b[?25h");
      }
      this._input = "";
      this._cursor = 0;
      this._renderedCursorRow = 0;
      this._finishRead("");
    }
  }

  addAutocompleteHandler(fn: AutocompleteFn, ...args: unknown[]): void {
    this.autocompleteHandlers.push({ fn, args });
  }

  removeAutocompleteHandler(fn: AutocompleteFn): void {
    const idx = this.autocompleteHandlers.findIndex((h) => h.fn === fn);
    if (idx !== -1) this.autocompleteHandlers.splice(idx, 1);
  }

  private async _flushBatch(text: string): Promise<void> {
    if (!text) return;
    await this._mutateInput(() => {
      const head = this._input.substring(0, this._cursor);
      const tail = this._input.substring(this._cursor);
      this._input = head + text + tail;
      this._cursor += text.length;
    });
  }

  private async _handleData(): Promise<void> {
    this._handleDataRunning = true;
    try {
      if (this._initRenderPromise) {
        await this._initRenderPromise;
      }
      while (this._bufferInput.length > 0) {
        if (!this._active) break;

        let data = this._bufferInput.shift()!;
        if (!data) continue;

        if (this._readingChar) {
          this._finishRead(data);
          continue;
        }

        // Unwrap bracketed paste escape markers if present.
        if (data.includes("\x1b[200~") || data.includes("\x1b[201~")) {
          data = data.replaceAll("\x1b[200~", "").replaceAll("\x1b[201~", "");
          if (!data) continue;
        }

        // Normalize CRLF / lone LF from pastes cleanly to CR so lines never double-submit or stall.
        const normalized = data.replace(/\r\n/g, "\r").replace(/\n/g, "\r");
        let pos = 0;
        let pendingBatch = "";
        let finishedEarly = false;

        while (pos < normalized.length) {
          const ch = normalized[pos]!;

          // Parse inline ANSI escape sequences (handles both single-key and coalesced chunks).
          if (ch === "\x1b") {
            if (pendingBatch.length > 0) {
              await this._flushBatch(pendingBatch);
              pendingBatch = "";
            }
            const rest = normalized.slice(pos);
            let seqLen = 1;
            if (rest.length >= 2 && rest[1] === "[") {
              // CSI sequence: ESC [ <param bytes 0x30..0x3f>* <intermediate 0x20..0x2f>* <final 0x40..0x7e>
              let k = 2;
              while (k < rest.length && rest.charCodeAt(k) >= 0x30 && rest.charCodeAt(k) <= 0x3f) k++;
              while (k < rest.length && rest.charCodeAt(k) >= 0x20 && rest.charCodeAt(k) <= 0x2f) k++;
              if (k < rest.length && rest.charCodeAt(k) >= 0x40 && rest.charCodeAt(k) <= 0x7e) {
                seqLen = k + 1;
              } else {
                seqLen = Math.min(rest.length, 2);
              }
            } else if (rest.length >= 3 && rest[1] === "O" && /[A-Za-z]/.test(rest[2]!)) {
              seqLen = 3;
            } else if (rest.length >= 2) {
              seqLen = 2;
            }
            const seq = rest.slice(0, seqLen);
            pos += seqLen;
            if (seqLen > 1) {
              await this._handleAnsi(seq);
            }
            continue;
          }

          const ord = ch.charCodeAt(0);
          const isControl = ord < 0x20 || ord === 0x7f;

          if (!isControl) {
            // Accumulate contiguous printable text until the next control/escape char.
            let end = pos + 1;
            while (end < normalized.length) {
              const nextOrd = normalized.charCodeAt(end);
              if (nextOrd < 0x20 || nextOrd === 0x7f) break;
              end++;
            }
            pendingBatch += normalized.slice(pos, end);
            pos = end;
            continue;
          }

          if (pendingBatch.length > 0) {
            await this._flushBatch(pendingBatch);
            pendingBatch = "";
          }
          pos++;

          if (ord === 0x03) {
            // Ctrl+C
            await this._handleInterrupt();
            finishedEarly = true;
            break;
          }

          if (ord === 0x04) {
            // Ctrl+D: delete char at cursor when non-empty; signal EOF when empty.
            if (this._input.length === 0) {
              this._active = false;
              this._renderedCursorRow = 0;
              const reject = this._reject;
              this._resolve = null;
              this._reject = null;
              if (reject) reject(new Error("EOF"));
              finishedEarly = true;
              break;
            }
            await this._handleDeleteForwardChar();
            continue;
          }

          if (ord === 0x0c) {
            // Ctrl+L: clear viewport and redraw active prompt cleanly.
            await this.writeAsync("\x1b[2J\x1b[H");
            this._renderedCursorRow = 0;
            await this._redraw(true);
            continue;
          }

          if (ord === 0x01) {
            // Ctrl+A
            await this._mutateInput(() => {
              this._cursor = 0;
            });
            continue;
          }
          if (ord === 0x05) {
            // Ctrl+E
            await this._mutateInput(() => {
              this._cursor = this._input.length;
            });
            continue;
          }
          if (ord === 0x02) {
            // Ctrl+B
            await this._moveCursorLeft();
            continue;
          }
          if (ord === 0x06) {
            // Ctrl+F
            await this._moveCursorRight();
            continue;
          }
          if (ord === 0x10) {
            // Ctrl+P (previous history)
            await this._mutateInput(() => {
              const prev = this.history.getPrevious(this._input);
              this._input = prev;
              this._cursor = prev.length;
            });
            continue;
          }
          if (ord === 0x0e) {
            // Ctrl+N (next history)
            await this._mutateInput(() => {
              const next = this.history.getNext();
              this._input = next;
              this._cursor = next.length;
            });
            continue;
          }
          if (ord === 0x17) {
            // Ctrl+W
            await this._handleDeleteWordBackward();
            continue;
          }
          if (ord === 0x15) {
            // Ctrl+U
            await this._mutateInput(() => {
              this._input = this._input.substring(this._cursor);
              this._cursor = 0;
            });
            continue;
          }
          if (ord === 0x0b) {
            // Ctrl+K
            await this._mutateInput(() => {
              this._input = this._input.substring(0, this._cursor);
            });
            continue;
          }
          if (ord === 0x7f || ord === 0x08) {
            // Backspace
            await this._handleBackspace();
            continue;
          }
          if (ord === 0x09) {
            // Tab
            await this._handleAutocomplete();
            continue;
          }
          if (ord === 0x0d) {
            // Enter
            const finished = await this._handleEnter();
            if (finished) {
              const remainder = normalized.slice(pos);
              if (remainder) {
                this._bufferInput.unshift(remainder);
              }
              finishedEarly = true;
              break;
            }
            continue;
          }
        }

        if (!finishedEarly && pendingBatch.length > 0) {
          await this._flushBatch(pendingBatch);
        }
      }
    } finally {
      this._handleDataRunning = false;
    }
  }

  private async _moveCursorLeft(): Promise<void> {
    if (this._cursor <= 0) return;
    await this._mutateInput(() => {
      const textBefore = this._input.substring(0, this._cursor);
      const segs = splitGraphemes(textBefore);
      const lastLen = segs.length > 0 ? segs[segs.length - 1]!.length : 1;
      this._cursor = Math.max(0, this._cursor - lastLen);
    });
  }

  private async _moveCursorRight(): Promise<void> {
    if (this._cursor >= this._input.length) return;
    await this._mutateInput(() => {
      const textAfter = this._input.substring(this._cursor);
      const segs = splitGraphemes(textAfter);
      const firstLen = segs.length > 0 ? segs[0]!.length : 1;
      this._cursor = Math.min(this._input.length, this._cursor + firstLen);
    });
  }

  private async _handleDeleteWordBackward(): Promise<void> {
    if (this._cursor === 0) return;
    const boundary = closestLeftBoundary(this._input, this._cursor);
    await this._mutateInput(() => {
      this._input = this._input.substring(0, boundary) + this._input.substring(this._cursor);
      this._cursor = boundary;
    });
  }

  private async _handleDeleteWordForward(): Promise<void> {
    if (this._cursor >= this._input.length) return;
    const boundary = closestRightBoundary(this._input, this._cursor);
    await this._mutateInput(() => {
      this._input = this._input.substring(0, this._cursor) + this._input.substring(boundary);
    });
  }

  private async _handleDeleteForwardChar(): Promise<void> {
    if (this._cursor >= this._input.length) return;
    await this._mutateInput(() => {
      const textAfter = this._input.substring(this._cursor);
      const segs = splitGraphemes(textAfter);
      const lenToDelete = segs.length > 0 ? segs[0]!.length : 1;
      this._input =
        this._input.substring(0, this._cursor) +
        this._input.substring(this._cursor + lenToDelete);
    });
  }

  private _finishRead(res: string): void {
    this._active = false;
    this._readingChar = false;
    const resolve = this._resolve;
    this._resolve = null;
    this._reject = null;
    if (resolve) resolve(res);
  }

  private async _handleEnter(): Promise<boolean> {
    if (this.isIncomplete(this._input)) {
      await this._mutateInput(() => {
        const head = this._input.substring(0, this._cursor);
        const tail = this._input.substring(this._cursor);
        this._input = head + "\n" + tail;
        this._cursor += 1;
      });
      return false;
    }
    // Move cursor to visual end of multi-line input before advancing to the output line.
    if (this._cursor < this._input.length) {
      await this._mutateInput(() => {
        this._cursor = this._input.length;
      });
    }
    await this.writeAsync("\r\n");
    const cmd = this._input;
    this._input = "";
    this._cursor = 0;
    this._renderedCursorRow = 0;
    this.history.push(cmd);
    this._finishRead(cmd);
    return true;
  }

  private async _handleBackspace(): Promise<void> {
    if (this._cursor <= 0) return;
    await this._mutateInput(() => {
      const textBefore = this._input.substring(0, this._cursor);
      const segs = splitGraphemes(textBefore);
      const charsToDelete = segs.length > 0 ? segs[segs.length - 1]!.length : 1;
      this._input =
        this._input.substring(0, this._cursor - charsToDelete) +
        this._input.substring(this._cursor);
      this._cursor -= charsToDelete;
    });
  }

  private async _handleInterrupt(): Promise<void> {
    if (this._cursor < this._input.length) {
      await this._mutateInput(() => {
        this._cursor = this._input.length;
      });
    }
    await this.writeAsync("^C\r\n");
    this._input = "";
    this._cursor = 0;
    this._renderedCursorRow = 0;
    this.history.rewind();
    this._finishRead("");
  }

  private async _handleAnsi(data: string): Promise<void> {
    const code = data.substring(1);
    switch (code) {
      case "[D": // Left
        await this._moveCursorLeft();
        break;
      case "[C": // Right
        await this._moveCursorRight();
        break;
      case "[A": // Up
        await this._mutateInput(() => {
          const prev = this.history.getPrevious(this._input);
          this._input = prev;
          this._cursor = prev.length;
        });
        break;
      case "[B": // Down
        await this._mutateInput(() => {
          const next = this.history.getNext();
          this._input = next;
          this._cursor = next.length;
        });
        break;
      case "[H":
      case "OH":
      case "[1~":
      case "[7~": // Home
        await this._mutateInput(() => {
          this._cursor = 0;
        });
        break;
      case "[F":
      case "OF":
      case "[4~":
      case "[8~": // End
        await this._mutateInput(() => {
          this._cursor = this._input.length;
        });
        break;
      case "[3~": // Delete
        await this._handleDeleteForwardChar();
        break;
      case "[3;5~": // Ctrl+Delete
      case "d": // Alt+D
      case "D":
        await this._handleDeleteWordForward();
        break;
      case "b": // Alt+B
      case "B":
      case "[1;5D": // Ctrl+Left
      case "[1;3D": // Alt+Left
      case "[5D":
      case "[3D": {
        const leftBoundary = closestLeftBoundary(this._input, this._cursor);
        await this._mutateInput(() => {
          this._cursor = leftBoundary;
        });
        break;
      }
      case "f": // Alt+F
      case "F":
      case "[1;5C": // Ctrl+Right
      case "[1;3C": // Alt+Right
      case "[5C":
      case "[3C": {
        const rightBoundary = closestRightBoundary(this._input, this._cursor);
        await this._mutateInput(() => {
          this._cursor = rightBoundary;
        });
        break;
      }
      case "\x7f": // Alt+Backspace / Ctrl+Backspace
      case "\x08":
        await this._handleDeleteWordBackward();
        break;
      default:
        break;
    }
  }

  private async _handleAutocomplete(): Promise<void> {
    if (!this.enableAutocomplete || this.autocompleteHandlers.length === 0) return;

    const inputFragment = this._input.substring(0, this._cursor);
    const candidates = await collectAutocompleteCandidates(
      this.autocompleteHandlers,
      inputFragment,
    );
    if (!this._active || this._readingChar) return;

    candidates.sort();

    // Zero matches: stay quiet and never insert stray spaces.
    if (candidates.length === 0) {
      return;
    }

    const lastToken = getLastToken(inputFragment);

    if (candidates.length === 1) {
      const match = candidates[0]!;
      const nextChar = this._input[this._cursor] ?? "";
      const isDirLike = match.endsWith("/") || match.endsWith("\\") || /[\\/]['"]$/.test(match);
      const addSpace = !isDirLike && (!nextChar || !/\s/.test(nextChar));
      const replacement = match + (addSpace ? " " : "");
      const tokenStart = this._cursor - lastToken.length;
      if (replacement !== lastToken) {
        await this._mutateInput(() => {
          this._input =
            this._input.substring(0, tokenStart) +
            replacement +
            this._input.substring(this._cursor);
          this._cursor = tokenStart + replacement.length;
        });
      }
      return;
    }

    const sharedFragment = getSharedFragment(inputFragment, candidates);
    if (sharedFragment && sharedFragment !== lastToken) {
      const normShared = unquoteToken(sharedFragment).replace(/\\/g, "/");
      const normTok = unquoteToken(lastToken).replace(/\\/g, "/");
      const hasMoreChars = normShared.length > normTok.length;
      const normalizedSlash = lastToken.includes("\\") && !sharedFragment.includes("\\");
      if (hasMoreChars || normalizedSlash) {
        const tokenStart = this._cursor - lastToken.length;
        await this._mutateInput(() => {
          this._input =
            this._input.substring(0, tokenStart) +
            sharedFragment +
            this._input.substring(this._cursor);
          this._cursor = tokenStart + sharedFragment.length;
        });
      }
    }

    if (candidates.length <= this.maxAutocompleteEntries) {
      await this._printAndRestartPrompt(async () => {
        await this.printWide(candidates);
      });
      return;
    }

    await this._printAndRestartPrompt(async () => {
      const yn = await this._promptChar(
        `Display all ${candidates.length} possibilities? (y or n) `,
      );
      if (yn === "y" || yn === "Y") {
        await this.printWide(candidates);
      }
    });
  }

  private async _printAndRestartPrompt(callback: () => Promise<void> | void): Promise<void> {
    const savedCursor = this._cursor;
    const savedInput = this._input;
    if (this._cursor < this._input.length) {
      await this._mutateInput(() => {
        this._cursor = this._input.length;
      });
    }
    await this.writeAsync("\r\n");
    await callback();
    if (!this._active) return;
    this._input = savedInput;
    this._cursor = savedCursor;
    this._renderedCursorRow = 0;
    await this._redraw(true);
  }

  private _getVisualCoordinates(targetCursorPos: number): VisualCoords {
    const cols = Math.max(1, this.term?.cols || 80);
    const parts = this._input.split("\n");
    const clampedPos = Math.max(0, Math.min(targetCursorPos, this._input.length));
    let visualRows = 0;
    let currentIndex = 0;
    let targetRow = 0;
    let targetCol = 0;
    let pendingWrap = false;
    let found = false;

    for (let i = 0; i < parts.length; i++) {
      const part = parts[i]!;
      const prompt = i === 0 ? this._ps1 : this._ps2;
      const promptLen = visualWidth(prompt);
      const partLen = visualWidth(part);
      const fullLen = promptLen + partLen;
      const visualLinesThisPart = Math.max(1, Math.ceil(fullLen / cols));

      const rawLen = part.length;
      const partEnd = currentIndex + rawLen;

      if (!found && clampedPos <= partEnd) {
        const rel = clampedPos - currentIndex;
        const dist = promptLen + visualWidth(part.substring(0, rel));
        if (dist > 0 && dist % cols === 0 && rel === rawLen) {
          targetRow = visualRows + Math.floor((dist - 1) / cols);
          targetCol = cols - 1;
          pendingWrap = true;
        } else {
          targetRow = visualRows + Math.floor(dist / cols);
          targetCol = dist % cols;
          pendingWrap = false;
        }
        found = true;
      }

      visualRows += visualLinesThisPart;
      currentIndex += rawLen + 1;
    }

    if (!found) {
      const lastPart = parts[parts.length - 1] ?? "";
      const lastPrompt = parts.length === 1 ? this._ps1 : this._ps2;
      const dist = visualWidth(lastPrompt) + visualWidth(lastPart);
      const lastRows = Math.max(1, Math.ceil(dist / cols));
      const baseRow = Math.max(0, visualRows - lastRows);
      if (dist > 0 && dist % cols === 0) {
        targetRow = baseRow + Math.floor((dist - 1) / cols);
        targetCol = cols - 1;
        pendingWrap = true;
      } else {
        targetRow = baseRow + Math.floor(dist / cols);
        targetCol = dist % cols;
        pendingWrap = false;
      }
    }

    return { rows: visualRows, r: targetRow, c: targetCol, pendingWrap };
  }

  private async _clearScreenFromPrompt(): Promise<void> {
    await this.writeAsync("\x1b[?25l");
    if (this._renderedCursorRow > 0) {
      await this.writeAsync(`\x1b[${this._renderedCursorRow}A`);
    }
    await this.writeAsync("\r\x1b[J");
    this._renderedCursorRow = 0;
  }

  private async _mutateInput(fn: () => void): Promise<void> {
    await this._clearScreenFromPrompt();
    fn();
    await this._renderInput();
  }

  private async _redraw(forceFirst = false): Promise<void> {
    if (forceFirst) {
      await this.writeAsync("\x1b[?25l\r\x1b[J");
      this._renderedCursorRow = 0;
    } else {
      await this._clearScreenFromPrompt();
    }
    await this._renderInput();
  }

  private async _renderInput(): Promise<void> {
    const parts = this._input.split("\n");
    let buf = "";
    for (let i = 0; i < parts.length; i++) {
      buf += (i === 0 ? this._ps1 : this._ps2) + parts[i]!;
      if (i < parts.length - 1) buf += "\r\n";
    }
    await this.writeAsync(buf);

    const endCoords = this._getVisualCoordinates(this._input.length);
    const targetCoords = this._getVisualCoordinates(this._cursor);

    if (this._cursor === this._input.length && targetCoords.pendingWrap) {
      this._renderedCursorRow = targetCoords.r;
      await this.writeAsync("\x1b[?25h");
      return;
    }

    const up = endCoords.r - targetCoords.r;
    if (up > 0) await this.writeAsync(`\x1b[${up}A`);
    await this.writeAsync("\r");
    if (targetCoords.c > 0) await this.writeAsync(`\x1b[${targetCoords.c}C`);
    this._renderedCursorRow = targetCoords.r;
    await this.writeAsync("\x1b[?25h");
  }
}
