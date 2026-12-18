import { createEffect, createMemo, createSignal, For, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Badge } from "../../../ds/components/controls";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { SessionCtx, SwarmCtx } from "../../ctx";
import {
  buildGraphSnapshotAtSeq,
  flatTopHexPoints,
  type DerivedWorkstreamStatus,
  type HiveCellNode,
  type MentionGraphNode,
} from "../../utils/swarmTools";
import { NeuralMatrixLoader } from "../LiveIndicators";
import { SwarmBeeAvatar, SwarmBeeSvg, normalizeSwarmBeeState } from "./SwarmBeeAvatar";

type GraphMode = "hive" | "mentions";

const SPEEDS = [0.5, 1, 2, 4] as const;
const HEX_RADIUS = 50;
const COORD_HALF_W = 54;
const COORD_HALF_H = 16;
const WORKER_RADIUS = 19;

function statusStrokeVar(status: DerivedWorkstreamStatus): string {
  switch (status) {
    case "done":
      return "var(--success)";
    case "stopped":
      return "var(--warning)";
    case "blocked":
      return "var(--danger)";
    case "review":
      return "var(--tone-sky)";
    case "waiting":
      return "var(--border-strong)";
    default:
      return "var(--accent)";
  }
}

function statusBadgeMeta(status: DerivedWorkstreamStatus): {
  label: string;
  tone: "accent" | "success" | "warning" | "danger" | "info" | "neutral";
} {
  switch (status) {
    case "done":
      return { label: "Done", tone: "success" };
    case "stopped":
      return { label: "Stopped", tone: "warning" };
    case "blocked":
      return { label: "Blocked", tone: "danger" };
    case "review":
      return { label: "In review", tone: "info" };
    case "waiting":
      return { label: "Waiting", tone: "neutral" };
    default:
      return { label: "Active", tone: "accent" };
  }
}

function mentionNodeStatusBadge(node: MentionGraphNode): {
  label: string;
  tone: "accent" | "success" | "warning" | "danger" | "info" | "neutral";
} {
  if (node.role === "coordinator") {
    if (node.status === "done") return { label: "Done", tone: "success" };
    if (node.status === "blocked") return { label: "Blocked", tone: "danger" };
    if (node.status === "active") return { label: "Working", tone: "accent" };
    return { label: "Waiting", tone: "neutral" };
  }
  if (node.status === "active") return { label: "Working", tone: "accent" };
  return statusBadgeMeta(node.status);
}

/** Exact ray intersection outside a Mentions node perimeter (capsule for coordinator, circle for workers). */
function nodeBoundaryPoint(
  node: MentionGraphNode,
  ux: number,
  uy: number,
  extraPad: number,
): { x: number; y: number } {
  if (node.role !== "coordinator") {
    const r = WORKER_RADIUS + extraPad;
    return { x: node.x + ux * r, y: node.y + uy * r };
  }
  const r = COORD_HALF_H + extraPad;
  const flatHalf = COORD_HALF_W - COORD_HALF_H;
  if (Math.abs(uy) > 1e-4) {
    const ty = r / Math.abs(uy);
    if (Math.abs(ux) * ty <= flatHalf) {
      return { x: node.x + ux * ty, y: node.y + uy * ty };
    }
  }
  const capX = ux >= 0 ? flatHalf : -flatHalf;
  const b = ux * capX;
  const disc = Math.max(0, b * b - (capX * capX - r * r));
  const t = b + Math.sqrt(disc);
  return { x: node.x + ux * t, y: node.y + uy * t };
}

/** Positions outer worker labels radially away from center so zero edges or arrowheads cross text. */
function outerLabelLayout(node: MentionGraphNode): {
  x: number;
  y: number;
  anchor: "start" | "middle" | "end";
} {
  const dist = Math.max(1, Math.hypot(node.x, node.y));
  const ux = node.x / dist;
  const uy = node.y / dist;
  if (uy < -0.55) {
    return { x: node.x, y: node.y - WORKER_RADIUS - 10, anchor: "middle" };
  }
  if (uy > 0.55) {
    return { x: node.x, y: node.y + WORKER_RADIUS + 14, anchor: "middle" };
  }
  if (ux >= 0) {
    return { x: node.x + WORKER_RADIUS + 9, y: node.y + 3.5, anchor: "start" };
  }
  return { x: node.x - WORKER_RADIUS - 9, y: node.y + 3.5, anchor: "end" };
}

function truncateLabel(text: string, max = 16): string {
  if (text.length <= max) return text;
  return `${text.slice(0, max - 1)}…`;
}

function wrapHexTitle(title: string, maxPerLine = 13): [string, string?] {
  const clean = title.trim();
  if (clean.length <= maxPerLine) return [clean];
  const words = clean.split(/\s+/);
  if (words.length >= 2) {
    let line1 = "";
    let idx = 0;
    while (idx < words.length) {
      const next = line1 ? `${line1} ${words[idx]}` : words[idx]!;
      if (line1 && next.length > maxPerLine) break;
      line1 = next;
      idx++;
    }
    const rest = words.slice(idx).join(" ");
    if (rest) return [truncateLabel(line1, maxPerLine), truncateLabel(rest, maxPerLine)];
  }
  return [truncateLabel(clean, maxPerLine)];
}

export function SwarmGraphTab() {
  const swarm = useContext(SwarmCtx);
  const session = useContext(SessionCtx);
  if (!swarm) return null;

  const snap = () => swarm.activeSwarm();

  const memberConvIdByLower = createMemo(() => {
    const map = new Map<string, string>();
    for (const m of snap()?.members ?? []) {
      if (m.conversationId) map.set(m.name.toLowerCase(), m.conversationId);
    }
    return map;
  });

  const isViewingMember = (memberName: string): boolean => {
    const activeId = session?.activeSessionId?.();
    if (!activeId) return false;
    const cid = memberConvIdByLower().get(memberName.toLowerCase());
    return Boolean(cid && cid === activeId);
  };

  const [mode, setMode] = createSignal<GraphMode>("hive");
  const [zoom, setZoom] = createSignal(1);
  const [pan, setPan] = createSignal({ x: 0, y: 0 });
  const [dragging, setDragging] = createSignal(false);
  const [selectedCellId, setSelectedCellId] = createSignal<string | null>("coordinator");
  const [selectedMentionNode, setSelectedMentionNode] = createSignal<string | null>(null);

  // Timeline replay state: null = pinned to live headSeq
  const [scrubSeq, setScrubSeq] = createSignal<number | null>(null);
  const [playing, setPlaying] = createSignal(false);
  const [speed, setSpeed] = createSignal<(typeof SPEEDS)[number]>(1);

  let prevSwarmId: string | undefined;
  createEffect(() => {
    const nextId = snap()?.swarmId;
    if (nextId !== prevSwarmId) {
      prevSwarmId = nextId;
      setPlaying(false);
      setScrubSeq(null);
      setZoom(1);
      setPan({ x: 0, y: 0 });
      setSelectedCellId("coordinator");
      setSelectedMentionNode(null);
    }
  });

  const headSeq = createMemo(() => Math.max(1, snap()?.headSeq ?? 1));
  const currentSeq = createMemo(() => {
    const s = scrubSeq();
    const head = headSeq();
    if (s === null) return head;
    return Math.max(1, Math.min(head, s));
  });
  const isLive = createMemo(() => scrubSeq() === null || currentSeq() >= headSeq());

  const graph = createMemo(() => {
    const sw = snap();
    if (!sw) return null;
    return buildGraphSnapshotAtSeq(sw, currentSeq(), HEX_RADIUS);
  });

  // Compute viewBox bounds that frame all nodes cleanly on Fit
  const baseBounds = createMemo(() => {
    const g = graph();
    if (!g) return { minX: -200, minY: -170, width: 400, height: 340 };
    const pts =
      mode() === "hive"
        ? g.hiveCells.map((c) => ({ x: c.x, y: c.y }))
        : g.mentionNodes.map((n) => ({ x: n.x, y: n.y }));
    if (pts.length === 0) return { minX: -200, minY: -170, width: 400, height: 340 };
    let minX = Infinity;
    let maxX = -Infinity;
    let minY = Infinity;
    let maxY = -Infinity;
    for (const p of pts) {
      if (p.x < minX) minX = p.x;
      if (p.x > maxX) maxX = p.x;
      if (p.y < minY) minY = p.y;
      if (p.y > maxY) maxY = p.y;
    }
    const padX = mode() === "hive" ? HEX_RADIUS * 1.55 : 116;
    const padY = mode() === "hive" ? HEX_RADIUS * 1.55 : 68;
    const width = Math.max(320, maxX - minX + padX * 2);
    const height = Math.max(260, maxY - minY + padY * 2);
    const cx = (minX + maxX) / 2;
    const cy = (minY + maxY) / 2;
    return {
      minX: cx - width / 2,
      minY: cy - height / 2,
      width,
      height,
    };
  });

  const viewBox = createMemo(() => {
    const b = baseBounds();
    const z = zoom();
    const p = pan();
    const w = b.width / z;
    const h = b.height / z;
    const cx = b.minX + b.width / 2 - p.x;
    const cy = b.minY + b.height / 2 - p.y;
    return `${(cx - w / 2).toFixed(1)} ${(cy - h / 2).toFixed(1)} ${w.toFixed(1)} ${h.toFixed(1)}`;
  });

  const resetView = () => {
    setZoom(1);
    setPan({ x: 0, y: 0 });
  };

  // Auto-load full board history when user scrubs into unloaded tail region
  const maybeHydrateHistory = (targetSeq: number) => {
    const sw = snap();
    if (sw && sw.tailFromSeq > 1 && targetSeq < sw.tailFromSeq) {
      void swarm.loadAllMessagesForReplay();
    }
  };

  // Playback timer
  let playTimer: ReturnType<typeof setInterval> | undefined;
  const stopPlayTimer = () => {
    if (playTimer !== undefined) {
      clearInterval(playTimer);
      playTimer = undefined;
    }
  };
  onCleanup(stopPlayTimer);

  createEffect(() => {
    stopPlayTimer();
    if (!playing()) return;
    const intervalMs = Math.max(140, Math.round(750 / speed()));
    playTimer = setInterval(() => {
      const head = headSeq();
      setScrubSeq((prev) => {
        const cur = prev === null ? 1 : prev;
        if (cur >= head) {
          setPlaying(false);
          return null;
        }
        return cur + 1;
      });
    }, intervalMs);
  });

  const togglePlay = () => {
    if (playing()) {
      setPlaying(false);
      return;
    }
    const sw = snap();
    if (sw && sw.tailFromSeq > 1) {
      void swarm.loadAllMessagesForReplay();
    }
    if (isLive()) {
      setScrubSeq(1);
    }
    setPlaying(true);
  };

  const snapLive = () => {
    setPlaying(false);
    setScrubSeq(null);
  };

  const cycleSpeed = () => {
    const idx = SPEEDS.indexOf(speed());
    setSpeed(SPEEDS[(idx + 1) % SPEEDS.length]!);
  };

  // Pointer drag pan
  let dragStart: { x: number; y: number; panX: number; panY: number } | null = null;
  let stageRef: HTMLDivElement | undefined;

  const onPointerDownStage = (e: PointerEvent) => {
    if (e.button !== 0) return;
    if ((e.target as HTMLElement | null)?.closest("button, [data-graph-interactive]")) return;
    dragStart = { x: e.clientX, y: e.clientY, panX: pan().x, panY: pan().y };
    setDragging(true);
    try {
      (e.currentTarget as HTMLElement).setPointerCapture(e.pointerId);
    } catch {}
  };

  const onPointerMoveStage = (e: PointerEvent) => {
    if (!dragStart || !stageRef) return;
    const rect = stageRef.getBoundingClientRect();
    if (rect.width <= 0 || rect.height <= 0) return;
    const b = baseBounds();
    const scaleX = (b.width / zoom()) / rect.width;
    const scaleY = (b.height / zoom()) / rect.height;
    const dx = (e.clientX - dragStart.x) * scaleX;
    const dy = (e.clientY - dragStart.y) * scaleY;
    setPan({ x: dragStart.panX + dx, y: dragStart.panY + dy });
  };

  const onPointerUpStage = () => {
    dragStart = null;
    setDragging(false);
  };

  const selectedHiveCell = createMemo<HiveCellNode | null>(() => {
    const g = graph();
    const id = selectedCellId();
    if (!g || !id) return null;
    return g.hiveCells.find((c) => c.id === id) ?? g.hiveCells[0] ?? null;
  });

  const selectedMention = createMemo<MentionGraphNode | null>(() => {
    const g = graph();
    const name = selectedMentionNode();
    if (!g) return null;
    if (name) {
      const hit = g.mentionNodes.find((n) => n.name === name);
      if (hit) return hit;
    }
    return g.mentionNodes[0] ?? null;
  });

  const hiveCellById = createMemo(() => {
    const map = new Map<string, HiveCellNode>();
    for (const cell of graph()?.hiveCells ?? []) map.set(cell.id, cell);
    return map;
  });

  const mentionNodeByLower = createMemo(() => {
    const map = new Map<string, MentionGraphNode>();
    for (const node of graph()?.mentionNodes ?? []) map.set(node.name.toLowerCase(), node);
    return map;
  });

  return (
    <Show when={snap() && graph()}>
      <div data-swarm-tab-panel="graph" class="rc-swarm-tab-body flex flex-col flex-1 min-h-0 px-3.5 py-3 gap-2.5">
        {/* Top bar: Hive | Mentions SegmentedControl + Zoom controls */}
        <div class="flex items-center justify-between gap-2 flex-wrap shrink-0">
          <SegmentedControl<GraphMode>
            size="sm"
            label="Swarm graph view"
            value={mode()}
            onChange={(next) => {
              setMode(next);
              resetView();
            }}
            options={[
              {
                value: "hive",
                label: (
                  <span class="inline-flex items-center gap-1.5">
                    <Iconify icon="lucide:hexagon" size={12} class="shrink-0" />
                    <span>Hive</span>
                  </span>
                ),
              },
              {
                value: "mentions",
                label: (
                  <span class="inline-flex items-center gap-1.5">
                    <Iconify icon="lucide:waypoints" size={12} class="shrink-0" />
                    <span>Mentions</span>
                  </span>
                ),
              },
            ]}
          />

          <div class="flex items-center gap-1 shrink-0">
            <button
              type="button"
              ref={press}
              data-graph-zoom-out
              data-rc-tip="Zoom out"
              aria-label="Zoom out"
              onClick={() => setZoom((z) => Math.max(0.55, Number((z - 0.2).toFixed(2))))}
              class="ui-icon-button ui-icon-button-xs border border-border bg-surface text-fg-secondary hover:text-fg"
            >
              <Iconify icon="lucide:zoom-out" size={13} />
            </button>
            <button
              type="button"
              ref={press}
              data-graph-zoom-in
              data-rc-tip="Zoom in"
              aria-label="Zoom in"
              onClick={() => setZoom((z) => Math.min(2.4, Number((z + 0.2).toFixed(2))))}
              class="ui-icon-button ui-icon-button-xs border border-border bg-surface text-fg-secondary hover:text-fg"
            >
              <Iconify icon="lucide:zoom-in" size={13} />
            </button>
            <button
              type="button"
              ref={press}
              data-graph-zoom-fit
              data-rc-tip="Fit graph to view"
              aria-label="Fit graph"
              onClick={resetView}
              class="ui-button ui-button-secondary ui-button-xs"
            >
              <span class="ui-button-label">Fit</span>
            </button>
          </div>
        </div>

        {/* Interactive SVG Canvas */}
        <div
          ref={stageRef}
          data-no-drag=""
          data-swarm-graph-stage={mode()}
          onPointerDown={onPointerDownStage}
          onPointerMove={onPointerMoveStage}
          onPointerUp={onPointerUpStage}
          onPointerCancel={onPointerUpStage}
          onWheel={(e) => {
            e.preventDefault();
            const delta = e.deltaY > 0 ? -0.12 : 0.12;
            setZoom((z) => Math.max(0.55, Math.min(2.4, Number((z + delta).toFixed(2)))));
          }}
          class={`rc-swarm-graph-stage flex-1 min-h-[15.5rem] ${dragging() ? "cursor-grabbing" : "cursor-grab"}`}
        >
          <svg
            data-swarm-graph-svg={mode()}
            viewBox={viewBox()}
            class="h-full w-full block"
            role="img"
            aria-label={mode() === "hive" ? "Swarm Hive map" : "Swarm Mentions interaction graph"}
          >
            <defs>
              <marker
                id="rc-swarm-arrow"
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="5.5"
                markerHeight="5.5"
                orient="auto-start-reverse"
              >
                <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--text-muted)" />
              </marker>
              <marker
                id="rc-swarm-arrow-accent"
                viewBox="0 0 10 10"
                refX="8"
                refY="5"
                markerWidth="6"
                markerHeight="6"
                orient="auto-start-reverse"
              >
                <path d="M 1 1.5 L 8.5 5 L 1 8.5 z" fill="var(--accent)" />
              </marker>
            </defs>

            {/* ===== HIVE HEXAGONAL MAP ===== */}
            <Show when={mode() === "hive"}>
              {/* Wait dashed arrows between hex cells */}
              <g aria-hidden="true">
                <For each={graph()!.hiveWaitArrows}>
                  {(arrow) => {
                    const from = () => hiveCellById().get(arrow.fromCellId);
                    const to = () => hiveCellById().get(arrow.toCellId);
                    return (
                      <Show when={from() && to()}>
                        {(() => {
                          const f = from()!;
                          const t = to()!;
                          const dx = t.x - f.x;
                          const dy = t.y - f.y;
                          const dist = Math.max(1, Math.hypot(dx, dy));
                          const ux = dx / dist;
                          const uy = dy / dist;
                          const sx = f.x + ux * (HEX_RADIUS * 0.88);
                          const sy = f.y + uy * (HEX_RADIUS * 0.88);
                          const ex = t.x - ux * (HEX_RADIUS * 0.96);
                          const ey = t.y - uy * (HEX_RADIUS * 0.96);
                          return (
                            <line
                              data-hive-wait-arrow={`${arrow.fromCellId}->${arrow.toCellId}`}
                              x1={sx.toFixed(1)}
                              y1={sy.toFixed(1)}
                              x2={ex.toFixed(1)}
                              y2={ey.toFixed(1)}
                              stroke="var(--text-muted)"
                              stroke-width="1.35"
                              stroke-dasharray="4 3"
                              opacity="0.7"
                              marker-end="url(#rc-swarm-arrow)"
                            />
                          );
                        })()}
                      </Show>
                    );
                  }}
                </For>
              </g>

              {/* Hex cells */}
              <g>
                <For each={graph()!.hiveCells}>
                  {(cell) => {
                    const selected = () => selectedHiveCell()?.id === cell.id;
                    const strokeColor = () => statusStrokeVar(cell.status);
                    const progressArcColor = () =>
                      cell.status === "done" || cell.completionRatio >= 1
                        ? "var(--success)"
                        : "var(--accent)";
                    const fillColor = () =>
                      cell.status === "done"
                        ? "color-mix(in oklab, var(--success) 11%, var(--surface))"
                        : cell.status === "stopped"
                          ? "color-mix(in oklab, var(--warning) 10%, var(--surface))"
                          : cell.status === "blocked"
                            ? "color-mix(in oklab, var(--danger) 11%, var(--surface))"
                            : cell.isCoordinator
                              ? "color-mix(in oklab, var(--accent) 12%, var(--surface))"
                              : `color-mix(in oklab, var(${cell.toneVar}) ${Math.round(6 + cell.completionRatio * 12)}%, var(--surface))`;
                    const ringCircumference = 2 * Math.PI * 16;
                    const progressDash = () =>
                      ringCircumference * (1 - Math.max(0, Math.min(1, cell.completionRatio)));

                    return (
                      <g
                        data-graph-interactive
                        data-hive-cell={cell.id}
                        data-cell-status={cell.status}
                        data-selected={selected() ? "true" : undefined}
                        role="button"
                        tabIndex={0}
                        aria-label={`${cell.title} (${statusBadgeMeta(cell.status).label})`}
                        class="rc-swarm-hex-group"
                        onClick={() => setSelectedCellId(cell.id)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            setSelectedCellId(cell.id);
                          }
                        }}
                      >
                        {/* Subtle pulse outer ring on active cells */}
                        <Show when={cell.status === "active"}>
                          <polygon
                            points={flatTopHexPoints(cell.x, cell.y, HEX_RADIUS + 4)}
                            fill="none"
                            stroke="var(--accent)"
                            stroke-width="1"
                            class="rc-swarm-pulse-ring"
                          />
                        </Show>
                        {/* Crisp status-faithful selection halo (never overrides Blocked rose with teal) */}
                        <Show when={selected() && cell.status !== "active"}>
                          <polygon
                            points={flatTopHexPoints(cell.x, cell.y, HEX_RADIUS + 4.5)}
                            fill="none"
                            stroke={strokeColor()}
                            stroke-width="1.25"
                            opacity="0.42"
                          />
                        </Show>
                        <polygon
                          points={flatTopHexPoints(cell.x, cell.y, HEX_RADIUS)}
                          fill={fillColor()}
                          stroke={strokeColor()}
                          stroke-width={selected() ? "2.25" : cell.isCoordinator ? "1.75" : "1.25"}
                          stroke-dasharray={cell.status === "stopped" ? "4 3" : undefined}
                          class="rc-swarm-hex-poly"
                        />
                        {/* Completion mini-ring inside top of hex: completed arcs ALWAYS teal/green */}
                        <circle
                          cx={cell.x}
                          cy={cell.y - 18}
                          r="11"
                          fill="var(--surface)"
                          stroke="var(--border)"
                          stroke-width="2"
                        />
                        <Show when={cell.completionRatio > 0}>
                          <circle
                            data-hive-progress-arc={cell.id}
                            cx={cell.x}
                            cy={cell.y - 18}
                            r="11"
                            fill="none"
                            stroke={progressArcColor()}
                            stroke-width="2"
                            stroke-linecap="round"
                            stroke-dasharray={`${(2 * Math.PI * 11).toFixed(1)}`}
                            stroke-dashoffset={`${(2 * Math.PI * 11 * (1 - Math.max(0, Math.min(1, cell.completionRatio)))).toFixed(1)}`}
                            transform={`rotate(-90 ${cell.x} ${cell.y - 18})`}
                          />
                        </Show>
                        <text
                          x={cell.x}
                          y={cell.y - 14.8}
                          text-anchor="middle"
                          fill="var(--foreground)"
                          font-size="8.2"
                          font-weight="500"
                          font-family="var(--font-code)"
                        >
                          {cell.totalCount > 0 ? `${cell.doneCount}/${cell.totalCount}` : `${Math.round(progressDash() >= 0 ? cell.completionRatio * 100 : 0)}%`}
                        </text>

                        {/* Cell title + Queen/worker bees balanced inside hex geometry */}
                        {(() => {
                          const [line1, line2] = wrapHexTitle(cell.title, 13);
                          if (cell.isCoordinator) {
                            return (
                              <>
                                <text
                                  x={cell.x}
                                  y={cell.y + 6}
                                  text-anchor="middle"
                                  fill="var(--foreground)"
                                  font-size="9.2"
                                  font-weight="500"
                                  font-family="var(--font-body)"
                                >
                                  {line1}
                                </text>
                                <SwarmBeeSvg
                                  name="coordinator"
                                  isCoordinator
                                  state={normalizeSwarmBeeState(cell.status)}
                                  x={cell.x - 14}
                                  y={cell.y + 9}
                                  size={28}
                                  decorative
                                />
                              </>
                            );
                          }

                          const totalWorkers = cell.workers.length;
                          const overflow = totalWorkers > 4 ? totalWorkers - 3 : 0;
                          const shownWorkers = overflow > 0 ? cell.workers.slice(0, 3) : cell.workers;
                          const beeSize =
                            totalWorkers <= 1
                              ? 22
                              : totalWorkers === 2
                                ? 20
                                : totalWorkers === 3
                                  ? 18
                                  : 15;
                          const step =
                            totalWorkers === 2
                              ? 20
                              : totalWorkers === 3
                                ? 16
                                : 13;
                          const rowShiftX = overflow > 0 ? -6 : 0;
                          const beeY =
                            (line2 ? cell.y + 15.5 : cell.y + 13.5) +
                            Math.round((22 - beeSize) * 0.4);

                          return (
                            <>
                              <text
                                x={cell.x}
                                y={line2 ? cell.y + 2.5 : cell.y + 6.5}
                                text-anchor="middle"
                                fill="var(--foreground)"
                                font-size="9.2"
                                font-weight="500"
                                font-family="var(--font-body)"
                              >
                                {line1}
                              </text>
                              <Show when={line2}>
                                <text
                                  x={cell.x}
                                  y={cell.y + 12.5}
                                  text-anchor="middle"
                                  fill="var(--foreground)"
                                  font-size="9.2"
                                  font-weight="500"
                                  font-family="var(--font-body)"
                                >
                                  {line2}
                                </text>
                              </Show>
                              <For each={shownWorkers}>
                                {(w, idx) => {
                                  const count = shownWorkers.length;
                                  const cx = cell.x + rowShiftX + (idx() - (count - 1) / 2) * step;
                                  return (
                                    <SwarmBeeSvg
                                      name={w.name}
                                      state={normalizeSwarmBeeState(w.state)}
                                      x={cx - beeSize / 2}
                                      y={beeY}
                                      size={beeSize}
                                      decorative
                                    />
                                  );
                                }}
                              </For>
                              <Show when={overflow > 0}>
                                <text
                                  x={cell.x + 21}
                                  y={beeY + beeSize * 0.72}
                                  text-anchor="middle"
                                  fill="var(--text-secondary)"
                                  font-size="8"
                                  font-weight="500"
                                  font-family="var(--font-code)"
                                >
                                  +{overflow}
                                </text>
                              </Show>
                            </>
                          );
                        })()}
                      </g>
                    );
                  }}
                </For>
              </g>
            </Show>

            {/* ===== MENTIONS DIRECTED GRAPH ===== */}
            <Show when={mode() === "mentions"}>
              {/* Directed curved edges trimmed cleanly outside node perimeters & arrowheads */}
              <g>
                <For each={graph()!.mentionEdges}>
                  {(edge) => {
                    const from = () => mentionNodeByLower().get(edge.from.toLowerCase());
                    const to = () => mentionNodeByLower().get(edge.to.toLowerCase());
                    return (
                      <Show when={from() && to()}>
                        {(() => {
                          const f = from()!;
                          const t = to()!;
                          const dx = t.x - f.x;
                          const dy = t.y - f.y;
                          const dist = Math.max(1, Math.hypot(dx, dy));
                          const nx = -dy / dist;
                          const ny = dx / dist;
                          const curve = Math.min(22, dist * 0.14);
                          const mx = (f.x + t.x) / 2 + nx * curve;
                          const my = (f.y + t.y) / 2 + ny * curve;

                          // Trim start & end along quadratic curve tangents toward (mx, my)
                          const sdx = mx - f.x;
                          const sdy = my - f.y;
                          const sLen = Math.max(1, Math.hypot(sdx, sdy));
                          const startPt = nodeBoundaryPoint(f, sdx / sLen, sdy / sLen, 4.5);

                          const edx = mx - t.x;
                          const edy = my - t.y;
                          const eLen = Math.max(1, Math.hypot(edx, edy));
                          const endPt = nodeBoundaryPoint(t, edx / eLen, edy / eLen, 8.5);

                          const strokeW = Math.min(3.2, 1.15 + edge.weight * 0.45);
                          const lx = 0.25 * startPt.x + 0.5 * mx + 0.25 * endPt.x;
                          const ly = 0.25 * startPt.y + 0.5 * my + 0.25 * endPt.y;
                          return (
                            <g data-mention-edge={edge.id} data-edge-weight={edge.weight}>
                              <path
                                d={`M ${startPt.x.toFixed(1)} ${startPt.y.toFixed(1)} Q ${mx.toFixed(1)} ${my.toFixed(1)} ${endPt.x.toFixed(1)} ${endPt.y.toFixed(1)}`}
                                fill="none"
                                stroke={edge.isLatest ? "var(--accent)" : "var(--border-strong)"}
                                stroke-width={strokeW.toFixed(2)}
                                opacity={edge.isLatest ? "0.95" : "0.78"}
                                marker-end={edge.isLatest ? "url(#rc-swarm-arrow-accent)" : "url(#rc-swarm-arrow)"}
                              />
                              <Show when={edge.weight > 1 || edge.isLatest}>
                                <circle
                                  cx={lx.toFixed(1)}
                                  cy={ly.toFixed(1)}
                                  r="8"
                                  fill="var(--surface)"
                                  stroke={edge.isLatest ? "var(--accent)" : "var(--border)"}
                                  stroke-width="1"
                                />
                                <text
                                  x={lx.toFixed(1)}
                                  y={(ly + 3).toFixed(1)}
                                  text-anchor="middle"
                                  fill={edge.isLatest ? "var(--accent)" : "var(--text-secondary)"}
                                  font-size="8.5"
                                  font-weight="500"
                                  font-family="var(--font-code)"
                                >
                                  {edge.weight}
                                </text>
                              </Show>
                            </g>
                          );
                        })()}
                      </Show>
                    );
                  }}
                </For>
              </g>

              {/* Agent nodes: Coordinator capsule at center; workers on ring with radial outer labels */}
              <g>
                <For each={graph()!.mentionNodes}>
                  {(node) => {
                    const selected = () => selectedMention()?.name === node.name;
                    const isCoord = node.role === "coordinator";
                    const labelPos = isCoord ? null : outerLabelLayout(node);
                    return (
                      <g
                        data-graph-interactive
                        data-mention-node={node.name}
                        data-selected={selected() ? "true" : undefined}
                        role="button"
                        tabIndex={0}
                        aria-label={`${node.name} (${node.sentCount} mentions sent, ${node.receivedCount} received)`}
                        class="rc-swarm-hex-group"
                        onClick={() => setSelectedMentionNode(node.name)}
                        onKeyDown={(e) => {
                          if (e.key === "Enter" || e.key === " ") {
                            e.preventDefault();
                            setSelectedMentionNode(node.name);
                          }
                        }}
                      >
                        <Show
                          when={isCoord}
                          fallback={
                            <>
                              <Show when={node.isLatestAuthor || node.isLatestTarget}>
                                <circle
                                  cx={node.x}
                                  cy={node.y}
                                  r={WORKER_RADIUS + 5.5}
                                  fill="none"
                                  stroke={`var(${node.toneVar})`}
                                  stroke-width="1.25"
                                  class="rc-swarm-pulse-ring"
                                />
                              </Show>
                              <circle
                                cx={node.x}
                                cy={node.y}
                                r={WORKER_RADIUS}
                                fill={`color-mix(in oklab, var(${node.toneVar}) 14%, var(--surface))`}
                                stroke={selected() ? "var(--accent)" : `var(${node.toneVar})`}
                                stroke-width={selected() ? "2.25" : "1.5"}
                              />
                              <g data-mention-avatar={node.name}>
                                <SwarmBeeSvg
                                  name={node.name}
                                  state={normalizeSwarmBeeState(node.status)}
                                  x={node.x - 13}
                                  y={node.y - 13}
                                  size={26}
                                  decorative
                                />
                              </g>
                              <text
                                data-mention-label={node.name}
                                x={labelPos!.x}
                                y={labelPos!.y}
                                text-anchor={labelPos!.anchor}
                                fill="var(--foreground)"
                                font-size="10"
                                font-weight="500"
                                font-family="var(--font-body)"
                              >
                                {truncateLabel(node.name, 16)}
                              </text>
                            </>
                          }
                        >
                          <Show when={node.isLatestAuthor || node.isLatestTarget}>
                            <rect
                              x={node.x - COORD_HALF_W - 4}
                              y={node.y - COORD_HALF_H - 4}
                              width={(COORD_HALF_W + 4) * 2}
                              height={(COORD_HALF_H + 4) * 2}
                              rx={COORD_HALF_H + 4}
                              fill="none"
                              stroke={`var(${node.toneVar})`}
                              stroke-width="1.25"
                              class="rc-swarm-pulse-ring"
                            />
                          </Show>
                          <rect
                            x={node.x - COORD_HALF_W}
                            y={node.y - COORD_HALF_H}
                            width={COORD_HALF_W * 2}
                            height={COORD_HALF_H * 2}
                            rx={COORD_HALF_H}
                            fill={`color-mix(in oklab, var(${node.toneVar}) 14%, var(--surface))`}
                            stroke={selected() ? "var(--accent)" : `var(${node.toneVar})`}
                            stroke-width={selected() ? "2.25" : "1.5"}
                          />
                          <SwarmBeeSvg
                            name="coordinator"
                            isCoordinator
                            state={normalizeSwarmBeeState(node.status)}
                            x={node.x - 45}
                            y={node.y - 10}
                            size={20}
                            decorative
                          />
                          <text
                            data-mention-label={node.name}
                            x={node.x + 10}
                            y={node.y + 3.5}
                            text-anchor="middle"
                            fill="var(--foreground)"
                            font-size="10"
                            font-weight="500"
                            font-family="var(--font-body)"
                          >
                            {node.name}
                          </text>
                        </Show>
                      </g>
                    );
                  }}
                </For>
              </g>
            </Show>
          </svg>

          {/* Subtle top-left replay status chip inside stage */}
          <div class="pointer-events-none absolute top-2 left-2 flex items-center gap-1.5">
            <span class="rounded-pill border border-border bg-surface/90 px-2 py-0.5 font-mono text-2xs text-fg-secondary tabular-nums">
              {isLive() ? `Live · #${currentSeq()}` : `Replay · #${currentSeq()} / #${headSeq()}`}
            </span>
            <Show when={swarm.loadingReplayHistory()}>
              <span class="inline-flex items-center gap-1 rounded-pill border border-border bg-surface/90 px-2 py-0.5 text-2xs text-fg-muted">
                <NeuralMatrixLoader size={9} class="text-accent" />
                <span>Loading history…</span>
              </span>
            </Show>
          </div>
        </div>

        {/* Selected Cell / Node Detail Card */}
        <Show
          when={mode() === "hive" && selectedHiveCell()}
          fallback={
            <Show when={mode() === "mentions" && selectedMention()}>
              {(node) => (
                <div data-graph-detail-card="mentions" class="rc-swarm-card shrink-0 px-3 py-2.5 space-y-1.5">
                  <div class="flex items-center justify-between gap-2 flex-wrap">
                    <div class="flex items-center gap-2 min-w-0">
                      <SwarmBeeAvatar
                        name={node().name}
                        isCoordinator={node().role === "coordinator"}
                        state={normalizeSwarmBeeState(node().status)}
                        variant="tile"
                        size="md"
                        showStatusDot
                      />
                      <span class="text-xs font-medium text-fg truncate">{node().name}</span>
                      <Badge tone={mentionNodeStatusBadge(node()).tone} size="sm">
                        {mentionNodeStatusBadge(node()).label}
                      </Badge>
                    </div>
                    <div class="flex items-center gap-1.5 shrink-0">
                      <Show when={node().lastSeq}>
                        {(seq) => (
                          <button
                            type="button"
                            ref={press}
                            data-rc-tip={`Jump to #${seq()}`}
                            onClick={() => void swarm.openAtSeq(seq())}
                            class="ui-button ui-button-secondary ui-button-xs font-mono tabular-nums"
                          >
                            <span class="ui-button-label">#{seq()}</span>
                          </button>
                        )}
                      </Show>
                      <Show when={node().role !== "coordinator"}>
                        <Show
                          when={!isViewingMember(node().name)}
                          fallback={
                            <span
                              data-graph-mention-viewing={node().name}
                              data-rc-tip="Already open in main view"
                              class="inline-flex h-6 items-center gap-1 rounded-lg border border-accent/30 bg-accent-subtle px-2 text-2xs font-medium text-accent shrink-0 select-none"
                            >
                              <Iconify icon="lucide:eye" size={11} class="shrink-0" />
                              <span>Viewing</span>
                            </span>
                          }
                        >
                          <button
                            type="button"
                            ref={press}
                            data-graph-mention-preview={node().name}
                            onClick={() => swarm.inspectMember(node().name)}
                            class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1"
                          >
                            <Iconify icon="lucide:eye" size={11} class="shrink-0" />
                            <span class="ui-button-label">Preview</span>
                          </button>
                        </Show>
                      </Show>
                    </div>
                  </div>
                  <div class="flex items-center gap-3 text-2xs text-fg-muted tabular-nums">
                    <span>{node().postCount} posts</span>
                    <span>{node().sentCount} mentions sent</span>
                    <span>{node().receivedCount} received</span>
                  </div>
                </div>
              )}
            </Show>
          }
        >
          {(cell) => (
            <div data-graph-detail-card="hive" class="rc-swarm-card shrink-0 px-3 py-2.5 space-y-2">
              <div class="flex items-center justify-between gap-2 flex-wrap">
                <div class="flex items-center gap-2 min-w-0">
                  <Show when={cell().isCoordinator}>
                    <SwarmBeeAvatar
                      name="coordinator"
                      isCoordinator
                      state={normalizeSwarmBeeState(cell().status)}
                      variant="tile"
                      size="md"
                      showStatusDot
                    />
                  </Show>
                  <span class="text-xs font-medium text-fg truncate">{cell().title}</span>
                  <Badge tone={statusBadgeMeta(cell().status).tone} size="sm" dot>
                    {statusBadgeMeta(cell().status).label}
                  </Badge>
                </div>
                <div class="flex items-center gap-1.5 shrink-0">
                  <span data-hive-cell-counts class="font-mono text-2xs text-fg-muted tabular-nums">
                    {cell().doneCount}/{cell().totalCount} done
                    {cell().stoppedCount > 0 ? ` · ${cell().stoppedCount} stopped` : ""}
                    {cell().blockedCount > 0 ? ` · ${cell().blockedCount} blocked` : ""}
                  </span>
                  <Show when={cell().latestSeq}>
                    {(seq) => (
                      <button
                        type="button"
                        ref={press}
                        data-rc-tip={`Jump to #${seq()} on Swarm Board`}
                        onClick={() => void swarm.openAtSeq(seq())}
                        class="ui-button ui-button-secondary ui-button-xs font-mono tabular-nums"
                      >
                        <span class="ui-button-label">#{seq()}</span>
                      </button>
                    )}
                  </Show>
                </div>
              </div>
              <Show when={cell().goal}>
                <p class="text-2xs text-fg-secondary line-clamp-1">{cell().goal}</p>
              </Show>
              <Show when={!cell().isCoordinator && cell().workers.length > 0}>
                <div class="flex flex-wrap gap-1">
                  <For each={cell().workers}>
                    {(w) => (
                      <Show
                        when={!isViewingMember(w.name)}
                        fallback={
                          <span
                            data-graph-hive-viewing={w.name}
                            data-rc-tip="Already open in main view"
                            class="inline-flex items-center gap-1 rounded-inner border border-accent/35 bg-accent-subtle/60 px-1.5 py-0.5 text-2xs text-fg select-none cursor-default"
                          >
                            <SwarmBeeAvatar
                              name={w.name}
                              state={normalizeSwarmBeeState(w.state)}
                              variant="inline"
                              size="xs"
                            />
                            <span class="font-medium text-fg">{w.name}</span>
                            <span class="text-accent font-medium">Viewing</span>
                          </span>
                        }
                      >
                        <button
                          type="button"
                          ref={press}
                          data-graph-hive-worker={w.name}
                          data-rc-tip={`Preview ${w.name}`}
                          onClick={() => swarm.inspectMember(w.name)}
                          class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 text-2xs text-fg hover:bg-surface-muted transition-colors cursor-pointer"
                        >
                          <SwarmBeeAvatar
                            name={w.name}
                            state={normalizeSwarmBeeState(w.state)}
                            variant="inline"
                            size="xs"
                          />
                          <span>{w.name}</span>
                        </button>
                      </Show>
                    )}
                  </For>
                </div>
              </Show>
            </div>
          )}
        </Show>

        {/* Bottom Timeline Replay Scrub Bar */}
        <div
          data-swarm-replay-bar
          class="rc-swarm-card rc-swarm-bottom-bar shrink-0 px-3 py-2 space-y-1.5"
        >
          <div class="flex items-center gap-2">
            <button
              type="button"
              ref={press}
              data-replay-play
              aria-label={playing() ? "Pause timeline replay" : "Play timeline replay"}
              data-rc-tip={playing() ? "Pause replay" : "Play timeline replay"}
              onClick={togglePlay}
              class="ui-icon-button ui-icon-button-xs border border-border bg-surface-subtle text-fg hover:bg-surface-muted shrink-0"
            >
              <Iconify icon={playing() ? "lucide:pause" : "lucide:play"} size={12} />
            </button>

            <input
              type="range"
              data-replay-slider
              min={1}
              max={headSeq()}
              value={currentSeq()}
              aria-label="Replay board sequence"
              onInput={(e) => {
                const next = Number(e.currentTarget.value);
                setPlaying(false);
                if (next >= headSeq()) {
                  setScrubSeq(null);
                } else {
                  setScrubSeq(next);
                  maybeHydrateHistory(next);
                }
              }}
              class="rc-swarm-scrub-range flex-1 min-w-0"
            />

            <span
              data-replay-seq-readout
              class="font-mono text-2xs text-fg-secondary tabular-nums shrink-0 min-w-[3.75rem] text-right"
            >
              #{currentSeq()}/{headSeq()}
            </span>

            <button
              type="button"
              ref={press}
              data-replay-speed
              data-rc-tip="Change replay speed"
              onClick={cycleSpeed}
              class="rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-secondary hover:text-fg hover:bg-surface-muted tabular-nums shrink-0 cursor-pointer"
            >
              {speed()}×
            </button>

            <button
              type="button"
              ref={press}
              data-replay-live
              disabled={isLive()}
              data-rc-tip="Snap timeline to live head"
              onClick={snapLive}
              class={`rounded-pill border px-2 py-0.5 text-2xs font-medium shrink-0 transition-colors cursor-pointer disabled:cursor-default ${
                isLive()
                  ? "border-accent/40 bg-accent-subtle text-accent"
                  : "border-border bg-surface-subtle text-fg-secondary hover:text-fg hover:bg-surface-muted"
              }`}
            >
              Live
            </button>
          </div>
          <Show when={graph()!.latestMessage}>
            {(latest) => (
              <div class="flex items-center gap-1.5 text-2xs text-fg-muted min-w-0">
                <span class="font-mono text-fg-secondary tabular-nums shrink-0">#{latest().seq}</span>
                <SwarmBeeAvatar
                  name={latest().agent}
                  state={normalizeSwarmBeeState(
                    mentionNodeByLower().get(latest().agent.toLowerCase())?.status,
                  )}
                  variant="inline"
                  size="xs"
                />
                <span class="font-medium text-fg-secondary shrink-0">{latest().agent}</span>
                <span class="truncate min-w-0 flex-1">{latest().preview}</span>
              </div>
            )}
          </Show>
        </div>
      </div>
    </Show>
  );
}
