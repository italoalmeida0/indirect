export default {
  name: "genui_science",
  icon: "iconoven:flask",
  description:
    "Craft guide for STEM & clinical interactive labs across physics, chemistry, biology, medicine/pharmacology, and mathematics: genuine governing equations, exact SI/clinical units, live plots, and 3D molecular or field visualizers.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Science, Math & Clinical Labs (genui_science)

Build a **rigorous, hands-on interactive laboratory** (**~200–360 lines**) with genuine governing equations, exact SI/clinical units, and live 2D/3D plots — go straight to \`widget_set\` without over-planning or embedding textbook essays.

## 1. Simulation & mathematical accuracy guardrails (CRITICAL)
- **Always compute clamped \`dt\`:** Inside \`requestAnimationFrame(now)\`, compute \`const dt = Math.min((now - prev) / 1000, 0.05); prev = now;\` (initialize \`prev = now\` on frame 1) — **NEVER pass raw \`rAF\` timestamp \`now\` as \`dt\`!**
- **Verify exact physical geometry & equations:**
  - Double-check apparatus boundaries match the physics (e.g. double-slit interference = **2 distinct apertures** separated by \`d\`, not 1 wide slit).
  - Verify series/waveform formulas and phase consistency (e.g. Fourier series \`a0/2 + Σ(an cos(nωt) + bn sin(nωt))\` — keep DC offset and cos/sin phase synced between epicycles and waveform).
  - Use stable integrators (RK4 / velocity-Verlet) and verify conservation quantities & exact SI/clinical units (\`m/s\`, \`N\`, \`J\`, \`Hz\`, \`Ω\`, \`K\`, \`eV\`, \`mg/L\`).
- **Canvas 2D & Chart.js safety:** Resolve \`--gu-*\` tokens once via \`getComputedStyle(document.documentElement)\` before drawing on Canvas 2D or passing colors to Chart.js (never raw \`"var(--gu-...)"\`). Guard all canvas radii with \`Math.max(1, r)\`.

## 2. Domain patterns
- **Physics & EM:** Kinematics, oscillators, orbits, wave interference/Doppler, Snell/thin-lens optics, PV/Carnot cycles, RLC circuits.
- **Chemistry:** 3D molecules in \`three\` (\`OrbitControls\`, CPK colors: C slate, H white, O red, N blue, S yellow, P orange, halogens green; sphere atoms + cylinder bonds + studio lighting), titration curves, stoichiometry, Arrhenius kinetics.
- **Biology & Clinical:** 1-/2-compartment PK/PD dosing curves with therapeutic window (\`Cmax\`, \`Tmax\`, \`t½\`), SIR/SEIR epidemics, genetics, ECG/action-potential waveforms, tap-to-inspect SVG anatomy. Use a <= 6-word educational caption; put medical caveats in chat prose.
- **Math & Stats:** Calculus/parametric/vector-field explorers, draggable linear-algebra basis vectors, phase portraits, PDF/CDF/p-value distributions, Monte Carlo convergence.

## 3. Layout & controls
- **Stage first (\`.gu-split\` is \`2fr : 1fr\`):** Give the SVG (\`viewBox\` 540–660, margins >= 44px, collision-free labels), DPR Canvas, Chart.js, or \`three\` scene the **FIRST (\`2fr\`)** slot and controls **SECOND (\`1fr\`)**, paired with **3–5 presets** in \`.gu-chips\`.
- **Strict text budget:** \`.gu-title\` <= 6 words, **max 3–4 KPIs** in \`.gu-kpi\` with explicit units, 2–4 primary sliders in \`.gu-grid-2\`, secondary views in **2–3 \`.gu-tabs\`**, zero horizontal overflow at 390px. Persist parameters on discrete user actions via \`window.indirectUi.saveState(...)\` (optional export via \`window.__gu.attach\`).
`,
};
