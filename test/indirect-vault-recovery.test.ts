import { afterAll, beforeAll, describe, expect, test } from "bun:test";
import { Database } from "bun:sqlite";
import { mkdtempSync, mkdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { findFreePort } from "./free-port";

let GW_PORT: number;
let GW: string;
const ADMIN_PW = "vault-recovery-admin-pass-2026";
let gwProc: ReturnType<typeof Bun.spawn>;
let dataDir: string;

async function waitForServer(): Promise<void> {
  const started = Date.now();
  while (Date.now() - started < 12_000) {
    try {
      const res = await fetch(`${GW}/api/health`);
      if (res.ok) return;
    } catch {}
    await Bun.sleep(50);
  }
  throw new Error("gateway did not come up");
}

beforeAll(async () => {
  GW_PORT = await findFreePort();
  GW = `http://127.0.0.1:${GW_PORT}`;
  dataDir = mkdtempSync(path.join(tmpdir(), "llmgw-vault-rec-"));
  mkdirSync(dataDir, { recursive: true });

  gwProc = Bun.spawn(["bun", "run", "server/index.ts"], {
    cwd: path.join(import.meta.dir, ".."),
    env: {
      ...process.env,
      NODE_ENV: "production",
      PORT: String(GW_PORT),
      DATA_DIR: dataDir,
      ADMIN_EMAIL: "owner@example.com",
      ADMIN_PASSWORD: ADMIN_PW,
      GATEWAY_SECRET: "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789",
      PUBLIC_URL: GW,
    },
    stdout: "pipe",
    stderr: "pipe",
  });

  await waitForServer();
}, 60_000);

afterAll(async () => {
  try {
    gwProc.kill();
  } catch {}
  await gwProc.exited;
  try {
    rmSync(dataDir, { recursive: true, force: true });
  } catch {}
});

describe("Gateway split-trust host vault recovery endpoints", () => {
  let userToken = "";
  let hostId = "";
  let daemonToken = "";

  const recKey1 = Buffer.alloc(32, 0x42).toString("base64");
  const recKey2 = Buffer.alloc(32, 0x77).toString("base64");

  test("login and pair a host to obtain daemon token", async () => {
    const loginRes = await fetch(`${GW}/api/auth/login`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ email: "owner@example.com", password: ADMIN_PW }),
    });
    expect(loginRes.status).toBe(200);
    const loginData = (await loginRes.json()) as any;
    userToken = loginData.accessToken;
    expect(userToken).toBeTruthy();

    const pairRes = await fetch(`${GW}/api/indirect-code/pair`, {
      method: "POST",
      headers: { Authorization: `Bearer ${userToken}` },
    });
    expect(pairRes.status).toBe(200);
    const pairData = (await pairRes.json()) as any;
    expect(pairData.token).toBeTruthy();

    const connRes = await fetch(`${GW}/api/indirect-code/connect/${pairData.token}`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ name: "dev-host", hostname: "dev.local", os: "linux", arch: "amd64" }),
    });
    expect(connRes.status).toBe(200);
    const connData = (await connRes.json()) as any;
    hostId = connData.hostId;
    daemonToken = connData.daemonToken;
    expect(hostId).toBeTruthy();
    expect(daemonToken).toBeTruthy();
  });

  test("daemon stores encrypted recovery key, rejects invalid token/length, and never stores plaintext in SQLite", async () => {
    const unauth = await fetch(`${GW}/api/indirect-code/daemon/vault-recovery`, {
      method: "PUT",
      headers: { "Content-Type": "application/json", Authorization: "Bearer invalid-token" },
      body: JSON.stringify({ recoveryKey: recKey1, keyId: "rk_00000001" }),
    });
    expect(unauth.status).toBe(401);

    const badLen = await fetch(`${GW}/api/indirect-code/daemon/vault-recovery`, {
      method: "PUT",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${daemonToken}` },
      body: JSON.stringify({ recoveryKey: Buffer.from("short").toString("base64"), keyId: "rk_00000001" }),
    });
    expect(badLen.status).toBe(400);

    const putRes = await fetch(`${GW}/api/indirect-code/daemon/vault-recovery`, {
      method: "PUT",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${daemonToken}` },
      body: JSON.stringify({ recoveryKey: recKey1, keyId: "rk_00000001" }),
    });
    expect(putRes.status).toBe(200);
    expect(putRes.headers.get("cache-control")).toContain("no-store");
    const putData = (await putRes.json()) as any;
    expect(putData).toEqual({ success: true, keyId: "rk_00000001" });

    // Inspect SQLite directly: key must be AES-256-GCM encrypted and absent from audit_log.
    const sqlite = new Database(path.join(dataDir, "gateway.db"), { readonly: true });
    try {
      const row = sqlite
        .query<{ recovery_key_enc: string; key_id: string }, [string]>(
          "SELECT recovery_key_enc, key_id FROM host_vault_recovery WHERE host_id = ?",
        )
        .get(hostId);
      expect(row).toBeTruthy();
      expect(row!.key_id).toBe("rk_00000001");
      expect(row!.recovery_key_enc.startsWith("v1.")).toBe(true);
      expect(row!.recovery_key_enc).not.toContain(recKey1);
    } finally {
      sqlite.close();
    }
  });

  test("status reports availability & active login methods; retrieve requires fresh account password", async () => {
    const statusRes = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/status`, {
      headers: { Authorization: `Bearer ${userToken}` },
    });
    expect(statusRes.status).toBe(200);
    const statusData = (await statusRes.json()) as any;
    expect(statusData.available).toBe(true);
    expect(statusData.keyId).toBe("rk_00000001");
    expect(statusData.methods.password).toBe(true);
    expect(statusData.methods.totpRequired).toBe(false);

    // Wrong account password rejected (401)
    const badRes = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/retrieve`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${userToken}` },
      body: JSON.stringify({ method: "password", password: "wrong-account-password" }),
    });
    expect(badRes.status).toBe(401);

    // Correct account password returns exact recovery key with Cache-Control: no-store
    const okRes = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/retrieve`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${userToken}` },
      body: JSON.stringify({ method: "password", password: ADMIN_PW }),
    });
    expect(okRes.status).toBe(200);
    expect(okRes.headers.get("cache-control")).toContain("no-store");
    const okData = (await okRes.json()) as any;
    expect(okData).toEqual({ success: true, recoveryKey: recKey1, keyId: "rk_00000001" });

    // Audit log captured retrieval without leaking recoveryKey or password
    const sqlite = new Database(path.join(dataDir, "gateway.db"), { readonly: true });
    try {
      const audits = sqlite
        .query<{ action: string; meta: string | null }, [string]>(
          "SELECT action, meta FROM audit_log WHERE target = ? ORDER BY ts ASC",
        )
        .all(hostId);
      const actions = audits.map((a) => a.action);
      expect(actions).toContain("remote_host.vault_recovery_stored");
      expect(actions).toContain("remote_host.vault_recovery_failed");
      expect(actions).toContain("remote_host.vault_recovery_retrieved");
      const allMeta = audits.map((a) => a.meta || "").join(" ");
      expect(allMeta).not.toContain(recKey1);
      expect(allMeta).not.toContain(ADMIN_PW);
    } finally {
      sqlite.close();
    }
  });

  test("daemon rotation updates recovery key and DELETE removes it cleanly", async () => {
    const rotRes = await fetch(`${GW}/api/indirect-code/daemon/vault-recovery`, {
      method: "PUT",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${daemonToken}` },
      body: JSON.stringify({ recoveryKey: recKey2, keyId: "rk_00000002" }),
    });
    expect(rotRes.status).toBe(200);

    const okRes = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/retrieve`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${userToken}` },
      body: JSON.stringify({ method: "password", password: ADMIN_PW }),
    });
    expect(okRes.status).toBe(200);
    expect(await okRes.json()).toEqual({ success: true, recoveryKey: recKey2, keyId: "rk_00000002" });

    const delRes = await fetch(`${GW}/api/indirect-code/daemon/vault-recovery`, {
      method: "DELETE",
      headers: { Authorization: `Bearer ${daemonToken}` },
    });
    expect(delRes.status).toBe(200);

    const statusAfter = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/status`, {
      headers: { Authorization: `Bearer ${userToken}` },
    });
    const statusJson = (await statusAfter.json()) as any;
    expect(statusJson.available).toBe(false);

    const retAfter = await fetch(`${GW}/api/indirect-code/hosts/${hostId}/vault-recovery/retrieve`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${userToken}` },
      body: JSON.stringify({ method: "password", password: ADMIN_PW }),
    });
    expect(retAfter.status).toBe(404);
  });

  test("malformed percent-encoded hostId returns 400 (never 500)", async () => {
    const statusRes = await fetch(`${GW}/api/indirect-code/hosts/%E0%A4%A/vault-recovery/status`, {
      headers: { Authorization: `Bearer ${userToken}` },
    });
    expect(statusRes.status).toBe(400);

    const retrieveRes = await fetch(`${GW}/api/indirect-code/hosts/%E0%A4%A/vault-recovery/retrieve`, {
      method: "POST",
      headers: { "Content-Type": "application/json", Authorization: `Bearer ${userToken}` },
      body: JSON.stringify({ method: "password", password: ADMIN_PW }),
    });
    expect(retrieveRes.status).toBe(400);
  });
});
