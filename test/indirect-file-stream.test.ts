import { describe, expect, test } from "bun:test";
import path from "node:path";
import { createRoot } from "solid-js";
import type { DaemonCommand } from "../web/src/indirect-code/daemon-protocol";
import { createReview } from "../web/src/indirect-code/hooks/useReview";
import { createUser, login, request, startGateway, waitUntil } from "./gateway-enterprise-fixture";

const ROOT = path.resolve(import.meta.dir, "..");

async function connectSocket(base: string, path: string) {
  const ws = new WebSocket(`${base.replace(/^http/, "ws")}${path}`);
  const messages: Record<string, unknown>[] = [];
  ws.addEventListener("message", (event) => {
    try {
      messages.push(JSON.parse(String(event.data)));
    } catch {}
  });
  await new Promise<void>((resolve, reject) => {
    ws.addEventListener("open", () => resolve(), { once: true });
    ws.addEventListener("error", () => reject(new Error(`WebSocket failed: ${path.split("?")[0]}`)), {
      once: true,
    });
  });
  return { ws, messages };
}

async function pairHost(base: string, token: string) {
  const first = await request(base, "/api/indirect-code/pair", { token, method: "POST" });
  expect(first.response.status).toBe(200);
  const second = await request(base, `/api/indirect-code/connect/${first.data.token}`, {
    body: { name: "stream test host" },
  });
  expect(second.response.status).toBe(200);
  return second.data as { hostId: string; daemonToken: string };
}

describe("Indirect Code file Range streaming & modal presence stability", () => {
  test("createPresence does not re-run enter when an object signal updates while staying open", async () => {
    // Bundle createPresence + solid-js together with browser conditions so both share
    // the exact same client SolidJS reactive graph inside Bun's test runner.
    const presencePath = path.join(ROOT, "web/src/ds/motion/presence.ts").replace(/\\/g, "/");
    const entryCode = `export { createRoot, createSignal } from "solid-js"; export { createPresence } from ${JSON.stringify(presencePath)};`;
    const buildRes = await Bun.build({
      entrypoints: [path.join(ROOT, "test/__presence_harness__.ts")],
      files: {
        [path.join(ROOT, "test/__presence_harness__.ts")]: entryCode,
      },
      target: "browser",
      format: "esm",
      conditions: ["browser", "development"],
    });
    expect(buildRes.success).toBe(true);
    const bundleCode = await buildRes.outputs[0]!.text();
    const modUrl = `data:text/javascript;base64,${Buffer.from(bundleCode).toString("base64")}`;
    const mod = (await import(modUrl)) as {
      createRoot: typeof import("solid-js").createRoot;
      createSignal: typeof import("solid-js").createSignal;
      createPresence: typeof import("../web/src/ds/motion/presence").createPresence;
    };

    const enterCalls: Array<{ reversing?: boolean }> = [];
    let exitResolve!: () => void;
    let exitStopped = false;
    let exitCalls = 0;

    await new Promise<void>((resolve, reject) => {
      mod.createRoot(async (dispose) => {
        try {
          const [file, setFile] = mod.createSignal<{ id: number; loaded: number } | null>({
            id: 1,
            loaded: 0,
          });
          const presence = mod.createPresence(() => Boolean(file()), {
            enter: (_el, reversing) => {
              enterCalls.push({ reversing });
            },
            exit: () => {
              exitCalls++;
              return {
                finished: new Promise<void>((res) => {
                  exitResolve = res;
                }),
                stop() {
                  exitStopped = true;
                },
              };
            },
          });

          const fakeEl = {} as HTMLElement;
          presence.ref(fakeEl);
          await Promise.resolve();
          expect(enterCalls).toEqual([{ reversing: false }]);

          // Simulate 10 chunk progress updates replacing the file object reference.
          for (let i = 1; i <= 10; i++) {
            setFile({ id: 1, loaded: i * 262144 });
            await Promise.resolve();
          }
          expect(enterCalls).toEqual([{ reversing: false }]);
          expect(presence.present()).toBe(true);
          expect(presence.state()).toBe("open");

          // Close starts exit animation.
          setFile(null);
          await Promise.resolve();
          expect(exitCalls).toBe(1);
          expect(presence.state()).toBe("closing");

          // Reopen mid-exit reverses cleanly.
          setFile({ id: 2, loaded: 0 });
          await Promise.resolve();
          expect(exitStopped).toBe(true);
          expect(enterCalls).toEqual([{ reversing: false }, { reversing: true }]);
          expect(presence.state()).toBe("open");

          // Complete another close cleanly.
          setFile(null);
          await Promise.resolve();
          expect(exitCalls).toBe(2);
          exitResolve();
          await Promise.resolve();
          expect(presence.present()).toBe(false);

          dispose();
          resolve();
        } catch (err) {
          dispose();
          reject(err);
        }
      });
    });
  });

  test("file-stream-ticket and file-stream serve HEAD, 206 Ranges, downloads, MIME clamping, revocation, and legacy 501 fallback without WS fan-out", async () => {
    const gateway = await startGateway();
    const sockets: WebSocket[] = [];
    const payload = new Uint8Array(1024);
    for (let i = 0; i < payload.length; i++) payload[i] = (i * 29 + 3) & 0xff;

    try {
      const admin = await login(gateway.base, "admin@enterprise.test");
      const alice = await createUser(gateway.base, admin.accessToken, "stream-alice@enterprise.test");
      const bob = await createUser(gateway.base, admin.accessToken, "stream-bob@enterprise.test");
      const host = await pairHost(gateway.base, alice.accessToken);

      // Offline host returns 503 when minting ticket.
      const offlineTicket = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: alice.accessToken, body: { path: "clip.mp4", projectId: "p1" } },
      );
      expect(offlineTicket.response.status).toBe(503);

      // Connect fake daemon + browser client tab for Alice.
      const daemon = await connectSocket(
        gateway.base,
        `/api/indirect-code/daemon/ws?token=${encodeURIComponent(host.daemonToken)}`,
      );
      sockets.push(daemon.ws);
      const browserClient = await connectSocket(
        gateway.base,
        `/api/indirect-code/ws?token=${encodeURIComponent(alice.accessToken)}`,
      );
      sockets.push(browserClient.ws);

      let legacyMode = false;
      daemon.ws.addEventListener("message", (event) => {
        const msg = JSON.parse(String(event.data)) as Record<string, unknown>;
        if (msg.type !== "get_session_file_range") return;
        const reqId = String(msg.requestId || "");
        if (legacyMode) {
          daemon.ws.send(
            JSON.stringify({
              type: "error",
              requestId: reqId,
              message: "unknown command: get_session_file_range",
            }),
          );
          return;
        }
        const pathArg = String(msg.path || "");
        if (pathArg === "src/components") {
          daemon.ws.send(
            JSON.stringify({
              type: "session_file_range_head",
              requestId: reqId,
              status: 400,
              isDir: true,
              path: "/workspace/src/components",
              relPath: "src/components",
              name: "components",
              totalBytes: 0,
              error: "path is a directory\r\n",
            }),
          );
          return;
        }
        const isHtml = pathArg.endsWith(".html");
        const isWeirdVideo = pathArg.endsWith(".weirdvid");
        const isAccent = pathArg.includes("Vídeo");
        const total = payload.length;
        const hasRange = Boolean(msg.hasRange);
        const suffix = Number(msg.suffix || 0);
        let start = Number(msg.start || 0);
        let end = Number(msg.end ?? -1);
        let status = 200;
        let partial = false;
        if (hasRange) {
          if (suffix > 0) {
            start = Math.max(0, total - suffix);
            end = total - 1;
          } else {
            if (start >= total) {
              daemon.ws.send(
                JSON.stringify({
                  type: "session_file_range_head",
                  requestId: reqId,
                  status: 416,
                  totalBytes: total,
                  error: "range not satisfiable",
                }),
              );
              return;
            }
            if (end < 0 || end >= total) end = total - 1;
          }
          status = 206;
          partial = true;
        } else {
          start = 0;
          end = total - 1;
        }
        const length = end - start + 1;
        daemon.ws.send(
          JSON.stringify({
            type: "session_file_range_head",
            requestId: reqId,
            path: pathArg,
            relPath: pathArg,
            name: isAccent ? "Vídeo Demo.mp4" : pathArg,
            kind: isHtml ? "code" : "video",
            mediaType: isHtml
              ? "text/html"
              : isWeirdVideo
                ? "video/x-evil-script"
                : "video/mp4",
            totalBytes: total,
            start,
            end,
            length,
            partial,
            status,
            modTimeMs: 1700000000000,
            error: "",
          }),
        );
        if (msg.headOnly) return;

        // Send slice across 2 chunks to exercise streaming concatenation.
        const slice = payload.subarray(start, end + 1);
        const mid = Math.max(1, Math.floor(slice.length / 2));
        const firstPart = slice.subarray(0, mid);
        const secondPart = slice.subarray(mid);
        daemon.ws.send(
          JSON.stringify({
            type: "session_file_range_chunk",
            requestId: reqId,
            chunkIndex: 0,
            data: Buffer.from(firstPart).toString("base64"),
            done: secondPart.length === 0,
          }),
        );
        if (secondPart.length > 0) {
          daemon.ws.send(
            JSON.stringify({
              type: "session_file_range_chunk",
              requestId: reqId,
              chunkIndex: 1,
              data: Buffer.from(secondPart).toString("base64"),
              done: true,
            }),
          );
        }
      });

      // Wait for daemon registration to settle.
      let daemonOnline = false;
      for (let attempt = 0; attempt < 40; attempt++) {
        const probe = await request(
          gateway.base,
          `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
          { token: alice.accessToken, body: { path: "clip.mp4", projectId: "p1" } },
        );
        if (probe.response.status === 200) {
          daemonOnline = true;
          break;
        }
        await Bun.sleep(50);
      }
      expect(daemonOnline).toBe(true);

      // Cross-user ticket mint is rejected with 404.
      const crossUser = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: bob.accessToken, body: { path: "clip.mp4", projectId: "p1" } },
      );
      expect(crossUser.response.status).toBe(404);

      // Mint ticket for Alice's video.
      const minted = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: alice.accessToken, body: { path: "Vídeo Demo.mp4", projectId: "p1" } },
      );
      expect(minted.response.status).toBe(200);
      const { url: streamUrl, downloadUrl } = minted.data as {
        url: string;
        downloadUrl: string;
      };

      // 1. HEAD probe returns metadata, Referrer-Policy: no-referrer, and empty body.
      const headRes = await fetch(`${gateway.base}${streamUrl}`, { method: "HEAD" });
      expect(headRes.status).toBe(200);
      expect(headRes.headers.get("accept-ranges")).toBe("bytes");
      expect(headRes.headers.get("content-type")).toBe("video/mp4");
      expect(headRes.headers.get("referrer-policy")).toBe("no-referrer");
      expect(headRes.headers.get("x-file-total-bytes")).toBe("1024");
      expect(headRes.headers.get("x-file-kind")).toBe("video");
      expect(headRes.headers.get("content-security-policy")).toBe("sandbox");
      expect(headRes.headers.get("x-content-type-options")).toBe("nosniff");
      expect(await headRes.text()).toBe("");

      // 2. Bounded Range request returns 206 Partial Content with exact bytes.
      const rangeRes = await fetch(`${gateway.base}${streamUrl}`, {
        headers: { Range: "bytes=100-499" },
      });
      expect(rangeRes.status).toBe(206);
      expect(rangeRes.headers.get("content-range")).toBe("bytes 100-499/1024");
      expect(rangeRes.headers.get("accept-ranges")).toBe("bytes");
      const rangeBuf = new Uint8Array(await rangeRes.arrayBuffer());
      expect(rangeBuf.byteLength).toBe(400);
      expect(Buffer.from(rangeBuf).equals(Buffer.from(payload.subarray(100, 500)))).toBe(true);

      // 3. Suffix Range returns last 128 bytes.
      const suffixRes = await fetch(`${gateway.base}${streamUrl}`, {
        headers: { Range: "bytes=-128" },
      });
      expect(suffixRes.status).toBe(206);
      expect(suffixRes.headers.get("content-range")).toBe("bytes 896-1023/1024");
      const suffixBuf = new Uint8Array(await suffixRes.arrayBuffer());
      expect(Buffer.from(suffixBuf).equals(Buffer.from(payload.subarray(896)))).toBe(true);

      // 4. Out-of-bounds Range returns 416; multi-range falls back to full 200 (RFC 9110); malformed Range returns 416.
      const oobRes = await fetch(`${gateway.base}${streamUrl}`, {
        headers: { Range: "bytes=9999-10000" },
      });
      expect(oobRes.status).toBe(416);
      expect(oobRes.headers.get("content-range")).toBe("bytes */1024");
      expect(oobRes.headers.get("referrer-policy")).toBe("no-referrer");

      const multiRangeRes = await fetch(`${gateway.base}${streamUrl}`, {
        headers: { Range: "bytes=0-15, 32-47" },
      });
      expect(multiRangeRes.status).toBe(200);
      const multiBuf = new Uint8Array(await multiRangeRes.arrayBuffer());
      expect(Buffer.from(multiBuf).equals(Buffer.from(payload))).toBe(true);

      const badRangeHead = await fetch(`${gateway.base}${streamUrl}`, {
        method: "HEAD",
        headers: { Range: "bytes=not-a-range" },
      });
      expect(badRangeHead.status).toBe(416);
      expect(badRangeHead.headers.get("referrer-policy")).toBe("no-referrer");
      expect(badRangeHead.headers.get("x-stream-error")).toBeTruthy();
      expect(await badRangeHead.text()).toBe("");

      // 5. Download endpoint streams full file with RFC 5987 Content-Disposition and omits Accept-Ranges.
      const dlRes = await fetch(`${gateway.base}${downloadUrl}`);
      expect(dlRes.status).toBe(200);
      expect(dlRes.headers.get("content-type")).toBe("application/octet-stream");
      expect(dlRes.headers.get("accept-ranges")).toBeNull();
      expect(dlRes.headers.get("referrer-policy")).toBe("no-referrer");
      const disp = dlRes.headers.get("content-disposition") || "";
      expect(disp).toContain("attachment;");
      expect(disp).toContain("filename*=UTF-8''V%C3%ADdeo%20Demo.mp4");
      const dlBuf = new Uint8Array(await dlRes.arrayBuffer());
      expect(Buffer.from(dlBuf).equals(Buffer.from(payload))).toBe(true);

      // 6. Unsafe HTML and non-allowlisted video/* MIMEs clamp to application/octet-stream while keeping sandbox CSP.
      const htmlTicket = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: alice.accessToken, body: { path: "page.html", projectId: "p1" } },
      );
      expect(htmlTicket.response.status).toBe(200);
      const htmlHead = await fetch(`${gateway.base}${htmlTicket.data.url}`, { method: "HEAD" });
      expect(htmlHead.status).toBe(200);
      expect(htmlHead.headers.get("content-type")).toBe("application/octet-stream");
      expect(htmlHead.headers.get("x-file-media-type")).toBe("text/html");

      const weirdVidTicket = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: alice.accessToken, body: { path: "clip.weirdvid", projectId: "p1" } },
      );
      expect(weirdVidTicket.response.status).toBe(200);
      const weirdVidHead = await fetch(`${gateway.base}${weirdVidTicket.data.url}`, { method: "HEAD" });
      expect(weirdVidHead.status).toBe(200);
      expect(weirdVidHead.headers.get("content-type")).toBe("application/octet-stream");
      expect(weirdVidHead.headers.get("x-file-media-type")).toBe("video/x-evil-script");

      // 7. Browser WS client received ZERO internal range stream frames (no fan-out leak).
      expect(
        browserClient.messages.some(
          (m) => m.type === "session_file_range_head" || m.type === "session_file_range_chunk",
        ),
      ).toBe(false);

      // 8. Legacy daemon returning unknown command maps to HTTP 501 for clean fallback.
      legacyMode = true;
      const legacyHead = await fetch(`${gateway.base}${streamUrl}`, { method: "HEAD" });
      expect(legacyHead.status).toBe(501);
      legacyMode = false;

      // 9. Tampered ticket returns 401 with Referrer-Policy: no-referrer, X-Stream-Error, and empty HEAD body.
      const tampered = await fetch(`${gateway.base}${streamUrl}tampered`, { method: "HEAD" });
      expect(tampered.status).toBe(401);
      expect(tampered.headers.get("referrer-policy")).toBe("no-referrer");
      expect(decodeURIComponent(tampered.headers.get("x-stream-error") || "")).toContain(
        "Invalid or expired file stream ticket",
      );
      expect(await tampered.text()).toBe("");

      // 10. Normal refresh-token rotation preserves active file-stream tickets across the rotation family!
      const refreshed = await request(gateway.base, "/api/auth/refresh", {
        body: { refreshToken: alice.refreshToken },
      });
      expect(refreshed.response.status).toBe(200);
      const rotatedAccessToken = String(refreshed.data.accessToken);
      const afterRefreshHead = await fetch(`${gateway.base}${streamUrl}`, { method: "HEAD" });
      expect(afterRefreshHead.status).toBe(200);
      const afterRefreshRange = await fetch(`${gateway.base}${streamUrl}`, {
        headers: { Range: "bytes=0-63" },
      });
      expect(afterRefreshRange.status).toBe(206);

      // 10b. Directory paths propagate isDir: true -> HTTP 400 + X-Stream-Is-Dir: 1 + sanitized X-Stream-Error on HEAD and GET.
      const dirTicket = await request(
        gateway.base,
        `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
        { token: rotatedAccessToken, body: { path: "src/components", projectId: "p1" } },
      );
      expect(dirTicket.response.status).toBe(200);
      const dirHead = await fetch(`${gateway.base}${dirTicket.data.url}`, { method: "HEAD" });
      expect(dirHead.status).toBe(400);
      expect(dirHead.headers.get("x-stream-is-dir")).toBe("1");
      expect(dirHead.headers.get("x-stream-error")).toBe("path is a directory");
      expect(decodeURIComponent(dirHead.headers.get("x-file-path") || "")).toBe("/workspace/src/components");
      expect(decodeURIComponent(dirHead.headers.get("x-file-rel-path") || "")).toBe("src/components");
      expect(dirHead.headers.get("referrer-policy")).toBe("no-referrer");
      expect(await dirHead.text()).toBe("");

      const dirGet = await fetch(`${gateway.base}${dirTicket.data.url}`);
      expect(dirGet.status).toBe(400);
      expect(dirGet.headers.get("x-stream-is-dir")).toBe("1");
      expect(dirGet.headers.get("x-stream-error")).toBe("path is a directory");
      expect(decodeURIComponent(dirGet.headers.get("x-file-path") || "")).toBe("/workspace/src/components");
      expect(decodeURIComponent(dirGet.headers.get("x-file-rel-path") || "")).toBe("src/components");
      const dirBody = (await dirGet.json()) as Record<string, unknown>;
      expect(dirBody).toMatchObject({
        success: false,
        error: "path is a directory",
        isDir: true,
        relPath: "src/components",
        resolvedPath: "/workspace/src/components",
      });

      // 11. User logout with the rotated token immediately invalidates the ticket (401 + X-Stream-Error).
      const carol = await createUser(gateway.base, admin.accessToken, "stream-carol@enterprise.test");
      const carolHost = await pairHost(gateway.base, carol.accessToken);
      const carolDaemon = await connectSocket(
        gateway.base,
        `/api/indirect-code/daemon/ws?token=${encodeURIComponent(carolHost.daemonToken)}`,
      );
      sockets.push(carolDaemon.ws);
      carolDaemon.ws.addEventListener("message", (event) => {
        const msg = JSON.parse(String(event.data)) as Record<string, unknown>;
        if (msg.type !== "get_session_file_range") return;
        carolDaemon.ws.send(
          JSON.stringify({
            type: "session_file_range_head",
            requestId: msg.requestId,
            path: msg.path,
            relPath: msg.path,
            name: "clip.mp4",
            kind: "video",
            mediaType: "video/mp4",
            totalBytes: 16,
            start: 0,
            end: 15,
            length: 16,
            partial: false,
            status: 200,
            modTimeMs: 1700000000000,
            error: "",
          }),
        );
      });
      let carolOnline = false;
      let carolStreamUrl = "";
      for (let attempt = 0; attempt < 40; attempt++) {
        const probe = await request(
          gateway.base,
          `/api/indirect-code/hosts/${carolHost.hostId}/file-stream-ticket`,
          { token: carol.accessToken, body: { path: "clip.mp4", projectId: "p1" } },
        );
        if (probe.response.status === 200) {
          carolOnline = true;
          carolStreamUrl = String(probe.data.url);
          break;
        }
        await Bun.sleep(50);
      }
      expect(carolOnline).toBe(true);
      const carolRefreshed = await request(gateway.base, "/api/auth/refresh", {
        body: { refreshToken: carol.refreshToken },
      });
      expect(carolRefreshed.response.status).toBe(200);
      expect((await fetch(`${gateway.base}${carolStreamUrl}`, { method: "HEAD" })).status).toBe(200);

      const logoutRes = await request(gateway.base, "/api/auth/logout", {
        token: String(carolRefreshed.data.accessToken),
        method: "POST",
      });
      expect(logoutRes.response.status).toBe(200);
      const afterLogout = await fetch(`${gateway.base}${carolStreamUrl}`, { method: "HEAD" });
      expect(afterLogout.status).toBe(401);
      expect(afterLogout.headers.get("referrer-policy")).toBe("no-referrer");
      expect(decodeURIComponent(afterLogout.headers.get("x-stream-error") || "")).toContain(
        "Session expired or revoked",
      );
      expect(await afterLogout.text()).toBe("");

      // 12. Admin revoking Alice's sessions immediately invalidates already-minted (and rotated) tickets!
      expect(rotatedAccessToken.length).toBeGreaterThan(0);
      const revokeRes = await request(
        gateway.base,
        `/api/admin/users/${alice.user.id}/revoke-sessions`,
        { token: admin.accessToken, method: "POST" },
      );
      expect(revokeRes.response.status).toBe(200);
      const afterRevoke = await fetch(`${gateway.base}${streamUrl}`, { method: "HEAD" });
      expect(afterRevoke.status).toBe(401);
      expect(afterRevoke.headers.get("referrer-policy")).toBe("no-referrer");
      expect(decodeURIComponent(afterRevoke.headers.get("x-stream-error") || "")).toContain(
        "Session expired or revoked",
      );
      expect(await afterRevoke.text()).toBe("");
    } finally {
      for (const s of sockets) {
        try {
          s.close();
        } catch {}
      }
      await gateway.stop();
    }
  }, 20_000);

  test("superseded daemon WebSocket immediately fails in-flight file streams instead of waiting for 15s timeout", async () => {
    const gateway = await startGateway();
    const sockets: WebSocket[] = [];
    try {
      const admin = await login(gateway.base, "admin@enterprise.test");
      const dave = await createUser(gateway.base, admin.accessToken, "stream-dave@enterprise.test");
      const host = await pairHost(gateway.base, dave.accessToken);

      let daemon1SawRequest = false;
      const daemon1 = await connectSocket(
        gateway.base,
        `/api/indirect-code/daemon/ws?token=${encodeURIComponent(host.daemonToken)}`,
      );
      sockets.push(daemon1.ws);
      daemon1.ws.addEventListener("message", (event) => {
        const msg = JSON.parse(String(event.data)) as Record<string, unknown>;
        if (msg.type === "get_session_file_range") {
          // Intentionally never answer on daemon1 to simulate a stuck/replaced socket.
          daemon1SawRequest = true;
        }
      });

      let streamUrl = "";
      for (let attempt = 0; attempt < 40; attempt++) {
        const minted = await request(
          gateway.base,
          `/api/indirect-code/hosts/${host.hostId}/file-stream-ticket`,
          { token: dave.accessToken, body: { path: "stalled.mp4", projectId: "p1" } },
        );
        if (minted.response.status === 200) {
          streamUrl = String(minted.data.url);
          break;
        }
        await Bun.sleep(50);
      }
      expect(streamUrl).toContain("/file-stream?t=");

      const startedAt = Date.now();
      const inFlightPromise = fetch(`${gateway.base}${streamUrl}`, { method: "HEAD" });
      await waitUntil(() => daemon1SawRequest, "daemon1 never received get_session_file_range");

      // Reconnecting daemon2 supersedes daemon1; in-flight stream must fail immediately with 503.
      const daemon2 = await connectSocket(
        gateway.base,
        `/api/indirect-code/daemon/ws?token=${encodeURIComponent(host.daemonToken)}`,
      );
      sockets.push(daemon2.ws);

      const res = await inFlightPromise;
      const elapsedMs = Date.now() - startedAt;
      expect(res.status).toBe(503);
      expect(decodeURIComponent(res.headers.get("x-stream-error") || "")).toContain("Host reconnected");
      expect(res.headers.get("referrer-policy")).toBe("no-referrer");
      expect(elapsedMs).toBeLessThan(5_000);
    } finally {
      for (const s of sockets) {
        try {
          s.close();
        } catch {}
      }
      await gateway.stop();
    }
  }, 15_000);

  test("useReview openLocalFile falls back cleanly to sessionFileLoader on legacy 504 HEAD timeout and passes AbortSignal to ticket POST", async () => {
    const origFetch = globalThis.fetch;
    const seenSignals: Array<AbortSignal | null | undefined> = [];
    const sent: DaemonCommand[] = [];

    globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = typeof input === "string" ? input : input instanceof URL ? input.href : input.url;
      seenSignals.push(init?.signal);
      if (url.includes("/file-stream-ticket")) {
        return new Response(
          JSON.stringify({
            success: true,
            url: "/api/indirect-code/hosts/h1/file-stream?t=legacy504",
            downloadUrl: "/api/indirect-code/hosts/h1/file-stream?t=legacy504&download=1",
            expiresAt: Date.now() + 60_000,
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }
      if (url.includes("/file-stream") && init?.method === "HEAD") {
        return new Response(null, {
          status: 504,
          headers: {
            "X-Stream-Error": encodeURIComponent("Timed out waiting for host file metadata"),
          },
        });
      }
      throw new Error(`Unexpected fetch: ${url}`);
    }) as typeof fetch;

    try {
      await new Promise<void>((resolve, reject) => {
        createRoot(async (dispose) => {
          try {
            const review = createReview({
              send: (cmd) => sent.push(cmd),
              isOpen: () => true,
              getSessionId: () => "s1",
              getHostId: () => "h1",
              getProjectId: () => "p1",
              isSessionRunning: () => false,
              toast: () => {},
              showConfirm: async () => true,
              isHostOnline: () => true,
            });

            review.openLocalFile({
              path: "clips/legacy.mp4",
              sessionId: "s1",
              projectId: "p1",
            });

            await waitUntil(
              () => sent.some((cmd) => cmd.type === "get_session_file"),
              "expected fallback get_session_file command after 504 HEAD",
            );

            const fallbackCmd = sent.find((cmd) => cmd.type === "get_session_file");
            expect(fallbackCmd).toMatchObject({
              type: "get_session_file",
              path: "clips/legacy.mp4",
              sessionId: "s1",
              projectId: "p1",
            });
            // Both the ticket POST and the HEAD probe received AbortSignals.
            expect(seenSignals.length).toBeGreaterThanOrEqual(2);
            expect(seenSignals[0]).toBeInstanceOf(AbortSignal);
            expect(seenSignals[1]).toBeInstanceOf(AbortSignal);

            dispose();
            resolve();
          } catch (err) {
            dispose();
            reject(err);
          }
        });
      });
    } finally {
      globalThis.fetch = origFetch;
    }
  });
});
