import type { SecretEntry } from "../daemon-protocol";

export type SecretNameResult =
  | { ok: true; name: string }
  | { ok: false; error: string };

export interface RawSecretsParseError {
  line: number;
  message: string;
}

export type RawSecretsParseResult =
  | { ok: true; entries: SecretEntry[] }
  | { ok: false; errors: RawSecretsParseError[] };

const MAX_SECRET_NAME_LEN = 128;
const ALLOWED_RAW_CHARS_RE = /^[A-Za-z0-9_.\- ]+$/;
const CANONICAL_SECRET_NAME_RE = /^[A-Z][A-Z0-9_]*$/;

/**
 * Strictly validates and normalizes a secret key name to ASCII SCREAMING_SNAKE_CASE.
 * Rejects any non-ASCII character (accents, Unicode, emojis), control characters,
 * disallowed punctuation, leading digits, empty inputs, and names > 128 chars.
 */
export function normalizeSecretName(raw: string): SecretNameResult {
  const trimmed = raw.trim();
  if (!trimmed) {
    return { ok: false, error: "Secret name is required." };
  }

  for (let i = 0; i < trimmed.length; i++) {
    const code = trimmed.charCodeAt(i);
    if (code > 127 || code < 32 || code === 127) {
      return {
        ok: false,
        error: "Secret names must use ASCII characters only (no accents or Unicode).",
      };
    }
  }

  if (!ALLOWED_RAW_CHARS_RE.test(trimmed)) {
    return {
      ok: false,
      error: "Secret names may only use ASCII letters, digits, underscores, hyphens, dots, or spaces.",
    };
  }

  const normalized = trimmed
    .replace(/([a-z0-9])([A-Z])/g, "$1_$2")
    .replace(/([A-Z]+)([A-Z][a-z])/g, "$1_$2")
    .replace(/[-. ]+/g, "_")
    .toUpperCase()
    .replace(/_+/g, "_")
    .replace(/^_+|_+$/g, "");

  if (!normalized) {
    return { ok: false, error: "Secret name must contain at least one ASCII letter." };
  }
  if (normalized.length > MAX_SECRET_NAME_LEN) {
    return {
      ok: false,
      error: `Secret name must be ${MAX_SECRET_NAME_LEN} characters or fewer.`,
    };
  }
  if (!CANONICAL_SECRET_NAME_RE.test(normalized)) {
    return {
      ok: false,
      error: "Secret name must start with an ASCII letter (A-Z).",
    };
  }

  return { ok: true, name: normalized };
}

/** Formats the runtime tool-boundary placeholder for a secret key. */
export function formatSecretPlaceholder(name: string): string {
  return `$[SECRET:${name}]$`;
}

const SECRET_PLACEHOLDER_RE = /\$\[SECRET:([A-Za-z][A-Za-z0-9_]{0,127})\]\$/g;

/**
 * Extracts unique secret placeholder names (`$[SECRET:NAME]$`) from a prompt or
 * tool payload in order of first appearance.
 */
export function extractSecretPlaceholderNames(text: string): string[] {
  if (!text || !text.includes("$[SECRET:")) return [];
  const seen = new Set<string>();
  const out: string[] = [];
  SECRET_PLACEHOLDER_RE.lastIndex = 0;
  let match: RegExpExecArray | null;
  while ((match = SECRET_PLACEHOLDER_RE.exec(text)) !== null) {
    const rawName = match[1];
    if (!rawName || seen.has(rawName)) continue;
    seen.add(rawName);
    out.push(rawName);
  }
  return out;
}

/**
 * Returns a non-blocking warning when a secret value is very short
 * (<= 2 characters, or <= 3 ASCII characters), because literal reverse
 * redaction could match common substrings in tool outputs.
 */
export function shortSecretValueWarning(value: string): string | null {
  if (!value) return null;
  const charCount = Array.from(value).length;
  let asciiOnly = true;
  for (let i = 0; i < value.length; i++) {
    if (value.charCodeAt(i) > 127) {
      asciiOnly = false;
      break;
    }
  }
  if (charCount <= 2 || (charCount <= 3 && asciiOnly)) {
    return `Very short value (${charCount} ${charCount === 1 ? "char" : "chars"}) — reverse redaction may match common text in tool outputs.`;
  }
  return null;
}

/**
 * Serializes secret entries to raw text mode:
 * - `ask: false` -> `NAME=VALUE`
 * - `ask: true`  -> `NAME:VALUE`
 */
export function formatRawSecretsText(entries: readonly SecretEntry[]): string {
  return entries
    .map((entry) => (entry.ask ? `${entry.name}:${entry.value}` : `${entry.name}=${entry.value}`))
    .join("\n");
}

/**
 * Parses raw text mode into normalized secret entries.
 * - Blank/whitespace lines and `#` comment lines are ignored.
 * - First delimiter (`=` or `:`) decides mode: `=` -> `ask: false`, `:` -> `ask: true`.
 * - Everything strictly after the first delimiter is preserved verbatim as the value.
 * - Keys are validated & normalized via `normalizeSecretName`; duplicate normalized keys fail.
 */
export function parseRawSecretsText(raw: string): RawSecretsParseResult {
  const lines = raw.split(/\r?\n/);
  const entries: SecretEntry[] = [];
  const errors: RawSecretsParseError[] = [];
  const seen = new Map<string, number>();

  for (let i = 0; i < lines.length; i++) {
    const lineNum = i + 1;
    const line = lines[i]!;
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith("#")) continue;

    const eqIdx = line.indexOf("=");
    const colonIdx = line.indexOf(":");
    let delimIdx: number;
    let ask: boolean;

    if (eqIdx === -1 && colonIdx === -1) {
      errors.push({
        line: lineNum,
        message: "Expected NAME=VALUE (auto) or NAME:VALUE (ask)",
      });
      continue;
    } else if (eqIdx !== -1 && (colonIdx === -1 || eqIdx < colonIdx)) {
      delimIdx = eqIdx;
      ask = false;
    } else {
      delimIdx = colonIdx;
      ask = true;
    }

    const rawKey = line.slice(0, delimIdx);
    const value = line.slice(delimIdx + 1);
    const keyRes = normalizeSecretName(rawKey);
    if (!keyRes.ok) {
      errors.push({ line: lineNum, message: keyRes.error });
      continue;
    }

    const prevLine = seen.get(keyRes.name);
    if (prevLine !== undefined) {
      errors.push({
        line: lineNum,
        message: `Duplicate secret "${keyRes.name}" (already defined on line ${prevLine}).`,
      });
      continue;
    }

    seen.set(keyRes.name, lineNum);
    entries.push({ name: keyRes.name, value, ask });
  }

  if (errors.length > 0) {
    return { ok: false, errors };
  }
  return { ok: true, entries };
}
