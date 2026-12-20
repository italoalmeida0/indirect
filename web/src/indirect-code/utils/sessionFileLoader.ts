import type {
  DaemonCommand,
  SessionFileChunkEvent,
  SessionFileDataEvent,
  SessionFileKind,
} from "../daemon-protocol";
import type { PreviewFile } from "../types";
import { base64ToBytes } from "./blobUrlCache";
import { languageForPath } from "./lang";

export interface SessionFileOpenRequest {
  path: string;
  name?: string;
  relPath?: string;
  sessionId?: string;
  projectId?: string;
  highlightLines?: { start: number; end: number };
  kindHint?: SessionFileKind;
  sizeHint?: number;
  modTimeMsHint?: number;
}

export interface SessionFileLoaderOptions {
  send: (cmd: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  onUpdate: (file: PreviewFile) => void;
  onDirectory?: (req: SessionFileOpenRequest) => void;
  timeoutMs?: number;
}

interface ChunkMeta {
  name: string;
  path: string;
  relPath?: string;
  ext?: string;
  kind: SessionFileKind;
  mediaType: string;
  size?: number;
  totalBytes?: number;
  streamBytes?: number;
  modTimeMs?: number;
  width?: number;
  height?: number;
  truncated?: boolean;
  encoding?: "base64" | "utf8-base64";
  totalChunks: number;
}

interface ActiveFileRead {
  requestId: string;
  req: SessionFileOpenRequest;
  timer: ReturnType<typeof setTimeout>;
  chunkMeta?: ChunkMeta;
  chunks: Map<number, Uint8Array>;
  receivedBytes: number;
  lastProgressEmitAt: number;
}

const DEFAULT_TIMEOUT_MS = 30_000;
const PROGRESS_EMIT_INTERVAL_MS = 80;

export function basenameOfPath(rawPath: string): string {
  const clean = (rawPath || "").replace(/[\\/]+$/, "");
  if (!clean) return "file";
  const parts = clean.split(/[\\/]/);
  return parts[parts.length - 1] || clean;
}

export function inferPreviewKind(
  kind?: string,
  name?: string,
  mediaType?: string,
): SessionFileKind {
  if (
    kind === "markdown" ||
    kind === "code" ||
    kind === "text" ||
    kind === "image" ||
    kind === "pdf" ||
    kind === "video" ||
    kind === "audio" ||
    kind === "binary"
  ) {
    return kind;
  }
  const mime = (mediaType || "").trim().toLowerCase();
  const base = (name || "").trim().toLowerCase();
  if (mime === "application/pdf" || base.endsWith(".pdf")) return "pdf";
  if (mime.startsWith("image/") || /\.(?:png|jpe?g|webp|gif|bmp|svg|ico|avif)$/.test(base)) {
    return "image";
  }
  if (mime.startsWith("video/") || /\.(?:mp4|webm|mov|mkv|m4v|ogv)$/.test(base)) {
    return "video";
  }
  if (mime.startsWith("audio/") || /\.(?:mp3|wav|ogg|flac|aac|m4a|opus)$/.test(base)) {
    return "audio";
  }
  if (mime === "text/markdown" || /\.(?:md|mdx|markdown)$/.test(base)) {
    return "markdown";
  }
  const lang = languageForPath(name);
  if (lang && lang !== "plaintext" && lang !== "markdown") return "code";
  if (mime.startsWith("text/") || mime === "application/json" || mime === "application/xml") {
    return "text";
  }
  return "binary";
}

function isSvgFile(name?: string, mediaType?: string): boolean {
  const mime = (mediaType || "").trim().toLowerCase();
  if (mime === "image/svg+xml") return true;
  return (name || "").trim().toLowerCase().endsWith(".svg");
}

function isTextKind(kind: SessionFileKind): boolean {
  return kind === "text" || kind === "code" || kind === "markdown";
}

function concatChunks(chunks: Map<number, Uint8Array>, totalChunks: number): Uint8Array {
  const orderedIndices = Array.from(chunks.keys()).sort((a, b) => a - b);
  const limit = totalChunks > 0 ? Math.max(totalChunks, orderedIndices.length) : orderedIndices.length;
  let totalLen = 0;
  const ordered: Uint8Array[] = [];
  for (const idx of orderedIndices) {
    if (idx < 0 || (totalChunks > 0 && idx >= limit)) continue;
    const part = chunks.get(idx);
    if (!part) continue;
    ordered.push(part);
    totalLen += part.byteLength;
  }
  const merged = new Uint8Array(totalLen);
  let offset = 0;
  for (const part of ordered) {
    merged.set(part, offset);
    offset += part.byteLength;
  }
  return merged;
}

/**
 * Manages in-flight daemon `get_session_file` requests with single-frame and
 * multi-chunk (`session_file_chunk`) reassembly, live progress updates, clean
 * cancellation (`cancel_file_read`), and inactivity timeouts.
 */
export function createSessionFileLoader(opts: SessionFileLoaderOptions) {
  const timeoutMs = opts.timeoutMs ?? DEFAULT_TIMEOUT_MS;
  let active: ActiveFileRead | null = null;

  function armTimeout(entry: ActiveFileRead) {
    clearTimeout(entry.timer);
    entry.timer = setTimeout(() => {
      if (active?.requestId !== entry.requestId) return;
      active = null;
      emitError(entry.req, entry.requestId, "Timed out loading file from host.");
    }, timeoutMs);
  }

  function emitError(req: SessionFileOpenRequest, requestId: string, message: string) {
    const name = req.name || basenameOfPath(req.path);
    opts.onUpdate({
      name,
      mime: "application/octet-stream",
      kind: req.kindHint ?? inferPreviewKind(undefined, name),
      path: req.path,
      relPath: req.relPath,
      highlightLines: req.highlightLines,
      sessionId: req.sessionId,
      size: req.sizeHint,
      modTimeMs: req.modTimeMsHint,
      loading: false,
      loadError: message,
      requestId,
    });
  }

  function cancelActive(sendCancel = true) {
    const cur = active;
    if (!cur) return;
    active = null;
    clearTimeout(cur.timer);
    if (sendCancel && opts.isOpen()) {
      opts.send({ type: "cancel_file_read", requestId: cur.requestId });
    }
  }

  function openFile(req: SessionFileOpenRequest): string {
    cancelActive(true);
    const requestId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `file_${Date.now()}_${Math.random().toString(36).slice(2)}`;
    const name = req.name || basenameOfPath(req.path);
    const kind = req.kindHint ?? inferPreviewKind(undefined, name);

    if (!opts.isOpen() || !opts.isHostOnline()) {
      emitError(req, requestId, "Host is offline. Reconnect to view this file.");
      return requestId;
    }

    opts.onUpdate({
      name,
      mime: "application/octet-stream",
      kind,
      path: req.path,
      relPath: req.relPath,
      highlightLines: req.highlightLines,
      sessionId: req.sessionId,
      size: req.sizeHint,
      modTimeMs: req.modTimeMsHint,
      loading: true,
      requestId,
    });

    const entry: ActiveFileRead = {
      requestId,
      req,
      timer: setTimeout(() => {}, 0),
      chunks: new Map(),
      receivedBytes: 0,
      lastProgressEmitAt: 0,
    };
    active = entry;
    armTimeout(entry);

    opts.send({
      type: "get_session_file",
      requestId,
      path: req.path,
      ...(req.sessionId ? { sessionId: req.sessionId } : {}),
      ...(req.projectId ? { projectId: req.projectId } : {}),
    });

    return requestId;
  }

  function finalizePayload(
    req: SessionFileOpenRequest,
    requestId: string,
    meta: ChunkMeta,
    optsPayload: { text?: string; bytes?: Uint8Array },
  ) {
    const name = meta.name || req.name || basenameOfPath(meta.path || req.path);
    const kind = meta.kind;
    const mediaType = meta.mediaType || "application/octet-stream";
    const svg = isSvgFile(name, mediaType);

    let text = optsPayload.text;
    let bytes = optsPayload.bytes;

    if (text == null && bytes && (meta.encoding === "utf8-base64" || isTextKind(kind) || svg)) {
      text = new TextDecoder("utf-8", { fatal: false }).decode(bytes);
    }

    if (!bytes && text != null && svg) {
      bytes = new TextEncoder().encode(text);
    }

    const blob =
      bytes != null
        ? new Blob([bytes as BlobPart], { type: mediaType })
        : text != null
          ? new Blob([text], { type: mediaType || "text/plain;charset=utf-8" })
          : undefined;

    opts.onUpdate({
      name,
      mime: mediaType,
      mediaType,
      kind,
      path: meta.path || req.path,
      relPath: meta.relPath ?? req.relPath,
      highlightLines: req.highlightLines,
      sessionId: req.sessionId,
      modTimeMs: meta.modTimeMs ?? req.modTimeMsHint,
      width: meta.width,
      height: meta.height,
      size: meta.size ?? bytes?.byteLength ?? (text != null ? new TextEncoder().encode(text).byteLength : req.sizeHint),
      totalBytes: meta.totalBytes ?? meta.size ?? bytes?.byteLength,
      serverTruncated: Boolean(meta.truncated),
      text,
      bytes,
      blob,
      language: languageForPath(name),
      loading: false,
      requestId,
    });
  }

  function noteFileData(msg: SessionFileDataEvent): boolean {
    const cur = active;
    if (!cur || !msg.requestId || msg.requestId !== cur.requestId) return false;

    const isDirResponse =
      msg.kind === "directory" ||
      msg.isDir === true ||
      (Boolean(opts.onDirectory) &&
        typeof msg.error === "string" &&
        msg.error.toLowerCase().includes("is a directory"));
    if (isDirResponse) {
      clearTimeout(cur.timer);
      active = null;
      if (opts.onDirectory) {
        opts.onDirectory({
          ...cur.req,
          path: msg.path || msg.relPath || cur.req.path,
          ...(msg.relPath ? { relPath: msg.relPath } : {}),
        });
      } else {
        emitError(cur.req, cur.requestId, msg.error || "Path is a directory.");
      }
      return true;
    }

    if (msg.error) {
      clearTimeout(cur.timer);
      active = null;
      emitError(cur.req, cur.requestId, msg.error);
      return true;
    }

    const name = msg.name || cur.req.name || basenameOfPath(msg.path || cur.req.path);
    const kind = inferPreviewKind(msg.kind, name, msg.mediaType);
    const mediaType =
      msg.mediaType ||
      (kind === "pdf"
        ? "application/pdf"
        : kind === "markdown"
          ? "text/markdown"
          : isTextKind(kind)
            ? "text/plain"
            : "application/octet-stream");

    const meta: ChunkMeta = {
      name,
      path: msg.path || cur.req.path,
      relPath: msg.relPath ?? cur.req.relPath,
      ext: msg.ext,
      kind,
      mediaType,
      size: msg.size,
      totalBytes: msg.totalBytes ?? msg.size,
      streamBytes: msg.streamBytes ?? msg.size ?? msg.totalBytes,
      modTimeMs: msg.modTimeMs,
      width: msg.width,
      height: msg.height,
      truncated: msg.truncated,
      encoding: msg.encoding,
      totalChunks: Math.max(0, Math.floor(msg.totalChunks ?? 0)),
    };

    if (msg.chunked) {
      cur.chunkMeta = meta;
      if (meta.totalChunks === 0) {
        clearTimeout(cur.timer);
        active = null;
        finalizePayload(cur.req, cur.requestId, meta, { bytes: new Uint8Array(0) });
        return true;
      }
      armTimeout(cur);
      opts.onUpdate({
        name: meta.name,
        mime: meta.mediaType,
        mediaType: meta.mediaType,
        kind: meta.kind,
        path: meta.path,
        relPath: meta.relPath,
        highlightLines: cur.req.highlightLines,
        sessionId: cur.req.sessionId,
        modTimeMs: meta.modTimeMs,
        width: meta.width,
        height: meta.height,
        size: meta.size,
        totalBytes: meta.totalBytes,
        serverTruncated: Boolean(meta.truncated),
        loading: true,
        loadProgress: {
          loadedBytes: cur.receivedBytes,
          totalBytes: meta.streamBytes ?? meta.totalBytes ?? meta.size ?? 0,
        },
        requestId: cur.requestId,
      });
      return true;
    }

    // Single-frame payload (SVG carries both text and raw base64 data)
    clearTimeout(cur.timer);
    active = null;
    const rawBytes = typeof msg.data === "string" ? base64ToBytes(msg.data) : undefined;
    if (typeof msg.text === "string" || rawBytes !== undefined) {
      finalizePayload(cur.req, cur.requestId, meta, {
        ...(typeof msg.text === "string" ? { text: msg.text } : {}),
        ...(rawBytes !== undefined ? { bytes: rawBytes } : {}),
      });
    } else {
      finalizePayload(cur.req, cur.requestId, meta, { text: isTextKind(kind) ? "" : undefined, bytes: isTextKind(kind) ? undefined : new Uint8Array(0) });
    }
    return true;
  }

  function noteFileChunk(msg: SessionFileChunkEvent): boolean {
    const cur = active;
    if (!cur || !msg.requestId || msg.requestId !== cur.requestId) return false;

    if (msg.error) {
      clearTimeout(cur.timer);
      active = null;
      emitError(cur.req, cur.requestId, msg.error);
      return true;
    }

    if (msg.cancelled) {
      clearTimeout(cur.timer);
      active = null;
      return true;
    }

    armTimeout(cur);

    if (typeof msg.data === "string" && msg.data.length > 0) {
      const idx = Math.max(0, Math.floor(msg.chunkIndex));
      const chunkBytes = base64ToBytes(msg.data);
      const prev = cur.chunks.get(idx);
      if (prev) {
        cur.receivedBytes = Math.max(0, cur.receivedBytes - prev.byteLength);
      }
      cur.chunks.set(idx, chunkBytes);
      cur.receivedBytes += chunkBytes.byteLength;
    }

    const totalChunks = Math.max(
      cur.chunkMeta?.totalChunks ?? 0,
      Math.floor(msg.totalChunks ?? 0),
    );
    if (cur.chunkMeta && totalChunks > cur.chunkMeta.totalChunks) {
      cur.chunkMeta.totalChunks = totalChunks;
    }

    const expectedBytes =
      cur.chunkMeta?.streamBytes ?? cur.chunkMeta?.totalBytes ?? cur.chunkMeta?.size ?? 0;

    if (msg.done === true || (totalChunks > 0 && cur.chunks.size >= totalChunks)) {
      clearTimeout(cur.timer);
      active = null;
      const fallbackName = cur.req.name || basenameOfPath(cur.req.path);
      const meta: ChunkMeta = cur.chunkMeta ?? {
        name: fallbackName,
        path: cur.req.path,
        relPath: cur.req.relPath,
        kind: cur.req.kindHint ?? inferPreviewKind(undefined, fallbackName),
        mediaType: "application/octet-stream",
        totalChunks,
      };
      const merged = concatChunks(cur.chunks, meta.totalChunks);
      finalizePayload(cur.req, cur.requestId, meta, { bytes: merged });
      return true;
    }

    const now = Date.now();
    if (cur.lastProgressEmitAt > 0 && now - cur.lastProgressEmitAt < PROGRESS_EMIT_INTERVAL_MS) {
      return true;
    }
    cur.lastProgressEmitAt = now;

    const meta = cur.chunkMeta;
    const name = meta?.name || cur.req.name || basenameOfPath(cur.req.path);
    opts.onUpdate({
      name,
      mime: meta?.mediaType || "application/octet-stream",
      mediaType: meta?.mediaType,
      kind: meta?.kind ?? cur.req.kindHint ?? inferPreviewKind(undefined, name),
      path: meta?.path || cur.req.path,
      relPath: meta?.relPath ?? cur.req.relPath,
      highlightLines: cur.req.highlightLines,
      sessionId: cur.req.sessionId,
      modTimeMs: meta?.modTimeMs,
      width: meta?.width,
      height: meta?.height,
      size: meta?.size,
      totalBytes: meta?.totalBytes,
      serverTruncated: Boolean(meta?.truncated),
      loading: true,
      loadProgress: {
        loadedBytes: cur.receivedBytes,
        totalBytes: Math.max(expectedBytes, cur.receivedBytes),
      },
      requestId: cur.requestId,
    });
    return true;
  }

  function failRequest(requestId: string | undefined, message: string): boolean {
    const cur = active;
    if (!cur) return false;
    if (requestId && cur.requestId !== requestId) return false;
    clearTimeout(cur.timer);
    active = null;
    emitError(cur.req, cur.requestId, message || "Could not load file.");
    return true;
  }

  function isRequestActive(requestId?: string): boolean {
    if (!active) return false;
    if (!requestId) return true;
    return active.requestId === requestId;
  }

  function dispose() {
    if (active) {
      clearTimeout(active.timer);
      active = null;
    }
  }

  return {
    openFile,
    cancelActive,
    noteFileData,
    noteFileChunk,
    failRequest,
    isRequestActive,
    dispose,
  };
}
