export interface ViewportSize {
  width: number;
  height: number;
}

export interface ViewportTransform {
  scale: number;
  tx: number;
  ty: number;
}

export interface ViewportPoint {
  x: number;
  y: number;
}

export interface ViewportMetrics {
  stage: ViewportSize;
  natural: ViewportSize;
  fitScale: number;
  minScale: number;
  maxScale: number;
}

export function computeFitScale(
  natural: ViewportSize,
  stage: ViewportSize,
  padding = 24,
): number {
  const natW = Math.max(1, natural.width);
  const natH = Math.max(1, natural.height);
  const availW = Math.max(1, stage.width - padding * 2);
  const availH = Math.max(1, stage.height - padding * 2);
  const raw = Math.min(availW / natW, availH / natH);
  if (!Number.isFinite(raw) || raw <= 0) return 1;
  // Never upscale small images past 1:1 on initial Fit so pixels stay crisp.
  return Math.min(1, raw);
}

export function computeViewportMetrics(
  natural: ViewportSize,
  stage: ViewportSize,
  padding = 24,
): ViewportMetrics {
  const fitScale = computeFitScale(natural, stage, padding);
  const minScale = Math.min(fitScale * 0.5, 0.1);
  const maxScale = Math.max(8, fitScale * 10);
  return {
    stage: { width: Math.max(1, stage.width), height: Math.max(1, stage.height) },
    natural: { width: Math.max(1, natural.width), height: Math.max(1, natural.height) },
    fitScale,
    minScale,
    maxScale,
  };
}

export function clampScale(scale: number, metrics: ViewportMetrics): number {
  if (!Number.isFinite(scale) || scale <= 0) return metrics.fitScale;
  return Math.min(metrics.maxScale, Math.max(metrics.minScale, scale));
}

/**
 * Clamps pan offsets (image-center relative to stage-center) so the image
 * remains centered when smaller than the stage and can never be dragged
 * off-screen when larger than the stage.
 */
export function clampPan(
  tx: number,
  ty: number,
  scale: number,
  metrics: ViewportMetrics,
): { tx: number; ty: number } {
  const dispW = metrics.natural.width * scale;
  const dispH = metrics.natural.height * scale;
  const maxTx = dispW > metrics.stage.width ? (dispW - metrics.stage.width) / 2 : 0;
  const maxTy = dispH > metrics.stage.height ? (dispH - metrics.stage.height) / 2 : 0;
  const nextTx = Math.max(-maxTx, Math.min(maxTx, Number.isFinite(tx) ? tx : 0));
  const nextTy = Math.max(-maxTy, Math.min(maxTy, Number.isFinite(ty) ? ty : 0));
  return {
    tx: nextTx === 0 ? 0 : nextTx,
    ty: nextTy === 0 ? 0 : nextTy,
  };
}

export function fitTransform(metrics: ViewportMetrics): ViewportTransform {
  return { scale: metrics.fitScale, tx: 0, ty: 0 };
}

export function isAtFit(state: ViewportTransform, fitScale: number): boolean {
  const eps = Math.max(0.005, fitScale * 0.015);
  return (
    Math.abs(state.scale - fitScale) <= eps &&
    Math.abs(state.tx) <= 1.5 &&
    Math.abs(state.ty) <= 1.5
  );
}

export function isAtActualPixels(state: ViewportTransform): boolean {
  return Math.abs(state.scale - 1) <= 0.015;
}

export function canPanViewport(
  state: ViewportTransform,
  metrics: ViewportMetrics,
): boolean {
  const dispW = metrics.natural.width * state.scale;
  const dispH = metrics.natural.height * state.scale;
  return dispW > metrics.stage.width + 1 || dispH > metrics.stage.height + 1;
}

/**
 * Zooms to `targetScale` while keeping the exact image pixel under `anchor`
 * (measured in CSS pixels from the stage's top-left corner) fixed on screen.
 */
export function zoomAroundPoint(
  state: ViewportTransform,
  targetScale: number,
  anchor: ViewportPoint,
  metrics: ViewportMetrics,
): ViewportTransform {
  const nextScale = clampScale(targetScale, metrics);
  const cx = metrics.stage.width / 2;
  const cy = metrics.stage.height / 2;
  const dx = anchor.x - cx;
  const dy = anchor.y - cy;
  const ratio = state.scale > 0 ? nextScale / state.scale : 1;
  const rawTx = dx - (dx - state.tx) * ratio;
  const rawTy = dy - (dy - state.ty) * ratio;
  const clamped = clampPan(rawTx, rawTy, nextScale, metrics);
  return { scale: nextScale, tx: clamped.tx, ty: clamped.ty };
}

/**
 * Smooth exponential mouse-wheel / trackpad-pinch zoom anchored at the cursor.
 */
export function applyWheelZoom(
  state: ViewportTransform,
  input: {
    deltaY: number;
    deltaMode?: number;
    ctrlKey?: boolean;
    anchor: ViewportPoint;
  },
  metrics: ViewportMetrics,
): ViewportTransform {
  let dy = input.deltaY;
  if (input.deltaMode === 1) dy *= 16;
  else if (input.deltaMode === 2) dy *= 400;
  if (!Number.isFinite(dy) || dy === 0) return state;
  const clampedDy = Math.max(-240, Math.min(240, dy));
  const sensitivity = input.ctrlKey ? 0.008 : 0.0018;
  const factor = Math.exp(-clampedDy * sensitivity);
  return zoomAroundPoint(state, state.scale * factor, input.anchor, metrics);
}

/**
 * Steps zoom in (+1) or out (-1) around stage center.
 */
export function stepZoom(
  state: ViewportTransform,
  direction: 1 | -1,
  metrics: ViewportMetrics,
  factor = 1.3,
): ViewportTransform {
  const center: ViewportPoint = {
    x: metrics.stage.width / 2,
    y: metrics.stage.height / 2,
  };
  const nextScale = direction > 0 ? state.scale * factor : state.scale / factor;
  return zoomAroundPoint(state, nextScale, center, metrics);
}

/**
 * Double-click / double-tap toggle:
 * - At Fit (or <= fitScale * 1.05): zoom into 1:1 actual pixels if fitScale < 0.85,
 *   otherwise 2x fitScale — anchored at the click point.
 * - Otherwise: reset cleanly to Fit.
 */
export function toggleDoubleClickZoom(
  state: ViewportTransform,
  anchor: ViewportPoint,
  metrics: ViewportMetrics,
): ViewportTransform {
  if (isAtFit(state, metrics.fitScale) || state.scale <= metrics.fitScale * 1.05) {
    const target = metrics.fitScale < 0.85 ? 1 : metrics.fitScale * 2;
    return zoomAroundPoint(state, target, anchor, metrics);
  }
  return fitTransform(metrics);
}

/**
 * Toggles between 1:1 actual pixels (100%) and Fit.
 */
export function toggleActualPixels(
  state: ViewportTransform,
  metrics: ViewportMetrics,
): ViewportTransform {
  if (isAtActualPixels(state)) {
    return fitTransform(metrics);
  }
  const center: ViewportPoint = {
    x: metrics.stage.width / 2,
    y: metrics.stage.height / 2,
  };
  return zoomAroundPoint(state, 1, center, metrics);
}

/**
 * Applies a two-pointer pinch-to-zoom + midpoint pan gesture cleanly.
 */
export function applyPinchTransform(
  state: ViewportTransform,
  prevP1: ViewportPoint,
  prevP2: ViewportPoint,
  nextP1: ViewportPoint,
  nextP2: ViewportPoint,
  metrics: ViewportMetrics,
): ViewportTransform {
  const prevDist = Math.hypot(prevP2.x - prevP1.x, prevP2.y - prevP1.y);
  const nextDist = Math.hypot(nextP2.x - nextP1.x, nextP2.y - nextP1.y);
  const prevMid: ViewportPoint = {
    x: (prevP1.x + prevP2.x) / 2,
    y: (prevP1.y + prevP2.y) / 2,
  };
  const nextMid: ViewportPoint = {
    x: (nextP1.x + nextP2.x) / 2,
    y: (nextP1.y + nextP2.y) / 2,
  };
  const ratio = prevDist > 1 ? nextDist / prevDist : 1;
  const zoomed = zoomAroundPoint(state, state.scale * ratio, prevMid, metrics);
  const panDx = nextMid.x - prevMid.x;
  const panDy = nextMid.y - prevMid.y;
  const clamped = clampPan(zoomed.tx + panDx, zoomed.ty + panDy, zoomed.scale, metrics);
  return { scale: zoomed.scale, tx: clamped.tx, ty: clamped.ty };
}

export function panByDelta(
  state: ViewportTransform,
  dx: number,
  dy: number,
  metrics: ViewportMetrics,
): ViewportTransform {
  const clamped = clampPan(state.tx + dx, state.ty + dy, state.scale, metrics);
  return { scale: state.scale, tx: clamped.tx, ty: clamped.ty };
}

export function formatZoomPercent(scale: number): string {
  const pct = Math.max(1, Math.round(scale * 100));
  return `${pct}%`;
}
