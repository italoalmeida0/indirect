export default {
  name: "genui_spatial",
  icon: "iconoven:compass",
  description:
    "Craft guide for architecture, interior floorplans, 3D massing & sun/shadow studies, CAD/mechanical cross-sections, and urban/GIS site planners with true-to-scale measurements and direct manipulation.",
  usable: "yolo",
  requiresAny: ["generative_ui_talk", "generative_ui_agentic"],
  body: `# Craft guide: Architecture, CAD, Floorplans & Spatial Design (genui_spatial)

Build a **true-to-scale interactive spatial instrument** — floorplan editors, 3D architectural massing & sunlight studies, mechanical/structural cross-sections, interior layout planners, or urban/site GIS tools — with real physical dimensions, grid snapping, and direct tap/drag manipulation. Reach for \`"indirect/kit"\` FIRST (\`useLeafletMap\`, \`useThreeStage\`, \`useCanvas2D\`, \`usePersistedState\`, \`KpiGrid\`, \`SliderField\`, \`SegmentedTabs\`, \`ChipGroup\`, \`cssVar\`).

## 1. Choose the right spatial canvas
- **2D Architectural Floorplans, Interiors & Site Plans (Interactive SVG or \`useCanvas2D\`):**
  - Maintain ONE canonical physical coordinate scale (e.g. meters, with an optional \`m\` / \`ft\` unit toggle) and snap draggable rooms/furniture/partitions to a crisp grid (e.g. \`0.25m\` or \`0.5m\`).
  - Render clear architectural conventions: thick double-line exterior walls, crisp interior partitions, quarter-circle door swing arcs, window glazing ticks, subtle scale bar + North arrow, clean exterior dimension chains, and centered room labels showing **name + exact computed area (\`18.4 m²\`)** — de-conflicted so labels never clip outside small rooms!
  - Support direct pointer drag (\`onPointerDown\`/\`Move\`/\`Up\` with \`setPointerCapture\`) + tap-to-select + rotate/resize/add/delete controls in a compact inspector panel (works seamlessly on 390px touchscreens and desktop).
- **3D Architectural Massing, Sun/Shadow & Mechanical Assemblies (\`useThreeStage\` + \`three\`):**
  - Mount via \`useThreeStage(containerRef, setup, deps)\` (antialias + DPR<=2 + ResizeObserver + auto-dispose) with \`THREE.OrbitControls\` (\`enableDamping = true\`, \`controls.dispose()\` on cleanup), soft sky/ground hemisphere lighting, \`DirectionalLight\` with real shadow maps (\`shadowMap.enabled = true\`) driven by latitude / date / solar hour sliders (real solar elevation & azimuth math!), subtle ground metric grid, and crisp edge outlines or material contrast so volumes read unmistakably in both light and dark host themes.
  - Keep camera presets (\`Iso\`, \`Top\`, \`South\`, \`Street\`) in 3–4 compact chips inside ONE \`.gu-stage-hud\` or control bar.
- **Urban, Logistics, Real-Estate & GIS Planners (\`useLeafletMap\` from \`"indirect/kit"\` FIRST!):**
  - Use \`const { mapRef, flyTo, fitMarkers } = useLeafletMap(containerRef, { center, zoom, tileStyle, markers, selectedId, onSelect, scrollWheelZoom })\` inside \`.gu-stage\` with explicit height (\`300–360px\`) — pass \`markers: [{ id, lat, lng, title, color?, popup? }]\` directly to \`useLeafletMap\` (NEVER mix manual \`L.map()\` or raw \`L.circleMarker().addTo(null)\` with \`useLeafletMap\`!). It automatically uses verified keyless OSM/Esri tiles, handles \`ResizeObserver\` + \`map.remove()\` cleanup, restyles markers in place while keeping zoom steady on \`selectedId\` changes (**NEVER re-runs \`fitBounds\` on pin click**), returns \`{ mapRef, flyTo, fitMarkers }\` so callers invoke \`flyTo(lat, lng, zoom?)\` explicitly when focusing a pin, and places Leaflet's zoom controls at bottom-right away from any top-left HUD!
  - Layer custom routes/radii/isochrones onto \`mapRef.current\` with Haversine/spherical distance & area readouts. **NEVER use Carto (\`basemaps.cartocdn.com\`), Mapbox, Stamen, or Wikimedia tiles** (they fail or show \`API KEY REQUIRED\` in opaque-origin sandboxes).

## 2. Precision readouts, export & mobile ergonomics
- **Strict text budget:** \`.gu-title\` <= 6 words, **max 3–4 KPIs** (e.g. \`Gross Area\`, \`Net Usable\`, \`Perimeter\`, \`Ratio\`), **3–4 presets** (e.g. \`Studio\`, \`2-Bed\`, \`L-Shape\`), zero architectural essays inside the widget.
- **Save & attach back to chat:** Persist layouts via \`window.indirectUi.saveState(...)\` on discrete drop/edit events. Offer a crisp \`Attach plan\` / \`Update plan\` button calling \`window.__gu.attach({ key: "floorplan", name: "layout.json", content })\` (or canvas PNG via \`dataUrl\`) so the user can edit a room layout visually and send the exact updated dimensions back to you for review, code-compliance checks, or cost estimation!
- **Layout & mobile 390px:** Use \`.gu-split\` (\`2fr : 1fr\` on desktop — ALWAYS put the **spatial stage FIRST (\`2fr\`)** and the compact tabbed \`Element\` / \`Add\` / \`Metrics\` panel **SECOND (\`1fr\`)**, stacking cleanly on 390px screens), keep all interactive handles >= 36–44px touch targets, and ensure zero horizontal overflow.
`,
};
