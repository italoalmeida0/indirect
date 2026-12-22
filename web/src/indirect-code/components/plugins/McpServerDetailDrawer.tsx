import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import {
  ConnectedBeacon,
  InventoryConfirmButton,
  InventoryIconTile,
  InventorySearch,
  InventoryStatus,
  InventoryStatusPill,
  MetaDot,
} from "./Inventory";
import { Alert, Checkbox, Spinner, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse, Drawer } from "../../../ds/components/overlay";
import { CopyButton, TabPanel, Tabs, type TabItem } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import { setToolEnabled, setToolsEager } from "../../utils/mcpPolicy";
import type { McpServerStatus, PluginScope } from "../../types";
import { timeAgo } from "../../utils/format";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { TarnavMarkdown } from "../TarnavMarkdown";
import { CodeBlock } from "../CodeBlock";
import { PluginVariablesForm } from "./PluginVariablesForm";
import {
  findProjectForWorkspace,
  formatCompactError,
  isMcpExceptionStatus,
  mcpStatusMeta,
} from "./pluginHelpers";

type ServerTab = "tools" | "resources" | "diagnostics";

interface SchemaPropRow {
  name: string;
  type: string;
  required: boolean;
  description?: string;
}

function extractSchemaProps(schema?: Record<string, unknown>): SchemaPropRow[] {
  if (!schema || typeof schema !== "object") return [];
  const propsObj = schema.properties;
  if (!propsObj || typeof propsObj !== "object" || Array.isArray(propsObj)) return [];
  const reqSet = new Set(
    Array.isArray(schema.required)
      ? schema.required.filter((x): x is string => typeof x === "string")
      : [],
  );
  return Object.entries(propsObj as Record<string, unknown>).map(([name, val]) => {
    const rec = val && typeof val === "object" ? (val as Record<string, unknown>) : {};
    const type = Array.isArray(rec.type)
      ? rec.type.map(String).join(" | ")
      : typeof rec.type === "string"
        ? rec.type
        : Array.isArray(rec.enum)
          ? "enum"
          : "any";
    return {
      name,
      type,
      required: reqSet.has(name),
      description: typeof rec.description === "string" ? rec.description : undefined,
    };
  });
}

export function McpServerDetailDrawer(props: { hostOnline: () => boolean }) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [innerTab, setInnerTab] = createSignal<ServerTab>("tools");
  const [toolFilter, setToolFilter] = createSignal("");
  const [instructionsOpen, setInstructionsOpen] = createSignal(true);
  const [expandedTools, setExpandedTools] = createSignal<Record<string, boolean>>({});
  const [rawSchemaTools, setRawSchemaTools] = createSignal<Record<string, boolean>>({});
  const [policyBusy, setPolicyBusy] = createSignal(false);
  const [trustingWorkspace, setTrustingWorkspace] = createSignal(false);
  const [lastServerName, setLastServerName] = createSignal("");

  const route = () => ui.pluginsRoute();
  const serverId = () => route().mcpServerId || "";
  const open = createMemo(() => Boolean(serverId()));
  const backToPlugin = () => route().backToPlugin;

  const summary = createMemo(() => {
    const id = serverId();
    return id ? p.mcps().find((m) => m.id === id) ?? null : null;
  });

  const detail = () => (serverId() ? p.mcpDetails()[serverId()] ?? null : null);
  const loading = () => Boolean(serverId() && p.mcpDetailLoading()[serverId()]);
  const detailErr = () => (serverId() ? p.mcpDetailErrors()[serverId()] ?? "" : "");

  const parentPlugin = createMemo(() => {
    const dir = detail()?.pluginDir ?? summary()?.pluginDir;
    if (!dir) return null;
    const wp = detail()?.workspacePath ?? summary()?.workspacePath;
    if (wp) {
      return (
        p.plugins().find(
          (pl) => pl.dir === dir && pl.scope === "workspace" && pl.workspacePath === wp,
        ) ?? null
      );
    }
    const back = backToPlugin();
    if (back && back.dir === dir && back.scope !== "workspace") {
      const exact = p.plugins().find(
        (pl) => pl.dir === dir && pl.scope === back.scope && !pl.workspacePath,
      );
      if (exact) return exact;
    }
    return (
      p.plugins().find(
        (pl) => pl.dir === dir && pl.scope !== "workspace" && !pl.workspacePath,
      ) ??
      p.plugins().find((pl) => pl.dir === dir && !pl.workspacePath) ??
      null
    );
  });

  createEffect(() => {
    const id = serverId();
    if (!id) return;
    setInnerTab("tools");
    setToolFilter("");
    setExpandedTools({});
    setRawSchemaTools({});
  });

  createEffect(() => {
    const id = serverId();
    if (!id || !props.hostOnline()) return;
    void p.fetchMcpServerDetail(id, true);
  });

  const closeDrawer = () => {
    ui.setPluginsRoute((prev) => ({ tab: prev.tab }));
  };

  const goBackToPlugin = () => {
    const back = backToPlugin();
    if (!back) {
      closeDrawer();
      return;
    }
    ui.setPluginsRoute((prev) => ({
      tab: prev.tab,
      pluginDir: back.dir,
      pluginTab: "mcps",
      pluginScope: back.scope,
      pluginWorkspacePath: back.workspacePath,
    }));
  };

  const status = (): McpServerStatus =>
    summary()?.status ?? detail()?.status ?? "disabled";
  const badge = () => mcpStatusMeta(status());
  const name = () => summary()?.name ?? detail()?.name ?? serverId();
  createEffect(() => {
    if (open()) {
      const n = name();
      if (n) setLastServerName(n);
    }
  });
  const transport = () => summary()?.transport ?? detail()?.transport ?? "stdio";
  const scope = () => summary()?.scope ?? detail()?.scope ?? "global";
  const isStandalone = () => scope() !== "plugin";
  const effectiveWorkspacePath = () => summary()?.workspacePath ?? detail()?.workspacePath;
  const parentDisabled = () => Boolean(parentPlugin() && !parentPlugin()!.enabled);
  const lastError = () => summary()?.lastError || detail()?.lastError || "";
  const fullCommandText = createMemo(() => {
    const d = detail();
    if (d?.command) {
      return [d.command, ...(d.args ?? [])].join(" ");
    }
    return summary()?.commandSummary || "";
  });
  const toggleBlockedReason = () => {
    if (parentDisabled()) return "Enable parent plugin first";
    if (status() === "trust_required") return "Trust workspace first";
    if (status() === "reapproval_required") return "Re-approve workspace first";
    if (status() === "setup_needed") return "Configure required variables first";
    return "";
  };
  const enabled = () => {
    const sum = summary();
    return sum ? p.isMcpEnabled(sum) : Boolean(detail()?.enabled);
  };
  const matchedWorkspaceProject = createMemo(() =>
    findProjectForWorkspace(
      s.projects?.() ?? [],
      effectiveWorkspacePath(),
      summary()?.projectId,
    ),
  );
  const handleTrustWorkspace = async () => {
    const wp = effectiveWorkspacePath();
    const proj = matchedWorkspaceProject();
    if ((!wp && !proj?.id) || trustingWorkspace()) return;
    setTrustingWorkspace(true);
    try {
      const ok = await p.setWorkspaceTrust({
        ...(proj?.id ? { projectId: proj.id } : {}),
        ...(proj?.path || wp ? { path: proj?.path || wp } : {}),
        trusted: true,
      });
      if (ok && serverId()) {
        void p.fetchMcpServerDetail(serverId(), true);
      }
    } finally {
      setTrustingWorkspace(false);
    }
  };
  const refreshing = () => Boolean(serverId() && p.refreshingServers()[serverId()]);
  const oauthState = () => {
    const cur = p.oauthPending();
    return cur && cur.serverId === serverId() ? cur : null;
  };
  const authStatus = () => summary()?.authStatus ?? detail()?.authStatus ?? "none";

  const tools = () => detail()?.tools ?? [];
  const resources = () => detail()?.resources ?? [];
  const stderrTail = () => detail()?.stderrTail ?? [];
  const variables = () => detail()?.variables ?? [];

  const filteredTools = createMemo(() => {
    const q = toolFilter().trim().toLowerCase();
    const list = tools();
    if (!q) return list;
    return list.filter(
      (t) =>
        t.name.toLowerCase().includes(q) ||
        (t.description || "").toLowerCase().includes(q),
    );
  });

  const eagerCount = createMemo(() =>
    tools().filter((t) => t.enabled && !t.appOnly && t.eager).length,
  );
  const lazyCount = createMemo(() =>
    tools().filter((t) => t.enabled && !t.appOnly && !t.eager).length,
  );
  const hasDisabledTool = createMemo(() => tools().some((t) => !t.enabled));

  const commitToolPolicy = async (
    changes: Omit<Parameters<typeof p.updateMcpToolPolicy>[0], "serverId">,
  ) => {
    if (!serverId() || policyBusy()) return;
    setPolicyBusy(true);
    try {
      await p.updateMcpToolPolicy({ serverId: serverId(), ...changes });
    } finally {
      setPolicyBusy(false);
    }
  };

  const toggleToolEnabled = (toolName: string, isEnabled: boolean) => {
    const current = detail();
    if (current) void commitToolPolicy(setToolEnabled(current, toolName, isEnabled));
  };

  const toggleToolEager = (toolName: string) => {
    const current = detail();
    const tool = tools().find((t) => t.name === toolName);
    if (current && tool) void commitToolPolicy(setToolsEager(current, [toolName], !tool.eager));
  };

  const enableAllTools = () => {
    void commitToolPolicy({ enabledTools: [], clearEnabledTools: true, disabledTools: [] });
  };

  const setAllLazy = () => {
    const current = detail();
    const names = tools().filter((t) => !t.appOnly && t.eager).map((t) => t.name);
    if (current && names.length) void commitToolPolicy(setToolsEager(current, names, false));
  };

  const setAllEager = () => {
    const current = detail();
    const names = tools().filter((t) => !t.appOnly && !t.eager).map((t) => t.name);
    if (current && names.length) void commitToolPolicy(setToolsEager(current, names, true));
  };

  const serverTabs: Array<TabItem<ServerTab>> = [
    {
      value: "tools",
      get label() {
        return `Tools (${tools().length})`;
      },
    },
    {
      value: "resources",
      get label() {
        return `Resources (${resources().length})`;
      },
    },
    {
      value: "diagnostics",
      get label() {
        return (
          <span class="inline-flex items-center gap-1.5">
            <span>Diagnostics</span>
            <Show when={lastError()}>
              <span aria-hidden="true" class="size-1.5 rounded-full bg-danger" />
            </Show>
          </span>
        );
      },
    },
  ];

  return (
    <Drawer
      open={open()}
      onClose={() => (backToPlugin() ? goBackToPlugin() : closeDrawer())}
      side="right"
      label={`MCP server details: ${name() || lastServerName() || "MCP server"}`}
      class="rc-inspector !w-full sm:!w-[36rem] lg:!w-[42rem]"
    >
      {/* Clean 2-band header — no raw command paths dumped here */}
      <div class="rc-inspector-heading space-y-2.5">
        <Show when={backToPlugin()}>
          {(back) => (
            <button
              type="button"
              ref={press}
              onClick={goBackToPlugin}
              class="inline-flex items-center gap-1 text-2xs font-medium text-fg-muted hover:text-fg transition-colors cursor-pointer"
            >
              <Iconify icon="iconoven:arrow-left" size={12} />
              <span>Back to {back().displayName}</span>
            </button>
          )}
        </Show>

        <div class="flex items-start gap-3 min-w-0">
          <InventoryIconTile
            icon={transport() === "streamable-http" ? "iconoven:globe" : "iconoven:terminal"}
            tone={
              status() === "error"
                ? "danger"
                : !enabled() || parentDisabled()
                  ? "muted"
                  : transport() === "streamable-http"
                    ? "sky"
                    : "neutral"
            }
            class="mt-0.5"
          />

          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <span class="font-mono text-base font-medium text-fg [overflow-wrap:anywhere]">
                {name()}
              </span>
              <Show
                when={status() !== "initializing"}
                fallback={
                  <span class="inline-flex items-center text-2xs text-info">
                    <RadialSpokeSpinner size={10} class="text-info mr-1" />
                    <span>Connecting</span>
                  </span>
                }
              >
                <Show when={status() === "connected"}>
                  <ConnectedBeacon />
                </Show>
                <Show when={isMcpExceptionStatus(status())}>
                  <InventoryStatusPill tone={badge().tone} tip={badge().tip}>
                    {badge().label}
                  </InventoryStatusPill>
                </Show>
                <Show when={status() === "idle"}>
                  <span class="inline-flex" data-rc-tip={badge().tip}>
                    <InventoryStatus tone={badge().tone}>{badge().label}</InventoryStatus>
                  </span>
                </Show>
              </Show>
            </div>
            <div class="mt-0.5 flex items-center gap-x-1.5 gap-y-0.5 flex-wrap text-xs text-fg-muted">
              <span>{transport() === "streamable-http" ? "HTTP" : "stdio"}</span>
              <Show when={transport() === "streamable-http" && summary()?.urlHost}>
                <MetaDot />
                <span>{summary()!.urlHost}</span>
              </Show>
              <MetaDot />
              <span>
                {scope() === "plugin"
                  ? parentPlugin()?.displayName ||
                    summary()?.pluginName ||
                    detail()?.pluginName ||
                    detail()?.pluginDir ||
                    "Plugin"
                  : scope() === "workspace"
                    ? "Workspace"
                    : "Global"}
              </span>
            </div>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <span
              class="inline-flex items-center"
              data-rc-tip={toggleBlockedReason() || undefined}
            >
              <Switch
                checked={enabled() && !parentDisabled()}
                disabled={
                  !props.hostOnline() ||
                  p.isMcpToggling(serverId()) ||
                  Boolean(toggleBlockedReason())
                }
                class={parentDisabled() ? "rc-switch-paused" : undefined}
                ariaLabel={`Toggle MCP server ${name()}`}
                onChange={(next) => void p.setMcpEnabled(serverId(), next)}
              />
            </span>
            <button
              type="button"
              onClick={closeDrawer}
              class="ui-dialog-close"
              aria-label="Close MCP server details"
              data-rc-tip="Close"
            >
              <Iconify icon="iconoven:close" size={15} />
            </button>
          </div>
        </div>

        {/* Compact action strip */}
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-1.5 flex-wrap">
            <Button
              variant="secondary"
              size="xs"
              loading={refreshing()}
              disabled={!props.hostOnline() || !enabled() || Boolean(toggleBlockedReason())}
              onClick={() => void p.refreshMcpServer(serverId())}
            >
              <Iconify icon="iconoven:refresh" size={12} />
              <span>Restart</span>
            </Button>
            <Show when={isStandalone() && summary()}>
              <Button
                variant="secondary"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() => p.openEditMcpModal(summary()!)}
              >
                <Iconify icon="iconoven:pencil" size={12} />
                <span>Edit</span>
              </Button>
            </Show>
            <Show
              when={
                transport() === "streamable-http" &&
                (status() === "auth_needed" || authStatus() === "auth_needed")
              }
            >
              <Button
                variant="primary"
                size="xs"
                loading={Boolean(oauthState())}
                disabled={!props.hostOnline()}
                onClick={() => void p.startMcpOAuth(serverId())}
              >
                <Iconify icon="iconoven:log-in" size={12} />
                <span>Authenticate</span>
              </Button>
            </Show>
            <Show when={authStatus() === "authed"}>
              <Button
                variant="ghost"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() => void p.signOutMcpOAuth(serverId())}
              >
                <Iconify icon="iconoven:log-out" size={12} />
                <span>Sign out</span>
              </Button>
            </Show>
          </div>
          <Show when={isStandalone()}>
            <InventoryConfirmButton
              icon="iconoven:trash"
              label="Remove"
              question={`Remove ${name()}?`}
              confirmLabel="Remove"
              size="xs"
              class="ml-auto"
              disabled={!props.hostOnline()}
              onConfirm={async () => {
                const ok = await p.removeMcpServer({
                  scope: scope() === "workspace" ? "workspace" : "global",
                  workspacePath: summary()?.workspacePath ?? detail()?.workspacePath,
                  serverName: name(),
                  serverId: serverId(),
                });
                if (ok) closeDrawer();
              }}
            />
          </Show>
        </div>
      </div>

      {/* Tabs pinned directly under header */}
      <div class="rc-inspector-tabs shrink-0" data-no-drag>
        <Tabs
          id="rc-mcp-detail-tabs"
          variant="line"
          label="MCP server sections"
          value={innerTab()}
          onChange={setInnerTab}
          items={serverTabs}
        />
      </div>

      {/* Scrollable body */}
      <div class="rc-inspector-body space-y-4">
        {/* Active OAuth flow banner */}
        <Show when={oauthState()}>
          {(oa) => (
            <Alert
              tone="info"
              title={
                oa().phase === "starting"
                  ? "Preparing sign-in…"
                  : oa().phase === "completing"
                    ? "Completing OAuth sign-in…"
                    : "Waiting for sign-in…"
              }
              action={
                <Button variant="ghost" size="xs" onClick={p.cancelMcpOAuth}>
                  Cancel
                </Button>
              }
            >
              <div class="mt-1 space-y-2 text-xs">
                <p>
                  {oa().popupBlocked
                    ? "Your browser blocked the sign-in popup. Open the sign-in page below to continue."
                    : "Finish signing in inside the opened browser window. This page will update automatically."}
                </p>
                <Show when={oa().authorizeUrl}>
                  <div class="flex items-center gap-2 flex-wrap">
                    <a
                      href={oa().authorizeUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="inline-flex items-center gap-1 rounded-control border border-border bg-surface px-2.5 py-1 text-xs font-medium text-accent hover:bg-surface-muted"
                    >
                      <span>Open sign-in page</span>
                      <Iconify icon="iconoven:external-link" size={12} />
                    </a>
                    <CopyButton value={oa().authorizeUrl} size="xs" showText label="Copy sign-in URL" />
                  </div>
                </Show>
              </div>
            </Alert>
          )}
        </Show>

        <Show when={detailErr()}>
          <Alert tone="danger">{detailErr()}</Alert>
        </Show>

        <Show when={loading() && !detail()}>
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading server tools and diagnostics…</span>
          </div>
        </Show>

        <TabPanel id="rc-mcp-detail-tabs" value="tools" active={innerTab()}>
          <div class="space-y-3.5">
            {/* Compact error pointer on Tools tab (full error lives in Diagnostics) */}
            <Show when={lastError()}>
              {(errText) => (
                <div class="flex items-center justify-between gap-3 rounded-xl border border-danger/30 bg-surface-subtle/50 px-3.5 py-2.5">
                  <div class="flex items-center gap-2 min-w-0">
                    <Iconify icon="iconoven:alert-circle" size={14} class="shrink-0 text-danger" />
                    <span class="truncate text-xs text-fg" data-rc-tip={errText()}>
                      {formatCompactError(errText())}
                    </span>
                  </div>
                  <Button
                    variant="ghost"
                    size="xs"
                    onClick={() => setInnerTab("diagnostics")}
                    class="shrink-0"
                  >
                    Diagnostics
                  </Button>
                </div>
              )}
            </Show>

            {/* Warm amber-rimmed workspace trust callout */}
            <Show when={status() === "trust_required" || status() === "reapproval_required"}>
              <div class="rc-trust-callout flex items-center justify-between gap-3 rounded-xl px-3.5 py-2.5">
                <div class="flex items-center gap-2.5 min-w-0">
                  <Iconify icon="iconoven:shield-alert" size={15} class="shrink-0 text-warning" />
                  <span class="text-xs text-fg-secondary">
                    {status() === "reapproval_required"
                      ? "Workspace files changed since last approval."
                      : "Trust this folder to enable workspace MCP servers."}
                  </span>
                </div>
                <Show
                  when={
                    !matchedWorkspaceProject()?.protected &&
                    (effectiveWorkspacePath() || matchedWorkspaceProject()?.id)
                  }
                >
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={trustingWorkspace()}
                    disabled={!props.hostOnline()}
                    onClick={() => void handleTrustWorkspace()}
                    class="shrink-0"
                  >
                    {status() === "reapproval_required" ? "Re-approve" : "Trust folder"}
                  </Button>
                </Show>
              </div>
            </Show>

            {/* Variables setup when declared */}
            <Show when={variables().length > 0}>
              <PluginVariablesForm
                identity={serverId()}
                variables={variables()}
                hostOnline={props.hostOnline}
                autoDisabledForSetup={status() === "setup_needed"}
                submitEnableLabel={
                  detail()?.pluginDir || summary()?.pluginDir
                    ? "Save & enable plugin"
                    : "Save & connect"
                }
                highlight={status() === "setup_needed" || variables().some((v) => !v.configured)}
                onSave={(updates, enableAfter) => {
                  const dir = detail()?.pluginDir ?? summary()?.pluginDir;
                  if (dir) {
                    const wp = detail()?.workspacePath ?? summary()?.workspacePath;
                    const parent = parentPlugin();
                    const targetScope: PluginScope =
                      parent?.scope ?? (wp ? "workspace" : "global");
                    const targetWorkspacePath =
                      targetScope === "workspace" ? parent?.workspacePath ?? wp : undefined;
                    return p.savePluginVariables({
                      dir,
                      scope: targetScope,
                      ...(targetWorkspacePath ? { workspacePath: targetWorkspacePath } : {}),
                      serverName: name(),
                      mcpServerId: serverId(),
                      variables: updates,
                      enableAfter,
                    });
                  }
                  return p.saveMcpVariables({
                    serverId: serverId(),
                    variables: updates,
                  });
                }}
              />
            </Show>

            {/* Collapsible Server instructions at the top of Tools */}
            <Show when={detail()?.instructions}>
              {(instr) => (
                <div class="rounded-xl border border-border bg-surface overflow-hidden">
                  <button
                    type="button"
                    onClick={() => setInstructionsOpen((v) => !v)}
                    aria-expanded={instructionsOpen()}
                    class="flex w-full items-center justify-between gap-2 px-3.5 py-2 text-left text-xs font-medium text-fg hover:bg-surface-subtle transition-colors cursor-pointer"
                  >
                    <span class="inline-flex items-center gap-1.5">
                      <Iconify icon="iconoven:book-open" size={13} class="text-fg-muted" />
                      <span>Server instructions</span>
                    </span>
                    <Iconify
                      icon="iconoven:chevron-right"
                      size={13}
                      class={`text-fg-muted transition-transform ${
                        instructionsOpen() ? "rotate-90" : ""
                      }`}
                    />
                  </button>
                  <Collapse open={instructionsOpen()}>
                    <div class="border-t border-border-subtle px-3.5 py-2.5">
                      <TarnavMarkdown embedded mode="compact" class="rc-inspector-prose">
                        {instr()}
                      </TarnavMarkdown>
                    </div>
                  </Collapse>
                </div>
              )}
            </Show>

            <Show when={tools().length > 0}>
              <InventorySearch
                label="Filter discovered tools"
                placeholder="Filter tools…"
                clearLabel="Clear tool search"
                value={toolFilter()}
                onChange={setToolFilter}
              >
                <span class="inline-flex items-center gap-1.5 text-2xs text-fg-muted tabular-nums">
                  <span>{eagerCount()} preloaded</span>
                  <MetaDot />
                  <span>{lazyCount()} on demand</span>
                </span>
                <Show when={hasDisabledTool()}>
                  <Button
                    variant="secondary"
                    size="xs"
                    disabled={!props.hostOnline() || policyBusy()}
                    onClick={enableAllTools}
                  >
                    Enable all
                  </Button>
                </Show>
                <Show when={eagerCount() > 0}>
                  <Button
                    variant="secondary"
                    size="xs"
                    disabled={!props.hostOnline() || policyBusy()}
                    onClick={setAllLazy}
                  >
                    All on demand
                  </Button>
                </Show>
                <Show when={eagerCount() === 0 && lazyCount() > 0}>
                  <Button
                    variant="secondary"
                    size="xs"
                    disabled={!props.hostOnline() || policyBusy()}
                    onClick={setAllEager}
                  >
                    Preload all
                  </Button>
                </Show>
              </InventorySearch>
            </Show>

            <Show
              when={filteredTools().length > 0}
              fallback={
                <p class="py-8 text-center text-xs text-fg-muted">
                  {tools().length === 0
                    ? "No tools discovered yet."
                    : `No tools match '${toolFilter().trim()}'.`}
                </p>
              }
            >
              <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={filteredTools()}>
                  {(tool) => {
                    const isExpanded = () => Boolean(expandedTools()[tool.name]);
                    const showRaw = () => Boolean(rawSchemaTools()[tool.name]);
                    const propRows = () => extractSchemaProps(tool.inputSchema);
                    return (
                      <div>
                        <div class="flex items-start gap-2.5 px-3.5 py-2.5">
                          <div class="pt-0.5 shrink-0">
                            <Checkbox
                              checked={tool.enabled}
                              disabled={!props.hostOnline() || policyBusy()}
                              ariaLabel={`Enable tool ${tool.name}`}
                              onChange={(checked) => toggleToolEnabled(tool.name, checked)}
                            />
                          </div>
                          <button
                            type="button"
                            onClick={() =>
                              setExpandedTools((prev) => ({
                                ...prev,
                                [tool.name]: !prev[tool.name],
                              }))
                            }
                            aria-expanded={isExpanded()}
                            class="min-w-0 flex-1 text-left cursor-pointer group"
                          >
                            <div class="flex items-center gap-1.5 flex-wrap">
                              <span
                                class={`font-mono text-xs font-medium ${
                                  tool.enabled ? "text-fg" : "text-fg-muted line-through"
                                }`}
                              >
                                {tool.name}
                              </span>
                              <Show when={tool.background === "always"}>
                                <span class="font-mono text-2xs text-fg-muted">bg</span>
                              </Show>
                              <Show when={tool.hasUI}>
                                <span class="text-2xs text-accent">UI</span>
                              </Show>
                            </div>
                            <Show when={tool.description}>
                              <p
                                class={`mt-0.5 text-2xs text-fg-secondary leading-snug ${
                                  isExpanded() ? "" : "line-clamp-2"
                                }`}
                              >
                                {tool.description}
                              </p>
                            </Show>
                          </button>
                          <div class="flex items-center gap-1.5 shrink-0">
                            <button
                              type="button"
                              ref={press}
                              disabled={
                                !props.hostOnline() ||
                                policyBusy() ||
                                !tool.enabled ||
                                Boolean(tool.appOnly)
                              }
                              onClick={() => toggleToolEager(tool.name)}
                              data-rc-tip={
                                tool.appOnly
                                  ? "App-only tools are not exposed to the model"
                                  : tool.eager
                                    ? "Preloaded: full schema included in every turn. Click to load on demand."
                                    : "On demand: schema loaded only when needed to save context. Click to preload."
                              }
                              aria-description={
                                tool.appOnly
                                  ? `${tool.name} is app only`
                                  : `Preload schema for ${tool.name}`
                              }
                              aria-pressed={tool.eager && !tool.appOnly}
                              class={`rounded-md px-2 py-1 text-2xs font-medium whitespace-nowrap transition-colors cursor-pointer disabled:opacity-45 ${
                                tool.eager && !tool.appOnly
                                  ? "bg-accent-subtle text-accent"
                                  : "bg-surface-subtle text-fg-muted hover:text-fg"
                              }`}
                            >
                              {tool.appOnly ? "App only" : tool.eager ? "Preloaded" : "On demand"}
                            </button>
                            <button
                              type="button"
                              onClick={() =>
                                setExpandedTools((prev) => ({
                                  ...prev,
                                  [tool.name]: !prev[tool.name],
                                }))
                              }
                              class="inline-flex size-6 shrink-0 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                              aria-label={`Inspect schema for ${tool.name}`}
                              aria-expanded={isExpanded()}
                            >
                              <Iconify
                                icon="iconoven:chevron-right"
                                size={12}
                                class={`transition-transform ${isExpanded() ? "rotate-90" : ""}`}
                              />
                            </button>
                          </div>
                        </div>

                        {/* Expanded parameters only — never repeats tool.description */}
                        <Collapse open={isExpanded()}>
                          <div class="border-t border-border-subtle bg-surface-subtle/60 px-3.5 py-2.5 space-y-2">
                            <div class="flex items-center justify-between gap-2">
                              <span class="text-2xs font-medium text-fg-muted">
                                Parameters ({propRows().length})
                              </span>
                              <Show when={tool.inputSchema}>
                                <button
                                  type="button"
                                  onClick={() =>
                                    setRawSchemaTools((prev) => ({
                                      ...prev,
                                      [tool.name]: !prev[tool.name],
                                    }))
                                  }
                                  class="text-2xs font-medium text-accent hover:underline cursor-pointer"
                                >
                                  {showRaw() ? "Show table" : "JSON schema"}
                                </button>
                              </Show>
                            </div>
                            <Show
                              when={!showRaw() && propRows().length > 0}
                              fallback={
                                <Show
                                  when={tool.inputSchema}
                                  fallback={
                                    <p class="text-2xs text-fg-muted">No input parameters.</p>
                                  }
                                >
                                  <div class="rounded-lg border border-border bg-surface overflow-hidden [&>div>pre]:px-3 [&>div>pre]:py-2">
                                    <CodeBlock
                                      text={JSON.stringify(tool.inputSchema, null, 2)}
                                      language="json"
                                      maxH="max-h-56"
                                    />
                                  </div>
                                </Show>
                              }
                            >
                              <div class="divide-y divide-border-subtle">
                                <For each={propRows()}>
                                  {(pr) => (
                                    <div class="py-1.5 text-2xs space-y-0.5">
                                      <div class="flex items-center gap-1.5 flex-wrap">
                                        <code class="font-mono font-medium text-fg">{pr.name}</code>
                                        <span class="font-mono text-fg-muted">{pr.type}</span>
                                        <Show when={pr.required}>
                                          <span class="rounded-inner bg-warning-subtle px-1 py-px text-warning font-medium">
                                            required
                                          </span>
                                        </Show>
                                      </div>
                                      <Show when={pr.description}>
                                        <p class="text-fg-muted leading-snug">{pr.description}</p>
                                      </Show>
                                    </div>
                                  )}
                                </For>
                              </div>
                            </Show>
                          </div>
                        </Collapse>
                      </div>
                    );
                  }}
                </For>
              </div>
            </Show>
          </div>
        </TabPanel>

        <TabPanel id="rc-mcp-detail-tabs" value="resources" active={innerTab()}>
          <Show
            when={resources().length > 0}
            fallback={
              <p class="py-8 text-center text-xs text-fg-muted">
                This server does not expose any MCP resources.
              </p>
            }
          >
            <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
              <For each={resources()}>
                {(res) => (
                  <div class="px-3.5 py-2.5 space-y-0.5 text-xs">
                    <div class="flex items-center justify-between gap-2">
                      <span class="font-mono text-fg truncate" data-rc-tip={res.uri}>
                        {res.uri}
                      </span>
                      <Show when={res.mimeType}>
                        <span class="shrink-0 font-mono text-2xs text-fg-muted">
                          {res.mimeType}
                        </span>
                      </Show>
                    </div>
                    <Show when={res.name && res.name !== res.uri}>
                      <p class="text-2xs font-medium text-fg-secondary">{res.name}</p>
                    </Show>
                    <Show when={res.description}>
                      <p class="text-2xs text-fg-muted">{res.description}</p>
                    </Show>
                  </div>
                )}
              </For>
            </div>
          </Show>
        </TabPanel>

        <TabPanel id="rc-mcp-detail-tabs" value="diagnostics" active={innerTab()}>
          <div class="space-y-4">
            {/* Full raw error inside Diagnostics */}
            <Show when={lastError()}>
              {(errText) => (
                <div class="rounded-xl border border-danger/30 bg-surface overflow-hidden">
                  <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle/60 px-3.5 py-2">
                    <span class="inline-flex items-center gap-1.5 text-xs font-medium text-danger">
                      <Iconify icon="iconoven:alert-circle" size={13} />
                      <span>Last connection error</span>
                    </span>
                    <CopyButton value={errText()} size="xs" label="Copy error" />
                  </div>
                  <p class="px-3.5 py-2.5 font-mono text-2xs text-fg-secondary [overflow-wrap:anywhere]">
                    {errText()}
                  </p>
                </div>
              )}
            </Show>

            <div class="rc-inspector-facts rounded-xl border border-border bg-surface px-3.5 py-0.5 divide-y divide-border-subtle">
              <div class="flex items-center justify-between gap-3">
                <span>Status</span>
                <span class="font-mono">{status()}</span>
              </div>
              <div class="flex items-center justify-between gap-3">
                <span>Transport</span>
                <span>
                  {transport() === "streamable-http" ? "Streamable HTTP" : "stdio"}
                </span>
              </div>
              <Show when={transport() === "streamable-http" && (detail()?.url || summary()?.urlHost)}>
                {(endpoint) => (
                  <div class="flex items-center justify-between gap-3 min-w-0">
                    <span>Endpoint</span>
                    <div class="flex min-w-0 flex-1 items-center justify-end gap-1.5">
                      <span
                        class="min-w-0 truncate font-mono"
                        data-rc-tip={endpoint()}
                      >
                        {endpoint()}
                      </span>
                      <CopyButton value={endpoint()} size="xs" label="Copy endpoint URL" />
                    </div>
                  </div>
                )}
              </Show>
              <Show when={transport() === "stdio" && fullCommandText()}>
                {(cmd) => (
                  <div class="flex items-center justify-between gap-3 min-w-0">
                    <span>Command</span>
                    <div class="flex min-w-0 flex-1 items-center justify-end gap-1.5">
                      <span
                        class="min-w-0 truncate font-mono"
                        data-rc-tip={cmd()}
                      >
                        {cmd()}
                      </span>
                      <CopyButton value={cmd()} size="xs" label="Copy command" />
                    </div>
                  </div>
                )}
              </Show>
              <Show when={detail()?.cwd}>
                {(cwdPath) => (
                  <div class="flex items-center justify-between gap-3 min-w-0">
                    <span>Working directory</span>
                    <div class="flex min-w-0 flex-1 items-center justify-end gap-1.5">
                      <span
                        class="min-w-0 truncate font-mono"
                        data-rc-tip={cwdPath()}
                      >
                        {cwdPath()}
                      </span>
                      <CopyButton value={cwdPath()} size="xs" label="Copy working directory" />
                    </div>
                  </div>
                )}
              </Show>
              <Show when={detail()?.lastConnectedAt || summary()?.lastConnectedAt}>
                {(ts) => (
                  <div class="flex items-center justify-between gap-3">
                    <span>Last connected</span>
                    <span class="tabular-nums">{timeAgo(ts())}</span>
                  </div>
                )}
              </Show>
              <Show when={typeof detail()?.connectLatencyMs === "number"}>
                <div class="flex items-center justify-between gap-3">
                  <span>Handshake latency</span>
                  <span class="font-mono tabular-nums">
                    {detail()!.connectLatencyMs}ms
                  </span>
                </div>
              </Show>
              <Show when={detail()?.timeoutSeconds}>
                <div class="flex items-center justify-between gap-3">
                  <span>Timeout override</span>
                  <span class="font-mono tabular-nums">
                    {detail()!.timeoutSeconds! < 0 ? "Disabled" : `${detail()!.timeoutSeconds}s`}
                  </span>
                </div>
              </Show>
            </div>

            <div class="space-y-1.5">
              <div class="flex items-center justify-between gap-2">
                <span class="text-xs font-medium text-fg-secondary">
                  Recent stderr / diagnostics log
                </span>
                <Show when={stderrTail().length > 0}>
                  <CopyButton
                    value={() => stderrTail().join("\n")}
                    size="xs"
                    showText
                    label="Copy diagnostics log"
                  />
                </Show>
              </div>
              <Show
                when={stderrTail().length > 0}
                fallback={
                  <div class="rounded-xl border border-border-subtle bg-surface-subtle/50 px-3.5 py-4 text-center text-2xs text-fg-muted">
                    No recent stderr output captured for this server.
                  </div>
                }
              >
                <CodeBlock
                  text={stderrTail().join("\n")}
                  plain
                  wrap={false}
                  maxH="max-h-64"
                />
              </Show>
            </div>
          </div>
        </TabPanel>
      </div>
    </Drawer>
  );
}
