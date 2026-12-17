// After build:web, run:
// PLAYWRIGHT_MODULE=… CHROMIUM_PATH=… bun scripts/test-indirect-swarm-ui.ts
import assert from "node:assert/strict";
import { mkdirSync, readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import solidPlugin from "../plugins/solid-plugin";
import iconifyPlugin from "../plugins/iconify-solid-plugin";

const SHOT_DIR =
  process.env.SWARM_SHOT_DIR ||
  join(import.meta.dir, "../tmp/swarm-ui-screenshots");
mkdirSync(SHOT_DIR, { recursive: true });

async function serveSwarmFixture() {
  const dist = join(import.meta.dir, "../dist/assets");
  const css = readdirSync(dist)
    .filter((file) => file.endsWith(".css"))
    .sort()
    .map((file) => readFileSync(join(dist, file), "utf8"))
    .join("\n");
  if (!css) throw new Error("Run bun run build:web before scripts/test-indirect-swarm-ui.ts");
  const bundle = await Bun.build({
    entrypoints: [join(import.meta.dir, "../test/fixtures/indirect-swarm-ui.tsx")],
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
const server = await serveSwarmFixture();
const browser = await chromium.launch({
  executablePath: process.env.CHROMIUM_PATH,
  headless: true,
});

const capturedShots: string[] = [];
async function snap(page: any, name: string) {
  const full = join(SHOT_DIR, `${name}.png`);
  await page.screenshot({ path: full });
  capturedShots.push(full);
}

try {
  // 1. Desktop 1440px (dark + light): Header pill, swarm: links, 4-tab docked SwarmPane, Lightbox, Model Switcher, Hive/Mentions Replay, Worker Inspector, Mode & skills
  {
    const page = await browser.newPage({ viewport: { width: 1440, height: 900 } });
    page.setDefaultTimeout(7000);
    const consoleErrors: string[] = [];
    const pageErrors: string[] = [];
    const httpErrors: string[] = [];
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
    page.on("response", (res: any) => {
      if (res.status() >= 400) httpErrors.push(`${res.status()} ${res.url()}`);
    });

    await page.goto(server.url.toString());

    // Header Swarm pill & sidebar Swarm rollup visible AND synced live (1/6, NOT stale 2/5!)
    const swarmPill = page.locator("[data-swarm-header-pill]");
    await swarmPill.waitFor();
    assert((await swarmPill.innerText()).includes("Swarm"));
    assert((await swarmPill.innerText()).includes("1/6"), `expected live 1/6 in header pill, got ${await swarmPill.innerText()}`);
    assert.equal(await swarmPill.locator('[data-indicator="unread-dot"][data-tone="warning"]').count(), 1);
    const sidebarSwarmBadge = page.locator('[data-session-swarm="sess-swarm-coord"]');
    assert.equal(await sidebarSwarmBadge.count(), 1);
    assert.equal((await sidebarSwarmBadge.innerText()).trim(), "1/6", "Sidebar Swarm badge must sync live from SwarmCtx (1/6, not stale 2/5)");

    // Click inline markdown `swarm:board/8` link -> opens docked SwarmPane directly on Board jumped to #8!
    await page.locator('a[data-swarm-link="swarm:board/8"]').click();
    const docked = page.locator('[data-swarm-pane="docked"]');
    await docked.waitFor();
    assert.equal(await page.locator('[role="dialog"]').count(), 0, "Desktop SwarmPane must be docked, NOT a Drawer dialog");
    await page.locator('[data-swarm-tab-panel="board"]').waitFor();
    await page.locator('[data-board-seq="8"][data-highlighted="true"]').waitFor();

    // 1440px split-pane default width (~518px <= 520px) keeps chat wider than Swarm panel
    // and keeps BOTH "Swarm +1" AND "Claude Opus 4.6" readable (zero "Clau..." crush!)
    const splitMetrics = await page.evaluate(() => {
      const aside = document.querySelector<HTMLElement>('[data-swarm-pane="docked"]');
      const chatCol = aside?.previousElementSibling as HTMLElement | null;
      const label = document.querySelector<HTMLElement>(".rc-mode-trigger-label");
      const nameSpan = label?.querySelector<HTMLElement>("span");
      const modelBtn = document.querySelector<HTMLElement>('[data-rc-tip="Effort & model"]');
      const modelNameSpan = modelBtn?.querySelector<HTMLElement>("span.truncate");
      return {
        paneWidth: aside?.getBoundingClientRect().width ?? 0,
        chatWidth: chatCol?.getBoundingClientRect().width ?? 0,
        modeText: (label?.textContent ?? "").trim(),
        modeTruncated: nameSpan ? nameSpan.scrollWidth > nameSpan.clientWidth + 1 : true,
        modelText: (modelNameSpan?.textContent ?? modelBtn?.textContent ?? "").trim(),
        modelTruncated: modelNameSpan ? modelNameSpan.scrollWidth > modelNameSpan.clientWidth + 1 : true,
        modelWidth: modelNameSpan?.getBoundingClientRect().width ?? 0,
      };
    });
    assert(splitMetrics.paneWidth >= 400 && splitMetrics.paneWidth <= 520, `expected 1440px default docked SwarmPane width <= 520px, got ${splitMetrics.paneWidth}px`);
    assert(splitMetrics.chatWidth > splitMetrics.paneWidth, `expected chat column (${splitMetrics.chatWidth}px) wider than SwarmPane (${splitMetrics.paneWidth}px)`);
    assert(splitMetrics.modeText.includes("Swarm"), `expected Swarm mode trigger label, got ${JSON.stringify(splitMetrics)}`);
    assert.equal(splitMetrics.modeTruncated, false, `Swarm mode pill truncated in 1440px split pane: ${JSON.stringify(splitMetrics)}`);
    assert(splitMetrics.modelText.includes("Claude Opus 4.6"), `expected Claude Opus 4.6 model label, got ${JSON.stringify(splitMetrics)}`);
    assert.equal(splitMetrics.modelTruncated, false, `Composer model label crushed in 1440px split pane: ${JSON.stringify(splitMetrics)}`);

    // Parent Composer remains 100% interactive while docked SwarmPane is open
    const composerInput = page.locator("#rc-composer");
    await composerInput.fill("Keep desktop Swarm panel resizable");
    assert.equal(await composerInput.inputValue(), "Keep desktop Swarm panel resizable");
    await composerInput.fill("");

    // Unread divider + Show earlier posts button + parsed screenshot chips & clean protocol tags in Board tab
    assert.equal(await page.locator("[data-swarm-unread-divider]").count(), 1);
    assert.equal(await page.locator("[data-swarm-channel-all]").innerText(), "All channels");
    assert((await page.locator("[data-board-screenshot-chip]").count()) >= 3, "expected clickable inline screenshot attachment chips");
    const boardBodies = await page.locator("[data-board-msg-body]").allInnerTexts();
    for (const body of boardBodies) {
      assert(!body.includes("Screenshot:"), `raw Screenshot: directive leaked into Board body: ${body}`);
      assert(!body.includes("[done]") && !body.includes("[stall]"), `raw protocol tag leaked into Board body: ${body}`);
    }
    await page.locator("[data-swarm-load-earlier]").click();
    await page.locator('[data-board-seq="1"]').waitFor();
    // Filter by #design channel -> #5 (on #main) must stay hidden, then external openAtSeq(5)
    // must clear active channel filter so #5 becomes visible and highlighted!
    await page.locator('[data-swarm-channel-pill="design"]').click();
    assert.equal(await page.locator('[data-board-seq="5"]').count(), 0, "#5 on #main should be hidden when filtering #design");
    await page.evaluate(() => (window as any).__swarmFixture.swarm.openAtSeq(5));
    await page.locator('[data-board-seq="5"][data-highlighted="true"]').waitFor();
    // Filter by author "monitor", then click inline #5 inside #9 -> must clear authorFilter too!
    await page.locator('[data-board-seq="9"] header button').click();
    assert.equal(await page.locator('[data-board-seq="5"]').count(), 0, "#5 should be hidden when filtering author=monitor");
    await page.locator('[data-board-seq="9"] [data-swarm-seq-jump="5"]').click();
    await page.locator('[data-board-seq="5"][data-highlighted="true"]').waitFor();
    await snap(page, "01-desktop-dark-board");

    // Switch to Overview tab -> verify Goal ring, multi-segment bar, compact approval row (NO duplicate ApprovalCard), worker chip approval state, threads, screenshot timeline
    await docked.getByRole("tab", { name: "Overview" }).click();
    await page.locator('[data-swarm-tab-panel="overview"]').waitFor();
    assert((await page.locator("[data-swarm-progress-summary]").innerText()).includes("2"));
    assert((await page.locator("[data-swarm-stopped-count]").innerText()).includes("1"));
    assert.equal(await page.locator('[data-swarm-progress-bar] [data-progress-segment="done"]').count(), 1);
    assert.equal(await page.locator('[data-swarm-progress-bar] [data-progress-segment="stopped"]').count(), 1);
    assert.equal(await page.locator('[data-swarm-progress-bar] [data-progress-segment="blocked"]').count(), 1);
    assert.equal(await page.locator("[data-swarm-stall-banner]").count(), 1);
    assert.equal(await page.locator("[data-swarm-needs-you]").count(), 1);
    assert.equal(await page.locator("[data-swarm-reply-ask]").count(), 1);
    assert.equal(await page.locator('[data-swarm-approval-row="call-swarm-1"]').count(), 1);
    assert.equal(await page.locator('[data-swarm-tab-panel="overview"] [data-approval-card]').count(), 0, "Overview must not embed giant duplicate ApprovalCard");
    assert.equal(await page.locator('[data-swarm-quota-error="api-author"]').count(), 1);
    assert((await page.locator('[data-swarm-worker-chip="ui-author"]').innerText()).includes("Approval"));
    await page.locator("[data-swarm-screenshot-timeline]").waitFor();
    assert.equal(
      await page.locator('.rc-swarm-shot-strip[data-no-drag]').count(),
      1,
      "screenshot strip must set data-no-drag to avoid Drawer swipe conflict",
    );
    await page.waitForTimeout(300);
    await snap(page, "02-desktop-dark-overview");

    // Scroll Overview pane down to verify Workstreams & Screenshot Timeline thumbnails visually
    await page.evaluate(() => {
      const panel = document.querySelector('[data-swarm-tab-panel="overview"]')?.parentElement;
      if (panel) panel.scrollTop = panel.scrollHeight;
    });
    await page.waitForTimeout(200);
    await snap(page, "02b-desktop-dark-overview-workstreams");
    await page.evaluate(() => {
      const panel = document.querySelector('[data-swarm-tab-panel="overview"]')?.parentElement;
      if (panel) panel.scrollTop = 0;
    });

    // Light theme Overview check & screenshot (zero overflow)
    await page.evaluate(() => {
      document.documentElement.dataset.theme = "light";
    });
    await page.waitForTimeout(180);
    const lightOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
    );
    assert.equal(lightOverflow, false, "unexpected horizontal overflow in light theme at 1440px");
    await snap(page, "03-desktop-light-overview");

    // Restore dark theme
    await page.evaluate(() => {
      document.documentElement.dataset.theme = "dark";
    });

    // Open Screenshot Lightbox + test keyboard Next + Compare mode + Escape dismissal
    await page.locator('[data-swarm-shot-card="0"]').click();
    const lightbox = page.locator("[data-swarm-lightbox]");
    await lightbox.waitFor();
    assert.equal(await page.locator("[data-usal]").count(), 0, "zero data-usal permitted on Lightbox");
    await page.keyboard.press("ArrowRight");
    await page.locator("[data-lightbox-compare-toggle]").click();
    await page.locator('[data-lightbox-stage="compare"]').waitFor();
    assert.equal(await page.locator("[data-lightbox-before-badge]").count(), 1, "expected Before pill indicator in Compare filmstrip");
    assert.equal(await page.locator("[data-lightbox-selected-badge]").count(), 1, "expected Selected pill indicator in Compare filmstrip");
    await page.waitForTimeout(260);
    await snap(page, "04-desktop-dark-lightbox-compare");
    await page.keyboard.press("Escape");
    await lightbox.waitFor({ state: "detached" });

    // Test 1-click Switch model from Overview quota error -> switches to Members & opens ModelPickerBody!
    await page.locator('[data-swarm-quota-switch="api-author"]').click();
    await page.locator('[data-swarm-tab-panel="members"]').waitFor();
    const modelMenu = page.locator("[data-floatmenu]");
    await modelMenu.waitFor();
    // Refresh models button must invoke real refreshModels callback
    await modelMenu.locator('button[aria-label="Refresh models"]').click();
    assert.equal(
      await page.evaluate(() => (window as any).__refreshModelsCount ?? 0),
      1,
      "Members model picker Refresh button must invoke real refreshModels callback",
    );
    // Working worker (ui-author) must have model switch disabled, with data-rc-tip on its wrapper (NOT disabled button!)
    const uiModelBtn = page.locator('[data-swarm-model-switcher="ui-author"]');
    const uiModelTip = page.locator('[data-swarm-model-tip="ui-author"]');
    assert.equal(await uiModelBtn.isDisabled(), true, "model switcher must be disabled on Working workers");
    assert.equal(await uiModelBtn.getAttribute("data-rc-tip"), null, "data-rc-tip must not sit directly on disabled button");
    assert.equal(
      await uiModelBtn.evaluate((el: HTMLElement) => getComputedStyle(el).pointerEvents),
      "none",
      "disabled model button must allow pointer events to hit tooltip wrapper",
    );
    assert.equal(
      await uiModelTip.getAttribute("data-rc-tip"),
      "Wait until idle to switch model",
    );
    // Members Approval badge: present on live ui-author, NEVER shown on killed qa-verifier
    assert.equal(await page.locator('[data-member-approval-badge="ui-author"]').count(), 1);
    assert.equal(await page.locator('[data-member-approval-badge="qa-verifier"]').count(), 0);

    // Working coordinator MUST ALSO lock model switcher (matching daemon swarm_actor.go)
    await page.evaluate(() => {
      const sw = (window as any).__swarmFixture.swarm;
      const cur = sw.activeSwarm();
      sw.handleMessage({
        type: "swarm_roster_update",
        sessionId: cur.coordinatorSessionId,
        members: cur.members.map((m: any) => (m.role === "coordinator" ? { ...m, runState: "working" } : m)),
      });
    });
    const coordModelBtn = page.locator('[data-swarm-model-switcher="coordinator"]');
    assert.equal(await coordModelBtn.isDisabled(), true, "model switcher must be disabled on Working coordinator");
    assert.equal(
      await page.locator('[data-swarm-model-tip="coordinator"]').getAttribute("data-rc-tip"),
      "Wait until idle to switch model",
    );
    // Restore coordinator back to waiting
    await page.evaluate(() => {
      const sw = (window as any).__swarmFixture.swarm;
      const cur = sw.activeSwarm();
      sw.handleMessage({
        type: "swarm_roster_update",
        sessionId: cur.coordinatorSessionId,
        members: cur.members.map((m: any) => (m.role === "coordinator" ? { ...m, runState: "waiting" } : m)),
      });
    });
    assert.equal(await coordModelBtn.isDisabled(), false, "idle coordinator model switcher must re-enable");
    await snap(page, "05-desktop-dark-members-model-switcher");
    // Pick Claude Sonnet 4.6 for api-author -> sends swarm_switch_model
    await modelMenu.getByText("Claude Sonnet 4.6").first().click();
    const switchCmd = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "swarm_switch_model" && c.name === "api-author" && c.model === "anthropic/claude-sonnet-4-6",
      ),
    );
    assert(switchCmd, "expected swarm_switch_model command");

    // Verify hierarchy & activeBgCount preview on ui-author + indented helper ui-helper
    assert.equal(await page.locator('[data-member-bg-preview="ui-author"]').count(), 1);
    assert.equal(await page.locator('[data-swarm-member-row="ui-helper"][data-member-depth="1"]').count(), 1);
    // Coordinator & Monitor have NO Kill button
    assert.equal(await page.locator('[data-swarm-member-row="coordinator"] [data-confirm-phase]').count(), 0);
    assert.equal(await page.locator('[data-swarm-member-row="monitor"] [data-confirm-phase]').count(), 0);

    // Simplified Read-Only Worker Preview inside SwarmPane (breadcrumb + Open session + close button + formatted model + Approval chip, ZERO steer form, ZERO duplicate approval banner!)
    assert.equal(await page.locator('[data-member-preview="ui-author"]').count(), 1);
    assert.equal(await page.locator('[data-member-open="ui-author"]').count(), 1);
    await page.locator('[data-member-preview="ui-author"]').click();
    const drill = page.locator('[data-swarm-member-drilldown="ui-author"]');
    await drill.waitFor();
    assert.equal(await drill.locator("[data-swarm-steer-form]").count(), 0, "Swarm worker preview must have ZERO steer input form");
    assert.equal(await drill.locator("[data-swarm-drill-approval-banner]").count(), 0, "Swarm worker preview must have ZERO duplicate approval banner");
    assert.equal(await drill.locator("[data-swarm-open-full-session]").count(), 1, "expected Open session button in Swarm worker preview");
    assert.equal(await drill.locator("[data-swarm-pane-close]").count(), 1, "expected close-pane icon button in Swarm worker preview");
    assert.equal(await drill.locator("[data-swarm-drill-model]").innerText(), "Claude Sonnet 4.6");
    assert((await drill.innerText()).includes("Approval"), "expected compact Approval chip in preview metadata row");
    await drill.getByText("Implemented").waitFor();
    await snap(page, "06-desktop-dark-worker-preview");

    // Back returns cleanly to Members tab without closing SwarmPane
    await drill.locator("[data-swarm-drill-back]").click();
    await page.locator('[data-swarm-tab-panel="members"]').waitFor();

    // Open full-screen Swarm worker from Preview header "Open session" button
    await page.locator('[data-member-preview="ui-author"]').click();
    await drill.waitFor();
    await drill.locator("[data-swarm-open-full-session]").click();
    await docked.waitFor({ state: "detached" });
    await page.locator("[data-child-back-to-parent]").waitFor();
    assert.equal(await page.locator("[data-child-header-title]").innerText(), "ui-author");
    assert.equal(await page.locator("[data-child-header-role]").innerText(), "Swarm worker");
    assert.equal(await page.locator("[data-swarm-header-pill]").count(), 1, "Swarm header pill stays live in full-screen worker view");
    await page.getByText("Implemented").waitFor();
    // Native ApprovalCard renders inside full-screen worker TranscriptView WITHOUT redundant Open button
    await page.locator("[data-approval-card]").waitFor();
    assert.equal(await page.locator('[data-approval-card] [data-action="approval-inspect"]').count(), 0, "redundant Open button omitted inside worker view");
    // Child full-screen worker must hide Fork actions and hide Subagents add-on
    assert.equal(
      await page.locator('[data-rc-tip="Fork conversation from here"]').count(),
      0,
      "Fork action must be hidden on Swarm worker full-screen transcript",
    );
    // Reopening Swarm panel while viewing ui-author full-screen shows Viewing badge instead of redundant Preview!
    await swarmPill.click();
    await docked.waitFor();
    await docked.getByRole("tab", { name: "Members" }).click();
    assert.equal(await page.locator('[data-member-viewing="ui-author"]').count(), 1, "expected Viewing badge for currently open full-screen worker");
    assert.equal(await page.locator('[data-member-preview="ui-author"]').count(), 0);
    await docked.getByRole("tab", { name: "Overview" }).click();
    const overviewViewingChip = page.locator('[data-swarm-worker-chip="ui-author"][data-worker-viewing="true"]');
    assert.equal(
      await overviewViewingChip.count(),
      1,
      "expected Viewing state on Overview worker chip for currently open worker",
    );
    assert.equal(
      await overviewViewingChip.evaluate((el: HTMLElement) => el.tagName),
      "SPAN",
      "Viewing Overview worker chip must render as non-disabled <span> so data-rc-tip fires on hover",
    );
    assert.equal(
      await overviewViewingChip.getAttribute("data-rc-tip"),
      "Already open in main view",
    );
    // Graph tab MUST also show Viewing (instead of Preview/inspect) for currently open full-screen worker
    await docked.getByRole("tab", { name: "Graph" }).click();
    await page.locator('[data-swarm-graph-stage="hive"]').waitFor();
    await page.locator('[data-hive-cell="th-ui"]').click();
    assert.equal(
      await page.locator('[data-graph-hive-viewing="ui-author"]').count(),
      1,
      "expected Hive detail Viewing chip for currently open full-screen worker",
    );
    assert.equal(
      await page.locator('[data-graph-hive-viewing="ui-author"]').getAttribute("data-rc-tip"),
      "Already open in main view",
    );
    assert.equal(await page.locator('[data-graph-hive-worker="ui-author"]').count(), 0);
    await docked.getByRole("button", { name: "Mentions" }).click();
    await page.locator('[data-swarm-graph-stage="mentions"]').waitFor();
    await page.locator('[data-mention-node="ui-author"]').click();
    assert.equal(
      await page.locator('[data-graph-mention-viewing="ui-author"]').count(),
      1,
      "expected Mentions detail Viewing badge for currently open full-screen worker",
    );
    assert.equal(
      await page.locator('[data-graph-mention-viewing="ui-author"]').getAttribute("data-rc-tip"),
      "Already open in main view",
    );
    assert.equal(await page.locator('[data-graph-mention-preview="ui-author"]').count(), 0);
    // Reset Graph back to Hive before closing
    await docked.getByRole("button", { name: "Hive" }).click();
    await page.keyboard.press("Escape");
    await docked.waitFor({ state: "detached" });
    // Mode & skills shows locked Swarm worker role + interactive add-on skills (without Subagents!)
    await page.locator('[data-rc-tip="Mode & skills"]').click();
    const workerRoleLocked = page.locator("[data-child-role-locked]");
    await workerRoleLocked.waitFor();
    assert((await workerRoleLocked.innerText()).includes("Swarm worker"));
    assert((await workerRoleLocked.innerText()).includes("Locked"));
    assert.equal(
      await page.locator("[data-floatmenu]").getByRole("menuitemcheckbox").filter({ hasText: "Subagents" }).count(),
      0,
      "Subagents add-on must stay hidden inside Swarm worker profile",
    );
    await page.locator("[data-floatmenu]").getByText("Security Audit").click();
    await page.keyboard.press("Escape");
    await page.waitForFunction(() =>
      ((window as any).__sent as any[]).some(
        (c) => c.type === "update_skills" && c.sessionId === "conv-ui-author",
      ),
    );
    const workerSkillsCmd = await page.evaluate(() =>
      ((window as any).__sent as any[]).find(
        (c) => c.type === "update_skills" && c.sessionId === "conv-ui-author",
      ),
    );
    assert(workerSkillsCmd, "expected update_skills command for Swarm worker");
    assert.deepEqual(workerSkillsCmd.order, ["swarm_worker", "security_audit"]);
    // Native Composer sends a prompt directly to conv-ui-author
    await composerInput.fill("Double-check high-contrast borders");
    await composerInput.press("Enter");
    await page.waitForFunction(() =>
      ((window as any).__sent as any[]).some(
        (c) => c.type === "prompt" && c.sessionId === "conv-ui-author" && c.text === "Double-check high-contrast borders",
      ),
    );
    await snap(page, "06b-desktop-dark-worker-fullscreen");

    // Return to coordinator session cleanly via header breadcrumb
    await page.locator("[data-child-back-to-parent]").click();
    await page.locator('a[data-swarm-link="swarm:board/8"]').waitFor();
    assert.equal(await page.locator("[data-child-back-to-parent]").count(), 0);

    // Open a KILLED Swarm worker directly from Members row Open button -> read-only killed banner, ZERO editable composer
    await swarmPill.click();
    await docked.waitFor();
    await docked.getByRole("tab", { name: "Members" }).click();
    await page.locator('[data-member-open="qa-verifier"]').click();
    await docked.waitFor({ state: "detached" });
    await page.locator("[data-killed-worker-banner]").waitFor();
    assert((await page.locator("[data-killed-worker-banner]").innerText()).includes("killed"));
    const killedBannerGap = await page.evaluate(() => {
      const banner = document.querySelector<HTMLElement>("[data-killed-worker-banner]");
      if (!banner) return -1;
      return window.innerHeight - banner.getBoundingClientRect().bottom;
    });
    assert(killedBannerGap >= 10, `expected bottom breathing room (>= 10px) below killed worker banner, got ${killedBannerGap}px`);
    assert.equal(await page.locator("[data-child-killed-badge]").innerText(), "Killed");
    assert.equal(await page.locator("#rc-composer").count(), 0, "killed Swarm worker must not render editable composer");
    assert.equal(await page.locator('[data-rc-tip="Edit and resend"]').count(), 0, "killed worker must hide Edit action");
    assert.equal(await page.locator('[data-rc-tip="Regenerate response"]').count(), 0, "killed worker must hide Regenerate action");
    assert.equal(await page.locator('[data-rc-tip="Fork conversation from here"]').count(), 0, "killed worker must hide Fork action");
    assert((await page.locator('[data-rc-tip="Copy"]').count()) >= 1, "killed worker must preserve Copy action");
    await snap(page, "06c-desktop-dark-worker-killed");
    // Return via banner button -> back to coordinator session, then reopen SwarmPane for Graph checks
    await page.locator("[data-killed-worker-return]").click();
    await page.locator('a[data-swarm-link="swarm:board/8"]').waitFor();
    await swarmPill.click();
    await docked.waitFor();

    // Graph Tab: Hive hex map -> Mentions directed graph -> Timeline Replay scrub
    await docked.getByRole("tab", { name: "Graph" }).click();
    await page.locator('[data-swarm-graph-stage="hive"]').waitFor();
    assert.equal(
      await page.locator('[data-swarm-graph-stage="hive"][data-no-drag]').count(),
      1,
      "Graph stage must set data-no-drag to avoid Drawer swipe conflict",
    );
    assert((await page.locator("[data-hive-cell]").count()) >= 4, "expected Hive hex cells");
    assert((await page.locator("[data-hive-cell-counts]").innerText()).includes("2 blocked"), "expected blocked count in Coordinator inspector summary");
    const coordArcStroke = await page.locator('[data-hive-progress-arc="coordinator"]').getAttribute("stroke");
    assert.notEqual(coordArcStroke, "var(--danger)", "completed progress arc must NEVER stroke in danger/rose");
    await snap(page, "07-desktop-dark-graph-hive");

    // Light theme Graph Hive screenshot too
    await page.evaluate(() => {
      document.documentElement.dataset.theme = "light";
    });
    await page.waitForTimeout(100);
    await snap(page, "08-desktop-light-graph-hive");
    await page.evaluate(() => {
      document.documentElement.dataset.theme = "dark";
    });

    // Switch to Mentions graph + scrub replay slider to #5
    await docked.getByRole("button", { name: "Mentions" }).click();
    await page.locator('[data-swarm-graph-stage="mentions"]').waitFor();
    assert((await page.locator("[data-mention-edge]").count()) >= 2, "expected Mentions edges");
    const slider = page.locator("[data-replay-slider]");
    await slider.fill("5");
    await slider.dispatchEvent("input");
    assert((await page.locator("[data-replay-seq-readout]").innerText()).includes("#5/9"));
    assert.equal(await page.locator('[data-mention-avatar="ui-author"]').textContent(), "UA");
    assert.equal(await page.locator('[data-mention-avatar="ui-helper"]').textContent(), "UH");
    const mentionsDetail = await page.locator('[data-graph-detail-card="mentions"]').innerText();
    assert(!mentionsDetail.includes("In review"), `coordinator replay status must not be In review: ${mentionsDetail}`);
    await snap(page, "09-desktop-dark-graph-mentions-replay");

    // Snap back to Live
    await page.locator("[data-replay-live]").click();
    assert((await page.locator("[data-replay-seq-readout]").innerText()).includes("#9/9"));

    // Close SwarmPane with Escape, then open Mode & skills popover to verify Swarm base skill hides Subagents add-on
    await page.keyboard.press("Escape");
    await docked.waitFor({ state: "detached" });
    await page.locator('[data-rc-tip="Mode & skills"]').click();
    await page.locator("[data-floatmenu]").waitFor();
    assert.equal(
      await page.locator("[data-floatmenu]").getByRole("menuitemcheckbox").filter({ hasText: "Subagents" }).count(),
      0,
      "Subagents add-on must be hidden when Swarm base mode is active",
    );
    await page.waitForTimeout(260);
    await snap(page, "10-desktop-dark-mode-skills-swarm");
    await page.keyboard.press("Escape");

    const finalOverflow = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
    );
    assert.equal(finalOverflow, false, "unexpected horizontal overflow at 1440px");
    assert.deepEqual(consoleErrors, [], `console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `page errors: ${pageErrors.join("; ")}`);
    assert.deepEqual(httpErrors, [], `http errors: ${httpErrors.join("; ")}`);
    await page.close();
  }

  // 2. Compact Desktop 1180px (< 1280px): opening docked SwarmPane auto-collapses left sidebar so chat >= 420px
  {
    const page = await browser.newPage({ viewport: { width: 1180, height: 844 } });
    page.setDefaultTimeout(7000);
    await page.goto(server.url.toString());
    await page.locator("[data-swarm-header-pill]").click();
    const docked = page.locator('[data-swarm-pane="docked"]');
    await docked.waitFor();
    const layout = await page.evaluate(() => {
      const aside = document.querySelector('[data-swarm-pane="docked"]') as HTMLElement | null;
      const chatCol = aside?.previousElementSibling as HTMLElement | null;
      return {
        chatWidth: chatCol?.getBoundingClientRect().width ?? 0,
        overflow: document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
      };
    });
    assert(layout.chatWidth >= 420, `expected chat width >= 420px at 1180px, got ${layout.chatWidth}px`);
    assert.equal(layout.overflow, false, "unexpected overflow at 1180px with docked SwarmPane");
    await page.close();
  }

  // 3. Mobile 390px: Mode & skills 2x2 grid (4 agentic skills with Swarm — zero clipping) + Swarm Drawer + Esc
  {
    const page = await browser.newPage({
      viewport: { width: 390, height: 844 },
      hasTouch: true,
    });
    page.setDefaultTimeout(7000);
    const consoleErrors: string[] = [];
    const pageErrors: string[] = [];
    page.on("console", (msg: any) => {
      if (msg.type() === "error") consoleErrors.push(msg.text());
    });
    page.on("pageerror", (e: Error) => pageErrors.push(String(e)));

    await page.goto(server.url.toString());
    await page.locator("[data-swarm-header-pill]").waitFor();
    const overflowBefore = await page.evaluate(
      () => document.documentElement.scrollWidth > document.documentElement.clientWidth + 1,
    );
    assert.equal(overflowBefore, false, "unexpected horizontal overflow at 390px before opening drawer");

    // Verify 4 Agentic base skills switch cleanly to 2x2 grid on 390px and Ask policy pill stays compact (<= 28px)
    await page.evaluate(() => {
      (window as any).__swarmFixture.setModeMenuOpen(true);
    });
    await page.locator("[data-base-skill-grid]").waitFor();
    const askPillHeight = await page.locator(".rc-skill-usable-pill").first().evaluate(
      (el: HTMLElement) => el.getBoundingClientRect().height,
    );
    assert(askPillHeight <= 28, `expected compact Ask policy pill on 390px mobile (<= 28px), got ${askPillHeight}px`);
    await page.waitForTimeout(260);
    await snap(page, "11-mobile-390-mode-grid");
    await page.keyboard.press("Escape");

    // Open Swarm mobile Drawer
    await page.locator("[data-swarm-header-pill]").click();
    const drawer = page.locator('[role="dialog"]');
    await drawer.waitFor();
    await page.waitForTimeout(350);
    assert.equal(await page.locator('[data-swarm-pane="docked"]').count(), 0);
    assert.equal(await page.locator("[data-usal]").count(), 0, "zero data-usal permitted on mobile Swarm Drawer");
    const drawerOverflow = await drawer.evaluate(
      (el: HTMLElement) => el.scrollWidth > el.clientWidth + 1,
    );
    assert.equal(drawerOverflow, false, "unexpected horizontal overflow inside 390px mobile Swarm Drawer");
    await snap(page, "12-mobile-390-swarm-drawer");

    // 390px mobile SwarmWorkerPreview header hides Swarm/Members breadcrumb & keeps worker name wide
    await drawer.getByRole("tab", { name: "Members" }).click();
    await drawer.locator('[data-member-preview="ui-author"]').click();
    const mobileDrill = drawer.locator('[data-swarm-member-drilldown="ui-author"]');
    await mobileDrill.waitFor();
    const mobileDrillAudit = await mobileDrill.evaluate((el: HTMLElement) => {
      const nav = el.querySelector<HTMLElement>('nav[aria-label="Swarm member breadcrumb"]');
      const name = el.querySelector<HTMLElement>("[data-swarm-drill-name]");
      const openBtn = el.querySelector<HTMLElement>("[data-swarm-open-full-session]");
      return {
        nameText: (name?.textContent ?? "").trim(),
        nameWidth: name?.getBoundingClientRect().width ?? 0,
        nameTruncated: name ? name.scrollWidth > name.clientWidth + 1 : true,
        navWidth: nav?.getBoundingClientRect().width ?? 0,
        openText: (openBtn?.innerText ?? "").trim(),
      };
    });
    assert.equal(mobileDrillAudit.nameText, "ui-author");
    assert.equal(mobileDrillAudit.nameTruncated, false, `mobile preview worker name truncated: ${JSON.stringify(mobileDrillAudit)}`);
    assert(mobileDrillAudit.navWidth >= 140, `mobile preview breadcrumb nav too narrow (${mobileDrillAudit.navWidth}px): ${JSON.stringify(mobileDrillAudit)}`);
    assert.equal(mobileDrillAudit.openText, "Open", `mobile preview Open button should use compact "Open" label, got ${JSON.stringify(mobileDrillAudit.openText)}`);
    await mobileDrill.locator("[data-swarm-drill-back]").click();

    // Reply in chat on 390px mobile Drawer must un-collapse a minimized composer, close Drawer, AND focus #rc-composer!
    await drawer.getByRole("tab", { name: "Overview" }).click();
    await page.evaluate(() => {
      (window as any).__swarmFixture.setComposerCollapsed(true);
    });
    await drawer.locator("[data-swarm-reply-ask] button").click();
    await drawer.waitFor({ state: "detached" });
    await page.waitForFunction(() => document.activeElement?.id === "rc-composer");
    assert.equal(
      await page.evaluate(() => (window as any).__swarmFixture.composerCollapsed()),
      false,
      "Reply in chat must un-collapse minimized composer before focusing",
    );

    // Coarse-pointer Lightbox Compare mode exposes visible Compare trigger to switch Before frame on touch devices
    await page.locator("[data-swarm-header-pill]").click();
    await drawer.waitFor();
    await drawer.locator('[data-swarm-shot-card="0"]').click();
    const mobileLightbox = page.locator("[data-swarm-lightbox]");
    await mobileLightbox.waitFor();
    await mobileLightbox.locator("[data-lightbox-compare-toggle]").click();
    await mobileLightbox.locator('[data-lightbox-stage="compare"]').waitFor();
    const compareBtn = mobileLightbox.locator("[data-lightbox-set-compare]").first();
    const coarseMetrics = await compareBtn.evaluate((el: HTMLElement) => ({
      coarseMatch: window.matchMedia("(pointer: coarse)").matches,
      opacity: getComputedStyle(el).opacity,
      pointerEvents: getComputedStyle(el).pointerEvents,
      width: el.getBoundingClientRect().width,
    }));
    if (coarseMetrics.coarseMatch) {
      assert.equal(coarseMetrics.opacity, "1", `expected visible Compare button on coarse pointer, got ${JSON.stringify(coarseMetrics)}`);
      assert.equal(coarseMetrics.pointerEvents, "auto", `expected interactive Compare button on coarse pointer, got ${JSON.stringify(coarseMetrics)}`);
      assert(coarseMetrics.width > 20, `expected expanded Compare button on coarse pointer, got ${JSON.stringify(coarseMetrics)}`);
      await compareBtn.click();
    }
    await page.keyboard.press("Escape");
    await mobileLightbox.waitFor({ state: "detached" });

    // Verify Escape closes mobile Swarm Drawer cleanly
    await page.keyboard.press("Escape");
    await drawer.waitFor({ state: "detached" });

    assert.deepEqual(consoleErrors, [], `mobile console errors: ${consoleErrors.join("; ")}`);
    assert.deepEqual(pageErrors, [], `mobile page errors: ${pageErrors.join("; ")}`);
    await page.close();
  }

  console.log(`✓ indirect-swarm-ui Playwright checks passed (${capturedShots.length} screenshots in ${SHOT_DIR})`);
  for (const s of capturedShots) console.log(`  shot: ${s}`);
} finally {
  await browser.close();
  server.stop(true);
}
