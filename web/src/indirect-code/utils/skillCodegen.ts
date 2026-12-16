import { normalizeSkillIcon } from "./skillIcons";

export const SKILL_STEM_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

const WINDOWS_RESERVED_STEMS = new Set([
  "con", "prn", "aux", "nul",
  "com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
  "lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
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
 * Enforces JS spread safety:
 * - Extending a `base: true` skill as an add-on explicitly emits `base: false`
 *   so spreading `...base` never promotes the add-on into a base skill.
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
    }
    lines.push(`  usable: ${JSON.stringify(form.usable || "ask")},`);
    if (form.mode === "agentic" || form.mode === "talk") {
      lines.push(`  mode: ${JSON.stringify(form.mode)},`);
    } else if (hasTemplate) {
      lines.push('  mode: "",');
    }
  }

  const trimmedIcon = form.icon.trim();
  if (trimmedIcon) {
    const normalized = normalizeSkillIcon(trimmedIcon) ?? trimmedIcon;
    lines.push(`  icon: ${JSON.stringify(normalized)},`);
  } else if (hasTemplate && form.templateIsBase) {
    lines.push('  icon: "",');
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

/**
 * Conservatively parses a guided-compatible `.js` skill module back into
 * `GuidedSkillForm`. Returns `null` when the module uses arbitrary JS logic,
 * multiple imports, or custom permissions so the editor opens in Code mode
 * without risking data loss.
 */
export function parseGuidedSkillSource(
  source: string,
  stem: string,
  knownBaseStems?: ReadonlySet<string>,
): GuidedSkillForm | null {
  const trimmed = source.trim();
  if (!trimmed) return null;

  // Reject multi-import or complex statements outside a single optional import + export default { ... }.
  const importMatches = [...trimmed.matchAll(/^\s*import\s+([A-Za-z_$][\w$]*)\s+from\s+["']skill:([^"']+)["']\s*;/gm)];
  if (importMatches.length > 1) return null;

  const rest = importMatches.length === 1
    ? trimmed.slice(importMatches[0]!.index! + importMatches[0]![0].length).trim()
    : trimmed;

  if (!/^export\s+default\s+\{[\s\S]*\}\s*;?\s*$/.test(rest)) {
    return null;
  }

  // Bail out if the file defines functions, arrows, loops, or custom permissions beyond the read-only preset.
  if (/\b(?:function|class|const|let|var|if|for|while|switch|=>)\b/.test(rest)) {
    return null;
  }

  const inner = rest.replace(/^export\s+default\s+\{/, "").replace(/\}\s*;?\s*$/, "");

  // Check permissions block: only allow absent OR exact read-only preset (write: "deny", edit: "deny").
  let readOnlyPreset = false;
  if (/\bpermissions\s*:/.test(inner)) {
    const permMatch = inner.match(/\bpermissions\s*:\s*\{((?:[^{}]|\{\})*)\}\s*,?/);
    if (!permMatch) return null;
    const permBody = permMatch[1]!.replace(/\.\.\.\(?[A-Za-z_$][\w$]*\.permissions(?:\s*\?\?\s*\{\})?\)?\s*,?/g, "").trim();
    const cleaned = permBody
      .replace(/\bwrite\s*:\s*["']deny["']\s*,?/g, "")
      .replace(/\bedit\s*:\s*["']deny["']\s*,?/g, "")
      .trim();
    if (cleaned.length > 0) return null;
    readOnlyPreset = /\bwrite\s*:\s*["']deny["']/.test(permBody) && /\bedit\s*:\s*["']deny["']/.test(permBody);
  }

  const readStringField = (key: string): string | undefined => {
    const m = inner.match(new RegExp(`(?:^|[,{\\n])\\s*${key}\\s*:\\s*"((?:\\\\.|[^"\\\\])*)"`));
    if (m) {
      try {
        return JSON.parse(`"${m[1]}"`) as string;
      } catch {
        return m[1];
      }
    }
    const single = inner.match(new RegExp(`(?:^|[,{\\n])\\s*${key}\\s*:\\s*'((?:\\\\.|[^'\\\\])*)'`));
    if (single) return single[1]!.replace(/\\'/g, "'").replace(/\\\\/g, "\\");
    return undefined;
  };

  const readBoolField = (key: string): boolean | undefined => {
    const m = inner.match(new RegExp(`(?:^|[,{\\n])\\s*${key}\\s*:\\s*(true|false)\\b`));
    if (!m) return undefined;
    return m[1] === "true";
  };

  // Reject fields that Guided mode does not represent so we never silently strip them.
  if (/\b(?:requires|requiresAny|provides|order|disableSlashCommand|disableModelInvocation)\s*:/.test(inner)) {
    return null;
  }

  const templateStem = importMatches[0]?.[2]?.trim() ?? "";
  const templateIsBase = Boolean(templateStem && knownBaseStems?.has(templateStem));

  let body: string;
  let appendBaseBody = false;
  const tplBodyMatch = inner.match(/\bbody\s*:\s*`((?:\\.|[^`\\])*)`(\s*\+\s*(?:["']\\n\\n["']\s*\+\s*)?\(?[A-Za-z_$][\w$]*\.body(?:\s*\|\|\s*["']["'])?\)?)?/);
  if (tplBodyMatch) {
    body = unescapeTemplateLiteral(tplBodyMatch[1] ?? "");
    appendBaseBody = Boolean(tplBodyMatch[2]);
  } else {
    const strBody = readStringField("body");
    if (strBody === undefined) return null;
    body = strBody;
  }

  const explicitBase = readBoolField("base");
  const isBase = explicitBase !== undefined ? explicitBase : templateIsBase;
  const rawMode = (readStringField("mode") ?? "").toLowerCase();
  const mode: GuidedSkillForm["mode"] =
    rawMode === "agentic" ? "agentic" : rawMode === "talk" ? "talk" : isBase ? "agentic" : "";
  const rawUsable = (readStringField("usable") ?? "").toLowerCase();
  const usable: GuidedSkillForm["usable"] =
    isBase ? "deny" : rawUsable === "yolo" ? "yolo" : rawUsable === "ask" ? "ask" : "deny";
  const rawApproval = (readStringField("approvalMode") ?? "").toLowerCase();
  const approvalMode: GuidedSkillForm["approvalMode"] =
    rawApproval === "ask" || rawApproval === "yolo" ? rawApproval : "";

  return {
    stem,
    name: readStringField("name") ?? stem,
    displayName: readStringField("displayName") ?? "",
    description: readStringField("description") ?? "",
    base: isBase,
    mode,
    icon: readStringField("icon") ?? "",
    usable,
    approvalMode,
    silentNotify: Boolean(readBoolField("silentNotify")),
    templateStem,
    templateIsBase,
    readOnlyPreset,
    appendBaseBody,
    body,
  };
}
