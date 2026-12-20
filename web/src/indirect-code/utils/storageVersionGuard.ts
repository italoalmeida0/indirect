/**
 * Frontend storage-version guard for Indirect Code.
 *
 * The Go daemon stamps its on-disk storage schema version (`storageVersion`)
 * onto the `config` pull snapshot. When a host upgrades its schema (or an
 * existing unversioned v5 browser cache encounters a versioned daemon for the
 * first time), this guard purges Indirect Code's IndexedDB mirror databases
 * and stale browser caches — strictly preserving Gateway authentication,
 * theme/accent preferences, and non-Indirect-Code data — writes the new
 * per-host version stamp + tab anti-loop guard, and reloads cleanly.
 */

export const STORAGE_VERSIONS_KEY = "indirect-code:storage-versions";
export const STORAGE_CLEAN_RELOAD_PREFIX = "indirect-code:storage-clean-reloaded:";

const DEFAULT_DELETE_TIMEOUT_MS = 1500;
const BEFORE_CLEANUP_TIMEOUT_MS = 500;

/** Gateway auth, appearance, and non-Indirect-Code keys that MUST NEVER be cleared. */
const PROTECTED_LOCAL_STORAGE_KEYS: ReadonlySet<string> = new Set([
  STORAGE_VERSIONS_KEY,
  "cache_code_session",
  "llmgw-theme",
  "llmgw-accent",
]);

export type StorageVersionCheckAction = "noop" | "stamped" | "reloaded" | "guard_blocked";

export interface StorageVersionCheckResult {
  action: StorageVersionCheckAction;
}

export interface StorageLike {
  readonly length: number;
  key(index: number): string | null;
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
  removeItem(key: string): void;
}

export interface IndexedDbObjectStoreLike {
  clear(): unknown;
}

export interface IndexedDbTransactionLike {
  objectStore(name: string): IndexedDbObjectStoreLike;
  oncomplete: ((ev: any) => any) | null;
  onerror: ((ev: any) => any) | null;
  onabort?: ((ev: any) => any) | null;
  abort?: () => void;
}

export interface IndexedDbDatabaseLike {
  readonly objectStoreNames: ArrayLike<string>;
  transaction(
    storeNames: string | string[],
    mode?: "readonly" | "readwrite",
  ): IndexedDbTransactionLike;
  close(): void;
  onversionchange?: ((ev: any) => any) | null;
}

export interface IndexedDbOpenRequestLike {
  readonly result: IndexedDbDatabaseLike;
  readonly transaction?: IndexedDbTransactionLike | null;
  onsuccess: ((ev: any) => any) | null;
  onerror: ((ev: any) => any) | null;
  onblocked?: ((ev: any) => any) | null;
  onupgradeneeded?: ((ev: any) => any) | null;
}

export interface IndexedDbDeleteRequestLike {
  onsuccess: ((ev: any) => any) | null;
  onerror: ((ev: any) => any) | null;
  onblocked?: ((ev: any) => any) | null;
}

export interface IndexedDbLike {
  databases?: () => Promise<Array<{ name?: string | null }>>;
  open?: (name: string) => IndexedDbOpenRequestLike;
  deleteDatabase: (name: string) => IndexedDbDeleteRequestLike;
}

export interface PreBootCacheSnapshot {
  readonly localStorageKeys: readonly string[];
  readonly idbNamesPromise: Promise<readonly string[] | null>;
}

export interface StorageVersionGuardDeps {
  localStorage?: StorageLike | null;
  sessionStorage?: StorageLike | null;
  indexedDB?: IndexedDbLike | null;
  reload?: () => void;
  deleteTimeoutMs?: number;
  preBootSnapshot?: PreBootCacheSnapshot;
  onBeforeCleanup?: () => void | Promise<void>;
  /** Optional override for test isolation of concurrent-call deduplication. */
  inFlightHosts?: Set<string>;
}

const defaultInFlightHosts = new Set<string>();

export function storageCleanReloadGuardKey(hostId: string, version: number): string {
  return `${STORAGE_CLEAN_RELOAD_PREFIX}${hostId}:${version}`;
}

export function isIndirectCodeIdbName(name: string): boolean {
  if (!name) return false;
  return (
    name.startsWith("signaldb-rc:") ||
    name.startsWith("indirect-code") ||
    name.startsWith("signaldb-indirect-code")
  );
}

function isHostSpecificIndirectCodeIdbName(name: string, hostId: string): boolean {
  if (!name || !hostId) return false;
  return (
    name.startsWith(`signaldb-rc:${hostId}:`) ||
    name.startsWith(`indirect-code:${hostId}`) ||
    name.startsWith(`indirect-code-${hostId}`) ||
    name.startsWith(`signaldb-indirect-code:${hostId}`) ||
    name.startsWith(`signaldb-indirect-code-${hostId}`)
  );
}

/** Explicit SignalDB IndexedDB names created by `store/sessions.ts` for a host. */
export function knownIndirectCodeIdbNamesForHost(hostId: string): string[] {
  return [
    `signaldb-rc:${hostId}:projects`,
    `signaldb-rc:${hostId}:sessions`,
    `signaldb-rc:${hostId}:config`,
    `signaldb-rc:${hostId}:plugins`,
    `signaldb-rc:${hostId}:mcps`,
    `signaldb-rc:${hostId}:sync:rc-${hostId}-changes`,
    `signaldb-rc:${hostId}:sync:rc-${hostId}-snapshots`,
    `signaldb-rc:${hostId}:sync:rc-${hostId}-sync-operations`,
  ];
}

export function isIndirectCodeLocalStorageKey(key: string): boolean {
  if (!key) return false;
  if (PROTECTED_LOCAL_STORAGE_KEYS.has(key)) return false;
  if (key.startsWith("llmgw-grid:")) return false;
  return (
    key.startsWith("llmgw-rc-") ||
    key === "llmgw-update-done" ||
    key.startsWith("llmgw-draft:") ||
    key.startsWith("llmgw-edit:") ||
    key.startsWith("gu:state:") ||
    key.startsWith("ic:") ||
    key.startsWith("indirect-code:") ||
    key.startsWith("indirect-code-") ||
    key.startsWith("rc:") ||
    key.startsWith("signaldb-rc:")
  );
}

function isHostSpecificIndirectCodeLocalStorageKey(key: string, hostId: string): boolean {
  if (!key || !hostId || !isIndirectCodeLocalStorageKey(key)) return false;
  return (
    key === `llmgw-rc-session:${hostId}` ||
    key.startsWith(`llmgw-draft:${hostId}:`) ||
    key.startsWith(`llmgw-edit:${hostId}:`) ||
    key.startsWith(`gu:state:${hostId}:`) ||
    key.startsWith(`rc:${hostId}:`) ||
    key.startsWith(`signaldb-rc:${hostId}:`) ||
    key.startsWith(`indirect-code:${hostId}:`) ||
    key.startsWith(`indirect-code-${hostId}`)
  );
}

export function isIndirectCodeSessionStorageKey(key: string): boolean {
  if (!key) return false;
  if (key.startsWith(STORAGE_CLEAN_RELOAD_PREFIX)) return false;
  return (
    key.startsWith("rc-mcp-oauth:") ||
    key.startsWith("llmgw-rc-") ||
    key.startsWith("llmgw-draft:") ||
    key.startsWith("llmgw-edit:") ||
    key.startsWith("gu:state:") ||
    key.startsWith("ic:") ||
    key.startsWith("indirect-code:") ||
    key.startsWith("indirect-code-") ||
    key.startsWith("rc:") ||
    key.startsWith("signaldb-rc:")
  );
}

function resolveDefaultLocalStorage(): StorageLike | null {
  try {
    if (typeof localStorage !== "undefined" && localStorage !== null) {
      return localStorage;
    }
  } catch {
    // Private browsing or restricted storage environment
  }
  return null;
}

function resolveDefaultSessionStorage(): StorageLike | null {
  try {
    if (typeof sessionStorage !== "undefined" && sessionStorage !== null) {
      return sessionStorage;
    }
  } catch {
    // Restricted storage environment
  }
  return null;
}

function resolveDefaultIndexedDB(): IndexedDbLike | null {
  try {
    if (typeof indexedDB !== "undefined" && indexedDB !== null) {
      return indexedDB as unknown as IndexedDbLike;
    }
  } catch {
    // Unavailable
  }
  return null;
}

function resolveDefaultReload(): () => void {
  return () => {
    try {
      if (
        typeof window !== "undefined" &&
        window.location &&
        typeof window.location.reload === "function"
      ) {
        window.location.reload();
      }
    } catch {
      // Ignore in non-browser environments
    }
  };
}

function enumerateStorageKeys(storage: StorageLike | null): string[] {
  if (!storage) return [];
  const keys: string[] = [];
  try {
    const len = storage.length;
    for (let i = 0; i < len; i++) {
      const k = storage.key(i);
      if (typeof k === "string" && k.length > 0) keys.push(k);
    }
  } catch {
    // Ignore storage enumeration failure
  }
  return keys;
}

function safeGetItem(storage: StorageLike | null, key: string): string | null {
  if (!storage) return null;
  try {
    return storage.getItem(key);
  } catch {
    return null;
  }
}

function safeSetItem(storage: StorageLike | null, key: string, value: string): boolean {
  if (!storage) return false;
  try {
    storage.setItem(key, value);
    return true;
  } catch {
    // Ignore quota / security errors
    return false;
  }
}

function safeRemoveItem(storage: StorageLike | null, key: string): void {
  if (!storage) return;
  try {
    storage.removeItem(key);
  } catch {
    // Ignore storage errors
  }
}

function readStoredVersions(ls: StorageLike): Record<string, number> {
  const raw = safeGetItem(ls, STORAGE_VERSIONS_KEY);
  if (!raw) return {};
  try {
    const parsed = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return {};
    const out: Record<string, number> = {};
    for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
      if (k && typeof v === "number" && Number.isSafeInteger(v) && v > 0) {
        out[k] = v;
      }
    }
    return out;
  } catch {
    return {};
  }
}

function writeStoredVersion(ls: StorageLike, hostId: string, version: number): boolean {
  const current = readStoredVersions(ls);
  current[hostId] = version;
  return safeSetItem(ls, STORAGE_VERSIONS_KEY, JSON.stringify(current));
}

async function listIndexedDbNames(idb: IndexedDbLike | null): Promise<string[] | null> {
  if (!idb || typeof idb.databases !== "function") return null;
  try {
    const dbs = await idb.databases();
    if (!Array.isArray(dbs)) return null;
    return dbs
      .map((d) => (typeof d?.name === "string" ? d.name : ""))
      .filter((n) => n.length > 0);
  } catch {
    return null;
  }
}

/**
 * Captures browser cache state BEFORE SignalDB opens fresh empty IndexedDB
 * stores for a session, preventing brand-new clean browsers from treating
 * freshly initialized empty stores as pre-existing unversioned v5 cache.
 */
export function capturePreBootCacheSnapshot(deps?: {
  localStorage?: StorageLike | null;
  indexedDB?: IndexedDbLike | null;
}): PreBootCacheSnapshot {
  const ls = deps && "localStorage" in deps ? deps.localStorage ?? null : resolveDefaultLocalStorage();
  const idb = deps && "indexedDB" in deps ? deps.indexedDB ?? null : resolveDefaultIndexedDB();
  return {
    localStorageKeys: enumerateStorageKeys(ls),
    idbNamesPromise: listIndexedDbNames(idb),
  };
}

async function hasPreExistingIndirectCodeCache(
  hostId: string,
  hasAnyTrackedHost: boolean,
  ls: StorageLike,
  idb: IndexedDbLike | null,
  preBootSnapshot?: PreBootCacheSnapshot,
): Promise<boolean> {
  const lsKeys = preBootSnapshot ? preBootSnapshot.localStorageKeys : enumerateStorageKeys(ls);
  for (const key of lsKeys) {
    if (hasAnyTrackedHost) {
      if (isHostSpecificIndirectCodeLocalStorageKey(key, hostId)) return true;
    } else if (isIndirectCodeLocalStorageKey(key)) {
      return true;
    }
  }

  const dbNames = preBootSnapshot
    ? await preBootSnapshot.idbNamesPromise
    : await listIndexedDbNames(idb);
  if (dbNames) {
    for (const name of dbNames) {
      if (hasAnyTrackedHost) {
        if (isHostSpecificIndirectCodeIdbName(name, hostId)) return true;
      } else if (isIndirectCodeIdbName(name)) {
        return true;
      }
    }
  }

  return false;
}

/**
 * Opens `dbName` without changing its version, clears every object store in a
 * single `readwrite` transaction (bounded by `timeoutMs`), and closes the handle.
 * Running this before `deleteDatabase()` guarantees stores are emptied even if
 * another tab holds an open handle that causes `deleteDatabase()` to block.
 */
export function clearDatabaseStores(
  idb: IndexedDbLike,
  dbName: string,
  timeoutMs: number,
): Promise<void> {
  const openFn = idb?.open;
  if (typeof openFn !== "function") return Promise.resolve();
  return new Promise<void>((resolve) => {
    let settled = false;
    let openedDb: IndexedDbDatabaseLike | null = null;
    const finish = () => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      if (openedDb) {
        const db = openedDb;
        openedDb = null;
        try {
          db.close();
        } catch {}
      }
      resolve();
    };
    const timer = setTimeout(finish, timeoutMs);
    try {
      const req = openFn.call(idb, dbName);
      req.onupgradeneeded = (ev: any) => {
        // DB did not exist yet — abort so we never create a ghost empty database.
        if (ev && ev.oldVersion === 0) {
          try {
            req.transaction?.abort?.();
          } catch {}
        }
      };
      req.onsuccess = () => {
        const db = req.result;
        if (!db) {
          finish();
          return;
        }
        if (settled) {
          try {
            db.close();
          } catch {}
          return;
        }
        openedDb = db;
        db.onversionchange = () => {
          try {
            db.close();
          } catch {}
        };
        try {
          const storeNames: string[] = [];
          const rawNames = db.objectStoreNames;
          if (rawNames) {
            for (let i = 0; i < rawNames.length; i++) {
              const s = rawNames[i];
              if (typeof s === "string" && s.length > 0) storeNames.push(s);
            }
          }
          if (storeNames.length === 0) {
            finish();
            return;
          }
          const tx = db.transaction(storeNames, "readwrite");
          tx.oncomplete = finish;
          tx.onerror = finish;
          tx.onabort = finish;
          for (const storeName of storeNames) {
            tx.objectStore(storeName).clear();
          }
        } catch {
          finish();
        }
      };
      req.onerror = finish;
      req.onblocked = finish;
    } catch {
      finish();
    }
  });
}

function deleteDatabaseWithTimeout(
  idb: IndexedDbLike,
  name: string,
  timeoutMs: number,
): Promise<void> {
  return new Promise<void>((resolve) => {
    let settled = false;
    const finish = () => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      resolve();
    };
    const timer = setTimeout(finish, timeoutMs);
    try {
      const req = idb.deleteDatabase(name);
      req.onsuccess = finish;
      req.onerror = finish;
      // Do NOT resolve immediately on onblocked: give other tabs' onversionchange
      // handlers until timeoutMs to close so onsuccess can complete. Object stores
      // were already cleared via clearDatabaseStores() beforehand.
      req.onblocked = () => {};
    } catch {
      finish();
    }
  });
}

async function purgeIndirectCodeIndexedDB(
  idb: IndexedDbLike | null,
  hostId: string,
  timeoutMs: number,
): Promise<void> {
  if (!idb || typeof idb.deleteDatabase !== "function") return;
  const discovered = await listIndexedDbNames(idb);
  const targets =
    discovered !== null
      ? discovered.filter(isIndirectCodeIdbName)
      : knownIndirectCodeIdbNamesForHost(hostId);
  if (targets.length === 0) return;
  const uniqueTargets = [...new Set(targets)];
  await Promise.all(
    uniqueTargets.map(async (name) => {
      await clearDatabaseStores(idb, name, timeoutMs);
      await deleteDatabaseWithTimeout(idb, name, timeoutMs);
    }),
  );
}

function clearIndirectCodeLocalStorage(ls: StorageLike): void {
  const keys = enumerateStorageKeys(ls);
  for (const key of keys) {
    if (isIndirectCodeLocalStorageKey(key)) {
      safeRemoveItem(ls, key);
    }
  }
}

function clearIndirectCodeSessionStorage(ss: StorageLike | null): void {
  if (!ss) return;
  const keys = enumerateStorageKeys(ss);
  for (const key of keys) {
    if (isIndirectCodeSessionStorageKey(key)) {
      safeRemoveItem(ss, key);
    }
  }
}

async function runBeforeCleanupBounded(
  fn?: () => void | Promise<void>,
): Promise<void> {
  if (!fn) return;
  try {
    await Promise.race([
      Promise.resolve(fn()),
      new Promise<void>((resolve) => setTimeout(resolve, BEFORE_CLEANUP_TIMEOUT_MS)),
    ]);
  } catch {
    // Best-effort teardown before deleting IDB
  }
}

/**
 * Compares the daemon's reported `storageVersion` for `hostId` against the
 * browser's stored per-host version map. On schema change (or upgrade from
 * pre-existing unversioned cache), purges Indirect Code IndexedDB + stale
 * cache while preserving Gateway auth and theme, stamps the new version +
 * anti-loop guard, and reloads the page.
 */
export async function checkDaemonStorageVersion(
  hostId: string,
  daemonVersion: unknown,
  deps?: StorageVersionGuardDeps,
): Promise<StorageVersionCheckResult> {
  const normalizedHostId = typeof hostId === "string" ? hostId.trim() : "";
  if (!normalizedHostId) return { action: "noop" };
  if (
    typeof daemonVersion !== "number" ||
    !Number.isSafeInteger(daemonVersion) ||
    daemonVersion <= 0
  ) {
    return { action: "noop" };
  }

  const ls =
    deps && "localStorage" in deps
      ? deps.localStorage ?? null
      : resolveDefaultLocalStorage();
  if (!ls) return { action: "noop" };

  const ss =
    deps && "sessionStorage" in deps
      ? deps.sessionStorage ?? null
      : resolveDefaultSessionStorage();
  const idb =
    deps && "indexedDB" in deps
      ? deps.indexedDB ?? null
      : resolveDefaultIndexedDB();
  const reload = deps?.reload ?? resolveDefaultReload();
  const deleteTimeoutMs =
    typeof deps?.deleteTimeoutMs === "number" && deps.deleteTimeoutMs > 0
      ? deps.deleteTimeoutMs
      : DEFAULT_DELETE_TIMEOUT_MS;
  const inFlight = deps?.inFlightHosts ?? defaultInFlightHosts;

  if (inFlight.has(normalizedHostId)) return { action: "noop" };
  inFlight.add(normalizedHostId);

  try {
    const storedMap = readStoredVersions(ls);
    const prevVersion = storedMap[normalizedHostId];

    if (prevVersion === daemonVersion) {
      return { action: "noop" };
    }

    let needsCleanup = prevVersion !== undefined;
    if (!needsCleanup) {
      const hasAnyTrackedHost = Object.keys(storedMap).length > 0;
      needsCleanup = await hasPreExistingIndirectCodeCache(
        normalizedHostId,
        hasAnyTrackedHost,
        ls,
        idb,
        deps?.preBootSnapshot,
      );
      if (!needsCleanup) {
        writeStoredVersion(ls, normalizedHostId, daemonVersion);
        return { action: "stamped" };
      }
    }

    const guardKey = storageCleanReloadGuardKey(normalizedHostId, daemonVersion);
    if (ss && safeGetItem(ss, guardKey) === "1") {
      writeStoredVersion(ls, normalizedHostId, daemonVersion);
      return { action: "guard_blocked" };
    }

    await runBeforeCleanupBounded(deps?.onBeforeCleanup);
    await purgeIndirectCodeIndexedDB(idb, normalizedHostId, deleteTimeoutMs);
    clearIndirectCodeLocalStorage(ls);
    clearIndirectCodeSessionStorage(ss);

    // Stamp version and tab anti-loop guard strictly BEFORE triggering reload.
    const versionPersisted = writeStoredVersion(ls, normalizedHostId, daemonVersion);
    const guardPersisted = safeSetItem(ss, guardKey, "1");
    if (!versionPersisted && !guardPersisted) {
      return { action: "guard_blocked" };
    }

    reload();
    return { action: "reloaded" };
  } finally {
    inFlight.delete(normalizedHostId);
  }
}
