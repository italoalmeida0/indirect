import { createSignal, getOwner, onCleanup } from "solid-js";
import type { ChatMessage } from "../types";
import { REASONING_LABELS } from "../constants";
import { stripLeadingSystemPrompt as stripBaseLeadingSystemPrompt } from "../live";

export function timeAgo(ts: number) {
  // Zero/missing timestamps used to render as "20706d" (epoch vs now).
  if (!Number.isFinite(ts) || ts <= 0) return "—";
  const d = Date.now() - ts;
  const m = Math.floor(d / 60000);
  if (m < 1) return "now";
  if (m < 60) return `${m}m`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h}h`;
  const days = Math.floor(h / 24);
  return `${days}d`;
}

/** Human-friendly relative timestamp for message footers (`just now`, `4m ago`, `2h ago`, `21d ago`, `1y ago`). */
export function relativeTimeAgo(ts: number, now = Date.now()): string {
  if (!Number.isFinite(ts) || ts <= 0) return "";
  const ref = Number.isFinite(now) ? now : Date.now();
  const diffMs = Math.max(0, ref - ts);
  const secs = Math.floor(diffMs / 1000);
  if (secs < 60) return "just now";
  const mins = Math.floor(secs / 60);
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.floor(hours / 24);
  if (days < 365) return `${days}d ago`;
  const years = Math.floor(days / 365);
  return `${years}y ago`;
}

let exactTimestampFormatter: Intl.DateTimeFormat | null = null;

/** Locale-aware exact timestamp string for hover tooltips (`dateStyle: "medium"`, `timeStyle: "short"`). */
export function formatExactTimestamp(ts: number): string {
  if (!Number.isFinite(ts) || ts <= 0) return "";
  try {
    if (!exactTimestampFormatter) {
      exactTimestampFormatter = new Intl.DateTimeFormat(undefined, {
        dateStyle: "medium",
        timeStyle: "short",
      });
    }
    return exactTimestampFormatter.format(new Date(ts));
  } catch {
    return new Date(ts).toLocaleString();
  }
}

interface SharedClockBucket {
  now: () => number;
  setNow: (v: number) => void;
  refs: number;
  timer: ReturnType<typeof setInterval> | null;
  onVis: (() => void) | null;
}

const relativeClockBuckets = new Map<number, SharedClockBucket>();

/**
 * Ref-counted single shared low-frequency clock hook for relative timestamps.
 * All consumers sharing an interval share ONE `setInterval`, which is torn down
 * automatically when the last subscriber unmounts (zero per-message timers).
 */
export function useRelativeNow(intervalMs = 30_000): () => number {
  if (!getOwner()) return () => Date.now();
  const ms = Number.isFinite(intervalMs) && intervalMs >= 1000 ? Math.floor(intervalMs) : 30_000;
  let bucket = relativeClockBuckets.get(ms);
  if (!bucket) {
    const [now, setNow] = createSignal(Date.now());
    bucket = { now, setNow, refs: 0, timer: null, onVis: null };
    relativeClockBuckets.set(ms, bucket);
  }
  const active = bucket;
  active.refs++;
  if (active.refs === 1) {
    active.setNow(Date.now());
    active.timer = setInterval(() => {
      active.setNow(Date.now());
    }, ms);
    if (typeof document !== "undefined") {
      active.onVis = () => {
        if (!document.hidden) active.setNow(Date.now());
      };
      document.addEventListener("visibilitychange", active.onVis);
    }
  }
  onCleanup(() => {
    active.refs = Math.max(0, active.refs - 1);
    if (active.refs === 0) {
      if (active.timer !== null) {
        clearInterval(active.timer);
        active.timer = null;
      }
      if (active.onVis && typeof document !== "undefined") {
        document.removeEventListener("visibilitychange", active.onVis);
        active.onVis = null;
      }
      relativeClockBuckets.delete(ms);
    }
  });
  return active.now;
}

export function formatDurationSecs(totalSeconds: number) {
  if (!Number.isFinite(totalSeconds)) return "—";
  const total = Math.max(0, Math.floor(totalSeconds));
  const h = Math.floor(total / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  if (h > 0) {
    const parts = [`${h}h`];
    if (m > 0) parts.push(`${m}m`);
    if (s > 0) parts.push(`${s}s`);
    return parts.join(" ");
  }
  if (m > 0) return s > 0 ? `${m}m ${s}s` : `${m}m`;
  return `${s}s`;
}

export function elapsedLabel(ms: number) {
  if (!Number.isFinite(ms)) return "—";
  return formatDurationSecs(Math.floor(ms / 1000));
}

export function formatEffort(lvl: string): string {
  return REASONING_LABELS[lvl.toLowerCase()] || lvl.toUpperCase();
}

export function normalizeEffort(raw: string): string {
  const v = (raw || "").trim().toLowerCase();
  switch (v) {
    case "":
      return "";
    case "no":
    case "false":
    case "disabled":
    case "none":
    case "off":
      return "none";
    case "min":
    case "minimum":
      return "minimum";
    case "low":
      return "low";
    case "med":
    case "medi":
    case "medium":
      return "medium";
    case "hi":
    case "high":
      return "high";
    case "maximum":
    case "xhigh":
      return "xhigh";
    case "max":
      return "max";
    default:
      return v;
  }
}

/**
 * Strips all stacked leading synthetic prompt blocks (`<system-reminder>`,
 * `<system_prompt>`, `<system-warn>`, and defensively `<skill-update>`) from a
 * user message so injected daemon directives never leak into chat bubbles.
 */
export function stripLeadingSystemPrompt(text: string): string {
  let cur = typeof text === "string" ? text : "";
  let changed = true;
  while (changed) {
    changed = false;
    const afterBase = stripBaseLeadingSystemPrompt(cur);
    if (afterBase !== cur) {
      cur = afterBase;
      changed = true;
    }
    const trimmed = cur.trim();
    const skillOpen = /^<skill-update(?:\s[^>]*)?>/i.exec(trimmed);
    if (skillOpen) {
      const closeMatch = /<\/skill-update\s*>/i.exec(trimmed.slice(skillOpen[0].length));
      if (closeMatch) {
        const endIdx = skillOpen[0].length + closeMatch.index + closeMatch[0].length;
        cur = trimmed.slice(endIdx).trim();
        changed = true;
      }
    }
  }
  return cur;
}

export function messageText(m: ChatMessage): string {
  const raw = m.blocks
    .filter((b) => b.type === "text" && b.text)
    .map((b) => b.text as string)
    .join("\n");
  return m.role === "user" ? stripLeadingSystemPrompt(raw) : raw;
}
