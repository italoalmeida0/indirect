// After build:web, run:
// PLAYWRIGHT_MODULE=… CHROMIUM_PATH=… bun scripts/test-indirect-subagents-ui.ts
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import solidPlugin from "../plugins/solid-plugin";
import iconifyPlugin from "../plugins/iconify-solid-plugin";

async function serveSubagentsFixture() {
  const dist = join(import.meta.dir, "../dist/assets");
  const css = readdirSync(dist)
    .filter((file) => file.endsWith(".css"))
    .sort()
    .map((file) => readFileSync(join(dist, file), "utf8"))
    .join("\n");
  if (!css) throw new Error("Run bun run build:web before scripts/test-indirect-subagents-ui.ts");
  const bundle = await Bun.build({
    entrypoints: [join(import.meta.dir, "../test/fixtures/indirect-subagents-ui.tsx")],
    target: "browser",
    plugins: [iconifyPlugin, solidPlugin],
  });
  if (!bundle.success) throw new Error(bundle.logs.join("\n"));
  return Bun.serve({
    hostname: "127.0.0.1",
    port: 0,
    fetch: (req) =>
      new URL(req.url).pathname === "/bundle.js"
        ? new Response(bundle.outputs[0])
        : new Response(
            `<!doctype html><html data-theme="dark" data-density="compact" data-indirect-code><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><style>${css}</style></head><body><div id="root"></div><script type="module" src="/bundle.js"></script></body></html>`,
            { headers: { "Content-Type": "text/html" } },
          ),
  });
}

const { chromium } = await import(process.env.PLAYWRIGHT_MODULE || "playwright");
const server = await serveSubagentsFixture();
const browser = await chromium.launch({
  executablePath: process.env.CHROMIUM_PATH,
  headless: true,
});

try {
  // 1. Desktop 1440px (dark + light): cards, FIFO approval queue, docked split-pane Inspector, live streaming & Steer
  {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.setDefaultTimeout(6000);
    const consoleErrors: string[] = [];
    const pageErrors: string[] = [];
    page.on("console", (msg: any) => {
      if (msg.type() === "error") {
        consoleErrors.push(msg.text());
        console.error("[page console.error]", msg.text());
      }
    });
    page.on("pageerror", (e: Error) => {
      pageErrors.push(String(e));
      console.error("[pageerror]", e);
    });

    await page.goto(server.url.toString());
    await page.locator("[data-subagents-header-pill]").waitFor();

    // Sidebar shows parent with live badge "2" and ZERO child/swarm_worker rows
    assert.equal(await page.locator('[data-session-id="sess-parent"]').count(), 1);
    assert.equal(await page.locator('[data-session-id="sub-auth"]').count(), 0);
    assert.equal(await page.locator('[data-session-id="swarm-w1"]').count(), 0);
    assert.equal(await page.locator('[data-session-subagents="sess-parent"]').innerText(), "2");

    // Header pill reflects 2 running + warning dot
    const headerPill = page.locator("[data-subagents-header-pill]");
    assert((await headerPill.innerText()).includes("2"));
    assert.equal(await headerPill.locator('[data-indicator="unread-dot"][data-tone="warning"]').count(), 1);

    // Parallel subagent cards render with role, profile, formatted model, worktree/clone badges, nested steps, and live elapsed
    const authCard = page.locator('[data-tool-subagent="invoke"][data-subagent-id="sub-auth"]');
    await authCard.waitFor();
    assert.equal(await authCard.locator("[data-subagent-role]").innerText(), "Auth Auditor");
    assert.equal(await authCard.locator("[data-subagent-profile]").innerText(), "explore");
    assert.equal(await authCard.locator("[data-subagent-model]").innerText(), "Claude Sonnet 4.6");
    assert.equal(await authCard.locator('[data-subagent-workspace="share"]').innerText(), "worktree");
    assert.equal(await authCard.locator("[data-subagent-step]").count(), 3);
    assert.equal(await authCard.locator("[data-subagent-needs-approval]").count(), 1);
    assert((await page.locator("[data-subagent-meta-sep]").count()) >= 2, "expected middot delimiters between role/tool/duration");

    // send_message summary row resolves human role title ("Messaged Auth Auditor", never raw "sub-auth")
    const transcriptText = await page.locator("[data-tool-aggregate]").first().innerText();
    assert(transcriptText.includes("Auth Auditor"), "expected human role title in send_message row");
    assert(!transcriptText.includes("Messaged\nsub-auth") && !transcriptText.includes("Messaged sub-auth"), "must not leak raw sub-auth slug");

    const migCard = page.locator('[data-tool-subagent="invoke"][data-subagent-id="sub-mig"]');
    await migCard.waitFor();
    assert.equal(await migCard.locator('[data-subagent-workspace="branch"]').innerText(), "clone");

    // Verify 1Hz elapsed ticks live
    const t0 = await authCard.locator("[data-subagent-elapsed]").innerText();
    await page.waitForTimeout(1200);
    const t1 = await authCard.locator("[data-subagent-elapsed]").innerText();
    assert.notEqual(t0, t1, `expected live 1Hz elapsed tick (${t0} vs ${t1})`);

    // Dark + Light horizontal overflow hygiene
    for (const theme of ["dark", "light"]) {
      await page.evaluate((t: string) => {
        document.documentElement.dataset.theme = t;
      }, theme);
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
      );
      assert.equal(overflow, false, `unexpected horizontal overflow in ${theme} theme at 1440px`);
    }
    await page.evaluate(() => {
      document.documentElement.dataset.theme = "dark";
    });

    // Inline 2-step ConfirmButton Stop inside Migration Writer card
    await migCard.getByRole("button", { name: "Stop" }).click();
    await migCard.getByText("Stop subagent?").waitFor();
    await migCard.getByRole("button", { name: "Stop" }).click();
    const cancelSent = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "cancel_subagent" && c.childSessionId === "sub-mig",
      ),
    );
    assert(cancelSent, "expected cancel_subagent command on ConfirmButton confirm");

    // FIFO child approval queue: head is Auth Auditor (1 of 2), deny with feedback note -> routes to sub-auth
    const approvalCard = page.locator("[data-approval-card]");
    await approvalCard.waitFor();
    assert((await approvalCard.locator("[data-approval-provenance]").innerText()).includes("Subagent · Auth Auditor"));
    assert.equal(await approvalCard.locator("[data-approval-queue]").innerText(), "1 of 2");
    assert.equal(await approvalCard.locator('[data-action="approval-inspect"]').count(), 1);

    await approvalCard.locator('[data-action="approval-toggle-note"]').click();
    await approvalCard.locator("[data-approval-feedback]").fill("Use read tool instead of git log");
    await approvalCard.locator('[data-action="approval-deny"]').click();

    const denyResp = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "tool_approval_response" && c.callId === "call-child-1",
      ),
    );
    assert(denyResp, "expected tool_approval_response for call-child-1");
    assert.equal(denyResp.sessionId, "sub-auth");
    assert.equal(denyResp.approved, false);
    assert.equal(denyResp.feedback, "Use read tool instead of git log");

    // Queue advances FIFO to Migration Writer (#2), queue pill disappears (only 1 left), approve once -> routes to sub-mig
    await page.waitForFunction(() =>
      document.querySelector("[data-approval-provenance]")?.textContent?.includes("Migration Writer"),
    );
    assert.equal(await approvalCard.locator("[data-approval-queue]").count(), 0);
    await approvalCard.locator('[data-action="approval-once"]').click();
    const approveResp = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "tool_approval_response" && c.callId === "call-child-2",
      ),
    );
    assert(approveResp, "expected tool_approval_response for call-child-2");
    assert.equal(approveResp.sessionId, "sub-mig");
    assert.equal(approveResp.approved, true);
    assert.equal(await page.locator("[data-approval-card]").count(), 0);

    // Click Inspect on Auth Auditor card -> mounts DOCKED split pane (NEVER <Drawer>!) and highlights active card
    await authCard.locator('[data-subagent-inspect="sub-auth"]').click();
    const docked = page.locator('[data-child-inspector="docked"]');
    await docked.waitFor();
    assert.equal(await page.locator('[role="dialog"]').count(), 0, "Desktop Inspector must be docked, NOT a Drawer dialog");
    assert.equal(await docked.locator("[data-child-inspector-title]").innerText(), "Auth Auditor");
    assert.equal(await docked.locator("[data-child-inspector-model]").innerText(), "Claude Sonnet 4.6");
    assert.equal(await authCard.getAttribute("data-subagent-inspecting"), "true");
    assert.equal(await authCard.locator('[data-subagent-inspect="sub-auth"]').innerText(), "Inspecting");
    await docked.getByText("Reviewed").waitFor();

    // Parent Composer remains 100% interactive (not inert!) while docked Inspector is open
    const composerInput = page.locator("#rc-composer");
    await composerInput.fill("Keep auditing refresh tokens");
    assert.equal(await composerInput.inputValue(), "Keep auditing refresh tokens");

    // Live streaming agent_event lands in docked Inspector without altering parent transcript
    await page.evaluate(() => {
      (window as any).__subagentsFixture.pushChildAgentEvent("sub-auth", {
        type: "text_delta",
        delta: " Verified HMAC rotation path.",
      });
    });
    await docked.getByText("Verified HMAC rotation path.").waitFor();

    // Switch sibling subagent inside Inspector switcher
    await docked.locator('[data-subagent-tab="sub-mig"]').click();
    assert.equal(await docked.locator("[data-child-inspector-title]").innerText(), "Migration Writer");
    await docked.getByText("Added 6 workspace isolation tests").waitFor();

    // Steer subagent directly from Inspector bottom bar
    await docked.locator("[data-child-steer-input]").fill("Add a rollback test case too");
    await docked.locator("[data-child-steer-submit]").click();
    const steerCmd = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "steer_subagent" && c.childSessionId === "sub-mig",
      ),
    );
    assert(steerCmd, "expected steer_subagent command");
    assert.equal(steerCmd.message, "Add a rollback test case too");

    // Escape closes docked Inspector cleanly and unsubscribes
    await page.keyboard.press("Escape");
    await docked.waitFor({ state: "detached" });
    const unsubSent = await page.evaluate(() =>
      ((window as any).__sent as any[]).some(
        (c) => c.type === "unsubscribe_session" && c.sessionId === "sub-mig",
      ),
    );
    assert.equal(unsubSent, true, "expected unsubscribe_session on Inspector close");

    assert.deepEqual(consoleErrors, [], `console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `page errors: ${pageErrors.join("; ")}`);
    await page.close();
  }

  // 2. Compact Desktop 1180px (< 1280px): opening docked Inspector auto-collapses left sidebar so chat >= 420px
  {
    const page = await browser.newPage({ viewport: { width: 1180, height: 844 } });
    page.setDefaultTimeout(6000);
    await page.goto(server.url.toString());
    await page.locator("[data-subagents-header-pill]").click();
    const docked = page.locator('[data-child-inspector="docked"]');
    await docked.waitFor();
    const layoutCheck = await page.evaluate(() => {
      const aside = document.querySelector('[data-child-inspector="docked"]') as HTMLElement | null;
      const chatCol = aside?.previousElementSibling as HTMLElement | null;
      return {
        chatWidth: chatCol?.getBoundingClientRect().width ?? 0,
        overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
      };
    });
    assert(layoutCheck.chatWidth >= 420, `expected chat width >= 420px at 1180px, got ${layoutCheck.chatWidth}px`);
    assert.equal(layoutCheck.overflow, false, "unexpected overflow at 1180px with docked Inspector");
    await page.close();
  }

  // 3. Mobile 390px: <Drawer side="right"> with zero data-usal, zero overflow, and Escape dismissal
  {
    const page = await browser.newPage({
      viewport: { width: 390, height: 844 },
      hasTouch: true,
    });
    page.setDefaultTimeout(6000);
    const consoleErrors: string[] = [];
    const pageErrors: string[] = [];
    page.on("console", (msg: any) => {
      if (msg.type() === "error") {
        consoleErrors.push(msg.text());
        console.error("[page console.error]", msg.text());
      }
    });
    page.on("pageerror", (e: Error) => {
      pageErrors.push(String(e));
      console.error("[pageerror]", e);
    });

    await page.goto(server.url.toString());
    await page.locator("[data-subagents-header-pill]").waitFor();
    const mobileOverflowBefore = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
    );
    assert.equal(mobileOverflowBefore, false, "unexpected horizontal overflow at 390px before opening drawer");

    await page.locator("[data-subagents-header-pill]").click();
    const drawer = page.locator('[role="dialog"]');
    await drawer.waitFor();
    assert.equal(await page.locator('[data-child-inspector="docked"]').count(), 0);
    assert.equal(await page.locator("[data-usal]").count(), 0, "zero data-usal permitted on overlays");
    assert(Boolean(await drawer.getAttribute("data-state")), "Drawer must expose data-state");
    await drawer.getByText("Reviewed").waitFor();

    const drawerOverflow = await drawer.evaluate(
      (el: HTMLElement) => el.scrollWidth > el.clientWidth + 1,
    );
    assert.equal(drawerOverflow, false, "unexpected horizontal overflow inside mobile Inspector Drawer");

    await page.keyboard.press("Escape");
    await drawer.waitFor({ state: "detached" });
    const mobileUnsub = await page.evaluate(() =>
      ((window as any).__sent as any[]).some((c) => c.type === "unsubscribe_session"),
    );
    assert.equal(mobileUnsub, true, "expected unsubscribe_session when closing mobile Drawer with Escape");

    assert.deepEqual(consoleErrors, [], `mobile console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `mobile page errors: ${pageErrors.join("; ")}`);
    await page.close();
  }

  console.log("✓ indirect-subagents-ui Playwright checks passed (1440px dark/light, 1180px auto-collapse, 390px mobile Drawer)");
} finally {
  await browser.close();
  server.stop(true);
}
