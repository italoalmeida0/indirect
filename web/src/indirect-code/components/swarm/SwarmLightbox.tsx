import { createEffect, createMemo, createSignal, For, onCleanup, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Dialog } from "../../../ds/components/dialog";
import { press } from "../../../ds/motion/press";
import { SwarmCtx } from "../../ctx";
import type { SwarmScreenshotRef } from "../../types";
import { authorToneVar, formatBoardTimestamp } from "../../utils/swarmTools";
import { NeuralMatrixLoader } from "../LiveIndicators";

function LightboxFrame(props: {
  shot: SwarmScreenshotRef;
  label?: string;
  onJumpSeq?: (seq: number) => void;
}) {
  const swarm = useContext(SwarmCtx);
  const url = () => swarm?.screenshotUrl(props.shot.path);
  const loading = () => swarm?.screenshotLoading(props.shot.path) ?? false;
  const error = () => swarm?.screenshotError(props.shot.path) || "";

  createEffect(() => {
    const p = props.shot.path;
    if (p && swarm) swarm.ensureScreenshot(p);
  });

  return (
    <div class="flex flex-col min-w-0 flex-1 rounded-control border border-border bg-surface-subtle overflow-hidden">
      <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface px-3 py-1.5 text-2xs">
        <div class="flex items-center gap-1.5 min-w-0">
          <Show when={props.label}>
            <span
              class={`rounded-inner border px-1.5 py-px font-medium shrink-0 ${
                props.label === "Selected"
                  ? "border-accent/40 bg-accent-subtle text-accent"
                  : props.label === "Before"
                    ? "border-info/40 bg-info-subtle text-info"
                    : "border-border bg-surface-muted text-fg"
              }`}
            >
              {props.label}
            </span>
          </Show>
          <span
            class="h-1.5 w-1.5 rounded-full shrink-0"
            style={{ background: `var(${authorToneVar(props.shot.agent)})` }}
            aria-hidden="true"
          />
          <span class="font-medium text-fg truncate">{props.shot.agent}</span>
          <Show when={props.shot.time}>
            <span class="text-fg-muted tabular-nums shrink-0">{formatBoardTimestamp(props.shot.time)}</span>
          </Show>
        </div>
        <Show when={props.shot.seq > 0}>
          <button
            type="button"
            ref={press}
            data-lightbox-jump-seq={props.shot.seq}
            data-rc-tip={`Jump to #${props.shot.seq} on Swarm Board`}
            onClick={() => props.onJumpSeq?.(props.shot.seq)}
            class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-accent hover:bg-surface-muted transition-colors tabular-nums shrink-0 cursor-pointer"
          >
            <span>#{props.shot.seq}</span>
            <Iconify icon="lucide:arrow-up-right" size={10} class="shrink-0" />
          </button>
        </Show>
      </div>
      <div class="relative flex-1 min-h-[16rem] max-h-[58dvh] flex items-center justify-center bg-background p-2 overflow-hidden">
        <Show
          when={url()}
          fallback={
            <Show
              when={error()}
              fallback={
                <div class="flex items-center gap-2 text-xs text-fg-muted">
                  <NeuralMatrixLoader size={14} class="text-accent" />
                  <span>{loading() ? "Loading screenshot…" : "Waiting for frame…"}</span>
                </div>
              }
            >
              <div class="flex flex-col items-center gap-2 text-center px-4">
                <Iconify icon="lucide:image" size={20} class="text-fg-muted" />
                <p class="text-xs text-fg-secondary">{error()}</p>
                <button
                  type="button"
                  ref={press}
                  onClick={() => swarm?.retryScreenshot(props.shot.path)}
                  class="ui-button ui-button-secondary ui-button-xs"
                >
                  <span class="ui-button-label">Retry</span>
                </button>
              </div>
            </Show>
          }
        >
          {(src) => (
            <img
              src={src()}
              alt={props.shot.caption || `Swarm screenshot by ${props.shot.agent}`}
              class="max-h-[55dvh] max-w-full object-contain rounded-lg select-none"
            />
          )}
        </Show>
      </div>
      <div class="border-t border-border-subtle bg-surface px-3 py-2 text-xs text-fg-secondary leading-snug [overflow-wrap:anywhere] break-words">
        {props.shot.caption || props.shot.path}
      </div>
    </div>
  );
}

/**
 * Dialog-based Screenshot Lightbox with Prev/Next keyboard arrows and
 * side-by-side frame comparison (zero `data-usal`).
 */
export function SwarmLightbox() {
  const swarm = useContext(SwarmCtx);
  if (!swarm) return null;

  const screenshots = createMemo(() => swarm.activeSwarm()?.screenshots ?? []);
  const activeIdx = () => swarm.lightboxIndex();
  const isOpen = () => activeIdx() !== null && screenshots().length > 0;
  const activeShot = createMemo<SwarmScreenshotRef | null>(() => {
    const idx = activeIdx();
    if (idx === null) return null;
    return screenshots()[idx] ?? null;
  });

  const [compareMode, setCompareMode] = createSignal(false);
  const [compareIdx, setCompareIdx] = createSignal<number>(0);

  // Keep compare index distinct from activeIdx whenever lightbox opens or advances
  createEffect(() => {
    const idx = activeIdx();
    const list = screenshots();
    if (idx === null || list.length < 2) {
      setCompareMode(false);
      return;
    }
    if (compareIdx() === idx || compareIdx() >= list.length) {
      setCompareIdx(idx > 0 ? idx - 1 : Math.min(1, list.length - 1));
    }
  });

  const compareShot = createMemo<SwarmScreenshotRef | null>(() => {
    if (!compareMode()) return null;
    const list = screenshots();
    if (list.length < 2) return null;
    return list[compareIdx()] ?? null;
  });

  const step = (delta: number) => {
    const list = screenshots();
    const idx = activeIdx();
    if (idx === null || list.length <= 1) return;
    const next = (idx + delta + list.length) % list.length;
    swarm.openLightbox(next);
  };

  createEffect(() => {
    if (!isOpen() || typeof window === "undefined") return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "ArrowLeft") {
        e.preventDefault();
        step(-1);
      } else if (e.key === "ArrowRight") {
        e.preventDefault();
        step(1);
      }
    };
    window.addEventListener("keydown", onKeyDown);
    onCleanup(() => window.removeEventListener("keydown", onKeyDown));
  });

  const handleJump = (seq: number) => {
    swarm.closeLightbox();
    void swarm.openAtSeq(seq);
  };

  return (
    <Dialog
      open={isOpen()}
      onClose={() => swarm.closeLightbox()}
      title={activeShot()?.caption || "Swarm screenshots"}
      width={compareMode() ? "max-w-6xl" : "max-w-4xl"}
      badge={
        <Show when={activeIdx() !== null}>
          <span class="rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-fg-muted tabular-nums">
            {(activeIdx() ?? 0) + 1} / {screenshots().length}
          </span>
        </Show>
      }
    >
      <div data-swarm-lightbox class="space-y-3 min-w-0">
        {/* Top toolbar: Prev/Next + Compare toggle */}
        <div class="flex items-center justify-between gap-2 flex-wrap">
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              ref={press}
              data-lightbox-prev
              disabled={screenshots().length <= 1}
              data-rc-tip="Previous frame (Left arrow)"
              aria-label="Previous screenshot"
              onClick={() => step(-1)}
              class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1"
            >
              <Iconify icon="lucide:chevron-left" size={14} strokeWidth={1.75} class="shrink-0 text-fg-muted" />
              <span class="ui-button-label">Prev</span>
            </button>
            <button
              type="button"
              ref={press}
              data-lightbox-next
              disabled={screenshots().length <= 1}
              data-rc-tip="Next frame (Right arrow)"
              aria-label="Next screenshot"
              onClick={() => step(1)}
              class="ui-button ui-button-secondary ui-button-xs inline-flex items-center gap-1"
            >
              <span class="ui-button-label">Next</span>
              <Iconify icon="lucide:chevron-right" size={14} strokeWidth={1.75} class="shrink-0 text-fg-muted" />
            </button>
          </div>
          <Show when={screenshots().length >= 2}>
            <button
              type="button"
              ref={press}
              data-lightbox-compare-toggle
              aria-pressed={compareMode()}
              data-rc-tip="Compare two screenshots side by side"
              onClick={() => setCompareMode((v) => !v)}
              class={`inline-flex h-7 items-center gap-1.5 rounded-control border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
                compareMode()
                  ? "border-accent bg-accent-subtle text-accent"
                  : "border-border bg-surface text-fg hover:bg-surface-muted"
              }`}
            >
              <Iconify icon="lucide:columns-2" size={12} class="shrink-0" />
              <span class="ui-button-label">Compare</span>
            </button>
          </Show>
        </div>

        {/* Main stage (single or side-by-side compare) */}
        <Show when={activeShot()}>
          {(shot) => (
            <div
              data-lightbox-stage={compareMode() ? "compare" : "single"}
              class={`grid gap-3 ${compareMode() && compareShot() ? "grid-cols-1 md:grid-cols-2" : "grid-cols-1"}`}
            >
              <Show when={compareMode() && compareShot()}>
                {(other) => (
                  <LightboxFrame
                    shot={other()}
                    label="Before"
                    onJumpSeq={handleJump}
                  />
                )}
              </Show>
              <LightboxFrame
                shot={shot()}
                label={compareMode() ? "Selected" : undefined}
                onJumpSeq={handleJump}
              />
            </div>
          )}
        </Show>

        {/* Filmstrip selector */}
        <Show when={screenshots().length > 1}>
          <div class="flex items-center gap-1.5 overflow-x-auto pt-1 pb-0.5">
            <For each={screenshots()}>
              {(shot, idx) => {
                const isSelected = () => idx() === activeIdx();
                const isCompared = () => compareMode() && idx() === compareIdx();
                return (
                  <div
                    data-lightbox-pill-role={isSelected() ? "selected" : isCompared() ? "before" : "idle"}
                    class={`group/pill inline-flex items-center rounded-lg border text-2xs shrink-0 transition-colors ${
                      isSelected()
                        ? "border-accent bg-accent-subtle text-fg font-medium"
                        : isCompared()
                          ? "border-info/55 bg-info-subtle/60 text-fg font-medium"
                          : "border-border bg-surface text-fg-secondary hover:border-border-strong hover:bg-surface-muted"
                    }`}
                  >
                    <button
                      type="button"
                      ref={press}
                      data-lightbox-thumb={idx()}
                      onClick={() => swarm.openLightbox(idx())}
                      onContextMenu={(e) => {
                        if (compareMode() && idx() !== activeIdx()) {
                          e.preventDefault();
                          setCompareIdx(idx());
                        }
                      }}
                      data-rc-tip={`${shot.agent} · #${shot.seq}${shot.caption ? ` — ${shot.caption}` : ""}`}
                      class="inline-flex items-center gap-1.5 px-2.5 py-1 cursor-pointer min-w-0"
                    >
                      <span class="font-mono tabular-nums shrink-0">#{shot.seq}</span>
                      <span class="truncate max-w-52">{shot.caption || shot.agent}</span>
                      <Show when={compareMode() && isSelected()}>
                        <span
                          data-lightbox-selected-badge
                          class="rounded-inner bg-accent/15 px-1 py-px text-2xs font-medium text-accent shrink-0"
                        >
                          Selected
                        </span>
                      </Show>
                      <Show when={compareMode() && isCompared()}>
                        <span
                          data-lightbox-before-badge
                          class="rounded-inner bg-info/15 px-1 py-px text-2xs font-medium text-info shrink-0"
                        >
                          Before
                        </span>
                      </Show>
                    </button>
                    <Show when={compareMode() && !isSelected() && !isCompared()}>
                      <button
                        type="button"
                        data-lightbox-set-compare={idx()}
                        data-rc-tip="Compare with this frame"
                        onClick={(e) => {
                          e.stopPropagation();
                          setCompareIdx(idx());
                        }}
                        class="rc-lightbox-compare-hover rounded-inner border border-border-subtle bg-surface-subtle text-2xs text-fg-secondary hover:border-border-strong hover:text-fg cursor-pointer"
                      >
                        Compare
                      </button>
                    </Show>
                  </div>
                );
              }}
            </For>
          </div>
        </Show>
      </div>
    </Dialog>
  );
}
