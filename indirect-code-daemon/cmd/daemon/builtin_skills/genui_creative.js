export default {
  name: "genui_creative",
  icon: "iconoven:palette",
  description:
    "Craft guide for music & audio studios (Web Audio synths, drum machines, chord/scale sequencers), graphic/UI design tools (color, contrast, typography, CSS/gradient labs), and interactive drawing, pixel-art, or wireframe canvases.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Audio/Music, Design & Visual Creative Studios (genui_creative)

Build a **tactile creative studio** (**~200–360 lines**) that feels instantly playable and rewarding — synthesizers, step sequencers, chord/scale labs, color/typography/gradient studios, and interactive drawing/wireframe canvases. Reach for \`"indirect/kit"\` FIRST: \`useAudioSynth\` (\`unlock\`, \`tone\`, \`sfx\`, \`noteOn\`, \`noteOff\`, \`allNotesOff\`, \`muted\`, \`toggleMuted\` — built-in compressor, automatic \`window.blur\` note release, and auto-close on unmount!), \`useCanvas2D\` (ResizeObserver + DPR once per real resize), \`SliderField\`, \`SegmentedTabs\`, \`ChipGroup\`, \`usePersistedState\`, and \`cssVar\`.

## 1. High-craft studio patterns & accuracy guardrails
- **Web Audio Synthesizers, Drum Machines & Sequencers:**
  - **Prefer \`useAudioSynth()\` from \`"indirect/kit"\` FIRST** for playable keyboards, pads, and synths: \`noteOn(id, freq, wave?, vol?)\` / \`noteOff(id)\` / \`allNotesOff()\` automatically manage lazy \`AudioContext\` unlock, built-in \`DynamicsCompressorNode\`, stuck-note cleanup on \`window.blur\`, and unmount disposal!
  - For custom lookahead step sequencers / \`AnalyserNode\` oscilloscopes using raw \`AudioContext\`, create/resume strictly inside a user gesture, route through \`DynamicsCompressorNode\`, schedule via \`ctx.currentTime\`, and close on cleanup.
  - **Drum/step pattern bug guard (CRITICAL):** Store 16-step patterns as explicit \`0\`/\`1\` number arrays (\`[1,0,0,0, ...]\`) or \`bitstr.replace(/\\s+/g, "").split("").map(Number)\` — **NEVER \`.split(/\\s+/)\`** (which collapses 16 steps into 4 solid blocks!). Keep short track labels untruncated (\`Kick\`, \`Snare\`, \`Hat\`, \`Clap\`).
  - **Chromatic piano semitone math (CRITICAL):** Map white keys to octave semitones \`[0, 2, 4, 5, 7, 9, 11]\` and black keys to exact semitones **\`C#=1, D#=3, F#=6, G#=8, A#=10\`** (NEVER \`octave*12 + idx + 1\`!), with unique non-duplicate keyboard shortcuts.
  - Include **3–4 musical presets** (\`Lo-Fi\`, \`Synthwave\`, \`House\`, \`Ambient\`), BPM \`SliderField\`, ADSR/filter/swing controls in \`SegmentedTabs\`, playable pads/keys (\`>= 36–44px\` touch targets), and a crisp \`Play\`/\`Stop\` + \`Mute\` bar.
- **Color, Contrast, Typography & Design System Labs:**
  - Live WCAG contrast ratios (exact relative-luminance math + AA/AAA badges), OKLCH/HSL palette generators, modular type scales, shadow/gradient/easing editors with \`<pre>\` CSS output and one-tap \`Attach tokens\` (\`window.__gu.attach\`, since \`navigator.clipboard\` is blocked in the sandbox).
  - Clip repeating pattern/tile SVG previews cleanly inside \`viewBox\` / \`<clipPath>\` so tiles never spill outside bounds.
- **Drawing, Pixel-Art & Wireframe Sketchpads:**
  - Use \`useCanvas2D\` with \`.gu-canvas-interactive\` (or SVG), unified pointer/touch drawing (\`onPointerDown\`/\`Move\`/\`Up\` + \`setPointerCapture\`, \`touchAction: "none"\`), brush/eraser/color tools, bounded undo/redo (<= 20 steps), and \`Attach sketch\` via \`window.__gu.attach({ key: "canvas-sketch", name: "sketch.png", dataUrl: canvas.toDataURL("image/png") })\`.

## 2. Canvas safety, restraint & mobile ergonomics
- **Canvas CSS var guard (CRITICAL):** Always resolve \`--gu-*\` tokens via \`cssVar(name, fallback)\` from \`"indirect/kit"\` BEFORE calling \`CanvasGradient.addColorStop(...)\`, \`fillStyle\`, or \`strokeStyle\` — raw \`"var(--gu-...)"\` throws \`SyntaxError\` on frame 1! Guard canvas radii with \`Math.max(1, r)\`.
- **Stage first, grouped tools:** Give the live canvas, sequencer, or preview 65–80% of attention (\`.gu-split\` puts stage FIRST \`2fr\`, controls SECOND \`1fr\`); group secondary parameters into **2–3 \`SegmentedTabs\`**. \`.gu-title\` <= 6 words, zero essays, \`--gu-*\` chrome tokens, discrete \`usePersistedState\` \`save()\`, and zero overflow at 390px.
`,
};
