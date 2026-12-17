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

    // Header Swarm pill & sidebar Swarm rollup visible
    const swarmPill = page.locator("[data-swarm-header-pill]");
    await swarmPill.waitFor();
    assert((await swarmPill.innerText()).includes("Swarm"));
    assert.equal(await swarmPill.locator('[data-indicator="unread-dot"][data-tone="warning"]').count(), 1);
    assert.equal(await page.locator('[data-session-swarm="sess-swarm-coord"]').count(), 1);

    // Click inline markdown `swarm:board/8` link -> opens docked SwarmPane directly on Board jumped to #8!
    await page.locator('a[data-swarm-link="swarm:board/8"]').click();
    const docked = page.locator('[data-swarm-pane="docked"]');
    await docked.waitFor();
    assert.equal(await page.locator('[role="dialog"]').count(), 0, "Desktop SwarmPane must be docked, NOT a Drawer dialog");
    await page.locator('[data-swarm-tab-panel="board"]').waitFor();
    await page.locator('[data-board-seq="8"][data-highlighted="true"]').waitFor();

    // Parent Composer remains 100% interactive while docked SwarmPane is open
    const composerInput = page.locator("#rc-composer");
    await composerInput.fill("Keep desktop Swarm panel resizable");
    assert.equal(await composerInput.inputValue(), "Keep desktop Swarm panel resizable");
    await composerInput.fill("");

    // Unread divider + Show earlier posts button + parsed screenshot chips & clean protocol tags in Board tab
    assert.equal(await page.locator("[data-swarm-unread-divider]").count(), 1);
    assert.equal(await page.locator("[data-swarm-channel-all]").innerText(), "All");
    assert((await page.locator("[data-board-screenshot-chip]").count()) >= 3, "expected clickable inline screenshot attachment chips");
    const boardBodies = await page.locator("[data-board-msg-body]").allInnerTexts();
    for (const body of boardBodies) {
      assert(!body.includes("Screenshot:"), `raw Screenshot: directive leaked into Board body: ${body}`);
      assert(!body.includes("[done]") && !body.includes("[stall]"), `raw protocol tag leaked into Board body: ${body}`);
    }
    await page.locator("[data-swarm-load-earlier]").click();
    await page.locator('[data-board-seq="1"]').waitFor();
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
    // Mode & skills shows locked Swarm worker role + interactive add-on skills
    await page.locator('[data-rc-tip="Mode & skills"]').click();
    const workerRoleLocked = page.locator("[data-child-role-locked]");
    await workerRoleLocked.waitFor();
    assert((await workerRoleLocked.innerText()).includes("Swarm worker"));
    assert((await workerRoleLocked.innerText()).includes("Locked"));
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
    assert.equal(await page.locator("[data-child-killed-badge]").innerText(), "Killed");
    assert.equal(await page.locator("#rc-composer").count(), 0, "killed Swarm worker must not render editable composer");
    await snap(page, "06c-desktop-dark-worker-killed");
    // Return via banner button -> back to coordinator session, then reopen SwarmPane for Graph checks
    await page.locator("[data-killed-worker-return]").click();
    await page.locator('a[data-swarm-link="swarm:board/8"]').waitFor();
    await swarmPill.click();
    await docked.waitFor();

    // Graph Tab: Hive hex map -> Mentions directed graph -> Timeline Replay scrub
    await docked.getByRole("tab", { name: "Graph" }).click();
    await page.locator('[data-swarm-graph-stage="hive"]').waitFor();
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

    // Close SwarmPane with Escape, then open Mode & skills popover to verify Swarm base skill
    await page.keyboard.press("Escape");
    await docked.waitFor({ state: "detached" });
    await page.locator('[data-rc-tip="Mode & skills"]').click();
    await page.locator("[data-floatmenu]").waitFor();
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

    // Escape closes mobile Swarm Drawer cleanly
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
