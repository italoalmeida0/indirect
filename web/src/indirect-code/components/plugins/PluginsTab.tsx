import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import {
  ActiveFilterChip,
  FilterMenuButton,
  InventoryIconTile,
  InventorySearch,
  InventoryStatus,
  InventoryStatusPill,
  MetaDot,
} from "./Inventory";
import { EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { MenuItem, MenuLabel, MenuSeparator } from "../../../ds/components/menu";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginScope, PluginSummary, Project, WorkspaceTrustState } from "../../types";
import {
  findProjectForWorkspace,
  formatPluginCounts,
  isPluginExceptionStatus,
  normalizeWorkspacePath,
  pluginStatusMeta,
  resolveWorkspaceTrustState,
  workspaceDisplayName,
} from "./pluginHelpers";

type ScopeFilter = "all" | PluginScope;

interface WorkspacePluginGroup {
  key: string;
  workspacePath?: string;
  projectId?: string;
  project?: Project;
  label: string;
  trustState: WorkspaceTrustState;
  items: PluginSummary[];
}

function needsAttention(p: PluginSummary): boolean {
  return (
    p.status === "error" ||
    p.status === "setup_needed" ||
    p.status === "auth_needed" ||
    p.status === "trust_required" ||
    p.status === "reapproval_required" ||
    p.status === "warning" ||
    p.errorCount > 0 ||
    p.warningCount > 0
  );
}

function scopeLabel(scope: ScopeFilter): string {
  if (scope === "global") return "Global";
  if (scope === "workspace") return "Workspace";
  if (scope === "builtin") return "Built-in";
  return "All";
}

function PluginRow(props: {
  plugin: PluginSummary;
  hostOnline: () => boolean;
  onOpen: (scrollToVariables?: boolean) => void;
}) {
  const pCtx = usePluginsCtx();
  const enabled = () => pCtx.isPluginEnabled(props.plugin);
  const toggling = () => pCtx.isPluginToggling(props.plugin);
  const logoUrl = createMemo(() => pCtx.getLogoDataUrl(props.plugin));
  const badge = () => pluginStatusMeta(props.plugin.status);
  const countsText = createMemo(() => formatPluginCounts(props.plugin.counts));

  const handleToggle = (next: boolean) => {
    if (!props.hostOnline()) return;
    if (next && (props.plugin.status === "setup_needed" || props.plugin.unsetVariableCount > 0)) {
      props.onOpen(true);
      return;
    }
    void pCtx.setPluginEnabled(
      props.plugin.dir,
      props.plugin.scope,
      next,
      props.plugin.workspacePath,
    );
  };

  const showExceptionPill = () => isPluginExceptionStatus(props.plugin.status);
  const tileTone = () => {
    if (props.plugin.status === "error") return "danger" as const;
    if (!enabled()) return "muted" as const;
    return "neutral" as const;
  };

  return (
    <div
      data-plugin-card={props.plugin.dir}
      class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
    >
      <div class="rc-row-main relative flex min-w-0 flex-1 items-center gap-3">
        <InventoryIconTile
          logoUrl={logoUrl()}
          icon="iconoven:puzzle"
          tone={tileTone()}
        />

        <div class="min-w-0 flex-1">
          <div class="flex items-center gap-x-2 gap-y-0.5 flex-wrap min-w-0">
            <button
              type="button"
              aria-label={`Inspect ${props.plugin.displayName || props.plugin.name}`}
              onClick={() => props.onOpen(false)}
              class="text-sm font-medium text-fg truncate text-left cursor-pointer after:absolute after:inset-0"
            >
              {props.plugin.displayName || props.plugin.name}
            </button>
            <Show when={props.plugin.version}>
              <span class="font-mono text-2xs text-fg-muted shrink-0">
                v{props.plugin.version}
              </span>
            </Show>
            <Show when={showExceptionPill()}>
              <span class="relative z-[1] inline-flex">
                <InventoryStatusPill
                  tone={badge().tone}
                  tip={
                    props.plugin.status === "setup_needed"
                      ? "Configure required variables"
                      : undefined
                  }
                  onClick={
                    props.plugin.status === "setup_needed"
                      ? (e) => {
                          e.stopPropagation();
                          props.onOpen(true);
                        }
                      : undefined
                  }
                >
                  {props.plugin.status === "error" && props.plugin.errorCount > 0
                    ? `${props.plugin.errorCount} ${props.plugin.errorCount === 1 ? "error" : "errors"}`
                    : badge().label}
                </InventoryStatusPill>
              </span>
            </Show>
            <Show when={props.plugin.status !== "error" && props.plugin.errorCount > 0}>
              <span class="text-2xs text-danger tabular-nums">
                {props.plugin.errorCount} {props.plugin.errorCount === 1 ? "error" : "errors"}
              </span>
            </Show>
          </div>
          <Show when={props.plugin.description || props.plugin.author}>
            <p class="rc-row-desc mt-0.5 text-xs text-fg-secondary">
              {props.plugin.description || `by ${props.plugin.author}`}
            </p>
          </Show>
          <Show when={countsText()}>
            <p class="sm:hidden mt-1 text-2xs text-fg-muted tabular-nums truncate">
              {countsText()}
            </p>
          </Show>
        </div>
      </div>

      <div class="rc-inventory-actions flex shrink-0 items-center gap-1.5 sm:gap-2">
        <Show when={countsText()}>
          <span class="hidden sm:inline text-2xs text-fg-muted tabular-nums whitespace-nowrap pr-1">
            {countsText()}
          </span>
        </Show>
        <Show
          when={props.plugin.status !== "setup_needed" || enabled()}
          fallback={
            <Button
              variant="secondary"
              size="xs"
              disabled={!props.hostOnline()}
              onClick={() => props.onOpen(true)}
            >
              Set up
            </Button>
          }
        >
          <Switch
            checked={enabled()}
            disabled={
              !props.hostOnline() ||
              toggling() ||
              props.plugin.status === "error" ||
              props.plugin.status === "trust_required" ||
              props.plugin.status === "reapproval_required"
            }
            ariaLabel={`Toggle ${props.plugin.displayName || props.plugin.name}`}
            onChange={handleToggle}
          />
        </Show>
        <button
          type="button"
          ref={press}
          onClick={() => props.onOpen(false)}
          class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
          aria-label={`Open ${props.plugin.displayName || props.plugin.name}`}
          data-rc-tip="Inspect plugin"
        >
          <Iconify icon="iconoven:chevron-right" size={14} />
        </button>
      </div>
    </div>
  );
}

export function PluginsTab(props: {
  hostOnline: () => boolean;
  attentionOnly: () => boolean;
  setAttentionOnly: (v: boolean) => void;
  onGoInstall: () => void;
}) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [query, setQuery] = createSignal("");
  const [scopeFilter, setScopeFilter] = createSignal<ScopeFilter>("all");
  const [trustBusyByKey, setTrustBusyByKey] = createSignal<Record<string, boolean>>({});

  const currentProject = () => s.currentProject?.() ?? s.activeProject?.() ?? null;
  const allProjects = () => s.projects?.() ?? [];
  const hasWorkspace = () => Boolean(currentProject() && !currentProject()!.protected);

  const issuesTotal = createMemo(() => p.plugins().filter(needsAttention).length);

  const scopeOptions = createMemo(() => {
    const base: Array<{ value: ScopeFilter; label: string }> = [
      { value: "all", label: "All" },
      { value: "global", label: "Global" },
      { value: "builtin", label: "Built-in" },
    ];
    if (hasWorkspace() || p.plugins().some((x) => x.scope === "workspace")) {
      base.splice(1, 0, { value: "workspace", label: "Workspace" });
    }
    return base;
  });

  const activeFilterCount = createMemo(() => {
    let n = 0;
    if (scopeFilter() !== "all") n++;
    if (props.attentionOnly()) n++;
    return n;
  });

  const filtered = createMemo(() => {
    const q = query().trim().toLowerCase();
    const sc = scopeFilter();
    const onlyIssues = props.attentionOnly() && issuesTotal() > 0;
    return p.plugins().filter((item) => {
      if (sc !== "all" && item.scope !== sc) return false;
      if (onlyIssues && !needsAttention(item)) return false;
      if (!q) return true;
      return (
        item.displayName.toLowerCase().includes(q) ||
        item.name.toLowerCase().includes(q) ||
        item.dir.toLowerCase().includes(q) ||
        item.description.toLowerCase().includes(q) ||
        item.keywords.some((k) => k.toLowerCase().includes(q))
      );
    });
  });

  const workspacePlugins = createMemo(() =>
    filtered().filter((item) => item.scope === "workspace"),
  );
  const globalPlugins = createMemo(() =>
    filtered().filter((item) => item.scope === "global"),
  );
  const builtinPlugins = createMemo(() =>
    filtered().filter((item) => item.scope === "builtin"),
  );

  const workspaceGroups = createMemo<WorkspacePluginGroup[]>(() => {
    const projs = allProjects();
    const curPath = normalizeWorkspacePath(currentProject()?.path);
    const byKey = new Map<string, WorkspacePluginGroup>();
    for (const item of workspacePlugins()) {
      const wsPath = item.workspacePath;
      const norm = normalizeWorkspacePath(wsPath);
      const key = norm || item.projectId || "__unknown__";
      let group = byKey.get(key);
      if (!group) {
        const proj = findProjectForWorkspace(projs, wsPath, item.projectId);
        group = {
          key,
          workspacePath: wsPath || proj?.path,
          projectId: proj?.id || item.projectId,
          project: proj,
          label: workspaceDisplayName(projs, wsPath, item.projectId),
          trustState: "untrusted",
          items: [],
        };
        byKey.set(key, group);
      }
      group.items.push(item);
    }
    const list = Array.from(byKey.values());
    for (const group of list) {
      group.trustState = resolveWorkspaceTrustState(
        group.project,
        group.items.map((it) => it.status),
      );
    }
    list.sort((a, b) => {
      const aCur = curPath && normalizeWorkspacePath(a.workspacePath) === curPath ? 0 : 1;
      const bCur = curPath && normalizeWorkspacePath(b.workspacePath) === curPath ? 0 : 1;
      if (aCur !== bCur) return aCur - bCur;
      return a.label.localeCompare(b.label);
    });
    return list;
  });

  const multipleScopes = createMemo(() => {
    let count = 0;
    if (workspaceGroups().length > 0) count++;
    if (globalPlugins().length > 0) count++;
    if (builtinPlugins().length > 0) count++;
    return count > 1;
  });

  const openDetail = (item: PluginSummary, scrollToVariables = false) => {
    ui.setPluginsRoute(() => ({
      tab: "plugins",
      pluginDir: item.dir,
      pluginScope: item.scope,
      pluginWorkspacePath: item.workspacePath,
      scrollToVariables,
    }));
  };

  const handleToggleTrust = async (group: WorkspacePluginGroup, trusted: boolean) => {
    const targetPath = group.project?.path || group.workspacePath;
    if (!targetPath && !group.projectId) return;
    if (trustBusyByKey()[group.key]) return;
    setTrustBusyByKey((prev) => ({ ...prev, [group.key]: true }));
    try {
      await p.setWorkspaceTrust({
        ...(group.project?.id || group.projectId
          ? { projectId: group.project?.id || group.projectId }
          : {}),
        ...(targetPath ? { path: targetPath } : {}),
        trusted,
      });
    } finally {
      setTrustBusyByKey((prev) => ({ ...prev, [group.key]: false }));
    }
  };

  const renderWorkspaceSections = () => (
    <For each={workspaceGroups()}>
      {(group) => {
        const isTrusted = () => group.trustState === "trusted";
        const needsReapproval = () => group.trustState === "reapproval_required";
        const canManageTrust = () =>
          !group.project?.protected && Boolean(group.project?.path || group.workspacePath);
        const busy = () => Boolean(trustBusyByKey()[group.key]);
        return (
          <section class="space-y-2" data-workspace-trust-group={group.workspacePath || group.key}>
            <div class="flex items-center justify-between gap-2 px-0.5 flex-wrap">
              <div class="flex items-center gap-2 min-w-0 flex-wrap">
                <h3
                  class="inline-flex items-center gap-1.5 text-xs font-medium text-fg-secondary"
                  data-rc-tip={group.workspacePath || undefined}
                >
                  <span>Workspace</span>
                  <MetaDot />
                  <span class="text-fg">{group.label}</span>
                </h3>
                <InventoryStatus tone={isTrusted() ? "success" : "warning"}>
                  {isTrusted()
                    ? "Trusted"
                    : needsReapproval()
                      ? "Re-approval needed"
                      : "Restricted"}
                </InventoryStatus>
              </div>
              <Show when={canManageTrust()}>
                <Button
                  variant={isTrusted() ? "ghost" : "secondary"}
                  size="xs"
                  loading={busy()}
                  disabled={!props.hostOnline()}
                  onClick={() => void handleToggleTrust(group, !isTrusted())}
                >
                  {isTrusted()
                    ? "Revoke trust"
                    : needsReapproval()
                      ? "Re-approve"
                      : "Trust folder"}
                </Button>
              </Show>
            </div>
            <div class="rc-inventory-card divide-y divide-border-subtle">
              <For each={group.items}>
                {(item) => (
                  <PluginRow
                    plugin={item}
                    hostOnline={props.hostOnline}
                    onOpen={(scroll) => openDetail(item, scroll)}
                  />
                )}
              </For>
            </div>
          </section>
        );
      }}
    </For>
  );

  return (
    <div class="space-y-4">
      <InventorySearch
        label="Search plugins"
        placeholder="Search plugins…"
        clearLabel="Clear plugin search"
        value={query()}
        onChange={setQuery}
        chips={
          <Show when={activeFilterCount() > 0}>
            <Show when={scopeFilter() !== "all"}>
              <ActiveFilterChip
                label={`Scope: ${scopeLabel(scopeFilter())}`}
                onRemove={() => setScopeFilter("all")}
              />
            </Show>
            <Show when={props.attentionOnly()}>
              <ActiveFilterChip
                label="Needs attention"
                onRemove={() => props.setAttentionOnly(false)}
              />
            </Show>
          </Show>
        }
      >
        <FilterMenuButton label="Filter plugins" activeCount={activeFilterCount()}>
          <MenuLabel>Scope</MenuLabel>
          <For each={scopeOptions()}>
            {(opt, idx) => (
              <MenuItem
                index={idx()}
                checked={scopeFilter() === opt.value}
                onSelect={() => setScopeFilter(opt.value)}
              >
                {opt.label}
              </MenuItem>
            )}
          </For>
          <Show when={issuesTotal() > 0 || props.attentionOnly()}>
            <MenuSeparator />
            <MenuItem
              checked={props.attentionOnly()}
              hint={issuesTotal() > 0 ? String(issuesTotal()) : undefined}
              onSelect={() => props.setAttentionOnly(!props.attentionOnly())}
            >
              Needs attention
            </MenuItem>
          </Show>
        </FilterMenuButton>
      </InventorySearch>

      <Show
        when={filtered().length > 0}
        fallback={
          <div class="py-10 px-4">
            <EmptyState
              icon={query().trim() || activeFilterCount() > 0 ? "iconoven:empty-state" : "iconoven:puzzle"}
              title={
                query().trim()
                  ? `No plugins match '${query().trim()}'`
                  : props.attentionOnly()
                    ? "No plugins need attention"
                    : scopeFilter() !== "all"
                      ? `No ${scopeLabel(scopeFilter()).toLowerCase()} plugins`
                      : "No plugins installed"
              }
              hint={
                query().trim() || activeFilterCount() > 0
                  ? "Try clearing your search or filters."
                  : "Install a plugin from a local folder, Git repository, or archive."
              }
              action={
                query().trim() || activeFilterCount() > 0 ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setQuery("");
                      setScopeFilter("all");
                      props.setAttentionOnly(false);
                    }}
                  >
                    Clear filters
                  </Button>
                ) : (
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!props.hostOnline()}
                    onClick={props.onGoInstall}
                  >
                    <Iconify icon="iconoven:plus" size={14} />
                    <span>Install plugin</span>
                  </Button>
                )
              }
            />
          </div>
        }
      >
        <div class="space-y-5">
          <Show when={workspaceGroups().length > 0}>{renderWorkspaceSections()}</Show>

          <Show when={globalPlugins().length > 0}>
            <section class="space-y-2">
              <Show when={multipleScopes()}>
                <div class="flex items-center justify-between gap-2 px-0.5">
                  <h3 class="text-xs font-medium text-fg-secondary">Global</h3>
                  <span class="text-2xs text-fg-muted tabular-nums">
                    {globalPlugins().length}
                  </span>
                </div>
              </Show>
              <div class="rc-inventory-card divide-y divide-border-subtle">
                <For each={globalPlugins()}>
                  {(item) => (
                    <PluginRow
                      plugin={item}
                      hostOnline={props.hostOnline}
                      onOpen={(scroll) => openDetail(item, scroll)}
                    />
                  )}
                </For>
              </div>
            </section>
          </Show>

          <Show when={builtinPlugins().length > 0}>
            <section class="space-y-2">
              <Show when={multipleScopes()}>
                <div class="flex items-center justify-between gap-2 px-0.5">
                  <h3 class="text-xs font-medium text-fg-secondary">Built-in</h3>
                  <span class="text-2xs text-fg-muted tabular-nums">
                    {builtinPlugins().length}
                  </span>
                </div>
              </Show>
              <div class="rc-inventory-card divide-y divide-border-subtle">
                <For each={builtinPlugins()}>
                  {(item) => (
                    <PluginRow
                      plugin={item}
                      hostOnline={props.hostOnline}
                      onOpen={(scroll) => openDetail(item, scroll)}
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
