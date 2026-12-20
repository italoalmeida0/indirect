// After build:web, run PLAYWRIGHT_MODULE=… CHROMIUM_PATH=… bun scripts/test-indirect-plugins-ui.ts
import assert from "node:assert/strict";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { serveInventoryFixture } from "./indirect-inventory-fixture";

const { chromium } = await import(process.env.PLAYWRIGHT_MODULE || "playwright");
const server = await serveInventoryFixture("plugins");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH, headless: true });
try {
  for (const width of [1184, 390]) {
    const page = await browser.newPage({ viewport: { width, height: 844 }, hasTouch: width === 390 });
    page.setDefaultTimeout(5000);
    const errors: string[] = [];
    page.on("pageerror", (e: Error) => { errors.push(String(e)); console.error(e); });
    await page.goto(server.url.toString());

    // 1. Header bar invariants: 3 tabs (Plugins, MCP, Skills) with active/total ratios, NO Back to chat, NO + Add tab
    const topbar = page.locator(".rc-inventory-topbar");
    await topbar.waitFor();
    assert.equal(await topbar.getByRole("tab").count(), 3);
    assert.equal(await page.getByText("Back to chat").count(), 0);
    assert.equal(await topbar.getByRole("tab", { name: /^Add/ }).count(), 0);
    assert.equal(await topbar.getByRole("tab", { name: /MCP servers/ }).count(), 0);
    // Partial ratios (active !== total) stay explicit on narrow mobile too so counts never contradict lists below.
    assert((await topbar.getByRole("tab", { name: /^Plugins/ }).innerText()).includes("1/2"));
    assert((await topbar.getByRole("tab", { name: /^MCP/ }).innerText()).includes("2/4"));
    assert((await topbar.getByRole("tab", { name: /^Skills/ }).innerText()).includes("4/7"));
    if (width === 390) {
      assert(await topbar.evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth + 1));
    }

    // 2. Skills tab: Built-in immutability (with count), inline broken file inside Custom, plugin skill groups
    const builtin = page.locator('[data-skills-section="builtin"]');
    await builtin.waitFor();
    assert.equal(await builtin.locator('[role="switch"], [aria-label^="Edit"]').count(), 0);
    assert.equal(await builtin.getByText("Delete").count(), 0);
    assert.equal(await builtin.getByRole("button", { name: /^Duplicate / }).count(), 1);
    assert((await builtin.innerText()).includes("Always enabled"));
    assert(await page.getByRole("button", { name: "Base", exact: true }).isVisible());
    const customSection = page.locator('[data-skills-section="custom"]');
    const brokenRow = customSection.locator('[data-skill-file-error="broken"]');
    await brokenRow.waitFor();
    assert(await brokenRow.innerText().then((t: string) => t.includes("Line 5:1 · unexpected token in expression")));
    if (width === 390) {
      const brokenErrBox = await brokenRow.locator(".rc-row-desc").boundingBox();
      assert(brokenErrBox && brokenErrBox.width >= 240, `390px broken row error text must not be crushed, got ${brokenErrBox?.width}px`);
    }
    const alpha = page.locator('[data-plugin-skill-group="alpha"]');
    const beta = page.locator('[data-plugin-skill-group="beta"]');

    // Disabled plugin group has NO redundant "Plugin disabled" sub-row and paused switches are NOT checked
    assert.equal(await beta.getByText("Plugin disabled").count(), 0);
    assert.equal(await beta.locator('.rc-plugin-group-header').getByRole("button", { name: "Enable plugin" }).count(), 1);
    assert.equal(await beta.locator('[role="switch"][aria-checked="true"]').count(), 0);
    assert.equal(await beta.locator('.rc-switch-paused').count(), 2);
    if (width === 390) {
      const headerBox = await alpha.locator(".rc-plugin-group-header").boundingBox();
      assert(headerBox && headerBox.height <= 48, `390px plugin group header must stay single-row, got ${headerBox?.height}px`);
    }

    for (const theme of ["dark", "light"]) {
      await page.evaluate((t: string) => { document.documentElement.dataset.theme = t; }, theme);
      await page.evaluate(async () => {
        await new Promise<void>((done) => requestAnimationFrame(() => done()));
        await Promise.allSettled(document.getAnimations().filter((a) => a instanceof CSSTransition).map((a) => a.finished));
      });
      await page.screenshot({ path: join(tmpdir(), `plugins-skills-${width}-${theme}.png`) });
      assert(await page.locator(".rc-inventory").evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth));
      assert(await page.locator(".rc-inventory-row").evaluateAll((rows: HTMLElement[]) =>
        rows.length > 0 && rows.every((el) => el.scrollWidth <= el.clientWidth + 1)));
    }

    // Search + Escape clear
    const search = page.locator(".rc-inventory-search input");
    await search.fill("alpha");
    assert.equal(await beta.count(), 0);
    await search.press("Escape");
    assert.equal(await search.inputValue(), "");

    // Skills Filter popover & active chip
    await page.getByRole("button", { name: "Filter skills" }).click();
    await page.getByRole("menuitemcheckbox", { name: "Built-in" }).click();
    assert.equal(await customSection.count(), 0);
    await page.getByRole("button", { name: "Remove Source: Built-in filter" }).click();
    await customSection.waitFor();

    // Plugin group batch toggle & individual toggle (smart single contextual bulk action)
    const countLabel = (n: number) => (width === 390 ? `${n}/2` : `${n}/2 active`);
    await beta.getByRole("button", { name: "Enable plugin" }).click();
    // Once Plugins becomes 2/2 (active === total), collapse redundant /2 on desktop & mobile while keeping MCP 2/4.
    const pluginsTabText = await topbar.getByRole("tab", { name: /^Plugins/ }).innerText();
    assert(pluginsTabText.includes("2") && !pluginsTabText.includes("/2"), `expected compact Plugins 2 at ${width}px, got ${pluginsTabText}`);
    assert((await topbar.getByRole("tab", { name: /^MCP/ }).innerText()).includes("2/4"));
    await beta.getByRole("button", { name: "Disable all" }).click();
    await beta.getByText(countLabel(0)).waitFor();
    await beta.getByRole("button", { name: "Enable all" }).click();
    await beta.getByText(countLabel(2)).waitFor();
    await alpha.getByRole("switch").first().click();
    await alpha.getByText(countLabel(1)).waitFor();

    const settleAnimations = async () => {
      await page.evaluate(async () => {
        await new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done())));
        await Promise.allSettled(document.getAnimations().map((a) => a.finished));
      });
    };

    // Plugin detail drawer: configured variables hide disabled Save button, Replace reveals Save, empty (0) tabs hidden, README above Technical details
    await alpha.getByRole("button", { name: "Open plugin Alpha Tools" }).click();
    const drawer = page.getByRole("dialog");
    await drawer.getByText("Workspace name").waitFor();
    assert(Boolean(await drawer.getAttribute("data-state")), "Drawer [role=dialog] must expose data-state");
    assert.equal(await drawer.getByRole("tab", { name: /^Hooks \(0\)/ }).count(), 0);
    assert.equal(await drawer.getByText("README").count(), 1);
    assert.equal(await drawer.getByRole("button", { name: "Technical details" }).count(), 1);
    await settleAnimations();
    if (width === 1184) await page.screenshot({ path: join(tmpdir(), `plugins-drawer-${width}.png`) });
    assert.equal(await drawer.getByRole("button", { name: "Save variables" }).count(), 0);
    await drawer.getByText("Clear", { exact: true }).click();
    const replacement = drawer.getByLabel("Workspace name", { exact: true });
    await replacement.pressSequentially("sample");
    assert.equal(await replacement.inputValue(), "sample");
    await drawer.getByRole("button", { name: "Save variables" }).waitFor();
    await drawer.getByText("Cancel", { exact: true }).click();
    await drawer.getByRole("tab", { name: "Skills (2)" }).click();
    const off = drawer.locator('[aria-label^="Toggle plugin skill"][aria-checked="false"]');
    await off.click();
    await drawer.getByRole("button", { name: /^Inspect skill / }).first().click();
    await drawer.getByRole("button", { name: "Back to Alpha Tools" }).click();
    await drawer.getByRole("tab", { name: "Skills (2)", selected: true }).waitFor();
    await drawer.getByRole("button", { name: "Close plugin details" }).click();
    await alpha.getByText(countLabel(2)).waitFor();

    // Inspect Release Shipper skill detail drawer (facts card + full Prompt instructions with zero silent fade)
    await customSection.locator('[data-skill-row="release"] button').first().click();
    const skillDrawer = page.getByRole("dialog");
    await skillDrawer.getByText("Prompt instructions").waitFor();
    await settleAnimations();
    if (width === 1184) {
      await page.evaluate(() => { document.documentElement.dataset.theme = "dark"; });
      await settleAnimations();
      await page.screenshot({ path: join(tmpdir(), `plugins-skill-drawer-${width}.png`) });
      await page.evaluate(() => { document.documentElement.dataset.theme = "light"; });
    }
    await skillDrawer.getByRole("button", { name: "Close skill details" }).click();
    await skillDrawer.waitFor({ state: "detached" });

    // 3. New skill modal via header CTA + icon picker keyboard selection (clean human label "Rocket", no raw iconoven:* leak)
    await topbar.getByRole("button", { name: "New skill", exact: true }).click();
    const skillModal = page.getByRole("dialog");
    const iconTrigger = skillModal.getByRole("button", { name: "Browse skill icons" });
    await iconTrigger.click();
    const icons = skillModal.getByLabel("Search bundled skill icons");
    await icons.fill("rocket");
    if (width === 1184) {
      await page.evaluate(() => { document.documentElement.dataset.theme = "dark"; });
      await settleAnimations();
      await page.screenshot({ path: join(tmpdir(), `plugins-skill-picker-${width}.png`) });
    }
    await icons.press("ArrowDown");
    await page.keyboard.press("Enter");
    assert.equal(await iconTrigger.getAttribute("data-selected-icon"), "iconoven:rocket");
    assert.equal((await iconTrigger.innerText()).trim(), "Rocket");
    assert(!(await iconTrigger.innerText()).includes("iconoven:"));
    if (width === 1184) {
      await skillModal.locator('[aria-label="Skill type"] button').filter({ hasText: "Base skill" }).click();
      const rowGeom = await skillModal.evaluate((dlg: HTMLElement) => {
        const tpl = dlg.querySelector<HTMLElement>('button[aria-haspopup="menu"]');
        const approval = dlg.querySelector<HTMLElement>('[aria-label="Base skill approval mode"]');
        const skillType = dlg.querySelector<HTMLElement>('[aria-label="Skill type"]');
        const skillMode = dlg.querySelector<HTMLElement>('[aria-label="Skill mode"]');
        if (!tpl || !approval || !skillType || !skillMode) return null;
        const r = (el: HTMLElement) => {
          const b = el.getBoundingClientRect();
          return { top: Math.round(b.top * 10) / 10, bottom: Math.round(b.bottom * 10) / 10, height: Math.round(b.height * 10) / 10 };
        };
        return { tpl: r(tpl), approval: r(approval), skillType: r(skillType), skillMode: r(skillMode) };
      });
      assert(rowGeom, "must locate Extend template trigger and Approval mode / Skill type / Skill mode segmented controls");
      assert(
        Math.abs(rowGeom.tpl.height - rowGeom.approval.height) <= 1 &&
          Math.abs(rowGeom.tpl.top - rowGeom.approval.top) <= 1 &&
          Math.abs(rowGeom.tpl.bottom - rowGeom.approval.bottom) <= 1,
        `Extend template and Approval mode must match height & baselines, got ${JSON.stringify(rowGeom)}`,
      );
      assert(
        Math.abs(rowGeom.skillType.height - rowGeom.tpl.height) <= 1 &&
          Math.abs(rowGeom.skillMode.height - rowGeom.tpl.height) <= 1,
        `Skill type & Mode segmented controls must match form control height, got ${JSON.stringify(rowGeom)}`,
      );
    }
    // Verify pinned sub-header stays outside scroll body & Code (.js) mode soft-wraps without horizontal overflow
    assert(await skillModal.locator(".rc-skill-editor-subheader").isVisible());
    await skillModal.getByRole("button", { name: "Code (.js)", exact: true }).click();
    const codeTa = skillModal.getByLabel("Skill JavaScript source");
    await codeTa.waitFor();
    assert(await codeTa.evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth + 1));
    if (width === 1184) {
      await codeTa.fill('import base from "skill:agentic_base";\n\nexport default {\n  ...base,\n  name: "release_shipper",\n  body: "Always run build checks, inspect relevant code, and verify every single artifact before shipping a release to production.",\n};\n');
      await settleAnimations();
      await page.screenshot({ path: join(tmpdir(), `plugins-skill-code-${width}.png`) });
      await page.evaluate(() => { document.documentElement.dataset.theme = "light"; });
    }
    await skillModal.getByRole("button", { name: "Cancel", exact: true }).click();
    await skillModal.waitFor({ state: "detached" });

    // 4. Plugins tab: unified list rows (counts visible on mobile too, zero redundant Enabled) + InstallPluginModal
    await topbar.getByRole("tab", { name: /^Plugins/ }).click();
    const alphaCard = page.locator('[data-plugin-card="alpha"]');
    await alphaCard.waitFor();
    assert((await alphaCard.innerText()).includes("1 MCP · 2 skills · 1 rule"));
    assert(!(await alphaCard.innerText()).includes("Enabled"));
    await settleAnimations();
    await page.screenshot({ path: join(tmpdir(), `plugins-list-${width}.png`) });
    await topbar.getByRole("button", { name: "Install", exact: true }).click();
    const installModal = page.getByRole("dialog");
    await installModal.getByLabel("Folder path").waitFor();
    // Scope segment must say "Workspace" cleanly (never clipped "Workspace (demo-worksp")
    const scopeWorkspaceBtn = installModal.getByRole("button", { name: "Workspace", exact: true });
    await scopeWorkspaceBtn.waitFor();
    assert(await scopeWorkspaceBtn.evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth + 1));
    await settleAnimations();
    if (width === 1184) await page.screenshot({ path: join(tmpdir(), `plugins-install-modal-${width}.png`) });
    await installModal.getByRole("button", { name: "Cancel", exact: true }).click();
    await installModal.waitFor({ state: "detached" });

    // 5. MCP tab: clean rows (no raw temp paths), cleaned error copy, hairline untrusted notice, drawer & Add modal
    await topbar.getByRole("tab", { name: /^MCP/ }).click();
    const vaultRow = page.locator('[data-mcp-row="local_vault"]');
    await vaultRow.waitFor();
    assert(!(await vaultRow.innerText()).includes("AppData\\Local\\Temp"));
    const apiRow = page.locator('[data-mcp-row="remote_api"]');
    assert((await apiRow.innerText()).includes("Cannot reach api.example.com — host not found"));
    const untrustedBar = page.locator('[data-untrusted-workspace]');
    await untrustedBar.waitFor();
    assert(!(await untrustedBar.innerText()).includes("AppData\\Local\\Temp"));
    await settleAnimations();
    await page.screenshot({ path: join(tmpdir(), `plugins-mcp-${width}.png`) });

    // Open MCP detail drawer: no raw path in header, Preloaded pill stays pixel-aligned on expand, no-op Enable all hidden
    await vaultRow.getByRole("button", { name: "local_vault", exact: true }).click();
    const mcpDrawer = page.getByRole("dialog");
    await mcpDrawer.getByRole("button", { name: "Inspect schema for read_secret" }).waitFor();
    await settleAnimations();
    assert(!(await mcpDrawer.locator(".rc-inspector-heading").innerText()).includes("AppData\\Local\\Temp"));
    assert.equal(await mcpDrawer.getByRole("button", { name: "Enable all" }).count(), 0);
    const preloadPill = mcpDrawer.getByRole("button", { name: "Preloaded" }).first();
    const pillBefore = await preloadPill.boundingBox();
    await mcpDrawer.getByRole("button", { name: "Inspect schema for read_secret" }).click();
    assert.equal(await mcpDrawer.getByText("Fetch a named secret entry from the local vault.").count(), 1);
    await settleAnimations();
    const pillAfter = await preloadPill.boundingBox();
    assert(
      pillBefore && pillAfter && Math.abs(pillBefore.x - pillAfter.x) <= 1,
      `Preloaded pill must not shift horizontally on expand: before=${pillBefore?.x}, after=${pillAfter?.x}`,
    );
    if (width === 1184) {
      await mcpDrawer.getByRole("button", { name: "JSON schema", exact: true }).click();
      await settleAnimations();
      await page.evaluate(() => { document.documentElement.dataset.theme = "dark"; });
      await settleAnimations();
      await page.screenshot({ path: join(tmpdir(), `plugins-mcp-drawer-${width}.png`) });
      // Also test Edit MCP modal with Advanced expanded (transport-aware stdio label omits "and network")
      await mcpDrawer.getByRole("button", { name: "Edit", exact: true }).click();
      const editMcpDialog = page.getByRole("dialog", { name: "Edit local_vault" });
      await editMcpDialog.getByText("Advanced (timeout and tool loading)").click();
      await page.waitForTimeout(260);
      await settleAnimations();
      await page.screenshot({ path: join(tmpdir(), `plugins-edit-mcp-${width}.png`) });
      await editMcpDialog.getByRole("button", { name: "Cancel", exact: true }).click();
      await editMcpDialog.waitFor({ state: "detached" });
      await page.evaluate(() => { document.documentElement.dataset.theme = "light"; });
    }
    await mcpDrawer.getByRole("button", { name: "Close MCP server details" }).click();
    await mcpDrawer.waitFor({ state: "detached" });

    // Open Add MCP server modal and test transport-aware Advanced label + Visual <-> Raw JSON round-trip + clean Scope segment
    await topbar.getByRole("button", { name: "Add", exact: true }).click();
    const mcpModal = page.getByRole("dialog");
    const mcpScopeWs = mcpModal.getByRole("button", { name: "Workspace", exact: true });
    await mcpScopeWs.waitFor();
    assert(await mcpScopeWs.evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth + 1));
    await mcpModal.getByText("Advanced (timeout and tool loading)").waitFor();
    await mcpModal.getByRole("button", { name: /Remote HTTP/ }).click();
    await mcpModal.getByText("Advanced (timeout, tool loading, and network)").waitFor();
    await mcpModal.getByRole("button", { name: /Local command \(stdio\)/ }).click();
    await mcpModal.getByText("Advanced (timeout and tool loading)").waitFor();
    await mcpModal.getByText("Add variable", { exact: true }).click();
    const key = mcpModal.getByLabel("Environment variables key");
    await key.pressSequentially("REGION");
    assert.equal(await key.inputValue(), "REGION");
    await mcpModal.getByLabel("Environment variables value").pressSequentially("west");
    await mcpModal.getByLabel("Arguments", { exact: true }).fill("with spaces");
    await mcpModal.getByText("Raw JSON", { exact: true }).click();
    const json = mcpModal.getByLabel("MCP server JSON configuration");
    const config = JSON.parse(await json.inputValue());
    assert.deepEqual(config.args, ["with spaces"]);
    assert.equal(config.env.REGION, "west");
    const updated = { ...config, args: ["", " padded "], disabled: true, tools: { list: { eager: false } } };
    await json.fill(JSON.stringify(updated));
    await mcpModal.getByText("Visual form", { exact: true }).click();
    await mcpModal.getByText("Raw JSON", { exact: true }).click();
    assert.deepEqual(JSON.parse(await json.inputValue()), updated);
    await mcpModal.getByRole("button", { name: "Cancel", exact: true }).click();

    assert.deepEqual(errors, []);
    await page.close();
    console.log(`PASS plugin inventory redesign at ${width}px (Plugins, MCP, Skills, drawers & modals)`);
  }
} finally {
  await browser.close();
  server.stop(true);
}
