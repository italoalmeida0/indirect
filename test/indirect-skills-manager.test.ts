import { readFileSync } from "node:fs";
import path from "node:path";
import { describe, expect, mock, test } from "bun:test";
import { createRoot, createSignal } from "solid-js";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import type { SkillConfig, SkillFileErrorEntry } from "../web/src/indirect-code/types";

// virtual:icons is generated at build time by iconify-solid-plugin.ts.
// Stub an empty registry before importing skillIcons / SkillIcon.
mock.module("virtual:icons", () => ({ registry: {} }));

const {
  DEFAULT_ADDON_SKILL_ICON,
  DEFAULT_BASE_SKILL_ICON,
  SKILL_ICON_CATALOG,
  inspectSkillIcon,
  isBundledSkillIcon,
  normalizeSkillIcon,
  resolveSkillIcon,
} = await import("../web/src/indirect-code/utils/skillIcons");

const {
  createEmptyGuidedForm,
  generateSkillSource,
  parseGuidedSkillSource,
  slugifySkillStem,
  validateSkillStem,
} = await import("../web/src/indirect-code/utils/skillCodegen");

const { createPlugins } = await import("../web/src/indirect-code/hooks/usePlugins");

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

describe("skillIcons (offline CSP-safe icon catalog & resolution)", () => {
  test("every icon in SKILL_ICON_CATALOG exists in @iconify-json/lucide/icons.json and has no duplicates", () => {
    const lucideRaw = JSON.parse(
      readFileSync(path.join(ROOT, "node_modules/@iconify-json/lucide/icons.json"), "utf8"),
    ) as { icons: Record<string, unknown>; aliases?: Record<string, unknown> };
    const seen = new Set<string>();
    const missing: string[] = [];

    for (const item of SKILL_ICON_CATALOG) {
      expect(item.id.startsWith("lucide:")).toBe(true);
      expect(seen.has(item.id)).toBe(false);
      seen.add(item.id);
      const name = item.id.slice("lucide:".length);
      if (!(name in lucideRaw.icons) && !(lucideRaw.aliases && name in lucideRaw.aliases)) {
        missing.push(item.id);
      }
    }
    expect(missing).toEqual([]);
    expect(SKILL_ICON_CATALOG.length).toBeGreaterThanOrEqual(80);

    // Built-in & all 11 genui_* icons must be included in the curated catalog
    for (const required of [
      "lucide:hammer",
      "lucide:list-checks",
      "lucide:graduation-cap",
      "lucide:messages-square",
      "lucide:blocks",
      "lucide:layers",
      "lucide:sparkles",
      "lucide:gamepad-2",
      "lucide:bar-chart-3",
      "lucide:cpu",
      "lucide:bot",
      "lucide:clipboard-list",
      "lucide:flask-conical",
      "lucide:compass",
      "lucide:briefcase",
      "lucide:book-open",
      "lucide:palette",
      "lucide:orbit",
    ]) {
      expect(seen.has(required)).toBe(true);
    }
  });

  test("normalizeSkillIcon accepts bare names, lucide/mdi prefixed names, and rejects unsafe input", () => {
    expect(normalizeSkillIcon("hammer")).toBe("lucide:hammer");
    expect(normalizeSkillIcon("  LUCIDE:Shield-Check ")).toBe("lucide:shield-check");
    expect(normalizeSkillIcon("mdi:robot")).toBe("mdi:robot");
    expect(normalizeSkillIcon("")).toBeNull();
    expect(normalizeSkillIcon(undefined)).toBeNull();
    expect(normalizeSkillIcon("https://evil.test/icon.svg")).toBeNull();
    expect(normalizeSkillIcon("<svg onload=alert(1)>")).toBeNull();
    expect(normalizeSkillIcon("heroicons:sparkles")).toBeNull();
    expect(normalizeSkillIcon("lucide:../etc/passwd")).toBeNull();
  });

  test("resolveSkillIcon and inspectSkillIcon return bundled icons or safe defaults", () => {
    expect(isBundledSkillIcon("hammer")).toBe(true);
    expect(isBundledSkillIcon("lucide:shield-check")).toBe(true);
    expect(isBundledSkillIcon("lucide:not-in-curated-bundle")).toBe(false);

    expect(resolveSkillIcon("hammer", true)).toBe("lucide:hammer");
    expect(resolveSkillIcon(undefined, true)).toBe(DEFAULT_BASE_SKILL_ICON);
    expect(resolveSkillIcon(undefined, false)).toBe(DEFAULT_ADDON_SKILL_ICON);
    expect(resolveSkillIcon("lucide:not-a-real-icon", true)).toBe(DEFAULT_BASE_SKILL_ICON);
    expect(resolveSkillIcon("lucide:not-a-real-icon", false)).toBe(DEFAULT_ADDON_SKILL_ICON);

    const inspected = inspectSkillIcon("lucide:unknown-xyz", false);
    expect(inspected).toEqual({
      icon: DEFAULT_ADDON_SKILL_ICON,
      normalized: "lucide:unknown-xyz",
      isFallback: true,
    });
  });
});

describe("skillCodegen (stem validation, JS spread guard & round-trip parsing)", () => {
  test("slugifySkillStem and validateSkillStem guard regex, Windows reserved names, and built-in stems", () => {
    expect(slugifySkillStem("PR Reviewer Pro!")).toBe("pr_reviewer_pro_");
    expect(validateSkillStem("")).toContain("required");
    expect(validateSkillStem("Bad Name")).toContain("lowercase");
    expect(validateSkillStem("con")).toContain("reserved");
    expect(validateSkillStem("nul")).toContain("reserved");
    expect(validateSkillStem("build", new Set(["build", "plan"]))).toContain("built-in");
    expect(validateSkillStem("pr_reviewer", new Set(["build"]))).toBeNull();
  });

  test("extending a base: true skill as an add-on explicitly emits base: false so JS spread cannot promote it", () => {
    const form = {
      ...createEmptyGuidedForm(),
      stem: "strict_audit_addon",
      name: "strict_audit_addon",
      description: "Read-only audit checklist",
      base: false,
      mode: "agentic" as const,
      usable: "ask" as const,
      icon: "shield-check",
      templateStem: "build",
      templateIsBase: true,
      readOnlyPreset: true,
      appendBaseBody: false,
      body: "Focus on security bugs.",
    };
    const js = generateSkillSource(form);
    expect(js).toContain('import base from "skill:build";');
    expect(js).toContain("...base,");
    expect(js).toContain("base: false,");
    expect(js).toContain('icon: "lucide:shield-check",');
    expect(js).toContain('write: "deny",');
    expect(js).toContain('edit: "deny",');

    const parsed = parseGuidedSkillSource(js, "strict_audit_addon", new Set(["build"]));
    expect(parsed).not.toBeNull();
    expect(parsed?.base).toBe(false);
    expect(parsed?.templateStem).toBe("build");
    expect(parsed?.templateIsBase).toBe(true);
    expect(parsed?.readOnlyPreset).toBe(true);
    expect(parsed?.icon).toBe("lucide:shield-check");
    expect(parsed?.body).toBe("Focus on security bugs.");
  });

  test("creating a base skill emits base: true, usable: deny, concrete mode, and round-trips cleanly", () => {
    const form = {
      ...createEmptyGuidedForm(),
      stem: "spanish_tutor",
      name: "spanish_tutor",
      displayName: "Spanish Tutor",
      description: "Conversational Spanish tutor",
      base: true,
      mode: "talk" as const,
      icon: "lucide:languages",
      approvalMode: "yolo" as const,
      silentNotify: true,
      templateStem: "talk_base",
      templateIsBase: false,
      appendBaseBody: true,
      body: "Reply in Spanish and correct mistakes gently.",
    };
    const js = generateSkillSource(form);
    expect(js).toContain("base: true,");
    expect(js).toContain('usable: "deny",');
    expect(js).toContain('mode: "talk",');
    expect(js).toContain('displayName: "Spanish Tutor",');
    expect(js).toContain('approvalMode: "yolo",');
    expect(js).toContain("silentNotify: true,");

    const parsed = parseGuidedSkillSource(js, "spanish_tutor");
    expect(parsed).not.toBeNull();
    expect(parsed?.base).toBe(true);
    expect(parsed?.displayName).toBe("Spanish Tutor");
    expect(parsed?.mode).toBe("talk");
    expect(parsed?.approvalMode).toBe("yolo");
    expect(parsed?.silentNotify).toBe(true);
    expect(parsed?.appendBaseBody).toBe(true);
    expect(parsed?.body).toBe("Reply in Spanish and correct mistakes gently.");
  });

  test("parseGuidedSkillSource returns null for custom JS logic so Code mode opens without data loss", () => {
    const complex = `
import a from "skill:agentic_base";
const helper = (x) => x.trim();
export default {
  ...a,
  name: "advanced",
  body: helper("hi"),
};
`;
    expect(parseGuidedSkillSource(complex, "advanced")).toBeNull();

    const customPerms = `export default {
  name: "custom_perms",
  description: "Custom permissions",
  permissions: { bash: "deny", webfetch: "allow" },
  body: \`Hello\`,
};`;
    expect(parseGuidedSkillSource(customPerms, "custom_perms")).toBeNull();
  });
});

describe("usePlugins skill RPCs (validate, upsert, delete, toggle, bulk plugin toggle, detail)", () => {
  test("routes all 6 skill commands & 3 events, tracks optimistic toggle rollback, and rolls skillFileErrors into errorCount", async () => {
    const sent: DaemonCommand[] = [];
    const toasts: { msg: string; kind?: "ok" | "err" }[] = [];
    let configRefreshed = 0;

    const [skills, setSkills] = createSignal<Record<string, SkillConfig>>({
      build: { name: "build", base: true, source: "builtin", enabled: true, canDisable: false, description: "Build", body: "" },
      reviewer: { name: "reviewer", base: true, source: "global", enabled: true, canDisable: true, editable: true, deletable: true, description: "Review", body: "" },
      "acme:lint": { name: "acme:lint", source: "plugin", pluginDir: "/plugins/acme", enabled: true, parentEnabled: true, skillDisabled: false, canDisable: true, description: "Lint", body: "" },
    });
    const [skillFileErrors] = createSignal<SkillFileErrorEntry[]>([
      { stem: "broken", file: "broken.js", source: "global", editable: true, deletable: true, error: "SyntaxError" },
    ]);

    let disposeRoot = () => {};
    const plugins = createRoot((dispose) => {
      disposeRoot = dispose;
      return createPlugins({
        send: (cmd) => sent.push(cmd),
        isOpen: () => true,
        isHostOnline: () => true,
        getHostId: () => "h1",
        plugins: () => [],
        mcps: () => [],
        skills,
        skillFileErrors,
        refreshConfig: async () => {
          configRefreshed += 1;
        },
        toast: (msg, kind) => toasts.push({ msg, kind }),
      });
    });

    try {
      expect(plugins.skillErrorCount()).toBe(1);
      expect(plugins.errorCount()).toBe(1);
      expect(plugins.attentionLabel()).toBe("1 plugin, MCP, or skill error");

      // 1. skill_validate
      const valPromise = plugins.validateSkill({ stem: "reviewer", source: "export default { name: 'reviewer' };" });
      const valCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_validate" }>;
      expect(valCmd.type).toBe("skill_validate");
      expect(valCmd.stem).toBe("reviewer");
      plugins.handleMessage({
        type: "skill_validation_result",
        requestId: valCmd.requestId,
        hostId: "h1",
        ok: true,
        stem: "reviewer",
        errors: [],
        warnings: ["Icon not specified"],
        skill: { name: "reviewer", description: "Review", base: true, mode: "agentic", usable: "deny" },
      });
      const valRes = await valPromise;
      expect(valRes.ok).toBe(true);
      expect(valRes.skill?.base).toBe(true);

      // 2. skill_set_enabled optimistic toggle + error rollback
      expect(plugins.isSkillEnabled(skills().reviewer!)).toBe(true);
      const togglePromise = plugins.setSkillEnabled("reviewer", false);
      expect(plugins.isSkillEnabled(skills().reviewer!)).toBe(false);
      const toggleCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_set_enabled" }>;
      expect(toggleCmd.type).toBe("skill_set_enabled");
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: toggleCmd.requestId,
        hostId: "h1",
        action: "set_enabled",
        name: "reviewer",
        enabled: false,
        ok: false,
        error: "cannot disable",
      });
      const toggleOutcome = await togglePromise;
      expect(toggleOutcome).toBe(false);
      // Rolled back optimistic overlay on error
      expect(plugins.isSkillEnabled(skills().reviewer!)).toBe(true);
      expect(toasts.some((t) => t.kind === "err" && t.msg.includes("cannot disable"))).toBe(true);

      // 3. skill_set_plugin_enabled_all
      const bulkPromise = plugins.setPluginSkillsEnabledAll("/plugins/acme", false);
      const bulkCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_set_plugin_enabled_all" }>;
      expect(bulkCmd.type).toBe("skill_set_plugin_enabled_all");
      expect(bulkCmd.pluginDir).toBe("/plugins/acme");
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: bulkCmd.requestId,
        hostId: "h1",
        action: "set_plugin_enabled_all",
        ok: true,
      });
      const bulkRes = await bulkPromise;
      expect(bulkRes).toBe(true);
      expect(configRefreshed).toBeGreaterThanOrEqual(1);

      // 4. get_skill_detail
      const detailPromise = plugins.fetchSkillDetail({ name: "reviewer" });
      const detailCmd = sent.at(-1) as Extract<DaemonCommand, { type: "get_skill_detail" }>;
      expect(detailCmd.type).toBe("get_skill_detail");
      plugins.handleMessage({
        type: "skill_detail",
        requestId: detailCmd.requestId,
        hostId: "h1",
        detail: {
          name: "reviewer",
          stem: "reviewer",
          file: "reviewer.js",
          description: "Review",
          base: true,
          usable: "deny",
          gated: false,
          source: "global",
          enabled: true,
          editable: true,
          deletable: true,
          canDisable: true,
          sourceCode: "export default { name: 'reviewer', base: true };",
        },
      });
      const detail = await detailPromise;
      expect(detail?.sourceCode).toContain("reviewer");

      // 5. skill_upsert
      const upsertPromise = plugins.upsertSkill({
        stem: "new_skill",
        source: "export default { name: 'new_skill', description: 'New', body: 'hi' };",
        createOnly: true,
      });
      const upsertCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_upsert" }>;
      expect(upsertCmd.type).toBe("skill_upsert");
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: upsertCmd.requestId,
        hostId: "h1",
        action: "upsert",
        name: "new_skill",
        stem: "new_skill",
        ok: true,
      });
      expect((await upsertPromise).ok).toBe(true);

      // 6. skill_delete
      const delPromise = plugins.deleteSkill({ name: "new_skill", stem: "new_skill" });
      const delCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_delete" }>;
      expect(delCmd.type).toBe("skill_delete");
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: delCmd.requestId,
        hostId: "h1",
        action: "delete",
        name: "new_skill",
        stem: "new_skill",
        ok: true,
      });
      expect(await delPromise).toBe(true);

      // Update skills signal cleanly to confirm reactivity still works
      setSkills((prev) => ({ ...prev }));
    } finally {
      disposeRoot();
    }
  });
});

describe("Skills Manager UI architectural invariants", () => {
  const skillsTab = readWeb("web/src/indirect-code/components/plugins/SkillsTab.tsx");
  const skillDetail = readWeb("web/src/indirect-code/components/plugins/SkillDetailDrawer.tsx");
  const pluginDetail = readWeb("web/src/indirect-code/components/plugins/PluginDetailDrawer.tsx");
  const pluginsView = readWeb("web/src/indirect-code/components/plugins/PluginsView.tsx");
  const editModal = readWeb("web/src/indirect-code/modals/EditSkillModal.tsx");
  const addTab = readWeb("web/src/indirect-code/components/plugins/AddPluginsTab.tsx");

  test("SkillsTab organizes Custom, From plugins (grouped per plugin), and immutable Built-in sections", () => {
    expect(skillsTab).toContain("Custom skills");
    expect(skillsTab).toContain("From plugins");
    expect(skillsTab).toContain("Core · Always enabled");
    expect(skillsTab).toContain("Plugin disabled — skills are inactive");
    expect(skillsTab).toContain("Enable all");
    expect(skillsTab).toContain("Disable all");
    expect(skillsTab).toContain("Fix code");
    // Built-in section has zero switches and zero Edit/Delete buttons — only Duplicate
    const builtinSection = skillsTab.slice(skillsTab.indexOf("Core · Always enabled"));
    expect(builtinSection).not.toContain("<Switch");
    expect(builtinSection).not.toContain("<ConfirmButton");
    expect(builtinSection).toContain("Duplicate");
  });

  test("SkillDetailDrawer hides Switch for built-ins (canDisable gate) and Edit/Delete for non-editable skills", () => {
    expect(skillDetail).toContain("canDisable()");
    expect(skillDetail).toContain("editable()");
    expect(skillDetail).toContain("deletable()");
    expect(skillDetail).toContain("Built-in · Always enabled");
    expect(skillDetail).not.toContain("data-usal");
  });

  test("PluginDetailDrawer syncs individual skill Switches, bulk toggle, and SkillDetailDrawer drill-down", () => {
    expect(pluginDetail).toContain("<SkillIcon");
    expect(pluginDetail).toContain("setSkillEnabled");
    expect(pluginDetail).toContain("setPluginSkillsEnabledAll");
    expect(pluginDetail).toContain("drillIntoSkill");
  });

  test("PluginsView wires Skills tab, contextual + Create skill button, and SkillDetailDrawer; EditSkillModal avoids data-usal", () => {
    expect(pluginsView).toContain('value: "skills"');
    expect(pluginsView).toContain("Create skill");
    expect(pluginsView).toContain("<SkillsTab");
    expect(pluginsView).toContain("<SkillDetailDrawer");
    expect(editModal).not.toContain("data-usal");
    expect(addTab).toContain('value: "skill"');
  });
});
