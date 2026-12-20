import { describe, expect, test } from "bun:test";
import {
  STORAGE_VERSIONS_KEY,
  capturePreBootCacheSnapshot,
  checkDaemonStorageVersion,
  clearDatabaseStores,
  knownIndirectCodeIdbNamesForHost,
  storageCleanReloadGuardKey,
  type IndexedDbDatabaseLike,
  type IndexedDbDeleteRequestLike,
  type IndexedDbLike,
  type IndexedDbOpenRequestLike,
  type IndexedDbTransactionLike,
  type StorageLike,
} from "../web/src/indirect-code/utils/storageVersionGuard";
import { createClosingIndexedDBAdapter } from "../web/src/indirect-code/store/sessions";

class MemoryStorage implements StorageLike {
  private map = new Map<string, string>();

  constructor(initial?: Record<string, string>) {
    if (initial) {
      for (const [k, v] of Object.entries(initial)) {
        this.map.set(k, v);
      }
    }
  }

  get length(): number {
    return this.map.size;
  }

  key(index: number): string | null {
    const keys = [...this.map.keys()];
    return index >= 0 && index < keys.length ? keys[index]! : null;
  }

  getItem(key: string): string | null {
    return this.map.has(key) ? this.map.get(key)! : null;
  }

  setItem(key: string, value: string): void {
    this.map.set(key, String(value));
  }

  removeItem(key: string): void {
    this.map.delete(key);
  }

  snapshot(): Record<string, string> {
    return Object.fromEntries(this.map.entries());
  }
}

function createFakeIndexedDb(opts?: {
  names?: string[];
  supportsDatabases?: boolean;
  blockedNames?: Set<string>;
  fireOnBlockedNames?: Set<string>;
  stores?: Record<string, Record<string, any[]>>;
  delayMs?: number;
}) {
  const names = new Set<string>(opts?.names ?? []);
  const deleted: string[] = [];
  const clearedStores: string[] = [];
  const closedDbs: string[] = [];
  const supportsDatabases = opts?.supportsDatabases ?? true;
  const blockedNames = opts?.blockedNames ?? new Set<string>();
  const fireOnBlockedNames = opts?.fireOnBlockedNames ?? new Set<string>();
  const storeData = new Map<string, Map<string, any[]>>();
  if (opts?.stores) {
    for (const [dbName, dbStores] of Object.entries(opts.stores)) {
      names.add(dbName);
      const m = new Map<string, any[]>();
      for (const [storeName, rows] of Object.entries(dbStores)) {
        m.set(storeName, [...rows]);
      }
      storeData.set(dbName, m);
    }
  }
  const delayMs = opts?.delayMs ?? 0;

  const idb: IndexedDbLike = {
    ...(supportsDatabases
      ? {
          databases: async () => [...names].map((name) => ({ name })),
        }
      : {}),
    ...(opts?.stores
      ? {
          open(name: string): IndexedDbOpenRequestLike {
            const dbMap = storeData.get(name) ?? new Map<string, any[]>();
            const storeNames = [...dbMap.keys()];
            const db: IndexedDbDatabaseLike = {
              objectStoreNames: storeNames,
              transaction(txStoreNames: string | string[]) {
                const list = Array.isArray(txStoreNames) ? txStoreNames : [txStoreNames];
                const tx: IndexedDbTransactionLike = {
                  objectStore(sName: string) {
                    if (!list.includes(sName)) {
                      throw new Error(`store ${sName} not in transaction`);
                    }
                    return {
                      clear() {
                        const rows = dbMap.get(sName);
                        if (rows) rows.length = 0;
                        clearedStores.push(`${name}:${sName}`);
                      },
                    };
                  },
                  oncomplete: null,
                  onerror: null,
                  onabort: null,
                };
                queueMicrotask(() => {
                  tx.oncomplete?.({ target: tx });
                });
                return tx;
              },
              close() {
                closedDbs.push(name);
              },
            };
            const req: IndexedDbOpenRequestLike = {
              result: db,
              onsuccess: null,
              onerror: null,
              onblocked: null,
              onupgradeneeded: null,
            };
            queueMicrotask(() => {
              req.onsuccess?.({ target: req });
            });
            return req;
          },
        }
      : {}),
    deleteDatabase(name: string): IndexedDbDeleteRequestLike {
      deleted.push(name);
      const req: IndexedDbDeleteRequestLike = {
        onsuccess: null,
        onerror: null,
        onblocked: null,
      };
      if (fireOnBlockedNames.has(name)) {
        // Fires onblocked immediately and never fires onsuccess (simulates another tab holding a handle).
        queueMicrotask(() => {
          req.onblocked?.({ target: req });
        });
        return req;
      }
      if (blockedNames.has(name)) {
        // Deliberately never fires onsuccess/onerror/onblocked to test timeout bound.
        return req;
      }
      const complete = () => {
        names.delete(name);
        storeData.delete(name);
        req.onsuccess?.({ target: req });
      };
      if (delayMs > 0) {
        setTimeout(complete, delayMs);
      } else {
        queueMicrotask(complete);
      }
      return req;
    },
  };

  return { idb, names, deleted, clearedStores, closedDbs, storeData };
}

describe("storageVersionGuard", () => {
  test("ignores invalid hostId or non-positive/non-integer daemonVersion", async () => {
    const ls = new MemoryStorage({ cache_code_session: '{"accessToken":"jwt"}' });
    const ss = new MemoryStorage();
    const fakeIdb = createFakeIndexedDb({ names: ["signaldb-rc:h1:sessions"] });
    let reloaded = 0;

    for (const [hostId, ver] of [
      ["", 6],
      ["   ", 6],
      ["h1", undefined],
      ["h1", null],
      ["h1", 0],
      ["h1", -2],
      ["h1", 6.5],
      ["h1", Number.NaN],
      ["h1", "6"],
    ] as Array<[string, unknown]>) {
      const res = await checkDaemonStorageVersion(hostId, ver, {
        localStorage: ls,
        sessionStorage: ss,
        indexedDB: fakeIdb.idb,
        reload: () => {
          reloaded++;
        },
        inFlightHosts: new Set(),
      });
      expect(res).toEqual({ action: "noop" });
    }

    expect(reloaded).toBe(0);
    expect(fakeIdb.deleted).toEqual([]);
    expect(ls.getItem(STORAGE_VERSIONS_KEY)).toBeNull();
  });

  test("brand-new clean browser stamps storageVersion without reloading", async () => {
    const ls = new MemoryStorage({
      cache_code_session: '{"accessToken":"jwt-abc","refreshToken":"ref-xyz"}',
      "llmgw-theme": "dark",
      "llmgw-accent": "violet",
      "llmgw-grid:keys.user": '{"sortModel":[]}',
    });
    const ss = new MemoryStorage({
      gw_stale_bundle_reload_at: "123456",
    });
    const fakeIdb = createFakeIndexedDb({ names: ["parakeet-cache-db"] });
    let reloadCount = 0;

    const first = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });

    expect(first).toEqual({ action: "stamped" });
    expect(reloadCount).toBe(0);
    expect(fakeIdb.deleted).toEqual([]);
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-a": 6,
    });
    expect(ls.getItem("cache_code_session")).toBe(
      '{"accessToken":"jwt-abc","refreshToken":"ref-xyz"}',
    );
    expect(ls.getItem("llmgw-theme")).toBe("dark");
    expect(ls.getItem("llmgw-accent")).toBe("violet");
    expect(ls.getItem("llmgw-grid:keys.user")).toBe('{"sortModel":[]}');

    const second = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });
    expect(second).toEqual({ action: "noop" });
    expect(reloadCount).toBe(0);
  });

  test("version mismatch (5 -> 6) purges Indirect Code IDB + stale cache, preserves auth & theme, writes 6 BEFORE reload", async () => {
    const ls = new MemoryStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-a": 5 }),
      cache_code_session: '{"accessToken":"jwt-keep","refreshToken":"ref-keep"}',
      "llmgw-theme": "high-contrast",
      "llmgw-accent": "blue",
      "llmgw-grid:admin.models": '{"sortModel":[{"colId":"name","sort":"asc"}]}',
      "unrelated-app-key": "keep-me",
      // Indirect Code stale caches:
      "llmgw-rc-session:host-a": "sess-old",
      "llmgw-rc-active-host": "host-a",
      "llmgw-rc-updates": '{"host-a":{"status":"idle"}}',
      "llmgw-update-done": "1.2.3",
      "llmgw-draft:host-a:sess-old": "unsent draft",
      "llmgw-edit:host-a:sess-old:0": '{"text":"edit"}',
      "gu:state:host-a:sess-old:w1": '{"count":1}',
      "ic:sidebarWidth": "300",
      "indirect-code:ephemeral": "stale",
    });
    const ss = new MemoryStorage({
      gw_stale_bundle_reload_at: "999999",
      "rc-mcp-oauth:state-1": '{"serverId":"s1"}',
      "indirect-code:temp": "drop-me",
    });
    const fakeIdb = createFakeIndexedDb({
      names: [
        "signaldb-rc:host-a:projects",
        "signaldb-rc:host-a:sessions",
        "signaldb-rc:host-a:config",
        "indirect-code-legacy",
        "parakeet-cache-db",
        "other-app-db",
      ],
    });

    let stateAtReload: {
      versions: string | null;
      guard: string | null;
      auth: string | null;
      theme: string | null;
      staleSession: string | null;
      remainingDbs: string[];
    } | null = null;
    let reloadCount = 0;

    const res = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
        stateAtReload = {
          versions: ls.getItem(STORAGE_VERSIONS_KEY),
          guard: ss.getItem(storageCleanReloadGuardKey("host-a", 6)),
          auth: ls.getItem("cache_code_session"),
          theme: ls.getItem("llmgw-theme"),
          staleSession: ls.getItem("llmgw-rc-session:host-a"),
          remainingDbs: [...fakeIdb.names].sort(),
        };
      },
      inFlightHosts: new Set(),
    });

    expect(res).toEqual({ action: "reloaded" });
    expect(reloadCount).toBe(1);

    // Persisted version 6 and anti-loop guard MUST be written BEFORE reload() fires.
    expect(stateAtReload).not.toBeNull();
    expect(JSON.parse(stateAtReload!.versions || "{}")).toEqual({ "host-a": 6 });
    expect(stateAtReload!.guard).toBe("1");
    expect(stateAtReload!.auth).toBe(
      '{"accessToken":"jwt-keep","refreshToken":"ref-keep"}',
    );
    expect(stateAtReload!.theme).toBe("high-contrast");
    expect(stateAtReload!.staleSession).toBeNull();
    expect(stateAtReload!.remainingDbs).toEqual(["other-app-db", "parakeet-cache-db"]);

    // Verify all Indirect Code cache keys were cleared and protected keys stayed intact.
    expect(ls.getItem("llmgw-accent")).toBe("blue");
    expect(ls.getItem("llmgw-grid:admin.models")).toBe(
      '{"sortModel":[{"colId":"name","sort":"asc"}]}',
    );
    expect(ls.getItem("unrelated-app-key")).toBe("keep-me");
    expect(ls.getItem("llmgw-rc-active-host")).toBeNull();
    expect(ls.getItem("llmgw-rc-updates")).toBeNull();
    expect(ls.getItem("llmgw-update-done")).toBeNull();
    expect(ls.getItem("llmgw-draft:host-a:sess-old")).toBeNull();
    expect(ls.getItem("llmgw-edit:host-a:sess-old:0")).toBeNull();
    expect(ls.getItem("gu:state:host-a:sess-old:w1")).toBeNull();
    expect(ls.getItem("ic:sidebarWidth")).toBeNull();
    expect(ls.getItem("indirect-code:ephemeral")).toBeNull();

    // Session storage: Indirect Code cache cleared, non-IC & anti-loop guard preserved.
    expect(ss.getItem("gw_stale_bundle_reload_at")).toBe("999999");
    expect(ss.getItem("rc-mcp-oauth:state-1")).toBeNull();
    expect(ss.getItem("indirect-code:temp")).toBeNull();
    expect(ss.getItem(storageCleanReloadGuardKey("host-a", 6))).toBe("1");
  });

  test("upgrade from unversioned v5 cache (prev === undefined + existing IDB) purges, stamps, and reloads once", async () => {
    const ls = new MemoryStorage({
      cache_code_session: '{"accessToken":"jwt-v5"}',
      "llmgw-theme": "dark",
      "llmgw-rc-session:host-a": "old-v5-session",
    });
    const ss = new MemoryStorage();
    const fakeIdb = createFakeIndexedDb({
      names: ["signaldb-rc:host-a:sessions", "signaldb-rc:host-a:projects"],
    });
    let reloadCount = 0;

    const first = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });

    expect(first).toEqual({ action: "reloaded" });
    expect(reloadCount).toBe(1);
    expect(fakeIdb.names.size).toBe(0);
    expect(ls.getItem("llmgw-rc-session:host-a")).toBeNull();
    expect(ls.getItem("cache_code_session")).toBe('{"accessToken":"jwt-v5"}');
    expect(ls.getItem("llmgw-theme")).toBe("dark");
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-a": 6,
    });

    // After reload, same daemon version is a clean noop.
    const afterReload = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });
    expect(afterReload).toEqual({ action: "noop" });
    expect(reloadCount).toBe(1);
  });

  test("multi-host isolation (Host A on 6, Host B on 5) never ping-pongs", async () => {
    const ls = new MemoryStorage({
      cache_code_session: '{"accessToken":"jwt"}',
    });
    const ss = new MemoryStorage();
    const fakeIdb = createFakeIndexedDb({ names: [] });
    let reloadCount = 0;
    const deps = () => ({
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set<string>(),
    });

    // Host A (v6) connects first on clean browser -> stamps hostA=6.
    expect(await checkDaemonStorageVersion("host-a", 6, deps())).toEqual({
      action: "stamped",
    });
    // Simulate SignalDB now having fresh v6 stores for Host A.
    fakeIdb.names.add("signaldb-rc:host-a:sessions");
    ls.setItem("llmgw-rc-session:host-a", "s-a1");

    // Host B (v5) connects -> must NOT think Host A's cache is stale cache for Host B.
    expect(await checkDaemonStorageVersion("host-b", 5, deps())).toEqual({
      action: "stamped",
    });
    expect(reloadCount).toBe(0);
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-a": 6,
      "host-b": 5,
    });

    // Alternating config pulls between Host A (6) and Host B (5) are always noop.
    for (let i = 0; i < 4; i++) {
      expect(await checkDaemonStorageVersion("host-a", 6, deps())).toEqual({
        action: "noop",
      });
      expect(await checkDaemonStorageVersion("host-b", 5, deps())).toEqual({
        action: "noop",
      });
    }
    expect(reloadCount).toBe(0);

    // When Host A later upgrades 6 -> 7, Host B's version stamp (5) is preserved.
    expect(await checkDaemonStorageVersion("host-a", 7, deps())).toEqual({
      action: "reloaded",
    });
    expect(reloadCount).toBe(1);
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-a": 7,
      "host-b": 5,
    });
    expect(await checkDaemonStorageVersion("host-b", 5, deps())).toEqual({
      action: "noop",
    });
    expect(reloadCount).toBe(1);
  });

  test("anti-loop guard blocks repeat reload if sessionStorage already recorded (hostId, v)", async () => {
    const ls = new MemoryStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-a": 5 }),
      "llmgw-rc-session:host-a": "keep-if-blocked",
    });
    const ss = new MemoryStorage({
      [storageCleanReloadGuardKey("host-a", 6)]: "1",
    });
    const fakeIdb = createFakeIndexedDb({
      names: ["signaldb-rc:host-a:sessions"],
    });
    let reloadCount = 0;

    const res = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });

    expect(res).toEqual({ action: "guard_blocked" });
    expect(reloadCount).toBe(0);
    expect(fakeIdb.deleted).toEqual([]);
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-a": 6,
    });
  });

  test("falls back to known host SignalDB names when indexedDB.databases is unavailable and bounds blocked deletes", async () => {
    const ls = new MemoryStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-ff": 5 }),
    });
    const ss = new MemoryStorage();
    const expectedKnown = knownIndirectCodeIdbNamesForHost("host-ff");
    const fakeIdb = createFakeIndexedDb({
      supportsDatabases: false,
      blockedNames: new Set([expectedKnown[0]!]),
    });
    let reloadCount = 0;

    const started = Date.now();
    const res = await checkDaemonStorageVersion("host-ff", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      deleteTimeoutMs: 40,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });
    const elapsed = Date.now() - started;

    expect(res).toEqual({ action: "reloaded" });
    expect(reloadCount).toBe(1);
    expect(fakeIdb.deleted.sort()).toEqual([...expectedKnown].sort());
    expect(elapsed).toBeLessThan(1000);
  });

  test("deduplicates concurrent calls per hostId", async () => {
    const ls = new MemoryStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-a": 5 }),
    });
    const ss = new MemoryStorage();
    const fakeIdb = createFakeIndexedDb({
      names: ["signaldb-rc:host-a:sessions"],
      delayMs: 25,
    });
    const inFlightHosts = new Set<string>();
    let reloadCount = 0;

    const [r1, r2] = await Promise.all([
      checkDaemonStorageVersion("host-a", 6, {
        localStorage: ls,
        sessionStorage: ss,
        indexedDB: fakeIdb.idb,
        reload: () => {
          reloadCount++;
        },
        inFlightHosts,
      }),
      checkDaemonStorageVersion("host-a", 6, {
        localStorage: ls,
        sessionStorage: ss,
        indexedDB: fakeIdb.idb,
        reload: () => {
          reloadCount++;
        },
        inFlightHosts,
      }),
    ]);

    expect([r1.action, r2.action].sort()).toEqual(["noop", "reloaded"]);
    expect(reloadCount).toBe(1);
    expect(inFlightHosts.size).toBe(0);
  });

  test("preBootSnapshot prevents false reload when SignalDB opens fresh empty stores on a clean browser", async () => {
    const ls = new MemoryStorage({
      cache_code_session: '{"accessToken":"jwt"}',
      "llmgw-theme": "light",
    });
    const ss = new MemoryStorage();
    const fakeIdb = createFakeIndexedDb({ names: [] });

    // Captured at createMirror() time before buildStore() opens empty DBs.
    const preBootSnapshot = capturePreBootCacheSnapshot({
      localStorage: ls,
      indexedDB: fakeIdb.idb,
    });

    // Simulate SignalDB opening fresh empty databases and active host key during boot.
    fakeIdb.names.add("signaldb-rc:host-new:projects");
    fakeIdb.names.add("signaldb-rc:host-new:sessions");
    ls.setItem("llmgw-rc-active-host", "host-new");

    let reloadCount = 0;
    const res = await checkDaemonStorageVersion("host-new", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      preBootSnapshot,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });

    expect(res).toEqual({ action: "stamped" });
    expect(reloadCount).toBe(0);
    expect(JSON.parse(ls.getItem(STORAGE_VERSIONS_KEY) || "{}")).toEqual({
      "host-new": 6,
    });
  });

  test("onblocked firing with populated object stores still empties all stores via .clear() and closes handles", async () => {
    const ls = new MemoryStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-b": 5 }),
    });
    const ss = new MemoryStorage();
    const blockedDb = "signaldb-rc:host-b:sessions";
    const otherDb = "signaldb-rc:host-b:projects";
    const fakeIdb = createFakeIndexedDb({
      fireOnBlockedNames: new Set([blockedDb]),
      stores: {
        [blockedDb]: {
          items: [{ id: "s1", title: "Stale session" }, { id: "s2", title: "Old session" }],
          meta: [{ id: "m1" }],
        },
        [otherDb]: {
          items: [{ id: "p1", name: "Old project" }],
        },
        "unrelated-db": {
          items: [{ id: "keep" }],
        },
      },
    });
    let reloadCount = 0;

    const started = Date.now();
    const res = await checkDaemonStorageVersion("host-b", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      deleteTimeoutMs: 40,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });
    const elapsed = Date.now() - started;

    expect(res).toEqual({ action: "reloaded" });
    expect(reloadCount).toBe(1);
    // Blocked DB stayed in names because onsuccess never fired, but ALL its stores MUST be emptied!
    expect(fakeIdb.names.has(blockedDb)).toBe(true);
    expect(fakeIdb.storeData.get(blockedDb)?.get("items")).toEqual([]);
    expect(fakeIdb.storeData.get(blockedDb)?.get("meta")).toEqual([]);
    expect(fakeIdb.clearedStores).toContain(`${blockedDb}:items`);
    expect(fakeIdb.clearedStores).toContain(`${blockedDb}:meta`);
    expect(fakeIdb.closedDbs).toContain(blockedDb);
    // Non-blocked Indirect Code DB was both cleared and deleted.
    expect(fakeIdb.names.has(otherDb)).toBe(false);
    // Unrelated DB was never touched.
    expect(fakeIdb.storeData.get("unrelated-db")?.get("items")).toEqual([{ id: "keep" }]);
    // Did not resolve instantaneously on onblocked (waited up to deleteTimeoutMs for versionchange close).
    expect(elapsed).toBeGreaterThanOrEqual(25);
  });

  test("returns guard_blocked without reloading when both localStorage.setItem and sessionStorage.setItem throw", async () => {
    class ThrowingSetStorage extends MemoryStorage {
      override setItem(_key: string, _value: string): void {
        throw new Error("QuotaExceededError");
      }
    }

    const ls = new ThrowingSetStorage({
      [STORAGE_VERSIONS_KEY]: JSON.stringify({ "host-a": 5 }),
      "llmgw-rc-session:host-a": "stale-sess",
      cache_code_session: '{"accessToken":"jwt-keep"}',
    });
    const ss = new ThrowingSetStorage();
    const fakeIdb = createFakeIndexedDb({
      names: ["signaldb-rc:host-a:sessions"],
    });
    let reloadCount = 0;

    const res = await checkDaemonStorageVersion("host-a", 6, {
      localStorage: ls,
      sessionStorage: ss,
      indexedDB: fakeIdb.idb,
      reload: () => {
        reloadCount++;
      },
      inFlightHosts: new Set(),
    });

    expect(res).toEqual({ action: "guard_blocked" });
    expect(reloadCount).toBe(0);
    // Cleanup still ran safely and auth remained untouched.
    expect(fakeIdb.names.size).toBe(0);
    expect(ls.getItem("llmgw-rc-session:host-a")).toBeNull();
    expect(ls.getItem("cache_code_session")).toBe('{"accessToken":"jwt-keep"}');
  });

  test("createClosingIndexedDBAdapter closes handles after load/save, wires onversionchange, and respects disposed tracker", async () => {
    const g = globalThis as Record<string, any>;
    const prevIdb = g.indexedDB;
    const openedHandles: Array<{ closed: boolean; onversionchange: (() => void) | null }> = [];
    const rows = new Map<string, any>();

    g.indexedDB = {
      open(dbName: string, version: number) {
        expect(dbName).toBe("signaldb-rc:h1:config");
        expect(version).toBe(1);
        const handle: any = {
          closed: false,
          onversionchange: null as (() => void) | null,
          objectStoreNames: { contains: () => true },
          transaction(_store: string, mode: string) {
            const tx: any = {
              oncomplete: null,
              onerror: null,
              onabort: null,
              objectStore() {
                return {
                  getAll() {
                    const req: any = { result: [...rows.values()], onsuccess: null, onerror: null };
                    queueMicrotask(() => {
                      req.onsuccess?.();
                      tx.oncomplete?.();
                    });
                    return req;
                  },
                  put(item: any) {
                    rows.set(item.id, item);
                  },
                  delete(id: string) {
                    rows.delete(id);
                  },
                };
              },
            };
            if (mode === "readwrite") {
              queueMicrotask(() => tx.oncomplete?.());
            }
            return tx;
          },
          close() {
            this.closed = true;
          },
        };
        openedHandles.push(handle);
        const openReq: any = { result: handle, onupgradeneeded: null, onsuccess: null, onerror: null };
        queueMicrotask(() => openReq.onsuccess?.());
        return openReq;
      },
    };

    try {
      const tracker = { dbs: new Set<IDBDatabase>(), disposed: false };
      const adapter = createClosingIndexedDBAdapter<{ id: string; v: number }>(
        "rc:h1:config",
        tracker,
      );

      await adapter.save([], {
        added: [{ id: "daemon", v: 6 }],
        modified: [],
        removed: [],
      });
      expect(openedHandles).toHaveLength(1);
      expect(openedHandles[0]!.closed).toBe(true);
      expect(typeof openedHandles[0]!.onversionchange).toBe("function");
      expect(tracker.dbs.size).toBe(0);

      const loaded = await adapter.load();
      expect("items" in loaded ? loaded.items : []).toEqual([{ id: "daemon", v: 6 }]);
      expect(openedHandles).toHaveLength(2);
      expect(openedHandles[1]!.closed).toBe(true);
      expect(tracker.dbs.size).toBe(0);

      // Once disposed, further load/save calls MUST NOT open IndexedDB.
      tracker.disposed = true;
      await adapter.save([], { added: [{ id: "late", v: 7 }], modified: [], removed: [] });
      const afterDispose = await adapter.load();
      expect("items" in afterDispose ? afterDispose.items : []).toEqual([]);
      expect(openedHandles).toHaveLength(2);
    } finally {
      if (prevIdb === undefined) delete g.indexedDB;
      else g.indexedDB = prevIdb;
    }
  });

  test("clearDatabaseStores aborts onupgradeneeded when oldVersion === 0 so ghost databases are never created", async () => {
    let aborted = 0;
    let txStarted = 0;
    const idb: IndexedDbLike = {
      open(): IndexedDbOpenRequestLike {
        const req: IndexedDbOpenRequestLike = {
          result: {
            objectStoreNames: [],
            transaction() {
              txStarted++;
              throw new Error("should not open transaction on aborted ghost db");
            },
            close() {},
          },
          transaction: {
            objectStore() {
              throw new Error("should not access objectStore on aborted ghost db");
            },
            oncomplete: null,
            onerror: null,
            onabort: null,
            abort() {
              aborted++;
              queueMicrotask(() => req.onerror?.({ target: req }));
            },
          },
          onsuccess: null,
          onerror: null,
          onblocked: null,
          onupgradeneeded: null,
        };
        queueMicrotask(() => {
          req.onupgradeneeded?.({ oldVersion: 0, target: req });
        });
        return req;
      },
      deleteDatabase(): IndexedDbDeleteRequestLike {
        return { onsuccess: null, onerror: null, onblocked: null };
      },
    };

    await clearDatabaseStores(idb, "signaldb-rc:nonexistent:sessions", 500);
    expect(aborted).toBe(1);
    expect(txStarted).toBe(0);
  });
});
