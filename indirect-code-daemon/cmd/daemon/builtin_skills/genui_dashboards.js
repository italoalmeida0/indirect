export default {
  name: "genui_dashboards",
  icon: "iconoven:chart-bar",
  description:
    "Craft guide for airy interactive data dashboards, collision-free Chart.js / D3 / SVG analytics, Leaflet maps, financial/planning calculators, and scenario comparators.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Data Dashboards, Maps & Calculators (genui_dashboards)

Deliver clarity in the first second: crisp visual hierarchy, generous whitespace, live cross-filtering, exact numbers, zero overlapping/clipped labels, and effortless 390px mobile stacking. Keep widgets tight and cohesive (~180–340 lines).

## 1. Airy executive hierarchy & layout rules
1. **Crisp header (\`.gu-header\`):** \`.gu-title\` (**<= 6 words**, e.g. \`Series A Runway Planner\` — never a long sentence repeating KPIs!). Optional 1-line \`.gu-caption\` (**<= 8–10 words**, or omit). NEVER put methodology paragraphs, footnotes, or caveats inside the widget — put those briefly in your chat reply.
2. **Hero KPIs (\`.gu-kpi\`):** Strictly **3–4 \`.gu-kpi-item\` cards MAX** (never 5–6!). Label **<= 3 words**, bold tabular value via \`Intl.NumberFormat\`, optional short delta/unit. Auto-stacks 2×2 on 390px phones.
3. **\`.gu-split\` column order (CRITICAL):** \`.gu-split\` is a **\`2fr : 1fr\`** desktop grid (stacks vertically on mobile) — **ALWAYS put the primary chart/map/stage FIRST (\`2fr\`) and the controls/breakdown panel SECOND (\`1fr\`)**! Never put sliders in \`2fr\` and crush the chart or table into \`1fr\`.
4. **One hero visual + tabbed views (NO 2000px vertical walls):** Show ONE primary chart/map/matrix and ONE calm control or breakdown panel. Switch secondary views (\`Overview\`, \`Breakdown\`, \`Table\`) with **2–4 \`.gu-tabs\`** / \`.gu-segmented\` instead of stacking 5 tall cards vertically. Cap filter/scenario chips in \`.gu-chips\` at **3–5 chips** (1–2 words each).
5. **Controls:** Put 2–4 key sliders in \`.gu-grid-2\` with live \`<output>\` values. Cross-highlight on tap/click of any chart point, card (\`.gu-card.is-selected\`), bar, or row (never hover-only).

## 2. Chart.js (\`import Chart from "chart"\` or \`"chart.js/auto"\`) — Zero-bug recipe
- Controllers, scales, elements, and plugins are **auto-registered** (no \`Chart.register(...)\` needed).
- **CRITICAL container rule:** Place \`<canvas>\` inside a wrapper \`<div>\` with an EXPLICIT CSS height (e.g. \`style={{ position: "relative", height: 260 }}\`) and pass \`options: { responsive: true, maintainAspectRatio: false }\` so Chart.js never triggers resize loops.
- **CRITICAL Canvas color resolution:** Chart.js draws on Canvas 2D and **CANNOT parse raw \`"var(--gu-...)"\` strings** (they turn pitch-black \`#000\`!). Always resolve tokens once via \`const cssVar = (n, fb) => getComputedStyle(document.documentElement).getPropertyValue(n).trim() || fb;\` for \`--gu-chart-1\`..\`--gu-chart-5\`, \`--gu-text-dim\`, \`--gu-grid\`, \`--gu-elev\`, \`--gu-line\`, \`--gu-text\`. Keep the instance in \`useRef\`, call \`chart.update("none")\` on updates, and \`chart.destroy()\` in cleanup.

## 3. Declarative D3 + React SVG — ZERO Overlap & ZERO Clipping (CRITICAL)
- Compute scales, bins, arcs, and paths with \`d3\` inside \`useMemo\` and render declarative JSX \`<svg className="gu-svg" viewBox="0 0 600 280">\` (balanced width **520–640** so \`11.5–13px\` labels stay legible on 390px phones).
- **Generous inner margins:** Reserve \`left >= 52\`, \`right >= 48\`, \`top >= 28\`, \`bottom >= 40\` inside \`viewBox\` so axis titles, ticks, and edge labels NEVER clip.
- **Edge-aware label anchoring:** For labels near the right edge (\`x > plotRight - 72\`), flip to \`x={cx - 8}\`, \`textAnchor="end"\` so glyphs flow inward.
- **Scatter/dense label de-confliction:** Keep point labels short (<= 10 chars). Check bounding boxes against previously placed labels (\`[+8, 0]\`, \`[-8, 0]\`, \`[0, -12]\`, \`[0, +16]\`) clamped inside plot bounds; if dense points still collide, label only top/selected points and show details on tap/hover — NEVER render overlapping \`<text>\`.
- Set explicit high-contrast \`fill\` on SVG labels (\`var(--gu-text)\` on surfaces, \`#ffffff\` or \`var(--gu-bg)\` on saturated fills). Horizontal gridlines only (\`var(--gu-grid)\`), clean \`.gu-legend\` with \`.gu-swatch\`.

## 4. Geographic maps (\`import * as L from "leaflet"\`)
- Mount inside \`.gu-stage\` with explicit height (\`style={{ height: 300, width: "100%" }}\`), \`L.divIcon\` pins (\`--gu-brand\`), synced \`.gu-card.is-selected\` items + \`map.flyTo(...)\`, \`ResizeObserver\` -> \`map.invalidateSize()\`, and \`map.remove()\` on unmount.
- **Verified keyless basemaps (work with \`no-referrer\` in opaque-origin sandboxes):**
  - Default street map: \`https://tile.openstreetmap.org/{z}/{x}/{y}.png\` (\`{ attribution: "© OpenStreetMap", maxZoom: 19 }\`)
  - Clean high-res / alternate styles: Esri World Street (\`https://server.arcgisonline.com/ArcGIS/rest/services/World_Street_Map/MapServer/tile/{z}/{y}/{x}\`) and Esri World Topo (\`https://server.arcgisonline.com/ArcGIS/rest/services/World_Topo_Map/MapServer/tile/{z}/{y}/{x}\`).
  - **NEVER use Carto (\`basemaps.cartocdn.com\`), Mapbox, Stamen, or Wikimedia tiles** — they fail or stamp \`API KEY REQUIRED\` watermarks inside opaque-origin sandboxes!

## 5. Financial, planning & comparison tools
- Update every KPI, chart series, and table live on input; double-check monthly vs annual unit consistency and verify every filter updates both KPIs and charts. Allocate integer cents for splits so parts sum strictly to the total; wrap EVERY table in \`.gu-table-wrap > .gu-table\` with <= 4–5 concise columns.
- Persist scenario parameters ONLY on discrete clicks/releases/presets via \`window.indirectUi.saveState(...)\` (never inside \`useEffect\` or on every slider drag tick).
`,
};
