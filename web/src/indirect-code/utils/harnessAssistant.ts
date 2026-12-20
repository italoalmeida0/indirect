import type { HarnessStarterSource } from "../types";

export interface HarnessStarterChip {
  id: string;
  label: string;
  prompt: string;
  icon: string;
}

export const HARNESS_ASSISTANT_SUBTITLE =
  "Configure host settings, build plugins & skills, install MCP servers, or inspect and recover sessions.";

const HARNESS_STARTERS: Record<HarnessStarterSource, readonly HarnessStarterChip[]> = {
  plugins: [
    {
      id: "create-plugin",
      label: "Create a new plugin",
      icon: "iconoven:puzzle",
      prompt:
        "Help me create a new Indirect Code plugin. Ask what capabilities (skills, MCP servers, rules, or hooks) it should include, scaffold it, validate it, and install it.",
    },
    {
      id: "troubleshoot-plugin",
      label: "Troubleshoot a plugin error",
      icon: "iconoven:bug",
      prompt:
        "Inspect my installed plugins for errors, missing variables, or trust/validation issues and help me fix them.",
    },
    {
      id: "add-hook-or-rule",
      label: "Add a hook or rule to a plugin",
      icon: "iconoven:workflow",
      prompt:
        "List my installed plugins and help me add a rule or hook to one of them, then validate and reload it.",
    },
    {
      id: "validate-reload-plugins",
      label: "Validate & reload installed plugins",
      icon: "iconoven:shield-check",
      prompt:
        "Validate all installed plugins on this host, report any warnings or errors, and refresh the plugin registry.",
    },
  ],
  mcps: [
    {
      id: "install-test-mcp",
      label: "Install & test an MCP server",
      icon: "iconoven:plug",
      prompt:
        "Help me install and configure a new MCP server (stdio or HTTP), wire any required secrets safely, and verify its connection and tools.",
    },
    {
      id: "fix-mcp",
      label: "Fix a failing MCP connection",
      icon: "iconoven:wrench",
      prompt:
        "Inspect all MCP servers on this host, diagnose any connection, OAuth, or configuration errors, and help me fix them.",
    },
    {
      id: "inspect-mcp-tools",
      label: "Inspect MCP tools & permissions",
      icon: "iconoven:eye-scan",
      prompt:
        "Inspect my configured MCP servers, their exposed tools, eager/lazy loading policies, and any permission or network rules.",
    },
  ],
  skills: [
    {
      id: "create-js-skill",
      label: "Create a custom JS skill",
      icon: "iconoven:sparkles",
      prompt:
        "Help me create a custom JavaScript skill in skills/ — ask what mode or add-on behavior I want, write the module, validate it, and verify it loads cleanly.",
    },
    {
      id: "extend-build-skill",
      label: "Extend build mode with a skill",
      icon: "iconoven:layers",
      prompt:
        "Help me create a custom base skill that imports and extends skill:build with custom instructions or tool permissions.",
    },
    {
      id: "fix-skill-error",
      label: "Fix a skill load error",
      icon: "iconoven:bug",
      prompt:
        "Check all skill load errors on this host, inspect the failing JS modules, and help me fix and revalidate them.",
    },
  ],
  secrets: [
    {
      id: "setup-secrets",
      label: "Help set up secrets safely",
      icon: "iconoven:key",
      prompt:
        "Check my host secrets vault status and help me wire secret placeholders safely into plugins or MCP servers without ever printing secret values.",
    },
    {
      id: "troubleshoot-vault",
      label: "Troubleshoot vault or secret placeholders",
      icon: "iconoven:lock",
      prompt:
        "Diagnose any unset secret variables or placeholder resolution issues across my plugins and MCP servers.",
    },
  ],
  settings: [
    {
      id: "host-health-check",
      label: "Run a full host health check",
      icon: "iconoven:stethoscope",
      prompt:
        "Run a full health check of this Indirect Code host: check settings, permission rules, installed plugins, MCP servers, skills, and any errors or warnings.",
    },
    {
      id: "recover-session",
      label: "Diagnose or recover a broken session",
      icon: "iconoven:activity",
      prompt:
        "Inspect recent sessions on this host and help me diagnose or recover a stuck, corrupted, or failing conversation.",
    },
    {
      id: "configure-settings",
      label: "Configure permissions & settings",
      icon: "iconoven:sliders",
      prompt:
        "Review my current host settings, default access mode, and permission rules, and help me tune them safely.",
    },
    {
      id: "create-plugin-or-mcp",
      label: "Create a plugin or install an MCP",
      icon: "iconoven:puzzle",
      prompt:
        "Help me either create a new custom plugin/skill or install and test a new MCP server on this host.",
    },
  ],
};

export function harnessStartersFor(
  source?: HarnessStarterSource,
): readonly HarnessStarterChip[] {
  if (source && source in HARNESS_STARTERS) {
    return HARNESS_STARTERS[source];
  }
  return HARNESS_STARTERS.settings;
}
