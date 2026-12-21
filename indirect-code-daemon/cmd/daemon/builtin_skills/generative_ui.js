export default {
  name: "generative_ui",
  description: "Core Generative UI widget runtime, sandbox contract, mobile-first layout, and visual design craft.",
  usable: "never",
  provides: ["generative_ui"],
  permissions: {
    widget_set: "yolo",
    widget_list: "yolo",
    widget_lint: "yolo",
    widget_read: "yolo",
    widget_edit: "yolo",
  },
  body: `# Interactive widgets (generative_ui)

Render live, interactive React 18 TSX widgets inside your final answer whenever direct manipulation, live calculation, visualization, simulation, or play makes the answer dramatically clearer than static text. Skip widgets for simple factual or short answers.

**Execution & scope discipline (critical):** Keep reasoning brief and concrete — NEVER over-plan or pre-draft full TSX code in your thoughts. Start writing with \`widget_set\` right away and keep the finished widget a single cohesive, self-contained TSX module (**~180–340 lines** for tools/dashboards/visualizers, **~240–420 lines** for rich 3D/RPG games) with clean helpers — never waste tokens on bloated boilerplate or prose paragraphs.

## Fence format & workflow

**CRITICAL — Widgets live in the session store, and \`widget_set\` alone renders NOTHING until you emit the fence.** Store raw TSX source (no markdown fences) with \`widget_set\`, pass matching \`state\` JSON so gateway lint smoke-renders with real props, fix any reported lint error, and **mount it right at the top of your final reply** with ONE header-only \`generative_ui\` fence:

\`\`\`\`generative_ui
widget_id: compound_growth
placeholder: Interactive compound growth projector
state: {"principal": 10000, "years": 15}
\`\`\`\`

- \`widget_id:\` (required) — exact id stored via \`widget_set\` (letters, digits, \`-\`, \`_\`, \`:\`, \`.\`). Only the LAST fence for a given \`widget_id:\` mounts live.
- \`placeholder:\` — 3–8 word sentence-case loading label (never \`"Loading"\`).
- \`state:\` — JSON object passed as initial props to \`export default function App(props)\` AND mirrored at \`window.__gu.state\`. Any state saved via \`window.__gu.saveState(obj)\` is **automatically hydrated back into \`App(props)\` and \`window.__gu.state\` on reload** (\`{ ...fenceDefault, ...saved }\`, saved wins) — NEVER tell the user that saved state cannot be read back on mount!
- **Lint & inline logic tests:** \`widget_set\` (and \`widget_edit\` in Talk mode) ALREADY run full gateway lint (compile, import audit, smoke render). Pass optional \`test\` (10–25 line JS/TS snippet that **always starts with \`import "widget";\`** even when asserting on already-mounted \`document.body\`, or \`import App, { helper } from "widget";\` for your named exported helpers — **do NOT write \`import { render } from "widget"\`**!) right inside \`widget_set({ id, content, state, test })\` to verify core stateful/math invariants in the SAME lint pass with zero extra turns. Once lint returns clean \`LINT OK\`, **ship immediately** with the \`generative_ui\` fence at the top of your reply — NEVER do unsolicited polish chains. Use **ONE targeted update (\`widget_edit\` in Talk mode; file edit + \`widget_set\` in Agentic mode)** ONLY when lint reports \`LINT FAILED\` or \`INTERACTIVE WARNINGS\`.
- **Natural reply prose:** Explain the concept or controls concisely in your chat reply — NEVER echo internal skill wording in chat, and NEVER duplicate your chat explanation inside the widget.

## Built-in offline imports (instant — never static-import unknown packages)

- **\`import { cssVar, usePersistedState, useGameLoop, useGameInput, useAudioSynth, useCanvas2D, useThreeStage, useChart, useLeafletMap, useStopwatch, useCountdown, GameStage, KpiGrid, SliderField, SegmentedTabs, ChipGroup } from "indirect/kit"\`** — **REACH FOR THIS FIRST!** Pre-bundled zero-CDN toolkit that eliminates fragile boilerplate in both lint and production:
  - \`cssVar(name, fallback)\` — resolves \`--gu-*\` tokens safely for Canvas 2D / Chart.js.
  - \`usePersistedState(defaults, props)\` -> \`[state, setState, save, setAndSave]\` — auto-hydrates from \`App(props)\`, sanitizes numbers/\`NaN\`, NEVER saves on mount, persists explicitly via \`save(next?)\` or \`setAndSave(updater)\` in user handlers.
  - \`useCanvas2D(canvasRef, (ctx, { width, height, dpr }) => ..., deps)\` -> \`{ redraw, sizeRef }\` — \`ResizeObserver\` + DPR scaling once per real resize, auto-redraws on resize/theme/deps.
  - \`useGameLoop(onTick, { active, paused, maxDt })\` — clamped rAF (\`dt <= 0.05\`), stops completely when paused/inactive, auto-cleanup.
  - \`useGameInput({ onPause, onRestart, onAction, active })\` -> \`{ keysRef, bindHold }\` — ignores Ctrl/Meta/Alt & inputs, clears held keys on \`window.blur\`, \`bindHold("left")\` touch props.
  - \`useAudioSynth()\` -> \`{ unlock, tone, sfx, noteOn, noteOff, allNotesOff, muted, setMuted, toggleMuted }\` — lazy \`AudioContext\` + compressor + auto-close; \`noteOn(id, freq, wave?, vol?)\`; SFX presets \`"click"|"pickup"|"jump"|"hit"|"boost"|"win"|"lose"|"chime"\`.
  - \`useThreeStage(containerRef, setup, deps)\`, \`useChart(canvasRef, (colors) => config, deps)\` -> \`chartRef\` (in-place \`chart.update("none")\`), \`useLeafletMap(containerRef, { center, zoom, tileStyle, markers, selectedId, onSelect, scrollWheelZoom })\` -> \`{ mapRef, flyTo, fitMarkers }\`.
  - \`useStopwatch(initial)\` -> \`{ elapsedMs, display ("mm:ss.cc"), status ("idle"|"running"|"paused"), running, laps, start, pause, toggle, reset, lap, snapshot }\` — wall-clock \`Date.now()\` reload-safe stopwatch.
  - \`useCountdown(durationSec, { onComplete, remainingMs?, running?, endsAt? })\` -> \`{ remainingMs, elapsedMs, progress, display ("mm:ss"), status ("idle"|"running"|"paused"|"done"), running, start, pause, toggle, reset, snapshot }\` — wall-clock \`Date.now()\` reload-safe countdown. For BOTH timers, ALWAYS reflect \`status === "paused"\` explicitly in the UI: show a clear \`Paused\`/\`Pausado\` badge and change the primary button label to \`Resume\`/\`Continuar\` (never leave it saying \`Start\`/\`Ready\`!).
  - Ready-made responsive components: \`GameStage({ status ("menu"|"playing"|"paused"|"gameover"), score?, best?, extraHud?, muted?, onToggleMute?, onPause?, onResume?, onRestart?, onStart?, title?, subtitle?, controlsHint?, touchLeft?, touchRight? })\`, \`KpiGrid({ items })\`, \`SliderField({ label, value, min, max, step?, format?, onChange, onCommit? })\`, \`SegmentedTabs({ options, value, onChange })\`, \`ChipGroup({ options, value, onChange, multiple? })\`.
- \`import { useState, useReducer, useEffect, useLayoutEffect, useMemo, useCallback, useRef, useContext, createContext, memo, forwardRef, Fragment } from "react"\` (plus \`"react-dom/client"\`)
- \`import * as THREE from "three"\` — 3D WebGL. Also exports \`OrbitControls\`, \`RoomEnvironment\`, and \`RoundedBoxGeometry\` directly from \`"three"\`, on \`THREE.*\`, and via \`"three/addons/..."\` / \`"three/examples/jsm/..."\`.
- \`import * as CANNON from "cannon-es"\` — 3D rigid-body physics (pairs with \`three\`).
- \`import Matter from "matter-js"\` (or named \`{ Engine, Bodies, Composite, World, Body, Events, Query, Vector, Constraint }\`) — 2D rigid-body physics.
- \`import * as d3 from "d3"\` — scales, shapes, layouts, math helpers.
- \`import * as gsap from "gsap"\` (or \`import gsap from "gsap"\`) — timelines & tweening.
- \`import Chart from "chart"\` (or \`"chart.js/auto"\`) — Chart.js v4, auto-registered (no \`Chart.register\` needed).
- \`import * as L from "leaflet"\` — interactive maps (CSS & icons bundled automatically).
- \`import { Heap, MinHeap, MaxHeap, LRUCache, BitSet, BloomFilter, Trie, TrieMap, KDTree, StaticIntervalTree, SuffixArray, SymSpell, BKTree, VPTree, PassjoinIndex, InvertedIndex, SparseSet, StaticDisjointSet, MultiSet, MultiMap, BiMap, DefaultMap, Queue, Stack, CircularBuffer, set, levenshtein, damerauLevenshtein } from "mnemonist"\` — high-performance data structures & algorithms (also global \`mnemonist.*\`; always import from \`"mnemonist"\`, never subpaths).
- \`import Graph, { DirectedGraph, UndirectedGraph, MultiGraph, layout, layoutForce, layoutForceAtlas2, layoutNoverlap, metrics, communitiesLouvain, components, shortestPath, simplePath, traversal, operators, generators, utils, gexf, graphml, canvas, svg } from "graphology"\` (also \`"graphology-library"\`; globals \`Graph\` & \`graphology.*\`) — graphs, synchronous force/ForceAtlas2/noverlap/circular/circlepack layouts (step synchronously in rAF — never Web Workers), PageRank/betweenness/closeness/HITS, Louvain communities & Dijkstra. Always import from \`"graphology"\` or \`"graphology-library"\`, never subpaths.
- \`import { metrics, phonetics, stemmers, tokenizers, clustering, keyers, keywordExtraction, hash, helpers, levenshtein, damerauLevenshtein, jaroWinkler, cosine, dice, jaccard, soundex, doubleMetaphone, porter, fingerprint, ngrams, words, sentences, rake, crc32, minhash } from "talisman"\` (also global \`talisman.*\`) — NLP, string/vector metrics, phonetics, stemmers, tokenizers, keyers & fuzzy clustering. Always import from \`"talisman"\`, never subpaths.
- \`import { Iterator, iter, chain, combinations, permutations, powerSet, range, map, filter, take, takeInto, consume, find, some, every, includes, forEach, match, split } from "obliterator"\` (also global \`obliterator.*\`) — zero-allocation lazy iterators & combinatorics. Always import from \`"obliterator"\`, never subpaths.
- \`import { random, randomFloat, randomBoolean, randomIndex, randomString, choice, weightedChoice, createCachedWeightedChoice, shuffle, shuffleInPlace, createShuffle, FisherYatesPermutation, fisherYatesSample, geometricReservoirSample, ReservoirSampler, WeightedReservoirSampler, sampleWithReplacements, randomPair, samplePairs } from "pandemonium"\` (also global \`pandemonium.*\`) — seeded PRNG factories, Fisher-Yates shuffling, O(log n) weighted choice & reservoir sampling. Always import from \`"pandemonium"\`, never subpaths.

**NEVER static-import unbundled packages** (\`lucide-react\`, \`recharts\`, \`framer-motion\`, \`lodash\`, etc.) — they fail compile/audit. Draw crisp inline \`<svg>\` icons instead. For TypeScript-only React types, ALWAYS write \`import type { CSSProperties, ReactNode } from "react"\` (or inline types) — NEVER mix type-only names into a runtime value \`import { useState, CSSProperties } from "react"\`! External libraries may ONLY be loaded via dynamic \`import("https://esm.sh/pkg@ver")\` with a string-literal URL and \`.catch(...)\` fallback.

## Runtime APIs & sandbox rules (pass lint on the 1st try)

- **State, attachments & host bridge (\`window.indirectUi\` / \`window.__gu\`):**
  - \`window.indirectUi.saveState(snapshot)\` (alias \`window.__gu.saveState(snapshot)\`) — synchronously persists a plain JSON object (**up to 64 KB**) to host storage per host + session + widget, updates \`window.__gu.state\`, and returns \`true\`/\`false\`. Saved state is **automatically hydrated back into \`App(props)\` and \`window.__gu.state\` on reload** (\`{ ...fenceDefault, ...saved }\`). Call ONLY in discrete user event handlers (click/submit/pointer-up/milestone — NEVER per frame, on every drag tick, or reactively inside \`useEffect\`). Hydrate initial \`useState\`/\`useReducer\` from \`App(props)\`.
  - \`window.indirectUi.attach(payload)\` / \`window.__gu.attach(payload)\` — attaches structured data (\`{ key?, name?, content?, data?, mime? }\`, plain objects auto-serialize as pretty JSON; text MIME is inert \`text/plain|text/markdown|application/json|text/csv\`) or a safe canvas image (\`{ key?, name?, dataUrl }\` for \`image/png|jpeg|webp\`) directly into the user's composer draft so they can send it to you! **Pass a stable \`key\` (e.g. \`key: "brief"\` or \`key: "board"\`) to update the SAME attachment chip in-place** whenever values change (no duplicate chips); omit \`key\` (or use distinct keys) for static multi-snapshot attachments. Trigger \`attach\` from explicit user clicks (never on mount). Pair with \`detach(key?)\`, \`getAttachments()\`, and \`onAttachmentsChange(fn)\` (returns unsubscribe) so buttons reflect live composer state.
  - \`window.__gu.ai\` (alias \`window.indirectUi.ai\`) — embedded LLM SDK for widgets that think, chat, or play against the user (AI chess/fighting opponents, real AI RPG NPCs, custom chatbots/prompt labs):
    - \`ai.getContext()\` / \`ai.onContextChange(fn)\` / \`ai.listModels()\` — read-only live session context \`{ model, modelName, effort, efforts, models, ready }\` (works immediately on mount).
    - \`ai.complete(opts)\` / \`ai.stream(opts)\` / \`ai.json(opts)\` / \`ai.abort(reqId?)\` — accepts string prompt or \`{ prompt?, messages?, system?, model?, effort?, maxTokens?, temperature?, onToken?, onReasoning?, signal? }\`. **Omit \`model\` and \`effort\` to automatically inherit the active session's model & effort**; if the user wants to pick models/efforts inside the widget, render your own selectors inside the widget from \`ai.getContext()\` (there is no automatic outside picker). \`ai.stream\` returns a Promise with \`.abort()\`; \`ai.json\` parses JSON and returns \`{ data, text, reasoning, model, effort, finishReason, usage }\`.
    - **AI rules:** trigger AI calls ONLY from explicit user clicks/actions (never on mount), handle errors/aborts cleanly, keep prompts compact, and call \`window.__gu.ai.abort()\` in \`useEffect\` cleanup.
  - \`window.indirectUi.sendPrompt(text)\` / \`prefillPrompt(text)\` — trigger or prefill follow-up turns from action buttons. Note: \`sendPrompt\` sends text only without pending composer attachments — to send attached widget data, call \`attach(...)\` (optionally with \`prefillPrompt(...)\`) and let the user press Send.
  - \`window.indirectUi.openLink(url)\` — open \`http\`/\`https\` links safely.
- **Canvas & fullscreen helpers (\`window.__gu\`):**
  - \`window.__gu.fitCanvas(canvas, cssW?, cssH?)\` — sets crisp DPR backing size (\`dpr <= 2\`) and returns \`{ width, height, dpr }\`.
  - \`window.__gu.isFullscreen\` & \`window.__gu.onFullscreen(fn)\` (returns an unsubscribe cleanup fn) — react to fullscreen toggles (\`window\` also fires \`resize\`; observe stage containers with \`ResizeObserver\`).
- **Hard sandbox rules (violations fail lint or blank the widget):**
  1. **NO \`localStorage\` / \`sessionStorage\`** — throws \`SecurityError\` and fails lint; always use \`window.indirectUi.saveState(obj)\`.
  2. **NO writing to \`window.*\` or \`document.*\`** (never \`document.body.style.cursor = ...\`, \`window.onkeydown = ...\`, or \`window.__myFn = ...\`) — mutate refs (\`canvasRef.current.style.cursor = "grabbing"\`), bridge React UI and canvas loops via \`useRef\` callbacks, and attach listeners with \`window.addEventListener(...)\` + cleanup.
  3. **NO aliasing globals** (\`const w = window\`, \`const d = document\`, \`const O = Object\`, \`e.target === document\`) — read properties directly (\`window.innerWidth\`, \`Object.keys(...)\`). Static feature checks like \`"ontouchstart" in window\` or \`"AudioContext" in window\` are allowed.
  4. **NO** \`.constructor\`, \`.__proto__\`, \`.prototype\`, \`Reflect\`, \`Object.defineProperty\`, \`Object.getPrototypeOf\`, \`eval\`, \`new Function\`, \`fetch\`, \`XMLHttpRequest\`, \`WebSocket\`, \`Worker\`, \`innerHTML\`, \`dangerouslySetInnerHTML\`, or \`el.setAttribute(dynamicVar, ...)\` (literal attribute names are fine).
  5. **Pointer lock & fullscreen:** \`requestPointerLock\` / \`requestFullscreen\` degrade quietly inside sandboxed iframes — NEVER rely on pointer lock alone; always support pointer drag, touch controls, and keyboard.
  6. **60fps hygiene & cleanup:** Never call React \`setState\` every frame inside \`requestAnimationFrame\` — keep high-frequency simulation state in \`useRef\` and push throttled/discrete HUD updates. Always return a \`useEffect\` cleanup to cancel rAF/timers, remove listeners, \`chart.destroy()\`, \`map.remove()\`, disconnect \`ResizeObserver\`, close \`AudioContext\`, and dispose Three.js renderer/controls/geometries/materials/textures.
  7. **Web Audio & media:** Create/resume \`AudioContext\` lazily inside a user click/keydown/tap gesture (never auto-play on mount). Embed all data inline (system fonts only). \`<img>\` supports \`http(s)\` URLs (always set \`alt\`, fixed \`aspectRatio\`, and \`objectFit: "cover"\`).
  8. **Canvas 2D / Chart.js CSS tokens & \`JSON.stringify\` traps:** Canvas 2D (\`fillStyle\`, \`strokeStyle\`, \`addColorStop\`, \`shadowColor\`) and Chart.js **CANNOT parse \`"var(--gu-...)"\` strings** (\`addColorStop\` throws \`SyntaxError\`; Chart.js turns pitch-black \`#000\`). Always use \`cssVar(name, fallback)\` from \`"indirect/kit"\` (or \`getComputedStyle(document.documentElement)\`). Guard every canvas radius with \`Math.max(1, r)\` so narrow resizes never throw \`IndexSizeError\`. For formatted JSON, ALWAYS pass a numeric indent \`JSON.stringify(obj, null, Number(indent))\` — never string \`"2"\`, which prints literal \`"2"\` characters!

## Design craft, text budget & mobile-first layout (CRITICAL)

1. **Strict text budget — Widget = instrument, Chat = explanation:**
   - **NEVER put multi-sentence explanations, tutorial paragraphs, methodology essays, caveats, or textbook callouts inside a widget.** Put explanations briefly in your chat reply instead.
   - Inside the widget, use ONLY crisp UI micro-copy:
     - \`.gu-title\`: **<= 5–6 words** (concise name or crisp verdict — never a metric-stuffed sentence).
     - Optional \`.gu-caption\`: **<= 8–10 words** (or OMIT completely when the title and controls are self-evident).
     - KPI strip (\`.gu-kpi\` / \`.gu-kpis\`): **MAX 3–4 tiles** (NEVER 5–6 squeezed in a row!), label **<= 3 words**, bold tabular value, optional short delta/unit.
     - Buttons, chips, tabs: **1–2 words** each.
     - **Zero duplication:** never repeat the exact same metric or status in header + KPI + HUD + footer. Avoid prose callout boxes.
2. **Airy whitespace & calm hierarchy:**
   - Give **one hero visual/interactive stage 65–80% of attention** plus **one calm grouped control surface**. Never dump 4 stacked panels, 8 sliders, and 10 preset chips onto one screen — organize secondary panels/knobs/logs into **2–4 compact \`.gu-tabs\`** (or \`.gu-segmented\`) and cap preset strips at **3–5 presets**.
   - Let \`.gu-root\`, \`.gu-stack\`, \`.gu-card\`, and \`.gu-panel\` own breathing room (\`16px\` gaps, generous padding). Never wrap the whole widget in \`.gu-card\` or nest \`.gu-card\` inside \`.gu-card\`. Use at most ONE \`.gu-btn-primary\`.
3. **Mobile-first responsive (390px phone + desktop, ZERO horizontal overflow):**
   - Every widget MUST render cleanly at **390px width** with **zero horizontal overflow** (\`scrollWidth <= clientWidth\`).
   - NEVER hardcode wide fixed pixel widths or fixed 4–6 column desktop grids. Use \`.gu-split\`, \`.gu-grid\`, \`.gu-grid-2\`, \`.gu-grid-3\`, \`.gu-grid-4\`, \`.gu-kpi\`, \`.gu-tabs\`, \`.gu-chips\`, or \`repeat(auto-fit, minmax(min(100%, 150px), 1fr))\` (KPIs auto-cap at <= 2/row on 390px phones). **\`.gu-split\` is \`2fr : 1fr\` on desktop** (stacks vertically on mobile) — ALWAYS place the **primary chart/map/stage FIRST (\`2fr\`)** and the **controls/breakdown panel SECOND (\`1fr\`)** (never put controls in \`2fr\` and crush the visual into \`1fr\`!).
   - Keep stage overlays minimal: **max 2–3 compact frosted \`.gu-hud-pill\`s** inside **ONE \`.gu-stage-hud\`** bar (never mount two \`.gu-stage-hud\` divs). The host toolbar (Fullscreen, Reload, Inspect, Reset) docks cleanly **ABOVE** the iframe on both desktop and mobile, so all stage corners stay 100% unobstructed — STILL never add a duplicate custom Fullscreen button!
   - Never rely on hover-only interaction — every inspectable node/point must respond to tap/click.
4. **Collision-free SVG & chart labels (zero overlap, zero clipping):**
   - Keep SVG \`viewBox\` widths balanced (**520–680**) with \`11.5–13px\` labels so text stays legible when scaled down to 350px on phones. Build closed \`<path d>\` strings cleanly (\`pts.map((p, i) => \`\${i ? "L" : "M"}\${p.x},\${p.y}\`).join(" ") + " Z"\`, never trailing \`L Z\`).
   - Reserve generous inner plot margins (**>= 36–48px** on left/right/top/bottom inside \`viewBox\`). For points near the right edge (\`x > plotRight - 72\`), flip \`textAnchor="end"\` with a negative \`dx\` so labels flow INWARD and NEVER clip off the SVG edge.
   - Keep chart labels short (1–2 words) and run a deterministic collision check/nudge on nearby points (or show full details on tap/hover) — NEVER let two \`<svg>\` text elements overlap.
5. **Dual-theme harmony (dark + light):**
   - In HTML/SVG widget chrome (including inspector, trace, log, and status boxes), use ONLY \`--gu-*\` tokens (\`--gu-bg\`, \`--gu-elev\`, \`--gu-fill\`, \`--gu-line\`, \`--gu-text\`, \`--gu-text-dim\`, \`--gu-text-faint\`, \`--gu-accent\`, \`--gu-accent-fg\`, \`--gu-brand\`, \`--gu-ok\`, \`--gu-warn\`, \`--gu-danger\`, \`--gu-grid\`, \`--gu-chart-1\`..\`--gu-chart-5\`) — NEVER hardcode raw hex/rgb or black \`#000\`/\`#0a0a0a\` fills in widget chrome. Set explicit high-contrast \`fill\` on SVG text (\`#ffffff\` or \`var(--gu-bg)\` on saturated fills, \`var(--gu-text)\` on surfaces). (Inside \`<canvas>\` 2D/WebGL worlds and games, rich custom color/lighting palettes ARE allowed.)
6. **Controls & class quick reference:**
   - Wrap every \`.gu-slider\` in \`<label className="gu-field"><span>Label <output>{val}</output></span><input type="range" className="gu-slider" ... /></label>\` (track fill is automatic).
   - Use \`.gu-tabs\` / \`.gu-segmented\` (\`aria-selected\`/\`aria-pressed\`) for view switches, \`button.gu-chip\` (\`aria-pressed\`) inside \`.gu-chips\` for filters/presets, \`.gu-choice\` for selectable tiles, and \`.gu-table-wrap > .gu-table\` (\`className="num"\` on numeric cols). Format numbers with \`Intl.NumberFormat\`; keep sentence case.
   - *Layout:* \`gu-root\`, \`gu-header\`, \`gu-stack\` (\`gu-col\`), \`gu-stack-sm\`, \`gu-row\`, \`gu-chips\`, \`gu-spacer\`, \`gu-divider\`, \`gu-grid\`, \`gu-split\`, \`gu-grid-2\`, \`gu-grid-3\`, \`gu-grid-4\`, \`gu-card\` (\`is-selected\`), \`gu-panel\`
   - *Stage & Touch:* \`gu-stage\`, \`gu-game-stage\`, \`gu-stage-hud\`, \`gu-hud-pill\`, \`gu-canvas-interactive\`, \`gu-touch-controls\`, \`gu-touch-bar\`, \`gu-touch-group\`, \`gu-touch-btn\`, \`gu-touch-btn-primary\`, \`gu-touch-btn-round\`, \`gu-dpad\`, \`gu-kbd\`, \`gu-svg\`
   - *Type:* \`gu-title\`, \`gu-subtitle\`, \`gu-body\`, \`gu-caption\`, \`gu-strong\`, \`gu-mono\`, \`gu-dim\`
   - *Controls:* \`gu-btn\`, \`gu-btn-primary\`, \`gu-btn-ghost\`, \`gu-btn-sm\`, \`gu-tabs\` (\`gu-segmented\`), \`gu-choice\`, \`gu-field\`, \`gu-slider\`, \`gu-input\`, \`gu-select\`, \`gu-textarea\`, \`gu-toggle\`, \`gu-chip\`, \`gu-badge\` (\`-ok\`/\`-warn\`/\`-danger\`), \`gu-progress\`
   - *Data:* \`gu-kpi\` (\`gu-kpis\`) / \`gu-kpi-item\` / \`gu-kpi-value\` / \`gu-kpi-label\`, \`gu-table-wrap\` / \`gu-table\`, \`gu-bars\` / \`gu-bar\` / \`gu-bar-label\` / \`gu-bar-track\` / \`gu-bar-value\`, \`gu-legend\` / \`gu-swatch\`

## Pre-\`widget_set\` 5-point craft check
1. **Live controls:** Every button, tab, preset, form, slider, and keyboard/touch control is wired to real state/visual updates.
2. **Exact math & safe bounds:** Unit consistency, clamped \`dt = Math.min((now - prev) / 1000, 0.05)\`, closed-curve modulo \`((u % 1) + 1) % 1\`, and \`Math.max(1, r)\` on canvas radii.
3. **Tight cohesive TSX with \`"indirect/kit"\`:** Reach for \`usePersistedState\`, \`cssVar\`, \`useCanvas2D\`, \`useStopwatch\`/\`useCountdown\`, \`SliderField\`, \`KpiGrid\`, \`SegmentedTabs\`, \`ChipGroup\` FIRST — **~180–340 lines** for tools/dashboards/visualizers, **~240–420 lines** for rich 3D/RPG games, zero bloated boilerplate.
4. **Dual-theme & 390px clean:** \`--gu-*\` tokens in HTML/SVG chrome, \`cssVar\` in Canvas/Chart.js, \`.gu-split\` stage-first (\`2fr\`) / controls-second (\`1fr\`), and zero horizontal overflow at \`390px\`.
5. **Ship on clean \`LINT OK\`:** Emit the \`generative_ui\` fence at the top of your reply right after clean \`LINT OK\` — allow at most ONE targeted update (\`widget_edit\` in Talk mode; file edit + \`widget_set\` in Agentic mode) ONLY if lint reports \`LINT FAILED\` or \`INTERACTIVE WARNINGS\`.
`,
};
