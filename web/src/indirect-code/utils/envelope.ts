/**
 * Pseudo-XML tool-result envelope (mirror of the daemon's
 * packages/core/envelope.go). The daemon wraps every tool result as:
 *
 *   <tool_result type="ok" exit="0">pure tool output</tool_result>
 *   <tool_result type="error">permission denied: …</tool_result>
 *
 * The body is ONLY tool content; system metadata lives in attributes
 * (exit, status, page, next, truncated, job_id, info, ...). The frontend
 * strips the envelope for display and surfaces the facts as a footer line,
 * so the human transcript never shows raw XML.
 */

export type ToolEnvelope = {
  type: "ok" | "error";
  attrs: Record<string, string>;
  body: string;
};

const OPEN = "<tool_result";
const CLOSE = "</tool_result>";

function unescapeAttr(v: string): string {
  return v
    .replace(/&gt;/g, ">")
    .replace(/&lt;/g, "<")
    .replace(/&quot;/g, '"')
    .replace(/&amp;/g, "&");
}

/** Mirrors the daemon's UnescapeEnvelopeBody (packages/core/envelope.go):
 * the daemon escapes only the two spoofable sequences (`<tool_result`,
 * `</tool_result`) — the trailing `>` is NOT escaped — so an escaped marker
 * arriving on the wire unescapes with a plain replace, never requiring
 * `&gt;` to appear anywhere. */
function unescapeBody(s: string): string {
  return s.replace(/&lt;\/tool_result/g, "</tool_result").replace(/&lt;tool_result/g, "<tool_result");
}

/** Parse one envelope. Returns null when text is not an envelope (legacy
 * transcripts predate the format and pass through unchanged). */
export function parseToolEnvelope(text: string): ToolEnvelope | null {
  if (typeof text !== "string" || !text.startsWith(OPEN)) return null;
  let i = OPEN.length;
  let type: ToolEnvelope["type"] = "ok";
  const attrs: Record<string, string> = {};
  while (i < text.length) {
    while (i < text.length && (text[i] === " " || text[i] === "\t")) i++;
    if (i < text.length && text[i] === ">") {
      i++;
      break;
    }
    const keyStart = i;
    while (i < text.length && text[i] !== "=" && text[i] !== " " && text[i] !== ">") i++;
    const key = text.slice(keyStart, i);
    if (i >= text.length || text[i] !== "=" || text[i + 1] !== '"') return null;
    i += 2;
    const valStart = i;
    while (i < text.length && text[i] !== '"') i++;
    if (i >= text.length) return null;
    const val = unescapeAttr(text.slice(valStart, i));
    i++;
    // Unknown attributes (duration, started_at, ...) are kept for toolDetails
    // but never break parsing: a stray attr must not leak the envelope text
    // into the rendered body.
    if (key === "type") type = val === "error" ? "error" : "ok";
    else if (key) attrs[key] = val;
  }
  const end = text.indexOf(CLOSE, i);
  if (end < 0) return null;
  return { type, attrs, body: unescapeBody(text.slice(i, end)) };
}

/** One fact about the tool call (exit code, page range, …) for the footer. */
export interface FooterFact {
  label: string;
  tone?: "ok" | "fail" | "muted";
}

export interface StrippedToolContext {
  body: string;
  loadedRuleSources: string[];
}

function unescapeGoDoubleQuoted(raw: string): string {
  return raw.replace(/\\(["\\ntr])/g, (_m, ch: string) => {
    switch (ch) {
      case "n":
        return "\n";
      case "t":
        return "\t";
      case "r":
        return "\r";
      default:
        return ch;
    }
  });
}

function isLineStart(s: string, idx: number): boolean {
  let i = idx - 1;
  while (i >= 0 && (s[i] === " " || s[i] === "\t")) i--;
  return i < 0 || s[i] === "\n";
}

function lineStartIndex(s: string, idx: number): number {
  let i = idx;
  while (i > 0 && s[i - 1] !== "\n") i--;
  return i;
}

function findLastCloseRepoTagEnd(lower: string, beforeIdx: number): number {
  let pos = beforeIdx;
  while (pos > 0) {
    const idx = lower.lastIndexOf("</repository-context", pos - 1);
    if (idx < 0) return -1;
    let j = idx + "</repository-context".length;
    while (j < beforeIdx && (lower[j] === " " || lower[j] === "\t")) j++;
    if (j < beforeIdx && lower[j] === ">") {
      return j + 1;
    }
    pos = idx;
  }
  return -1;
}

/**
 * Peels one daemon-injected block from the tail of `slice` (which has already
 * been trimmed of trailing whitespace). Tail-anchored backward search guarantees:
 *  - Mid-file source/docs mentioning these tags are NEVER touched.
 *  - Unattributed literal `<repository-context>` tags NEVER swallow real blocks.
 *  - `<RULE[...]>` matches its exact closing tag so paths like `app/[id]/AGENTS.md` work.
 *  - Literal `<system-reminder>` earlier in a file NEVER swallows code up to an EOF nudge.
 */
function peelTrailingInjectedBlock(
  slice: string,
  lower: string,
): { start: number; source?: string } | null {
  const len = slice.length;
  if (len === 0) return null;

  // 1. Trailing </system-reminder>
  const sysCloseLen = "</system-reminder>".length;
  if (len >= sysCloseLen && lower.endsWith("</system-reminder>")) {
    const closePos = len - sysCloseLen;
    const closeAtLineStart = isLineStart(slice, closePos);
    const closeLineStart = lineStartIndex(slice, closePos);
    const prevClose = lower.lastIndexOf("</system-reminder>", closePos - 1);
    const searchFloor = prevClose >= 0 ? prevClose + sysCloseLen : 0;
    let pos = closePos;
    while (pos >= searchFloor) {
      const openIdx = lower.lastIndexOf("<system-reminder>", pos - 1);
      if (openIdx < searchFloor) break;
      if (isLineStart(slice, openIdx)) {
        const openLineStart = lineStartIndex(slice, openIdx);
        if (closeAtLineStart || openLineStart === closeLineStart) {
          return { start: openLineStart };
        }
      }
      pos = openIdx;
    }
    return null;
  }

  // 2. Trailing </repository-context\s*>
  const repoCloseMatch = /<\/repository-context[ \t]*>$/i.exec(slice);
  if (repoCloseMatch) {
    const closePos = repoCloseMatch.index;
    const closeAtLineStart = isLineStart(slice, closePos);
    const closeLineStart = lineStartIndex(slice, closePos);
    const prevCloseEnd = findLastCloseRepoTagEnd(lower, closePos);
    const searchFloor = prevCloseEnd >= 0 ? prevCloseEnd : 0;
    let pos = closePos;
    while (pos >= searchFloor) {
      const openIdx = lower.lastIndexOf("<repository-context", pos - 1);
      if (openIdx < searchFloor) break;
      const afterTag = openIdx + "<repository-context".length;
      const nextCh = slice[afterTag];
      if (
        isLineStart(slice, openIdx) &&
        (nextCh === " " || nextCh === "\t" || nextCh === "\r" || nextCh === "\n" || nextCh === ">")
      ) {
        const gtIdx = slice.indexOf(">", afterTag);
        if (gtIdx >= 0 && gtIdx < closePos) {
          const attrs = slice.slice(afterTag, gtIdx);
          if (/\b(?:source|trust)\s*=/i.test(attrs)) {
            const openLineStart = lineStartIndex(slice, openIdx);
            if (closeAtLineStart || openLineStart === closeLineStart) {
              const srcMatch = /\bsource\s*=\s*"((?:\\.|[^"\\])*)"/i.exec(attrs);
              const source = srcMatch?.[1] ? unescapeGoDoubleQuoted(srcMatch[1]) : undefined;
              return { start: openLineStart, source };
            }
          }
        }
      }
      pos = openIdx;
    }
    return null;
  }

  // 3. Trailing </RULE[source]>
  if (slice.endsWith("]>")) {
    const lastLineStart = slice.lastIndexOf("\n") + 1;
    const closeRel = lower.slice(lastLineStart).lastIndexOf("</rule[");
    if (closeRel >= 0) {
      const closePos = lastLineStart + closeRel;
      const closeAtLineStart = isLineStart(slice, closePos);
      const rawSource = slice.slice(closePos + "</RULE[".length, len - 2);
      if (rawSource && !rawSource.includes("\r") && !rawSource.includes("\n")) {
        const openTagLower = `<rule[${rawSource.toLowerCase()}]>`;
        const closeTagLower = `</rule[${rawSource.toLowerCase()}]>`;
        const prevClose = lower.lastIndexOf(closeTagLower, closePos - 1);
        const searchFloor = prevClose >= 0 ? prevClose + closeTagLower.length : 0;
        let pos = closePos;
        while (pos >= searchFloor) {
          const openIdx = lower.lastIndexOf(openTagLower, pos - 1);
          if (openIdx < searchFloor) break;
          if (isLineStart(slice, openIdx)) {
            const openLineStart = lineStartIndex(slice, openIdx);
            if (closeAtLineStart || openLineStart === lastLineStart) {
              return { start: openLineStart, source: rawSource };
            }
          }
          pos = openIdx;
        }
      }
    }
  }

  return null;
}

/**
 * Strips daemon-injected synthetic XML blocks that can ride at the edges of
 * `tool_result` bodies (`<repository-context>` nested `AGENTS.md` / untrusted
 * repo rules and `<RULE[...]>` trusted path rules iteratively from the tail,
 * plus standalone `<system-reminder>` blocks at the leading/trailing edge) so
 * they never leak into error banners or `<CodeBlock>` contents while preserving
 * mid-file source code verbatim. Also returns deduplicated loaded rule source
 * names in original document order for quiet footer metadata.
 */
export function stripInjectedToolContext(body: string): StrippedToolContext {
  if (typeof body !== "string" || !body) {
    return { body: body || "", loadedRuleSources: [] };
  }
  const lowerFull = body.toLowerCase();
  if (
    !lowerFull.includes("<system-reminder>") &&
    !lowerFull.includes("<repository-context") &&
    !lowerFull.includes("<rule[")
  ) {
    return { body, loadedRuleSources: [] };
  }

  // Pass 1: peel daemon-injected blocks iteratively from the tail.
  let tailCut = body.length;
  let strippedTail = false;
  const tailSourcesReversed: string[] = [];

  while (tailCut > 0) {
    let trimmedEnd = tailCut;
    while (
      trimmedEnd > 0 &&
      (body[trimmedEnd - 1] === " " ||
        body[trimmedEnd - 1] === "\t" ||
        body[trimmedEnd - 1] === "\r" ||
        body[trimmedEnd - 1] === "\n")
    ) {
      trimmedEnd--;
    }
    if (trimmedEnd === 0) break;

    const peeled = peelTrailingInjectedBlock(
      body.slice(0, trimmedEnd),
      lowerFull.slice(0, trimmedEnd),
    );
    if (!peeled) break;

    strippedTail = true;
    if (peeled.source) {
      tailSourcesReversed.push(peeled.source);
    }
    tailCut = peeled.start;
  }

  let out = body;
  if (strippedTail) {
    // Consume the single line break that introduced the stripped tail cluster
    // (preserving any preceding content trailing newline cleanly).
    let cut = tailCut;
    if (cut >= 2 && body[cut - 2] === "\r" && body[cut - 1] === "\n") {
      cut -= 2;
    } else if (cut >= 1 && body[cut - 1] === "\n") {
      cut -= 1;
    }
    out = body.slice(0, cut);
  }

  // Pass 2: peel standalone leading <system-reminder>...</system-reminder> blocks.
  let leadCursor = 0;
  let strippedLead = false;
  while (leadCursor < out.length) {
    const sub = out.slice(leadCursor);
    const m = /^[ \t]*<system-reminder>([\s\S]*?)<\/system-reminder>[ \t]*(?:\r?\n|$)/i.exec(sub);
    if (!m) break;
    // Reject if the inner text contains another opening <system-reminder>,
    // preventing an unclosed literal tag at line 1 from swallowing content up to a later block.
    if (/<system-reminder>/i.test(m[1] || "")) break;
    leadCursor += m[0].length;
    strippedLead = true;
    while (leadCursor < out.length && (out[leadCursor] === "\r" || out[leadCursor] === "\n")) {
      leadCursor++;
    }
  }
  if (strippedLead) {
    out = out.slice(leadCursor);
  }

  const loadedRuleSources: string[] = [];
  const seenSources = new Set<string>();
  for (let i = tailSourcesReversed.length - 1; i >= 0; i--) {
    const clean = (tailSourcesReversed[i] || "").trim();
    if (!clean || clean === "repository-rules-index" || seenSources.has(clean)) continue;
    seenSources.add(clean);
    loadedRuleSources.push(clean);
  }

  return { body: out, loadedRuleSources };
}

/** Structured footer facts for the facts the UI shows (exit/status/
 * duration/…). Empty when there is nothing worth showing. */
export function footerFromAttrs(a: Record<string, string>): FooterFact[] {
  const parts: FooterFact[] = [];
  if (a.exit !== undefined) parts.push({ label: `exit ${a.exit}`, tone: a.exit === "0" ? "muted" : "fail" });
  else if (a.status && a.status !== "background") parts.push({ label: a.status, tone: a.status === "running" ? "ok" : "muted" });
  if (a.duration) parts.push({ label: `Took ${a.duration}`, tone: "muted" });
  if (a.syntax_warning === "true") parts.push({ label: "syntax warning", tone: "fail" });
  if (a.spilled === "true") {
    const spillLines = a.spill_lines !== undefined ? Number(a.spill_lines) : NaN;
    parts.push({
      label:
        Number.isFinite(spillLines) && spillLines > 0
          ? `saved full output (${Math.trunc(spillLines).toLocaleString("en-US")} lines)`
          : "saved full output",
      tone: "muted",
    });
  } else if (a.truncated === "true" && a.page) {
    parts.push({ label: `${a.page} truncated`, tone: "muted" });
  } else if (a.truncated === "true") {
    parts.push({ label: "truncated", tone: "muted" });
  } else if (a.page) {
    parts.push({ label: a.page, tone: "muted" });
  }
  if (a.next && a.spilled !== "true") parts.push({ label: `more lines: offset ${a.next}`, tone: "muted" });
  if (a.info) parts.push({ label: a.info, tone: "muted" });
  return parts;
}

function envelopeFooter(e: ToolEnvelope): FooterFact[] {
  return footerFromAttrs(e.attrs);
}

function loadedRuleFooterFacts(sources: string[]): FooterFact[] {
  if (sources.length === 0) return [];
  const shown = sources.slice(0, 3).map((src) => ({
    label: `Loaded ${src}`,
    tone: "muted" as const,
  }));
  if (sources.length > 3) {
    shown.push({ label: `+${sources.length - 3} more rules`, tone: "muted" });
  }
  return shown;
}

/**
 * Strip the envelope for human display: returns the body plus a footer line
 * of the notable facts. Legacy text (no envelope) is returned unchanged
 * apart from stripping any injected daemon XML context blocks.
 */
/** Strip for display but keep the envelope facts (for UI labels).
 *
 * The envelope may appear ANYWHERE in the text, not just at position 0:
 * streamed/concatenated progress, replayed results and whitespace-prefixed
 * payloads can embed one (or a trailing unclosed fragment). Every segment
 * is removed from the display body so raw XML never leaks into a tool
 * body on any device; the first complete envelope supplies the facts. */
export function stripToolEnvelopeDetailed(text: string): {
  body: string;
  attrs: Record<string, string>;
  footer: FooterFact[];
  loadedRuleSources: string[];
} {
  if (typeof text !== "string") return { body: text, attrs: {}, footer: [], loadedRuleSources: [] };
  // No pre-parse unescape pass: the daemon's escape contract
  // (escapeEnvelopeBody: only `<tool_result` and `</tool_result` become
  // `&lt;tool_result` / `&lt;/tool_result`, the trailing `>` is never escaped)
  // is reversed exactly by parseToolEnvelope's unescapeBody (mirrors
  // UnescapeEnvelopeBody). A defensive pre-parse replace of escaped markers
  // would corrupt wire-form bodies ("use &lt;tool_result> to wrap"): those
  // markers are REAL body content and must survive to the parsed body.
  if (!text.includes(OPEN)) {
    const cleaned = stripInjectedToolContext(text);
    return {
      body: cleaned.body,
      attrs: {},
      footer: loadedRuleFooterFacts(cleaned.loadedRuleSources),
      loadedRuleSources: cleaned.loadedRuleSources,
    };
  }
  let attrs: Record<string, string> = {};
  let footer: FooterFact[] = [];
  let seen = false;
  // Closed segments first (body between the tags), then any trailing
  // unclosed fragment (a partial stream) is dropped entirely.
  const rawBody = text.replace(
    new RegExp(`${OPEN}([\\s\\S]*?)(?:${CLOSE}|$)`, "g"),
    (matched: string, inner: string) => {
      if (seen) return "";
      seen = true;
      // Unclosed opening fragment (partial stream): nothing displayable.
      if (inner.indexOf(">") < 0) return "";
      const e = parseToolEnvelope(matched.endsWith(CLOSE) ? matched : `${matched}${CLOSE}`);
      if (!e) return "";
      attrs = e.attrs;
      footer = envelopeFooter(e);
      return e.body;
    },
  );
  const cleaned = stripInjectedToolContext(rawBody);
  const ruleFacts = loadedRuleFooterFacts(cleaned.loadedRuleSources);
  return {
    body: cleaned.body,
    attrs,
    footer: ruleFacts.length > 0 ? [...footer, ...ruleFacts] : footer,
    loadedRuleSources: cleaned.loadedRuleSources,
  };
}

/** Body without a trailing footer line: the tool's own output only. Older
 * transcripts appended "[exit 0]  [page …]" to the body; that line is stripped
 * so it never renders as output. */
export function bodyWithoutFooter(text: string): string {
  // Only footer-shaped facts (exit/status/duration/page/…) are stripped: a
  // legitimate last output line like "[done]" or "[42]" must survive. Page
  // facts carry the daemon's "start-end/total" range shape, so purely
  // numeric bracket lines (counts, ids, versions) never match.
  const page = String.raw`\d+(?:\.\d+)?(?:-\d+(?:\.\d+)?)?/\d+(?:\.\d+)?`;
  const fact = String.raw`\[(?:exit \d+|running|ok|error|canceled|completed|Took [^\]]+|${page} truncated|${page}|more lines: offset \d+|No output yet\.)\]`;
  const m = new RegExp(`(?:\\n|^)(${fact}(?:  ${fact})*)\\s*$`).exec(text);
  // Cut the footer line AND the newline that introduced it.
  return m ? text.slice(0, m.index) : text;
}
