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
  // 1. Desktop 1440px (dark + light): cards, FIFO approval queue, Subagents switcher FloatMenu,
  // full-screen subagent session (TranscriptView + Composer), model switch, Mode & skills locked role + add-on skills, sibling switch, and parent return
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

    // Background (non-active) sidebar session MUST immediately reflect live WS subagent updates!
    await page.evaluate(() => {
      (window as any).__subagentsFixture.pushSubagentUpdate(
        {
          sessionId: "sub-bg-1",
          parentSessionId: "sess-bg",
          rootSessionId: "sess-bg",
          role: "BG Runner",
          agent: "explore",
          status: "running",
          startedAt: Date.now() - 2000,
          updatedAt: Date.now(),
        },
        "sess-bg",
      );
    });
    assert.equal(
      await page.locator('[data-session-subagents="sess-bg"]').innerText(),
      "1",
      "Background sidebar row must update immediately from live subagent WS events",
    );

    // Header pill reflects 2 running + warning dot and opens FloatMenu switcher
    const headerPill = page.locator("[data-subagents-header-pill]");
    assert((await headerPill.innerText()).includes("2"));
    assert.equal(await headerPill.locator('[data-indicator="unread-dot"][data-tone="warning"]').count(), 1);
    await headerPill.click();
    const switcher = page.locator("[data-subagents-switcher-menu]");
    await switcher.waitFor();
    assert.equal(await switcher.locator("[data-subagent-switcher-item]").count(), 3);
    await page.keyboard.press("Escape");
    await switcher.waitFor({ state: "detached" });

    // Parallel subagent cards render with role, profile, formatted model, worktree/clone badges, nested steps, Open button, and live elapsed
    const authCard = page.locator('[data-tool-subagent="invoke"][data-subagent-id="sub-auth"]');
    await authCard.waitFor();
    assert.equal(await authCard.locator("[data-subagent-role]").innerText(), "Auth Auditor");
    assert.equal(await authCard.locator("[data-subagent-profile]").innerText(), "explore");
    assert.equal(await authCard.locator("[data-subagent-model]").innerText(), "Claude Sonnet 4.6");
    assert.equal(await authCard.locator('[data-subagent-workspace="share"]').innerText(), "worktree");
    assert.equal(await authCard.locator("[data-subagent-step]").count(), 3);
    assert.equal(await authCard.locator("[data-subagent-needs-approval]").count(), 1);
    assert.equal(await authCard.locator('[data-subagent-open="sub-auth"]').innerText(), "Open");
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

    // Dark + Light horizontal overflow hygiene on parent view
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

    // FIFO child approval queue: head is Auth Auditor (1 of 2), Open button present, deny with feedback note -> routes to sub-auth
    const approvalCard = page.locator("[data-approval-card]");
    await approvalCard.waitFor();
    assert((await approvalCard.locator("[data-approval-provenance]").innerText()).includes("Subagent · Auth Auditor"));
    assert.equal(await approvalCard.locator("[data-approval-queue]").innerText(), "1 of 2");
    assert.equal(await approvalCard.locator('[data-action="approval-inspect"]').innerText(), "Open");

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

    // Click Open on Auth Auditor card -> opens TRUE FULL-SCREEN session (ZERO docked pane, ZERO Drawer!)
    await authCard.locator('[data-subagent-open="sub-auth"]').click();
    await page.locator("[data-child-back-to-parent]").waitFor();
    assert.equal(await page.locator('[data-child-inspector="docked"]').count(), 0, "must NOT mount docked split-pane inspector");
    assert.equal(await page.locator('[role="dialog"]').count(), 0, "must NOT mount Drawer dialog for subagent");
    assert((await page.locator("[data-child-back-to-parent]").innerText()).includes("Harden auth"));
    assert.equal(await page.locator("[data-child-header-title]").innerText(), "Auth Auditor");
    assert.equal(await page.locator("[data-child-header-role]").innerText(), "explore");
    assert.equal(await page.locator('[data-child-header-workspace="share"]').innerText(), "worktree");

    // Verify subscribe_session + get_session sent for sub-auth
    const subInit = await page.evaluate(() => ({
      sub: ((window as any).__sent as any[]).some((c) => c.type === "subscribe_session" && c.sessionId === "sub-auth"),
      get: ((window as any).__sent as any[]).some((c) => c.type === "get_session" && c.sessionId === "sub-auth"),
    }));
    assert.equal(subInit.sub, true, "expected subscribe_session for sub-auth");
    assert.equal(subInit.get, true, "expected get_session for sub-auth");

    // Full-screen TranscriptView renders child transcript AND live streaming agent_event
    await page.getByText("Reviewed").waitFor();
    await page.evaluate(() => {
      (window as any).__subagentsFixture.pushActiveAgentEvent("sub-auth", {
        type: "text_delta",
        delta: " Verified HMAC rotation path.",
      });
    });
    await page.getByText("Verified HMAC rotation path.").waitFor();

    // Native Composer sends a prompt directly to sub-auth
    const composerInput = page.locator("#rc-composer");
    await composerInput.fill("Check refresh token revocation too");
    await composerInput.press("Enter");
    await page.waitForFunction(() =>
      ((window as any).__sent as any[]).some(
        (c) => c.type === "prompt" && c.sessionId === "sub-auth" && c.text === "Check refresh token revocation too",
      ),
    );

    // Switch model directly on child session via native Effort & model picker (without polluting draft lastLocalSelection)
    await page.locator('[data-rc-tip="Effort & model"]').click();
    await page.locator("[data-effort-model-btn]").click();
    const modelMenu = page.locator("[data-floatmenu]");
    await modelMenu.waitFor();
    await modelMenu.getByText("GPT-5.4").first().click();
    const childCfg = await page.evaluate(() => ({
      cmd: ((window as any).__sent as any[]).find(
        (c) => c.type === "configure_session" && c.sessionId === "sub-auth" && c.model === "gpt-5.4",
      ),
      lastLocal: (window as any).__subagentsFixture.options.getLastLocalSelection(),
    }));
    assert(childCfg.cmd, "expected configure_session with model=gpt-5.4 for sub-auth");
    assert.notEqual(childCfg.lastLocal?.model, "gpt-5.4", "child model switch must not pollute draft lastLocalSelection");

    // Child views must hide Fork actions (backend rejects fork on child sessions)
    assert.equal(
      await page.locator('[data-rc-tip="Fork conversation from here"]').count(),
      0,
      "Fork message action must be hidden inside full-screen child views",
    );

    // Open Mode & skills popover: shows locked child role card + interactive add-on skills (and hides incompatible Subagents!)
    await page.locator('[data-rc-tip="Mode & skills"]').click();
    const roleLocked = page.locator("[data-child-role-locked]");
    await roleLocked.waitFor();
    const lockedText = await roleLocked.innerText();
    assert(lockedText.includes("Subagent · explore"), `expected Subagent · explore in locked card, got: ${lockedText}`);
    assert(lockedText.includes("Locked"), `expected Locked badge, got: ${lockedText}`);
    assert.equal(
      await page.locator("[data-floatmenu]").getByRole("menuitemcheckbox").filter({ hasText: "Subagents" }).count(),
      0,
      "Subagents add-on must stay hidden inside child subagent profiles",
    );

    // Toggle Security Audit add-on skill ON and close popover -> flushes draft & sends update_skills preserving subagent_explore
    await page.locator("[data-floatmenu]").getByText("Security Audit").click();
    await page.keyboard.press("Escape");
    await page.waitForFunction(() =>
      ((window as any).__sent as any[]).some(
        (c) => c.type === "update_skills" && c.sessionId === "sub-auth",
      ),
    );
    const childSkillsCmd = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "update_skills" && c.sessionId === "sub-auth",
      ),
    );
    assert(childSkillsCmd, "expected update_skills command for sub-auth");
    assert.deepEqual(childSkillsCmd.order, ["subagent_explore", "security_audit"]);
    assert.equal(childSkillsCmd.set?.security_audit?.active, true);

    // Trigger pill now shows "Explore" + "+1"
    const modeTriggerText = await page.locator('[data-rc-tip="Mode & skills"]').innerText();
    assert(modeTriggerText.includes("Explore"), `expected Explore label on mode trigger, got: ${modeTriggerText}`);
    assert(modeTriggerText.includes("+1"), `expected +1 add-on badge on mode trigger, got: ${modeTriggerText}`);

    // Switch sibling via header Subagents FloatMenu -> unsubscribes sub-auth, subscribes sub-mig
    await page.locator("[data-subagents-header-pill]").click();
    const childSwitcher = page.locator("[data-subagents-switcher-menu]");
    await childSwitcher.waitFor();
    assert.equal(await childSwitcher.locator("[data-subagent-switcher-parent]").count(), 1);
    await childSwitcher.locator('[data-subagent-switcher-item="sub-mig"]').click();
    await page.waitForFunction(
      () => document.querySelector("[data-child-header-title]")?.textContent?.trim() === "Migration Writer",
    );
    await page.getByText("Added 6 workspace isolation tests").waitFor();
    const siblingSwitch = await page.evaluate(() => ({
      unsubAuth: ((window as any).__sent as any[]).some((c) => c.type === "unsubscribe_session" && c.sessionId === "sub-auth"),
      subMig: ((window as any).__sent as any[]).some((c) => c.type === "subscribe_session" && c.sessionId === "sub-mig"),
    }));
    assert.equal(siblingSwitch.unsubAuth, true, "expected unsubscribe_session for sub-auth");
    assert.equal(siblingSwitch.subMig, true, "expected subscribe_session for sub-mig");

    // Return to parent via header breadcrumb -> unsubscribes sub-mig and restores parent transcript
    await page.locator("[data-child-back-to-parent]").click();
    await page.locator('[data-tool-subagent="invoke"][data-subagent-id="sub-auth"]').waitFor();
    assert.equal(await page.locator("[data-child-back-to-parent]").count(), 0);
    const unsubMig = await page.evaluate(() =>
      ((window as any).__sent as any[]).some((c) => c.type === "unsubscribe_session" && c.sessionId === "sub-mig"),
    );
    assert.equal(unsubMig, true, "expected unsubscribe_session for sub-mig on return to parent");

    // Dark + Light check inside full-screen child view too
    await page.locator('[data-subagent-open="sub-auth"]').click();
    await page.locator("[data-child-back-to-parent]").waitFor();
    for (const theme of ["dark", "light"]) {
      await page.evaluate((t: string) => {
        document.documentElement.dataset.theme = t;
      }, theme);
      const overflow = await page.evaluate(
        () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
      );
      assert.equal(overflow, false, `unexpected horizontal overflow in child view (${theme}) at 1440px`);
    }

    // Killed subagent with composerCollapsed=true MUST NOT show "Composer minimized" above read-only banner
    // AND killed banner MUST have >= 10px bottom breathing room!
    await page.evaluate(() => {
      const f = (window as any).__subagentsFixture;
      f.setComposerCollapsed(true);
      f.openChildSession("sub-killed");
    });
    await page.locator("[data-killed-worker-banner]").waitFor();
    assert((await page.locator("[data-killed-worker-banner]").innerText()).includes("This subagent was killed"));
    assert.equal(
      await page.locator("text=Composer minimized").count(),
      0,
      "StatusBanners must suppress 'Composer minimized' on killed subagent",
    );
    const killedSubGap = await page.evaluate(() => {
      const banner = document.querySelector<HTMLElement>("[data-killed-worker-banner]");
      if (!banner) return -1;
      return window.innerHeight - banner.getBoundingClientRect().bottom;
    });
    assert(killedSubGap >= 10, `expected bottom breathing room (>= 10px) below killed subagent banner, got ${killedSubGap}px`);
    await page.evaluate(() => {
      (window as any).__subagentsFixture.setComposerCollapsed(false);
    });

    assert.deepEqual(consoleErrors, [], `console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `page errors: ${pageErrors.join("; ")}`);
    await page.close();
  }

  // 2. Mobile 390px: parent view + full-screen subagent view (ZERO Drawer dialog, zero overflow, zero data-usal)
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
    assert.equal(mobileOverflowBefore, false, "unexpected horizontal overflow at 390px in parent view");

    // Open subagent via header switcher on 390px mobile -> lands in true full-screen view (ZERO Drawer!)
    await page.locator("[data-subagents-header-pill]").click();
    await page.locator('[data-subagent-switcher-item="sub-auth"]').click();
    await page.locator("[data-child-back-to-parent]").waitFor();
    assert.equal(await page.locator('[role="dialog"]').count(), 0, "Mobile subagent view must be full-screen, NOT a Drawer dialog");
    assert.equal(await page.locator("[data-usal]").count(), 0, "zero data-usal permitted");
    await page.getByText("Reviewed").waitFor();

    // 390px mobile child header must display active subagent name clearly (never crushed to 0px)
    // and hide the 3 global right-hand utility icons on < sm.
    const mobileHeaderAudit = await page.evaluate(() => {
      const title = document.querySelector<HTMLElement>("[data-child-header-title]");
      const back = document.querySelector<HTMLElement>("[data-child-back-to-parent]");
      const historyBtn = document.querySelector<HTMLElement>('button[aria-label="Conversation history"]');
      const titleRect = title?.getBoundingClientRect();
      const historyVisible = historyBtn ? getComputedStyle(historyBtn).display !== "none" && historyBtn.getBoundingClientRect().width > 0 : false;
      return {
        titleText: (title?.textContent ?? "").trim(),
        titleWidth: titleRect?.width ?? 0,
        backText: (back?.innerText ?? "").trim(),
        historyVisible,
      };
    });
    assert.equal(mobileHeaderAudit.titleText, "Auth Auditor");
    assert(mobileHeaderAudit.titleWidth >= 60, `390px mobile child header crushed title to ${mobileHeaderAudit.titleWidth}px`);
    assert.equal(mobileHeaderAudit.backText, "", `mobile child back button should be compact icon-only, got ${JSON.stringify(mobileHeaderAudit.backText)}`);
    assert.equal(mobileHeaderAudit.historyVisible, false, "global utility icons must hide on 390px mobile child header");
    assert.equal(
      await page.locator('[data-rc-tip="Fork conversation from here"]').count(),
      0,
      "Fork action must stay hidden in mobile child view",
    );

    // On 390px mobile: running share-worktree subagent shows Stop and hides Kill;
    // once finished, Kill MUST become visible so mobile users can clean up the isolated workspace!
    const mobileActionsRunning = await page.evaluate(() => {
      const box = document.querySelector<HTMLElement>(".rc-child-header-actions");
      const btns = Array.from(box?.querySelectorAll<HTMLButtonElement>("button") ?? []);
      const visibleLabels = btns
        .filter((b) => getComputedStyle(b).display !== "none" && b.getBoundingClientRect().width > 0)
        .map((b) => b.innerText.trim());
      return visibleLabels;
    });
    assert(mobileActionsRunning.includes("Stop"), `expected Stop visible on mobile running subagent, got ${JSON.stringify(mobileActionsRunning)}`);
    assert(!mobileActionsRunning.includes("Kill"), `expected Kill hidden while Stop is shown on mobile, got ${JSON.stringify(mobileActionsRunning)}`);

    await page.evaluate(() => {
      (window as any).__subagentsFixture.pushSubagentFinished({
        sessionId: "sub-auth",
        parentSessionId: "sess-parent",
        rootSessionId: "sess-parent",
        role: "Auth Auditor",
        agent: "explore",
        model: "claude-sonnet-4-6",
        workspaceMode: "share",
        workspacePath: "/cache/ic-sw/ab12/auth-auditor",
        status: "done",
        startedAt: Date.now() - 20_000,
        updatedAt: Date.now(),
        finishedAt: Date.now(),
      });
    });
    await page.waitForFunction(() => {
      const box = document.querySelector<HTMLElement>(".rc-child-header-actions");
      const btns = Array.from(box?.querySelectorAll<HTMLButtonElement>("button") ?? []);
      return btns.some(
        (b) => b.innerText.trim() === "Kill" && getComputedStyle(b).display !== "none" && b.getBoundingClientRect().width > 0,
      );
    });

    const mobileChildOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
    );
    assert.equal(mobileChildOverflow, false, "unexpected horizontal overflow at 390px in full-screen child view");

    // Back breadcrumb returns cleanly to parent on mobile and unsubscribes
    await page.locator("[data-child-back-to-parent]").click();
    await page.locator('[data-tool-subagent="invoke"][data-subagent-id="sub-mig"]').waitFor();
    assert.equal(await page.locator("[data-child-back-to-parent]").count(), 0);
    const mobileUnsub = await page.evaluate(() =>
      ((window as any).__sent as any[]).some((c) => c.type === "unsubscribe_session" && c.sessionId === "sub-auth"),
    );
    assert.equal(mobileUnsub, true, "expected unsubscribe_session on mobile return to parent");

    assert.deepEqual(consoleErrors, [], `mobile console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `mobile page errors: ${pageErrors.join("; ")}`);
    await page.close();
  }

  console.log("✓ indirect-subagents-ui Playwright checks passed (1440px dark/light full-screen subagent, 390px mobile)");
} finally {
  await browser.close();
  server.stop(true);
}
