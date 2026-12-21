export default {
  name: "genui_dashboards",
  icon: "iconoven:chart-bar",
  description:
    "Craft guide for airy interactive data dashboards, collision-free Chart.js / D3 / SVG analytics, Leaflet maps, financial/planning calculators, and scenario comparators.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Data Dashboards, Maps & Calculators (genui_dashboards)

Deliver clarity in the first second: crisp visual hierarchy, generous whitespace, live cross-filtering, exact numbers, zero overlapping/clipped labels, and effortless 390px mobile stacking. Reach for \`"indirect/kit"\` FIRST (\`useChart\`, \`useLeafletMap\`, \`KpiGrid\`, \`SliderField\`, \`SegmentedTabs\`, \`ChipGroup\`, \`usePersistedState\`, \`cssVar\`) to keep widgets tight and bug-free (~180–340 lines).

## 1. Airy executive hierarchy & layout rules
1. **Crisp header (\`.gu-header\`):** \`.gu-title\` (**<= 6 words**, e.g. \`Series A Runway Planner\` — never a long sentence repeating KPIs!). Optional 1-line \`.gu-caption\` (**<= 8–10 words**, or omit). NEVER put methodology paragraphs, footnotes, or caveats inside the widget — put those briefly in your chat reply.
2. **Hero KPIs (\`KpiGrid\` / \`.gu-kpi\`):** Strictly **3–4 tiles MAX** (never 5–6!). Label **<= 3 words**, bold tabular value via \`Intl.NumberFormat\`, optional short delta/unit. Auto-stacks 2×2 on 390px phones.
3. **\`.gu-split\` column order (CRITICAL):** \`.gu-split\` is a **\`2fr : 1fr\`** desktop grid (stacks vertically on mobile) — **ALWAYS put the primary chart/map/stage FIRST (\`2fr\`) and the controls/breakdown panel SECOND (\`1fr\`)**! Never put sliders in \`2fr\` and crush the chart or table into \`1fr\`.
4. **One hero visual + tabbed views (NO 2000px vertical walls):** Show ONE primary chart/map/matrix and ONE calm control or breakdown panel. Switch secondary views (\`Overview\`, \`Breakdown\`, \`Table\`) with **2–4 \`SegmentedTabs\`** instead of stacking 5 tall cards vertically. Cap filter/scenario chips in \`ChipGroup\` at **3–5 chips** (1–2 words each).
5. **Controls:** Put 2–4 \`SliderField\` controls in \`.gu-grid-2\` with live formatted values. Cross-highlight on tap/click of any chart point, card (\`.gu-card.is-selected\`), bar, or row (never hover-only).

## 2. Chart.js via \`useChart\` from \`"indirect/kit"\` — Zero-bug recipe
- **Prefer \`useChart(canvasRef, buildConfig, deps)\` from \`"indirect/kit"\`**: creates Chart.js ONCE, updates in-place with \`chart.update("none")\` on slider changes (zero flicker/teardown), resolves live \`--gu-*\` theme colors via \`cssVar\`, and destroys cleanly on unmount!
- **CRITICAL container rule:** Place \`<canvas ref={canvasRef} />\` inside a wrapper \`<div>\` with an EXPLICIT CSS height (e.g. \`style={{ position: "relative", height: 260 }}\`) and pass \`options: { responsive: true, maintainAspectRatio: false }\` so Chart.js never triggers resize loops.
- **Never pass raw \`"var(--gu-...)"\` strings** to Chart.js (Canvas 2D turns them pitch-black \`#000\`) — always use \`cssVar("--gu-chart-1", "#3b82f6")\` etc.

## 3. Declarative D3 + React SVG — ZERO Overlap & ZERO Clipping (CRITICAL)
- Compute scales, bins, arcs, and paths with \`d3\` inside \`useMemo\` and render declarative JSX \`<svg className="gu-svg" viewBox="0 0 600 280">\` (balanced width **520–640** so \`11.5–13px\` labels stay legible on 390px phones).
- **Generous inner margins:** Reserve \`left >= 52\`, \`right >= 48\`, \`top >= 28\`, \`bottom >= 40\` inside \`viewBox\` so axis titles, ticks, and edge labels NEVER clip.
- **Edge-aware label anchoring:** For labels near the right edge (\`x > plotRight - 72\`), flip to \`x={cx - 8}\`, \`textAnchor="end"\` so glyphs flow inward.
- **Scatter/dense label de-confliction:** Keep point labels short (<= 10 chars). Check bounding boxes against previously placed labels (\`[+8, 0]\`, \`[-8, 0]\`, \`[0, -12]\`, \`[0, +16]\`) clamped inside plot bounds; if dense points still collide, label only top/selected points and show details on tap/hover — NEVER render overlapping \`<text>\`.
- Set explicit high-contrast \`fill\` on SVG labels (\`var(--gu-text)\` on surfaces, \`#ffffff\` or \`var(--gu-bg)\` on saturated fills). Horizontal gridlines only (\`var(--gu-grid)\`), clean \`.gu-legend\` with \`.gu-swatch\`.

## 4. Geographic maps (\`useLeafletMap\` from \`"indirect/kit"\` FIRST!)
- Use \`const { mapRef, flyTo, fitMarkers } = useLeafletMap(containerRef, { center, zoom, tileStyle, markers, selectedId, onSelect, scrollWheelZoom })\` inside \`.gu-stage\` with explicit height (\`style={{ height: 300, width: "100%" }}\`) — built-in keyless OSM/Esri tiles, smooth \`flyTo\`, **NEVER re-runs \`fitBounds\` on pin click**, automatic \`ResizeObserver\` + cleanup, and zero HUD/zoom overlap!
- **NEVER use Carto (\`basemaps.cartocdn.com\`), Mapbox, Stamen, or Wikimedia tiles** — they fail or stamp \`API KEY REQUIRED\` watermarks inside opaque-origin sandboxes!

## 5. Financial, planning & comparison tools
- **Single source of truth for all formulas (including negative values!):** Compute KPIs, chart series, and table rows from ONE shared \`useMemo\` pure model so every number matches across views — preserve negative losses/margins/deltas consistently everywhere (never clamp negatives to \`0\` in one panel while plotting negatives in another). Verify monthly vs annual unit consistency and pass optional \`widget_set({ test })\` for non-trivial calculations. Allocate integer cents for splits so parts sum strictly to the total; wrap EVERY table in \`.gu-table-wrap > .gu-table\` with <= 4–5 concise columns.
- Persist scenario parameters with \`usePersistedState(defaults, props)\` calling \`save(next)\` ONLY on discrete clicks/releases/presets (never inside \`useEffect\` or on every slider drag tick).
`,
};
