import { afterEach, beforeEach, describe, expect, test } from "bun:test";
import { readFileSync } from "fs";
import path from "path";

import {
  api,
  currentSession,
  policyRevision,
  setSession,
  type Session,
} from "../web/src/api";

const ROOT = path.resolve(import.meta.dir, "..");
const LS_KEY = "cache_code_session";

function makeSession(accessToken: string, refreshToken: string, role: "admin" | "user" = "admin"): Session {
  return {
    accessToken,
    refreshToken,
    user: {
      id: "usr_1",
      email: "owner@example.com",
      name: "Owner",
      role,
      hasPassword: true,
      googleLinked: false,
      totpEnabled: false,
      status: "active",
      createdAt: 1700000000000,
    },
  };
}

describe("gateway stale-session token refresh & remount loop prevention", () => {
  const origFetch = globalThis.fetch;
  const origLocalStorage = (globalThis as any).localStorage;
  let store: Map<string, string>;

  beforeEach(() => {
    store = new Map();
    (globalThis as any).localStorage = {
      get length() {
        return store.size;
      },
      key(i: number) {
        return Array.from(store.keys())[i] ?? null;
      },
      getItem(k: string) {
        return store.get(k) ?? null;
      },
      setItem(k: string, v: string) {
        store.set(k, String(v));
      },
      removeItem(k: string) {
        store.delete(k);
      },
      clear() {
        store.clear();
      },
    };
    setSession(null);
  });

  afterEach(() => {
    setSession(null);
    globalThis.fetch = origFetch;
    if (origLocalStorage === undefined) {
      delete (globalThis as any).localStorage;
    } else {
      (globalThis as any).localStorage = origLocalStorage;
    }
  });

  test("staggered 401s from concurrent overview requests rotate tokens ONCE without revoking fresh token or bumping policyRevision", async () => {
    setSession(makeSession("access_expired_1", "refresh_1"));
    const revBefore = policyRevision();

    let activeAccess = "access_fresh_2";
    let activeRefresh = "refresh_1";
    let refreshCount = 0;

    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url === "/api/auth/refresh") {
        refreshCount++;
        const body = JSON.parse(String(init?.body ?? "{}"));
        if (body.refreshToken !== activeRefresh) {
          return new Response(JSON.stringify({ success: false, error: "session expired" }), {
            status: 401,
            headers: { "Content-Type": "application/json" },
          });
        }
        // Rotating revokes the previous token family entry on the server (just like server/auth.ts:235).
        activeAccess = `access_fresh_${refreshCount + 1}`;
        activeRefresh = `refresh_${refreshCount + 1}`;
        return new Response(
          JSON.stringify({
            success: true,
            accessToken: activeAccess,
            refreshToken: activeRefresh,
            user: makeSession(activeAccess, activeRefresh).user,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }

      const authHeader = (init?.headers as Record<string, string> | undefined)?.Authorization ?? "";
      const token = authHeader.replace(/^Bearer\s+/i, "");
      if (token !== activeAccess) {
        // Stagger 401 delivery so later calls arrive AFTER refreshSingleFlight() already cleared.
        const delayMs = url.includes("slow") ? 35 : 0;
        if (delayMs) await new Promise((r) => setTimeout(r, delayMs));
        return new Response(JSON.stringify({ success: false, error: "invalid or expired token" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ ok: true, path: url }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }) as typeof fetch;

    const results = await Promise.all([
      api("GET", "/api/usage/overview"),
      api("GET", "/api/usage/daily?slow=1"),
      api("GET", "/api/keys?slow=2"),
      api("GET", "/api/billing?slow=3"),
      api("GET", "/api/usage/filter-options?slow=4"),
    ]);

    expect(results.every((r) => r.ok === true)).toBe(true);
    // CRITICAL: Refresh MUST happen exactly ONCE — staggered 401s for access_expired_1
    // must reuse access_fresh_2 directly instead of rotating again and revoking it.
    expect(refreshCount).toBe(1);
    expect(currentSession()?.accessToken).toBe("access_fresh_2");
    expect(currentSession()?.refreshToken).toBe("refresh_2");
    // Same-identity token rotation MUST NOT bump policyRevision (no cascading resource refetch).
    expect(policyRevision()).toBe(revBefore);
  });

  test("expired refresh token cleanly clears session to redirect to login", async () => {
    setSession(makeSession("access_expired", "refresh_expired"));
    let refreshCalls = 0;

    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url === "/api/auth/refresh") {
        refreshCalls++;
        return new Response(JSON.stringify({ success: false, error: "session expired" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ success: false, error: "expired" }), {
        status: 401,
        headers: { "Content-Type": "application/json" },
      });
    }) as typeof fetch;

    await expect(api("GET", "/api/usage/overview")).rejects.toThrow();
    expect(refreshCalls).toBe(1);
    expect(currentSession()).toBeNull();
    expect(store.get(LS_KEY)).toBeUndefined();
  });

  test("transient 502 / network failure during refresh preserves session instead of logging out", async () => {
    setSession(makeSession("access_expired", "refresh_valid"));

    globalThis.fetch = (async (input: RequestInfo | URL) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url === "/api/auth/refresh") {
        throw new TypeError("Failed to fetch");
      }
      return new Response(JSON.stringify({ success: false, error: "expired" }), {
        status: 401,
        headers: { "Content-Type": "application/json" },
      });
    }) as typeof fetch;

    await expect(api("GET", "/api/usage/overview")).rejects.toThrow();
    expect(currentSession()?.refreshToken).toBe("refresh_valid");
  });

  test("sibling-tab refresh written to localStorage is adopted without triggering another refresh", async () => {
    setSession(makeSession("access_old", "refresh_old"));
    let refreshCalls = 0;

    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input.toString();
      if (url === "/api/auth/refresh") {
        refreshCalls++;
        return new Response(JSON.stringify({ success: false }), { status: 401 });
      }
      const token = ((init?.headers as Record<string, string> | undefined)?.Authorization ?? "").replace(/^Bearer\s+/i, "");
      if (token === "access_old") {
        // Simulate sibling tab finishing rotation into localStorage while our call was in flight.
        store.set(LS_KEY, JSON.stringify(makeSession("access_tab2", "refresh_tab2")));
        return new Response(JSON.stringify({ success: false, error: "expired" }), {
          status: 401,
          headers: { "Content-Type": "application/json" },
        });
      }
      return new Response(JSON.stringify({ ok: true, token }), {
        status: 200,
        headers: { "Content-Type": "application/json" },
      });
    }) as typeof fetch;

    const res = await api("GET", "/api/usage/overview");
    expect(res).toEqual({ ok: true, token: "access_tab2" });
    expect(refreshCalls).toBe(0);
    expect(currentSession()?.accessToken).toBe("access_tab2");
  });

  test("Root router uses primitive auth/role memos and stale-chunk reload recovery", () => {
    const indexSrc = readFileSync(path.join(ROOT, "web/src/index.tsx"), "utf-8");
    expect(indexSrc).toContain("const isAuthenticated = createMemo(() => Boolean(currentSession()));");
    expect(indexSrc).toContain('const isAdmin = createMemo(() => currentSession()?.user.role === "admin");');
    expect(indexSrc).toContain("reloadStaleBundleOnce");
    expect(indexSrc).toContain("checkForUpdatedBundle");
    expect(indexSrc).not.toContain("onSessionChange");
  });
});
