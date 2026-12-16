import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge, EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { ConfirmButton } from "../../../ds/components/overlay";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import { RadialSpokeSpinner } from "../LiveIndicators";
import type { McpServerSummary, PluginScope, Project } from "../../types";
import {
  findParentPlugin,
  findProjectForWorkspace,
  mcpStatusMeta,
  normalizeWorkspacePath,
  workspaceDisplayName,
} from "./pluginHelpers";

type McpStatusFilter = "all" | "connected" | "needs_action" | "disabled";

interface UntrustedMcpWorkspace {
  key: string;
  workspacePath?: string;
  projectId?: string;
  project?: Project;
  label: string;
  needsReapproval: boolean;
  serverCount: number;
}

function isNeedsAction(m: McpServerSummary): boolean {
  return (
    m.status === "auth_needed" ||
    m.status === "setup_needed" ||
    m.status === "trust_required" ||
    m.status === "reapproval_required" ||
    m.status === "error"
  );
}

function McpServerRow(props: {
  server: McpServerSummary;
  hostOnline: () => boolean;
  onInspect: () => void;
  onOpenParentPlugin?: () => void;
}) {
  const p = usePluginsCtx();
  const s = useSession();
  const badge = () => mcpStatusMeta(props.server.status);
  const enabled = () => p.isMcpEnabled(props.server);
  const toggling = () => p.isMcpToggling(props.server.id);
  const refreshing = () => Boolean(p.refreshingServers()[props.server.id]);
  const isStandalone = () => props.server.scope !== "plugin";
  const parentPlugin = () => findParentPlugin(p.plugins(), props.server);
  const parentDisabled = () => Boolean(parentPlugin() && !parentPlugin()!.enabled);
  const isOAuthBusy = () => p.oauthPending()?.serverId === props.server.id;
  const wsLabel = () =>
    props.server.scope === "workspace" && props.server.workspacePath
      ? workspaceDisplayName(s.projects?.() ?? [], props.server.workspacePath, props.server.projectId)
      : "";
  const toggleBlockedReason = () => {
    if (parentDisabled()) return "Enable parent plugin first";
    if (props.server.status === "trust_required") return "Trust workspace first";
    if (props.server.status === "reapproval_required") return "Re-approve workspace first";
    if (props.server.status === "setup_needed") return "Configure required variables first";
    return "";
  };

  return (
    <div
      data-mcp-row={props.server.id}
      class="px-3.5 py-3 bg-surface hover:bg-surface-subtle/60 transition-colors flex flex-col sm:flex-row sm:items-center gap-2.5 sm:gap-3"
    >
      {/* Main clickable metadata area */}
      <div
        role="button"
        tabIndex={0}
        onClick={props.onInspect}
        onKeyDown={(e) => {
          if (e.target !== e.currentTarget) return;
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            props.onInspect();
          }
        }}
        class="min-w-0 flex-1 space-y-1 text-left cursor-pointer focus-visible:outline-none"
      >
        <div class="flex items-center gap-2 flex-wrap min-w-0">
          <span class="font-mono text-xs font-medium text-fg truncate">
            {props.server.name}
          </span>
          <Show
            when={props.server.status !== "initializing"}
            fallback={
              <Badge size="sm" tone="info">
                <RadialSpokeSpinner size={10} class="text-info mr-1" />
                <span>Connecting</span>
              </Badge>
            }
          >
            <span class="inline-flex" data-rc-tip={badge().tip}>
              <Badge dot size="sm" tone={badge().tone}>
                {badge().label}
              </Badge>
            </span>
          </Show>
          <span class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 text-2xs text-fg-muted shrink-0">
            <Show
              when={props.server.transport === "streamable-http"}
              fallback={<Iconify icon="lucide:terminal" size={10} class="shrink-0" />}
            >
              <Iconify icon="lucide:globe" size={10} class="shrink-0" />
            </Show>
            <span>{props.server.transport === "streamable-http" ? "HTTP" : "stdio"}</span>
          </span>
          <Show when={props.server.scope === "workspace"}>
            <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 text-2xs text-fg-muted shrink-0">
              {wsLabel() ? `Workspace · ${wsLabel()}` : "Workspace"}
            </span>
          </Show>
          <Show when={props.server.scope === "plugin" && (props.server.pluginName || props.server.pluginDir)}>
            <button
              type="button"
              onClick={(e) => {
                e.stopPropagation();
                props.onOpenParentPlugin?.();
              }}
              class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle hover:bg-surface-muted px-1.5 py-0.5 text-2xs text-fg-secondary hover:text-fg transition-colors cursor-pointer shrink-0"
              data-rc-tip="Open parent plugin"
            >
              <Iconify icon="lucide:puzzle" size={10} class="shrink-0 text-fg-muted" />
              <span class="truncate max-w-36">
                {parentPlugin()?.displayName || props.server.pluginName || props.server.pluginDir}
              </span>
            </button>
          </Show>
        </div>

        <div class="flex items-center gap-2 flex-wrap text-2xs text-fg-muted min-w-0">
          <Show when={props.server.urlHost || props.server.commandSummary}>
            <span class="font-mono truncate max-w-full sm:max-w-md">
              {props.server.urlHost || props.server.commandSummary}
            </span>
          </Show>
          <Show when={props.server.status === "connected" || props.server.toolCount > 0}>
            <span class="text-fg-secondary tabular-nums shrink-0">
              {props.server.toolCount} {props.server.toolCount === 1 ? "tool" : "tools"}
              <Show when={props.server.toolCount > 0}>
                <span class="text-fg-muted">
                  {" "}({props.server.eagerToolCount} eager · {props.server.lazyToolCount} lazy)
                </span>
              </Show>
            </span>
          </Show>
          <Show when={props.server.resourceCount > 0}>
            <span class="text-fg-muted tabular-nums shrink-0">
              · {props.server.resourceCount}{" "}
              {props.server.resourceCount === 1 ? "resource" : "resources"}
            </span>
          </Show>
        </div>

        <Show when={props.server.status === "error" && props.server.lastError}>
          <p class="text-2xs text-danger truncate font-mono">
            {props.server.lastError}
          </p>
        </Show>
      </div>

      {/* Inline quick actions */}
      <div class="flex items-center gap-1.5 shrink-0 flex-wrap sm:flex-nowrap">
        <Show when={props.server.status === "auth_needed"}>
          <Button
            variant="primary"
            size="xs"
            loading={isOAuthBusy()}
            disabled={!props.hostOnline()}
            onClick={() => {
              props.onInspect();
              void p.startMcpOAuth(props.server.id);
            }}
          >
            <Iconify icon="lucide:log-in" size={13} />
            <span>Authenticate</span>
          </Button>
        </Show>

        <Show when={props.server.status === "setup_needed"}>
          <Button
            variant="primary"
            size="xs"
            disabled={!props.hostOnline()}
            onClick={() => {
              if (props.server.scope === "plugin" && props.onOpenParentPlugin) {
                props.onOpenParentPlugin();
              } else {
                props.onInspect();
              }
            }}
          >
            <Iconify icon="lucide:sliders-horizontal" size={13} />
            <span>Configure</span>
          </Button>
        </Show>

        <Show when={props.server.authStatus === "authed"}>
          <button
            type="button"
            ref={press}
            disabled={!props.hostOnline()}
            onClick={() => void p.signOutMcpOAuth(props.server.id)}
            class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
            data-rc-tip="Sign out"
            aria-label={`Sign out of ${props.server.name}`}
          >
            <Iconify icon="lucide:log-out" size={13} />
          </button>
        </Show>

        <button
          type="button"
          ref={press}
          disabled={!props.hostOnline() || !enabled() || refreshing() || Boolean(toggleBlockedReason())}
          onClick={() => void p.refreshMcpServer(props.server.id)}
          class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
          data-rc-tip="Restart and refresh tools"
          aria-label={`Restart ${props.server.name}`}
        >
          <Iconify
            icon="lucide:refresh-cw"
            size={13}
            class={refreshing() ? "animate-spin" : ""}
          />
        </button>

        <Show when={isStandalone()}>
          <button
            type="button"
            ref={press}
            disabled={!props.hostOnline()}
            onClick={() => p.openEditMcpModal(props.server)}
            class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
            data-rc-tip="Edit server configuration"
            aria-label={`Edit ${props.server.name}`}
          >
            <Iconify icon="lucide:pencil" size={13} />
          </button>
          <ConfirmButton
            label="Remove"
            question={`Remove ${props.server.name}?`}
            confirmLabel="Remove"
            size="xs"
            disabled={!props.hostOnline()}
            onConfirm={() =>
              p.removeMcpServer({
                scope: props.server.scope === "workspace" ? "workspace" : "global",
                workspacePath: props.server.workspacePath,
                serverName: props.server.name,
                serverId: props.server.id,
              })
            }
          />
        </Show>

        <span
          class="inline-flex items-center pl-1"
          data-rc-tip={toggleBlockedReason() || undefined}
        >
          <Switch
            checked={enabled() && !parentDisabled()}
            disabled={!props.hostOnline() || toggling() || Boolean(toggleBlockedReason())}
            ariaLabel={`Toggle MCP server ${props.server.name}`}
            onChange={(next) => void p.setMcpEnabled(props.server.id, next)}
          />
        </span>

        <button
          type="button"
          ref={press}
          onClick={props.onInspect}
          class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
          aria-label={`Inspect ${props.server.name}`}
          data-rc-tip="Inspect tools and diagnostics"
        >
          <Iconify icon="lucide:chevron-right" size={14} />
        </button>
      </div>
    </div>
  );
}

export function McpServersTab(props: {
  hostOnline: () => boolean;
  onGoAddServer: () => void;
}) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [query, setQuery] = createSignal("");
  const [statusFilter, setStatusFilter] = createSignal<McpStatusFilter>("all");
  const [trustBusyByKey, setTrustBusyByKey] = createSignal<Record<string, boolean>>({});

  // Reachable Workspace Trust banner per untrusted/reapproval workspace whenever
  // any workspace MCP server needs trust (even when zero workspace plugins exist).
  const untrustedWorkspaces = createMemo<UntrustedMcpWorkspace[]>(() => {
    const projs = s.projects?.() ?? [];
    const byKey = new Map<string, UntrustedMcpWorkspace>();
    for (const m of p.mcps()) {
      if (m.status !== "trust_required" && m.status !== "reapproval_required") continue;
      const wsPath = m.workspacePath;
      const norm = normalizeWorkspacePath(wsPath);
      const key = norm || m.projectId || "";
      if (!key) continue;
      let entry = byKey.get(key);
      if (!entry) {
        const proj = findProjectForWorkspace(projs, wsPath, m.projectId);
        if (proj?.protected) continue;
        entry = {
          key,
          workspacePath: wsPath || proj?.path,
          projectId: proj?.id || m.projectId,
          project: proj,
          label: workspaceDisplayName(projs, wsPath, m.projectId),
          needsReapproval: m.status === "reapproval_required",
          serverCount: 0,
        };
        byKey.set(key, entry);
      } else if (m.status === "reapproval_required") {
        entry.needsReapproval = true;
      }
      entry.serverCount++;
    }
    return Array.from(byKey.values()).sort((a, b) => a.label.localeCompare(b.label));
  });

  const handleTrustWorkspace = async (ws: UntrustedMcpWorkspace) => {
    const targetPath = ws.project?.path || ws.workspacePath;
    if (!targetPath && !ws.projectId) return;
    if (trustBusyByKey()[ws.key]) return;
    setTrustBusyByKey((prev) => ({ ...prev, [ws.key]: true }));
    try {
      await p.setWorkspaceTrust({
        ...(ws.project?.id || ws.projectId ? { projectId: ws.project?.id || ws.projectId } : {}),
        ...(targetPath ? { path: targetPath } : {}),
        trusted: true,
      });
    } finally {
      setTrustBusyByKey((prev) => ({ ...prev, [ws.key]: false }));
    }
  };

  const filtered = createMemo(() => {
    const q = query().trim().toLowerCase();
    const st = statusFilter();
    return p.mcps().filter((m) => {
      if (st === "connected" && m.status !== "connected") return false;
      if (st === "needs_action" && !isNeedsAction(m)) return false;
      if (st === "disabled" && m.status !== "disabled" && m.enabled) return false;
      if (!q) return true;
      return (
        m.name.toLowerCase().includes(q) ||
        m.id.toLowerCase().includes(q) ||
        (m.pluginName || "").toLowerCase().includes(q) ||
        (m.urlHost || "").toLowerCase().includes(q) ||
        (m.commandSummary || "").toLowerCase().includes(q)
      );
    });
  });

  const standaloneServers = createMemo(() =>
    filtered().filter((m) => m.scope !== "plugin"),
  );
  const pluginServers = createMemo(() =>
    filtered().filter((m) => m.scope === "plugin"),
  );

  const inspectServer = (srv: McpServerSummary) => {
    ui.setPluginsRoute((prev) => ({
      tab: "mcps",
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
      mcpServerId: srv.id,
    }));
  };

  const openParentPlugin = (srv: McpServerSummary) => {
    if (!srv.pluginDir) return;
    const match = findParentPlugin(p.plugins(), srv);
    const fallbackScope: PluginScope = srv.workspacePath ? "workspace" : "global";
    const resolvedScope: PluginScope = match?.scope ?? fallbackScope;
    const resolvedWorkspacePath =
      resolvedScope === "workspace" ? match?.workspacePath ?? srv.workspacePath : undefined;
    ui.setPluginsRoute((prev) => ({
      tab: "plugins",
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
      pluginDir: srv.pluginDir,
      pluginScope: resolvedScope,
      pluginWorkspacePath: resolvedWorkspacePath,
      scrollToVariables: srv.status === "setup_needed",
    }));
  };

  return (
    <div class="space-y-4">
      {/* Search & filter card */}
      <div class="rounded-panel border border-border-strong bg-surface overflow-hidden focus-within:border-accent transition-colors">
        <div class="flex items-center gap-2.5 px-3.5 py-2.5">
          <Iconify icon="lucide:search" size={15} class="shrink-0 text-fg-muted" />
          <input
            type="text"
            aria-label="Filter MCP servers"
            placeholder="Filter MCP servers..."
            value={query()}
            onInput={(e) => setQuery(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Escape" && query()) {
                e.preventDefault();
                e.stopPropagation();
                setQuery("");
              }
            }}
            class="min-w-0 flex-1 bg-transparent text-[13px] text-fg placeholder:text-fg-muted focus:outline-none"
          />
          <Show when={query().length > 0}>
            <button
              type="button"
              onClick={() => setQuery("")}
              class="ui-icon-button ui-icon-button-xs shrink-0 rounded-lg"
              aria-label="Clear MCP filter"
              data-rc-tip="Clear search"
            >
              <Iconify icon="lucide:x" size={13} />
            </button>
          </Show>
        </div>
        <div class="flex items-center justify-between gap-2 border-t border-border-subtle bg-surface-subtle px-3.5 py-2 flex-wrap">
          <SegmentedControl
            size="sm"
            label="Filter MCP servers by status"
            value={statusFilter()}
            onChange={setStatusFilter}
            options={[
              { value: "all" as const, label: "All" },
              { value: "connected" as const, label: "Connected" },
              { value: "needs_action" as const, label: "Needs action" },
              { value: "disabled" as const, label: "Disabled" },
            ]}
          />
          <Button
            variant="ghost"
            size="xs"
            loading={p.refreshingAll()}
            disabled={!props.hostOnline() || p.mcps().length === 0}
            onClick={() => void p.refreshMcpServer()}
          >
            <Iconify icon="lucide:refresh-cw" size={13} />
            <span>Refresh all</span>
          </Button>
        </div>
      </div>

      {/* Per-workspace Trust banners for restricted / re-approval MCP configs */}
      <Show when={untrustedWorkspaces().length > 0}>
        <div class="space-y-2">
          <For each={untrustedWorkspaces()}>
            {(ws) => (
              <Alert
                tone="warning"
                title={
                  ws.needsReapproval
                    ? `Workspace files changed: ${ws.label}`
                    : `Workspace MCP servers restricted: ${ws.label}`
                }
                action={
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={Boolean(trustBusyByKey()[ws.key])}
                    disabled={!props.hostOnline()}
                    onClick={() => void handleTrustWorkspace(ws)}
                  >
                    {ws.needsReapproval ? "Re-approve" : "Trust folder"}
                  </Button>
                }
              >
                <div class="space-y-0.5 text-xs">
                  <p>
                    {ws.serverCount} workspace MCP {ws.serverCount === 1 ? "server stays" : "servers stay"} disabled until you trust this folder.
                  </p>
                  <Show when={ws.workspacePath}>
                    <p class="font-mono text-2xs text-fg-muted truncate">{ws.workspacePath}</p>
                  </Show>
                </div>
              </Alert>
            )}
          </For>
        </div>
      </Show>

      <Show
        when={filtered().length > 0}
        fallback={
          <div class="rounded-panel border border-border bg-surface py-10 px-4">
            <EmptyState
              icon={query().trim() || statusFilter() !== "all" ? "lucide:search-x" : "lucide:plug"}
              title={
                query().trim()
                  ? `No MCP servers match '${query().trim()}'`
                  : statusFilter() !== "all"
                    ? "No MCP servers in this status"
                    : "No MCP servers configured"
              }
              hint={
                query().trim() || statusFilter() !== "all"
                  ? "Try clearing your search or selecting another status filter."
                  : "Add a standalone stdio or Streamable HTTP server, or enable a plugin that provides MCP servers."
              }
              action={
                !query().trim() && statusFilter() === "all" ? (
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!props.hostOnline()}
                    onClick={props.onGoAddServer}
                  >
                    <Iconify icon="lucide:plus" size={14} />
                    <span>Add MCP server</span>
                  </Button>
                ) : undefined
              }
            />
          </div>
        }
      >
        <div class="space-y-5">
          {/* Group 1: Configured (Standalone) */}
          <Show when={standaloneServers().length > 0}>
            <section class="space-y-2">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg">Configured (Standalone)</h3>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {standaloneServers().length}
                </span>
              </div>
              <div class="rounded-panel border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                <For each={standaloneServers()}>
                  {(srv) => (
                    <McpServerRow
                      server={srv}
                      hostOnline={props.hostOnline}
                      onInspect={() => inspectServer(srv)}
                    />
                  )}
                </For>
              </div>
            </section>
          </Show>

          {/* Group 2: From plugins */}
          <Show when={pluginServers().length > 0}>
            <section class="space-y-2">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg">From plugins</h3>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {pluginServers().length}
                </span>
              </div>
              <div class="rounded-panel border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                <For each={pluginServers()}>
                  {(srv) => (
                    <McpServerRow
                      server={srv}
                      hostOnline={props.hostOnline}
                      onInspect={() => inspectServer(srv)}
                      onOpenParentPlugin={() => openParentPlugin(srv)}
                    />
                  )}
                </For>
              </div>
            </section>
          </Show>
        </div>
      </Show>
    </div>
  );
}
