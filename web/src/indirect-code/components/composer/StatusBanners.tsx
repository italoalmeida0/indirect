import { createEffect, Index, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { createShimmerStyle } from "../../../ds/motion/shimmer";
import { SubagentsCtx, SwarmCtx, useHost, useSession, useTranscriptCtx, useUI } from "../../ctx";
import { resolveActiveSubagents, resolveActiveSwarmWorkers } from "../../utils/activeChildren";
import { composerIsCollapsed } from "../../utils/composerState";
import { useVoice } from "../../voice/VoiceContext";
import { HarnessAssistantHero } from "../HarnessAssistantHero";
import { IndirectBrand } from "../IndirectBrand";
import { NeuralMatrixLoader } from "../LiveIndicators";

function stripInlineMarkdown(raw: string): string {
  return raw
    .replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1")
    .replace(/\[([^\]]+)\]\([^)]*\)/g, "$1")
    .replace(/`+([^`]*)`+/g, "$1")
    .replace(/`+/g, "")
    .replace(/\*\*([^*]+)\*\*/g, "$1")
    .replace(/__([^_]+)__/g, "$1")
    .replace(/(^|[\s(])\*([^*]+)\*(?=[\s).,;:!?]|$)/g, "$1$2")
    .replace(/(^|[\s(])_([^_]+)_(?=[\s).,;:!?]|$)/g, "$1$2")
    .replace(/~~([^~]+)~~/g, "$1")
    .trim();
}

function useIsKilledChild() {
  const s = useSession();
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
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
  return () => isKilledSwarmWorker() || isKilledSubagent();
}

/** Minimize/restore the composer (input, toolbar, footer) and the whole
 *  task plan (short viewports). Shown on the active turn-status row when
 *  expanded; when idle, the minimize icon lives inside `.rc-composer-toolbar`. */
function ComposerCollapseToggle(props: { withHint: boolean }) {
  const s = useSession();
  const t = useTranscriptCtx();
  const ui = useUI();
  const voice = useVoice();
  const isKilledChild = useIsKilledChild();
  const collapsed = () => ui.composerCollapsed();
  const label = () => {
    const noun = t.todos().length > 0 ? "composer and tasks" : "composer";
    return collapsed() ? `Show ${noun}` : `Hide ${noun}`;
  };
  return (
    <Show when={s.activeSessionId() && !s.draftMode() && !s.workspaceBlocked() && !isKilledChild() && !voice.isActive()}>
      <button
        type="button"
        ref={press}
        onClick={ui.toggleComposerCollapsed}
        aria-expanded={!collapsed()}
        aria-label={label()}
        data-rc-tip={label()}
        data-composer-collapse
        class={`inline-flex h-6 w-6 items-center justify-center shrink-0 rounded-md text-fg-muted hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer ${props.withHint ? "ml-auto" : ""}`}
      >
        <Iconify icon={collapsed() ? "iconoven:chevron-up" : "iconoven:chevron-down"} size={14} />
      </button>
    </Show>
  );
}

export function StatusBanners() {
  const s = useSession();
  const t = useTranscriptCtx();
  const h = useHost();
  const ui = useUI();
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const voice = useVoice();
  const isKilledChild = useIsKilledChild();
  /** Same effective predicate as the composer box: the persisted preference
   *  only bites in an existing, available conversation outside voice dictation. */
  const collapsed = () =>
    !voice.isActive() &&
    composerIsCollapsed({
      composerCollapsed: ui.composerCollapsed(),
      draftMode: s.draftMode(),
      activeSessionId: s.activeSessionId(),
      workspaceBlocked: s.workspaceBlocked() || isKilledChild(),
    });
  const restoreLabel = () =>
    t.todos().length > 0 ? "Show composer and tasks" : "Show composer";
  const completedTodos = () => t.todos().filter((item) => item.status === "completed").length;
  const todoPercent = () => (t.todos().length ? Math.round((completedTodos() / t.todos().length) * 100) : 0);
  const compacting = () => Boolean(t.compactingText?.());
  const activeSwarmWorkers = () => {
    if (s.isChildView?.() || !s.activeSessionId()) return 0;
    return resolveActiveSwarmWorkers(s.activeSession?.(), swarm?.activeSwarm());
  };
  const activeSubagentCount = () => {
    if (s.isChildView?.() || !s.activeSessionId()) return 0;
    return resolveActiveSubagents(s.activeSessionId(), s.activeSession?.(), sub);
  };
  const childrenRunning = () =>
    t.sessionStatus() !== "running" && !compacting() && (activeSwarmWorkers() > 0 || activeSubagentCount() > 0);
  const stoppingChildren = () =>
    childrenRunning() && Boolean(t.isCancellingChildren?.(s.activeSessionId()));

  createEffect(() => {
    const sid = s.activeSessionId();
    if (sid && !childrenRunning()) {
      t.clearCancellingChildren?.(sid);
    }
  });

  const childrenDetail = () => {
    const sw = activeSwarmWorkers();
    const sc = activeSubagentCount();
    const parts: string[] = [];
    if (sw > 0) parts.push(`${sw} ${sw === 1 ? "swarm worker" : "swarm workers"} active`);
    if (sc > 0) parts.push(`${sc} ${sc === 1 ? "subagent" : "subagents"} running`);
    return parts.join(" · ");
  };
  const hasTurnRow = () => Boolean(t.turnActivity() || compacting() || childrenRunning());
  const isBusy = () => t.sessionStatus() === "running" || compacting() || childrenRunning();
  const turnShimmerStyle = createShimmerStyle(isBusy);
  const rawTurnLabel = () => (childrenRunning() ? "" : (t.turnLabel?.() || t.compactingText?.() || ""));
  const turnPrimary = () => {
    if (stoppingChildren()) return "Stopping workers…";
    if (childrenRunning()) return "Working";
    const raw = rawTurnLabel();
    const sep = raw.indexOf(" · ");
    return sep >= 0 ? raw.slice(0, sep) : raw;
  };
  const turnElapsed = () => {
    if (childrenRunning()) return "";
    const raw = rawTurnLabel();
    const sep = raw.indexOf(" · ");
    return sep >= 0 ? raw.slice(sep + 3) : "";
  };
  const cleanTurnHint = () => (childrenRunning() ? "" : stripInlineMarkdown(t.turnHint() || ""));
  return (
<>
<Show when={s.draftMode()}>
  <div class="mb-6">
    <Show when={s.isHarnessAssistant?.()} fallback={<IndirectBrand />}>
      <HarnessAssistantHero />
    </Show>
  </div>
</Show>
<Show when={s.activeSessionId() && collapsed()}>
  <button
    type="button"
    ref={press}
    data-turn-status={hasTurnRow() ? "" : undefined}
    data-composer-collapse
    aria-expanded={false}
    aria-label={restoreLabel()}
    data-rc-tip={restoreLabel()}
    onClick={ui.toggleComposerCollapsed}
    class="w-full flex items-center gap-2 rounded-panel border border-border bg-surface-subtle hover:bg-surface-muted px-3 py-1.5 text-xs text-fg-muted text-left transition-colors cursor-pointer min-w-0"
  >
    <Show
      when={hasTurnRow()}
      fallback={
        <>
          <Iconify icon="iconoven:message-text" size={13} class="shrink-0 text-fg-muted" />
          <span class="font-medium text-fg-secondary truncate">Composer minimized</span>
          <Show when={t.todos().length > 0}>
            <span class="shrink-0 rounded-inner border border-border bg-surface px-1.5 py-0.5 font-mono text-2xs tabular-nums text-fg-muted">
              {completedTodos()}/{t.todos().length}
            </span>
          </Show>
        </>
      }
    >
      <Show
        when={isBusy()}
        fallback={<Iconify icon="iconoven:clock" size={13} class="shrink-0 text-fg-muted" />}
      >
        <NeuralMatrixLoader size={12} class="text-accent" />
      </Show>
      <span
        class={`${childrenRunning() ? "shrink-0" : "min-w-0 truncate"} font-medium ${isBusy() ? "ui-shimmer" : "text-fg-secondary"}`}
        style={turnShimmerStyle()}
      >
        {turnPrimary()}
      </span>
      <Show when={turnElapsed()}>
        <span class="shrink-0 text-fg-muted tabular-nums -ml-0.5">· {turnElapsed()}</span>
      </Show>
      <Show when={childrenRunning() && childrenDetail()}>
        <span class="min-w-0 flex-1 truncate whitespace-nowrap overflow-hidden text-xs text-fg-muted">· {childrenDetail()}</span>
      </Show>
      <Show when={!compacting() && cleanTurnHint()}>
        <span class="min-w-0 flex-1 truncate whitespace-nowrap overflow-hidden text-xs text-fg-muted">· {cleanTurnHint()}</span>
      </Show>
    </Show>
    <span class="ml-auto inline-flex items-center gap-1 shrink-0 text-2xs text-fg-muted">
      <Iconify icon="iconoven:chevron-up" size={14} />
    </span>
  </button>
</Show>
<Show when={s.activeSessionId() && !collapsed() && hasTurnRow()}>
  <div role="status" data-turn-status class="mb-1.5 flex items-center gap-2 px-1 text-xs text-fg-muted min-w-0">
    <Show
      when={isBusy()}
      fallback={<Iconify icon="iconoven:clock" size={13} class="shrink-0 text-fg-muted" />}
    >
      <NeuralMatrixLoader size={12} class="text-accent" />
    </Show>
    <span
      class={`${childrenRunning() ? "shrink-0" : "min-w-0 truncate"} font-medium ${isBusy() ? "ui-shimmer" : "text-fg-secondary"}`}
      style={turnShimmerStyle()}
    >
      {turnPrimary()}
    </span>
    <Show when={turnElapsed()}>
      <span class="shrink-0 text-fg-muted tabular-nums -ml-0.5">· {turnElapsed()}</span>
    </Show>
    <Show when={childrenRunning() && childrenDetail()}>
      <span class="min-w-0 flex-1 truncate whitespace-nowrap overflow-hidden text-xs text-fg-muted">· {childrenDetail()}</span>
    </Show>
    <Show when={!compacting() && cleanTurnHint()}>
      <span class="min-w-0 flex-1 truncate whitespace-nowrap overflow-hidden text-xs text-fg-muted">· {cleanTurnHint()}</span>
    </Show>
    <Show when={childrenRunning()}>
      <button
        type="button"
        ref={press}
        data-stop-active-children
        disabled={stoppingChildren()}
        onClick={(e) => t.cancelTurnForSession(s.activeSessionId(), e)}
        aria-label={stoppingChildren() ? "Stopping…" : "Stop all running workers"}
        data-rc-tip={stoppingChildren() ? "Stopping…" : "Stop all running workers"}
        class="ml-auto inline-flex items-center gap-1 rounded-md border border-border bg-surface-subtle enabled:hover:bg-danger-subtle enabled:hover:text-danger enabled:hover:border-[color-mix(in_oklab,var(--danger)_30%,var(--border))] disabled:opacity-50 disabled:cursor-default px-2 py-0.5 text-2xs font-medium text-fg-secondary transition-colors cursor-pointer shrink-0"
      >
        <Iconify icon="iconoven:stop" size={9} />
        <span>{stoppingChildren() ? "Stopping…" : "Stop all"}</span>
      </button>
    </Show>
    <ComposerCollapseToggle withHint={!childrenRunning() && (compacting() || !cleanTurnHint())} />
  </div>
</Show>
<Show when={s.activeSessionId() && t.todos().length && !collapsed()}>
  <section aria-label="Task checklist" class="mb-2 rounded-panel border border-border bg-surface-subtle text-xs overflow-hidden">
    <button type="button" ref={press} onClick={() => t.toggleTodosOpen()} aria-expanded={t.todosOpen()} class="w-full px-3 py-1.5 flex items-center gap-2 text-fg-secondary hover:bg-surface-muted transition-colors cursor-pointer">
      <Iconify icon="iconoven:list-checks" size={13} class={completedTodos() === t.todos().length ? "text-success shrink-0" : "text-accent shrink-0"} />
      <span class="font-medium text-fg">Task plan</span>
      <span class="inline-flex items-center gap-1.5 rounded-inner border border-border bg-surface px-1.5 py-0.5 font-mono text-2xs font-medium tabular-nums text-fg-secondary">
        <span>{completedTodos()}/{t.todos().length}</span>
        <span class="w-8 h-1 rounded-full bg-surface-muted overflow-hidden">
          <span
            class={`block h-full rounded-full transition-all duration-300 ${completedTodos() === t.todos().length ? "bg-success" : "bg-accent"}`}
            style={{ width: `${todoPercent()}%` }}
          />
        </span>
      </span>
      <span class="flex-1 truncate text-left text-fg-muted">{!t.todosOpen() ? stripInlineMarkdown(t.todos().find((item) => item.status === "in_progress")?.text || "") : ""}</span>
      <Iconify icon="iconoven:chevron-down" size={13} class={`shrink-0 text-fg-muted transition-transform duration-150 ${t.todosOpen() ? "rotate-180" : ""}`} />
    </button>
    <Show when={t.todosOpen()}><ol class="px-3 pb-2 pt-1.5 border-t border-border-subtle space-y-1.5 max-h-44 overflow-y-auto overscroll-contain">
      <Index each={t.todos()}>{(item) => {
        const todoBusy = () =>
          item().status === "in_progress" && (t.sessionStatus() === "running" || childrenRunning());
        const todoShimmerStyle = createShimmerStyle(todoBusy);
        return (
          <li class="flex items-start gap-2" data-todo-status={item().status}>
            <Iconify icon={item().status === "completed" ? "iconoven:check-circle" : item().status === "in_progress" ? "iconoven:record" : "iconoven:bullet-sign"} size={13} class={`mt-0.5 shrink-0 ${item().status === "completed" ? "text-success" : item().status === "in_progress" ? "text-accent" : "text-fg-muted"}`} />
            <span class={item().status === "completed" ? "text-fg-muted line-through" : todoBusy() ? "ui-shimmer font-medium text-fg-secondary" : "text-fg"} style={todoShimmerStyle()}>{stripInlineMarkdown(item().text)}</span>
          </li>
        );
      }}</Index>
    </ol></Show>
  </section>
</Show>
<Show when={h.activeHost() && (h.connectionState() !== "connected" || h.activeHost()?.status !== "online")}>
  <div class="rc-delayed-banner">
    <div role="status" class="rounded-panel border border-[color-mix(in_oklab,var(--warning)_26%,var(--border))] bg-warning-subtle px-3.5 py-2.5 text-xs text-fg flex items-start gap-2.5">
      <Iconify icon="iconoven:unlink" size={14} class="text-warning shrink-0 mt-0.5" />
      <div class="flex-1 min-w-0">
        <p class="font-medium text-fg">{typeof navigator !== "undefined" && !navigator.onLine ? "Network offline" : h.connectionState() !== "connected" ? "Reconnecting…" : `${h.activeHost()?.name || "Host"} is offline`}</p>
        <p class="mt-0.5 text-fg-secondary">{typeof navigator !== "undefined" && !navigator.onLine ? "Check your internet connection to continue." : h.connectionState() !== "connected" ? "Restoring connection. Your draft is safe." : "Host is offline. Start Indirect Code on this machine to continue."}</p>
      </div>
      <button type="button" ref={press} onClick={h.reconnect || h.loadHosts} class="shrink-0 inline-flex items-center justify-center rounded-lg border border-border bg-surface px-2.5 py-1 text-xs font-medium text-fg hover:bg-surface-muted transition-colors cursor-pointer">Retry</button>
    </div>
  </div>
</Show>
</>
  );
}
