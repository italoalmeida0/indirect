import type { Server, ServerWebSocket } from "bun";
import webpush from "web-push";
import { db, stmts, type SessionRow } from "../db";
import { GATEWAY_SECRET, PUBLIC_URL } from "../config";
import { b64Decode, jwtVerify, sha256Hex } from "../crypto";
import { listSubscriptions, sendTurnPush, validatePushEndpoint, type TurnPush } from "../push";
import { assertSessionPolicy } from "../auth-policy";

export type WsData =
  | {
      type: "daemon";
      hostId: string;
      userId: string;
      tokenHash: string;
      updating?: boolean;
      /** Next full revalidation deadline (host row + token + owner). The
       *  owner's account status is re-read on EVERY inbound frame. */
      revalidateAt: number;
    }
  | {
      type: "client";
      userId: string;
      jti: string;
      family: string;
      accessExpiresAt: number;
      expiresAt: number;
      /** Next session revalidation deadline (see CLIENT_RECHECK_MS). */
      revalidateAt: number;
    };

const daemons = new Map<string, ServerWebSocket<WsData>>();
const clientsByUserId = new Map<string, Set<ServerWebSocket<WsData>>>();
const clientExpiryTimers = new WeakMap<ServerWebSocket<WsData>, ReturnType<typeof setTimeout>>();

export interface DaemonFileRangeHead {
  status: number;
  name: string;
  path: string;
  relPath: string;
  kind: string;
  mediaType: string;
  totalBytes: number;
  start: number;
  end: number;
  length: number;
  partial: boolean;
  modTimeMs: number;
  error: string;
  isDir?: boolean;
  resolvedPath?: string;
}

interface PendingDaemonFileStream {
  requestId: string;
  hostId: string;
  userId: string;
  daemonWs: ServerWebSocket<WsData>;
  headOnly: boolean;
  headSettled: boolean;
  closed: boolean;
  resolveHead: (head: DaemonFileRangeHead) => void;
  controller: ReadableStreamDefaultController<Uint8Array> | null;
  pendingChunks: Uint8Array[];
  queuedBytes: number;
  pendingClose: boolean;
  pendingError: string | null;
  timer: ReturnType<typeof setTimeout> | null;
  onAbort?: () => void;
  signal?: AbortSignal;
}

const FILE_STREAM_HEAD_TIMEOUT_MS = 15_000;
const FILE_STREAM_CHUNK_TIMEOUT_MS = 30_000;
const MAX_CONCURRENT_FILE_STREAMS_GLOBAL = 64;
const MAX_CONCURRENT_FILE_STREAMS_PER_USER = 12;
const MAX_FILE_STREAM_BUFFER_BYTES = 8 * 1024 * 1024;
const pendingFileStreams = new Map<string, PendingDaemonFileStream>();

function makeFileStreamErrorHead(
  status: number,
  path: string,
  error: string,
  extra?: { isDir?: boolean; relPath?: string; resolvedPath?: string },
): DaemonFileRangeHead {
  return {
    status,
    name: "",
    path,
    relPath: extra?.relPath ?? "",
    kind: "",
    mediaType: "application/octet-stream",
    totalBytes: 0,
    start: 0,
    end: -1,
    length: 0,
    partial: false,
    modTimeMs: 0,
    error,
    ...(extra?.isDir ? { isDir: true } : {}),
    ...(extra?.resolvedPath ? { resolvedPath: extra.resolvedPath } : {}),
  };
}

function cleanupPendingFileStream(entry: PendingDaemonFileStream): void {
  if (entry.timer !== null) {
    clearTimeout(entry.timer);
    entry.timer = null;
  }
  pendingFileStreams.delete(entry.requestId);
  if (entry.signal && entry.onAbort) {
    try {
      entry.signal.removeEventListener("abort", entry.onAbort);
    } catch {}
  }
}

function sendCancelFileRead(daemonWs: ServerWebSocket<WsData>, requestId: string): void {
  try {
    daemonWs.send(JSON.stringify({ type: "cancel_file_read", requestId }));
  } catch {}
}

function failPendingFileStream(
  entry: PendingDaemonFileStream,
  status: number,
  message: string,
  extra?: { isDir?: boolean; relPath?: string; resolvedPath?: string },
): void {
  if (entry.closed) return;
  entry.closed = true;
  entry.pendingChunks = [];
  entry.queuedBytes = 0;
  cleanupPendingFileStream(entry);
  if (!entry.headSettled) {
    entry.headSettled = true;
    entry.resolveHead(makeFileStreamErrorHead(status, extra?.resolvedPath ?? "", message, extra));
  }
  if (entry.controller) {
    try {
      entry.controller.error(new Error(message));
    } catch {}
    entry.controller = null;
  } else {
    entry.pendingError = message;
  }
}

function failDaemonFileStreams(hostId: string, reason: string): void {
  for (const entry of [...pendingFileStreams.values()]) {
    if (entry.hostId === hostId) {
      failPendingFileStream(entry, 503, reason);
    }
  }
}

function failDaemonFileStreamsBySocket(
  daemonWs: ServerWebSocket<WsData>,
  status: number,
  reason: string,
): void {
  for (const entry of [...pendingFileStreams.values()]) {
    if (entry.daemonWs === daemonWs) {
      failPendingFileStream(entry, status, reason);
    }
  }
}

function armFileStreamTimer(entry: PendingDaemonFileStream, ms: number, reason: string): void {
  if (entry.timer !== null) {
    clearTimeout(entry.timer);
  }
  entry.timer = setTimeout(() => {
    entry.timer = null;
    if (entry.closed) return;
    sendCancelFileRead(entry.daemonWs, entry.requestId);
    failPendingFileStream(entry, 504, reason);
  }, ms);
  entry.timer.unref();
}

function handleDaemonFileStreamFrame(
  ws: ServerWebSocket<WsData>,
  hostId: string,
  parsed: Record<string, unknown>,
): void {
  const reqId = typeof parsed.requestId === "string" ? parsed.requestId : "";
  if (!reqId) return;
  const entry = pendingFileStreams.get(reqId);
  if (!entry || entry.hostId !== hostId || entry.daemonWs !== ws || entry.closed) return;

  if (parsed.type === "error") {
    const isDir = parsed.isDir === true;
    const rawMsg =
      typeof parsed.message === "string"
        ? parsed.message
        : typeof parsed.error === "string"
          ? parsed.error
          : isDir
            ? "path is a directory"
            : "Host file stream error";
    const path = typeof parsed.path === "string" ? parsed.path : "";
    const relPath = typeof parsed.relPath === "string" ? parsed.relPath : "";
    const resolvedPath =
      typeof parsed.resolvedPath === "string" && parsed.resolvedPath
        ? parsed.resolvedPath
        : path || relPath;
    const status = isDir
      ? 400
      : /unknown command|unsupported|not implemented/i.test(rawMsg)
        ? 501
        : 502;
    failPendingFileStream(entry, status, rawMsg, {
      ...(isDir ? { isDir: true } : {}),
      ...(relPath ? { relPath } : {}),
      ...(resolvedPath ? { resolvedPath } : {}),
    });
    return;
  }

  if (parsed.type === "session_file_range_head") {
    const path = typeof parsed.path === "string" ? parsed.path : "";
    const relPath = typeof parsed.relPath === "string" ? parsed.relPath : "";
    const resolvedPath =
      typeof parsed.resolvedPath === "string" && parsed.resolvedPath
        ? parsed.resolvedPath
        : path || relPath;
    const head: DaemonFileRangeHead = {
      status: typeof parsed.status === "number" && Number.isFinite(parsed.status) ? parsed.status : 200,
      name: typeof parsed.name === "string" ? parsed.name : "",
      path,
      relPath,
      kind: typeof parsed.kind === "string" ? parsed.kind : "",
      mediaType: typeof parsed.mediaType === "string" && parsed.mediaType ? parsed.mediaType : "application/octet-stream",
      totalBytes: typeof parsed.totalBytes === "number" && Number.isFinite(parsed.totalBytes) ? parsed.totalBytes : 0,
      start: typeof parsed.start === "number" && Number.isFinite(parsed.start) ? parsed.start : 0,
      end: typeof parsed.end === "number" && Number.isFinite(parsed.end) ? parsed.end : -1,
      length: typeof parsed.length === "number" && Number.isFinite(parsed.length) ? parsed.length : 0,
      partial: parsed.partial === true,
      modTimeMs: typeof parsed.modTimeMs === "number" && Number.isFinite(parsed.modTimeMs) ? parsed.modTimeMs : 0,
      error: typeof parsed.error === "string" ? parsed.error : "",
      ...(parsed.isDir === true ? { isDir: true } : {}),
      ...(resolvedPath ? { resolvedPath } : {}),
    };
    if (!entry.headSettled) {
      entry.headSettled = true;
      entry.resolveHead(head);
    }
    if (entry.headOnly || head.isDir || head.error || head.status >= 400) {
      entry.closed = true;
      entry.pendingChunks = [];
      entry.queuedBytes = 0;
      cleanupPendingFileStream(entry);
      if (entry.controller) {
        try {
          entry.controller.close();
        } catch {}
        entry.controller = null;
      } else {
        entry.pendingClose = true;
      }
      return;
    }
    armFileStreamTimer(entry, FILE_STREAM_CHUNK_TIMEOUT_MS, "Timed out streaming file from host");
    return;
  }

  if (parsed.type === "session_file_range_chunk") {
    const errMsg = typeof parsed.error === "string" ? parsed.error : "";
    if (errMsg) {
      failPendingFileStream(entry, 502, errMsg);
      return;
    }
    if (parsed.cancelled === true) {
      entry.closed = true;
      entry.pendingChunks = [];
      entry.queuedBytes = 0;
      cleanupPendingFileStream(entry);
      if (entry.controller) {
        try {
          entry.controller.close();
        } catch {}
        entry.controller = null;
      } else {
        entry.pendingClose = true;
      }
      return;
    }
    if (typeof parsed.data === "string" && parsed.data.length > 0) {
      let bytes: Uint8Array;
      try {
        bytes = b64Decode(parsed.data);
      } catch {
        sendCancelFileRead(entry.daemonWs, entry.requestId);
        failPendingFileStream(entry, 502, "Malformed file chunk from host");
        return;
      }
      if (bytes.byteLength > 0) {
        if (entry.controller) {
          if (
            entry.controller.desiredSize !== null &&
            entry.controller.desiredSize - bytes.byteLength < -MAX_FILE_STREAM_BUFFER_BYTES
          ) {
            sendCancelFileRead(entry.daemonWs, entry.requestId);
            failPendingFileStream(entry, 504, "File stream consumer stalled");
            return;
          }
          try {
            entry.controller.enqueue(bytes);
          } catch {
            entry.closed = true;
            entry.pendingChunks = [];
            entry.queuedBytes = 0;
            cleanupPendingFileStream(entry);
            sendCancelFileRead(entry.daemonWs, entry.requestId);
            return;
          }
        } else {
          if (entry.queuedBytes + bytes.byteLength > MAX_FILE_STREAM_BUFFER_BYTES) {
            sendCancelFileRead(entry.daemonWs, entry.requestId);
            failPendingFileStream(entry, 504, "File stream buffer limit exceeded");
            return;
          }
          entry.pendingChunks.push(bytes);
          entry.queuedBytes += bytes.byteLength;
        }
      }
    }
    if (parsed.done === true) {
      entry.closed = true;
      cleanupPendingFileStream(entry);
      if (entry.controller) {
        try {
          entry.controller.close();
        } catch {}
        entry.controller = null;
      } else {
        entry.pendingClose = true;
      }
      return;
    }
    armFileStreamTimer(entry, FILE_STREAM_CHUNK_TIMEOUT_MS, "Timed out streaming file from host");
  }
}

/** Check whether a user session row (or its active refresh-rotation family) is
 *  still active, unrevoked, unexpired, and policy-valid. */
export function isSessionUsableForStream(userId: string, jti: string, family?: string): boolean {
  if (usableSession(userId, jti, Number.MAX_SAFE_INTEGER) !== null) {
    return true;
  }
  const fam = typeof family === "string" ? family.trim() : "";
  if (!fam) return false;
  const user = stmts.userById.get(userId);
  if (!user || user.status !== "active") return false;
  const now = Date.now();
  const activeRows = stmtActiveSessionsByFamily.all(userId, fam, now, now);
  for (const row of activeRows) {
    try {
      assertSessionPolicy(user, row);
      return true;
    } catch {}
  }
  return false;
}

/**
 * Opens an on-demand byte-range file stream from the user's connected daemon
 * over the existing relay WebSocket without broadcasting internal chunks to
 * browser tabs. Cancelling the returned stream or aborting `signal` immediately
 * notifies the daemon via `cancel_file_read`.
 */
export async function openDaemonFileRangeStream(opts: {
  hostId: string;
  userId: string;
  sessionId?: string;
  projectId?: string;
  path: string;
  hasRange: boolean;
  start: number;
  end: number;
  suffix: number;
  headOnly: boolean;
  signal?: AbortSignal;
}): Promise<{ head: DaemonFileRangeHead; stream: ReadableStream<Uint8Array> | null }> {
  if (opts.signal?.aborted) {
    return {
      head: makeFileStreamErrorHead(499, opts.path, "Client aborted stream"),
      stream: null,
    };
  }
  if (updatingHosts.has(opts.hostId)) {
    return {
      head: makeFileStreamErrorHead(503, opts.path, "Remote host is updating"),
      stream: null,
    };
  }
  const daemonWs = daemons.get(opts.hostId);
  if (!daemonWs || daemonWs.data.type !== "daemon" || daemonWs.data.userId !== opts.userId || !daemonLive(daemonWs)) {
    return {
      head: makeFileStreamErrorHead(503, opts.path, "Remote host is offline"),
      stream: null,
    };
  }
  if (pendingFileStreams.size >= MAX_CONCURRENT_FILE_STREAMS_GLOBAL) {
    return {
      head: makeFileStreamErrorHead(429, opts.path, "Too many concurrent file streams"),
      stream: null,
    };
  }
  let userStreamCount = 0;
  for (const active of pendingFileStreams.values()) {
    if (active.userId === opts.userId) userStreamCount++;
  }
  if (userStreamCount >= MAX_CONCURRENT_FILE_STREAMS_PER_USER) {
    return {
      head: makeFileStreamErrorHead(429, opts.path, "Too many concurrent file streams"),
      stream: null,
    };
  }

  const requestId = `fstream_${crypto.randomUUID()}`;
  let resolveHead!: (head: DaemonFileRangeHead) => void;
  const headPromise = new Promise<DaemonFileRangeHead>((resolve) => {
    resolveHead = resolve;
  });

  const entry: PendingDaemonFileStream = {
    requestId,
    hostId: opts.hostId,
    userId: opts.userId,
    daemonWs,
    headOnly: opts.headOnly,
    headSettled: false,
    closed: false,
    resolveHead,
    controller: null,
    pendingChunks: [],
    queuedBytes: 0,
    pendingClose: false,
    pendingError: null,
    timer: null,
    signal: opts.signal,
  };

  const stream = opts.headOnly
    ? null
    : new ReadableStream<Uint8Array>(
        {
          start(controller) {
            entry.controller = controller;
            if (entry.pendingChunks.length > 0) {
              const queued = entry.pendingChunks;
              entry.pendingChunks = [];
              entry.queuedBytes = 0;
              for (const c of queued) {
                try {
                  controller.enqueue(c);
                } catch {
                  entry.closed = true;
                  entry.controller = null;
                  cleanupPendingFileStream(entry);
                  sendCancelFileRead(daemonWs, requestId);
                  return;
                }
              }
            }
            if (entry.pendingError) {
              controller.error(new Error(entry.pendingError));
              entry.controller = null;
            } else if (entry.pendingClose) {
              controller.close();
              entry.controller = null;
            }
          },
          cancel() {
            if (entry.closed) return;
            entry.closed = true;
            entry.controller = null;
            entry.pendingChunks = [];
            entry.queuedBytes = 0;
            cleanupPendingFileStream(entry);
            sendCancelFileRead(daemonWs, requestId);
          },
        },
        {
          highWaterMark: 0,
          size(chunk) {
            return chunk?.byteLength ?? 0;
          },
        },
      );

  if (opts.signal) {
    entry.onAbort = () => {
      if (entry.closed) return;
      sendCancelFileRead(daemonWs, requestId);
      failPendingFileStream(entry, 499, "Client aborted stream");
    };
    opts.signal.addEventListener("abort", entry.onAbort, { once: true });
  }

  pendingFileStreams.set(requestId, entry);
  armFileStreamTimer(entry, FILE_STREAM_HEAD_TIMEOUT_MS, "Timed out waiting for host file metadata");

  try {
    daemonWs.send(
      JSON.stringify({
        type: "get_session_file_range",
        requestId,
        ...(opts.sessionId ? { sessionId: opts.sessionId } : {}),
        ...(opts.projectId ? { projectId: opts.projectId } : {}),
        path: opts.path,
        hasRange: opts.hasRange,
        start: opts.start,
        end: opts.end,
        suffix: opts.suffix,
        headOnly: opts.headOnly,
      }),
    );
  } catch {
    failPendingFileStream(entry, 503, "Remote host is offline");
  }

  const head = await headPromise;
  if (head.isDir || head.error || head.status >= 400 || opts.headOnly) {
    return { head, stream: null };
  }
  return { head, stream };
}

/**
 * Revocation is normally pushed into the relay by the mutating route
 * (auth.ts / routes/*), which removes the sockets before closing them.
 * This recheck is the safety net for revocation that happens OUTSIDE this
 * process — a second gateway, an operator editing the database, a restored
 * backup — so an already-open socket cannot outlive its session row by a
 * full access-token lifetime. One primary-key read per socket per second.
 */
const CLIENT_RECHECK_MS = (() => {
  const raw = Number.parseInt(process.env.RELAY_RECHECK_WINDOW_MS ?? "", 10);
  return Number.isFinite(raw) && raw >= 20 && raw <= 60_000 ? raw : 1000;
})();

/** A daemon revalidates its host row + token at most once per second. The
 *  owner's account status is checked on every inbound frame instead. */
const DAEMON_REVALIDATE_MS = CLIENT_RECHECK_MS;

interface DaemonTokenRow {
  id: string;
  user_id: string;
  status: string;
}

// Prepared once: these gates run on hot paths (every daemon frame, every
// client recheck) and must never pay for statement compilation.
/** Daemon token -> host + owner status (connect / re-pair handshake). */
const stmtDaemonToken = db.prepare<DaemonTokenRow, [string]>(
  `SELECT h.id, h.user_id, u.status FROM remote_hosts h
     JOIN users u ON u.id = h.user_id
    WHERE h.daemon_token_hash = ?`,
);
/** Host still exists for this user, still owns this token, account active. */
const stmtDaemonOwned = db.prepare<{ id: string }, [string, string, string]>(
  `SELECT h.id FROM remote_hosts h
     JOIN users u ON u.id = h.user_id
    WHERE h.id = ? AND h.user_id = ? AND h.daemon_token_hash = ? AND u.status = 'active'`,
);
/** O(1) primary-key lookup: the per-frame gate on every daemon socket. */
const stmtUserStatus = db.prepare<{ status: string }, [string]>(
  "SELECT status FROM users WHERE id = ?",
);
/** Active, non-revoked, unexpired sessions in a refresh-rotation family. */
const stmtActiveSessionsByFamily = db.prepare<SessionRow, [string, string, number, number]>(
  `SELECT * FROM sessions
    WHERE user_id = ? AND family = ? AND revoked = 0 AND expires_at > ? AND abs_expires_at > ?
    ORDER BY last_used_at DESC`,
);

/** A session row that still authorizes a socket: same user, not revoked,
 *  inside both expiry windows, owner account still active. */
function usableSession(userId: string, jti: string, accessExpiresAt: number): SessionRow | null {
  const session = stmts.sessionByJti.get(jti);
  if (!session || session.user_id !== userId) return null;
  const now = Date.now();
  if (session.revoked || session.expires_at <= now || session.abs_expires_at <= now) return null;
  if (accessExpiresAt <= now) return null;
  const user = stmts.userById.get(userId);
  if (user?.status !== "active") return null;
  try { assertSessionPolicy(user, session); } catch { return null; }
  return session;
}

/** Drop a client socket from the registry (and its expiry timer). */
function unregisterClient(ws: ServerWebSocket<WsData>): void {
  if (ws.data.type !== "client") return;
  const clients = clientsByUserId.get(ws.data.userId);
  clients?.delete(ws);
  if (clients?.size === 0) clientsByUserId.delete(ws.data.userId);
  const timer = clientExpiryTimers.get(ws);
  if (timer) clearTimeout(timer);
  clientExpiryTimers.delete(ws);
}

/** Registry first, close second: no queued frame crosses the relay during
 *  the closing handshake. */
function disconnectClient(ws: ServerWebSocket<WsData>, reason: string): void {
  if (ws.data.type !== "client") return;
  unregisterClient(ws);
  try { ws.close(1008, reason); } catch {}
}

/** Refresh the sliding expiry at its previous deadline. Normal authenticated
 *  HTTP activity may have extended it since this socket was opened. */
function refreshClientExpiry(ws: ServerWebSocket<WsData>): boolean {
  if (ws.data.type !== "client") return false;
  try {
    const session = usableSession(ws.data.userId, ws.data.jti, ws.data.accessExpiresAt);
    if (session) {
      ws.data.expiresAt = Math.min(ws.data.accessExpiresAt, session.expires_at, session.abs_expires_at);
      ws.data.revalidateAt = Date.now() + CLIENT_RECHECK_MS;
      return true;
    }
  } catch (error) {
    console.error("[RELAY] session expiry check failed:", error instanceof Error ? error.name : "unknown");
  }
  disconnectClient(ws, Date.now() >= ws.data.expiresAt ? "session_expired" : "session_revoked");
  return false;
}

function scheduleClientExpiry(ws: ServerWebSocket<WsData>): void {
  if (ws.data.type !== "client") return;
  const previous = clientExpiryTimers.get(ws);
  if (previous) clearTimeout(previous);
  const timer = setTimeout(() => {
    if (ws.data.type !== "client" || !clientsByUserId.get(ws.data.userId)?.has(ws)) return;
    if (refreshClientExpiry(ws)) scheduleClientExpiry(ws);
  }, Math.max(0, Math.min(CLIENT_RECHECK_MS, ws.data.expiresAt - Date.now())));
  timer.unref();
  clientExpiryTimers.set(ws, timer);
}

function clientLive(ws: ServerWebSocket<WsData>): boolean {
  if (ws.data.type !== "client" || !clientsByUserId.get(ws.data.userId)?.has(ws)) return false;
  const now = Date.now();
  if (now >= ws.data.expiresAt) {
    if (!refreshClientExpiry(ws)) return false;
    scheduleClientExpiry(ws);
    return true;
  }
  if (now >= ws.data.revalidateAt) {
    ws.data.revalidateAt = now + CLIENT_RECHECK_MS;
    let authorized: boolean;
    try {
      authorized = usableSession(ws.data.userId, ws.data.jti, ws.data.accessExpiresAt) !== null;
    } catch (error) {
      // Storage failure is not authorization. Stop forwarding until the
      // client reconnects and the session can actually be verified again.
      console.error("[RELAY] session recheck failed:", error instanceof Error ? error.name : "unknown");
      disconnectClient(ws, "authorization_unavailable");
      return false;
    }
    if (!authorized) {
      disconnectClient(ws, "session_revoked");
      return false;
    }
  }
  return true;
}

/**
 * Revocation fan-out for client sockets.
 *
 * Every client socket is bound to the `sessions` row that authenticated it
 * (user + jti + rotation family), so callers can target one session, one
 * rotation family, or the whole user. ALL matching sockets are removed from
 * the in-memory registry BEFORE any close is requested: a revoked socket can
 * therefore never receive a queued daemon frame during the closing handshake.
 */
export function disconnectSessionSockets(
  userId: string,
  opts: { jti?: string; family?: string; exceptJti?: string } = {},
): void {
  const clients = clientsByUserId.get(userId);
  if (!clients) return;
  const doomed: ServerWebSocket<WsData>[] = [];
  for (const ws of clients) {
    if (ws.data.type !== "client") continue;
    if (opts.jti && ws.data.jti !== opts.jti) continue;
    if (opts.family && ws.data.family !== opts.family) continue;
    if (opts.exceptJti && ws.data.jti === opts.exceptJti) continue;
    doomed.push(ws);
  }
  if (doomed.length === 0) return;
  for (const ws of doomed) unregisterClient(ws);
  for (const ws of doomed) {
    try { ws.close(1008, "session_revoked"); } catch {}
  }
}

/** Registry + bookkeeping for a daemon socket that currently owns its host.
 *  Persists the host offline and tells the user's clients, exactly like the
 *  regular close handler. Returns true when this socket owned the host. */
function unregisterDaemon(ws: ServerWebSocket<WsData>): boolean {
  if (ws.data.type !== "daemon") return false;
  const { hostId, userId } = ws.data;
  if (daemons.get(hostId) !== ws) return false;
  daemons.delete(hostId);
  updatingHosts.delete(hostId);
  failDaemonFileStreams(hostId, "Remote host went offline");
  try {
    db.prepare("UPDATE remote_hosts SET status = 'offline', last_seen_at = ? WHERE id = ?").run(Date.now(), hostId);
  } catch (error) {
    console.error("[RELAY] could not persist host status:", error instanceof Error ? error.name : "unknown");
  }
  broadcastToUser(userId, { type: "host_status", hostId, status: "offline" });
  return true;
}

/**
 * Disconnect a daemon socket because its owner is no longer authorized.
 * NEVER sends the "shutdown" remote-kill frame: a banned account that is
 * unbanned must redial normally instead of the daemon self-terminating.
 * The socket leaves the registry before the close is requested.
 */
function dropDaemon(ws: ServerWebSocket<WsData>, reason: string): void {
  const hostId = ws.data.type === "daemon" ? ws.data.hostId : "";
  const owned = unregisterDaemon(ws);
  if (owned) console.log(`[RELAY] Daemon dropped: ${hostId} (${reason})`);
  try { ws.close(1008, reason); } catch {}
}

/**
 * Hot-path authorization for a daemon socket.
 *
 * The owner's account status is re-read from a prepared statement on EVERY
 * inbound frame (one primary-key lookup), so a ban stops daemon data even
 * when the ban happened outside this process. The host row and token are
 * revalidated once per DAEMON_REVALIDATE_MS.
 */
function daemonLive(ws: ServerWebSocket<WsData>): boolean {
  if (ws.data.type !== "daemon" || daemons.get(ws.data.hostId) !== ws) return false;
  const { hostId, userId, tokenHash } = ws.data;
  const now = Date.now();

  let status: string | undefined;
  try {
    status = stmtUserStatus.get(userId)?.status;
  } catch (error) {
    // Transient DB read failure: drop this frame without killing the socket.
    console.error("[RELAY] daemon account check failed:", error instanceof Error ? error.name : "unknown");
    return false;
  }
  if (status !== "active") {
    dropDaemon(ws, "account_unavailable");
    return false;
  }
  if (now >= ws.data.revalidateAt) {
    let owned: boolean;
    try {
      owned = stmtDaemonOwned.get(hostId, userId, tokenHash) !== null;
    } catch (error) {
      // Transient DB read failure: drop this frame without killing the socket;
      // keep revalidateAt untouched so the next frame retries ownership check.
      console.error("[RELAY] daemon host check failed:", error instanceof Error ? error.name : "unknown");
      return false;
    }
    if (!owned) {
      dropDaemon(ws, "account_unavailable");
      return false;
    }
    ws.data.revalidateAt = now + DAEMON_REVALIDATE_MS;
  }
  return true;
}

/** Bans/deletions disconnect daemons without a shutdown frame, so an unbanned
 *  daemon can reconnect normally. The owner check blocks reconnects meanwhile.
 *  Every socket leaves the registry before any close is requested. */
export function disconnectUserDaemons(userId: string): void {
  const doomed: ServerWebSocket<WsData>[] = [];
  for (const ws of daemons.values()) {
    if (ws.data.type !== "daemon" || ws.data.userId !== userId) continue;
    doomed.push(ws);
  }
  for (const [hostId, owner] of updatingHosts) if (owner === userId) updatingHosts.delete(hostId);
  for (const ws of doomed) unregisterDaemon(ws);
  for (const ws of doomed) {
    try { ws.close(1008, "account_unavailable"); } catch {}
  }
}

export function closeDaemonSocket(hostId: string): void {
  const ws = daemons.get(hostId);
  if (!ws) return;
  // Registry first, close second: the offline status + client broadcast must
  // not depend on the close handler, which would find the host already
  // unregistered (it would return false and send nothing).
  unregisterDaemon(ws);
  try {
    // "shutdown" is the remote-kill signal: the daemon self-terminates
    // (quiesce + exit) instead of entering its reconnect backoff.
    // "disconnected" is kept for old daemons that only log it.
    ws.send(JSON.stringify({ type: "shutdown", hostId, reason: "host_deleted" }));
    ws.send(JSON.stringify({ type: "disconnected", reason: "host_deleted" }));
    ws.close(1000, "host_deleted");
  } catch {}
}

/**
 * Repair path (re-pair): drop the socket WITHOUT the remote-kill frames.
 * The host row is not deleted — the token was rotated on purpose so the
 * daemon keeps serving and its reconnect loop re-handshakes with the new
 * token. The "shutdown" frame of closeDaemonSocket would make a live
 * daemon self-terminate (it reads the frame as "host deleted") instead of
 * redialing, killing in-flight turns over a repair that must be seamless.
 */
export function disconnectDaemonSocket(hostId: string): void {
  const ws = daemons.get(hostId);
  if (!ws) return;
  // Same registry-first contract as every other daemon disconnect: persist
  // offline and tell the user's tabs before the closing handshake.
  unregisterDaemon(ws);
  try {
    ws.close(1000, "host_repaired");
  } catch {}
}

export function isHostOnline(hostId: string): boolean {
  return daemons.has(hostId);
}

// Hosts owned by a --update-start naive updater (brutal update protocol):
// the daemon socket is registered + online, but the host serves no turns.
// Ephemeral (in-memory only): a relay restart clears it and the next
// daemon_update (frozen) broadcast re-establishes the frontend overlay.
// A frontend connecting mid-update must be told the host is updating —
// see the client open handler below + isHostUpdating (hosts REST overlay).
const updatingHosts = new Map<string, string>(); // hostId -> userId

export function isHostUpdating(hostId: string): boolean {
  return updatingHosts.has(hostId);
}

export async function handleIndirectCodeUpgrade(
  path: string,
  req: Request,
  url: URL,
  server: Server<WsData>,
): Promise<Response | undefined> {
  // Daemon WebSocket: /api/indirect-code/daemon/ws?token=<daemonToken>
  // Brutal updater: ?updating=1 registers like a normal daemon (it OWNS the
  // host: pidfile + frozen daemon_update broadcasts) but the relay reports
  // host_status "updating" instead of "online" so frontends show the
  // update overlay instead of a live host.
  const isUpdating = url.searchParams.get("updating") === "1";
  if (path === "/api/indirect-code/daemon/ws") {
    let token = url.searchParams.get("token") || "";
    if (!token) {
      const authHeader = req.headers.get("authorization") || "";
      if (authHeader.startsWith("Bearer ")) token = authHeader.slice(7).trim();
    }
    if (!token) {
      return new Response("missing daemon token", { status: 401 });
    }

    const tokenHash = sha256Hex(token);
    const host = stmtDaemonToken.get(tokenHash);
    // A banned (or deleted) owner cannot (re)connect with a stored token.
    if (!host || host.status !== "active") {
      return new Response("unauthorized daemon token", { status: 401 });
    }

    const upgraded = server.upgrade(req, {
      data: {
        type: "daemon",
        hostId: host.id,
        userId: host.user_id,
        tokenHash,
        updating: isUpdating,
        revalidateAt: Date.now() + DAEMON_REVALIDATE_MS,
      },
    });
    if (upgraded) return undefined;
    return new Response("upgrade failed", { status: 400 });
  }

  // Client Web WebSocket: /api/indirect-code/client/ws?token=<jwtToken> or /api/indirect-code/ws?token=<jwtToken>
  if (path === "/api/indirect-code/client/ws" || path === "/api/indirect-code/ws") {
    let token = url.searchParams.get("token") || "";
    if (!token) {
      const authHeader = req.headers.get("authorization") || "";
      if (authHeader.startsWith("Bearer ")) token = authHeader.slice(7).trim();
    }
    if (!token) {
      return new Response("missing access token", { status: 401 });
    }

    const res = await jwtVerify(token, GATEWAY_SECRET);
    if (!res.ok || res.payload.type !== "access") {
      return new Response("unauthorized access token", { status: 401 });
    }

    const session = stmts.sessionByJti.get(res.payload.jti);
    const user = session && stmts.userById.get(session.user_id);
    if (!session || session.user_id !== res.payload.sub || session.revoked || session.expires_at <= Date.now() || session.abs_expires_at <= Date.now() || !user || user.status !== "active") {
      return new Response("session expired or revoked", { status: 401 });
    }
    try { assertSessionPolicy(user, session); }
    catch { return new Response("session no longer satisfies the security policy", { status: 401 }); }

    // Bind the socket to the session row: user + jti + rotation family are
    // what every revocation path matches on.
    const accessExpiresAt = res.payload.exp * 1000;
    const upgraded = server.upgrade(req, {
      data: {
        type: "client",
        userId: session.user_id,
        jti: session.jti,
        family: session.family ?? session.jti,
        accessExpiresAt,
        expiresAt: Math.min(accessExpiresAt, session.expires_at, session.abs_expires_at),
        revalidateAt: Date.now() + CLIENT_RECHECK_MS,
      },
    });
    if (upgraded) return undefined;
    return new Response("upgrade failed", { status: 400 });
  }

  return new Response("not found", { status: 404 });
}

export const remoteRelayWsHandlers = {
  // Transcript JSON (session_data/session_content) compresses 5-10x.
  // The daemon negotiates permessage-deflate (gorilla EnableCompression)
  // and this flag accepts it; large fan-out sends below opt in per
  // message via send(payload, true). Small signals stay uncompressed.
  perMessageDeflate: true,
  open(ws: ServerWebSocket<WsData>) {
    if (ws.data.type === "daemon") {
      const { hostId, userId, tokenHash } = ws.data;
      const host = stmtDaemonOwned.get(hostId, userId, tokenHash);
      if (!host) { try { ws.close(1008, "account_unavailable"); } catch {} return; }
      const previous = daemons.get(hostId);
      if (previous && previous !== ws) {
        failDaemonFileStreamsBySocket(previous, 503, "Host reconnected");
        try { previous.close(1000, "superseded"); } catch {}
      }
      daemons.set(hostId, ws);
      ws.data.revalidateAt = Date.now() + DAEMON_REVALIDATE_MS;

      const now = Date.now();
      try {
        db.prepare("UPDATE remote_hosts SET status = 'online', last_seen_at = ? WHERE id = ?").run(now, hostId);
      } catch (error) {
        console.error("[RELAY] could not persist host status:", error instanceof Error ? error.name : "unknown");
      }

      // Brutal updater owns the host: report "updating" (overlay), not
      // "online" — UNLESS a fresh non-updating daemon already reclaimed
      // it (update_done path reconnects without the flag). The flag rides
      // on the socket (upgrade path is async, query is gone by open).
      const updating = ws.data.updating === true;
      if (updating) updatingHosts.set(hostId, userId);
      else updatingHosts.delete(hostId);
      const hostState = updating ? "updating" : "online";

      // Notify connected clients of this user
      broadcastToUser(userId, {
        type: "host_status",
        hostId,
        status: hostState,
      });
      console.log(`[RELAY] Daemon ${hostState}: ${hostId} (user: ${userId})`);
    } else if (ws.data.type === "client") {
      const { userId, jti, expiresAt, accessExpiresAt } = ws.data;
      // Re-check at open: a revocation may have landed between the upgrade
      // and this handler, before the socket was registered.
      if (!usableSession(userId, jti, accessExpiresAt) || expiresAt <= Date.now()) {
        disconnectClient(ws, "session_revoked");
        return;
      }
      let set = clientsByUserId.get(userId);
      if (!set) {
        set = new Set();
        clientsByUserId.set(userId, set);
      }
      set.add(ws);
      ws.data.revalidateAt = Date.now() + CLIENT_RECHECK_MS;
      scheduleClientExpiry(ws);

      try {
        ws.send(JSON.stringify({ type: "relay_connected", userId }));
      } catch {}
      // A frontend connecting mid-update missed the updating broadcast:
      // replay per-host updating state so the overlay shows immediately.
      for (const [hostId, owner] of updatingHosts) {
        if (owner !== userId) continue;
        try {
          ws.send(JSON.stringify({ type: "host_status", hostId, status: "updating" }));
        } catch {}
      }
    }
  },

  message(ws: ServerWebSocket<WsData>, message: string | Buffer) {
    // Daemons revalidate their owner on every inbound frame; clients
    // revalidate their session row (throttled) before anything is accepted.
    if (ws.data.type === "daemon" && !daemonLive(ws)) return;
    if (ws.data.type === "client") {
      if (!clientLive(ws)) return;
    }
    const rawStr = typeof message === "string" ? message : message.toString("utf8");
    let parsed: any;
    try {
      parsed = JSON.parse(rawStr);
    } catch {
      return;
    }

    if (ws.data.type === "daemon") {
      // Intercept internal HTTP Range file-stream frames so they feed the
      // pending HTTP response directly instead of broadcasting to browser tabs.
      if (
        isRelayRecord(parsed) &&
        (parsed.type === "session_file_range_head" ||
          parsed.type === "session_file_range_chunk" ||
          (parsed.type === "error" &&
            typeof parsed.requestId === "string" &&
            parsed.requestId.startsWith("fstream_")))
      ) {
        handleDaemonFileStreamFrame(ws, ws.data.hostId, parsed);
        return;
      }
      // Message originating from Daemon -> forward to user's web client(s)
      const { userId } = ws.data;
      broadcastToUserCompressed(userId, rawStr, shouldCompressRelayEvent(parsed));
      // Personal App push notifications: fan out via Web Push whenever the user
      // has active subscriptions (while still delivering the frame to open tabs).
      if (isRelayRecord(parsed) && parsed.type === "app_push_notify") {
        maybePushAppNotify(userId, ws.data.hostId, parsed);
      }
      // Turn finished while the user has no tab open: wake the browser
      // via Web Push. Tabs open (Camada A) already notified — skip.
      maybePushTurnEnd(userId, ws.data.hostId, parsed);
    } else if (ws.data.type === "client") {
      // Message originating from Web Client -> route to target daemon
      const hostId = parsed.hostId;
      if (!hostId || typeof hostId !== "string") return;

      // The naive updater owns the host (brutal update): it holds no
      // sessions and answers nothing useful. Block here — the relay is
      // the doorman — instead of letting commands die inside a hollow
      // process. Same error shape as offline so the frontend recovers
      // the same way; only the message differs.
      if (updatingHosts.has(hostId)) {
        try {
          ws.send(
            JSON.stringify({
              type: "error",
              hostId,
              message: "Remote host is updating",
              replyTo: parsed.type,
              id: typeof parsed.id === "number" ? parsed.id : undefined,
              requestId: typeof parsed.requestId === "string" ? parsed.requestId : undefined,
              sessionId: typeof parsed.sessionId === "string" ? parsed.sessionId : undefined,
            }),
          );
        } catch {}
        return;
      }
      const daemonWs = daemons.get(hostId);
      if (daemonWs && daemonWs.data.type === "daemon" && daemonWs.data.userId === ws.data.userId) {
        try {
          daemonWs.send(rawStr);
        } catch (e) {
          console.error(`[RELAY] Error sending to daemon ${hostId}:`, e);
        }
      } else {
        // Daemon offline or not owned by user
        try {
          ws.send(
            JSON.stringify({
              type: "error",
              hostId,
              message: "Remote host is offline",
              replyTo: parsed.type,
              id: typeof parsed.id === "number" ? parsed.id : undefined,
              requestId: typeof parsed.requestId === "string" ? parsed.requestId : undefined,
              sessionId: typeof parsed.sessionId === "string" ? parsed.sessionId : undefined,
            }),
          );
        } catch {}
      }
    }
  },

  close(ws: ServerWebSocket<WsData>, code: number, _reason: string) {
    if (ws.data.type === "daemon") {
      if (unregisterDaemon(ws)) {
        console.log(`[RELAY] Daemon offline: ${ws.data.hostId} (code: ${code})`);
      } else {
        failDaemonFileStreamsBySocket(ws, 503, "Remote host went offline");
      }
    } else if (ws.data.type === "client") {
      unregisterClient(ws);
    }
  },
};

/** Last-seen session titles from `session_data` (push needs a human name;
 *  `session_status` carries only ids). Bounded best-effort cache. */
const lastSessionTitle = new Map<string, string>();
/** Last `turn_end` disposition per turn (error/cancelled vary the push text). */
const lastDisposition = new Map<string, TurnPush["disposition"]>();
/** Last observed Goal phase per `hostId:sessionId` to detect terminal transitions. */
const lastGoalPhase = new Map<string, string>();
/** Already-notified Goal terminal transitions, keyed `hostId:sessionId:goalId:rev:phase`. */
const notifiedGoalTransitions = new Set<string>();
/** Timestamp of recent Goal terminal notification per `hostId:sessionId` to suppress trailing "Turn finished" duplicates. */
const recentGoalTerminalAt = new Map<string, number>();
const GOAL_TERMINAL_DEDUP_MS = 5_000;

export interface AppPushNotification {
  appId: string;
  appName: string;
  title: string;
  body: string;
  url: string;
  tag: string;
}

async function sendAppPush(userId: string, push: AppPushNotification): Promise<void> {
  const subs = listSubscriptions(userId);
  if (subs.length === 0) return;
  const payload = JSON.stringify({
    title: push.title,
    body: push.body,
    url: push.url || `${PUBLIC_URL}/#/code`,
    tag: push.tag,
  });
  await Promise.allSettled(
    subs.map(async (s) => {
      try {
        await validatePushEndpoint(s.endpoint);
        await webpush.sendNotification(
          { endpoint: s.endpoint, keys: { p256dh: s.p256dh, auth: s.auth } },
          payload,
          { TTL: 3600 },
        );
      } catch (e: any) {
        const code = e?.statusCode;
        if (code === 404 || code === 410) {
          try {
            db.prepare("DELETE FROM push_subscriptions WHERE endpoint = ? AND user_id = ?").run(s.endpoint, userId);
          } catch {}
        } else {
          console.warn(`[PUSH] app push send failed (${code ?? e?.message ?? e})`);
        }
      }
    }),
  );
}

let pushDispatcher: (userId: string, push: TurnPush) => Promise<void> = sendTurnPush;
let appPushDispatcher: (userId: string, push: AppPushNotification) => Promise<void> = sendAppPush;

/** @test-hook Override Web Push dispatcher in relay unit tests (pass null to restore). */
export function setRelayPushDispatcherForTest(
  fn: ((userId: string, push: TurnPush) => Promise<void>) | null,
): void {
  pushDispatcher = fn ?? sendTurnPush;
}

const APP_PUSH_RATE_LIMIT_MAX = 20;
const APP_PUSH_RATE_LIMIT_WINDOW_MS = 60_000;
const APP_PUSH_RATE_LIMIT_MAX_USERS = 2000;
const appPushWindowByUser = new Map<string, number[]>();

function allowAppPushForUser(userId: string, now = Date.now()): boolean {
  const cutoff = now - APP_PUSH_RATE_LIMIT_WINDOW_MS;
  let timestamps = appPushWindowByUser.get(userId);
  if (timestamps) {
    let firstValid = 0;
    while (firstValid < timestamps.length && timestamps[firstValid]! <= cutoff) {
      firstValid++;
    }
    if (firstValid > 0) timestamps = timestamps.slice(firstValid);
  } else {
    timestamps = [];
  }
  if (timestamps.length >= APP_PUSH_RATE_LIMIT_MAX) {
    appPushWindowByUser.delete(userId);
    appPushWindowByUser.set(userId, timestamps);
    return false;
  }
  timestamps.push(now);
  appPushWindowByUser.delete(userId);
  appPushWindowByUser.set(userId, timestamps);
  if (appPushWindowByUser.size > APP_PUSH_RATE_LIMIT_MAX_USERS) {
    const oldest = appPushWindowByUser.keys().next();
    if (!oldest.done) appPushWindowByUser.delete(oldest.value);
  }
  return true;
}

/** @test-hook Override Personal App Web Push dispatcher in relay unit tests (pass null to restore). */
export function setRelayAppPushDispatcherForTest(
  fn: ((userId: string, push: AppPushNotification) => Promise<void>) | null,
): void {
  appPushDispatcher = fn ?? sendAppPush;
  appPushWindowByUser.clear();
}

function hasCtrlChars(s: string): boolean {
  for (let i = 0; i < s.length; i++) {
    const code = s.charCodeAt(i);
    if (code <= 0x1f || code === 0x7f) return true;
  }
  return false;
}

function cleanPushText(raw: unknown, maxLen: number): string {
  if (typeof raw !== "string") return "";
  const cap = Math.max(maxLen * 4, 256);
  const bounded = raw.length > cap ? raw.slice(0, cap) : raw;
  let stripped = "";
  for (let i = 0; i < bounded.length; i++) {
    const code = bounded.charCodeAt(i);
    stripped += code <= 0x1f || code === 0x7f ? " " : bounded[i];
  }
  return stripped.replace(/\s+/g, " ").trim().slice(0, maxLen);
}

function sanitizeAppPushUrl(raw: unknown, appId: string): string {
  const fallback = appId
    ? `/#/code?view=apps&app=${encodeURIComponent(appId)}`
    : "/#/code?view=apps";
  if (typeof raw !== "string" || raw.length > 1024) return fallback;
  const trimmed = raw.trim();
  if (
    !trimmed ||
    trimmed.length > 512 ||
    !trimmed.startsWith("/#/") ||
    trimmed.includes("\\") ||
    hasCtrlChars(trimmed)
  ) {
    return fallback;
  }
  try {
    const parsed = new URL(trimmed, "https://local.invalid");
    if (parsed.origin !== "https://local.invalid") return fallback;
    if (parsed.pathname !== "/" || !parsed.hash.startsWith("#/")) return fallback;
  } catch {
    return fallback;
  }
  return trimmed;
}

function maybePushAppNotify(userId: string, hostId: string, parsed: Record<string, unknown>): void {
  if (!allowAppPushForUser(userId)) return;
  const appId = cleanPushText(parsed.appId ?? parsed.app_id, 128);
  const appName = cleanPushText(parsed.appName ?? parsed.app_name, 80);
  const title = cleanPushText(parsed.title, 140) || appName || "App Notification";
  const host = db
    .prepare<{ name: string; hostname: string }, [string]>("SELECT name, hostname FROM remote_hosts WHERE id = ?")
    .get(hostId);
  const hostLabel = host?.name || host?.hostname || "host";
  const body =
    cleanPushText(parsed.body ?? parsed.message, 400) ||
    `${appName ? `${appName} · ` : ""}${hostLabel}`;
  const safeUrl = sanitizeAppPushUrl(parsed.url, appId);
  const rawTag = cleanPushText(parsed.tag, 80);
  const tag =
    rawTag ||
    `app-${appId || hostId}-${Math.floor(Math.random() * 0xffffff)
      .toString(16)
      .padStart(6, "0")}`;

  const push: AppPushNotification = {
    appId,
    appName,
    title,
    body,
    url: safeUrl,
    tag,
  };
  void appPushDispatcher(userId, push).catch((e) => console.warn("[PUSH] app fan-out failed:", e));
}

function turnKey(hostId: string, sessionId: string): string {
  return `${hostId}:${sessionId}`;
}

function isRelayRecord(v: unknown): v is Record<string, unknown> {
  return v !== null && typeof v === "object" && !Array.isArray(v);
}

/**
 * Session id of a daemon frame. Realtime `session_data` frames carry only
 * `hostId` + `session` (session_actor.go / turn_worker.go) — their id lives
 * in `session.id`, so fall back to it. Everything else (`session_status`,
 * `agent_event`, ...) carries a top-level `sessionId`.
 */
export function relayFrameSessionId(parsed: unknown): string {
  if (!isRelayRecord(parsed)) return "";
  if (typeof parsed.sessionId === "string") return parsed.sessionId;
  const session = parsed.session;
  if (isRelayRecord(session) && typeof session.id === "string") return session.id;
  return "";
}

/**
 * Returns true when a daemon frame belongs to a non-main child/worker session
 * (subagent or swarm worker). Child frames must never populate Web Push caches
 * or trigger turn-end browser push notifications.
 */
export function isChildRelayFrame(parsed: unknown): boolean {
  if (!isRelayRecord(parsed)) return false;
  if (typeof parsed.parentSessionId === "string" && parsed.parentSessionId.length > 0) return true;
  if (parsed.sessionKind === "subagent" || parsed.sessionKind === "swarm_worker") return true;
  if (parsed.kind === "subagent" || parsed.kind === "swarm_worker") return true;
  const session = parsed.session;
  if (isRelayRecord(session)) {
    if (typeof session.parentSessionId === "string" && session.parentSessionId.length > 0) return true;
    if (session.sessionKind === "subagent" || session.sessionKind === "swarm_worker") return true;
    if (session.kind === "subagent" || session.kind === "swarm_worker") return true;
  }
  return false;
}

function dispatchTurnPush(
  userId: string,
  hostId: string,
  sessionId: string,
  key: string,
  disposition: TurnPush["disposition"],
): void {
  const clients = clientsByUserId.get(userId);
  if (clients && clients.size > 0) return;
  const host = db
    .prepare<{ name: string; hostname: string }, [string]>("SELECT name, hostname FROM remote_hosts WHERE id = ?")
    .get(hostId);
  const title = lastSessionTitle.get(key) ?? sessionId.slice(0, 12);
  const push: TurnPush = {
    title,
    host: host?.name || host?.hostname || "host",
    disposition,
    url: "/#/code",
  };
  void pushDispatcher(userId, push).catch((e) => console.warn("[PUSH] fan-out failed:", e));
}

/**
 * Turn-end and Goal terminal fan-out for closed tabs. Fires only when the user
 * has zero connected browser tabs (open tabs notify locally via Camada A) and
 * the daemon reports either a real turn end (`session_status: idle` from
 * finishTurn()) or a Goal Mode terminal phase transition (`goal_updated` into
 * `complete` / `blocked` / `time_limited`).
 * `turn_end` agent events are per-model-step, never a turn boundary.
 * Fire-and-forget: never blocks the relay hot path.
 */
function maybePushTurnEnd(userId: string, hostId: string, parsed: unknown): void {
  if (isChildRelayFrame(parsed)) return;
  const sessionId = relayFrameSessionId(parsed);
  if (!sessionId) return;
  const key = turnKey(hostId, sessionId);
  if (!isRelayRecord(parsed)) return;
  if (parsed.type === "session_data" && isRelayRecord(parsed.session)) {
    const title = parsed.session.title;
    if (typeof title === "string" && title) {
      lastSessionTitle.delete(key);
      lastSessionTitle.set(key, title);
      if (lastSessionTitle.size > 2000) {
        const first = lastSessionTitle.keys().next();
        if (!first.done) lastSessionTitle.delete(first.value);
      }
    }
    return;
  }
  if (parsed.type === "goal_updated") {
    const rawGoal = parsed.goal;
    if (!isRelayRecord(rawGoal)) {
      lastGoalPhase.delete(key);
      return;
    }
    const phase = typeof rawGoal.phase === "string" ? rawGoal.phase.trim().toLowerCase() : "";
    if (!phase) return;
    const prevPhase = lastGoalPhase.get(key);
    lastGoalPhase.delete(key);
    lastGoalPhase.set(key, phase);
    if (lastGoalPhase.size > 2000) {
      const first = lastGoalPhase.keys().next();
      if (!first.done) lastGoalPhase.delete(first.value);
    }
    if (phase !== "complete" && phase !== "blocked" && phase !== "time_limited") {
      return;
    }
    if (prevPhase === phase) return;
    const goalId = typeof rawGoal.id === "string" ? rawGoal.id : "goal";
    const rev = typeof rawGoal.revision === "number" ? rawGoal.revision : 0;
    const dedupeKey = `${hostId}:${sessionId}:${goalId}:${rev}:${phase}`;
    if (notifiedGoalTransitions.has(dedupeKey)) return;
    notifiedGoalTransitions.add(dedupeKey);
    if (notifiedGoalTransitions.size > 1000) {
      const first = notifiedGoalTransitions.values().next();
      if (!first.done) notifiedGoalTransitions.delete(first.value);
    }
    const disposition: TurnPush["disposition"] =
      phase === "complete"
        ? "goal_complete"
        : phase === "blocked"
          ? "goal_blocked"
          : "goal_time_limited";
    // Consume the turn disposition and mark recent terminal transition so a
    // trailing `session_status: idle` does not emit a duplicate turn push.
    lastDisposition.delete(key);
    recentGoalTerminalAt.delete(key);
    recentGoalTerminalAt.set(key, Date.now());
    if (recentGoalTerminalAt.size > 2000) {
      const first = recentGoalTerminalAt.keys().next();
      if (!first.done) recentGoalTerminalAt.delete(first.value);
    }
    dispatchTurnPush(userId, hostId, sessionId, key, disposition);
    return;
  }
  if (parsed.type === "agent_event") {
    const ev = parsed.event;
    if (isRelayRecord(ev)) {
      if (ev.type === "turn_start") {
        recentGoalTerminalAt.delete(key);
        return;
      }
      if (ev.type === "turn_end") {
        lastDisposition.delete(key);
        lastDisposition.set(
          key,
          ev.cancelled === true ? "cancelled" : typeof ev.error === "string" && ev.error ? "error" : "done",
        );
        if (lastDisposition.size > 2000) {
          const first = lastDisposition.keys().next();
          if (!first.done) lastDisposition.delete(first.value);
        }
      }
    }
    return;
  }
  if (parsed.type === "session_status" && parsed.status === "running") {
    recentGoalTerminalAt.delete(key);
    return;
  }
  if (parsed.type !== "session_status" || parsed.status !== "idle") return;
  const disposition = lastDisposition.get(key) ?? "done";
  lastDisposition.delete(key);
  // Suppress intermediate "Turn finished" push while child subagents or swarm
  // workers are still actively executing (or Goal Mode is still in progress,
  // or right after a Goal terminal notification already fired).
  if (disposition === "done") {
    if (parsed.activeChildren === true || parsed.goalActive === true) {
      return;
    }
    const lastTermAt = recentGoalTerminalAt.get(key);
    if (lastTermAt !== undefined) {
      recentGoalTerminalAt.delete(key);
      if (Date.now() - lastTermAt <= GOAL_TERMINAL_DEDUP_MS) {
        return;
      }
    }
  }
  dispatchTurnPush(userId, hostId, sessionId, key, disposition);
}

function broadcastToUser(userId: string, data: string | object): void {
  broadcastToUserCompressed(userId, data, false);
}

/** @test-hook Bounded turn disposition map size. */
export function relayDispositionCacheSize(): number {
  return lastDisposition.size;
}

/** Large transcript, snapshot, and detail events compress 5-10x; small status
 *  signals skip it (deflate overhead exceeds the savings). Exported for
 *  the whitelist contract test (test/relay-regression.test.ts). */
export function shouldCompressRelayEvent(parsed: unknown): boolean {
  if (!isRelayRecord(parsed)) return false;
  const t = parsed.type;
  if (t === "session_file_data") {
    return parsed.chunked !== true && typeof parsed.text === "string";
  }
  return (
    t === "session_data" ||
    t === "session_content" ||
    t === "agent_event" ||
    t === "turn_file_changes" ||
    t === "pull-response" ||
    t === "plugin_detail" ||
    t === "mcp_server_detail" ||
    t === "skill_detail" ||
    t === "swarm_state" ||
    t === "swarm_board_page" ||
    t === "swarm_screenshot_data" ||
    t === "project_files" ||
    t === "app_bundle" ||
    t === "app_logs_result"
  );
}

function broadcastToUserCompressed(userId: string, data: string | object, compress: boolean): void {
  const set = clientsByUserId.get(userId);
  if (!set || set.size === 0) return;
  const payload = typeof data === "string" ? data : JSON.stringify(data);
  for (const client of set) {
    if (!clientLive(client)) continue;
    try {
      if (compress) client.send(payload, true);
      else client.send(payload);
    } catch {
      // Dead peer: drop it from the registry (and its expiry timer) so a
      // stale entry can never be counted as a live tab again.
      unregisterClient(client);
    }
  }
}
