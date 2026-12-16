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
    const builtin = page.locator('[data-skills-section="builtin"]');
    await builtin.waitFor();
    assert.equal(await builtin.locator('[role="switch"], [aria-label^="Edit"]').count(), 0);
    assert.equal(await builtin.getByText("Delete").count(), 0);
    assert.equal(await builtin.getByText("Duplicate").count(), 1);
    assert.equal(await page.getByRole("alert").count(), 1);
    const alpha = page.locator('[data-plugin-skill-group="alpha"]');
    const beta = page.locator('[data-plugin-skill-group="beta"]');
    for (const theme of ["dark", "light"]) {
      await page.evaluate((t: string) => { document.documentElement.dataset.theme = t; }, theme);
      await page.evaluate(async () => {
        await new Promise<void>((done) => requestAnimationFrame(() => done()));
        await Promise.allSettled(document.getAnimations().filter((a) => a instanceof CSSTransition).map((a) => a.finished));
      });
      await page.screenshot({ path: join(tmpdir(), `plugins-${width}-${theme}.png`) });
      assert(await page.locator(".rc-inventory").evaluate((el: HTMLElement) => el.scrollWidth <= el.clientWidth));
      assert(await page.locator(".rc-inventory-row").evaluateAll((rows: HTMLElement[]) =>
        rows.length > 0 && rows.every((el) => el.scrollWidth <= el.clientWidth + 1)));
    }
    const search = page.locator(".rc-inventory-search input");
    await search.fill("alpha");
    assert.equal(await beta.count(), 0);
    await search.press("Escape");
    assert.equal(await search.inputValue(), "");
    await beta.getByText("Enable plugin").click();
    await beta.getByText("Disable all").click();
    await beta.getByText("0 of 2 active").waitFor();
    await beta.getByText("Enable all").click();
    await beta.getByText("2 of 2 active").waitFor();
    await alpha.getByRole("switch").first().click();
    await alpha.getByText("1 of 2 active").waitFor();
    await alpha.getByRole("button", { name: "Open plugin Alpha Tools" }).click();
    const drawer = page.getByRole("dialog");
    await drawer.getByText("Clear", { exact: true }).click();
    const replacement = drawer.getByLabel("Workspace name", { exact: true });
    await replacement.pressSequentially("sample");
    assert.equal(await replacement.inputValue(), "sample");
    await drawer.getByText("Cancel", { exact: true }).click();
    await drawer.getByRole("tab", { name: "Skills (2)" }).click();
    const off = drawer.locator('[aria-label^="Toggle plugin skill"][aria-checked="false"]');
    await off.click();
    await drawer.getByRole("button", { name: /^Inspect skill / }).first().click();
    await drawer.getByRole("button", { name: "Back to Alpha Tools" }).click();
    await drawer.getByRole("tab", { name: "Skills (2)", selected: true }).waitFor();
    await drawer.getByRole("button", { name: "Close plugin details" }).click();
    await alpha.getByText("2 of 2 active").waitFor();
    await page.getByRole("button", { name: "Create skill", exact: true }).first().click();
    await page.getByRole("button", { name: "Browse skill icons" }).click();
    const icons = page.getByLabel("Search bundled skill icons");
    await icons.fill("rocket");
    await icons.press("ArrowDown");
    await page.keyboard.press("Enter");
    assert.equal(await page.getByLabel("Custom icon identifier").inputValue(), "lucide:rocket");
    await page.getByText("Add MCP server", { exact: true }).click();
    await page.getByText("Add variable", { exact: true }).click();
    const key = page.getByLabel("Environment variables key");
    await key.pressSequentially("REGION");
    assert.equal(await key.inputValue(), "REGION");
    await page.getByLabel("Environment variables value").pressSequentially("west");
    await page.getByLabel("Arguments", { exact: true }).fill("with spaces");
    await page.getByText("Raw JSON", { exact: true }).click();
    const config = JSON.parse(await page.getByLabel("MCP server JSON configuration").inputValue());
    assert.deepEqual(config.args, ["with spaces"]);
    assert.equal(config.env.REGION, "west");
    const json = page.getByLabel("MCP server JSON configuration");
    const updated = { ...config, args: ["", " padded "], disabled: true, tools: { list: { eager: false } } };
    await json.fill(JSON.stringify(updated));
    await page.getByText("Visual form", { exact: true }).click();
    await page.getByText("Raw JSON", { exact: true }).click();
    assert.deepEqual(JSON.parse(await json.inputValue()), updated);
    assert.deepEqual(errors, []);
    await page.close();
    console.log(`PASS plugin inventory at ${width}px, both themes, group controls, drawer sync and keyboard selection`);
  }
} finally {
  await browser.close();
  server.stop(true);
}
