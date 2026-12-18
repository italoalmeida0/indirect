import { batch, createSignal, untrack } from "solid-js";

export interface LightboxItem {
  id: string;
  title: string;
  caption?: string;
  alt?: string;
  mime?: string;
  bytes?: number;
  width?: number;
  height?: number;
  metaBadge?: string; // e.g. "crop 0.50,0.00–1.00,0.50" or "p. 3 · 300 DPI"
  downloadName?: string;
  src: () => string | undefined;
  placeholderSrc?: () => string | undefined; // instant 320px thumb while full-res loads
  loading?: () => boolean;
  error?: () => string | undefined;
  onEnsure?: () => void;
  onRetry?: () => void;
  onJumpSeq?: () => void;
  seq?: number;
  agent?: string;
}

export interface LightboxOpenOptions {
  compareEnabled?: boolean;
  dataSwarmLightbox?: boolean;
  onClose?: () => void;
}

/**
 * Ensures the active item and prefetches its immediate neighbors (non-blocking)
 * so Prev/Next navigation feels instantaneous.
 */
export function prefetchLightboxNeighbors(items: readonly LightboxItem[], activeIdx: number) {
  if (items.length === 0) return;
  const clamped = Math.max(0, Math.min(items.length - 1, activeIdx));
  untrack(() => {
    items[clamped]?.onEnsure?.();
  });
  if (items.length <= 1) return;
  const prevIdx = clamped - 1;
  const nextIdx = clamped + 1;
  queueMicrotask(() => {
    untrack(() => {
      if (prevIdx >= 0) items[prevIdx]?.onEnsure?.();
      if (nextIdx < items.length) items[nextIdx]?.onEnsure?.();
    });
  });
}

export function createImageLightbox() {
  const [items, setItems] = createSignal<LightboxItem[]>([]);
  const [index, setIndexState] = createSignal<number>(0);
  const [isOpen, setIsOpen] = createSignal<boolean>(false);
  const [compareEnabled, setCompareEnabled] = createSignal<boolean>(false);
  const [dataSwarmLightbox, setDataSwarmLightbox] = createSignal<boolean>(false);
  let onCloseCallback: (() => void) | undefined;

  function openLightbox(
    nextItems: LightboxItem[],
    startIndex = 0,
    opts?: LightboxOpenOptions,
  ) {
    untrack(() => {
      if (!Array.isArray(nextItems) || nextItems.length === 0) return;
      const clamped = Math.max(0, Math.min(nextItems.length - 1, Math.floor(startIndex)));
      if (onCloseCallback && isOpen()) {
        const prevCb = onCloseCallback;
        onCloseCallback = undefined;
        try {
          prevCb();
        } catch {}
      }
      onCloseCallback = opts?.onClose;
      batch(() => {
        setItems(nextItems);
        setIndexState(clamped);
        setCompareEnabled(Boolean(opts?.compareEnabled));
        setDataSwarmLightbox(Boolean(opts?.dataSwarmLightbox));
        setIsOpen(true);
      });
      prefetchLightboxNeighbors(nextItems, clamped);
    });
  }

  function setIndex(nextIndex: number) {
    untrack(() => {
      const list = items();
      if (list.length === 0) return;
      const clamped = ((Math.floor(nextIndex) % list.length) + list.length) % list.length;
      setIndexState(clamped);
      prefetchLightboxNeighbors(list, clamped);
    });
  }

  function closeLightbox() {
    untrack(() => {
      if (!isOpen()) return;
      const cb = onCloseCallback;
      onCloseCallback = undefined;
      batch(() => {
        setIsOpen(false);
        setCompareEnabled(false);
        setDataSwarmLightbox(false);
        setItems([]);
        setIndexState(0);
      });
      if (cb) {
        try {
          cb();
        } catch {}
      }
    });
  }

  return {
    items,
    index,
    isOpen,
    compareEnabled,
    dataSwarmLightbox,
    openLightbox,
    setIndex,
    closeLightbox,
  };
}

export type ImageLightboxController = ReturnType<typeof createImageLightbox>;
