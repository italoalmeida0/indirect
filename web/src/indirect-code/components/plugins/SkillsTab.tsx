import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Badge, EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { ConfirmButton } from "../../../ds/components/overlay";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession, useUI } from "../../ctx";
import type { PluginScope, PluginSummary, SkillConfig } from "../../types";
import {
  compareSkillsByOrder,
  formatSkillLabel,
  isGatedSkill,
  originalUsable,
} from "../../utils/modeSkills";
import { SkillIcon } from "../SkillIcon";
import {
  findParentPlugin,
  findProjectForWorkspace,
  pluginStatusMeta,
  workspaceDisplayName,
} from "./pluginHelpers";

type SkillTypeFilter = "all" | "base" | "addon";
type SkillSourceFilter = "all" | "global" | "plugin" | "builtin";

interface PluginSkillGroup {
  key: string;
  pluginDir: string;
  plugin?: PluginSummary;
  displayName: string;
  scope: PluginScope;
  workspacePath?: string;
  parentEnabled: boolean;
  skills: SkillConfig[];
  allToggleableSkills: SkillConfig[];
}

function formatPolicyBadge(sk: SkillConfig): string {
  if (sk.base) return "";
  const u = originalUsable(sk.usable);
  if (u === "yolo") return "always";
  if (u === "ask") return "ask";
  return "manual";
}

function modeChipLabel(mode?: string): string {
  if (!mode) return "";
  return mode.toLowerCase() === "talk" ? "Talk" : "Agentic";
}

export function SkillsTab(props: {
  hostOnline: () => boolean;
  onGoCreate: () => void;
}) {
  const p = usePluginsCtx();
  const s = useSession();
  const ui = useUI();

  const [query, setQuery] = createSignal("");
  const [typeFilter, setTypeFilter] = createSignal<SkillTypeFilter>("all");
  const [sourceFilter, setSourceFilter] = createSignal<SkillSourceFilter>("all");
  const [showGated, setShowGated] = createSignal(false);
  const [trustBusyByKey, setTrustBusyByKey] = createSignal<Record<string, boolean>>({});

  const allSkillsList = createMemo(() => Object.values(p.skills()));
  const gatedCount = createMemo(() => allSkillsList().filter((sk) => isGatedSkill(sk)).length);
  const effectiveShowGated = () => showGated() || query().trim().length > 0;

  const filtered = createMemo(() => {
    const q = query().trim().toLowerCase();
    const tf = typeFilter();
    const sf = sourceFilter();
    const includeGated = effectiveShowGated();
    return allSkillsList().filter((sk) => {
      if (!sk || originalUsable(sk.usable) === "never") return false;
      if (!includeGated && isGatedSkill(sk)) return false;
      if (tf === "base" && !sk.base) return false;
      if (tf === "addon" && sk.base) return false;
      const src = sk.source ?? (sk.pluginDir ? "plugin" : "global");
      if (sf === "global" && src !== "global" && src !== "workspace") return false;
      if (sf === "plugin" && src !== "plugin") return false;
      if (sf === "builtin" && src !== "builtin") return false;
      if (!q) return true;
      const label = formatSkillLabel(sk.name, sk, true).toLowerCase();
      return (
        sk.name.toLowerCase().includes(q) ||
        label.includes(q) ||
        (sk.description || "").toLowerCase().includes(q) ||
        (sk.pluginDisplayName || "").toLowerCase().includes(q) ||
        (sk.pluginName || "").toLowerCase().includes(q) ||
        (sk.mode || "").toLowerCase().includes(q)
      );
    });
  });

  const customSkills = createMemo(() =>
    filtered()
      .filter((sk) => {
        const src = sk.source ?? (sk.pluginDir ? "plugin" : "global");
        return src === "global" || src === "workspace";
      })
      .sort((a, b) => {
        if (Boolean(a.base) !== Boolean(b.base)) return a.base ? -1 : 1;
        return compareSkillsByOrder(a, b);
      }),
  );

  const pluginGroups = createMemo<PluginSkillGroup[]>(() => {
    const byKey = new Map<string, PluginSkillGroup>();
    const allByKey = new Map<string, SkillConfig[]>();
    const allPlugins = p.plugins();
    for (const sk of allSkillsList()) {
      if (!sk || originalUsable(sk.usable) === "never") continue;
      const src = sk.source ?? (sk.pluginDir ? "plugin" : "global");
      if (src !== "plugin") continue;
      if (sk.canDisable === false) continue;
      const dir = sk.pluginDir || sk.pluginName || "plugin";
      const key = `${sk.scope ?? ""}:${sk.workspacePath ?? ""}:${dir}`;
      const bucket = allByKey.get(key) ?? [];
      bucket.push(sk);
      allByKey.set(key, bucket);
    }
    for (const sk of filtered()) {
      const src = sk.source ?? (sk.pluginDir ? "plugin" : "global");
      if (src !== "plugin") continue;
      const dir = sk.pluginDir || sk.pluginName || "plugin";
      const key = `${sk.scope ?? ""}:${sk.workspacePath ?? ""}:${dir}`;
      let group = byKey.get(key);
      if (!group) {
        const plugin = findParentPlugin(allPlugins, {
          pluginDir: dir,
          workspacePath: sk.workspacePath,
        });
        const parentEnabled = plugin ? p.isPluginEnabled(plugin) : sk.parentEnabled !== false;
        group = {
          key,
          pluginDir: plugin?.dir ?? dir,
          plugin,
          displayName: plugin?.displayName || sk.pluginDisplayName || sk.pluginName || dir,
          scope: plugin?.scope ?? sk.scope ?? (sk.workspacePath ? "workspace" : "global"),
          workspacePath: plugin?.workspacePath ?? sk.workspacePath,
          parentEnabled,
          skills: [],
          allToggleableSkills: allByKey.get(key) ?? [],
        };
        byKey.set(key, group);
      }
      group.skills.push(sk);
    }
    const list = Array.from(byKey.values());
    for (const group of list) {
      group.skills.sort((a, b) => {
        if (Boolean(a.base) !== Boolean(b.base)) return a.base ? -1 : 1;
        return compareSkillsByOrder(a, b);
      });
    }
    list.sort((a, b) => {
      if (a.parentEnabled !== b.parentEnabled) return a.parentEnabled ? -1 : 1;
      return a.displayName.localeCompare(b.displayName, undefined, { sensitivity: "base" });
    });
    return list;
  });

  const builtinSkills = createMemo(() =>
    filtered()
      .filter((sk) => sk.source === "builtin")
      .sort((a, b) => {
        if (Boolean(a.base) !== Boolean(b.base)) return a.base ? -1 : 1;
        return compareSkillsByOrder(a, b);
      }),
  );

  const hasActiveFilter = () =>
    query().trim().length > 0 || typeFilter() !== "all" || sourceFilter() !== "all";

  const showCustomSection = () =>
    sourceFilter() === "all" || sourceFilter() === "global";
  const showPluginSection = () =>
    (sourceFilter() === "all" || sourceFilter() === "plugin") && pluginGroups().length > 0;
  const showBuiltinSection = () =>
    (sourceFilter() === "all" || sourceFilter() === "builtin") && builtinSkills().length > 0;

  const inspectSkill = (sk: SkillConfig, backToPlugin?: PluginSkillGroup) => {
    ui.setPluginsRoute((prev) => ({
      tab: "skills",
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
      skillName: sk.name,
      ...(sk.stem ? { skillStem: sk.stem } : {}),
      ...(backToPlugin
        ? {
            backToPlugin: {
              dir: backToPlugin.pluginDir,
              scope: backToPlugin.scope,
              workspacePath: backToPlugin.workspacePath,
              displayName: backToPlugin.displayName,
            },
          }
        : {}),
    }));
  };

  const openParentPlugin = (group: PluginSkillGroup, scrollToVariables = false) => {
    ui.setPluginsRoute((prev) => ({
      tab: "plugins",
      ...(prev.addKind ? { addKind: prev.addKind } : {}),
      pluginDir: group.pluginDir,
      pluginScope: group.scope,
      pluginWorkspacePath: group.workspacePath,
      scrollToVariables,
    }));
  };

  const handleTrustPluginWorkspace = async (group: PluginSkillGroup) => {
    const projs = s.projects?.() ?? [];
    const proj = findProjectForWorkspace(projs, group.workspacePath, group.plugin?.projectId);
    const targetPath = proj?.path || group.workspacePath;
    if (!targetPath && !proj?.id) return;
    if (trustBusyByKey()[group.key]) return;
    setTrustBusyByKey((prev) => ({ ...prev, [group.key]: true }));
    try {
      await p.setWorkspaceTrust({
        ...(proj?.id ? { projectId: proj.id } : {}),
        ...(targetPath ? { path: targetPath } : {}),
        trusted: true,
      });
    } finally {
      setTrustBusyByKey((prev) => ({ ...prev, [group.key]: false }));
    }
  };

  const fileErrors = () => p.skillFileErrors();
  const legacyOnlyErrors = () => (fileErrors().length === 0 ? p.skillErrors() : []);

  const totalMatching = () =>
    customSkills().length +
    pluginGroups().reduce((acc, g) => acc + g.skills.length, 0) +
    builtinSkills().length;

  return (
    <div class="space-y-4">
      {/* Unified search & filter card */}
      <div class="rounded-panel border border-border-strong bg-surface overflow-hidden focus-within:border-accent transition-colors">
        <div class="flex items-center gap-2.5 px-3.5 py-2.5">
          <Iconify icon="lucide:search" size={15} class="shrink-0 text-fg-muted" />
          <input
            type="text"
            aria-label="Search skills"
            placeholder="Search skills by name, description, mode, or plugin…"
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
              aria-label="Clear skill search"
              data-rc-tip="Clear search"
            >
              <Iconify icon="lucide:x" size={13} />
            </button>
          </Show>
        </div>

        <div class="flex items-center justify-between gap-2 border-t border-border-subtle bg-surface-subtle px-3.5 py-2 flex-wrap">
          <div class="flex items-center gap-2 flex-wrap">
            <SegmentedControl
              size="sm"
              label="Filter skills by type"
              value={typeFilter()}
              onChange={setTypeFilter}
              options={[
                { value: "all" as const, label: "All" },
                { value: "base" as const, label: "Base" },
                { value: "addon" as const, label: "Add-on" },
              ]}
            />
            <SegmentedControl
              size="sm"
              label="Filter skills by source"
              value={sourceFilter()}
              onChange={setSourceFilter}
              options={[
                { value: "all" as const, label: "All" },
                { value: "global" as const, label: "Custom" },
                { value: "plugin" as const, label: "From plugins" },
                { value: "builtin" as const, label: "Built-in" },
              ]}
            />
          </div>

          <Show when={gatedCount() > 0}>
            <button
              type="button"
              ref={press}
              aria-pressed={effectiveShowGated()}
              onClick={() => setShowGated((v) => !v)}
              class={`inline-flex items-center gap-1.5 rounded-control border px-2.5 py-1 text-2xs font-medium transition-colors cursor-pointer ${
                effectiveShowGated()
                  ? "border-accent/40 bg-accent-subtle text-accent"
                  : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
              }`}
            >
              <Iconify icon="lucide:layers" size={12} class="shrink-0" />
              <span>Show gated ({gatedCount()})</span>
            </button>
          </Show>
        </div>
      </div>

      {/* Broken custom skill files banner (structured) */}
      <Show when={fileErrors().length > 0}>
        <Alert
          tone="danger"
          title={
            fileErrors().length === 1
              ? "1 custom skill file failed to load"
              : `${fileErrors().length} custom skill files failed to load`
          }
        >
          <div class="mt-2 space-y-2">
            <For each={fileErrors()}>
              {(item) => (
                <div
                  data-skill-file-error={item.stem}
                  class="flex flex-col sm:flex-row sm:items-start sm:justify-between gap-2.5 rounded-lg border border-border bg-surface px-3 py-2"
                >
                  <div class="min-w-0 flex-1 space-y-0.5">
                    <div class="flex items-center gap-1.5 min-w-0">
                      <Iconify icon="lucide:circle-alert" size={13} class="text-danger shrink-0" />
                      <span class="font-mono text-xs font-medium text-fg break-all">{item.file}</span>
                    </div>
                    <p class="font-mono text-2xs text-danger break-words [overflow-wrap:anywhere]">{item.error}</p>
                  </div>
                  <div class="flex items-center gap-1.5 shrink-0 flex-wrap">
                    <Show when={item.editable}>
                      <Button
                        variant="secondary"
                        size="xs"
                        disabled={!props.hostOnline()}
                        onClick={() =>
                          p.openEditSkillModal({ mode: "fix", stem: item.stem })
                        }
                      >
                        <Iconify icon="lucide:wrench" size={12} />
                        <span>Fix code</span>
                      </Button>
                    </Show>
                    <Show when={item.deletable}>
                      <ConfirmButton
                        label="Delete"
                        question={`Delete ${item.file}?`}
                        confirmLabel="Delete"
                        size="xs"
                        disabled={!props.hostOnline()}
                        onConfirm={() => p.deleteSkill({ stem: item.stem })}
                      />
                    </Show>
                  </div>
                </div>
              )}
            </For>
          </div>
        </Alert>
      </Show>

      {/* Legacy string-only load errors fallback */}
      <Show when={legacyOnlyErrors().length > 0}>
        <Alert
          tone="danger"
          title={
            legacyOnlyErrors().length === 1
              ? "1 skill file failed to load"
              : `${legacyOnlyErrors().length} skill files failed to load`
          }
        >
          <ul class="mt-1 space-y-1 font-mono text-2xs text-fg-secondary">
            <For each={legacyOnlyErrors()}>
              {(err) => <li class="break-words">{err}</li>}
            </For>
          </ul>
        </Alert>
      </Show>

      {/* Empty search / filter state */}
      <Show
        when={totalMatching() > 0 || (showCustomSection() && !hasActiveFilter())}
        fallback={
          <div class="rounded-panel border border-border bg-surface py-10 px-4">
            <EmptyState
              icon={hasActiveFilter() ? "lucide:search-x" : "lucide:sparkles"}
              title={
                query().trim()
                  ? `No skills match '${query().trim()}'`
                  : "No skills in this filter"
              }
              hint="Try clearing your search or switching type and source filters."
              action={
                hasActiveFilter() ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setQuery("");
                      setTypeFilter("all");
                      setSourceFilter("all");
                    }}
                  >
                    Clear filters
                  </Button>
                ) : undefined
              }
            />
          </div>
        }
      >
        <div class="space-y-5">
          {/* Section 1: Custom skills */}
          <Show when={showCustomSection() && (customSkills().length > 0 || !hasActiveFilter() || sourceFilter() === "global")}>
            <section class="space-y-2" data-skills-section="custom">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <div class="flex items-center gap-2">
                  <h3 class="text-xs font-medium text-fg">Custom skills</h3>
                  <span class="font-mono text-2xs text-fg-muted tabular-nums">
                    {customSkills().length}
                  </span>
                </div>
                <Show when={customSkills().length > 0}>
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={!props.hostOnline()}
                    onClick={props.onGoCreate}
                  >
                    <Iconify icon="lucide:plus" size={12} />
                    <span>Create skill</span>
                  </Button>
                </Show>
              </div>

              <Show
                when={customSkills().length > 0}
                fallback={
                  <Show
                    when={sourceFilter() === "all"}
                    fallback={
                      <div class="rounded-panel border border-dashed border-border bg-surface px-4 py-6">
                        <EmptyState
                          icon="lucide:sparkles"
                          title={
                            hasActiveFilter()
                              ? "No custom skills match this filter"
                              : "No custom skills yet"
                          }
                          hint={
                            hasActiveFilter()
                              ? "Try switching type filters or create a new custom skill."
                              : "Create your own base modes or stackable add-on skills in JavaScript."
                          }
                          action={
                            <Button
                              variant="primary"
                              size="sm"
                              disabled={!props.hostOnline()}
                              onClick={props.onGoCreate}
                            >
                              <Iconify icon="lucide:plus" size={14} />
                              <span>Create skill</span>
                            </Button>
                          }
                        />
                      </div>
                    }
                  >
                    <div
                      data-skills-custom-empty="compact"
                      class="rounded-panel border border-dashed border-border bg-surface px-3.5 py-2.5 flex items-center justify-between gap-3 flex-wrap"
                    >
                      <div class="flex items-center gap-2.5 min-w-0">
                        <div class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-surface-subtle text-fg-muted">
                          <Iconify icon="lucide:sparkles" size={14} />
                        </div>
                        <div class="min-w-0">
                          <p class="text-xs font-medium text-fg">
                            {hasActiveFilter()
                              ? "No custom skills match this filter"
                              : "No custom skills yet"}
                          </p>
                          <p class="text-2xs text-fg-muted">
                            {hasActiveFilter()
                              ? "Try switching type filters or create a new custom skill."
                              : "Create your own base modes or stackable add-on skills in JavaScript."}
                          </p>
                        </div>
                      </div>
                      <Button
                        variant="secondary"
                        size="xs"
                        disabled={!props.hostOnline()}
                        onClick={props.onGoCreate}
                      >
                        <Iconify icon="lucide:plus" size={12} />
                        <span>Create skill</span>
                      </Button>
                    </div>
                  </Show>
                }
              >
                <div class="rounded-panel border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                  <For each={customSkills()}>
                    {(sk) => {
                      const label = () => formatSkillLabel(sk.name, sk, true);
                      const enabled = () => p.isSkillSavedEnabled(sk);
                      const policy = () => formatPolicyBadge(sk);
                      const modeLbl = () => modeChipLabel(sk.mode);
                      return (
                        <div
                          data-skill-row={sk.name}
                          class="px-3.5 py-3 bg-surface hover:bg-surface-subtle/60 transition-colors flex flex-col sm:flex-row sm:items-center gap-2.5 sm:gap-3"
                        >
                          <div
                            role="button"
                            tabIndex={0}
                            onClick={() => inspectSkill(sk)}
                            onKeyDown={(e) => {
                              if (e.target !== e.currentTarget) return;
                              if (e.key === "Enter" || e.key === " ") {
                                e.preventDefault();
                                inspectSkill(sk);
                              }
                            }}
                            class="flex items-start gap-2.5 min-w-0 flex-1 text-left cursor-pointer focus-visible:outline-none"
                          >
                            <div class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-surface-subtle">
                              <SkillIcon
                                icon={sk.icon}
                                isBase={sk.base}
                                size={15}
                                class={enabled() ? "text-accent" : "text-fg-muted"}
                              />
                            </div>
                            <div class="min-w-0 flex-1 space-y-0.5">
                              <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                                <span class="text-xs font-medium text-fg truncate">
                                  {label()}
                                </span>
                                <Show when={label().toLowerCase() !== sk.name.toLowerCase()}>
                                  <span class="font-mono text-2xs text-fg-muted truncate">
                                    {sk.name}
                                  </span>
                                </Show>
                                <Badge dot size="sm" tone={enabled() ? "success" : "neutral"}>
                                  {enabled() ? "Enabled" : "Disabled"}
                                </Badge>
                                <Show when={sk.base}>
                                  <Badge size="sm" tone="accent">Base</Badge>
                                </Show>
                                <Show when={modeLbl()}>
                                  <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted">
                                    {modeLbl()}
                                  </span>
                                </Show>
                                <Show when={policy()}>
                                  <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
                                    {policy()}
                                  </span>
                                </Show>
                              </div>
                              <Show when={sk.description}>
                                <p class="text-2xs text-fg-muted truncate">{sk.description}</p>
                              </Show>
                            </div>
                          </div>

                          <div class="flex items-center gap-1.5 shrink-0 flex-wrap sm:flex-nowrap">
                            <Show when={sk.editable !== false}>
                              <button
                                type="button"
                                ref={press}
                                disabled={!props.hostOnline()}
                                onClick={() =>
                                  p.openEditSkillModal({
                                    mode: "edit",
                                    name: sk.name,
                                    stem: sk.stem || sk.name,
                                  })
                                }
                                class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
                                data-rc-tip="Edit skill"
                                aria-label={`Edit ${label()}`}
                              >
                                <Iconify icon="lucide:pencil" size={13} />
                              </button>
                            </Show>
                            <button
                              type="button"
                              ref={press}
                              disabled={!props.hostOnline()}
                              onClick={() =>
                                p.openEditSkillModal({
                                  mode: "duplicate",
                                  name: sk.name,
                                  stem: sk.stem || sk.name,
                                })
                              }
                              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
                              data-rc-tip="Duplicate skill"
                              aria-label={`Duplicate ${label()}`}
                            >
                              <Iconify icon="lucide:copy" size={13} />
                            </button>
                            <Show when={sk.deletable !== false}>
                              <ConfirmButton
                                label="Delete"
                                question={`Delete ${label()}?`}
                                confirmLabel="Delete"
                                size="xs"
                                disabled={!props.hostOnline()}
                                onConfirm={() =>
                                  p.deleteSkill({ name: sk.name, stem: sk.stem || sk.name })
                                }
                              />
                            </Show>
                            <span class="inline-flex items-center pl-1">
                              <Switch
                                checked={enabled()}
                                disabled={!props.hostOnline() || p.isSkillToggling(sk.name)}
                                ariaLabel={`Toggle skill ${label()}`}
                                onChange={(next) => void p.setSkillEnabled(sk.name, next)}
                              />
                            </span>
                            <button
                              type="button"
                              ref={press}
                              onClick={() => inspectSkill(sk)}
                              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                              aria-label={`Inspect ${label()}`}
                              data-rc-tip="Inspect details and source"
                            >
                              <Iconify icon="lucide:chevron-right" size={14} />
                            </button>
                          </div>
                        </div>
                      );
                    }}
                  </For>
                </div>
              </Show>
            </section>
          </Show>

          {/* Section 2: From plugins (grouped into one dedicated card per plugin) */}
          <Show when={showPluginSection()}>
            <section class="space-y-3" data-skills-section="plugin">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg">From plugins</h3>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {pluginGroups().reduce((acc, g) => acc + g.skills.length, 0)}
                </span>
              </div>

              <div class="space-y-3">
                <For each={pluginGroups()}>
                  {(group) => {
                    const logoUrl = createMemo(() =>
                      group.plugin ? p.getLogoDataUrl(group.plugin) : undefined,
                    );
                    const statusBadge = () =>
                      group.plugin
                        ? pluginStatusMeta(group.plugin.status)
                        : group.parentEnabled
                          ? { tone: "success" as const, label: "Enabled" }
                          : { tone: "neutral" as const, label: "Disabled" };
                    const activeCount = createMemo(() =>
                      group.parentEnabled
                        ? group.skills.filter((sk) => p.isSkillSavedEnabled(sk)).length
                        : 0,
                    );
                    const wsLabel = () =>
                      group.scope === "workspace" && group.workspacePath
                        ? workspaceDisplayName(s.projects?.() ?? [], group.workspacePath, group.plugin?.projectId)
                        : "";
                    const batchBusy = () => p.isPluginSkillsBusy(group.pluginDir);
                    const allEnabled = () =>
                      group.allToggleableSkills.length > 0 &&
                      group.allToggleableSkills.every((sk) => p.isSkillSavedEnabled(sk));
                    const noneEnabled = () =>
                      group.allToggleableSkills.every((sk) => !p.isSkillSavedEnabled(sk));
                    const pluginStatus = () => group.plugin?.status ?? (group.parentEnabled ? "enabled" : "disabled");

                    return (
                      <div
                        data-plugin-skill-group={group.pluginDir}
                        class="rounded-panel border border-border bg-surface overflow-hidden"
                      >
                        {/* Plugin group header */}
                        <div class="bg-surface-subtle/60 px-3.5 py-2.5 border-b border-border-subtle flex items-center justify-between gap-3 flex-wrap">
                          <div class="flex items-center gap-2 min-w-0 flex-wrap">
                            <div class="flex h-5 w-5 shrink-0 items-center justify-center rounded border border-border-subtle bg-surface overflow-hidden">
                              <Show
                                when={logoUrl()}
                                fallback={<Iconify icon="lucide:puzzle" size={12} class="text-fg-muted" />}
                              >
                                {(url) => <img src={url()} alt="" class="h-full w-full object-contain" />}
                              </Show>
                            </div>
                            <button
                              type="button"
                              onClick={() => openParentPlugin(group, false)}
                              class="text-xs font-medium text-fg hover:text-accent transition-colors cursor-pointer truncate"
                            >
                              {group.displayName}
                            </button>
                            <span class="rounded-inner border border-border bg-surface px-1.5 py-px text-2xs text-fg-muted">
                              {group.scope === "workspace"
                                ? wsLabel()
                                  ? `Workspace · ${wsLabel()}`
                                  : "Workspace"
                                : group.scope === "builtin"
                                  ? "Built-in"
                                  : "Global"}
                            </span>
                            <Badge dot size="sm" tone={statusBadge().tone}>
                              {statusBadge().label}
                            </Badge>
                            <span class="font-mono text-2xs text-fg-muted tabular-nums">
                              {activeCount()} of {group.skills.length} active
                            </span>
                          </div>

                          <div class="flex items-center gap-1.5 shrink-0">
                            <Show when={group.parentEnabled && group.scope !== "workspace" && group.allToggleableSkills.length >= 2}>
                              <Button
                                variant="ghost"
                                size="xs"
                                disabled={!props.hostOnline() || batchBusy() || allEnabled()}
                                onClick={() => void p.setPluginSkillsEnabledAll(group.pluginDir, true)}
                              >
                                Enable all
                              </Button>
                              <Button
                                variant="ghost"
                                size="xs"
                                disabled={!props.hostOnline() || batchBusy() || noneEnabled()}
                                onClick={() => void p.setPluginSkillsEnabledAll(group.pluginDir, false)}
                              >
                                Disable all
                              </Button>
                            </Show>
                            <button
                              type="button"
                              ref={press}
                              onClick={() => openParentPlugin(group, false)}
                              class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                              data-rc-tip="Open plugin details"
                              aria-label={`Open plugin ${group.displayName}`}
                            >
                              <Iconify icon="lucide:external-link" size={13} />
                            </button>
                          </div>
                        </div>

                        {/* Inline parent-disabled banner */}
                        <Show when={!group.parentEnabled}>
                          <div class="flex items-center justify-between gap-3 border-b border-border-subtle bg-warning-subtle/60 px-3.5 py-2 flex-wrap">
                            <span class="flex items-center gap-1.5 text-2xs text-fg-secondary">
                              <Iconify icon="lucide:info" size={13} class="text-warning shrink-0" />
                              <span>Plugin disabled — skills are inactive</span>
                            </span>
                            <Show
                              when={pluginStatus() === "setup_needed"}
                              fallback={
                                <Show
                                  when={pluginStatus() === "trust_required" || pluginStatus() === "reapproval_required"}
                                  fallback={
                                    <Button
                                      variant="secondary"
                                      size="xs"
                                      disabled={!props.hostOnline() || Boolean(group.plugin && p.isPluginToggling(group.plugin))}
                                      onClick={() => {
                                        void p.setPluginEnabled(
                                          group.pluginDir,
                                          group.scope,
                                          true,
                                          group.workspacePath,
                                        );
                                      }}
                                    >
                                      Enable plugin
                                    </Button>
                                  }
                                >
                                  <Button
                                    variant="secondary"
                                    size="xs"
                                    loading={Boolean(trustBusyByKey()[group.key])}
                                    disabled={!props.hostOnline()}
                                    onClick={() => void handleTrustPluginWorkspace(group)}
                                  >
                                    {pluginStatus() === "reapproval_required" ? "Re-approve" : "Trust folder"}
                                  </Button>
                                </Show>
                              }
                            >
                              <Button
                                variant="secondary"
                                size="xs"
                                disabled={!props.hostOnline()}
                                onClick={() => openParentPlugin(group, true)}
                              >
                                Configure
                              </Button>
                            </Show>
                          </div>
                        </Show>

                        {/* Skill rows inside the plugin group */}
                        <div class="divide-y divide-border-subtle">
                          <For each={group.skills}>
                            {(sk) => {
                              const label = () => formatSkillLabel(sk.name, sk, true);
                              const savedOn = () => p.isSkillSavedEnabled(sk);
                              const effectiveOn = () => group.parentEnabled && savedOn();
                              const policy = () => formatPolicyBadge(sk);
                              const modeLbl = () => modeChipLabel(sk.mode);
                              return (
                                <div
                                  data-skill-row={sk.name}
                                  class={`px-3.5 py-2.5 transition-colors flex flex-col sm:flex-row sm:items-center gap-2 sm:gap-3 ${
                                    group.parentEnabled ? "hover:bg-surface-subtle/60" : "opacity-75"
                                  }`}
                                >
                                  <div
                                    role="button"
                                    tabIndex={0}
                                    onClick={() => inspectSkill(sk, group)}
                                    onKeyDown={(e) => {
                                      if (e.target !== e.currentTarget) return;
                                      if (e.key === "Enter" || e.key === " ") {
                                        e.preventDefault();
                                        inspectSkill(sk, group);
                                      }
                                    }}
                                    class="flex items-start gap-2.5 min-w-0 flex-1 text-left cursor-pointer focus-visible:outline-none"
                                  >
                                    <div class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-surface-subtle">
                                      <SkillIcon
                                        icon={sk.icon}
                                        isBase={sk.base}
                                        size={15}
                                        class={effectiveOn() ? "text-accent" : "text-fg-muted"}
                                      />
                                    </div>
                                    <div class="min-w-0 flex-1 space-y-0.5">
                                      <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                                        <span class="text-xs font-medium text-fg truncate">
                                          {label()}
                                        </span>
                                        <span class="font-mono text-2xs text-fg-muted truncate">
                                          {sk.name}
                                        </span>
                                        <Show when={sk.base}>
                                          <Badge size="sm" tone="accent">Base</Badge>
                                        </Show>
                                        <Show when={modeLbl()}>
                                          <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted">
                                            {modeLbl()}
                                          </span>
                                        </Show>
                                        <Show when={policy()}>
                                          <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
                                            {policy()}
                                          </span>
                                        </Show>
                                      </div>
                                      <Show when={sk.description}>
                                        <p class="text-2xs text-fg-muted truncate">{sk.description}</p>
                                      </Show>
                                    </div>
                                  </div>

                                  <div class="flex items-center gap-1.5 shrink-0">
                                    <button
                                      type="button"
                                      ref={press}
                                      disabled={!props.hostOnline()}
                                      onClick={() =>
                                        p.openEditSkillModal({
                                          mode: "duplicate",
                                          name: sk.name,
                                          stem: sk.stem || sk.name,
                                        })
                                      }
                                      class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg disabled:opacity-45"
                                      data-rc-tip="Customize copy"
                                      aria-label={`Customize copy of ${label()}`}
                                    >
                                      <Iconify icon="lucide:copy" size={13} />
                                    </button>
                                    <Show when={group.scope !== "workspace" && sk.canDisable !== false}>
                                      <span
                                        class="inline-flex items-center pl-1"
                                        data-rc-tip={!group.parentEnabled ? "Enable parent plugin to change" : undefined}
                                      >
                                        <Switch
                                          checked={savedOn()}
                                          disabled={
                                            !props.hostOnline() ||
                                            !group.parentEnabled ||
                                            batchBusy() ||
                                            p.isSkillToggling(sk.name)
                                          }
                                          ariaLabel={`Toggle plugin skill ${label()}`}
                                          onChange={(next) => void p.setSkillEnabled(sk.name, next)}
                                        />
                                      </span>
                                    </Show>
                                    <button
                                      type="button"
                                      ref={press}
                                      onClick={() => inspectSkill(sk, group)}
                                      class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                                      aria-label={`Inspect ${label()}`}
                                      data-rc-tip="Inspect details and source"
                                    >
                                      <Iconify icon="lucide:chevron-right" size={14} />
                                    </button>
                                  </div>
                                </div>
                              );
                            }}
                          </For>
                        </div>
                      </div>
                    );
                  }}
                </For>
              </div>
            </section>
          </Show>

          {/* Section 3: Built-in core skills (immutable, always enabled — zero switches) */}
          <Show when={showBuiltinSection()}>
            <section class="space-y-2" data-skills-section="builtin">
              <div class="flex items-center justify-between gap-2 px-0.5 flex-wrap">
                <div class="flex items-center gap-2">
                  <h3 class="text-xs font-medium text-fg">Built-in</h3>
                  <Badge size="sm" tone="neutral">Core · Always enabled</Badge>
                </div>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {builtinSkills().length}
                </span>
              </div>

              <div class="rounded-panel border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                <For each={builtinSkills()}>
                  {(sk) => {
                    const label = () => formatSkillLabel(sk.name, sk, true);
                    const modeLbl = () => modeChipLabel(sk.mode);
                    const policy = () => formatPolicyBadge(sk);
                    return (
                      <div
                        data-skill-row={sk.name}
                        class="px-3.5 py-3 bg-surface hover:bg-surface-subtle/60 transition-colors flex flex-col sm:flex-row sm:items-center gap-2 sm:gap-3"
                      >
                        <div
                          role="button"
                          tabIndex={0}
                          onClick={() => inspectSkill(sk)}
                          onKeyDown={(e) => {
                            if (e.target !== e.currentTarget) return;
                            if (e.key === "Enter" || e.key === " ") {
                              e.preventDefault();
                              inspectSkill(sk);
                            }
                          }}
                          class="flex items-start gap-2.5 min-w-0 flex-1 text-left cursor-pointer focus-visible:outline-none"
                        >
                          <div class="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-border-subtle bg-surface-subtle">
                            <SkillIcon
                              icon={sk.icon}
                              isBase={sk.base}
                              size={15}
                              class="text-accent"
                            />
                          </div>
                          <div class="min-w-0 flex-1 space-y-0.5">
                            <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                              <span class="text-xs font-medium text-fg truncate">
                                {label()}
                              </span>
                              <Show when={sk.base}>
                                <Badge size="sm" tone="accent">Base</Badge>
                              </Show>
                              <Show when={modeLbl()}>
                                <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted">
                                  {modeLbl()}
                                </span>
                              </Show>
                              <Show when={policy()}>
                                <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-muted">
                                  {policy()}
                                </span>
                              </Show>
                              <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted">
                                Built-in
                              </span>
                            </div>
                            <Show when={sk.description}>
                              <p class="text-2xs text-fg-muted truncate">{sk.description}</p>
                            </Show>
                          </div>
                        </div>

                        <div class="flex items-center gap-1.5 shrink-0">
                          <Button
                            variant="ghost"
                            size="xs"
                            disabled={!props.hostOnline()}
                            onClick={() =>
                              p.openEditSkillModal({
                                mode: "duplicate",
                                name: sk.name,
                                stem: sk.stem || sk.name,
                              })
                            }
                          >
                            <Iconify icon="lucide:copy" size={12} />
                            <span>Duplicate</span>
                          </Button>
                          <button
                            type="button"
                            ref={press}
                            onClick={() => inspectSkill(sk)}
                            class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
                            aria-label={`Inspect ${label()}`}
                            data-rc-tip="Inspect details and source"
                          >
                            <Iconify icon="lucide:chevron-right" size={14} />
                          </button>
                        </div>
                      </div>
                    );
                  }}
                </For>
              </div>
            </section>
          </Show>
        </div>
      </Show>
    </div>
  );
}
