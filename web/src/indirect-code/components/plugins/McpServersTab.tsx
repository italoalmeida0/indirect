import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import {
  ActiveFilterChip,
  ConnectedBeacon,
  FilterMenuButton,
  InventoryIconTile,
  InventorySearch,
  InventoryStatus,
  InventoryStatusPill,
  RowConfirmDelete,
} from "./Inventory";
import { EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { MenuItem, MenuLabel } from "../../../ds/components/menu";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import { RadialSpokeSpinner } from "../LiveIndicators";
import type { McpServerSummary, PluginScope, Project } from "../../types";
import {
  findParentPlugin,
  findProjectForWorkspace,
  formatCompactError,
  isMcpExceptionStatus,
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

const STATUS_FILTER_OPTIONS: ReadonlyArray<{ value: McpStatusFilter; label: string }> = [
  { value: "all", label: "All" },
  { value: "connected", label: "Connected" },
  { value: "needs_action", label: "Needs action" },
  { value: "disabled", label: "Disabled" },
];

function statusFilterLabel(status: McpStatusFilter): string {
  return STATUS_FILTER_OPTIONS.find((o) => o.value === status)?.label ?? "All";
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
  const parentDisplayName = () =>
    parentPlugin()?.displayName || props.server.pluginName || props.server.pluginDir || "";
  const compactError = () =>
    props.server.status === "error" && props.server.lastError
      ? formatCompactError(props.server.lastError)
      : "";
  const toggleBlockedReason = () => {
    if (parentDisabled()) return "Enable parent plugin first";
    if (props.server.status === "trust_required") return "Trust workspace first";
    if (props.server.status === "reapproval_required") return "Re-approve workspace first";
    if (props.server.status === "setup_needed") return "Configure required variables first";
    return "";
  };
  const detailTip = () => {
    if (props.server.transport === "streamable-http") {
      return props.server.urlHost || undefined;
    }
    return props.server.commandSummary || undefined;
  };
  const transportLabel = () =>
    props.server.transport === "streamable-http" ? "HTTP" : "stdio";
  const tileTone = () => {
    if (props.server.status === "error") return "danger" as const;
    if (!enabled() || parentDisabled()) return "muted" as const;
    return props.server.transport === "streamable-http" ? ("sky" as const) : ("neutral" as const);
  };
  const subtitleParts = createMemo(() => {
    const parts: string[] = [];
    parts.push(transportLabel());
    if (props.server.transport === "streamable-http" && props.server.urlHost) {
      parts.push(props.server.urlHost);
    }
    if (props.server.status === "connected" || props.server.toolCount > 0) {
      parts.push(`${props.server.toolCount} ${props.server.toolCount === 1 ? "tool" : "tools"}`);
    }
    if (props.server.resourceCount > 0) {
      parts.push(
        `${props.server.resourceCount} ${props.server.resourceCount === 1 ? "resource" : "resources"}`,
      );
    }
    return parts.join(" · ");
  });

  return (
    <div
      data-mcp-row={props.server.id}
      class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
    >
      {/* Main clickable metadata area */}
      <div class="relative flex min-w-0 flex-1 items-center gap-3">
        <InventoryIconTile
          icon={props.server.transport === "streamable-http" ? "lucide:globe" : "lucide:terminal"}
          tone={tileTone()}
        />

        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-x-2 gap-y-0.5 flex-wrap min-w-0">
            <button
              type="button"
              onClick={props.onInspect}
              class="font-mono text-xs font-medium text-fg truncate text-left cursor-pointer after:absolute after:inset-0"
            >
              {props.server.name}
            </button>
            <Show
              when={props.server.status !== "initializing"}
              fallback={
                <span class="inline-flex items-center text-2xs text-info">
                  <RadialSpokeSpinner size={10} class="text-info mr-1" />
                  <span>Connecting</span>
                </span>
              }
            >
              <Show when={props.server.status === "connected"}>
                <span class="relative z-[1] inline-flex">
                  <ConnectedBeacon />
                </span>
              </Show>
              <Show when={isMcpExceptionStatus(props.server.status)}>
                <span class="relative z-[1] inline-flex">
                  <InventoryStatusPill
                    tone={badge().tone}
                    tip={
                      props.server.status === "setup_needed"
                        ? "Configure required variables"
                        : badge().tip
                    }
                    onClick={
                      props.server.status === "setup_needed"
                        ? (e) => {
                            e.stopPropagation();
                            if (props.server.scope === "plugin" && props.onOpenParentPlugin) {
                              props.onOpenParentPlugin();
                            } else {
                              props.onInspect();
                            }
                          }
                        : undefined
                    }
                  >
                    {badge().label}
                  </InventoryStatusPill>
                </span>
              </Show>
              <Show when={props.server.status === "idle"}>
                <span class="relative z-[1] inline-flex" data-rc-tip={badge().tip}>
                  <InventoryStatus tone={badge().tone}>{badge().label}</InventoryStatus>
                </span>
              </Show>
            </Show>
            <Show when={props.server.scope === "workspace"}>
              <span
                class="relative z-[1] hidden sm:inline-flex items-center gap-1.5 whitespace-nowrap text-2xs text-fg-muted"
                data-rc-tip={props.server.workspacePath || wsLabel() || undefined}
              >
                <span class="text-fg-muted/60 select-none" aria-hidden="true">·</span>
                <span>Workspace</span>
              </span>
            </Show>
          </div>

          <Show
            when={compactError()}
            fallback={
              <div class="mt-0.5 flex items-center gap-1.5 min-w-0 text-2xs text-fg-muted">
                <Show when={props.server.scope === "workspace"}>
                  <span
                    class="relative z-[1] sm:hidden shrink-0 text-fg-secondary"
                    data-rc-tip={props.server.workspacePath || wsLabel() || undefined}
                  >
                    Workspace
                  </span>
                  <span class="sm:hidden" aria-hidden="true">·</span>
                </Show>
                <Show when={props.server.scope === "plugin" && parentDisplayName()}>
                  <button
                    type="button"
                    onClick={(e) => {
                      e.stopPropagation();
                      props.onOpenParentPlugin?.();
                    }}
                    class="relative z-[1] shrink-0 text-fg-secondary hover:text-accent transition-colors cursor-pointer"
                    data-rc-tip="Open parent plugin"
                  >
                    {parentDisplayName()}
                  </button>
                  <span aria-hidden="true">·</span>
                </Show>
                <span class="truncate tabular-nums" data-rc-tip={detailTip()}>
                  {subtitleParts()}
                </span>
              </div>
            }
          >
            {(errMsg) => (
              <div class="mt-0.5 min-w-0 space-y-0.5 sm:space-y-0 sm:flex sm:items-baseline sm:gap-1.5">
                <Show when={props.server.scope === "workspace"}>
                  <span
                    class="inline-flex sm:hidden items-center gap-1.5 shrink-0 text-2xs text-fg-muted"
                    data-rc-tip={props.server.workspacePath || wsLabel() || undefined}
                  >
                    <span class="text-fg-secondary">Workspace</span>
                    <span aria-hidden="true">·</span>
                    <span>{transportLabel()}</span>
                  </span>
                </Show>
                <Show when={props.server.scope === "plugin" && parentDisplayName()}>
                  <span class="inline-flex items-center gap-1.5 shrink-0 text-2xs text-fg-muted">
                    <button
                      type="button"
                      onClick={(e) => {
                        e.stopPropagation();
                        props.onOpenParentPlugin?.();
                      }}
                      class="relative z-[1] text-fg-secondary hover:text-accent transition-colors cursor-pointer"
                      data-rc-tip="Open parent plugin"
                    >
                      {parentDisplayName()}
                    </button>
                    <span aria-hidden="true">·</span>
                    <span>{transportLabel()}</span>
                    <span class="hidden sm:inline" aria-hidden="true">·</span>
                  </span>
                </Show>
                <p
                  class="rc-row-desc relative z-[1] min-w-0 text-xs text-danger"
                  data-rc-tip={props.server.lastError}
                >
                  {errMsg()}
                </p>
              </div>
            )}
          </Show>
        </div>
      </div>

      {/* Aligned right action rail: secondary actions stay whisper-quiet until row hover */}
      <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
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
            <Iconify icon="lucide:log-in" size={12} />
            <span>Authenticate</span>
          </Button>
        </Show>

        <Show when={props.server.status === "setup_needed"}>
          <Button
            variant="secondary"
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
            <span>Configure</span>
          </Button>
        </Show>

        <div class="rc-row-secondary-actions flex items-center gap-0.5">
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
              data-rc-tip="Edit server"
              aria-label={`Edit ${props.server.name}`}
            >
              <Iconify icon="lucide:pencil" size={13} />
            </button>
            <RowConfirmDelete
              ariaLabel={`Remove ${props.server.name}`}
              tip="Remove server"
              question={`Remove ${props.server.name}?`}
              confirmLabel="Remove"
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
        </div>

        <span
          class="inline-flex items-center pl-0.5 sm:pl-1"
          data-rc-tip={toggleBlockedReason() || undefined}
        >
          <Switch
            checked={enabled() && !parentDisabled()}
            disabled={!props.hostOnline() || toggling() || Boolean(toggleBlockedReason())}
            class={parentDisabled() ? "rc-switch-paused" : undefined}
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
  reviewIssues: boolean;
  hostOnline: () => boolean;
  onGoAddServer: () => void;
}) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [query, setQuery] = createSignal("");
  const [statusFilter, setStatusFilter] = createSignal<McpStatusFilter>(
    props.reviewIssues ? "needs_action" : "all",
  );
  const [trustBusyByKey, setTrustBusyByKey] = createSignal<Record<string, boolean>>({});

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
    ui.setPluginsRoute(() => ({
      tab: "mcps",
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
      tab: prev.tab,
      pluginDir: srv.pluginDir,
      pluginScope: resolvedScope,
      pluginWorkspacePath: resolvedWorkspacePath,
      scrollToVariables: srv.status === "setup_needed",
    }));
  };

  const activeFilterCount = () => (statusFilter() !== "all" ? 1 : 0);

  return (
    <div class="space-y-4">
      <InventorySearch
        label="Search MCP"
        placeholder="Search MCP…"
        clearLabel="Clear MCP search"
        value={query()}
        onChange={setQuery}
        chips={
          <Show when={statusFilter() !== "all"}>
            <ActiveFilterChip
              label={`Status: ${statusFilterLabel(statusFilter())}`}
              onRemove={() => setStatusFilter("all")}
            />
          </Show>
        }
      >
        <FilterMenuButton label="Filter MCP servers" activeCount={activeFilterCount()}>
          <MenuLabel>Status</MenuLabel>
          <For each={STATUS_FILTER_OPTIONS}>
            {(opt, idx) => (
              <MenuItem
                index={idx()}
                checked={statusFilter() === opt.value}
                onSelect={() => setStatusFilter(opt.value)}
              >
                {opt.label}
              </MenuItem>
            )}
          </For>
        </FilterMenuButton>
      </InventorySearch>

      {/* Warm amber-rimmed shield callout for untrusted workspaces */}
      <Show when={untrustedWorkspaces().length > 0}>
        <div class="space-y-2">
          <For each={untrustedWorkspaces()}>
            {(ws) => (
              <div
                data-untrusted-workspace={ws.workspacePath || ws.key}
                class="rc-trust-callout rounded-xl px-3.5 py-2.5 flex items-center justify-between gap-3"
              >
                <div class="flex items-center gap-2.5 min-w-0">
                  <Iconify icon="lucide:shield-alert" size={15} class="shrink-0 text-warning" />
                  <span
                    class="min-w-0 text-xs leading-snug text-fg-secondary"
                    data-rc-tip={ws.workspacePath || undefined}
                  >
                    <span class="font-medium text-fg">{ws.label}</span>
                    {ws.needsReapproval
                      ? ` changed — ${ws.serverCount} workspace ${ws.serverCount === 1 ? "server" : "servers"} paused`
                      : ` isn't trusted — ${ws.serverCount} workspace ${ws.serverCount === 1 ? "server" : "servers"} paused`}
                  </span>
                </div>
                <Button
                  variant="secondary"
                  size="xs"
                  loading={Boolean(trustBusyByKey()[ws.key])}
                  disabled={!props.hostOnline()}
                  onClick={() => void handleTrustWorkspace(ws)}
                  class="shrink-0"
                >
                  {ws.needsReapproval ? "Re-approve" : "Trust folder"}
                </Button>
              </div>
            )}
          </For>
        </div>
      </Show>

      <Show
        when={filtered().length > 0}
        fallback={
          <div class="py-10 px-4">
            <EmptyState
              icon={query().trim() || statusFilter() !== "all" ? "lucide:search-x" : "lucide:plug"}
              title={
                query().trim()
                  ? `No MCP servers match '${query().trim()}'`
                  : statusFilter() !== "all"
                    ? `No ${statusFilterLabel(statusFilter()).toLowerCase()} servers`
                    : "No MCP servers configured"
              }
              hint={
                query().trim() || statusFilter() !== "all"
                  ? "Try clearing your search or status filter."
                  : "Add a standalone stdio or Streamable HTTP server, or enable a plugin that provides MCP servers."
              }
              action={
                query().trim() || statusFilter() !== "all" ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setQuery("");
                      setStatusFilter("all");
                    }}
                  >
                    Clear filters
                  </Button>
                ) : (
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!props.hostOnline()}
                    onClick={props.onGoAddServer}
                  >
                    <Iconify icon="lucide:plus" size={14} />
                    <span>Add MCP server</span>
                  </Button>
                )
              }
            />
          </div>
        }
      >
        <div class="space-y-5">
          {/* Group 1: Servers */}
          <Show when={standaloneServers().length > 0}>
            <section class="space-y-2">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg-secondary">Servers</h3>
                <span class="text-2xs text-fg-muted tabular-nums">
                  {standaloneServers().length}
                </span>
              </div>
              <div class="rc-inventory-card divide-y divide-border-subtle">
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
                <h3 class="text-xs font-medium text-fg-secondary">From plugins</h3>
                <span class="text-2xs text-fg-muted tabular-nums">
                  {pluginServers().length}
                </span>
              </div>
              <div class="rc-inventory-card divide-y divide-border-subtle">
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
