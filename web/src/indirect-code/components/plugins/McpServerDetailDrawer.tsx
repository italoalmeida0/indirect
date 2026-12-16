import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge, Checkbox, Spinner, Switch, type BadgeTone } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse, ConfirmButton, Drawer } from "../../../ds/components/overlay";
import { CopyButton, TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useUI } from "../../ctx";
import type { McpServerStatus, McpToolSpec, PluginScope } from "../../types";
import { timeAgo } from "../../utils/format";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { TarnavMarkdown } from "../TarnavMarkdown";
import { CodeBlock } from "../CodeBlock";
import { PluginVariablesForm } from "./PluginVariablesForm";

type ServerTab = "tools" | "resources" | "diagnostics";

function mcpStatusMeta(status: McpServerStatus): { tone: BadgeTone; label: string } {
  switch (status) {
    case "connected":
      return { tone: "success", label: "Connected" };
    case "initializing":
      return { tone: "info", label: "Connecting" };
    case "auth_needed":
      return { tone: "warning", label: "Auth needed" };
    case "setup_needed":
      return { tone: "warning", label: "Setup needed" };
    case "trust_required":
      return { tone: "warning", label: "Restricted" };
    case "reapproval_required":
      return { tone: "warning", label: "Re-approval needed" };
    case "error":
      return { tone: "danger", label: "Error" };
    default:
      return { tone: "neutral", label: "Disabled" };
  }
}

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
  const ui = useUI();

  const [innerTab, setInnerTab] = createSignal<ServerTab>("tools");
  const [toolFilter, setToolFilter] = createSignal("");
  const [instructionsOpen, setInstructionsOpen] = createSignal(true);
  const [expandedTools, setExpandedTools] = createSignal<Record<string, boolean>>({});
  const [rawSchemaTools, setRawSchemaTools] = createSignal<Record<string, boolean>>({});
  const [policyBusy, setPolicyBusy] = createSignal(false);

  const route = () => ui.pluginsRoute();
  const serverId = () => route().mcpServerId || "";
  const open = () => Boolean(serverId());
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
    void p.fetchMcpServerDetail(id, true);
  });

  const closeDrawer = () => {
    ui.setPluginsRoute((prev) => ({
      tab: prev.tab,
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
    }));
  };

  const goBackToPlugin = () => {
    const back = backToPlugin();
    if (!back) {
      closeDrawer();
      return;
    }
    ui.setPluginsRoute((prev) => ({
      ...prev,
      pluginDir: back.dir,
      pluginScope: back.scope,
      pluginWorkspacePath: back.workspacePath,
      mcpServerId: undefined,
      backToPlugin: undefined,
    }));
  };

  const status = (): McpServerStatus =>
    summary()?.status ?? detail()?.status ?? "disabled";
  const badge = () => mcpStatusMeta(status());
  const name = () => summary()?.name ?? detail()?.name ?? serverId();
  const transport = () => summary()?.transport ?? detail()?.transport ?? "stdio";
  const scope = () => summary()?.scope ?? detail()?.scope ?? "global";
  const isStandalone = () => scope() !== "plugin";
  const enabled = () => {
    const sum = summary();
    return sum ? p.isMcpEnabled(sum) : Boolean(detail()?.enabled);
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

  const eagerCount = createMemo(() => tools().filter((t) => t.enabled && t.eager).length);
  const lazyCount = createMemo(() => tools().filter((t) => t.enabled && !t.eager).length);

  const commitToolPolicy = async (nextTools: McpToolSpec[]) => {
    if (!serverId() || policyBusy()) return;
    setPolicyBusy(true);
    try {
      const disabledTools = nextTools.filter((t) => !t.enabled).map((t) => t.name);
      const toolsMap: Record<string, { eager?: boolean; background?: "off" | "always" }> = {};
      for (const t of nextTools) {
        if (t.eager || t.background === "always") {
          toolsMap[t.name] = {
            eager: t.eager,
            ...(t.background === "always" ? { background: "always" } : {}),
          };
        }
      }
      await p.updateMcpToolPolicy({
        serverId: serverId(),
        disabledTools,
        tools: toolsMap,
      });
    } finally {
      setPolicyBusy(false);
    }
  };

  const toggleToolEnabled = (toolName: string, nextEnabled: boolean) => {
    const next = tools().map((t) =>
      t.name === toolName ? { ...t, enabled: nextEnabled } : t,
    );
    void commitToolPolicy(next);
  };

  const toggleToolEager = (toolName: string) => {
    const next = tools().map((t) =>
      t.name === toolName ? { ...t, eager: !t.eager } : t,
    );
    void commitToolPolicy(next);
  };

  const enableAllTools = () => {
    const next = tools().map((t) => ({ ...t, enabled: true }));
    void commitToolPolicy(next);
  };

  const setAllLazy = () => {
    const next = tools().map((t) => ({ ...t, eager: false }));
    void commitToolPolicy(next);
  };

  return (
    <Drawer
      open={open()}
      onClose={closeDrawer}
      side="right"
      label={`MCP server details: ${name()}`}
      class="!w-full sm:!w-[36rem] lg:!w-[42rem]"
    >
      {/* Sticky header */}
      <div class="shrink-0 border-b border-border bg-surface-raised px-4 py-3.5 space-y-2.5">
        <Show when={backToPlugin()}>
          {(back) => (
            <button
              type="button"
              ref={press}
              onClick={goBackToPlugin}
              class="inline-flex items-center gap-1 text-2xs font-medium text-fg-muted hover:text-fg transition-colors cursor-pointer"
            >
              <Iconify icon="lucide:arrow-left" size={12} />
              <span>Back to {back().displayName}</span>
            </button>
          )}
        </Show>

        <div class="flex items-start justify-between gap-3 min-w-0">
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <span class="font-mono text-sm font-medium text-fg truncate">{name()}</span>
              <Show
                when={status() !== "initializing"}
                fallback={
                  <Badge size="sm" tone="info">
                    <RadialSpokeSpinner size={10} class="text-info mr-1" />
                    <span>Connecting</span>
                  </Badge>
                }
              >
                <Badge dot size="sm" tone={badge().tone}>
                  {badge().label}
                </Badge>
              </Show>
            </div>
            <div class="mt-1 flex items-center gap-2 flex-wrap text-2xs text-fg-muted">
              <span class="inline-flex items-center gap-1">
                <Iconify
                  icon={transport() === "streamable-http" ? "lucide:globe" : "lucide:terminal"}
                  size={11}
                />
                <span>{transport() === "streamable-http" ? "Streamable HTTP" : "stdio"}</span>
              </span>
              <span>·</span>
              <span>
                {scope() === "plugin"
                  ? `Plugin: ${summary()?.pluginName || detail()?.pluginName || detail()?.pluginDir || ""}`
                  : scope() === "workspace"
                    ? "Workspace server"
                    : "Global server"}
              </span>
              <Show when={detail()?.url || summary()?.urlHost || summary()?.commandSummary}>
                <span class="font-mono truncate max-w-64">
                  · {detail()?.url || summary()?.urlHost || summary()?.commandSummary}
                </span>
              </Show>
            </div>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <Switch
              checked={enabled()}
              disabled={!props.hostOnline() || p.isMcpToggling(serverId())}
              ariaLabel={`Toggle MCP server ${name()}`}
              onChange={(next) => void p.setMcpEnabled(serverId(), next)}
            />
            <button
              type="button"
              onClick={closeDrawer}
              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
              aria-label="Close MCP server details"
            >
              <Iconify icon="lucide:x" size={15} />
            </button>
          </div>
        </div>

        {/* Action strip */}
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-1.5 flex-wrap">
            <Button
              variant="secondary"
              size="xs"
              loading={refreshing()}
              disabled={!props.hostOnline() || !enabled()}
              onClick={() => void p.refreshMcpServer(serverId())}
            >
              <Iconify icon="lucide:refresh-cw" size={13} />
              <span>Restart</span>
            </Button>
            <Show when={isStandalone() && summary()}>
              <Button
                variant="secondary"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() => p.openEditMcpModal(summary()!)}
              >
                <Iconify icon="lucide:pencil" size={13} />
                <span>Edit config</span>
              </Button>
            </Show>
            <Show when={transport() === "streamable-http" && (status() === "auth_needed" || authStatus() === "auth_needed")}>
              <Button
                variant="primary"
                size="xs"
                loading={Boolean(oauthState())}
                disabled={!props.hostOnline()}
                onClick={() => void p.startMcpOAuth(serverId())}
              >
                <Iconify icon="lucide:log-in" size={13} />
                <span>Authenticate</span>
              </Button>
            </Show>
            <Show when={authStatus() === "authed"}>
              <Button
                variant="danger"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() => void p.signOutMcpOAuth(serverId())}
              >
                <Iconify icon="lucide:log-out" size={13} />
                <span>Sign out</span>
              </Button>
            </Show>
          </div>
          <Show when={isStandalone()}>
            <ConfirmButton
              label="Remove"
              question={`Remove ${name()}?`}
              confirmLabel="Remove"
              size="xs"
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

      {/* Scrollable body */}
      <div class="flex-1 min-h-0 overflow-y-auto px-4 py-4 space-y-4">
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
                      <Iconify icon="lucide:external-link" size={12} />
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

        <Show when={summary()?.lastError || detail()?.lastError}>
          {(errText) => (
            <Alert tone="danger" title="Connection error">
              <p class="font-mono text-2xs break-words">{errText()}</p>
            </Alert>
          )}
        </Show>

        <Show when={loading() && !detail()}>
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading server tools and diagnostics…</span>
          </div>
        </Show>

        {/* Variables setup if plugin-backed server needs variables */}
        <Show when={variables().length > 0 && (detail()?.pluginDir || summary()?.pluginDir)}>
          <PluginVariablesForm
            variables={variables()}
            hostOnline={props.hostOnline}
            autoDisabledForSetup={status() === "setup_needed"}
            highlight={status() === "setup_needed"}
            onSave={(updates, enableAfter) => {
              const dir = detail()?.pluginDir ?? summary()?.pluginDir;
              if (!dir) return Promise.resolve(false);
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
                variables: updates,
                enableAfter,
              });
            }}
          />
        </Show>

        {/* Server instructions */}
        <Show when={detail()?.instructions}>
          {(instr) => (
            <div class="rounded-panel border border-border bg-surface overflow-hidden">
              <button
                type="button"
                onClick={() => setInstructionsOpen((v) => !v)}
                aria-expanded={instructionsOpen()}
                class="flex w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left text-xs font-medium text-fg hover:bg-surface-subtle transition-colors cursor-pointer"
              >
                <span class="inline-flex items-center gap-1.5">
                  <Iconify icon="lucide:book-open" size={13} class="text-fg-muted" />
                  <span>Server instructions</span>
                </span>
                <Iconify
                  icon="lucide:chevron-right"
                  size={13}
                  class={`text-fg-muted transition-transform ${instructionsOpen() ? "rotate-90" : ""}`}
                />
              </button>
              <Collapse open={instructionsOpen()}>
                <div class="border-t border-border-subtle px-3.5 py-3 text-xs">
                  <TarnavMarkdown embedded mode="basic" class="text-xs leading-relaxed">
                    {instr()}
                  </TarnavMarkdown>
                </div>
              </Collapse>
            </div>
          )}
        </Show>

        {/* Inspector tabs */}
        <div class="space-y-3">
          <div class="border-b border-border">
            <Tabs
              id="rc-mcp-detail-tabs"
              variant="line"
              label="MCP server sections"
              value={innerTab()}
              onChange={setInnerTab}
              items={[
                { value: "tools" as const, label: `Tools (${tools().length})` },
                { value: "resources" as const, label: `Resources (${resources().length})` },
                { value: "diagnostics" as const, label: "Diagnostics" },
              ]}
            />
          </div>

          <TabPanel id="rc-mcp-detail-tabs" value="tools" active={innerTab()}>
            <div class="space-y-2.5">
              <div class="flex items-center justify-between gap-2 flex-wrap">
                <div class="flex items-center gap-2 rounded-control border border-border-strong bg-surface px-2.5 py-1 flex-1 min-w-44 focus-within:border-accent">
                  <Iconify icon="lucide:search" size={13} class="text-fg-muted shrink-0" />
                  <input
                    type="text"
                    aria-label="Filter discovered tools"
                    value={toolFilter()}
                    onInput={(e) => setToolFilter(e.currentTarget.value)}
                    placeholder="Filter tools…"
                    class="min-w-0 flex-1 bg-transparent text-xs text-fg placeholder:text-fg-muted focus:outline-none"
                  />
                </div>
                <div class="flex items-center gap-1.5 shrink-0">
                  <span class="text-2xs text-fg-muted tabular-nums">
                    {eagerCount()} eager · {lazyCount()} lazy
                  </span>
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={!props.hostOnline() || policyBusy() || tools().length === 0}
                    onClick={enableAllTools}
                  >
                    Enable all
                  </Button>
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={!props.hostOnline() || policyBusy() || eagerCount() === 0}
                    onClick={setAllLazy}
                  >
                    All lazy
                  </Button>
                </div>
              </div>

              <Show
                when={filteredTools().length > 0}
                fallback={
                  <p class="py-6 text-center text-xs text-fg-muted">
                    {tools().length === 0
                      ? "No tools discovered yet."
                      : `No tools match '${toolFilter().trim()}'.`}
                  </p>
                }
              >
                <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                  <For each={filteredTools()}>
                    {(tool) => {
                      const isExpanded = () => Boolean(expandedTools()[tool.name]);
                      const showRaw = () => Boolean(rawSchemaTools()[tool.name]);
                      const propRows = () => extractSchemaProps(tool.inputSchema);
                      return (
                        <div>
                          <div class="flex items-start gap-2.5 px-3 py-2.5">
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
                                  <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
                                    bg
                                  </span>
                                </Show>
                                <Show when={tool.hasUI}>
                                  <span class="rounded-inner border border-accent/30 bg-accent-subtle px-1.5 py-px text-2xs text-accent">
                                    UI
                                  </span>
                                </Show>
                              </div>
                              <Show when={tool.description}>
                                <p class="mt-0.5 text-2xs text-fg-muted line-clamp-2 leading-snug">
                                  {tool.description}
                                </p>
                              </Show>
                            </button>
                            <div class="flex items-center gap-1 shrink-0">
                              <button
                                type="button"
                                ref={press}
                                disabled={!props.hostOnline() || policyBusy() || !tool.enabled}
                                onClick={() => toggleToolEager(tool.name)}
                                data-rc-tip={
                                  tool.eager
                                    ? "Eager: full schema sent in every turn prompt. Click for Lazy."
                                    : "Lazy: schema read on demand to save context tokens. Click for Eager."
                                }
                                class={`rounded-inner border px-2 py-0.5 font-mono text-2xs font-medium transition-colors cursor-pointer disabled:opacity-45 ${
                                  tool.eager
                                    ? "border-accent/35 bg-accent-subtle text-accent"
                                    : "border-border bg-surface-subtle text-fg-muted hover:text-fg"
                                }`}
                              >
                                {tool.eager ? "Eager" : "Lazy"}
                              </button>
                              <button
                                type="button"
                                onClick={() =>
                                  setExpandedTools((prev) => ({
                                    ...prev,
                                    [tool.name]: !prev[tool.name],
                                  }))
                                }
                                class="ui-icon-button h-6 w-6 rounded-md text-fg-muted hover:text-fg"
                                aria-label={`Inspect schema for ${tool.name}`}
                              >
                                <Iconify
                                  icon="lucide:chevron-right"
                                  size={12}
                                  class={`transition-transform ${isExpanded() ? "rotate-90" : ""}`}
                                />
                              </button>
                            </div>
                          </div>

                          <Collapse open={isExpanded()}>
                            <div class="border-t border-border-subtle bg-surface-subtle px-3.5 py-2.5 space-y-2">
                              <Show when={tool.description}>
                                <p class="text-xs text-fg-secondary leading-relaxed">
                                  {tool.description}
                                </p>
                              </Show>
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
                                    {showRaw() ? "Show table" : "Raw JSON schema"}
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
                                    <CodeBlock
                                      text={JSON.stringify(tool.inputSchema, null, 2)}
                                      language="json"
                                      maxH="max-h-56"
                                    />
                                  </Show>
                                }
                              >
                                <div class="rounded-lg border border-border bg-surface divide-y divide-border-subtle">
                                  <For each={propRows()}>
                                    {(pr) => (
                                      <div class="px-2.5 py-1.5 text-2xs space-y-0.5">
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
                <p class="py-6 text-center text-xs text-fg-muted">
                  This server does not expose any MCP resources.
                </p>
              }
            >
              <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={resources()}>
                  {(res) => (
                    <div class="px-3.5 py-2.5 space-y-0.5 text-xs">
                      <div class="flex items-center justify-between gap-2">
                        <span class="font-mono text-fg truncate">{res.uri}</span>
                        <Show when={res.mimeType}>
                          <span class="shrink-0 rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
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
            <div class="space-y-3">
              <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle text-xs">
                <div class="flex items-center justify-between gap-2 px-3 py-2">
                  <span class="text-fg-muted">Status</span>
                  <span class="font-mono text-fg">{status()}</span>
                </div>
                <Show when={detail()?.lastConnectedAt || summary()?.lastConnectedAt}>
                  {(ts) => (
                    <div class="flex items-center justify-between gap-2 px-3 py-2">
                      <span class="text-fg-muted">Last connected</span>
                      <span class="text-fg tabular-nums">{timeAgo(ts())}</span>
                    </div>
                  )}
                </Show>
                <Show when={typeof detail()?.connectLatencyMs === "number"}>
                  <div class="flex items-center justify-between gap-2 px-3 py-2">
                    <span class="text-fg-muted">Handshake latency</span>
                    <span class="font-mono text-fg tabular-nums">{detail()!.connectLatencyMs}ms</span>
                  </div>
                </Show>
                <Show when={detail()?.timeoutSeconds}>
                  <div class="flex items-center justify-between gap-2 px-3 py-2">
                    <span class="text-fg-muted">Timeout override</span>
                    <span class="font-mono text-fg tabular-nums">
                      {detail()!.timeoutSeconds! < 0 ? "Disabled" : `${detail()!.timeoutSeconds}s`}
                    </span>
                  </div>
                </Show>
              </div>

              <div class="space-y-1.5">
                <div class="flex items-center justify-between gap-2">
                  <span class="text-xs font-medium text-fg">Recent stderr / diagnostics log</span>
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
                    <div class="rounded-panel border border-border bg-surface-subtle px-3.5 py-4 text-center text-2xs text-fg-muted">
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
      </div>
    </Drawer>
  );
}
