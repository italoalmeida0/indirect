import { createEffect, createMemo, createSignal, For, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Badge } from "../../../ds/components/controls";
import { Collapse, ConfirmButton } from "../../../ds/components/overlay";
import { press } from "../../../ds/motion/press";
import { ComposerCtx, HostCtx, SessionCtx, SubagentsCtx, SwarmCtx, UICtx } from "../../ctx";
import type { SwarmMember } from "../../types";
import {
  arrayShallowEqual,
  shortModelLabel,
  swarmMemberStatusMeta,
  swarmWorkspaceMeta,
} from "../../utils/swarmTools";
import { FloatMenu } from "../FloatMenu";
import { NeuralMatrixLoader, UnreadDot } from "../LiveIndicators";
import { ModelPickerBody } from "../ModelPickerBody";
import { SwarmAntAvatar } from "./SwarmAntAvatar";

export interface MemberTreeEntry {
  member: SwarmMember;
  depth: number;
}

export interface MemberHierarchy {
  coordinator: SwarmMember | null;
  working: MemberTreeEntry[];
  waiting: MemberTreeEntry[];
  retired: MemberTreeEntry[];
  monitor: SwarmMember | null;
}

function orderTierMembers(tierMembers: readonly SwarmMember[]): MemberTreeEntry[] {
  const byLower = new Map<string, SwarmMember>();
  for (const w of tierMembers) byLower.set(w.name.toLowerCase(), w);

  const childrenByParent = new Map<string, SwarmMember[]>();
  const roots: SwarmMember[] = [];

  for (const w of tierMembers) {
    const selfKey = w.name.toLowerCase();
    const parentKey = (w.addedBy || "").trim().toLowerCase();
    if (parentKey && parentKey !== "coordinator" && parentKey !== selfKey && byLower.has(parentKey)) {
      const list = childrenByParent.get(parentKey) ?? [];
      list.push(w);
      childrenByParent.set(parentKey, list);
    } else {
      roots.push(w);
    }
  }

  const ordered: MemberTreeEntry[] = [];
  const visited = new Set<string>();
  const walk = (member: SwarmMember, depth: number) => {
    const key = member.name.toLowerCase();
    if (visited.has(key)) return;
    visited.add(key);
    ordered.push({ member, depth });
    const kids = childrenByParent.get(key) ?? [];
    for (const kid of kids) walk(kid, Math.min(depth + 1, 3));
  };

  for (const r of roots) walk(r, 0);
  // Defensive pass for any orphan cycle
  for (const w of tierMembers) walk(w, 0);

  return ordered;
}

export function buildMemberHierarchy(members: readonly SwarmMember[]): MemberHierarchy {
  let coordinator: SwarmMember | null = null;
  let monitor: SwarmMember | null = null;
  const workingList: SwarmMember[] = [];
  const waitingList: SwarmMember[] = [];
  const retiredList: SwarmMember[] = [];

  for (const m of members) {
    if (m.role === "coordinator") {
      coordinator = m;
      continue;
    }
    if (m.role === "monitor") {
      monitor = m;
      continue;
    }
    const meta = swarmMemberStatusMeta(m);
    if (m.killed || meta.effectiveState === "killed") {
      retiredList.push(m);
    } else if (meta.effectiveState === "working") {
      workingList.push(m);
    } else {
      waitingList.push(m);
    }
  }

  return {
    coordinator,
    working: orderTierMembers(workingList),
    waiting: orderTierMembers(waitingList),
    retired: orderTierMembers(retiredList),
    monitor,
  };
}

function MemberRow(props: {
  member: SwarmMember;
  depth: number;
  isModelMenuOpen: boolean;
  onToggleModelMenu: (open: boolean) => void;
}) {
  const swarm = useContext(SwarmCtx);
  const sub = useContext(SubagentsCtx);
  const composer = useContext(ComposerCtx);
  const host = useContext(HostCtx);
  const session = useContext(SessionCtx);
  const ui = useContext(UICtx);

  const [modelFilter, setModelFilter] = createSignal("");
  const [switchingModel, setSwitchingModel] = createSignal(false);
  let rowRef: HTMLDivElement | undefined;
  let modelBtnRef: HTMLButtonElement | undefined;

  const models = createMemo(() => composer?.models?.() ?? []);
  const filteredModels = createMemo(() => {
    const q = modelFilter().trim().toLowerCase();
    const all = models();
    if (!q) return all;
    return all.filter(
      (m) =>
        m.id.toLowerCase().includes(q) ||
        (m.name || "").toLowerCase().includes(q) ||
        (m.provider || "").toLowerCase().includes(q) ||
        (m.upstreamModel || "").toLowerCase().includes(q),
    );
  });

  const menuOpen = createMemo(() => props.isModelMenuOpen);
  let wasMenuOpen = false;
  createEffect(() => {
    const open = menuOpen();
    if (open && !wasMenuOpen) {
      setModelFilter("");
      queueMicrotask(() => {
        rowRef?.scrollIntoView?.({ block: "nearest" });
      });
    }
    wasMenuOpen = open;
  });

  const statusMeta = () => swarmMemberStatusMeta(props.member);
  const wsMeta = () => swarmWorkspaceMeta(props.member.workspaceMode);
  const antState = () =>
    props.member.killed
      ? "killed"
      : props.member.lastError
        ? "error"
        : statusMeta().effectiveState;
  const isCurrentlyViewing = () =>
    Boolean(props.member.conversationId && props.member.conversationId === session?.activeSessionId?.());
  const canInspect = () =>
    Boolean(props.member.role !== "coordinator" && props.member.conversationId);
  const pendingApprovalForMember = createMemo(() => {
    if (!sub || props.member.killed) return undefined;
    const cid = props.member.conversationId;
    const lower = props.member.name.toLowerCase();
    return sub
      .pendingChildApprovals()
      .find(
        (p) =>
          (cid && p.sessionId === cid) ||
          (p.agentName && p.agentName.toLowerCase() === lower),
      );
  });
  const hasPendingApproval = () =>
    !props.member.killed && Boolean(pendingApprovalForMember() || props.member.hasPendingApproval);
  const canKill = () =>
    props.member.role === "worker" && !props.member.killed;
  const isWorking = () => statusMeta().effectiveState === "working";
  const canSwitchModel = () =>
    !props.member.killed && props.member.role !== "monitor" && !isWorking();
  const modelDisabled = () =>
    !canSwitchModel() || switchingModel() || (host ? !host.wsOpen() : false);

  const wakeLabel = () => {
    if (statusMeta().effectiveState === "working") return "working";
    if (props.member.wakeMode === "anything") return "any post";
    if (props.member.wakeMode === "mentions") return "mentions";
    return props.member.wakeMode;
  };

  const handleModelPick = async (modelId: string) => {
    props.onToggleModelMenu(false);
    if (!swarm || modelId === props.member.model) return;
    setSwitchingModel(true);
    try {
      await swarm.switchModel(props.member.name, modelId);
    } finally {
      setSwitchingModel(false);
    }
  };

  return (
    <div
      ref={rowRef}
      data-swarm-member-row={props.member.name}
      data-member-role={props.member.role}
      data-member-state={statusMeta().effectiveState}
      data-member-depth={props.depth}
      class={`rc-swarm-member-row rc-swarm-card px-3 py-2.5 space-y-2 min-w-0 ${
        props.member.killed ? "opacity-75" : ""
      }`}
    >
      {/* Top row: identity + run state + actions */}
      <div class="flex items-center gap-2 flex-wrap min-w-0">
        <div class="flex items-center gap-2 min-w-0 flex-1">
          <SwarmAntAvatar
            name={props.member.name}
            isCoordinator={props.member.role === "coordinator"}
            state={antState()}
            variant="tile"
            size="md"
            showStatusDot
          />
          <span class="text-xs font-medium text-fg truncate">{props.member.name}</span>
          <Show when={props.member.role === "coordinator"}>
            <Badge tone="accent" size="sm">Coordinator</Badge>
          </Show>
          <Show when={props.member.role === "monitor"}>
            <Badge tone="neutral" size="sm">Monitor</Badge>
          </Show>
          <Show when={props.member.addedBy && props.member.addedBy !== "coordinator"}>
            <span class="rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px text-2xs text-fg-muted shrink-0">
              helper · {props.member.addedBy}
            </span>
          </Show>
          <Show when={hasPendingApproval()}>
            <span
              data-member-approval-badge={props.member.name}
              data-rc-tip="Waiting for permission approval"
              class="inline-flex items-center gap-1 text-2xs text-fg-secondary font-medium shrink-0"
            >
              <UnreadDot size="sm" tone="warning" />
              <span>Approval</span>
            </span>
          </Show>
        </div>

        {/* Status badge */}
        <span
          data-member-status-badge={props.member.name}
          class={`inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 text-2xs font-medium shrink-0 ${statusMeta().toneClass}`}
        >
          <Show
            when={statusMeta().effectiveState !== "working"}
            fallback={<NeuralMatrixLoader size={10} class="shrink-0" />}
          >
            <Iconify icon={statusMeta().icon} size={11} class="shrink-0" />
          </Show>
          <span>{statusMeta().label}</span>
        </span>
      </div>

      {/* Active background task preview when activeBgCount > 0 */}
      <Show when={statusMeta().bgActive}>
        <div
          data-member-bg-preview={props.member.name}
          class="flex items-center gap-1.5 rounded-lg border border-border-subtle bg-surface-subtle px-2 py-1 text-2xs text-fg-secondary min-w-0"
        >
          <Iconify icon="iconoven:terminal" size={11} class="text-accent shrink-0" />
          <span class="font-mono truncate min-w-0 flex-1">
            {props.member.activeBgLabel || `${props.member.activeBgCount} background task${(props.member.activeBgCount ?? 1) === 1 ? "" : "s"} running`}
          </span>
        </div>
      </Show>

      {/* Quota / runtime error callout */}
      <Show when={props.member.lastError && !props.member.killed}>
        <div
          data-member-error={props.member.name}
          class={`flex items-start gap-1.5 rounded-lg border px-2 py-1 text-2xs min-w-0 ${
            props.member.lastErrorKind === "quota"
              ? "border-warning/35 bg-warning-subtle/60 text-warning"
              : "border-danger/35 bg-danger-subtle/60 text-danger"
          }`}
        >
          <Iconify
            icon={props.member.lastErrorKind === "quota" ? "iconoven:alert-triangle" : "iconoven:alert-circle"}
            size={11}
            class="shrink-0 mt-0.5"
          />
          <span class="min-w-0 flex-1 max-h-24 overflow-y-auto overscroll-contain whitespace-pre-wrap break-words [overflow-wrap:anywhere]">{props.member.lastError}</span>
        </div>
      </Show>

      {/* Metadata strip: wakeMode, workspace, read/post seq cursors */}
      <div class="flex items-center gap-1.5 flex-wrap text-2xs text-fg-muted">
        <Show when={!props.member.killed}>
          <span
            data-rc-tip={`Wake trigger: ${wakeLabel()}`}
            class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 text-fg-secondary shrink-0"
          >
            <Iconify icon="iconoven:at-sign" size={10} class="text-fg-muted shrink-0" />
            <span>{wakeLabel()}</span>
          </span>
        </Show>

        <span
          data-member-workspace={props.member.workspaceMode}
          data-rc-tip={
            props.member.workspacePath
              ? `${wsMeta().tipPrefix}: ${props.member.workspacePath}`
              : wsMeta().tipPrefix
          }
          class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 font-mono text-fg-secondary shrink-0"
        >
          <Iconify icon={wsMeta().icon} size={10} class="text-fg-muted shrink-0" />
          <span>{wsMeta().label}</span>
        </span>

        <span
          data-rc-tip={`Read through #${props.member.lastReadSeq}${props.member.lastPostSeq ? ` · Last post #${props.member.lastPostSeq}` : ""}`}
          class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-0.5 font-mono tabular-nums shrink-0"
        >
          <span>read #{props.member.lastReadSeq}</span>
          <Show when={props.member.lastPostSeq}>
            <span aria-hidden="true" class="text-fg-muted/60">·</span>
            <span>post #{props.member.lastPostSeq}</span>
          </Show>
        </span>
      </div>

      {/* Action bar: Model Switcher + Preview + Kill */}
      <div class="flex items-center justify-between gap-2 flex-wrap pt-1 border-t border-border-subtle">
        {/* Model Switcher trigger + FloatMenu reusing ModelPickerBody */}
        <div class="min-w-0">
          <span
            data-swarm-model-tip={props.member.name}
            data-tip-busy={props.isModelMenuOpen ? "true" : undefined}
            data-rc-tip={
              isWorking()
                ? "Wait until idle to switch model"
                : canSwitchModel()
                  ? `Switch model (${props.member.model || "default"})`
                  : props.member.model || "Model locked"
            }
            class={`inline-flex max-w-full ${modelDisabled() ? "cursor-default" : ""}`}
          >
            <button
              ref={(el) => {
                modelBtnRef = el;
                press(el);
              }}
              type="button"
              disabled={modelDisabled()}
              data-swarm-model-switcher={props.member.name}
              aria-expanded={props.isModelMenuOpen}
              onClick={() => props.onToggleModelMenu(!props.isModelMenuOpen)}
              class={`inline-flex h-6 max-w-full items-center gap-1 rounded-lg border px-2 text-2xs transition-colors cursor-pointer disabled:pointer-events-none disabled:cursor-default disabled:opacity-70 ${
                props.member.lastErrorKind === "quota" && canSwitchModel()
                  ? "border-warning/60 bg-warning-subtle/50 text-fg font-medium hover:bg-warning-subtle"
                  : "border-border bg-surface-subtle text-fg-secondary hover:border-border-strong hover:text-fg"
              }`}
            >
              <Iconify icon="iconoven:cpu" size={11} class="text-fg-muted shrink-0" />
              <span class="truncate max-w-40">
                {switchingModel()
                  ? "Switching…"
                  : shortModelLabel(props.member.model, props.member.modelDisplayName, models())}
              </span>
              <Show when={canSwitchModel()}>
                <Iconify icon="iconoven:chevron-down" size={10} class="text-fg-muted shrink-0" />
              </Show>
            </button>
          </span>

          <FloatMenu
            anchor={() => modelBtnRef}
            open={props.isModelMenuOpen && canSwitchModel()}
            onClose={() => props.onToggleModelMenu(false)}
            placement="bottom-start"
            width="min(23rem, calc(100vw - 1.5rem))"
            aria-label={`Switch model for ${props.member.name}`}
          >
            <Show
              when={models().length > 0}
              fallback={
                <div class="px-3 py-3 text-xs text-fg-muted">
                  No gateway models loaded yet.
                </div>
              }
            >
              <ModelPickerBody
                models={models}
                filtered={filteredModels}
                filter={modelFilter}
                setFilter={setModelFilter}
                activeModelId={() => props.member.model}
                autoFocus={!(ui?.isMobile?.() ?? false)}
                listMaxHeightClass="max-h-80 rc-swarm-model-list"
                onPick={(id) => void handleModelPick(id)}
                onRefresh={composer?.refreshModels}
              />
            </Show>
          </FloatMenu>
        </div>

        {/* Preview + Open full session + inline 2-step ConfirmButton Kill */}
        <div class="rc-swarm-member-actions flex items-center gap-1.5 ml-auto min-w-0 max-w-full">
          <Show when={canInspect()}>
            <Show
              when={!isCurrentlyViewing()}
              fallback={
                <span
                  data-member-viewing={props.member.name}
                  data-rc-tip="Already open in main view"
                  class="inline-flex h-6 items-center gap-1 rounded-lg border border-accent/30 bg-accent-subtle px-2 text-2xs font-medium text-accent shrink-0 select-none"
                >
                  <Iconify icon="iconoven:eye" size={11} class="shrink-0" />
                  <span>Viewing</span>
                </span>
              }
            >
              <button
                type="button"
                ref={press}
                data-member-preview={props.member.name}
                data-rc-tip={`Preview ${props.member.name} transcript`}
                aria-label={`Preview ${props.member.name}`}
                onClick={() => swarm?.inspectMember(props.member.name)}
                class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1 shrink-0"
              >
                <Iconify icon="iconoven:eye" size={11} class="shrink-0" />
                <span class="ui-button-label">Preview</span>
              </button>
              <Show when={session?.openChildSession}>
                <button
                  type="button"
                  ref={press}
                  data-member-open={props.member.name}
                  data-rc-tip={`Open ${props.member.name} in full screen`}
                  aria-label={`Open ${props.member.name}`}
                  onClick={() => session!.openChildSession!(props.member.conversationId)}
                  class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1 shrink-0"
                >
                  <Iconify icon="iconoven:arrow-up-right" size={11} class="shrink-0" />
                  <span class="ui-button-label">Open</span>
                </button>
              </Show>
            </Show>
          </Show>
          <Show when={canKill()}>
            <ConfirmButton
              label="Kill"
              question={`Kill ${props.member.name}?`}
              confirmLabel="Kill"
              size="xs"
              disabled={host ? !host.wsOpen() : false}
              onConfirm={() => swarm?.killMember(props.member.name)}
            />
          </Show>
        </div>
      </div>
    </div>
  );
}

export function SwarmMembersTab() {
  const swarm = useContext(SwarmCtx);
  if (!swarm) return null;

  const [retiredOpen, setRetiredOpen] = createSignal(false);
  let prevSwarmId: string | null = null;
  const snap = () => swarm.activeSwarm();

  createEffect(() => {
    const id = snap()?.swarmId ?? null;
    if (prevSwarmId && id && id !== prevSwarmId) {
      setRetiredOpen(false);
    }
    prevSwarmId = id;
  });

  const hierarchy = createMemo(() => buildMemberHierarchy(snap()?.members ?? []));
  const coordName = createMemo(() => hierarchy().coordinator?.name ?? null);
  const workingNames = createMemo(
    () => hierarchy().working.map((entry) => entry.member.name),
    undefined,
    { equals: arrayShallowEqual },
  );
  const waitingNames = createMemo(
    () => hierarchy().waiting.map((entry) => entry.member.name),
    undefined,
    { equals: arrayShallowEqual },
  );
  const retiredNames = createMemo(
    () => hierarchy().retired.map((entry) => entry.member.name),
    undefined,
    { equals: arrayShallowEqual },
  );
  const totalWorkerCount = () =>
    workingNames().length + waitingNames().length + retiredNames().length;
  const entryByName = createMemo(() => {
    const map = new Map<string, MemberTreeEntry>();
    const h = hierarchy();
    for (const entry of h.working) map.set(entry.member.name, entry);
    for (const entry of h.waiting) map.set(entry.member.name, entry);
    for (const entry of h.retired) map.set(entry.member.name, entry);
    return map;
  });

  const toggleModelMenu = (memberName: string, open: boolean) => {
    swarm.setModelSwitcherMember(open ? memberName : null);
  };

  const renderTierList = (names: () => string[]) => (
    <div class="space-y-2">
      <For each={names()}>
        {(name) => {
          const entry = () => entryByName().get(name);
          return (
            <Show when={entry()}>
              {(resolved) => (
                <div
                  class={resolved().depth > 0 ? "pl-3 border-l border-border" : undefined}
                  style={
                    resolved().depth > 1
                      ? { "margin-left": `${(resolved().depth - 1) * 0.75}rem` }
                      : undefined
                  }
                >
                  <MemberRow
                    member={resolved().member}
                    depth={resolved().depth}
                    isModelMenuOpen={swarm.modelSwitcherMember() === name}
                    onToggleModelMenu={(open) => toggleModelMenu(name, open)}
                  />
                </div>
              )}
            </Show>
          );
        }}
      </For>
    </div>
  );

  return (
    <Show when={snap()}>
      <div data-swarm-tab-panel="members" class="rc-swarm-tab-body space-y-3.5 px-3.5 py-3.5">
        {/* Coordinator */}
        <Show when={hierarchy().coordinator}>
          {(coord) => (
            <section class="space-y-1.5">
              <h4 class="px-0.5 text-2xs font-medium text-fg-muted">Coordinator</h4>
              <MemberRow
                member={coord()}
                depth={0}
                isModelMenuOpen={Boolean(coordName() && swarm.modelSwitcherMember() === coordName())}
                onToggleModelMenu={(open) => {
                  const name = coordName();
                  if (name) toggleModelMenu(name, open);
                }}
              />
            </section>
          )}
        </Show>

        {/* Workers grouped by Working -> Waiting -> collapsible Retired */}
        <Show
          when={totalWorkerCount() > 0}
          fallback={
            <section class="space-y-1.5">
              <div class="flex items-center justify-between px-0.5">
                <h4 class="text-2xs font-medium text-fg-muted">Workers</h4>
                <span class="font-mono text-2xs text-fg-muted tabular-nums">0</span>
              </div>
              <div class="rc-swarm-card px-3.5 py-3 text-xs text-fg-muted">
                No workers spawned yet.
              </div>
            </section>
          }
        >
          <Show when={workingNames().length > 0}>
            <section data-swarm-member-tier="working" class="space-y-1.5">
              <div class="flex items-center justify-between px-0.5">
                <h4 class="text-2xs font-medium text-fg-muted">Working</h4>
                <span
                  data-swarm-tier-count="working"
                  class="font-mono text-2xs text-fg-muted tabular-nums"
                >
                  {workingNames().length}
                </span>
              </div>
              {renderTierList(workingNames)}
            </section>
          </Show>

          <Show when={waitingNames().length > 0}>
            <section data-swarm-member-tier="waiting" class="space-y-1.5">
              <div class="flex items-center justify-between px-0.5">
                <h4 class="text-2xs font-medium text-fg-muted">Waiting</h4>
                <span
                  data-swarm-tier-count="waiting"
                  class="font-mono text-2xs text-fg-muted tabular-nums"
                >
                  {waitingNames().length}
                </span>
              </div>
              {renderTierList(waitingNames)}
            </section>
          </Show>

          <Show when={retiredNames().length > 0}>
            <section data-swarm-member-tier="retired" class="space-y-1.5">
              <button
                type="button"
                ref={press}
                data-swarm-retired-toggle
                aria-expanded={retiredOpen()}
                onClick={() => setRetiredOpen((v) => !v)}
                class="group/retired flex w-full items-center justify-between gap-2 rounded-control border border-border-subtle bg-surface/60 px-2.5 py-1.5 text-2xs font-medium text-fg-muted hover:border-border hover:bg-surface hover:text-fg transition-colors cursor-pointer focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-ring"
              >
                <span class="inline-flex items-center gap-1.5">
                  <Iconify
                    icon="iconoven:chevron-right"
                    size={12}
                    class={`shrink-0 text-fg-muted group-hover/retired:text-fg transition-transform duration-150 ${
                      retiredOpen() ? "rotate-90 text-fg" : ""
                    }`}
                  />
                  <span>Retired</span>
                </span>
                <span
                  data-swarm-tier-count="retired"
                  class="font-mono text-2xs text-fg-muted tabular-nums"
                >
                  {retiredNames().length}
                </span>
              </button>
              <Collapse open={retiredOpen()}>
                <div class="pt-0.5">
                  {renderTierList(retiredNames)}
                </div>
              </Collapse>
            </section>
          </Show>
        </Show>

        {/* Monitor (read-only watch) */}
        <Show when={hierarchy().monitor}>
          {(mon) => (
            <section class="space-y-1.5">
              <h4 class="px-0.5 text-2xs font-medium text-fg-muted">Stall monitor</h4>
              <MemberRow
                member={mon()}
                depth={0}
                isModelMenuOpen={false}
                onToggleModelMenu={() => {}}
              />
            </section>
          )}
        </Show>
      </div>
    </Show>
  );
}
