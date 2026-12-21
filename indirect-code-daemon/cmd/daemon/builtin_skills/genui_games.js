export default {
  name: "genui_games",
  icon: "iconoven:gamepad",
  description:
    "Craft guide for 2D & 3D playable games (arcade, action, 3D track/vehicle racing, first-person 3D arenas, persistent-world RPG/sims with save, physics, puzzle, strategy): crisp rendering, tactile feel, desktop + mobile touch controls, and save persistence.",
  usable: "yolo",
  mode: "talk",
  requires: ["generative_ui_talk"],
  body: `# Craft guide: Playable 2D & 3D Games (genui_games)

Games are exempt from \`.gu-*\` chrome rules — render a **full-bleed (\`width: 100%\`) atmospheric game stage** (\`.gu-game-stage\`) directly at the root (do NOT wrap it inside \`.gu-root\`) so **85–95% of the footprint is the live playable world** (never wrap a game in a cramped box or verbose \`.gu-header\` + tutorial paragraph; put controls/rules briefly in your chat reply).

## 1. Engine, loop & bug-prevention invariants
- **2D arcade, action, platformer, top-down, RPG:** High-DPI 2D \`<canvas>\` sized with \`window.__gu.fitCanvas(canvas)\` (\`ctx.setTransform(dpr, 0, 0, dpr, 0, 0)\` so coordinates stay in CSS px).
- **2D rigid-body physics:** \`matter-js\` (\`Matter.Engine.update(engine, Math.min(dtMs, 33))\`) rendered onto YOUR OWN DPR-scaled 2D \`<canvas>\` with custom gradients, trails, and impact particles.
- **3D racing, flight, first-person arenas, spatial action:** ALWAYS use real \`three\` (WebGL 3D, optionally with \`cannon-es\`, \`world.step(1 / 60, Math.min(dt, 0.05), 3)\`) whenever the user asks for a **3D** game — NEVER fake 3D with flat 2D sprites unless asked for retro 2D/raycasting. Keep the module tight and cohesive (**~240–420 lines**) with real lighting and instant responsiveness.
- **Zero-stutter React boundary:** Keep ALL per-frame state (entities, physics, particles, shake, held keys/touch, phase) in one \`useRef\`; bridge buttons via \`useRef\` callbacks (never \`window.*\`). Clamp \`dt = Math.min((now - last) / 1000, 0.05)\`. NEVER call \`setState\` every frame — sync HUD snapshots only on change or at <= 10 Hz. Clean up rAF, listeners, \`ResizeObserver\`, WebGL resources, and \`AudioContext\` on unmount.
- **Live attract scene on frame 1 (NO dimmed veil, NO control modal):** Render the bright, animated world at 100% clarity immediately on mount. Float ONLY a compact title (<= 4 words) + \`Play\` (or \`Continue\` / \`New\`) pill in upper-center clear of both the hero AND bottom touch controls.
- **Gameplay & geometry guardrails (CRITICAL):**
  1. **Closed spline safety:** Always wrap curve parameter \`u = ((u % 1) + 1) % 1\` before calling \`curve.getPointAt(u)\` or \`getTangentAt(u)\` — Three.js crashes when \`u > 1\` or \`u < 0\`!
  2. **Genuine win/scoring triggers:** Never evaluate pin-knockdown, win, or goal conditions on frame 1 or while idle/settling — require an active player launch/action plus a real displacement, tilt-angle, or impact threshold (never a fragile rest-height \`y < threshold\` check).
  3. **Guaranteed visible player & pieces:** Spawn the player entity \`visible = true\` clearly inside the initial camera frustum (never gate initial visibility behind a \`spawnT > 0\` branch when \`spawnT\` starts at \`0\`). For absolute-positioned grid tiles (2048, sliding/match puzzles), ALWAYS set explicit \`top: 0; left: 0\` alongside \`transform: translate3d(...)\` so tiles never vanish!
  4. **Safe canvas geometry on narrow resizes:** Guard every \`ctx.arc(...)\`, \`createRadialGradient(...)\`, and box dimension with \`Math.max(1, r)\` so resizing to \`390px\` mobile never throws \`IndexSizeError\`, and keep slingshot/launch rigs framed inside \`390px\` viewports.
  5. **Bounded game AI & valid boards:** Cap minimax/alpha-beta search depth (\`<= 3\` ply with node/time budget) so AI turns stay \`< 80ms\` and never stack-overflow, and double-check initial layouts (e.g. standard chess back rank \`R N B Q K B N R\`).

## 2. High-craft game patterns

### A. 3D Track, Vehicle & Camera-Follow Games (\`three\`)
- **Closed-loop world:** Build a smooth circuit (\`THREE.CatmullRomCurve3(pts, true)\`, ALWAYS wrapping \`u = ((u % 1) + 1) % 1\`) sampled into road ribbon + alternating curbs + trackside landmarks, procedural \`CanvasTexture\` asphalt/grass/checker patterns, luminous sky + matching \`THREE.FogExp2\`, and \`HemisphereLight\` + directional key light.
- **Kinesthetics & rivals:** Responsive steering, drift slip angle with visible lean/sparks, boost surge with smooth \`camera.fov\` kick, damped chase camera (\`1 - Math.exp(-k * dt)\`), and spline-following rivals with lateral lane offsets.
- **Compact HUD & touch:** Corner minimap showing loop + player/rival dots, 1–2 tight top-left pills (\`Lap 1/3 · P2 · 118\`), desktop \`WASD\`/Arrows + \`Space\`, and \`.gu-touch-controls\` with bottom-left \`◀\`/\`▶\` steer + bottom-right \`Boost\`/\`Drift\` (auto-throttle on touch).

### B. 3D First-Person Corridor, Arena & Exploration Games
- **Depth & feedback:** Procedural \`CanvasTexture\` walls, clear floor/ceiling contrast, dynamic lighting/fog, animated foreground weapon/tool viewmodel (walk bob, recoil, flash), axis-separated wall-sliding collision, active enemy AI (patrol/chase/attack/hit-flash/particles), crosshair + hitmarker, and corner radar.
- **Sandbox-safe controls (NO pointer-lock dependency):** \`requestPointerLock\` degrades quietly in sandboxes — ALWAYS support pointer-drag anywhere on canvas to turn/aim + \`WASD\` (move/strafe) + \`ArrowLeft\`/\`ArrowRight\` or \`Q\`/\`E\` (turn) + click/\`Space\` (fire/act). Mount \`.gu-touch-controls\` with bottom-left \`.gu-dpad\` + canvas drag-to-aim + bottom-right \`.gu-touch-btn-primary.gu-touch-btn-round\` (\`Fire\`).

### C. Persistent-World / RPG / Simulation Games with Real Save
- **Living world & calm drawer:** Crisp tiled 2D canvas with landmarks, NPCs, enemies/nodes, smooth camera follow, tap-to-move/interact + D-pad/\`WASD\`, floating \`+XP\`/\`+Gold\`/damage popups, and ONE compact bottom drawer with \`.gu-tabs\` (\`Quests\`, \`Bag\`, \`World\`) + feed capped at **max 3 lines**.
- **Real save & restore (\`window.indirectUi.saveState\`):** Use pure \`serializeSave(s)\` (plain JSON <= 64 KB) and \`hydrateSave(props)\` merging \`App(props)\` on mount (saved state automatically hydrates over fence \`state:\` on reload!). Auto-save on discrete milestones (level-up, quest, victory, purchase, zone switch), include a \`Save\` button flashing \`Saved\` and a two-tap \`Reset\` -> \`Confirm?\` calling \`saveState(defaults)\`. Never save per frame or in \`useEffect\`, and never touch \`localStorage\`.

## 3. Visual craft, HUD, touch & fullscreen ergonomics
- **Procedural craft:** Procedural \`CanvasTexture\` / crisp silhouettes, luminous lighting (never murky geometry on pitch black), trails, hit particles, 3–5px damped screen shake, and optional Web Audio SFX (unlocked lazily on first gesture, with a Mute toggle). Resolve \`--gu-*\` tokens via \`getComputedStyle\` if used inside Canvas 2D.
- **Lean HUD & unobstructed corners:** Put ALL top overlays inside ONE \`.gu-stage-hud\` bar with **strictly MAX 2–3 compact frosted \`.gu-hud-pill\` items** (combine stats like \`Lap 1/3 · P2 · 118\`, and put Mute/Pause/Reset inside a frosted \`.gu-hud-pill\`). The host toolbar (Fullscreen, Reload, Inspect, Reset) docks cleanly **ABOVE** the iframe on both desktop and mobile, leaving all stage corners unobstructed — STILL **never add a custom fullscreen (\`⛶\`) button**! Place any minimap below the HUD row (\`top >= 52px\`) and close SVG paths cleanly (\`... + " Z"\`, never trailing \`L Z\`).
- **Auto-adaptive touch controls (\`>= 44px\`):** \`.gu-touch-controls\` **automatically hides on desktop mouse viewports (\`>= 560px\` fine pointer)** and **renders automatically on mobile/touch (\`< 560px\` or coarse pointer)** — so always include clean \`.gu-touch-controls\` (or docked \`.gu-touch-bar\`) without worrying about cluttering desktop! Keep bottom-left to ONE compact cluster (\`.gu-dpad\` OR \`◀\`/\`▶\`) and bottom-right to 1–2 action buttons (\`Fire\`, \`Drift\`/\`Boost\`). Bind held inputs via \`onPointerDown\`/\`Up\`/\`Cancel\`/\`Leave\` updating your held-keys \`useRef\` (plus \`e.preventDefault()\` on \`Arrow*\`/\`Space\` in \`keydown\`).
- **Responsive & fullscreen fill:** Size \`.gu-game-stage\` to \`width: "100%"\` and \`height: isFs ? "100vh" : "clamp(380px, 56vw, 480px)"\` — NEVER use \`vh\` when \`!isFs\`. Subscribe to \`window.__gu.onFullscreen(setIsFs)\`, and attach a \`ResizeObserver\` calling \`renderer.setSize(w, h, false)\` (always \`false\` as 3rd arg) + updating \`camera.aspect = w / h\`.
- **AI opponents & sharing:** For LLM opponents or conversational AI NPCs, ALSO load \`genui_ai_apps\` and use \`window.__gu.ai\` (never stall 60fps loops while awaiting AI). Share board states/replays/screenshots back to chat with \`window.__gu.attach({ key: "game-state", name, content | dataUrl })\`.
`,
};
