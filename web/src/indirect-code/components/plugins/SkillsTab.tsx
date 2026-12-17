import { createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import {
  ActiveFilterChip,
  FilterMenuButton,
  InventorySearch,
  InventoryStatus,
  RowConfirmDelete,
} from "./Inventory";
import { EmptyState, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { MenuItem, MenuLabel, MenuSeparator } from "../../../ds/components/menu";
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
  formatCompactSkillError,
  pluginStatusMeta,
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

const SOURCE_OPTIONS: ReadonlyArray<{ value: SkillSourceFilter; label: string }> = [
  { value: "all", label: "All" },
  { value: "global", label: "Custom" },
  { value: "plugin", label: "From plugins" },
  { value: "builtin", label: "Built-in" },
];

function sourceFilterLabel(sf: SkillSourceFilter): string {
  return SOURCE_OPTIONS.find((o) => o.value === sf)?.label ?? "All";
}

/**
 * Concise metadata tail for skill rows — zero repetition of "Built-in", "Manual", or canonical plugin prefixes.
 */
function skillRowTag(sk: SkillConfig): string {
  const parts: string[] = [];
  if (sk.base) {
    parts.push(sk.mode === "talk" ? "Talk" : "Agentic");
  } else {
    const policy = originalUsable(sk.usable);
    if (policy === "yolo") parts.push("Auto");
    else if (policy === "ask") parts.push("Ask");
    if (sk.mode === "talk") parts.push("Talk");
    if (isGatedSkill(sk)) parts.push("Helper");
  }
  return parts.join(" · ");
}

function SkillSummary(props: {
  skill: SkillConfig;
  active: boolean;
  showDisabledState?: boolean;
  onInspect: () => void;
}) {
  const label = () => formatSkillLabel(props.skill.name, props.skill, true);
  const tag = () => skillRowTag(props.skill);
  const canonicalTip = () =>
    label().toLowerCase() !== props.skill.name.toLowerCase() ? props.skill.name : undefined;

  return (
    <button
      type="button"
      onClick={props.onInspect}
      class="flex flex-1 items-start gap-3 min-w-0 text-left cursor-pointer"
      data-rc-tip={canonicalTip()}
    >
      <SkillIcon
        icon={props.skill.icon}
        isBase={props.skill.base}
        size={15}
        class={`mt-0.5 shrink-0 ${props.active ? "text-fg-secondary" : "text-fg-muted"}`}
      />
      <span class="min-w-0 flex-1">
        <span class="flex items-center gap-x-1.5 gap-y-0.5 flex-wrap min-w-0">
          <span class="text-sm font-medium text-fg truncate">{label()}</span>
          <Show when={props.skill.base}>
            <span class="text-2xs text-accent">Base</span>
          </Show>
          <Show when={tag()}>
            <span class="text-2xs text-fg-muted">· {tag()}</span>
          </Show>
          <Show when={props.showDisabledState && !props.active}>
            <InventoryStatus tone="neutral">Disabled</InventoryStatus>
          </Show>
        </span>
        <Show when={props.skill.description}>
          <span class="mt-0.5 block text-xs text-fg-secondary truncate">
            {props.skill.description}
          </span>
        </Show>
      </span>
    </button>
  );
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
  const gatedCount = createMemo(
    () =>
      allSkillsList().filter(
        (sk) => originalUsable(sk.usable) !== "never" && isGatedSkill(sk),
      ).length,
  );
  const [includeSearchGated, setIncludeSearchGated] = createSignal(true);
  const effectiveShowGated = () => (query().trim() ? includeSearchGated() : showGated());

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
        (sk.pluginDir || "").toLowerCase().includes(q) ||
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

  const fileErrors = () => p.skillFileErrors();
  const filteredFileErrors = createMemo(() => {
    const sf = sourceFilter();
    if (sf !== "all" && sf !== "global") return [];
    const q = query().trim().toLowerCase();
    if (!q) return fileErrors();
    return fileErrors().filter(
      (entry) =>
        entry.stem.toLowerCase().includes(q) ||
        entry.file.toLowerCase().includes(q) ||
        entry.error.toLowerCase().includes(q),
    );
  });
  const legacyOnlyErrors = createMemo(() => {
    const sf = sourceFilter();
    if (sf !== "all" && sf !== "global") return [];
    return fileErrors().length === 0 ? p.skillErrors() : [];
  });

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

  const activePopoverFilterCount = createMemo(() => {
    let n = 0;
    if (sourceFilter() !== "all") n++;
    if (showGated()) n++;
    return n;
  });

  const hasActiveFilter = () =>
    query().trim().length > 0 || typeFilter() !== "all" || sourceFilter() !== "all";

  const hasCustomRows = () =>
    customSkills().length > 0 ||
    filteredFileErrors().length > 0 ||
    legacyOnlyErrors().length > 0;

  const showCustomSection = () =>
    (sourceFilter() === "all" && hasCustomRows()) || sourceFilter() === "global";
  const showPluginSection = () =>
    (sourceFilter() === "all" || sourceFilter() === "plugin") && pluginGroups().length > 0;
  const showBuiltinSection = () =>
    (sourceFilter() === "all" || sourceFilter() === "builtin") && builtinSkills().length > 0;

  const inspectSkill = (sk: SkillConfig) => {
    ui.setPluginsRoute(() => ({
      tab: "skills",
      skillName: sk.name,
      ...(sk.stem ? { skillStem: sk.stem } : {}),
    }));
  };

  const openParentPlugin = (group: PluginSkillGroup, scrollToVariables = false) => {
    ui.setPluginsRoute((prev) => ({
      tab: prev.tab,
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

  const totalMatching = () =>
    customSkills().length +
    filteredFileErrors().length +
    legacyOnlyErrors().length +
    pluginGroups().reduce((acc, g) => acc + g.skills.length, 0) +
    builtinSkills().length;

  return (
    <div class="space-y-4">
      <InventorySearch
        label="Search skills"
        placeholder="Search skills…"
        clearLabel="Clear skill search"
        value={query()}
        onChange={(value) => {
          if (!value.trim()) setIncludeSearchGated(true);
          setQuery(value);
        }}
        chips={
          <Show when={activePopoverFilterCount() > 0}>
            <Show when={sourceFilter() !== "all"}>
              <ActiveFilterChip
                label={`Source: ${sourceFilterLabel(sourceFilter())}`}
                onRemove={() => setSourceFilter("all")}
              />
            </Show>
            <Show when={showGated()}>
              <ActiveFilterChip
                label="Built-in helpers"
                onRemove={() => setShowGated(false)}
              />
            </Show>
          </Show>
        }
      >
        <SegmentedControl
          size="sm"
          label="Filter skills by type"
          value={typeFilter()}
          onChange={setTypeFilter}
          options={[
            { value: "all" as const, label: "All" },
            { value: "base" as const, label: "Modes" },
            { value: "addon" as const, label: "Add-ons" },
          ]}
        />
        <FilterMenuButton label="Filter skills" activeCount={activePopoverFilterCount()}>
          <MenuLabel>Source</MenuLabel>
          <For each={SOURCE_OPTIONS}>
            {(opt, idx) => (
              <MenuItem
                index={idx()}
                checked={sourceFilter() === opt.value}
                onSelect={() => setSourceFilter(opt.value)}
              >
                {opt.label}
              </MenuItem>
            )}
          </For>
          <Show when={gatedCount() > 0}>
            <MenuSeparator />
            <MenuItem
              checked={effectiveShowGated()}
              onSelect={() =>
                query().trim()
                  ? setIncludeSearchGated((v) => !v)
                  : setShowGated((v) => !v)
              }
            >
              Show built-in helpers ({gatedCount()})
            </MenuItem>
          </Show>
        </FilterMenuButton>
      </InventorySearch>

      <Show
        when={totalMatching() > 0 || sourceFilter() === "global"}
        fallback={
          <div class="py-10 px-4">
            <EmptyState
              icon={hasActiveFilter() ? "lucide:search-x" : "lucide:sparkles"}
              title={
                query().trim()
                  ? `No skills match '${query().trim()}'`
                  : "No skills in this filter"
              }
              hint="Try clearing your search or switching filters."
              action={
                hasActiveFilter() ? (
                  <Button
                    variant="secondary"
                    size="sm"
                    onClick={() => {
                      setQuery("");
                      setIncludeSearchGated(true);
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
        <div class="space-y-6">
          {/* Section 1: Custom skills + inline broken file rows */}
          <Show when={showCustomSection()}>
            <section class="space-y-2" data-skills-section="custom">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg-secondary">Custom</h3>
                <span class="text-2xs text-fg-muted tabular-nums">
                  {customSkills().length + filteredFileErrors().length + legacyOnlyErrors().length}
                </span>
              </div>

              <Show
                when={hasCustomRows()}
                fallback={
                  <div class="py-8 px-4">
                    <EmptyState
                      icon="lucide:sparkles"
                      title={
                        query().trim() || typeFilter() !== "all"
                          ? "No custom skills match this filter"
                          : "No custom skills yet"
                      }
                      hint={
                        query().trim() || typeFilter() !== "all"
                          ? "Try clearing your search or create a new custom skill."
                          : "Create your own modes or add-on skills in JavaScript."
                      }
                      action={
                        <Button
                          variant="primary"
                          size="sm"
                          disabled={!props.hostOnline()}
                          onClick={props.onGoCreate}
                        >
                          <Iconify icon="lucide:plus" size={14} />
                          <span>New skill</span>
                        </Button>
                      }
                    />
                  </div>
                }
              >
                <div class="rounded-xl border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                  {/* Broken custom skill files inline at the top of Custom */}
                  <For each={filteredFileErrors()}>
                    {(entry) => {
                      const shortFile = () => entry.file.replace(/^skills\//, "");
                      const compactErr = () => formatCompactSkillError(entry.error, entry.file);
                      return (
                        <div
                          role="alert"
                          data-skill-file-error={entry.stem}
                          class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
                        >
                          <div class="flex min-w-0 flex-1 items-start gap-3">
                            <Iconify
                              icon="lucide:circle-alert"
                              size={15}
                              class="mt-0.5 shrink-0 text-danger"
                            />
                            <div class="min-w-0 flex-1">
                              <div class="flex items-center gap-2 flex-wrap min-w-0">
                                <span class="font-mono text-xs font-medium text-fg truncate">
                                  {shortFile()}
                                </span>
                                <InventoryStatus tone="danger">Load error</InventoryStatus>
                              </div>
                              <p
                                class="mt-0.5 truncate text-xs text-fg-secondary"
                                data-rc-tip={entry.error}
                              >
                                {compactErr()}
                              </p>
                            </div>
                          </div>

                          <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
                            <Show when={entry.editable}>
                              <Button
                                variant="ghost"
                                size="xs"
                                disabled={!props.hostOnline()}
                                onClick={() =>
                                  p.openEditSkillModal({ mode: "fix", stem: entry.stem })
                                }
                              >
                                Fix
                              </Button>
                            </Show>
                            <Show when={entry.deletable}>
                              <ConfirmButton
                                label="Delete"
                                question={`Delete ${shortFile()}?`}
                                confirmLabel="Delete"
                                size="xs"
                                disabled={!props.hostOnline()}
                                onConfirm={() => p.deleteSkill({ stem: entry.stem })}
                              />
                            </Show>
                          </div>
                        </div>
                      );
                    }}
                  </For>

                  {/* Legacy string-only load errors fallback */}
                  <For each={legacyOnlyErrors()}>
                    {(err) => (
                      <div
                        role="alert"
                        class="rc-inventory-row flex min-w-0 items-start gap-3 px-4 py-3"
                      >
                        <Iconify
                          icon="lucide:circle-alert"
                          size={15}
                          class="mt-0.5 shrink-0 text-danger"
                        />
                        <div class="min-w-0 flex-1">
                          <div class="flex items-center gap-2">
                            <span class="text-xs font-medium text-fg">Skill file</span>
                            <InventoryStatus tone="danger">Load error</InventoryStatus>
                          </div>
                          <p class="mt-0.5 truncate text-xs text-fg-secondary" data-rc-tip={err}>
                            {formatCompactSkillError(err)}
                          </p>
                        </div>
                      </div>
                    )}
                  </For>

                  {/* Custom skill rows */}
                  <For each={customSkills()}>
                    {(sk) => {
                      const label = () => formatSkillLabel(sk.name, sk, true);
                      const enabled = () => p.isSkillSavedEnabled(sk);
                      return (
                        <div
                          data-skill-row={sk.name}
                          class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
                        >
                          <SkillSummary
                            skill={sk}
                            active={enabled()}
                            showDisabledState
                            onInspect={() => inspectSkill(sk)}
                          />
                          <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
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
                              <RowConfirmDelete
                                ariaLabel={`Delete ${label()}`}
                                tip="Delete skill"
                                question={`Delete ${label()}?`}
                                confirmLabel="Delete"
                                disabled={!props.hostOnline()}
                                onConfirm={() =>
                                  p.deleteSkill({ name: sk.name, stem: sk.stem || sk.name })
                                }
                              />
                            </Show>
                            <Show when={sk.canDisable !== false}>
                              <span class="inline-flex items-center pl-1">
                                <Switch
                                  checked={enabled()}
                                  disabled={!props.hostOnline() || p.isSkillToggling(sk.name)}
                                  ariaLabel={`Toggle skill ${label()}`}
                                  onChange={(next) => void p.setSkillEnabled(sk.name, next)}
                                />
                              </span>
                            </Show>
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

          {/* Section 2: From plugins (one hairline panel per plugin) */}
          <Show when={showPluginSection()}>
            <section class="space-y-3" data-skills-section="plugin">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg-secondary">From plugins</h3>
                <span class="text-2xs text-fg-muted tabular-nums">
                  {pluginGroups().reduce((acc, g) => acc + g.skills.length, 0)}
                </span>
              </div>

              <div class="space-y-3">
                <For each={pluginGroups()}>
                  {(group) => {
                    const logoUrl = createMemo(() =>
                      group.plugin ? p.getLogoDataUrl(group.plugin) : undefined,
                    );
                    const activeCount = createMemo(() =>
                      group.parentEnabled
                        ? group.skills.filter((sk) => p.isSkillSavedEnabled(sk)).length
                        : 0,
                    );
                    const batchBusy = () =>
                      p.isPluginSkillsBusy(group.pluginDir) ||
                      group.allToggleableSkills.some((sk) => p.isSkillToggling(sk.name));
                    const allEnabled = () =>
                      group.allToggleableSkills.length > 0 &&
                      group.allToggleableSkills.every((sk) => p.isSkillSavedEnabled(sk));
                    const noneEnabled = () =>
                      group.allToggleableSkills.every((sk) => !p.isSkillSavedEnabled(sk));
                    const pluginStatus = () =>
                      group.plugin?.status ?? (group.parentEnabled ? "enabled" : "disabled");
                    const statusLabel = () =>
                      group.plugin ? pluginStatusMeta(group.plugin.status).label : "Disabled";

                    return (
                      <div
                        data-plugin-skill-group={group.pluginDir}
                        class="rounded-xl border border-border bg-surface overflow-hidden"
                      >
                        {/* Clean plugin group header */}
                        <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5 border-b border-border-subtle bg-surface-subtle/60 px-4 py-2">
                          <div class="flex items-center gap-2 min-w-0">
                            <div
                              class={`flex size-5 shrink-0 items-center justify-center overflow-hidden ${
                                logoUrl() ? "rounded border border-border-subtle bg-surface p-0.5" : ""
                              }`}
                            >
                              <Show
                                when={logoUrl()}
                                fallback={<Iconify icon="lucide:puzzle" size={13} class="text-fg-muted" />}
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
                            <span class="text-2xs text-fg-muted tabular-nums shrink-0">
                              {group.parentEnabled
                                ? `${activeCount()}/${group.skills.length} active`
                                : statusLabel()}
                            </span>
                          </div>

                          <div class="ml-auto flex shrink-0 items-center gap-1">
                            <Show
                              when={
                                group.parentEnabled &&
                                group.scope !== "workspace" &&
                                group.allToggleableSkills.length >= 2
                              }
                            >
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

                        {/* Whisper-quiet 1-line parent-disabled strip */}
                        <Show when={!group.parentEnabled}>
                          <div class="flex items-center justify-between gap-3 border-b border-border-subtle bg-surface-subtle/30 px-4 py-2">
                            <span class="flex items-center gap-2 text-xs text-fg-muted min-w-0 truncate">
                              <span
                                class={`size-1.5 shrink-0 rounded-full ${
                                  pluginStatus() === "disabled" ? "bg-fg-muted/50" : "bg-warning"
                                }`}
                                aria-hidden="true"
                              />
                              <span class="truncate">Plugin disabled</span>
                            </span>
                            <Show
                              when={pluginStatus() === "setup_needed"}
                              fallback={
                                <Show
                                  when={
                                    pluginStatus() === "trust_required" ||
                                    pluginStatus() === "reapproval_required"
                                  }
                                  fallback={
                                    <Button
                                      variant="secondary"
                                      size="xs"
                                      disabled={
                                        !props.hostOnline() ||
                                        Boolean(group.plugin && p.isPluginToggling(group.plugin))
                                      }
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
                                    {pluginStatus() === "reapproval_required"
                                      ? "Re-approve"
                                      : "Trust folder"}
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
                              return (
                                <div
                                  data-skill-row={sk.name}
                                  class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
                                >
                                  <SkillSummary
                                    skill={sk}
                                    active={effectiveOn()}
                                    onInspect={() => inspectSkill(sk)}
                                  />
                                  <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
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
                                        data-rc-tip={
                                          !group.parentEnabled
                                            ? "Enable parent plugin to change"
                                            : undefined
                                        }
                                      >
                                        <Switch
                                          checked={savedOn()}
                                          disabled={
                                            !props.hostOnline() ||
                                            !group.parentEnabled ||
                                            p.isPluginSkillsBusy(group.pluginDir) ||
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
                      </div>
                    );
                  }}
                </For>
              </div>
            </section>
          </Show>

          {/* Section 3: Built-in core skills (immutable, always enabled — zero switches/edit/delete) */}
          <Show when={showBuiltinSection()}>
            <section class="space-y-2" data-skills-section="builtin">
              <div class="flex items-center justify-between gap-2 px-0.5">
                <h3 class="text-xs font-medium text-fg-secondary">Built-in</h3>
                <span class="text-2xs text-fg-muted">Always enabled</span>
              </div>

              <div class="rounded-xl border border-border bg-surface overflow-hidden divide-y divide-border-subtle">
                <For each={builtinSkills()}>
                  {(sk) => {
                    const label = () => formatSkillLabel(sk.name, sk, true);
                    return (
                      <div
                        data-skill-row={sk.name}
                        class="rc-inventory-row flex min-w-0 items-center gap-3 px-4 py-3 hover:bg-surface-subtle/70 transition-colors"
                      >
                        <SkillSummary skill={sk} active onInspect={() => inspectSkill(sk)} />
                        <div class="rc-inventory-actions flex shrink-0 items-center gap-1">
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
