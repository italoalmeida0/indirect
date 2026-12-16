import { normalizeSkillIcon } from "./skillIcons";

export const SKILL_STEM_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

const WINDOWS_RESERVED_STEMS = new Set([
  "con", "prn", "aux", "nul",
  "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
  "lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
]);

const ALLOWED_GUIDED_KEYS = new Set([
  "name",
  "displayName",
  "description",
  "base",
  "mode",
  "usable",
  "approvalMode",
  "icon",
  "silentNotify",
  "order",
  "permissions",
  "body",
]);

export interface GuidedSkillForm {
  stem: string;
  name: string;
  displayName: string;
  description: string;
  base: boolean;
  mode: "" | "agentic" | "talk";
  icon: string;
  usable: "deny" | "ask" | "yolo";
  approvalMode: "" | "ask" | "yolo";
  silentNotify: boolean;
  templateStem: string;
  templateIsBase: boolean;
  readOnlyPreset: boolean;
  appendBaseBody: boolean;
  body: string;
}

export function createEmptyGuidedForm(): GuidedSkillForm {
  return {
    stem: "",
    name: "",
    displayName: "",
    description: "",
    base: false,
    mode: "",
    icon: "",
    usable: "ask",
    approvalMode: "",
    silentNotify: false,
    templateStem: "",
    templateIsBase: false,
    readOnlyPreset: false,
    appendBaseBody: false,
    body: "",
  };
}

export function slugifySkillStem(raw: string): string {
  return raw
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9_-]+/g, "_")
    .replace(/^[^a-z0-9]+/, "")
    .replace(/_+/g, "_")
    .slice(0, 64);
}

export function validateSkillStem(
  stem: string,
  reservedStems?: ReadonlySet<string>,
): string | null {
  const s = stem.trim();
  if (!s) return "File stem is required.";
  if (!SKILL_STEM_RE.test(s)) {
    return "Use lowercase letters, digits, hyphens, or underscores (1–64 chars, starting with a letter or digit).";
  }
  if (WINDOWS_RESERVED_STEMS.has(s)) {
    return `"${s}" is a reserved operating-system filename.`;
  }
  if (reservedStems?.has(s)) {
    return `"${s}" is reserved by a built-in skill. Choose a different stem.`;
  }
  return null;
}

function escapeTemplateLiteral(raw: string): string {
  return raw
    .replace(/\\/g, "\\\\")
    .replace(/`/g, "\\`")
    .replace(/\$\{/g, "\\${");
}

/**
 * Generates a clean ES module `.js` skill source from guided fields.
 * Enforces JS spread & daemon `decodeSkill` safety:
 * - Extending a `base: true` skill as an add-on explicitly emits `base: false`
 *   and `order: undefined` so spreading `...base` never promotes the add-on
 *   into a base skill or leaks base ordering.
 * - Unsetting `mode` ("Any") or `icon` when extending a template emits
 *   `undefined` (omitted by QuickJS `__gu_snapshot`) instead of `""` because
 *   daemon `decodeSkill` rejects an explicit empty string `mode: ""`.
 * - Creating a base skill always sets `base: true`, `usable: "deny"`, and a
 *   concrete `mode` ("agentic" | "talk").
 */
export function generateSkillSource(form: GuidedSkillForm): string {
  const stem = form.stem.trim();
  const skillName = (form.name.trim() || stem || "custom_skill").replace(/:/g, "_");
  const hasTemplate = Boolean(form.templateStem.trim());
  const tplStem = form.templateStem.trim();
  const lines: string[] = [];

  if (hasTemplate) {
    lines.push(`import base from "skill:${tplStem}";`);
    lines.push("");
  }

  lines.push("export default {");
  if (hasTemplate) {
    lines.push("  ...base,");
  }
  lines.push(`  name: ${JSON.stringify(skillName)},`);
  if (form.displayName.trim()) {
    lines.push(`  displayName: ${JSON.stringify(form.displayName.trim())},`);
  }
  lines.push(`  description: ${JSON.stringify(form.description.trim() || "Custom skill.")},`);

  if (form.base) {
    lines.push("  base: true,");
    lines.push('  usable: "deny",');
    lines.push(`  mode: ${JSON.stringify(form.mode === "talk" ? "talk" : "agentic")},`);
    if (form.approvalMode === "ask" || form.approvalMode === "yolo") {
      lines.push(`  approvalMode: ${JSON.stringify(form.approvalMode)},`);
    }
    if (form.silentNotify) {
      lines.push("  silentNotify: true,");
    } else if (hasTemplate && form.templateIsBase) {
      lines.push("  silentNotify: false,");
    }
  } else {
    if (hasTemplate && form.templateIsBase) {
      lines.push("  base: false,");
      lines.push("  order: undefined,");
    }
    lines.push(`  usable: ${JSON.stringify(form.usable || "ask")},`);
    if (form.mode === "agentic" || form.mode === "talk") {
      lines.push(`  mode: ${JSON.stringify(form.mode)},`);
    } else if (hasTemplate) {
      lines.push("  mode: undefined,");
    }
  }

  const trimmedIcon = form.icon.trim();
  if (trimmedIcon) {
    const normalized = normalizeSkillIcon(trimmedIcon) ?? trimmedIcon;
    lines.push(`  icon: ${JSON.stringify(normalized)},`);
  } else if (hasTemplate && form.templateIsBase) {
    lines.push("  icon: undefined,");
  }

  if (form.readOnlyPreset) {
    if (hasTemplate) {
      lines.push("  permissions: {");
      lines.push("    ...(base.permissions ?? {}),");
      lines.push('    write: "deny",');
      lines.push('    edit: "deny",');
      lines.push("  },");
    } else {
      lines.push("  permissions: {");
      lines.push('    write: "deny",');
      lines.push('    edit: "deny",');
      lines.push("  },");
    }
  }

  const escapedBody = escapeTemplateLiteral(form.body);
  if (hasTemplate && form.appendBaseBody) {
    lines.push(`  body: \`${escapedBody}\` + "\\n\\n" + (base.body || ""),`);
  } else {
    lines.push(`  body: \`${escapedBody}\`,`);
  }
  lines.push("};");
  lines.push("");

  return lines.join("\n");
}

function unescapeTemplateLiteral(raw: string): string {
  return raw
    .replace(/\\\$\{/g, "${")
    .replace(/\\`/g, "`")
    .replace(/\\\\/g, "\\");
}

function unescapeSingleQuoted(raw: string): string {
  let out = "";
  for (let i = 0; i < raw.length; i++) {
    const ch = raw[i]!;
    if (ch === "\\" && i + 1 < raw.length) {
      const next = raw[++i]!;
      if (next === "n") out += "\n";
      else if (next === "r") out += "\r";
      else if (next === "t") out += "\t";
      else out += next;
    } else {
      out += ch;
    }
  }
  return out;
}

/**
 * Scans a string/template literal starting at `src[start]`.
 * Returns the index immediately after the closing quote, or `-1` on unterminated
 * literal or unescaped `${` interpolation inside a template literal.
 */
function scanStringOrTemplateEnd(src: string, start: number): number {
  const quote = src[start];
  if (quote !== '"' && quote !== "'" && quote !== "`") return -1;
  for (let i = start + 1; i < src.length; i++) {
    const ch = src[i]!;
    if (ch === "\\") {
      i += 1;
      continue;
    }
    if (quote === "`" && ch === "$" && src[i + 1] === "{") {
      // Dynamic template interpolation cannot round-trip cleanly in Guided mode.
      return -1;
    }
    if (ch === quote) return i + 1;
  }
  return -1;
}

/**
 * Parses a simple static string literal (`"..."`, `'...'`, or interpolation-free
 * `` `...` ``). Returns `null` if `raw` contains anything else.
 */
function parseStaticStringLiteral(raw: string): string | null {
  const s = raw.trim();
  if (s.length < 2) return null;
  const end = scanStringOrTemplateEnd(s, 0);
  if (end !== s.length) return null;
  const quote = s[0]!;
  if (quote === '"') {
    try {
      return JSON.parse(s) as string;
    } catch {
      return null;
    }
  }
  const inner = s.slice(1, -1);
  if (quote === "'") return unescapeSingleQuoted(inner);
  return unescapeTemplateLiteral(inner);
}

/**
 * Parses a flat JS object literal interior (`key: value, ...spread, ...`) into
 * raw property value slices without running regexes across string/template
 * literal contents. Rejects comments, dynamic template interpolations, computed
 * keys, duplicate keys, and malformed syntax.
 */
function parseTopLevelObject(inner: string): {
  spreads: string[];
  entries: Map<string, string>;
} | null {
  const spreads: string[] = [];
  const entries = new Map<string, string>();
  const len = inner.length;
  let i = 0;

  const skipWs = () => {
    while (i < len && /\s/.test(inner[i]!)) i++;
  };

  while (i < len) {
    skipWs();
    if (i >= len) break;
    if (inner[i] === ",") {
      i++;
      continue;
    }
    // Preserve comments by opening in Code mode.
    if (inner[i] === "/" && (inner[i + 1] === "/" || inner[i + 1] === "*")) {
      return null;
    }
    // Spread property (`...base` or `...(base.permissions ?? {})`)
    if (inner.startsWith("...", i)) {
      const start = i;
      i += 3;
      let depth = 0;
      while (i < len) {
        const ch = inner[i]!;
        if (ch === '"' || ch === "'" || ch === "`") {
          const end = scanStringOrTemplateEnd(inner, i);
          if (end < 0) return null;
          i = end;
          continue;
        }
        if (ch === "(" || ch === "{" || ch === "[") depth++;
        else if (ch === ")" || ch === "}" || ch === "]") {
          if (depth === 0) return null;
          depth--;
        } else if (ch === "," && depth === 0) {
          break;
        }
        i++;
      }
      if (depth !== 0) return null;
      spreads.push(inner.slice(start, i).trim());
      if (inner[i] === ",") i++;
      continue;
    }

    // Bare identifier property key
    const keyStart = i;
    if (!/[A-Za-z_$]/.test(inner[i]!)) return null;
    i++;
    while (i < len && /[\w$]/.test(inner[i]!)) i++;
    const key = inner.slice(keyStart, i);
    skipWs();
    if (inner[i] !== ":") return null;
    i++; // consume ':'
    skipWs();

    const valStart = i;
    let depth = 0;
    while (i < len) {
      const ch = inner[i]!;
      if (ch === '"' || ch === "'" || ch === "`") {
        const end = scanStringOrTemplateEnd(inner, i);
        if (end < 0) return null;
        i = end;
        continue;
      }
      if (ch === "/" && (inner[i + 1] === "/" || inner[i + 1] === "*")) {
        return null;
      }
      if (ch === "(" || ch === "{" || ch === "[") {
        depth++;
      } else if (ch === ")" || ch === "}" || ch === "]") {
        if (depth === 0) return null;
        depth--;
      } else if (ch === "," && depth === 0) {
        break;
      }
      i++;
    }
    if (depth !== 0) return null;
    const rawVal = inner.slice(valStart, i).trim();
    if (!rawVal || entries.has(key)) return null;
    entries.set(key, rawVal);
    if (inner[i] === ",") i++;
  }

  return { spreads, entries };
}

function parseBodyExpression(raw: string): { body: string; appendBaseBody: boolean } | null {
  const trimmed = raw.trim();
  const simple = parseStaticStringLiteral(trimmed);
  if (simple !== null) {
    return { body: simple, appendBaseBody: false };
  }
  // Support `<literal> + "\n\n" + (base.body || "")` / `<literal> + base.body`
  const firstEnd = scanStringOrTemplateEnd(trimmed, 0);
  if (firstEnd < 0) return null;
  const head = parseStaticStringLiteral(trimmed.slice(0, firstEnd));
  if (head === null) return null;
  const tail = trimmed.slice(firstEnd).trim();
  const appendRe = /^\+\s*(?:(?:"\\n\\n"|'\\n\\n')\s*\+\s*)?\(?[A-Za-z_$][\w$]*\.body(?:\s*\|\|\s*(?:""|''))?\)?$/;
  if (!appendRe.test(tail)) return null;
  return { body: head, appendBaseBody: true };
}

function parseReadOnlyPermissions(raw: string): boolean | null {
  const trimmed = raw.trim();
  if (!trimmed.startsWith("{") || !trimmed.endsWith("}")) return null;
  const parsed = parseTopLevelObject(trimmed.slice(1, -1));
  if (!parsed) return null;
  for (const sp of parsed.spreads) {
    if (!/^\.\.\.\(?[A-Za-z_$][\w$]*\.permissions(?:\s*\?\?\s*\{\})?\)?$/.test(sp)) {
      return null;
    }
  }
  for (const [k, v] of parsed.entries.entries()) {
    if (k !== "write" && k !== "edit") return null;
    if (parseStaticStringLiteral(v) !== "deny") return null;
  }
  const hasWrite = parsed.entries.has("write");
  const hasEdit = parsed.entries.has("edit");
  if (hasWrite !== hasEdit) return null;
  return hasWrite && hasEdit;
}

/**
 * Conservatively parses a guided-compatible `.js` skill module back into
 * `GuidedSkillForm`. Scans top-level object properties lexically so normal
 * prose words (`if`, `for`, `while`, `class`, `function`, `switch`) or code
 * examples (`base: true`, `mode: "talk"`) inside `body` or `description` NEVER
 * lock out Guided mode or corrupt metadata. Returns `null` when the module
 * uses arbitrary JS logic, multiple imports, unsupported fields, or custom
 * permissions so the editor opens in Code mode without risking data loss.
 */
export function parseGuidedSkillSource(
  source: string,
  stem: string,
  knownBaseStems?: ReadonlySet<string>,
): GuidedSkillForm | null {
  const trimmed = source.trim();
  if (!trimmed) return null;

  // Allow at most one static `import <ident> from "skill:<stem>";` at the top.
  let templateStem = "";
  let rest = trimmed;
  const importMatch = rest.match(/^import\s+([A-Za-z_$][\w$]*)\s+from\s+["']skill:([^"']+)["']\s*;/);
  if (importMatch) {
    templateStem = importMatch[2]!.trim();
    rest = rest.slice(importMatch[0].length).trim();
  }

  const exportMatch = rest.match(/^export\s+default\s+\{([\s\S]*)\}\s*;?\s*$/);
  if (!exportMatch) return null;

  const obj = parseTopLevelObject(exportMatch[1]!);
  if (!obj) return null;

  // Validate spread(s): at most one `...<ident>` spread when a template import exists.
  if (obj.spreads.length > 1) return null;
  if (obj.spreads.length === 1 && !/^\.\.\.[A-Za-z_$][\w$]*$/.test(obj.spreads[0]!)) {
    return null;
  }

  // Reject any top-level key that Guided mode does not represent.
  for (const key of obj.entries.keys()) {
    if (!ALLOWED_GUIDED_KEYS.has(key)) return null;
  }

  // `order` is only accepted when explicitly cleared to `undefined`.
  if (obj.entries.has("order") && obj.entries.get("order") !== "undefined") {
    return null;
  }

  const readStringField = (key: string): string | null | undefined => {
    if (!obj.entries.has(key)) return undefined;
    const raw = obj.entries.get(key)!;
    if (raw === "undefined") return "";
    return parseStaticStringLiteral(raw);
  };

  const readBoolField = (key: string): boolean | null | undefined => {
    if (!obj.entries.has(key)) return undefined;
    const raw = obj.entries.get(key)!;
    if (raw === "true") return true;
    if (raw === "false") return false;
    if (raw === "undefined") return undefined;
    return null;
  };

  const name = readStringField("name");
  if (name === null) return null;
  const displayName = readStringField("displayName");
  if (displayName === null) return null;
  const description = readStringField("description");
  if (description === null) return null;
  const rawModeVal = readStringField("mode");
  if (rawModeVal === null) return null;
  const rawUsableVal = readStringField("usable");
  if (rawUsableVal === null) return null;
  const rawApprovalVal = readStringField("approvalMode");
  if (rawApprovalVal === null) return null;
  const iconVal = readStringField("icon");
  if (iconVal === null) return null;
  const explicitBase = readBoolField("base");
  if (explicitBase === null) return null;
  const explicitSilent = readBoolField("silentNotify");
  if (explicitSilent === null) return null;

  let readOnlyPreset = false;
  if (obj.entries.has("permissions")) {
    const parsedPerm = parseReadOnlyPermissions(obj.entries.get("permissions")!);
    if (parsedPerm === null) return null;
    readOnlyPreset = parsedPerm;
  }

  const bodyRaw = obj.entries.get("body");
  if (!bodyRaw) return null;
  const parsedBody = parseBodyExpression(bodyRaw);
  if (!parsedBody) return null;

  const templateIsBase = Boolean(templateStem && knownBaseStems?.has(templateStem));
  const isBase = explicitBase !== undefined ? explicitBase : templateIsBase;
  const rawMode = (rawModeVal ?? "").toLowerCase();
  const mode: GuidedSkillForm["mode"] =
    rawMode === "agentic" ? "agentic" : rawMode === "talk" ? "talk" : isBase ? "agentic" : "";
  const rawUsable = (rawUsableVal ?? "").toLowerCase();
  const usable: GuidedSkillForm["usable"] =
    isBase ? "deny" : rawUsable === "yolo" ? "yolo" : rawUsable === "ask" ? "ask" : "deny";
  const rawApproval = (rawApprovalVal ?? "").toLowerCase();
  const approvalMode: GuidedSkillForm["approvalMode"] =
    rawApproval === "ask" || rawApproval === "yolo" ? rawApproval : "";

  return {
    stem,
    name: name ?? stem,
    displayName: displayName ?? "",
    description: description ?? "",
    base: isBase,
    mode,
    icon: iconVal ?? "",
    usable,
    approvalMode,
    silentNotify: Boolean(explicitSilent),
    templateStem,
    templateIsBase,
    readOnlyPreset,
    appendBaseBody: parsedBody.appendBaseBody,
    body: parsedBody.body,
  };
}
