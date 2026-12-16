import { describe, expect, test } from "bun:test";
import { startGateway } from "./gateway-enterprise-fixture";

function sha256Base64(text: string): string {
  return new Bun.CryptoHasher("sha256").update(text).digest("base64");
}

function extractInlineTags(html: string, tag: "script" | "style"): string[] {
  const re = new RegExp(`<${tag}\\b([^>]*)>([\\s\\S]*?)<\\/${tag}>`, "gi");
  const out: string[] = [];
  for (const m of html.matchAll(re)) {
    if (!/\bsrc=/i.test(m[1] ?? "")) out.push(m[2] ?? "");
  }
  return out;
}

function runCallbackScript(
  scriptSource: string,
  search: string,
  origin = "https://code.example.com",
) {
  const titleEl = { textContent: "", className: "" };
  const detailEl = { textContent: "", className: "" };
  const replaced: Array<{ data: unknown; unused: string; url: string }> = [];
  const broadcastMessages: Array<{ channel: string; payload: unknown }> = [];
  const closedChannels: string[] = [];
  const openerMessages: Array<{ payload: unknown; targetOrigin: string }> = [];
  let windowClosed = false;

  class MockBroadcastChannel {
    readonly name: string;
    constructor(name: string) {
      this.name = name;
    }
    postMessage(payload: unknown) {
      broadcastMessages.push({ channel: this.name, payload });
    }
    close() {
      closedChannels.push(this.name);
    }
  }

  const mockWindow = {
    location: {
      origin,
      pathname: "/api/indirect-code/mcp/oauth/callback",
      search,
    },
    history: {
      replaceState(data: unknown, unused: string, url: string) {
        replaced.push({ data, unused, url });
      },
    },
    opener: {
      postMessage(payload: unknown, targetOrigin: string) {
        openerMessages.push({ payload, targetOrigin });
      },
    },
    close() {
      windowClosed = true;
    },
    setTimeout(fn: () => void) {
      fn();
      return 1;
    },
  };

  const mockDocument = {
    getElementById(id: string) {
      if (id === "title") return titleEl;
      if (id === "detail") return detailEl;
      return null;
    },
  };

  const runner = new Function("window", "document", "BroadcastChannel", "URLSearchParams", scriptSource);
  runner(mockWindow, mockDocument, MockBroadcastChannel, URLSearchParams);

  return {
    titleEl,
    detailEl,
    replaced,
    broadcastMessages,
    closedChannels,
    openerMessages,
    windowClosed,
  };
}

describe("MCP OAuth stateless gateway routes", () => {
  test("callback serves locked-down stateless HTML with matching CSP hashes and no XSS reflection", async () => {
    const gateway = await startGateway({ PUBLIC_URL: "https://code.example.com" });
    try {
      const cleanRes = await fetch(`${gateway.base}/api/indirect-code/mcp/oauth/callback`);
      expect(cleanRes.status).toBe(200);
      expect(cleanRes.headers.get("content-type")).toBe("text/html; charset=utf-8");
      expect(cleanRes.headers.get("cache-control")).toBe("no-store");
      expect(cleanRes.headers.get("referrer-policy")).toBe("no-referrer");
      expect(cleanRes.headers.get("x-frame-options")).toBe("DENY");
      expect(cleanRes.headers.get("x-content-type-options")).toBe("nosniff");

      const html = await cleanRes.text();
      const csp = cleanRes.headers.get("content-security-policy") || "";
      const directives = csp.split(";").map((d) => d.trim());

      expect(directives).toContain("default-src 'none'");
      expect(directives).toContain("base-uri 'none'");
      expect(directives).toContain("form-action 'none'");
      expect(directives).toContain("frame-ancestors 'none'");
      expect(csp).not.toContain("'unsafe-inline'");
      expect(csp).not.toContain("'unsafe-eval'");

      const scripts = extractInlineTags(html, "script");
      const styles = extractInlineTags(html, "style");
      expect(scripts).toHaveLength(1);
      expect(styles).toHaveLength(1);

      const scriptSource = scripts[0]!;
      const styleSource = styles[0]!;
      expect(directives).toContain(`script-src 'sha256-${sha256Base64(scriptSource)}'`);
      expect(directives).toContain(`style-src 'sha256-${sha256Base64(styleSource)}'`);

      expect(html).not.toContain("innerHTML");
      expect(scriptSource).toContain('BroadcastChannel("indirect-mcp-oauth")');
      expect(scriptSource).toContain("history.replaceState");

      // Query params (including XSS payloads) must never be reflected in the HTML.
      const xssQuery =
        "?error=%3Cscript%3Ealert(1)%3C/script%3E" +
        "&error_description=%3Cimg%20src=x%20onerror=alert(2)%3E" +
        "&code=secret-auth-code-999" +
        "&state=csrf-state-777";
      const xssRes = await fetch(`${gateway.base}/api/indirect-code/mcp/oauth/callback${xssQuery}`);
      expect(xssRes.status).toBe(200);
      const xssHtml = await xssRes.text();
      expect(xssHtml).toBe(html);
      expect(xssHtml).not.toContain("alert(1)");
      expect(xssHtml).not.toContain("onerror");
      expect(xssHtml).not.toContain("secret-auth-code-999");
      expect(xssHtml).not.toContain("csrf-state-777");

      // Verify inline script runtime behavior on success callback.
      const okRun = runCallbackScript(scriptSource, "?code=auth-code-123&state=state-abc");
      expect(okRun.replaced).toEqual([
        { data: null, unused: "", url: "/api/indirect-code/mcp/oauth/callback" },
      ]);
      expect(okRun.broadcastMessages).toEqual([
        {
          channel: "indirect-mcp-oauth",
          payload: {
            type: "mcp_oauth_callback",
            state: "state-abc",
            code: "auth-code-123",
            error: undefined,
            errorDescription: undefined,
          },
        },
      ]);
      expect(okRun.closedChannels).toEqual(["indirect-mcp-oauth"]);
      expect(okRun.openerMessages).toEqual([
        {
          targetOrigin: "https://code.example.com",
          payload: {
            type: "mcp_oauth_callback",
            state: "state-abc",
            code: "auth-code-123",
            error: undefined,
            errorDescription: undefined,
          },
        },
      ]);
      expect(okRun.titleEl.textContent).toBe("Authentication complete — you can close this window");
      expect(okRun.windowClosed).toBe(true);

      // Verify inline script runtime behavior on error callback (control chars scrubbed, textContent only).
      const errRun = runCallbackScript(
        scriptSource,
        "?error=access_denied&error_description=%3Cscript%3Ebad%3C/script%3E%0A%0D%07denied&state=state-err",
      );
      expect(errRun.replaced).toEqual([
        { data: null, unused: "", url: "/api/indirect-code/mcp/oauth/callback" },
      ]);
      expect(errRun.broadcastMessages[0]?.payload).toEqual({
        type: "mcp_oauth_callback",
        state: "state-err",
        code: undefined,
        error: "access_denied",
        errorDescription: "<script>bad</script>\n\r\u0007denied",
      });
      expect(errRun.titleEl.textContent).toBe("Authentication failed");
      expect(errRun.detailEl.textContent).toContain("access_denied: <script>bad</script> denied");
      expect(
        Array.from(errRun.detailEl.textContent).some((ch) => {
          const code = ch.charCodeAt(0);
          return code < 32 || code === 127;
        }),
      ).toBe(false);
      expect(errRun.detailEl.className).toBe("detail error");
      expect(errRun.windowClosed).toBe(false);

      // Verify CIMD client-metadata.json on the same public HTTPS gateway.
      const metaRes = await fetch(`${gateway.base}/api/indirect-code/mcp/oauth/client-metadata.json`);
      expect(metaRes.status).toBe(200);
      expect(metaRes.headers.get("content-type")).toBe("application/json; charset=utf-8");
      expect(metaRes.headers.get("cache-control")).toBe("public, max-age=3600");
      expect(await metaRes.json()).toEqual({
        client_id: "https://code.example.com/api/indirect-code/mcp/oauth/client-metadata.json",
        client_name: "Indirect Code",
        client_uri: "https://code.example.com",
        redirect_uris: ["https://code.example.com/api/indirect-code/mcp/oauth/callback"],
        grant_types: ["authorization_code", "refresh_token"],
        response_types: ["code"],
        token_endpoint_auth_method: "none",
      });
    } finally {
      await gateway.stop();
    }
  }, 30_000);

  test("client-metadata.json returns 404 when PUBLIC_URL is unset, http://, loopback, or non-public", async () => {
    const cases: Array<{ label: string; publicUrl: string }> = [
      { label: "unset PUBLIC_URL", publicUrl: "" },
      { label: "plain http://", publicUrl: "http://code.example.com" },
      { label: "https://localhost:3000", publicUrl: "https://localhost:3000" },
      { label: "https://127.0.0.1", publicUrl: "https://127.0.0.1" },
      { label: "https://[::1]", publicUrl: "https://[::1]" },
      { label: "private LAN IP", publicUrl: "https://192.168.1.10" },
      { label: "non-origin subpath", publicUrl: "https://code.example.com/subpath" },
    ];

    const gateways = await Promise.all(
      cases.map(async (c) => ({
        ...c,
        gateway: await startGateway({ PUBLIC_URL: c.publicUrl }),
      })),
    );

    try {
      for (const { label, gateway } of gateways) {
        const res = await fetch(`${gateway.base}/api/indirect-code/mcp/oauth/client-metadata.json`);
        expect(res.status, label).toBe(404);
        const body = (await res.json()) as { success: boolean; error: string };
        expect(body.success, label).toBe(false);
        expect(typeof body.error, label).toBe("string");
        expect(body.error.length, label).toBeGreaterThan(0);

        // Callback route remains available even when CIMD is disabled (e.g. local HTTP/DCR).
        const cbRes = await fetch(`${gateway.base}/api/indirect-code/mcp/oauth/callback`);
        expect(cbRes.status, label).toBe(200);
      }
    } finally {
      await Promise.all(gateways.map(({ gateway }) => gateway.stop()));
    }
  }, 45_000);
});
