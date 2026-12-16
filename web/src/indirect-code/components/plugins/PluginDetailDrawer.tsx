import { createEffect, createMemo, createSignal, For, Show, untrack } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge, Spinner, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse, Drawer } from "../../../ds/components/overlay";
import { CopyButton, TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useComposerCtx, useModal, usePluginsCtx, useSession, useUI } from "../../ctx";
import { pluginKeyOf, safeHttpsUrl } from "../../hooks/usePlugins";
import type { PluginScope, PluginStatus } from "../../types";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { TarnavMarkdown } from "../TarnavMarkdown";
import { CodeBlock } from "../CodeBlock";
import { SkillIcon } from "../SkillIcon";
import { formatSkillLabel } from "../../utils/modeSkills";
import { PluginVariablesForm } from "./PluginVariablesForm";
import { findProjectForWorkspace, mcpStatusMeta, pluginStatusMeta } from "./pluginHelpers";

type InspectorTab = "overview" | "mcps" | "skills" | "rules" | "hooks";

function formatSkillUsableLabel(usable?: string, disableModelInvocation?: boolean): string {
  if (disableModelInvocation || usable === "deny") return "hidden";
  if (usable === "yolo") return "always";
  return usable || "";
}

export function PluginDetailDrawer(props: { hostOnline: () => boolean }) {
  const p = usePluginsCtx();
  const ui = useUI();
  const s = useSession();
  const c = useComposerCtx();
  const m = useModal();

  const [innerTab, setInnerTab] = createSignal<InspectorTab>("overview");
  const [validating, setValidating] = createSignal(false);
  const [uninstalling, setUninstalling] = createSignal(false);
  const [trustingWorkspace, setTrustingWorkspace] = createSignal(false);
  const [expandedItems, setExpandedItems] = createSignal<Record<string, boolean>>({});
  let varsEl: HTMLDivElement | undefined;

  const route = () => ui.pluginsRoute();
  const open = () => Boolean(route().pluginDir && !route().mcpServerId && !route().skillName && !route().skillStem);
  const dir = () => route().pluginDir || "";
  const scope = (): PluginScope => route().pluginScope ?? "global";
  const workspacePath = () => route().pluginWorkspacePath;

  const summary = createMemo(() => {
    const d = dir();
    if (!d) return null;
    const explicitScope = route().pluginScope;
    const sc = scope();
    const wp = workspacePath();
    if (explicitScope) {
      if (sc === "workspace") {
        return (
          p.plugins().find(
            (item) =>
              item.dir === d &&
              item.scope === "workspace" &&
              (!wp || item.workspacePath === wp),
          ) ?? null
        );
      }
      return (
        p.plugins().find(
          (item) => item.dir === d && item.scope === sc && !item.workspacePath,
        ) ?? null
      );
    }
    return (
      p.plugins().find(
        (item) => item.dir === d && item.scope !== "workspace" && !item.workspacePath,
      ) ??
      p.plugins().find((item) => item.dir === d) ??
      null
    );
  });

  const detailKey = () => {
    const sum = summary();
    return pluginKeyOf(
      sum?.dir ?? dir(),
      sum?.scope ?? scope(),
      sum?.workspacePath ?? workspacePath(),
    );
  };

  const detail = () => p.pluginDetails()[detailKey()] ?? null;
  const loading = () => Boolean(p.pluginDetailLoading()[detailKey()]);
  const detailErr = () => p.pluginDetailErrors()[detailKey()] ?? "";

  // Reset tab/expanded previews strictly when the open plugin identity changes
  // (never on background p.plugins() mirror ticks).
  createEffect(() => {
    if (!open()) return;
    const d = dir();
    if (!d) return;
    void scope();
    void workspacePath();
    setInnerTab("overview");
    setExpandedItems({});
  });

  // Fetch fresh detail when opened or when host transitions online.
  createEffect(() => {
    if (!open() || !props.hostOnline()) return;
    const rawDir = dir();
    if (!rawDir) return;
    const rawScope = scope();
    const rawWp = workspacePath();
    const sum = untrack(summary);
    const d = sum?.dir ?? rawDir;
    const sc = sum?.scope ?? rawScope;
    const wp = sum?.workspacePath ?? rawWp;
    void p.fetchPluginDetail(d, sc, wp, true);
  });

  createEffect(() => {
    if (open() && route().scrollToVariables && detail() && varsEl) {
      requestAnimationFrame(() => {
        varsEl?.scrollIntoView({ behavior: "smooth", block: "nearest" });
      });
    }
  });

  const closeDrawer = () => {
    ui.setPluginsRoute((prev) => ({
      tab: prev.tab,
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
    }));
  };

  const enabled = () => {
    const sum = summary();
    if (sum) return p.isPluginEnabled(sum);
    return Boolean(detail()?.enabled);
  };

  const isBuiltin = () => Boolean(summary()?.isBuiltin ?? detail()?.isBuiltin);
  const effectiveScope = (): PluginScope => summary()?.scope ?? detail()?.scope ?? scope();
  const isWorkspace = () => effectiveScope() === "workspace";
  const effectiveWorkspacePath = () => summary()?.workspacePath ?? detail()?.workspacePath ?? workspacePath();
  const displayName = () =>
    detail()?.displayName || summary()?.displayName || summary()?.name || dir();
  const version = () => detail()?.version || summary()?.version || "";
  const status = (): PluginStatus =>
    summary()?.status ?? detail()?.status ?? (enabled() ? "enabled" : "disabled");
  const badge = () => pluginStatusMeta(status());
  const logoUrl = createMemo(() => {
    const sum = summary();
    return sum ? p.getLogoDataUrl(sum) : undefined;
  });
  const homepage = () => safeHttpsUrl(detail()?.homepage ?? summary()?.homepage);
  const repository = () => safeHttpsUrl(detail()?.repository ?? summary()?.repository);
  const suggestedPrompts = () =>
    (detail()?.suggestedPrompts?.length ? detail()!.suggestedPrompts : summary()?.suggestedPrompts) ?? [];
  const findings = () => detail()?.findings ?? [];
  const variables = () => detail()?.variables ?? [];
  // Polish #3: overlay live p.mcps() state onto detail().mcpServers.
  const mcpServers = createMemo(() => {
    const list = detail()?.mcpServers ?? [];
    if (list.length === 0) return list;
    const liveById = new Map(p.mcps().map((m) => [m.id, m]));
    return list.map((srv) => {
      const live = liveById.get(srv.serverId);
      if (!live) return srv;
      return {
        ...srv,
        status: live.status,
        authStatus: live.authStatus,
        enabled: live.enabled,
        toolCount: live.toolCount,
        eagerToolCount: live.eagerToolCount,
        lazyToolCount: live.lazyToolCount,
        lastError: live.lastError ?? srv.lastError,
      };
    });
  });
  const skills = () => detail()?.skills ?? [];
  const rules = () => detail()?.rules ?? [];
  const hooks = () => detail()?.hooks ?? [];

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
      if (ok) {
        const d = summary()?.dir ?? dir();
        if (d) void p.fetchPluginDetail(d, effectiveScope(), wp, true);
      }
    } finally {
      setTrustingWorkspace(false);
    }
  };

  const handleToggleEnabled = (next: boolean) => {
    const sum = summary();
    if (!sum || !props.hostOnline()) return;
    if (next && (sum.status === "setup_needed" || sum.unsetVariableCount > 0)) {
      varsEl?.scrollIntoView({ behavior: "smooth", block: "nearest" });
      return;
    }
    void p.setPluginEnabled(sum.dir, sum.scope, next, sum.workspacePath);
  };

  const handleValidate = async () => {
    const d = summary()?.dir ?? dir();
    if (!d) return;
    setValidating(true);
    try {
      await p.validatePlugin(d, summary()?.scope ?? scope(), summary()?.workspacePath ?? workspacePath());
    } finally {
      setValidating(false);
    }
  };

  const handleUninstall = async () => {
    const sum = summary();
    if (!sum || sum.isBuiltin || sum.scope === "builtin" || sum.scope === "workspace" || uninstalling()) return;
    const choice = await m.showChoice({
      title: `Uninstall ${displayName()}?`,
      message:
        "Choose whether to preserve persistent plugin data (${PLUGIN_DATA}) for future reinstalls or remove everything.",
      options: [
        {
          id: "keep",
          label: "Uninstall and keep plugin data",
          hint: "Removes the plugin folder but preserves saved plugin data.",
          primary: true,
        },
        {
          id: "purge",
          label: "Uninstall and delete plugin data",
          hint: "Permanently deletes both the plugin and its persistent data directory.",
        },
      ],
    });
    if (!choice) return;
    setUninstalling(true);
    try {
      const ok = await p.uninstallPlugin(
        sum.dir,
        sum.scope,
        sum.workspacePath,
        choice === "purge",
      );
      if (ok) closeDrawer();
    } finally {
      setUninstalling(false);
    }
  };

  const handleUseSuggestedPrompt = (prompt: string) => {
    closeDrawer();
    ui.setPluginsView(false);
    const inActiveSession = !s.draftMode() && Boolean(s.activeSessionId());
    if (!inActiveSession) {
      if (!s.draftMode()) s.startNewConversation();
    } else if (c.inputPrompt().trim().length > 0) {
      s.startNewConversation();
    }
    c.setInputPrompt(prompt);
    requestAnimationFrame(() => {
      const el = document.querySelector<HTMLTextAreaElement>("#rc-composer");
      el?.focus();
      if (el) el.setSelectionRange(el.value.length, el.value.length);
    });
  };

  const drillIntoMcpServer = (serverId: string) => {
    ui.setPluginsRoute((prev) => ({
      ...prev,
      mcpServerId: serverId,
      backToPlugin: {
        dir: summary()?.dir ?? dir(),
        scope: summary()?.scope ?? scope(),
        workspacePath: summary()?.workspacePath ?? workspacePath(),
        displayName: displayName(),
      },
    }));
  };

  const drillIntoSkill = (skillName: string) => {
    ui.setPluginsRoute((prev) => ({
      ...prev,
      skillName,
      backToPlugin: {
        dir: summary()?.dir ?? dir(),
        scope: summary()?.scope ?? scope(),
        workspacePath: summary()?.workspacePath ?? workspacePath(),
        displayName: displayName(),
      },
    }));
  };

  const toggleExpand = (key: string) =>
    setExpandedItems((prev) => ({ ...prev, [key]: !prev[key] }));

  return (
    <Drawer
      open={open()}
      onClose={closeDrawer}
      side="right"
      label={`Plugin details: ${displayName()}`}
      class="!w-full sm:!w-[36rem] lg:!w-[42rem]"
    >
      {/* Sticky header */}
      <div class="shrink-0 border-b border-border bg-surface-raised px-4 py-3.5 space-y-2.5">
        <div class="flex items-start gap-3 min-w-0">
          <div class="flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-surface-subtle overflow-hidden">
            <Show
              when={logoUrl()}
              fallback={<Iconify icon="lucide:puzzle" size={18} class="text-fg-muted" />}
            >
              {(url) => <img src={url()} alt="" class="h-full w-full object-contain" />}
            </Show>
          </div>
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="text-sm font-medium text-fg truncate">{displayName()}</h3>
              <Show when={version()}>
                <span class="font-mono text-2xs text-fg-muted">v{version()}</span>
              </Show>
              <Badge dot size="sm" tone={badge().tone}>
                {badge().label}
              </Badge>
            </div>
            <div class="mt-0.5 flex items-center gap-2 flex-wrap text-2xs text-fg-muted">
              <span>
                {isBuiltin()
                  ? "Built-in"
                  : scope() === "workspace"
                    ? "Workspace plugin"
                    : "Global plugin"}
              </span>
              <Show when={detail()?.author || summary()?.author}>
                <span>· by {detail()?.author || summary()?.author}</span>
              </Show>
              <Show when={homepage()}>
                {(href) => (
                  <a
                    href={href()}
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-0.5 text-accent hover:underline"
                  >
                    <span>Homepage</span>
                    <Iconify icon="lucide:external-link" size={10} />
                  </a>
                )}
              </Show>
              <Show when={repository()}>
                {(href) => (
                  <a
                    href={href()}
                    target="_blank"
                    rel="noopener noreferrer"
                    class="inline-flex items-center gap-0.5 text-accent hover:underline"
                  >
                    <span>Repository</span>
                    <Iconify icon="lucide:external-link" size={10} />
                  </a>
                )}
              </Show>
            </div>
          </div>
          <div class="flex items-center gap-2 shrink-0">
            <Switch
              checked={enabled()}
              disabled={
                !props.hostOnline() ||
                Boolean(summary() && p.isPluginToggling(summary()!)) ||
                status() === "error" ||
                status() === "trust_required" ||
                status() === "reapproval_required"
              }
              ariaLabel={`Toggle plugin ${displayName()}`}
              onChange={handleToggleEnabled}
            />
            <button
              type="button"
              onClick={closeDrawer}
              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
              aria-label="Close plugin details"
            >
              <Iconify icon="lucide:x" size={15} />
            </button>
          </div>
        </div>

        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-1.5">
            <Button
              variant="secondary"
              size="xs"
              loading={validating()}
              disabled={!props.hostOnline()}
              onClick={() => void handleValidate()}
            >
              <Iconify icon="lucide:refresh-cw" size={13} />
              <span>Reload & validate</span>
            </Button>
          </div>
          <Show
            when={!isBuiltin() && !isWorkspace()}
            fallback={
              <Show when={isWorkspace()}>
                <span class="inline-flex items-center gap-1.5 text-2xs text-fg-muted">
                  <Iconify icon="lucide:folder-git-2" size={12} class="shrink-0" />
                  <span>Managed in .indirect/plugins/</span>
                </span>
              </Show>
            }
          >
            <Button
              variant="danger"
              size="xs"
              loading={uninstalling()}
              disabled={!props.hostOnline()}
              onClick={() => void handleUninstall()}
            >
              <Iconify icon="lucide:trash-2" size={13} />
              <span>Uninstall</span>
            </Button>
          </Show>
        </div>
      </div>

      {/* Scrollable body */}
      <div class="flex-1 min-h-0 overflow-y-auto px-4 py-4 space-y-4">
        <Show when={detailErr()}>
          <Alert tone="danger">{detailErr()}</Alert>
        </Show>

        <Show when={loading() && !detail()}>
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading plugin details…</span>
          </div>
        </Show>

        {/* Workspace trust warning with inline Trust / Re-approve action */}
        <Show when={status() === "trust_required" || status() === "reapproval_required"}>
          <Alert
            tone="warning"
            title={
              status() === "reapproval_required"
                ? "Workspace files changed since last approval"
                : "Workspace plugin restricted"
            }
            action={
              !matchedWorkspaceProject()?.protected && (effectiveWorkspacePath() || matchedWorkspaceProject()?.id) ? (
                <Button
                  variant="secondary"
                  size="xs"
                  loading={trustingWorkspace()}
                  disabled={!props.hostOnline()}
                  onClick={() => void handleTrustWorkspace()}
                >
                  {status() === "reapproval_required" ? "Re-approve workspace" : "Trust workspace"}
                </Button>
              ) : undefined
            }
          >
            <span class="text-xs">
              Executable components (MCP servers, JS skills, hooks) stay disabled until you trust this workspace folder.
            </span>
          </Alert>
        </Show>

        {/* Validation & Errors panel */}
        <Show when={findings().length > 0}>
          <div class="space-y-2">
            <Alert
              tone={findings().some((f) => f.severity === "error") ? "danger" : "warning"}
              title={
                findings().some((f) => f.severity === "error")
                  ? "Validation errors"
                  : "Validation warnings"
              }
            >
              <ul class="mt-1.5 space-y-1.5 text-xs">
                <For each={findings()}>
                  {(f) => (
                    <li class="flex items-start gap-2">
                      <Badge
                        size="sm"
                        tone={
                          f.severity === "error"
                            ? "danger"
                            : f.severity === "warning"
                              ? "warning"
                              : "neutral"
                        }
                      >
                        {f.severity === "error" ? "Error" : f.severity === "warning" ? "Warning" : "Note"}
                      </Badge>
                      <span class="min-w-0 flex-1 text-fg">
                        {f.message}
                        <Show when={f.file}>
                          <span class="block font-mono text-2xs text-fg-muted">{f.file}</span>
                        </Show>
                      </span>
                    </li>
                  )}
                </For>
              </ul>
            </Alert>
          </div>
        </Show>

        {/* Variables setup form */}
        <Show when={variables().length > 0}>
          <div ref={(el) => { varsEl = el; }}>
            <PluginVariablesForm
              variables={variables()}
              hostOnline={props.hostOnline}
              autoDisabledForSetup={
                status() === "setup_needed" || (summary()?.unsetVariableCount ?? 0) > 0
              }
              highlight={
                Boolean(route().scrollToVariables) ||
                status() === "setup_needed" ||
                variables().some((v) => !v.configured)
              }
              onSave={(updates, enableAfter) =>
                p.savePluginVariables({
                  dir: summary()?.dir ?? dir(),
                  scope: summary()?.scope ?? scope(),
                  workspacePath: summary()?.workspacePath ?? workspacePath(),
                  variables: updates,
                  enableAfter,
                })
              }
            />
          </div>
        </Show>

        {/* Suggested prompts */}
        <Show when={suggestedPrompts().length > 0}>
          <div class="space-y-1.5">
            <h4 class="text-xs font-medium text-fg">Suggested prompts</h4>
            <div class="flex flex-wrap gap-1.5">
              <For each={suggestedPrompts()}>
                {(prompt) => (
                  <button
                    type="button"
                    ref={press}
                    onClick={() => handleUseSuggestedPrompt(prompt)}
                    data-rc-tip="Fill prompt in chat"
                    class="inline-flex items-center gap-1.5 rounded-control border border-border bg-surface-subtle hover:bg-surface-muted hover:border-border-strong px-2.5 py-1.5 text-left text-xs text-fg-secondary hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="lucide:sparkles" size={12} class="text-accent shrink-0" />
                    <span class="line-clamp-1">{prompt}</span>
                  </button>
                )}
              </For>
            </div>
          </div>
        </Show>

        {/* Component inspector tabs */}
        <div class="space-y-3">
          <div class="border-b border-border">
            <Tabs
              id="rc-plugin-detail-tabs"
              variant="line"
              label="Plugin inspector sections"
              value={innerTab()}
              onChange={setInnerTab}
              items={[
                { value: "overview" as const, label: "Overview" },
                {
                  value: "mcps" as const,
                  label: `MCP (${mcpServers().length})`,
                },
                {
                  value: "skills" as const,
                  label: `Skills (${skills().length})`,
                },
                {
                  value: "rules" as const,
                  label: `Rules (${rules().length})`,
                },
                {
                  value: "hooks" as const,
                  label: `Hooks (${hooks().length})`,
                },
              ]}
            />
          </div>

          <TabPanel id="rc-plugin-detail-tabs" value="overview" active={innerTab()}>
            <div class="space-y-3">
              <Show when={detail()?.description || summary()?.description}>
                <p class="text-xs text-fg-secondary leading-relaxed">
                  {detail()?.description || summary()?.description}
                </p>
              </Show>

              <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle text-xs">
                <div class="flex items-center justify-between gap-2 px-3 py-2">
                  <span class="text-fg-muted">Identifier</span>
                  <span class="font-mono text-fg">{detail()?.name || summary()?.name || dir()}</span>
                </div>
                <Show when={detail()?.license || summary()?.license}>
                  <div class="flex items-center justify-between gap-2 px-3 py-2">
                    <span class="text-fg-muted">License</span>
                    <span class="font-mono text-fg">{detail()?.license || summary()?.license}</span>
                  </div>
                </Show>
                <Show when={detail()?.installPath}>
                  {(path) => (
                    <div class="flex items-center justify-between gap-2 px-3 py-2 min-w-0">
                      <span class="text-fg-muted shrink-0">Install path</span>
                      <div class="flex items-center gap-1 min-w-0">
                        <span class="truncate font-mono text-2xs text-fg-secondary">{path()}</span>
                        <CopyButton value={path()} size="xs" label="Copy install path" />
                      </div>
                    </div>
                  )}
                </Show>
                <Show when={detail()?.dataPath}>
                  {(path) => (
                    <div class="flex items-center justify-between gap-2 px-3 py-2 min-w-0">
                      <span class="text-fg-muted shrink-0">Plugin data</span>
                      <div class="flex items-center gap-1 min-w-0">
                        <span class="truncate font-mono text-2xs text-fg-secondary">{path()}</span>
                        <CopyButton value={path()} size="xs" label="Copy plugin data path" />
                      </div>
                    </div>
                  )}
                </Show>
              </div>

              <Show when={(detail()?.keywords ?? summary()?.keywords ?? []).length > 0}>
                <div class="flex flex-wrap gap-1.5">
                  <For each={detail()?.keywords ?? summary()?.keywords ?? []}>
                    {(kw) => (
                      <span class="rounded-inner border border-border bg-surface-subtle px-2 py-0.5 text-2xs text-fg-secondary">
                        {kw}
                      </span>
                    )}
                  </For>
                </div>
              </Show>

              <Show when={detail()?.readme}>
                {(md) => (
                  <div class="rounded-panel border border-border bg-surface p-3.5 text-xs">
                    <h5 class="mb-2 text-xs font-medium text-fg">README</h5>
                    <TarnavMarkdown embedded mode="compact" class="text-xs leading-relaxed">
                      {md()}
                    </TarnavMarkdown>
                  </div>
                )}
              </Show>
            </div>
          </TabPanel>

          <TabPanel id="rc-plugin-detail-tabs" value="mcps" active={innerTab()}>
            <Show
              when={mcpServers().length > 0}
              fallback={
                <p class="py-6 text-center text-xs text-fg-muted">
                  This plugin does not declare any MCP servers.
                </p>
              }
            >
              <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={mcpServers()}>
                  {(srv) => (
                    <div class="flex items-center justify-between gap-3 px-3.5 py-2.5">
                      <button
                        type="button"
                        onClick={() => drillIntoMcpServer(srv.serverId)}
                        class="min-w-0 flex-1 text-left cursor-pointer group"
                      >
                        <div class="flex items-center gap-2 flex-wrap">
                          <span class="font-mono text-xs font-medium text-fg group-hover:text-accent transition-colors">
                            {srv.serverKey || srv.serverId}
                          </span>
                          <Show
                            when={srv.status !== "initializing"}
                            fallback={
                              <Badge size="sm" tone="info">
                                <RadialSpokeSpinner size={10} class="text-info mr-1" />
                                <span>Connecting</span>
                              </Badge>
                            }
                          >
                            <span class="inline-flex" data-rc-tip={mcpStatusMeta(srv.status).tip}>
                              <Badge dot size="sm" tone={mcpStatusMeta(srv.status).tone}>
                                {mcpStatusMeta(srv.status).label}
                              </Badge>
                            </span>
                          </Show>
                          <span class="text-2xs text-fg-muted tabular-nums">
                            {srv.toolCount} tools ({srv.eagerToolCount} eager · {srv.lazyToolCount} lazy)
                          </span>
                        </div>
                        <Show when={srv.lastError}>
                          <p class="mt-0.5 truncate font-mono text-2xs text-danger">{srv.lastError}</p>
                        </Show>
                      </button>
                      <div class="flex items-center gap-1 shrink-0">
                        <Show when={srv.status === "auth_needed"}>
                          <Button
                            variant="primary"
                            size="xs"
                            disabled={!props.hostOnline()}
                            onClick={() => {
                              drillIntoMcpServer(srv.serverId);
                              void p.startMcpOAuth(srv.serverId);
                            }}
                          >
                            Authenticate
                          </Button>
                        </Show>
                        <button
                          type="button"
                          onClick={() => drillIntoMcpServer(srv.serverId)}
                          class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                          aria-label={`Inspect MCP server ${srv.serverKey || srv.serverId}`}
                        >
                          <Iconify icon="lucide:chevron-right" size={14} />
                        </button>
                      </div>
                    </div>
                  )}
                </For>
              </div>
            </Show>
          </TabPanel>

          <TabPanel id="rc-plugin-detail-tabs" value="skills" active={innerTab()}>
            <Show
              when={skills().length > 0}
              fallback={
                <p class="py-6 text-center text-xs text-fg-muted">
                  This plugin does not bundle any JavaScript skills.
                </p>
              }
            >
              <div class="space-y-2.5">
                {(() => {
                  const toggleableSkills = () =>
                    isWorkspace() ? [] : skills().filter((sk) => sk.canDisable !== false);
                  return (
                    <Show when={!isWorkspace() && enabled() && toggleableSkills().length >= 2}>
                      {(() => {
                        const pluginDir = () => summary()?.dir ?? dir();
                        const busy = () => p.isPluginSkillsBusy(pluginDir());
                        const liveSkills = () => p.skills();
                        const allOn = () =>
                          toggleableSkills().every((sk) => {
                            const live = liveSkills()[sk.name];
                            return live ? p.isSkillSavedEnabled(live) : !sk.skillDisabled;
                          });
                        const noneOn = () =>
                          toggleableSkills().every((sk) => {
                            const live = liveSkills()[sk.name];
                            return live ? !p.isSkillSavedEnabled(live) : Boolean(sk.skillDisabled);
                          });
                        return (
                          <div class="flex items-center justify-end gap-1.5">
                            <Button
                              variant="ghost"
                              size="xs"
                              disabled={!props.hostOnline() || busy() || allOn()}
                              onClick={() => void p.setPluginSkillsEnabledAll(pluginDir(), true)}
                            >
                              Enable all
                            </Button>
                            <Button
                              variant="ghost"
                              size="xs"
                              disabled={!props.hostOnline() || busy() || noneOn()}
                              onClick={() => void p.setPluginSkillsEnabledAll(pluginDir(), false)}
                            >
                              Disable all
                            </Button>
                          </div>
                        );
                      })()}
                    </Show>
                  );
                })()}

                <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                  <For each={skills()}>
                    {(sk) => {
                      const key = `skill:${sk.name}`;
                      const isOpen = () => Boolean(expandedItems()[key]);
                      const usableLabel = () => formatSkillUsableLabel(sk.usable, sk.disableModelInvocation);
                      const liveSkill = () => p.skills()[sk.name];
                      const savedOn = () => {
                        const live = liveSkill();
                        if (live) return p.isSkillSavedEnabled(live);
                        return !sk.skillDisabled;
                      };
                      const effectiveOn = () => enabled() && savedOn();
                      const skillLabel = () =>
                        formatSkillLabel(
                          sk.name,
                          { displayName: sk.displayName ?? liveSkill()?.displayName, base: sk.base ?? liveSkill()?.base },
                          true,
                        );
                      return (
                        <div>
                          <div class="flex items-start justify-between gap-2 px-3.5 py-2.5 hover:bg-surface-subtle transition-colors">
                            <button
                              type="button"
                              onClick={() => toggleExpand(key)}
                              aria-expanded={isOpen()}
                              class="flex min-w-0 flex-1 items-start gap-2.5 text-left cursor-pointer"
                            >
                              <div class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded border border-border-subtle bg-surface-subtle">
                                <SkillIcon
                                  icon={sk.icon ?? liveSkill()?.icon}
                                  isBase={Boolean(sk.base ?? liveSkill()?.base)}
                                  size={13}
                                  class={effectiveOn() ? "text-accent" : "text-fg-muted"}
                                />
                              </div>
                              <div class="min-w-0 flex-1 space-y-0.5">
                                <div class="flex items-center gap-1.5 flex-wrap">
                                  <span class="text-xs font-medium text-fg">{skillLabel()}</span>
                                  <span class="font-mono text-2xs text-fg-muted">{sk.name}</span>
                                  <Show when={sk.base ?? liveSkill()?.base}>
                                    <Badge size="sm" tone="accent">Base</Badge>
                                  </Show>
                                  <Show when={usableLabel()}>
                                    <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary">
                                      {usableLabel()}
                                    </span>
                                  </Show>
                                  <Show when={isWorkspace()}>
                                    <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted">
                                      Workspace
                                    </span>
                                  </Show>
                                </div>
                                <Show when={sk.description}>
                                  <p class="text-2xs text-fg-muted leading-snug">{sk.description}</p>
                                </Show>
                              </div>
                            </button>
                            <div class="flex items-center gap-1.5 shrink-0 pt-0.5">
                              <Show when={!isWorkspace() && sk.canDisable !== false}>
                                <span
                                  class="inline-flex items-center"
                                  data-rc-tip={!enabled() ? "Enable parent plugin to change" : undefined}
                                >
                                  <Switch
                                    checked={savedOn()}
                                    disabled={
                                      !props.hostOnline() ||
                                      !enabled() ||
                                      p.isPluginSkillsBusy(summary()?.dir ?? dir()) ||
                                      p.isSkillToggling(sk.name)
                                    }
                                    ariaLabel={`Toggle plugin skill ${skillLabel()}`}
                                    onChange={(next) => void p.setSkillEnabled(sk.name, next)}
                                  />
                                </span>
                              </Show>
                              <Show when={!isWorkspace()}>
                                <button
                                  type="button"
                                  ref={press}
                                  onClick={() => drillIntoSkill(sk.name)}
                                  class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                                  aria-label={`Inspect skill ${skillLabel()}`}
                                  data-rc-tip="Inspect skill details"
                                >
                                  <Iconify icon="lucide:chevron-right" size={14} />
                                </button>
                              </Show>
                            </div>
                          </div>
                          <Show when={sk.body}>
                            <Collapse open={isOpen()}>
                              <div class="border-t border-border-subtle bg-surface-subtle px-3.5 py-2.5">
                                <CodeBlock text={sk.body!} plain wrap maxH="max-h-60" />
                              </div>
                            </Collapse>
                          </Show>
                        </div>
                      );
                    }}
                  </For>
                </div>
              </div>
            </Show>
          </TabPanel>

          <TabPanel id="rc-plugin-detail-tabs" value="rules" active={innerTab()}>
            <Show
              when={rules().length > 0}
              fallback={
                <p class="py-6 text-center text-xs text-fg-muted">
                  This plugin does not include any rules.
                </p>
              }
            >
              <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={rules()}>
                  {(r) => {
                    const key = `rule:${r.file}`;
                    const isOpen = () => Boolean(expandedItems()[key]);
                    const kb = () => (typeof r.bytes === "number" ? `${(r.bytes / 1024).toFixed(1)} KB` : "");
                    return (
                      <div>
                        <button
                          type="button"
                          onClick={() => toggleExpand(key)}
                          aria-expanded={isOpen()}
                          class="flex w-full items-start justify-between gap-2 px-3.5 py-2.5 text-left hover:bg-surface-subtle transition-colors cursor-pointer"
                        >
                          <div class="min-w-0 flex-1 space-y-0.5">
                            <div class="flex items-center gap-1.5 flex-wrap">
                              <span class="font-mono text-xs font-medium text-fg">{r.file}</span>
                              <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary">
                                {r.trigger || "always_on"}
                              </span>
                              <Show when={kb()}>
                                <span
                                  class={`font-mono text-2xs tabular-nums ${
                                    (r.bytes ?? 0) > 24_000 ? "text-warning" : "text-fg-muted"
                                  }`}
                                >
                                  {kb()} / 24 KB
                                </span>
                              </Show>
                            </div>
                            <Show when={r.description}>
                              <p class="text-2xs text-fg-muted">{r.description}</p>
                            </Show>
                          </div>
                          <Show when={r.content}>
                            <Iconify
                              icon="lucide:chevron-right"
                              size={13}
                              class={`mt-1 shrink-0 text-fg-muted transition-transform ${isOpen() ? "rotate-90" : ""}`}
                            />
                          </Show>
                        </button>
                        <Show when={r.content}>
                          <Collapse open={isOpen()}>
                            <div class="border-t border-border-subtle bg-surface-subtle px-3.5 py-2.5 text-xs">
                              <TarnavMarkdown embedded mode="compact">{r.content!}</TarnavMarkdown>
                            </div>
                          </Collapse>
                        </Show>
                      </div>
                    );
                  }}
                </For>
              </div>
            </Show>
          </TabPanel>

          <TabPanel id="rc-plugin-detail-tabs" value="hooks" active={innerTab()}>
            <Show
              when={hooks().length > 0}
              fallback={
                <p class="py-6 text-center text-xs text-fg-muted">
                  This plugin does not declare any lifecycle hooks.
                </p>
              }
            >
              <div class="space-y-2.5">
                <Alert tone="info">
                  <span class="text-2xs">
                    Lifecycle hooks declared in hooks.json are validated and hash-pinned for workspace trust. Runtime hook execution arrives in Phase 2.
                  </span>
                </Alert>
                <div class="rounded-panel border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                  <For each={hooks()}>
                    {(hk) => (
                      <div class="px-3.5 py-2.5 space-y-1 text-xs">
                        <div class="flex items-center gap-2 flex-wrap">
                          <span class="font-mono font-medium text-fg">{hk.event}</span>
                          <Show when={hk.matcher}>
                            <code class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary">
                              /{hk.matcher}/
                            </code>
                          </Show>
                          <Show when={hk.timeout}>
                            <span class="font-mono text-2xs text-fg-muted tabular-nums">
                              {hk.timeout}s timeout
                            </span>
                          </Show>
                        </div>
                        <p class="font-mono text-2xs text-fg-muted break-all">{hk.command}</p>
                      </div>
                    )}
                  </For>
                </div>
              </div>
            </Show>
          </TabPanel>
        </div>
      </div>
    </Drawer>
  );
}
