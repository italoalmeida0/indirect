export default {
  name: "genui_business",
  icon: "iconoven:briefcase",
  description:
    "Craft guide for finance, valuation, legal/contract analysis, strategy, and project/operations workbenches: DCF/runway/cap-table models, clause risk matrices, Gantt/roadmap timelines, and weighted decision scorecards.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Finance, Legal, Strategy & Operations Workbenches (genui_business)

Build an **executive-grade interactive workbench** — crisp, airy, numerically exact, and fast to ship (**~180–340 lines**). Lead directly with \`widget_set\` after brief planning (do NOT also load \`genui_dashboards\`). Reach for \`"indirect/kit"\` FIRST: \`useChart\` (creates Chart.js once, updates in-place with \`chart.update("none")\` on slider changes with live theme colors), \`KpiGrid\`, \`SliderField\`, \`SegmentedTabs\`, \`ChipGroup\`, \`usePersistedState\`, \`cssVar\`.

## 1. Accuracy & domain guardrails (CRITICAL)
- **Single source of truth (including negative values!):** Compute KPIs, chart series, sensitivity tables, and schedules from ONE shared pure \`useMemo\` model so every number matches across views — preserve negative cash flows, losses, margins, and NPV/delta signs consistently everywhere (never clamp negatives to \`0\` in KPIs while plotting negatives on the chart!). Export the pure model and pass a concise \`widget_set({ test })\` snippet when verifying accounting/balance invariants.
- **Strict monthly vs annual unit checks:** Verify every formula's period before shipping — e.g. \`ARR = MRR × 12\` (NEVER multiply monthly revenue twice or sum 12 months into MRR!). Keep nominal vs inflation-adjusted (real) KPIs consistent with the same rate.
- **Exact chart-to-metric alignment:** Verify break-even, payback, and depletion/insolvency year indices match the **exact x-axis year** plotted on the chart, and ensure every filter chip and horizon slider updates **both** KPIs AND chart series. Allocate integer cents (or exact basis points) on splits so totals sum strictly to 100%.
- **Fast simulation:** Keep Monte Carlo / sensitivity calculations single-pass and lightweight (e.g. <= 400–500 paths) so slider updates stay instant with zero drag jank.

## 2. High-value workbench patterns
- **Finance & Capital:** SaaS unit economics/runway, DCF/WACC sensitivity, amortization with extra-payment impact, cap-table/dilution, pricing margins, FIRE/portfolio projections. Show **3–4 hero KPIs** (\`Intl.NumberFormat\`) + ONE primary Chart.js/SVG chart + tabbed \`Overview\` / \`Sensitivity\` / \`Schedule\`.
- **Legal & Contract Review:** Interactive clause comparator (Standard vs Counterparty vs Fallback with \`.gu-badge-ok\`/\`-warn\`/\`-danger\`), deadline timeline, redline selector, paired with \`window.__gu.attach({ key: "legal-review", name: "positions.md", content })\`.
- **Operations & Strategy:** SVG Gantt/roadmap with phase bars, milestones, critical-path highlight & task inspector; capacity allocators; weighted decision scorecards (weights auto-normalized to 100%).

## 3. Layout, theme & restraint
- **\`.gu-split\` order:** \`2fr : 1fr\` on desktop — ALWAYS put the **primary chart/timeline/table FIRST (\`2fr\`)** and **controls/assumptions SECOND (\`1fr\`)**.
- **Strict text budget:** \`.gu-title\` <= 6 words, optional \`.gu-caption\` <= 8 words. Put disclaimers and methodology prose in your chat reply, never inside the widget. Use **2–4 \`.gu-tabs\`** and **3–4 presets** (\`Base\`, \`Upside\`, \`Downside\`).
- **Charts, tables & state:** Use \`useChart\` + \`cssVar\` from \`"indirect/kit"\` for live-themed Chart.js charts (never pass raw \`"var(--gu-...)"\` strings to Chart.js/Canvas 2D). Wrap EVERY table (including sensitivity grids) in \`.gu-table-wrap > .gu-table\` (<= 5 cols, \`className="num"\`). Use \`usePersistedState(defaults, props)\` calling \`save(next)\` only on discrete clicks/presets/releases (never inside \`useEffect\` or on every drag tick).
`,
};
