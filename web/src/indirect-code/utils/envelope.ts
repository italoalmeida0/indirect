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

const INJECTED_TOOL_BLOCK_RE =
  /^[ \t]*(?:<system-reminder>[\s\S]*?<\/system-reminder>|<repository-context\b([^>]*)>[\s\S]*?<\/repository-context\s*>|<RULE\[([^\]]+)\]>[\s\S]*?<\/RULE\[[^\]]+\]>)[ \t]*$/gim;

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

/**
 * Strips daemon-injected synthetic XML blocks that can ride inside `tool_result`
 * bodies (e.g. `<system-reminder>` error nudges, `<repository-context>` nested
 * `AGENTS.md` / untrusted repo rules, and `<RULE[...]>` trusted path rules) so
 * they never leak into error banners or `<CodeBlock>` contents (live or on WAL
 * reload). Also returns deduplicated loaded rule source names for quiet footer
 * metadata.
 */
export function stripInjectedToolContext(body: string): StrippedToolContext {
  if (typeof body !== "string" || !body) {
    return { body: body || "", loadedRuleSources: [] };
  }
  if (
    !body.includes("<system-reminder") &&
    !body.includes("<repository-context") &&
    !body.includes("<RULE[") &&
    !body.includes("<SYSTEM-REMINDER") &&
    !body.includes("<REPOSITORY-CONTEXT") &&
    !body.includes("<rule[")
  ) {
    return { body, loadedRuleSources: [] };
  }

  const spans: Array<{ start: number; end: number }> = [];
  const loadedRuleSources: string[] = [];
  const seenSources = new Set<string>();
  const addSource = (src?: string) => {
    const clean = (src || "").trim();
    if (!clean || clean === "repository-rules-index" || seenSources.has(clean)) return;
    seenSources.add(clean);
    loadedRuleSources.push(clean);
  };

  INJECTED_TOOL_BLOCK_RE.lastIndex = 0;
  let m: RegExpExecArray | null;
  while ((m = INJECTED_TOOL_BLOCK_RE.exec(body)) !== null) {
    const matched = m[0];
    const repoAttrs = m[1];
    const ruleSource = m[2];
    if (repoAttrs !== undefined) {
      // Only strip daemon-injected <repository-context> tags carrying source= or trust=.
      if (!/\b(?:source|trust)\s*=/i.test(repoAttrs)) {
        continue;
      }
      const srcMatch = /\bsource\s*=\s*"((?:\\.|[^"\\])*)"/i.exec(repoAttrs);
      if (srcMatch?.[1]) {
        addSource(unescapeGoDoubleQuoted(srcMatch[1]));
      }
    } else if (ruleSource !== undefined) {
      addSource(ruleSource);
    }
    spans.push({ start: m.index, end: m.index + matched.length });
  }

  if (spans.length === 0) {
    return { body, loadedRuleSources };
  }

  // Merge adjacent injected blocks separated only by blank lines/whitespace into one cluster.
  const clusters: Array<{ start: number; end: number }> = [];
  for (const sp of spans) {
    const prev = clusters[clusters.length - 1];
    if (prev && /^[ \t\r\n]*$/.test(body.slice(prev.end, sp.start))) {
      prev.end = sp.end;
    } else {
      clusters.push({ ...sp });
    }
  }

  let out = "";
  let cursor = 0;
  for (let i = 0; i < clusters.length; i++) {
    let start = clusters[i]!.start;
    let end = clusters[i]!.end;

    // If only trailing whitespace/newlines remain after the final cluster, absorb them.
    if (i === clusters.length - 1 && /^[ \t\r\n]*$/.test(body.slice(end))) {
      end = body.length;
    }

    if (start === 0) {
      // Leading cluster: also consume any blank-line separator before real body text.
      const leadSep = /^(?:\r?\n)+/.exec(body.slice(end));
      if (leadSep) end += leadSep[0].length;
    } else {
      // Non-leading cluster: consume the single line break that introduced the cluster.
      if (start >= 2 && body[start - 2] === "\r" && body[start - 1] === "\n") {
        start -= 2;
      } else if (start >= 1 && body[start - 1] === "\n") {
        start -= 1;
      }
    }

    if (start > cursor) {
      out += body.slice(cursor, start);
    }
    cursor = Math.max(cursor, end);
  }
  if (cursor < body.length) {
    out += body.slice(cursor);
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
