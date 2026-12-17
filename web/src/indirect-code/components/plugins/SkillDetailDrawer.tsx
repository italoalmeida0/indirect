import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { InventoryStatus } from "./Inventory";
import { Alert, Badge, Spinner, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { ConfirmButton, Drawer } from "../../../ds/components/overlay";
import { CopyButton, TabPanel, Tabs } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginScope, SkillDetail } from "../../types";
import { formatSkillLabel, originalUsable } from "../../utils/modeSkills";
import { CodeBlock } from "../CodeBlock";
import { SkillIcon } from "../SkillIcon";
import { findParentPlugin, findProjectForWorkspace } from "./pluginHelpers";

type SkillDrawerTab = "overview" | "permissions" | "source";

function formatPolicyLabel(usable?: string): string {
  const u = originalUsable(usable);
  if (u === "yolo") return "Always (auto)";
  if (u === "ask") return "Ask before loading";
  if (u === "never") return "Template only";
  return "Manual only";
}

function formatPermEntry(val: unknown): { policy: string; args: Array<[string, string]> } {
  if (typeof val === "string") {
    return { policy: val, args: [] };
  }
  if (val && typeof val === "object") {
    const rec = val as Record<string, unknown>;
    const policy = typeof rec.policy === "string" ? rec.policy : "inherit";
    const argsObj =
      rec.args && typeof rec.args === "object" ? (rec.args as Record<string, unknown>) : {};
    const args: Array<[string, string]> = Object.entries(argsObj).map(([k, v]) => [k, String(v)]);
    return { policy, args };
  }
  return { policy: String(val ?? "inherit"), args: [] };
}

export function SkillDetailDrawer(props: { hostOnline: () => boolean }) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [innerTab, setInnerTab] = createSignal<SkillDrawerTab>("overview");
  const [trustBusy, setTrustBusy] = createSignal(false);
  const route = () => ui.pluginsRoute();
  const skillName = () => route().skillName || "";
  const skillStem = () => route().skillStem || "";
  const open = () => Boolean(skillName() || skillStem());
  const backToPlugin = () => route().backToPlugin;

  const summary = createMemo(() => {
    const name = skillName();
    if (name) return p.skills()[name] ?? null;
    const stem = skillStem();
    if (stem) {
      return (
        Object.values(p.skills()).find(
          (sk) => sk.source !== "plugin" && (sk.stem === stem || sk.name === stem),
        ) ?? null
      );
    }
    return null;
  });

  const detailKey = () =>
    skillName() ? `name:${skillName()}` : skillStem() ? `stem:${skillStem()}` : "";
  const detail = (): SkillDetail | null => {
    const k = detailKey();
    return k ? p.skillDetails()[k] ?? null : null;
  };
  const loading = () => Boolean(detailKey() && p.skillDetailLoading()[detailKey()]);
  const detailErr = () => (detailKey() ? p.skillDetailErrors()[detailKey()] ?? "" : "");

  createEffect(() => {
    if (!open()) return;
    void skillName();
    void skillStem();
    setInnerTab("overview");
  });

  createEffect(() => {
    if (!open() || !props.hostOnline()) return;
    const name = skillName();
    const stem = skillStem();
    if (!name && !stem) return;
    void p.fetchSkillDetail({ ...(name ? { name } : {}), ...(stem ? { stem } : {}) }, true);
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
      pluginTab: "skills",
      pluginScope: back.scope,
      pluginWorkspacePath: back.workspacePath,
    }));
  };

  const resolvedName = () => detail()?.name || summary()?.name || skillName() || skillStem();
  const resolvedStem = () => detail()?.stem || summary()?.stem || skillStem() || resolvedName();
  const resolvedSource = () => detail()?.source ?? summary()?.source;
  const isBuiltin = () => resolvedSource() === "builtin";
  const isPlugin = () => resolvedSource() === "plugin";
  const isBase = () => Boolean(detail()?.base ?? summary()?.base);
  const resolvedIcon = () => detail()?.icon ?? summary()?.icon;
  const resolvedMode = () => detail()?.mode ?? summary()?.mode ?? "";
  const resolvedDisplay = () =>
    formatSkillLabel(
      resolvedName(),
      {
        displayName: detail()?.displayName ?? summary()?.displayName,
        base: isBase(),
      },
      true,
    );
  const canDisable = () => {
    if (isBuiltin() || detail()?.scope === "workspace" || summary()?.scope === "workspace") return false;
    const explicit = detail()?.canDisable ?? summary()?.canDisable;
    if (explicit !== undefined) return explicit;
    return resolvedSource() === "global" || resolvedSource() === "plugin";
  };
  const editable = () => {
    if (isBuiltin() || isPlugin()) return false;
    const explicit = detail()?.editable ?? summary()?.editable;
    if (explicit !== undefined) return explicit;
    return resolvedSource() === "global";
  };
  const deletable = () => {
    if (isBuiltin() || isPlugin()) return false;
    const explicit = detail()?.deletable ?? summary()?.deletable;
    if (explicit !== undefined) return explicit;
    return resolvedSource() === "global";
  };

  const parentPlugin = createMemo(() => {
    const pluginDir = detail()?.pluginDir ?? summary()?.pluginDir;
    if (!pluginDir) return null;
    const wsPath = detail()?.workspacePath ?? summary()?.workspacePath;
    return findParentPlugin(p.plugins(), { pluginDir, workspacePath: wsPath }) ?? null;
  });

  const parentEnabled = () => {
    if (!isPlugin()) return true;
    const pl = parentPlugin();
    if (pl) return p.isPluginEnabled(pl);
    const explicit = detail()?.parentEnabled ?? summary()?.parentEnabled;
    return explicit !== false;
  };

  const savedEnabled = () => {
    const sum = summary();
    if (sum) return p.isSkillSavedEnabled(sum);
    const d = detail();
    if (!d) return true;
    return d.source === "plugin" ? !d.skillDisabled : d.enabled;
  };

  const effectiveEnabled = () => {
    if (isBuiltin()) return true;
    if (isPlugin() && !parentEnabled()) return false;
    return savedEnabled();
  };

  const openParentPlugin = (scrollToVariables = false) => {
    const pl = parentPlugin();
    const dir = pl?.dir ?? detail()?.pluginDir ?? summary()?.pluginDir;
    if (!dir) return;
    const scope: PluginScope =
      pl?.scope ??
      detail()?.scope ??
      summary()?.scope ??
      (detail()?.workspacePath ? "workspace" : "global");
    ui.setPluginsRoute((prev) => ({
      tab: prev.tab,
      pluginDir: dir,
      pluginScope: scope,
      pluginWorkspacePath: pl?.workspacePath ?? detail()?.workspacePath ?? summary()?.workspacePath,
      scrollToVariables,
    }));
  };

  const handleTrustParentWorkspace = async () => {
    const pl = parentPlugin();
    const wsPath = pl?.workspacePath ?? detail()?.workspacePath ?? summary()?.workspacePath;
    const projs = s.projects?.() ?? [];
    const proj = findProjectForWorkspace(projs, wsPath, pl?.projectId);
    const targetPath = proj?.path || wsPath;
    if (!targetPath && !proj?.id) return;
    if (trustBusy()) return;
    setTrustBusy(true);
    try {
      await p.setWorkspaceTrust({
        ...(proj?.id ? { projectId: proj.id } : {}),
        ...(targetPath ? { path: targetPath } : {}),
        trusted: true,
      });
    } finally {
      setTrustBusy(false);
    }
  };

  const permissionRows = createMemo(() => {
    const perms = detail()?.permissions;
    if (!perms || typeof perms !== "object") return [];
    return Object.entries(perms)
      .map(([tool, val]) => ({ tool, ...formatPermEntry(val) }))
      .sort((a, b) => a.tool.localeCompare(b.tool));
  });

  return (
    <Drawer
      open={open()}
      onClose={() => (backToPlugin() ? goBackToPlugin() : closeDrawer())}
      side="right"
      label={`Skill details: ${resolvedDisplay()}`}
      class="rc-inspector !w-full sm:!w-[36rem] lg:!w-[42rem]"
    >
      {/* Compact serene header */}
      <div class="rc-inspector-heading space-y-2.5">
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

        <div class="flex items-start gap-3 min-w-0">
          <div class="flex size-7 mt-0.5 shrink-0 items-center justify-center">
            <SkillIcon
              icon={resolvedIcon()}
              isBase={isBase()}
              size={18}
              class={effectiveEnabled() ? "text-accent" : "text-fg-muted"}
            />
          </div>

          <div class="min-w-0 flex-1">
            <div class="flex items-center gap-2 flex-wrap">
              <h3 class="text-base font-medium text-fg [overflow-wrap:anywhere]">
                {resolvedDisplay()}
              </h3>
              <Show when={isBase()}>
                <span class="text-2xs text-accent">Base</span>
              </Show>
              <Show
                when={!detail()?.loadError}
                fallback={<InventoryStatus tone="danger">Load error</InventoryStatus>}
              >
                <InventoryStatus
                  tone={
                    effectiveEnabled()
                      ? "success"
                      : isPlugin() && !parentEnabled()
                        ? "warning"
                        : "neutral"
                  }
                >
                  {effectiveEnabled()
                    ? "Enabled"
                    : isPlugin() && !parentEnabled()
                      ? "Parent disabled"
                      : "Disabled"}
                </InventoryStatus>
              </Show>
            </div>
            <div class="mt-0.5 flex items-center gap-x-1.5 gap-y-0.5 flex-wrap text-xs text-fg-muted">
              <span class="font-mono truncate max-w-52" data-rc-tip={resolvedName()}>
                {resolvedName()}
              </span>
              <span>·</span>
              <span>
                {isBuiltin()
                  ? "Built-in · Always enabled"
                  : isPlugin()
                    ? parentPlugin()?.displayName ||
                      detail()?.pluginDisplayName ||
                      summary()?.pluginDisplayName ||
                      detail()?.pluginName ||
                      summary()?.pluginName ||
                      detail()?.pluginDir ||
                      "Plugin"
                    : resolvedSource()
                      ? "Custom"
                      : "Loading…"}
              </span>
              <Show when={resolvedMode()}>
                <span>· {resolvedMode() === "talk" ? "Talk" : "Agentic"}</span>
              </Show>
            </div>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <Show when={canDisable() && !detail()?.loadError}>
              <span
                class="inline-flex items-center"
                data-rc-tip={
                  isPlugin() && !parentEnabled() ? "Enable parent plugin to change" : undefined
                }
              >
                <Switch
                  checked={savedEnabled()}
                  disabled={
                    !props.hostOnline() ||
                    p.isSkillToggling(resolvedName()) ||
                    (isPlugin() &&
                      p.isPluginSkillsBusy(detail()?.pluginDir ?? summary()?.pluginDir ?? "")) ||
                    (isPlugin() && !parentEnabled())
                  }
                  ariaLabel={`Toggle skill ${resolvedDisplay()}`}
                  onChange={(next) => void p.setSkillEnabled(resolvedName(), next)}
                />
              </span>
            </Show>
            <button
              type="button"
              onClick={closeDrawer}
              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
              aria-label="Close skill details"
            >
              <Iconify icon="lucide:x" size={15} />
            </button>
          </div>
        </div>

        {/* Calm action strip */}
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-1 flex-wrap">
            <Show when={editable()}>
              <Button
                variant="ghost"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() =>
                  p.openEditSkillModal({
                    mode: detail()?.loadError ? "fix" : "edit",
                    name: detail()?.loadError ? undefined : resolvedName(),
                    stem: resolvedStem(),
                  })
                }
              >
                <Iconify icon="lucide:pencil" size={12} />
                <span>{detail()?.loadError ? "Fix" : "Edit"}</span>
              </Button>
            </Show>

            <Show when={isPlugin()}>
              <Button variant="ghost" size="xs" onClick={() => openParentPlugin(false)}>
                <Iconify icon="lucide:puzzle" size={12} />
                <span>Open plugin</span>
              </Button>
            </Show>

            <Show when={!detail()?.loadError}>
              <Button
                variant="ghost"
                size="xs"
                disabled={!props.hostOnline()}
                onClick={() =>
                  p.openEditSkillModal({
                    mode: "duplicate",
                    name: resolvedName(),
                    stem: resolvedStem(),
                  })
                }
              >
                <Iconify icon="lucide:copy" size={12} />
                <span>{isBuiltin() || isPlugin() ? "Customize copy" : "Duplicate"}</span>
              </Button>
            </Show>
          </div>

          <Show
            when={deletable()}
            fallback={
              <Show when={isBuiltin()}>
                <span class="text-2xs text-fg-muted">Read-only</span>
              </Show>
            }
          >
            <ConfirmButton
              label="Delete"
              question={`Delete ${resolvedDisplay()}?`}
              confirmLabel="Delete"
              size="xs"
              disabled={!props.hostOnline()}
              onConfirm={async () => {
                const ok = await p.deleteSkill({
                  name: detail()?.loadError ? undefined : resolvedName(),
                  stem: resolvedStem(),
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
          id="rc-skill-detail-tabs"
          variant="line"
          label="Skill inspector sections"
          value={innerTab()}
          onChange={setInnerTab}
          items={[
            { value: "overview" as const, label: "Overview" },
            {
              value: "permissions" as const,
              label: `Permissions (${permissionRows().length})`,
            },
            { value: "source" as const, label: "Source (.js)" },
          ]}
        />
      </div>

      {/* Scrollable body */}
      <div class="rc-inspector-body space-y-4">
        <Show when={detailErr()}>
          <Alert tone="danger">{detailErr()}</Alert>
        </Show>

        <Show when={detail()?.loadError}>
          {(err) => (
            <Alert tone="danger" title="Skill file failed to load">
              <p class="font-mono text-2xs [overflow-wrap:anywhere]">{err()}</p>
            </Alert>
          )}
        </Show>

        <Show when={isPlugin() && !parentEnabled()}>
          <div class="flex items-center justify-between gap-3 rounded-xl border border-border-subtle bg-surface-subtle/50 px-3.5 py-2.5">
            <div class="flex items-center gap-2 min-w-0">
              <span class="size-1.5 shrink-0 rounded-full bg-warning" aria-hidden="true" />
              <span class="text-xs text-fg-secondary">
                Parent plugin is disabled — this skill is inactive.
              </span>
            </div>
            {(() => {
              const pl = parentPlugin();
              if (!pl) return undefined;
              if (pl.status === "setup_needed") {
                return (
                  <Button
                    variant="secondary"
                    size="xs"
                    disabled={!props.hostOnline()}
                    onClick={() => openParentPlugin(true)}
                    class="shrink-0"
                  >
                    Configure
                  </Button>
                );
              }
              if (pl.status === "trust_required" || pl.status === "reapproval_required") {
                return (
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={trustBusy()}
                    disabled={!props.hostOnline()}
                    onClick={() => void handleTrustParentWorkspace()}
                    class="shrink-0"
                  >
                    {pl.status === "reapproval_required" ? "Re-approve" : "Trust folder"}
                  </Button>
                );
              }
              return (
                <Button
                  variant="secondary"
                  size="xs"
                  disabled={!props.hostOnline() || p.isPluginToggling(pl)}
                  onClick={() => {
                    void p.setPluginEnabled(pl.dir, pl.scope, true, pl.workspacePath);
                  }}
                  class="shrink-0"
                >
                  Enable plugin
                </Button>
              );
            })()}
          </div>
        </Show>

        <Show when={loading() && !detail()}>
          <div class="flex items-center justify-center gap-2 py-12 text-xs text-fg-muted">
            <Spinner class="w-4 h-4 text-accent" />
            <span>Loading skill details…</span>
          </div>
        </Show>

        <TabPanel id="rc-skill-detail-tabs" value="overview" active={innerTab()}>
          <div class="space-y-4">
            <Show when={detail()?.description || summary()?.description}>
              <p class="text-xs text-fg-secondary leading-relaxed">
                {detail()?.description || summary()?.description}
              </p>
            </Show>

            <div class="rc-inspector-facts divide-y divide-border-subtle text-xs">
              <div class="flex items-center justify-between gap-3 min-w-0">
                <span class="text-fg-muted">Identifier</span>
                <div class="flex min-w-0 flex-1 items-center justify-end gap-1">
                  <span class="min-w-0 truncate font-mono text-fg" data-rc-tip={resolvedName()}>
                    {resolvedName()}
                  </span>
                  <CopyButton value={resolvedName()} size="xs" label="Copy skill identifier" />
                </div>
              </div>
              <Show when={detail()?.file}>
                {(file) => (
                  <div class="flex items-center justify-between gap-3 min-w-0">
                    <span class="text-fg-muted">Module file</span>
                    <div class="flex min-w-0 flex-1 items-center justify-end gap-1">
                      <span
                        class="min-w-0 truncate font-mono text-2xs text-fg-secondary"
                        data-rc-tip={file()}
                      >
                        {file()}
                      </span>
                      <CopyButton value={file()} size="xs" label="Copy module path" />
                    </div>
                  </div>
                )}
              </Show>
              <div class="flex items-center justify-between gap-3">
                <span class="text-fg-muted">Type</span>
                <span class="text-fg">
                  {isBase() ? "Base mode" : "Add-on"}
                </span>
              </div>
              <div class="flex items-center justify-between gap-3">
                <span class="text-fg-muted">Session mode</span>
                <span class="text-fg">
                  {resolvedMode() === "talk"
                    ? "Talk"
                    : resolvedMode() === "agentic"
                      ? "Agentic"
                      : "Any mode"}
                </span>
              </div>
              <div class="flex items-center justify-between gap-3">
                <span class="text-fg-muted">Activation</span>
                <span class="text-fg">
                  {formatPolicyLabel(detail()?.usable ?? summary()?.usable)}
                </span>
              </div>
              <Show when={detail()?.approvalMode || summary()?.approvalMode}>
                <div class="flex items-center justify-between gap-3">
                  <span class="text-fg-muted">Approval mode</span>
                  <span class="font-mono text-fg">
                    {detail()?.approvalMode || summary()?.approvalMode}
                  </span>
                </div>
              </Show>
              <Show when={resolvedIcon()}>
                {(ic) => (
                  <div class="flex items-center justify-between gap-3">
                    <span class="text-fg-muted">Icon</span>
                    <span class="inline-flex items-center gap-1.5 font-mono text-2xs text-fg-secondary">
                      <SkillIcon icon={ic()} isBase={isBase()} size={13} class="text-accent" />
                      <span>{ic()}</span>
                    </span>
                  </div>
                )}
              </Show>
              <Show when={(detail()?.imports?.length ?? 0) > 0}>
                <div class="flex items-center justify-between gap-3 min-w-0">
                  <span class="text-fg-muted">Imports</span>
                  <span class="min-w-0 truncate font-mono text-2xs text-fg-secondary">
                    {(detail()?.imports ?? []).map((imp) => `skill:${imp}`).join(", ")}
                  </span>
                </div>
              </Show>
              <Show when={(detail()?.requires?.length ?? summary()?.requires?.length ?? 0) > 0}>
                <div class="flex items-center justify-between gap-3 min-w-0">
                  <span class="text-fg-muted">Requires (all)</span>
                  <span class="min-w-0 truncate font-mono text-2xs text-fg-secondary">
                    {(detail()?.requires ?? summary()?.requires ?? []).join(", ")}
                  </span>
                </div>
              </Show>
              <Show
                when={(detail()?.requiresAny?.length ?? summary()?.requiresAny?.length ?? 0) > 0}
              >
                <div class="flex items-center justify-between gap-3 min-w-0">
                  <span class="text-fg-muted">Requires (any)</span>
                  <span class="min-w-0 truncate font-mono text-2xs text-fg-secondary">
                    {(detail()?.requiresAny ?? summary()?.requiresAny ?? []).join(", ")}
                  </span>
                </div>
              </Show>
              <Show when={(detail()?.provides?.length ?? summary()?.provides?.length ?? 0) > 0}>
                <div class="flex items-center justify-between gap-3 min-w-0">
                  <span class="text-fg-muted">Provides</span>
                  <span class="min-w-0 truncate font-mono text-2xs text-fg-secondary">
                    {(detail()?.provides ?? summary()?.provides ?? []).join(", ")}
                  </span>
                </div>
              </Show>
            </div>

            <Show when={detail()?.body}>
              {(body) => (
                <div class="rounded-xl border border-border bg-surface overflow-hidden">
                  <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle/60 px-3.5 py-2">
                    <span class="text-xs font-medium text-fg">Prompt instructions</span>
                    <CopyButton value={body} size="xs" label="Copy instructions" />
                  </div>
                  <CodeBlock text={body()} plain wrap maxH="max-h-72" />
                </div>
              )}
            </Show>
          </div>
        </TabPanel>

        <TabPanel id="rc-skill-detail-tabs" value="permissions" active={innerTab()}>
          <Show
            when={permissionRows().length > 0}
            fallback={
              <p class="py-8 text-center text-xs text-fg-muted">
                This skill does not declare explicit tool permissions.
              </p>
            }
          >
            <div class="rounded-xl border border-border bg-surface divide-y divide-border-subtle overflow-hidden text-xs">
              <For each={permissionRows()}>
                {(row) => (
                  <div class="px-3.5 py-2.5 space-y-1">
                    <div class="flex items-center justify-between gap-2">
                      <span class="font-mono text-fg">{row.tool}</span>
                      <Badge
                        size="sm"
                        tone={
                          row.policy === "deny"
                            ? "danger"
                            : row.policy === "yolo"
                              ? "warning"
                              : row.policy === "ask"
                                ? "info"
                                : "neutral"
                        }
                      >
                        {row.policy}
                      </Badge>
                    </div>
                    <Show when={row.args.length > 0}>
                      <div class="flex items-center gap-1.5 flex-wrap pt-0.5">
                        <For each={row.args}>
                          {([argName, argPolicy]) => (
                            <span class="font-mono text-2xs text-fg-muted">
                              {argName}: {argPolicy}
                            </span>
                          )}
                        </For>
                      </div>
                    </Show>
                  </div>
                )}
              </For>
            </div>
          </Show>
        </TabPanel>

        <TabPanel id="rc-skill-detail-tabs" value="source" active={innerTab()}>
          <Show
            when={detail()?.sourceCode}
            fallback={
              <p class="py-8 text-center text-xs text-fg-muted">
                {loading() ? "Loading module source…" : "Module source unavailable."}
              </p>
            }
          >
            {(src) => (
              <div class="rounded-xl border border-border bg-surface overflow-hidden">
                <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle/60 px-3.5 py-2">
                  <span class="font-mono text-2xs text-fg-muted truncate">
                    {detail()?.file || `${resolvedStem()}.js`}
                  </span>
                  <CopyButton value={src} size="xs" label="Copy skill source" />
                </div>
                <CodeBlock text={src()} language="javascript" wrap={false} maxH="max-h-[28rem]" />
              </div>
            )}
          </Show>
        </TabPanel>
      </div>
    </Drawer>
  );
}
