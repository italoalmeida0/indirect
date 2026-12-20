import { createSignal } from "solid-js";
import { render } from "solid-js/web";
import { RemoteCodeProvider } from "../../web/src/indirect-code/ctx";
import { PluginsView } from "../../web/src/indirect-code/components/plugins/PluginsView";
import { InstallPluginModal } from "../../web/src/indirect-code/modals/InstallPluginModal";
import { EditMcpServerModal } from "../../web/src/indirect-code/modals/EditMcpServerModal";
import { EditSkillModal } from "../../web/src/indirect-code/modals/EditSkillModal";
import { createPlugins } from "../../web/src/indirect-code/hooks/usePlugins";
import type {
  McpServerSummary,
  PluginSummary,
  PluginsRouteState,
  Project,
  SkillConfig,
} from "../../web/src/indirect-code/types";
import type { DaemonCommand } from "../../web/src/indirect-code/daemon-protocol";

function plugin(dir: string, displayName: string, enabled: boolean): PluginSummary {
  return {
    id: dir,
    dir,
    name: dir,
    hostId: "test",
    displayName,
    enabled,
    description: "Tools and guidelines for this workspace.",
    version: "1.2.0",
    author: "Indirect Labs",
    keywords: ["tools", "workflow"],
    scope: "global",
    isBuiltin: false,
    status: enabled ? "enabled" : "disabled",
    hasLogo: false,
    hasReadme: false,
    suggestedPrompts: ["Review the latest changes"],
    errorCount: 0,
    warningCount: 0,
    unsetVariableCount: 0,
    counts: { mcps: dir === "alpha" ? 1 : 0, skills: 2, rules: 1, hooks: 0 },
  };
}

render(() => {
  const [pluginsRoute, setPluginsRoute] = createSignal<PluginsRouteState>({ tab: "skills" });
  const [plugins, setPlugins] = createSignal([
    plugin("alpha", "Alpha Tools", true),
    plugin("beta", "Beta Notes", false),
  ]);
  const [projects] = createSignal<Project[]>([
    {
      id: "proj-demo",
      hostId: "test",
      name: "demo-workspace",
      path: "C:\\Users\\demo\\AppData\\Local\\Temp\\demo-workspace",
      createdAt: 1,
      trusted: false,
      trustState: "untrusted",
    },
  ]);
  const [mcps, setMcps] = createSignal<McpServerSummary[]>([
    {
      id: "local_vault",
      hostId: "test",
      name: "local_vault",
      scope: "global",
      transport: "stdio",
      enabled: true,
      status: "connected",
      authStatus: "none",
      commandSummary: "bun C:\\Users\\demo\\AppData\\Local\\Temp\\fake-mcp-server.ts --port 9999",
      toolCount: 2,
      eagerToolCount: 1,
      lazyToolCount: 1,
      resourceCount: 1,
      hasInstructions: true,
      unsetVariableCount: 0,
    },
    {
      id: "workspace_db",
      hostId: "test",
      name: "workspace_db",
      scope: "workspace",
      workspacePath: "C:\\Users\\demo\\AppData\\Local\\Temp\\demo-workspace",
      projectId: "proj-demo",
      transport: "stdio",
      enabled: false,
      status: "trust_required",
      authStatus: "none",
      commandSummary: "node C:\\Users\\demo\\AppData\\Local\\Temp\\demo-workspace\\db.js",
      toolCount: 0,
      eagerToolCount: 0,
      lazyToolCount: 0,
      resourceCount: 0,
      hasInstructions: false,
      unsetVariableCount: 0,
    },
    {
      id: "remote_api",
      hostId: "test",
      name: "remote_api",
      scope: "global",
      transport: "streamable-http",
      enabled: true,
      status: "error",
      authStatus: "none",
      urlHost: "api.example.com",
      toolCount: 0,
      eagerToolCount: 0,
      lazyToolCount: 0,
      resourceCount: 0,
      hasInstructions: false,
      unsetVariableCount: 0,
      lastError:
        'mcp http initialize: Post "https://api.example.com/mcp": lookup api.example.com: no such host',
    },
    {
      id: "alpha:cloud_secrets",
      hostId: "test",
      name: "cloud_secrets",
      scope: "plugin",
      pluginDir: "alpha",
      pluginName: "Alpha Tools",
      transport: "streamable-http",
      enabled: true,
      status: "connected",
      authStatus: "none",
      urlHost: "vault.example.com",
      toolCount: 3,
      eagerToolCount: 0,
      lazyToolCount: 3,
      resourceCount: 0,
      hasInstructions: false,
      unsetVariableCount: 0,
    },
  ]);
  const [skills, setSkills] = createSignal<Record<string, SkillConfig>>({
    build: {
      name: "build",
      description: "Implement and validate changes.",
      body: "",
      source: "builtin",
      enabled: true,
      base: true,
      mode: "agentic",
    },
    release: {
      name: "release",
      displayName: "Release Shipper",
      description: "Verify releases before shipping.",
      body: "Always verify build artifacts, inspect relevant code paths, and confirm clean git status before publishing.\n\nRun automated checks and summarize user-facing changes clearly so reviewers can sign off quickly.",
      source: "global",
      enabled: true,
      mode: "agentic",
      base: true,
      editable: true,
      deletable: true,
      canDisable: true,
    },
    ...Object.fromEntries(
      plugins().flatMap((pl) =>
        ["review", "notes"].map((stem) => {
          const name = `${pl.dir}:${stem}`;
          return [
            name,
            {
              name,
              stem,
              description: "Collect feedback and summarize changes.",
              body: "",
              source: "plugin",
              pluginDir: pl.dir,
              pluginDisplayName: pl.displayName,
              scope: pl.scope,
              mode: "agentic",
              enabled: pl.enabled,
              parentEnabled: pl.enabled,
              skillDisabled: false,
              canDisable: true,
              usable: "ask",
            },
          ];
        }),
      ),
    ),
  });

  // Send mirrored snapshots through the same hook as the application. No host is modified.
  function reply(cmd: DaemonCommand) {
    if (!("requestId" in cmd)) return;
    const requestId = cmd.requestId;
    if (cmd.type === "get_plugin_detail") {
      const summary = plugins().find((pl) => pl.dir === cmd.dir);
      domain.handleMessage({
        type: "plugin_detail",
        requestId,
        detail: {
          ...summary,
          installPath: "C:\\Users\\demo\\.indirect\\plugins\\alpha-tools",
          dataPath: "C:\\Users\\demo\\.indirect\\plugin-data\\alpha-tools",
          readme: "## Alpha Tools\n\nProvides workspace automation helpers (`lookup_orbit`, `ping_orbit`) and review workflows.",
          skills: Object.values(skills()).filter((sk) => sk.pluginDir === cmd.dir),
          mcpServers: mcps()
            .filter((m) => m.pluginDir === cmd.dir)
            .map((m) => ({
              serverId: m.id,
              serverKey: m.name,
              transport: m.transport,
              status: m.status,
              authStatus: m.authStatus,
              enabled: m.enabled,
              toolCount: m.toolCount,
              eagerToolCount: m.eagerToolCount,
              lazyToolCount: m.lazyToolCount,
            })),
          variables: [{ name: "SPACE", title: "Workspace name", configured: true }],
        },
      });
    } else if (cmd.type === "get_mcp_server_detail") {
      const srv = mcps().find((m) => m.id === cmd.serverId);
      domain.handleMessage({
        type: "mcp_server_detail",
        requestId,
        detail: {
          ...srv,
          command: srv?.transport === "stdio" ? "bun" : undefined,
          args: srv?.transport === "stdio" ? ["C:\\Users\\demo\\AppData\\Local\\Temp\\fake-mcp-server.ts"] : undefined,
          url: srv?.transport === "streamable-http" ? `https://${srv.urlHost}/mcp` : undefined,
          instructions: "Use this server for secure local vault lookups.",
          tools: srv?.status === "connected"
            ? [
                {
                  name: "read_secret",
                  description: "Fetch a named secret entry from the local vault.",
                  enabled: true,
                  eager: true,
                  inputSchema: {
                    type: "object",
                    properties: { key: { type: "string", description: "Secret key name" } },
                    required: ["key"],
                  },
                },
              ]
            : [],
          resources:
            srv?.resourceCount
              ? [{ uri: "vault://keys", name: "Vault index", mimeType: "application/json" }]
              : [],
          variables: [],
          stderrTail: srv?.lastError ? [srv.lastError] : [],
        },
      });
    } else if (cmd.type === "skill_set_enabled" || cmd.type === "skill_set_plugin_enabled_all") {
      setSkills((prev) =>
        Object.fromEntries(
          Object.entries(prev).map(([name, sk]) => {
            const match =
              cmd.type === "skill_set_enabled" ? name === cmd.name : sk.pluginDir === cmd.pluginDir;
            return [name, match ? { ...sk, enabled: cmd.enabled, skillDisabled: !cmd.enabled } : sk];
          }),
        ),
      );
      domain.handleMessage({ type: "skill_action_result", requestId, ok: true });
    } else if (cmd.type === "plugin_set_enabled") {
      setPlugins((list) =>
        list.map((pl) =>
          pl.dir === cmd.dir
            ? { ...pl, enabled: cmd.enabled, status: cmd.enabled ? "enabled" : "disabled" }
            : pl,
        ),
      );
      setSkills((prev) =>
        Object.fromEntries(
          Object.entries(prev).map(([name, sk]) => [
            name,
            sk.pluginDir === cmd.dir
              ? { ...sk, parentEnabled: cmd.enabled, enabled: cmd.enabled && !sk.skillDisabled }
              : sk,
          ]),
        ),
      );
      domain.handleMessage({ type: "plugin_action_result", requestId, ok: true });
    } else if (cmd.type === "set_workspace_trust") {
      setMcps((list) =>
        list.map((m) =>
          m.scope === "workspace"
            ? { ...m, enabled: true, status: "connected", toolCount: 1, lazyToolCount: 1 }
            : m,
        ),
      );
      domain.handleMessage({ type: "workspace_trust_updated", requestId, ok: true, trusted: true });
    } else if (cmd.type === "get_skill_detail") {
      const sk = skills()[cmd.name ?? ""];
      const longSource = [
        'import base from "skill:agentic_base";',
        "",
        "export default {",
        "  ...base,",
        `  name: ${JSON.stringify(sk?.name || "demo")},`,
        `  displayName: ${JSON.stringify(sk?.displayName || "Demo Skill")},`,
        `  description: ${JSON.stringify(sk?.description || "Verify releases before shipping.")},`,
        "  base: true,",
        '  usable: "deny",',
        '  mode: "agentic",',
        '  icon: "iconoven:rocket",',
        "  permissions: {",
        "    ...(base.permissions ?? {}),",
        '    bash: "ask",',
        "  },",
        '  body: "Always run build checks, inspect relevant code, and verify every artifact before cutting a release." + "\\n\\n" + (base.body || ""),',
        "};",
      ].join("\n");
      domain.handleMessage({
        type: "skill_detail",
        requestId,
        detail: {
          ...sk,
          file: `skills/${sk?.stem || sk?.name || "demo"}.js`,
          imports: ["agentic_base"],
          sourceCode: longSource,
        },
      });
    }
  }

  const domain = createPlugins({
    send: (cmd) => queueMicrotask(() => reply(cmd)),
    isOpen: () => true,
    isHostOnline: () => true,
    getHostId: () => "test",
    plugins,
    skills,
    mcps,
    skillFileErrors: () => [
      {
        stem: "broken",
        file: "skills/broken.js",
        source: "global",
        editable: true,
        deletable: true,
        error: "skill broken.js: skills/broken.js: at skills/broken.js:5:1: unexpected token in expression",
      },
    ],
    toast: () => {},
  });
  const empty = {} as any;
  return (
    <RemoteCodeProvider
      host={{ activeHost: () => ({ status: "online" }), wsOpen: () => true } as any}
      ui={{
        pluginsRoute,
        setPluginsRoute,
        setPluginsView: () => {},
        isMobile: () => window.innerWidth < 640,
      } as any}
      session={{ projects, currentProject: () => projects()[0] } as any}
      plugins={domain}
      transcript={empty}
      turnChanges={empty}
      composer={{ inputPrompt: () => "", setInputPrompt: () => {} } as any}
      modal={empty}
      queue={empty}
      background={empty}
    >
      <main data-density="compact" style={{ display: "flex", height: "100dvh" }}>
        <PluginsView />
      </main>
      <InstallPluginModal />
      <EditMcpServerModal />
      <EditSkillModal />
    </RemoteCodeProvider>
  );
}, document.getElementById("root")!);
