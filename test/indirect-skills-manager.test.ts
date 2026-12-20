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
const { notifiesOnTurnEnd } = await import("../web/src/indirect-code/hooks/useTurnNotify");
const {
  formatCompactError,
  formatCompactSkillError,
  formatIconLabel,
  formatSkillDescription,
  isPluginExceptionStatus,
  skillIconTone,
} = await import("../web/src/indirect-code/components/plugins/pluginHelpers");

const ROOT = path.join(import.meta.dir, "..");
const readWeb = (rel: string) => readFileSync(path.join(ROOT, rel), "utf8");

describe("skillIcons (offline CSP-safe icon catalog & resolution)", () => {
  test("every icon in SKILL_ICON_CATALOG resolves to a non-hidden entry in @iconify-json/iconoven/icons.json and has no duplicates", () => {
    const iconovenRaw = JSON.parse(
      readFileSync(path.join(ROOT, "node_modules/@iconify-json/iconoven/icons.json"), "utf8"),
    ) as {
      icons: Record<string, { body: string; hidden?: boolean }>;
      aliases?: Record<string, { parent: string }>;
    };
    const resolveIcon = (iconName: string, visited = new Set<string>()): boolean => {
      if (visited.has(iconName) || iconName.endsWith("-sharp")) return false;
      visited.add(iconName);
      const direct = iconovenRaw.icons[iconName];
      if (direct) return !direct.hidden;
      const alias = iconovenRaw.aliases?.[iconName];
      return alias?.parent ? resolveIcon(alias.parent, visited) : false;
    };
    const seen = new Set<string>();
    const missingOrHidden: string[] = [];

    for (const item of SKILL_ICON_CATALOG) {
      expect(item.id.startsWith("iconoven:")).toBe(true);
      expect(seen.has(item.id)).toBe(false);
      seen.add(item.id);
      const name = item.id.slice("iconoven:".length);
      if (!resolveIcon(name)) {
        missingOrHidden.push(item.id);
      }
    }
    expect(missingOrHidden).toEqual([]);
    expect(SKILL_ICON_CATALOG.length).toBeGreaterThanOrEqual(80);

    // Built-in, algorithm suite & all 11 genui_* icons must be included in the curated catalog
    for (const required of [
      "iconoven:hammer",
      "iconoven:list-checks",
      "iconoven:graduation-cap",
      "iconoven:messages",
      "iconoven:building-blocks",
      "iconoven:layers",
      "iconoven:sparkles",
      "iconoven:gamepad",
      "iconoven:chart-bar",
      "iconoven:cpu",
      "iconoven:bot",
      "iconoven:clipboard-list",
      "iconoven:flask",
      "iconoven:compass",
      "iconoven:briefcase",
      "iconoven:book-open",
      "iconoven:palette",
      "iconoven:orbit",
      "iconoven:database",
      "iconoven:share-nodes",
      "iconoven:spell-check",
      "iconoven:repeat",
      "iconoven:dice-pair",
    ]) {
      expect(seen.has(required)).toBe(true);
    }

    // Also verify every iconoven:* literal across the Skills Manager & composer UI files resolves non-hidden
    const uiFiles = [
      "web/src/indirect-code/components/plugins/Inventory.tsx",
      "web/src/indirect-code/components/plugins/PluginsTab.tsx",
      "web/src/indirect-code/components/plugins/McpServersTab.tsx",
      "web/src/indirect-code/components/plugins/McpServerDetailDrawer.tsx",
      "web/src/indirect-code/components/plugins/SkillsTab.tsx",
      "web/src/indirect-code/components/plugins/SkillDetailDrawer.tsx",
      "web/src/indirect-code/components/plugins/SkillEditorForm.tsx",
      "web/src/indirect-code/components/plugins/SkillIconPicker.tsx",
      "web/src/indirect-code/components/plugins/PluginDetailDrawer.tsx",
      "web/src/indirect-code/components/plugins/PluginsView.tsx",
      "web/src/indirect-code/modals/InstallPluginModal.tsx",
      "web/src/indirect-code/modals/EditMcpServerModal.tsx",
      "web/src/indirect-code/modals/EditSkillModal.tsx",
      "web/src/indirect-code/components/SkillIcon.tsx",
      "web/src/indirect-code/components/composer/ToolbarContext.tsx",
      "web/src/indirect-code/components/composer/ToolbarModel.tsx",
    ];
    const badUiIcons: string[] = [];
    for (const rel of uiFiles) {
      const src = readWeb(rel);
      for (const m of src.matchAll(/iconoven:([a-z0-9-]+)/g)) {
        const iconName = m[1]!;
        if (!resolveIcon(iconName)) {
          badUiIcons.push(`${rel}:iconoven:${iconName}`);
        }
      }
    }
    expect(badUiIcons).toEqual([]);
  });

  test("normalizeSkillIcon accepts bare names, iconoven/mdi prefixed names, and rejects legacy lucide or unsafe input", () => {
    expect(normalizeSkillIcon("hammer")).toBe("iconoven:hammer");
    expect(normalizeSkillIcon("  ICONOVEN:Shield-Check ")).toBe("iconoven:shield-check");
    expect(normalizeSkillIcon("mdi:robot")).toBe("mdi:robot");
    expect(normalizeSkillIcon("lucide:hammer")).toBeNull();
    expect(normalizeSkillIcon("")).toBeNull();
    expect(normalizeSkillIcon(undefined)).toBeNull();
    expect(normalizeSkillIcon("https://evil.test/icon.svg")).toBeNull();
    expect(normalizeSkillIcon("<svg onload=alert(1)>")).toBeNull();
    expect(normalizeSkillIcon("heroicons:sparkles")).toBeNull();
    expect(normalizeSkillIcon("iconoven:../etc/passwd")).toBeNull();
  });

  test("resolveSkillIcon and inspectSkillIcon return bundled icons or safe defaults", () => {
    expect(isBundledSkillIcon("hammer")).toBe(true);
    expect(isBundledSkillIcon("iconoven:shield-check")).toBe(true);
    expect(isBundledSkillIcon("iconoven:not-in-curated-bundle")).toBe(false);

    expect(resolveSkillIcon("hammer", true)).toBe("iconoven:hammer");
    expect(resolveSkillIcon(undefined, true)).toBe(DEFAULT_BASE_SKILL_ICON);
    expect(resolveSkillIcon(undefined, false)).toBe(DEFAULT_ADDON_SKILL_ICON);
    expect(resolveSkillIcon("iconoven:not-a-real-icon", true)).toBe(DEFAULT_BASE_SKILL_ICON);
    expect(resolveSkillIcon("iconoven:not-a-real-icon", false)).toBe(DEFAULT_ADDON_SKILL_ICON);

    const inspected = inspectSkillIcon("iconoven:unknown-xyz", false);
    expect(inspected).toEqual({
      icon: DEFAULT_ADDON_SKILL_ICON,
      normalized: "iconoven:unknown-xyz",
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
    expect(js).toContain("order: undefined,");
    expect(js).toContain('icon: "iconoven:shield-check",');
    expect(js).toContain('write: "deny",');
    expect(js).toContain('edit: "deny",');

    const parsed = parseGuidedSkillSource(js, "strict_audit_addon", new Set(["build"]));
    expect(parsed).not.toBeNull();
    expect(parsed?.base).toBe(false);
    expect(parsed?.templateStem).toBe("build");
    expect(parsed?.templateIsBase).toBe(true);
    expect(parsed?.readOnlyPreset).toBe(true);
    expect(parsed?.icon).toBe("iconoven:shield-check");
    expect(parsed?.body).toBe("Focus on security bugs.");
  });

  test("Add-on with Mode=Any extending a template emits mode: undefined (never mode: '') and icon: undefined when clearing base icon", () => {
    const form = {
      ...createEmptyGuidedForm(),
      stem: "any_mode_addon",
      name: "any_mode_addon",
      description: "Works in any mode",
      base: false,
      mode: "" as const,
      usable: "ask" as const,
      icon: "",
      templateStem: "build",
      templateIsBase: true,
      body: "Help everywhere.",
    };
    const js = generateSkillSource(form);
    expect(js).toContain("base: false,");
    expect(js).toContain("order: undefined,");
    expect(js).toContain("mode: undefined,");
    expect(js).toContain("icon: undefined,");
    expect(js).not.toContain('mode: ""');
    expect(js).not.toContain('icon: ""');

    const parsed = parseGuidedSkillSource(js, "any_mode_addon", new Set(["build"]));
    expect(parsed).not.toBeNull();
    expect(parsed?.base).toBe(false);
    expect(parsed?.mode).toBe("");
    expect(parsed?.icon).toBe("");
    expect(parsed?.body).toBe("Help everywhere.");
  });

  test("parseGuidedSkillSource ignores JS keywords and metadata-like snippets inside prompt body & description", () => {
    const bodyWithProseAndExamples = [
      "If the user asks for a class or function, switch to careful review.",
      "Loop for every changed file while checking const/let/var => arrows.",
      'Example snippet:\nbase: true,\nmode: "talk",\nrequires: ["foo"],\npermissions: { bash: "deny" }',
    ].join("\n");

    const form = {
      ...createEmptyGuidedForm(),
      stem: "prose_rich_addon",
      name: "prose_rich_addon",
      description: 'Guide for if/for/class reviews (base: true, mode: "talk")',
      base: false,
      mode: "agentic" as const,
      usable: "ask" as const,
      icon: "iconoven:eye",
      body: bodyWithProseAndExamples,
    };
    const js = generateSkillSource(form);
    const parsed = parseGuidedSkillSource(js, "prose_rich_addon");
    expect(parsed).not.toBeNull();
    expect(parsed?.base).toBe(false);
    expect(parsed?.mode).toBe("agentic");
    expect(parsed?.description).toBe(form.description);
    expect(parsed?.body).toBe(bodyWithProseAndExamples);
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
      icon: "iconoven:translate",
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

    const customOrder = `export default {
  name: "ordered_base",
  description: "Ordered",
  base: true,
  mode: "agentic",
  order: 15,
  body: \`Hello\`,
};`;
    expect(parseGuidedSkillSource(customOrder, "ordered_base")).toBeNull();

    const interpolated = "export default {\n  name: \"dyn\",\n  body: `Hello ${1 + 1}`,\n};";
    expect(parseGuidedSkillSource(interpolated, "dyn")).toBeNull();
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

      // 3. skill_set_plugin_enabled_all (foreground bulk toggles confirm in place with no success toast)
      const toastsBeforeBulk = toasts.length;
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
      await new Promise((r) => setTimeout(r, 250));
      expect(toasts.slice(toastsBeforeBulk)).toEqual([]);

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

  test("only the latest request owns details, errors and loading across a host reset", async () => {
    const sent: DaemonCommand[] = [];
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
        skills: () => ({
          build: { name: "build", source: "builtin", enabled: true, description: "", body: "" },
        }),
        toast: () => {},
      });
    });
    const read = (name: string) => {
      const promise = plugins.fetchSkillDetail({ name }, true);
      const cmd = sent.at(-1) as Extract<DaemonCommand, { type: "get_skill_detail" }>;
      const reply = (detail?: object) => plugins.handleMessage({
        type: "skill_detail", hostId: "h1", requestId: cmd.requestId,
        ...(detail ? { detail } : { error: "Obsolete error" }),
      });
      return { promise, reply };
    };
    try {
      expect(await plugins.setSkillEnabled("build", false)).toBe(false);
      expect(await plugins.deleteSkill({ name: "build" })).toBe(false);
      expect(sent).toHaveLength(0);
      const stale = read("build");
      const older = read("build");
      const latest = read("build");
      older.reply();
      await older.promise;
      expect(plugins.skillDetailErrors()).toEqual({});
      expect(plugins.skillDetailLoading()["name:build"]).toBe(true);
      latest.reply({ source: "builtin", name: "build", enabled: false, editable: true, deletable: true, canDisable: true });
      expect(await latest.promise).toMatchObject({ enabled: true, editable: false, deletable: false, canDisable: false });
      stale.reply({ source: "global", name: "build" });
      await stale.promise;
      expect(plugins.skillDetails()["name:build"]?.source).toBe("builtin");
      const scoped = read("acme:lint");
      scoped.reply({ source: "plugin", name: "acme:lint", stem: "lint" });
      await scoped.promise;
      expect(plugins.skillDetails()["stem:lint"]).toBeUndefined();
      const pending = read("build");
      plugins.reset();
      await pending.promise;
      expect(plugins.skillDetailErrors()).toEqual({});
      expect(plugins.skillDetailLoading()).toEqual({});
      expect(plugins.skillDetails()).toEqual({});
    } finally {
      disposeRoot();
    }
  });

  test("setSkillEnabled re-fetches cached SkillDetail in place without blanking, upsert rename clears old aliases, and broken files never index name:<stem>", async () => {
    const sent: DaemonCommand[] = [];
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
        skills: () => ({
          reviewer: { name: "reviewer", stem: "reviewer", base: true, source: "global", enabled: true, canDisable: true, description: "Review", body: "" },
          "acme:lint": { name: "acme:lint", stem: "lint", source: "plugin", pluginDir: "/plugins/acme", enabled: true, parentEnabled: true, skillDisabled: false, canDisable: true, description: "Lint", body: "" },
        }),
        toast: () => {},
      });
    });

    try {
      // Cache reviewer detail (indexed at both name:reviewer and stem:reviewer)
      const p1 = plugins.fetchSkillDetail({ name: "reviewer" });
      const cmd1 = sent.at(-1) as Extract<DaemonCommand, { type: "get_skill_detail" }>;
      plugins.handleMessage({
        type: "skill_detail",
        requestId: cmd1.requestId,
        hostId: "h1",
        detail: {
          name: "reviewer",
          stem: "reviewer",
          file: "skills/reviewer.js",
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
      await p1;
      expect(plugins.skillDetails()["name:reviewer"]?.enabled).toBe(true);
      expect(plugins.skillDetails()["stem:reviewer"]?.enabled).toBe(true);

      // Toggle reviewer -> succeeds -> cached detail stays populated while forced refresh fires in place!
      const toggleP = plugins.setSkillEnabled("reviewer", false);
      const toggleCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_set_enabled" }>;
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: toggleCmd.requestId,
        hostId: "h1",
        action: "set_enabled",
        name: "reviewer",
        enabled: false,
        ok: true,
      });
      expect(await toggleP).toBe(true);
      // Drawer is NOT blanked out while refresh is in flight
      expect(plugins.skillDetails()["name:reviewer"]).toBeDefined();
      const refreshCmd = sent.at(-1) as Extract<DaemonCommand, { type: "get_skill_detail" }>;
      expect(refreshCmd.type).toBe("get_skill_detail");
      expect(refreshCmd.name).toBe("reviewer");
      plugins.handleMessage({
        type: "skill_detail",
        requestId: refreshCmd.requestId,
        hostId: "h1",
        detail: {
          name: "reviewer",
          stem: "reviewer",
          file: "skills/reviewer.js",
          description: "Review",
          base: true,
          usable: "deny",
          gated: false,
          source: "global",
          enabled: false,
          editable: true,
          deletable: true,
          canDisable: true,
          sourceCode: "export default { name: 'reviewer', base: true };",
        },
      });
      await Promise.resolve();
      expect(plugins.skillDetails()["name:reviewer"]?.enabled).toBe(false);

      // Rename via upsertSkill clears BOTH old name:reviewer and stem:reviewer
      const renameP = plugins.upsertSkill({
        stem: "reviewer_v2",
        previousStem: "reviewer",
        source: "export default { name: 'reviewer_v2', base: true };",
      });
      const renameCmd = sent.at(-1) as Extract<DaemonCommand, { type: "skill_upsert" }>;
      plugins.handleMessage({
        type: "skill_action_result",
        requestId: renameCmd.requestId,
        hostId: "h1",
        action: "upsert",
        name: "reviewer_v2",
        stem: "reviewer_v2",
        ok: true,
      });
      expect((await renameP).ok).toBe(true);
      expect(plugins.skillDetails()["name:reviewer"]).toBeUndefined();
      expect(plugins.skillDetails()["stem:reviewer"]).toBeUndefined();

      // Broken skill file with empty name must NOT coerce name=stem or populate name:<stem>
      const brokenP = plugins.fetchSkillDetail({ stem: "broken" });
      const brokenCmd = sent.at(-1) as Extract<DaemonCommand, { type: "get_skill_detail" }>;
      plugins.handleMessage({
        type: "skill_detail",
        requestId: brokenCmd.requestId,
        hostId: "h1",
        detail: {
          name: "",
          stem: "broken",
          file: "skills/broken.js",
          description: "",
          base: false,
          usable: "deny",
          gated: false,
          source: "global",
          enabled: false,
          editable: true,
          deletable: true,
          canDisable: false,
          sourceCode: "export default {{{",
          loadError: "SyntaxError: unexpected token",
        },
      });
      const broken = await brokenP;
      expect(broken?.name).toBe("");
      expect(broken?.loadError).toContain("SyntaxError");
      expect(plugins.skillDetails()["stem:broken"]).toBeDefined();
      expect(plugins.skillDetails()["name:broken"]).toBeUndefined();
    } finally {
      disposeRoot();
    }
  });
});

describe("multi-host turn notifications (notifiesOnTurnEnd threads hostId)", () => {
  test("passes session.hostId into lookupSkill so each host resolves its own silentNotify flag", () => {
    const byHost: Record<string, Record<string, { silentNotify?: boolean }>> = {
      hostA: { coach: { silentNotify: true } },
      hostB: { coach: { silentNotify: false } },
    };
    const lookup = (name: string, hostId?: string) => (hostId ? byHost[hostId]?.[name] : undefined);

    expect(
      notifiesOnTurnEnd(
        { id: "s1", title: "A", hostId: "hostA", options: { mode: "agentic" }, skills: { coach: { priority: 1, active: true } } },
        lookup,
      ),
    ).toBe(false);
    expect(
      notifiesOnTurnEnd(
        { id: "s2", title: "B", hostId: "hostB", options: { mode: "agentic" }, skills: { coach: { priority: 1, active: true } } },
        lookup,
      ),
    ).toBe(true);
  });
});

describe("Compact error formatting for MCP & Skill inventory rows", () => {
  test("formatCompactError turns verbose Go transport errors into calm readable summaries", () => {
    expect(
      formatCompactError(
        'mcp http initialize: Post "https://api.example.com/mcp": lookup api.example.com: no such host',
      ),
    ).toBe("Cannot reach api.example.com — host not found");
    expect(
      formatCompactError('Post "https://vault.local/mcp": dial tcp 127.0.0.1:8080: connection refused'),
    ).toBe("Cannot connect to vault.local — connection refused");
    expect(formatCompactError('exec: "uvx": executable file not found in $PATH')).toBe(
      'Command "uvx" not found',
    );
  });

  test("formatCompactSkillError strips redundant filename prefixes and highlights line:col", () => {
    expect(
      formatCompactSkillError(
        "skill broken_demo.js: skills/broken_demo.js: at skills/broken_demo.js:5:1: unexpected token in expression",
        "skills/broken_demo.js",
      ),
    ).toBe("Line 5:1 · unexpected token in expression");
    expect(
      formatCompactSkillError("Unexpected token at skills/broken.js:12:4", "skills/broken.js"),
    ).toBe("Line 12:4 · Unexpected token");
  });

  test("pluginHelpers humanizes skill descriptions, icon labels, medallion tones, and exception statuses", () => {
    expect(
      formatSkillDescription({
        name: "generative_ui_agentic",
        description: "Activate when an interactive visual widget makes a developer answer clearer.",
      }),
    ).toBe("Render interactive diagrams, simulators, and visual widgets inline in agentic answers.");
    expect(
      formatSkillDescription({
        name: "talk",
        description: "Conversational agent with web research, no workspace access",
      }),
    ).toBe("Conversational agent with web research, no workspace access.");
    expect(formatIconLabel("iconoven:rocket")).toBe("Rocket");
    expect(formatIconLabel("iconoven:list-checks")).toBe("List checks");
    expect(skillIconTone({ name: "build", base: true, mode: "agentic" }, true)).toBe("accent");
    expect(skillIconTone({ name: "plan", base: true, mode: "agentic" }, true)).toBe("violet");
    expect(skillIconTone({ name: "learning", base: true, mode: "agentic" }, true)).toBe("amber");
    expect(skillIconTone({ name: "talk", base: true, mode: "talk" }, true)).toBe("green");
    expect(skillIconTone({ name: "build", base: true, mode: "agentic" }, false)).toBe("muted");
    expect(isPluginExceptionStatus("enabled")).toBe(false);
    expect(isPluginExceptionStatus("disabled")).toBe(false);
    expect(isPluginExceptionStatus("setup_needed")).toBe(true);
    expect(isPluginExceptionStatus("error")).toBe(true);
  });
});

describe("Skills Manager UI architectural invariants", () => {
  const skillsTab = readWeb("web/src/indirect-code/components/plugins/SkillsTab.tsx");
  const skillDetail = readWeb("web/src/indirect-code/components/plugins/SkillDetailDrawer.tsx");
  const pluginDetail = readWeb("web/src/indirect-code/components/plugins/PluginDetailDrawer.tsx");
  const pluginsView = readWeb("web/src/indirect-code/components/plugins/PluginsView.tsx");
  const editModal = readWeb("web/src/indirect-code/modals/EditSkillModal.tsx");
  const installModal = readWeb("web/src/indirect-code/modals/InstallPluginModal.tsx");
  const editMcpModal = readWeb("web/src/indirect-code/modals/EditMcpServerModal.tsx");
  const editorForm = readWeb("web/src/indirect-code/components/plugins/SkillEditorForm.tsx");
  const sessionsStore = readWeb("web/src/indirect-code/store/sessions.ts");

  test("SkillsTab organizes Custom (with inline broken file rows), From plugins, and immutable Built-in sections", () => {
    expect(skillsTab).toContain('data-skills-section="custom"');
    expect(skillsTab).toContain("From plugins");
    expect(skillsTab).toContain("Always enabled");
    // Disabled plugins surface recovery CTA directly in the group header (no redundant sub-row) and pause child switches
    expect(skillsTab).not.toContain("Plugin disabled");
    expect(skillsTab).toContain("Enable plugin");
    expect(skillsTab).toContain("rc-switch-paused");
    expect(skillsTab).toContain("Enable all");
    expect(skillsTab).toContain("Disable all");
    expect(skillsTab).toContain("data-skill-file-error");
    // Bulk toggles evaluate over allToggleableSkills (unfiltered) and exclude workspace plugins
    expect(skillsTab).toContain("group.allToggleableSkills");
    expect(skillsTab).toContain('group.scope !== "workspace"');
    // Built-in section has zero switches and zero Edit/Delete buttons — only Duplicate
    const builtinSection = skillsTab.slice(skillsTab.indexOf('data-skills-section="builtin"'));
    expect(builtinSection).not.toContain("<Switch");
    expect(builtinSection).not.toContain("<ConfirmButton");
    expect(builtinSection).not.toContain("<InventoryConfirmButton");
    expect(builtinSection).not.toContain("<RowConfirmDelete");
    expect(builtinSection).toContain("Duplicate");
  });

  test("SkillDetailDrawer hides Switch for built-ins (canDisable gate), defaults safely while loading, and matches parent-disabled CTAs", () => {
    expect(skillDetail).toContain("canDisable()");
    expect(skillDetail).toContain("editable()");
    expect(skillDetail).toContain("deletable()");
    expect(skillDetail).toContain("Built-in · Always enabled");
    expect(skillDetail).toContain('pl.status === "setup_needed"');
    expect(skillDetail).toContain('pl.status === "trust_required"');
    expect(skillDetail).not.toContain('detail()?.source ?? summary()?.source ?? "global"');
    expect(skillDetail).not.toContain("data-usal");
  });

  test("PluginDetailDrawer syncs individual skill Switches, bulk toggle over toggleable skills, and gates workspace plugins read-only", () => {
    expect(pluginDetail).toContain("<SkillIcon");
    expect(pluginDetail).toContain("setSkillEnabled");
    expect(pluginDetail).toContain("setPluginSkillsEnabledAll");
    expect(pluginDetail).toContain("drillIntoSkill");
    expect(pluginDetail).toContain("!isWorkspace() && enabled() && toggleableSkills().length >= 2");
    expect(pluginDetail).toContain("!isWorkspace() && sk.canDisable !== false");
    expect(pluginDetail).toContain("<Show when={!isWorkspace()}>");
    expect(pluginDetail).toContain("{enabledCount()}/{toggleableSkills().length} active");
  });

  test("SkillEditorForm isolates hydration from background config pulls, protects Code mode on stem edits, and filters plugin templates", () => {
    expect(editorForm).toContain("on(\n      () => [props.mode, props.initial, props.initialStem, props.detailVersion] as const");
    expect(editorForm).toContain("untrack(() => suggestDuplicateStem");
    expect(editorForm).toContain('if (editorMode() === "guided" && !codeDirtyFromGuided())');
    expect(editorForm).toContain('props.mode === "duplicate" && activeStem()');
    expect(editorForm).toContain('=== "plugin"');
    expect(sessionsStore).toContain('if (rawSource === "plugin") continue;');
  });

  test("PluginsView uses a 3-tab topbar with contextual modal triggers (Install / Add / New skill) and no data-usal on modals", () => {
    expect(pluginsView).toContain('value: "plugins"');
    expect(pluginsView).toContain('value: "mcps"');
    expect(pluginsView).toContain('value: "skills"');
    expect(pluginsView).not.toContain("Back to chat");
    expect(pluginsView).not.toContain('value: "add"');
    expect(pluginsView).toContain("New skill");
    expect(pluginsView).toContain("<SkillsTab");
    expect(pluginsView).toContain("<SkillDetailDrawer");
    expect(pluginsView).toContain("const totalSkillCount = createMemo(() => visibleSkills().length + p.skillErrorCount());");
    expect(pluginsView).toContain("formatTabCount(enabledPluginCount(), p.plugins().length)");
    expect(pluginsView).toContain("formatTabCount(connectedMcpCount(), p.mcps().length)");
    expect(pluginsView).toContain("formatTabCount(enabledSkillCount(), totalSkillCount())");
    expect(pluginsView).not.toContain("rc-tab-denom");
    expect(editModal).not.toContain("data-usal");
    expect(installModal).not.toContain("data-usal");
    expect(editMcpModal).not.toContain("data-usal");
  });

  test("SkillsTab uses non-hidden circle-alert icon, renders broken files inline, and avoids empty Custom box when sourceFilter is all", () => {
    expect(skillsTab).not.toContain("iconoven:file-warning");
    expect(skillsTab).toContain("iconoven:alert-circle");
    expect(skillsTab).not.toContain('data-skills-custom-empty="compact"');
    expect(skillsTab).toContain('sourceFilter() === "all" && hasCustomRows()');
  });

  test("ConfirmButton guards synchronous focusout during idle->confirm unmount so Chrome clicks open confirm phase", () => {
    const overlaySrc = readWeb("web/src/ds/components/overlay.tsx");
    const start = overlaySrc.indexOf("export function ConfirmButton");
    const confirmSrc = overlaySrc.slice(start);
    expect(confirmSrc).toContain("let transitioning = false;");
    expect(confirmSrc).toContain('transitioning = next === "confirm";');
    expect(confirmSrc).toContain("if (transitioning || phase() !== \"confirm\") return;");
    expect(confirmSrc).toContain("!root?.contains(document.activeElement)");
    // Drawer dialog element carries data-state so rapid double-Escape is never swallowed while closing
    const drawerSrc = overlaySrc.slice(0, start);
    expect(drawerSrc).toContain('role="dialog"');
    expect(drawerSrc).toContain("data-state={presence.state()}");
  });

  test("ToolbarContext collapses desktop trigger responsively below sm so narrow viewports never collide with Voice/Send", () => {
    const toolbarCtx = readWeb("web/src/indirect-code/components/composer/ToolbarContext.tsx");
    expect(toolbarCtx).toContain("w-7 px-0 sm:w-auto sm:px-2");
    expect(toolbarCtx).toContain("truncate max-w-[8.5rem] md:max-w-[11rem]");
  });

  test("Round 3 polish: paused rows avoid heavy opacity fade, Agentic terminology is consistent, Scope helper text is dynamic, and Approval mode has helper captions", () => {
    const mcpEditor = readWeb("web/src/indirect-code/components/plugins/McpServerEditorForm.tsx");
    expect(skillsTab).toContain("rc-skill-row-paused");
    expect(skillsTab).not.toContain("opacity-55");
    expect(skillDetail).toContain('resolvedMode() === "talk" ? "Conversation" : "Agentic"');
    expect(editorForm).toContain('sk.mode === "talk" ? "Conversation" : "Agentic"');
    expect(editorForm).toContain("Runs inside a project folder with workspace tools.");
    expect(editorForm).toContain("Primary preset — only one active per conversation.");
    expect(editModal).toContain("Create a custom base skill or add-on in JavaScript.");
    expect(editorForm).toContain("Uses your default session permission mode.");
    expect(editorForm).toContain("Prompts for confirmation before running tools.");
    expect(editorForm).toContain("Automatically approves workspace-safe tool calls.");
    expect(editorForm).toContain("rc-input-group flex h-8 box-border");
    expect(installModal).toContain("Available across all projects");
    expect(installModal).toContain("Scoped to ${currentProject()!.name}");
    expect(installModal).toContain('class="h-8 box-border shrink-0"');
    expect(mcpEditor).toContain("Available across all projects");
    expect(mcpEditor).toContain("Scoped to ${currentProject()!.name}");
  });

  test("Round 8 visual craft: compact tab counts, embedded secret toggle, transport-aware MCP Advanced header, snug prose code, and balanced template caption", () => {
    const inventoryCss = readWeb("web/src/styles/inventory.css");
    const varsForm = readWeb("web/src/indirect-code/components/plugins/PluginVariablesForm.tsx");
    const mcpEditor = readWeb("web/src/indirect-code/components/plugins/McpServerEditorForm.tsx");

    // 1. Compact tab count formatting on both desktop and mobile (never 0/0 or redundant N/N)
    expect(pluginsView).toContain('if (total === 0) return "0";');
    expect(pluginsView).toContain("return active === total ? String(total) : `${active}/${total}`;");
    expect(inventoryCss).not.toContain("rc-tab-denom");

    // 2 & 3. Full-width secret input with embedded eye toggle and no duplicate Setup required pill in card header
    expect(varsForm).not.toContain("Setup required");
    expect(varsForm).toContain('<div class="relative min-w-0 flex-1">');
    expect(varsForm).toContain("pl-2.5 pr-8 font-mono text-xs");
    expect(varsForm).toContain("absolute right-1 top-1/2 -translate-y-1/2");

    // 4. Snug editorial inline code inside drawer prose
    expect(inventoryCss).toContain("box-shadow: none !important;");
    expect(inventoryCss).toContain("padding-inline: 0.16rem !important;");

    // 5. Transport-aware MCP Advanced accordion header
    expect(mcpEditor).toContain('transport() === "streamable-http"');
    expect(mcpEditor).toContain('"Advanced (timeout, tool loading, and network)"');
    expect(mcpEditor).toContain('"Advanced (timeout and tool loading)"');

    // 6. Balanced 2-column baseline on Extend template / skill + Approval mode
    expect(editorForm).toContain("flex h-8 box-border w-full items-center justify-between");
    expect(editorForm).toContain("Imports template with base: false so it stays an add-on.");
    expect(editorForm).toContain("Inherits permissions and defaults from this template.");
    expect(editorForm).toContain("Starts standalone without importing another skill.");
  });

  test("Round 9 polish: McpServerEditorForm hoists SegmentedControl options, pairs Editor/Scope captions, and aligns Preload by default with per-tool overrides", () => {
    const mcpEditor = readWeb("web/src/indirect-code/components/plugins/McpServerEditorForm.tsx");

    expect(mcpEditor).toContain("const MCP_EDITOR_MODE_OPTIONS:");
    expect(mcpEditor).toContain("const MCP_SCOPE_OPTIONS:");
    expect(mcpEditor).toContain("options={MCP_EDITOR_MODE_OPTIONS}");
    expect(mcpEditor).toContain("options={MCP_SCOPE_OPTIONS}");
    expect(mcpEditor).toContain("Edit server configuration as JSON");
    expect(mcpEditor).toContain("Structured fields for server settings");
    expect(mcpEditor).toContain('<Show when={scope() !== "workspace"}>');

    expect(mcpEditor).not.toContain("Preload all tools");
    expect(mcpEditor).toContain("Preload by default");
    expect(mcpEditor).toContain("Per-request limit (300s default, -1 disables)");
    expect(mcpEditor).toContain("Preloads new tools; per-tool overrides apply");
    expect(mcpEditor).toContain("On demand by default; per-tool overrides apply");
  });
});
