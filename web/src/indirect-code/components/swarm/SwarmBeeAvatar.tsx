import { createMemo, Show } from "solid-js";

export type SwarmBeeState = "working" | "waiting" | "idle" | "stopped" | "killed" | "error";

export type SwarmBeeSize = "xs" | "sm" | "md" | "lg" | "xl";

export type SwarmBeeVariant = "inline" | "tile";

export const SWARM_BEE_SIZE_PX: Record<SwarmBeeSize, number> = {
  xs: 16,
  sm: 20,
  md: 28,
  lg: 36,
  xl: 44,
};

export const SWARM_BEE_WORKER_TONES = [
  "coral",
  "cobalt",
  "emerald",
  "orchid",
  "tangerine",
  "teal",
  "berry",
  "indigo",
] as const;

export type SwarmBeeWorkerTone = (typeof SWARM_BEE_WORKER_TONES)[number];

export const SWARM_BEE_TONES = ["honey", ...SWARM_BEE_WORKER_TONES] as const;

export type SwarmBeeTone = (typeof SWARM_BEE_TONES)[number];

/** Returns true when this bee represents the Swarm Coordinator (Queen Bee). */
export function isCoordinatorBee(name: string, isCoordinator?: boolean): boolean {
  if (isCoordinator) return true;
  return (name || "").trim().toLowerCase() === "coordinator";
}

/**
 * Deterministic per-agent bee tone.
 * - Coordinator (or `isCoordinator: true`) always resolves to `"honey"`.
 * - Workers hash deterministically across the 8 distinct worker tones using
 *   FNV-1a + Murmur3 fmix32 avalanche for even distribution on sequential names.
 */
export function getSwarmBeeTone(name: string, isCoordinator?: boolean): SwarmBeeTone {
  if (isCoordinatorBee(name, isCoordinator)) return "honey";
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
  const workerTone: SwarmBeeWorkerTone =
    SWARM_BEE_WORKER_TONES[(hash >>> 0) % SWARM_BEE_WORKER_TONES.length]!;
  return workerTone;
}

/** Normalizes Swarm member / workstream / subagent run states into a canonical bee animation state. */
export function normalizeSwarmBeeState(state?: string | null): SwarmBeeState {
  const clean = (state || "").trim().toLowerCase();
  if (clean === "working" || clean === "active" || clean === "running") return "working";
  if (clean === "waiting") return "waiting";
  if (clean === "stopped") return "stopped";
  if (clean === "killed") return "killed";
  if (clean === "error" || clean === "blocked" || clean === "failed") return "error";
  return "idle";
}

export interface SwarmBeePresentation {
  tone: SwarmBeeTone;
  isCoordinator: boolean;
  state: SwarmBeeState;
  isRetired: boolean;
  eyesClosed: boolean;
  showSleepZzz: boolean;
  hasFlutter: boolean;
  hasAlert: boolean;
  showDot: boolean;
  variant: SwarmBeeVariant;
  size: SwarmBeeSize;
  sizePx: number;
  svgSizePx: number;
  rootClass: string;
}

/** Pure helper computing deterministic tone, animation flags, sizing, and classes. */
export function getSwarmBeePresentation(input: {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmBeeState | string | null;
  variant?: SwarmBeeVariant;
  size?: SwarmBeeSize;
  showStatusDot?: boolean;
}): SwarmBeePresentation {
  const isCoord = isCoordinatorBee(input.name, input.isCoordinator);
  const tone = getSwarmBeeTone(input.name, isCoord);
  const state = normalizeSwarmBeeState(input.state);
  const isRetired = state === "stopped" || state === "killed";
  const eyesClosed = state === "waiting" || isRetired;
  const showSleepZzz = state === "waiting";
  const hasFlutter = state === "working";
  const hasAlert = state === "error";
  const variant: SwarmBeeVariant = input.variant === "tile" ? "tile" : "inline";
  const size: SwarmBeeSize = input.size ?? (variant === "tile" ? "md" : "sm");
  const sizePx = SWARM_BEE_SIZE_PX[size];
  const svgSizePx = variant === "tile" ? Math.round(sizePx * 0.78) : sizePx;
  const showDot = Boolean(input.showStatusDot) && !isRetired;
  const classes = [
    "rc-bee-root",
    "rc-bee-avatar",
    `rc-bee-variant-${variant}`,
    `rc-bee-size-${size}`,
    `rc-bee-tone-${tone}`,
    `rc-bee-state-${state}`,
  ];
  if (isRetired) classes.push("rc-bee-retired");
  return {
    tone,
    isCoordinator: isCoord,
    state,
    isRetired,
    eyesClosed,
    showSleepZzz,
    hasFlutter,
    hasAlert,
    showDot,
    variant,
    size,
    sizePx,
    svgSizePx,
    rootClass: classes.join(" "),
  };
}

export interface SwarmBeeSvgProps {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmBeeState;
  /** Width & height in pixels (or SVG user units when nested inside a parent <svg>). */
  size?: number;
  /** Optional x/y offsets when placed directly inside a parent <svg> <g> (e.g. SwarmGraphTab). */
  x?: number;
  y?: number;
  class?: string;
  title?: string;
  /** When true, marks the SVG decorative (`aria-hidden="true"`). */
  decorative?: boolean;
}

const BEE_BODY_PATH =
  "M 19.4 14.6 C 25.2 14.6 29.0 17.6 29.0 22.3 C 29.0 26.9 25.0 30.0 18.8 30.0 C 12.4 30.0 8.2 27.2 8.2 22.6 C 8.2 17.8 13.0 14.6 19.4 14.6 Z";

/**
 * Pure vector SVG bee (`viewBox="0 0 36 36"`).
 * Renders cleanly both inside HTML (<SwarmBeeAvatar />) and nested directly
 * inside an <svg> <g> canvas (e.g. SwarmGraphTab Hive & Mentions nodes)
 * without <defs> ID collisions or foreignObject quirks.
 */
export function SwarmBeeSvg(props: SwarmBeeSvgProps) {
  const pres = createMemo(() =>
    getSwarmBeePresentation({
      name: props.name,
      isCoordinator: props.isCoordinator,
      state: props.state,
    }),
  );
  const dim = () => props.size ?? 24;
  const svgClass = () => {
    const p = pres();
    const base = `rc-bee-root rc-bee-svg rc-bee-tone-${p.tone} rc-bee-state-${p.state}${
      p.isRetired ? " rc-bee-retired" : ""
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
      viewBox="0 0 36 36"
      fill="none"
      data-bee-svg={props.name}
      data-bee-tone={pres().tone}
      data-bee-state={pres().state}
      data-bee-coordinator={pres().isCoordinator ? "true" : undefined}
      data-bee-retired={pres().isRetired ? "true" : undefined}
      role={props.decorative ? undefined : "img"}
      aria-label={accessibleLabel()}
      aria-hidden={props.decorative ? "true" : undefined}
      class={svgClass()}
    >
      <Show when={props.title && !props.decorative}>
        <title>{props.title}</title>
      </Show>

      {/* Sleeping z/z indicator floating gently in the top-left corner when waiting */}
      <Show when={pres().showSleepZzz}>
        <g data-bee-sleep-zzz="true" aria-hidden="true">
          <path
            class="rc-bee-zzz rc-bee-zzz-1"
            d="M 4.4 6.6 L 6.6 6.6 L 4.4 8.8 L 6.6 8.8"
            stroke="var(--bee-zzz)"
            stroke-width="1.05"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
          <path
            class="rc-bee-zzz rc-bee-zzz-2"
            d="M 1.8 2.8 L 4.4 2.8 L 1.8 5.4 L 4.4 5.4"
            stroke="var(--bee-zzz)"
            stroke-width="1.1"
            stroke-linecap="round"
            stroke-linejoin="round"
          />
        </g>
      </Show>

      <g class="rc-bee-art">
        <g class="rc-bee-float">
          {/* Back translucent teardrop wing (phase-shifted flutter) */}
          <g class="rc-bee-wing rc-bee-wing-back">
            <path
              d="M 15.4 16.0 C 11.2 14.2 8.2 9.8 10.4 6.6 C 12.4 3.8 16.4 6.4 16.6 11.8 C 16.7 13.8 16.2 15.2 15.4 16.0 Z"
              fill="var(--bee-wing-back)"
              stroke="var(--bee-wing-stroke)"
              stroke-width="0.95"
              stroke-linejoin="round"
            />
          </g>

          {/* Front translucent iridescent teardrop wing with specular glint */}
          <g class="rc-bee-wing rc-bee-wing-front">
            <path
              d="M 14.6 17.2 C 9.4 17.4 4.6 13.6 5.8 9.8 C 6.9 6.4 12.0 7.6 14.5 12.8 C 15.2 14.4 15.2 16.0 14.6 17.2 Z"
              fill="var(--bee-wing-front)"
              stroke="var(--bee-wing-stroke)"
              stroke-width="1.05"
              stroke-linejoin="round"
            />
            <path
              d="M 8.1 10.9 C 9.3 9.7 11.2 10.4 12.4 12.7"
              stroke="var(--bee-wing-shine)"
              stroke-width="1.15"
              stroke-linecap="round"
            />
          </g>

          {/* Cute tiny rounded tail stinger */}
          <path
            d="M 9.3 22.2 L 5.6 23.8 C 4.9 24.1 5.0 25.0 5.8 25.2 L 9.8 25.7 Z"
            fill="var(--bee-stripe)"
          />

          {/* Playful curved antennae with little rounded bobbles */}
          <g class="rc-bee-antennae">
            <path
              d="M 20.6 15.2 Q 19.7 11.6 18.6 9.6"
              stroke="var(--bee-outline)"
              stroke-width="1.3"
              stroke-linecap="round"
            />
            <circle cx="18.4" cy="9.1" r="1.45" fill="var(--bee-stripe)" />
            <circle cx="18.0" cy="8.7" r="0.42" fill="var(--bee-body-hi)" />

            <path
              d="M 25.6 16.1 Q 27.6 12.4 29.5 10.8"
              stroke="var(--bee-outline)"
              stroke-width="1.3"
              stroke-linecap="round"
            />
            <circle cx="29.9" cy="10.3" r="1.45" fill="var(--bee-stripe)" />
            <circle cx="29.5" cy="9.9" r="0.42" fill="var(--bee-body-hi)" />
          </g>

          {/* Coordinator signature 3-point golden Queen Bee crown */}
          <Show when={pres().isCoordinator}>
            <g class="rc-bee-crown" data-bee-crown="true" transform="rotate(10 23.5 14.2)">
              <path
                d="M 20.7 14.4 L 20.1 10.4 L 22.1 12.0 L 23.5 9.0 L 24.9 12.0 L 26.9 10.4 L 26.3 14.4 Z"
                fill="var(--bee-crown)"
                stroke="var(--bee-crown-stroke)"
                stroke-width="0.9"
                stroke-linejoin="round"
              />
              <path
                d="M 21.4 13.5 L 25.6 13.5"
                stroke="var(--bee-crown-shine)"
                stroke-width="0.85"
                stroke-linecap="round"
              />
              <circle cx="23.5" cy="8.9" r="0.68" fill="var(--bee-crown-shine)" />
            </g>
          </Show>

          {/* Plump rounded 3/4-profile capsule body */}
          <path d={BEE_BODY_PATH} fill="var(--bee-body)" />

          {/* Soft plush lower belly shade */}
          <path
            d="M 10.4 26.0 C 13.4 28.8 22.8 29.2 26.8 26.0 C 24.4 28.9 21.0 29.8 18.6 29.8 C 14.4 29.8 11.7 28.3 10.4 26.0 Z"
            fill="var(--bee-body-shade)"
            opacity="0.52"
          />

          {/* Two sleek curved stripe bands hugging the body volume */}
          <path
            d="M 11.7 16.5 C 12.6 15.9 13.5 15.5 14.4 15.2 C 12.5 19.6 12.5 25.0 14.5 29.4 C 13.5 29.1 12.5 28.6 11.7 28.0 C 9.8 24.4 9.8 20.1 11.7 16.5 Z"
            fill="var(--bee-stripe)"
          />
          <path
            d="M 16.7 14.8 C 17.6 14.7 18.6 14.6 19.5 14.7 C 17.7 19.5 17.7 25.1 19.5 29.9 C 18.6 30.0 17.6 29.9 16.7 29.8 C 14.9 25.0 14.9 19.6 16.7 14.8 Z"
            fill="var(--bee-stripe)"
          />

          {/* Soft warm highlight sheen along upper crown */}
          <path
            d="M 15.6 16.5 C 19.6 15.5 24.2 16.6 25.8 18.9 C 23.4 17.7 19.4 17.3 15.6 18.1 C 14.4 18.3 14.3 16.8 15.6 16.5 Z"
            fill="var(--bee-body-hi)"
            opacity="0.72"
          />

          {/* Crisp outer body contour masking stripe ends cleanly */}
          <path
            d={BEE_BODY_PATH}
            class="rc-bee-outline-ring"
            stroke="var(--bee-outline)"
            stroke-width="1.25"
          />

          {/* Soft blush cheek dots */}
          <ellipse cx="21.1" cy="24.0" rx="1.5" ry="0.95" fill="var(--bee-blush)" />
          <ellipse cx="27.6" cy="23.6" rx="1.05" ry="0.72" fill="var(--bee-blush)" />

          {/* Expressive eyes & mouth: glossy catchlight awake vs curved resting */}
          <Show
            when={!pres().eyesClosed}
            fallback={
              <g data-bee-eyes="closed">
                <path
                  d="M 21.4 21.6 Q 22.7 23.1 24.0 21.5"
                  stroke="var(--bee-eye)"
                  stroke-width="1.25"
                  stroke-linecap="round"
                />
                <path
                  d="M 25.4 21.4 Q 26.5 22.8 27.6 21.3"
                  stroke="var(--bee-eye)"
                  stroke-width="1.2"
                  stroke-linecap="round"
                />
                <path
                  d="M 24.1 24.1 Q 24.9 24.6 25.6 24.0"
                  stroke="var(--bee-eye)"
                  stroke-width="0.95"
                  stroke-linecap="round"
                  opacity="0.7"
                />
              </g>
            }
          >
            <g data-bee-eyes="open">
              <ellipse cx="22.7" cy="21.6" rx="1.55" ry="1.85" fill="var(--bee-eye)" />
              <circle cx="23.25" cy="20.85" r="0.6" fill="var(--bee-eye-shine)" />

              <ellipse cx="26.6" cy="21.4" rx="1.35" ry="1.7" fill="var(--bee-eye)" />
              <circle cx="27.05" cy="20.7" r="0.52" fill="var(--bee-eye-shine)" />

              <Show
                when={!pres().hasAlert}
                fallback={
                  <path
                    d="M 23.9 24.6 Q 24.9 23.6 25.9 24.6"
                    stroke="var(--bee-eye)"
                    stroke-width="1.05"
                    stroke-linecap="round"
                  />
                }
              >
                <path
                  d="M 23.8 24.0 Q 24.9 25.0 25.9 23.9"
                  stroke="var(--bee-eye)"
                  stroke-width="1.05"
                  stroke-linecap="round"
                />
              </Show>
            </g>
          </Show>
        </g>
      </g>
    </svg>
  );
}

export interface SwarmBeeAvatarProps {
  name: string;
  isCoordinator?: boolean;
  state?: SwarmBeeState;
  size?: SwarmBeeSize;
  variant?: SwarmBeeVariant;
  showStatusDot?: boolean;
  class?: string;
  title?: string;
}

/**
 * Animated Indirect Code Swarm Bee mascot avatar.
 * - `variant="inline"` (default): crisp bare bee for pills, transcript rows, headers.
 * - `variant="tile"`: soft tone-matched rounded square badge with optional live status dot.
 */
export function SwarmBeeAvatar(props: SwarmBeeAvatarProps) {
  const pres = createMemo(() =>
    getSwarmBeePresentation({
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
      data-swarm-bee={props.name}
      data-bee-tone={pres().tone}
      data-bee-state={pres().state}
      data-bee-variant={pres().variant}
      data-bee-size={pres().size}
      data-bee-coordinator={pres().isCoordinator ? "true" : undefined}
      data-bee-retired={pres().isRetired ? "true" : undefined}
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
      <SwarmBeeSvg
        name={props.name}
        isCoordinator={pres().isCoordinator}
        state={pres().state}
        size={pres().svgSizePx}
        decorative
      />
      <Show when={pres().showDot}>
        <span
          class="rc-bee-status-dot"
          data-bee-status-dot={pres().state}
          aria-hidden="true"
        />
      </Show>
    </span>
  );
}

export default SwarmBeeAvatar;
