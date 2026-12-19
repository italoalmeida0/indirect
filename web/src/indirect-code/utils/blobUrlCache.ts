import { batch, createSignal, untrack, type Accessor, type Setter } from "solid-js";
import type { DaemonCommand } from "../daemon-protocol";
import type { ChatMessage, ContentBlock } from "../types";

export const DEFAULT_BLOB_URL_CACHE_MAX_BYTES = 16 * 1024 * 1024;

export function base64ToBytes(raw: string): Uint8Array {
  const comma = raw.startsWith("data:") ? raw.indexOf(",") : -1;
  const clean = (comma >= 0 ? raw.slice(comma + 1) : raw).replace(/\s+/g, "");
  if (!clean) return new Uint8Array(0);
  const bin = atob(clean);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i++) {
    bytes[i] = bin.charCodeAt(i);
  }
  return bytes;
}

export function fastInlineBlobKey(base64: string, mediaType = "image/jpeg"): string {
  const len = base64.length;
  const head = base64.slice(0, 24);
  const mid = len > 48 ? base64.slice(len >> 1, (len >> 1) + 24) : "";
  const tail = len > 24 ? base64.slice(-24) : "";
  let hash = 2166136261;
  const sample = `${mediaType}|${len}|${head}|${mid}|${tail}`;
  for (let i = 0; i < sample.length; i++) {
    hash ^= sample.charCodeAt(i);
    hash = Math.imul(hash, 16777619);
  }
  return `inline:${len}:${(hash >>> 0).toString(16)}`;
}

interface CacheEntry {
  url: string;
  bytes: number;
  mediaType: string;
  isObjectUrl: boolean;
  sessions?: Set<string>;
}

export interface SessionImageEntry {
  url: string;
  mediaType: string;
  bytes: number;
  width?: number;
  height?: number;
  sha256?: string;
}

export type SessionImageResult =
  | { ok: true; entry: SessionImageEntry }
  | { ok: false; error: string };

interface InFlightBlob {
  requestId: string;
  timer: ReturnType<typeof setTimeout>;
  sessions: Set<string>;
  hadSession: boolean;
}

interface InFlightSessionImage {
  requestId: string;
  cacheKey: string;
  sessionId: string;
  path: string;
  timer: ReturnType<typeof setTimeout>;
  resolvers: Array<(result: SessionImageResult) => void>;
}

export interface BlobUrlCacheOptions {
  maxBytes?: number;
  requestTimeoutMs?: number;
  createObjectURL?: (blob: Blob) => string;
  revokeObjectURL?: (url: string) => void;
}

export function createBlobUrlCache(options: BlobUrlCacheOptions = {}) {
  const maxBytes = options.maxBytes ?? DEFAULT_BLOB_URL_CACHE_MAX_BYTES;
  const requestTimeoutMs = options.requestTimeoutMs ?? 15_000;
  const createUrl =
    options.createObjectURL ?? ((blob: Blob) => URL.createObjectURL(blob));
  const revokeUrl =
    options.revokeObjectURL ?? ((url: string) => URL.revokeObjectURL(url));

  const entries = new Map<string, CacheEntry>();
  const inFlight = new Map<string, InFlightBlob>();
  const failedShas = new Map<string, string>();
  const sessionImageMeta = new Map<string, Omit<SessionImageEntry, "url">>();
  const sessionImageEntryCache = new Map<string, SessionImageEntry>();
  const sessionImageInFlight = new Map<string, InFlightSessionImage>();
  const sessionImageErrors = new Map<string, string>();
  const evictedSessions = new Set<string>();
  const keySignals = new Map<string, [Accessor<number>, Setter<number>]>();
  let currentBytes = 0;
  let reqSeq = 0;

  const [version, setVersion] = createSignal(0);
  const bumpGlobal = () => setVersion((v) => v + 1);

  function trackKey(key: string) {
    let sig = keySignals.get(key);
    if (!sig) {
      sig = createSignal(0);
      keySignals.set(key, sig);
    }
    sig[0]();
  }

  function bumpKey(key: string) {
    const sig = keySignals.get(key);
    if (sig) sig[1]((v) => v + 1);
  }

  function evictKeySignal(key: string) {
    const sig = keySignals.get(key);
    if (!sig) return;
    keySignals.delete(key);
    sig[1]((v) => v + 1);
  }

  function notifyKey(key: string) {
    batch(() => {
      bumpKey(key);
      bumpGlobal();
    });
  }

  const sessionImgCacheKey = (sessionId: string, path: string) =>
    `session-img:${sessionId}:${path}`;

  function safeRevokeEntry(entry: CacheEntry) {
    if (!entry.isObjectUrl) return;
    try {
      revokeUrl(entry.url);
    } catch {}
  }

  function noteActiveSession(sessionId?: string) {
    if (sessionId) evictedSessions.delete(sessionId);
  }

  function rememberEvictedSession(sessionId: string) {
    evictedSessions.delete(sessionId);
    evictedSessions.add(sessionId);
    while (evictedSessions.size > 256) {
      const oldest = evictedSessions.values().next().value;
      if (oldest === undefined) break;
      evictedSessions.delete(oldest);
    }
  }

  function touch(key: string, entry: CacheEntry) {
    entries.delete(key);
    entries.set(key, entry);
  }

  function evictToFit(incomingBytes: number): string[] {
    const evicted: string[] = [];
    while (entries.size > 0 && currentBytes + incomingBytes > maxBytes) {
      const oldestKey = entries.keys().next().value;
      if (oldestKey === undefined) break;
      const oldest = entries.get(oldestKey);
      entries.delete(oldestKey);
      sessionImageMeta.delete(oldestKey);
      sessionImageEntryCache.delete(oldestKey);
      evicted.push(oldestKey);
      if (oldest) {
        currentBytes = Math.max(0, currentBytes - oldest.bytes);
        safeRevokeEntry(oldest);
      }
    }
    return evicted;
  }

  function get(key: string, sessionId?: string): string | undefined {
    trackKey(key);
    const entry = entries.get(key);
    if (!entry) return undefined;
    if (sessionId) {
      noteActiveSession(sessionId);
      if (!entry.sessions) entry.sessions = new Set();
      entry.sessions.add(sessionId);
    }
    touch(key, entry);
    return entry.url;
  }

  function peek(key: string): string | undefined {
    return entries.get(key)?.url;
  }

  function putBytesInternal(
    key: string,
    bytes: Uint8Array,
    mediaType = "application/octet-stream",
    sessionId?: string,
    notify = true,
  ): { url: string; evicted: string[] } {
    noteActiveSession(sessionId);
    const existing = entries.get(key);
    if (existing) {
      if (sessionId) {
        if (!existing.sessions) existing.sessions = new Set();
        existing.sessions.add(sessionId);
      }
      touch(key, existing);
      return { url: existing.url, evicted: [] };
    }
    const byteLength = bytes.byteLength;
    const evicted = evictToFit(byteLength);
    const blob = new Blob([bytes as BlobPart], {
      type: mediaType || "application/octet-stream",
    });
    const url = createUrl(blob);
    const sessions = sessionId ? new Set([sessionId]) : undefined;
    entries.set(key, { url, bytes: byteLength, mediaType, isObjectUrl: true, sessions });
    sessionImageEntryCache.delete(key);
    currentBytes += byteLength;
    if (notify) {
      batch(() => {
        for (const k of evicted) evictKeySignal(k);
        bumpKey(key);
        bumpGlobal();
      });
    }
    return { url, evicted };
  }

  function putBytes(
    key: string,
    bytes: Uint8Array,
    mediaType = "application/octet-stream",
    sessionId?: string,
  ): string {
    return putBytesInternal(key, bytes, mediaType, sessionId, true).url;
  }

  function putDataUrlInternal(
    key: string,
    dataUrl: string,
    byteLength: number,
    mediaType: string,
    sessionId?: string,
    notify = true,
  ): { url: string; evicted: string[] } {
    noteActiveSession(sessionId);
    const existing = entries.get(key);
    if (existing) {
      if (sessionId) {
        if (!existing.sessions) existing.sessions = new Set();
        existing.sessions.add(sessionId);
      }
      touch(key, existing);
      return { url: existing.url, evicted: [] };
    }
    const evicted = evictToFit(byteLength);
    const sessions = sessionId ? new Set([sessionId]) : undefined;
    entries.set(key, { url: dataUrl, bytes: byteLength, mediaType, isObjectUrl: false, sessions });
    sessionImageEntryCache.delete(key);
    currentBytes += byteLength;
    if (notify) {
      batch(() => {
        for (const k of evicted) evictKeySignal(k);
        bumpKey(key);
        bumpGlobal();
      });
    }
    return { url: dataUrl, evicted };
  }

  function putDataUrl(
    key: string,
    dataUrl: string,
    byteLength: number,
    mediaType: string,
    sessionId?: string,
  ): string {
    return putDataUrlInternal(key, dataUrl, byteLength, mediaType, sessionId, true).url;
  }

  function putBase64Internal(
    key: string,
    base64: string,
    mediaType = "image/jpeg",
    sessionId?: string,
    notify = true,
  ): { url: string; evicted: string[] } {
    noteActiveSession(sessionId);
    const existing = entries.get(key);
    if (existing) {
      if (sessionId) {
        if (!existing.sessions) existing.sessions = new Set();
        existing.sessions.add(sessionId);
      }
      touch(key, existing);
      return { url: existing.url, evicted: [] };
    }
    const bytes = base64ToBytes(base64);
    return putBytesInternal(key, bytes, mediaType, sessionId, notify);
  }

  function putBase64(
    key: string,
    base64: string,
    mediaType = "image/jpeg",
    sessionId?: string,
  ): string {
    return putBase64Internal(key, base64, mediaType, sessionId, true).url;
  }

  function evict(key: string): boolean {
    const entry = entries.get(key);
    sessionImageMeta.delete(key);
    sessionImageEntryCache.delete(key);
    if (!entry) return false;
    entries.delete(key);
    currentBytes = Math.max(0, currentBytes - entry.bytes);
    safeRevokeEntry(entry);
    batch(() => {
      evictKeySignal(key);
      bumpGlobal();
    });
    return true;
  }

  function evictSession(sessionId: string): number {
    if (!sessionId) return 0;
    rememberEvictedSession(sessionId);
    const affectedKeys = new Set<string>();
    let cancelledFlight = false;
    for (const [sha, pending] of [...inFlight.entries()]) {
      if (!pending.sessions.has(sessionId)) continue;
      pending.sessions.delete(sessionId);
      if (pending.hadSession && pending.sessions.size === 0) {
        clearTimeout(pending.timer);
        inFlight.delete(sha);
        affectedKeys.add(`sha256:${sha}`);
        cancelledFlight = true;
      }
    }
    const sessionImgPrefix = `session-img:${sessionId}:`;
    for (const [key, pending] of [...sessionImageInFlight.entries()]) {
      if (pending.sessionId !== sessionId) continue;
      clearTimeout(pending.timer);
      sessionImageInFlight.delete(key);
      affectedKeys.add(key);
      cancelledFlight = true;
      for (const resolve of pending.resolvers) {
        resolve({ ok: false, error: "Session changed" });
      }
    }
    for (const key of [...sessionImageErrors.keys()]) {
      if (key.startsWith(sessionImgPrefix)) {
        sessionImageErrors.delete(key);
        affectedKeys.add(key);
      }
    }
    for (const key of [...keySignals.keys()]) {
      if (key.startsWith(sessionImgPrefix)) {
        affectedKeys.add(key);
      }
    }
    let removed = 0;
    if (entries.size > 0) {
      for (const [key, entry] of [...entries.entries()]) {
        if (!entry.sessions?.has(sessionId)) continue;
        entry.sessions.delete(sessionId);
        if (entry.sessions.size === 0) {
          entries.delete(key);
          sessionImageMeta.delete(key);
          sessionImageEntryCache.delete(key);
          currentBytes = Math.max(0, currentBytes - entry.bytes);
          safeRevokeEntry(entry);
          affectedKeys.add(key);
          removed++;
        }
      }
    }
    if (removed > 0 || cancelledFlight || affectedKeys.size > 0) {
      batch(() => {
        for (const k of affectedKeys) evictKeySignal(k);
        bumpGlobal();
      });
    }
    return removed;
  }

  function clear() {
    const hadState =
      inFlight.size > 0 ||
      failedShas.size > 0 ||
      sessionImageInFlight.size > 0 ||
      sessionImageErrors.size > 0 ||
      entries.size > 0;
    for (const pending of inFlight.values()) {
      clearTimeout(pending.timer);
    }
    inFlight.clear();
    failedShas.clear();
    for (const pending of sessionImageInFlight.values()) {
      clearTimeout(pending.timer);
      for (const resolve of pending.resolvers) {
        resolve({ ok: false, error: "Cache cleared" });
      }
    }
    sessionImageInFlight.clear();
    sessionImageErrors.clear();
    sessionImageMeta.clear();
    sessionImageEntryCache.clear();
    evictedSessions.clear();
    for (const entry of entries.values()) {
      safeRevokeEntry(entry);
    }
    entries.clear();
    currentBytes = 0;
    const oldSignals = [...keySignals.values()];
    keySignals.clear();
    if (hadState || oldSignals.length > 0) {
      batch(() => {
        for (const [, set] of oldSignals) set((v) => v + 1);
        bumpGlobal();
      });
    }
  }

  function requestBlob(
    sha256: string,
    send?: (cmd: DaemonCommand) => void,
    sessionId?: string,
  ): string | undefined {
    if (!sha256) return undefined;
    noteActiveSession(sessionId);
    const key = `sha256:${sha256}`;
    const cached = get(key, sessionId);
    if (cached) return cached;
    const existingFlight = inFlight.get(sha256);
    if (existingFlight) {
      if (sessionId) {
        existingFlight.sessions.add(sessionId);
        existingFlight.hadSession = true;
      }
      return undefined;
    }
    if (!send || failedShas.has(sha256)) {
      return undefined;
    }
    const requestId = `blob_${++reqSeq}`;
    const timer = setTimeout(() => {
      const cur = inFlight.get(sha256);
      if (cur?.requestId === requestId) {
        inFlight.delete(sha256);
        failedShas.set(sha256, "Image request timed out");
        notifyKey(key);
      }
    }, requestTimeoutMs);
    inFlight.set(sha256, {
      requestId,
      timer,
      sessions: sessionId ? new Set([sessionId]) : new Set(),
      hadSession: Boolean(sessionId),
    });
    send({
      type: "get_blob",
      sha256,
      requestId,
      ...(sessionId ? { sessionId } : {}),
    });
    return undefined;
  }

  function retryBlob(
    sha256: string,
    send?: (cmd: DaemonCommand) => void,
    sessionId?: string,
  ): string | undefined {
    if (!sha256) return undefined;
    failedShas.delete(sha256);
    notifyKey(`sha256:${sha256}`);
    return requestBlob(sha256, send, sessionId);
  }

  function noteBlobData(msg: {
    sha256?: string;
    requestId?: string;
    sessionId?: string;
    mediaType?: string;
    mimeType?: string;
    data?: string;
    error?: string;
  }): string | undefined {
    let sha = typeof msg.sha256 === "string" ? msg.sha256 : "";
    if (!sha && msg.requestId) {
      for (const [candidate, pending] of inFlight.entries()) {
        if (pending.requestId === msg.requestId) {
          sha = candidate;
          break;
        }
      }
    }
    if (!sha) return undefined;
    const pending = inFlight.get(sha);
    if (pending) {
      clearTimeout(pending.timer);
      inFlight.delete(sha);
    }
    if (msg.error || typeof msg.data !== "string" || !msg.data) {
      if (msg.error && msg.error !== "Host busy") {
        failedShas.set(sha, msg.error);
      } else if (!msg.error) {
        failedShas.set(sha, "Image unavailable");
      }
      notifyKey(`sha256:${sha}`);
      return undefined;
    }
    const sessionsToAttach = new Set<string>();
    if (pending) {
      for (const sid of pending.sessions) {
        if (!evictedSessions.has(sid)) sessionsToAttach.add(sid);
      }
    }
    if (typeof msg.sessionId === "string" && msg.sessionId) {
      if (!evictedSessions.has(msg.sessionId)) {
        sessionsToAttach.add(msg.sessionId);
      } else if (!pending) {
        return undefined;
      }
    }
    if (pending?.hadSession && sessionsToAttach.size === 0) {
      return undefined;
    }
    failedShas.delete(sha);
    const mediaType = msg.mediaType || msg.mimeType || "image/png";
    const key = `sha256:${sha}`;
    const alreadyCached = entries.has(key);
    const firstSid = sessionsToAttach.values().next().value;
    let url: string;
    try {
      url = putBase64(key, msg.data, mediaType, firstSid);
    } catch {
      const approxBytes = Math.ceil((msg.data.length * 3) / 4);
      url = putDataUrl(key, `data:${mediaType};base64,${msg.data}`, approxBytes, mediaType, firstSid);
    }
    if (pending && alreadyCached) {
      notifyKey(key);
    }
    if (sessionsToAttach.size > 1) {
      const entry = entries.get(key);
      if (entry) {
        if (!entry.sessions) entry.sessions = new Set();
        for (const sid of sessionsToAttach) entry.sessions.add(sid);
      }
    }
    return url;
  }

  function getSessionImage(sessionId: string, path: string): SessionImageEntry | undefined {
    if (!sessionId || !path) return undefined;
    const key = sessionImgCacheKey(sessionId, path);
    trackKey(key);
    const entry = entries.get(key);
    if (!entry) return undefined;
    noteActiveSession(sessionId);
    if (!entry.sessions) entry.sessions = new Set();
    entry.sessions.add(sessionId);
    touch(key, entry);
    const cached = sessionImageEntryCache.get(key);
    if (cached && cached.url === entry.url) return cached;
    const meta = sessionImageMeta.get(key);
    const built: SessionImageEntry = {
      url: entry.url,
      mediaType: meta?.mediaType || entry.mediaType,
      bytes: meta?.bytes ?? entry.bytes,
      ...(meta?.width ? { width: meta.width } : {}),
      ...(meta?.height ? { height: meta.height } : {}),
      ...(meta?.sha256 ? { sha256: meta.sha256 } : {}),
    };
    sessionImageEntryCache.set(key, built);
    return built;
  }

  function getSessionImageError(sessionId: string, path: string): string | undefined {
    if (!sessionId || !path) return undefined;
    const key = sessionImgCacheKey(sessionId, path);
    trackKey(key);
    return sessionImageErrors.get(key);
  }

  function isSessionImageLoading(sessionId: string, path: string): boolean {
    if (!sessionId || !path) return false;
    const key = sessionImgCacheKey(sessionId, path);
    trackKey(key);
    return sessionImageInFlight.has(key);
  }

  function resolveSessionImage(
    sessionId: string,
    path: string,
    send?: (cmd: DaemonCommand) => void,
    opts?: { forceRetry?: boolean },
  ): Promise<SessionImageResult> {
    if (!sessionId || !path) {
      return Promise.resolve({ ok: false, error: "Image unavailable" });
    }
    noteActiveSession(sessionId);
    const cacheKey = sessionImgCacheKey(sessionId, path);
    if (!opts?.forceRetry) {
      const cached = untrack(() => getSessionImage(sessionId, path));
      if (cached) return Promise.resolve({ ok: true, entry: cached });
      const prevErr = sessionImageErrors.get(cacheKey);
      if (prevErr) return Promise.resolve({ ok: false, error: prevErr });
    } else {
      sessionImageErrors.delete(cacheKey);
    }

    const existingFlight = sessionImageInFlight.get(cacheKey);
    if (existingFlight) {
      return new Promise<SessionImageResult>((resolve) => {
        existingFlight.resolvers.push(resolve);
      });
    }

    if (!send) {
      return Promise.resolve({ ok: false, error: "Not connected to host" });
    }

    const requestId = `simg_${++reqSeq}`;
    return new Promise<SessionImageResult>((resolve) => {
      const timer = setTimeout(() => {
        const cur = sessionImageInFlight.get(cacheKey);
        if (cur?.requestId !== requestId) return;
        sessionImageInFlight.delete(cacheKey);
        const err = "Image request timed out";
        sessionImageErrors.set(cacheKey, err);
        notifyKey(cacheKey);
        for (const r of cur.resolvers) r({ ok: false, error: err });
      }, requestTimeoutMs);

      sessionImageInFlight.set(cacheKey, {
        requestId,
        cacheKey,
        sessionId,
        path,
        timer,
        resolvers: [resolve],
      });
      notifyKey(cacheKey);
      send({
        type: "get_session_image",
        sessionId,
        path,
        requestId,
      });
    });
  }

  function noteSessionImageData(msg: {
    requestId?: string;
    sessionId?: string;
    path?: string;
    mediaType?: string;
    data?: string;
    sha256?: string;
    width?: number;
    height?: number;
    bytes?: number;
    error?: string;
  }): SessionImageEntry | undefined {
    let pending: InFlightSessionImage | undefined;
    if (msg.requestId) {
      for (const candidate of sessionImageInFlight.values()) {
        if (candidate.requestId === msg.requestId) {
          pending = candidate;
          break;
        }
      }
    }
    const sid = pending?.sessionId || (typeof msg.sessionId === "string" ? msg.sessionId : "");
    const imgPath = pending?.path || (typeof msg.path === "string" ? msg.path : "");
    if (!sid || !imgPath) return undefined;
    const cacheKey = pending?.cacheKey || sessionImgCacheKey(sid, imgPath);
    if (!pending) {
      pending = sessionImageInFlight.get(cacheKey);
    }
    if (pending) {
      clearTimeout(pending.timer);
      sessionImageInFlight.delete(cacheKey);
    }

    const finishErr = (errText: string): undefined => {
      if (errText !== "Host busy") {
        sessionImageErrors.set(cacheKey, errText);
      }
      notifyKey(cacheKey);
      if (pending) {
        for (const r of pending.resolvers) r({ ok: false, error: errText });
      }
      return undefined;
    };

    if (msg.error || typeof msg.data !== "string" || !msg.data) {
      return finishErr(msg.error || "Image unavailable");
    }

    if (evictedSessions.has(sid)) {
      if (pending) {
        for (const r of pending.resolvers) r({ ok: false, error: "Session changed" });
      }
      return undefined;
    }

    sessionImageErrors.delete(cacheKey);
    const mediaType =
      typeof msg.mediaType === "string" && msg.mediaType.startsWith("image/")
        ? msg.mediaType
        : "image/png";
    const decoded = base64ToBytes(msg.data);
    const byteLen =
      typeof msg.bytes === "number" && Number.isFinite(msg.bytes) && msg.bytes > 0
        ? Math.round(msg.bytes)
        : decoded.byteLength;
    let putRes: { url: string; evicted: string[] };
    const canObjectUrl =
      options.createObjectURL != null ||
      (typeof URL !== "undefined" && typeof URL.createObjectURL === "function");
    if (canObjectUrl) {
      try {
        putRes = putBytesInternal(cacheKey, decoded, mediaType, sid, false);
      } catch {
        putRes = putDataUrlInternal(
          cacheKey,
          `data:${mediaType};base64,${msg.data}`,
          byteLen,
          mediaType,
          sid,
          false,
        );
      }
    } else {
      putRes = putDataUrlInternal(
        cacheKey,
        `data:${mediaType};base64,${msg.data}`,
        byteLen,
        mediaType,
        sid,
        false,
      );
    }
    const width =
      typeof msg.width === "number" && Number.isFinite(msg.width) && msg.width > 0
        ? Math.round(msg.width)
        : undefined;
    const height =
      typeof msg.height === "number" && Number.isFinite(msg.height) && msg.height > 0
        ? Math.round(msg.height)
        : undefined;
    const sha256 = typeof msg.sha256 === "string" && msg.sha256 ? msg.sha256 : undefined;
    const meta: Omit<SessionImageEntry, "url"> = {
      mediaType,
      bytes: byteLen,
      ...(width ? { width } : {}),
      ...(height ? { height } : {}),
      ...(sha256 ? { sha256 } : {}),
    };
    const resultEntry: SessionImageEntry = { url: putRes.url, ...meta };
    sessionImageMeta.set(cacheKey, meta);
    sessionImageEntryCache.set(cacheKey, resultEntry);
    batch(() => {
      for (const k of putRes.evicted) evictKeySignal(k);
      bumpKey(cacheKey);
      bumpGlobal();
    });

    if (pending) {
      for (const r of pending.resolvers) r({ ok: true, entry: resultEntry });
    }
    return resultEntry;
  }

  function internContentBlock(block: ContentBlock, sessionId?: string): ContentBlock {
    if (block.type !== "image" || !block.imageData) return block;
    if (typeof URL === "undefined" || typeof URL.createObjectURL !== "function") {
      return block;
    }
    const mime = block.imageMime || "image/jpeg";
    const key = block.imageSha256
      ? `sha256:${block.imageSha256}`
      : block.blobKey || fastInlineBlobKey(block.imageData, mime);
    try {
      putBase64(key, block.imageData, mime, sessionId);
      const next: ContentBlock = {
        ...block,
        blobKey: key,
      };
      delete next.imageData;
      return next;
    } catch {
      return block;
    }
  }

  function internMessages(messages: ChatMessage[], sessionId?: string): ChatMessage[] {
    let mutatedAny = false;
    const out = messages.map((m) => {
      let blockMutated = false;
      const nextBlocks = m.blocks.map((b) => {
        if (b.type !== "image" || !b.imageData) return b;
        const nextB = internContentBlock(b, sessionId);
        if (nextB !== b) blockMutated = true;
        return nextB;
      });
      if (!blockMutated) return m;
      mutatedAny = true;
      return { ...m, blocks: nextBlocks };
    });
    return mutatedAny ? out : messages;
  }

  function resolveImageBlock(
    block: ContentBlock,
    send?: (cmd: DaemonCommand) => void,
    sessionId?: string,
  ): string | undefined {
    if (block.blobKey) {
      const hit = get(block.blobKey, sessionId);
      if (hit) return hit;
    }
    if (block.imageSha256) {
      const hit = get(`sha256:${block.imageSha256}`, sessionId);
      if (hit) return hit;
    }
    if (block.imageData) {
      const mime = block.imageMime || "image/jpeg";
      const key = block.imageSha256
        ? `sha256:${block.imageSha256}`
        : block.blobKey || fastInlineBlobKey(block.imageData, mime);
      trackKey(key);
      try {
        const res = untrack(() =>
          putBase64Internal(key, block.imageData!, mime, sessionId, false),
        );
        if (res.evicted.length > 0) {
          queueMicrotask(() => {
            batch(() => {
              for (const k of res.evicted) evictKeySignal(k);
              bumpGlobal();
            });
          });
        }
        block.blobKey = key;
        block.imageData = undefined;
        return res.url;
      } catch {
        return `data:${mime};base64,${block.imageData}`;
      }
    }
    if (block.imageSha256) {
      return requestBlob(block.imageSha256, send, sessionId);
    }
    return undefined;
  }

  return {
    get,
    peek,
    putBytes,
    putBase64,
    evict,
    evictSession,
    clear,
    requestBlob,
    retryBlob,
    noteBlobData,
    getSessionImage,
    getSessionImageError,
    isSessionImageLoading,
    resolveSessionImage,
    noteSessionImageData,
    internContentBlock,
    internMessages,
    resolveImageBlock,
    totalBytes: () => currentBytes,
    size: () => entries.size,
    maxBytes,
    version,
    isLoading: (sha256: string) => {
      trackKey(`sha256:${sha256}`);
      return inFlight.has(sha256);
    },
    blobError: (sha256: string) => {
      trackKey(`sha256:${sha256}`);
      return failedShas.get(sha256);
    },
  };
}

export const sharedBlobUrlCache = createBlobUrlCache();
