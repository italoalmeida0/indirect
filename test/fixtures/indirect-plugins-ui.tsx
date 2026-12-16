import { createSignal } from "solid-js";
import { render } from "solid-js/web";
import { RemoteCodeProvider } from "../../web/src/indirect-code/ctx";
import { PluginsView } from "../../web/src/indirect-code/components/plugins/PluginsView";
import { createPlugins } from "../../web/src/indirect-code/hooks/usePlugins";
import type { PluginSummary, PluginsRouteState, SkillConfig } from "../../web/src/indirect-code/types";
import type { DaemonCommand } from "../../web/src/indirect-code/daemon-protocol";

function plugin(dir: string, displayName: string, enabled: boolean): PluginSummary {
  return {
    id: dir, dir, name: dir, hostId: "test", displayName, enabled,
    description: "Tools and guidelines for this workspace.", version: "1.2.0", author: "Indirect Labs",
    keywords: [], scope: "global", isBuiltin: false, status: enabled ? "enabled" : "disabled",
    hasLogo: false, hasReadme: false, suggestedPrompts: [], errorCount: 0, warningCount: 0,
    unsetVariableCount: 0, counts: { mcps: 0, skills: 2, rules: 0, hooks: 0 },
  };
}

render(() => {
  const [pluginsRoute, setPluginsRoute] = createSignal<PluginsRouteState>({ tab: "skills" });
  const [plugins, setPlugins] = createSignal([plugin("alpha", "Alpha Tools", true), plugin("beta", "Beta Notes", false)]);
  const [skills, setSkills] = createSignal<Record<string, SkillConfig>>({
    build: { name: "build", description: "Implement and validate changes.", body: "", source: "builtin", enabled: true, base: true },
    release: { name: "release", displayName: "Release Shipper", description: "Verify releases before shipping.", body: "",
      source: "global", enabled: true, mode: "agentic", base: true, editable: true, deletable: true, canDisable: true },
    ...Object.fromEntries(plugins().flatMap((pl) => ["review", "notes"].map((stem) => {
      const name = `${pl.dir}:${stem}`;
      return [name, {
        name, stem, description: "Collect feedback and summarize changes.", body: "", source: "plugin",
        pluginDir: pl.dir, pluginDisplayName: pl.displayName, scope: pl.scope, mode: "agentic",
        enabled: pl.enabled, parentEnabled: pl.enabled, skillDisabled: false, canDisable: true, usable: "ask",
      }];
    }))),
  });
  // Send mirrored snapshots through the same hook as the application. No host is modified.
  function reply(cmd: DaemonCommand) {
    if (!("requestId" in cmd)) return;
    const requestId = cmd.requestId;
    if (cmd.type === "get_plugin_detail") {
      const summary = plugins().find((pl) => pl.dir === cmd.dir);
      domain.handleMessage({ type: "plugin_detail", requestId, detail: {
        ...summary, skills: Object.values(skills()).filter((sk) => sk.pluginDir === cmd.dir),
        variables: [{ name: "SPACE", title: "Workspace name", configured: true }],
      } });
    } else if (cmd.type === "skill_set_enabled" || cmd.type === "skill_set_plugin_enabled_all") {
      setSkills((prev) => Object.fromEntries(Object.entries(prev).map(([name, sk]) => {
        const match = cmd.type === "skill_set_enabled" ? name === cmd.name : sk.pluginDir === cmd.pluginDir;
        return [name, match ? { ...sk, enabled: cmd.enabled, skillDisabled: !cmd.enabled } : sk];
      })));
      domain.handleMessage({ type: "skill_action_result", requestId, ok: true });
    } else if (cmd.type === "plugin_set_enabled") {
      setPlugins((list) => list.map((pl) => pl.dir === cmd.dir
        ? { ...pl, enabled: cmd.enabled, status: cmd.enabled ? "enabled" : "disabled" }
        : pl));
      setSkills((prev) => Object.fromEntries(Object.entries(prev).map(([name, sk]) => [
        name, sk.pluginDir === cmd.dir ? { ...sk, parentEnabled: cmd.enabled, enabled: cmd.enabled && !sk.skillDisabled } : sk,
      ])));
      domain.handleMessage({ type: "plugin_action_result", requestId, ok: true });
    } else if (cmd.type === "get_skill_detail") {
      domain.handleMessage({ type: "skill_detail", requestId, detail: { ...skills()[cmd.name ?? ""] } });
    }
  }
  const domain = createPlugins({
    send: (cmd) => queueMicrotask(() => reply(cmd)),
    isOpen: () => true, isHostOnline: () => true, getHostId: () => "test",
    plugins, skills, mcps: () => [],
    skillFileErrors: () => [{ stem: "broken", file: "skills/broken.js", source: "global",
      editable: true, deletable: true, error: "Unexpected token at skills/broken.js:5:1" }],
    toast: () => {},
  });
  const empty = {} as any;
  return (
    <RemoteCodeProvider
      host={{ activeHost: () => ({ status: "online" }), wsOpen: () => true } as any}
      ui={{ pluginsRoute, setPluginsRoute, isMobile: () => window.innerWidth < 640 } as any}
      session={{ projects: () => [] } as any}
      plugins={domain} transcript={empty} turnChanges={empty} composer={empty} modal={empty}
      queue={empty} background={empty}
    >
      <main style={{ display: "flex", height: "100dvh" }}><PluginsView /></main>
    </RemoteCodeProvider>
  );
}, document.getElementById("root")!);
