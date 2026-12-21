/**
 * Prebuilt Generative UI widget helper kit (`indirect/kit`).
 *
 * Served as a standalone, cacheable ES module at `/api/indirect-code/gen-ui/lib/kit.js`
 * (and mapped in Obscura lint as `"indirect/kit"`). Only `"react"` is imported
 * statically at top level; heavy libraries (`chart.js`, `leaflet`, `three`) are
 * loaded lazily via dynamic `import()` inside their respective hooks so light
 * widgets never pay for unused bundles.
 *
 * Keep this file free of Node-only imports (shared between server routes and
 * browser/test helpers) and free of hardcoded hex colors (design-token check).
 */

export const KIT_MODULE_SPECIFIER = "indirect/kit";

/** @test-hook Named export surface of indirect/kit (for AST validation and import auditing). */
export const KIT_EXPORTS = [
  "cssVar",
  "usePersistedState",
  "useGameLoop",
  "useGameInput",
  "useAudioSynth",
  "useCanvas2D",
  "useThreeStage",
  "useChart",
  "useLeafletMap",
  "useStopwatch",
  "useCountdown",
  "GameStage",
  "KpiGrid",
  "SliderField",
  "SegmentedTabs",
  "ChipGroup",
] as const;

const KIT_MODULE_SOURCE = String.raw`import React, { useState, useEffect, useRef, useCallback, useMemo } from "react";

const h = React.createElement;

function __isPlainObj(v) {
  return !!v && typeof v === "object" && !Array.isArray(v);
}

let __colorProbeCtx = null;
let __colorProbeChecked = false;

function __resolveColorToRgb(val) {
  if (typeof val !== "string") return val;
  const trimmed = val.trim();
  if (!/^(?:oklch|oklab|color-mix)\(/i.test(trimmed)) return trimmed;
  try {
    if (!__colorProbeChecked) {
      __colorProbeChecked = true;
      if (typeof document !== "undefined" && typeof document.createElement === "function") {
        const c = document.createElement("canvas");
        c.width = 1;
        c.height = 1;
        if (typeof c.getContext === "function") {
          __colorProbeCtx = c.getContext("2d", { willReadFrequently: true }) || c.getContext("2d");
        }
      }
    }
    const ctx = __colorProbeCtx;
    if (!ctx || typeof ctx.clearRect !== "function" || typeof ctx.getImageData !== "function") {
      return trimmed;
    }
    ctx.clearRect(0, 0, 1, 1);
    ctx.fillStyle = "rgba(0, 0, 0, 0)";
    ctx.fillStyle = trimmed;
    ctx.fillRect(0, 0, 1, 1);
    const data = ctx.getImageData(0, 0, 1, 1).data;
    if (!data || data.length < 4) return trimmed;
    const a = data[3];
    if (a === 0 && !/\/\s*0(?:\.0+)?\s*\)$/.test(trimmed)) return trimmed;
    if (a === 255) return "rgb(" + data[0] + ", " + data[1] + ", " + data[2] + ")";
    return "rgba(" + data[0] + ", " + data[1] + ", " + data[2] + ", " + +(a / 255).toFixed(3) + ")";
  } catch {
    return trimmed;
  }
}

/**
 * Resolve a live CSS custom property on document.documentElement for Canvas 2D,
 * Chart.js, Three.js, or SVG. Never returns an unresolved var(--...) string.
 */
export function cssVar(name, fallback = "rgb(136, 136, 136)") {
  if (typeof name !== "string" || !name.trim()) return fallback;
  const prop = name.trim().startsWith("--") ? name.trim() : "--" + name.trim();
  try {
    if (typeof document === "undefined" || !document.documentElement || typeof getComputedStyle !== "function") {
      return fallback;
    }
    const cs = getComputedStyle(document.documentElement);
    let val = String(cs.getPropertyValue(prop) || "").trim();
    let depth = 0;
    while (val && depth < 6) {
      const m = /^var\(\s*(--[a-zA-Z0-9_-]+)\s*(?:,\s*([^)]+))?\)$/.exec(val);
      if (!m) break;
      const next = String(cs.getPropertyValue(m[1]) || "").trim();
      val = next || (m[2] ? m[2].trim() : "");
      depth++;
    }
    if (!val || /\bvar\(\s*--/i.test(val)) return fallback;
    return __resolveColorToRgb(val);
  } catch {
    return fallback;
  }
}

function __sanitizeOverDefaults(defaults, source, prev) {
  const base = __isPlainObj(defaults) ? { ...defaults } : {};
  if (!__isPlainObj(source)) return base;
  const out = { ...base };
  for (const k of Object.keys(source)) {
    const val = source[k];
    if (val === undefined) continue;
    if (Object.prototype.hasOwnProperty.call(base, k)) {
      const def = base[k];
      if (typeof def === "number") {
        const n = typeof val === "number"
          ? val
          : (typeof val === "string" && val.trim() !== "" ? Number(val) : NaN);
        if (Number.isFinite(n)) {
          out[k] = n;
        } else {
          const prevVal = prev && typeof prev[k] === "number" && Number.isFinite(prev[k]) ? prev[k] : def;
          out[k] = prevVal;
        }
      } else if (typeof def === "boolean") {
        out[k] = typeof val === "boolean" ? val : def;
      } else if (typeof def === "string") {
        out[k] = typeof val === "string" ? val : String(val);
      } else if (Array.isArray(def)) {
        out[k] = Array.isArray(val) ? val : def;
      } else {
        out[k] = val;
      }
    } else {
      if (typeof val === "number" && !Number.isFinite(val)) continue;
      out[k] = val;
    }
  }
  return out;
}

/**
 * Hydrate widget state safely from initialProps or window.__gu.state over
 * defaults (guarding numeric fields against NaN/Infinity) and expose an
 * explicit save() helper that never fires on mount.
 */
export function usePersistedState(defaults, initialProps) {
  const defaultsRef = useRef(defaults);
  defaultsRef.current = defaults;

  const initRef = useRef(null);
  if (initRef.current === null) {
    const guState = (typeof window !== "undefined" && window.__gu && __isPlainObj(window.__gu.state))
      ? window.__gu.state
      : null;
    const rawSource = __isPlainObj(initialProps)
      ? (guState ? { ...guState, ...initialProps } : initialProps)
      : guState;
    initRef.current = __sanitizeOverDefaults(defaults, rawSource, null);
  }

  const [state, setRawState] = useState(initRef.current);
  const stateRef = useRef(initRef.current);
  stateRef.current = state;

  const setState = useCallback((updater) => {
    const prev = stateRef.current;
    const raw = typeof updater === "function" ? updater(prev) : updater;
    const next = __sanitizeOverDefaults(defaultsRef.current, raw, prev);
    stateRef.current = next;
    setRawState(next);
    return next;
  }, []);

  const save = useCallback((override) => {
    const cur = stateRef.current;
    let payload = cur;
    if (override !== undefined) {
      const candidate = typeof override === "function"
        ? override(cur)
        : (__isPlainObj(override) ? { ...cur, ...override } : override);
      payload = __sanitizeOverDefaults(defaultsRef.current, candidate, cur);
    }
    try {
      if (typeof window !== "undefined" && window.__gu && typeof window.__gu.saveState === "function") {
        window.__gu.saveState(payload);
      }
    } catch {}
    return payload;
  }, []);

  const setAndSave = useCallback((updater) => {
    const next = setState(updater);
    save(next);
    return next;
  }, [setState, save]);

  return [state, setState, save, setAndSave];
}

/**
 * Pause-aware requestAnimationFrame game loop. Keeps latest onTick in a ref so
 * re-renders never tear down rAF, clamps dt to [0, maxDt], and stops ticking
 * completely while paused or inactive.
 */
export function useGameLoop(onTick, opts) {
  const cfg = typeof opts === "boolean" ? { active: opts } : (opts || {});
  const active = cfg.active !== false && !cfg.paused;
  const maxDt = typeof cfg.maxDt === "number" && Number.isFinite(cfg.maxDt) && cfg.maxDt > 0 ? cfg.maxDt : 0.05;

  const tickRef = useRef(onTick);
  tickRef.current = onTick;
  const maxDtRef = useRef(maxDt);
  maxDtRef.current = maxDt;
  const elapsedRef = useRef(0);

  useEffect(() => {
    if (!active) return;
    if (typeof requestAnimationFrame !== "function") return;
    let cancelled = false;
    let rafId = 0;
    let lastTs = null;

    const frame = (ts) => {
      if (cancelled) return;
      const now = typeof ts === "number" && Number.isFinite(ts)
        ? ts
        : (typeof performance !== "undefined" && typeof performance.now === "function" ? performance.now() : Date.now());
      let dt = 0;
      if (lastTs !== null) {
        dt = Math.min(maxDtRef.current, Math.max(0, (now - lastTs) / 1000));
        elapsedRef.current += dt;
      }
      lastTs = now;
      if (typeof tickRef.current === "function") {
        tickRef.current(dt, elapsedRef.current);
      }
      if (!cancelled) {
        rafId = requestAnimationFrame(frame);
      }
    };

    rafId = requestAnimationFrame(frame);
    return () => {
      cancelled = true;
      if (rafId && typeof cancelAnimationFrame === "function") {
        cancelAnimationFrame(rafId);
      }
    };
  }, [active]);
}

function __isEditableTarget(el) {
  if (!el || el.nodeType !== 1) return false;
  const tag = String(el.tagName || "").toUpperCase();
  if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") return true;
  if (el.isContentEditable) return true;
  if (typeof el.getAttribute === "function") {
    const ce = el.getAttribute("contenteditable");
    if (ce === "" || ce === "true" || ce === "plaintext-only") return true;
  }
  if (typeof el.closest === "function" && el.closest("input,textarea,select,[contenteditable='true'],[contenteditable='']")) {
    return true;
  }
  return false;
}

/**
 * Keyboard + touch-hold input controller for games.
 * Ignores modifier shortcuts (Ctrl/Cmd/Alt), ignores text inputs, clears all
 * held keys on blur/visibilitychange, and prevents Arrow/Space page scroll.
 */
export function useGameInput(opts) {
  const cfg = opts || {};
  const active = cfg.active !== false;
  const hasShortcuts = typeof cfg.onPause === "function" || typeof cfg.onRestart === "function";
  const activeRef = useRef(active);
  activeRef.current = active;
  const cbRef = useRef(cfg);
  cbRef.current = cfg;

  const keysRef = useRef({
    left: false,
    right: false,
    up: false,
    down: false,
    space: false,
    shift: false,
  });
  const kbRef = useRef(Object.create(null));
  const holdRef = useRef(Object.create(null));

  const syncKeys = useCallback(() => {
    const kb = kbRef.current;
    const hold = holdRef.current;
    const k = keysRef.current;
    for (const key of Object.keys(k)) k[key] = false;
    for (const key of Object.keys(kb)) {
      if (kb[key]) k[key] = true;
    }
    for (const key of Object.keys(hold)) {
      if (hold[key]) k[key] = true;
    }
    k.left = !!(hold.left || kb.ArrowLeft || kb.KeyA || kb.arrowleft || kb.a);
    k.right = !!(hold.right || kb.ArrowRight || kb.KeyD || kb.arrowright || kb.d);
    k.up = !!(hold.up || kb.ArrowUp || kb.KeyW || kb.arrowup || kb.w);
    k.down = !!(hold.down || kb.ArrowDown || kb.KeyS || kb.arrowdown || kb.s);
    k.space = !!(hold.space || kb.Space || kb[" "]);
    k.shift = !!(hold.shift || kb.ShiftLeft || kb.ShiftRight || kb.shift);
  }, []);

  const clearAll = useCallback(() => {
    kbRef.current = Object.create(null);
    holdRef.current = Object.create(null);
    syncKeys();
  }, [syncKeys]);

  useEffect(() => {
    if (!active) clearAll();
  }, [active, clearAll]);

  useEffect(() => {
    if (!active && !hasShortcuts) {
      clearAll();
      return;
    }
    if (typeof window === "undefined") return;

    const onKeyDown = (e) => {
      if (!e) return;
      if (e.ctrlKey || e.metaKey || e.altKey) return;
      if (__isEditableTarget(e.target)) return;

      const key = typeof e.key === "string" ? e.key : "";
      const low = key.toLowerCase();
      const code = typeof e.code === "string" ? e.code : "";
      const cbs = cbRef.current;

      if ((key === "Escape" || low === "p" || code === "KeyP") && typeof cbs.onPause === "function") {
        if (typeof e.preventDefault === "function") e.preventDefault();
        if (!e.repeat) cbs.onPause();
        return;
      }
      if ((low === "r" || code === "KeyR") && typeof cbs.onRestart === "function") {
        if (typeof e.preventDefault === "function") e.preventDefault();
        if (!e.repeat) cbs.onRestart();
        return;
      }

      if (!activeRef.current) return;

      if (key === " " || code === "Space" || key === "ArrowUp" || key === "ArrowDown" || key === "ArrowLeft" || key === "ArrowRight") {
        if (typeof e.preventDefault === "function") e.preventDefault();
      }

      if (code) kbRef.current[code] = true;
      if (low) kbRef.current[low] = true;
      syncKeys();

      if (e.repeat) return;

      if (typeof cbs.onAction === "function") {
        const canonical = (key === " " || code === "Space")
          ? "space"
          : (key === "ArrowLeft" || code === "KeyA") ? "left"
          : (key === "ArrowRight" || code === "KeyD") ? "right"
          : (key === "ArrowUp" || code === "KeyW") ? "up"
          : (key === "ArrowDown" || code === "KeyS") ? "down"
          : (low || code);
        if (canonical) cbs.onAction(canonical);
      }
    };

    const onKeyUp = (e) => {
      if (!e) return;
      const key = typeof e.key === "string" ? e.key : "";
      const low = key.toLowerCase();
      const code = typeof e.code === "string" ? e.code : "";
      if (code) delete kbRef.current[code];
      if (low) delete kbRef.current[low];
      syncKeys();
    };

    const onBlur = () => { clearAll(); };
    const onVis = () => {
      if (typeof document === "undefined" || document.hidden) clearAll();
    };

    window.addEventListener("keydown", onKeyDown);
    window.addEventListener("keyup", onKeyUp);
    window.addEventListener("blur", onBlur);
    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      document.addEventListener("visibilitychange", onVis);
    }

    return () => {
      window.removeEventListener("keydown", onKeyDown);
      window.removeEventListener("keyup", onKeyUp);
      window.removeEventListener("blur", onBlur);
      if (typeof document !== "undefined" && typeof document.removeEventListener === "function") {
        document.removeEventListener("visibilitychange", onVis);
      }
      clearAll();
    };
  }, [active, hasShortcuts, clearAll, syncKeys]);

  const bindHold = useCallback((actionName) => {
    const name = String(actionName || "");
    const setHold = (pressed) => {
      if (!name) return;
      if (pressed) holdRef.current[name] = true;
      else delete holdRef.current[name];
      syncKeys();
    };
    return {
      onPointerDown: (e) => {
        if (e && typeof e.preventDefault === "function") e.preventDefault();
        setHold(true);
      },
      onPointerUp: (e) => {
        if (e && typeof e.preventDefault === "function") e.preventDefault();
        setHold(false);
      },
      onPointerCancel: () => { setHold(false); },
      onPointerLeave: () => { setHold(false); },
    };
  }, [syncKeys]);

  return useMemo(() => ({ keysRef, bindHold }), [bindHold]);
}

/**
 * Lazy Web Audio synthesizer with DynamicsCompressor master limiter, click-free
 * envelopes, procedural SFX presets, polyphonic note voices, and guaranteed
 * blur + unmount cleanup.
 */
export function useAudioSynth() {
  const [muted, setMutedRaw] = useState(false);
  const mutedRef = useRef(false);
  const ctxRef = useRef(null);
  const masterRef = useRef(null);
  const voicesRef = useRef(new Map());

  const ensureCtx = useCallback(() => {
    try {
      if (!ctxRef.current) {
        const AC = typeof window !== "undefined" && (window.AudioContext || window.webkitAudioContext);
        if (typeof AC !== "function") return null;
        const ctx = new AC();
        const master = ctx.createGain();
        master.gain.value = mutedRef.current ? 0 : 0.85;
        if (typeof ctx.createDynamicsCompressor === "function") {
          const comp = ctx.createDynamicsCompressor();
          try {
            comp.threshold.value = -14;
            comp.knee.value = 18;
            comp.ratio.value = 8;
            comp.attack.value = 0.004;
            comp.release.value = 0.12;
          } catch {}
          const limiter = ctx.createGain();
          limiter.gain.value = 0.9;
          master.connect(comp);
          comp.connect(limiter);
          limiter.connect(ctx.destination);
        } else {
          master.connect(ctx.destination);
        }
        ctxRef.current = ctx;
        masterRef.current = master;
      }
      const ctx = ctxRef.current;
      if (ctx && ctx.state === "suspended" && typeof ctx.resume === "function") {
        const res = ctx.resume();
        if (res && typeof res.catch === "function") res.catch(() => {});
      }
      return ctx;
    } catch {
      return null;
    }
  }, []);

  const stopVoiceEntry = useCallback((entry) => {
    if (!entry) return;
    const ctx = ctxRef.current;
    try {
      const now = ctx && typeof ctx.currentTime === "number" ? ctx.currentTime : 0;
      if (entry.gain && entry.gain.gain) {
        if (typeof entry.gain.gain.cancelScheduledValues === "function") entry.gain.gain.cancelScheduledValues(now);
        if (typeof entry.gain.gain.setTargetAtTime === "function") {
          entry.gain.gain.setTargetAtTime(0.0001, now, 0.015);
        } else if (typeof entry.gain.gain.linearRampToValueAtTime === "function") {
          entry.gain.gain.linearRampToValueAtTime(0.0001, now + 0.04);
        } else {
          entry.gain.gain.value = 0;
        }
      }
      if (entry.osc && typeof entry.osc.stop === "function") {
        entry.osc.stop(now + 0.06);
      }
    } catch {
      try { entry.osc && entry.osc.stop && entry.osc.stop(); } catch {}
    }
  }, []);

  const noteOff = useCallback((id) => {
    const key = String(id);
    const entry = voicesRef.current.get(key);
    if (!entry) return;
    voicesRef.current.delete(key);
    stopVoiceEntry(entry);
  }, [stopVoiceEntry]);

  const allNotesOff = useCallback(() => {
    for (const entry of voicesRef.current.values()) {
      stopVoiceEntry(entry);
    }
    voicesRef.current.clear();
  }, [stopVoiceEntry]);

  const setMuted = useCallback((next) => {
    const val = typeof next === "function" ? !!next(mutedRef.current) : !!next;
    mutedRef.current = val;
    setMutedRaw(val);
    if (val) allNotesOff();
    const master = masterRef.current;
    const ctx = ctxRef.current;
    if (master && master.gain) {
      try {
        const now = ctx && typeof ctx.currentTime === "number" ? ctx.currentTime : 0;
        if (typeof master.gain.setValueAtTime === "function") {
          master.gain.setValueAtTime(val ? 0 : 0.85, now);
        } else {
          master.gain.value = val ? 0 : 0.85;
        }
      } catch {}
    }
  }, [allNotesOff]);

  const toggleMuted = useCallback(() => {
    setMuted(!mutedRef.current);
  }, [setMuted]);

  const unlock = useCallback(() => {
    return !!ensureCtx();
  }, [ensureCtx]);

  const scheduleTone = useCallback((freq, durSec, wave, vol, delaySec, endFreq) => {
    if (mutedRef.current) return;
    if (typeof freq !== "number" || !Number.isFinite(freq) || freq <= 0) return;
    const ctx = ensureCtx();
    const master = masterRef.current;
    if (!ctx || !master) return;
    try {
      const dur = typeof durSec === "number" && Number.isFinite(durSec) && durSec > 0.005 ? Math.min(durSec, 5) : 0.12;
      const safeVol = typeof vol === "number" && Number.isFinite(vol) ? Math.min(0.6, Math.max(0.001, vol)) : 0.22;
      const start = (typeof ctx.currentTime === "number" ? ctx.currentTime : 0) + (delaySec || 0);
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.type = wave || "sine";
      if (typeof osc.frequency.setValueAtTime === "function") {
        osc.frequency.setValueAtTime(freq, start);
        if (typeof endFreq === "number" && Number.isFinite(endFreq) && endFreq > 0 && typeof osc.frequency.exponentialRampToValueAtTime === "function") {
          osc.frequency.exponentialRampToValueAtTime(endFreq, start + dur);
        }
      } else {
        osc.frequency.value = freq;
      }
      const atk = Math.min(0.012, dur * 0.25);
      if (typeof gain.gain.setValueAtTime === "function") {
        gain.gain.setValueAtTime(0.0001, start);
        if (typeof gain.gain.linearRampToValueAtTime === "function") {
          gain.gain.linearRampToValueAtTime(safeVol, start + atk);
        }
        if (typeof gain.gain.exponentialRampToValueAtTime === "function") {
          gain.gain.exponentialRampToValueAtTime(0.0001, start + dur);
        }
      } else {
        gain.gain.value = safeVol;
      }
      osc.connect(gain);
      gain.connect(master);
      osc.onended = () => {
        try { osc.disconnect(); } catch {}
        try { gain.disconnect(); } catch {}
      };
      osc.start(start);
      osc.stop(start + dur + 0.02);
    } catch {}
  }, [ensureCtx]);

  const tone = useCallback((freq, durSec = 0.12, wave = "sine", vol = 0.22) => {
    scheduleTone(freq, durSec, wave, vol, 0, null);
  }, [scheduleTone]);

  const sfx = useCallback((name) => {
    if (mutedRef.current) return;
    switch (name) {
      case "click":
        scheduleTone(660, 0.045, "triangle", 0.16, 0, 420);
        break;
      case "pickup":
        scheduleTone(587.33, 0.08, "triangle", 0.2, 0, 659.25);
        scheduleTone(880, 0.12, "sine", 0.22, 0.065, null);
        break;
      case "jump":
        scheduleTone(220, 0.14, "triangle", 0.22, 0, 540);
        break;
      case "hit":
        scheduleTone(185, 0.13, "sawtooth", 0.24, 0, 62);
        break;
      case "boost":
        scheduleTone(330, 0.09, "triangle", 0.18, 0, 523.25);
        scheduleTone(523.25, 0.13, "sine", 0.2, 0.06, 987.77);
        break;
      case "win":
        scheduleTone(523.25, 0.11, "triangle", 0.2, 0, null);
        scheduleTone(659.25, 0.11, "triangle", 0.2, 0.09, null);
        scheduleTone(783.99, 0.12, "triangle", 0.2, 0.18, null);
        scheduleTone(1046.5, 0.24, "sine", 0.24, 0.27, null);
        break;
      case "lose":
        scheduleTone(392, 0.12, "sawtooth", 0.16, 0, 349.23);
        scheduleTone(329.63, 0.14, "sawtooth", 0.16, 0.11, 261.63);
        scheduleTone(220, 0.24, "triangle", 0.18, 0.23, 146.83);
        break;
      case "chime":
        scheduleTone(523.25, 0.26, "sine", 0.2, 0, null);
        scheduleTone(1046.5, 0.2, "sine", 0.1, 0.02, null);
        break;
      default:
        scheduleTone(440, 0.09, "sine", 0.18, 0, null);
        break;
    }
  }, [scheduleTone]);

  const noteOn = useCallback((id, freq, waveOrOpts = "triangle", vol = 0.2) => {
    if (mutedRef.current) return;
    if (typeof freq !== "number" || !Number.isFinite(freq) || freq <= 0) return;
    const ctx = ensureCtx();
    const master = masterRef.current;
    if (!ctx || !master) return;
    const key = String(id);
    if (voicesRef.current.has(key)) noteOff(key);
    let wave = "triangle";
    let targetVol = vol;
    if (waveOrOpts && typeof waveOrOpts === "object") {
      const optWave = waveOrOpts.wave ?? waveOrOpts.type;
      if (typeof optWave === "string" && optWave) wave = optWave;
      const optVol = waveOrOpts.vol ?? waveOrOpts.gain;
      if (typeof optVol === "number" && Number.isFinite(optVol)) targetVol = optVol;
    } else if (typeof waveOrOpts === "string" && waveOrOpts) {
      wave = waveOrOpts;
    }
    try {
      const now = typeof ctx.currentTime === "number" ? ctx.currentTime : 0;
      const safeVol = typeof targetVol === "number" && Number.isFinite(targetVol) ? Math.min(0.5, Math.max(0.001, targetVol)) : 0.2;
      const osc = ctx.createOscillator();
      const gain = ctx.createGain();
      osc.type = wave;
      if (typeof osc.frequency.setValueAtTime === "function") osc.frequency.setValueAtTime(freq, now);
      else osc.frequency.value = freq;
      if (typeof gain.gain.setValueAtTime === "function") {
        gain.gain.setValueAtTime(0.0001, now);
        if (typeof gain.gain.linearRampToValueAtTime === "function") {
          gain.gain.linearRampToValueAtTime(safeVol, now + 0.012);
        }
      } else {
        gain.gain.value = safeVol;
      }
      osc.connect(gain);
      gain.connect(master);
      osc.onended = () => {
        try { osc.disconnect(); } catch {}
        try { gain.disconnect(); } catch {}
      };
      osc.start(now);
      voicesRef.current.set(key, { osc, gain });
    } catch {}
  }, [ensureCtx, noteOff]);

  useEffect(() => {
    const onBlur = () => allNotesOff();
    const onVis = () => {
      if (typeof document === "undefined" || document.hidden) allNotesOff();
    };
    if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
      window.addEventListener("blur", onBlur);
    }
    if (typeof document !== "undefined" && typeof document.addEventListener === "function") {
      document.addEventListener("visibilitychange", onVis);
    }
    return () => {
      if (typeof window !== "undefined" && typeof window.removeEventListener === "function") {
        window.removeEventListener("blur", onBlur);
      }
      if (typeof document !== "undefined" && typeof document.removeEventListener === "function") {
        document.removeEventListener("visibilitychange", onVis);
      }
      allNotesOff();
      const ctx = ctxRef.current;
      ctxRef.current = null;
      masterRef.current = null;
      if (ctx && typeof ctx.close === "function") {
        try {
          const res = ctx.close();
          if (res && typeof res.catch === "function") res.catch(() => {});
        } catch {}
      }
    };
  }, [allNotesOff]);

  return useMemo(() => ({
    unlock,
    tone,
    sfx,
    noteOn,
    noteOff,
    allNotesOff,
    muted,
    setMuted,
    toggleMuted,
  }), [unlock, tone, sfx, noteOn, noteOff, allNotesOff, muted, setMuted, toggleMuted]);
}

/**
 * DPR-aware 2D canvas hook that resizes the backing store ONLY when CSS size or
 * DPR actually changes (zero per-frame reallocation), applies setTransform, and
 * redraws on deps/resize/theme updates.
 */
export function useCanvas2D(canvasRef, draw, deps = []) {
  const drawRef = useRef(draw);
  drawRef.current = draw;
  const sizeRef = useRef({ width: 0, height: 0, dpr: 1 });
  const observedCanvasRef = useRef(null);
  const observerCleanupRef = useRef(null);

  const redraw = useCallback(() => {
    const canvas = canvasRef && canvasRef.current;
    if (!canvas || typeof canvas.getContext !== "function") return;
    const dpr = Math.min(Math.max((typeof window !== "undefined" && window.devicePixelRatio) || 1, 1), 2);
    const rect = typeof canvas.getBoundingClientRect === "function" ? canvas.getBoundingClientRect() : null;
    const parentRect = canvas.parentElement && typeof canvas.parentElement.getBoundingClientRect === "function"
      ? canvas.parentElement.getBoundingClientRect()
      : null;
    const width = Math.max(1, Math.round((rect && rect.width) || canvas.clientWidth || (parentRect && parentRect.width) || 300));
    const height = Math.max(1, Math.round((rect && rect.height) || canvas.clientHeight || (parentRect && parentRect.height) || 200));
    const bw = Math.round(width * dpr);
    const bh = Math.round(height * dpr);
    if (canvas.width !== bw) canvas.width = bw;
    if (canvas.height !== bh) canvas.height = bh;
    sizeRef.current = { width, height, dpr };
    const ctx = canvas.getContext("2d");
    if (!ctx) return;
    if (typeof ctx.setTransform === "function") {
      ctx.setTransform(dpr, 0, 0, dpr, 0, 0);
    }
    if (typeof drawRef.current === "function") {
      drawRef.current(ctx, { width, height, dpr });
    }
  }, [canvasRef]);

  const detachObservers = useCallback(() => {
    if (typeof observerCleanupRef.current === "function") {
      try { observerCleanupRef.current(); } catch {}
      observerCleanupRef.current = null;
    }
    observedCanvasRef.current = null;
  }, []);

  const syncObservers = useCallback(() => {
    const canvas = (canvasRef && canvasRef.current) || null;
    if (canvas === observedCanvasRef.current) return false;
    detachObservers();
    if (!canvas) return false;

    observedCanvasRef.current = canvas;
    let ro = null;
    if (typeof ResizeObserver === "function") {
      ro = new ResizeObserver(() => redraw());
      try { ro.observe(canvas); } catch {}
      if (canvas.parentElement) {
        try { ro.observe(canvas.parentElement); } catch {}
      }
    }
    let mo = null;
    if (typeof MutationObserver === "function" && typeof document !== "undefined" && document.documentElement) {
      mo = new MutationObserver(() => redraw());
      try {
        mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme", "data-accent"] });
      } catch {}
    }
    const onResize = () => redraw();
    if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
      window.addEventListener("resize", onResize);
    }
    observerCleanupRef.current = () => {
      if (ro) try { ro.disconnect(); } catch {}
      if (mo) try { mo.disconnect(); } catch {}
      if (typeof window !== "undefined" && typeof window.removeEventListener === "function") {
        window.removeEventListener("resize", onResize);
      }
    };
    return true;
  }, [canvasRef, detachObservers, redraw]);

  useEffect(() => {
    return () => {
      detachObservers();
    };
  }, [detachObservers]);

  useEffect(() => {
    syncObservers();
    redraw();
  }, [syncObservers, redraw, ...(Array.isArray(deps) ? deps : [])]);

  useEffect(() => {
    if (syncObservers()) {
      redraw();
    }
  });

  return useMemo(() => ({ redraw, sizeRef }), [redraw]);
}

function __disposeThreeMaterial(mat) {
  if (!mat) return;
  for (const k of Object.keys(mat)) {
    const v = mat[k];
    if (v && v.isTexture && typeof v.dispose === "function") {
      try { v.dispose(); } catch {}
    }
  }
  if (typeof mat.dispose === "function") {
    try { mat.dispose(); } catch {}
  }
}

/**
 * Lazy-loaded Three.js WebGL stage with capped DPR, responsive ResizeObserver
 * (setSize(w, h, false) + camera aspect update), and full recursive GPU resource
 * disposal on unmount.
 */
export function useThreeStage(containerRef, setup, deps = []) {
  const setupRef = useRef(setup);
  setupRef.current = setup;

  useEffect(() => {
    const container = containerRef && containerRef.current;
    if (!container) return;
    let cancelled = false;
    let ro = null;
    let userCleanup = null;
    let onUserResize = null;
    let userOnFrame = null;
    let autoRender = true;
    let rafId = 0;
    let scene = null;
    let camera = null;
    let renderer = null;
    let onWinResize = null;

    const measure = () => {
      const rect = typeof container.getBoundingClientRect === "function" ? container.getBoundingClientRect() : null;
      return {
        width: Math.max(1, Math.round((rect && rect.width) || container.clientWidth || 320)),
        height: Math.max(1, Math.round((rect && rect.height) || container.clientHeight || 240)),
      };
    };

    const renderNow = () => {
      if (cancelled || !renderer || !scene || !camera) return;
      if (typeof renderer.render === "function") renderer.render(scene, camera);
    };

    const handleResize = () => {
      if (cancelled || !renderer || !camera) return;
      const { width, height } = measure();
      const dpr = Math.min(Math.max((typeof window !== "undefined" && window.devicePixelRatio) || 1, 1), 2);
      if (typeof renderer.setPixelRatio === "function") renderer.setPixelRatio(dpr);
      if (typeof renderer.setSize === "function") renderer.setSize(width, height, false);
      if ("aspect" in camera) {
        camera.aspect = width / height;
        if (typeof camera.updateProjectionMatrix === "function") camera.updateProjectionMatrix();
      }
      if (typeof onUserResize === "function") onUserResize(width, height);
      if (autoRender) renderNow();
    };

    import("three").then((mod) => {
      if (cancelled) return;
      const THREE = mod && mod.Scene ? mod : (mod && mod.default ? mod.default : mod);
      if (!THREE || !THREE.Scene || !THREE.WebGLRenderer) return;
      const { width, height } = measure();
      scene = new THREE.Scene();
      camera = new THREE.PerspectiveCamera(45, width / height, 0.1, 1000);
      camera.position.set(0, 1.5, 4);
      renderer = new THREE.WebGLRenderer({ antialias: true, alpha: true, powerPreference: "high-performance" });
      const dpr = Math.min(Math.max((typeof window !== "undefined" && window.devicePixelRatio) || 1, 1), 2);
      if (typeof renderer.setPixelRatio === "function") renderer.setPixelRatio(dpr);
      if (typeof renderer.setSize === "function") renderer.setSize(width, height, false);
      const dom = renderer.domElement;
      if (dom && dom.style) {
        dom.style.width = "100%";
        dom.style.height = "100%";
        dom.style.display = "block";
      }
      if (dom && typeof container.appendChild === "function") {
        container.appendChild(dom);
      }

      if (typeof setupRef.current === "function") {
        const ret = setupRef.current({ THREE, scene, camera, renderer, container, width, height });
        if (typeof ret === "function") {
          userCleanup = ret;
        } else if (ret && typeof ret === "object") {
          if (typeof ret.cleanup === "function") userCleanup = ret.cleanup;
          else if (typeof ret.dispose === "function") userCleanup = ret.dispose;
          if (typeof ret.onResize === "function") onUserResize = ret.onResize;
          if (typeof ret.onFrame === "function") userOnFrame = ret.onFrame;
          if (ret.autoRender === false) autoRender = false;
        }
      }

      if (autoRender) renderNow();

      if (typeof userOnFrame === "function" && typeof requestAnimationFrame === "function") {
        let prevTs = 0;
        const step = (ts) => {
          if (cancelled) return;
          const now = typeof ts === "number" && Number.isFinite(ts) ? ts : Date.now();
          const dt = prevTs ? Math.min(Math.max((now - prevTs) / 1000, 0), 0.05) : 1 / 60;
          prevTs = now;
          userOnFrame(dt);
          if (autoRender) renderNow();
          if (!cancelled) rafId = requestAnimationFrame(step);
        };
        rafId = requestAnimationFrame(step);
      }

      if (typeof ResizeObserver === "function") {
        ro = new ResizeObserver(handleResize);
        try { ro.observe(container); } catch {}
      }
      onWinResize = handleResize;
      if (typeof window !== "undefined" && typeof window.addEventListener === "function") {
        window.addEventListener("resize", onWinResize);
      }
    }).catch((err) => {
      if (!cancelled && typeof window !== "undefined" && window.__gu && typeof window.__gu.reportError === "function") {
        window.__gu.reportError(err);
      }
    });

    return () => {
      cancelled = true;
      if (rafId && typeof cancelAnimationFrame === "function") cancelAnimationFrame(rafId);
      if (ro) try { ro.disconnect(); } catch {}
      if (onWinResize && typeof window !== "undefined" && typeof window.removeEventListener === "function") {
        window.removeEventListener("resize", onWinResize);
      }
      if (typeof userCleanup === "function") {
        try { userCleanup(); } catch {}
      }
      if (scene) {
        if (typeof scene.traverse === "function") {
          try {
            scene.traverse((obj) => {
              if (obj && obj.geometry && typeof obj.geometry.dispose === "function") {
                try { obj.geometry.dispose(); } catch {}
              }
              if (obj && obj.material) {
                if (Array.isArray(obj.material)) {
                  for (const m of obj.material) __disposeThreeMaterial(m);
                } else {
                  __disposeThreeMaterial(obj.material);
                }
              }
            });
          } catch {}
        }
        if (scene.background && scene.background.isTexture && typeof scene.background.dispose === "function") {
          try { scene.background.dispose(); } catch {}
        }
        if (scene.environment && scene.environment.isTexture && typeof scene.environment.dispose === "function") {
          try { scene.environment.dispose(); } catch {}
        }
      }
      if (renderer) {
        try { renderer.dispose && renderer.dispose(); } catch {}
        const dom = renderer.domElement;
        if (dom && dom.parentNode) {
          try { dom.parentNode.removeChild(dom); } catch {}
        }
      }
    };
  }, [containerRef, ...deps]);
}

function __readChartColors() {
  return {
    brand: cssVar("--gu-brand", "rgb(56, 189, 174)"),
    text: cssVar("--gu-text", "rgb(235, 235, 235)"),
    textDim: cssVar("--gu-text-muted", "rgb(175, 175, 175)"),
    line: cssVar("--gu-line", "rgb(66, 66, 66)"),
    elev: cssVar("--gu-elev", "rgb(38, 38, 38)"),
    bg: cssVar("--gu-bg", "rgb(28, 28, 28)"),
    ok: cssVar("--gu-ok", "rgb(74, 212, 152)"),
    warn: cssVar("--gu-warn", "rgb(218, 170, 74)"),
    danger: cssVar("--gu-danger", "rgb(230, 96, 118)"),
    accent: cssVar("--gu-accent", "rgb(245, 245, 245)"),
    series: [
      cssVar("--gu-chart-1", "rgb(56, 189, 174)"),
      cssVar("--gu-chart-2", "rgb(176, 134, 238)"),
      cssVar("--gu-chart-3", "rgb(218, 170, 74)"),
      cssVar("--gu-chart-4", "rgb(112, 190, 235)"),
      cssVar("--gu-chart-5", "rgb(175, 175, 175)"),
    ],
  };
}

/**
 * Lazy-loaded Chart.js hook with live theme colors, in-place data/options
 * updates via chart.update("none") (zero destroy/recreate flicker), automatic
 * theme-switch refresh, and clean unmount disposal.
 */
export function useChart(canvasRef, buildConfig, deps = []) {
  const buildRef = useRef(buildConfig);
  buildRef.current = buildConfig;
  const chartRef = useRef(null);
  const boundCanvasRef = useRef(null);
  const ctorRef = useRef(null);
  const mountedRef = useRef(false);

  const syncChart = useCallback(() => {
    const canvas = canvasRef && canvasRef.current;
    if (!canvas) {
      if (chartRef.current && typeof chartRef.current.destroy === "function") {
        try { chartRef.current.destroy(); } catch {}
      }
      chartRef.current = null;
      boundCanvasRef.current = null;
      return;
    }
    const ChartCtor = ctorRef.current;
    if (!ChartCtor || typeof buildRef.current !== "function") return;
    const nextCfg = buildRef.current(__readChartColors());
    if (!nextCfg || typeof nextCfg !== "object") return;

    const existing = chartRef.current;
    if (existing && boundCanvasRef.current === canvas && existing.config && existing.config.type === nextCfg.type) {
      if (nextCfg.data) {
        if (nextCfg.data.labels !== undefined) existing.data.labels = nextCfg.data.labels;
        const nextDs = Array.isArray(nextCfg.data.datasets) ? nextCfg.data.datasets : [];
        if (Array.isArray(existing.data.datasets) && existing.data.datasets.length === nextDs.length) {
          for (let i = 0; i < nextDs.length; i++) {
            Object.assign(existing.data.datasets[i], nextDs[i]);
          }
        } else {
          existing.data.datasets = nextDs;
        }
      }
      if (nextCfg.options) {
        existing.options = nextCfg.options;
      }
      if (typeof existing.update === "function") {
        existing.update("none");
      }
      return;
    }

    if (existing && typeof existing.destroy === "function") {
      try { existing.destroy(); } catch {}
      chartRef.current = null;
      boundCanvasRef.current = null;
    }
    chartRef.current = new ChartCtor(canvas, nextCfg);
    boundCanvasRef.current = canvas;
  }, [canvasRef]);

  useEffect(() => {
    mountedRef.current = true;
    let cancelled = false;
    let mo = null;

    import("chart.js").then((mod) => {
      if (cancelled) return;
      const ChartCtor = (mod && mod.Chart) || (mod && mod.default);
      if (typeof ChartCtor !== "function") return;
      ctorRef.current = ChartCtor;
      syncChart();
      if (typeof MutationObserver === "function" && typeof document !== "undefined" && document.documentElement) {
        mo = new MutationObserver(() => {
          if (!cancelled) syncChart();
        });
        try {
          mo.observe(document.documentElement, { attributes: true, attributeFilter: ["data-theme", "data-accent"] });
        } catch {}
      }
    }).catch((err) => {
      if (!cancelled && typeof window !== "undefined" && window.__gu && typeof window.__gu.reportError === "function") {
        window.__gu.reportError(err);
      }
    });

    return () => {
      cancelled = true;
      mountedRef.current = false;
      if (mo) try { mo.disconnect(); } catch {}
      if (chartRef.current && typeof chartRef.current.destroy === "function") {
        try { chartRef.current.destroy(); } catch {}
      }
      chartRef.current = null;
      boundCanvasRef.current = null;
    };
  }, [canvasRef, syncChart]);

  useEffect(() => {
    if (mountedRef.current && ctorRef.current) {
      syncChart();
    }
  }, deps);

  useEffect(() => {
    const cur = (canvasRef && canvasRef.current) || null;
    if (mountedRef.current && ctorRef.current && boundCanvasRef.current !== cur) {
      syncChart();
    }
  });

  return chartRef;
}

const TILE_LAYERS = {
  osm: {
    url: "https://tile.openstreetmap.org/{z}/{x}/{y}.png",
    attribution: "&copy; OpenStreetMap contributors",
    maxZoom: 19,
  },
  topo: {
    url: "https://server.arcgisonline.com/ArcGIS/rest/services/World_Topo_Map/MapServer/tile/{z}/{y}/{x}",
    attribution: "Tiles &copy; Esri",
    maxZoom: 19,
  },
  satellite: {
    url: "https://server.arcgisonline.com/ArcGIS/rest/services/World_Imagery/MapServer/tile/{z}/{y}/{x}",
    attribution: "Tiles &copy; Esri",
    maxZoom: 19,
  },
};

/**
 * Lazy-loaded Leaflet map hook with keyless OSM / Esri tiles (never Carto),
 * selection-safe marker updates (selectedId never calls fitBounds or cancels
 * flyTo/zoom), ResizeObserver invalidation, and clean unmount disposal.
 */
export function useLeafletMap(containerRef, opts) {
  const cfg = opts || {};
  const mapRef = useRef(null);
  const libRef = useRef(null);
  const tileRef = useRef(null);
  const layerGroupRef = useRef(null);
  const markerMapRef = useRef(new Map());
  const prevMarkerSigRef = useRef("");
  const onSelectRef = useRef(cfg.onSelect);
  onSelectRef.current = cfg.onSelect;
  const markersRef = useRef(cfg.markers || []);
  markersRef.current = Array.isArray(cfg.markers) ? cfg.markers : [];
  const selectedIdRef = useRef(cfg.selectedId ?? null);
  selectedIdRef.current = cfg.selectedId ?? null;
  const autoFitRef = useRef(cfg.autoFit !== false);
  autoFitRef.current = cfg.autoFit !== false;

  const tileStyle = cfg.tileStyle === "topo" || cfg.tileStyle === "satellite" ? cfg.tileStyle : "osm";
  const tileStyleRef = useRef(tileStyle);
  tileStyleRef.current = tileStyle;
  const initialCenterRef = useRef(Array.isArray(cfg.center) && cfg.center.length >= 2 ? cfg.center : [0, 0]);
  const initialZoomRef = useRef(typeof cfg.zoom === "number" && Number.isFinite(cfg.zoom) ? cfg.zoom : 12);
  const scrollWheelZoomRef = useRef(!!cfg.scrollWheelZoom);

  const fitMarkers = useCallback(() => {
    const map = mapRef.current;
    const L = libRef.current;
    const list = markersRef.current;
    if (!map || !L || list.length === 0) return;
    const pts = list
      .filter((m) => m && Number.isFinite(m.lat) && Number.isFinite(m.lng))
      .map((m) => [m.lat, m.lng]);
    if (pts.length === 0) return;
    if (pts.length === 1) {
      if (typeof map.setView === "function") {
        map.setView(pts[0], Math.max((typeof map.getZoom === "function" ? map.getZoom() : 12) || 12, 12));
      }
      return;
    }
    if (typeof L.latLngBounds === "function" && typeof map.fitBounds === "function") {
      map.fitBounds(L.latLngBounds(pts), { padding: [36, 36], maxZoom: 15 });
    }
  }, []);

  const flyTo = useCallback((lat, lng, zoom) => {
    const map = mapRef.current;
    if (!map || !Number.isFinite(lat) || !Number.isFinite(lng)) return;
    const z = typeof zoom === "number" && Number.isFinite(zoom) ? zoom : (typeof map.getZoom === "function" ? map.getZoom() : 13);
    if (typeof map.flyTo === "function") map.flyTo([lat, lng], z, { duration: 0.6 });
    else if (typeof map.setView === "function") map.setView([lat, lng], z);
  }, []);

  const syncMarkers = useCallback(() => {
    const map = mapRef.current;
    const L = libRef.current;
    const group = layerGroupRef.current;
    if (!map || !L || !group) return;

    const list = markersRef.current;
    const sel = selectedIdRef.current == null ? null : String(selectedIdRef.current);
    const sig = list.map((m) => String(m.id) + ":" + m.lat + "," + m.lng + ":" + (m.title || "") + ":" + (m.color || "") + ":" + (m.popup || "")).join("|");
    const brand = cssVar("--gu-brand", "rgb(56, 189, 174)");
    const stroke = cssVar("--gu-bg", "rgb(28, 28, 28)");

    if (sig !== prevMarkerSigRef.current) {
      const prevIds = prevMarkerSigRef.current;
      prevMarkerSigRef.current = sig;
      if (typeof group.clearLayers === "function") group.clearLayers();
      markerMapRef.current.clear();

      for (const m of list) {
        if (!Number.isFinite(m.lat) || !Number.isFinite(m.lng)) continue;
        const idStr = String(m.id);
        const isSel = sel !== null && idStr === sel;
        const baseColor = m.color || brand;
        const layer = typeof L.circleMarker === "function"
          ? L.circleMarker([m.lat, m.lng], {
              radius: isSel ? 10 : 7,
              color: isSel ? cssVar("--gu-accent", "rgb(245, 245, 245)") : stroke,
              fillColor: baseColor,
              fillOpacity: isSel ? 1 : 0.88,
              weight: isSel ? 3 : 2,
            })
          : L.marker([m.lat, m.lng]);

        if (m.popup || m.title) {
          const text = String(m.popup || m.title);
          if (typeof document !== "undefined" && typeof document.createElement === "function") {
            const el = document.createElement("span");
            el.textContent = text;
            if (typeof layer.bindPopup === "function") layer.bindPopup(el);
          } else if (typeof layer.bindPopup === "function") {
            layer.bindPopup(text);
          }
        }
        if (m.title && typeof layer.bindTooltip === "function") {
          const tipText = String(m.title);
          if (typeof document !== "undefined" && typeof document.createElement === "function") {
            const tipEl = document.createElement("span");
            tipEl.textContent = tipText;
            layer.bindTooltip(tipEl, { direction: "top", offset: [0, -8] });
          } else {
            layer.bindTooltip(tipText, { direction: "top", offset: [0, -8] });
          }
        }
        if (typeof layer.on === "function") {
          const rawId = m.id;
          layer.on("click", () => {
            if (typeof onSelectRef.current === "function") onSelectRef.current(rawId);
          });
        }
        layer.addTo(group);
        markerMapRef.current.set(idStr, { layer, baseColor });
      }

      if (autoFitRef.current && list.length > 1 && sig !== prevIds) {
        fitMarkers();
      }
      return;
    }

    // Selection-only update: restyle markers in place WITHOUT fitBounds().
    const accent = cssVar("--gu-accent", "rgb(245, 245, 245)");
    for (const [idStr, rec] of markerMapRef.current.entries()) {
      const isSel = sel !== null && idStr === sel;
      if (typeof rec.layer.setStyle === "function") {
        rec.layer.setStyle({
          radius: isSel ? 10 : 7,
          color: isSel ? accent : stroke,
          fillColor: rec.baseColor,
          fillOpacity: isSel ? 1 : 0.88,
          weight: isSel ? 3 : 2,
        });
      }
      if (isSel && typeof rec.layer.bringToFront === "function") {
        try { rec.layer.bringToFront(); } catch {}
      }
    }
  }, [fitMarkers]);

  const applyTiles = useCallback((styleName) => {
    const map = mapRef.current;
    const L = libRef.current;
    if (!map || !L || typeof L.tileLayer !== "function") return;
    const spec = TILE_LAYERS[styleName] || TILE_LAYERS.osm;
    if (tileRef.current && typeof map.removeLayer === "function") {
      try { map.removeLayer(tileRef.current); } catch {}
    }
    tileRef.current = L.tileLayer(spec.url, {
      attribution: spec.attribution,
      maxZoom: spec.maxZoom,
    }).addTo(map);
  }, []);

  useEffect(() => {
    const container = containerRef && containerRef.current;
    if (!container) return;
    let cancelled = false;
    let ro = null;
    let rafId = 0;

    import("leaflet").then((mod) => {
      if (cancelled) return;
      const L = mod && typeof mod.map === "function" ? mod : (mod && mod.default ? mod.default : mod);
      if (!L || typeof L.map !== "function") return;
      libRef.current = L;
      const map = L.map(container, {
        center: initialCenterRef.current,
        zoom: initialZoomRef.current,
        zoomControl: false,
        scrollWheelZoom: scrollWheelZoomRef.current,
      });
      if (L.control && typeof L.control.zoom === "function") {
        L.control.zoom({ position: "bottomright" }).addTo(map);
      }
      mapRef.current = map;
      layerGroupRef.current = typeof L.layerGroup === "function" ? L.layerGroup().addTo(map) : map;
      applyTiles(tileStyleRef.current);
      syncMarkers();

      if (typeof ResizeObserver === "function") {
        ro = new ResizeObserver(() => {
          if (rafId && typeof cancelAnimationFrame === "function") cancelAnimationFrame(rafId);
          const invalidate = () => {
            rafId = 0;
            if (!cancelled && mapRef.current && typeof mapRef.current.invalidateSize === "function") {
              try { mapRef.current.invalidateSize({ animate: false }); } catch {}
            }
          };
          if (typeof requestAnimationFrame === "function") rafId = requestAnimationFrame(invalidate);
          else invalidate();
        });
        try { ro.observe(container); } catch {}
      }
    }).catch((err) => {
      if (!cancelled && typeof window !== "undefined" && window.__gu && typeof window.__gu.reportError === "function") {
        window.__gu.reportError(err);
      }
    });

    return () => {
      cancelled = true;
      if (rafId && typeof cancelAnimationFrame === "function") cancelAnimationFrame(rafId);
      if (ro) try { ro.disconnect(); } catch {}
      markerMapRef.current.clear();
      prevMarkerSigRef.current = "";
      tileRef.current = null;
      layerGroupRef.current = null;
      if (mapRef.current && typeof mapRef.current.remove === "function") {
        try { mapRef.current.remove(); } catch {}
      }
      mapRef.current = null;
    };
  }, [containerRef]);

  useEffect(() => {
    if (mapRef.current) applyTiles(tileStyle);
  }, [tileStyle, applyTiles]);

  useEffect(() => {
    if (mapRef.current) syncMarkers();
  }, [cfg.markers, cfg.selectedId, cfg.autoFit, syncMarkers]);

  return useMemo(() => ({ mapRef, flyTo, fitMarkers }), [flyTo, fitMarkers]);
}

function __formatStopwatch(ms) {
  const total = Math.max(0, Math.floor(Number.isFinite(ms) ? ms : 0));
  const cs = Math.floor((total % 1000) / 10);
  const sec = Math.floor(total / 1000) % 60;
  const min = Math.floor(total / 60000) % 60;
  const hr = Math.floor(total / 3600000);
  const pad = (n) => String(n).padStart(2, "0");
  return (hr > 0 ? hr + ":" : "") + pad(min) + ":" + pad(sec) + "." + pad(cs);
}

function __formatCountdown(ms) {
  const totalSec = Math.max(0, Math.ceil((Number.isFinite(ms) ? ms : 0) / 1000));
  const sec = totalSec % 60;
  const min = Math.floor(totalSec / 60) % 60;
  const hr = Math.floor(totalSec / 3600);
  const pad = (n) => String(n).padStart(2, "0");
  return (hr > 0 ? hr + ":" : "") + pad(min) + ":" + pad(sec);
}

/**
 * Wall-clock Date.now()-based stopwatch (100% reload-safe; never persists
 * performance.now()). Formats with explicit '.' decimal separator ("00:01.84").
 */
export function useStopwatch(initial) {
  const initState = useMemo(() => {
    const src = __isPlainObj(initial) ? initial : {};
    const baseMs = typeof src.elapsedMs === "number" && Number.isFinite(src.elapsedMs) && src.elapsedMs >= 0 ? src.elapsedMs : 0;
    const running = !!src.running;
    const startedAt = running && typeof src.startedAt === "number" && Number.isFinite(src.startedAt)
      ? src.startedAt
      : (running ? Date.now() : null);
    const laps = Array.isArray(src.laps) ? src.laps.filter((v) => typeof v === "number" && Number.isFinite(v) && v >= 0) : [];
    return { baseMs, running, startedAt, laps };
  }, []);

  const [state, setState] = useState(initState);
  const [now, setNow] = useState(() => Date.now());
  const stateRef = useRef(state);
  stateRef.current = state;

  useEffect(() => {
    if (!state.running) return;
    let cancelled = false;
    let rafId = 0;
    let timerId = 0;
    const tick = () => {
      if (cancelled) return;
      setNow(Date.now());
      if (typeof requestAnimationFrame === "function") {
        rafId = requestAnimationFrame(tick);
      } else {
        timerId = setTimeout(tick, 33);
      }
    };
    if (typeof requestAnimationFrame === "function") rafId = requestAnimationFrame(tick);
    else timerId = setTimeout(tick, 33);
    return () => {
      cancelled = true;
      if (rafId && typeof cancelAnimationFrame === "function") cancelAnimationFrame(rafId);
      if (timerId) clearTimeout(timerId);
    };
  }, [state.running]);

  const computeElapsed = (s, ts) => s.baseMs + (s.running && s.startedAt !== null ? Math.max(0, ts - s.startedAt) : 0);
  const elapsedMs = computeElapsed(state, now);
  const status = state.running ? "running" : (elapsedMs > 0 ? "paused" : "idle");

  const start = useCallback(() => {
    const s = stateRef.current;
    if (s.running) return;
    const ts = Date.now();
    const next = { ...s, running: true, startedAt: ts };
    stateRef.current = next;
    setNow(ts);
    setState(next);
  }, []);

  const pause = useCallback(() => {
    const s = stateRef.current;
    if (!s.running) return;
    const ts = Date.now();
    const total = computeElapsed(s, ts);
    const next = { ...s, baseMs: total, running: false, startedAt: null };
    stateRef.current = next;
    setNow(ts);
    setState(next);
  }, []);

  const toggle = useCallback(() => {
    if (stateRef.current.running) pause();
    else start();
  }, [pause, start]);

  const reset = useCallback(() => {
    const next = { baseMs: 0, running: false, startedAt: null, laps: [] };
    stateRef.current = next;
    setNow(Date.now());
    setState(next);
  }, []);

  const lap = useCallback(() => {
    const s = stateRef.current;
    const ts = Date.now();
    const total = computeElapsed(s, ts);
    if (!s.running && total <= 0) return 0;
    const next = { ...s, laps: [...s.laps, total] };
    stateRef.current = next;
    setNow(ts);
    setState(next);
    return total;
  }, []);

  const snapshot = useCallback(() => {
    const s = stateRef.current;
    return {
      elapsedMs: s.baseMs,
      running: s.running,
      startedAt: s.running ? s.startedAt : null,
      laps: s.laps.slice(),
    };
  }, []);

  return {
    elapsedMs,
    display: __formatStopwatch(elapsedMs),
    status,
    running: state.running,
    laps: state.laps,
    start,
    pause,
    toggle,
    reset,
    lap,
    snapshot,
  };
}

/**
 * Wall-clock Date.now()-based countdown timer (100% reload-safe). Exposes
 * remainingMs, formatted MM:SS display, idle/running/paused/done status, and
 * snapshot() for saveState().
 */
export function useCountdown(durationSec, opts) {
  const cfg = opts || {};
  const totalSec = typeof durationSec === "number" && Number.isFinite(durationSec) && durationSec > 0 ? durationSec : 60;
  const totalMs = Math.round(totalSec * 1000);
  const defaultDurationMsRef = useRef(totalMs);
  defaultDurationMsRef.current = totalMs;
  const onCompleteRef = useRef(cfg.onComplete);
  onCompleteRef.current = cfg.onComplete;

  const initState = useMemo(() => {
    const rem = typeof cfg.remainingMs === "number" && Number.isFinite(cfg.remainingMs) && cfg.remainingMs >= 0
      ? Math.min(totalMs, cfg.remainingMs)
      : totalMs;
    const running = !!(cfg.running || cfg.autoStart) && rem > 0;
    const endsAt = running
      ? (typeof cfg.endsAt === "number" && Number.isFinite(cfg.endsAt) ? cfg.endsAt : Date.now() + rem)
      : null;
    return { totalMs, remainingMs: rem, running, endsAt, completed: rem <= 0, runId: 0 };
  }, []);

  const [state, setState] = useState(initState);
  const [now, setNow] = useState(() => Date.now());
  const stateRef = useRef(state);
  stateRef.current = state;

  useEffect(() => {
    if (!state.running) return;
    let cancelled = false;
    let rafId = 0;
    let timerId = 0;
    const tick = () => {
      if (cancelled) return;
      const ts = Date.now();
      const s = stateRef.current;
      const rem = s.endsAt !== null ? Math.max(0, s.endsAt - ts) : s.remainingMs;
      setNow(ts);
      if (rem <= 0) {
        const done = { ...s, remainingMs: 0, running: false, endsAt: null, completed: true };
        stateRef.current = done;
        setState(done);
        if (!s.completed && typeof onCompleteRef.current === "function") {
          onCompleteRef.current();
        }
        return;
      }
      if (typeof requestAnimationFrame === "function") rafId = requestAnimationFrame(tick);
      else timerId = setTimeout(tick, 50);
    };
    if (typeof requestAnimationFrame === "function") rafId = requestAnimationFrame(tick);
    else timerId = setTimeout(tick, 50);
    return () => {
      cancelled = true;
      if (rafId && typeof cancelAnimationFrame === "function") cancelAnimationFrame(rafId);
      if (timerId) clearTimeout(timerId);
    };
  }, [state.running, state.runId]);

  const remainingMs = state.running && state.endsAt !== null
    ? Math.max(0, state.endsAt - now)
    : state.remainingMs;
  const elapsedMs = Math.max(0, state.totalMs - remainingMs);
  const progress = state.totalMs > 0 ? Math.min(1, Math.max(0, elapsedMs / state.totalMs)) : 1;
  const status = remainingMs <= 0
    ? "done"
    : state.running
      ? "running"
      : (remainingMs < state.totalMs ? "paused" : "idle");

  const start = useCallback(() => {
    const s = stateRef.current;
    if (s.running) return;
    const baseRem = s.remainingMs <= 0 ? s.totalMs : s.remainingMs;
    const ts = Date.now();
    const next = { ...s, remainingMs: baseRem, running: true, endsAt: ts + baseRem, completed: false, runId: (s.runId || 0) + 1 };
    stateRef.current = next;
    setNow(ts);
    setState(next);
  }, []);

  const pause = useCallback(() => {
    const s = stateRef.current;
    if (!s.running) return;
    const ts = Date.now();
    const rem = s.endsAt !== null ? Math.max(0, s.endsAt - ts) : s.remainingMs;
    const next = { ...s, remainingMs: rem, running: false, endsAt: null, completed: rem <= 0 };
    stateRef.current = next;
    setNow(ts);
    setState(next);
  }, []);

  const toggle = useCallback(() => {
    if (stateRef.current.running) pause();
    else start();
  }, [pause, start]);

  const reset = useCallback((nextDurationSec) => {
    const s = stateRef.current;
    const ms = typeof nextDurationSec === "number" && Number.isFinite(nextDurationSec) && nextDurationSec > 0
      ? Math.round(nextDurationSec * 1000)
      : defaultDurationMsRef.current;
    const next = { totalMs: ms, remainingMs: ms, running: false, endsAt: null, completed: false, runId: s.runId || 0 };
    stateRef.current = next;
    setNow(Date.now());
    setState(next);
  }, []);

  const snapshot = useCallback(() => {
    const s = stateRef.current;
    return {
      durationSec: s.totalMs / 1000,
      remainingMs: s.running && s.endsAt !== null ? Math.max(0, s.endsAt - Date.now()) : s.remainingMs,
      running: s.running,
      endsAt: s.running ? s.endsAt : null,
    };
  }, []);

  return {
    remainingMs,
    elapsedMs,
    progress,
    display: __formatCountdown(remainingMs),
    status,
    running: state.running,
    start,
    pause,
    toggle,
    reset,
    snapshot,
  };
}

/* ---------------- Ready-Made UI Components ---------------- */

/**
 * Dark .gu-game-stage shell with non-clipping frosted HUD bar, contextual
 * audio mute and pause buttons (never dead on menu/gameover), Start / Paused /
 * Game Over overlays, and desktop-auto-hiding mobile .gu-touch-controls.
 */
export function GameStage(props) {
  const rawStatus = props.status || "playing";
  const status = rawStatus === "play" ? "playing" : rawStatus;
  const showPause = (status === "playing" && typeof props.onPause === "function")
    || (status === "paused" && (typeof props.onResume === "function" || typeof props.onPause === "function"));
  const showMute = typeof props.onToggleMute === "function";
  const hasHudLeft = props.score !== undefined || props.best !== undefined || props.extraHud != null;
  const hasHud = hasHudLeft || showPause || showMute;
  const showTouch = status === "playing" && (props.touchLeft != null || props.touchRight != null);

  const stageStyle = {
    borderRadius: "var(--gu-radius)",
    minHeight: props.minHeight ?? 340,
    aspectRatio: props.aspectRatio ?? "16 / 10",
    background: "oklch(12% 0.01 255)",
    ...(props.style || {}),
  };

  return h(
    "div",
    {
      className: "gu-game-stage" + (props.className ? " " + props.className : ""),
      style: stageStyle,
      "data-status": status,
    },
    props.children,
    hasHud
      ? h(
          "div",
          { className: "gu-stage-hud" },
          h(
            "div",
            { style: { display: "flex", flexWrap: "wrap", alignItems: "center", gap: 6 } },
            props.score !== undefined
              ? h("span", { className: "gu-hud-pill" }, "Score ", h("strong", { className: "gu-mono" }, String(props.score)))
              : null,
            props.best !== undefined
              ? h("span", { className: "gu-hud-pill" }, "Best ", h("strong", { className: "gu-mono" }, String(props.best)))
              : null,
            props.extraHud || null,
          ),
          (showMute || showPause)
            ? h(
                "div",
                { style: { display: "flex", alignItems: "center", gap: 6 } },
                showMute
                  ? h(
                      "button",
                      {
                        type: "button",
                        className: "gu-hud-pill",
                        "aria-pressed": !!props.muted,
                        "aria-label": props.muted ? "Unmute audio" : "Mute audio",
                        onClick: props.onToggleMute,
                      },
                      props.muted ? "Muted" : "Sound",
                    )
                  : null,
                showPause
                  ? h(
                      "button",
                      {
                        type: "button",
                        className: "gu-hud-pill",
                        "aria-label": status === "paused" ? "Resume game" : "Pause game",
                        onClick: status === "paused" ? (props.onResume || props.onPause) : props.onPause,
                      },
                      status === "paused" ? "Resume" : "Pause",
                    )
                  : null,
              )
            : null,
        )
      : null,
    status === "menu"
      ? h(
          "div",
          {
            className: "gu-stage-overlay",
            style: {
              background: "oklch(10% 0.01 255 / 0.14)",
              backdropFilter: "none",
              WebkitBackdropFilter: "none",
            },
          },
          h(
            "div",
            {
              className: "gu-stage-overlay-card",
              style: {
                background: "oklch(12% 0.01 255 / 0.78)",
                backdropFilter: "blur(8px)",
                WebkitBackdropFilter: "blur(8px)",
              },
            },
            props.title ? h("h2", { className: "gu-title" }, props.title) : null,
            props.subtitle ? h("p", { className: "gu-caption" }, props.subtitle) : null,
            props.controlsHint ? h("p", { className: "gu-caption gu-mono" }, props.controlsHint) : null,
            typeof props.onStart === "function"
              ? h("button", { type: "button", className: "gu-btn-primary", onClick: props.onStart }, props.startLabel || "Play")
              : null,
          ),
        )
      : null,
    status === "paused"
      ? h(
          "div",
          { className: "gu-stage-overlay" },
          h(
            "div",
            { className: "gu-stage-overlay-card" },
            h("h2", { className: "gu-title" }, "Paused"),
            h(
              "div",
              { className: "gu-row", style: { justifyContent: "center" } },
              (typeof props.onResume === "function" || typeof props.onPause === "function")
                ? h("button", { type: "button", className: "gu-btn-primary", onClick: props.onResume || props.onPause }, "Resume")
                : null,
              typeof props.onRestart === "function"
                ? h("button", { type: "button", className: "gu-btn", onClick: props.onRestart }, "Restart")
                : null,
            ),
          ),
        )
      : null,
    status === "gameover"
      ? h(
          "div",
          { className: "gu-stage-overlay" },
          h(
            "div",
            { className: "gu-stage-overlay-card" },
            h("h2", { className: "gu-title" }, props.gameOverTitle || "Game over"),
            props.score !== undefined
              ? h(
                  "p",
                  { className: "gu-body gu-mono" },
                  "Score: " + String(props.score) + (props.best !== undefined ? " · Best: " + String(props.best) : ""),
                )
              : null,
            props.summary || null,
            (typeof props.onRestart === "function" || typeof props.onStart === "function")
              ? h(
                  "button",
                  { type: "button", className: "gu-btn-primary", onClick: props.onRestart || props.onStart },
                  props.restartLabel || "Play again",
                )
              : null,
          ),
        )
      : null,
    showTouch
      ? h(
          "div",
          {
            className: "gu-touch-controls",
            ...(props.alwaysShowTouch ? { "data-always-show": "" } : {}),
          },
          h("div", { className: "gu-touch-group" }, props.touchLeft || null),
          h("div", { className: "gu-touch-group" }, props.touchRight || null),
        )
      : null,
  );
}

const KPI_TONE_COLOR = {
  ok: "var(--gu-ok)",
  warn: "var(--gu-warn)",
  danger: "var(--gu-danger)",
  brand: "var(--gu-brand)",
};

/**
 * Responsive KPI metric card grid using .gu-kpis and .gu-kpi-item tokens.
 */
export function KpiGrid(props) {
  const items = Array.isArray(props.items) ? props.items : [];
  return h(
    "div",
    {
      className: "gu-kpis" + (props.className ? " " + props.className : ""),
      style: props.style,
    },
    items.map((item, i) => {
      const toneColor = item && item.tone ? KPI_TONE_COLOR[item.tone] : undefined;
      return h(
        "div",
        { className: "gu-kpi-item", key: item && item.id != null ? item.id : (item && item.label ? item.label : i) },
        h(
          "span",
          { className: "gu-kpi-value", style: toneColor ? { color: toneColor } : undefined },
          item ? item.value : "",
        ),
        h("span", { className: "gu-kpi-label" }, item ? item.label : ""),
        item && item.sub != null
          ? h("span", { className: "gu-caption", style: { display: "block", margin: "2px 0 0" } }, item.sub)
          : null,
      );
    }),
  );
}

/**
 * Labeled range slider field with tabular <output>, live --p track fill,
 * NaN-safe numeric onChange, and commit-only onCommit (pointerUp/keyUp/blur).
 */
export function SliderField(props) {
  const min = typeof props.min === "number" && Number.isFinite(props.min) ? props.min : 0;
  const max = typeof props.max === "number" && Number.isFinite(props.max) && props.max > min ? props.max : min + 100;
  const step = typeof props.step === "number" && Number.isFinite(props.step) && props.step > 0 ? props.step : 1;
  const val = typeof props.value === "number" && Number.isFinite(props.value) ? props.value : min;
  const ratio = Math.min(1, Math.max(0, (val - min) / (max - min)));
  const fillP = "calc(" + (ratio * 100).toFixed(2) + "% + " + ((0.5 - ratio) * 20).toFixed(2) + "px)";
  const display = typeof props.format === "function"
    ? props.format(val)
    : (String(val) + (props.unit ? String(props.unit) : ""));

  const dirtyRef = useRef(false);

  const emitCommit = (ev) => {
    if (!dirtyRef.current) return;
    dirtyRef.current = false;
    if (typeof props.onCommit !== "function") return;
    const raw = ev && ev.target ? Number(ev.target.value) : val;
    props.onCommit(Number.isFinite(raw) ? raw : val);
  };

  return h(
    "label",
    {
      className: "gu-field" + (props.className ? " " + props.className : ""),
      htmlFor: props.id,
      style: props.style,
    },
    h(
      "span",
      null,
      h("span", null, props.label || ""),
      h("output", null, display),
    ),
    h("input", {
      id: props.id,
      type: "range",
      className: "gu-slider",
      min,
      max,
      step,
      value: val,
      disabled: !!props.disabled,
      style: { "--p": fillP },
      onChange: (ev) => {
        dirtyRef.current = true;
        const next = Number(ev && ev.target ? ev.target.value : val);
        if (Number.isFinite(next) && typeof props.onChange === "function") {
          props.onChange(next);
        }
      },
      onPointerUp: emitCommit,
      onKeyUp: emitCommit,
      onBlur: emitCommit,
    }),
  );
}

function __normalizeOptions(options) {
  if (!Array.isArray(options)) return [];
  const out = [];
  for (let i = 0; i < options.length; i++) {
    const opt = options[i];
    if (opt == null) continue;
    if (typeof opt === "string" || typeof opt === "number") {
      const str = String(opt);
      out.push({ key: str, rawValue: opt, label: str, disabled: false });
    } else if (typeof opt === "object") {
      const raw = opt.value;
      if (raw == null) continue;
      const lbl = opt.label != null ? opt.label : raw;
      out.push({ key: String(raw), rawValue: raw, label: String(lbl), disabled: Boolean(opt.disabled) });
    }
  }
  return out;
}

/**
 * Accessible segmented tab strip using .gu-segmented with role="tablist" and
 * aria-selected state.
 */
export function SegmentedTabs(props) {
  const opts = __normalizeOptions(props.options);
  return h(
    "div",
    {
      className: "gu-segmented" + (props.className ? " " + props.className : ""),
      role: "tablist",
      "aria-label": props.ariaLabel || props.label || undefined,
      style: props.style,
    },
    opts.map((opt) => {
      const selected = props.value != null && String(props.value) === opt.key;
      return h(
        "button",
        {
          key: opt.key,
          type: "button",
          role: "tab",
          "aria-selected": selected,
          className: selected ? "is-active" : undefined,
          disabled: opt.disabled,
          onClick: () => {
            if (!opt.disabled && typeof props.onChange === "function") props.onChange(opt.rawValue);
          },
        },
        opt.label,
      );
    }),
  );
}

/**
 * Accessible chip toggle group using .gu-row and .gu-chip with aria-pressed
 * (supports both single-select and multi-select values, preserving raw types).
 */
export function ChipGroup(props) {
  const opts = __normalizeOptions(props.options);
  const multi = typeof props.multiple === "boolean" ? props.multiple : Array.isArray(props.value);
  const selectedSet = new Set(
    multi
      ? (Array.isArray(props.value) ? props.value.filter((v) => v != null).map(String) : [])
      : (props.value != null ? [String(props.value)] : []),
  );

  return h(
    "div",
    {
      className: "gu-row gu-chips" + (props.className ? " " + props.className : ""),
      role: "group",
      "aria-label": props.ariaLabel || props.label || undefined,
      style: props.style,
    },
    opts.map((opt) => {
      const pressed = selectedSet.has(opt.key);
      return h(
        "button",
        {
          key: opt.key,
          type: "button",
          className: "gu-chip",
          "aria-pressed": pressed,
          disabled: opt.disabled,
          onClick: () => {
            if (opt.disabled || typeof props.onChange !== "function") return;
            if (multi) {
              const cur = Array.isArray(props.value) ? props.value.filter((v) => v != null) : [];
              const next = pressed
                ? cur.filter((v) => String(v) !== opt.key)
                : [...cur, opt.rawValue];
              props.onChange(next);
            } else {
              props.onChange(opt.rawValue);
            }
          },
        },
        opt.label,
      );
    }),
  );
}
`;

export function buildKitModule(): string {
  return KIT_MODULE_SOURCE;
}
