import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, test } from "bun:test";

import {
  allBaseSkillNames,
  deriveSessionMode,
  effectiveBaseSkills,
  ensureBaseSkill,
  formatSkillDescription,
  formatSkillLabel,
  isBaseSkill,
  isGatedSkill,
  mergeSkillEdits,
  originalUsable,
  pruneUnsatisfiedGatedSkills,
  skillMatchesMode,
  usableDiffers,
} from "../web/src/indirect-code/utils/modeSkills";
import { createRoot } from "solid-js";
import { normalizeSession, type RcConfig } from "../web/src/indirect-code/store/sessions";
import { createSettings } from "../web/src/indirect-code/hooks/useSettings";
import type { SkillConfig } from "../web/src/indirect-code/types";

const catalogOf = (over: Record<string, Partial<SkillConfig>>): Record<string, SkillConfig> => {
  const base = (name: string): SkillConfig => ({ name, description: `${name} official`, body: "", enabled: true });
  const out: Record<string, SkillConfig> = {};
  for (const [name, o] of Object.entries(over)) out[name] = { ...base(name), ...o };
  return out;
};

describe("concurrent composer edits", () => {
  const catalog = catalogOf({
    build: { base: true }, talk: { base: true }, review: {}, expired: {}, added: {}, remote: {},
  });
  const opened = { skills: ["build", "review", "expired"], usables: { review: "ask" } };
  const live = { skills: ["build", "review", "remote"], usables: { review: "ask", remote: "deny" } };

  test("picking a base keeps late activations and never restores an expired one", () => {
    const draft = { skills: ["talk", "expired", "added"], usables: {} };
    expect(mergeSkillEdits(opened, draft, live, catalog, "talk")).toEqual({
      skills: ["talk", "added", "remote"], usables: { remote: "deny" },
    });
  });

  test("Done preserves a concurrent mode switch and applies only edited overrides", () => {
    const draft = { skills: ["build", "review", "added"], usables: { review: "yolo" } };
    expect(mergeSkillEdits(opened, draft, { ...live, skills: ["talk", "review", "remote"] }, catalog)).toEqual({
      skills: ["talk", "review", "added", "remote"], usables: { review: "yolo", remote: "deny" },
    });
  });
});

describe("effectiveBaseSkills (metadata-driven, zero hardcoded names)", () => {
  test("returns empty list before daemon catalog arrives", () => {
    expect(effectiveBaseSkills(undefined)).toEqual([]);
    expect(effectiveBaseSkills({})).toEqual([]);
  });

  test("filters base: true enabled skills, hides usable: never and disabled, and sorts by order then label", () => {
    const catalog = catalogOf({
      build: { base: true, mode: "agentic", order: 10, icon: "iconoven:hammer", description: "Build from daemon" },
      plan: { base: true, mode: "agentic", order: 20, usable: "never" },
      talk: { base: true, mode: "talk", order: 40, icon: "iconoven:messages", approvalMode: "yolo" },
      reviewer: { base: true, mode: "agentic", displayName: "PR Reviewer", icon: "iconoven:git-pull-request" },
      architect: { base: true, mode: "agentic", displayName: "Architect", order: 15, icon: "iconoven:compass" },
      disabled_base: { base: true, mode: "agentic", enabled: false },
      addon_only: { base: false, mode: "agentic", usable: "ask" },
    });

    const all = effectiveBaseSkills(catalog);
    expect(all.map((s) => s.name)).toEqual(["build", "architect", "talk", "reviewer"]);
    expect(all[0]?.description).toBe("Build from daemon");
    expect(all[2]?.approvalMode).toBe("yolo");

    // Mode-scoped list for existing agentic or talk sessions
    expect(effectiveBaseSkills(catalog, "agentic").map((s) => s.name)).toEqual(["build", "architect", "reviewer"]);
    expect(effectiveBaseSkills(catalog, "talk").map((s) => s.name)).toEqual(["talk"]);

    // allBaseSkillNames tracks disabled / never / other-mode base skills too so switching strips them
    expect([...allBaseSkillNames(catalog)].sort()).toEqual([
      "architect",
      "build",
      "disabled_base",
      "plan",
      "reviewer",
      "talk",
    ]);
  });

  test("works with 100% custom base skills even when build/plan/learning/talk do not exist", () => {
    const catalog = catalogOf({
      spanish_tutor: { base: true, mode: "talk", displayName: "Spanish Tutor", icon: "iconoven:translate" },
      audit_readonly: { base: true, mode: "agentic", displayName: "Read-only Audit", icon: "iconoven:shield-check" },
    });
    expect(effectiveBaseSkills(catalog).map((s) => s.name)).toEqual(["audit_readonly", "spanish_tutor"]);
    expect(isBaseSkill(catalog.spanish_tutor)).toBe(true);
    expect(isBaseSkill(undefined)).toBe(false);
  });
});

describe("formatSkillLabel (displayName -> formatted stem)", () => {
  test("prefers explicit displayName, formats snake/kebab stems with acronyms, and capitalizes single-word base skills", () => {
    expect(formatSkillLabel("build", { base: true })).toBe("Build");
    expect(formatSkillLabel("custom_skill", { displayName: "Custom Pro" })).toBe("Custom Pro");
    expect(formatSkillLabel("generative_ui_agentic", { base: false })).toBe("Generative UI agentic");
    expect(formatSkillLabel("myplugin:sql_helper", { base: false })).toBe("SQL helper");
    expect(formatSkillLabel("notes", { base: false })).toBe("notes");
    expect(formatSkillLabel("notes", { base: false }, true)).toBe("Notes");
  });

  test("formatSkillDescription shares concise human-facing copy for Generative UI and normalizes punctuation", () => {
    expect(
      formatSkillDescription({
        name: "generative_ui_agentic",
        description: "Activate when an interactive visual widget makes a developer or professional answer dramatically clearer.",
      }),
    ).toBe("Render interactive diagrams, simulators, and visual widgets inline in agentic answers.");
    expect(
      formatSkillDescription({
        name: "custom",
        description: "  Summarize   diffs ...  ",
      }),
    ).toBe("Summarize diffs…");
    expect(
      formatSkillDescription({
        name: "talk",
        description: "Conversational agent with web research",
      }),
    ).toBe("Conversational agent with web research.");
  });
});

describe("ensureBaseSkill (mutually exclusive base skill invariant)", () => {
  const all = new Set(["build", "plan", "talk", "learning", "reviewer"]);
  const available = ["build", "plan", "talk", "reviewer"];

  test("inserts the first available base skill when none is selected", () => {
    expect(ensureBaseSkill(["custom"], available, all)).toEqual(["build", "custom"]);
    expect(ensureBaseSkill([], available, all)).toEqual(["build"]);
  });

  test("keeps exactly one base skill, moved to the front, stripping all other base skills", () => {
    expect(ensureBaseSkill(["custom", "reviewer", "build"], available, all)).toEqual(["reviewer", "custom"]);
  });

  test("drops an unavailable base skill on drafts and re-primaries to available[0]", () => {
    expect(ensureBaseSkill(["learning", "custom"], ["build", "talk"], all)).toEqual(["build", "custom"]);
  });

  test("preserves a disabled or deleted primary base skill on existing sessions when preserveUnavailable is set", () => {
    const catalog = catalogOf({
      build: { base: true, mode: "agentic", enabled: true },
      reviewer: { base: true, mode: "agentic", enabled: false },
      addon: { base: false, enabled: true },
    });
    // Disabled custom base skill on an existing session stays intact instead of silently faking "build"
    expect(
      ensureBaseSkill(["reviewer", "addon"], ["build"], allBaseSkillNames(catalog), {
        preserveUnavailable: true,
        catalog,
        catalogLoaded: true,
      }),
    ).toEqual(["reviewer", "addon"]);

    // Deleted custom base skill on an existing session stays intact
    expect(
      ensureBaseSkill(["deleted_base", "addon"], ["build"], allBaseSkillNames(catalog), {
        preserveUnavailable: true,
        catalog,
        catalogLoaded: true,
      }),
    ).toEqual(["deleted_base", "addon"]);

    // Switching to an enabled base skill drops any old disabled base skill
    expect(
      ensureBaseSkill(["build", "reviewer", "addon"], ["build"], allBaseSkillNames(catalog), {
        preserveUnavailable: true,
        catalog,
        catalogLoaded: true,
      }),
    ).toEqual(["build", "addon"]);
  });

  test("with no base skill in existence, additionals stand alone", () => {
    expect(ensureBaseSkill(["build", "custom"], [], all)).toEqual(["custom"]);
    expect(ensureBaseSkill(["custom"], [], all)).toEqual(["custom"]);
    // In a draft with a loaded catalog, deleted skills absent from the catalog are pruned
    // even when they are no longer in allBaseSkillNames(catalog), while existing sessions
    // (pruneMissing: false) keep live session skills like AI activations untouched.
    expect(
      ensureBaseSkill(["deleted_base", "custom"], [], new Set(), {
        preserveUnavailable: false,
        pruneMissing: true,
        catalog: { custom: { name: "custom", description: "c", body: "", enabled: true, mode: "agentic" } },
        catalogLoaded: true,
      }),
    ).toEqual(["custom"]);
    expect(
      ensureBaseSkill(["build", "aiSkill", "custom"], ["build"], new Set(["build"]), {
        preserveUnavailable: false,
        pruneMissing: false,
        catalog: {
          build: { name: "build", description: "b", body: "", enabled: true, base: true, mode: "agentic" },
          custom: { name: "custom", description: "c", body: "", enabled: true, mode: "agentic" },
        },
        catalogLoaded: true,
      }),
    ).toEqual(["build", "aiSkill", "custom"]);
  });
});

describe("deriveSessionMode (frontend-derived wire mode)", () => {
  const modes: Record<string, string> = { build: "agentic", reviewer: "agentic", talk: "talk", legacy: "build", plain: "" };
  const modeOf = (n: string) => modes[n];

  test("comes from the lowest-priority (first) selected skill", () => {
    expect(deriveSessionMode(["build", "talk"], modeOf)).toBe("agentic");
    expect(deriveSessionMode(["reviewer", "talk"], modeOf)).toBe("agentic");
    expect(deriveSessionMode(["talk", "build"], modeOf)).toBe("talk");
    // Only literal "agentic" is agentic; legacy/empty collapses to "talk"
    expect(deriveSessionMode(["legacy"], modeOf)).toBe("talk");
  });

  test("missing mode or empty selection falls back to talk", () => {
    expect(deriveSessionMode(["plain"], modeOf)).toBe("talk");
    expect(deriveSessionMode(["unknown"], modeOf)).toBe("talk");
    expect(deriveSessionMode([], modeOf)).toBe("talk");
  });
});

describe("usableDiffers (omit the key when it equals the original)", () => {
  test("inherit/unset never differs", () => {
    expect(usableDiffers(undefined, "ask")).toBe(false);
    expect(usableDiffers("", "deny")).toBe(false);
    expect(usableDiffers("inherit", "ask")).toBe(false);
  });

  test("equal to the original is omitted, different rides the wire", () => {
    expect(usableDiffers("ask", "ask")).toBe(false);
    expect(usableDiffers("deny", "ask")).toBe(true);
    expect(usableDiffers("yolo", undefined)).toBe(true);
    expect(usableDiffers("yolo", "yolo")).toBe(false);
  });

  test("a file without the usable key has deny as its original (not inherit)", () => {
    expect(originalUsable(undefined)).toBe("deny");
    expect(originalUsable("")).toBe("deny");
    expect(originalUsable("inherit")).toBe("deny"); // session-only value, never a file original
    expect(usableDiffers("deny", undefined)).toBe(false);
  });
});

describe("session & config mirror normalization", () => {
  test("normalizeSession keeps skills and approvalMode from the summary", () => {
    const session = normalizeSession(
      {
        id: "s1",
        cwd: "/w",
        title: "T",
        model: "m",
        status: "idle",
        createdAt: 1,
        updatedAt: 1,
        options: { effort: "medium", mode: "agentic", skills: [], access: "ask" },
        skills: {
          build: { priority: 1, active: true, usable: "" },
          notes: { priority: 2, active: true, usable: "yolo" },
          plan: { priority: 3, active: false, usable: "" },
        },
        approvalMode: "yolo",
      },
      "h1",
    );
    expect(session.skills?.notes).toEqual({ priority: 2, active: true, usable: "yolo" });
    expect(session.skills?.plan).toEqual({ priority: 3, active: false, usable: "" });
    expect(session.approvalMode).toBe("yolo");
  });

  test("createSettings exposes skillFileErrors and skillTemplates from mirrored config", () => {
    const doc: RcConfig = {
      id: "config",
      hostId: "h1",
      skills: {
        build: { name: "build", base: true, icon: "iconoven:hammer", description: "Build", body: "", enabled: true },
      },
      skillErrors: ["broken.js: syntax error"],
      skillFileErrors: [
        {
          stem: "broken",
          file: "broken.js",
          source: "global",
          editable: true,
          deletable: true,
          error: "SyntaxError: unexpected token",
        },
      ],
      skillTemplates: [
        {
          stem: "agentic_base",
          name: "agentic_base",
          description: "Agentic base template",
          mode: "agentic",
          source: "builtin",
          editable: false,
          deletable: false,
        },
      ],
    };
    let disposeRoot = () => {};
    const settings = createRoot((dispose) => {
      disposeRoot = dispose;
      return createSettings({
        send: () => {},
        isOpen: () => true,
        isHostOnline: () => true,
        getHostId: () => "h1",
        toast: () => {},
        getConfigDoc: () => doc,
        refreshConfig: async () => {},
      });
    });
    try {
      expect(settings.skillsLoaded()).toBe(true);
      expect(settings.savedSkills().build?.icon).toBe("iconoven:hammer");
      expect(settings.skillFileErrors()).toHaveLength(1);
      expect(settings.skillFileErrors()[0]?.stem).toBe("broken");
      expect(settings.skillTemplates()).toHaveLength(1);
      expect(settings.skillTemplates()[0]?.stem).toBe("agentic_base");
    } finally {
      disposeRoot();
    }
  });
});

describe("composer ToolbarContext (adaptive base selector & zero hardcoding)", () => {
  const src = readFileSync(
    path.join(import.meta.dir, "..", "web/src/indirect-code/components/composer/ToolbarContext.tsx"),
    "utf8",
  );

  test("desktop trigger shows short Auto/Ask/Full label + rotating chevron while mobile renders icon-only without status dots", () => {
    expect(src).toContain("aria-label={`Agent permissions: ${currentAccessSpec().label}`}");
    expect(src).toContain("<span>{currentAccessSpec().short}</span>");
    expect(src).toContain('c.accessMenuOpen() ? "rotate-180" : ""');
    expect(src).not.toContain("h-1.5 w-1.5 rounded-full bg-warning");
    expect(src).toContain('label: "Auto"');
    expect(src).toContain('label: "Ask for approval"');
    expect(src).toContain('label: "Full access"');
  });

  test("gated subskills stay hidden from manual picker list and badge counts while preserving active order", () => {
    expect(src).toContain("!isBaseEntry(n) && n !== unavail && !isGatedSkill(saved[n])");
    expect(src).toContain("!isBaseSkill(skill) && !isGatedSkill(skill)");
    expect(src).toContain("pruneUnsatisfiedGatedSkills(");
    expect(src).toContain("skillMatchesMode(skill, mode)");
  });

  test("contains zero hardcoded base skill tables and supports adaptive 1 / 2-4 / 5+ base selector + SkillIcon", () => {
    expect(src).not.toContain("BUILTIN_SKILL_LABELS");
    expect(src).not.toContain("MODE_SKILL_NAMES");
    expect(src).toContain("ui-segmented rc-mode-segmented");
    expect(src).toContain("data-base-skill-grid");
    expect(src).toContain("Conversation");
    expect(src).toContain("<SkillIcon");
    expect(src).toContain('tab: "skills"');
  });

  test("omits clunky Done button, uses human activation labels, and keeps skill load errors to a 1-line Fix strip", () => {
    expect(src).not.toMatch(/>\s*Done\s*</);
    expect(src).toContain('if (usable === "yolo") return "Auto";');
    expect(src).toContain('if (usable === "deny") return "Manual";');
    expect(src).toContain('if (usable === "ask") return "Ask";');
    expect(src).not.toContain('return "hidden"');
    expect(src).toContain("1 skill failed to load");
    expect(src).toContain("<span>Fix</span>");
    expect(src).not.toContain("skill file failed to load");
  });

  test("fixes Gestalt whisper caption placement, balanced 2-col mode grid, right-aligned checkboxes, uniform policy pills, mobile chevron pill, symmetric dot spacing, and clean footer copy", () => {
    expect(src).toContain("data-mode-caption-for=");
    expect(src).toContain("data-mode-caption-group=");
    expect(src).toContain("rc-mode-caption");
    expect(src).toContain("rc-mode-locked");
    expect(src).not.toContain("rc-mode-preview");
    expect(src).toContain("rc-mode-tile");
    expect(src).toContain("col-span-2");
    expect(src).not.toContain("{baseSkills().length}");
    expect(src).toContain('talkBases().length === 1 ? "grid-cols-1" : "grid-cols-2"');
    expect(src).toContain("formatSkillDescription,");
    expect(src).not.toContain("function formatSkillDescription(");
    expect(src).toContain("rc-mode-medallion");
    expect(src).toContain("rc-skill-medallion");
    expect(src).toContain("rc-skill-check");
    expect(src).toContain("rounded-[5px]");
    expect(src).not.toContain("rounded-[4px]");
    expect(src).toContain("data-policy-rail=");
    expect(src).toContain("data-policy-readonly=");
    expect(src).toContain("formatPluginDisplayName(");
    expect(src).not.toContain("· {pluginLabel()}");
    expect(src).toContain("rc-mode-trigger-pill");
    expect(src).toContain("rc-mode-trigger-chevron");
    expect(src).toContain('width="min(27rem, calc(100vw - 1rem))"');
    expect(src).toContain("Manage skills & plugins</span>");
    expect(src).not.toContain("Manage skills & plugins…");
    expect(src).not.toContain("Manage skills & plugins...");
  });

  test("reserves fixed 2-line caption slot at bottom, keeps mode trigger shrink-0, and hides incompatible subagents/monitor add-ons", () => {
    expect(src).toContain("h-[2.85em]");
    expect(src).toContain("line-clamp-2");
    expect(src).toContain('class="rc-mode-trigger flex shrink-0"');
    expect(src).toContain('name === "subagents" && (isChildSession() || activeBaseSkillName() === "swarm")');
    expect(src).toContain('!(name === "swarm" && n === "subagents")');
    expect(src).toContain("MONITOR_BLOCKED_ADDONS");
    expect(src).toContain('"generative_ui_agentic"');
    // Caption must be rendered once at the bottom of the Mode section, never conditionally above/below Conversation divider
    expect(src.match(/\{renderModeCaption\(\)\}/g)?.length).toBe(1);
  });
});

describe("skillMatchesMode (unselected additional skills mode filter)", () => {
  test("unpinned skills match all modes; mode-pinned skills match only their own base mode", () => {
    expect(skillMatchesMode({ mode: undefined }, "talk")).toBe(true);
    expect(skillMatchesMode({ mode: "" }, "agentic")).toBe(true);
    expect(skillMatchesMode({ mode: "agentic" }, "agentic")).toBe(true);
    expect(skillMatchesMode({ mode: "agentic" }, "talk")).toBe(false);
    expect(skillMatchesMode({ mode: "talk" }, "talk")).toBe(true);
    expect(skillMatchesMode({ mode: "talk" }, "agentic")).toBe(false);
  });
});

describe("gated subskills (isGatedSkill & pruneUnsatisfiedGatedSkills)", () => {
  const catalog = catalogOf({
    talk: { base: true, mode: "talk", provides: ["generative_ui", "generative_ui_talk"] },
    build: { base: true, mode: "agentic" },
    generative_ui_agentic: { mode: "agentic", usable: "yolo", provides: ["generative_ui", "generative_ui_agentic"] },
    genui_games: { mode: "talk", usable: "yolo", requires: ["generative_ui_talk"] },
    genui_visualizers: { usable: "yolo", requiresAny: ["generative_ui_talk", "generative_ui_agentic"] },
    genui_engineering: { mode: "agentic", usable: "yolo", requires: ["generative_ui_agentic"] },
    genui_nested: { mode: "agentic", usable: "yolo", requires: ["genui_engineering"] },
  });

  test("isGatedSkill detects requires or requiresAny only", () => {
    expect(isGatedSkill(undefined)).toBe(false);
    expect(isGatedSkill(catalog.build)).toBe(false);
    expect(isGatedSkill(catalog.generative_ui_agentic)).toBe(false);
    expect(isGatedSkill(catalog.genui_games)).toBe(true);
    expect(isGatedSkill(catalog.genui_visualizers)).toBe(true);
    expect(isGatedSkill({ requires: [], requiresAny: [] })).toBe(false);
  });

  test("pruneUnsatisfiedGatedSkills drops orphaned subskills and keeps satisfied chains", () => {
    expect(
      pruneUnsatisfiedGatedSkills(["talk", "genui_games", "genui_visualizers", "genui_engineering"], catalog),
    ).toEqual(["talk", "genui_games", "genui_visualizers"]);

    expect(
      pruneUnsatisfiedGatedSkills(["build", "generative_ui_agentic", "genui_engineering", "genui_nested"], catalog),
    ).toEqual(["build", "generative_ui_agentic", "genui_engineering", "genui_nested"]);

    // Unchecking the parent prunes both direct and transitive subskills.
    expect(
      pruneUnsatisfiedGatedSkills(["build", "genui_engineering", "genui_nested", "genui_visualizers"], catalog),
    ).toEqual(["build"]);

    // Unknown/not-yet-loaded skills are preserved safely.
    expect(pruneUnsatisfiedGatedSkills(["build", "unloaded_skill"], {})).toEqual(["build", "unloaded_skill"]);
  });
});
