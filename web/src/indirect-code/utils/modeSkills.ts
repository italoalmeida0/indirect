import type { SkillConfig } from "../types";

const SKILL_ACRONYMS: Record<string, string> = {
  ui: "UI",
  api: "API",
  cli: "CLI",
  sql: "SQL",
  css: "CSS",
  html: "HTML",
  json: "JSON",
  llm: "LLM",
  mcp: "MCP",
  sdk: "SDK",
  url: "URL",
  http: "HTTP",
};

export function splitPluginSkillName(name: string): { namespace?: string; stem: string } {
  const idx = name.indexOf(":");
  if (idx <= 0 || idx >= name.length - 1) return { stem: name };
  return { namespace: name.slice(0, idx), stem: name.slice(idx + 1) };
}

/** True when a skill metadata record declares itself a mutually exclusive base skill. */
export function isBaseSkill(skill: Pick<SkillConfig, "base"> | undefined): boolean {
  return Boolean(skill?.base);
}

/**
 * Formats a skill's human-facing label from daemon metadata:
 * 1. Explicit `displayName` wins when present.
 * 2. Snake/kebab stems format into sentence-cased words with acronym preservation.
 * 3. Single-word base skills capitalize their first letter ("build" -> "Build");
 *    single-word add-on skills keep their stem intact unless `forceCapitalize` is set.
 */
export function formatSkillLabel(
  name: string,
  skill?: Pick<SkillConfig, "displayName" | "base">,
  forceCapitalize = false,
): string {
  const custom = skill?.displayName?.trim();
  if (custom) return custom;
  const { stem } = splitPluginSkillName(name);
  if (!stem) return name;
  if (!/[_-]/.test(stem)) {
    if (skill?.base || forceCapitalize) {
      return stem.charAt(0).toUpperCase() + stem.slice(1);
    }
    return stem;
  }
  return stem
    .split(/[_-]+/)
    .filter(Boolean)
    .map((part, idx) => {
      const lower = part.toLowerCase();
      if (SKILL_ACRONYMS[lower]) return SKILL_ACRONYMS[lower];
      return idx === 0 ? lower.charAt(0).toUpperCase() + lower.slice(1) : lower;
    })
    .join(" ");
}

/**
 * Formats a skill's human-facing description for lists, drawers, and the
 * Composer popover: normalizes whitespace/ellipses, prevents raw LLM
 * activation prompts from leaking into UI copy, and ensures clean terminal
 * punctuation.
 */
export function formatSkillDescription(
  sk: Pick<SkillConfig, "name" | "description"> | undefined,
): string {
  const cleaned = (sk?.description || "")
    .replace(/\s+/g, " ")
    .replace(/\s+\.\.\./g, "…")
    .replace(/\s+([.,;:!?…])/g, "$1")
    .trim();
  if (!cleaned) return "";
  if (
    sk?.name === "generative_ui_agentic" ||
    /^activate when an interactive visual widget\b/i.test(cleaned)
  ) {
    return "Render interactive diagrams, simulators, and visual widgets inline in agentic answers.";
  }
  if (
    sk?.name === "subagents" ||
    /^activate when (?:a task benefits from parallel or isolated multi-agent delegation|working on large codebases, large datasets, or complex multi-part projects)\b/i.test(
      cleaned,
    )
  ) {
    return "Delegate parallel or isolated work to child subagents with live inspection.";
  }
  return /[.!?…)]$/.test(cleaned) ? cleaned : `${cleaned}.`;
}

/** Set of all skill names marked `base: true` in the daemon catalog (including disabled/other-mode). */
export function allBaseSkillNames(catalog: Record<string, SkillConfig> | undefined): Set<string> {
  const out = new Set<string>();
  if (!catalog) return out;
  for (const [name, sk] of Object.entries(catalog)) {
    if (sk?.base) out.add(name);
  }
  return out;
}

/** Sort comparator for skills: explicit positive `order` ascending, then label, then name. */
export function compareSkillsByOrder(a: SkillConfig, b: SkillConfig): number {
  const ao = typeof a.order === "number" && a.order > 0 ? a.order : Number.MAX_SAFE_INTEGER;
  const bo = typeof b.order === "number" && b.order > 0 ? b.order : Number.MAX_SAFE_INTEGER;
  if (ao !== bo) return ao - bo;
  const al = formatSkillLabel(a.name, a);
  const bl = formatSkillLabel(b.name, b);
  const byLabel = al.localeCompare(bl, undefined, { sensitivity: "base" });
  if (byLabel !== 0) return byLabel;
  return a.name.localeCompare(b.name);
}

/**
 * All picker-ready base skills from the daemon catalog:
 * `base === true`, enabled, and not `usable: "never"`, optionally scoped to
 * `lockedMode` for existing sessions. Ordered by `order` ascending, then label.
 */
export function effectiveBaseSkills(
  catalog: Record<string, SkillConfig> | undefined,
  lockedMode?: "agentic" | "talk",
): SkillConfig[] {
  if (!catalog) return [];
  const out: SkillConfig[] = [];
  for (const sk of Object.values(catalog)) {
    if (!sk || !sk.base) continue;
    if (sk.enabled === false) continue;
    if (originalUsable(sk.usable) === "never") continue;
    if (lockedMode && baseMode(sk.mode) !== lockedMode) continue;
    out.push(sk);
  }
  out.sort(compareSkillsByOrder);
  return out;
}

/**
 * Enforces the single-base-skill invariant on a selection: at most one base
 * skill, always first (lowest priority). Any other base skill in `allBaseNames`
 * is stripped. When none from `availableBaseNames` is selected, seeds
 * `availableBaseNames[0]` unless `preserveUnavailable` keeps an existing
 * session's now-disabled or removed primary base skill visible.
 */
export function ensureBaseSkill(
  selection: string[],
  availableBaseNames: readonly string[],
  allBaseNames: ReadonlySet<string>,
  opts?: {
    preserveUnavailable?: boolean;
    pruneMissing?: boolean;
    catalog?: Record<string, SkillConfig>;
    catalogLoaded?: boolean;
  },
): string[] {
  const availableSet = new Set(availableBaseNames);
  const isUnavailablePrimary = (name: string): boolean => {
    if (!opts?.preserveUnavailable) return false;
    if (allBaseNames.has(name) && !availableSet.has(name)) return true;
    if (opts.catalogLoaded && opts.catalog && !(name in opts.catalog)) return true;
    return false;
  };
  const isStaleDraftEntry = (n: string): boolean =>
    Boolean(opts?.pruneMissing && opts?.catalogLoaded && opts?.catalog && !(n in opts.catalog));

  const chosenAvailable = selection.find((n) => availableSet.has(n));
  if (chosenAvailable) {
    const rest = selection.filter(
      (n) => n !== chosenAvailable && !allBaseNames.has(n) && !availableSet.has(n) && !isStaleDraftEntry(n),
    );
    return [chosenAvailable, ...rest];
  }

  const first = selection[0];
  if (first && isUnavailablePrimary(first)) {
    const rest = selection.slice(1).filter((n) => !allBaseNames.has(n) && !availableSet.has(n));
    return [first, ...rest];
  }

  const rest = selection.filter((n) => !allBaseNames.has(n) && !availableSet.has(n) && !isStaleDraftEntry(n));
  const fallback = availableBaseNames[0];
  return fallback ? [fallback, ...rest] : rest;
}

/** Collapses a skill or session `mode` to the canonical v5 base session mode.
 * Only `"agentic"` is workspace work; anything else (missing, invalid, `"talk"`)
 * is conversational (`"talk"`). */
export function baseMode(raw: string | undefined): "agentic" | "talk" {
  return (raw || "").trim().toLowerCase() === "agentic" ? "agentic" : "talk";
}

/** The mode the frontend sends on create/configure: derived from the
 * lowest-priority (first) selected skill — normally the base skill, or
 * the first additional skill when no base skill exists. No selection
 * (or a first skill without a mode) falls back to `"talk"`. */
export function deriveSessionMode(
  selection: string[],
  modeOf: (name: string) => string | undefined,
): "agentic" | "talk" {
  const first = selection[0];
  return first ? baseMode(modeOf(first)) : "talk";
}

/** The skill file's ORIGINAL usable, canonicalized: ask/yolo/deny/never.
 * There is no file-level "inherit" — a skill module without the key (or a
 * legacy catalog value) resolves to "deny". */
export function originalUsable(usable: string | undefined): string {
  return usable === "ask" || usable === "yolo" || usable === "never" ? usable : "deny";
}

/** True when a session usable override must ride the wire: only when it
 * differs from the skill file's original. At session level,
 * "inherit"/unset means "follow the original" (no override), so it never
 * differs and the key is omitted; the daemon then applies the file
 * original (deny when the file itself omits the key). */
export function usableDiffers(sessionUsable: string | undefined, original: string | undefined): boolean {
  if (!sessionUsable || sessionUsable === "inherit") return false;
  return sessionUsable !== originalUsable(original);
}

/** True when a skill is a conditional/gated subskill (declares `requires` or
 * `requiresAny`). Gated subskills unlock automatically via `use_skill` when
 * their parent skill is active and stay out of the user's manual additional-
 * skills picker and badge counts. */
export function isGatedSkill(
  skill: Pick<SkillConfig, "requires" | "requiresAny"> | undefined,
): boolean {
  return (skill?.requires?.length ?? 0) > 0 || (skill?.requiresAny?.length ?? 0) > 0;
}

/** True when a skill's optional mode pin matches the session's base mode
 * (unpinned skills match every mode). */
export function skillMatchesMode(
  skill: Pick<SkillConfig, "mode"> | undefined,
  sessionMode: string | undefined,
): boolean {
  if (!skill?.mode) return true;
  return baseMode(skill.mode) === baseMode(sessionMode);
}

/** Drops any gated subskill from `selection` whose parent requirements are no
 * longer satisfied by the remaining skills in `selection` (bottom-up fixed
 * point mirroring the daemon's `skills.Satisfied`). Unloaded/unknown skills
 * are preserved unchanged so pre-load drafts never lose entries. */
export function pruneUnsatisfiedGatedSkills(
  selection: string[],
  catalog: Record<string, SkillConfig>,
): string[] {
  if (selection.length === 0) return selection;
  const satisfied = new Set<string>();
  const kept = new Set<string>();
  const addSatisfied = (name: string, sk: SkillConfig | undefined) => {
    kept.add(name);
    satisfied.add(name);
    if (sk?.name) satisfied.add(sk.name);
    if (sk?.provides) {
      for (const p of sk.provides) satisfied.add(p);
    }
  };
  const requirementsMet = (sk: SkillConfig): boolean => {
    if (sk.requires?.length) {
      for (const req of sk.requires) {
        if (!satisfied.has(req)) return false;
      }
    }
    if (sk.requiresAny?.length) {
      let anyHit = false;
      for (const req of sk.requiresAny) {
        if (satisfied.has(req)) {
          anyHit = true;
          break;
        }
      }
      if (!anyHit) return false;
    }
    return true;
  };

  for (const name of selection) {
    const sk = catalog[name];
    if (!sk || !isGatedSkill(sk)) {
      addSatisfied(name, sk);
    }
  }
  let progressed = true;
  while (progressed) {
    progressed = false;
    for (const name of selection) {
      if (kept.has(name)) continue;
      const sk = catalog[name];
      if (sk && requirementsMet(sk)) {
        addSatisfied(name, sk);
        progressed = true;
      }
    }
  }
  return selection.filter((n) => kept.has(n));
}

type Selection = { skills: string[]; usables: Record<string, string> };

/** Apply only edits made in the picker. A turn can activate or expire skills
 * between opening the picker and either commit path (mode pick or Done). */
export function mergeSkillEdits(
  opened: Selection,
  draft: Selection,
  live: Selection,
  catalog: Record<string, SkillConfig>,
  pickedBase?: string,
): Selection {
  const kept = draft.skills.filter((name) => !opened.skills.includes(name) || live.skills.includes(name));
  const arrived = live.skills.filter((name) => !opened.skills.includes(name) && !kept.includes(name));
  const ordered = [...kept, ...arrived];
  const primary = pickedBase ?? live.skills.find((name) => isBaseSkill(catalog[name]));
  const skills = primary
    ? [primary, ...ordered.filter((name) => name !== primary && !isBaseSkill(catalog[name]))]
    : ordered;
  const usables = { ...live.usables };
  for (const key of new Set([...Object.keys(draft.usables), ...Object.keys(opened.usables)])) {
    if (draft.usables[key] === opened.usables[key]) continue;
    if (draft.usables[key] === undefined) delete usables[key];
    else usables[key] = draft.usables[key]!;
  }
  return { skills: pruneUnsatisfiedGatedSkills(skills, catalog), usables };
}
