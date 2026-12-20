import type {
  AttachmentDataEvent,
  DaemonCommand,
  SessionFileChunkEvent,
  SessionFileDataEvent,
} from "../daemon-protocol";
import { createEffect, createSignal, on, onCleanup, untrack } from "solid-js";
import { api } from "../../api";
import type { PreviewFile } from "../types";
import type { StoredAttachment } from "../viewTypes";
import { base64ToBytes } from "../utils/blobUrlCache";
import {
  basenameOfPath,
  createSessionFileLoader,
  inferPreviewKind,
  type SessionFileOpenRequest,
} from "../utils/sessionFileLoader";
import type { ImageLightboxController, LightboxItem } from "./useImageLightbox";

export interface PendingPreviewInput {
  key?: string;
  serverId?: string;
  name: string;
  mime: string;
  text?: string;
  objectUrl?: string;
  dataB64?: string;
  size?: number;
  widgetOwner?: string;
}

const IMAGE_EXT_RE = /\.(png|jpe?g|webp|gif|bmp)$/i;

function isImageAttachment(mime?: string, name?: string, hasObjectUrl?: boolean): boolean {
  if (hasObjectUrl) return true;
  if (typeof mime === "string" && mime.trim().toLowerCase().startsWith("image/")) return true;
  if (typeof name === "string" && IMAGE_EXT_RE.test(name.trim())) return true;
  return false;
}

export const PREVIEW_CACHE_MAX_BYTES = 8 * 1024 * 1024;

export interface PreviewCacheItem {
  name: string;
  mime: string;
  blob: Blob;
  bytes?: Uint8Array;
  objectUrl: string;
  byteLength: number;
  text?: string;
}

/** Review of changes + unified file preview + session attachments. */
export function createReview(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  getSessionId: () => string;
  getHostId: () => string;
  getProjectId?: () => string | undefined;
  isSessionRunning: () => boolean;
  toast: (message: string, kind?: "ok" | "err") => void;
  showConfirm: (o: {
    title?: string;
    message?: string;
    confirmText?: string;
    cancelText?: string;
    danger?: boolean;
  }) => Promise<boolean>;
  isHostOnline: () => boolean;
  lightbox?: ImageLightboxController;
  onOpenDirectory?: (req: SessionFileOpenRequest) => void;
}) {
  // Stored attachments per session (from session_data + uploads).
  const [sessionFiles, setSessionFiles] = createSignal<
    Record<string, StoredAttachment[]>
  >({});
  function noteSessionFiles(sid: string, atts: any[]) {
    if (Array.isArray(atts)) {
      setSessionFiles((prev) => ({
        ...prev,
        [sid]: atts.map((a: any) => ({
          id: a.id,
          name: a.name,
          mime: a.mime,
          size: a.size || 0,
        })),
      }));
    }
  }
  function addSessionFile(
    sessionId: string,
    a: { id: string; name: string; mime: string; size?: number },
  ) {
    setSessionFiles((prev) => {
      const list = prev[sessionId] || [];
      if (list.some((x) => x.id === a.id)) return prev;
      return {
        ...prev,
        [sessionId]: [
          ...list,
          { id: a.id, name: a.name, mime: a.mime, size: a.size || 0 },
        ],
      };
    });
  }

  function revokeEntry(item?: PreviewCacheItem) {
    if (!item?.objectUrl) return;
    try {
      URL.revokeObjectURL(item.objectUrl);
    } catch {}
  }

  // Fetched bytes cache for preview (attachmentId -> Blob + ObjectURL, capped at 8 MiB).
  const [previewCache, setPreviewCache] = createSignal<
    Record<string, PreviewCacheItem>
  >({});
  const [attachmentLoading, setAttachmentLoading] = createSignal<Record<string, boolean>>({});
  const [attachmentErrors, setAttachmentErrors] = createSignal<Record<string, string>>({});
  const attachmentFetches = new Map<
    string,
    {
      key: string;
      sessionId: string;
      attachmentId: string;
      timer: ReturnType<typeof setTimeout>;
    }
  >();

  function clearAttachmentFetches() {
    for (const f of attachmentFetches.values()) clearTimeout(f.timer);
    attachmentFetches.clear();
    setAttachmentLoading({});
    setAttachmentErrors({});
  }

  let transientLightboxUrls: string[] = [];
  function revokeTransientLightboxUrls() {
    if (transientLightboxUrls.length === 0) return;
    for (const url of transientLightboxUrls) {
      try {
        URL.revokeObjectURL(url);
      } catch {}
    }
    transientLightboxUrls = [];
  }

  function clearPreviewCache() {
    setPreviewCache((prev) => {
      for (const item of Object.values(prev)) revokeEntry(item);
      return {};
    });
  }

  function pruneInactiveSessionFiles(activeSid = opts.getSessionId()) {
    setSessionFiles((prev) => {
      const keys = Object.keys(prev);
      if (keys.length === 0) return prev;
      if (!activeSid) return {};
      if (keys.length === 1 && keys[0] === activeSid) return prev;
      const keep = prev[activeSid];
      return keep ? { [activeSid]: keep } : {};
    });
  }

  function purgeSessionFiles(sessionId: string) {
    setSessionFiles((prev) => {
      if (!(sessionId in prev)) return prev;
      const next = { ...prev };
      delete next[sessionId];
      return next;
    });
    const prefix = `${sessionId}:`;
    setPreviewCache((prev) => {
      let changed = false;
      const next: Record<string, PreviewCacheItem> = {};
      for (const [k, v] of Object.entries(prev)) {
        if (k.startsWith(prefix)) {
          changed = true;
          revokeEntry(v);
        } else {
          next[k] = v;
        }
      }
      return changed ? next : prev;
    });
  }

  let transientPreviewUrl: string | null = null;
  function revokeTransientPreviewUrl() {
    if (!transientPreviewUrl) return;
    try {
      URL.revokeObjectURL(transientPreviewUrl);
    } catch {}
    transientPreviewUrl = null;
  }

  // File preview modal target.
  const [previewFile, setPreviewFileState] = createSignal<PreviewFile | null>(
    null,
  );
  const [previewCopied, setPreviewCopied] = createSignal(false);

  const sessionFileLoader = createSessionFileLoader({
    send: opts.send,
    isOpen: opts.isOpen,
    isHostOnline: opts.isHostOnline,
    onUpdate: (file) => {
      clearTimeout(previewTimer);
      pendingPreview = undefined;
      revokeTransientPreviewUrl();
      setPreviewCopied(false);
      setPreviewFileState(file);
    },
    onDirectory: opts.onOpenDirectory
      ? (req) => {
          clearTimeout(previewTimer);
          pendingPreview = undefined;
          cancelActiveStreamProbe();
          revokeTransientPreviewUrl();
          setPreviewCopied(false);
          setPreviewFileState(null);
          opts.onOpenDirectory?.(req);
        }
      : undefined,
  });

  let streamProbeController: AbortController | null = null;
  let streamProbeRequestId = "";

  function cancelActiveStreamProbe() {
    streamProbeRequestId = "";
    if (streamProbeController) {
      try {
        streamProbeController.abort();
      } catch {}
      streamProbeController = null;
    }
  }

  onCleanup(() => {
    cancelActiveStreamProbe();
    sessionFileLoader.dispose();
  });

  function setPreviewFile(file: PreviewFile | null) {
    clearTimeout(previewTimer);
    pendingPreview = undefined;
    if (!file || file.requestId !== previewFile()?.requestId) {
      cancelActiveStreamProbe();
      sessionFileLoader.cancelActive(true);
    }
    if (!file || file.dataUrl !== transientPreviewUrl) {
      revokeTransientPreviewUrl();
    }
    setPreviewCopied(false);
    return setPreviewFileState(file);
  }

  function closePreviewFile() {
    cancelActiveStreamProbe();
    sessionFileLoader.cancelActive(true);
    setPreviewFile(null);
  }

  function defaultMimeForStreamKind(kind: "video" | "audio" | "pdf" | "binary"): string {
    if (kind === "video") return "video/mp4";
    if (kind === "audio") return "audio/mpeg";
    if (kind === "pdf") return "application/pdf";
    return "application/octet-stream";
  }

  async function openStreamedFile(
    req: SessionFileOpenRequest,
    kind: "video" | "audio" | "pdf" | "binary",
  ) {
    cancelActiveStreamProbe();
    sessionFileLoader.cancelActive(true);
    clearTimeout(previewTimer);
    pendingPreview = undefined;
    revokeTransientPreviewUrl();
    setPreviewCopied(false);

    const requestId =
      typeof crypto !== "undefined" && typeof crypto.randomUUID === "function"
        ? crypto.randomUUID()
        : `stream_${Date.now()}_${Math.random().toString(36).slice(2)}`;
    const name = req.name || basenameOfPath(req.path);
    const hostId = opts.getHostId();

    if (!opts.isOpen() || !opts.isHostOnline() || !hostId) {
      setPreviewFileState({
        name,
        mime: "application/octet-stream",
        kind,
        path: req.path,
        relPath: req.relPath,
        highlightLines: req.highlightLines,
        sessionId: req.sessionId,
        size: req.sizeHint,
        modTimeMs: req.modTimeMsHint,
        loading: false,
        loadError: "Host is offline. Reconnect to view this file.",
        requestId,
      });
      return;
    }

    const controller = new AbortController();
    streamProbeController = controller;
    streamProbeRequestId = requestId;

    setPreviewFileState({
      name,
      mime: defaultMimeForStreamKind(kind),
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

    const isStillCurrent = () =>
      !controller.signal.aborted && streamProbeRequestId === requestId;

    try {
      const ticket = await api<{ url: string; downloadUrl: string; expiresAt: number }>(
        "POST",
        `/api/indirect-code/hosts/${encodeURIComponent(hostId)}/file-stream-ticket`,
        {
          path: req.path,
          ...(req.sessionId ? { sessionId: req.sessionId } : {}),
          ...(req.projectId ? { projectId: req.projectId } : {}),
        },
        controller.signal,
      );
      if (!isStillCurrent()) return;

      const headRes = await fetch(ticket.url, {
        method: "HEAD",
        signal: controller.signal,
      });
      if (!isStillCurrent()) return;

      // Legacy daemon without get_session_file_range (explicit 501 or silent-drop 504)
      // -> fall back seamlessly to chunked WS transfer.
      if (headRes.status === 501 || headRes.status === 504) {
        cancelActiveStreamProbe();
        sessionFileLoader.openFile(req);
        return;
      }

      const rawErr = headRes.headers.get("X-Stream-Error");
      let decodedErr = "";
      if (rawErr) {
        try {
          decodedErr = decodeURIComponent(rawErr);
        } catch {
          decodedErr = rawErr;
        }
      }
      if (
        opts.onOpenDirectory &&
        (headRes.headers.get("X-Stream-Is-Dir") === "1" ||
          (headRes.headers.get("X-File-Kind") || "").trim() === "directory" ||
          decodedErr.toLowerCase().includes("is a directory") ||
          (rawErr || "").toLowerCase().includes("is a directory"))
      ) {
        const rawPathHdr = headRes.headers.get("X-File-Path");
        let headerPath = "";
        if (rawPathHdr) {
          try {
            headerPath = decodeURIComponent(rawPathHdr).trim();
          } catch {
            headerPath = rawPathHdr.trim();
          }
        }
        const rawRelHdr = headRes.headers.get("X-File-Rel-Path");
        let headerRel = "";
        if (rawRelHdr) {
          try {
            headerRel = decodeURIComponent(rawRelHdr).trim();
          } catch {
            headerRel = rawRelHdr.trim();
          }
        }
        const targetPath =
          headerPath ||
          (headerRel && headerRel !== "pdf_cache" && !headerRel.startsWith("pdf_cache/")
            ? headerRel
            : req.path);
        cancelActiveStreamProbe();
        setPreviewFile(null);
        opts.onOpenDirectory({
          ...req,
          path: targetPath,
          ...(headerRel ? { relPath: headerRel } : {}),
        });
        return;
      }

      if (!headRes.ok) {
        const errMsg = decodedErr || `Could not stream file (HTTP ${headRes.status})`;
        // Brain text files without a known text extension request inline get_session_file loading.
        if (headRes.status === 403 && errMsg.toLowerCase().includes("use get_session_file")) {
          cancelActiveStreamProbe();
          sessionFileLoader.openFile(req);
          return;
        }
        setPreviewFileState({
          name,
          mime: "application/octet-stream",
          kind,
          path: req.path,
          relPath: req.relPath,
          highlightLines: req.highlightLines,
          sessionId: req.sessionId,
          size: req.sizeHint,
          modTimeMs: req.modTimeMsHint,
          loading: false,
          loadError: errMsg,
          requestId,
        });
        return;
      }

      const daemonKind = (headRes.headers.get("X-File-Kind") || "").trim();
      if (daemonKind === "text" || daemonKind === "code" || daemonKind === "markdown" || daemonKind === "image") {
        // Daemon detected an inline-previewable text/image file despite extension -> load inline content.
        cancelActiveStreamProbe();
        sessionFileLoader.openFile(req);
        return;
      }
      const resolvedKind: "video" | "audio" | "pdf" | "binary" =
        daemonKind === "video" || daemonKind === "audio" || daemonKind === "pdf" || daemonKind === "binary"
          ? daemonKind
          : kind;

      const mediaType =
        (headRes.headers.get("X-File-Media-Type") || headRes.headers.get("Content-Type") || "")
          .split(";")[0]
          ?.trim() || defaultMimeForStreamKind(resolvedKind);
      const totalHeader =
        headRes.headers.get("X-File-Total-Bytes") || headRes.headers.get("Content-Length");
      const parsedTotal = totalHeader ? Number.parseInt(totalHeader, 10) : NaN;
      const totalBytes = Number.isFinite(parsedTotal) && parsedTotal >= 0 ? parsedTotal : req.sizeHint;
      const modHeader = headRes.headers.get("X-File-Mod-Time");
      const parsedMod = modHeader ? Number.parseInt(modHeader, 10) : NaN;
      const modTimeMs = Number.isFinite(parsedMod) && parsedMod > 0 ? parsedMod : req.modTimeMsHint;

      let resolvedName = name;
      const nameHdr = headRes.headers.get("X-File-Name");
      if (nameHdr) {
        try {
          resolvedName = decodeURIComponent(nameHdr) || name;
        } catch {}
      }
      let resolvedRelPath = req.relPath;
      const relHdr = headRes.headers.get("X-File-Rel-Path");
      if (relHdr) {
        try {
          resolvedRelPath = decodeURIComponent(relHdr) || req.relPath;
        } catch {}
      }

      setPreviewFileState({
        name: resolvedName,
        mime: mediaType,
        mediaType,
        kind: resolvedKind,
        path: req.path,
        relPath: resolvedRelPath,
        highlightLines: req.highlightLines,
        sessionId: req.sessionId,
        size: totalBytes,
        totalBytes,
        modTimeMs,
        streamUrl: resolvedKind === "binary" ? undefined : ticket.url,
        downloadUrl: ticket.downloadUrl,
        loading: false,
        requestId,
      });
    } catch (err) {
      if (!isStillCurrent()) return;
      // If gateway doesn't expose stream-ticket yet (or transient non-abort failure), fall back cleanly.
      const msg = err instanceof Error ? err.message : "";
      if (/404|not found/i.test(msg)) {
        cancelActiveStreamProbe();
        sessionFileLoader.openFile(req);
        return;
      }
      setPreviewFileState({
        name,
        mime: "application/octet-stream",
        kind,
        path: req.path,
        relPath: req.relPath,
        highlightLines: req.highlightLines,
        sessionId: req.sessionId,
        size: req.sizeHint,
        modTimeMs: req.modTimeMsHint,
        loading: false,
        loadError: msg || "Could not open file stream.",
        requestId,
      });
    } finally {
      if (streamProbeRequestId === requestId) {
        streamProbeRequestId = "";
      }
      if (streamProbeController === controller) {
        streamProbeController = null;
      }
    }
  }

  function openLocalFile(req: SessionFileOpenRequest) {
    const sid = req.sessionId ?? (opts.getSessionId() || undefined);
    const pid = req.projectId ?? opts.getProjectId?.() ?? undefined;
    const fullReq: SessionFileOpenRequest = {
      ...req,
      ...(sid ? { sessionId: sid } : {}),
      ...(pid ? { projectId: pid } : {}),
    };
    if (
      opts.onOpenDirectory &&
      (fullReq.path.endsWith("/") ||
        fullReq.path.endsWith("\\") ||
        /^\$(?:BRAIN_DIR|SWARM_SCRATCH|\{(?:BRAIN_DIR|SWARM_SCRATCH)\})$/.test(fullReq.path.trim()))
    ) {
      setPreviewFile(null);
      opts.onOpenDirectory(fullReq);
      return;
    }
    const fileName = fullReq.name || basenameOfPath(fullReq.path);
    const inferredKind = fullReq.kindHint ?? inferPreviewKind(undefined, fileName);
    const canStream = Boolean(opts.getHostId() && typeof fetch === "function");
    if (
      canStream &&
      (inferredKind === "video" ||
        inferredKind === "audio" ||
        inferredKind === "pdf" ||
        inferredKind === "binary")
    ) {
      void openStreamedFile(fullReq, inferredKind);
      return;
    }
    cancelActiveStreamProbe();
    sessionFileLoader.openFile(fullReq);
  }

  function noteSessionFileData(msg: SessionFileDataEvent): boolean {
    return sessionFileLoader.noteFileData(msg);
  }

  function noteSessionFileChunk(msg: SessionFileChunkEvent): boolean {
    return sessionFileLoader.noteFileChunk(msg);
  }

  function isSessionFileRequest(requestId?: string): boolean {
    return sessionFileLoader.isRequestActive(requestId);
  }

  function downloadPreviewFile() {
    const f = previewFile();
    if (!f) {
      opts.toast("Original file unavailable for download.", "err");
      return;
    }
    if (f.downloadUrl) {
      try {
        const a = document.createElement("a");
        a.href = f.downloadUrl;
        a.download = f.name || "file";
        document.body.appendChild(a);
        a.click();
        document.body.removeChild(a);
      } catch {
        opts.toast("Download failed", "err");
      }
      return;
    }
    if (
      f.blob == null &&
      f.bytes == null &&
      f.dataB64 == null &&
      f.text == null &&
      !f.dataUrl?.startsWith("blob:") &&
      !f.dataUrl?.startsWith("data:")
    ) {
      opts.toast("Original file unavailable for download.", "err");
      return;
    }
    try {
      let url = "";
      let shouldRevoke = false;
      if (f.blob) {
        url = URL.createObjectURL(f.blob);
        shouldRevoke = true;
      } else if (f.bytes) {
        url = URL.createObjectURL(
          new Blob([f.bytes as BlobPart], { type: f.mime || "application/octet-stream" }),
        );
        shouldRevoke = true;
      } else if (f.dataUrl?.startsWith("blob:")) {
        url = f.dataUrl;
      } else if (f.dataUrl?.startsWith("data:")) {
        const bytes = base64ToBytes(f.dataUrl);
        url = URL.createObjectURL(
          new Blob([bytes as BlobPart], { type: f.mime || "application/octet-stream" }),
        );
        shouldRevoke = true;
      } else if (f.dataB64 != null) {
        const bytes = base64ToBytes(f.dataB64);
        url = URL.createObjectURL(
          new Blob([bytes as BlobPart], { type: f.mime || "application/octet-stream" }),
        );
        shouldRevoke = true;
      } else if (f.text != null) {
        url = URL.createObjectURL(
          new Blob([f.text], { type: f.mime || "text/plain;charset=utf-8" }),
        );
        shouldRevoke = true;
      }
      const a = document.createElement("a");
      a.href = url;
      a.download = f.name || "file";
      document.body.appendChild(a);
      a.click();
      document.body.removeChild(a);
      if (shouldRevoke) {
        setTimeout(() => URL.revokeObjectURL(url), 2000);
      }
    } catch {
      opts.toast("Download failed", "err");
    }
  }

  function ensureStoredAttachment(sessionId: string, attachmentId: string, forceRetry = false) {
    untrack(() => {
      if (!sessionId || !attachmentId) return;
      const key = `${sessionId}:${attachmentId}`;
      if (!forceRetry && previewCache()[key]) return;
      if (attachmentLoading()[key]) return;
      if (!forceRetry && attachmentErrors()[key]) return;
      if (!opts.isOpen() || !opts.isHostOnline()) {
        setAttachmentErrors((prev) => ({ ...prev, [key]: "Not connected to host" }));
        return;
      }
      setAttachmentErrors((prev) => {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      });
      setAttachmentLoading((prev) => ({ ...prev, [key]: true }));
      const requestId = crypto.randomUUID();
      const timer = setTimeout(() => {
        if (!attachmentFetches.has(requestId)) return;
        attachmentFetches.delete(requestId);
        setAttachmentLoading((prev) => {
          if (!(key in prev)) return prev;
          const next = { ...prev };
          delete next[key];
          return next;
        });
        setAttachmentErrors((prev) => ({ ...prev, [key]: "Attachment preview timed out" }));
      }, 20_000);
      attachmentFetches.set(requestId, { key, sessionId, attachmentId, timer });
      opts.send({
        type: "get_attachment",
        requestId,
        sessionId,
        attachmentId,
      });
    });
  }

  function makePendingLightboxItem(a: PendingPreviewInput, idx: number): LightboxItem {
    let resolvedUrl: string | undefined;
    if (a.widgetOwner && a.dataB64 != null) {
      const blob = new Blob([base64ToBytes(a.dataB64) as BlobPart], {
        type: a.mime || "image/png",
      });
      resolvedUrl = URL.createObjectURL(blob);
      transientLightboxUrls.push(resolvedUrl);
    } else if (a.objectUrl) {
      resolvedUrl = a.objectUrl;
    } else if (a.dataB64 != null) {
      const blob = new Blob([base64ToBytes(a.dataB64) as BlobPart], {
        type: a.mime || "image/png",
      });
      resolvedUrl = URL.createObjectURL(blob);
      transientLightboxUrls.push(resolvedUrl);
    }
    return {
      id: `pending:${a.key || `${idx}:${a.name}`}`,
      title: a.name || "Image",
      mime: a.mime || undefined,
      bytes: a.size,
      downloadName: a.name || "image",
      src: () => resolvedUrl,
    };
  }

  function makeStoredLightboxItem(sessionId: string, att: StoredAttachment): LightboxItem {
    const key = `${sessionId}:${att.id}`;
    return {
      id: `stored:${key}`,
      title: att.name || "Image",
      mime: previewCache()[key]?.mime || att.mime || undefined,
      bytes: att.size || previewCache()[key]?.byteLength,
      downloadName: att.name || "image",
      src: () => previewCache()[key]?.objectUrl,
      loading: () => Boolean(attachmentLoading()[key]),
      error: () => attachmentErrors()[key],
      onEnsure: () => ensureStoredAttachment(sessionId, att.id),
      onRetry: () => ensureStoredAttachment(sessionId, att.id, true),
    };
  }

  function previewPending(
    a: PendingPreviewInput,
    siblings?: readonly PendingPreviewInput[],
  ) {
    if (opts.lightbox && isImageAttachment(a.mime, a.name, Boolean(a.objectUrl))) {
      revokeTransientLightboxUrls();
      const pool = (siblings && siblings.length > 0 ? siblings : [a]).filter((x) =>
        isImageAttachment(x.mime, x.name, Boolean(x.objectUrl)),
      );
      const list = pool.length > 0 ? pool : [a];
      const activeIdx = Math.max(
        0,
        list.findIndex((x) => x === a || (a.key && x.key === a.key)),
      );
      const items = list.map((item, i) => makePendingLightboxItem(item, i));
      opts.lightbox.openLightbox(items, activeIdx, {
        onClose: revokeTransientLightboxUrls,
      });
      return;
    }
    clearTimeout(previewTimer);
    pendingPreview = undefined;
    cancelActiveStreamProbe();
    sessionFileLoader.cancelActive(true);
    revokeTransientPreviewUrl();
    const bytes = a.dataB64 != null ? base64ToBytes(a.dataB64) : undefined;
    const blob =
      bytes != null
        ? new Blob([bytes as BlobPart], {
            type: a.mime || "application/octet-stream",
          })
        : undefined;
    const kind = inferPreviewKind(undefined, a.name, a.mime);
    if (a.objectUrl || (blob && a.mime.startsWith("image/"))) {
      let dataUrl = a.widgetOwner && blob ? undefined : a.objectUrl;
      if (!dataUrl && blob) {
        dataUrl = URL.createObjectURL(blob);
        transientPreviewUrl = dataUrl;
      }
      setPreviewFile({
        name: a.name,
        mime: a.mime,
        kind: "image",
        dataUrl,
        blob,
        bytes,
        size: a.size,
        sessionId: opts.getSessionId() || undefined,
      });
    } else if (kind === "pdf" || kind === "video" || kind === "audio") {
      setPreviewFile({
        name: a.name,
        mime: a.mime,
        kind,
        blob,
        bytes,
        text: a.text,
        size: a.size,
        sessionId: opts.getSessionId() || undefined,
      });
    } else {
      setPreviewFile({
        name: a.name,
        mime: a.mime,
        kind: kind === "binary" && a.text ? "text" : kind,
        text: a.text ?? "(still extracting...)",
        blob,
        bytes,
        size: a.size,
        sessionId: opts.getSessionId() || undefined,
      });
    }
    setPreviewCopied(false);
  }

  function openStoredPreview(
    sessionId: string,
    attachmentId: string,
    siblings?: readonly StoredAttachment[],
  ) {
    const key = `${sessionId}:${attachmentId}`;
    const cached = previewCache()[key];
    const meta =
      siblings?.find((a) => a.id === attachmentId) ??
      (sessionFiles()[sessionId] || []).find((a) => a.id === attachmentId);
    const name = cached?.name || meta?.name || "attachment";
    const mime = cached?.mime || meta?.mime || "";

    if (opts.lightbox && isImageAttachment(mime, name)) {
      const pool = (
        siblings && siblings.length > 0
          ? siblings
          : [
              meta ?? {
                id: attachmentId,
                name,
                mime: mime || "image/png",
                size: cached?.byteLength || 0,
              },
            ]
      ).filter((x) => isImageAttachment(x.mime, x.name));
      const list = pool.length > 0 ? pool : [{ id: attachmentId, name, mime: mime || "image/png", size: cached?.byteLength || 0 }];
      const activeIdx = Math.max(
        0,
        list.findIndex((x) => x.id === attachmentId),
      );
      const items = list.map((att) => makeStoredLightboxItem(sessionId, att));
      opts.lightbox.openLightbox(items, activeIdx);
      return;
    }

    clearTimeout(previewTimer);
    pendingPreview = undefined;
    cancelActiveStreamProbe();
    sessionFileLoader.cancelActive(true);
    if (!cached) {
      if (opts.isOpen() && opts.isHostOnline()) {
        clearTimeout(previewTimer);
        const requestId = crypto.randomUUID();
        pendingPreview = { requestId, sessionId, attachmentId };
        opts.send({
          type: "get_attachment",
          requestId,
          sessionId,
          attachmentId,
        });
        previewTimer = setTimeout(
          () => failPreview(requestId, "Attachment preview timed out"),
          20000,
        );
      } else {
        opts.toast("Not connected to host", "err");
      }
      return;
    }
    const kind = inferPreviewKind(undefined, name, mime);
    if (mime.startsWith("image/")) {
      setPreviewFile({
        name,
        mime,
        kind: "image",
        dataUrl: cached.objectUrl,
        blob: cached.blob,
        bytes: cached.bytes,
        size: meta?.size ?? cached.byteLength,
        sessionId,
      });
      setPreviewCopied(false);
      return;
    }
    if (kind === "pdf" || kind === "video" || kind === "audio") {
      setPreviewFile({
        name,
        mime,
        kind,
        blob: cached.blob,
        bytes: cached.bytes,
        size: meta?.size ?? cached.byteLength,
        sessionId,
      });
      setPreviewCopied(false);
      return;
    }
    setPreviewFile({
      name,
      mime,
      kind: kind === "binary" && cached.text ? "text" : kind,
      text: cached.text ?? "(could not decode file)",
      blob: cached.blob,
      bytes: cached.bytes,
      size: meta?.size ?? cached.byteLength,
      sessionId,
    });
    setPreviewCopied(false);
  }

  function openMixedAttachmentPreview(
    sessionId: string,
    clicked:
      | { kind: "stored"; file: StoredAttachment }
      | { kind: "pending"; file: PendingPreviewInput },
    storedSiblings: readonly StoredAttachment[],
    pendingSiblings: readonly PendingPreviewInput[],
  ) {
    const clickedIsImg =
      clicked.kind === "stored"
        ? isImageAttachment(clicked.file.mime, clicked.file.name)
        : isImageAttachment(clicked.file.mime, clicked.file.name, Boolean(clicked.file.objectUrl));
    if (!opts.lightbox || !clickedIsImg) {
      if (clicked.kind === "stored") {
        openStoredPreview(sessionId, clicked.file.id, storedSiblings);
      } else if (clicked.file.serverId && !clicked.file.objectUrl && clicked.file.dataB64 == null) {
        openStoredPreview(sessionId, clicked.file.serverId);
      } else {
        previewPending(clicked.file, pendingSiblings);
      }
      return;
    }
    revokeTransientLightboxUrls();
    const items: LightboxItem[] = [];
    let activeIdx = 0;
    for (const sAtt of storedSiblings) {
      if (!isImageAttachment(sAtt.mime, sAtt.name)) continue;
      if (clicked.kind === "stored" && sAtt.id === clicked.file.id) {
        activeIdx = items.length;
      }
      items.push(makeStoredLightboxItem(sessionId, sAtt));
    }
    pendingSiblings.forEach((pAtt, idx) => {
      if (!isImageAttachment(pAtt.mime, pAtt.name, Boolean(pAtt.objectUrl))) return;
      if (
        clicked.kind === "pending" &&
        (pAtt === clicked.file || (clicked.file.key && pAtt.key === clicked.file.key))
      ) {
        activeIdx = items.length;
      }
      if (pAtt.serverId && !pAtt.objectUrl && pAtt.dataB64 == null) {
        items.push(
          makeStoredLightboxItem(sessionId, {
            id: pAtt.serverId,
            name: pAtt.name,
            mime: pAtt.mime,
            size: pAtt.size || 0,
          }),
        );
      } else {
        items.push(makePendingLightboxItem(pAtt, idx));
      }
    });
    if (items.length === 0) {
      if (clicked.kind === "stored") {
        items.push(makeStoredLightboxItem(sessionId, clicked.file));
      } else {
        items.push(makePendingLightboxItem(clicked.file, 0));
      }
    }
    opts.lightbox.openLightbox(items, activeIdx, {
      onClose: revokeTransientLightboxUrls,
    });
  }

  let pendingPreview:
    | { requestId: string; sessionId: string; attachmentId: string }
    | undefined;
  let previewTimer: ReturnType<typeof setTimeout> | undefined;
  let currentHost = "";
  let currentSid: string | null = null;
  createEffect(
    on([opts.getHostId, opts.getSessionId], ([host, sid]) => {
      clearTimeout(previewTimer);
      pendingPreview = undefined;
      cancelActiveStreamProbe();
      sessionFileLoader.cancelActive(false);
      clearAttachmentFetches();
      revokeTransientLightboxUrls();
      setPreviewFile(null);
      opts.lightbox?.closeLightbox();
      if (host !== currentHost) {
        currentHost = host;
        currentSid = sid;
        clearPreviewCache();
        setSessionFiles({});
      } else if (currentSid !== null && sid !== currentSid) {
        currentSid = sid;
        pruneInactiveSessionFiles(sid);
      } else {
        currentSid = sid;
      }
    }),
  );
  onCleanup(() => {
    clearTimeout(previewTimer);
    sessionFileLoader.dispose();
    clearAttachmentFetches();
    revokeTransientPreviewUrl();
    revokeTransientLightboxUrls();
    clearPreviewCache();
  });
  function failPreview(requestId: string | undefined, message: string) {
    if (sessionFileLoader.failRequest(requestId, message)) {
      return true;
    }
    if (requestId && attachmentFetches.has(requestId)) {
      const fetch = attachmentFetches.get(requestId)!;
      clearTimeout(fetch.timer);
      attachmentFetches.delete(requestId);
      setAttachmentLoading((prev) => {
        if (!(fetch.key in prev)) return prev;
        const next = { ...prev };
        delete next[fetch.key];
        return next;
      });
      setAttachmentErrors((prev) => ({
        ...prev,
        [fetch.key]: message || "Attachment unavailable",
      }));
      return true;
    }
    if (!requestId || pendingPreview?.requestId !== requestId) return false;
    clearTimeout(previewTimer);
    pendingPreview = undefined;
    opts.toast(message, "err");
    return true;
  }
  function storeInPreviewCache(key: string, item: PreviewCacheItem) {
    setPreviewCache((prev) => {
      if (prev[key]) revokeEntry(prev[key]);
      const entries = Object.entries(prev).filter(([id]) => id !== key);
      // Bound retained preview bytes to 8 MiB across browsing sessions.
      let size = item.byteLength;
      const kept: [string, PreviewCacheItem][] = [];
      for (let i = entries.length - 1; i >= 0; i--) {
        const [id, value] = entries[i]!;
        if (size + value.byteLength > PREVIEW_CACHE_MAX_BYTES) {
          revokeEntry(value);
          continue;
        }
        size += value.byteLength;
        kept.push([id, value]);
      }
      const next: Record<string, PreviewCacheItem> = {};
      for (let i = kept.length - 1; i >= 0; i--) {
        const [id, value] = kept[i]!;
        next[id] = value;
      }
      next[key] = item;
      return next;
    });
  }
  // Relay broadcasts every response to all clients. Only the requesting view
  // may open the modal; out-of-order replies never replace a newer selection.
  function noteAttachmentData(msg: AttachmentDataEvent) {
    const a = msg.attachment;
    // 1. Check concurrent lightbox attachment fetches (matched by requestId or fallback sessionId+id)
    let matchedFetchKey: string | undefined;
    let matchedFetch:
      | { key: string; sessionId: string; attachmentId: string; timer: ReturnType<typeof setTimeout> }
      | undefined;
    if (msg.requestId && attachmentFetches.has(msg.requestId)) {
      matchedFetchKey = msg.requestId;
      matchedFetch = attachmentFetches.get(msg.requestId);
    } else if (!msg.requestId && a?.id && msg.sessionId) {
      for (const [reqId, f] of attachmentFetches.entries()) {
        if (f.sessionId === msg.sessionId && f.attachmentId === a.id) {
          matchedFetchKey = reqId;
          matchedFetch = f;
          break;
        }
      }
    }
    if (matchedFetch && matchedFetchKey) {
      clearTimeout(matchedFetch.timer);
      attachmentFetches.delete(matchedFetchKey);
      setAttachmentLoading((prev) => {
        if (!(matchedFetch!.key in prev)) return prev;
        const next = { ...prev };
        delete next[matchedFetch!.key];
        return next;
      });
      if (!a?.id || typeof a.data !== "string") {
        setAttachmentErrors((prev) => ({
          ...prev,
          [matchedFetch!.key]: "Attachment unavailable",
        }));
        return;
      }
      const mime = String(a.mime || "application/octet-stream");
      const bytes = base64ToBytes(a.data);
      const byteLength = bytes.byteLength;
      const blob = new Blob([bytes as BlobPart], { type: mime });
      const objectUrl = URL.createObjectURL(blob);
      storeInPreviewCache(matchedFetch.key, {
        name: a.name || "image",
        mime,
        blob,
        bytes,
        objectUrl,
        byteLength,
      });
      setAttachmentErrors((prev) => {
        if (!(matchedFetch!.key in prev)) return prev;
        const next = { ...prev };
        delete next[matchedFetch!.key];
        return next;
      });
      return;
    }

    // 2. Classic single pendingPreview path (non-image or legacy fallback)
    if (
      !a?.id ||
      typeof a.data !== "string" ||
      msg.requestId !== pendingPreview?.requestId ||
      msg.sessionId !== pendingPreview?.sessionId ||
      a.id !== pendingPreview?.attachmentId
    )
      return;
    clearTimeout(previewTimer);
    pendingPreview = undefined;
    const key = `${msg.sessionId}:${a.id}`;
    const mime = String(a.mime || "application/octet-stream");
    const bytes = base64ToBytes(a.data);
    const byteLength = bytes.byteLength;
    const blob = new Blob([bytes as BlobPart], { type: mime });
    const objectUrl = URL.createObjectURL(blob);
    let text: string | undefined = typeof a.text === "string" ? a.text : undefined;
    const inferredKind = inferPreviewKind(undefined, a.name, mime);
    if (
      text == null &&
      inferredKind !== "image" &&
      inferredKind !== "pdf" &&
      inferredKind !== "video" &&
      inferredKind !== "audio"
    ) {
      try {
        text = new TextDecoder("utf-8", { fatal: false }).decode(bytes);
      } catch {
        text = "(could not decode file)";
      }
    }
    storeInPreviewCache(key, {
      name: a.name,
      mime,
      blob,
      bytes,
      objectUrl,
      byteLength,
      text,
    });
    openStoredPreview(msg.sessionId, a.id);
  }

  return {
    sessionFiles,
    noteSessionFiles,
    addSessionFile,
    purgeSessionFiles,
    pruneInactiveSessionFiles,
    previewCache,
    previewFile,
    setPreviewFile,
    closePreviewFile,
    openLocalFile,
    noteSessionFileData,
    noteSessionFileChunk,
    isSessionFileRequest,
    previewCopied,
    setPreviewCopied,
    downloadPreviewFile,
    previewPending,
    openStoredPreview,
    openMixedAttachmentPreview,
    noteAttachmentData,
    failPreview,
  };
}

export type ReviewDomain = ReturnType<typeof createReview>;
