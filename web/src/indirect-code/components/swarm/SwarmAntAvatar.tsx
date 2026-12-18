import { createMemo, For, Show } from "solid-js";

export type SwarmAntState = "working" | "waiting" | "idle" | "stopped" | "killed" | "error";

export type SwarmAntSize = "xs" | "sm" | "md" | "lg" | "xl";

export type SwarmAntVariant = "inline" | "tile";

export const SWARM_ANT_SIZE_PX: Record<SwarmAntSize, number> = {
  xs: 16,
  sm: 20,
  md: 32,
  lg: 36,
  xl: 48,
};

const SWARM_ANT_TILE_SVG_PX: Record<SwarmAntSize, number> = {
  xs: 14,
  sm: 16,
  md: 24,
  lg: 32,
  xl: 40,
};

export const SWARM_ANT_WORKER_TONES = [
  "cobalt",
  "coral",
  "emerald",
  "orchid",
  "tangerine",
  "teal",
  "berry",
  "indigo",
] as const;

export type SwarmAntWorkerTone = (typeof SWARM_ANT_WORKER_TONES)[number];

export const SWARM_ANT_TONES = ["foreman", ...SWARM_ANT_WORKER_TONES] as const;

export type SwarmAntTone = (typeof SWARM_ANT_TONES)[number];

/** Returns true when this ant represents the Swarm Coordinator (Foreman). */
export function isCoordinatorAnt(name: string, isCoordinator?: boolean): boolean {
  if (isCoordinator) return true;
  return (name || "").trim().toLowerCase() === "coordinator";
}

/**
 * Deterministic per-agent hard-hat tone.
 * - Coordinator (or `isCoordinator: true`) always resolves to `"foreman"` (White & Gold hard hat).
 * - Workers hash deterministically across the 8 distinct worker team hard-hat tones using
 *   FNV-1a + Murmur3 fmix32 avalanche for even distribution on sequential names.
 */
export function getSwarmAntTone(name: string, isCoordinator?: boolean): SwarmAntTone {
  if (isCoordinatorAnt(name, isCoordinator)) return "foreman";
  const clean = (name || "").trim().toLowerCase();
  let hash = 2166136261;
  for (let i = 0; i < clean.length; i++) {
    hash ^= clean.charCodeAt(i);
    hash = Math.imul(hash, 16777619);
  }
  hash ^= hash >>> 16;
  hash = Math.imul(hash, 0x85ebca6b);
  hash ^= hash >>> 13;
  hash = Math.imul(hash, 0xc2b2ae35);
  hash ^= hash >>> 16;
  const workerTone: SwarmAntWorkerTone =
    SWARM_ANT_WORKER_TONES[(hash >>> 0) % SWARM_ANT_WORKER_TONES.length]!;
  return workerTone;
}

/** Normalizes Swarm member / workstream / subagent run states into a canonical ant animation state. */
export function normalizeSwarmAntState(state?: string | null): SwarmAntState {
  const clean = (state || "").trim().toLowerCase();
  if (clean === "working" || clean === "active" || clean === "running") return "working";
  if (clean === "waiting") return "waiting";
  if (clean === "stopped") return "stopped";
  if (clean === "killed") return "killed";
  if (clean === "error" || clean === "blocked" || clean === "failed") return "error";
  return "idle";
}

export interface SwarmAntPresentation {
  tone: SwarmAntTone;
  isCoordinator: boolean;
  state: SwarmAntState;
  isRetired: boolean;
  isRestingPose: boolean;
  eyesClosed: boolean;
  showSleepZzz: boolean;
  isMarching: boolean;
  hasAntennaBob: boolean;
  hasAlert: boolean;
  showDot: boolean;
  variant: SwarmAntVariant;
  size: SwarmAntSize;
  sizePx: number;
  svgSizePx: number;
  rootClass: string;
}

/** Pure helper computing deterministic tone, animation flags, sizing, and classes. */
export function getSwarmAntPresentation(input: {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmAntState | string | null;
  variant?: SwarmAntVariant;
  size?: SwarmAntSize;
  showStatusDot?: boolean;
}): SwarmAntPresentation {
  const isCoord = isCoordinatorAnt(input.name, input.isCoordinator);
  const tone = getSwarmAntTone(input.name, isCoord);
  const state = normalizeSwarmAntState(input.state);
  const isRetired = state === "stopped" || state === "killed";
  const isRestingPose = state === "waiting" || isRetired;
  const eyesClosed = isRestingPose;
  const showSleepZzz = state === "waiting";
  const isMarching = state === "working";
  const hasAntennaBob = state === "working" || state === "idle";
  const hasAlert = state === "error";
  const variant: SwarmAntVariant = input.variant === "tile" ? "tile" : "inline";
  const size: SwarmAntSize = input.size ?? (variant === "tile" ? "md" : "sm");
  const sizePx = SWARM_ANT_SIZE_PX[size];
  const svgSizePx = variant === "tile" ? SWARM_ANT_TILE_SVG_PX[size] : sizePx;
  const showDot = Boolean(input.showStatusDot) && !isRetired;
  const classes = [
    "rc-ant-root",
    "rc-ant-avatar",
    `rc-ant-variant-${variant}`,
    `rc-ant-size-${size}`,
    `rc-ant-tone-${tone}`,
    `rc-ant-state-${state}`,
  ];
  if (isRetired) classes.push("rc-ant-retired");
  return {
    tone,
    isCoordinator: isCoord,
    state,
    isRetired,
    isRestingPose,
    eyesClosed,
    showSleepZzz,
    isMarching,
    hasAntennaBob,
    hasAlert,
    showDot,
    variant,
    size,
    sizePx,
    svgSizePx,
    rootClass: classes.join(" "),
  };
}

// ============================================================================
// Approved Option A — Classic Colony 16x16 Pixel Matrices (Run-Length Compiled)
// ============================================================================

interface AntPixelRect {
  readonly x: number;
  readonly y: number;
  readonly w: number;
  readonly fill: string;
}

const TOKEN_FILL: Record<string, string> = {
  O: "var(--ant-outline)",
  B: "var(--ant-body)",
  L: "var(--ant-body-hi)",
  G: "var(--ant-body-glint)",
  S: "var(--ant-body-sh)",
  P: "var(--ant-appendage)",
  H: "var(--ant-hat)",
  T: "var(--ant-hat-hi)",
  D: "var(--ant-hat-sh)",
  A: "var(--ant-accent)",
  W: "var(--ant-eye-hi)",
  V: "var(--ant-vest)",
  R: "var(--ant-vest-hi)",
  E: "var(--ant-eye)",
  C: "var(--ant-cheek)",
  Z: "var(--ant-zz)",
  z: "var(--ant-zz-hi)",
};

function compileLayerRects(grid: readonly string[]): readonly AntPixelRect[] {
  const rects: AntPixelRect[] = [];
  for (let y = 0; y < grid.length; y++) {
    const row = grid[y]!;
    let x = 0;
    while (x < row.length) {
      const ch = row[x]!;
      if (ch === ".") {
        x++;
        continue;
      }
      const fill = TOKEN_FILL[ch];
      if (!fill) {
        x++;
        continue;
      }
      let run = 1;
      while (x + run < row.length && row[x + run] === ch) {
        run++;
      }
      rects.push({ x, y, w: run, fill });
      x += run;
    }
  }
  return rects;
}

const RECTS_BODY_WORK = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..OOO...OLLBBO..",
  ".OGLLO..OLBBBO..",
  "OGLBBO..OBBBBO..",
  "OLBBBO.OOBCBBO..",
  ".OSBBOOVROBBBO..",
  "..OOOOOVVO.OO...",
  ".......OO.......",
  "................",
  "................",
  "................",
]);

const RECTS_HAT_WORK = compileLayerRects([
  "................",
  "................",
  ".........OOOO...",
  "........OTWTHO..",
  "........OHHHAO..",
  ".......OODDDAAO.",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_EYES_OPEN = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..........EW....",
  "..........EE....",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_EYES_CLOSED_WORK = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..........OO....",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_ANTENNAE_A = compileLayerRects([
  "................",
  "................",
  "................",
  "..............L.",
  "...............P",
  "...............P",
  "..............P.",
  "..............PL",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_ANTENNAE_B = compileLayerRects([
  "................",
  "................",
  "...............L",
  "..............P.",
  "...............P",
  "...............P",
  "..............PL",
  "..............P.",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_LEGS_A = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "....P.....P.....",
  "...P..P...P.....",
  "..P...P....P....",
  "..L....L...L....",
  "................",
]);

const RECTS_LEGS_B = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  ".....P...P......",
  "....P..P..P.....",
  "...L...P...L....",
  "......L.........",
  "................",
]);

const RECTS_BODY_REST = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..OOO...OLLBBO..",
  ".OGLLO..OLBBBO..",
  "OGLBBO..OBBBBO..",
  "OLBBBO.OOBCBBO..",
  ".OSBBOOVROBBBO..",
  "..OOOOOVVO.OO...",
  ".......OO.......",
  "................",
  "................",
]);

const RECTS_HAT_REST = compileLayerRects([
  "................",
  "................",
  "................",
  ".........OOOO...",
  "........OTWTHO..",
  "........OHHHAO..",
  ".......OODDDAAO.",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_EYES_REST = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..........OO....",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_ANTENNAE_REST = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "..............P.",
  "..............PL",
  "...............L",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_LEGS_REST = compileLayerRects([
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "....P.....P.....",
  "..LP..PL..PL....",
  "................",
  "................",
]);

const RECTS_ZZZ_SMALL = compileLayerRects([
  "................",
  "................",
  "................",
  "....zzZ.........",
  ".....Z..........",
  "....ZZz.........",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

const RECTS_ZZZ_BIG = compileLayerRects([
  "................",
  "zzZ.............",
  ".Z..............",
  "ZZz.............",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
  "................",
]);

function PixelRects(props: { rects: readonly AntPixelRect[] }) {
  return (
    <For each={props.rects}>
      {(r) => <rect x={r.x} y={r.y} width={r.w} height="1" fill={r.fill} />}
    </For>
  );
}

export interface SwarmAntSvgProps {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmAntState;
  /** Width & height in pixels (or SVG user units when nested inside a parent <svg>). */
  size?: number;
  /** Optional x/y offsets when placed directly inside a parent <svg> <g> (e.g. SwarmGraphTab). */
  x?: number;
  y?: number;
  class?: string;
  title?: string;
  /** When true, marks the SVG decorative (`aria-hidden="true"`). */
  decorative?: boolean;
  /** When true, includes alternate marching-leg layers on idle ants so CSS hover/focus can march. */
  hoverMarch?: boolean;
}

/**
 * Crisp 16x16 pixel-art hard-hat worker ant (`viewBox="0 0 16 16"`, `shape-rendering="crispEdges"`).
 * Renders cleanly both inside HTML (<SwarmAntAvatar />) and nested directly
 * inside an <svg> <g> canvas (e.g. SwarmGraphTab Hive & Mentions nodes)
 * without <defs> ID collisions or foreignObject quirks.
 */
export function SwarmAntSvg(props: SwarmAntSvgProps) {
  const pres = createMemo(() =>
    getSwarmAntPresentation({
      name: props.name,
      isCoordinator: props.isCoordinator,
      state: props.state,
    }),
  );
  const dim = () => props.size ?? 24;
  const svgClass = () => {
    const p = pres();
    const base = `rc-ant-root rc-ant-svg rc-ant-tone-${p.tone} rc-ant-state-${p.state}${
      p.isRetired ? " rc-ant-retired" : ""
    }`;
    return props.class ? `${base} ${props.class}` : base;
  };
  const accessibleLabel = () => (props.decorative ? undefined : props.title || props.name);

  return (
    <svg
      x={props.x}
      y={props.y}
      width={dim()}
      height={dim()}
      viewBox="0 0 16 16"
      shape-rendering="crispEdges"
      data-ant-svg={props.name}
      data-ant-tone={pres().tone}
      data-ant-state={pres().state}
      data-ant-coordinator={pres().isCoordinator ? "true" : undefined}
      data-ant-retired={pres().isRetired ? "true" : undefined}
      role={props.decorative ? undefined : "img"}
      aria-label={accessibleLabel()}
      aria-hidden={props.decorative ? "true" : undefined}
      class={svgClass()}
    >
      <Show when={props.title && !props.decorative}>
        <title>{props.title}</title>
      </Show>

      <g class="rc-ant-art" data-ant-pose={pres().isRestingPose ? "resting" : "active"}>
        <Show
          when={!pres().isRestingPose}
          fallback={
            <>
              <g class="rc-ant-legs-rest">
                <PixelRects rects={RECTS_LEGS_REST} />
              </g>
              <g class="rc-ant-rig">
                <g class="rc-ant-body">
                  <PixelRects rects={RECTS_BODY_REST} />
                </g>
                <g class="rc-ant-antennae-rest">
                  <PixelRects rects={RECTS_ANTENNAE_REST} />
                </g>
                <g class="rc-ant-hardhat" data-ant-hardhat="true">
                  <PixelRects rects={RECTS_HAT_REST} />
                </g>
                <g class="rc-ant-eyes-rest" data-ant-eyes="closed">
                  <PixelRects rects={RECTS_EYES_REST} />
                </g>
              </g>
            </>
          }
        >
          {/* Legs: 2-frame marching tripod gait when working (or hoverMarch), calm planted stance when idle/error */}
          <Show
            when={pres().isMarching || props.hoverMarch}
            fallback={
              <g class="rc-ant-legs-a">
                <PixelRects rects={RECTS_LEGS_A} />
              </g>
            }
          >
            <g class="rc-ant-legs-a" data-ant-legs-marching={pres().isMarching ? "true" : undefined}>
              <PixelRects rects={RECTS_LEGS_A} />
            </g>
            <g class="rc-ant-legs-b">
              <PixelRects rects={RECTS_LEGS_B} />
            </g>
          </Show>

          <g class="rc-ant-rig">
            <g class="rc-ant-body">
              <PixelRects rects={RECTS_BODY_WORK} />
            </g>
            <Show
              when={pres().hasAntennaBob}
              fallback={
                <g class="rc-ant-antennae-static">
                  <PixelRects rects={RECTS_ANTENNAE_A} />
                </g>
              }
            >
              <g class="rc-ant-antennae-a">
                <PixelRects rects={RECTS_ANTENNAE_A} />
              </g>
              <g class="rc-ant-antennae-b">
                <PixelRects rects={RECTS_ANTENNAE_B} />
              </g>
            </Show>
            <g class="rc-ant-hardhat" data-ant-hardhat="true">
              <PixelRects rects={RECTS_HAT_WORK} />
            </g>
            <g class="rc-ant-eyes-open" data-ant-eyes="open">
              <PixelRects rects={RECTS_EYES_OPEN} />
            </g>
            <Show when={pres().isMarching || props.hoverMarch}>
              <g class="rc-ant-eyes-blink" aria-hidden="true">
                <PixelRects rects={RECTS_EYES_CLOSED_WORK} />
              </g>
            </Show>
          </g>
        </Show>

        {/* Animated pixel z Z floating above the hard hat while waiting */}
        <Show when={pres().showSleepZzz}>
          <g class="rc-ant-zzz" data-ant-sleep-zzz="true" aria-hidden="true">
            <g class="rc-ant-zzz-sm">
              <PixelRects rects={RECTS_ZZZ_SMALL} />
            </g>
            <g class="rc-ant-zzz-lg">
              <PixelRects rects={RECTS_ZZZ_BIG} />
            </g>
          </g>
        </Show>
      </g>
    </svg>
  );
}

const SVG_NS = "http://www.w3.org/2000/svg";

export interface CreateSwarmAntSvgOptions {
  name?: string;
  isCoordinator?: boolean;
  state?: SwarmAntState | string | null;
  size?: number;
  className?: string;
  /** When true, includes alternate marching-leg layers on idle ants so CSS hover/focus can march. */
  hoverMarch?: boolean;
}

/**
 * Imperative DOM helper constructing the exact Option A 16x16 pixel-art hard-hat ant `<svg>`
 * from the shared run-length compiled layer constants (zero duplicated pixel coordinates,
 * zero `<defs>`, zero hardcoded hex colors). Defaults to the idle Foreman Coordinator ant at 16px.
 */
export function createSwarmAntSvgElement(opts: CreateSwarmAntSvgOptions = {}): SVGSVGElement {
  const name = opts.name ?? "coordinator";
  const explicitCoord = opts.isCoordinator ?? (opts.name === undefined ? true : undefined);
  const pres = getSwarmAntPresentation({
    name,
    isCoordinator: explicitCoord,
    state: opts.state,
  });
  const dim = String(opts.size ?? 16);
  const includeHoverMarch = Boolean(opts.hoverMarch) && !pres.isRestingPose;

  const svg = document.createElementNS(SVG_NS, "svg");
  svg.setAttribute("width", dim);
  svg.setAttribute("height", dim);
  svg.setAttribute("viewBox", "0 0 16 16");
  svg.setAttribute("shape-rendering", "crispEdges");
  svg.setAttribute("aria-hidden", "true");
  svg.setAttribute("focusable", "false");
  svg.setAttribute("data-ant-svg", name);
  svg.setAttribute("data-ant-tone", pres.tone);
  svg.setAttribute("data-ant-state", pres.state);
  if (pres.isCoordinator) svg.setAttribute("data-ant-coordinator", "true");
  if (pres.isRetired) svg.setAttribute("data-ant-retired", "true");

  const baseClass = `rc-ant-root rc-ant-svg rc-ant-tone-${pres.tone} rc-ant-state-${pres.state}${
    pres.isRetired ? " rc-ant-retired" : ""
  }`;
  svg.setAttribute("class", opts.className ? `${baseClass} ${opts.className}` : baseClass);

  const appendLayer = (
    parent: Element,
    cls: string,
    rects: readonly AntPixelRect[],
    attrs?: Record<string, string>,
  ) => {
    const g = document.createElementNS(SVG_NS, "g");
    g.setAttribute("class", cls);
    if (attrs) {
      for (const [k, v] of Object.entries(attrs)) g.setAttribute(k, v);
    }
    for (const r of rects) {
      const rect = document.createElementNS(SVG_NS, "rect");
      rect.setAttribute("x", String(r.x));
      rect.setAttribute("y", String(r.y));
      rect.setAttribute("width", String(r.w));
      rect.setAttribute("height", "1");
      rect.setAttribute("fill", r.fill);
      g.appendChild(rect);
    }
    parent.appendChild(g);
    return g;
  };

  const art = document.createElementNS(SVG_NS, "g");
  art.setAttribute("class", "rc-ant-art");
  art.setAttribute("data-ant-pose", pres.isRestingPose ? "resting" : "active");

  if (pres.isRestingPose) {
    appendLayer(art, "rc-ant-legs-rest", RECTS_LEGS_REST);
    const rig = document.createElementNS(SVG_NS, "g");
    rig.setAttribute("class", "rc-ant-rig");
    appendLayer(rig, "rc-ant-body", RECTS_BODY_REST);
    appendLayer(rig, "rc-ant-antennae-rest", RECTS_ANTENNAE_REST);
    appendLayer(rig, "rc-ant-hardhat", RECTS_HAT_REST, { "data-ant-hardhat": "true" });
    appendLayer(rig, "rc-ant-eyes-rest", RECTS_EYES_REST, { "data-ant-eyes": "closed" });
    art.appendChild(rig);
  } else {
    if (pres.isMarching || includeHoverMarch) {
      appendLayer(
        art,
        "rc-ant-legs-a",
        RECTS_LEGS_A,
        pres.isMarching ? { "data-ant-legs-marching": "true" } : undefined,
      );
      appendLayer(art, "rc-ant-legs-b", RECTS_LEGS_B);
    } else {
      appendLayer(art, "rc-ant-legs-a", RECTS_LEGS_A);
    }

    const rig = document.createElementNS(SVG_NS, "g");
    rig.setAttribute("class", "rc-ant-rig");
    appendLayer(rig, "rc-ant-body", RECTS_BODY_WORK);
    if (pres.hasAntennaBob) {
      appendLayer(rig, "rc-ant-antennae-a", RECTS_ANTENNAE_A);
      appendLayer(rig, "rc-ant-antennae-b", RECTS_ANTENNAE_B);
    } else {
      appendLayer(rig, "rc-ant-antennae-static", RECTS_ANTENNAE_A);
    }
    appendLayer(rig, "rc-ant-hardhat", RECTS_HAT_WORK, { "data-ant-hardhat": "true" });
    appendLayer(rig, "rc-ant-eyes-open", RECTS_EYES_OPEN, { "data-ant-eyes": "open" });
    if (pres.isMarching || includeHoverMarch) {
      appendLayer(rig, "rc-ant-eyes-blink", RECTS_EYES_CLOSED_WORK, { "aria-hidden": "true" });
    }
    art.appendChild(rig);
  }

  if (pres.showSleepZzz) {
    const zzz = document.createElementNS(SVG_NS, "g");
    zzz.setAttribute("class", "rc-ant-zzz");
    zzz.setAttribute("data-ant-sleep-zzz", "true");
    zzz.setAttribute("aria-hidden", "true");
    appendLayer(zzz, "rc-ant-zzz-sm", RECTS_ZZZ_SMALL);
    appendLayer(zzz, "rc-ant-zzz-lg", RECTS_ZZZ_BIG);
    art.appendChild(zzz);
  }

  svg.appendChild(art);
  return svg;
}

export interface SwarmAntAvatarProps {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmAntState;
  size?: SwarmAntSize;
  variant?: SwarmAntVariant;
  showStatusDot?: boolean;
  hoverMarch?: boolean;
  class?: string;
  title?: string;
}

/**
 * Animated Indirect Code Swarm pixel-art hard-hat worker ant avatar (Option A — Classic Colony 16x16).
 * - `variant="inline"` (default): crisp bare ant for pills, transcript rows, headers.
 * - `variant="tile"`: soft tone-matched rounded square badge with optional live status dot.
 */
export function SwarmAntAvatar(props: SwarmAntAvatarProps) {
  const pres = createMemo(() =>
    getSwarmAntPresentation({
      name: props.name,
      isCoordinator: props.isCoordinator,
      state: props.state,
      variant: props.variant,
      size: props.size,
      showStatusDot: props.showStatusDot,
    }),
  );

  const rootClass = () =>
    props.class ? `${pres().rootClass} ${props.class}` : pres().rootClass;

  return (
    <span
      data-swarm-ant={props.name}
      data-ant-tone={pres().tone}
      data-ant-state={pres().state}
      data-ant-variant={pres().variant}
      data-ant-size={pres().size}
      data-ant-coordinator={pres().isCoordinator ? "true" : undefined}
      data-ant-retired={pres().isRetired ? "true" : undefined}
      data-rc-tip={props.title}
      role={props.title ? "img" : undefined}
      aria-label={props.title || undefined}
      aria-hidden={props.title ? undefined : "true"}
      class={rootClass()}
      style={{
        width: `${pres().sizePx}px`,
        height: `${pres().sizePx}px`,
      }}
    >
      <SwarmAntSvg
        name={props.name}
        isCoordinator={pres().isCoordinator}
        state={pres().state}
        size={pres().svgSizePx}
        hoverMarch={props.hoverMarch}
        decorative
      />
      <Show when={pres().showDot}>
        <span
          class="rc-ant-status-dot"
          data-ant-status-dot={pres().state}
          aria-hidden="true"
        />
      </Show>
    </span>
  );
}

export default SwarmAntAvatar;
