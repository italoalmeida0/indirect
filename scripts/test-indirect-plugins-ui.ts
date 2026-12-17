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

    // 1. Header bar invariants: 3 tabs (Plugins, MCP, Skills), NO Back to chat, NO + Add tab
    const topbar = page.locator(".rc-inventory-topbar");
    await topbar.waitFor();
    assert.equal(await topbar.getByRole("tab").count(), 3);
    assert.equal(await page.getByText("Back to chat").count(), 0);
    assert.equal(await topbar.getByRole("tab", { name: /^Add/ }).count(), 0);
    assert.equal(await topbar.getByRole("tab", { name: /MCP servers/ }).count(), 0);

    // 2. Skills tab: Built-in immutability, inline broken file inside Custom, plugin skill groups
    const builtin = page.locator('[data-skills-section="builtin"]');
    await builtin.waitFor();
    assert.equal(await builtin.locator('[role="switch"], [aria-label^="Edit"]').count(), 0);
    assert.equal(await builtin.getByText("Delete").count(), 0);
    assert.equal(await builtin.getByText("Duplicate").count(), 1);
    const customSection = page.locator('[data-skills-section="custom"]');
    const brokenRow = customSection.locator('[data-skill-file-error="broken"]');
    await brokenRow.waitFor();
    assert(await brokenRow.innerText().then((t: string) => t.includes("Line 5:1 · unexpected token in expression")));
    const alpha = page.locator('[data-plugin-skill-group="alpha"]');
    const beta = page.locator('[data-plugin-skill-group="beta"]');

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

    // Plugin group batch toggle & individual toggle
    await beta.getByText("Enable plugin").click();
    await beta.getByText("Disable all").click();
    await beta.getByText("0/2 active").waitFor();
    await beta.getByText("Enable all").click();
    await beta.getByText("2/2 active").waitFor();
    await alpha.getByRole("switch").first().click();
    await alpha.getByText("1/2 active").waitFor();

    const settleAnimations = async () => {
      await page.evaluate(async () => {
        await new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done())));
        await Promise.allSettled(document.getAnimations().map((a) => a.finished));
      });
    };

    // Plugin detail drawer: configured variables hide disabled Save button, Replace reveals Save, tabs sync
    await alpha.getByRole("button", { name: "Open plugin Alpha Tools" }).click();
    const drawer = page.getByRole("dialog");
    await drawer.getByText("Workspace name").waitFor();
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
    await alpha.getByText("2/2 active").waitFor();

    // 3. New skill modal via header CTA + icon picker keyboard selection
    await topbar.getByRole("button", { name: "New skill", exact: true }).click();
    const skillModal = page.getByRole("dialog");
    await skillModal.getByRole("button", { name: "Browse skill icons" }).click();
    const icons = skillModal.getByLabel("Search bundled skill icons");
    await icons.fill("rocket");
    await icons.press("ArrowDown");
    await page.keyboard.press("Enter");
    assert.equal(await skillModal.getByLabel("Custom icon identifier").inputValue(), "lucide:rocket");
    await skillModal.getByRole("button", { name: "Cancel", exact: true }).click();
    await skillModal.waitFor({ state: "detached" });

    // 4. Plugins tab: unified list rows + InstallPluginModal
    await topbar.getByRole("tab", { name: /^Plugins/ }).click();
    await page.locator('[data-plugin-card="alpha"]').waitFor();
    await settleAnimations();
    await page.screenshot({ path: join(tmpdir(), `plugins-list-${width}.png`) });
    await topbar.getByRole("button", { name: "Install", exact: true }).click();
    const installModal = page.getByRole("dialog");
    await installModal.getByLabel("Folder path").waitFor();
    await settleAnimations();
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

    // Open MCP detail drawer: no raw path in header, expanded tool does NOT duplicate description
    await vaultRow.getByRole("button", { name: "local_vault", exact: true }).click();
    const mcpDrawer = page.getByRole("dialog");
    assert(!(await mcpDrawer.locator(".rc-inspector-heading").innerText()).includes("AppData\\Local\\Temp"));
    await mcpDrawer.getByRole("button", { name: "Inspect schema for read_secret" }).click();
    assert.equal(await mcpDrawer.getByText("Fetch a named secret entry from the local vault.").count(), 1);
    await settleAnimations();
    if (width === 1184) await page.screenshot({ path: join(tmpdir(), `plugins-mcp-drawer-${width}.png`) });
    await mcpDrawer.getByRole("button", { name: "Close MCP server details" }).click();
    await mcpDrawer.waitFor({ state: "detached" });

    // Open Add MCP server modal and test Visual <-> Raw JSON round-trip
    await topbar.getByRole("button", { name: "Add", exact: true }).click();
    const mcpModal = page.getByRole("dialog");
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
