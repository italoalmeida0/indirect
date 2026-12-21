export default {
  name: "genui_creative",
  icon: "iconoven:palette",
  description:
    "Craft guide for music & audio studios (Web Audio synths, drum machines, chord/scale sequencers), graphic/UI design tools (color, contrast, typography, CSS/gradient labs), and interactive drawing, pixel-art, or wireframe canvases.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Audio/Music, Design & Visual Creative Studios (genui_creative)

Build a **tactile creative studio** (**~200–360 lines**) that feels instantly playable and rewarding — synthesizers, step sequencers, chord/scale labs, color/typography/gradient studios, and interactive drawing/wireframe canvases.

## 1. High-craft studio patterns & accuracy guardrails
- **Web Audio Synthesizers, Drum Machines & Sequencers:**
  - Create/resume \`AudioContext\` strictly inside a user gesture (Play/pad click/keydown) and close it in \`useEffect\` cleanup.
  - Use lookahead scheduling (\`ctx.currentTime\`) rather than sloppy \`setInterval\` note triggers; route master output through a \`DynamicsCompressorNode\` + \`AnalyserNode\` driving a 60fps DPR \`<canvas>\` oscilloscope or spectrum visualizer.
  - **Drum/step pattern bug guard (CRITICAL):** Store 16-step patterns as explicit \`0\`/\`1\` number arrays (\`[1,0,0,0, ...]\`) or \`bitstr.replace(/\\s+/g, "").split("").map(Number)\` — **NEVER \`.split(/\\s+/)\`** (which collapses 16 steps into 4 solid blocks!). Keep short track labels untruncated (\`Kick\`, \`Snare\`, \`Hat\`, \`Clap\`).
  - **Chromatic piano semitone math (CRITICAL):** Map white keys to octave semitones \`[0, 2, 4, 5, 7, 9, 11]\` and black keys to exact semitones **\`C#=1, D#=3, F#=6, G#=8, A#=10\`** (NEVER \`octave*12 + idx + 1\`!), with unique non-duplicate keyboard shortcuts.
  - Include **3–4 musical presets** (\`Lo-Fi\`, \`Synthwave\`, \`House\`, \`Ambient\`), BPM slider, ADSR/filter/swing controls in compact tabs, playable pads/keys (\`>= 36–44px\` touch targets), and a crisp \`Play\`/\`Stop\` + \`Mute\` bar.
- **Color, Contrast, Typography & Design System Labs:**
  - Live WCAG contrast ratios (exact relative-luminance math + AA/AAA badges), OKLCH/HSL palette generators, modular type scales, shadow/gradient/easing editors with \`<pre>\` CSS output and one-tap \`Attach tokens\` (\`window.__gu.attach\`, since \`navigator.clipboard\` is blocked in the sandbox).
  - Clip repeating pattern/tile SVG previews cleanly inside \`viewBox\` / \`<clipPath>\` so tiles never spill outside bounds.
- **Drawing, Pixel-Art & Wireframe Sketchpads:**
  - DPR-scaled \`.gu-canvas-interactive\` (or SVG) with unified pointer/touch drawing (\`onPointerDown\`/\`Move\`/\`Up\` + \`setPointerCapture\`, \`touchAction: "none"\`), brush/eraser/color tools, bounded undo/redo (<= 20 steps), and \`Attach sketch\` via \`window.__gu.attach({ key: "canvas-sketch", name: "sketch.png", dataUrl: canvas.toDataURL("image/png") })\`.

## 2. Canvas safety, restraint & mobile ergonomics
- **Canvas CSS var guard (CRITICAL):** Resolve \`--gu-*\` tokens via \`getComputedStyle(document.documentElement)\` BEFORE calling \`CanvasGradient.addColorStop(...)\`, \`fillStyle\`, or \`strokeStyle\` — raw \`"var(--gu-...)"\` throws \`SyntaxError\` on frame 1! Guard canvas radii with \`Math.max(1, r)\`.
- **Stage first, grouped tools:** Give the live canvas, sequencer, or preview 65–80% of attention (\`.gu-split\` puts stage FIRST \`2fr\`, controls SECOND \`1fr\`); group secondary parameters into **2–3 \`.gu-tabs\`**. \`.gu-title\` <= 6 words, zero essays, \`--gu-*\` chrome tokens, discrete \`window.indirectUi.saveState(...)\`, and zero overflow at 390px.
`,
};
