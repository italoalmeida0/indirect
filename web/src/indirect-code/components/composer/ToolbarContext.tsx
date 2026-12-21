import { batch, createEffect, createMemo, createSignal, onCleanup, onMount, untrack, useContext, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Skeleton } from "../../../ds/components/controls";
import { createGlide } from "../../../ds/motion/glide";
import { press } from "../../../ds/motion/press";
import { attachSortable } from "../../../sortable";
import { GoalCtx, PluginsCtx, useComposerCtx, useModal, useSession, useUI } from "../../ctx";
import { FloatMenu } from "../FloatMenu";
import { MenuItem } from "../MenuItem";
import { SkillIcon } from "../SkillIcon";
import { canShowSetGoalAction } from "../../utils/goalEvents";
import { isAppBuilderSession, isChildSessionKind, isHarnessAssistantSession } from "../../store/sessions";
import {
  allBaseSkillNames,
  baseMode,
  effectiveBaseSkills,
  formatSkillDescription,
  formatSkillLabel,
  isBaseSkill,
  isGatedSkill,
  mergeSkillEdits,
  originalUsable,
  pruneUnsatisfiedGatedSkills,
  skillMatchesMode,
  splitPluginSkillName,
} from "../../utils/modeSkills";
import type { AccessMode } from "../../utils/settingsValidation";
import type { SkillConfig } from "../../types";

const INTERNAL_CHILD_PROFILES = new Set([
  "subagent_general",
  "subagent_explore",
  "swarm_worker",
  "swarm_monitor",
]);

const MONITOR_BLOCKED_ADDONS = new Set([
  "subagents",
  "generative_ui_agentic",
  "generative_ui_talk",
]);

const PLUGIN_ACRONYMS: Record<string, string> = {
  ui: "UI",
  api: "API",
  cli: "CLI",
  sql: "SQL",
  css: "CSS",
  html: "HTML",
  json: "JSON",
  llm: "LLM",
  mcp: "MCP",
  sdk: "SDK",
  url: "URL",
  http: "HTTP",
  ai: "AI",
};

function formatPluginDisplayName(skill: SkillConfig | undefined, fallbackSlug: string | undefined): string {
  const custom = skill?.pluginDisplayName?.trim();
  if (custom) return custom;
  const slug = (fallbackSlug || "").trim();
  if (!slug) return "";
  return slug
    .split(/[_-]+/)
    .filter(Boolean)
    .map((part) => {
      const lower = part.toLowerCase();
      if (PLUGIN_ACRONYMS[lower]) return PLUGIN_ACRONYMS[lower];
      return lower.charAt(0).toUpperCase() + lower.slice(1);
    })
    .join(" ");
}

function formatUsableLabel(usable: string): string {
  if (usable === "yolo") return "Auto";
  if (usable === "deny") return "Manual";
  if (usable === "ask") return "Ask";
  return usable;
}

function formatUsableTip(usable: string, interactive: boolean): string {
  const suffix = interactive ? " (click to change)" : "";
  if (usable === "yolo") return `AI activates automatically${suffix}`;
  if (usable === "deny") return `Manual only — enabled when checked${suffix}`;
  return `AI asks before activating${suffix}`;
}

function navigateGridRadios(container: HTMLElement, target: HTMLElement, key: string): HTMLButtonElement | null {
  const buttons = Array.from(container.querySelectorAll<HTMLButtonElement>('[role="menuitemradio"]'));
  const index = buttons.indexOf(target as HTMLButtonElement);
  if (index < 0) return null;
  if (key === "ArrowRight") return buttons[index + 1] ?? null;
  if (key === "ArrowLeft") return buttons[index - 1] ?? null;
  if (key === "Home") return buttons[0] ?? null;
  if (key === "End") return buttons[buttons.length - 1] ?? null;
  if (key !== "ArrowDown" && key !== "ArrowUp") return null;

  const rows: { top: number; items: HTMLButtonElement[] }[] = [];
  for (const btn of buttons) {
    const top = btn.getBoundingClientRect().top;
    const row = rows.find((r) => Math.abs(r.top - top) < 8);
    if (row) row.items.push(btn);
    else rows.push({ top, items: [btn] });
  }
  const rowIdx = rows.findIndex((r) => r.items.includes(target as HTMLButtonElement));
  if (rowIdx < 0) return null;
  const colIdx = rows[rowIdx]!.items.indexOf(target as HTMLButtonElement);
  const nextRow = rows[rowIdx + (key === "ArrowDown" ? 1 : -1)];
  if (!nextRow) return null;
  return nextRow.items[Math.min(colIdx, nextRow.items.length - 1)] ?? null;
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
    icon: "iconoven:shield-check",
  },
  {
    mode: "ask",
    short: "Ask",
    label: "Ask for approval",
    tip: "Permissions: Ask for approval",
    description:
      "Sandboxed to workspace. Asks before file writes, shell commands, network, or outside access.",
    icon: "iconoven:hand-stop",
  },
  {
    mode: "full",
    short: "Full",
    label: "Full access",
    tip: "Permissions: Full access",
    description:
      "Skips workspace sandbox prompts for commands, file edits, and network requests. High-risk safety guards, explicit rules, and protected secrets still apply.",
    icon: "iconoven:shield-alert",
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
  const goal = useContext(GoalCtx);

  // Local draft state while the Mode & skills popover is open: avoids lag/stutter
  // by committing base-mode switches immediately and flushing additional-skill
  // edits cleanly on close (outside click, Escape, trigger toggle, or navigate).
  const [draftSkills, setDraftSkills] = createSignal<string[]>([]);
  const [draftUsables, setDraftUsables] = createSignal<Record<string, string>>({});
  const [draftAgentMode, setDraftAgentMode] = createSignal<string>("");
  const [isEditing, setIsEditing] = createSignal(false);

  const effectiveSelectedSkills = () => (isEditing() ? draftSkills() : c.selectedSkills());
  const effectiveSkillUsables = () => (isEditing() ? draftUsables() : (c.skillUsables?.() ?? {}));
  const effectiveAgentMode = () => (isEditing() ? draftAgentMode() : c.agentMode());
  const isChildSession = () => Boolean(s.isChildView?.());
  const isHarnessAssistant = createMemo<boolean>(() => {
    if (isChildSession()) return false;
    if (s.isHarnessAssistant?.()) return true;
    if (s.draftMode()) return false;
    return (
      isHarnessAssistantSession(s.activeSession?.()) ||
      effectiveSelectedSkills()[0] === "harness_assistant"
    );
  });
  const isAppBuilder = createMemo<boolean>(() => {
    if (s.draftMode() || isChildSession()) return false;
    return (
      isAppBuilderSession(s.activeSession?.()) ||
      effectiveSelectedSkills()[0] === "app_builder"
    );
  });
  const isLockedRole = () => isHarnessAssistant() || isAppBuilder();
  const isMenuOpen = () => !isLockedRole() && c.modeMenuOpen();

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
  let editingSession: string | null | undefined;
  const liveSelection = () => ({ skills: c.selectedSkills(), usables: c.skillUsables?.() ?? {} });

  createEffect(() => {
    const open = isMenuOpen();
    if (open) {
      untrack(() => {
        editingSession = s.activeSessionId?.();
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
    if (isLockedRole()) {
      setIsEditing(false);
      return;
    }
    if (editingSession !== s.activeSessionId?.()) {
      setIsEditing(false);
      return;
    }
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

    const next = mergeSkillEdits(base, { skills: targetSkills, usables: targetUsables }, liveSelection(), savedCatalog());

    batch(() => {
      setIsEditing(false);
      if (modeChanged) {
        c.setAgentMode(targetMode as any);
      }
      c.syncSkills?.(next.skills, next.usables);
    });
    c.configureSession();
  }

  const savedCatalog = () => m.savedSkills?.() ?? {};
  const skillsLoaded = () => Boolean(m.skillsLoaded?.());
  const allBaseNames = createMemo(() => allBaseSkillNames(savedCatalog()));
  const isBaseEntry = (name: string) => isBaseSkill(savedCatalog()[name]) || allBaseNames().has(name);

  const activeChildProfileName = () => {
    const explicit = (s.activeSession?.()?.agentProfile || "").trim();
    if (explicit) return explicit;
    return effectiveSelectedSkills().find((n) => INTERNAL_CHILD_PROFILES.has(n)) ?? "";
  };

  const isInternalChildProfile = (name: string): boolean => {
    if (!name) return false;
    if (INTERNAL_CHILD_PROFILES.has(name)) return true;
    const explicit = (s.activeSession?.()?.agentProfile || "").trim();
    if (explicit && name === explicit) return true;
    const saved = savedCatalog()[name];
    if (saved && originalUsable(saved.usable) === "never") return true;
    return false;
  };

  const isMonitorSession = (): boolean => {
    if (!isChildSession()) return false;
    const sess = s.activeSession?.();
    const profile = (sess?.agentProfile || activeChildProfileName()).toLowerCase();
    const role = (sess?.agentRole || "").toLowerCase();
    return profile === "swarm_monitor" || role === "monitor";
  };

  function childRoleMeta(): { title: string; shortLabel: string; icon: string } {
    const sess = s.activeSession?.();
    const profile = (sess?.agentProfile || activeChildProfileName()).toLowerCase();
    const role = (sess?.agentRole || "").toLowerCase();
    const isSwarm =
      sess?.kind === "swarm_worker" ||
      profile === "swarm_worker" ||
      profile === "swarm_monitor" ||
      Boolean(sess?.swarmId);
    if (isSwarm) {
      if (profile === "swarm_monitor" || role === "monitor") {
        return { title: "Swarm monitor", shortLabel: "Monitor", icon: "iconoven:network" };
      }
      return { title: "Swarm worker", shortLabel: "Worker", icon: "iconoven:network" };
    }
    if (profile === "subagent_explore" || role === "explore") {
      return { title: "Subagent · explore", shortLabel: "Explore", icon: "iconoven:git-fork" };
    }
    const displayRole = role && role !== "subagent" ? role : "general";
    const shortLabel = displayRole.charAt(0).toUpperCase() + displayRole.slice(1);
    return {
      title: `Subagent · ${displayRole}`,
      shortLabel,
      icon: "iconoven:git-fork",
    };
  }

  /** Enabled base skills for the current session/draft, purely metadata-driven. */
  const baseSkills = createMemo<SkillConfig[]>(() => {
    if (isChildSession() || isLockedRole() || !skillsLoaded()) return [];
    const locked = s.draftMode() ? undefined : baseMode(effectiveAgentMode());
    return effectiveBaseSkills(savedCatalog(), locked);
  });

  /** On an existing session whose saved primary base skill was later disabled
   * or deleted, surface a subtle unavailable indicator while allowing the user
   * to switch cleanly to any enabled base skill of the same mode. */
  const unavailablePrimary = createMemo<{
    name: string;
    label: string;
    reason: "Disabled" | "Removed";
    icon?: string;
  } | null>(() => {
    if (isChildSession() || isLockedRole() || s.draftMode() || !skillsLoaded()) return null;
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
  });

  const activeBaseSkillName = createMemo<string>(() => {
    const sel0 = effectiveSelectedSkills()[0];
    if (sel0 && baseSkills().some((sk) => sk.name === sel0)) return sel0;
    if (unavailablePrimary()) return "";
    const base = baseMode(effectiveAgentMode());
    return baseSkills().find((sk) => baseMode(sk.mode) === base)?.name ?? baseSkills()[0]?.name ?? "";
  });

  const isIncompatibleAdditionalSkill = (name: string): boolean => {
    if (!name) return false;
    if (name === "subagents" && (isChildSession() || activeBaseSkillName() === "swarm")) {
      return true;
    }
    if (isMonitorSession() && MONITOR_BLOCKED_ADDONS.has(name)) {
      return true;
    }
    return false;
  };

  /** The ASK/YOLO selector is hidden when the primary (lowest-priority)
   * skill has approvalMode "yolo" — derived here from the daemon catalog
   * (with the daemon-sent session approvalMode as fallback). */
  function approvalSelectorHidden() {
    if (isAppBuilder()) return true;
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
    if (isLockedRole()) return;
    if (isEditing() && editingSession !== s.activeSessionId?.()) {
      c.setModeMenuOpen(false);
      return;
    }
    const spec = baseSkills().find((sk) => sk.name === name);
    if (!spec) return;
    const mode = baseMode(spec.mode);
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    const currentSkills = isEditing() ? draftSkills() : c.selectedSkills();
    const rest = currentSkills.filter(
      (n) =>
        n !== name &&
        !isBaseEntry(n) &&
        n !== unavail &&
        !(name === "swarm" && n === "subagents"),
    );
    const draftUsableMap = { ...effectiveSkillUsables() };
    if (name === "swarm") delete draftUsableMap.subagents;
    const draft = { skills: [name, ...rest], usables: draftUsableMap };
    const merged = mergeSkillEdits(
      isEditing() ? openSnapshot : liveSelection(), draft, liveSelection(), saved, name,
    );
    const nextSkills =
      name === "swarm" ? merged.skills.filter((n) => n !== "subagents") : merged.skills;
    const nextUsables = { ...merged.usables };
    if (name === "swarm") delete nextUsables.subagents;
    const alreadyCommitted =
      arraysEqual(c.selectedSkills(), nextSkills) &&
      c.agentMode() === mode &&
      recordsEqual(nextUsables, c.skillUsables?.() ?? {});
    if (alreadyCommitted && (!isEditing() || (arraysEqual(draftSkills(), nextSkills) && draftAgentMode() === mode))) {
      return;
    }
    batch(() => {
      if (isEditing()) {
        setDraftAgentMode(mode);
        setDraftSkills(nextSkills);
        setDraftUsables(nextUsables);
        openSnapshot = { skills: nextSkills, usables: nextUsables, mode };
      }
      c.setAgentMode(mode);
      c.syncSkills?.(nextSkills, nextUsables);
    });
    c.configureSession();
  }

  /** Additional skills = everything except `base: true` skills, internal child
   * profile skills (`usable: "never"`), an existing session's unavailable
   * primary base skill, and conditional gated subskills. Displayed order:
   * selected (session priority order) first, then the rest by name. */
  const additionalSkills = createMemo<string[]>(() => {
    const saved = savedCatalog();
    const mode = effectiveAgentMode();
    const unavail = unavailablePrimary()?.name;
    const sel = effectiveSelectedSkills().filter(
      (n) => !isBaseEntry(n) && n !== unavail && !isGatedSkill(saved[n]) && !isInternalChildProfile(n) && !isIncompatibleAdditionalSkill(n),
    );
    const rest = Object.entries(saved)
      .filter(([n, skill]) =>
        !isBaseSkill(skill) && !isGatedSkill(skill) && !isInternalChildProfile(n) &&
        !isIncompatibleAdditionalSkill(n) &&
        skill.enabled !== false &&
        originalUsable(skill.usable) !== "never" &&
        skillMatchesMode(skill, mode),
      )
      .map(([n]) => n)
      .filter((n) => !sel.includes(n))
      .sort();
    return [...sel, ...rest];
  });

  /** Drag-to-sort of the additional list: active visible skills keep their
   * order under the primary base/profile skill; hidden gated subskills stay
   * preserved at the tail; unused rows are ignored. */
  function reorderAdditional(ids: string[]) {
    if (isLockedRole()) return;
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    const isPrimary = (n: string) => isBaseEntry(n) || n === unavail || isInternalChildProfile(n);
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
    if (isLockedRole() || isInternalChildProfile(name) || isIncompatibleAdditionalSkill(name)) return;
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
    if (isLockedRole()) return;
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

  function currentBaseSpec(): SkillConfig | undefined {
    const name = activeBaseSkillName();
    if (!name) return undefined;
    return baseSkills().find((sk) => sk.name === name);
  }

  function currentTriggerLabel(): string {
    if (isChildSession()) return childRoleMeta().shortLabel;
    const unavail = unavailablePrimary();
    if (unavail) return unavail.label;
    const spec = currentBaseSpec();
    if (spec) return formatSkillLabel(spec.name, spec, true);
    if (!skillsLoaded()) return c.agentMode() === "talk" ? "Talk" : "Mode";
    return c.agentMode() === "talk" ? "Talk" : "Agentic";
  }

  const additionalCount = createMemo(() => {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    return effectiveSelectedSkills().filter(
      (name) =>
        !isBaseEntry(name) &&
        name !== unavail &&
        !isInternalChildProfile(name) &&
        !isIncompatibleAdditionalSkill(name) &&
        !isGatedSkill(saved[name]) &&
        saved[name]?.enabled !== false,
    ).length;
  });

  function activeAdditionalCount() {
    return additionalCount();
  }

  function canReorderAdditional() {
    const saved = savedCatalog();
    const unavail = unavailablePrimary()?.name;
    return (
      effectiveSelectedSkills().filter(
        (n) =>
          !isBaseEntry(n) &&
          n !== unavail &&
          !isInternalChildProfile(n) &&
          !isIncompatibleAdditionalSkill(n) &&
          !isGatedSkill(saved[n]),
      ).length >= 2
    );
  }

  const skillErrors = () => m.skillErrors?.() ?? [];
  const skillErrorsHeadline = () => {
    const count = skillErrors().length;
    return count === 1 ? "1 skill failed to load" : `${count} skills failed to load`;
  };
  const skillErrorsTooltip = () => skillErrors().join("\n");
  const footerIssueCount = () => {
    if (!plugins) return 0;
    const total = plugins.errorCount();
    if (total <= 0) return 0;
    const skillErrCount = skillErrors().length;
    return skillErrCount > 0 ? Math.max(0, total - skillErrCount) : total;
  };

  const openSkillsManager = () => {
    applyDraft();
    c.setModeMenuOpen(false);
    ui.openPluginsView?.({ tab: "skills" });
  };

  const SegmentedBasePicker = (props: { onHover: (name: string | null) => void; onClearHover: (name: string) => void }) => {
    const [track, setTrack] = createSignal<HTMLDivElement>();
    const [indicator, setIndicator] = createSignal<HTMLSpanElement>();
    createGlide({
      container: track,
      indicator,
      target: () => {
        void activeBaseSkillName();
        void baseSkills().length;
        return track()?.querySelector<HTMLElement>('[role="menuitemradio"][aria-checked="true"]') ?? null;
      },
    });
    return (
      <div
        ref={setTrack}
        role="menu"
        aria-label="Agent mode"
        data-glide=""
        onPointerLeave={() => props.onHover(null)}
        onKeyDown={(e) => {
          const buttons = Array.from(e.currentTarget.querySelectorAll<HTMLButtonElement>('[role="menuitemradio"]'));
          const index = buttons.indexOf(e.target as HTMLButtonElement);
          if (index < 0) return;
          let target: HTMLButtonElement | undefined;
          if (e.key === "ArrowRight") target = buttons[(index + 1) % buttons.length];
          else if (e.key === "ArrowLeft") target = buttons[(index - 1 + buttons.length) % buttons.length];
          else if (e.key === "Home") target = buttons[0];
          else if (e.key === "End") target = buttons[buttons.length - 1];
          if (!target) return;
          e.preventDefault();
          e.stopPropagation();
          target.focus();
        }}
        class="ui-segmented rc-mode-segmented"
      >
        <span ref={setIndicator} class="ui-segmented-indicator" aria-hidden="true" />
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
                onPointerEnter={() => props.onHover(mode.name)}
                onFocus={() => props.onHover(mode.name)}
                onBlur={() => props.onClearHover(mode.name)}
                onClick={() => chooseBaseSkill(mode.name)}
                class="ui-segment"
              >
                <SkillIcon
                  icon={mode.icon}
                  isBase
                  size={13}
                  class={`shrink-0 transition-colors ${active() ? "text-accent" : "text-fg-muted"}`}
                />
                <span class="truncate">{label()}</span>
                <Show when={mode.description}><span class="sr-only">: {mode.description}</span></Show>
              </button>
            );
          }}
        </For>
      </div>
    );
  };

  const PostureSection = () => {
    const [hoveredMode, setHoveredMode] = createSignal<string | null>(null);
    const readNarrowMode = () =>
      typeof window !== "undefined" && typeof window.matchMedia === "function"
        ? Boolean(window.matchMedia("(max-width: 420px)")?.matches)
        : false;
    const [isNarrowMode, setIsNarrowMode] = createSignal(readNarrowMode());
    onMount(() => {
      if (typeof window === "undefined" || typeof window.matchMedia !== "function") return;
      const mql = window.matchMedia("(max-width: 420px)");
      if (!mql) return;
      setIsNarrowMode(Boolean(mql.matches));
      const onChange = () => setIsNarrowMode(Boolean(mql.matches));
      if (typeof mql.addEventListener === "function") {
        mql.addEventListener("change", onChange);
        onCleanup(() => mql.removeEventListener("change", onChange));
      }
    });
    const captionSpec = () => {
      const h = hoveredMode();
      if (h) {
        const found = baseSkills().find((x) => x.name === h);
        if (found) return found;
      }
      return currentBaseSpec();
    };
    const isGridLayout = () =>
      baseSkills().length >= 5 || (baseSkills().length >= 4 && isNarrowMode());
    const agenticBases = () => baseSkills().filter((sk) => baseMode(sk.mode) === "agentic");
    const talkBases = () => baseSkills().filter((sk) => baseMode(sk.mode) === "talk");
    const groupDraftModes = () => s.draftMode() && agenticBases().length > 0 && talkBases().length > 0;

    const isOddTail = (len: () => number, idx: () => number) => () => {
      const n = len();
      return n > 1 && n % 2 === 1 && idx() === n - 1;
    };

    const renderGridTile = (mode: SkillConfig, spanFull?: () => boolean) => {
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
          class={`rc-mode-tile flex min-w-0 items-center gap-2 rounded-lg px-2 py-1.5 text-left text-xs cursor-pointer${spanFull?.() ? " col-span-2" : ""}`}
        >
          <span class="rc-mode-medallion shrink-0" aria-hidden="true">
            <SkillIcon
              icon={mode.icon}
              isBase
              size={13}
              class="shrink-0"
            />
          </span>
          <span class="flex-1 min-w-0 font-medium leading-snug [overflow-wrap:anywhere]">
            {label()}
          </span>
          <span class="flex w-3.5 shrink-0 items-center justify-end" aria-hidden="true">
            <Show when={active()}><Iconify icon="iconoven:check" size={12} class="text-accent" /></Show>
          </span>
          <Show when={mode.description}><span class="sr-only">: {mode.description}</span></Show>
        </button>
      );
    };

    const renderModeCaption = () => {
      const spec = () => captionSpec();
      const desc = () => {
        const sk = spec();
        return sk?.description ? formatSkillDescription(sk) : "";
      };
      return (
        <div class="mt-1.5 px-1.5 h-[2.85em] overflow-hidden text-2xs leading-snug">
          <p
            data-mode-caption=""
            data-mode-caption-for={spec()?.name || undefined}
            data-mode-caption-group={spec() ? baseMode(spec()!.mode) : undefined}
            class="rc-mode-caption h-full overflow-hidden line-clamp-2 text-2xs leading-snug text-fg-muted [overflow-wrap:anywhere]"
          >
            <Show when={spec() && desc()}>
              <span class="font-medium text-fg-secondary">
                {formatSkillLabel(spec()!.name, spec()!, true)}
              </span>
              <span class="mx-1 text-fg-muted/60" aria-hidden="true">—</span>
              <span>{desc()}</span>
            </Show>
          </p>
        </div>
      );
    };

    return (
      <Show
        when={!isChildSession()}
        fallback={
          <div class="px-2.5 pt-2 pb-1.5">
            <div class="flex items-center justify-between px-0.5 pb-1">
              <span class="text-2xs font-medium text-fg-muted">Mode</span>
            </div>
            <div role="status" aria-label="Agent mode" data-child-role-locked>
              <div class="rc-mode-locked w-full flex items-start gap-2.5 rounded-lg px-2.5 py-2 text-left">
                <span class="rc-mode-medallion is-active mt-0.5 shrink-0" aria-hidden="true">
                  <Iconify icon={childRoleMeta().icon} size={13} class="shrink-0" />
                </span>
                <span class="flex-1 min-w-0">
                  <span class="flex items-center justify-between gap-2">
                    <span class="text-xs font-medium text-fg truncate">{childRoleMeta().title}</span>
                    <span class="shrink-0 inline-flex items-center gap-1 text-2xs text-fg-muted">
                      <Iconify icon="iconoven:lock" size={10} class="shrink-0" />
                      <span>Locked</span>
                    </span>
                  </span>
                  <span class="block text-2xs text-fg-muted mt-0.5 leading-snug">
                    {isMonitorSession()
                      ? "Read-only monitor profile is fixed for this session."
                      : "Role profile is fixed for this session. Toggle add-on skills below."}
                  </span>
                </span>
              </div>
            </div>
          </div>
        }
      >
      <Show
        when={skillsLoaded()}
        fallback={
          <div class="px-2.5 pt-2.5 pb-2 space-y-1.5" aria-busy="true">
            <div class="flex items-center justify-between px-0.5">
              <span class="text-2xs font-medium text-fg-muted">Mode</span>
            </div>
            <Skeleton class="h-8 w-full rounded-control" />
          </div>
        }
      >
        <Show when={baseSkills().length > 0 || Boolean(unavailablePrimary())}>
          <div class="px-2.5 pt-2 pb-1.5">
            <div class="flex items-center justify-between px-0.5 pb-1">
              <span class="text-2xs font-medium text-fg-muted">Mode</span>
            </div>

            <Show when={unavailablePrimary()}>
              {(unavail) => (
                <div
                  role="status"
                  class="mb-1.5 flex flex-wrap items-center justify-between gap-2 rounded-lg bg-warning-subtle px-2.5 py-1.5 text-2xs"
                >
                  <span class="flex items-center gap-1.5 min-w-0 text-fg">
                    <SkillIcon icon={unavail().icon} isBase size={13} class="text-warning shrink-0" />
                    <span class="font-medium truncate">{unavail().label}</span>
                    <span aria-hidden="true" class="text-warning/60 shrink-0">·</span>
                    <span class="text-warning shrink-0">{unavail().reason}</span>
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
                    <div class="rc-mode-locked w-full flex items-start gap-2.5 rounded-lg px-2.5 py-2 text-left">
                      <span class="rc-mode-medallion is-active mt-0.5 shrink-0" aria-hidden="true">
                        <SkillIcon icon={mode.icon} isBase size={13} class="shrink-0" />
                      </span>
                      <span class="flex-1 min-w-0">
                        <span class="flex items-center justify-between gap-2">
                          <span class="text-xs font-medium text-fg truncate">{formatSkillLabel(mode.name, mode, true)}</span>
                          <span class="shrink-0 inline-flex items-center gap-1 text-2xs text-fg-muted">
                            <Iconify icon="iconoven:lock" size={10} class="shrink-0" />
                            <span>Locked</span>
                          </span>
                        </span>
                        <Show when={mode.description}>
                          <span class="line-clamp-2 text-2xs text-fg-muted mt-0.5 leading-snug [overflow-wrap:anywhere]">{formatSkillDescription(mode)}</span>
                        </Show>
                      </span>
                    </div>
                  )}
                </For>
              </div>
            </Show>

            <Show when={baseSkills().length > 1 || (baseSkills().length === 1 && unavailablePrimary())}>
              <Show
                when={isGridLayout()}
                fallback={
                  <SegmentedBasePicker
                    onHover={setHoveredMode}
                    onClearHover={(name) => setHoveredMode((cur) => (cur === name ? null : cur))}
                  />
                }
              >
                <div class="max-h-[min(14rem,calc(38dvh-4rem))] overflow-y-auto overscroll-contain">
                  <div
                    role="menu"
                    aria-label="Agent mode"
                    data-base-skill-grid=""
                    onPointerLeave={() => setHoveredMode(null)}
                    onKeyDown={(e) => {
                      const next = navigateGridRadios(e.currentTarget, e.target as HTMLElement, e.key);
                      if (!next) return;
                      e.preventDefault();
                      e.stopPropagation();
                      next.focus();
                    }}
                  >
                    <Show
                      when={groupDraftModes()}
                      fallback={
                        <div class="grid grid-cols-2 gap-1.5">
                          <For each={baseSkills()}>
                            {(mode, idx) => renderGridTile(mode, isOddTail(() => baseSkills().length, idx))}
                          </For>
                        </div>
                      }
                    >
                      <div
                        data-mode-group="agentic"
                        class={`grid gap-1.5 ${agenticBases().length === 1 ? "grid-cols-1" : "grid-cols-2"}`}
                      >
                        <For each={agenticBases()}>
                          {(mode, idx) => renderGridTile(mode, isOddTail(() => agenticBases().length, idx))}
                        </For>
                      </div>
                      <div data-conversation-divider="" class="flex items-center gap-2 px-0.5 pt-2 pb-1">
                        <span class="text-2xs font-medium text-fg-muted/85">Conversation</span>
                        <span class="h-px flex-1 bg-border/65" aria-hidden="true" />
                      </div>
                      <div
                        data-mode-group="talk"
                        class={`grid gap-1.5 ${talkBases().length === 1 ? "grid-cols-1" : "grid-cols-2"}`}
                      >
                        <For each={talkBases()}>
                          {(mode, idx) => renderGridTile(mode, isOddTail(() => talkBases().length, idx))}
                        </For>
                      </div>
                    </Show>
                  </div>
                </div>
              </Show>
              {renderModeCaption()}
            </Show>
          </div>
        </Show>
      </Show>
      </Show>
    );
  };

  const additionalSkillList = () => (
    <div class="max-h-[min(10.5rem,calc(30dvh-3rem))] overflow-y-auto overscroll-contain -mx-1 px-1">
      <ul role="group" aria-label="Additional skills" class="space-y-1 pb-0.5" ref={(el) => attachSortable(el, { onReorder: reorderAdditional })}>
        <For each={additionalSkills()} fallback={<li class="px-1.5 py-2 text-xs text-fg-muted">No additional skills on this host.</li>}>
          {(name) => {
            const skill = () => savedCatalog()[name];
            const selected = () => effectiveSelectedSkills().includes(name);
            const { namespace } = splitPluginSkillName(name);
            const pluginNs = () => namespace || skill()?.pluginName;
            const pluginLabel = () => formatPluginDisplayName(skill(), pluginNs());
            const label = () => formatSkillLabel(name, skill());
            const description = () =>
              formatSkillDescription(skill() ?? { name, description: "" });
            const usableLabel = () => formatUsableLabel(shownUsable(name));
            const origUsable = () => originalUsable(skill()?.usable);
            return (
              <li
                data-id={name}
                data-selected={selected() ? "true" : "false"}
                class={`rc-skill-row group/skill flex items-center gap-1.5 rounded-lg px-2 py-1 transition-colors ${
                  selected()
                    ? "rc-skill-row-active"
                    : "hover:bg-surface-muted/65"
                }`}
              >
                <Show when={canReorderAdditional()}>
                  <Show
                    when={selected()}
                    fallback={<span class="w-4 shrink-0" aria-hidden="true" />}
                  >
                    <button
                      type="button"
                      data-handle
                      aria-label={`Reorder ${name}`}
                      data-rc-tip="Drag or use the up and down arrow keys to reorder"
                      onKeyDown={(e) => {
                        if (e.key !== "ArrowUp" && e.key !== "ArrowDown") return;
                        e.preventDefault();
                        e.stopPropagation();
                        const ids = additionalSkills().filter((id) => effectiveSelectedSkills().includes(id));
                        const from = ids.indexOf(name);
                        const to = from + (e.key === "ArrowUp" ? -1 : 1);
                        if (to < 0 || to >= ids.length) return;
                        ids.splice(from, 1);
                        ids.splice(to, 0, name);
                        const handle = e.currentTarget;
                        reorderAdditional(ids);
                        handle.focus();
                      }}
                      class={`shrink-0 p-0.5 rounded-inner text-fg-muted hover:text-fg cursor-grab active:cursor-grabbing transition-opacity ${
                        ui.isMobile() ? "opacity-60" : "opacity-0 group-hover/skill:opacity-70 focus-visible:opacity-100"
                      }`}
                      onClick={(e) => e.stopPropagation()}
                    >
                      <Iconify icon="iconoven:drag-handle" size={12} />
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
                    class="flex-1 min-w-0 flex items-center gap-2.5 text-left cursor-pointer"
                  >
                    <span
                      aria-hidden="true"
                      class={`rc-skill-medallion shrink-0 ${selected() ? "is-active" : ""}`}
                    >
                      <SkillIcon
                        icon={skill()?.icon}
                        size={13}
                        class="shrink-0"
                      />
                    </span>
                    <span class="flex-1 min-w-0">
                      <span class="flex items-baseline gap-1.5 min-w-0">
                        <span
                          data-rc-tip={label() !== name ? name : undefined}
                          class={`truncate text-xs leading-snug ${selected() ? "font-medium text-fg" : "text-fg-secondary group-hover/skill:text-fg"}`}
                        >
                          {label()}
                        </span>
                        <Show when={pluginLabel()}>
                          <span aria-hidden="true" class="shrink-0 text-2xs text-fg-muted/60">·</span>
                          <span
                            data-plugin-label=""
                            data-rc-tip={`From ${pluginLabel()}`}
                            class="shrink-0 truncate max-w-[7.5rem] text-2xs text-fg-muted/85"
                          >
                            {pluginLabel()}
                          </span>
                        </Show>
                      </span>
                      <Show when={description()}>
                        <span
                          data-skill-desc=""
                          class="line-clamp-2 text-2xs leading-snug text-fg-muted mt-0.5 [overflow-wrap:anywhere]"
                          data-rc-tip={description()}
                        >
                          {description()}
                        </span>
                      </Show>
                    </span>
                  </button>
                </div>
                <div class="flex shrink-0 items-center gap-2">
                  <span data-policy-rail="" class="flex min-w-[3.5rem] items-center justify-end">
                    <Show when={origUsable() === "ask"}>
                      <button
                        type="button"
                        ref={press}
                        aria-label={`Change activation policy for ${name}: ${usableLabel()}`}
                        data-rc-tip={formatUsableTip(shownUsable(name), true)}
                        onClick={(e) => { e.stopPropagation(); cycleSkillUsable(name, skill()?.usable); }}
                        class={`rc-skill-usable-pill inline-flex h-5 items-center justify-end gap-0.5 shrink-0 rounded-md border px-1.5 text-2xs font-medium transition-colors cursor-pointer ${
                          shownUsable(name) === "yolo"
                            ? "border-[color-mix(in_oklab,var(--warning)_32%,var(--border))] bg-warning-subtle text-warning hover:bg-warning-subtle"
                            : shownUsable(name) === "deny"
                              ? "border-border bg-surface-muted text-fg-secondary hover:bg-surface-strong"
                              : "border-border/90 bg-surface-subtle/85 text-fg-secondary hover:border-border-strong hover:bg-surface-muted hover:text-fg"
                        }`}
                      >
                        <span>{usableLabel()}</span>
                        <Iconify icon="iconoven:chevron-up-down" size={10} class="shrink-0 opacity-75" />
                      </button>
                    </Show>
                    <Show when={origUsable() === "yolo"}>
                      <span
                        data-policy-readonly=""
                        data-rc-tip={formatUsableTip("yolo", false)}
                        class="inline-flex h-5 items-center justify-center shrink-0 rounded-md border border-border/65 bg-surface-subtle/70 px-1.5 text-2xs text-fg-muted"
                      >
                        Auto
                      </span>
                    </Show>
                    <Show when={origUsable() === "deny"}>
                      <span
                        data-policy-readonly=""
                        data-rc-tip={formatUsableTip("deny", false)}
                        class="inline-flex h-5 items-center justify-center shrink-0 rounded-md border border-border/65 bg-surface-subtle/70 px-1.5 text-2xs text-fg-muted"
                      >
                        Manual
                      </span>
                    </Show>
                  </span>
                  <span
                    role="presentation"
                    aria-hidden="true"
                    onClick={(e) => {
                      e.stopPropagation();
                      toggleAdditional(name);
                    }}
                    class={`rc-skill-check flex h-4 w-4 shrink-0 items-center justify-center rounded-[5px] border transition-all cursor-pointer ${
                      selected()
                        ? "border-accent bg-accent text-accent-foreground shadow-resting"
                        : "border-border-strong/85 bg-surface-subtle/40 group-hover/skill:border-fg-muted group-hover/skill:bg-surface-muted/60"
                    }`}
                  >
                    <Show when={selected()}>
                      <Iconify icon="iconoven:check" size={10} />
                    </Show>
                  </span>
                </div>
              </li>
            );
          }}
        </For>
      </ul>
    </div>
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
                    icon="iconoven:check"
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

  const triggerIcon = () =>
    isChildSession() ? childRoleMeta().icon : (unavailablePrimary()?.icon ?? currentBaseSpec()?.icon);
  const triggerFallbackIcon = () =>
    c.agentMode() === "talk" ? "iconoven:message" : "iconoven:layers";
  const currentGoalMode = () => (c.pendingMode ? c.pendingMode() : baseMode(c.agentMode()));
  const canShowSetGoal = () =>
    Boolean(goal) &&
    !isAppBuilder() &&
    canShowSetGoalAction({
      mode: currentGoalMode(),
      isChildSession:
        isChildSession() || isChildSessionKind(s.activeSession?.()?.kind),
      draftMode: s.draftMode(),
      goalPhase: goal?.visibleGoal?.()?.phase ?? goal?.activeGoal?.()?.phase ?? null,
    });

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
    <Iconify icon="iconoven:plus" size={15} />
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
      icon="iconoven:paperclip"
      onClick={() => {
        c.setAddContextOpen(false);
        document.querySelector<HTMLInputElement>("#rc-file-input")?.click();
      }}
    >
      <span>Attach files</span>
    </MenuItem>
    <MenuItem
      icon="iconoven:at-sign"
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
      icon="iconoven:command-palette"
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
    <Show when={canShowSetGoal()}>
      <div role="separator" class="my-1 border-t border-border-subtle" />
      <MenuItem
        icon="iconoven:target"
        iconClass="text-info shrink-0"
        onClick={() => {
          c.setAddContextOpen(false);
          goal?.openStartModal();
        }}
      >
        <span data-add-context-set-goal class="flex-1 min-w-0 truncate text-fg font-medium">
          Set goal
        </span>
      </MenuItem>
    </Show>
  </FloatMenu>
</div>

<div class="rc-mode-trigger flex shrink-0">
  <Show
    when={!isLockedRole()}
    fallback={
      <div
        role="status"
        data-mode-locked={isAppBuilder() ? "app_builder" : "harness_assistant"}
        data-rc-tip={
          isAppBuilder()
            ? "Mode and skills are locked for app sessions"
            : "Mode is locked for Harness Assistant sessions"
        }
        aria-label={
          isAppBuilder()
            ? "Mode and skills are locked for app sessions"
            : "Mode is locked for Harness Assistant sessions"
        }
        class="inline-flex h-7 shrink-0 items-center gap-1.5 rounded-lg border border-border-subtle bg-surface-subtle/75 px-2 text-xs font-medium text-fg-secondary select-none cursor-default"
      >
        <Iconify
          icon={isAppBuilder() ? "iconoven:grid" : "iconoven:wrench"}
          size={13}
          class="text-accent shrink-0"
        />
        <Show
          when={!ui.isMobile()}
          fallback={<span class="sr-only">{isAppBuilder() ? "App Builder" : "Harness Assistant"}</span>}
        >
          <span class="hidden sm:inline text-fg truncate max-w-[10rem]">
            {isAppBuilder() ? "App Builder" : "Harness Assistant"}
          </span>
        </Show>
        <Iconify icon="iconoven:lock" size={11} class="shrink-0 text-fg-muted opacity-65" />
      </div>
    }
  >
  <button
    type="button"
    ref={(el) => {
      c.modeBtn = el;
      press(el);
    }}
    data-menubtn
    data-rc-tip="Mode & skills"
    aria-label={`Agent mode and skills: ${currentTriggerLabel()}${additionalCount() > 0 ? ` +${additionalCount()}` : ""}`}
    aria-haspopup="dialog"
    aria-expanded={c.modeMenuOpen()}
    onClick={(e) => {
      e.stopPropagation();
      const next = !c.modeMenuOpen();
      ui.closeMenus();
      c.setModeMenuOpen(next);
    }}
    class={
      ui.isMobile()
        ? `rc-composer-icon-btn rc-mode-trigger-pill relative inline-flex h-7 shrink-0 items-center justify-center gap-0.5 rounded-lg px-1.5 text-fg-secondary hover:text-fg transition-colors cursor-pointer ${c.modeMenuOpen() ? "text-fg" : ""}`
        : `rc-mode-trigger-pill rc-mode-trigger-responsive relative h-7 shrink-0 inline-flex items-center justify-center sm:justify-start gap-0.5 sm:gap-1.5 rounded-lg px-1.5 sm:px-2 text-xs font-medium text-fg-secondary hover:text-fg transition-colors cursor-pointer ${c.modeMenuOpen() ? "text-fg" : ""}`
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
        class={`rc-mode-trigger-dot ${ui.isMobile() ? "" : "sm:hidden "}pointer-events-none absolute top-0.5 right-0.5 h-1.5 w-1.5 rounded-full bg-accent ring-1 ring-surface`}
      />
    </Show>
    <Show when={!ui.isMobile()}>
      <span class="rc-mode-trigger-label hidden sm:inline-flex items-center min-w-0">
        <span class="truncate max-w-[8.5rem] md:max-w-[11rem] text-fg">{currentTriggerLabel()}</span>
        <Show when={additionalCount() > 0}>
          <span class="font-mono text-2xs text-accent shrink-0 whitespace-pre">{` +${additionalCount()}`}</span>
        </Show>
      </span>
    </Show>
    <span class="rc-mode-trigger-chevron inline-flex shrink-0" aria-hidden="true">
      <Iconify
        icon="iconoven:chevron-down"
        size={ui.isMobile() ? 10 : 11}
        class={`shrink-0 text-fg-muted transition-transform duration-150 ${c.modeMenuOpen() ? "rotate-180" : ""}`}
      />
    </span>
  </button>
  <FloatMenu
    anchor={() => c.modeBtn}
    open={c.modeMenuOpen()}
    onClose={() => c.setModeMenuOpen(false)}
    role="dialog"
    aria-label="Mode & skills"
    placement="top-start"
    width="min(27rem, calc(100vw - 1rem))"
  >
    <div class="rc-mode-picker">
      <PostureSection />
      <div class={`${isChildSession() || !skillsLoaded() || baseSkills().length > 0 || Boolean(unavailablePrimary()) ? "border-t border-border/65 pt-1.5" : "pt-2"} px-2.5 pb-1.5`}>
        <div class="flex items-center justify-between px-0.5 pb-1">
          <span class="text-2xs font-medium text-fg-muted">Skills</span>
          <Show when={additionalSkills().length > 0}>
            <span class={`text-2xs tabular-nums ${activeAdditionalCount() > 0 ? "text-accent" : "text-fg-muted/80"}`}>
              {activeAdditionalCount() > 0
                ? `${activeAdditionalCount()}/${additionalSkills().length} active`
                : `0/${additionalSkills().length}`}
            </span>
          </Show>
        </div>
        {additionalSkillList()}
      </div>
      <Show when={skillErrors().length > 0}>
        <div role="status" class="border-t border-border/65 px-1.5 py-1">
          <Show
            when={ui.openPluginsView}
            fallback={
              <div
                data-rc-tip={skillErrorsTooltip()}
                class="flex items-center justify-between gap-2 rounded-lg px-2 py-1 text-2xs text-fg-secondary"
              >
                <span class="inline-flex items-center gap-2 min-w-0">
                  <span class="h-1.5 w-1.5 rounded-full bg-danger shrink-0" aria-hidden="true" />
                  <span class="truncate">{skillErrorsHeadline()}</span>
                </span>
              </div>
            }
          >
            <button
              type="button"
              ref={press}
              data-rc-tip={skillErrorsTooltip()}
              onClick={openSkillsManager}
              class="group/err w-full flex items-center justify-between gap-2 rounded-lg px-2 py-1 text-2xs text-fg-secondary hover:bg-danger-subtle/60 hover:text-fg transition-colors cursor-pointer"
            >
              <span class="inline-flex items-center gap-2 min-w-0">
                <span class="h-1.5 w-1.5 rounded-full bg-danger shrink-0" aria-hidden="true" />
                <span class="truncate">{skillErrorsHeadline()}</span>
              </span>
              <span class="inline-flex items-center gap-0.5 font-medium text-danger shrink-0">
                <span>Fix</span>
                <Iconify icon="iconoven:arrow-right" size={11} class="shrink-0 transition-transform group-hover/err:translate-x-0.5" />
              </span>
            </button>
          </Show>
        </div>
      </Show>
      <Show when={ui.openPluginsView}>
        <div class="rc-mode-picker-footer sticky bottom-0 z-10 border-t border-border/65 bg-surface-raised px-1.5 py-1">
          <button
            type="button"
            ref={press}
            onClick={openSkillsManager}
            class="w-full flex items-center justify-between gap-2 rounded-lg px-2 py-1.5 text-xs text-fg-secondary hover:bg-surface-muted/70 hover:text-fg transition-colors cursor-pointer"
          >
            <span class="inline-flex items-center gap-1.5 min-w-0">
              <Iconify icon="iconoven:sparkles" size={12} class="shrink-0 text-fg-muted" />
              <span class="truncate">Manage skills & plugins</span>
            </span>
            <Show when={footerIssueCount() > 0}>
              <span class="inline-flex items-center gap-1.5 text-2xs text-danger/85 shrink-0">
                <span class="h-1.5 w-1.5 rounded-full bg-danger shrink-0" aria-hidden="true" />
                <span>{footerIssueCount() === 1 ? "1 issue" : `${footerIssueCount()} issues`}</span>
              </span>
            </Show>
          </button>
        </div>
      </Show>
    </div>
  </FloatMenu>
  </Show>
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
          icon="iconoven:chevron-down"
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
