import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { InventorySearch, InventoryStatus } from "./Inventory";
import { EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginScope, PluginSummary, Project, WorkspaceTrustState } from "../../types";
import {
  findProjectForWorkspace,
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

function PluginCard(props: {
  plugin: PluginSummary;
  hostOnline: () => boolean;
  onOpen: (scrollToVariables?: boolean) => void;
}) {
  const pCtx = usePluginsCtx();
  const enabled = () => pCtx.isPluginEnabled(props.plugin);
  const toggling = () => pCtx.isPluginToggling(props.plugin);
  const logoUrl = createMemo(() => pCtx.getLogoDataUrl(props.plugin));
  const badge = () => pluginStatusMeta(props.plugin.status);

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

  return (
    <article
      data-plugin-card={props.plugin.dir}
      class="group relative min-w-0 rounded-panel border border-border bg-surface transition-colors hover:bg-surface-subtle focus-within:border-border-strong"
    >
      <button
        type="button"
        role="button"
        aria-label={`Inspect ${props.plugin.displayName || props.plugin.name}`}
        onClick={() => props.onOpen(false)}
        class="flex w-full h-full flex-col gap-3 p-4 text-left cursor-pointer rounded-panel"
      >
        <div class="flex items-center gap-3 w-full min-w-0 pr-12">
          <div class="flex size-7 shrink-0 items-center justify-center">
            <Show
              when={logoUrl()}
              fallback={
                <Iconify icon="lucide:puzzle" size={16} class="text-fg-muted" />
              }
            >
              {(url) => (
                <img
                  src={url()}
                  alt=""
                  class="h-full w-full object-contain"
                />
              )}
            </Show>
          </div>
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-1.5 min-w-0">
              <span class="text-sm font-medium text-fg [overflow-wrap:anywhere]">
                {props.plugin.displayName || props.plugin.name}
              </span>
              <Show when={props.plugin.version}>
                <span class="min-w-0 truncate font-mono text-2xs text-fg-muted">
                  v{props.plugin.version}
                </span>
              </Show>
            </div>
            <Show when={props.plugin.isBuiltin || props.plugin.author || props.plugin.dir !== (props.plugin.displayName || props.plugin.name)}>
              <p class="text-2xs text-fg-muted mt-0.5 [overflow-wrap:anywhere]">
                {props.plugin.isBuiltin ? "Built-in" : props.plugin.author ? `by ${props.plugin.author}` : props.plugin.dir}
              </p>
            </Show>
          </div>
        </div>

        <Show when={props.plugin.description}>
          <p class="text-xs text-fg-secondary line-clamp-2 leading-relaxed [overflow-wrap:anywhere]">
            {props.plugin.description}
          </p>
        </Show>

        <div class="mt-auto flex w-full items-center justify-between gap-2 flex-wrap">
          <InventoryStatus tone={badge().tone}>
            {props.plugin.status === "error" && props.plugin.errorCount > 0
              ? `${props.plugin.errorCount} ${props.plugin.errorCount === 1 ? "error" : "errors"}`
              : badge().label}
          </InventoryStatus>
          <div class="flex items-center gap-2 text-2xs text-fg-muted tabular-nums flex-wrap">
            <Show when={props.plugin.counts.mcps > 0}>
              <span class="inline-flex items-center gap-1">
                <Iconify icon="lucide:plug" size={11} class="shrink-0" />
                <span>{props.plugin.counts.mcps} MCP</span>
              </span>
            </Show>
            <Show when={props.plugin.counts.skills > 0}>
              <span class="inline-flex items-center gap-1">
                <Iconify icon="lucide:sparkles" size={11} class="shrink-0" />
                <span>
                  {props.plugin.counts.skills}{" "}
                  {props.plugin.counts.skills === 1 ? "skill" : "skills"}
                </span>
              </span>
            </Show>
            <Show when={props.plugin.counts.rules > 0}>
              <span class="inline-flex items-center gap-1">
                <Iconify icon="lucide:book-open" size={11} class="shrink-0" />
                <span>
                  {props.plugin.counts.rules}{" "}
                  {props.plugin.counts.rules === 1 ? "rule" : "rules"}
                </span>
              </span>
            </Show>
            <Show when={props.plugin.counts.hooks > 0}>
              <span class="inline-flex items-center gap-1">
                <Iconify icon="lucide:webhook" size={11} class="shrink-0" />
                <span>
                  {props.plugin.counts.hooks}{" "}
                  {props.plugin.counts.hooks === 1 ? "hook" : "hooks"}
                </span>
              </span>
            </Show>
            <Show when={props.plugin.status !== "error" && props.plugin.errorCount > 0}>
              <span class="inline-flex items-center gap-1 text-danger">
                <Iconify icon="lucide:circle-alert" size={11} class="shrink-0" />
                <span>
                  {props.plugin.errorCount}{" "}
                  {props.plugin.errorCount === 1 ? "error" : "errors"}
                </span>
              </span>
            </Show>
          </div>
        </div>
      </button>
      <div class="absolute top-3.5 right-3">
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
      </div>
    </article>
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

  const issuesTotal = createMemo(
    () => p.plugins().filter(needsAttention).length,
  );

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

  // Group workspace plugins by their actual workspacePath so every workspace
  // gets its own accurate trust badge & Trust/Re-approve/Revoke CTA.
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

  // Keep workspace groups + headers visible in BOTH "all" and "workspace" filters.
  const showWorkspaceGroups = () =>
    (scopeFilter() === "all" || scopeFilter() === "workspace") && workspaceGroups().length > 0;
  const showAllSections = () => scopeFilter() === "all";

  const openDetail = (item: PluginSummary, scrollToVariables = false) => {
    ui.setPluginsRoute((prev) => ({
      tab: "plugins",
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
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

  const renderWorkspaceSections = () => (
    <For each={workspaceGroups()}>
      {(group) => {
        const isTrusted = () => group.trustState === "trusted";
        const needsReapproval = () => group.trustState === "reapproval_required";
        const canManageTrust = () =>
          !group.project?.protected && Boolean(group.project?.path || group.workspacePath);
        const busy = () => Boolean(trustBusyByKey()[group.key]);
        return (
          <section class="space-y-2.5" data-workspace-trust-group={group.workspacePath || group.key}>
            <div class="flex items-center justify-between gap-2 px-0.5 flex-wrap">
              <div class="flex items-center gap-2 min-w-0 flex-wrap">
                <h3 class="text-xs font-medium text-fg">
                  Workspace
                  <span class="text-fg-muted font-normal"> · {group.label}</span>
                </h3>
                <InventoryStatus
                  tone={isTrusted() ? "success" : "warning"}
                >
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
            <div class="grid grid-cols-[repeat(auto-fit,minmax(min(100%,22rem),1fr))] gap-3">
              <For each={group.items}>
                {(item) => (
                  <PluginCard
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
        label="Search installed plugins"
        placeholder="Search by name, description, or keyword…"
        clearLabel="Clear plugin search"
        value={query()}
        onChange={setQuery}
      >
        <SegmentedControl
          size="sm"
          label="Filter plugins by scope"
          value={scopeFilter()}
          onChange={setScopeFilter}
          options={scopeOptions()}
        />
        <Show when={issuesTotal() > 0}>
          <button
            type="button"
            ref={press}
            aria-pressed={props.attentionOnly()}
            onClick={() => props.setAttentionOnly(!props.attentionOnly())}
            class={`inline-flex items-center gap-1.5 rounded-lg px-2 py-1 text-xs transition-colors cursor-pointer ${
              props.attentionOnly()
                ? "bg-warning-subtle text-warning"
                : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
            }`}
          >
            <Iconify icon="lucide:triangle-alert" size={12} class="shrink-0" />
            <span>Needs attention ({issuesTotal()})</span>
          </button>
        </Show>
      </InventorySearch>

      {/* Empty state */}
      <Show
        when={filtered().length > 0}
        fallback={
          <div class="py-10 px-4">
            <EmptyState
              icon={query().trim() || props.attentionOnly() ? "lucide:search-x" : "lucide:puzzle"}
              title={
                query().trim()
                  ? `No plugins match '${query().trim()}'`
                  : props.attentionOnly()
                    ? "No plugins need attention"
                    : "No plugins installed"
              }
              hint={
                query().trim() || props.attentionOnly()
                  ? "Try clearing your search or switching scope filters."
                  : "Install a plugin from a local folder, Git repository, or archive."
              }
              action={
                !query().trim() && !props.attentionOnly() ? (
                  <Button
                    variant="primary"
                    size="sm"
                    disabled={!props.hostOnline()}
                    onClick={props.onGoInstall}
                  >
                    <Iconify icon="lucide:plus" size={14} />
                    <span>Install plugin</span>
                  </Button>
                ) : undefined
              }
            />
          </div>
        }
      >
        <Show
          when={showAllSections()}
          fallback={
            <Show
              when={showWorkspaceGroups()}
              fallback={
                <div class="grid grid-cols-[repeat(auto-fit,minmax(min(100%,22rem),1fr))] gap-3">
                  <For each={filtered()}>
                    {(item) => (
                      <PluginCard
                        plugin={item}
                        hostOnline={props.hostOnline}
                        onOpen={(scroll) => openDetail(item, scroll)}
                      />
                    )}
                  </For>
                </div>
              }
            >
              <div class="space-y-5">{renderWorkspaceSections()}</div>
            </Show>
          }
        >
          <div class="space-y-5">
            {/* Workspace sections (per workspacePath) */}
            <Show when={showWorkspaceGroups()}>{renderWorkspaceSections()}</Show>

            {/* Global section */}
            <Show when={globalPlugins().length > 0}>
              <section class="space-y-2.5">
                <div class="flex items-center justify-between gap-2 px-0.5">
                  <h3 class="text-xs font-medium text-fg">Global</h3>
                  <span class="text-2xs text-fg-muted tabular-nums">
                    {globalPlugins().length}
                  </span>
                </div>
                <div class="grid grid-cols-[repeat(auto-fit,minmax(min(100%,22rem),1fr))] gap-3">
                  <For each={globalPlugins()}>
                    {(item) => (
                      <PluginCard
                        plugin={item}
                        hostOnline={props.hostOnline}
                        onOpen={(scroll) => openDetail(item, scroll)}
                      />
                    )}
                  </For>
                </div>
              </section>
            </Show>

            {/* Built-in section */}
            <Show when={builtinPlugins().length > 0}>
              <section class="space-y-2.5">
                <div class="flex items-center justify-between gap-2 px-0.5">
                  <h3 class="text-xs font-medium text-fg">Built-in</h3>
                  <span class="text-2xs text-fg-muted tabular-nums">
                    {builtinPlugins().length}
                  </span>
                </div>
                <div class="grid grid-cols-[repeat(auto-fit,minmax(min(100%,22rem),1fr))] gap-3">
                  <For each={builtinPlugins()}>
                    {(item) => (
                      <PluginCard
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
      </Show>
    </div>
  );
}
