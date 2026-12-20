import {
  createEffect,
  createMemo,
  createSignal,
  For,
  onCleanup,
  Show,
  untrack,
  useContext,
} from "solid-js";
import { Portal } from "solid-js/web";
import { Icon as Iconify } from "../../components/icon";
import { animate } from "../../ds/motion/animate";
import { createPresence } from "../../ds/motion/presence";
import { press } from "../../ds/motion/press";
import { motionTokens, tween } from "../../ds/motion/tokens";
import {
  hasLegacyFloating,
  isTopLayer,
  lockScroll,
  pushLayer,
  trapFocus,
  type Layer,
} from "../../ds/primitives/layers";
import { ModalCtx } from "../ctx";
import {
  prefetchLightboxNeighbors,
  type LightboxItem,
} from "../hooks/useImageLightbox";
import { formatImageBytes, formatImageMimeLabel } from "../transcript";
import { base64ToBytes } from "../utils/blobUrlCache";
import {
  applyPinchTransform,
  applyWheelZoom,
  canPanViewport,
  clampPan,
  clampScale,
  computeViewportMetrics,
  fitTransform,
  formatZoomPercent,
  isAtActualPixels,
  isAtFit,
  panByDelta,
  stepZoom,
  toggleActualPixels,
  toggleDoubleClickZoom,
  type ViewportMetrics,
  type ViewportPoint,
  type ViewportSize,
  type ViewportTransform,
} from "../utils/lightboxViewport";
import { authorToneVar } from "../utils/swarmTools";
import { NeuralMatrixLoader } from "./LiveIndicators";

export interface LightboxImageMeta {
  path?: string;
  origWidth?: number;
  origHeight?: number;
  origMime?: string;
  origBytes?: number;
  formatLabel?: string;
  origFormatLabel?: string;
  pdfBadge?: string;
  cropBadge?: string;
  hints?: readonly string[];
}

declare module "../hooks/useImageLightbox" {
  interface LightboxItem {
    path?: string;
    origWidth?: number;
    origHeight?: number;
    origMime?: string;
    origBytes?: number;
    formatLabel?: string;
    origFormatLabel?: string;
    pdfBadge?: string;
    cropBadge?: string;
    hints?: readonly string[];
  }
}

export function formatLightboxDimensions(
  item: LightboxItem | undefined,
  naturalW?: number,
  naturalH?: number,
): string {
  const w = naturalW ?? item?.width;
  const ht = naturalH ?? item?.height;
  if (!w || !ht) return "";
  if (
    item?.origWidth &&
    item?.origHeight &&
    (item.origWidth !== w || item.origHeight !== ht)
  ) {
    return `${item.origWidth}×${item.origHeight} → ${w}×${ht} px`;
  }
  return `${w}×${ht} px`;
}

export function formatLightboxMime(item: LightboxItem | undefined): string {
  if (!item) return "";
  const fmt = item.formatLabel || (item.mime ? formatImageMimeLabel(item.mime) : "");
  const origFmt =
    item.origFormatLabel || (item.origMime ? formatImageMimeLabel(item.origMime) : "");
  if (origFmt && fmt && origFmt !== fmt) {
    return `${origFmt} → ${fmt}`;
  }
  return fmt;
}

export function formatLightboxBytes(item: LightboxItem | undefined): string {
  const b = item?.bytes;
  if (!b || b <= 0) return "";
  const ob = item?.origBytes;
  if (ob && ob > b * 1.15) {
    const pct = Math.min(99, Math.max(1, Math.round((1 - b / ob) * 100)));
    return `${formatImageBytes(ob)} → ${formatImageBytes(b)} (-${pct}%)`;
  }
  return formatImageBytes(b);
}

export interface ImageLightboxProps {
  open: boolean;
  items: readonly LightboxItem[];
  index: number;
  onIndexChange: (index: number) => void;
  onClose: () => void;
  compareEnabled?: boolean;
  dataSwarmLightbox?: boolean;
}

interface ZoomStageControl {
  zoomIn: () => void;
  zoomOut: () => void;
  fit: () => void;
  toggleActual: () => void;
}

function defaultDownloadName(item: LightboxItem): string {
  const raw = (item.downloadName || item.title || "image").trim();
  const base = raw.split(/[\\/]/).pop() || "image";
  if (/\.(png|jpe?g|webp|gif|bmp)$/i.test(base)) return base;
  const mime = (item.mime || "").toLowerCase();
  const ext =
    mime.includes("jpeg") || mime.includes("jpg")
      ? ".jpg"
      : mime.includes("webp")
        ? ".webp"
        : mime.includes("gif")
          ? ".gif"
          : mime.includes("bmp")
            ? ".bmp"
            : ".png";
  return `${base.replace(/[^a-zA-Z0-9._-]+/g, "_") || "image"}${ext}`;
}

async function triggerImageDownload(src: string, filename: string, mime?: string) {
  if (!src || typeof document === "undefined") return;
  const clickAnchor = (href: string, download?: string, external = false) => {
    const a = document.createElement("a");
    a.href = href;
    if (download) a.download = download;
    if (external) {
      a.target = "_blank";
      a.rel = "noopener noreferrer";
    }
    document.body.appendChild(a);
    a.click();
    document.body.removeChild(a);
  };

  try {
    if (src.startsWith("blob:")) {
      clickAnchor(src, filename);
      return;
    }
    if (src.startsWith("data:")) {
      const m = /^data:([^;,]+);base64,/i.exec(src);
      const blobMime = m?.[1] || mime || "image/png";
      const bytes = base64ToBytes(src);
      const url = URL.createObjectURL(new Blob([bytes as BlobPart], { type: blobMime }));
      clickAnchor(url, filename);
      setTimeout(() => {
        try {
          URL.revokeObjectURL(url);
        } catch {}
      }, 2000);
      return;
    }
    const res = await fetch(src);
    if (!res.ok) throw new Error(`HTTP ${res.status}`);
    const blob = await res.blob();
    const url = URL.createObjectURL(blob);
    clickAnchor(url, filename);
    setTimeout(() => {
      try {
        URL.revokeObjectURL(url);
      } catch {}
    }, 2000);
  } catch {
    clickAnchor(src, undefined, true);
  }
}

function LightboxZoomStage(props: {
  item: LightboxItem;
  canSwipe: boolean;
  onSwipePrev?: () => void;
  onSwipeNext?: () => void;
  onBackdropClick?: () => void;
  onTransformChange?: (info: {
    scale: number;
    fitScale: number;
    atFit: boolean;
    atActual: boolean;
    naturalW?: number;
    naturalH?: number;
  }) => void;
  registerControl?: (ctrl: ZoomStageControl | null) => void;
  padding?: number;
}) {
  let stageEl: HTMLDivElement | undefined;
  const [stageSize, setStageSize] = createSignal<ViewportSize>({ width: 960, height: 600 });
  const [naturalSize, setNaturalSize] = createSignal<ViewportSize>({
    width: props.item.width || 0,
    height: props.item.height || 0,
  });
  const [transform, setTransform] = createSignal<ViewportTransform>({ scale: 1, tx: 0, ty: 0 });
  const [smoothTransition, setSmoothTransition] = createSignal(false);
  const [dragging, setDragging] = createSignal(false);
  const [imgBroken, setImgBroken] = createSignal(false);

  const padding = () => props.padding ?? 24;
  const fullSrc = () => props.item.src();
  const placeholderSrc = () => props.item.placeholderSrc?.();
  const activeSrc = () => fullSrc() || placeholderSrc();
  const loading = () => props.item.loading?.() ?? false;
  const errorText = () => props.item.error?.() || (imgBroken() ? "Unable to display image" : "");
  const isUpgradingFull = () => Boolean(!fullSrc() && placeholderSrc() && loading());

  const hasNatural = () => naturalSize().width > 0 && naturalSize().height > 0;
  const effectiveNatural = createMemo<ViewportSize>(() => {
    const n = naturalSize();
    if (n.width > 0 && n.height > 0) return n;
    return {
      width: props.item.width || 800,
      height: props.item.height || 600,
    };
  });

  const metrics = createMemo<ViewportMetrics>(() =>
    computeViewportMetrics(effectiveNatural(), stageSize(), padding()),
  );

  const atFit = createMemo(() => isAtFit(transform(), metrics().fitScale));
  const atActual = createMemo(() => isAtActualPixels(transform()));
  const canPan = createMemo(() => canPanViewport(transform(), metrics()));
  const pixelated = createMemo(() => transform().scale >= 3);

  let lastItemId = "";
  let userHasZoomed = false;
  let smoothTimer: ReturnType<typeof setTimeout> | undefined;

  const triggerSmooth = () => {
    setSmoothTransition(true);
    clearTimeout(smoothTimer);
    smoothTimer = setTimeout(() => setSmoothTransition(false), 180);
  };

  // Reset viewport when switching to a different item
  createEffect(() => {
    const item = props.item;
    const id = item.id;
    const initW = item.width || 0;
    const initH = item.height || 0;
    if (id !== lastItemId) {
      lastItemId = id;
      untrack(() => {
        userHasZoomed = false;
        setImgBroken(false);
        setSmoothTransition(false);
        setNaturalSize({ width: initW, height: initH });
        const nextMetrics = computeViewportMetrics(
          { width: initW || 800, height: initH || 600 },
          stageSize(),
          padding(),
        );
        setTransform(fitTransform(nextMetrics));
        item.onEnsure?.();
      });
    }
  });

  // Reset broken flag when a fresh URL arrives
  createEffect(() => {
    if (activeSrc()) setImgBroken(false);
  });

  // Keep viewport fitted/clamped on stage resize or natural dimension arrival
  createEffect(() => {
    const m = metrics();
    if (!userHasZoomed) {
      setTransform(fitTransform(m));
      return;
    }
    setTransform((prev) => {
      const nextScale = clampScale(prev.scale, m);
      const clamped = clampPan(prev.tx, prev.ty, nextScale, m);
      if (nextScale === prev.scale && clamped.tx === prev.tx && clamped.ty === prev.ty) {
        return prev;
      }
      return { scale: nextScale, tx: clamped.tx, ty: clamped.ty };
    });
  });

  // Emit viewport readout up to HUD
  createEffect(() => {
    const t = transform();
    const m = metrics();
    const nat = naturalSize();
    props.onTransformChange?.({
      scale: t.scale,
      fitScale: m.fitScale,
      atFit: isAtFit(t, m.fitScale),
      atActual: isAtActualPixels(t),
      naturalW: nat.width > 0 ? nat.width : props.item.width,
      naturalH: nat.height > 0 ? nat.height : props.item.height,
    });
  });

  const control: ZoomStageControl = {
    zoomIn: () => {
      userHasZoomed = true;
      triggerSmooth();
      setTransform((prev) => stepZoom(prev, 1, metrics()));
    },
    zoomOut: () => {
      userHasZoomed = true;
      triggerSmooth();
      setTransform((prev) => stepZoom(prev, -1, metrics()));
    },
    fit: () => {
      userHasZoomed = false;
      triggerSmooth();
      setTransform(fitTransform(metrics()));
    },
    toggleActual: () => {
      const next = toggleActualPixels(transform(), metrics());
      userHasZoomed = !isAtFit(next, metrics().fitScale);
      triggerSmooth();
      setTransform(next);
    },
  };

  createEffect(() => {
    props.registerControl?.(control);
    onCleanup(() => props.registerControl?.(null));
  });

  onCleanup(() => clearTimeout(smoothTimer));

  // Pointer & gesture state
  const pointers = new Map<number, ViewportPoint>();
  let pointerStart: ViewportPoint | null = null;
  let pointerType = "";
  let pointerDownOnBackdrop = false;
  let dragMoved = false;
  let wasMultiTouch = false;
  let lastTapTime = 0;
  let lastTapPoint: ViewportPoint | null = null;

  const toStagePoint = (clientX: number, clientY: number): ViewportPoint => {
    if (!stageEl) return { x: 0, y: 0 };
    const rect = stageEl.getBoundingClientRect();
    return { x: clientX - rect.left, y: clientY - rect.top };
  };

  const applyAnchorToggle = (anchor: ViewportPoint) => {
    const next = toggleDoubleClickZoom(transform(), anchor, metrics());
    userHasZoomed = !isAtFit(next, metrics().fitScale);
    triggerSmooth();
    setTransform(next);
  };

  const bindStage = (el: HTMLDivElement) => {
    stageEl = el;
    const measure = () => {
      const rect = el.getBoundingClientRect();
      if (rect.width > 0 && rect.height > 0) {
        setStageSize({ width: rect.width, height: rect.height });
      }
    };
    measure();
    if (typeof ResizeObserver !== "undefined") {
      const ro = new ResizeObserver(measure);
      ro.observe(el);
      onCleanup(() => ro.disconnect());
    }

    const onWheel = (e: WheelEvent) => {
      if (!activeSrc()) return;
      e.preventDefault();
      e.stopPropagation();
      const anchor = toStagePoint(e.clientX, e.clientY);
      setSmoothTransition(false);
      userHasZoomed = true;
      setTransform((prev) =>
        applyWheelZoom(
          prev,
          { deltaY: e.deltaY, deltaMode: e.deltaMode, ctrlKey: e.ctrlKey, anchor },
          metrics(),
        ),
      );
    };
    el.addEventListener("wheel", onWheel, { passive: false });
    onCleanup(() => {
      el.removeEventListener("wheel", onWheel);
      if (stageEl === el) stageEl = undefined;
    });
  };

  const handlePointerDown = (e: PointerEvent) => {
    if (e.pointerType === "mouse" && e.button !== 0) return;
    if ((e.target as HTMLElement | null)?.closest?.("button, a")) return;
    const pt = toStagePoint(e.clientX, e.clientY);
    if (pointers.size === 0) {
      pointerStart = pt;
      pointerType = e.pointerType;
      pointerDownOnBackdrop = e.target === stageEl;
      dragMoved = false;
      wasMultiTouch = false;
    } else {
      wasMultiTouch = true;
    }
    pointers.set(e.pointerId, pt);
    stageEl?.setPointerCapture?.(e.pointerId);
    if (pointers.size === 1 && canPan()) {
      setDragging(true);
    }
  };

  const handlePointerMove = (e: PointerEvent) => {
    if (!pointers.has(e.pointerId)) return;
    const nextPt = toStagePoint(e.clientX, e.clientY);
    if (pointers.size >= 2) {
      const entries = Array.from(pointers.entries());
      const [id1, p1] = entries[0]!;
      const [id2, p2] = entries[1]!;
      if (e.pointerId !== id1 && e.pointerId !== id2) {
        pointers.set(e.pointerId, nextPt);
        return;
      }
      const nextP1 = e.pointerId === id1 ? nextPt : p1;
      const nextP2 = e.pointerId === id2 ? nextPt : p2;
      pointers.set(e.pointerId, nextPt);
      dragMoved = true;
      userHasZoomed = true;
      setSmoothTransition(false);
      setTransform((prev) => applyPinchTransform(prev, p1, p2, nextP1, nextP2, metrics()));
      return;
    }

    const prevPt = pointers.get(e.pointerId)!;
    pointers.set(e.pointerId, nextPt);
    if (pointerStart && Math.hypot(nextPt.x - pointerStart.x, nextPt.y - pointerStart.y) > 4) {
      dragMoved = true;
    }
    if (canPan()) {
      setSmoothTransition(false);
      setDragging(true);
      setTransform((prev) =>
        panByDelta(prev, nextPt.x - prevPt.x, nextPt.y - prevPt.y, metrics()),
      );
    }
  };

  const handlePointerEnd = (e: PointerEvent, cancelled: boolean) => {
    if (!pointers.has(e.pointerId)) return;
    const endPt = toStagePoint(e.clientX, e.clientY);
    pointers.delete(e.pointerId);
    try {
      if (stageEl?.hasPointerCapture?.(e.pointerId)) {
        stageEl.releasePointerCapture(e.pointerId);
      }
    } catch {}

    if (pointers.size === 0) {
      setDragging(false);
      if (!cancelled && !wasMultiTouch && pointerStart) {
        const totalDx = endPt.x - pointerStart.x;
        const totalDy = endPt.y - pointerStart.y;
        // Single-finger horizontal swipe at Fit steps Prev/Next
        if (
          pointerType === "touch" &&
          props.canSwipe &&
          atFit() &&
          Math.abs(totalDx) > 56 &&
          Math.abs(totalDx) > Math.abs(totalDy) * 1.4
        ) {
          if (totalDx < 0) props.onSwipeNext?.();
          else props.onSwipePrev?.();
        } else if (!dragMoved) {
          // Double-tap on touch toggles Fit <-> zoomed detail
          if (pointerType === "touch" && activeSrc() && !pointerDownOnBackdrop) {
            const now = Date.now();
            if (
              lastTapPoint &&
              now - lastTapTime < 300 &&
              Math.hypot(endPt.x - lastTapPoint.x, endPt.y - lastTapPoint.y) < 32
            ) {
              lastTapTime = 0;
              lastTapPoint = null;
              applyAnchorToggle(endPt);
            } else {
              lastTapTime = now;
              lastTapPoint = endPt;
            }
          } else if (pointerDownOnBackdrop && props.onBackdropClick) {
            // Clicking empty backdrop outside image closes lightbox
            props.onBackdropClick();
          }
        }
      }
      pointerStart = null;
      pointerDownOnBackdrop = false;
    }
  };

  const handleImgLoad = (el: HTMLImageElement) => {
    if (el.naturalWidth > 0 && el.naturalHeight > 0) {
      const prevNat = naturalSize();
      setNaturalSize({ width: el.naturalWidth, height: el.naturalHeight });
      const nextM = computeViewportMetrics(
        { width: el.naturalWidth, height: el.naturalHeight },
        stageSize(),
        padding(),
      );
      if (!userHasZoomed) {
        setTransform(fitTransform(nextM));
      } else if (prevNat.width > 0 && prevNat.width !== el.naturalWidth) {
        // Seamless visual continuity when upgrading 320px placeholder -> full-res image
        const ratio = prevNat.width / el.naturalWidth;
        setTransform((prev) => {
          const nextScale = clampScale(prev.scale * ratio, nextM);
          const clamped = clampPan(prev.tx, prev.ty, nextScale, nextM);
          return { scale: nextScale, tx: clamped.tx, ty: clamped.ty };
        });
      }
    }
  };

  return (
    <div
      ref={bindStage}
      data-lightbox-viewport
      onPointerDown={handlePointerDown}
      onPointerMove={handlePointerMove}
      onPointerUp={(e) => handlePointerEnd(e, false)}
      onPointerCancel={(e) => handlePointerEnd(e, true)}
      onDblClick={(e) => {
        if (!activeSrc() || (e.target as HTMLElement | null)?.closest?.("button, a")) return;
        e.preventDefault();
        applyAnchorToggle(toStagePoint(e.clientX, e.clientY));
      }}
      class={`rc-lightbox-stage relative flex-1 min-h-0 min-w-0 overflow-hidden select-none ${
        canPan() ? (dragging() ? "cursor-grabbing" : "cursor-grab") : "cursor-default"
      }`}
    >
      <Show
        when={!imgBroken() ? activeSrc() : undefined}
        fallback={
          <div class="absolute inset-0 flex items-center justify-center p-6 pointer-events-none">
            <Show
              when={errorText()}
              fallback={
                <div class="flex items-center gap-2.5 rounded-panel border border-border bg-surface/90 px-4 py-2.5 text-xs text-fg-secondary shadow-floating backdrop-blur-md">
                  <NeuralMatrixLoader size={14} class="text-accent" />
                  <span>{loading() ? "Loading image…" : "Waiting for image…"}</span>
                </div>
              }
            >
              <div class="pointer-events-auto flex flex-col items-center gap-2.5 rounded-panel border border-border bg-surface/95 px-5 py-4 text-center shadow-floating backdrop-blur-md max-w-sm">
                <Iconify icon="iconoven:image" size={22} class="text-fg-muted" />
                <p class="text-xs text-fg-secondary leading-relaxed">{errorText()}</p>
                <Show when={props.item.onRetry}>
                  <button
                    type="button"
                    ref={press}
                    onClick={() => {
                      setImgBroken(false);
                      props.item.onRetry?.();
                    }}
                    class="ui-button ui-button-secondary ui-button-xs"
                  >
                    <span class="ui-button-label">Retry</span>
                  </button>
                </Show>
              </div>
            </Show>
          </div>
        }
      >
        {(src) => {
          const t = () => transform();
          const nat = () => effectiveNatural();
          return (
            <img
              ref={(el) => {
                if (el.complete && el.naturalWidth > 0) handleImgLoad(el);
              }}
              src={src()}
              alt={props.item.alt || props.item.caption || props.item.title}
              draggable={false}
              onLoad={(e) => handleImgLoad(e.currentTarget)}
              onError={() => setImgBroken(true)}
              data-lightbox-img
              class={`rc-lightbox-img ${smoothTransition() ? "rc-lightbox-img-smooth" : ""} ${
                pixelated() ? "rc-lightbox-pixelated" : ""
              } ${!canPan() ? "cursor-zoom-in" : ""}`}
              style={{
                width: hasNatural() ? `${nat().width}px` : undefined,
                height: hasNatural() ? `${nat().height}px` : undefined,
                "max-width": hasNatural() ? "none" : "calc(100% - 3rem)",
                "max-height": hasNatural() ? "none" : "calc(100% - 3rem)",
                transform: `translate3d(calc(-50% + ${t().tx}px), calc(-50% + ${t().ty}px), 0) scale(${t().scale})`,
              }}
            />
          );
        }}
      </Show>

      <Show when={isUpgradingFull()}>
        <div class="pointer-events-none absolute top-3 left-1/2 -translate-x-1/2 inline-flex items-center gap-1.5 rounded-pill border border-border bg-surface/90 px-2.5 py-1 text-2xs text-fg-secondary shadow-floating backdrop-blur-md">
          <NeuralMatrixLoader size={11} class="text-accent" />
          <span>Loading full resolution…</span>
        </div>
      </Show>
    </div>
  );
}

/**
 * Unified fullscreen Zoom/Pan ImageLightbox (Apple / macOS Preview craft).
 *
 * Uses `<Portal>`, `createPresence`, `pushLayer({ kind: "modal" })`, `lockScroll()`,
 * `trapFocus()`, semantic DS tokens only, safe-area insets, 44px coarse touch targets,
 * and zero `data-usal`. Supports cursor-anchored wheel zoom, pointer-drag pan,
 * double-click/double-tap zoom toggle, 2-finger pinch zoom, swipe navigation,
 * side-by-side Compare mode, filmstrip, download, and keyboard shortcuts.
 */
export function ImageLightbox(props: ImageLightboxProps) {
  let anchorEl: HTMLSpanElement | undefined;
  let scrimEl: HTMLDivElement | undefined;
  const [rootEl, setRootEl] = createSignal<HTMLDivElement>();
  const [inheritedDensity, setInheritedDensity] = createSignal<string | undefined>(undefined);

  const readDensity = () =>
    anchorEl?.closest?.("[data-density]")?.getAttribute("data-density") ??
    (typeof document !== "undefined"
      ? document.querySelector(".rc-app-shell[data-density]")?.getAttribute("data-density")
      : null) ??
    "compact";

  const isOpen = createMemo(() => Boolean(props.open && props.items.length > 0));
  const safeIndex = createMemo(() => {
    const len = props.items.length;
    if (len === 0) return 0;
    return Math.max(0, Math.min(len - 1, Math.floor(props.index)));
  });
  const activeItem = createMemo<LightboxItem | undefined>(() => props.items[safeIndex()]);
  const filmstripEntries = createMemo(() => {
    const ids: string[] = [];
    const byId = new Map<string, LightboxItem>();
    const seen = new Map<string, number>();
    for (let i = 0; i < props.items.length; i++) {
      const item = props.items[i]!;
      const base = item.id || `__idx:${i}`;
      const count = seen.get(base) ?? 0;
      seen.set(base, count + 1);
      const key = count === 0 ? base : `${base}::${count}`;
      ids.push(key);
      byId.set(key, item);
    }
    return { ids, byId };
  });
  const filmstripIds = createMemo(
    () => filmstripEntries().ids,
    [],
    {
      equals: (a, b) => a.length === b.length && a.every((v, i) => v === b[i]),
    },
  );

  const [compareMode, setCompareMode] = createSignal(false);
  const [compareIdx, setCompareIdx] = createSignal(0);

  const [hudState, setHudState] = createSignal<{
    scale: number;
    fitScale: number;
    atFit: boolean;
    atActual: boolean;
    naturalW?: number;
    naturalH?: number;
  }>({ scale: 1, fitScale: 1, atFit: true, atActual: true });

  let primaryCtrl: ZoomStageControl | null = null;
  let compareCtrl: ZoomStageControl | null = null;

  const canCompare = createMemo(() => Boolean(props.compareEnabled && props.items.length >= 2));
  const compareItem = createMemo<LightboxItem | undefined>(() => {
    if (!compareMode() || !canCompare()) return undefined;
    return props.items[compareIdx()];
  });

  // Reset compare mode when closed or insufficient items; keep compareIdx distinct from safeIndex
  createEffect(() => {
    if (!isOpen() || !canCompare()) {
      setCompareMode(false);
      return;
    }
    const idx = safeIndex();
    const len = props.items.length;
    if (compareIdx() === idx || compareIdx() >= len) {
      setCompareIdx(idx > 0 ? idx - 1 : Math.min(1, len - 1));
    }
  });

  // Ensure active item + prefetch adjacent neighbors whenever index or open changes
  createEffect(() => {
    if (!isOpen()) return;
    const items = props.items;
    const idx = safeIndex();
    const cmp = compareMode();
    const cmpIdx = compareIdx();
    untrack(() => {
      prefetchLightboxNeighbors(items, idx);
      if (cmp) {
        items[cmpIdx]?.onEnsure?.();
      }
    });
  });

  const step = (delta: number) => {
    const len = props.items.length;
    if (len <= 1) return;
    const next = (safeIndex() + delta + len) % len;
    props.onIndexChange(next);
  };

  const runZoomAction = (fn: (c: ZoomStageControl) => void) => {
    if (primaryCtrl) fn(primaryCtrl);
    if (compareMode() && compareCtrl) fn(compareCtrl);
  };

  const presence = createPresence(isOpen, {
    enter: (panel, reversing) => {
      if (scrimEl) {
        animate(
          scrimEl,
          { opacity: "1" },
          { duration: motionTokens.duration.standard, ease: motionTokens.ease.enter },
          reversing ? undefined : { from: { opacity: "0" } },
        );
      }
      animate(
        panel,
        { opacity: "1" },
        { duration: motionTokens.duration.fast, ease: motionTokens.ease.enter },
        reversing ? undefined : { from: { opacity: "0" } },
      );
      return animate(
        panel,
        { transform: "none" },
        motionTokens.spring.smooth,
        reversing ? undefined : { from: { transform: "scale(0.985)" } },
      );
    },
    exit: (panel) => {
      if (scrimEl) animate(scrimEl, { opacity: "0" }, tween.exit);
      return animate(panel, { opacity: "0", transform: "scale(0.99)" }, tween.exit);
    },
  });

  createEffect(() => {
    if (presence.present()) setInheritedDensity(readDensity());
  });

  // Layer stack, scroll lock, focus trap, and keyboard shortcuts
  createEffect(() => {
    const panel = rootEl();
    if (!isOpen() || !panel) return;
    const layer: Layer = {
      kind: "modal",
      contains: (node) => panel.contains(node),
      onEscape: () => {
        if (hasLegacyFloating()) return false;
        if (!isOpen()) return false;
        props.onClose();
      },
    };
    const removeLayer = pushLayer(layer);
    const unlock = lockScroll();
    const release = trapFocus(panel, () => isTopLayer(layer) && isOpen());

    const onKeyDown = (e: KeyboardEvent) => {
      if (!isTopLayer(layer) || !isOpen()) return;
      const target = e.target as HTMLElement | null;
      if (target && (target.tagName === "INPUT" || target.tagName === "TEXTAREA")) return;

      if (e.key === "ArrowLeft" && props.items.length > 1) {
        e.preventDefault();
        step(-1);
      } else if (e.key === "ArrowRight" && props.items.length > 1) {
        e.preventDefault();
        step(1);
      } else if (e.key === "+" || e.key === "=" || e.code === "NumpadAdd") {
        e.preventDefault();
        runZoomAction((c) => c.zoomIn());
      } else if (e.key === "-" || e.code === "NumpadSubtract") {
        e.preventDefault();
        runZoomAction((c) => c.zoomOut());
      } else if (e.key === "0" || e.code === "Numpad0") {
        e.preventDefault();
        runZoomAction((c) => c.fit());
      } else if (e.key === "1" || e.code === "Numpad1") {
        e.preventDefault();
        runZoomAction((c) => c.toggleActual());
      } else if (
        (e.key === "c" || e.key === "C") &&
        !e.ctrlKey &&
        !e.metaKey &&
        !e.altKey &&
        canCompare()
      ) {
        e.preventDefault();
        setCompareMode((v) => !v);
      }
    };

    window.addEventListener("keydown", onKeyDown);
    onCleanup(() => {
      window.removeEventListener("keydown", onKeyDown);
      removeLayer();
      unlock();
      release();
    });
  });

  const setupPanel = (el: HTMLDivElement) => {
    setRootEl(el);
    presence.ref(el);
    onCleanup(() => setRootEl(undefined));
  };

  const activePathText = createMemo(() => {
    const item = activeItem();
    const p = item?.path?.trim();
    return p && p !== item?.title ? p : "";
  });

  const activeDimensions = createMemo(() => {
    const h = hudState();
    return formatLightboxDimensions(activeItem(), h.naturalW, h.naturalH);
  });

  const activeMimeText = createMemo(() => formatLightboxMime(activeItem()));

  const activeBytesText = createMemo(() => formatLightboxBytes(activeItem()));

  const activePdfBadge = createMemo(() => activeItem()?.pdfBadge || "");
  const activeCropBadge = createMemo(() => activeItem()?.cropBadge || "");
  const activeFallbackMetaBadge = createMemo(() =>
    !activePdfBadge() && !activeCropBadge() ? activeItem()?.metaBadge || "" : "",
  );
  const activeHints = createMemo(() => activeItem()?.hints ?? []);

  const activeDownloadSrc = () => {
    const item = activeItem();
    if (!item) return undefined;
    return item.src() || item.placeholderSrc?.();
  };

  return (
    <>
      <span ref={(el) => { anchorEl = el; }} class="hidden" aria-hidden="true" />
      <Show when={presence.present()}>
        <Portal>
          <div
            class="rc-lightbox-overlay fixed inset-0 flex flex-col"
            data-density={inheritedDensity() ?? "compact"}
            data-state={presence.state()}
            style={{ "z-index": "var(--z-modal)" }}
          >
            <div
              ref={scrimEl}
              class="rc-lightbox-scrim fixed inset-0 bg-background/95 backdrop-blur-md"
              aria-hidden="true"
            />
            <div
              ref={setupPanel}
              role="dialog"
              aria-modal="true"
              aria-label={activeItem()?.title || "Image viewer"}
              tabindex="-1"
              data-image-lightbox=""
              data-swarm-lightbox={props.dataSwarmLightbox ? "" : undefined}
              data-state={presence.state()}
              class="relative z-10 flex h-full w-full flex-col outline-none min-h-0"
            >
              {/* Top floating HUD bar */}
              <header class="rc-lightbox-topbar flex items-center justify-between gap-3 border-b border-border-subtle bg-surface/85 backdrop-blur-md shrink-0">
                <div class="min-w-0 flex-1 flex flex-col gap-0.5">
                  <div class="flex items-center gap-2 min-w-0">
                    <span class="text-sm font-medium text-fg truncate">
                      {activeItem()?.title || "Image"}
                    </span>
                    <Show when={activePathText()}>
                      {(fullPath) => (
                        <span
                          data-lightbox-meta-path
                          data-rc-tip={fullPath()}
                          class="hidden sm:inline font-mono text-2xs text-fg-muted truncate min-w-0"
                        >
                          {fullPath()}
                        </span>
                      )}
                    </Show>
                    <Show when={activeFallbackMetaBadge()}>
                      {(badge) => (
                        <span class="hidden sm:inline-flex items-center rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0 tabular-nums">
                          {badge()}
                        </span>
                      )}
                    </Show>
                  </div>
                  <div
                    data-lightbox-meta
                    class="flex items-center gap-1.5 flex-wrap text-2xs text-fg-muted tabular-nums min-w-0"
                  >
                    <Show when={activeDimensions()}>
                      <span data-lightbox-meta-dimensions class="font-mono">{activeDimensions()}</span>
                    </Show>
                    <Show when={activeMimeText()}>
                      {(mime) => (
                        <>
                          <Show when={activeDimensions()}>
                            <span aria-hidden="true">·</span>
                          </Show>
                          <span data-lightbox-meta-mime class="font-mono">{mime()}</span>
                        </>
                      )}
                    </Show>
                    <Show when={activeBytesText()}>
                      {(bytes) => (
                        <>
                          <Show when={activeDimensions() || activeMimeText()}>
                            <span aria-hidden="true">·</span>
                          </Show>
                          <span data-lightbox-meta-bytes class="font-mono">{bytes()}</span>
                        </>
                      )}
                    </Show>
                    <Show when={activePdfBadge()}>
                      {(pdf) => (
                        <span
                          data-lightbox-meta-pdf
                          class="inline-flex items-center rounded-inner border border-border-subtle bg-info-subtle px-1.5 py-px font-mono text-2xs text-info tabular-nums shrink-0"
                        >
                          {pdf()}
                        </span>
                      )}
                    </Show>
                    <Show when={activeCropBadge()}>
                      {(crop) => (
                        <span
                          data-lightbox-meta-crop
                          class="inline-flex items-center gap-1 rounded-inner border border-border-subtle bg-surface-subtle px-1.5 py-px font-mono text-2xs text-fg-secondary tabular-nums shrink-0"
                        >
                          <Iconify icon="iconoven:crop" size={10} class="shrink-0" />
                          <span>{crop()}</span>
                        </span>
                      )}
                    </Show>
                    <Show when={activeFallbackMetaBadge()}>
                      {(badge) => (
                        <span class="sm:hidden font-mono text-fg-secondary">{badge()}</span>
                      )}
                    </Show>
                    <Show when={activeItem()?.agent}>
                      {(agent) => (
                        <>
                          <Show when={activeDimensions() || activeBytesText() || activeMimeText()}>
                            <span aria-hidden="true">·</span>
                          </Show>
                          <span class="inline-flex items-center gap-1 text-fg-secondary">
                            <span
                              class="h-1.5 w-1.5 rounded-full shrink-0"
                              style={{ background: `var(${authorToneVar(agent())})` }}
                              aria-hidden="true"
                            />
                            <span class="font-medium">{agent()}</span>
                          </span>
                        </>
                      )}
                    </Show>
                    <Show when={activeItem()?.seq && activeItem()!.seq! > 0 && activeItem()?.onJumpSeq}>
                      <button
                        type="button"
                        ref={press}
                        data-lightbox-jump-seq={activeItem()!.seq}
                        data-rc-tip={`Jump to #${activeItem()!.seq} on Swarm Board`}
                        onClick={() => activeItem()?.onJumpSeq?.()}
                        class="inline-flex items-center gap-0.5 rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-2xs text-accent hover:bg-surface-muted transition-colors tabular-nums cursor-pointer"
                      >
                        <span>#{activeItem()!.seq}</span>
                        <Iconify icon="iconoven:arrow-up-right" size={10} class="shrink-0" />
                      </button>
                    </Show>
                  </div>
                </div>

                {/* Right HUD actions */}
                <div class="flex items-center gap-1.5 shrink-0">
                  <Show when={canCompare()}>
                    <button
                      type="button"
                      ref={press}
                      data-lightbox-compare-toggle
                      aria-pressed={compareMode()}
                      data-rc-tip="Compare side by side (C)"
                      onClick={() => setCompareMode((v) => !v)}
                      class={`rc-lightbox-hud-btn inline-flex h-8 items-center gap-1.5 rounded-control border px-2.5 text-xs font-medium transition-colors cursor-pointer ${
                        compareMode()
                          ? "border-accent bg-accent-subtle text-accent"
                          : "border-border bg-surface text-fg hover:bg-surface-muted"
                      }`}
                    >
                      <Iconify icon="iconoven:layout-split" size={13} class="shrink-0" />
                      <span class="hidden sm:inline">Compare</span>
                    </button>
                  </Show>
                  <Show when={activeDownloadSrc()}>
                    {(src) => (
                      <button
                        type="button"
                        ref={press}
                        data-lightbox-download
                        data-rc-tip="Download image"
                        aria-label="Download image"
                        onClick={() => {
                          const item = activeItem();
                          if (item) void triggerImageDownload(src(), defaultDownloadName(item), item.mime);
                        }}
                        class="rc-lightbox-hud-btn inline-flex h-8 w-8 items-center justify-center rounded-control border border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                      >
                        <Iconify icon="iconoven:download" size={14} />
                      </button>
                    )}
                  </Show>
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-close
                    data-rc-tip="Close (Esc)"
                    aria-label="Close lightbox"
                    onClick={() => props.onClose()}
                    class="rc-lightbox-hud-btn inline-flex h-8 w-8 items-center justify-center rounded-control border border-border bg-surface text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:close" size={15} />
                  </button>
                </div>
              </header>

              {/* Main Full-Bleed Stage (Single or Side-by-Side Compare) */}
              <div
                data-lightbox-stage={compareMode() && compareItem() ? "compare" : "single"}
                class="relative flex-1 min-h-0 flex flex-col overflow-hidden"
              >
                <Show
                  when={compareMode() && compareItem() && activeItem()}
                  fallback={
                    <Show when={activeItem()}>
                      {(item) => (
                        <div class="relative flex-1 min-h-0 flex flex-col">
                          <LightboxZoomStage
                            item={item()}
                            canSwipe={props.items.length > 1}
                            onSwipePrev={() => step(-1)}
                            onSwipeNext={() => step(1)}
                            onBackdropClick={() => props.onClose()}
                            onTransformChange={setHudState}
                            registerControl={(ctrl) => {
                              primaryCtrl = ctrl;
                            }}
                          />
                          {/* Floating Prev / Next chevrons */}
                          <Show when={props.items.length > 1}>
                            <button
                              type="button"
                              ref={press}
                              data-lightbox-prev
                              data-rc-tip="Previous (Left arrow)"
                              aria-label="Previous image"
                              onClick={() => step(-1)}
                              class="rc-lightbox-nav-btn absolute left-3 sm:left-4 top-1/2 -translate-y-1/2 z-20 inline-flex h-10 w-10 items-center justify-center rounded-pill border border-border bg-surface/90 text-fg shadow-floating backdrop-blur-md hover:bg-surface-raised hover:border-border-strong transition-colors cursor-pointer"
                            >
                              <Iconify icon="iconoven:chevron-left" size={18} />
                            </button>
                            <button
                              type="button"
                              ref={press}
                              data-lightbox-next
                              data-rc-tip="Next (Right arrow)"
                              aria-label="Next image"
                              onClick={() => step(1)}
                              class="rc-lightbox-nav-btn absolute right-3 sm:right-4 top-1/2 -translate-y-1/2 z-20 inline-flex h-10 w-10 items-center justify-center rounded-pill border border-border bg-surface/90 text-fg shadow-floating backdrop-blur-md hover:bg-surface-raised hover:border-border-strong transition-colors cursor-pointer"
                            >
                              <Iconify icon="iconoven:chevron-right" size={18} />
                            </button>
                          </Show>
                        </div>
                      )}
                    </Show>
                  }
                >
                  <div class="grid flex-1 min-h-0 grid-cols-1 md:grid-cols-2 gap-3 p-3">
                    {/* Before frame */}
                    <Show when={compareItem()}>
                      {(other) => (
                        <div class="flex flex-col min-h-0 min-w-0 rounded-panel border border-border bg-surface-subtle/60 overflow-hidden">
                          <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface/90 px-3 py-1.5 text-2xs shrink-0">
                            <div class="flex items-center gap-1.5 min-w-0">
                              <span class="rounded-inner border border-info/40 bg-info-subtle px-1.5 py-px font-medium text-info shrink-0">
                                Before
                              </span>
                              <Show when={other().agent}>
                                {(agent) => (
                                  <span
                                    class="h-1.5 w-1.5 rounded-full shrink-0"
                                    style={{ background: `var(${authorToneVar(agent())})` }}
                                    aria-hidden="true"
                                  />
                                )}
                              </Show>
                              <span class="font-medium text-fg truncate">
                                {other().agent || other().title}
                              </span>
                            </div>
                            <Show when={other().seq && other().seq! > 0 && other().onJumpSeq}>
                              <button
                                type="button"
                                ref={press}
                                data-lightbox-jump-seq={other().seq}
                                data-rc-tip={`Jump to #${other().seq} on Swarm Board`}
                                onClick={() => other().onJumpSeq?.()}
                                class="inline-flex items-center gap-0.5 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-accent hover:bg-surface-muted transition-colors tabular-nums shrink-0 cursor-pointer"
                              >
                                <span>#{other().seq}</span>
                                <Iconify icon="iconoven:arrow-up-right" size={10} class="shrink-0" />
                              </button>
                            </Show>
                          </div>
                          <LightboxZoomStage
                            item={other()}
                            canSwipe={false}
                            padding={16}
                            registerControl={(ctrl) => {
                              compareCtrl = ctrl;
                            }}
                          />
                          <Show when={other().caption || other().title}>
                            <div class="border-t border-border-subtle bg-surface/85 px-3 py-1.5 text-2xs text-fg-secondary truncate shrink-0">
                              {other().caption || other().title}
                            </div>
                          </Show>
                        </div>
                      )}
                    </Show>

                    {/* Selected frame */}
                    <Show when={activeItem()}>
                      {(cur) => (
                        <div class="flex flex-col min-h-0 min-w-0 rounded-panel border border-border bg-surface-subtle/60 overflow-hidden">
                          <div class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface/90 px-3 py-1.5 text-2xs shrink-0">
                            <div class="flex items-center gap-1.5 min-w-0">
                              <span class="rounded-inner border border-accent/40 bg-accent-subtle px-1.5 py-px font-medium text-accent shrink-0">
                                Selected
                              </span>
                              <Show when={cur().agent}>
                                {(agent) => (
                                  <span
                                    class="h-1.5 w-1.5 rounded-full shrink-0"
                                    style={{ background: `var(${authorToneVar(agent())})` }}
                                    aria-hidden="true"
                                  />
                                )}
                              </Show>
                              <span class="font-medium text-fg truncate">
                                {cur().agent || cur().title}
                              </span>
                            </div>
                            <Show when={cur().seq && cur().seq! > 0 && cur().onJumpSeq}>
                              <button
                                type="button"
                                ref={press}
                                data-lightbox-jump-seq={cur().seq}
                                data-rc-tip={`Jump to #${cur().seq} on Swarm Board`}
                                onClick={() => cur().onJumpSeq?.()}
                                class="inline-flex items-center gap-0.5 rounded-inner border border-border bg-surface-subtle px-1.5 py-0.5 font-mono text-2xs text-accent hover:bg-surface-muted transition-colors tabular-nums shrink-0 cursor-pointer"
                              >
                                <span>#{cur().seq}</span>
                                <Iconify icon="iconoven:arrow-up-right" size={10} class="shrink-0" />
                              </button>
                            </Show>
                          </div>
                          <LightboxZoomStage
                            item={cur()}
                            canSwipe={false}
                            padding={16}
                            onTransformChange={setHudState}
                            registerControl={(ctrl) => {
                              primaryCtrl = ctrl;
                            }}
                          />
                          <Show when={cur().caption || cur().title}>
                            <div class="border-t border-border-subtle bg-surface/85 px-3 py-1.5 text-2xs text-fg-secondary truncate shrink-0">
                              {cur().caption || cur().title}
                            </div>
                          </Show>
                        </div>
                      )}
                    </Show>
                  </div>
                </Show>
              </div>

              {/* Bottom floating zoom pill + optional caption + filmstrip */}
              <footer class="rc-lightbox-bottombar flex flex-col items-center gap-2 shrink-0 border-t border-border-subtle bg-surface/85 backdrop-blur-md">
                <Show
                  when={
                    !compareMode() &&
                    activeItem()?.caption &&
                    activeItem()!.caption !== activeItem()!.title
                  }
                >
                  <p class="max-w-2xl text-center text-xs text-fg-secondary leading-snug line-clamp-2 [overflow-wrap:anywhere]">
                    {activeItem()!.caption}
                  </p>
                </Show>
                <Show when={!compareMode() && activeHints().length > 0}>
                  <div class="max-w-2xl text-center text-2xs text-fg-muted leading-snug space-y-0.5">
                    <For each={activeHints()}>
                      {(hint) => <p class="[overflow-wrap:anywhere]">{hint}</p>}
                    </For>
                  </div>
                </Show>

                {/* Centered compact zoom pill */}
                <div
                  data-lightbox-zoom-bar
                  class="inline-flex items-center gap-0.5 rounded-pill border border-border bg-surface-raised/95 p-1 shadow-floating backdrop-blur-md"
                >
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-zoom-out
                    data-rc-tip="Zoom out (-)"
                    aria-label="Zoom out"
                    onClick={() => runZoomAction((c) => c.zoomOut())}
                    class="rc-lightbox-pill-btn inline-flex h-7 w-7 items-center justify-center rounded-pill text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:minus" size={13} />
                  </button>
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-zoom-readout
                    data-rc-tip="Reset to fit (0)"
                    aria-label={`Zoom ${formatZoomPercent(hudState().scale)}, click to reset to fit`}
                    onClick={() => runZoomAction((c) => c.fit())}
                    class="rc-lightbox-pill-btn inline-flex h-7 min-w-[3.25rem] items-center justify-center rounded-pill px-2 font-mono text-2xs font-medium text-fg hover:bg-surface-muted transition-colors tabular-nums cursor-pointer"
                  >
                    {formatZoomPercent(hudState().scale)}
                  </button>
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-zoom-in
                    data-rc-tip="Zoom in (+)"
                    aria-label="Zoom in"
                    onClick={() => runZoomAction((c) => c.zoomIn())}
                    class="rc-lightbox-pill-btn inline-flex h-7 w-7 items-center justify-center rounded-pill text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                  >
                    <Iconify icon="iconoven:plus" size={13} />
                  </button>
                  <span class="mx-1 h-4 w-px bg-border" aria-hidden="true" />
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-zoom-fit
                    data-rc-tip="Fit to screen (0)"
                    aria-pressed={hudState().atFit}
                    onClick={() => runZoomAction((c) => c.fit())}
                    class={`rc-lightbox-pill-btn inline-flex h-7 items-center justify-center rounded-pill px-2.5 text-2xs font-medium transition-colors cursor-pointer ${
                      hudState().atFit
                        ? "bg-accent-subtle text-accent"
                        : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                    }`}
                  >
                    Fit
                  </button>
                  <button
                    type="button"
                    ref={press}
                    data-lightbox-zoom-actual
                    data-rc-tip="Actual size 1:1 (1)"
                    aria-pressed={hudState().atActual && !hudState().atFit}
                    onClick={() => runZoomAction((c) => c.toggleActual())}
                    class={`rc-lightbox-pill-btn inline-flex h-7 items-center justify-center rounded-pill px-2.5 font-mono text-2xs font-medium transition-colors tabular-nums cursor-pointer ${
                      hudState().atActual && !hudState().atFit
                        ? "bg-accent-subtle text-accent"
                        : "text-fg-secondary hover:bg-surface-muted hover:text-fg"
                    }`}
                  >
                    1:1
                  </button>
                  <Show when={props.items.length > 1}>
                    <span class="mx-1 h-4 w-px bg-border" aria-hidden="true" />
                    <span
                      data-lightbox-counter
                      class="px-2 font-mono text-2xs text-fg-muted tabular-nums"
                    >
                      {safeIndex() + 1} / {props.items.length}
                    </span>
                  </Show>
                </div>

                {/* Compact horizontal filmstrip when > 1 item */}
                <Show when={props.items.length > 1}>
                  <div class="flex max-w-full items-center gap-1.5 overflow-x-auto pb-0.5 px-1">
                    <For each={filmstripIds()}>
                      {(itemKey, idx) => {
                        let lastItem: LightboxItem | undefined = filmstripEntries().byId.get(itemKey);
                        const currentItem = createMemo(() => {
                          const next = filmstripEntries().byId.get(itemKey);
                          if (next) lastItem = next;
                          return next ?? lastItem!;
                        });
                        const isSelected = () => idx() === safeIndex();
                        const isCompared = () => compareMode() && idx() === compareIdx();
                        const thumbUrl = () => {
                          const it = currentItem();
                          return it.src() || it.placeholderSrc?.();
                        };
                        return (
                          <div
                            data-lightbox-pill-role={
                              isSelected() ? "selected" : isCompared() ? "before" : "idle"
                            }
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
                              onClick={() => props.onIndexChange(idx())}
                              onContextMenu={(e) => {
                                if (compareMode() && idx() !== safeIndex()) {
                                  e.preventDefault();
                                  setCompareIdx(idx());
                                }
                              }}
                              data-rc-tip={
                                currentItem().seq
                                  ? `${currentItem().agent || currentItem().title} · #${currentItem().seq}${currentItem().caption ? ` · ${currentItem().caption}` : ""}`
                                  : currentItem().caption || currentItem().title
                              }
                              class="inline-flex items-center gap-1.5 px-2 py-1 cursor-pointer min-w-0"
                            >
                              <Show when={thumbUrl()}>
                                {(u) => (
                                  <img
                                    src={u()}
                                    alt=""
                                    aria-hidden="true"
                                    class="h-5 w-7 rounded-xs object-cover border border-border-subtle shrink-0 bg-surface-subtle"
                                  />
                                )}
                              </Show>
                              <Show when={currentItem().seq && currentItem().seq! > 0}>
                                <span class="font-mono tabular-nums shrink-0">#{currentItem().seq}</span>
                              </Show>
                              <span class="truncate max-w-44">
                                {currentItem().caption || currentItem().title}
                              </span>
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
              </footer>
            </div>
          </div>
        </Portal>
      </Show>
    </>
  );
}

/** Root-mounted global ImageLightbox driven by `ModalCtx`. */
export function GlobalImageLightbox() {
  const modal = useContext(ModalCtx);
  if (!modal) return null;
  return (
    <ImageLightbox
      open={modal.lightboxOpen()}
      items={modal.lightboxItems()}
      index={modal.lightboxIndex()}
      onIndexChange={modal.setLightboxIndex}
      onClose={modal.closeLightbox}
      compareEnabled={modal.lightboxCompareEnabled()}
      dataSwarmLightbox={modal.lightboxDataSwarm()}
    />
  );
}
