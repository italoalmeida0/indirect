import {
  createEffect,
  createMemo,
  createSignal,
  For,
  onCleanup,
  onMount,
  Show,
} from "solid-js";
import type {
  PDFDocumentLoadingTask,
  PDFDocumentProxy,
  PDFPageProxy,
  RenderTask,
} from "pdfjs-dist";
import { Icon as Iconify } from "../../components/icon";
import { press } from "../../ds/motion/press";
import { Btn } from "../../ui";

export interface PdfViewerProps {
  url?: string;
  totalBytes?: number;
  data?: Uint8Array;
  blob?: Blob;
  name?: string;
  onDownload?: () => void;
}

const ZOOM_MIN = 0.5;
const ZOOM_MAX = 3.0;
const ZOOM_PRESETS = [0.5, 0.75, 1, 1.25, 1.5, 2, 3] as const;
const MAX_RENDERED_CANVASES = 24;

function clampZoom(scale: number): number {
  if (!Number.isFinite(scale)) return 1;
  return Math.max(ZOOM_MIN, Math.min(ZOOM_MAX, Math.round(scale * 100) / 100));
}

function nextZoomStep(current: number, direction: 1 | -1): number {
  if (direction > 0) {
    for (const step of ZOOM_PRESETS) {
      if (step > current + 0.02) return step;
    }
    return ZOOM_MAX;
  }
  for (let i = ZOOM_PRESETS.length - 1; i >= 0; i--) {
    const step = ZOOM_PRESETS[i]!;
    if (step < current - 0.02) return step;
  }
  return ZOOM_MIN;
}

/**
 * Self-hosted lazy PDF viewer backed by `pdfjs-dist`.
 *
 * `pdfjs-dist` is imported dynamically ONLY when this component mounts, so 0 KB
 * of PDF.js enters the main SPA entry chunk. Worker, CMap, and standard fonts
 * are served from `/vendor/pdfjs/`.
 */
export function PdfViewer(props: PdfViewerProps) {
  let scrollEl: HTMLDivElement | undefined;
  const pageSlotEls = new Map<number, HTMLDivElement>();
  const pageCanvasEls = new Map<number, HTMLCanvasElement>();
  const activeRenderTasks = new Map<number, RenderTask>();
  const pageRenderSeq = new Map<number, number>();
  const renderedScaleByPage = new Map<number, number>();
  const pageBaseSizes = new Map<number, { width: number; height: number }>();

  let currentDoc: PDFDocumentProxy | null = null;
  let currentLoadingTask: PDFDocumentLoadingTask | null = null;
  let currentRangeTransport: { abort(): void } | null = null;
  let intersectionObserver: IntersectionObserver | null = null;
  let resizeObserver: ResizeObserver | null = null;
  let loadGeneration = 0;

  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal("");
  const [numPages, setNumPages] = createSignal(0);
  const [currentPage, setCurrentPage] = createSignal(1);
  const [pageInput, setPageInput] = createSignal("1");
  const [editingPage, setEditingPage] = createSignal(false);
  const [fitWidth, setFitWidth] = createSignal(true);
  const [manualScale, setManualScale] = createSignal(1);
  const [containerWidth, setContainerWidth] = createSignal(840);
  const [defaultPageSize, setDefaultPageSize] = createSignal({ width: 612, height: 792 });
  const [visiblePages, setVisiblePages] = createSignal<Set<number>>(new Set([1, 2, 3]));
  const [docReadyVersion, setDocReadyVersion] = createSignal(0);

  const effectiveScale = createMemo(() => {
    if (!fitWidth()) return clampZoom(manualScale());
    const baseW = defaultPageSize().width || 612;
    const availW = Math.max(240, containerWidth() - 48);
    return clampZoom(availW / baseW);
  });

  const zoomPercent = createMemo(() => Math.round(effectiveScale() * 100));

  const pageNumbers = createMemo(() => {
    const total = numPages();
    if (total <= 0) return [] as number[];
    const list: number[] = [];
    for (let i = 1; i <= total; i++) list.push(i);
    return list;
  });

  function cancelAllRenders() {
    for (const task of activeRenderTasks.values()) {
      try {
        task.cancel();
      } catch {}
    }
    activeRenderTasks.clear();
  }

  function destroyDocument() {
    if (currentRangeTransport) {
      try {
        currentRangeTransport.abort();
      } catch {}
      currentRangeTransport = null;
    }
    cancelAllRenders();
    pageRenderSeq.clear();
    renderedScaleByPage.clear();
    pageBaseSizes.clear();
    if (currentLoadingTask) {
      const task = currentLoadingTask;
      currentLoadingTask = null;
      void task.destroy().catch(() => {});
    }
    if (currentDoc) {
      const doc = currentDoc;
      currentDoc = null;
      void doc.cleanup().catch(() => {});
      void doc.loadingTask?.destroy().catch(() => {});
    }
  }

  function clearCanvas(pageNum: number) {
    const task = activeRenderTasks.get(pageNum);
    if (task) {
      try {
        task.cancel();
      } catch {}
      activeRenderTasks.delete(pageNum);
    }
    const canvas = pageCanvasEls.get(pageNum);
    if (canvas) {
      canvas.width = 0;
      canvas.height = 0;
    }
    renderedScaleByPage.delete(pageNum);
  }

  function pruneDistantCanvases(visible: Set<number>) {
    if (renderedScaleByPage.size <= MAX_RENDERED_CANVASES) return;
    const anchor = currentPage();
    const candidates = Array.from(renderedScaleByPage.keys())
      .filter((p) => !visible.has(p))
      .sort((a, b) => Math.abs(b - anchor) - Math.abs(a - anchor));
    for (const pageNum of candidates) {
      if (renderedScaleByPage.size <= MAX_RENDERED_CANVASES) break;
      clearCanvas(pageNum);
    }
  }

  async function renderPage(pageNum: number, targetScale: number, gen: number) {
    const doc = currentDoc;
    const canvas = pageCanvasEls.get(pageNum);
    if (!doc || !canvas || gen !== loadGeneration) return;
    if (renderedScaleByPage.get(pageNum) === targetScale && !activeRenderTasks.has(pageNum)) {
      return;
    }

    const seq = (pageRenderSeq.get(pageNum) ?? 0) + 1;
    pageRenderSeq.set(pageNum, seq);

    const prevTask = activeRenderTasks.get(pageNum);
    if (prevTask) {
      activeRenderTasks.delete(pageNum);
      try {
        prevTask.cancel();
      } catch {}
      try {
        await prevTask.promise;
      } catch {}
      if (gen !== loadGeneration || currentDoc !== doc || pageRenderSeq.get(pageNum) !== seq) {
        return;
      }
    }

    let page: PDFPageProxy;
    try {
      page = await doc.getPage(pageNum);
    } catch {
      return;
    }
    if (gen !== loadGeneration || currentDoc !== doc || pageRenderSeq.get(pageNum) !== seq) {
      return;
    }

    const baseVp = page.getViewport({ scale: 1 });
    pageBaseSizes.set(pageNum, { width: baseVp.width, height: baseVp.height });

    const viewport = page.getViewport({ scale: targetScale });
    const dpr = typeof window !== "undefined" ? Math.min(window.devicePixelRatio || 1, 3) : 1;
    const pixelW = Math.max(1, Math.floor(viewport.width * dpr));
    const pixelH = Math.max(1, Math.floor(viewport.height * dpr));

    canvas.width = pixelW;
    canvas.height = pixelH;
    canvas.style.width = `${viewport.width}px`;
    canvas.style.height = `${viewport.height}px`;

    const slot = pageSlotEls.get(pageNum);
    if (slot) {
      slot.style.width = `${Math.round(viewport.width)}px`;
      slot.style.height = `${Math.round(viewport.height)}px`;
    }

    const renderTask = page.render({
      canvas,
      viewport,
      ...(dpr !== 1 ? { transform: [dpr, 0, 0, dpr, 0, 0] } : {}),
    });
    activeRenderTasks.set(pageNum, renderTask);

    try {
      await renderTask.promise;
      if (activeRenderTasks.get(pageNum) === renderTask) {
        activeRenderTasks.delete(pageNum);
        renderedScaleByPage.set(pageNum, targetScale);
      }
    } catch (err: unknown) {
      if (activeRenderTasks.get(pageNum) === renderTask) {
        activeRenderTasks.delete(pageNum);
      }
      const name = err instanceof Error ? err.name : "";
      if (name !== "RenderingCancelledException") {
        // Ignore transient cancellation; keep other pages responsive.
      }
    }
  }

  function jumpToPage(pageNum: number) {
    const total = numPages();
    if (total <= 0) return;
    const clamped = Math.max(1, Math.min(total, Math.floor(pageNum)));
    setCurrentPage(clamped);
    setPageInput(String(clamped));
    const slot = pageSlotEls.get(clamped);
    if (slot && typeof slot.scrollIntoView === "function") {
      slot.scrollIntoView({ behavior: "smooth", block: "start" });
    }
  }

  function commitPageInput() {
    setEditingPage(false);
    const parsed = Number.parseInt(pageInput().trim(), 10);
    if (Number.isFinite(parsed)) {
      jumpToPage(parsed);
    } else {
      setPageInput(String(currentPage()));
    }
  }

  function stepZoom(direction: 1 | -1) {
    const next = nextZoomStep(effectiveScale(), direction);
    setFitWidth(false);
    setManualScale(next);
  }

  function selectZoom(scale: number) {
    setFitWidth(false);
    setManualScale(clampZoom(scale));
  }

  function toggleFitWidth() {
    if (fitWidth()) {
      setManualScale(effectiveScale());
      setFitWidth(false);
    } else {
      setFitWidth(true);
    }
  }

  // Memoize source identity so unrelated reactive updates on the parent PreviewFile
  // object never destroy and reload the active PDF document.
  const pdfSource = createMemo(
    () => ({
      url: props.url,
      totalBytes: props.totalBytes,
      data: props.data,
      blob: props.blob,
    }),
    undefined,
    {
      equals: (a, b) =>
        a.url === b.url &&
        a.totalBytes === b.totalBytes &&
        a.data === b.data &&
        a.blob === b.blob,
    },
  );

  // Load PDF document whenever url/data/blob actually changes
  createEffect(() => {
    const { url, totalBytes, data, blob } = pdfSource();
    const gen = ++loadGeneration;

    destroyDocument();
    setLoading(true);
    setError("");
    setNumPages(0);
    setCurrentPage(1);
    setPageInput("1");
    setVisiblePages(new Set([1, 2, 3]));

    if (!url && !data && !blob) {
      setLoading(false);
      setError("PDF content is unavailable.");
      return;
    }

    void (async () => {
      try {
        const pdfjs = await import("pdfjs-dist");
        if (gen !== loadGeneration) return;

        pdfjs.GlobalWorkerOptions.workerSrc = "/vendor/pdfjs/pdf.worker.min.mjs";

        let loadingTask: PDFDocumentLoadingTask;
        if (url) {
          const resolvedUrl =
            typeof window !== "undefined" ? new URL(url, window.location.href).href : url;
          if (typeof totalBytes === "number" && Number.isFinite(totalBytes) && totalBytes > 0) {
            const knownTotalBytes = totalBytes;
            class HttpPdfRangeTransport extends pdfjs.PDFDataRangeTransport {
              private controllers = new Set<AbortController>();
              private aborted = false;

              override requestDataRange(begin: number, end: number) {
                if (this.aborted || gen !== loadGeneration) return;
                const ac = new AbortController();
                this.controllers.add(ac);
                const inclusiveEnd = Math.min(knownTotalBytes - 1, Math.max(begin, end - 1));
                void fetch(resolvedUrl, {
                  headers: { Range: `bytes=${begin}-${inclusiveEnd}` },
                  signal: ac.signal,
                })
                  .then(async (res) => {
                    if (!res.ok) {
                      throw new Error(`Could not load PDF range (HTTP ${res.status})`);
                    }
                    const ct = (res.headers.get("content-type") || "").split(";")[0]!.trim().toLowerCase();
                    if (ct === "text/html") {
                      throw new Error("Could not load PDF range (unexpected HTML response)");
                    }
                    if (!(res.status === 206 || (res.status === 200 && begin === 0))) {
                      throw new Error(`Could not load PDF range (unexpected HTTP ${res.status})`);
                    }
                    const chunk = new Uint8Array(await res.arrayBuffer());
                    if (!this.aborted && gen === loadGeneration) {
                      this.onDataRange(begin, chunk);
                    }
                  })
                  .catch((rangeErr: unknown) => {
                    if (this.aborted || ac.signal.aborted || gen !== loadGeneration) return;
                    const msg =
                      rangeErr instanceof Error ? rangeErr.message : "Could not load PDF range.";
                    loadGeneration++;
                    setError(msg);
                    setLoading(false);
                    this.abort();
                    destroyDocument();
                  })
                  .finally(() => {
                    this.controllers.delete(ac);
                  });
              }

              override abort() {
                this.aborted = true;
                for (const ac of this.controllers) {
                  ac.abort();
                }
                this.controllers.clear();
              }
            }

            const rangeTransport = new HttpPdfRangeTransport(totalBytes, null);
            currentRangeTransport = rangeTransport;
            loadingTask = pdfjs.getDocument({
              range: rangeTransport,
              rangeChunkSize: 262144,
              disableAutoFetch: true,
              disableStream: true,
              cMapUrl: "/vendor/pdfjs/cmaps/",
              cMapPacked: true,
              standardFontDataUrl: "/vendor/pdfjs/standard_fonts/",
            });
          } else {
            loadingTask = pdfjs.getDocument({
              url: resolvedUrl,
              rangeChunkSize: 262144,
              disableAutoFetch: true,
              disableStream: true,
              cMapUrl: "/vendor/pdfjs/cmaps/",
              cMapPacked: true,
              standardFontDataUrl: "/vendor/pdfjs/standard_fonts/",
            });
          }
        } else {
          const rawBytes = data
            ? data.slice()
            : new Uint8Array(await blob!.arrayBuffer());
          if (gen !== loadGeneration) return;
          loadingTask = pdfjs.getDocument({
            data: rawBytes,
            cMapUrl: "/vendor/pdfjs/cmaps/",
            cMapPacked: true,
            standardFontDataUrl: "/vendor/pdfjs/standard_fonts/",
          });
        }
        currentLoadingTask = loadingTask;

        const doc = await loadingTask.promise;
        if (gen !== loadGeneration) {
          void doc.cleanup().catch(() => {});
          void loadingTask.destroy().catch(() => {});
          return;
        }
        currentLoadingTask = null;
        currentDoc = doc;

        try {
          const firstPage = await doc.getPage(1);
          if (gen !== loadGeneration) return;
          const vp = firstPage.getViewport({ scale: 1 });
          pageBaseSizes.set(1, { width: vp.width, height: vp.height });
          setDefaultPageSize({ width: vp.width, height: vp.height });
        } catch {}

        setNumPages(doc.numPages);
        setLoading(false);
        setDocReadyVersion((v) => v + 1);
      } catch (err: unknown) {
        if (gen !== loadGeneration) return;
        const name = err instanceof Error ? err.name : "";
        const msg = err instanceof Error ? err.message : String(err);
        if (name === "PasswordException") {
          setError("This PDF is password-protected and cannot be previewed.");
        } else {
          setError(msg || "Could not render PDF document.");
        }
        setLoading(false);
      }
    })();
  });

  // Setup IntersectionObserver for lazy page rendering & active page tracking
  createEffect(() => {
    void docReadyVersion();
    const total = numPages();
    const root = scrollEl;
    if (!root || total <= 0 || typeof IntersectionObserver === "undefined") return;

    intersectionObserver?.disconnect();
    const intersectingRatios = new Map<number, number>();
    const io = new IntersectionObserver(
      (entries) => {
        setVisiblePages((prev) => {
          const next = new Set(prev);
          let changed = false;
          for (const entry of entries) {
            const pNum = Number((entry.target as HTMLElement).dataset.pdfPage);
            if (!Number.isFinite(pNum) || pNum < 1) continue;
            if (entry.isIntersecting) {
              intersectingRatios.set(pNum, entry.intersectionRatio);
              if (!next.has(pNum)) {
                next.add(pNum);
                changed = true;
              }
            } else {
              intersectingRatios.delete(pNum);
              if (next.has(pNum)) {
                next.delete(pNum);
                changed = true;
              }
            }
          }
          return changed ? next : prev;
        });

        // Track topmost visible page for toolbar page indicator
        let bestPage: number | null = null;
        let bestRatio = -1;
        for (const [pNum, ratio] of intersectingRatios.entries()) {
          if (ratio > bestRatio || (ratio === bestRatio && (bestPage === null || pNum < bestPage))) {
            bestRatio = ratio;
            bestPage = pNum;
          }
        }
        if (bestPage !== null && !editingPage()) {
          setCurrentPage(bestPage);
          setPageInput(String(bestPage));
        }
      },
      {
        root,
        rootMargin: "320px 0px",
        threshold: [0, 0.1, 0.5],
      },
    );
    intersectionObserver = io;

    queueMicrotask(() => {
      for (const el of pageSlotEls.values()) {
        io.observe(el);
      }
    });

    onCleanup(() => {
      io.disconnect();
      if (intersectionObserver === io) intersectionObserver = null;
    });
  });

  // Render visible pages whenever document, scale, or visibility set changes
  createEffect(() => {
    void docReadyVersion();
    const scale = effectiveScale();
    const visible = visiblePages();
    const gen = loadGeneration;
    if (!currentDoc || numPages() <= 0) return;

    pruneDistantCanvases(visible);
    for (const pageNum of visible) {
      void renderPage(pageNum, scale, gen);
    }
  });

  // Container width observer for Fit width + keyboard navigation
  onMount(() => {
    if (scrollEl && typeof ResizeObserver !== "undefined") {
      const measure = () => {
        if (!scrollEl) return;
        const w = scrollEl.clientWidth;
        if (w > 0) setContainerWidth(w);
      };
      measure();
      const ro = new ResizeObserver(measure);
      ro.observe(scrollEl);
      resizeObserver = ro;
    }

    const onKeyDown = (e: KeyboardEvent) => {
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      const target = e.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === "INPUT" ||
          target.tagName === "TEXTAREA" ||
          target.tagName === "SELECT" ||
          target.isContentEditable)
      ) {
        return;
      }
      if (e.key === "ArrowLeft" || e.key === "PageUp") {
        if (currentPage() > 1) {
          e.preventDefault();
          jumpToPage(currentPage() - 1);
        }
      } else if (e.key === "ArrowRight" || e.key === "PageDown") {
        if (currentPage() < numPages()) {
          e.preventDefault();
          jumpToPage(currentPage() + 1);
        }
      } else if (e.key === "+" || e.key === "=" || e.code === "NumpadAdd") {
        e.preventDefault();
        stepZoom(1);
      } else if (e.key === "-" || e.code === "NumpadSubtract") {
        e.preventDefault();
        stepZoom(-1);
      }
    };

    if (typeof window !== "undefined") {
      window.addEventListener("keydown", onKeyDown);
      onCleanup(() => window.removeEventListener("keydown", onKeyDown));
    }
  });

  onCleanup(() => {
    loadGeneration++;
    intersectionObserver?.disconnect();
    intersectionObserver = null;
    resizeObserver?.disconnect();
    resizeObserver = null;
    destroyDocument();
    pageSlotEls.clear();
    pageCanvasEls.clear();
  });

  const slotDimensions = (pageNum: number) => {
    const base = pageBaseSizes.get(pageNum) ?? defaultPageSize();
    const scale = effectiveScale();
    return {
      width: `${Math.round(base.width * scale)}px`,
      height: `${Math.round(base.height * scale)}px`,
    };
  };

  return (
    <div data-pdf-viewer class="flex flex-1 min-h-0 flex-col bg-surface-subtle/60">
      {/* Inline PDF Navigation & Zoom Sub-toolbar */}
      <Show when={!error()}>
        <div
          data-pdf-toolbar
          class="flex items-center justify-between gap-2 border-b border-border-subtle bg-surface-subtle/80 px-3 py-1.5 flex-wrap shrink-0"
        >
          {/* Page navigation */}
          <div class="flex items-center gap-1">
            <button
              type="button"
              ref={press}
              disabled={loading() || currentPage() <= 1}
              onClick={() => jumpToPage(currentPage() - 1)}
              data-rc-tip="Previous page"
              aria-label="Previous page"
              class="ui-icon-button h-7 w-7 rounded-md"
            >
              <Iconify icon="iconoven:chevron-left" size={14} />
            </button>

            <form
              class="inline-flex items-center gap-1 text-xs text-fg-secondary tabular-nums"
              onSubmit={(e) => {
                e.preventDefault();
                commitPageInput();
              }}
            >
              <span class="hidden sm:inline text-2xs text-fg-muted select-none">Page</span>
              <input
                type="text"
                inputMode="numeric"
                aria-label="Current page number"
                disabled={loading() || numPages() <= 0}
                value={pageInput()}
                onFocus={() => setEditingPage(true)}
                onInput={(e) => setPageInput(e.currentTarget.value)}
                onBlur={commitPageInput}
                onKeyDown={(e) => {
                  if (e.key === "Escape") {
                    e.stopPropagation();
                    setEditingPage(false);
                    setPageInput(String(currentPage()));
                    e.currentTarget.blur();
                  }
                }}
                class="h-6 w-11 rounded-md border border-border bg-surface px-1.5 text-center font-mono text-xs text-fg outline-none focus:border-accent tabular-nums"
              />
              <span class="text-2xs text-fg-muted select-none">
                / {numPages() || "–"}
              </span>
            </form>

            <button
              type="button"
              ref={press}
              disabled={loading() || currentPage() >= numPages()}
              onClick={() => jumpToPage(currentPage() + 1)}
              data-rc-tip="Next page"
              aria-label="Next page"
              class="ui-icon-button h-7 w-7 rounded-md"
            >
              <Iconify icon="iconoven:chevron-right" size={14} />
            </button>
          </div>

          {/* Zoom controls */}
          <div class="flex items-center gap-1">
            <button
              type="button"
              ref={press}
              disabled={loading() || effectiveScale() <= ZOOM_MIN}
              onClick={() => stepZoom(-1)}
              data-rc-tip="Zoom out"
              aria-label="Zoom out"
              class="ui-icon-button h-7 w-7 rounded-md"
            >
              <Iconify icon="iconoven:zoom-out" size={14} />
            </button>

            <select
              aria-label="Zoom level"
              disabled={loading()}
              value={fitWidth() ? "fit" : String(effectiveScale())}
              onChange={(e) => {
                const v = e.currentTarget.value;
                if (v === "fit") setFitWidth(true);
                else selectZoom(Number(v));
              }}
              class="h-6 rounded-md border border-border bg-surface px-1.5 font-mono text-2xs text-fg outline-none focus:border-accent cursor-pointer tabular-nums"
            >
              <option value="fit">Fit ({zoomPercent()}%)</option>
              <For each={ZOOM_PRESETS}>
                {(preset) => <option value={String(preset)}>{Math.round(preset * 100)}%</option>}
              </For>
            </select>

            <button
              type="button"
              ref={press}
              disabled={loading() || effectiveScale() >= ZOOM_MAX}
              onClick={() => stepZoom(1)}
              data-rc-tip="Zoom in"
              aria-label="Zoom in"
              class="ui-icon-button h-7 w-7 rounded-md"
            >
              <Iconify icon="iconoven:zoom-in" size={14} />
            </button>

            <span class="mx-0.5 h-3.5 w-px bg-border-subtle" aria-hidden="true" />

            <button
              type="button"
              ref={press}
              disabled={loading()}
              aria-pressed={fitWidth()}
              onClick={toggleFitWidth}
              data-rc-tip="Fit page width"
              aria-label="Fit width"
              class={`inline-flex h-7 items-center gap-1.5 rounded-md border px-2 text-2xs font-medium transition-colors cursor-pointer ${
                fitWidth()
                  ? "border-accent/45 bg-accent-subtle text-fg"
                  : "border-transparent text-fg-secondary hover:bg-surface-muted hover:text-fg"
              }`}
            >
              <Iconify icon="iconoven:move-horizontal" size={12} />
              <span class="hidden sm:inline">Fit width</span>
            </button>
          </div>
        </div>
      </Show>

      {/* Scrollable PDF Pages Stage */}
      <div
        ref={(el) => {
          scrollEl = el;
        }}
        class="flex-1 min-h-0 overflow-auto overscroll-contain px-4 py-5 sm:px-6"
      >
        <Show
          when={!loading()}
          fallback={
            <div class="flex h-full min-h-48 flex-col items-center justify-center gap-2.5 text-xs text-fg-muted">
              <span class="ui-spinner w-5 h-5 text-accent" aria-hidden="true" />
              <span>Loading PDF document…</span>
            </div>
          }
        >
          <Show
            when={!error()}
            fallback={
              <div class="flex h-full min-h-48 flex-col items-center justify-center gap-3 px-6 text-center">
                <Iconify icon="iconoven:file-broken" size={24} class="text-fg-muted" />
                <div class="space-y-1 max-w-md">
                  <p class="text-xs font-medium text-fg">Unable to preview PDF</p>
                  <p class="text-xs text-fg-muted leading-relaxed">{error()}</p>
                </div>
                <Show when={props.onDownload}>
                  <Btn size="sm" variant="outline" onClick={() => props.onDownload?.()}>
                    Download PDF
                  </Btn>
                </Show>
              </div>
            }
          >
            <div class="flex flex-col items-center gap-4 pb-4">
              <For each={pageNumbers()}>
                {(pageNum) => (
                  <div
                    data-pdf-page={pageNum}
                    ref={(el) => {
                      pageSlotEls.set(pageNum, el);
                      intersectionObserver?.observe(el);
                      onCleanup(() => {
                        intersectionObserver?.unobserve(el);
                        pageSlotEls.delete(pageNum);
                      });
                    }}
                    style={slotDimensions(pageNum)}
                    class="relative mx-auto shrink-0 overflow-hidden rounded-sm border border-border/80 bg-surface shadow-raised"
                  >
                    <canvas
                      ref={(el) => {
                        pageCanvasEls.set(pageNum, el);
                        onCleanup(() => {
                          clearCanvas(pageNum);
                          pageCanvasEls.delete(pageNum);
                        });
                      }}
                      class="block"
                    />
                    <span
                      aria-hidden="true"
                      class="pointer-events-none absolute right-2 bottom-1.5 rounded-sm bg-surface/80 px-1.5 py-0.5 font-mono text-[10px] text-fg-muted backdrop-blur-xs tabular-nums"
                    >
                      {pageNum}
                    </span>
                  </div>
                )}
              </For>
            </div>
          </Show>
        </Show>
      </div>
    </div>
  );
}
