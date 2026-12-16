import { batch, createEffect, createSignal, untrack, useContext, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Skeleton } from "../../../ds/components/controls";
import { createGlide } from "../../../ds/motion/glide";
import { press } from "../../../ds/motion/press";
import { attachSortable } from "../../../sortable";
import { PluginsCtx, useComposerCtx, useModal, useSession, useUI } from "../../ctx";
import { FloatMenu } from "../FloatMenu";
import { MenuItem } from "../MenuItem";
import { SkillIcon } from "../SkillIcon";
import {
  allBaseSkillNames,
  baseMode,
  effectiveBaseSkills,
  formatSkillLabel,
  isBaseSkill,
  isGatedSkill,
  originalUsable,
  pruneUnsatisfiedGatedSkills,
  skillMatchesMode,
  splitPluginSkillName,
} from "../../utils/modeSkills";
import type { AccessMode } from "../../utils/settingsValidation";
import type { SkillConfig } from "../../types";

function formatUsableLabel(usable: string): string {
  if (usable === "yolo") return "always";
  if (usable === "deny") return "hidden";
  return usable;
}

export const ACCESS_MODE_SPECS: readonly {
  mode: AccessMode;
  short: string;
  label: string;
  recommended?: boolean;
  tip: string;
  description: string;
  icon: string;
}[] = [
  {
    mode: "auto",
    short: "Auto",
    label: "Auto",
    recommended: true,
    tip: "Permissions: Auto (sandboxed)",
    description:
      "Sandboxed to workspace. Runs safe edits & dev commands; asks on outside paths, secrets, network, or destructive actions.",
    icon: "lucide:shield-check",
  },
  {
    mode: "ask",
    short: "Ask",
    label: "Ask for approval",
    tip: "Permissions: Ask for approval",
    description:
      "Sandboxed to workspace. Asks before file writes, shell commands, network, or outside access.",
    icon: "lucide:hand",
  },
  {
    mode: "full",
    short: "Full",
    label: "Full access",
    tip: "Permissions: Full access",
    description:
      "Unrestricted workspace & host access. Runs all commands, file edits, and network requests without asking.",
    icon: "lucide:shield-alert",
  },
];

/** Enabled `base: true` skills from the daemon catalog form the mutually
 * exclusive primary selector (ordered by daemon `order`, then label). On
 * existing sessions, only base skills matching the session's locked base mode
 * are offered; drafts offer all enabled base skills. Base skills never appear
 * in the Additional skills list. */

export function ToolbarContext() {
  const c = useComposerCtx();
  const m = useModal();
  const s = useSession();
  const ui = useUI();
  const plugins = useContext(PluginsCtx);

  // Local draft state while the Mode & Skills popup is open: avoids lag/stutter
  // by deferring network sync and session re-snapshots until "Done" or close.
  const [draftSkills, setDraftSkills] = createSignal<string[]>([]);
  const [draftUsables, setDraftUsables] = createSignal<Record<string, string>>({});
  const [draftAgentMode, setDraftAgentMode] = createSignal<string>("");
  const [isEditing, setIsEditing] = createSignal(false);

  const isMenuOpen = () => c.modeMenuOpen();
  const effectiveSelectedSkills = () => (isEditing() ? draftSkills() : c.selectedSkills());
  const effectiveSkillUsables = () => (isEditing() ? draftUsables() : (c.skillUsables?.() ?? {}));
  const effectiveAgentMode = () => (isEditing() ? draftAgentMode() : c.agentMode());

  const arraysEqual = (a: string[], b: string[]) => a.length === b.length && a.every((v, i) => v === b[i]);
  const recordsEqual = (a: Record<string, string>, b: Record<string, string>) => {
    const aKeys = Object.keys(a);
    const bKeys = Object.keys(b);
    if (aKeys.length !== bKeys.length) return false;
    return aKeys.every((k) => a[k] === b[k]);
  };

  /** The selection as it was when the popup OPENED (or when a mode pick
   * last committed it). applyDraft sends only the user's delta against it,
   * so changes that arrived from the daemon meanwhile (an AI use_skill
   * activation, a once skill expiring at turn end) are never undone by
   * closing the popup. */
  let openSnapshot: { skills: string[]; usables: Record<string, string>; mode: string } = { skills: [], usables: {}, mode: "" };

  createEffect(() => {
    const open = isMenuOpen();
    if (open) {
      untrack(() => {
        const skills = [...c.selectedSkills()];
        const usables = { ...(c.skillUsables?.() ?? {}) };
        setDraftSkills(skills);
        setDraftUsables(usables);
        setDraftAgentMode(c.agentMode());
        openSnapshot = { skills, usables, mode: c.agentMode() };
        setIsEditing(true);
      });
    } else if (isEditing()) {
      untrack(() => {
        applyDraft();
      });
    }
  });

  function applyDraft() {
    if (!isEditing()) return;
    const targetSkills = draftSkills();
    const targetUsables = draftUsables();
    const targetMode = draftAgentMode();
    const base = openSnapshot;

    const userChangedSkills = !arraysEqual(targetSkills, base.skills);
    const userChangedUsables = !recordsEqual(targetUsables, base.usables);
    const modeChanged = targetMode !== "" && targetMode !== base.mode;
    if (!userChangedSkills && !userChangedUsables && !modeChanged) {
      setIsEditing(false);
      return;
    }

    // Rebase the user's edit onto the live selection: keep the draft order
    // for what the user kept or added, drop what left the live selection
    // meanwhile (unless the user added it in the popup), and append what
    // arrived meanwhile that the user never saw.
    const current = c.selectedSkills();
    const opened = new Set(base.skills);
    const live = new Set(current);
    const kept = targetSkills.filter((n) => !opened.has(n) || live.has(n));
    const arrived = current.filter((n) => !opened.has(n) && !targetSkills.includes(n));
    const nextSkills = pruneUnsatisfiedGatedSkills([...kept, ...arrived], m.savedSkills?.() ?? {});

    // Usables: only the keys the user actually changed in the popup.
    const nextUsables = { ...(c.skillUsables?.() ?? {}) };
    for (const key of new Set([...Object.keys(targetUsables), ...Object.keys(base.usables)])) {
      if (targetUsables[key] !== base.usables[key]) {
        if (targetUsables[key] === undefined) delete nextUsables[key];
        else nextUsables[key] = targetUsables[key];
      }
    }

    batch(() => {
      setIsEditing(false);
      if (modeChanged) {
        c.setAgentMode(targetMode as any);
      }
      c.syncSkills?.(nextSkills, nextUsables);
    });
    c.configureSession();
  }

  const savedCatalog = () => m.savedSkills?.() ?? {};
  const skillsLoaded = () => Boolean(m.skillsLoaded?.());
  const allBaseNames = () => allBaseSkillNames(savedCatalog());
  const isBaseEntry = (name: string) => isBaseSkill(savedCatalog()[name]) || allBaseNames().has(name);

  /** Enabled base skills for the current session/draft, purely metadata-driven. */
  function baseSkills(): SkillConfig[] {
    if (!skillsLoaded()) return [];
    const locked = s.draftMode() ? undefined : baseMode(effectiveAgentMode());
    return effectiveBaseSkills(savedCatalog(), locked);
  }

  /** On an existing session whose saved primary base skill was later disabled
   * or deleted, surface a subtle unavailable indicator while allowing the user
   * to switch cleanly to any enabled base skill of the same mode. */
  function unavailablePrimary(): { name: string; label: string; reason: "Disabled" | "Removed"; icon?: string } | null {
    if (s.draftMode() || !skillsLoaded()) return null;
    const sel0 = effectiveSelectedSkills()[0];
    if (!sel0) return null;
    if (baseSkills().some((sk) => sk.name === sel0)) return null;
    const saved = savedCatalog()[sel0];
    if (saved) {
      if (saved.base && saved.enabled === false) {
        return {
          name: sel0,
          label: formatSkillLabel(sel0, saved, true),
          reason: "Disabled",
          icon: saved.icon,
        };
      }
      return null;
    }
    if (baseSkills().length > 0) {
      return {
        name: sel0,
        label: formatSkillLabel(sel0, undefined, true),
        reason: "Removed",
      };
    }
    return null;
  }

  /** The ASK/YOLO selector is hidden when the primary (lowest-priority)
   * skill has approvalMode "yolo" — derived here from the daemon catalog
   * (with the daemon-sent session approvalMode as fallback). */
  function approvalSelectorHidden() {
    const primary = effectiveSelectedSkills()[0];
    const saved = savedCatalog();
    const ap = primary
      ? saved[primary]?.approvalMode ?? baseSkills().find((sk) => sk.name === primary)?.approvalMode
      : undefined;
    return ap === "yolo" || c.approvalMode?.() === "yolo";
  }

  /** Chooses one of the enabled base skills as the session's primary skill: it
   * goes first in the active order (lowest priority number) and atomically
   * replaces any other active base skill (including disabled/removed ones). */
  function chooseBaseSkill(name: string) {
    const spec = baseSkills().find((sk) => sk.name === name);
    if (!spec) return;
    const mode = baseMode(spec.mode);
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    const currentSkills = isEditing() ? draftSkills() : c.selectedSkills();
    const rest = currentSkills.filter((n) => n !== name && !isBaseEntry(n) && n !== unavail);
    const nextSkills = pruneUnsatisfiedGatedSkills([name, ...rest], saved);
    const nextUsables = isEditing() ? draftUsables() : undefined;
    const alreadyCommitted =
      arraysEqual(c.selectedSkills(), nextSkills) &&
      c.agentMode() === mode &&
      (!nextUsables || recordsEqual(nextUsables, c.skillUsables?.() ?? {}));
    if (alreadyCommitted && (!isEditing() || (arraysEqual(draftSkills(), nextSkills) && draftAgentMode() === mode))) {
      return;
    }
    batch(() => {
      if (isEditing()) {
        setDraftAgentMode(mode);
        setDraftSkills(nextSkills);
        // The pick commits the whole draft right away: it becomes the new
        // base, so closing the popup only sends what changes after it.
        openSnapshot = { skills: [...nextSkills], usables: { ...draftUsables() }, mode };
      }
      c.setAgentMode(mode);
      c.syncSkills?.(nextSkills, nextUsables);
    });
    c.configureSession();
  }

  /** Additional skills = everything except `base: true` skills, an existing
   * session's unavailable primary base skill, and conditional gated subskills.
   * Displayed order: selected (session priority order) first, then the rest by name. */
  function additionalSkills(): [string, SkillConfig | undefined][] {
    const saved = savedCatalog();
    const mode = effectiveAgentMode();
    const unavail = unavailablePrimary()?.name;
    const sel = effectiveSelectedSkills().filter(
      (n) => !isBaseEntry(n) && n !== unavail && !isGatedSkill(saved[n]),
    );
    const rest = Object.entries(saved)
      .filter(([_n, skill]) =>
        !isBaseSkill(skill) && !isGatedSkill(skill) && skill.enabled !== false && originalUsable(skill.usable) !== "never" && skillMatchesMode(skill, mode),
      )
      .map(([n]) => n)
      .filter((n) => !sel.includes(n))
      .sort();
    return [...sel, ...rest].map((n) => [n, saved[n]] as [string, SkillConfig | undefined]);
  }

  /** Drag-to-sort of the additional list: active visible skills keep their
   * order under the primary base skill; hidden gated subskills stay
   * preserved at the tail; unused rows are ignored. */
  function reorderAdditional(ids: string[]) {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    const isPrimary = (n: string) => isBaseEntry(n) || n === unavail;
    if (isEditing()) {
      const sel = draftSkills();
      const primary = sel.filter(isPrimary);
      const hidden = sel.filter((n) => !isPrimary(n) && isGatedSkill(saved[n]));
      const rest = ids.filter((n) => sel.includes(n) && !isPrimary(n) && !isGatedSkill(saved[n]));
      setDraftSkills([...primary, ...rest, ...hidden]);
    } else {
      const sel = c.selectedSkills();
      const primary = sel.filter(isPrimary);
      const hidden = sel.filter((n) => !isPrimary(n) && isGatedSkill(saved[n]));
      const rest = ids.filter((n) => sel.includes(n) && !isPrimary(n) && !isGatedSkill(saved[n]));
      c.syncSkills?.([...primary, ...rest, ...hidden]);
    }
  }

  function toggleAdditional(name: string) {
    const saved = savedCatalog();
    if (isEditing()) {
      const sel = draftSkills();
      const next = sel.includes(name)
        ? pruneUnsatisfiedGatedSkills(sel.filter((n) => n !== name), saved)
        : [...sel, name];
      setDraftSkills(next);
    } else {
      const sel = c.selectedSkills();
      const next = sel.includes(name)
        ? pruneUnsatisfiedGatedSkills(sel.filter((n) => n !== name), saved)
        : [...sel, name];
      c.syncSkills?.(next);
    }
  }

  /** Cycles a skill's session usable override within the locks of the
   * skill file's ORIGINAL: only an "ask" original may be pinned. The cycle
   * is ask → yolo → deny → ask, where "ask" (the original) is stored as
   * "inherit" — no override on the wire — so a session never round-trips
   * to a value the daemon would echo back differently. */
  function cycleSkillUsable(name: string, defaultUsable?: string) {
    if (originalUsable(defaultUsable) !== "ask") return;
    const order = ["ask", "yolo", "deny"];
    const idx = order.indexOf(shownUsable(name));
    const picked = order[(idx < 0 ? 0 : idx + 1) % order.length];
    const next = picked === "ask" ? "inherit" : picked;
    if (isEditing()) {
      setDraftUsables({ ...draftUsables(), [name]: next });
    } else {
      const map = { ...(c.skillUsables?.() ?? {}), [name]: next };
      c.syncSkills?.(c.selectedSkills(), map);
    }
  }

  /** The effective usable of an ask-original skill as the badge shows it:
   * no override ("inherit"/unset) is the original "ask". */
  function shownUsable(name: string): string {
    const v = effectiveSkillUsables()[name];
    return !v || v === "inherit" ? "ask" : v;
  }

  function activeBaseSkillName(): string {
    const sel0 = effectiveSelectedSkills()[0];
    if (sel0 && baseSkills().some((sk) => sk.name === sel0)) return sel0;
    if (unavailablePrimary()) return "";
    const base = baseMode(effectiveAgentMode());
    return baseSkills().find((sk) => baseMode(sk.mode) === base)?.name ?? baseSkills()[0]?.name ?? "";
  }

  function currentBaseSpec(): SkillConfig | undefined {
    const name = activeBaseSkillName();
    if (!name) return undefined;
    return baseSkills().find((sk) => sk.name === name);
  }

  function currentTriggerLabel(): string {
    const unavail = unavailablePrimary();
    if (unavail) return unavail.label;
    const spec = currentBaseSpec();
    if (spec) return formatSkillLabel(spec.name, spec, true);
    if (!skillsLoaded()) return c.agentMode() === "talk" ? "Talk" : "Mode";
    return c.agentMode() === "talk" ? "Talk" : "Agentic";
  }

  function additionalCount() {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    return c.selectedSkills().filter(
      (name) => !isBaseEntry(name) && name !== unavail && !isGatedSkill(saved[name]) && saved[name]?.enabled !== false,
    ).length;
  }

  function activeAdditionalCount() {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    return effectiveSelectedSkills().filter(
      (name) => !isBaseEntry(name) && name !== unavail && !isGatedSkill(saved[name]) && saved[name]?.enabled !== false,
    ).length;
  }

  function canReorderAdditional() {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    return effectiveSelectedSkills().filter((n) => !isBaseEntry(n) && n !== unavail && !isGatedSkill(saved[n])).length >= 2;
  }

  const PostureSection = () => {
    const [postureTrack, setPostureTrack] = createSignal<HTMLDivElement>();
    const [postureInd, setPostureInd] = createSignal<HTMLSpanElement>();
    const [hoveredMode, setHoveredMode] = createSignal<string | null>(null);
    createGlide({
      container: postureTrack,
      indicator: postureInd,
      target: () => {
        void activeBaseSkillName();
        void baseSkills().length;
        return postureTrack()?.querySelector<HTMLElement>('[role="menuitemradio"][aria-checked="true"]') ?? null;
      },
    });
    const captionSpec = () => {
      const h = hoveredMode();
      if (h) {
        const found = baseSkills().find((x) => x.name === h);
        if (found) return found;
      }
      return currentBaseSpec();
    };
    const isGridLayout = () => baseSkills().length >= 5;
    return (
      <Show
        when={skillsLoaded()}
        fallback={
          <div class="px-1.5 pt-1 pb-1.5 space-y-1.5" aria-busy="true">
            <div class="flex items-center justify-between px-0.5">
              <span class="text-2xs font-medium text-fg-muted">Mode</span>
            </div>
            <Skeleton class="h-8 w-full rounded-lg" />
          </div>
        }
      >
        <Show when={baseSkills().length > 0 || Boolean(unavailablePrimary())}>
          <div class="px-1.5 pt-1 pb-1.5">
            <div class="flex items-center justify-between px-0.5 pb-1.5">
              <span class="text-2xs font-medium text-fg-muted">Mode</span>
              <Show when={isGridLayout()}>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">
                  {baseSkills().length} modes
                </span>
              </Show>
            </div>

            <Show when={unavailablePrimary()}>
              {(unavail) => (
                <div
                  role="status"
                  class="mb-1.5 flex items-center justify-between gap-2 rounded-lg border border-[color-mix(in_oklab,var(--warning)_32%,var(--border))] bg-warning-subtle px-2.5 py-1.5 text-2xs"
                >
                  <span class="flex items-center gap-1.5 min-w-0 text-fg">
                    <SkillIcon icon={unavail().icon} isBase size={13} class="text-warning shrink-0" />
                    <span class="font-medium truncate">{unavail().label}</span>
                    <span class="text-warning shrink-0">· {unavail().reason}</span>
                  </span>
                  <Show when={baseSkills().length > 0}>
                    <span class="text-fg-muted shrink-0">Pick replacement</span>
                  </Show>
                </div>
              )}
            </Show>

            <Show when={baseSkills().length === 1 && !unavailablePrimary()}>
              <div role="status" aria-label="Agent mode">
                <For each={baseSkills()}>
                  {(mode) => (
                    <div class="w-full flex items-center gap-2.5 rounded-lg border border-border bg-surface-subtle px-2.5 py-1.5 text-left cursor-default">
                      <SkillIcon icon={mode.icon} isBase size={14} class="text-accent shrink-0" />
                      <span class="flex-1 min-w-0">
                        <span class="flex items-center gap-1.5">
                          <span class="text-xs font-medium text-fg">{formatSkillLabel(mode.name, mode, true)}</span>
                          <span class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-1.5 py-px text-2xs font-medium text-fg-muted">
                            <Iconify icon="lucide:lock" size={9} class="shrink-0" />
                            <span>Locked</span>
                          </span>
                        </span>
                        <Show when={mode.description}>
                          <span class="block text-2xs text-fg-muted mt-0.5 leading-snug">{mode.description}</span>
                        </Show>
                      </span>
                    </div>
                  )}
                </For>
              </div>
            </Show>

            <Show when={baseSkills().length >= 2 && baseSkills().length <= 4 || (baseSkills().length === 1 && Boolean(unavailablePrimary()))}>
              <div
                ref={setPostureTrack}
                data-glide=""
                role="menu"
                aria-label="Agent mode"
                onPointerLeave={() => setHoveredMode(null)}
                class="ui-segmented relative flex w-full items-center p-0.5 gap-0.5"
              >
                <span ref={setPostureInd} class="ui-segmented-indicator" aria-hidden="true" />
                <For each={baseSkills()}>
                  {(mode) => {
                    const active = () => activeBaseSkillName() === mode.name;
                    const label = () => formatSkillLabel(mode.name, mode, true);
                    return (
                      <button
                        type="button"
                        ref={press}
                        role="menuitemradio"
                        aria-checked={active()}
                        onPointerEnter={() => setHoveredMode(mode.name)}
                        onFocus={() => setHoveredMode(mode.name)}
                        onBlur={() => setHoveredMode((cur) => (cur === mode.name ? null : cur))}
                        onClick={() => chooseBaseSkill(mode.name)}
                        class={`ui-segment flex-auto min-w-0 px-2 py-1 text-xs font-medium flex items-center justify-center gap-1.5 rounded-inner cursor-pointer transition-colors ${
                          active() ? "text-fg" : "text-fg-muted hover:text-fg-secondary"
                        }`}
                      >
                        <SkillIcon
                          icon={mode.icon}
                          isBase
                          size={13}
                          class={active() ? "text-accent shrink-0" : "text-fg-muted shrink-0"}
                        />
                        <span class="truncate">{label()}</span>
                        <Show when={mode.description}>
                          <span class="sr-only">: {mode.description}</span>
                        </Show>
                      </button>
                    );
                  }}
                </For>
              </div>
              <Show when={captionSpec()?.description}>
                <div class="mt-1.5 px-0.5 flex items-start gap-1.5 text-2xs text-fg-muted min-h-[1rem]">
                  <span class="mt-1.5 h-1 w-1 rounded-full bg-accent shrink-0" aria-hidden="true" />
                  <span class="line-clamp-2 leading-snug">{captionSpec()?.description}</span>
                </div>
              </Show>
            </Show>

            <Show when={isGridLayout()}>
              <div
                role="menu"
                aria-label="Agent mode"
                data-base-skill-grid
                onPointerLeave={() => setHoveredMode(null)}
                class="grid grid-cols-2 gap-1 max-h-40 overflow-y-auto overscroll-contain pr-0.5"
              >
                <For each={baseSkills()}>
                  {(mode) => {
                    const active = () => activeBaseSkillName() === mode.name;
                    const label = () => formatSkillLabel(mode.name, mode, true);
                    const isTalkBase = () => baseMode(mode.mode) === "talk";
                    return (
                      <button
                        type="button"
                        ref={press}
                        role="menuitemradio"
                        aria-checked={active()}
                        onPointerEnter={() => setHoveredMode(mode.name)}
                        onFocus={() => setHoveredMode(mode.name)}
                        onBlur={() => setHoveredMode((cur) => (cur === mode.name ? null : cur))}
                        onClick={() => chooseBaseSkill(mode.name)}
                        class={`flex items-center gap-1.5 rounded-lg border px-2 py-1.5 text-left text-xs font-medium transition-colors cursor-pointer min-w-0 ${
                          active()
                            ? "border-[color-mix(in_oklab,var(--accent)_35%,var(--border))] bg-accent-subtle/60 text-fg"
                            : "border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg"
                        }`}
                      >
                        <SkillIcon
                          icon={mode.icon}
                          isBase
                          size={13}
                          class={active() ? "text-accent shrink-0" : "text-fg-muted shrink-0"}
                        />
                        <span class="truncate flex-1 min-w-0">{label()}</span>
                        <Show when={s.draftMode()}>
                          <span class="shrink-0 rounded-inner border border-border bg-surface-subtle px-1 py-px text-2xs font-normal text-fg-muted">
                            {isTalkBase() ? "Talk" : "Agentic"}
                          </span>
                        </Show>
                        <Show when={mode.description}>
                          <span class="sr-only">: {mode.description}</span>
                        </Show>
                      </button>
                    );
                  }}
                </For>
              </div>
              <Show when={captionSpec()?.description}>
                <div class="mt-1.5 px-0.5 flex items-start gap-1.5 text-2xs text-fg-muted min-h-[1rem]">
                  <span class="mt-1.5 h-1 w-1 rounded-full bg-accent shrink-0" aria-hidden="true" />
                  <span class="line-clamp-2 leading-snug">{captionSpec()?.description}</span>
                </div>
              </Show>
            </Show>
          </div>
        </Show>
      </Show>
    );
  };

  const additionalSkillList = () => (
    <>
      <div class="max-h-56 overflow-y-auto overscroll-contain">
        <ul role="group" aria-label="Additional skills" class="space-y-0.5" ref={(el) => attachSortable(el, { onReorder: reorderAdditional })}>
          <For each={additionalSkills()} fallback={<li class="px-2 py-2 text-xs text-fg-muted">No additional skills on this host.</li>}>
            {([name, skill]) => {
              const selected = () => effectiveSelectedSkills().includes(name);
              const { namespace } = splitPluginSkillName(name);
              const pluginNs = namespace || skill?.pluginName;
              const label = formatSkillLabel(name, skill);
              const usableLabel = () => formatUsableLabel(shownUsable(name));
              return (
                <li data-id={name} class="group/skill flex items-center gap-1 rounded-lg px-1 py-0.5 hover:bg-surface-muted transition-colors">
                  <Show when={canReorderAdditional()}>
                    <Show
                      when={selected()}
                      fallback={<span class="w-5 shrink-0" aria-hidden="true" />}
                    >
                      <button
                        type="button"
                        data-handle
                        aria-label={`Reorder ${name}`}
                        data-rc-tip="Drag to reorder"
                        class={`shrink-0 p-1 rounded-inner text-fg-muted hover:text-fg cursor-grab active:cursor-grabbing transition-opacity ${
                          ui.isMobile() ? "opacity-60" : "opacity-0 group-hover/skill:opacity-70 focus-visible:opacity-100"
                        }`}
                        onClick={(e) => e.stopPropagation()}
                      >
                        <Iconify icon="lucide:grip-vertical" size={13} />
                      </button>
                    </Show>
                  </Show>
                  <div class="flex-1 flex min-w-0">
                    <button
                      type="button"
                      ref={press}
                      role="menuitemcheckbox"
                      aria-checked={selected()}
                      onClick={() => toggleAdditional(name)}
                      class={`flex-1 min-w-0 py-0.5 pr-1.5 flex items-center gap-2 text-left cursor-pointer ${canReorderAdditional() ? "" : "pl-1"}`}
                    >
                      <span
                        aria-hidden="true"
                        class={`flex h-3.5 w-3.5 shrink-0 items-center justify-center rounded border transition-colors ${
                          selected()
                            ? "border-accent bg-accent text-accent-foreground"
                            : "border-border-strong bg-surface group-hover/skill:border-fg-muted"
                        }`}
                      >
                        <Show when={selected()}>
                          <Iconify icon="lucide:check" size={10} />
                        </Show>
                      </span>
                      <SkillIcon
                        icon={skill?.icon}
                        size={13}
                        class={selected() ? "text-accent shrink-0" : "text-fg-muted shrink-0"}
                      />
                      <span class="flex-1 min-w-0">
                        <span class="flex items-center gap-1.5 min-w-0">
                          <Show when={pluginNs}>
                            <span
                              data-rc-tip={`Plugin: ${skill?.pluginDisplayName || pluginNs}`}
                              class="shrink-0 rounded-inner border border-border bg-surface-subtle px-1 py-px font-mono text-2xs text-fg-muted max-w-24 truncate"
                            >
                              {pluginNs}
                            </span>
                          </Show>
                          <span
                            data-rc-tip={label !== name ? name : undefined}
                            class={`text-xs truncate ${label === name ? "font-mono" : ""} ${selected() ? "font-medium text-fg" : "text-fg-secondary"}`}
                          >
                            {label}
                          </span>
                        </span>
                        <Show when={skill?.description}>
                          <span class="block text-2xs text-fg-muted leading-tight truncate mt-0.5">
                            {skill?.description}
                          </span>
                        </Show>
                      </span>
                    </button>
                  </div>
                  <Show when={originalUsable(skill?.usable) === "ask"}>
                    <button
                      type="button"
                      ref={press}
                      aria-label={`Change activation policy for ${name}: ${usableLabel()}`}
                      data-rc-tip={`Activation policy: ${usableLabel()} (click to cycle)`}
                      onClick={(e) => { e.stopPropagation(); cycleSkillUsable(name, skill?.usable); }}
                      class={`shrink-0 rounded-inner border px-1.5 py-0.5 font-mono text-2xs font-medium leading-none transition-colors cursor-pointer ${
                        shownUsable(name) === "yolo"
                          ? "border-[color-mix(in_oklab,var(--warning)_32%,var(--border))] bg-warning-subtle text-warning hover:opacity-90"
                          : shownUsable(name) === "deny"
                          ? "border-[color-mix(in_oklab,var(--danger)_32%,var(--border))] bg-danger-subtle text-danger hover:opacity-90"
                          : "border-border bg-surface-subtle text-fg-secondary hover:bg-surface-muted hover:text-fg"
                      }`}
                    >
                      {usableLabel()}
                    </button>
                  </Show>
                  <Show when={originalUsable(skill?.usable) === "yolo"}>
                    <span data-rc-tip="Always usable without asking" class="shrink-0 rounded-inner border border-[color-mix(in_oklab,var(--warning)_26%,var(--border))] bg-warning-subtle px-1.5 py-0.5 font-mono text-2xs font-medium leading-none text-warning">always</span>
                  </Show>
                  <Show when={originalUsable(skill?.usable) === "deny"}>
                    <span data-rc-tip="Hidden from model auto-activation" class="shrink-0 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs font-medium leading-none text-fg-muted">hidden</span>
                  </Show>
                </li>
              );
            }}
          </For>
        </ul>
      </div>
      <Show when={(m.skillErrors?.() ?? []).length > 0}>
        <div role="status" class="mt-1.5 rounded-lg border border-[color-mix(in_oklab,var(--warning)_32%,var(--border))] bg-warning-subtle px-2.5 py-2 text-2xs text-warning">
          <div class="flex items-center gap-1.5 font-medium">
            <Iconify icon="lucide:circle-alert" size={12} class="shrink-0" />
            <span>{(m.skillErrors?.() ?? []).length === 1 ? "1 skill file failed to load" : `${(m.skillErrors?.() ?? []).length} skill files failed to load`}</span>
          </div>
          <ul class="mt-1 max-h-40 overflow-y-auto overscroll-contain space-y-1 text-fg-secondary font-mono text-2xs">
            <For each={m.skillErrors?.() ?? []}>
              {(err) => (
                <li class="line-clamp-2 break-words" data-rc-tip={err.length > 80 ? err : undefined}>
                  {err}
                </li>
              )}
            </For>
          </ul>
        </div>
      </Show>
      <Show when={ui.openPluginsView}>
        <div class="mt-1.5 -mx-1.5 border-t border-border-subtle pt-1 px-1.5">
          <button
            type="button"
            ref={press}
            onClick={() => {
              applyDraft();
              c.setModeMenuOpen(false);
              ui.openPluginsView?.({ tab: "skills" });
            }}
            class="w-full flex items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-xs text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
          >
            <span class="inline-flex items-center gap-1.5 min-w-0">
              <Iconify icon="lucide:sparkles" size={12} class="shrink-0 text-fg-muted" />
              <span class="truncate">Manage skills & plugins…</span>
            </span>
            <Show when={plugins && (plugins.errorCount() > 0 || plugins.warningCount() > 0)}>
              <span
                class={`inline-flex items-center gap-1 rounded-inner px-1.5 py-px text-2xs font-medium shrink-0 ${
                  plugins!.errorCount() > 0
                    ? "bg-danger-subtle text-danger"
                    : "bg-warning-subtle text-warning"
                }`}
              >
                {plugins!.errorCount() > 0
                  ? `${plugins!.errorCount()} ${plugins!.errorCount() === 1 ? "error" : "errors"}`
                  : `${plugins!.warningCount()} ${plugins!.warningCount() === 1 ? "notice" : "notices"}`}
              </span>
            </Show>
          </button>
        </div>
      </Show>
    </>
  );

  const currentAccessSpec = () =>
    ACCESS_MODE_SPECS.find((item) => item.mode === c.accessMode()) ?? ACCESS_MODE_SPECS[0]!;

  const permissionsList = (closeOnPick: boolean) => (
    <div role="menu" aria-label="Agent permissions" class="space-y-1 pb-0.5">
      <For each={ACCESS_MODE_SPECS}>
        {(access) => {
          const active = () => c.accessMode() === access.mode;
          const isFull = access.mode === "full";
          const isAuto = access.mode === "auto";
          return (
            <button
              type="button"
              ref={press}
              role="menuitemradio"
              data-access-option={access.mode}
              aria-checked={active()}
              onClick={() => {
                if (c.accessMode() !== access.mode) {
                  c.setAccessMode(access.mode);
                  c.configureSession();
                }
                if (closeOnPick) c.setAccessMenuOpen(false);
              }}
              class={`w-full flex items-start gap-2.5 px-2.5 py-2 text-left rounded-lg border transition-colors cursor-pointer ${
                active()
                  ? isFull
                    ? "border-[color-mix(in_oklab,var(--warning)_30%,var(--border))] bg-warning-subtle text-warning"
                    : isAuto
                      ? "border-[color-mix(in_oklab,var(--accent)_28%,var(--border))] bg-accent-subtle/60 text-fg"
                      : "border-border bg-surface-subtle text-fg"
                  : isFull
                    ? "border-transparent hover:bg-warning-subtle text-fg-secondary"
                    : "border-transparent hover:bg-surface-muted text-fg-secondary"
              }`}
            >
              <Iconify
                icon={access.icon}
                size={15}
                class={`mt-0.5 shrink-0 ${
                  isFull
                    ? "text-warning"
                    : isAuto
                      ? active()
                        ? "text-accent"
                        : "text-accent/80"
                      : active()
                        ? "text-fg"
                        : "text-fg-muted"
                }`}
              />
              <span class="flex-1 min-w-0">
                <span class="flex flex-wrap items-center gap-1.5">
                  <span class={`text-xs font-medium ${isFull ? "text-warning" : "text-fg"}`}>
                    {access.label}
                  </span>
                  <Show when={access.recommended}>
                    <span class="inline-flex items-center rounded-inner border border-accent/30 bg-accent-subtle px-1.5 py-px text-2xs font-medium leading-tight text-accent">
                      Recommended
                    </span>
                  </Show>
                </span>
                <span class="block mt-0.5 text-2xs leading-snug text-fg-muted">
                  {access.description}
                </span>
              </span>
              <span class="w-4 mt-0.5 flex items-center justify-end shrink-0">
                <Show when={active()}>
                  <Iconify
                    icon="lucide:check"
                    size={13}
                    class={isFull ? "text-warning shrink-0" : "text-accent shrink-0"}
                  />
                </Show>
              </span>
            </button>
          );
        }}
      </For>
    </div>
  );

  const triggerIcon = () => unavailablePrimary()?.icon ?? currentBaseSpec()?.icon;
  const triggerFallbackIcon = () =>
    c.agentMode() === "talk" ? "lucide:message-circle" : "lucide:layers";

  return (
<>
<div class="shrink-0">
  <button
    type="button"
    ref={(el) => {
      c.addBtn = el;
      press(el);
    }}
    data-menubtn
    aria-expanded={c.addContextOpen()}
    onClick={(e) => {
      e.stopPropagation();
      const next = !c.addContextOpen();
      ui.closeMenus();
      c.setAddContextOpen(next);
    }}
    class="rc-composer-add relative inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-full text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
    data-rc-tip="Add context"
    aria-label="Add context"
  >
    <Iconify icon="lucide:plus" size={15} />
  </button>
  <FloatMenu
    anchor={() => c.addBtn}
    open={c.addContextOpen()}
    onClose={() => c.setAddContextOpen(false)}
    role="dialog"
    aria-label="Add context"
    placement="top-start"
    width={ui.isMobile() ? "min(15rem, calc(100vw - 1.25rem))" : "13rem"}
  >
    <MenuItem
      icon="lucide:paperclip"
      onClick={() => {
        c.setAddContextOpen(false);
        document.querySelector<HTMLInputElement>("#rc-file-input")?.click();
      }}
    >
      <span>Attach files</span>
    </MenuItem>
    <MenuItem
      icon="lucide:at-sign"
      onClick={() => {
        c.setAddContextOpen(false);
        c.mentions.begin();
        try {
          document.querySelector<HTMLTextAreaElement>("#rc-composer")?.focus();
        } catch {}
      }}
    >
      <span>Mentions</span>
    </MenuItem>
    <MenuItem
      icon="lucide:slash"
      onClick={() => {
        c.setAddContextOpen(false);
        const cur = c.inputPrompt();
        const trimmed = cur.trim();
        if (!trimmed) {
          c.setInputPrompt("/");
        } else if (!trimmed.startsWith("/")) {
          ui.toast?.("Clear or send your draft before running a slash command", "ok");
        }
        try {
          const el = document.querySelector<HTMLTextAreaElement>("#rc-composer");
          el?.focus();
          if (el && (!trimmed || trimmed.startsWith("/"))) {
            el.setSelectionRange(el.value.length, el.value.length);
          }
        } catch {}
      }}
    >
      <span>Actions</span>
    </MenuItem>
  </FloatMenu>
</div>

<div class="min-w-0 shrink">
  <button
    type="button"
    ref={(el) => {
      c.modeBtn = el;
      press(el);
    }}
    data-menubtn
    data-rc-tip="Mode & skills"
    aria-label={`Agent mode and skills: ${currentTriggerLabel()}${additionalCount() > 0 ? ` +${additionalCount()}` : ""}`}
    aria-expanded={c.modeMenuOpen()}
    onClick={(e) => {
      e.stopPropagation();
      const next = !c.modeMenuOpen();
      ui.closeMenus();
      c.setModeMenuOpen(next);
    }}
    class={
      ui.isMobile()
        ? "rc-composer-icon-btn relative inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-lg text-fg-secondary hover:text-fg hover:bg-surface-muted transition-colors cursor-pointer"
        : "relative h-7 max-w-full min-w-0 inline-flex items-center justify-center sm:justify-start gap-1.5 rounded-lg w-7 px-0 sm:w-auto sm:px-2 text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-muted transition-colors cursor-pointer"
    }
  >
    <SkillIcon
      icon={triggerIcon()}
      isBase
      fallback={triggerFallbackIcon()}
      size={ui.isMobile() ? 14 : 13}
      class={unavailablePrimary() ? "text-warning shrink-0" : "text-accent shrink-0"}
    />
    <Show when={additionalCount() > 0}>
      <span
        aria-hidden="true"
        class={`${ui.isMobile() ? "" : "sm:hidden "}pointer-events-none absolute top-1 right-1 h-1.5 w-1.5 rounded-full bg-accent ring-1 ring-surface`}
      />
    </Show>
    <Show when={!ui.isMobile()}>
      <span class="hidden sm:inline-flex items-center min-w-0">
        <span class="truncate max-w-[8.5rem] md:max-w-[11rem]">{currentTriggerLabel()}</span>
        <Show when={additionalCount() > 0}>
          <span class="font-mono text-2xs text-accent shrink-0 whitespace-pre">{` +${additionalCount()}`}</span>
        </Show>
      </span>
      <span class="hidden sm:inline-flex shrink-0">
        <Iconify
          icon="lucide:chevron-down"
          size={11}
          class={`shrink-0 text-fg-muted transition-transform duration-150 ${c.modeMenuOpen() ? "rotate-180" : ""}`}
        />
      </span>
    </Show>
  </button>
  <FloatMenu
    anchor={() => c.modeBtn}
    open={c.modeMenuOpen()}
    onClose={() => c.setModeMenuOpen(false)}
    role="dialog"
    aria-label="Mode & skills"
    placement="top-start"
    width={ui.isMobile() ? "min(24rem, calc(100vw - 1rem))" : "min(24.5rem, calc(100vw - 1.5rem))"}
  >
    <div class="-mx-1.5 -mt-1.5 mb-1 flex items-center justify-between px-3 py-1 border-b border-border-subtle">
      <span class="font-medium text-xs text-fg">Mode & skills</span>
      <button
        type="button"
        ref={press}
        onClick={() => {
          applyDraft();
          c.setModeMenuOpen(false);
        }}
        class="px-1.5 py-0.5 rounded-md hover:bg-surface-muted text-fg-secondary hover:text-fg font-medium text-xs cursor-pointer transition-colors"
      >
        Done
      </button>
    </div>
    <PostureSection />
    <div class={`${!skillsLoaded() || baseSkills().length > 0 || Boolean(unavailablePrimary()) ? "mt-1 -mx-1.5 border-t border-border-subtle pt-1.5 px-1.5" : "pt-1"}`}>
      <div class="flex items-center justify-between px-1.5 pb-1">
        <span class="text-2xs font-medium text-fg-muted">Additional skills</span>
        <Show when={additionalSkills().length > 0}>
          <span class="font-mono text-2xs text-fg-muted tabular-nums">
            {activeAdditionalCount()}/{additionalSkills().length} active
          </span>
        </Show>
      </div>
      {additionalSkillList()}
    </div>
  </FloatMenu>
</div>

<Show when={!approvalSelectorHidden()}>
<div class="shrink-0">
  <button
    type="button"
    ref={(el) => {
      c.accessBtn = el;
      press(el);
    }}
    data-menubtn
    data-access-mode={c.accessMode()}
    data-rc-tip={currentAccessSpec().tip}
    aria-label={`Agent permissions: ${currentAccessSpec().label}`}
    aria-expanded={c.accessMenuOpen()}
    onClick={(e) => {
      e.stopPropagation();
      const next = !c.accessMenuOpen();
      ui.closeMenus();
      c.setAccessMenuOpen(next);
    }}
    class={
      ui.isMobile()
        ? "rc-composer-icon-btn relative inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-lg cursor-pointer transition-colors hover:bg-surface-muted"
        : `relative h-7 w-7 px-0 sm:w-auto sm:px-2 shrink-0 inline-flex items-center justify-center sm:justify-start gap-1.5 rounded-lg text-xs font-medium cursor-pointer transition-colors hover:bg-surface-muted ${
            c.accessMode() === "full"
              ? "text-warning"
              : c.accessMode() === "auto"
                ? "text-fg hover:text-fg"
                : "text-fg-secondary hover:text-fg"
          }`
    }
  >
    <Iconify
      icon={currentAccessSpec().icon}
      size={ui.isMobile() ? 14 : 13}
      class={
        c.accessMode() === "full"
          ? "text-warning shrink-0"
          : c.accessMode() === "auto"
            ? "text-accent shrink-0"
            : ui.isMobile()
              ? "text-fg-secondary shrink-0"
              : "text-fg-muted shrink-0"
      }
    />
    <Show when={!ui.isMobile()}>
      <span class="hidden sm:inline-flex items-center gap-1.5">
        <span>{currentAccessSpec().short}</span>
        <Iconify
          icon="lucide:chevron-down"
          size={11}
          class={`shrink-0 text-fg-muted transition-transform duration-150 ${c.accessMenuOpen() ? "rotate-180" : ""}`}
        />
      </span>
    </Show>
  </button>
  <FloatMenu
    anchor={() => c.accessBtn}
    open={c.accessMenuOpen()}
    onClose={() => c.setAccessMenuOpen(false)}
    aria-label="Permissions"
    placement="top-start"
    width={ui.isMobile() ? "min(22.5rem, calc(100vw - 1rem))" : "min(23rem, calc(100vw - 1.5rem))"}
  >
    <p class="-mx-1.5 -mt-1.5 mb-1.5 px-3 py-1.5 text-2xs font-medium text-fg-muted border-b border-border-subtle">Permissions</p>
    {permissionsList(true)}
  </FloatMenu>
</div>
</Show>
</>
  );
}
