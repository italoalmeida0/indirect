import { createSignal, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { GoalCtx, SubagentsCtx, SwarmCtx, useComposerCtx, useQueue, useSession, useTranscriptCtx, useUI } from "../ctx";
import { hasSessionActiveChildren } from "../utils/activeChildren";
import { composerIsCollapsed } from "../utils/composerState";
import { useVoice } from "../voice/VoiceContext";
import { VoiceAmbientGlow, VoiceAuroraCanvas } from "../voice/VoiceAurora";
import type { AuroraMode, DotMatrixAurora } from "../voice/aurora";
import { ScrollOverlays } from "./composer/ScrollOverlays";
import { StatusBanners } from "./composer/StatusBanners";
import { ComposerInput } from "./composer/ComposerInput";
import { ToolbarContext } from "./composer/ToolbarContext";
import { ToolbarModel } from "./composer/ToolbarModel";
import { ToolbarSend } from "./composer/ToolbarSend";
import { ComposerFooter } from "./composer/ComposerFooter";
import { GoalBar } from "./composer/GoalBar";
import { ComposerQueueShelf } from "./QueueCard";

export function Composer() {
  const c = useComposerCtx();
  const q = useQueue();
  const s = useSession();
  const t = useTranscriptCtx();
  const ui = useUI();
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const goal = useContext(GoalCtx);
  const voice = useVoice();
  const isKilledSwarmWorker = () =>
    Boolean(
      s.activeSession?.()?.swarmKilled ||
        swarm?.activeSwarm()?.members.find((m) => m.conversationId === s.activeSessionId?.())?.killed,
    );
  const isKilledSubagent = () =>
    Boolean(
      s.activeSession?.()?.subagentKilled ||
        (s.activeSessionId?.() &&
          sub?.subagentById(s.activeSessionId(), s.rootSessionId?.() || "")?.killed),
    );
  const isKilledChild = () => isKilledSwarmWorker() || isKilledSubagent();
  const [composerEl, setComposerEl] = createSignal<HTMLDivElement | null>(null);
  let unbindAurora: (() => void) | null = null;
  const handleBindAurora = (aurora: DotMatrixAurora | null) => {
    unbindAurora?.();
    unbindAurora = aurora ? voice.registerAurora(aurora) : null;
  };
  onCleanup(() => {
    unbindAurora?.();
    unbindAurora = null;
    voice.setComposerElement(null);
  });
  const auroraMode = (): AuroraMode => {
    const st = voice.state();
    return st === "starting" ? "loading" : st;
  };
  // Short viewports: the whole composer (input, toolbar, footer) can be
  // minimized, leaving a single restore bar above. Never in a new conversation,
  // blocked workspace, or during active voice dictation.
  const collapsed = () =>
    !voice.isActive() &&
    composerIsCollapsed({
      composerCollapsed: ui.composerCollapsed(),
      draftMode: s.draftMode(),
      activeSessionId: s.activeSessionId(),
      workspaceBlocked: s.workspaceBlocked() || isKilledChild(),
    });
  const canCollapse = () =>
    Boolean(
      s.activeSessionId() &&
        !s.draftMode() &&
        !s.workspaceBlocked() &&
        !isKilledChild() &&
        !voice.isActive(),
    );
  const collapseLabel = () =>
    t.todos().length > 0 ? "Hide composer and tasks" : "Hide composer";
  const compacting = () => Boolean(t.compactingText?.());
  const childrenRunning = () => {
    if (s.isChildView?.() || !s.activeSessionId()) return false;
    if (t.sessionStatus() === "running" || compacting()) return false;
    return hasSessionActiveChildren(
      s.activeSessionId(),
      s.activeSession?.(),
      swarm?.activeSwarm(),
      sub,
    );
  };
  const hasTurnRow = () =>
    Boolean(t.turnActivity() || compacting() || childrenRunning());
  const hasQueueShelf = () =>
    Boolean(
      s.activeSessionId() &&
        !s.draftMode() &&
        (q.passiveItems?.(s.activeSessionId())?.length ?? 0) > 0,
    );
  const activeGoalPhase = () =>
    !s.draftMode() && !s.isChildView?.() ? (goal?.visibleGoal()?.phase ?? "") : "";
  const isGoalLive = () =>
    Boolean(!s.draftMode() && !s.isChildView?.() && goal?.isGoalLive());
  // Minimized or killed child (no footer below): the banner/restore bar is the
  // last thing on screen, so the wrapper needs its own bottom breathing room.
  const wrapperClass = () => s.draftMode()
    ? "rc-draft flex-1 min-h-0 overflow-y-auto flex flex-col px-2.5 min-[480px]:px-4 sm:px-6 lg:px-8 py-10"
    : `rc-safe-bottom shrink-0 overflow-visible px-2.5 min-[480px]:px-4 sm:px-6 lg:px-8 pt-2 bg-background relative z-20${collapsed() || isKilledChild() ? " pb-3" : ""}`;
  const isAppsOverlay = () =>
    Boolean(
      ui.appsView?.() &&
        !(ui.appsRoute?.().appId && ui.appsRoute?.().viewMode === "session"),
    );
  return (
<>

<Show when={!ui.historyView() && !ui.pluginsView?.() && !isAppsOverlay()}>
<div class={wrapperClass()} data-composer-shell>
  <ScrollOverlays />
  <div class={`w-full ${ui.convWidthClass?.() ?? "max-w-3xl"} mx-auto my-auto shrink-0`}>
  <StatusBanners />
    <Show when={!collapsed()}>
    <Show
      when={!isKilledChild()}
      fallback={
        <div
          role="status"
          data-killed-worker-banner
          class="rounded-panel border border-border bg-surface-subtle px-3.5 py-2.5 text-xs text-fg-secondary flex flex-wrap items-center justify-between gap-2.5"
        >
          <div class="flex items-center gap-2 min-w-0">
            <Iconify icon="iconoven:empty-set" size={14} class="text-fg-muted shrink-0" />
            <span class="font-medium text-fg">
              {isKilledSwarmWorker()
                ? "This swarm worker was killed — transcript is read-only"
                : "This subagent was killed — transcript is read-only"}
            </span>
          </div>
          <Show when={s.returnToParentSession}>
            <button
              type="button"
              ref={press}
              data-killed-worker-return
              onClick={() => s.returnToParentSession?.()}
              class="inline-flex items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 py-1 text-xs font-medium text-fg hover:bg-surface-muted transition-colors cursor-pointer shrink-0"
            >
              <Iconify icon="iconoven:arrow-left" size={12} class="shrink-0 text-fg-muted" />
              <span>Return to conversation</span>
            </button>
          </Show>
        </div>
      }
    >
    <Show when={!s.workspaceBlocked()} fallback={
      <div role="status" class="rounded-panel border border-[color-mix(in_oklab,var(--warning)_26%,var(--border))] bg-warning-subtle px-3.5 py-2.5 text-xs text-fg-secondary" data-workspace-unavailable>
        <div class="flex items-center gap-2 font-medium text-fg text-[13px]">
          <Iconify icon="iconoven:folder-x" size={15} class="text-warning shrink-0" />
          <span>{s.workspaceState() === "missing" ? "The project folder was deleted" : "The project folder is unavailable"}</span>
        </div>
        <p class="mt-1 text-xs text-fg-muted">{s.workspaceState() === "missing" ? "Recreate this folder on the host to continue this conversation." : "Restore access to this folder on the host to continue."}</p>
        <p class="mt-1 font-mono text-2xs text-fg-secondary break-all">{s.workspacePath()}</p>
        <div class="mt-2.5 flex items-center gap-2">
          <button type="button" ref={press} onClick={s.checkWorkspace} class="inline-flex items-center justify-center rounded-lg border border-border bg-surface px-2.5 py-1 text-xs font-medium text-fg hover:bg-surface-muted transition-colors cursor-pointer">Check again</button>
          <Show when={t.sessionStatus() === "running" || childrenRunning()}>
            <button
              type="button"
              ref={press}
              disabled={
                t.sessionStatus() === "running"
                  ? t.turnActivity()?.status === "cancelling"
                  : Boolean(t.isCancellingChildren?.(s.activeSessionId()))
              }
              onClick={t.cancelCurrentTurn}
              class="inline-flex items-center justify-center rounded-lg border border-[color-mix(in_oklab,var(--danger)_30%,var(--border))] bg-danger-subtle px-2.5 py-1 text-xs font-medium text-danger hover:opacity-90 transition-opacity cursor-pointer disabled:opacity-50 disabled:cursor-default"
            >
              {t.sessionStatus() === "running"
                ? t.turnActivity()?.status === "cancelling"
                  ? "Stopping…"
                  : "Stop turn"
                : t.isCancellingChildren?.(s.activeSessionId())
                  ? "Stopping…"
                  : "Stop all"}
            </button>
          </Show>
        </div>
      </div>
    }>
    <GoalBar />
    <div
      id="rc-composer-box"
      class="rc-composer-goal-wrap relative rounded-surface"
      data-goal-active={isGoalLive() ? "true" : undefined}
      data-goal-phase={activeGoalPhase() || undefined}
      data-queue-docked={hasQueueShelf() ? "true" : undefined}
      data-voice-active={voice.isActive() ? "true" : undefined}
    >
      <Show when={isGoalLive()}>
        <div aria-hidden="true" class="rc-composer-goal-beam" />
        <div aria-hidden="true" class="rc-composer-goal-halo" />
      </Show>
      <Show when={!voice.isIdle()}>
        <VoiceAmbientGlow mode={auroraMode()} />
      </Show>
      <ComposerQueueShelf />
      <div
        ref={(el) => {
          setComposerEl(el);
          voice.setComposerElement(el);
        }}
        data-queue-docked={hasQueueShelf() ? "true" : undefined}
        data-goal-active={isGoalLive() ? "true" : undefined}
        data-voice-active={voice.isActive() ? "true" : undefined}
        data-voice-state={voice.state()}
        onPointerDown={() => {
          if (voice.reveal()?.active) voice.clearReveal();
        }}
        class="@container rc-composer relative z-10 flex flex-col data-[queue-docked=true]:rounded-t-none data-[queue-docked=true]:shadow-none data-[queue-docked=true]:border-border-strong data-[queue-docked=true]:border-t-border"
      >
      <VoiceAuroraCanvas
        mode={auroraMode()}
        progress={voice.downloadProgress()}
        hostEl={composerEl()}
        onBindController={handleBindAurora}
      />
      <ComposerInput />
      <div class="rc-composer-toolbar flex items-center justify-between gap-2 px-2.5 pt-1 pb-2">
        <div class="flex flex-1 min-w-0 flex-nowrap items-center gap-0.5 sm:gap-1 text-xs text-fg-secondary">
        <ToolbarContext />
        <ToolbarModel />
        </div>
        <div class="flex shrink-0 items-center gap-0.5 min-[480px]:gap-1 sm:gap-1.5">
          <Show when={canCollapse() && !hasTurnRow()}>
            <button
              type="button"
              ref={press}
              onClick={ui.toggleComposerCollapsed}
              aria-expanded={true}
              aria-label={collapseLabel()}
              data-rc-tip={collapseLabel()}
              data-composer-collapse
              class="inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
            >
              <Iconify icon="iconoven:chevron-down" size={14} />
            </button>
          </Show>
          <ToolbarSend />
        </div>
      </div>
      <input
        id="rc-file-input"
        type="file"
        class="hidden"
        multiple
        onChange={(e) => {
          c.handleFiles(e.currentTarget.files ?? []);
          e.currentTarget.value = "";
        }}
       />
      </div>
    </div>
    </Show>
    <ComposerFooter />
    </Show>
    </Show>
  </div>
</div>
</Show>
</>
  );
}
