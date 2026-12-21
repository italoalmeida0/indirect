import { createEffect, createMemo, createSignal, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { GoalCtx, useAppsCtx, useSession, useUI } from "../../ctx";
import type { AppRecord, GoalPhase, GoalState, GoalSummary } from "../../types";
import {
  formatGoalRemaining,
  isGoalDeadlineWarning,
  isGoalLivePhase,
} from "../../utils/goalEvents";
import { RadialSpokeSpinner } from "../LiveIndicators";
import { SidebarToggle } from "../SidebarToggle";
import { AppIcon } from "./AppIcon";

function headerStatusMeta(
  app: AppRecord,
  goalPhase?: GoalPhase | null,
): {
  label: string;
  tone: "success" | "warning" | "danger" | "accent" | "muted";
  spinning?: boolean;
  beacon?: boolean;
} | null {
  if (app.pendingApproval) return { label: "Needs attention", tone: "warning" };
  if (app.phase === "building") {
    if (goalPhase === "clarifying") return { label: "Planning", tone: "accent", spinning: true };
    if (goalPhase === "paused") return { label: "Paused", tone: "muted" };
    if (goalPhase === "time_limited") return { label: "Time reached", tone: "warning" };
    if (goalPhase === "blocked") return { label: "Needs input", tone: "warning" };
    return { label: "Building", tone: "accent", spinning: true };
  }
  if (app.phase === "draft") return { label: "Draft", tone: "muted" };
  switch (app.runtimeStatus) {
    case "running":
      return null;
    case "starting":
      return { label: "Starting", tone: "accent", spinning: true };
    case "sleeping":
      return { label: "Sleeping", tone: "muted" };
    case "error":
      return { label: "Needs attention", tone: "danger" };
    case "stopped":
      return app.hasBackend ? { label: "Stopped", tone: "muted" } : null;
    default:
      return null;
  }
}

export function AppWorkspaceHeader(props: {
  fullscreen: boolean;
  onToggleFullscreen: () => void;
  onRequestClearConversation: () => void;
}) {
  const ui = useUI();
  const apps = useAppsCtx();
  const s = useSession();
  const goal = useContext(GoalCtx);

  const [nowMs, setNowMs] = createSignal(Date.now());

  const route = () =>
    ui.appsRoute?.() ?? {
      appId: "",
      viewMode: "app" as const,
      inspectorOpen: false,
      inspectorTab: "status" as const,
      draftNew: false,
    };

  const app = () => (route().appId ? apps.appById(route().appId) : null);
  const viewMode = () => route().viewMode;

  const activeGoal = createMemo<GoalState | GoalSummary | null>(() => {
    const sid = app()?.sessionId || "";
    if (!sid) return null;
    if (goal) {
      if (typeof goal.goalForSession === "function") {
        return goal.goalForSession(sid);
      }
      if (s.activeSessionId() === sid) {
        const live = goal.visibleGoal?.() ?? goal.activeGoal?.() ?? null;
        if (live) return live;
        const map = goal.goalBySession?.();
        if (map && sid in map) return null;
      } else {
        const mirrored = s.sessions?.().find((x) => x.id === sid)?.goal;
        const sum = goal.goalSummaryFor?.(sid, mirrored);
        if (sum) return sum;
      }
    }
    const activeSess = s.activeSession?.();
    if (activeSess?.id === sid && activeSess.goal) return activeSess.goal;
    return s.sessions?.().find((x) => x.id === sid)?.goal ?? null;
  });

  const statusMeta = createMemo(() => {
    const cur = app();
    return cur ? headerStatusMeta(cur, activeGoal()?.phase) : null;
  });

  const isLinkedGoalLive = createMemo(() => isGoalLivePhase(activeGoal()?.phase));

  const hasLiveGoalDeadline = createMemo(() => {
    const g = activeGoal();
    return Boolean(
      isLinkedGoalLive() &&
        g &&
        !("wrapUpRequested" in g && g.wrapUpRequested) &&
        typeof g.deadlineAt === "number" &&
        g.deadlineAt > 0,
    );
  });

  const headerRemainingMs = createMemo(() => {
    const dl = activeGoal()?.deadlineAt;
    return typeof dl === "number" && dl > 0 ? Math.max(0, dl - nowMs()) : 0;
  });

  const headerDeadlineWarning = createMemo(() => {
    const g = activeGoal();
    if (!g?.deadlineAt || g.deadlineAt <= 0) return false;
    if ("wrapUpRequested" in g && g.wrapUpRequested) return true;
    return isGoalDeadlineWarning(g.deadlineAt, g.totalDurationMs, nowMs());
  });

  createEffect(() => {
    const g = activeGoal();
    void g?.id;
    void g?.phase;
    void g?.deadlineAt;
    void g?.revision;
    setNowMs(Date.now());
  });

  createEffect(() => {
    if (!hasLiveGoalDeadline()) return;
    setNowMs(Date.now());
    const timer = setInterval(() => setNowMs(Date.now()), 1000);
    onCleanup(() => clearInterval(timer));
  });

  const goToStore = () => {
    if (props.fullscreen) props.onToggleFullscreen();
    ui.openAppsView?.({
      appId: "",
      viewMode: "app",
      inspectorOpen: false,
      inspectorTab: "status",
      draftNew: false,
    });
  };

  const switchMode = (nextMode: "app" | "session") => {
    const current = app();
    if (!current) return;
    if (nextMode === "session" && props.fullscreen) {
      props.onToggleFullscreen();
    }
    if (nextMode === "session" && current.sessionId) {
      s.selectSession(current.sessionId, undefined, { preserveView: true });
    }
    ui.setAppsRoute?.((prev) => ({
      ...prev,
      viewMode: nextMode,
    }));
  };

  const openInspector = (tab?: "status" | "permissions" | "logs") => {
    ui.setAppsRoute?.((prev) => ({
      ...prev,
      inspectorOpen: tab ? true : !prev.inspectorOpen,
      inspectorTab: tab ?? prev.inspectorTab,
    }));
  };

  return (
    <header class="rc-workspace-header rc-window-header shrink-0 border-b border-border bg-background">
      <div class="rc-window-content flex h-full min-w-0 items-center justify-between gap-2">
        <div class="flex min-w-0 flex-1 items-center gap-1.5">
          <Show when={!ui.sidebarOpen()}>
            <SidebarToggle />
          </Show>

          <button
            type="button"
            ref={press}
            onClick={goToStore}
            aria-label="Back to apps"
            data-rc-tip="Back to apps"
            data-rc-tip-placement="bottom"
            class="inline-flex h-7 shrink-0 items-center gap-1 rounded-md px-1.5 text-[12.5px] text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer select-none"
          >
            <Iconify icon="iconoven:arrow-left" size={13} class="shrink-0" />
            <span class="hidden min-[440px]:inline">Apps</span>
          </button>

          <span class="text-xs text-fg-muted/50 select-none shrink-0" aria-hidden="true">
            /
          </span>

          <AppIcon app={app()} size="sm" class="!w-6 !h-6" />

          <span class="min-w-0 truncate text-[12.5px] font-medium text-fg select-none">
            {app()?.name || (route().appId ? "Apps" : "New app")}
          </span>

          <Show when={Boolean(app() && statusMeta())}>
            {(() => {
              const meta = () => statusMeta() ?? { label: "", tone: "muted" as const };
              return (
                <button
                  type="button"
                  ref={press}
                  data-app-header-status
                  onClick={() => openInspector(app()?.pendingApproval ? "permissions" : "status")}
                  data-rc-tip="View app status"
                  data-rc-tip-placement="bottom"
                  class="hidden sm:inline-flex shrink-0 items-center gap-1.5 rounded-pill border border-border-subtle bg-surface-subtle px-2 py-0.5 text-2xs hover:border-border-strong hover:bg-surface-muted transition-colors cursor-pointer select-none"
                >
                  <Show
                    when={meta().spinning}
                    fallback={
                      <Show
                        when={meta().beacon}
                        fallback={
                          <span
                            aria-hidden="true"
                            class={`size-1.5 rounded-full ${
                              meta().tone === "warning"
                                ? "bg-warning"
                                : meta().tone === "danger"
                                  ? "bg-danger"
                                  : meta().tone === "success"
                                    ? "bg-success"
                                    : "bg-fg-muted/60"
                            }`}
                          />
                        }
                      >
                        <span class="rc-status-beacon" aria-hidden="true" />
                      </Show>
                    }
                  >
                    <RadialSpokeSpinner size={10} class="text-accent" />
                  </Show>
                  <span
                    class={
                      meta().tone === "success"
                        ? "text-success font-medium"
                        : meta().tone === "warning"
                          ? "text-warning font-medium"
                          : meta().tone === "danger"
                            ? "text-danger font-medium"
                            : meta().tone === "accent"
                              ? "text-accent font-medium"
                              : "text-fg-secondary"
                    }
                  >
                    {meta().label}
                  </span>
                </button>
              );
            })()}
          </Show>

          <Show when={Boolean(app()) && hasLiveGoalDeadline()}>
            <span
              data-app-header-goal-countdown
              data-rc-tip="Remaining build time"
              data-rc-tip-placement="bottom"
              class={`inline-flex shrink-0 items-center gap-1 rounded-pill border px-2 py-0.5 font-mono text-2xs font-medium tabular-nums select-none ${
                headerDeadlineWarning()
                  ? "border-warning/35 bg-warning-subtle text-warning"
                  : "border-accent/30 bg-accent-subtle text-accent"
              }`}
            >
              <Iconify icon="iconoven:timer" size={11} class="shrink-0" />
              <span>{formatGoalRemaining(headerRemainingMs())}</span>
            </span>
          </Show>
        </div>

        <Show when={Boolean(app())}>
          <div class="flex shrink-0 items-center gap-1.5">
            <SegmentedControl
              size="sm"
              label="App workspace view"
              value={viewMode()}
              onChange={switchMode}
              options={[
                { value: "app" as const, label: "App" },
                {
                  value: "session" as const,
                  ariaLabel: "Edit",
                  label: (
                    <>
                      <Iconify icon="iconoven:sparkles" size={12} class="text-accent shrink-0" />
                      <span>Edit</span>
                    </>
                  ),
                },
              ]}
            />

            <Show when={viewMode() === "session"}>
              <button
                type="button"
                ref={press}
                onClick={props.onRequestClearConversation}
                data-rc-tip="Clear conversation"
                data-rc-tip-placement="bottom"
                aria-label="Clear conversation"
                data-app-header-clear-conversation
                class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors"
              >
                <Iconify icon="iconoven:eraser" size={14} />
              </button>
            </Show>

            <Show when={viewMode() === "app" && app()?.phase === "ready"}>
              <button
                type="button"
                ref={press}
                onClick={props.onToggleFullscreen}
                data-rc-tip={props.fullscreen ? "Exit full screen" : "Full screen"}
                data-rc-tip-placement="bottom"
                aria-label={props.fullscreen ? "Exit full screen" : "Full screen"}
                class="ui-icon-button h-7 w-7 rounded-lg text-fg-muted hover:bg-surface-muted hover:text-fg"
              >
                <Iconify
                  icon={props.fullscreen ? "iconoven:minimize" : "iconoven:maximize"}
                  size={13}
                />
              </button>
            </Show>

            <button
              type="button"
              ref={press}
              onClick={() => openInspector()}
              aria-expanded={route().inspectorOpen}
              aria-label="App settings"
              data-rc-tip="App settings"
              data-rc-tip-placement="bottom"
              class={`ui-icon-button h-7 w-7 rounded-lg transition-colors ${
                route().inspectorOpen
                  ? "bg-surface-muted text-fg"
                  : "text-fg-muted hover:bg-surface-muted hover:text-fg"
              }`}
            >
              <Iconify icon="iconoven:settings" size={14} />
            </button>
          </div>
        </Show>
      </div>
    </header>
  );
}
