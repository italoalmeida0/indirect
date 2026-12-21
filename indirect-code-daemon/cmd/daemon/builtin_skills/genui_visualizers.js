export default {
  name: "genui_visualizers",
  icon: "iconoven:orbit",
  description:
    "Craft guide for general 2D & 3D interactive simulations, generative/orbital/particle/ecological/fractal sandboxes, and visual explorable models (for dedicated STEM/clinical labs see genui_science; for architecture/CAD/floorplans see genui_spatial; for audio/design/sketch studios see genui_creative).",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Interactive Visualizers & Simulations (genui_visualizers)

Build a **gallery-grade interactive instrument or sandbox** (**~180–340 lines**), not a static diagram or text wall. Unite: (1) one commanding visual stage (65–80% of attention: 3D WebGL, DPR Canvas, or crisp SVG), (2) direct manipulation (drag/launch/orbit/tap-to-inspect), (3) live readouts with real units, and (4) **3–5 presets** — zero explanatory prose inside the widget.

## 1. Visual medium & rendering discipline
- **2D Simulations & Generative Sandboxes (DPR \`<canvas>\` + optional Web Audio):**
  - Ideal for orbital gravity, sorting/pathfinding races, boids/fluid/fractal sandboxes, and generative art. Let users click/drag right on \`.gu-canvas-interactive\` (works identically on touch and desktop).
  - **Canvas state & color hygiene (CRITICAL):** Reset \`ctx.textAlign = "left"\` and \`ctx.textBaseline = "alphabetic"\` immediately after drawing centered labels (or wrap with \`ctx.save()\`/\`ctx.restore()\`) so legends never collide. Resolve \`--gu-*\` vars once via \`getComputedStyle\` so Canvas series colors ALWAYS match HTML legend swatches, and guard every radius with \`Math.max(1, r)\`.
- **3D Spatial & Scientific (\`three\`):**
  - Use built-in \`new THREE.OrbitControls(camera, renderer.domElement)\` (\`enableDamping = true\`, \`controls.update()\` in rAF, \`controls.dispose()\` on unmount), bright studio lighting (\`HemisphereLight\` + key + rim, or \`THREE.RoomEnvironment\`), and subtle ground grid cues.
- **Precision 2D Schematics & Diagrams (\`<svg>\`):**
  - Use balanced \`viewBox\` widths (**520–680**) with generous inner margins (**>= 36–44px**), explicit high-contrast text \`fill\`, and **clamp ALL SVG \`<text>\` labels inside \`viewBox\`** (flip \`textAnchor="end"\` near right edges and de-conflict nearby points so zero labels clip or overlap).

## 2. Simulation, data-structure & loop integrity (CRITICAL)
- **Reset & completion hygiene:** On \`Reset\`, reset simulation refs **IN PLACE** without permanently killing or failing to restart the \`rAF\` loop! When a simulation/sort finishes, push one final HUD \`setState\` so counters never stay frozen at stale pre-finish values. Always clamp \`dt = Math.min((now - prev) / 1000, 0.05)\`.
- **Data-structure correctness:** Verify every tree/graph mutation (e.g. AVL/BST insert & delete rotations) reassigns and returns the **new root reference**; initialize interactive structure sandboxes (hash tables, heaps, buffers) with **headroom to insert new items** (never start 100% full and silently block user \`Insert\` clicks!), and bound probing/search loops so they can never infinite-loop.
- **Real governing math:** Compute genuine physics, optics, geometry, or algorithm step mechanics — never fake decorative sine waves.

## 3. Restraint, layout & mobile-first ergonomics
- **Strict text budget:** \`.gu-title\` <= 6 words, optional \`.gu-caption\` <= 8–10 words (or omit), **max 3–4 KPIs** in \`.gu-kpi\`, **max 3–5 presets** in \`.gu-chips\`, zero prose callout boxes.
- **Stage sizing & \`.gu-split\`:** Size stage to \`height: isFs ? "100vh" : "clamp(300px, 48vw, 420px)"\` via \`window.__gu.onFullscreen\` (never use \`vh\` when \`!isFs\`). In \`.gu-split\` (\`2fr : 1fr\`), ALWAYS put the **visual stage FIRST (\`2fr\`)** and **controls SECOND (\`1fr\`)**; organize > 4 controls into **2–3 \`.gu-tabs\`**.
- **Clean HUD & discrete saves:** Put stage overlays in **ONE \`.gu-stage-hud\`** (max 2–3 \`.gu-hud-pill\`s; host toolbar docks cleanly ABOVE the iframe on desktop and mobile — still never add custom Fullscreen). Persist preset/parameters ONLY on discrete clicks/releases via \`window.indirectUi.saveState(...)\` (never inside \`useEffect\` on every drag pixel).
`,
};
