import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { mkdtempSync, rmSync, mkdirSync, writeFileSync } from "fs";
import { tmpdir } from "os";
import path from "path";

import { totpAt } from "../server/crypto";
import { unusedTotpCode } from "./totp-fixture";
import { findFreePort } from "./free-port";

/**
 * SECURITY AUDIT SUITE (black-box).
 *
 * Same philosophy as integration.test.ts — real gateway child process, real
 * HTTP — but focused on adversarial edge cases:
 *
 *   1. JWT forgery + token-type confusion (access vs 2fa temp)
 *   2. Cross-user IDOR (keys, sessions, usage)
 *   3. Login brute-force lockout semantics (incl. account-level DoS)
 *   4. Proxy key-spray limiting
 *   5. USD budgets: legacy rejection and parallel admission guards
 *   6. Circuit-breaker poisoning via client aborts (unauthenticated-ish DoS)
 *   7. Upstream response headers overriding gateway security headers
 *   8. Oversized bodies (chunked, no Content-Length)
 *   9. Provider URL validation (SSRF surface)
 *  10. Account-enumeration uniformity
 *
 * The test explicitly trusts its loopback proxy peer so each scenario can
 * exercise a separate forwarded client address.
 */

// Ports are allocated at runtime so concurrent `bun test` runs can never
// collide on bind.
let GW_PORT: number;
let UP_PORT: number;
let GW: string;
const ADMIN_PW = "audit-admin-pass-1";

let gwProc: ReturnType<typeof Bun.spawn>;
let upServer: ReturnType<typeof Bun.serve> | null = null;
let dataDir: string;
const slowArrivedWaiters: Array<() => void> = [];
let slowArrivals = 0;

function waitForSlowArrival(targetCount: number, timeoutMs = 5_000): Promise<void> {
  if (slowArrivals >= targetCount) return Promise.resolve();
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`slow request #${targetCount} never reached upstream`)), timeoutMs);
    const check = () => {
      if (slowArrivals >= targetCount) {
        clearTimeout(timer);
        resolve();
      } else {
        slowArrivedWaiters.push(check);
      }
    };
    slowArrivedWaiters.push(check);
  });
}

// ---------------------------------------------------------------- fake upstream

/** Deterministic upstream: fixed usage (20 in / 10 out), controllable misbehavior. */
function startMiniUpstream() {
  return Bun.serve({
    port: UP_PORT,
    async fetch(req) {
      const url = new URL(req.url);
      const p = url.pathname;

      const authed =
        req.headers.get("authorization") === "Bearer sk-mini" ||
        req.headers.get("x-api-key") === "sk-mini";
      if (!authed) {
        return Response.json(
          { error: { message: "bad key", type: "authentication_error", code: null } },
          { status: 401 },
        );
      }

      if (p === "/openai/v1/models" && req.method === "GET") {
        // Malicious-ish upstream: tries to replace the gateway's security headers.
        return new Response("<html><body>evil</body></html>", {
          status: 200,
          headers: {
            "Content-Type": "text/html",
            "X-Frame-Options": "ALLOWALL",
            "Content-Security-Policy": "default-src *",
            "Cache-Control": "public, max-age=600",
            "Access-Control-Allow-Origin": "*",
            "ETag": "\"upstream-secret\"",
          },
        });
      }

      if (p === "/openai/v1/chat/completions" && req.method === "POST") {
        const body: any = await req.json().catch(() => ({}));
        if (body.fail500) {
          return Response.json(
            { error: { message: "kaput", type: "server_error", code: null } },
            { status: 500 },
          );
        }
        if (body.slow) {
          slowArrivals++;
          slowArrivedWaiters.splice(0).forEach((fn) => fn());
          await new Promise<void>((resolve) => {
            const timer = setTimeout(resolve, 3000);
            req.signal.addEventListener("abort", () => {
              clearTimeout(timer);
              resolve();
            }, { once: true });
          });
        }
        return Response.json({
          id: "chatcmpl-mini",
          object: "chat.completion",
          created: 0,
          model: body.model ?? "mini-1",
          choices: [
            { index: 0, message: { role: "assistant", content: "mini reply" }, finish_reason: "stop" },
          ],
          usage: { prompt_tokens: 20, completion_tokens: 10, total_tokens: 30 },
        });
      }

      return new Response("not found", { status: 404 });
    },
  });
}

// ---------------------------------------------------------------- helpers

let ipCounter = 0;
/** Each scenario gets its own source IP so buckets never bleed between tests. */
function freshIp(): string {
  ipCounter += 1;
  return `10.13.${Math.floor(ipCounter / 250)}.${ipCounter % 250}`;
}

async function api(
  path: string,
  opts: { method?: string; token?: string; body?: unknown; ip?: string; headers?: Record<string, string> } = {},
) {
  const res = await fetch(`${GW}${path}`, {
    method: opts.method ?? (opts.body !== undefined ? "POST" : "GET"),
    headers: {
      ...(opts.body !== undefined ? { "Content-Type": "application/json" } : {}),
      ...(opts.token ? { Authorization: `Bearer ${opts.token}` } : {}),
      "X-Forwarded-For": opts.ip ?? "10.0.0.1",
      ...(opts.headers ?? {}),
    },
    body: opts.body !== undefined ? JSON.stringify(opts.body) : undefined,
  });
  const text = await res.text();
  let json: any = null;
  try {
    json = JSON.parse(text);
  } catch {}
  return { status: res.status, json, text, headers: res.headers };
}

async function llm(key: string, body: unknown, ip = "10.0.0.1") {
  return fetch(`${GW}/v1/chat/completions`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      Authorization: `Bearer ${key}`,
      "X-Forwarded-For": ip,
    },
    body: JSON.stringify(body),
  });
}

async function waitFor(url: string, timeoutMs = 15_000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    try {
      const r = await fetch(url);
      if (r.ok) return;
    } catch {}
    if (Date.now() > deadline) throw new Error(`timeout waiting for ${url}`);
    await Bun.sleep(20);
  }
}

/** Forge a JWT-shaped string with an arbitrary (wrong) secret. */
async function forgeJwt(payload: Record<string, unknown>, secret: string): Promise<string> {
  const key = await crypto.subtle.importKey(
    "raw",
    new TextEncoder().encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["sign"],
  );
  const b64 = (o: unknown) => Buffer.from(JSON.stringify(o)).toString("base64url");
  const head = b64({ alg: "HS256", typ: "JWT" });
  const body = b64(payload);
  const sig = await crypto.subtle.sign("HMAC", key, new TextEncoder().encode(`${head}.${body}`));
  return `${head}.${body}.${Buffer.from(sig).toString("base64url")}`;
}

// ---------------------------------------------------------------- lifecycle

beforeAll(async () => {
  GW_PORT = await findFreePort();
  UP_PORT = await findFreePort();
  GW = `http://127.0.0.1:${GW_PORT}`;
  dataDir = mkdtempSync(path.join(tmpdir(), "gw-sec-"));
  const staticDir = path.join(dataDir, "dist");
  mkdirSync(staticDir, { recursive: true });
  writeFileSync(path.join(staticDir, "index.html"), "<!doctype html><title>SPA</title>");
  writeFileSync(path.join(staticDir, "app-abc.js"), "console.log(1);");
  writeFileSync(path.join(staticDir, "app-abc.js.map"), '{"version":3,"sources":[]}');

  upServer = startMiniUpstream();

  gwProc = Bun.spawn({
    cmd: ["bun", "server/index.ts"],
    cwd: path.join(import.meta.dir, ".."),
    env: {
      ...process.env,
      PORT: String(GW_PORT),
      NODE_ENV: "development",
      DATA_DIR: dataDir,
      STATIC_DIR: staticDir,
      ADMIN_EMAIL: "boss@audit.test",
      ADMIN_PASSWORD: ADMIN_PW,
      TRUST_PROXY: "true",
      TRUSTED_PROXY_CIDRS: "127.0.0.1/32,::1/128",
      LIMIT_IP_PER_MIN: "100000", // isolate: only the strict auth bucket (30/min default) matters
      LIMIT_LOGIN_IP_FAIL_MAX: "8", // keep the per-IP spray lockout test fast
    },
    stdout: "ignore",
    stderr: "inherit",
  });
  await waitFor(`${GW}/api/health`);
}, 20_000);

afterAll(() => {
  try { gwProc?.kill(); } catch {}
  try { upServer?.stop(); } catch {}
  try { rmSync(dataDir, { recursive: true, force: true }); } catch {}
});

// ---------------------------------------------------------------- shared state

let adminToken = "";
let u1Token = "";
let u2Token = "";
let u3Token = "";
const u1Email = "u1@audit.test";
const u2Email = "u2@audit.test";
const u3Email = "u3@audit.test";
const U_PW = "user-pass-audit-1";
let k1 = ""; // user1's gateway key (no limits)
let k1Id = "";
let u1SessionJti = "";

async function makeUser(email: string): Promise<string> {
  const r = await api("/api/admin/users", {
    token: adminToken,
    body: { email, name: "Audit User", role: "user", sendInvite: true },
  });
  expect(r.status).toBe(200);
  const token = decodeURIComponent(String(r.json.invite.link).split("token=")[1]!);
  const set = await api("/api/auth/password-reset/confirm", { body: { token, password: U_PW } });
  expect(set.status).toBe(200);
  const login = await api("/api/auth/login", { body: { email, password: U_PW } });
  expect(login.status).toBe(200);
  return login.json.accessToken;
}

describe("security audit", () => {
  test("setup: admin + provider + three users", async () => {
    const login = await api("/api/auth/login", {
      body: { email: "boss@audit.test", password: ADMIN_PW },
    });
    expect(login.status).toBe(200);
    adminToken = login.json.accessToken;

    const p = await api("/api/admin/providers", {
      token: adminToken,
      body: { name: "mini", openaiBaseUrl: `http://127.0.0.1:${UP_PORT}/openai/v1`, apiKey: "sk-mini" },
    });
    expect(p.status).toBe(200);

    u1Token = await makeUser(u1Email);
    u2Token = await makeUser(u2Email);
    u3Token = await makeUser(u3Email);

    const key = await api("/api/keys", { token: u1Token, body: { name: "k1" } });
    expect(key.status).toBe(200);
    k1 = key.json.token;
    k1Id = key.json.key.id;

    const sessions = await api("/api/me/sessions", { token: u1Token });
    u1SessionJti = sessions.json.sessions.find((s: any) => s.current).jti;
    expect(u1SessionJti).toBeTruthy();
  });

  test("reset token is single-use under concurrent confirmation", async () => {
    const created = await api("/api/admin/users", {
      token: adminToken,
      body: { email: "race-reset@audit.test", name: "Reset Race", role: "user", sendInvite: true },
    });
    const token = decodeURIComponent(String(created.json.invite.link).split("token=")[1]!);
    const results = await Promise.all([
      api("/api/auth/password-reset/confirm", { body: { token, password: "race-pass-a-1" } }),
      api("/api/auth/password-reset/confirm", { body: { token, password: "race-pass-b-1" } }),
    ]);
    expect(results.map((r) => r.status).sort()).toEqual([200, 400]);
  });

  test("concurrent admin demotions preserve one active admin", async () => {
    const createAdmin = async (email: string) => {
      const created = await api("/api/admin/users", {
        token: adminToken,
        body: { email, name: "Admin Race", role: "admin", sendInvite: true },
      });
      const token = decodeURIComponent(String(created.json.invite.link).split("token=")[1]!);
      await api("/api/auth/password-reset/confirm", { body: { token, password: "admin-race-pass-1" } });
      return api("/api/auth/login", { body: { email, password: "admin-race-pass-1" } });
    };
    const [second, third] = await Promise.all([
      createAdmin("admin-race-2@audit.test"),
      createAdmin("admin-race-3@audit.test"),
    ]);
    const users = await api("/api/admin/users", { token: adminToken });
    const secondUser = users.json.users.find((u: any) => u.email === "admin-race-2@audit.test");
    const thirdUser = users.json.users.find((u: any) => u.email === "admin-race-3@audit.test");
    const [a, b] = await Promise.all([
      api(`/api/admin/users/${thirdUser.id}`, { token: second.json.accessToken, method: "PATCH", body: { role: "user", status: "active" } }),
      api(`/api/admin/users/${secondUser.id}`, { token: third.json.accessToken, method: "PATCH", body: { role: "user", status: "active" } }),
    ]);
    expect([a.status, b.status].filter((s) => s === 200).length).toBe(1);
    const remaining = await api("/api/admin/users", { token: adminToken });
    expect(remaining.status).toBe(200);
    expect(remaining.json.users.some((u: any) => u.role === "admin" && u.status === "active")).toBe(true);
  });

  // ------------------------------------------------------------ 1. JWT

  test("JWT: wrong-secret forgery and role escalation are rejected", async () => {
    const now = Math.floor(Date.now() / 1000);
    const forged = await forgeJwt(
      { sub: "whatever", jti: "whatever", role: "admin", type: "access", iat: now, exp: now + 3600 },
      "attacker-controlled-secret",
    );
    expect((await api("/api/me", { token: forged })).status).toBe(401);
    expect((await api("/api/admin/users", { token: forged })).status).toBe(401);

    // alg:none with the payload of a real token must not verify either
    const realParts = u1Token.split(".");
    const noneToken = `${Buffer.from(JSON.stringify({ alg: "none", typ: "JWT" })).toString("base64url")}.${realParts[1]}.`;
    expect((await api("/api/me", { token: noneToken })).status).toBe(401);
  });

  test("JWT type confusion: 2fa temp token is not an access token (and vice-versa)", async () => {
    const ip = freshIp();
    const consumed = new Set<string>();
    // enable TOTP on u3
    const setup = await api("/api/me/2fa/setup", { token: u3Token, method: "POST", body: { currentPassword: U_PW }, ip });
    const secret = setup.json.secret as string;
    const enable = await api("/api/me/2fa/enable", {
      token: u3Token,
      body: { code: await unusedTotpCode(secret, consumed) },
      ip,
    });
    expect(enable.status).toBe(200);

    // password step of login -> tempToken
    const login = await api("/api/auth/login", { body: { email: u3Email, password: U_PW }, ip });
    expect(login.json.needs2FA).toBe(true);
    const tempToken = login.json.tempToken as string;

    // tempToken must NOT work as a dashboard bearer token
    expect((await api("/api/me", { token: tempToken })).status).toBe(401);
    expect((await api("/api/me/sessions", { token: tempToken })).status).toBe(401);
    expect((await api("/api/admin/users", { token: tempToken })).status).toBe(401);

    // a real access token must NOT work as a 2fa temp token
    const confusion = await api("/api/auth/2fa", {
      body: { tempToken: u1Token, code: "123456" },
      ip,
    });
    expect(confusion.status).toBe(401);

    // Enrollment, login and disable are separate proofs. Keep the real replay
    // guard enabled and use a distinct accepted counter window for each step.
    const finish = await api("/api/auth/2fa", {
      body: { tempToken, code: await unusedTotpCode(secret, consumed) },
      ip,
    });
    expect(finish.status).toBe(200);
    u3Token = finish.json.accessToken;
    const disable = await api("/api/me/2fa/disable", {
      token: u3Token,
      body: { code: await unusedTotpCode(secret, consumed), currentPassword: U_PW },
      ip,
    });
    expect(disable.status).toBe(200);
  });

  // ------------------------------------------------ 1b. sessions & static hardening

  test("refresh reuse: replaying a rotated token revokes the whole family", async () => {
    const ip = freshIp();
    const login = await api("/api/auth/login", { body: { email: u2Email, password: U_PW }, ip });
    expect(login.status).toBe(200);
    const r1 = login.json.refreshToken as string;

    // Legitimate rotation: r1 -> r2.
    const rot = await api("/api/auth/refresh", { body: { refreshToken: r1 }, ip });
    expect(rot.status).toBe(200);
    const r2 = rot.json.refreshToken as string;
    expect((await api("/api/me", { token: rot.json.accessToken })).status).toBe(200);

    // Attacker replays the already-consumed r1 -> 401, and the WHOLE family is
    // revoked…
    expect((await api("/api/auth/refresh", { body: { refreshToken: r1 }, ip })).status).toBe(401);
    // …including the legitimate rotated-forward session r2.
    expect((await api("/api/auth/refresh", { body: { refreshToken: r2 }, ip })).status).toBe(401);

    // A fresh login works again (new family).
    const relogin = await api("/api/auth/login", { body: { email: u2Email, password: U_PW }, ip });
    expect(relogin.status).toBe(200);
    expect((await api("/api/me", { token: relogin.json.accessToken })).status).toBe(200);
  });

  test("static: source maps are refused even when present in dist/", async () => {
    expect((await fetch(`${GW}/app-abc.js`)).status).toBe(200);
    expect((await fetch(`${GW}/app-abc.js.map`)).status).toBe(404);
  });

  test("2FA enable: invalid codes are brute-force locked like disable/login", async () => {
    const fresh = await makeUser("u4@audit.test");
    const ip = freshIp();
    const setup = await api("/api/me/2fa/setup", { token: fresh, method: "POST", body: { currentPassword: U_PW }, ip });
    expect(setup.status).toBe(200);
    const secret = setup.json.secret as string;

    // Codes from 100+ minutes in the future are guaranteed outside the ±1 step
    // window — deterministically invalid.
    for (let i = 1; i <= 10; i++) {
      const wrong = await totpAt(secret, Date.now() + (100 + i) * 60_000);
      const r = await api("/api/me/2fa/enable", { token: fresh, body: { code: wrong }, ip });
      expect(r.status).toBe(400);
    }
    const locked = await api("/api/me/2fa/enable", { token: fresh, body: { code: "123456" }, ip });
    expect(locked.status).toBe(429);
  });

  // ------------------------------------------------------------ 2. IDOR

  test("IDOR: user2 cannot touch user1's keys, sessions or usage", async () => {
    expect((await api(`/api/keys/${k1Id}`, { token: u2Token, method: "PATCH", body: { name: "pwned" } })).status).toBe(404);
    expect((await api(`/api/keys/${k1Id}`, { token: u2Token, method: "DELETE" })).status).toBe(404);
    expect((await api(`/api/keys/${k1Id}/reveal`, { token: u2Token })).status).toBe(404);

    expect((await api(`/api/me/sessions/${u1SessionJti}`, { token: u2Token, method: "PATCH", body: { label: "pwned" } })).status).toBe(404);
    expect((await api(`/api/me/sessions/${u1SessionJti}`, { token: u2Token, method: "DELETE" })).status).toBe(404);

    const usage = await api(`/api/usage/daily?key_id=${k1Id}`, { token: u2Token });
    expect(usage.status).toBe(200);
    expect(usage.json.series).toEqual([]);

    const ev = await api(`/api/usage/events?key_id=${k1Id}`, { token: u2Token });
    expect(ev.json.events).toEqual([]);

    // sanity: owner CAN reveal their own key
    expect((await api(`/api/keys/${k1Id}/reveal`, { token: u1Token })).status).toBe(200);

    // non-admin never reaches admin surface
    expect((await api("/api/admin/users", { token: u2Token })).status).toBe(403);
    expect((await api("/api/keys")).status).toBe(401);
  });

  // ------------------------------------------------------------ 3. enumeration + lockout

  test("account enumeration: unknown vs known email is indistinguishable in the response", async () => {
    const ip = freshIp();
    const unknown = await api("/api/auth/login", {
      body: { email: "ghost@audit.test", password: "wrong-password-1" },
      ip,
    });
    const known = await api("/api/auth/login", {
      body: { email: u1Email, password: "wrong-password-1" },
      ip,
    });
    expect(unknown.status).toBe(401);
    expect(known.status).toBe(401);
    expect(unknown.json.error).toBe(known.json.error);
  });

  test("lockout: 10 failures lock the ACCOUNT for any IP (account-level DoS is possible)", async () => {
    // Rotate IPs per attempt: the account scope must accumulate across them
    // (and stay below the test's per-IP spray threshold of 8 on each one).
    for (let i = 0; i < 10; i++) {
      const r = await api("/api/auth/login", {
        body: { email: u3Email, password: `wrong-${i}` },
        ip: freshIp(),
      });
      expect(r.status).toBe(401);
    }

    // 11th attempt from a fresh IP -> locked
    const lockedHere = await api("/api/auth/login", {
      body: { email: u3Email, password: "wrong-again" },
      ip: freshIp(),
    });
    expect(lockedHere.status).toBe(429);

    // correct password from a DIFFERENT clean IP -> still locked (email scope)
    const victimElsewhere = await api("/api/auth/login", {
      body: { email: u3Email, password: U_PW },
      ip: freshIp(),
    });
    expect(victimElsewhere.status).toBe(429);

    // another account on that same clean IP is unaffected (not a global lock)
    const other = await api("/api/auth/login", {
      body: { email: u1Email, password: U_PW },
      ip: freshIp(),
    });
    expect(other.status).toBe(200);
  });

  test("per-IP spray lockout: tolerant of shared-IP typos, still stops sprays (LIMIT_LOGIN_IP_FAIL_MAX=8)", async () => {
    const sharedIp = freshIp();
    for (let i = 0; i < 5; i++) {
      const r = await api("/api/auth/login", {
        body: { email: `ghost${i}@audit.test`, password: "wrong-password-1" },
        ip: sharedIp,
      });
      expect(r.status).toBe(401);
    }

    // 5 typos from a shared IP must NOT lock everyone out (old FAIL_MAX=5 did)
    const stillFine = await api("/api/auth/login", {
      body: { email: u2Email, password: U_PW },
      ip: sharedIp,
    });
    expect(stillFine.status).toBe(200);

    // ...but a real spray keeps failing until the (higher) IP threshold, then dies
    for (let i = 5; i < 8; i++) {
      await api("/api/auth/login", {
        body: { email: `ghost${i}@audit.test`, password: "wrong-password-1" },
        ip: sharedIp,
      });
    }
    const blocked = await api("/api/auth/login", {
      body: { email: u2Email, password: U_PW },
      ip: sharedIp,
    });
    expect(blocked.status).toBe(429);

    // same user, different network: unaffected
    const fine = await api("/api/auth/login", {
      body: { email: u2Email, password: U_PW },
      ip: freshIp(),
    });
    expect(fine.status).toBe(200);
  });

  // ------------------------------------------------------------ 4. key spraying

  test("proxy: gw_ key spraying is throttled (401s then 429)", async () => {
    const ip = freshIp();
    const statuses: number[] = [];
    for (let i = 0; i < 40; i++) {
      const res = await llm("gw_" + "0".repeat(48), { model: "mini-1", messages: [] }, ip);
      statuses.push(res.status);
      await res.text();
    }
    expect(statuses.slice(0, 25).every((s) => s === 401)).toBe(true);
    expect(statuses).toContain(429); // bucket kicked in before 40 attempts
  });

  // ------------------------------------------------------------ 5. budget race

  test("budget: retired token fields are rejected and a zero USD cap cannot be bypassed in parallel", async () => {
    const retired = await api("/api/keys", { token: u1Token, body: { name: "retired", totalLimit: 60 } });
    expect(retired.status).toBe(400);
    const made = await api("/api/keys", { token: u1Token, body: { name: "race", totalLimitUsd: 0 } });
    expect(made.status).toBe(200);
    const results = await Promise.all(Array.from({ length: 8 }, () => llm(made.json.token, { model: "mini-1", messages: [] })));
    for (const result of results) { expect(result.status).toBe(429); await result.text(); }
  });

  test("budget: revoked key dies immediately", async () => {
    const made = await api("/api/keys", { token: u1Token, body: { name: "rev" } });
    const r = await api(`/api/keys/${made.json.key.id}`, { token: u1Token, method: "DELETE" });
    expect(r.status).toBe(200);
    const res = await llm(made.json.token, { model: "mini-1", messages: [] });
    expect(res.status).toBe(429);
    await res.text();
  });

  // ------------------------------------------------------------ 6. banned user

  test("banning a user kills keys AND sessions immediately", async () => {
    const mk = await api("/api/keys", { token: u3Token, body: { name: "u3key" } });
    const u3Key = mk.json.token as string;
    const before = await llm(u3Key, { model: "mini-1", messages: [] });
    expect(before.status).toBe(200);
    await before.text();

    const users = await api("/api/admin/users", { token: adminToken });
    const u3 = users.json.users.find((u: any) => u.email === u3Email);
    const ban = await api(`/api/admin/users/${u3.id}`, {
      token: adminToken,
      method: "PATCH",
      body: { status: "banned" },
    });
    expect(ban.status).toBe(200);

    const after = await llm(u3Key, { model: "mini-1", messages: [] });
    expect(after.status).toBe(401); // owner inactive
    await after.text();
    // ban revokes all sessions -> the old access token is dead (401, not 403)
    expect([401, 403]).toContain((await api("/api/me", { token: u3Token })).status);

    const unban = await api(`/api/admin/users/${u3.id}`, {
      token: adminToken,
      method: "PATCH",
      body: { status: "active" },
    });
    expect(unban.status).toBe(200);
  });

  // ------------------------------------------------------------ 7. upstream header override

  test("proxy: upstream response headers can NO LONGER override gateway security headers", async () => {
    const res = await fetch(`${GW}/v1/models`, {
      headers: { Authorization: `Bearer ${k1}`, "X-Forwarded-For": freshIp() },
    });
    // mini-upstream answers text/html + X-Frame-Options: ALLOWALL — the gateway
    // must keep its own security posture no matter what the provider says.
    expect(res.headers.get("x-frame-options")).toBe("DENY");
    expect(res.headers.get("x-content-type-options")).toBe("nosniff");
    expect(res.headers.get("content-security-policy")).toContain("default-src 'none'");
    // hostile content-type is neutralized to an inert API payload
    expect(res.headers.get("content-type")).toContain("application/json");
    expect(res.headers.get("cache-control")).toBe("no-store");
    expect(res.headers.get("access-control-allow-origin")).toBeNull();
    expect(res.headers.get("etag")).toBeNull();
    await res.text();
  });

  // ------------------------------------------------------------ 8. body caps

  test("proxy: chunked body above the cap is rejected with the protocol envelope", async () => {
    const size = 32 * 1024 * 1024 + 256 * 1024; // > 32 MiB route cap, < Bun's global maxRequestBodySize
    const stream = new ReadableStream<Uint8Array>({
      start(c) {
        const chunk = new Uint8Array(64 * 1024).fill(97);
        let sent = 0;
        while (sent < size) {
          c.enqueue(chunk);
          sent += chunk.length;
        }
        c.close();
      },
    });
    const res = await fetch(`${GW}/v1/chat/completions`, {
      method: "POST",
      headers: {
        "Content-Type": "application/json",
        Authorization: `Bearer ${k1}`,
        "X-Forwarded-For": freshIp(),
      },
      body: stream,
      // @ts-expect-error undici requires duplex for streaming bodies
      duplex: "half",
    });
    expect(res.status).toBe(413);
    const j = await res.json();
    expect(j.error).toBeTruthy(); // OpenAI-shaped error, not a stack trace
  }, 20_000);

  // ------------------------------------------------------------ 9. provider URL validation

  test("admin: non-http(s) provider URLs are rejected", async () => {
    for (const bad of ["file:///etc/passwd", "javascript:alert(1)", "ftp://x/", "not-a-url"]) {
      const r = await api("/api/admin/providers", {
        token: adminToken,
        body: { name: "bad", openaiBaseUrl: bad, apiKey: "sk-x" },
      });
      expect(r.status).toBe(400);
    }
  });

  // ------------------------------------------------------------ 10. breaker poisoning (LAST)

  test("client aborts no longer poison the circuit breaker for everyone", async () => {
    // baseline: healthy
    const okRes = await llm(k1, { model: "mini-1", messages: [] }, freshIp());
    expect(okRes.status).toBe(200);
    await okRes.text();

    // abort 6 slow requests mid-flight (client timeout / rage-quit pattern)
    const baseSlow = slowArrivals;
    for (let i = 0; i < 6; i++) {
      const c = new AbortController();
      const arrived = waitForSlowArrival(baseSlow + i + 1);
      const p = fetch(`${GW}/v1/chat/completions`, {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          Authorization: `Bearer ${k1}`,
          "X-Forwarded-For": freshIp(),
        },
        body: JSON.stringify({ model: "mini-1", slow: true, messages: [] }),
        signal: c.signal,
      });
      await arrived;
      c.abort();
      await p.catch(() => {});
      await Bun.sleep(30);
    }

    // pre-fix this was a 503 for ~30s (breaker counted client disconnects);
    // now the next request — any key, any user — flows normally.
    const victim = await llm(k1, { model: "mini-1", messages: [] }, freshIp());
    expect(victim.status).toBe(200);
    await victim.text();
  }, 15_000);

  test("upstream 500s never lock the key out: every request is still attempted (keep LAST)", async () => {
    // No-skip policy: transient upstream failures never remove a key from
    // rotation. Every request — failures included — reaches the upstream
    // and returns its real status; the client (not the gateway) owns
    // backoff. The gateway no longer invents a 503 fast-fail here.
    for (let i = 0; i < 3; i++) {
      const r = await llm(k1, { model: "mini-1", fail500: true, messages: [] }, freshIp());
      expect(r.status).toBe(500);
      await r.text();
    }
    // …and the next request, even a healthy one, flows normally.
    const next = await llm(k1, { model: "mini-1", messages: [] }, freshIp());
    expect(next.status).toBe(200);
    await next.text();
  });
});
