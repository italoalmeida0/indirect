import { createEffect, createMemo, createSignal, onCleanup, Show } from "solid-js";
import { press } from "../../ds/motion/press";
import { Btn, Modal, copyToClipboard, toast } from "../../ui";
import { Icon as Iconify } from "../../components/icon";
import { languageForPath } from "../utils/lang";
import { inferPreviewKind } from "../utils/sessionFileLoader";
import { CodeBlock } from "../components/CodeBlock";
import { PdfViewer } from "../components/PdfViewer";
import { StreamingMarkdown } from "../components/StreamingMarkdown";
import { useModal } from "../ctx";
import type { PreviewFile } from "../types";

function formatFileSize(bytes?: number): string {
  if (typeof bytes !== "number" || !Number.isFinite(bytes) || bytes < 0) return "";
  if (bytes < 1024) return `${bytes} B`;
  if (bytes < 1024 * 1024) {
    const kb = bytes / 1024;
    return `${kb >= 10 ? Math.round(kb) : kb.toFixed(1)} KB`;
  }
  return `${(bytes / (1024 * 1024)).toFixed(1)} MB`;
}

function isMarkdownFile(f: PreviewFile): boolean {
  if (f.kind === "markdown") return true;
  if (/\.(?:md|mdx|markdown)$/i.test(f.name || "")) return true;
  return (f.mime || f.mediaType || "").toLowerCase() === "text/markdown";
}

function isSvgFile(f: PreviewFile): boolean {
  const mime = (f.mime || f.mediaType || "").toLowerCase();
  if (mime === "image/svg+xml") return true;
  return /\.svg$/i.test(f.name || "");
}

function iconForPreviewFile(kind: string): string {
  switch (kind) {
    case "markdown":
    case "text":
    case "pdf":
      return "iconoven:file-text";
    case "code":
      return "iconoven:file-code";
    case "image":
      return "iconoven:image";
    case "video":
      return "iconoven:film";
    case "audio":
      return "iconoven:music";
    default:
      return "iconoven:file";
  }
}

function kindBadgeLabel(f: PreviewFile, resolvedKind: string, lang?: string): string {
  if (resolvedKind === "pdf") return "PDF";
  if (resolvedKind === "image") {
    const mime = (f.mediaType || f.mime || "").toLowerCase();
    if (mime.includes("svg")) return "SVG";
    if (mime.includes("png")) return "PNG";
    if (mime.includes("jpeg") || mime.includes("jpg")) return "JPEG";
    if (mime.includes("webp")) return "WEBP";
    if (mime.includes("gif")) return "GIF";
    if (mime.includes("bmp")) return "BMP";
    return "Image";
  }
  if (resolvedKind === "video") {
    const ext = (f.name.split(".").pop() || "").toUpperCase();
    return ext && ext.length <= 5 ? ext : "Video";
  }
  if (resolvedKind === "audio") {
    const ext = (f.name.split(".").pop() || "").toUpperCase();
    return ext && ext.length <= 5 ? ext : "Audio";
  }
  if (resolvedKind === "markdown") return "markdown";
  if (resolvedKind === "binary") return "binary";
  return lang || "text";
}

function highlightRangeLabel(hl?: { start: number; end: number }): string {
  if (!hl) return "";
  const start = Math.min(hl.start, hl.end);
  const end = Math.max(hl.start, hl.end);
  return start === end ? `L${start}` : `L${start}–L${end}`;
}

export function PreviewModal() {
  const m = useModal();
  const file = () => m.previewFile();

  const closePreview = () => {
    if (m.closePreviewFile) m.closePreviewFile();
    else m.setPreviewFile(null);
  };

  // Segmented Preview | Source view mode for Markdown and SVG files.
  // Derived synchronously from file + highlightLines so first paint never flashes wrong tab.
  const [modeOverride, setModeOverride] = createSignal<{
    key: string;
    mode: "preview" | "source";
  } | null>(null);

  const fileKey = createMemo(() => {
    const f = file();
    if (!f) return "";
    return `${f.requestId ?? ""}|${f.path ?? f.name}|${f.highlightLines?.start ?? ""}-${f.highlightLines?.end ?? ""}`;
  });

  const viewMode = createMemo<"preview" | "source">(() => {
    const f = file();
    if (!f) return "preview";
    const key = fileKey();
    const ov = modeOverride();
    if (ov && ov.key === key) return ov.mode;
    return f.highlightLines ? "source" : "preview";
  });

  const setViewMode = (mode: "preview" | "source") => {
    setModeOverride({ key: fileKey(), mode });
  };

  // Own and strictly revoke any Object URL minted from a file's Blob (images, video, audio, SVG).
  const [blobObjectUrl, setBlobObjectUrl] = createSignal<string | undefined>(undefined);
  const [mediaPlayError, setMediaPlayError] = createSignal("");
  let copyResetTimer: ReturnType<typeof setTimeout> | undefined;
  let disposed = false;
  const clearCopyResetTimer = () => {
    if (copyResetTimer !== undefined) {
      clearTimeout(copyResetTimer);
      copyResetTimer = undefined;
    }
  };
  onCleanup(() => {
    disposed = true;
    clearCopyResetTimer();
  });
  createEffect(() => {
    void fileKey();
    setMediaPlayError("");
    clearCopyResetTimer();
  });
  createEffect(() => {
    const f = file();
    if (!f || f.loading || f.loadError || f.dataUrl || f.streamUrl) {
      setBlobObjectUrl(undefined);
      return;
    }
    const kind = inferPreviewKind(f.kind, f.name, f.mediaType || f.mime);
    const needsUrl = kind === "image" || kind === "video" || kind === "audio" || isSvgFile(f);
    if (!needsUrl) {
      setBlobObjectUrl(undefined);
      return;
    }
    let blob = f.blob;
    if (!blob && f.bytes) {
      blob = new Blob([f.bytes as BlobPart], { type: f.mediaType || f.mime || "application/octet-stream" });
    } else if (!blob && isSvgFile(f) && f.text != null) {
      blob = new Blob([f.text], { type: "image/svg+xml" });
    }
    if (!blob || typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
      setBlobObjectUrl(undefined);
      return;
    }
    const url = URL.createObjectURL(blob);
    setBlobObjectUrl(url);
    onCleanup(() => {
      try {
        URL.revokeObjectURL(url);
      } catch {}
    });
  });

  const mediaBlobUrl = createMemo(() => {
    const f = file();
    if (!f || f.loading || f.loadError) return undefined;
    if (f.streamUrl) return f.streamUrl;
    if (f.dataUrl) return f.dataUrl;
    return blobObjectUrl();
  });

  const resolvedKind = createMemo(() => {
    const f = file();
    if (!f) return "text";
    if (isSvgFile(f)) return "image";
    if (f.kind) return f.kind;
    const inferred = inferPreviewKind(undefined, f.name, f.mediaType || f.mime);
    if (inferred === "binary" && f.text != null) return "text";
    return inferred;
  });

  const lang = createMemo(() => {
    const f = file();
    if (!f) return undefined;
    return f.language || languageForPath(f.name);
  });

  const isMarkdown = createMemo(() => {
    const f = file();
    return Boolean(f && isMarkdownFile(f));
  });

  const isSvg = createMemo(() => {
    const f = file();
    return Boolean(f && isSvgFile(f));
  });

  const isExtracting = createMemo(() => file()?.text === "(still extracting...)");
  const isDecodeError = createMemo(() => file()?.text === "(could not decode file)");
  const isStatusState = createMemo(() => isExtracting() || isDecodeError());

  const hasText = createMemo(() => {
    const f = file();
    if (!f || f.loading || f.loadError || isStatusState()) return false;
    return typeof f.text === "string";
  });

  const supportsModeToggle = createMemo(() => {
    const f = file();
    if (!f || f.loading || f.loadError || isStatusState()) return false;
    if (isMarkdown() && typeof f.text === "string") return true;
    if (isSvg() && typeof f.text === "string" && Boolean(mediaBlobUrl())) return true;
    return false;
  });

  const isImageView = createMemo(() => {
    const f = file();
    if (!f || f.loading || f.loadError) return false;
    if (resolvedKind() !== "image") return false;
    if (isSvg() && viewMode() === "source" && typeof f.text === "string") return false;
    return Boolean(mediaBlobUrl());
  });

  const canDownload = createMemo(() => {
    const f = file();
    if (!f || f.loading || f.loadError) return false;
    return (
      Boolean(f.downloadUrl) ||
      f.blob != null ||
      f.bytes != null ||
      f.dataB64 != null ||
      f.text != null ||
      Boolean(f.dataUrl)
    );
  });

  const isModalOpen = createMemo(() => Boolean(file()));

  const lineCount = createMemo(() => {
    const t = file()?.text;
    if (typeof t !== "string" || t.length === 0) return 0;
    const lines = t.split(/\r?\n/);
    if (lines.length > 1 && lines[lines.length - 1] === "") lines.pop();
    return lines.length;
  });

  const openImageFullscreen = () => {
    const f = file();
    if (!f || !m.openLightbox) return;
    let transientUrl: string | undefined;
    let srcUrl = mediaBlobUrl();
    if (f.blob && typeof URL !== "undefined" && typeof URL.createObjectURL === "function") {
      transientUrl = URL.createObjectURL(f.blob);
      srcUrl = transientUrl;
    }
    if (!srcUrl) return;
    m.openLightbox(
      [
        {
          id: `viewer:${f.path || f.name}:${f.requestId || "static"}`,
          title: f.name || "Image",
          path: f.relPath || f.path,
          mime: f.mediaType || f.mime || undefined,
          bytes: f.size ?? f.totalBytes,
          width: f.width,
          height: f.height,
          downloadName: f.name || "image",
          src: () => srcUrl,
        },
      ],
      0,
      transientUrl
        ? {
            onClose: () => {
              try {
                URL.revokeObjectURL(transientUrl!);
              } catch {}
            },
          }
        : undefined,
    );
  };

  return (
    <Modal
      open={isModalOpen()}
      onClose={closePreview}
      title={file()?.name || "File viewer"}
      width="max-w-5xl"
      chromeless
    >
      <Show when={file()}>
        {(f) => {
          const showRelPath = () => {
            const rel = (f().relPath || "").trim();
            return Boolean(rel && rel !== f().name);
          };
          const sizeLabel = () => formatFileSize(f().size ?? f().totalBytes);
          const hlLabel = () => highlightRangeLabel(f().highlightLines);
          const dimsLabel = () =>
            f().width && f().height ? `${f().width}×${f().height}` : "";
          const progressPct = () => {
            const prog = f().loadProgress;
            if (!prog || !prog.totalBytes || prog.totalBytes <= 0) return null;
            return Math.max(0, Math.min(100, Math.round((prog.loadedBytes / prog.totalBytes) * 100)));
          };

          return (
            <div data-file-viewer class="flex flex-col overflow-hidden bg-surface">
              {/* Single Clean Top Bar */}
              <div class="flex items-center justify-between gap-2.5 border-b border-border-subtle bg-surface-subtle/60 px-4 py-2.5 shrink-0">
                <div class="flex items-center gap-2 min-w-0 flex-1">
                  <Iconify
                    icon={iconForPreviewFile(resolvedKind())}
                    size={15}
                    class="shrink-0 text-fg-secondary"
                  />
                  <div class="min-w-0 flex items-baseline gap-2 flex-wrap sm:flex-nowrap">
                    <span class="truncate text-xs sm:text-[13px] font-medium text-fg">
                      {f().name}
                    </span>
                    <Show when={showRelPath()}>
                      <span
                        data-rc-tip={f().path || f().relPath}
                        class="hidden md:inline truncate max-w-64 font-mono text-2xs text-fg-muted"
                      >
                        {f().relPath}
                      </span>
                    </Show>
                  </div>

                  {/* Compact inline metadata */}
                  <div class="hidden sm:flex items-center gap-1.5 shrink-0 text-2xs text-fg-muted tabular-nums ml-1">
                    <span class="rounded-md border border-border-subtle bg-surface px-1.5 py-0.5 font-mono text-fg-secondary">
                      {kindBadgeLabel(f(), resolvedKind(), lang())}
                    </span>
                    <Show when={sizeLabel()}>
                      <span class="text-border-strong" aria-hidden="true">·</span>
                      <span>{sizeLabel()}</span>
                    </Show>
                    <Show when={dimsLabel()}>
                      <span class="text-border-strong" aria-hidden="true">·</span>
                      <span>{dimsLabel()}</span>
                    </Show>
                    <Show when={hasText() && lineCount() > 0}>
                      <span class="text-border-strong" aria-hidden="true">·</span>
                      <span>
                        {lineCount()} {lineCount() === 1 ? "line" : "lines"}
                      </span>
                    </Show>
                    <Show when={hlLabel()}>
                      <span
                        data-highlight-lines-pill
                        class="rounded-md border border-accent/35 bg-accent-subtle px-1.5 py-0.5 font-mono text-accent font-medium"
                      >
                        {hlLabel()}
                      </span>
                    </Show>
                  </div>
                </div>

                {/* Right Controls */}
                <div class="flex items-center gap-1.5 shrink-0">
                  <Show when={supportsModeToggle()}>
                    <div
                      role="group"
                      aria-label="Viewer display mode"
                      data-viewer-mode-toggle
                      class="inline-flex items-center rounded-lg border border-border bg-surface-muted/70 p-0.5"
                    >
                      <button
                        type="button"
                        ref={press}
                        aria-pressed={viewMode() === "preview"}
                        onClick={() => setViewMode("preview")}
                        class={`rounded-md px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
                          viewMode() === "preview"
                            ? "bg-surface text-fg shadow-resting"
                            : "text-fg-muted hover:text-fg"
                        }`}
                      >
                        Preview
                      </button>
                      <button
                        type="button"
                        ref={press}
                        aria-pressed={viewMode() === "source"}
                        onClick={() => setViewMode("source")}
                        class={`rounded-md px-2 py-0.5 text-2xs font-medium transition-colors cursor-pointer ${
                          viewMode() === "source"
                            ? "bg-surface text-fg shadow-resting"
                            : "text-fg-muted hover:text-fg"
                        }`}
                      >
                        Source
                      </button>
                    </div>
                  </Show>

                  <Show when={isImageView() && m.openLightbox}>
                    <button
                      type="button"
                      ref={press}
                      onClick={openImageFullscreen}
                      data-rc-tip="Open fullscreen"
                      aria-label="Open fullscreen"
                      class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                    >
                      <Iconify icon="iconoven:maximize" size={12} />
                      <span class="hidden sm:inline">Fullscreen</span>
                    </button>
                  </Show>

                  <Show when={hasText()}>
                    <button
                      type="button"
                      ref={press}
                      onClick={() => {
                        void copyToClipboard(f().text || "").then((ok) => {
                          if (disposed) return;
                          if (ok) {
                            clearCopyResetTimer();
                            m.setPreviewCopied(true);
                            copyResetTimer = setTimeout(() => {
                              copyResetTimer = undefined;
                              m.setPreviewCopied(false);
                            }, 1500);
                          } else {
                            toast(
                              "Could not copy automatically. Select the text and copy it manually",
                              "err",
                            );
                          }
                        });
                      }}
                      data-rc-tip={m.previewCopied() ? "Copied" : "Copy file content"}
                      aria-label="Copy file content"
                      class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                    >
                      <Iconify
                        icon={m.previewCopied() ? "iconoven:check" : "iconoven:copy"}
                        size={12}
                        class={m.previewCopied() ? "text-success" : ""}
                      />
                      <span class="hidden sm:inline">
                        {m.previewCopied() ? "Copied" : "Copy"}
                      </span>
                    </button>
                  </Show>

                  <Show when={canDownload()}>
                    <button
                      type="button"
                      ref={press}
                      onClick={m.downloadPreviewFile}
                      data-rc-tip="Download file"
                      aria-label="Download file"
                      class="inline-flex h-7 items-center gap-1.5 rounded-lg border border-border bg-surface px-2.5 text-xs font-medium text-fg-secondary hover:bg-surface-muted hover:text-fg transition-colors cursor-pointer"
                    >
                      <Iconify icon="iconoven:download" size={12} />
                      <span class="hidden sm:inline">Download</span>
                    </button>
                  </Show>

                  <button
                    type="button"
                    ref={press}
                    onClick={closePreview}
                    aria-label="Close"
                    data-rc-tip="Close"
                    class="ui-icon-button h-7 w-7 shrink-0 rounded-lg"
                  >
                    <Iconify icon="iconoven:close" size={15} />
                  </button>
                </div>
              </div>

              {/* Spacious Edge-to-Edge Body */}
              <div class="h-[min(78vh,50rem)] min-h-72 overflow-hidden flex flex-col bg-surface">
                <Show
                  when={!f().loading}
                  fallback={
                    <div
                      data-file-viewer-loading
                      class="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
                    >
                      <span class="ui-spinner w-5 h-5 text-accent" aria-hidden="true" />
                      <div class="space-y-1.5 w-full max-w-xs">
                        <p class="text-xs font-medium text-fg">
                          <Show
                            when={f().loadProgress && f().loadProgress!.totalBytes > 0}
                            fallback={`Loading ${f().name}…`}
                          >
                            {`Loading ${formatFileSize(f().loadProgress!.loadedBytes)} / ${formatFileSize(f().loadProgress!.totalBytes)}…`}
                          </Show>
                        </p>
                        <Show when={progressPct() !== null}>
                          <div class="h-1.5 w-full overflow-hidden rounded-full bg-surface-muted">
                            <div
                              class="h-full rounded-full bg-accent transition-[width] duration-150"
                              style={{ width: `${progressPct()}%` }}
                            />
                          </div>
                        </Show>
                      </div>
                      <Btn variant="outline" size="xs" onClick={closePreview}>
                        Cancel
                      </Btn>
                    </div>
                  }
                >
                  <Show
                    when={!f().loadError}
                    fallback={
                      <div
                        data-file-viewer-error
                        class="flex flex-1 flex-col items-center justify-center gap-3 px-6 text-center"
                      >
                        <Iconify
                          icon={
                            /protected|denied|forbidden/i.test(f().loadError || "")
                              ? "iconoven:lock"
                              : "iconoven:alert-circle"
                          }
                          size={24}
                          class="text-danger"
                        />
                        <div class="space-y-1 max-w-md">
                          <p class="text-xs font-medium text-fg">Could not open file</p>
                          <p class="text-xs text-fg-muted leading-relaxed break-words">
                            {f().loadError}
                          </p>
                        </div>
                        <Btn variant="outline" size="xs" onClick={closePreview}>
                          Close
                        </Btn>
                      </div>
                    }
                  >
                    <Show when={f().serverTruncated}>
                      <div
                        data-server-truncated-banner
                        class="flex items-center justify-between gap-2 border-b border-warning/25 bg-warning-subtle/60 px-4 py-1.5 text-2xs text-warning shrink-0"
                      >
                        <span>
                          Preview truncated to first {formatFileSize(f().size)}
                          {f().totalBytes ? ` of ${formatFileSize(f().totalBytes)}` : ""} (viewer
                          limit) — open locally on the host to inspect the full file
                        </span>
                      </div>
                    </Show>

                    <Show
                      when={!isStatusState()}
                      fallback={
                        <div class="flex flex-1 flex-col items-center justify-center gap-2 py-10 px-4 text-center">
                          <Show
                            when={isExtracting()}
                            fallback={
                              <>
                                <Iconify icon="iconoven:file-broken" size={22} class="text-fg-muted" />
                                <p class="text-xs font-medium text-fg">Could not preview this file</p>
                                <p class="text-2xs text-fg-muted">
                                  Download the file to inspect it locally.
                                </p>
                              </>
                            }
                          >
                            <span class="ui-spinner w-4 h-4 text-accent" aria-hidden="true" />
                            <p class="text-xs font-medium text-fg">Extracting file text…</p>
                            <p class="text-2xs text-fg-muted">
                              Preview will be available once extraction finishes.
                            </p>
                          </Show>
                        </div>
                      }
                    >
                      {/* PDF Viewer */}
                      <Show when={resolvedKind() === "pdf"}>
                        <PdfViewer
                          url={f().streamUrl}
                          totalBytes={f().totalBytes ?? f().size}
                          data={f().bytes}
                          blob={f().blob}
                          name={f().name}
                          onDownload={canDownload() ? m.downloadPreviewFile : undefined}
                        />
                      </Show>

                      {/* Image Viewer (including SVG via safe Blob URL in <img>) */}
                      <Show when={isImageView()}>
                        <div class="flex flex-1 min-h-0 items-center justify-center overflow-auto bg-surface-subtle/40 p-6">
                          <img
                            src={mediaBlobUrl()}
                            alt={f().name || "Preview"}
                            onClick={openImageFullscreen}
                            class="max-h-full max-w-full rounded-lg object-contain cursor-zoom-in shadow-resting"
                          />
                        </div>
                      </Show>

                      {/* Video Player (on-demand HTTP Range streaming or local blob fallback) */}
                      <Show when={resolvedKind() === "video"}>
                        <div
                          data-video-viewer
                          class="flex flex-1 min-h-0 flex-col items-center justify-center gap-3 bg-surface-subtle/50 p-4 sm:p-6"
                        >
                          <Show
                            when={!mediaPlayError() ? mediaBlobUrl() : undefined}
                            fallback={
                              <div class="flex flex-col items-center gap-2.5 text-center max-w-sm">
                                <Iconify icon="iconoven:film" size={22} class="text-fg-muted" />
                                <p class="text-xs font-medium text-fg">
                                  {mediaPlayError() || "Video stream unavailable."}
                                </p>
                                <Show when={canDownload()}>
                                  <Btn variant="outline" size="xs" onClick={m.downloadPreviewFile}>
                                    <Iconify icon="iconoven:download" size={12} />
                                    <span>Download video</span>
                                  </Btn>
                                </Show>
                              </div>
                            }
                          >
                            {(src) => (
                              <video
                                controls
                                playsinline
                                preload="metadata"
                                src={src()}
                                onError={() =>
                                  setMediaPlayError(
                                    "This video format could not be played in the browser. Download it to play locally.",
                                  )
                                }
                                class="max-h-full max-w-full rounded-lg outline-none shadow-resting"
                              />
                            )}
                          </Show>
                        </div>
                      </Show>

                      {/* Audio Player (on-demand HTTP Range streaming or local blob fallback) */}
                      <Show when={resolvedKind() === "audio"}>
                        <div
                          data-audio-viewer
                          class="flex flex-1 min-h-0 items-center justify-center bg-surface-subtle/40 p-6"
                        >
                          <div class="flex w-full max-w-md flex-col items-center gap-4 rounded-panel border border-border bg-surface p-6 text-center shadow-resting">
                            <span class="flex h-12 w-12 items-center justify-center rounded-xl border border-border bg-surface-subtle text-accent">
                              <Iconify icon="iconoven:music" size={22} />
                            </span>
                            <div class="space-y-0.5 min-w-0 max-w-full">
                              <p class="truncate text-sm font-medium text-fg">{f().name}</p>
                              <p class="text-2xs text-fg-muted tabular-nums">
                                {[kindBadgeLabel(f(), "audio"), sizeLabel()]
                                  .filter(Boolean)
                                  .join(" · ")}
                              </p>
                            </div>
                            <Show
                              when={!mediaPlayError() ? mediaBlobUrl() : undefined}
                              fallback={
                                <Show when={mediaPlayError()}>
                                  <p class="text-xs text-danger">{mediaPlayError()}</p>
                                </Show>
                              }
                            >
                              {(src) => (
                                <audio
                                  controls
                                  preload="metadata"
                                  src={src()}
                                  onError={() =>
                                    setMediaPlayError(
                                      "This audio format could not be played in the browser.",
                                    )
                                  }
                                  class="w-full"
                                />
                              )}
                            </Show>
                          </div>
                        </div>
                      </Show>

                      {/* Markdown Rendered Preview */}
                      <Show
                        when={
                          isMarkdown() &&
                          viewMode() === "preview" &&
                          typeof f().text === "string"
                        }
                      >
                        <div
                          data-markdown-preview
                          class="flex-1 min-h-0 overflow-y-auto overscroll-contain bg-surface"
                        >
                          <div class="rc-markdown max-w-3xl mx-auto px-6 py-6 sm:px-8 sm:py-7">
                            <StreamingMarkdown
                              streaming={false}
                              active={true}
                              sessionId={f().sessionId || undefined}
                            >
                              {f().text || ""}
                            </StreamingMarkdown>
                          </div>
                        </div>
                      </Show>

                      {/* Code / Text / Markdown Source / SVG Source */}
                      <Show
                        when={
                          (resolvedKind() === "code" ||
                            resolvedKind() === "text" ||
                            (isMarkdown() && viewMode() === "source") ||
                            (isSvg() && viewMode() === "source")) &&
                          typeof f().text === "string"
                        }
                      >
                        <Show
                          when={(f().text || "").length > 0}
                          fallback={
                            <div class="flex flex-1 items-center justify-center text-xs text-fg-muted">
                              This file is empty.
                            </div>
                          }
                        >
                          <CodeBlock
                            text={f().text || ""}
                            language={lang()}
                            showLineNumbers
                            highlightLines={f().highlightLines}
                            wrap={false}
                            maxH="flex-1 min-h-0 h-full"
                          />
                        </Show>
                      </Show>

                      {/* Binary Fallback */}
                      <Show when={resolvedKind() === "binary"}>
                        <div
                          data-binary-viewer
                          class="flex flex-1 flex-col items-center justify-center gap-3.5 px-6 text-center bg-surface-subtle/30"
                        >
                          <span class="flex h-12 w-12 items-center justify-center rounded-xl border border-border bg-surface text-fg-muted">
                            <Iconify icon="iconoven:file" size={22} />
                          </span>
                          <div class="space-y-1 max-w-sm">
                            <p class="truncate text-sm font-medium text-fg">{f().name}</p>
                            <p class="text-2xs text-fg-muted tabular-nums">
                              {[f().mediaType || f().mime, sizeLabel()]
                                .filter(Boolean)
                                .join(" · ")}
                            </p>
                            <p class="pt-1 text-xs text-fg-secondary">
                              Binary files cannot be previewed inline.
                            </p>
                          </div>
                          <Show when={canDownload()}>
                            <Btn size="sm" onClick={m.downloadPreviewFile}>
                              Download file
                            </Btn>
                          </Show>
                        </div>
                      </Show>
                    </Show>
                  </Show>
                </Show>
              </div>
            </div>
          );
        }}
      </Show>
    </Modal>
  );
}
