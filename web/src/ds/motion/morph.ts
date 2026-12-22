import { createEffect, on, onCleanup, untrack, type Accessor } from "solid-js";

import { animate, type Controls } from "./animate";
import { reducedMotion } from "./reduced";
import { motionTokens, tween } from "./tokens";

/**
 * Size morphs. Animating width or height is allowed only when the size IS
 * the information (a panel opening, a label changing), and then on a spring.
 */

/** Expand `el` from 0 to its natural height (opacity together, no overshoot). */
export function expandHeight(el: HTMLElement): Controls {
  const target = el.scrollHeight;
  el.style.overflow = "hidden";
  const controls = animate(
    el,
    { height: `${target}px`, opacity: "1" },
    motionTokens.spring.smooth,
    { from: { height: "0px", opacity: "0" }, clear: ["height", "overflow"] },
  );
  return controls;
}

/** Collapse `el` from its current height to 0; exits are faster. */
export function collapseHeight(el: HTMLElement): Controls {
  const start = el.getBoundingClientRect().height;
  el.style.overflow = "hidden";
  return animate(
    el,
    { height: "0px", opacity: "0" },
    tween.exit,
    { from: { height: `${start}px` } },
  );
}

/**
 * Width that follows new content: when `key` changes (a button label goes
 * from "Save" to "Saving…"), the slot springs from its previous width to the
 * natural width of the new content instead of snapping. Other resizes (late
 * web fonts, parent reflow) are left alone.
 */
export function createMorphWidth(slot: Accessor<HTMLElement | undefined>, key: Accessor<unknown>): void {
  let lastWidth = 0;
  let active: Controls | undefined;
  let gen = 0;
  createEffect(() => {
    const node = slot();
    if (!node || typeof ResizeObserver === "undefined") return;
    lastWidth = node.getBoundingClientRect().width;
    const observer = new ResizeObserver(() => {
      if (!active && !node.style.width) lastWidth = node.getBoundingClientRect().width;
    });
    observer.observe(node);
    onCleanup(() => {
      active?.stop();
      active = undefined;
      observer.disconnect();
    });
  });
  createEffect(on(key, () => {
    const node = slot();
    if (!node || !lastWidth) return;
    const myGen = ++gen;
    const from = active ? node.getBoundingClientRect().width : lastWidth;
    if (active) {
      active.stop();
      active = undefined;
    }
    node.style.width = "";
    const to = node.getBoundingClientRect().width;
    if (Math.abs(to - from) < 0.5) {
      lastWidth = to;
      return;
    }
    const controls = animate(node, { width: `${to}px` }, motionTokens.spring.morph, {
      from: { width: `${from}px` },
      clear: ["width"],
    });
    active = controls;
    void controls.finished.then(() => {
      if (myGen !== gen) return;
      active = undefined;
      lastWidth = node.getBoundingClientRect().width;
    });
  }, { defer: true }));
}

export interface InlineMorphController {
  /** Capture current geometry right before mutating phase DOM, then animate on the next microtask. */
  prepare(): void;
  /** Cancel any in-flight animation and clear temporary inline sizing. */
  cancel(): void;
}

/**
 * Horizontal reveal / collapse morph for inline confirmation controls.
 *
 * Keeps the inner `track` locked to its exact resting width while `root`
 * springs horizontally, so children never wrap onto a second line or flicker
 * ellipsis during intermediate frames. Also detects parent flex-wrap line
 * transitions so opening never teleports lines mid-flight and closing never
 * crushes sibling text on a higher row.
 */
export function createInlineMorph(
  getRoot: () => HTMLElement | undefined,
  getTrack: () => HTMLElement | undefined,
): InlineMorphController {
  let active: Controls | undefined;
  let gen = 0;

  const unlock = (root?: HTMLElement, track?: HTMLElement) => {
    if (root) {
      root.style.width = "";
      root.style.clipPath = "";
      root.style.opacity = "";
      root.style.translate = "";
      delete root.dataset.confirmMorphing;
    }
    if (track) {
      track.style.width = "";
      track.style.maxWidth = "";
      track.style.flexShrink = "";
    }
  };

  const cancel = () => {
    gen++;
    if (active) {
      active.stop();
      active = undefined;
    }
    unlock(getRoot(), getTrack());
  };

  const prepare = () => {
    const root = getRoot();
    if (!root) return;
    const myGen = ++gen;
    const fromRect = root.getBoundingClientRect();
    const from = fromRect.width;
    const fromTop = fromRect.top;

    queueMicrotask(() => {
      if (myGen !== gen) return;
      const curRoot = getRoot();
      const curTrack = getTrack();
      if (!curRoot || !curRoot.isConnected) return;

      // Cancel any active WAAPI animation before measuring, since WAAPI
      // animations sit above inline styles in the CSS cascade.
      if (active) {
        active.stop();
        active = undefined;
      }
      unlock(curRoot, curTrack);

      const toRect = curRoot.getBoundingClientRect();
      const to = toRect.width;
      const toTop = toRect.top;

      if (
        untrack(reducedMotion) ||
        typeof curRoot.animate !== "function" ||
        Math.abs(to - from) < 0.5
      ) {
        return;
      }

      const lineChanged = Math.abs(toTop - fromTop) > 2;

      // Collapsing back onto a higher shared row: settle cleanly without
      // temporarily squeezing sibling text on that row.
      if (lineChanged && to < from) {
        const controls = animate(
          curRoot,
          { opacity: "1", translate: "0px 0px" },
          motionTokens.spring.snappy,
          { from: { opacity: "0.45", translate: "-4px 0px" }, clear: ["opacity", "translate"] },
        );
        active = controls;
        void controls.finished.then(() => {
          if (myGen !== gen) return;
          active = undefined;
        });
        return;
      }

      // Expanding onto a wrapped flex line: if starting at `width: from` would
      // pull the element back up to the previous line and cause a mid-animation
      // jump, keep resting geometry and reveal horizontally via clip-path.
      if (lineChanged && to > from) {
        curRoot.style.width = `${from}px`;
        const probeTop = curRoot.getBoundingClientRect().top;
        curRoot.style.width = "";
        if (Math.abs(probeTop - toTop) > 2) {
          const controls = animate(
            curRoot,
            { clipPath: "inset(-6px -4px -6px 0%)", opacity: "1" },
            motionTokens.spring.morph,
            {
              from: { clipPath: "inset(-6px -4px -6px 100%)", opacity: "0.2" },
              clear: ["clipPath", "opacity"],
            },
          );
          active = controls;
          void controls.finished.then(() => {
            if (myGen !== gen) return;
            active = undefined;
          });
          return;
        }
      }

      const trackTo = curTrack ? curTrack.getBoundingClientRect().width : to;
      if (curTrack) {
        curTrack.style.width = `${trackTo}px`;
        curTrack.style.maxWidth = "none";
        curTrack.style.flexShrink = "0";
      }
      curRoot.dataset.confirmMorphing = "true";

      const controls = animate(
        curRoot,
        { width: `${to}px` },
        motionTokens.spring.morph,
        { from: { width: `${from}px` }, clear: ["width"] },
      );
      active = controls;
      void controls.finished.then(() => {
        if (myGen !== gen) return;
        active = undefined;
        unlock(curRoot, curTrack);
      });
    });
  };

  return { prepare, cancel };
}
