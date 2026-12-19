import { createEffect, createMemo, createSignal, For, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { press } from "../../../ds/motion/press";
import { CodeBlock, DiffView, stripLinePrefixNotice } from "../CodeBlock";
import { ModalCtx } from "../../ctx";
import type { LightboxItem } from "../../hooks/useImageLightbox";
import { FileIcon } from "../../presentation";
import { sharedBlobUrlCache } from "../../utils/blobUrlCache";
import { languageForPath } from "../../utils/lang";
import { parseEditResults, synthesizeEditSectionsFromArgs } from "../../utils/toolEdits";
import type { FileEditSection } from "../../utils/toolEdits";
import {
  baseNameOf,
  diffStat,
  formatImageBytes,
  formatImageCropBadge,
  formatImageMetaBadge,
  formatImagePdfBadge,
  type ImageReadDetails,
} from "../../transcript";
import type { TranscriptRenderCtx } from "../TranscriptBlocks";
import {
  parsePostEditSnippet,
  parseWriteOverwriteGuard,
  stripChangedOnDiskNotice,
  stripEditSyntaxWarning,
  type ToolPartProps,
} from "./toolUnitModel";

function ImageReadCard(props: {
  ctx: TranscriptRenderCtx;
  info: ImageReadDetails;
  hasResult: boolean;
  active: boolean;
}) {
  const modal = useContext(ModalCtx);
  const filePath = () => props.info.path || "image";
  const fileName = () => baseNameOf(props.info.path) || props.info.path || "image";
  const sessionId = () => props.ctx.activeSessionId?.() || props.ctx.activeSession?.()?.id;
  const casSha = () => props.info.blobSha256;
  const casUrl = () => {
    const sha = casSha();
    return sha ? sharedBlobUrlCache.get(`sha256:${sha}`, sessionId()) : undefined;
  };
  const casLoading = () => {
    const sha = casSha();
    return sha ? sharedBlobUrlCache.isLoading(sha) : false;
  };
  const casError = () => {
    const sha = casSha();
    return sha ? sharedBlobUrlCache.blobError(sha) : undefined;
  };
  const inlineDataUrl = () =>
    props.info.inlineImageData
      ? `data:${props.info.media || "image/png"};base64,${props.info.inlineImageData}`
      : undefined;

  // For reloaded sessions without live preview_data_url, hydrate thumbnail from CAS blob
  createEffect(() => {
    const sha = casSha();
    if (!props.hasResult || props.info.previewDataUrl || !sha || !props.ctx.send) return;
    sharedBlobUrlCache.requestBlob(sha, props.ctx.send, sessionId());
  });

  const thumbUrl = () => casUrl() || props.info.previewDataUrl || inlineDataUrl();
  const canOpenFullscreen = () => Boolean(thumbUrl() || (casSha() && props.ctx.send));
  const pdfBadge = () => formatImagePdfBadge(props.info);
  const cropBadge = () => formatImageCropBadge(props.info.cropRegion);
  const metaBadge = () => formatImageMetaBadge(props.info);

  const openFullscreen = () => {
    const opener = props.ctx.openLightbox ?? modal?.openLightbox;
    if (!opener) return;
    const sha = casSha();
    const sid = sessionId();
    const send = props.ctx.send;
    const item: LightboxItem = {
      id: `read-img:${sha || filePath()}:${props.info.pdfPage || 0}:${cropBadge() || ""}`,
      title: fileName(),
      ...(props.info.path && props.info.path !== fileName() ? { caption: props.info.path } : {}),
      alt: fileName(),
      mime: props.info.media,
      bytes: props.info.bytes,
      width: props.info.width,
      height: props.info.height,
      ...(metaBadge() ? { metaBadge: metaBadge() } : {}),
      downloadName: fileName(),
      src: () =>
        (sha ? sharedBlobUrlCache.get(`sha256:${sha}`, sid) : undefined) ||
        inlineDataUrl() ||
        (!sha || !send || (sha && sharedBlobUrlCache.blobError(sha))
          ? props.info.previewDataUrl
          : undefined),
      ...(props.info.previewDataUrl
        ? { placeholderSrc: () => props.info.previewDataUrl }
        : {}),
      loading: () => (sha ? sharedBlobUrlCache.isLoading(sha) : false),
      error: () =>
        !props.info.previewDataUrl && !inlineDataUrl() && sha
          ? sharedBlobUrlCache.blobError(sha)
          : undefined,
      onEnsure: () => {
        if (sha && send) sharedBlobUrlCache.requestBlob(sha, send, sid);
      },
      onRetry: () => {
        if (sha && send) sharedBlobUrlCache.retryBlob(sha, send, sid);
      },
    };
    opener([item], 0);
  };

  const hasSignificantSavings = () => {
    const b = props.info.bytes;
    const ob = props.info.origBytes;
    return b !== undefined && ob !== undefined && b > 0 && ob > b * 1.15;
  };
  const savedPercent = () => {
    const b = props.info.bytes;
    const ob = props.info.origBytes;
    if (!b || !ob || ob <= b) return 0;
    return Math.min(99, Math.max(1, Math.round((1 - b / ob) * 100)));
  };

  return (
    <div data-tool-image-read class="px-3 py-2.5 min-w-0 max-w-full">
      <Show
        when={props.hasResult}
        fallback={
          <div class="flex items-center gap-2 flex-wrap min-w-0 text-xs">
            <Show when={props.active}>
              <span class="ui-spinner text-accent shrink-0" />
            </Show>
            <FileIcon path={filePath()} size={14} />
            <span
              data-rc-tip={props.info.path || undefined}
              class="font-mono font-medium text-fg truncate min-w-0 max-w-full"
            >
              {fileName()}
            </span>
            <Show when={props.info.formatLabel}>
              <span class="rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary shrink-0">
                {props.info.formatLabel}
              </span>
            </Show>
            <Show when={pdfBadge()}>
              {(badge) => (
                <span class="rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary tabular-nums shrink-0">
                  {badge()}
                </span>
              )}
            </Show>
            <Show when={cropBadge()}>
              {(badge) => (
                <span class="rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary tabular-nums shrink-0">
                  {badge()}
                </span>
              )}
            </Show>
            <span class="text-fg-muted">
              {props.active ? "Inspecting image…" : "Image read did not complete."}
            </span>
          </div>
        }
      >
        <div
          class={
            thumbUrl()
              ? "flex flex-col sm:flex-row sm:items-start gap-3 min-w-0 max-w-full"
              : "flex items-start gap-2.5 min-w-0 max-w-full"
          }
        >
          <Show
            when={thumbUrl()}
            fallback={
              <div
                data-image-icon-tile
                class="pt-0.5 shrink-0 flex items-center justify-center"
              >
                <Show
                  when={casLoading()}
                  fallback={<Iconify icon="lucide:image" size={16} class="text-fg-muted" />}
                >
                  <span class="ui-spinner text-accent shrink-0" />
                </Show>
              </div>
            }
          >
            {(previewUrl) => (
              <div
                data-image-preview
                class="group/imgthumb relative shrink-0 self-start rounded-inner border border-border bg-surface overflow-hidden max-w-full hover:border-border-strong transition-colors"
              >
                <button
                  type="button"
                  ref={press}
                  onClick={openFullscreen}
                  aria-label={`Open ${fileName()} fullscreen`}
                  data-rc-tip="Open fullscreen"
                  class="block max-w-full cursor-zoom-in focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-accent"
                >
                  <img
                    src={previewUrl()}
                    alt={fileName()}
                    loading="lazy"
                    class="max-h-44 max-w-full w-auto object-contain block"
                  />
                  <span
                    aria-hidden="true"
                    class="rc-image-expand-overlay pointer-events-none absolute top-1.5 right-1.5 inline-flex h-7 w-7 items-center justify-center rounded-inner border border-border bg-surface/90 text-fg shadow-raised backdrop-blur-xs opacity-0 group-hover/imgthumb:opacity-100 group-focus-within/imgthumb:opacity-100 transition-opacity"
                  >
                    <Iconify icon="lucide:maximize-2" size={12} />
                  </span>
                </button>
              </div>
            )}
          </Show>

          <div class="min-w-0 flex-1 space-y-1.5">
            <div class="flex items-center justify-between gap-2 min-w-0 flex-wrap">
              <div class="flex items-center gap-1.5 min-w-0">
                <FileIcon path={filePath()} size={14} />
                <span
                  data-rc-tip={props.info.path || undefined}
                  class="font-mono text-xs font-medium text-fg truncate min-w-0"
                >
                  {fileName()}
                </span>
              </div>
              <Show when={canOpenFullscreen()}>
                <button
                  type="button"
                  ref={press}
                  data-image-open-fullscreen
                  onClick={openFullscreen}
                  data-rc-tip="Open fullscreen viewer"
                  class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface px-2 py-0.5 text-2xs font-medium text-fg-secondary hover:border-border-strong hover:bg-surface-muted hover:text-fg transition-colors shrink-0 cursor-pointer"
                >
                  <Iconify icon="lucide:maximize-2" size={11} class="shrink-0" />
                  <span>Open fullscreen</span>
                </button>
              </Show>
            </div>

            <div class="flex flex-wrap items-center gap-1.5 min-w-0">
              <span
                data-image-format-badge
                class={`inline-flex items-center rounded-xs border px-1.5 py-0.5 font-mono text-2xs font-medium shrink-0 ${
                  props.info.converted
                    ? "border-border-subtle bg-accent-subtle text-accent"
                    : "border-border bg-surface text-fg-secondary"
                }`}
              >
                {props.info.converted && props.info.origFormatLabel
                  ? `${props.info.origFormatLabel} → ${props.info.formatLabel}`
                  : props.info.formatLabel}
              </span>

              <Show when={pdfBadge()}>
                {(badge) => (
                  <span
                    data-image-pdf-badge
                    class="inline-flex items-center rounded-xs border border-border-subtle bg-info-subtle px-1.5 py-0.5 font-mono text-2xs font-medium text-info tabular-nums shrink-0"
                  >
                    {badge()}
                  </span>
                )}
              </Show>

              <Show when={cropBadge()}>
                {(badge) => (
                  <span
                    data-image-crop-badge
                    class="inline-flex items-center gap-1 rounded-xs border border-border-subtle bg-accent-subtle px-1.5 py-0.5 font-mono text-2xs font-medium text-accent tabular-nums shrink-0"
                  >
                    <Iconify icon="lucide:crop" size={10} class="shrink-0" />
                    <span>{badge()}</span>
                  </span>
                )}
              </Show>

              <Show when={props.info.width && props.info.height}>
                <span
                  data-image-dimensions-pill
                  class="inline-flex items-center rounded-xs border border-border bg-surface px-1.5 py-0.5 font-mono text-2xs text-fg-secondary tabular-nums shrink-0"
                >
                  {props.info.resized && props.info.origWidth && props.info.origHeight
                    ? `${props.info.origWidth}×${props.info.origHeight} → ${props.info.width}×${props.info.height} px`
                    : `${props.info.width}×${props.info.height} px`}
                </span>
              </Show>

              <Show when={props.info.bytes && props.info.bytes > 0}>
                <span
                  data-image-wire-size-pill
                  class="inline-flex items-center gap-1 rounded-xs border border-border bg-surface px-1.5 py-0.5 font-mono text-2xs text-fg-secondary tabular-nums shrink-0"
                >
                  <span>
                    {hasSignificantSavings()
                      ? `${formatImageBytes(props.info.origBytes!)} → ${formatImageBytes(props.info.bytes!)}`
                      : formatImageBytes(props.info.bytes!)}
                  </span>
                </span>
              </Show>

              <Show when={hasSignificantSavings() && savedPercent() > 0}>
                <span
                  data-image-savings-badge
                  class="inline-flex items-center rounded-xs border border-border-subtle bg-success-subtle px-1.5 py-0.5 font-mono text-2xs font-medium text-success tabular-nums shrink-0"
                >
                  -{savedPercent()}%
                </span>
              </Show>
            </div>

            <Show when={casError() && !thumbUrl()}>
              <div class="text-2xs text-fg-muted">{casError()}</div>
            </Show>

            <Show when={props.info.hints.length > 0}>
              <div class="space-y-0.5 pt-0.5">
                <For each={props.info.hints}>
                  {(hint) => (
                    <div class="text-2xs text-fg-muted leading-snug whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                      {hint}
                    </div>
                  )}
                </For>
              </div>
            </Show>
          </div>
        </div>
      </Show>
    </div>
  );
}

function FileEditCard(props: { sec: FileEditSection; scrollKey?: string; hideHeader?: boolean }) {
  const [open, setOpen] = createSignal(true);
  const stat = () => diffStat(props.sec.diff);
  const effectiveOpen = () => (props.hideHeader ? true : open());

  return (
    <div data-edit-file={props.sec.file || undefined} class="border-b border-border-subtle last:border-b-0">
      <Show when={!props.hideHeader}>
        <button
          type="button"
          ref={press}
          aria-expanded={open()}
          onClick={() => setOpen(!open())}
          class="group/file w-full flex items-center justify-between gap-2 px-3 py-1.5 bg-surface-subtle hover:bg-surface-muted/60 text-xs text-left cursor-pointer transition-colors"
        >
          <div class="flex items-center gap-2 min-w-0 flex-1">
            <Iconify
              icon="lucide:chevron-right"
              size={12}
              class={`shrink-0 text-fg-muted transition-transform duration-150 ${open() ? "rotate-90" : ""}`}
            />
            <FileIcon path={props.sec.file} size={14} />
            <span class="font-mono font-medium text-fg truncate">{props.sec.file || "edit"}</span>
            <Show when={props.sec.status === "error"}>
              <span class="text-2xs px-1.5 py-0.5 rounded-xs bg-danger-subtle text-danger font-mono shrink-0">
                failed
              </span>
            </Show>
            <Show when={props.sec.status === "dry_run"}>
              <span class="text-2xs px-1.5 py-0.5 rounded-xs bg-warning-subtle text-warning font-mono shrink-0">
                preview
              </span>
            </Show>
            <Show when={stat().add > 0 || stat().del > 0}>
              <span class="font-mono text-2xs shrink-0 tabular-nums ml-auto">
                <Show when={stat().add > 0}>
                  <span class="text-success">+{stat().add}</span>
                </Show>
                <Show when={stat().add > 0 && stat().del > 0}>
                  <span class="text-fg-muted"> </span>
                </Show>
                <Show when={stat().del > 0}>
                  <span class="text-danger">-{stat().del}</span>
                </Show>
              </span>
            </Show>
            <Show when={props.sec.matches !== undefined && stat().add === 0 && stat().del === 0}>
              <span class="text-2xs px-1.5 py-0.5 rounded-xs bg-surface-muted text-fg-secondary font-mono shrink-0 ml-auto">
                {props.sec.matches} {props.sec.matches === 1 ? "match" : "matches"}
              </span>
            </Show>
          </div>
        </button>
      </Show>
      <Show when={effectiveOpen()}>
        <Show when={props.sec.error}>
          <div class={`px-3 py-2 text-xs text-danger font-mono bg-danger-subtle whitespace-pre-wrap ${props.hideHeader ? "" : "border-t border-border-subtle"}`}>
            {props.sec.error}
          </div>
        </Show>
        <Show when={props.sec.diff}>
          <div class={props.hideHeader && !props.sec.error ? "" : "border-t border-border-subtle"}>
            <DiffView text={props.sec.diff} max={60} name={props.sec.file} scrollKey={props.scrollKey} embedded />
          </div>
        </Show>
      </Show>
    </div>
  );
}

export function ToolEditBodies(props: ToolPartProps) {
  const defaultPath = () => {
    const a = props.m.args();
    if (a.path) return String(a.path);
    if (a.file) return String(a.file);
    if (props.m.mergedEnv()?.path) return String(props.m.mergedEnv()!.path);
    if (Array.isArray(a.edits) && a.edits.length === 1) {
      return String(a.edits[0]?.path || a.edits[0]?.file || "");
    }
    return "";
  };

  const isDryRun = () =>
    Boolean(
      props.u.result?.toolDetails?.dry_run === true ||
        props.m.args().dry_run === true ||
        props.m.mergedEnv()?.dry_run === "true",
    );

  const postEditSnippet = createMemo(() => {
    const n = props.m.name();
    if ((n !== "edit" && n !== "patch") || !props.u.result || props.u.result.isError) return null;
    const d: any = props.u.result.toolDetails;
    if (d?.display || d?.diff) return null;
    return parsePostEditSnippet(props.m.output() || "");
  });

  const sections = createMemo<FileEditSection[]>(() => {
    const n = props.m.name();
    if (n !== "edit" && n !== "patch") return [];
    if (postEditSnippet()) return [];
    const d: any = props.u.result?.toolDetails;
    const res = stripEditSyntaxWarning(String(d?.display ?? d?.diff ?? props.m.output() ?? ""));
    const parsed = parseEditResults(res, defaultPath());
    if (parsed.length > 0) {
      if (props.u.result?.isError) {
        return parsed.map((sec) =>
          sec.status === "error"
            ? sec
            : {
                ...sec,
                status: "error",
                error: sec.error || sec.diff || "Failed to apply edit.",
                diff: sec.error ? sec.diff : "",
              },
        );
      }
      return parsed;
    }
    if (props.u.result?.isError) {
      const errMsg =
        res.trim() ||
        String(props.m.mergedEnv()?.error || "").trim() ||
        "Failed to apply edit.";
      return [
        {
          file: defaultPath() || (n === "patch" ? "patch" : "edit"),
          status: "error",
          error: errMsg,
          diff: "",
        },
      ];
    }
    // Persisted WAL (`<tool_result type="ok" info="..." path="..." edits="1"></tool_result>`)
    // omits transient `toolDetails.display` and has an empty body: synthesize the diff
    // directly from the tool arguments so reload preserves the file edit card + hunks.
    const synth = synthesizeEditSectionsFromArgs(
      props.m.args(),
      defaultPath(),
      isDryRun() ? "dry_run" : "applied",
    );
    if (synth.length > 0 && props.u.result) {
      const envEdits = Number(props.m.mergedEnv()?.edits);
      if (synth.length === 1 && Number.isFinite(envEdits) && envEdits > 0 && synth[0].matches === undefined) {
        synth[0] = { ...synth[0], matches: envEdits };
      }
    }
    return synth;
  });

  const readText = createMemo(() => {
    if (props.m.name() !== "read" || props.u.result?.isError) return "";
    const raw = String((props.u.result?.toolDetails?.display ?? props.m.output()) || props.m.prog() || "");
    return stripChangedOnDiskNotice(stripLinePrefixNotice(raw)).text;
  });

  const writeOverwriteGuard = createMemo(() => {
    if (props.m.name() !== "write" || !props.u.result?.isError) return null;
    const rawErr = stripLinePrefixNotice(props.m.output() || "").trim() || String(props.m.mergedEnv()?.error || "");
    return parseWriteOverwriteGuard(rawErr);
  });

  const writeText = createMemo(() => {
    if (props.m.name() !== "write" || props.u.result?.isError) return "";
    // Prefer details.display or the written args.content — never fall back to
    // props.m.output(), which carries LLM-only confirmation/compacted-advisory text.
    const raw = String(
      props.u.result?.toolDetails?.display ??
        props.m.args().content ??
        props.m.prog() ??
        "",
    );
    return stripLinePrefixNotice(raw);
  });

  return (
    <>
      <Show when={props.m.name() === "edit" || props.m.name() === "patch"}>
        <Show when={isDryRun()}>
          <div class="px-3 py-1.5 bg-surface-subtle border-b border-border-subtle">
            <span class="inline-flex items-center gap-1.5 rounded-inner border border-border-subtle bg-warning-subtle px-2 py-0.5 text-2xs text-warning">
              <Iconify icon="lucide:eye" size={12} /> Dry run · no files written
            </span>
          </div>
        </Show>
        <Show
          when={Boolean(props.u.result)}
          fallback={
            <>
              <div class="px-3 py-2 text-2xs text-fg-muted">
                {props.active
                  ? isDryRun()
                    ? "Previewing edit…"
                    : "Applying edit…"
                  : isDryRun()
                    ? "Edit preview did not complete."
                    : "Edit did not complete."}
              </div>
              <Show when={sections().length > 0}>
                <div class="border-t border-border-subtle">
                  <For each={sections()}>
                    {(sec) => (
                      <FileEditCard
                        sec={sec}
                        scrollKey={`${props.m.key()}:${sec.file}`}
                        hideHeader={sections().length === 1 && Boolean(sec.diff || sec.error)}
                      />
                    )}
                  </For>
                </div>
              </Show>
            </>
          }
        >
          <Show
            when={sections().length > 0}
            fallback={
              <Show
                when={postEditSnippet()}
                fallback={
                  <div class="px-3 py-2 text-2xs text-fg-muted">
                    {String(props.m.mergedEnv()?.info || "No changes.")}
                  </div>
                }
              >
                {(snip) => (
                  <div data-edit-post-snippet data-start-line={snip().startLine}>
                    <CodeBlock
                      embedded
                      numbered
                      follow={() => props.m.open() && props.running}
                      text={snip().text}
                      language={languageForPath(defaultPath())}
                      wrap={false}
                      scrollKey={props.m.key()}
                    />
                    <Show when={snip().truncatedNote}>
                      {(note) => (
                        <div class="border-t border-border-subtle px-3 py-1 text-2xs text-fg-muted">
                          {note()}
                        </div>
                      )}
                    </Show>
                  </div>
                )}
              </Show>
            }
          >
            <For each={sections()}>
              {(sec) => (
                <FileEditCard
                  sec={sec}
                  scrollKey={`${props.m.key()}:${sec.file}`}
                  hideHeader={sections().length === 1 && Boolean(sec.diff || sec.error)}
                />
              )}
            </For>
          </Show>
        </Show>
        <Show when={props.m.syntaxWarning()}>
          {(warn) => (
            <div
              data-edit-syntax-warning
              class="border-t border-border-subtle bg-warning-subtle/70 px-3 py-1.5 flex items-start gap-2 text-xs text-warning"
            >
              <Iconify icon="lucide:alert-triangle" size={13} class="shrink-0 mt-0.5" />
              <div class="min-w-0 flex-1 [overflow-wrap:anywhere] break-words">
                <span class="font-medium">Syntax warning</span>
                <Show when={warn().line}>
                  <span class="ml-1.5 font-mono text-2xs tabular-nums">L{warn().line}</span>
                </Show>
                <span class="ml-1.5 font-mono text-2xs">{warn().message}</span>
              </div>
            </div>
          )}
        </Show>
      </Show>

      <Show when={props.m.name() === "read"}>
        <Show
          when={!props.u.result?.isError}
          fallback={
            <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
              {stripLinePrefixNotice(props.m.output() || "").trim() ||
                String(props.m.mergedEnv()?.error || "Failed to read file.")}
            </div>
          }
        >
          <Show
            when={props.m.imageReadDetails()}
            fallback={
              <Show
                when={props.m.readDedupInfo()}
                fallback={
                  <>
                    <Show when={props.m.changedOnDisk()}>
                      <div
                        data-read-changed-on-disk
                        class="border-b border-border-subtle bg-surface-subtle px-3 py-1.5 flex items-center gap-1.5 text-2xs text-info"
                      >
                        <Iconify icon="lucide:refresh-cw" size={11} class="shrink-0" />
                        <span>File changed on disk since last read</span>
                      </div>
                    </Show>
                    <Show
                      when={readText().trim().length > 0}
                      fallback={
                        <div class="px-3 py-2 text-2xs text-fg-muted">
                          {!props.u.result
                            ? props.active
                              ? "Reading file…"
                              : "File read did not complete."
                            : "Empty file (0 bytes)."}
                        </div>
                      }
                    >
                      <CodeBlock
                        embedded
                        numbered
                        follow={() => props.m.open() && props.running}
                        text={readText()}
                        language={languageForPath(String(props.m.args().path || ""))}
                        wrap={false}
                        scrollKey={props.m.key()}
                      />
                    </Show>
                  </>
                }
              >
                {(dedup) => (
                  <div
                    data-read-dedup
                    class="px-3 py-2 flex items-center justify-between gap-2 flex-wrap text-xs text-fg-secondary"
                  >
                    <div class="flex items-center gap-1.5 min-w-0">
                      <Iconify icon="lucide:check-circle-2" size={13} class="shrink-0 text-success" />
                      <span class="truncate tabular-nums">
                        {dedup().startLine && dedup().endLine
                          ? `Already read lines ${dedup().startLine}–${dedup().endLine} (unchanged)`
                          : "Already read (unchanged)"}
                      </span>
                    </div>
                    <Show when={dedup().sha256}>
                      {(sha) => (
                        <span
                          data-read-dedup-sha
                          class="ml-auto shrink-0 rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-muted tabular-nums"
                        >
                          {sha().slice(0, 8)}
                        </span>
                      )}
                    </Show>
                  </div>
                )}
              </Show>
            }
          >
            {(info) => (
              <ImageReadCard
                ctx={props.ctx}
                info={info()}
                hasResult={Boolean(props.u.result)}
                active={props.active}
              />
            )}
          </Show>
        </Show>
      </Show>

      <Show when={props.m.name() === "write"}>
        <Show
          when={!props.u.result?.isError}
          fallback={
            <Show
              when={writeOverwriteGuard()}
              fallback={
                <div class="px-3 py-2 text-xs text-danger bg-danger-subtle font-mono whitespace-pre-wrap [overflow-wrap:anywhere] break-words">
                  {stripLinePrefixNotice(props.m.output() || "").trim() ||
                    String(props.m.mergedEnv()?.error || "Failed to write file.")}
                </div>
              }
            >
              {(guard) => (
                <div
                  data-write-overwrite-guard
                  class="px-3 py-2 bg-warning-subtle/70 text-xs flex items-start gap-2 min-w-0"
                >
                  <Iconify icon="lucide:shield-alert" size={14} class="shrink-0 text-warning mt-0.5" />
                  <div class="min-w-0 flex-1 space-y-1">
                    <div class="flex items-center gap-1.5 flex-wrap min-w-0">
                      <span class="font-medium text-fg">
                        Protected existing file (not yet read in this session)
                      </span>
                      <Show when={guard().bytes !== undefined && guard().bytes! > 0}>
                        <span
                          data-write-overwrite-size
                          class="rounded-xs border border-border bg-surface px-1.5 py-px font-mono text-2xs text-fg-secondary tabular-nums shrink-0"
                        >
                          {formatImageBytes(guard().bytes)}
                        </span>
                      </Show>
                    </div>
                    <div class="flex items-center gap-1.5 min-w-0 text-2xs text-fg-secondary">
                      <FileIcon path={guard().path} size={12} />
                      <span class="font-mono truncate">{guard().path}</span>
                    </div>
                    <p class="text-2xs text-fg-muted leading-snug">
                      Call read first to inspect its contents, use edit for targeted changes, or pass overwrite: true.
                    </p>
                  </div>
                </div>
              )}
            </Show>
          }
        >
          <Show
            when={writeText().trim().length > 0}
            fallback={
              <div class="px-3 py-2 text-2xs text-fg-muted">
                {!props.u.result
                  ? props.active
                    ? "Writing file…"
                    : "File write did not complete."
                  : String(props.m.mergedEnv()?.info || "Wrote empty file (0 bytes).")}
              </div>
            }
          >
            <CodeBlock
              embedded
              numbered
              follow={() => props.m.open() && props.running}
              text={writeText()}
              language={languageForPath(String(props.m.args().path || ""))}
              wrap={false}
              scrollKey={props.m.key()}
            />
          </Show>
        </Show>
      </Show>

      <Show when={props.m.name() === "run_code" || props.m.name() === "exec_script" || props.m.name() === "python"}>
        {(() => {
          const isLegacyPy = () => {
            const a = props.m.args();
            const leg = typeof a.legacy_lang === "string" ? a.legacy_lang.trim().toLowerCase() : "";
            return (
              props.m.name() === "python" ||
              leg === "python" ||
              leg === "python3" ||
              (!String(a.code || "").trim() && Boolean(String(a.script || "").trim()))
            );
          };
          const scriptSource = () => {
            const code = String(props.m.args().code || "");
            if (code.trim()) return code;
            return [
              String(props.m.args().script || ""),
              ...(Array.isArray(props.m.args().args) ? props.m.args().args.map(String) : []),
            ]
              .filter(Boolean)
              .join(" ")
              .trim();
          };
          const execError = () =>
            String(props.m.mergedEnv()?.error || (props.u.result?.toolDetails as any)?.env?.error || "");
          const execOut = () =>
            props.m.isDetachedBg()
              ? props.m.bgDisplayOutput()
              : props.m.output() || props.m.prog() || execError();
          const detachedFallback = () => {
            const job = props.m.bgJob();
            if (!job || job.status === "running") return "Running in background…";
            if (job.status === "cancelled") return "Canceled in background (no output).";
            if (job.status === "error") {
              return typeof job.exitCode === "number"
                ? `Failed in background with exit code ${job.exitCode} (no output).`
                : "Failed in background (no output).";
            }
            return "Completed in background (no output).";
          };
          return (
            <>
              <Show when={props.m.ptcInfo()}>
                {(ptc) => (
                  <div
                    data-run-code-ptc-bar
                    class="bg-surface-subtle border-b border-border-subtle px-3 py-1.5 flex items-center justify-between gap-2 flex-wrap text-2xs"
                  >
                    <div class="flex items-center gap-1.5 min-w-0">
                      <Iconify icon="lucide:shield-check" size={12} class="shrink-0 text-info" />
                      <span class="font-medium text-fg-secondary">
                        {ptc().isPtc ? "QuickJS sandbox" : "Read-only sandbox"}
                      </span>
                      <span class="rounded-xs border border-border-subtle bg-info-subtle px-1.5 py-px font-mono text-2xs text-info">
                        read-only
                      </span>
                    </div>
                    <Show when={(ptc().toolCalls ?? 0) > 0}>
                      <span
                        data-run-code-ptc-calls
                        class="font-mono text-2xs text-fg-muted tabular-nums ml-auto shrink-0"
                      >
                        {ptc().toolCalls} {ptc().toolCalls === 1 ? "tool call" : "tool calls"}
                      </span>
                    </Show>
                  </div>
                )}
              </Show>
              <Show when={scriptSource().length > 0}>
                <div class="border-b border-border-subtle bg-surface">
                  <CodeBlock
                    embedded
                    follow={() => props.m.open() && props.running}
                    text={scriptSource()}
                    language={isLegacyPy() ? "python" : "javascript"}
                    wrap={false}
                    maxH="max-h-40"
                    scrollKey={`${props.m.key()}:code`}
                  />
                </div>
              </Show>
              <Show
                when={execOut().trim().length > 0}
                fallback={
                  <div class={`px-3 py-2 text-2xs ${props.u.result?.isError ? "text-danger font-mono" : "text-fg-muted"}`}>
                    {props.m.isDetachedBg()
                      ? detachedFallback()
                      : !props.u.result
                        ? props.active
                          ? isLegacyPy()
                            ? "Running Python…"
                            : "Running JavaScript…"
                          : "Script execution did not complete."
                        : props.u.result.isError
                          ? "Script failed with no output."
                          : "No output."}
                  </div>
                }
              >
                <CodeBlock
                  embedded
                  follow={() => props.m.open() && (props.running || props.m.bgRunning())}
                  text={execOut()}
                  language={undefined}
                  plain
                  wrap={false}
                  scrollKey={`${props.m.key()}:out`}
                />
              </Show>
            </>
          );
        })()}
      </Show>
    </>
  );
}
