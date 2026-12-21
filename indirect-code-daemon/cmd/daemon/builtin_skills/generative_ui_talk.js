import generativeUI from "skill:generative_ui";

export default {
  ...generativeUI,
  name: "generative_ui_talk",
  description: "Generative UI delivery for talk sessions (widgets mounted directly in reply text).",
  usable: "never",
  provides: ["generative_ui", "generative_ui_talk"],
  permissions: {
    ...generativeUI.permissions,
    widget_set: {
      policy: generativeUI.permissions.widget_set,
      args: {
        src_file: "deny",
      },
    },
  },
  body: `## Talk delivery & specialized craft subskills

- **Where the fence lives (CRITICAL):** \`widget_set\` alone renders NOTHING — always emit the \`generative_ui\` fence (with matching \`widget_id:\`) right at the top of your final reply text immediately after \`widget_set\` passes (never in files or tool output). Keep explanations and control tips concisely in your chat reply — NEVER repeat prose paragraphs inside the widget.
- **Persistence hydration:** State saved via \`window.__gu.saveState(obj)\` is **automatically hydrated back into \`export default function App(props)\` AND \`window.__gu.state\` on reload** (\`{ ...fenceDefault, ...saved }\`) — NEVER tell the user that Talk mode cannot read saved initial state!
- **Fast, high-craft iterative workflow (CRITICAL):** NEVER overthink or pre-draft an entire widget or game inside your reasoning before calling a tool — long upfront reasoning loops waste minutes and degrade quality. Follow this exact fast path:
  1. **Load AT MOST ONE domain skill IMMEDIATELY** (< 1s thinking): call \`use_skill({ name: "<name>", once: true })\` on step 1 BEFORE designing the widget. For 95% of requests load ONLY ONE skill — load a 2nd ONLY when genuinely combining two orthogonal APIs (e.g. \`genui_games\` + \`genui_ai_apps\` for an AI opponent). When building an algorithm, graph, or NLP visualizer (\`mnemonist\`, \`graphology\`, \`talisman\`, \`obliterator\`, \`pandemonium\`), load **ONLY** that algorithm skill — NEVER also load \`genui_visualizers\` (core \`generative_ui\` already covers all SVG/Canvas/layout craft!). Similarly, pick ONE of \`genui_business\` or \`genui_dashboards\` — never both.
  2. **Use \`"indirect/kit"\` FIRST & ship fast** with \`widget_set({ id, content, state, test? })\` — prefer \`usePersistedState\`, \`cssVar\`, \`useCanvas2D\`, \`useChart\`, \`useLeafletMap\`, \`useGameLoop\`, \`useGameInput\`, \`useAudioSynth\`, \`useThreeStage\`, \`useStopwatch\`/\`useCountdown\`, \`GameStage\`, \`KpiGrid\`, \`SliderField\`, \`SegmentedTabs\`, \`ChipGroup\` over hand-rolling fragile boilerplate. Keep widgets tight (**~180–340 lines** for tools/dashboards/visualizers, **~240–420 lines** for rich 3D/RPG games). For stateful games/calculators, pass optional inline \`test\` (10–25 lines importing \`App\` or exported helpers from \`"widget"\`) right inside \`widget_set\` to prove core logic invariants in the same lint pass with zero extra turns.
  3. **Ship on clean \`LINT OK\`:** once \`widget_set\` returns clean \`LINT OK\`, **STOP editing and reply immediately** with the \`generative_ui\` fence at the top! Do NOT do unsolicited polish \`widget_edit\` passes.
  4. **At most ONE targeted \`widget_edit\`** (auto-linted at the gateway, also supports \`test\`) ONLY to fix a \`LINT FAILED\` error or \`INTERACTIVE WARNINGS\` reported on save (then reply immediately), OR to evolve the widget when the user asks in a follow-up turn.
- **Authoring & edits:** Create widgets with \`widget_set({ id, content, state, test? })\` and fix lint errors/warnings or follow-up edits with targeted \`widget_edit\` calls (skip separate \`widget_lint\` calls since both auto-lint and accept inline \`test\`). Inspect with \`widget_read\` / \`widget_list\`.
- **Available domain craft & library subskills** (pick the single best match on step 1 via \`use_skill({ name: "<name>", once: true })\`):
  - \`genui_games\` — 2D & 3D playable games (arcade, action, 3D racing, first-person 3D arenas, persistent-world RPGs with save, physics, puzzle, strategy).
  - \`genui_ai_apps\` — AI-powered widgets using \`window.__gu.ai\` (LLM game opponents, live AI RPG NPCs, custom chatbots/harnesses with model & effort pickers, AI tutors/analyzers).
  - \`genui_forms\` — interactive forms, multi-step wizards, configurators, rubrics & structured intake builders syncing live attachments to chat via \`window.__gu.attach\`.
  - \`genui_dashboards\` — airy data dashboards, Chart.js / D3 analytics, Leaflet maps & scenario comparators.
  - \`genui_visualizers\` — general 2D & 3D interactive simulations, orbital/particle/ecological/fractal sandboxes & explanatory models.
  - \`genui_science\` — physics, chemistry, biology, medicine/clinical & mathematics interactive labs with governing equations and real units.
  - \`genui_spatial\` — architecture, true-to-scale 2D floorplans, 3D massing/solar studies, CAD/mechanical cross-sections & GIS/site layouts.
  - \`genui_business\` — finance/valuation/runway models, legal clause comparators & risk matrices, Gantt/roadmap/capacity & decision workbenches.
  - \`genui_education\` — active-recall courses, spaced-repetition flashcards, language/exam drills & step-by-step interactive trainers.
  - \`genui_creative\` — Web Audio synths/sequencers/DAWs, color/typography/design studios & interactive drawing/sketch canvases (exportable via \`attach\`).
  - \`mnemonist\` — built-in \`"mnemonist"\` high-performance data structures & algorithms (heaps/A*, KDTree spatial k-NN, interval trees, tries/SymSpell/BKTree fuzzy search, suffix arrays, BloomFilter/BitSet, LRU caches, union-find, Set algebra).
  - \`graphology\` — built-in \`"graphology"\` / \`"graphology-library"\` graphs, synchronous ForceAtlas2/Force/Noverlap/circular/circlepack layouts, PageRank/betweenness/closeness/HITS, Louvain communities, Dijkstra & graph generators.
  - \`talisman\` — built-in \`"talisman"\` NLP, string/vector metrics (Jaro-Winkler, Damerau-Levenshtein, cosine, Dice, Jaccard), phonetics, stemmers, tokenizers, fuzzy clustering, RAKE & MinHash.
  - \`obliterator\` — built-in \`"obliterator"\` zero-allocation lazy iterator pipelines, combinatorics (\`combinations\`, \`permutations\`, \`powerSet\`), regex \`match\`/\`split\` & \`takeInto\` TypedArray collection.
  - \`pandemonium\` — built-in \`"pandemonium"\` seeded PRNG factories, unbiased Fisher-Yates shuffling, O(log n) cached weighted choice, k-sampling & streaming reservoir samplers.

` + generativeUI.body,
};
