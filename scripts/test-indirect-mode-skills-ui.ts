// Browser check for the frontend-owned mode/skill selection and the
// Projects|Talk sidebar: the 4 mode skills render from the temporary cache
// until the daemon's official list arrives, exactly one is the mandatory
// primary, the wire carries the derived (draft) or locked (existing
// session) mode + active-only skills with usable only when it differs
// from the original, approvalMode:"yolo" on the primary hides the ASK/YOLO
// selector, talk drafts hide the project picker, an existing session's
// mode can never be switched from the picker, and talk conversations live
// in their own persisted sidebar view. Drives the REAL components via
// clicks, like a user. Run:
//   PLAYWRIGHT_MODULE=… CHROMIUM_PATH=… bun scripts/test-indirect-mode-skills-ui.ts
import assert from "node:assert/strict";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { serveInventoryFixture } from "./indirect-inventory-fixture";
const { chromium } = await import(process.env.PLAYWRIGHT_MODULE || "playwright");
const server = await serveInventoryFixture("mode-skills");
const browser = await chromium.launch({ executablePath: process.env.CHROMIUM_PATH, headless: true });
try {
  const page = await browser.newPage({ viewport: { width: 1200, height: 800 } });
  const errors: string[] = [];
  page.on("pageerror", (e: Error) => errors.push(String(e)));
  await page.goto(server.url.toString());
  await page.waitForFunction(() => (window as any).modeSkillsUI?.options);
  const ev = (fn: string) => page.evaluate(new Function(`return (${fn})((window).modeSkillsUI)`) as any);
  const radios = () => page.locator('[role="menuitemradio"]').evaluateAll((els: any[]) => els.map((e) => e.textContent));
  const openModeMenu = async () => {
    const btn = page.getByRole("button", { name: "Agent mode and skills" });
    if ((await btn.getAttribute("aria-expanded")) !== "true") await btn.click();
    await page.waitForSelector('[role="dialog"][aria-label="Mode & skills"]');
  };
  /** Closes the menu deterministically. Escape only reaches the composer's
   * handler while focus is inside it, and after a click on a skill row it is
   * not, so the draft would silently stay uncommitted. */
  const closeModeMenu = async () => {
    const btn = page.getByRole("button", { name: "Agent mode and skills" });
    if ((await btn.getAttribute("aria-expanded")) === "true") await btn.click();
    await page.waitForSelector('[role="dialog"][aria-label="Mode & skills"]', { state: "detached" });
  };

  // --- Phase A: pre-load shows neutral placeholder (zero hardcoded base-skill cache),
  // then daemon skills hydrate with `base: true` + `order` + `icon`. ---
  await openModeMenu();
  assert.equal((await radios()).length, 0, "before daemon skills hydrate, no hardcoded base skills should render");
  await ev(`a => { a.setOfficial({
    build: { name: "build", description: "Implement and validate changes", body: "", enabled: true, base: true, order: 10, icon: "iconoven:hammer", usable: "deny", mode: "agentic" },
    plan: { name: "plan", description: "Explore and plan without editing files", body: "", enabled: true, base: true, order: 20, icon: "iconoven:list-checks", usable: "deny", mode: "agentic" },
    learning: { name: "learning", description: "Learn through hints and guiding questions", body: "", enabled: true, base: true, order: 30, icon: "iconoven:graduation-cap", usable: "deny", mode: "agentic" },
    talk: { name: "talk", description: "Conversational agent with web research, no workspace access", body: "", enabled: true, base: true, order: 40, icon: "iconoven:messages", usable: "deny", mode: "talk", approvalMode: "yolo" },
  }); a.setLoaded(true); a.options.ensureSelection(); }`);
  assert.equal(await ev(`a => a.options.selectedSkills().join(",")`), "build", "draft must default to the first ordered base skill");
  assert.equal(await ev(`a => a.options.pendingMode()`), "agentic");
  assert.equal((await radios()).length, 4, "loaded daemon catalog must show all 4 base skills");
  assert.equal(await page.locator('[role="dialog"][aria-label="Mode & skills"]').getByRole("button", { name: "Done", exact: true }).count(), 0, "popover must not render a noisy Done button");
  assert.equal(await page.locator('[role="dialog"][aria-label="Mode & skills"] .ui-segmented.rc-mode-segmented').count(), 1, "2-4 base skills must render inside the gliding ui-segmented bar");
  assert.equal(await page.locator("[data-base-skill-grid]").count(), 0, "2-4 base skills must not render the 5+ grid");
  assert.equal(await page.locator("[data-draft-project]").count(), 1, "project picker must show for an agentic draft");
  assert.equal(await page.getByRole("button", { name: "Agent permissions" }).count(), 1, "ask/yolo selector must be visible for a non-yolo primary");
  await page.screenshot({ path: join(tmpdir(), "mode-skills-loaded.png") });

  // 5+ base skills adapt cleanly into the sculpted 2-column grid with zero repeated
  // "Agentic" subtext, zero "Talk / Talk" duplication, a subtle Conversation divider,
  // a single fixed-height 2-line caption slot at the bottom (0px layout shift on hover!),
  // squircle medallions without double-checkbox collision, clean plugin display names,
  // and right-aligned policy rail.
  await ev(`a => { a.setOfficial({
    build: { name: "build", description: "Implement and validate changes", body: "", enabled: true, base: true, order: 10, icon: "iconoven:hammer", usable: "deny", mode: "agentic" },
    plan: { name: "plan", description: "Explore and plan without editing files", body: "", enabled: true, base: true, order: 20, icon: "iconoven:list-checks", usable: "deny", mode: "agentic" },
    learning: { name: "learning", description: "Learn through hints and guiding questions", body: "", enabled: true, base: true, order: 30, icon: "iconoven:graduation-cap", usable: "deny", mode: "agentic" },
    swarm: { name: "swarm", description: "Orchestrate specialized parallel workers on a shared board and isolated worktrees with full multi-agent oversight and replayable coordination logs.", body: "", enabled: true, base: true, order: 35, icon: "iconoven:network", usable: "deny", mode: "agentic" },
    talk: { name: "talk", description: "Conversational agent with web research", body: "", enabled: true, base: true, order: 40, icon: "iconoven:messages", usable: "deny", mode: "talk", approvalMode: "yolo" },
    architect: { name: "architect", displayName: "Release Shipper", description: "Cut verified releases with zero-regression build and QA gates.", body: "", enabled: true, base: true, icon: "iconoven:rocket", usable: "deny", mode: "agentic" },
    reviewer: { name: "reviewer", displayName: "Code Reviewer", description: "Read-only pull request audit", body: "", enabled: true, base: true, icon: "iconoven:git-pull-request", usable: "deny", mode: "agentic" },
    subagents: { name: "subagents", displayName: "Subagents", description: "Delegate parallel or isolated work to child subagents.", body: "", enabled: true, icon: "iconoven:git-fork", usable: "yolo", mode: "agentic" },
    "alpha-tools:generative_ui": { name: "alpha-tools:generative_ui", displayName: "Generative UI", description: "Interactive visual widgets and rich diagrams rendered inline for clear answers.", body: "", enabled: true, icon: "iconoven:building-blocks", usable: "ask", pluginName: "alpha-tools", pluginDisplayName: "Alpha Tools" },
    "alpha-tools:alpha_search": { name: "alpha-tools:alpha_search", displayName: "Alpha Search", description: "Search workspace references and release metadata quickly.", body: "", enabled: true, icon: "iconoven:search", usable: "yolo", pluginName: "alpha-tools" },
    manual_helper: { name: "manual_helper", displayName: "Manual Helper", description: "Manual helper skill active only when selected.", body: "", enabled: true, icon: "iconoven:wrench", usable: "deny" },
  }); }`);
  assert.equal(await page.locator("[data-base-skill-grid]").count(), 1, "5+ base skills must switch to the adaptive 2-column radio grid");
  assert.equal((await radios()).length, 7, "all 7 base skills (including Swarm & custom) must render");
  const gridAudit = await page.locator("[data-base-skill-grid]").evaluate((el: HTMLElement) => {
    const visibleTileTexts = Array.from(el.querySelectorAll<HTMLElement>('[role="menuitemradio"]')).map((btn) =>
      Array.from(btn.querySelectorAll("span"))
        .filter((s) => !s.classList.contains("sr-only"))
        .map((s) => (s.textContent ?? "").trim())
        .filter(Boolean)
        .join(" | "),
    );
    return {
      text: el.textContent ?? "",
      visibleTileTexts,
    };
  });
  assert(gridAudit.text.includes("Conversation"), "mixed 5+ draft grid must separate talk modes under Conversation divider");
  assert(gridAudit.visibleTileTexts.every((t) => !t.includes("Agentic")), `grid tiles must not repeat "Agentic", got ${JSON.stringify(gridAudit.visibleTileTexts)}`);
  assert(gridAudit.visibleTileTexts.every((t) => !/\bTalk\b.*\bTalk\b/.test(t)), `Talk tile must never duplicate "Talk / Talk", got ${JSON.stringify(gridAudit.visibleTileTexts)}`);

  // Select Release Shipper and verify the single fixed-height 2-line caption slot
  // sits permanently below the Talk group (0px layout shift on hover across all modes!).
  await page.locator("[data-base-skill-grid]").getByRole("menuitemradio").filter({ hasText: "Release Shipper" }).click();
  const agenticCaptionAudit = await page.evaluate(() => {
    const caption = document.querySelector<HTMLElement>("[data-mode-caption]");
    const divider = document.querySelector<HTMLElement>("[data-conversation-divider]");
    const agenticGroup = document.querySelector<HTMLElement>('[data-mode-group="agentic"]');
    const agenticTiles = Array.from(document.querySelectorAll<HTMLElement>('[data-mode-group="agentic"] [role="menuitemradio"]'));
    const talkGroup = document.querySelector<HTMLElement>('[data-mode-group="talk"]');
    const talkTiles = Array.from(document.querySelectorAll<HTMLElement>('[data-mode-group="talk"] [role="menuitemradio"]'));
    const tiles = [...agenticTiles, ...talkTiles];
    const agenticWidths = agenticTiles.map((el) => Math.round(el.getBoundingClientRect().width * 10) / 10);
    const agenticGroupWidth = agenticGroup ? Math.round(agenticGroup.getBoundingClientRect().width * 10) / 10 : 0;
    const pairedWidths = agenticWidths.length % 2 === 1 ? agenticWidths.slice(0, -1) : agenticWidths;
    const oddTailWidth = agenticWidths.length % 2 === 1 ? (agenticWidths[agenticWidths.length - 1] ?? 0) : 0;
    const talkWidth = talkTiles[0] ? Math.round(talkTiles[0].getBoundingClientRect().width * 10) / 10 : 0;
    const talkGroupWidth = talkGroup ? Math.round(talkGroup.getBoundingClientRect().width * 10) / 10 : 0;
    const inactiveStyles = tiles
      .filter((el) => el.getAttribute("aria-checked") !== "true")
      .map((el) => {
        const cs = getComputedStyle(el);
        return { bw: parseFloat(cs.borderTopWidth), bg: cs.backgroundColor };
      });
    if (!caption || !divider || !talkGroup) return null;
    const cs = getComputedStyle(caption);
    return {
      forAttr: caption.getAttribute("data-mode-caption-for"),
      groupAttr: caption.getAttribute("data-mode-caption-group"),
      text: (caption.textContent ?? "").trim(),
      borderTopWidth: parseFloat(cs.borderTopWidth),
      bg: cs.backgroundColor,
      captionTop: caption.getBoundingClientRect().top,
      talkBottom: talkGroup.getBoundingClientRect().bottom,
      agenticWidths,
      agenticGroupWidth,
      maxPairedWidthDiff: Math.max(...pairedWidths) - Math.min(...pairedWidths),
      oddTailWidth,
      talkWidth,
      talkGroupWidth,
      inactiveStyles,
    };
  });
  assert(agenticCaptionAudit, "must locate borderless fixed-height mode caption and Conversation divider");
  assert.equal(agenticCaptionAudit.forAttr, "architect", `live caption must attribute active mode, got ${agenticCaptionAudit.forAttr}`);
  assert.equal(agenticCaptionAudit.groupAttr, "agentic", `active workspace mode caption must belong to agentic group, got ${agenticCaptionAudit.groupAttr}`);
  assert(
    agenticCaptionAudit.text.includes("Release Shipper") && agenticCaptionAudit.text.includes("Cut verified releases"),
    `live caption must include active mode name + description, got ${JSON.stringify(agenticCaptionAudit.text)}`,
  );
  assert.equal(agenticCaptionAudit.borderTopWidth, 0, "mode whisper caption must be borderless (no card box)");
  assert.equal(agenticCaptionAudit.bg, "rgba(0, 0, 0, 0)", "mode whisper caption must have transparent background");
  assert(
    agenticCaptionAudit.captionTop >= agenticCaptionAudit.talkBottom - 1,
    `fixed-height mode caption must render permanently BELOW Talk group, got ${JSON.stringify(agenticCaptionAudit)}`,
  );
  assert(
    agenticCaptionAudit.maxPairedWidthDiff <= 1.5,
    `paired 2-col agentic mode tiles must share uniform 1-col width, got ${JSON.stringify(agenticCaptionAudit.agenticWidths)}`,
  );
  assert(
    Math.abs(agenticCaptionAudit.talkWidth - agenticCaptionAudit.talkGroupWidth) <= 1.5 &&
      agenticCaptionAudit.talkWidth > (agenticCaptionAudit.agenticWidths[0] ?? 0) * 1.5,
    `lone Talk tile under Conversation must span full width, got talk=${agenticCaptionAudit.talkWidth} group=${agenticCaptionAudit.talkGroupWidth} agentic=${agenticCaptionAudit.agenticWidths[0]}`,
  );
  assert(
    agenticCaptionAudit.inactiveStyles.every((s) => s.bw >= 1 && s.bg !== "rgba(0, 0, 0, 0)"),
    `inactive mode tiles must have uniform subtle surface framing, got ${JSON.stringify(agenticCaptionAudit.inactiveStyles)}`,
  );
  // Check an add-on skill so active Raycast row state is exercised & captured visually.
  await page.getByRole("menuitemcheckbox").filter({ hasText: "Generative UI" }).click();
  // Verify clean plugin display names (zero raw "alpha-tools" slug), symmetric · spacing,
  // right-side rounded square multi-select checkboxes, uniform policy pills, 2-line descriptions,
  // and clean footer copy without trailing ellipsis.
  const skillsCraftAudit = await page.evaluate(() => {
    const pop = document.querySelector<HTMLElement>('[data-floatmenu][aria-label="Mode & skills"]');
    if (!pop) return null;
    const pluginLabels = Array.from(pop.querySelectorAll<HTMLElement>("[data-plugin-label]")).map((el) => (el.textContent ?? "").trim());
    const dotSymmetry = Array.from(pop.querySelectorAll<HTMLElement>("[data-plugin-label]")).map((el) => {
      const dot = el.previousElementSibling as HTMLElement | null;
      const title = dot?.previousElementSibling as HTMLElement | null;
      if (!dot || !title) return null;
      const lr = title.getBoundingClientRect();
      const dr = dot.getBoundingClientRect();
      const rr = el.getBoundingClientRect();
      return {
        dotText: (dot.textContent ?? "").trim(),
        ariaHidden: dot.getAttribute("aria-hidden"),
        gapLeft: Math.round((dr.left - lr.right) * 10) / 10,
        gapRight: Math.round((rr.left - dr.right) * 10) / 10,
      };
    });
    const policyItems = Array.from(pop.querySelectorAll<HTMLElement>("[data-policy-rail] > *"));
    const policyMetrics = policyItems.map((el) => {
      const r = el.getBoundingClientRect();
      const cs = getComputedStyle(el);
      return {
        text: (el.textContent ?? "").trim(),
        right: Math.round(r.right * 10) / 10,
        height: Math.round(r.height * 10) / 10,
        bw: parseFloat(cs.borderTopWidth),
        bc: cs.borderTopColor,
        bg: cs.backgroundColor,
      };
    });
    const policyRights = policyMetrics.map((m) => m.right);
    const maxPolicyRightDrift = policyRights.length > 1 ? Math.max(...policyRights) - Math.min(...policyRights) : 0;
    const policyHeights = policyMetrics.map((m) => m.height);
    const maxPolicyHeightDrift = policyHeights.length > 1 ? Math.max(...policyHeights) - Math.min(...policyHeights) : 0;
    const medallions = pop.querySelectorAll(".rc-skill-medallion").length;
    const checks = Array.from(pop.querySelectorAll<HTMLElement>(".rc-skill-check")).map((el) => {
      const row = el.closest(".rc-skill-row")!;
      const medal = row.querySelector<HTMLElement>(".rc-skill-medallion")!;
      return {
        radius: parseFloat(getComputedStyle(el).borderRadius),
        width: Math.round(el.getBoundingClientRect().width),
        height: Math.round(el.getBoundingClientRect().height),
        isRightOfMedallion: el.getBoundingClientRect().left > medal.getBoundingClientRect().right + 40,
      };
    });
    const descs = Array.from(pop.querySelectorAll<HTMLElement>("[data-skill-desc]")).map((el) => {
      const cs = getComputedStyle(el);
      return {
        display: cs.display,
        clamp: cs.webkitLineClamp,
        height: Math.round(el.getBoundingClientRect().height * 10) / 10,
        lineHeight: parseFloat(cs.lineHeight),
      };
    });
    const footerText = (pop.querySelector<HTMLElement>(".rc-mode-picker-footer button")?.textContent ?? "").trim();
    return {
      pluginLabels,
      dotSymmetry,
      policyMetrics,
      policyRights,
      maxPolicyRightDrift,
      maxPolicyHeightDrift,
      medallions,
      checks,
      descs,
      footerText,
    };
  });
  assert(skillsCraftAudit, "skills craft audit must locate open popover");
  assert(
    skillsCraftAudit.descs.length === 4 &&
      skillsCraftAudit.descs.every(
        (d) => d.clamp === "2" && (d.display === "-webkit-box" || d.display === "flow-root") && d.height <= d.lineHeight * 2.25,
      ),
    `add-on skill descriptions must clamp cleanly to <= 2 lines, got ${JSON.stringify(skillsCraftAudit.descs)}`,
  );
  assert(
    skillsCraftAudit.pluginLabels.length === 2 &&
      skillsCraftAudit.pluginLabels.every((t) => t === "Alpha Tools"),
    `plugin labels must show exact human display name "Alpha Tools" (no leading dot or raw slug), got ${JSON.stringify(skillsCraftAudit.pluginLabels)}`,
  );
  assert(
    skillsCraftAudit.dotSymmetry.every(
      (d) => d && d.dotText === "·" && d.ariaHidden === "true" && Math.abs(d.gapLeft - d.gapRight) <= 1.5,
    ),
    `middle-dot spacing between skill title and plugin name must be symmetric, got ${JSON.stringify(skillsCraftAudit.dotSymmetry)}`,
  );
  assert(
    skillsCraftAudit.maxPolicyRightDrift <= 1.5 && skillsCraftAudit.maxPolicyHeightDrift <= 1,
    `Ask/Auto/Manual right edges and heights must align identically, got ${JSON.stringify(skillsCraftAudit.policyMetrics)}`,
  );
  assert(
    skillsCraftAudit.policyMetrics.every((m) => m.bw >= 1 && m.bc !== "rgba(0, 0, 0, 0)" && m.bg !== "rgba(0, 0, 0, 0)"),
    `read-only Auto/Manual pills must share subtle bordered pill framing with Ask, got ${JSON.stringify(skillsCraftAudit.policyMetrics)}`,
  );
  assert.equal(skillsCraftAudit.medallions, 4, "every add-on skill row must render a squircle medallion");
  assert(
    skillsCraftAudit.checks.every((c) => c.radius >= 4 && c.radius <= 6 && c.width === 16 && c.height === 16 && c.isRightOfMedallion),
    `add-on skill indicators must be 16x16 rounded-[5px] right-side checkboxes (not radio circles), got ${JSON.stringify(skillsCraftAudit.checks)}`,
  );
  assert.equal(skillsCraftAudit.footerText, "Manage skills & plugins", `footer copy must omit trailing ellipsis, got ${JSON.stringify(skillsCraftAudit.footerText)}`);
  await page.mouse.move(10, 10);
  await page.waitForTimeout(180);
  await page.screenshot({ path: join(tmpdir(), "mode-skills-grid-6.png") });
  // Also capture light mode visual check (after color transitions settle), then restore dark mode.
  await page.evaluate(() => { document.documentElement.dataset.theme = "light"; });
  await page.waitForTimeout(260);
  await page.screenshot({ path: join(tmpdir(), "mode-skills-grid-6-light.png") });
  await page.evaluate(() => { document.documentElement.dataset.theme = "dark"; });
  await page.waitForTimeout(260);
  // Hovering across Build, Plan, Learning, Swarm (3+ line description), and Talk must cause
  // 0px layout shift across every mode tile, the Conversation divider, the caption box, and
  // the Skills section, and must never trigger a scrollbar while caption text updates live.
  const readHoverSnapshot = () =>
    page.evaluate(() => {
      const gridScroll = document.querySelector<HTMLElement>("[data-base-skill-grid]")?.parentElement;
      const divider = document.querySelector<HTMLElement>("[data-conversation-divider]");
      const caption = document.querySelector<HTMLElement>("[data-mode-caption]");
      const talkTile = document.querySelector<HTMLElement>('[data-mode-group="talk"] [role="menuitemradio"]');
      const firstTile = document.querySelector<HTMLElement>('[data-mode-group="agentic"] [role="menuitemradio"]');
      const skillsHeading = document.querySelector<HTMLElement>('[role="group"][aria-label="Additional skills"]');
      if (!gridScroll || !divider || !caption || !talkTile || !firstTile || !skillsHeading) return null;
      return {
        firstTileTop: firstTile.getBoundingClientRect().top,
        dividerTop: divider.getBoundingClientRect().top,
        talkTop: talkTile.getBoundingClientRect().top,
        captionTop: caption.getBoundingClientRect().top,
        captionHeight: caption.getBoundingClientRect().height,
        skillsTop: skillsHeading.getBoundingClientRect().top,
        forAttr: caption.getAttribute("data-mode-caption-for"),
        groupAttr: caption.getAttribute("data-mode-caption-group"),
        captionText: (caption.textContent ?? "").trim(),
        gridHasScroll: gridScroll.scrollHeight > gridScroll.clientHeight + 1,
      };
    });
  const beforeHover = await readHoverSnapshot();
  assert(beforeHover, "must capture baseline geometry before mode hover sweep");
  for (const modeCheck of [
    { label: /^Build/, name: "build", group: "agentic", snippet: "Implement and validate" },
    { label: /^Plan/, name: "plan", group: "agentic", snippet: "Explore and plan" },
    { label: /^Learning/, name: "learning", group: "agentic", snippet: "Learn through hints" },
    { label: /^Swarm/, name: "swarm", group: "agentic", snippet: "Orchestrate specialized" },
    { label: /^Talk/, name: "talk", group: "talk", snippet: "Conversational agent" },
  ]) {
    await page.locator("[data-base-skill-grid]").getByRole("menuitemradio").filter({ hasText: modeCheck.label }).hover();
    const afterHover = await readHoverSnapshot();
    assert(afterHover, `must read hover snapshot for ${modeCheck.name}`);
    assert.equal(afterHover.forAttr, modeCheck.name);
    assert.equal(afterHover.groupAttr, modeCheck.group);
    assert(
      afterHover.captionText.includes(modeCheck.snippet),
      `caption must update live for ${modeCheck.name}, got ${JSON.stringify(afterHover.captionText)}`,
    );
    assert(
      Math.abs(beforeHover.firstTileTop - afterHover.firstTileTop) < 0.5 &&
        Math.abs(beforeHover.dividerTop - afterHover.dividerTop) < 0.5 &&
        Math.abs(beforeHover.talkTop - afterHover.talkTop) < 0.5 &&
        Math.abs(beforeHover.captionTop - afterHover.captionTop) < 0.5 &&
        Math.abs(beforeHover.captionHeight - afterHover.captionHeight) < 0.5 &&
        Math.abs(beforeHover.skillsTop - afterHover.skillsTop) < 0.5,
      `0px layout shift violated on hover(${modeCheck.name}): before=${JSON.stringify(beforeHover)} after=${JSON.stringify(afterHover)}`,
    );
    assert.equal(afterHover.gridHasScroll, false, `hovering ${modeCheck.name} must never spawn a scrollbar`);
  }
  await page.mouse.move(10, 10);
  assert.equal(await page.locator("[data-mode-caption]").getAttribute("data-mode-caption-for"), "architect");
  assert.equal(await page.locator("[data-mode-caption]").getAttribute("data-mode-caption-group"), "agentic");

  // Switching to Swarm base mode hides the incompatible Subagents add-on and drops it from selection.
  await page.getByRole("menuitemcheckbox").filter({ hasText: "Subagents" }).click();
  await page.locator("[data-base-skill-grid]").getByRole("menuitemradio").filter({ hasText: /^Swarm/ }).click();
  assert.equal(
    await page.getByRole("menuitemcheckbox").filter({ hasText: "Subagents" }).count(),
    0,
    "Subagents add-on must be hidden under Swarm base mode",
  );
  assert(
    !(await ev(`a => a.options.selectedSkills()`)).includes("subagents"),
    "switching to Swarm must drop subagents from selectedSkills",
  );
  // Uncheck Generative UI and switch back to Build so later phases start from clean Build draft.
  await page.getByRole("menuitemcheckbox").filter({ hasText: "Generative UI" }).click();
  await page.locator("[data-base-skill-grid]").getByRole("menuitemradio").filter({ hasText: /^Build/ }).click();

  // Sticky footer must remain visible with zero clipping at rest (6+ modes) AND under forced short scroll.
  const footerRest = await page.evaluate(() => {
    const pop = document.querySelector<HTMLElement>('[data-floatmenu][aria-label="Mode & skills"]');
    const footer = pop?.querySelector<HTMLElement>(".rc-mode-picker-footer");
    if (!pop || !footer) return null;
    const pr = pop.getBoundingClientRect();
    const fr = footer.getBoundingClientRect();
    return {
      popBottom: pr.bottom,
      footerTop: fr.top,
      footerBottom: fr.bottom,
      footerHeight: fr.height,
      horizOverflow: pop.scrollWidth - pop.clientWidth,
    };
  });
  assert(footerRest && footerRest.footerHeight >= 28 && footerRest.footerBottom <= footerRest.popBottom + 1, `sticky footer clipped at rest: ${JSON.stringify(footerRest)}`);
  assert(footerRest.horizOverflow <= 1, `popover must not overflow horizontally: ${JSON.stringify(footerRest)}`);
  const footerShort = await page.evaluate(() => {
    const pop = document.querySelector<HTMLElement>('[data-floatmenu][aria-label="Mode & skills"]');
    const footer = pop?.querySelector<HTMLElement>(".rc-mode-picker-footer");
    if (!pop || !footer) return null;
    const prevMax = pop.style.maxHeight;
    pop.style.maxHeight = "220px";
    pop.scrollTop = 60;
    const pr = pop.getBoundingClientRect();
    const fr = footer.getBoundingClientRect();
    pop.style.maxHeight = prevMax;
    pop.scrollTop = 0;
    return {
      popBottom: pr.bottom,
      footerTop: fr.top,
      footerBottom: fr.bottom,
      footerHeight: fr.height,
    };
  });
  assert(footerShort && footerShort.footerHeight >= 28 && footerShort.footerBottom <= footerShort.popBottom + 1 && footerShort.footerTop >= footerShort.popBottom - footerShort.footerHeight - 2, `sticky footer clipped under forced short scroll: ${JSON.stringify(footerShort)}`);

  await page.setViewportSize({ width: 390, height: 844 });
  await ev(`a => { a.setMobile(true); a.setSidebarOpen(false); }`);
  await page.waitForTimeout(260);
  await page.evaluate(() => new Promise<void>((done) => requestAnimationFrame(() => requestAnimationFrame(() => done()))));
  const grid = page.locator("[data-base-skill-grid]");
  const release = grid.getByRole("menuitemradio").filter({ hasText: "Release Shipper" });
  await release.focus();
  assert(await release.evaluate((el: HTMLElement) => Array.from(el.querySelectorAll("span")).every(
    (span) => span.classList.contains("sr-only") || span.scrollWidth <= span.clientWidth + 1,
  )), "draft title and mode must fit without clipping");
  await page.keyboard.press("ArrowUp");
  assert(await grid.locator('[role="menuitemradio"]:focus').count(), "arrow navigation stays inside the grid");
  await page.screenshot({ path: join(tmpdir(), "mode-skills-mobile.png") });

  // Mobile 390px composer trigger row alignment, compact mode trigger pill + micro chevron, & zero overlap check.
  await closeModeMenu();
  await page.mouse.move(10, 10);
  await page.waitForTimeout(220);
  await page.screenshot({ path: join(tmpdir(), "mode-skills-mobile-toolbar.png") });
  const mobileBar = await page.evaluate(() => {
    const modeBtn = document.querySelector<HTMLElement>('button[aria-label^="Agent mode and skills"]');
    const chevronSvg = modeBtn?.querySelector<SVGElement>(".rc-mode-trigger-chevron svg");
    const modeCs = modeBtn ? getComputedStyle(modeBtn) : null;
    const items = [
      document.querySelector<HTMLElement>(".rc-composer-add"),
      modeBtn,
      document.querySelector<HTMLElement>("button[data-access-mode]"),
      document.querySelector<HTMLElement>("button.rc-composer-model"),
      document.querySelector<HTMLElement>(".rc-composer-send"),
    ].filter(Boolean) as HTMLElement[];
    const rects = items.map((el) => {
      const r = el.getBoundingClientRect();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom, centerY: r.top + r.height / 2, width: r.width, height: r.height };
    });
    let overlap = false;
    for (let i = 1; i < rects.length; i++) {
      if (rects[i]!.left < rects[i - 1]!.right - 0.5) overlap = true;
    }
    const maxDy = rects.reduce((acc, r) => Math.max(acc, Math.abs(r.centerY - rects[0]!.centerY)), 0);
    return {
      count: rects.length,
      overlap,
      maxDy,
      rects,
      modeTrigger: modeBtn
        ? {
            width: Math.round(modeBtn.getBoundingClientRect().width),
            height: Math.round(modeBtn.getBoundingClientRect().height),
            borderWidth: modeCs ? parseFloat(modeCs.borderTopWidth) : 0,
            chevronWidth: chevronSvg ? Math.round(chevronSvg.getBoundingClientRect().width) : 0,
            chevronHeight: chevronSvg ? Math.round(chevronSvg.getBoundingClientRect().height) : 0,
          }
        : null,
    };
  });
  assert.equal(mobileBar.count, 5, `expected 5 mobile composer toolbar triggers, got ${JSON.stringify(mobileBar)}`);
  assert.equal(mobileBar.overlap, false, `mobile composer triggers must not overlap: ${JSON.stringify(mobileBar)}`);
  assert(mobileBar.maxDy <= 2, `mobile composer triggers must align vertically (maxDy=${mobileBar.maxDy}): ${JSON.stringify(mobileBar)}`);
  assert(
    mobileBar.modeTrigger &&
      mobileBar.modeTrigger.chevronWidth >= 9 &&
      mobileBar.modeTrigger.chevronHeight >= 9 &&
      mobileBar.modeTrigger.borderWidth >= 1 &&
      mobileBar.modeTrigger.width >= 34 &&
      mobileBar.modeTrigger.width <= 46,
    `mobile mode trigger must show compact subtle pill with micro chevron (~38px), got ${JSON.stringify(mobileBar.modeTrigger)}`,
  );
  await ev(`a => { a.setMobile(false); a.setSidebarOpen(true); }`);
  await page.setViewportSize({ width: 1200, height: 800 });
  await openModeMenu();
  // Restore 4 base skills for the remaining checks.
  await ev(`a => { a.setOfficial({
    build: { name: "build", description: "Implement and validate changes", body: "", enabled: true, base: true, order: 10, icon: "iconoven:hammer", usable: "deny", mode: "agentic" },
    plan: { name: "plan", description: "Explore and plan without editing files", body: "", enabled: true, base: true, order: 20, icon: "iconoven:list-checks", usable: "deny", mode: "agentic" },
    learning: { name: "learning", description: "Learn through hints and guiding questions", body: "", enabled: true, base: true, order: 30, icon: "iconoven:graduation-cap", usable: "deny", mode: "agentic" },
    talk: { name: "talk", description: "Conversational agent with web research, no workspace access", body: "", enabled: true, base: true, order: 40, icon: "iconoven:messages", usable: "deny", mode: "talk", approvalMode: "yolo" },
  }); }`);

  const fps = await page.evaluate(() => new Promise<number>((resolve) => {
    let n = 0; const start = performance.now();
    const tick = () => { n++; if (performance.now() - start < 1000) requestAnimationFrame(tick); else resolve(n); };
    requestAnimationFrame(tick);
  }));
  console.log(`fps(menu open)=${fps}`);
  assert(fps >= 20, `frame rate too low: ${fps}`);

  // --- Draft Talk: project picker hides, wire would be talk + active-only ---
  await page.getByRole("menuitemradio").filter({ hasText: "Talk" }).click();
  await page.waitForFunction(() => (window as any).modeSkillsUI.options.pendingMode() === "talk");
  assert.equal(await page.locator("[data-draft-project]").count(), 0, "project picker must hide for a talk draft (born in Home)");
  assert.equal(await ev(`a => JSON.stringify(a.options.sessionOptions().skills)`), `[{"name":"talk"}]`);
  await page.getByRole("menuitemradio").filter({ hasText: "Build" }).click();
  await page.waitForFunction(() => (window as any).modeSkillsUI.options.pendingMode() === "agentic");
  assert.equal(await page.locator("[data-draft-project]").count(), 1, "project picker returns for an agentic draft");
  await page.keyboard.press("Escape");

  // --- Sidebar: Projects view excludes talk; Talk view lists only talk ---
  assert.equal(await ev(`a => a.projects.sidebarView()`), "projects");
  assert(await page.getByText("Talk about cats").count() === 0, "talk sessions must not appear in the Projects view");
  await page.getByRole("button", { name: "Talk", exact: true }).click();
  await page.getByText("Talk about cats").waitFor();
  assert(await page.getByText("Talk about rust").count() === 1, "Talk view must list every talk session");
  assert(await page.getByText("Build the thing").count() === 0, "agentic sessions must not appear in the Talk view");
  await page.screenshot({ path: join(tmpdir(), "mode-skills-sidebar-talk.png") });
  // Persistence: reload lands back on Talk.
  await page.reload();
  await page.waitForFunction(() => (window as any).modeSkillsUI?.options);
  assert.equal(await ev(`a => a.projects.sidebarView()`), "talk", "sidebar view must persist across reload (localStorage)");
  await page.getByText("Talk about cats").waitFor();

  // --- Open the talk session: mode is locked to talk in picker and wire ---
  await ev(`a => { a.setOfficial({
    build: { name: "build", description: "Daemon Build desc", body: "", enabled: true, base: true, order: 10, icon: "iconoven:hammer", usable: "deny", mode: "agentic" },
    plan: { name: "plan", description: "p", body: "", enabled: true, base: true, order: 20, icon: "iconoven:list-checks", usable: "never", mode: "agentic" },
    talk: { name: "talk", description: "Daemon Talk desc", body: "", enabled: true, base: true, order: 40, icon: "iconoven:messages", usable: "deny", mode: "talk", approvalMode: "yolo" },
    shared: { name: "shared", description: "Shared skill", body: "", enabled: true, usable: "ask" },
    custom: { name: "custom", description: "Custom skill", body: "", enabled: true, usable: "ask", mode: "agentic" },
    plain: { name: "plain", description: "No usable key", body: "", enabled: true, mode: "agentic" },
  }); a.setLoaded(true); }`);
  await page.getByText("Talk about cats").click();
  await page.waitForFunction(() => !(window as any).modeSkillsUI.draftMode());
  await openModeMenu();
  const talkRadios = await radios();
  assert.equal(talkRadios.length, 0, `locked talk session must render a locked status card instead of mode radios, got ${JSON.stringify(talkRadios)}`);
  const lockedTalkText = (await page.locator('[role="status"][aria-label="Agent mode"]').textContent()) ?? "";
  assert(lockedTalkText.includes("Talk") && lockedTalkText.includes("Locked"), `talk session must show Locked Talk card, got ${JSON.stringify(lockedTalkText)}`);
  assert(lockedTalkText.includes("Daemon Talk desc"), "official description must replace the cache one");
  assert.equal(await page.getByRole("button", { name: "Agent permissions" }).count(), 0, "selector must hide: talk approvalMode is yolo");
  // Unselected mode-pinned agentic skills stay out of the talk picker.
  assert.equal(await page.getByRole("menuitemcheckbox").filter({ hasText: "custom" }).count(), 0, "agentic-pinned skill must be hidden in talk session picker");
  assert.equal(await page.getByRole("menuitemcheckbox").filter({ hasText: "plain" }).count(), 0, "agentic-pinned skill must be hidden in talk session picker");
  // Mode-agnostic additional skills remain available, the wire mode never
  // leaves talk, and usable omitted vs differing rules still apply.
  //
  // The mode menu is a DRAFT editor: opening it snapshots the selection,
  // toggles and badge cycles edit that draft, and applyDraft() persists the
  // diff when it closes. So the selection and the update_skills command land
  // on close, not on each click.
  await page.getByRole("menuitemcheckbox").filter({ hasText: "shared" }).click();
  assert.equal(await ev(`a => a.options.sessionOptions().mode`), "talk", "locked session mode must not follow an additional skill");
  const badge = page.getByRole("button", { name: "Change activation policy for shared" });
  assert.equal((await badge.textContent())?.trim(), "Ask", "no override shows the file original (Ask)");
  await badge.click(); // Ask (original, no override) -> Auto/yolo (differs: sent)
  assert.equal((await badge.textContent())?.trim(), "Auto");
  await closeModeMenu();
  await page.waitForFunction(() => (window as any).modeSkillsUI.options.selectedSkills().includes("shared"));
  const upds = (await ev(`a => JSON.parse(JSON.stringify(a.commands))`)).filter((c: any) => c.type === "update_skills" && c.set.shared);
  assert(upds.length >= 1, `closing the menu must send the skill update, got ${JSON.stringify(upds)}`);
  assert.equal(upds[upds.length - 1].set.shared.active, true);
  assert.equal(upds[upds.length - 1].set.shared.usable, "yolo");
  // Cycling back to the file's original ask must DROP the override instead of
  // pinning it: omitted means inherit. Driven through the hook because the
  // menu is a modal draft editor and re-opening it mid-assertion only tests the
  // shortcut, not the diff rule.
  const backToOriginal = (await ev(`a => { a.options.syncSkills(["talk","shared"], { shared: "ask" }); return JSON.parse(JSON.stringify(a.commands)) }`)).filter((c: any) => c.type === "update_skills" && c.set.shared);
  assert(backToOriginal.length >= 1, "restoring the original usable must still reach the daemon");
  assert(!("usable" in backToOriginal[backToOriginal.length - 1].set.shared), `usable equal to original must be omitted: ${JSON.stringify(backToOriginal[backToOriginal.length - 1])}`);
  assert.equal(await ev(`a => { a.options.syncSkills(["shared"]); return a.options.selectedSkills().join(",") }`), "talk,shared", "mandatory primary in a talk session is talk");
  await page.screenshot({ path: join(tmpdir(), "mode-skills-talk-locked.png") });

  // --- Agentic session: talk is hidden, mode locked to agentic ---
  await page.getByRole("button", { name: "Projects", exact: true }).click();
  if (!(await ev(`a => a.projects.isProjectExpanded({ id: "p1" })`))) {
    await page.getByText("Proj", { exact: true }).click();
  }
  await page.getByText("Build the thing").waitFor();
  await page.getByText("Build the thing").click();
  await page.waitForFunction(() => (window as any).modeSkillsUI.sid() === "agent-1");
  await openModeMenu();
  const agentRadios = await radios();
  assert.equal(agentRadios.length, 0, `locked agentic session (single available mode skill) must render a locked status card, got ${JSON.stringify(agentRadios)}`);
  const lockedAgentText = (await page.locator('[role="status"][aria-label="Agent mode"]').textContent()) ?? "";
  assert(
    lockedAgentText.includes("Build") && lockedAgentText.includes("Locked") && !lockedAgentText.includes("Talk"),
    `agentic session must show Locked Build card and hide talk (and never/absent), got ${JSON.stringify(lockedAgentText)}`,
  );
  // A skill WITHOUT the usable key has deny as its original: locked
  // hidden badge, no usable cycle button (session inherit != file value).
  assert.equal(await page.getByRole("menuitemcheckbox").filter({ hasText: "plain" }).count(), 1, "agentic-pinned plain skill must appear in agentic picker");
  assert.equal(await page.getByRole("button", { name: "Change activation policy for plain" }).count(), 0, "no-usable-key skill must not offer a usable cycle (original = deny)");
  assert.equal(await page.getByRole("button", { name: "Agent permissions" }).count(), 1, "selector returns when the primary is not yolo");
  assert.equal(await ev(`a => a.options.sessionOptions().mode`), "agentic");
  await page.keyboard.press("Escape");

  // --- Draft again, none of the 4 exist: additionals alone decide the mode ---
  await page.getByRole("button", { name: "New conversation", exact: true }).click();
  await ev(`a => a.setOfficial({ custom: { name: "custom", description: "c", body: "", enabled: true, usable: "ask", mode: "agentic" } })`);
  await openModeMenu();
  assert.equal((await radios()).length, 0, "Mode section must disappear when no mode skill exists");
  await page.getByRole("menuitemcheckbox").filter({ hasText: "custom" }).click();
  // Draft editor again: the toggle lands on the selection when the menu closes.
  await closeModeMenu();
  await page.waitForFunction(() => (window as any).modeSkillsUI.options.selectedSkills().join(",") === "custom");
  assert.equal(await ev(`a => a.options.sessionOptions().mode`), "agentic", "mode must come from the first selected (additional) skill");
  await page.screenshot({ path: join(tmpdir(), "mode-skills-none.png") });

  // --- ConfirmButton real-Chromium regression: click idle -> enters "confirm"
  // (must survive synchronous focusout when idle button unmounts), Escape/Cancel/
  // outside-blur cancel cleanly, and clicking confirm fires onConfirm. ---
  const probe = page.locator("[data-confirm-probe] [data-confirm-phase]");
  assert.equal(await probe.getAttribute("data-confirm-phase"), "idle");
  await probe.getByRole("button", { name: "Delete probe" }).click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "confirm");
  // Escape returns to idle
  await page.keyboard.press("Escape");
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "idle");
  // Cancel button returns to idle
  await probe.getByRole("button", { name: "Delete probe" }).click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "confirm");
  await probe.getByRole("button", { name: "Cancel" }).click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "idle");
  // Outside blur returns to idle
  await probe.getByRole("button", { name: "Delete probe" }).click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "confirm");
  await page.locator("#rc-composer").click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "idle");
  // Confirm fires onConfirm
  await probe.getByRole("button", { name: "Delete probe" }).click();
  await page.waitForFunction(() => document.querySelector("[data-confirm-probe] [data-confirm-phase]")?.getAttribute("data-confirm-phase") === "confirm");
  await probe.getByRole("button", { name: "Confirm delete" }).click();
  await page.waitForFunction(() => (window as any).modeSkillsUI.confirmCount === 1);
  assert.equal(await ev(`a => a.confirmCount`), 1, "ConfirmButton must fire onConfirm when confirmed");

  assert.deepEqual(errors, [], `page errors: ${errors.join("; ")}`);
  console.log("PASS mode-skills-ui: cache, reconciliation, mandatory primary, talk draft w/o project picker, Projects|Talk sidebar + persistence, per-session mode lock, usable omission, yolo selector hide, no-mode-skills fallback");
} finally {
  await browser.close();
  server.stop(true);
}
