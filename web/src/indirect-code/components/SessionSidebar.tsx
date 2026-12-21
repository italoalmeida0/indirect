import { createEffect, createSignal, onCleanup, Show, useContext } from "solid-js";
import { Portal } from "solid-js/web";
import { anchorFloat } from "../../floating";
import { Icon as Iconify } from "../../components/icon";
import { timeAgo } from "../utils/format";
import { formatGoalCompactRemaining, goalPhaseLabel } from "../utils/goalEvents";
import { projectForDirectory, sessionTimeLabel } from "../paths";
import { GoalCtx, HostCtx, SessionCtx, SubagentsCtx, SwarmCtx } from "../ctx";
import { hasSessionActiveChildren, resolveActiveSubagents } from "../utils/activeChildren";
import type { SessionSummary } from "../types";
import { attentionKindToTone, RadialSpokeSpinner, UnreadDot } from "./LiveIndicators";
import { SwarmAntAvatar, type SwarmAntState } from "./swarm/SwarmAntAvatar";

const SHORT_MONTHS = [
  "Jan",
  "Feb",
  "Mar",
  "Apr",
  "May",
  "Jun",
  "Jul",
  "Aug",
  "Sep",
  "Oct",
  "Nov",
  "Dec",
] as const;

/** Formats a timestamp as `Updated DD Mon, HH:MM` for the sidebar hover preview card. */
export function formatSessionUpdated(ts: number): string {
  if (!Number.isFinite(ts) || ts <= 0) return "";
  const d = new Date(ts);
  if (Number.isNaN(d.getTime())) return "";
  const day = String(d.getDate()).padStart(2, "0");
  const mon = SHORT_MONTHS[d.getMonth()] ?? "";
  const hh = String(d.getHours()).padStart(2, "0");
  const mm = String(d.getMinutes()).padStart(2, "0");
  return `Updated ${day} ${mon}, ${hh}:${mm}`;
}

function fallbackDirName(cwd?: string): string {
  if (!cwd) return "";
  const clean = cwd.replace(/\\/g, "/").replace(/\/+$/, "");
  if (!clean || clean === "/") return clean;
  return clean.split("/").pop() || clean;
}

export function SessionStopButton(props: {
  sessionId: string;
  isCancelling: boolean;
  stopLabel?: string;
  cancellingLabel?: string;
  onCancel: (e: MouseEvent | KeyboardEvent) => void;
}) {
  const [hovered, setHovered] = createSignal(false);
  return (
    <button
      type="button"
      onClick={(e) => {
        e.stopPropagation();
        props.onCancel(e);
      }}
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
      onFocus={() => setHovered(true)}
      onBlur={() => setHovered(false)}
      disabled={props.isCancelling}
      class={`rc-session-stop relative w-5 h-5 rounded-md flex items-center justify-center shrink-0 border border-transparent transition-colors ${
        props.isCancelling
          ? "text-fg-muted opacity-60 cursor-default"
          : hovered()
            ? "text-danger bg-danger-subtle border-danger/35 cursor-pointer"
            : "text-fg-muted cursor-pointer"
      }`}
      data-rc-tip={props.isCancelling ? "Stopping…" : (props.stopLabel ?? "Stop")}
      aria-label={props.isCancelling ? (props.cancellingLabel ?? "Stopping turn") : (props.stopLabel ?? "Stop turn")}
    >
      <Show
        when={!props.isCancelling && hovered()}
        fallback={
          <RadialSpokeSpinner
            size={13}
            paused={props.isCancelling}
            class={props.isCancelling ? "text-fg-muted" : "text-fg-secondary"}
          />
        }
      >
        <Iconify
          icon="iconoven:stop"
          size={9}
          class="text-danger fill-current"
        />
      </Show>
    </button>
  );
}

/** Sidebar session line (full row with inline rename, overlay actions, and hover preview card). */
export interface SessionRowCtx {
  isMobile: () => boolean;
  isOverlay?: () => boolean;
  activeSessionId: () => string | null;
  selectedSessions: () => Set<string>;
  selectionMode: () => boolean;
  renamingId: () => string | null;
  renameText: () => string;
  setRenameText: (v: string) => void;
  setRenamingId: (v: string | null) => void;
  submitRename: (id: string) => void;
  toggleSessionSelect: (id: string) => void;
  selectSession: (id: string) => void;
  setHistoryView: (v: boolean) => void;
  setPluginsView?: (v: boolean) => void;
  setAppsView?: (v: boolean) => void;
  closeSidebarOnMobile: () => void;
  togglePin: (id: string, e: MouseEvent) => void;
  deleteSession: (id: string, e: MouseEvent) => void;
  sessionStatus: () => string;
  turnActivity: () => { status: string } | null;
  cancelTurnForSession: (id: string, e: MouseEvent | KeyboardEvent) => void;
  isCancellingChildren?: (id: string) => boolean;
  clearCancellingChildren?: (id: string) => void;
  isSessionUnread?: (session: SessionSummary) => boolean;
  sessionAttentionLabel?: (session: SessionSummary) => string;
  sessionAttentionKind?: (session: SessionSummary) => string | undefined;
  liveSubagentCount?: (session: SessionSummary) => { running: number; needsYou: number } | undefined;
  liveSwarmSummary?: (session: SessionSummary) => SessionSummary["swarmSummary"] | undefined;
  liveGoalSummary?: (session: SessionSummary) => SessionSummary["goal"] | undefined;
  projectNameFor?: (session: SessionSummary) => string | undefined;
  hostLabelFor?: (session: SessionSummary) => string | undefined;
  openContextMenu?: (session: SessionSummary, anchor: HTMLElement) => void;
  contextMenuSessionId?: () => string | null;
  registerLongPressCancel?: (cancel: () => void) => void;
}

const LONG_PRESS_MS = 420;
const LONG_PRESS_MOVE_PX = 8;
const HOVER_PREVIEW_DELAY_MS = 280;

// Ensure at most one floating hover preview card is visible across all sidebar rows.
let dismissActiveHoverPreview: (() => void) | null = null;

export function SessionRow(
  ctx: SessionRowCtx,
  sessionInput: SessionSummary | (() => SessionSummary | undefined),
) {
  let lastSession: SessionSummary | undefined =
    typeof sessionInput === "function" ? sessionInput() : sessionInput;
  const readSession = (): SessionSummary => {
    if (typeof sessionInput === "function") {
      const next = sessionInput();
      if (next) lastSession = next;
      return next ?? lastSession!;
    }
    return sessionInput;
  };
  // Reactive proxy lets primitive-ID-keyed <For> rows update fine-grainedly on
  // mirror updates without unmounting the row, rename input, focus, or hover card.
  const s: SessionSummary =
    typeof sessionInput === "function"
      ? new Proxy({} as SessionSummary, {
          get(_target, prop) {
            return Reflect.get(readSession(), prop);
          },
          has(_target, prop) {
            return prop in readSession();
          },
          ownKeys() {
            return Reflect.ownKeys(readSession());
          },
          getOwnPropertyDescriptor(_target, prop) {
            return Object.getOwnPropertyDescriptor(readSession(), prop);
          },
        })
      : sessionInput;

  const sessionCtx = useContext(SessionCtx);
  const hostCtx = useContext(HostCtx);
  const goalCtx = useContext(GoalCtx);
  const swarmCtx = useContext(SwarmCtx);
  const subagentsCtx = useContext(SubagentsCtx);

  const isOverlay = () => (ctx.isOverlay ? ctx.isOverlay() : ctx.isMobile());
  const isActive = () => s.id === ctx.activeSessionId();
  const selected = () => ctx.selectedSessions().has(s.id);
  const menuOpen = () => ctx.contextMenuSessionId?.() === s.id;
  const isRenaming = () => ctx.renamingId() === s.id;
  const isUnread = () => Boolean(ctx.isSessionUnread?.(readSession()));
  const isTalk = () => (s.options?.mode || "").toLowerCase() === "talk";

  const rowState = () =>
    isActive() && !ctx.selectionMode()
      ? "active"
      : selected()
        ? "selected"
        : menuOpen()
          ? "menu"
          : "idle";

  const liveSubagent = () => ctx.liveSubagentCount?.(readSession());
  const subagentRunningCount = () =>
    liveSubagent()?.running ?? resolveActiveSubagents(s.id, readSession(), subagentsCtx);
  const subagentNeedsYou = () => (liveSubagent()?.needsYou ?? s.subagentCount?.needsYou ?? 0) > 0;
  const goalSummary = () =>
    ctx.liveGoalSummary?.(readSession()) ?? (goalCtx ? goalCtx.goalSummaryFor(s.id, s.goal) : s.goal);
  const showGoalMeta = () => {
    const g = goalSummary();
    if (!g) return false;
    return g.phase !== "complete" || isUnread();
  };
  const goalMetaTone = () => {
    const p = goalSummary()?.phase;
    if (p === "active" || p === "clarifying") return "text-info";
    if (p === "blocked" || p === "time_limited") return "text-warning";
    if (p === "complete") return "text-success";
    return "text-fg-muted";
  };
  const goalMetaText = () => {
    const g = goalSummary();
    if (!g) return "";
    const label = goalPhaseLabel(g.phase);
    if ((g.phase === "active" || g.phase === "clarifying") && g.deadlineAt && g.deadlineAt > 0) {
      const now = s.id === ctx.activeSessionId() && goalCtx ? goalCtx.nowMs() : Date.now();
      return `${label} · ${formatGoalCompactRemaining(Math.max(0, g.deadlineAt - now))}`;
    }
    return label;
  };

  const swarmSummary = () => ctx.liveSwarmSummary?.(readSession()) ?? s.swarmSummary;
  const hasActiveChildren = () =>
    ctx.liveSwarmSummary || ctx.liveSubagentCount
      ? subagentRunningCount() > 0 ||
        Boolean(swarmSummary()?.active && (swarmSummary()?.working ?? 0) > 0)
      : hasSessionActiveChildren(s.id, readSession(), swarmCtx?.swarmOf(s.id), subagentsCtx);
  const isRunning = () =>
    s.status === "running" ||
    (s.id === ctx.activeSessionId() && ctx.sessionStatus() === "running") ||
    hasActiveChildren();
  const isCancelling = () =>
    (s.id === ctx.activeSessionId() && ctx.turnActivity()?.status === "cancelling") ||
    Boolean(ctx.isCancellingChildren?.(s.id));

  createEffect(() => {
    const sid = s.id;
    if (!isRunning() && ctx.isCancellingChildren?.(sid)) {
      ctx.clearCancellingChildren?.(sid);
    }
  });
  const hasSwarmRollup = () =>
    Boolean(swarmSummary() && (swarmSummary()!.active || swarmSummary()!.total > 0));
  const swarmNeedsAttention = () =>
    Boolean(swarmSummary()?.stalled || (swarmSummary()?.needsYou ?? 0) > 0);
  const swarmAntState = (): SwarmAntState => {
    if (swarmNeedsAttention()) return "error";
    const sum = swarmSummary();
    if (!sum) return "idle";
    if (sum.working > 0) return "working";
    return sum.active ? "waiting" : "idle";
  };
  const swarmMetaText = () => {
    const sum = swarmSummary();
    if (!sum) return "";
    if (sum.stalled) return `Swarm stalled · ${sum.working}/${sum.total} working`;
    if ((sum.needsYou ?? 0) > 0) return `Swarm · ${sum.working}/${sum.total} working · attention`;
    if (sum.active) return `Swarm · ${sum.working} working`;
    return `Swarm · ${sum.total} ${sum.total === 1 ? "member" : "members"}`;
  };

  const projectName = () => {
    const explicit = ctx.projectNameFor?.(readSession());
    if (explicit) return explicit;
    if (isTalk()) return "Talk";
    const projects = sessionCtx?.projects?.() ?? [];
    if (projects.length > 0) {
      const matched = projectForDirectory(s.cwd || "", projects);
      if (matched?.name) return matched.name;
    }
    return fallbackDirName(s.cwd);
  };

  const hostLabel = () => {
    const explicit = ctx.hostLabelFor?.(readSession());
    if (explicit) return explicit;
    if (!hostCtx) return "";
    const matched =
      (s.hostId ? hostCtx.hosts?.().find((h) => h.id === s.hostId) : undefined) ??
      hostCtx.activeHost?.();
    return matched?.name || matched?.hostname || "";
  };

  const updatedLabel = () => formatSessionUpdated(sessionTimeLabel(readSession()));

  const hasPopoverMeta = () =>
    Boolean(s.pinned || showGoalMeta() || hasSwarmRollup() || subagentRunningCount() > 0);

  const [previewOpen, setPreviewOpen] = createSignal(false);
  let rowEl: HTMLDivElement | undefined;
  let hoverTimer: ReturnType<typeof setTimeout> | undefined;
  let longPressTimer: ReturnType<typeof setTimeout> | undefined;
  let cancelRenameTimer: ReturnType<typeof setTimeout> | undefined;
  let startX = 0;
  let startY = 0;
  let longPressActive = false;
  let suppressClickUntil = 0;
  let cancellingRename = false;

  const clearHoverTimer = () => {
    if (hoverTimer !== undefined) {
      clearTimeout(hoverTimer);
      hoverTimer = undefined;
    }
  };

  const hidePreview = () => {
    clearHoverTimer();
    if (dismissActiveHoverPreview === hidePreview) {
      dismissActiveHoverPreview = null;
    }
    if (previewOpen()) setPreviewOpen(false);
  };

  const schedulePreview = (pointerType: string) => {
    if (
      pointerType === "touch" ||
      isOverlay() ||
      isRenaming() ||
      menuOpen() ||
      ctx.selectionMode()
    ) {
      return;
    }
    if (typeof document !== "undefined" && document.documentElement.classList.contains("mobile")) {
      return;
    }
    if (rowEl?.closest('[data-sidebar-resizing="true"]')) {
      return;
    }
    clearHoverTimer();
    if (dismissActiveHoverPreview && dismissActiveHoverPreview !== hidePreview) {
      dismissActiveHoverPreview();
    }
    hoverTimer = setTimeout(() => {
      hoverTimer = undefined;
      if (
        isOverlay() ||
        isRenaming() ||
        menuOpen() ||
        ctx.selectionMode() ||
        !rowEl?.isConnected ||
        rowEl.closest('[data-sidebar-resizing="true"]')
      ) {
        return;
      }
      if (dismissActiveHoverPreview && dismissActiveHoverPreview !== hidePreview) {
        dismissActiveHoverPreview();
      }
      dismissActiveHoverPreview = hidePreview;
      setPreviewOpen(true);
    }, HOVER_PREVIEW_DELAY_MS);
  };

  // Hide preview immediately when row enters rename, menu, selection, or overlay mode.
  createEffect(() => {
    if (isOverlay() || isRenaming() || menuOpen() || ctx.selectionMode()) {
      hidePreview();
    }
  });

  // Dismiss preview immediately on scroll, resize, window blur, or Escape.
  createEffect(() => {
    if (!previewOpen() || typeof window === "undefined") return;
    const onDismiss = () => hidePreview();
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") hidePreview();
    };
    window.addEventListener("scroll", onDismiss, true);
    window.addEventListener("resize", onDismiss);
    window.addEventListener("blur", onDismiss);
    window.addEventListener("pointerdown", onDismiss, true);
    window.addEventListener("keydown", onKeyDown, true);
    onCleanup(() => {
      window.removeEventListener("scroll", onDismiss, true);
      window.removeEventListener("resize", onDismiss);
      window.removeEventListener("blur", onDismiss);
      window.removeEventListener("pointerdown", onDismiss, true);
      window.removeEventListener("keydown", onKeyDown, true);
    });
  });

  const clearLongPress = () => {
    if (longPressTimer !== undefined) {
      clearTimeout(longPressTimer);
      longPressTimer = undefined;
    }
  };

  const clearCancelRenameTimer = () => {
    if (cancelRenameTimer !== undefined) {
      clearTimeout(cancelRenameTimer);
      cancelRenameTimer = undefined;
    }
  };

  onCleanup(() => {
    clearLongPress();
    clearCancelRenameTimer();
    hidePreview();
  });

  const commitRename = () => {
    if (cancellingRename) return;
    const trimmed = ctx.renameText().trim();
    if (trimmed && trimmed !== s.title) {
      ctx.submitRename(s.id);
    } else {
      ctx.setRenameText(s.title);
      ctx.setRenamingId(null);
    }
  };

  const cancelRename = () => {
    cancellingRename = true;
    ctx.setRenameText(s.title);
    ctx.setRenamingId(null);
    clearCancelRenameTimer();
    cancelRenameTimer = setTimeout(() => {
      cancelRenameTimer = undefined;
      cancellingRename = false;
    }, 150);
  };

  return (
    <>
      <div
        ref={(el) => {
          rowEl = el;
        }}
        data-session-id={s.id}
        data-row-state={rowState()}
        onPointerEnter={(e) => schedulePreview(e.pointerType)}
        onPointerLeave={hidePreview}
        onPointerDown={(e) => {
          hidePreview();
          if (isRenaming()) return;
          const target = e.target as HTMLElement | null;
          if (target?.closest("button, input")) return;
          const isTouchHold = e.pointerType === "touch" || (isOverlay() && e.button === 0);
          if (!isTouchHold || !ctx.openContextMenu) return;
          clearLongPress();
          longPressActive = false;
          startX = e.clientX;
          startY = e.clientY;
          const el = e.currentTarget;
          ctx.registerLongPressCancel?.(clearLongPress);
          longPressTimer = setTimeout(() => {
            longPressTimer = undefined;
            longPressActive = true;
            ctx.openContextMenu?.(readSession(), el);
          }, LONG_PRESS_MS);
        }}
        onPointerMove={(e) => {
          if (longPressTimer === undefined) return;
          if (
            Math.abs(e.clientX - startX) > LONG_PRESS_MOVE_PX ||
            Math.abs(e.clientY - startY) > LONG_PRESS_MOVE_PX
          ) {
            clearLongPress();
          }
        }}
        onPointerUp={(e) => {
          clearLongPress();
          if (longPressActive) {
            longPressActive = false;
            suppressClickUntil = Date.now() + 400;
            e.stopPropagation();
          }
        }}
        onPointerCancel={() => {
          clearLongPress();
          if (longPressActive) {
            longPressActive = false;
            suppressClickUntil = Date.now() + 400;
          }
        }}
        onContextMenu={(e) => {
          hidePreview();
          if (isRenaming() || !ctx.openContextMenu) return;
          e.preventDefault();
          e.stopPropagation();
          clearLongPress();
          if (e.button !== 2) {
            longPressActive = true;
            suppressClickUntil = Date.now() + 400;
          }
          ctx.openContextMenu(readSession(), e.currentTarget);
        }}
        onClick={(e) => {
          hidePreview();
          if (longPressActive || Date.now() < suppressClickUntil) {
            longPressActive = false;
            suppressClickUntil = 0;
            e.preventDefault();
            e.stopPropagation();
            return;
          }
          if (isRenaming()) return;
          if (ctx.selectionMode()) {
            ctx.toggleSessionSelect(s.id);
            return;
          }
          // Second click of a desktop double-click should not trigger a duplicate navigation right before inline rename.
          if (e.detail >= 2 && !isOverlay()) return;
          ctx.setHistoryView(false);
          ctx.setPluginsView?.(false);
          ctx.setAppsView?.(false);
          ctx.selectSession(s.id);
          ctx.closeSidebarOnMobile();
        }}
        role="button"
        tabIndex={isRenaming() ? -1 : 0}
        onKeyDown={(e) => {
          if (isRenaming() || e.target !== e.currentTarget) return;
          if (e.key === "Enter" || e.key === " ") {
            e.preventDefault();
            hidePreview();
            if (ctx.selectionMode()) {
              ctx.toggleSessionSelect(s.id);
              return;
            }
            ctx.setHistoryView(false);
            ctx.setPluginsView?.(false);
            ctx.setAppsView?.(false);
            ctx.selectSession(s.id);
            ctx.closeSidebarOnMobile();
          }
        }}
        onDblClick={(e) => {
          if (ctx.selectionMode() || isOverlay()) return;
          e.preventDefault();
          e.stopPropagation();
          hidePreview();
          ctx.setRenameText(s.title);
          ctx.setRenamingId(s.id);
        }}
        class={`rc-session-row group relative overflow-hidden flex ${isOverlay() ? "min-h-8 py-0.5" : "h-7.5"} items-center gap-1.5 px-1.5 rounded-lg cursor-pointer text-[12.5px] transition-colors touch-manipulation select-none [-webkit-touch-callout:none] ${
          isActive() && !ctx.selectionMode()
            ? "font-medium text-fg"
            : selected()
              ? "text-fg ring-1 ring-inset ring-border-strong"
              : menuOpen()
                ? "text-fg"
                : isUnread()
                  ? "font-medium text-fg"
                  : "text-fg-secondary hover:text-fg"
        }`}
      >
        <Show when={ctx.selectionMode()}>
          <button
            type="button"
            tabIndex={-1}
            onClick={(e) => {
              e.stopPropagation();
              ctx.toggleSessionSelect(s.id);
            }}
            class={`w-3.5 h-3.5 rounded border flex items-center justify-center shrink-0 transition-colors cursor-pointer ${
              selected() ? "bg-fg border-fg" : "border-border-strong bg-surface"
            }`}
            data-rc-tip="Select"
            aria-label="Select"
          >
            <Show when={selected()}>
              <Iconify icon="iconoven:check" size={10} class="text-background" />
            </Show>
          </button>
        </Show>
        <Show
          when={isRenaming()}
          fallback={
            <>
              <span class={`truncate flex-1 min-w-0 select-none ${isUnread() ? "font-medium text-fg" : ""}`}>
                {s.title}
              </span>
              {/* Single minimal right-side status slot: UnreadDot > SessionStopButton > relative time. */}
              <Show
                when={isUnread()}
                fallback={
                  <Show
                    when={isRunning()}
                    fallback={
                      <span
                        class={`rc-row-time text-2xs text-fg-muted tabular-nums shrink-0 transition-opacity ${
                          !isOverlay() && !ctx.selectionMode()
                            ? "group-hover:opacity-0 group-focus-within:opacity-0"
                            : ""
                        }`}
                      >
                        {timeAgo(sessionTimeLabel(readSession()))}
                      </span>
                    }
                  >
                    <SessionStopButton
                      sessionId={s.id}
                      isCancelling={isCancelling()}
                      stopLabel={hasActiveChildren() ? "Stop all running workers" : undefined}
                      cancellingLabel={hasActiveChildren() ? "Stopping workers" : undefined}
                      onCancel={(e) => ctx.cancelTurnForSession(s.id, e)}
                    />
                  </Show>
                }
              >
                <span
                  data-session-unread={s.id}
                  class={`w-5 h-5 flex items-center justify-center shrink-0 transition-opacity ${
                    !isOverlay() && !ctx.selectionMode()
                      ? "group-hover:opacity-0 group-focus-within:opacity-0"
                      : ""
                  }`}
                >
                  <UnreadDot
                    tone={attentionKindToTone(ctx.sessionAttentionKind?.(readSession()) ?? s.attentionKind)}
                    label={ctx.sessionAttentionLabel?.(readSession()) ?? "Unread update"}
                  />
                </span>
              </Show>
              <Show when={isOverlay() && !ctx.selectionMode() && Boolean(ctx.openContextMenu)}>
                <button
                  type="button"
                  data-session-menubtn
                  aria-label={`Conversation actions for ${s.title}`}
                  aria-haspopup="menu"
                  aria-expanded={menuOpen()}
                  onClick={(e) => {
                    e.stopPropagation();
                    ctx.openContextMenu?.(readSession(), e.currentTarget);
                  }}
                  class="ui-icon-button ui-icon-button-xs text-fg-muted hover:text-fg hover:bg-surface-subtle shrink-0"
                >
                  <Iconify icon="iconoven:more-horizontal" size={14} />
                </button>
              </Show>
              {/* Desktop hover actions overlay on top of trailing text with a gradient fade mask (0px reflow). */}
              <Show when={!isOverlay() && !ctx.selectionMode()}>
                <div
                  class={`rc-row-actions rc-session-row-overlay absolute inset-y-0 flex items-center gap-0.5 pl-6 pr-1 opacity-0 pointer-events-none transition-opacity group-hover:opacity-100 group-hover:pointer-events-auto group-focus-within:opacity-100 group-focus-within:pointer-events-auto ${
                    !isUnread() && isRunning() ? "right-7" : "right-0"
                  }`}
                >
                  <button
                    type="button"
                    onClick={(e) => ctx.togglePin(s.id, e)}
                    class="rc-row-action flex h-5 w-5 items-center justify-center rounded text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
                    data-rc-tip={s.pinned ? "Unpin" : "Pin"}
                    aria-label={s.pinned ? "Unpin" : "Pin"}
                  >
                    <Iconify icon={s.pinned ? "iconoven:pin-off" : "iconoven:pin"} size={12} />
                  </button>
                  <button
                    type="button"
                    onClick={(e) => {
                      e.stopPropagation();
                      hidePreview();
                      ctx.setRenameText(s.title);
                      ctx.setRenamingId(s.id);
                    }}
                    class="rc-row-action flex h-5 w-5 items-center justify-center rounded text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
                    data-rc-tip="Rename"
                    aria-label="Rename"
                  >
                    <Iconify icon="iconoven:pencil" size={12} />
                  </button>
                  <button
                    type="button"
                    onClick={(e) => {
                      hidePreview();
                      ctx.deleteSession(s.id, e);
                    }}
                    class="rc-row-action flex h-5 w-5 items-center justify-center rounded text-fg-muted hover:text-danger hover:bg-danger-subtle cursor-pointer"
                    data-rc-tip="Delete"
                    aria-label="Delete"
                  >
                    <Iconify icon="iconoven:trash" size={12} />
                  </button>
                </div>
              </Show>
            </>
          }
        >
          <div
            class="flex-1 min-w-0 flex items-center gap-1"
            onPointerDown={(e) => e.stopPropagation()}
            onClick={(e) => e.stopPropagation()}
            onDblClick={(e) => e.stopPropagation()}
          >
            <input
              type="text"
              aria-label="Rename conversation"
              class="flex-1 min-w-0 h-6 bg-surface border border-border-strong rounded-md px-1.5 py-0.5 text-[12.5px] text-fg select-text focus:outline-none focus:border-accent"
              value={ctx.renameText()}
              onInput={(e) => ctx.setRenameText(e.currentTarget.value)}
              onKeyDown={(e) => {
                e.stopPropagation();
                if (e.key === "Enter") {
                  e.preventDefault();
                  commitRename();
                }
                if (e.key === "Escape") {
                  e.preventDefault();
                  cancelRename();
                }
              }}
              onBlur={() => {
                if (cancellingRename || ctx.isMobile()) return;
                if (ctx.renamingId() === s.id) {
                  if (ctx.renameText().trim() && ctx.renameText().trim() !== s.title) {
                    ctx.submitRename(s.id);
                  } else {
                    ctx.setRenamingId(null);
                  }
                }
              }}
              onClick={(e) => e.stopPropagation()}
              ref={(el) => {
                const timer = setTimeout(() => {
                  el?.focus();
                  el?.select();
                }, 30);
                onCleanup(() => clearTimeout(timer));
              }}
            />
            <button
              type="button"
              aria-label="Save rename"
              data-rc-tip="Save"
              onPointerDown={(e) => {
                e.preventDefault();
                e.stopPropagation();
              }}
              onClick={(e) => {
                e.stopPropagation();
                commitRename();
              }}
              class="inline-flex h-6 w-6 items-center justify-center rounded-md shrink-0 text-accent hover:bg-surface-subtle cursor-pointer"
            >
              <Iconify icon="iconoven:check" size={13} />
            </button>
            <button
              type="button"
              aria-label="Cancel rename"
              data-rc-tip="Cancel"
              onPointerDown={(e) => {
                cancellingRename = true;
                clearCancelRenameTimer();
                cancelRenameTimer = setTimeout(() => {
                  cancelRenameTimer = undefined;
                  cancellingRename = false;
                }, 250);
                e.preventDefault();
                e.stopPropagation();
              }}
              onClick={(e) => {
                e.stopPropagation();
                cancelRename();
              }}
              class="inline-flex h-6 w-6 items-center justify-center rounded-md shrink-0 text-fg-muted hover:text-fg hover:bg-surface-subtle cursor-pointer"
            >
              <Iconify icon="iconoven:close" size={13} />
            </button>
          </div>
        </Show>
      </div>
      <Show when={previewOpen() && !isOverlay() && !isRenaming() && !menuOpen() && !ctx.selectionMode()}>
        <Portal>
          <div
            ref={(el) => {
              if (!rowEl) return;
              onCleanup(anchorFloat(rowEl, el, { placement: "right-start", gap: 16, padding: 10 }));
            }}
            data-session-hover-card={s.id}
            data-density="compact"
            role="tooltip"
            class="rc-session-hover-card anim-float-in pointer-events-none w-72 max-w-[min(18.5rem,calc(100vw-2rem))] rounded-panel border border-border bg-surface-raised p-3 shadow-floating"
          >
            <div class="text-sm font-medium text-fg leading-snug break-words">
              {s.title}
            </div>
            <div class="mt-2 space-y-1 text-xs text-fg-muted">
              <Show when={projectName()}>
                {(name) => (
                  <div class="flex items-center gap-1.5 min-w-0">
                    <Iconify icon="iconoven:folder" size={12} class="shrink-0 text-fg-muted" />
                    <span class="truncate">{name()}</span>
                  </div>
                )}
              </Show>
              <Show when={hostLabel()}>
                {(label) => (
                  <div class="flex items-center gap-1.5 min-w-0">
                    <Iconify icon="iconoven:monitor" size={12} class="shrink-0 text-fg-muted" />
                    <span class="truncate">{label()}</span>
                  </div>
                )}
              </Show>
              <Show when={updatedLabel()}>
                {(stamp) => (
                  <div class="flex items-center gap-1.5 min-w-0 tabular-nums">
                    <Iconify icon="iconoven:clock" size={12} class="shrink-0 text-fg-muted" />
                    <span class="truncate">{stamp()}</span>
                  </div>
                )}
              </Show>
            </div>
            <Show when={hasPopoverMeta()}>
              <div class="mt-2 pt-2 border-t border-border-subtle flex flex-wrap items-center gap-x-3 gap-y-1 text-2xs text-fg-secondary">
                <Show when={s.pinned}>
                  <span class="inline-flex items-center gap-1 text-fg-muted">
                    <Iconify icon="iconoven:pin" size={11} class="shrink-0" />
                    <span>Pinned</span>
                  </span>
                </Show>
                <Show when={showGoalMeta()}>
                  <span class={`inline-flex items-center gap-1 tabular-nums ${goalMetaTone()}`}>
                    <Iconify
                      icon={goalSummary()!.phase === "complete" ? "iconoven:check" : "iconoven:target"}
                      size={11}
                      class="shrink-0"
                    />
                    <span>{goalMetaText()}</span>
                  </span>
                </Show>
                <Show when={hasSwarmRollup()}>
                  <span
                    class={`inline-flex items-center gap-1 tabular-nums ${
                      swarmNeedsAttention()
                        ? "text-warning"
                        : swarmSummary()?.active
                          ? "text-accent"
                          : "text-fg-muted"
                    }`}
                  >
                    <SwarmAntAvatar
                      name="coordinator"
                      isCoordinator
                      state={swarmAntState()}
                      variant="inline"
                      size="xs"
                    />
                    <span>{swarmMetaText()}</span>
                  </span>
                </Show>
                <Show when={subagentRunningCount() > 0}>
                  <span class={`inline-flex items-center gap-1 tabular-nums ${subagentNeedsYou() ? "text-warning" : "text-accent"}`}>
                    <Iconify icon="iconoven:git-fork" size={11} class="shrink-0" />
                    <span>
                      {subagentRunningCount()} subagent{subagentRunningCount() === 1 ? "" : "s"} running
                    </span>
                  </span>
                </Show>
              </div>
            </Show>
          </div>
        </Portal>
      </Show>
    </>
  );
}
