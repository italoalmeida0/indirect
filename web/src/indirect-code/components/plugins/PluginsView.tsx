import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Spinner } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Dialog } from "../../../ds/components/dialog";
import { TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useHost, usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginsRouteState } from "../../types";
import { PluginsTab } from "./PluginsTab";
import { McpServersTab } from "./McpServersTab";
import { SkillsTab } from "./SkillsTab";
import { SecretsTab } from "./SecretsTab";
import { PluginDetailDrawer } from "./PluginDetailDrawer";
import { McpServerDetailDrawer } from "./McpServerDetailDrawer";
import { SkillDetailDrawer } from "./SkillDetailDrawer";
import { isGatedSkill, originalUsable } from "../../utils/modeSkills";

function PluginFolderPickerModal() {
  const p = usePluginsCtx();
  const [manualPath, setManualPath] = createSignal("");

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
              variant="ghost"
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
            <Iconify icon="iconoven:arrow-up" size={14} />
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

        <div class="rounded-xl border border-border bg-surface overflow-hidden max-h-72 overflow-y-auto divide-y divide-border-subtle">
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
                  <Iconify icon="iconoven:folder" size={14} class="shrink-0 text-fg-muted" />
                  <span class="min-w-0 flex-1 truncate">{entry.name}</span>
                  <Iconify icon="iconoven:chevron-right" size={13} class="shrink-0 text-fg-muted" />
                </button>
              )}
            </For>
          </Show>
        </div>
      </div>
    </Dialog>
  );
}

function formatTabCount(active: number, total: number): string {
  if (total === 0) return "0";
  return active === total ? String(total) : `${active}/${total}`;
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
    ui.setPluginsRoute(() => ({ tab }));
  };

  const enabledPluginCount = createMemo(
    () => p.plugins().filter((item) => p.isPluginEnabled(item)).length,
  );
  const connectedMcpCount = createMemo(
    () => p.mcps().filter((m) => m.status === "connected").length,
  );
  const visibleSkills = createMemo(() =>
    Object.values(p.skills()).filter(
      (sk) => sk && originalUsable(sk.usable) !== "never" && !isGatedSkill(sk),
    ),
  );
  const enabledSkillCount = createMemo(
    () => visibleSkills().filter((sk) => p.isSkillEnabled(sk)).length,
  );
  const totalSkillCount = createMemo(() => visibleSkills().length + p.skillErrorCount());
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
          item.errorCount > 0 ||
          item.warningCount > 0,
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

  const secretsUnlocked = () => p.secretsConfigured() && !p.secretsLocked();

  const handleRefreshAll = () => {
    if (!hostOnline()) return;
    if (activeTab() === "mcps") {
      void p.refreshMcpServer();
    } else if (activeTab() === "skills") {
      void p.refreshSkills();
    } else if (activeTab() === "secrets") {
      void p.refreshSecrets();
    } else {
      void p.refreshPlugins(activeWorkspacePath());
    }
  };

  const handlePrimaryCta = () => {
    if (!hostOnline()) return;
    if (activeTab() === "mcps") {
      p.openAddMcpModal();
      return;
    }
    if (activeTab() === "skills") {
      p.openEditSkillModal({ mode: "create" });
      return;
    }
    if (activeTab() === "secrets") {
      if (!secretsUnlocked()) return;
      p.requestAddSecret();
      return;
    }
    p.openInstallPluginModal();
  };

  const primaryCtaLabel = () =>
    activeTab() === "mcps"
      ? "Add"
      : activeTab() === "skills"
        ? "New skill"
        : activeTab() === "secrets"
          ? "Add secret"
          : "Install";

  const assistantCtaLabel = () =>
    activeTab() === "secrets" ? "Assistant" : "Create";

  const assistantCtaTip = () =>
    activeTab() === "mcps"
      ? "Open Harness Assistant to install, configure, or troubleshoot MCP servers"
      : activeTab() === "skills"
        ? "Open Harness Assistant to create or fix custom JS skills"
        : activeTab() === "secrets"
          ? "Open Harness Assistant to help set up secrets or troubleshoot placeholders"
          : "Open Harness Assistant to create, validate, or troubleshoot plugins";

  const refreshTooltip = () =>
    activeTab() === "mcps"
      ? "Refresh MCP servers"
      : activeTab() === "skills"
        ? "Refresh skills"
        : activeTab() === "secrets"
          ? "Refresh secrets"
          : "Refresh plugins";

  return (
    <div class="rc-inventory flex-1 min-w-0 overflow-y-auto">
      {/* Single 44px sticky header bar resting on a crisp bottom hairline */}
      <div class="rc-inventory-topbar-wrap sticky top-0 z-10 border-b border-border-subtle backdrop-blur-sm">
        <div class="rc-inventory-topbar mx-auto flex h-11 w-full max-w-5xl items-center justify-between gap-2 px-4 sm:px-6 lg:px-8">
          <div class="rc-inventory-nav min-w-0 flex-1">
            <Tabs
              id="rc-plugins-tabs"
              variant="line"
              label="Addons sections"
              value={activeTab()}
              onChange={(next) => {
                setAttentionFilterOnly(false);
                setTab(next);
              }}
              items={[
                {
                  value: "plugins" as const,
                  label: (
                    <span class="inline-flex items-center gap-1 sm:gap-1.5">
                      <span>Plugins</span>
                      <span class="text-2xs text-fg-muted tabular-nums">
                        {formatTabCount(enabledPluginCount(), p.plugins().length)}
                      </span>
                      <Show when={pluginAttentionCount() > 0}>
                        <span
                          aria-hidden="true"
                          class={`size-1.5 rounded-full ${
                            p.plugins().some((x) => x.status === "error" || x.errorCount > 0)
                              ? "bg-danger"
                              : "bg-warning"
                          }`}
                        />
                      </Show>
                    </span>
                  ),
                },
                {
                  value: "mcps" as const,
                  label: (
                    <span class="inline-flex items-center gap-1 sm:gap-1.5">
                      <span>MCP</span>
                      <span class="text-2xs text-fg-muted tabular-nums">
                        {formatTabCount(connectedMcpCount(), p.mcps().length)}
                      </span>
                      <Show when={mcpAttentionCount() > 0}>
                        <span
                          aria-hidden="true"
                          class={`size-1.5 rounded-full ${
                            p.mcps().some((x) => x.status === "error")
                              ? "bg-danger"
                              : "bg-warning"
                          }`}
                        />
                      </Show>
                    </span>
                  ),
                },
                {
                  value: "skills" as const,
                  label: (
                    <span class="inline-flex items-center gap-1 sm:gap-1.5">
                      <span>Skills</span>
                      <span class="text-2xs text-fg-muted tabular-nums">
                        {formatTabCount(enabledSkillCount(), totalSkillCount())}
                      </span>
                      <Show when={p.skillErrorCount() > 0}>
                        <span
                          aria-hidden="true"
                          class="size-1.5 rounded-full bg-danger"
                        />
                      </Show>
                    </span>
                  ),
                },
                {
                  value: "secrets" as const,
                  label: (
                    <span class="inline-flex items-center gap-1 sm:gap-1.5">
                      <span>Secrets</span>
                      <Show
                        when={p.secretsConfigured() && p.secretsLocked()}
                        fallback={
                          <Show when={p.secretsCount() > 0}>
                            <span class="text-2xs text-fg-muted tabular-nums">
                              {p.secretsCount()}
                            </span>
                          </Show>
                        }
                      >
                        <Iconify
                          icon="iconoven:lock"
                          size={11}
                          class="text-fg-muted shrink-0"
                          aria-hidden="true"
                        />
                      </Show>
                    </span>
                  ),
                },
              ]}
            />
          </div>

          <div class="flex shrink-0 items-center gap-1.5">
            <button
              type="button"
              ref={press}
              disabled={!hostOnline() || p.refreshingAll()}
              onClick={handleRefreshAll}
              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
              data-rc-tip={refreshTooltip()}
              aria-label="Refresh"
            >
              <Iconify
                icon="iconoven:refresh"
                size={13}
                class={p.refreshingAll() ? "animate-spin" : ""}
              />
            </button>
            <Button
              variant="secondary"
              size="xs"
              disabled={!hostOnline()}
              onClick={() => s.createHarnessAssistantSession?.(activeTab())}
              data-harness-assistant-trigger="addons"
              data-rc-tip={assistantCtaTip()}
              aria-label={assistantCtaTip()}
              labelKey={assistantCtaLabel()}
              class="rounded-lg"
            >
              <Iconify icon="iconoven:wrench" size={12} class="text-accent shrink-0" />
              <span class="hidden sm:inline">{assistantCtaLabel()}</span>
            </Button>
            <Button
              variant="primary"
              size="xs"
              disabled={!hostOnline() || (activeTab() === "secrets" && !secretsUnlocked())}
              onClick={handlePrimaryCta}
              aria-label={primaryCtaLabel()}
              labelKey={primaryCtaLabel()}
              class="rounded-lg"
            >
              <Iconify icon="iconoven:plus" size={12} />
              <Show
                when={activeTab() === "skills"}
                fallback={
                  <Show
                    when={activeTab() === "secrets"}
                    fallback={<span>{primaryCtaLabel()}</span>}
                  >
                    <span>
                      Add<span class="hidden sm:inline"> secret</span>
                    </span>
                  </Show>
                }
              >
                <span>
                  New<span class="hidden sm:inline"> skill</span>
                </span>
              </Show>
            </Button>
          </div>
        </div>
      </div>

      {/* Main inventory body */}
      <div class="mx-auto w-full max-w-5xl px-4 py-5 sm:px-6 lg:px-8 space-y-5">
        <Show when={!hostOnline()}>
          <div
            role="status"
            class="flex items-center gap-2.5 rounded-xl border border-border-subtle bg-surface-subtle/50 px-3.5 py-2.5 text-xs text-fg-secondary"
          >
            <span class="size-1.5 shrink-0 rounded-full bg-warning" aria-hidden="true" />
            <span class="min-w-0">
              <span class="font-medium text-fg">
                {hostStatus() === "updating" ? "Host is updating" : "Host is offline"}
              </span>
              {" — showing cached inventory for "}
              {h.activeHost?.()?.name || "this host"}.
            </span>
          </div>
        </Show>

        <TabPanel id="rc-plugins-tabs" value="plugins" active={activeTab()}>
          <PluginsTab
            hostOnline={hostOnline}
            attentionOnly={attentionFilterOnly}
            setAttentionOnly={setAttentionFilterOnly}
            onGoInstall={() => p.openInstallPluginModal()}
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="mcps" active={activeTab()}>
          <McpServersTab
            reviewIssues={attentionFilterOnly()}
            hostOnline={hostOnline}
            onGoAddServer={() => p.openAddMcpModal()}
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="skills" active={activeTab()}>
          <SkillsTab
            hostOnline={hostOnline}
            onGoCreate={() => p.openEditSkillModal({ mode: "create" })}
          />
        </TabPanel>

        <TabPanel id="rc-plugins-tabs" value="secrets" active={activeTab()}>
          <SecretsTab
            hostOnline={hostOnline}
            active={() => activeTab() === "secrets"}
          />
        </TabPanel>
      </div>

      <PluginDetailDrawer hostOnline={hostOnline} />
      <McpServerDetailDrawer hostOnline={hostOnline} />
      <SkillDetailDrawer hostOnline={hostOnline} />
      <PluginFolderPickerModal />
    </div>
  );
}
