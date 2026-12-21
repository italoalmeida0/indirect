import { createEffect, createMemo, createSignal, For, Show, untrack } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import {
  ConnectedBeacon,
  InventoryIconTile,
  InventoryStatus,
  InventoryStatusPill,
  MetaDot,
} from "./Inventory";
import { Alert, Badge, Spinner, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse, Drawer } from "../../../ds/components/overlay";
import { CopyButton, TabPanel, Tabs, type TabItem } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { useComposerCtx, useModal, usePluginsCtx, useSession, useUI } from "../../ctx";
import { pluginKeyOf, safeHttpsUrl } from "../../hooks/usePlugins";
import type { PluginScope, PluginStatus } from "../../types";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { TarnavMarkdown } from "../TarnavMarkdown";
import { CodeBlock } from "../CodeBlock";
import { SkillIcon } from "../SkillIcon";
import { formatSkillLabel, originalUsable } from "../../utils/modeSkills";
import { PluginVariablesForm } from "./PluginVariablesForm";
import {
  findProjectForWorkspace,
  formatCompactError,
  formatSkillDescription,
  isMcpExceptionStatus,
  isPluginExceptionStatus,
  mcpStatusMeta,
  pluginStatusMeta,
  skillIconTone,
} from "./pluginHelpers";

type InspectorTab = "overview" | "mcps" | "skills" | "rules" | "hooks";

function formatDrawerSkillTags(opts: {
  label?: string;
  base?: boolean;
  mode?: string;
  usable?: string;
  disableModelInvocation?: boolean;
}): string[] {
  const parts: string[] = [];
  if (opts.base) {
    if (opts.mode === "talk" && (opts.label || "").toLowerCase() !== "talk") {
      parts.push("Conversation");
    }
  } else if (!opts.disableModelInvocation) {
    const u = originalUsable(opts.usable);
    if (u === "yolo") parts.push("Auto");
    else if (u === "ask") parts.push("Ask");
    if (opts.mode === "talk") parts.push("Conversation");
  } else if (opts.mode === "talk") {
    parts.push("Conversation");
  }
  return parts;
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
  const [detailsOpen, setDetailsOpen] = createSignal(false);
  const [lastDisplayName, setLastDisplayName] = createSignal("");
  let varsEl: HTMLDivElement | undefined;

  const route = () => ui.pluginsRoute();
  const open = createMemo(() =>
    Boolean(route().pluginDir && !route().mcpServerId && !route().skillName && !route().skillStem),
  );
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

  createEffect(() => {
    if (!open()) return;
    const d = dir();
    if (!d) return;
    void scope();
    void workspacePath();
    setInnerTab(route().scrollToVariables ? "overview" : (route().pluginTab ?? "overview"));
    setExpandedItems({});
    setDetailsOpen(false);
  });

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
    if (open() && route().scrollToVariables && detail() && innerTab() === "overview" && varsEl) {
      requestAnimationFrame(() => {
        varsEl?.scrollIntoView({ behavior: "smooth", block: "nearest" });
      });
    }
  });

  const closeDrawer = () => {
    ui.setPluginsRoute((prev) => ({ tab: prev.tab }));
  };

  const enabled = () => {
    const sum = summary();
    if (sum) return p.isPluginEnabled(sum);
    return Boolean(detail()?.enabled);
  };

  const isBuiltin = () => Boolean(summary()?.isBuiltin ?? detail()?.isBuiltin);
  const effectiveScope = (): PluginScope => summary()?.scope ?? detail()?.scope ?? scope();
  const isWorkspace = () => effectiveScope() === "workspace";
  const effectiveWorkspacePath = () =>
    summary()?.workspacePath ?? detail()?.workspacePath ?? workspacePath();
  const displayName = () =>
    detail()?.displayName || summary()?.displayName || summary()?.name || dir();
  createEffect(() => {
    if (open()) {
      const name = displayName();
      if (name) setLastDisplayName(name);
    }
  });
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
    (detail()?.suggestedPrompts?.length
      ? detail()!.suggestedPrompts
      : summary()?.suggestedPrompts) ?? [];
  const findings = () => detail()?.findings ?? [];
  const variables = () => detail()?.variables ?? [];
  const keywords = () => detail()?.keywords ?? summary()?.keywords ?? [];

  const overviewAttentionTone = createMemo<"danger" | "warning" | null>(() => {
    if (status() === "error" || findings().some((f) => f.severity === "error")) return "danger";
    if (
      status() === "setup_needed" ||
      status() === "trust_required" ||
      status() === "reapproval_required" ||
      status() === "warning" ||
      variables().some((v) => !v.configured) ||
      findings().length > 0
    ) {
      return "warning";
    }
    return null;
  });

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

  const mcpCount = () => (detail() ? mcpServers().length : summary()?.counts.mcps ?? 0);
  const skillsCount = () => (detail() ? skills().length : summary()?.counts.skills ?? 0);
  const rulesCount = () => (detail() ? rules().length : summary()?.counts.rules ?? 0);
  const hooksCount = () => (detail() ? hooks().length : summary()?.counts.hooks ?? 0);

  const hasMcps = createMemo(() => mcpCount() > 0);
  const hasSkills = createMemo(() => skillsCount() > 0);
  const hasRules = createMemo(() => rulesCount() > 0);
  const hasHooks = createMemo(() => hooksCount() > 0);

  const showMcps = createMemo(() => hasMcps() || innerTab() === "mcps");
  const showSkills = createMemo(() => hasSkills() || innerTab() === "skills");
  const showRules = createMemo(() => hasRules() || innerTab() === "rules");
  const showHooks = createMemo(() => hasHooks() || innerTab() === "hooks");

  const tabItemsByKey: Record<InspectorTab, TabItem<InspectorTab>> = {
    overview: {
      value: "overview",
      get label() {
        return (
          <span class="inline-flex items-center gap-1.5">
            <span>Overview</span>
            <Show when={overviewAttentionTone()}>
              {(tone) => (
                <span
                  aria-hidden="true"
                  class={`size-1.5 rounded-full ${tone() === "danger" ? "bg-danger" : "bg-warning"}`}
                />
              )}
            </Show>
          </span>
        );
      },
    },
    mcps: {
      value: "mcps",
      get label() {
        return `MCP (${mcpCount()})`;
      },
    },
    skills: {
      value: "skills",
      get label() {
        return `Skills (${skillsCount()})`;
      },
    },
    rules: {
      value: "rules",
      get label() {
        return `Rules (${rulesCount()})`;
      },
    },
    hooks: {
      value: "hooks",
      get label() {
        return `Hooks (${hooksCount()})`;
      },
    },
  };

  const visibleTabs = createMemo(
    (): Array<TabItem<InspectorTab>> => {
      const items: Array<TabItem<InspectorTab>> = [tabItemsByKey.overview];
      if (showMcps()) items.push(tabItemsByKey.mcps);
      if (showSkills()) items.push(tabItemsByKey.skills);
      if (showRules()) items.push(tabItemsByKey.rules);
      if (showHooks()) items.push(tabItemsByKey.hooks);
      return items;
    },
    undefined,
    {
      equals: (a, b) => a.length === b.length && a.every((item, idx) => item === b[idx]),
    },
  );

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
      setInnerTab("overview");
      requestAnimationFrame(() => {
        varsEl?.scrollIntoView({ behavior: "smooth", block: "nearest" });
      });
      return;
    }
    void p.setPluginEnabled(sum.dir, sum.scope, next, sum.workspacePath);
  };

  const handleValidate = async () => {
    const d = summary()?.dir ?? dir();
    if (!d) return;
    setValidating(true);
    try {
      await p.validatePlugin(
        d,
        summary()?.scope ?? scope(),
        summary()?.workspacePath ?? workspacePath(),
      );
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
      if (!s.draftMode() || s.isHarnessAssistant?.()) s.startNewConversation();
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
      label={`Plugin details: ${displayName() || lastDisplayName() || "Plugin"}`}
      class="rc-inspector !w-full sm:!w-[36rem] lg:!w-[42rem]"
    >
      {/* Compact 2-band serene header */}
      <div class="rc-inspector-heading space-y-2.5">
        <div class="flex items-start gap-3 min-w-0">
          <InventoryIconTile
            logoUrl={logoUrl()}
            icon="iconoven:puzzle"
            tone={status() === "error" ? "danger" : enabled() ? "neutral" : "muted"}
            class="mt-0.5"
          />
          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="text-base font-medium text-fg [overflow-wrap:anywhere]">{displayName()}</h3>
              <Show when={version()}>
                <span class="font-mono text-2xs text-fg-muted">v{version()}</span>
              </Show>
              <Show when={isPluginExceptionStatus(status())}>
                <InventoryStatusPill tone={badge().tone}>{badge().label}</InventoryStatusPill>
              </Show>
            </div>
            <div class="mt-0.5 flex items-center gap-x-1.5 gap-y-0.5 flex-wrap text-xs text-fg-muted">
              <span>
                {isBuiltin() ? "Built-in" : isWorkspace() ? "Workspace" : "Global"}
              </span>
              <Show when={detail()?.author || summary()?.author}>
                <MetaDot />
                <span>{detail()?.author || summary()?.author}</span>
              </Show>
              <Show when={homepage()}>
                {(href) => (
                  <>
                    <MetaDot />
                    <a
                      href={href()}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="inline-flex items-center gap-1 text-fg-secondary hover:text-accent transition-colors"
                    >
                      <span>Homepage</span>
                      <Iconify icon="iconoven:external-link" size={10} />
                    </a>
                  </>
                )}
              </Show>
              <Show when={repository()}>
                {(href) => (
                  <>
                    <MetaDot />
                    <a
                      href={href()}
                      target="_blank"
                      rel="noopener noreferrer"
                      class="inline-flex items-center gap-1 text-fg-secondary hover:text-accent transition-colors"
                    >
                      <span>Repository</span>
                      <Iconify icon="iconoven:external-link" size={10} />
                    </a>
                  </>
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
              class="ui-dialog-close"
              aria-label="Close plugin details"
              data-rc-tip="Close"
            >
              <Iconify icon="iconoven:close" size={15} />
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
              data-rc-tip="Reload & validate"
            >
              <Iconify icon="iconoven:refresh" size={12} />
              <span>Reload</span>
            </Button>
          </div>
          <Show
            when={!isBuiltin() && !isWorkspace()}
            fallback={
              <Show when={isWorkspace()}>
                <span class="inline-flex items-center gap-1.5 text-2xs text-fg-muted">
                  <Iconify icon="iconoven:folder-stack" size={12} class="shrink-0" />
                  <span>.indirect/plugins/</span>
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
              <Iconify icon="iconoven:trash" size={12} />
              <span>Uninstall</span>
            </Button>
          </Show>
        </div>
      </div>

      {/* Tabs pinned directly under header — hide empty (0) tabs */}
      <div class="rc-inspector-tabs shrink-0" data-no-drag>
        <Tabs
          id="rc-plugin-detail-tabs"
          variant="line"
          label="Plugin inspector sections"
          value={innerTab()}
          onChange={setInnerTab}
          items={visibleTabs()}
        />
      </div>

      {/* Scrollable body */}
      <div class="rc-inspector-body space-y-4">
        <Show when={detailErr()}>
          <Alert tone="danger">{detailErr()}</Alert>
        </Show>

        <Show when={loading() && !detail()}>
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading plugin details…</span>
          </div>
        </Show>

        <TabPanel id="rc-plugin-detail-tabs" value="overview" active={innerTab()}>
          <div class="space-y-4">
            {/* Warm amber-rimmed workspace trust callout */}
            <Show when={status() === "trust_required" || status() === "reapproval_required"}>
              <div class="rc-trust-callout flex items-center justify-between gap-3 rounded-xl px-3.5 py-2.5">
                <div class="flex items-center gap-2.5 min-w-0">
                  <Iconify icon="iconoven:shield-alert" size={15} class="shrink-0 text-warning" />
                  <span class="text-xs text-fg-secondary">
                    {status() === "reapproval_required"
                      ? "Workspace files changed since last approval."
                      : "Trust this folder to enable MCP servers, JS skills, and hooks."}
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

            {/* Validation findings */}
            <Show when={findings().length > 0}>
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
                          {f.severity === "error"
                            ? "Error"
                            : f.severity === "warning"
                              ? "Warning"
                              : "Note"}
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
            </Show>

            {/* Description */}
            <Show when={detail()?.description || summary()?.description}>
              <p class="text-xs text-fg-secondary leading-relaxed">
                {detail()?.description || summary()?.description}
              </p>
            </Show>

            {/* Variables setup inside Overview */}
            <Show when={variables().length > 0}>
              <div ref={(el) => { varsEl = el; }}>
                <PluginVariablesForm
                  identity={detailKey()}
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

            {/* Suggested prompts inside Overview (tactile arrow reveal on hover) */}
            <Show when={suggestedPrompts().length > 0}>
              <div class="space-y-2">
                <h4 class="rc-section-strip-title">Suggested prompts</h4>
                <div class="flex flex-wrap gap-1.5">
                  <For each={suggestedPrompts()}>
                    {(prompt) => (
                      <button
                        type="button"
                        ref={press}
                        onClick={() => handleUseSuggestedPrompt(prompt)}
                        data-rc-tip="Fill prompt in chat"
                        class="group inline-flex items-center gap-1.5 rounded-lg border border-border bg-surface-subtle hover:bg-surface-muted hover:border-border-strong px-2.5 py-1.5 text-left text-xs text-fg-secondary hover:text-fg transition-colors cursor-pointer"
                      >
                        <Iconify icon="iconoven:sparkles" size={12} class="text-accent shrink-0" />
                        <span class="line-clamp-1">{prompt}</span>
                        <Iconify
                          icon="iconoven:arrow-right"
                          size={11}
                          class="text-fg-muted opacity-0 -translate-x-0.5 group-hover:opacity-100 group-hover:translate-x-0 transition-all shrink-0"
                        />
                      </button>
                    )}
                  </For>
                </div>
              </div>
            </Show>

            {/* README leads human-first ABOVE technical details */}
            <Show when={detail()?.readme}>
              {(md) => (
                <div class="border-t border-border pt-4">
                  <h5 class="rc-section-strip-title mb-2">README</h5>
                  <TarnavMarkdown embedded mode="compact" class="rc-inspector-prose">
                    {md()}
                  </TarnavMarkdown>
                </div>
              )}
            </Show>

            {/* Collapsible technical details below README */}
            <div class="rounded-xl border border-border-subtle bg-surface-subtle/40 overflow-hidden">
              <button
                type="button"
                onClick={() => setDetailsOpen((v) => !v)}
                aria-expanded={detailsOpen()}
                class="flex w-full items-center justify-between gap-2 px-3.5 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-subtle transition-colors cursor-pointer"
              >
                <span>Technical details</span>
                <Iconify
                  icon="iconoven:chevron-right"
                  size={13}
                  class={`text-fg-muted transition-transform ${detailsOpen() ? "rotate-90" : ""}`}
                />
              </button>
              <Collapse open={detailsOpen()}>
                <div class="rc-inspector-facts border-t border-border-subtle px-3.5 py-1 divide-y divide-border-subtle">
                  <div class="flex items-center justify-between gap-3 min-w-0">
                    <span>Identifier</span>
                    <span class="font-mono truncate">
                      {detail()?.name || summary()?.name || dir()}
                    </span>
                  </div>
                  <Show when={detail()?.license || summary()?.license}>
                    <div class="flex items-center justify-between gap-3 min-w-0">
                      <span>License</span>
                      <span class="font-mono truncate">
                        {detail()?.license || summary()?.license}
                      </span>
                    </div>
                  </Show>
                  <Show when={detail()?.installPath}>
                    {(path) => (
                      <div class="flex items-center justify-between gap-3 min-w-0">
                        <span>Install path</span>
                        <div class="flex min-w-0 flex-1 items-center justify-end gap-1.5">
                          <span
                            class="min-w-0 truncate font-mono"
                            data-rc-tip={path()}
                          >
                            {path()}
                          </span>
                          <CopyButton value={path()} size="xs" label="Copy install path" />
                        </div>
                      </div>
                    )}
                  </Show>
                  <Show when={detail()?.dataPath}>
                    {(path) => (
                      <div class="flex items-center justify-between gap-3 min-w-0">
                        <span>Plugin data</span>
                        <div class="flex min-w-0 flex-1 items-center justify-end gap-1.5">
                          <span
                            class="min-w-0 truncate font-mono"
                            data-rc-tip={path()}
                          >
                            {path()}
                          </span>
                          <CopyButton value={path()} size="xs" label="Copy plugin data path" />
                        </div>
                      </div>
                    )}
                  </Show>
                  <Show when={keywords().length > 0}>
                    <div class="flex items-center justify-between gap-3 min-w-0">
                      <span>Keywords</span>
                      <span class="min-w-0 truncate">
                        {keywords().join(", ")}
                      </span>
                    </div>
                  </Show>
                </div>
              </Collapse>
            </div>
          </div>
        </TabPanel>

        <TabPanel id="rc-plugin-detail-tabs" value="mcps" active={innerTab()}>
          <Show
            when={mcpServers().length > 0}
            fallback={
              <p class="py-8 text-center text-xs text-fg-muted">
                This plugin does not declare any MCP servers.
              </p>
            }
          >
            <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
              <For each={mcpServers()}>
                {(srv) => (
                  <div class="flex items-center justify-between gap-3 px-3.5 py-3 hover:bg-surface-subtle/70 transition-colors">
                    <button
                      type="button"
                      onClick={() => drillIntoMcpServer(srv.serverId)}
                      class="flex items-center gap-3 min-w-0 flex-1 text-left cursor-pointer group"
                    >
                      <InventoryIconTile
                        icon={srv.transport === "streamable-http" ? "iconoven:globe" : "iconoven:terminal"}
                        tone={
                          srv.status === "error"
                            ? "danger"
                            : !srv.enabled
                              ? "muted"
                              : srv.transport === "streamable-http"
                                ? "sky"
                                : "neutral"
                        }
                      />
                      <div class="min-w-0 flex-1">
                        <div class="flex items-center gap-x-1.5 gap-y-0.5 flex-wrap">
                          <span class="font-mono text-xs font-medium text-fg group-hover:text-accent transition-colors">
                            {srv.serverKey || srv.serverId}
                          </span>
                          <Show
                            when={srv.status !== "initializing"}
                            fallback={
                              <span class="inline-flex items-center text-2xs text-info">
                                <RadialSpokeSpinner size={10} class="text-info mr-1" />
                                <span>Connecting</span>
                              </span>
                            }
                          >
                            <Show when={srv.status === "connected"}>
                              <ConnectedBeacon />
                            </Show>
                            <Show when={isMcpExceptionStatus(srv.status)}>
                              <InventoryStatusPill tone={mcpStatusMeta(srv.status).tone}>
                                {mcpStatusMeta(srv.status).label}
                              </InventoryStatusPill>
                            </Show>
                            <Show when={srv.status === "idle"}>
                              <span class="inline-flex" data-rc-tip={mcpStatusMeta(srv.status).tip}>
                                <InventoryStatus tone={mcpStatusMeta(srv.status).tone}>
                                  {mcpStatusMeta(srv.status).label}
                                </InventoryStatus>
                              </span>
                            </Show>
                          </Show>
                          <Show when={srv.status === "connected" || srv.toolCount > 0}>
                            <MetaDot />
                            <span class="text-2xs text-fg-muted tabular-nums">
                              {srv.toolCount} {srv.toolCount === 1 ? "tool" : "tools"}
                            </span>
                          </Show>
                        </div>
                        <Show when={srv.lastError}>
                          <p
                            class="mt-0.5 truncate text-xs text-danger"
                            data-rc-tip={srv.lastError}
                          >
                            {formatCompactError(srv.lastError)}
                          </p>
                        </Show>
                      </div>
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
                        <Iconify icon="iconoven:chevron-right" size={14} />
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
              <p class="py-8 text-center text-xs text-fg-muted">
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
                      const busy = () =>
                        p.isPluginSkillsBusy(pluginDir()) ||
                        toggleableSkills().some((sk) => p.isSkillToggling(sk.name));
                      const liveSkills = () => p.skills();
                      const enabledCount = () =>
                        toggleableSkills().filter((sk) => {
                          const live = liveSkills()[sk.name];
                          return live ? p.isSkillSavedEnabled(live) : !sk.skillDisabled;
                        }).length;
                      const allOn = () => enabledCount() === toggleableSkills().length;
                      const noneOn = () => enabledCount() === 0;
                      return (
                        <div class="flex items-center justify-between gap-2">
                          <span class="text-2xs text-fg-muted tabular-nums">
                            {enabledCount()}/{toggleableSkills().length} active
                          </span>
                          <div class="flex items-center gap-1.5">
                            <Show when={!allOn()}>
                              <Button
                                variant="secondary"
                                size="xs"
                                disabled={!props.hostOnline() || busy()}
                                onClick={() => void p.setPluginSkillsEnabledAll(pluginDir(), true)}
                              >
                                Enable all
                              </Button>
                            </Show>
                            <Show when={!noneOn()}>
                              <Button
                                variant="secondary"
                                size="xs"
                                disabled={!props.hostOnline() || busy()}
                                onClick={() => void p.setPluginSkillsEnabledAll(pluginDir(), false)}
                              >
                                Disable all
                              </Button>
                            </Show>
                          </div>
                        </div>
                      );
                    })()}
                  </Show>
                );
              })()}

              <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={skills()}>
                  {(sk) => {
                    const key = `skill:${sk.name}`;
                    const isOpen = () => Boolean(expandedItems()[key]);
                    const liveSkill = () => p.skills()[sk.name];
                    const savedOn = () => {
                      const live = liveSkill();
                      if (live) return p.isSkillSavedEnabled(live);
                      return !sk.skillDisabled;
                    };
                    const effectiveOn = () => enabled() && savedOn();
                    const isBase = () => Boolean(sk.base ?? liveSkill()?.base);
                    const skillLabel = () =>
                      formatSkillLabel(
                        sk.name,
                        { displayName: sk.displayName ?? liveSkill()?.displayName, base: isBase() },
                        true,
                      );
                    const tags = () =>
                      formatDrawerSkillTags({
                        label: skillLabel(),
                        base: isBase(),
                        mode: liveSkill()?.mode,
                        usable: sk.usable ?? liveSkill()?.usable,
                        disableModelInvocation: sk.disableModelInvocation,
                      });
                    const desc = () =>
                      formatSkillDescription({ name: sk.name, description: sk.description || "" });
                    const pausedTip = () =>
                      !enabled()
                        ? savedOn()
                          ? "Paused while plugin is disabled — saved as enabled"
                          : "Enable parent plugin to change"
                        : undefined;
                    return (
                      <div>
                        <div class="flex items-center justify-between gap-3 px-3.5 py-3 hover:bg-surface-subtle/70 transition-colors">
                          <button
                            type="button"
                            onClick={() => toggleExpand(key)}
                            aria-expanded={isOpen()}
                            data-rc-tip={sk.name}
                            class="flex min-w-0 flex-1 items-center gap-3 text-left cursor-pointer"
                          >
                            <InventoryIconTile
                              tone={skillIconTone(
                                { name: sk.name, base: isBase(), mode: liveSkill()?.mode },
                                effectiveOn(),
                              )}
                            >
                              <SkillIcon
                                icon={sk.icon ?? liveSkill()?.icon}
                                isBase={isBase()}
                                size={15}
                              />
                            </InventoryIconTile>
                            <div class="min-w-0 flex-1">
                              <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                                <span class="text-sm font-medium text-fg truncate">
                                  {skillLabel()}
                                </span>
                                <Show when={isBase()}>
                                  <span class="inline-flex items-center rounded-md bg-accent-subtle px-1.5 py-0.5 text-2xs font-medium leading-none text-accent">
                                    Base
                                  </span>
                                </Show>
                                <For each={tags()}>
                                  {(part) => (
                                    <>
                                      <MetaDot />
                                      <span class="text-2xs text-fg-muted">{part}</span>
                                    </>
                                  )}
                                </For>
                              </div>
                              <Show when={desc()}>
                                <p class="mt-0.5 text-xs text-fg-secondary truncate">
                                  {desc()}
                                </p>
                              </Show>
                            </div>
                          </button>
                          <div class="flex items-center gap-1 shrink-0">
                            <Show when={!isWorkspace() && sk.canDisable !== false}>
                              <span
                                class="inline-flex items-center pl-1"
                                data-rc-tip={pausedTip()}
                              >
                                <Switch
                                  checked={effectiveOn()}
                                  disabled={
                                    !props.hostOnline() ||
                                    !enabled() ||
                                    p.isPluginSkillsBusy(summary()?.dir ?? dir()) ||
                                    p.isSkillToggling(sk.name)
                                  }
                                  class={!enabled() ? "rc-switch-paused" : undefined}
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
                                <Iconify icon="iconoven:chevron-right" size={14} />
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
              <p class="py-8 text-center text-xs text-fg-muted">
                This plugin does not include any rules.
              </p>
            }
          >
            <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
              <For each={rules()}>
                {(r) => {
                  const key = `rule:${r.file}`;
                  const isOpen = () => Boolean(expandedItems()[key]);
                  const kb = () =>
                    typeof r.bytes === "number" ? `${(r.bytes / 1024).toFixed(1)} KB` : "";
                  return (
                    <div>
                      <button
                        type="button"
                        onClick={() => toggleExpand(key)}
                        aria-expanded={isOpen()}
                        class="flex w-full items-start justify-between gap-2 px-3.5 py-2.5 text-left hover:bg-surface-subtle/70 transition-colors cursor-pointer"
                      >
                        <div class="min-w-0 flex-1 space-y-0.5">
                          <div class="flex items-center gap-1.5 flex-wrap">
                            <span class="font-mono text-xs font-medium text-fg">{r.file}</span>
                            <MetaDot />
                            <span class="font-mono text-2xs text-fg-muted">
                              {r.trigger || "always_on"}
                            </span>
                            <Show when={kb()}>
                              <MetaDot />
                              <span
                                class={`font-mono text-2xs tabular-nums ${
                                  (r.bytes ?? 0) > 24_000 ? "text-warning" : "text-fg-muted"
                                }`}
                              >
                                {kb()}
                              </span>
                            </Show>
                          </div>
                          <Show when={r.description}>
                            <p class="text-xs text-fg-secondary truncate">{r.description}</p>
                          </Show>
                        </div>
                        <Show when={r.content}>
                          <Iconify
                            icon="iconoven:chevron-right"
                            size={13}
                            class={`mt-1 shrink-0 text-fg-muted transition-transform ${
                              isOpen() ? "rotate-90" : ""
                            }`}
                          />
                        </Show>
                      </button>
                      <Show when={r.content}>
                        <Collapse open={isOpen()}>
                          <div class="border-t border-border-subtle bg-surface-subtle px-3.5 py-2.5">
                            <TarnavMarkdown embedded mode="compact" class="rc-inspector-prose">
                              {r.content!}
                            </TarnavMarkdown>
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
              <p class="py-8 text-center text-xs text-fg-muted">
                This plugin does not declare any lifecycle hooks.
              </p>
            }
          >
            <div class="space-y-2.5">
              <div class="rounded-xl border border-border-subtle bg-surface-subtle/50 px-3.5 py-2 text-2xs text-fg-secondary">
                Lifecycle hooks declared in hooks.json are validated and hash-pinned for workspace trust.
              </div>
              <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden">
                <For each={hooks()}>
                  {(hk) => (
                    <div class="px-3.5 py-2.5 space-y-1 text-xs">
                      <div class="flex items-center gap-2 flex-wrap">
                        <span class="font-mono font-medium text-fg">{hk.event}</span>
                        <Show when={hk.matcher}>
                          <code class="font-mono text-2xs text-fg-secondary">
                            /{hk.matcher}/
                          </code>
                        </Show>
                        <Show when={hk.timeout}>
                          <span class="font-mono text-2xs text-fg-muted tabular-nums">
                            {hk.timeout}s timeout
                          </span>
                        </Show>
                      </div>
                      <p class="font-mono text-2xs text-fg-muted truncate" data-rc-tip={hk.command}>
                        {hk.command}
                      </p>
                    </div>
                  )}
                </For>
              </div>
            </div>
          </Show>
        </TabPanel>
      </div>
    </Drawer>
  );
}
