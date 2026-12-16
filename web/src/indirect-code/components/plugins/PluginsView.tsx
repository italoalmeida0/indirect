import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Kbd, Spinner } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Dialog } from "../../../ds/components/dialog";
import { TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useHost, usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginsRouteState } from "../../types";
import { PluginsTab } from "./PluginsTab";
import { McpServersTab } from "./McpServersTab";
import { SkillsTab } from "./SkillsTab";
import { AddPluginsTab } from "./AddPluginsTab";
import { PluginDetailDrawer } from "./PluginDetailDrawer";
import { McpServerDetailDrawer } from "./McpServerDetailDrawer";
import { SkillDetailDrawer } from "./SkillDetailDrawer";
import { isGatedSkill, originalUsable } from "../../utils/modeSkills";

function PluginFolderPickerModal() {
  const p = usePluginsCtx();
  const [manualPath, setManualPath] = createSignal("");

  // Polish #1: reset typed manual path whenever the folder modal opens or closes.
  createEffect(() => {
    void p.showPluginFolderModal();
    setManualPath("");
  });

  const activePath = () => manualPath().trim() || p.pluginFolderCurrent().trim();

  return (
    <Dialog
      open={p.showPluginFolderModal()}
      onClose={p.closePluginFolderBrowser}
      title="Select plugin folder"
      description="Browse folders on this host containing a plugin.json manifest."
      width="max-w-xl"
      footer={
        <div class="flex w-full items-center justify-between gap-2">
          <span class="truncate font-mono text-2xs text-fg-muted">
            {activePath() || "Choose a folder"}
          </span>
          <div class="flex items-center gap-2 shrink-0">
            <Button
              variant="secondary"
              size="sm"
              onClick={p.closePluginFolderBrowser}
            >
              Cancel
            </Button>
            <Button
              variant="primary"
              size="sm"
              disabled={!activePath() || p.pluginFolderLoading()}
              onClick={() => p.confirmPluginFolderPick(activePath())}
            >
              Use this folder
            </Button>
          </div>
        </div>
      }
    >
      <div class="space-y-3">
        <div class="flex items-center gap-2">
          <button
            type="button"
            ref={press}
            disabled={p.pluginFolderLoading() || !p.pluginFolderParent() || p.pluginFolderParent() === p.pluginFolderCurrent()}
            onClick={() => {
              setManualPath("");
              p.browsePluginFolders(p.pluginFolderParent());
            }}
            class="ui-icon-button h-8 w-8 rounded-control border border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg disabled:opacity-45"
            aria-label="Go to parent folder"
            data-rc-tip="Parent folder"
          >
            <Iconify icon="lucide:arrow-up" size={14} />
          </button>
          <input
            type="text"
            aria-label="Host folder path"
            value={manualPath() || p.pluginFolderCurrent()}
            onInput={(e) => setManualPath(e.currentTarget.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter") {
                e.preventDefault();
                const target = activePath();
                if (target) {
                  setManualPath("");
                  p.browsePluginFolders(target);
                }
              }
            }}
            placeholder="/path/to/plugin"
            class="h-8 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
          />
          <Button
            variant="secondary"
            size="xs"
            disabled={p.pluginFolderLoading() || !activePath()}
            onClick={() => {
              const target = activePath();
              setManualPath("");
              p.browsePluginFolders(target);
            }}
          >
            Open
          </Button>
        </div>

        <Show when={p.pluginFolderError()}>
          <Alert tone="danger">{p.pluginFolderError()}</Alert>
        </Show>

        <div class="rounded-panel border border-border bg-surface overflow-hidden max-h-72 overflow-y-auto divide-y divide-border-subtle">
          <Show
            when={!p.pluginFolderLoading()}
            fallback={
              <div class="flex items-center justify-center gap-2 py-10 text-xs text-fg-muted">
                <Spinner class="w-3.5 h-3.5 text-accent" />
                <span>Reading host folders…</span>
              </div>
            }
          >
            <For
              each={p.pluginFolderEntries()}
              fallback={
                <div class="px-4 py-8 text-center text-xs text-fg-muted">
                  No subfolders in this directory.
                </div>
              }
            >
              {(entry) => (
                <button
                  type="button"
                  onClick={() => {
                    setManualPath("");
                    p.browsePluginFolders(entry.path);
                  }}
                  class="flex w-full items-center gap-2.5 px-3 py-2 text-left text-xs text-fg-secondary hover:bg-surface-subtle hover:text-fg transition-colors cursor-pointer"
                >
                  <Iconify icon="lucide:folder" size={14} class="shrink-0 text-fg-muted" />
                  <span class="min-w-0 flex-1 truncate">{entry.name}</span>
                  <Iconify icon="lucide:chevron-right" size={13} class="shrink-0 text-fg-muted" />
                </button>
              )}
            </For>
          </Show>
        </div>
      </div>
    </Dialog>
  );
}

export function PluginsView() {
  const ui = useUI();
  const h = useHost();
  const s = useSession();
  const p = usePluginsCtx();

  const [attentionFilterOnly, setAttentionFilterOnly] = createSignal(false);

  const hostStatus = () => h.activeHost?.()?.status || "offline";
  const hostOnline = () => hostStatus() === "online" && h.wsOpen();
  const activeTab = () => ui.pluginsRoute().tab;
  const activeWorkspacePath = () => s.currentProject?.()?.path || s.activeProject?.()?.path || undefined;

  const setTab = (tab: PluginsRouteState["tab"]) => {
    ui.setPluginsRoute((prev) => ({
      tab,
      ...(tab === "add" && prev.addKind ? { addKind: prev.addKind } : {}),
    }));
  };

  const connectedMcpCount = createMemo(
    () => p.mcps().filter((m) => m.status === "connected").length,
  );
  const enabledPluginCount = createMemo(
    () => p.plugins().filter((item) => item.enabled).length,
  );
  const visibleSkills = createMemo(() =>
    Object.values(p.skills()).filter(
      (sk) => sk && originalUsable(sk.usable) !== "never" && !isGatedSkill(sk),
    ),
  );
  const enabledSkillCount = createMemo(
    () => visibleSkills().filter((sk) => p.isSkillEnabled(sk)).length,
  );
  const pluginAttentionCount = createMemo(
    () =>
      p.plugins().filter(
        (item) =>
          item.status === "error" ||
          item.status === "setup_needed" ||
          item.status === "auth_needed" ||
          item.status === "trust_required" ||
          item.status === "reapproval_required" ||
          item.status === "warning" ||
          item.errorCount > 0 || item.warningCount > 0,
      ).length,
  );
  const mcpAttentionCount = createMemo(
    () =>
      p.mcps().filter(
        (m) =>
          m.status === "error" ||
          m.status === "auth_needed" ||
          m.status === "setup_needed" ||
          m.status === "trust_required" ||
          m.status === "reapproval_required",
      ).length,
  );

  const summaryLine = createMemo(() => {
    const totalPlugins = p.plugins().length;
    const totalMcps = p.mcps().length;
    const totalSkills = visibleSkills().length;
    const pluginPart =
      totalPlugins === 0
        ? "No plugins installed"
        : `${enabledPluginCount()} of ${totalPlugins} ${totalPlugins === 1 ? "plugin" : "plugins"} enabled`;
    const mcpPart =
      totalMcps === 0
        ? "No MCP servers"
        : `${connectedMcpCount()} of ${totalMcps} MCP ${totalMcps === 1 ? "server" : "servers"} connected`;
    const skillPart =
      totalSkills === 0
        ? "No skills"
        : `${enabledSkillCount()} of ${totalSkills} ${totalSkills === 1 ? "skill" : "skills"} enabled`;
    return [pluginPart, mcpPart, skillPart];
  });

  // Review the most urgent issue outside the current inventory. The active
  // tab already exposes its own status, filters and recovery actions.
  const review = createMemo(() => {
    const issues = [
      { tab: "skills", label: "skill file", count: p.skillErrorCount(), error: p.skillErrorCount() > 0 },
      { tab: "mcps", label: "MCP server", count: mcpAttentionCount(), error: p.mcps().some((m) => m.status === "error") },
      { tab: "plugins", label: "plugin", count: pluginAttentionCount(), error: p.plugins().some((pl) => pl.status === "error" || pl.errorCount > 0) },
    ] as const;
    const others = issues.filter((item) => item.count && item.tab !== activeTab());
    return others.find((item) => item.error) ?? others[0];
  });

  const handleRefreshAll = () => {
    if (!hostOnline()) return;
    if (activeTab() === "mcps") {
      void p.refreshMcpServer();
    } else if (activeTab() === "skills") {
      void p.refreshSkills();
    } else {
      void p.refreshPlugins(activeWorkspacePath());
    }
  };

  const handlePrimaryCta = () => {
    if (activeTab() === "skills") {
      ui.setPluginsRoute({ tab: "add", addKind: "skill" });
      return;
    }
    ui.setPluginsRoute({
      tab: "add",
      addKind: activeTab() === "mcps" ? "mcp" : "plugin",
    });
  };

  return (
    <div class="rc-inventory flex-1 min-w-0 overflow-y-auto px-4 sm:px-6 lg:px-8">
      <div class="max-w-5xl w-full mx-auto py-4 sm:py-6 space-y-5">
        <div class="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
          <div class="rc-inventory-metrics min-w-0 flex flex-wrap items-center gap-x-4 gap-y-1.5 text-xs text-fg-muted tabular-nums">
            <For each={summaryLine()}>{(metric) => <span>{metric}</span>}</For>
            <Show when={hostOnline() && review()}>
              {(issue) => (
                <button
                  type="button"
                  onClick={() => {
                    setAttentionFilterOnly(issue().tab !== "skills");
                    setTab(issue().tab);
                  }}
                  class={`inline-flex items-center gap-1.5 hover:underline cursor-pointer ${issue().error ? "text-danger" : "text-warning"}`}
                  data-rc-tip={p.attentionLabel()}
                >
                  <Iconify icon={issue().error ? "lucide:circle-alert" : "lucide:triangle-alert"} size={13} />
                  Review {issue().count} {issue().label}{issue().count === 1 ? "" : "s"}
                </button>
              )}
            </Show>
          </div>
          <div class="ml-auto flex items-center gap-1.5 shrink-0">
            <Show when={activeTab() !== "add"}>
              <Button
                variant="primary"
                size="sm"
                disabled={!hostOnline()}
                onClick={handlePrimaryCta}
              >
                <Iconify icon="lucide:plus" size={13} />
                <span>
                  {activeTab() === "mcps"
                    ? "Add server"
                    : activeTab() === "skills"
                      ? "Create skill"
                      : "Install plugin"}
                </span>
              </Button>
            </Show>
            <button
              type="button"
              ref={press}
              disabled={!hostOnline() || p.refreshingAll()}
              onClick={handleRefreshAll}
              class="ui-icon-button rounded-lg text-fg-muted hover:text-fg disabled:opacity-45"
              data-rc-tip={
                activeTab() === "mcps"
                  ? "Refresh all MCP servers"
                  : activeTab() === "skills"
                    ? "Refresh skills"
                    : "Refresh plugins"
              }
              aria-label={
                activeTab() === "mcps"
                  ? "Refresh all MCP servers"
                  : activeTab() === "skills"
                    ? "Refresh skills"
                    : "Refresh plugins"
              }
            >
              <Iconify
                icon="lucide:refresh-cw"
                size={13}
                class={p.refreshingAll() ? "animate-spin" : ""}
              />
            </button>
            <button
              type="button"
              ref={press}
              onClick={() => ui.setPluginsView(false)}
              class="inline-flex items-center gap-2 rounded-lg px-2 py-1.5 text-xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer shrink-0"
              data-rc-tip="Back to chat"
              aria-label="Back to chat"
            >
              <span>Back to chat</span>
              <Kbd class="hidden sm:inline-flex">Esc</Kbd>
            </button>
          </div>
        </div>

        {/* Host unavailable banner */}
        <Show when={!hostOnline()}>
          <Alert
            tone="warning"
            title={
              hostStatus() === "updating"
                ? "Host is updating"
                : "Host is offline"
            }
          >
            <span class="text-xs">
              Showing cached inventory for {h.activeHost?.()?.name || "this host"}. Reconnect to install, toggle, or authenticate plugins and MCP servers.
            </span>
          </Alert>
        </Show>

        <div class="rc-inventory-nav">
          <Tabs
            id="rc-plugins-tabs"
            variant="line"
            label="Plugins sections"
            value={activeTab()}
            onChange={(next) => {
              setAttentionFilterOnly(false);
              setTab(next);
            }}
            items={[
              {
                value: "plugins" as const,
                icon: "lucide:puzzle",
                label: (
                  <span class="inline-flex items-center gap-1.5">
                    <span class="sr-only">Installed plugins</span>
                    <span aria-hidden="true" class="rc-inventory-long">Installed plugins</span>
                    <span aria-hidden="true" class="rc-inventory-short">Plugins</span>
                    <span class="text-2xs text-fg-muted tabular-nums">
                      {p.plugins().length}
                    </span>
                    <Show when={pluginAttentionCount() > 0}>
                      <span
                        aria-hidden="true"
                        class={`h-1.5 w-1.5 rounded-full ${p.plugins().some((x) => x.status === "error" || x.errorCount > 0) ? "bg-danger" : "bg-warning"}`}
                      />
                    </Show>
                  </span>
                ),
              },
              {
                value: "mcps" as const,
                icon: "lucide:plug",
                label: (
                  <span class="inline-flex items-center gap-1.5">
                    <span class="sr-only">MCP servers</span>
                    <span aria-hidden="true">MCP<span class="rc-inventory-long"> servers</span></span>
                    <span class="text-2xs text-fg-muted tabular-nums">
                      {connectedMcpCount()}/{p.mcps().length}
                    </span>
                    <Show when={mcpAttentionCount() > 0}>
                      <span
                        aria-hidden="true"
                        class={`h-1.5 w-1.5 rounded-full ${p.mcps().some((x) => x.status === "error") ? "bg-danger" : "bg-warning"}`}
                      />
                    </Show>
                  </span>
                ),
              },
              {
                value: "skills" as const,
                icon: "lucide:sparkles",
                label: (
                  <span class="inline-flex items-center gap-1.5">
                    <span>Skills</span>
                    <span class="text-2xs text-fg-muted tabular-nums">
                      {enabledSkillCount()}/{visibleSkills().length}
                    </span>
                    <Show when={p.skillErrorCount() > 0}>
                      <span
                        aria-hidden="true"
                        class="h-1.5 w-1.5 rounded-full bg-danger"
                      />
                    </Show>
                  </span>
                ),
              },
              {
                value: "add" as const,
                icon: "lucide:plus",
                label: <span>Add</span>,
              },
            ]}
          />
        </div>

        <TabPanel id="rc-plugins-tabs" value="plugins" active={activeTab()}>
          <PluginsTab
            hostOnline={hostOnline}
            attentionOnly={attentionFilterOnly}
            setAttentionOnly={setAttentionFilterOnly}
            onGoInstall={() =>
              ui.setPluginsRoute((prev) => ({ ...prev, tab: "add", addKind: "plugin" }))
            }
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="mcps" active={activeTab()}>
          <McpServersTab
            reviewIssues={attentionFilterOnly()}
            hostOnline={hostOnline}
            onGoAddServer={() =>
              ui.setPluginsRoute((prev) => ({ ...prev, tab: "add", addKind: "mcp" }))
            }
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="skills" active={activeTab()}>
          <SkillsTab
            hostOnline={hostOnline}
            onGoCreate={() =>
              ui.setPluginsRoute((prev) => ({ ...prev, tab: "add", addKind: "skill" }))
            }
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="add" active={activeTab()}>
          <AddPluginsTab hostOnline={hostOnline} />
        </TabPanel>
      </div>

      <PluginDetailDrawer hostOnline={hostOnline} />
      <McpServerDetailDrawer hostOnline={hostOnline} />
      <SkillDetailDrawer hostOnline={hostOnline} />
      <PluginFolderPickerModal />
    </div>
  );
}
