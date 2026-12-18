import { afterAll, afterEach, beforeAll, describe, expect, setSystemTime, test, vi } from "bun:test";
import { readFileSync } from "node:fs";
import { readFile } from "node:fs/promises";
import { join } from "node:path";
import { transformAsync } from "@babel/core";
import tsPreset from "@babel/preset-typescript";
import solidPreset from "babel-preset-solid";
import type { DaemonCommand, DaemonMessage } from "../web/src/indirect-code/daemon-protocol";
import { blockTimestamp, buildRenderBlocks } from "../web/src/indirect-code/transcript";
import {
  appendTextDelta,
  appendToolArgsDelta,
  appendToolResult,
  hashTranscriptPayload,
  mergeAssistantMessage,
  normalizeSessionMessages,
  parseMessageTime,
  upsertToolCall,
} from "../web/src/indirect-code/transcript/updaters";
import type { ChatMessage } from "../web/src/indirect-code/types";
import { formatExactTimestamp, relativeTimeAgo } from "../web/src/indirect-code/utils/format";

const ROOT = join(import.meta.dir, "..");

let createRoot: typeof import("solid-js")["createRoot"];
let createSignal: typeof import("solid-js")["createSignal"];
let createEffect: typeof import("solid-js")["createEffect"];
let createReconciledRenderBlocks: typeof import("../web/src/indirect-code/hooks/createReconciledRenderBlocks")["createReconciledRenderBlocks"];
let createChildInspector: typeof import("../web/src/indirect-code/hooks/useChildInspector")["createChildInspector"];
let useRelativeNow: typeof import("../web/src/indirect-code/utils/format")["useRelativeNow"];
let renderUserMsgActionsSsr: (props: {
  timestamp?: number;
  now?: () => number;
  showFork?: boolean;
  showCopy?: boolean;
  showEdit?: boolean;
}) => string;
let renderAssistantMsgActionsSsr: (props: {
  timestamp?: number;
  now?: () => number;
  duration?: string;
  showFork?: boolean;
  showCopy?: boolean;
  showRegenerate?: boolean;
}) => string;

const SAVED_GLOBAL_KEYS = [
  "document",
  "window",
  "requestAnimationFrame",
  "cancelAnimationFrame",
] as const;
let savedGlobals: Map<string, PropertyDescriptor | undefined> | null = null;
const docListeners = new Map<string, Set<() => void>>();

function installBrowserEnv() {
  if (!savedGlobals) {
    savedGlobals = new Map(
      SAVED_GLOBAL_KEYS.map((key) => [key, Object.getOwnPropertyDescriptor(globalThis, key)]),
    );
  }
  docListeners.clear();
  const root = globalThis as Record<string, any>;
  root.document = {
    hidden: false,
    visibilityState: "visible",
    addEventListener: (ev: string, fn: () => void) => {
      if (!docListeners.has(ev)) docListeners.set(ev, new Set());
      docListeners.get(ev)!.add(fn);
    },
    removeEventListener: (ev: string, fn: () => void) => {
      docListeners.get(ev)?.delete(fn);
    },
  };
  root.window = {
    document: root.document,
    addEventListener: () => {},
    removeEventListener: () => {},
  };
  root.requestAnimationFrame = (cb: FrameRequestCallback) => {
    cb(0);
    return 1;
  };
  root.cancelAnimationFrame = () => {};

  return {
    setHidden(hidden: boolean) {
      root.document.hidden = hidden;
      root.document.visibilityState = hidden ? "hidden" : "visible";
      for (const fn of docListeners.get("visibilitychange") ?? []) fn();
    },
    listenerCount(ev: string) {
      return docListeners.get(ev)?.size ?? 0;
    },
  };
}

beforeAll(async () => {
  installBrowserEnv();
  const solidClientPath = join(ROOT, "node_modules", "solid-js", "dist", "solid.js");
  const solidStorePath = join(ROOT, "node_modules", "solid-js", "store", "dist", "store.js");
  const solidWebPath = join(ROOT, "node_modules", "solid-js", "web", "dist", "web.js");
  const virtualEntryPath = join(ROOT, "web/src/indirect-code/__worker_preview_time_entry__.tsx");
  const entryCode = `
    export { createRoot, createSignal, createEffect } from "solid-js";
    export { createReconciledRenderBlocks } from "./hooks/createReconciledRenderBlocks";
    export { createChildInspector } from "./hooks/useChildInspector";
    export { useRelativeNow } from "./utils/format";
  `;
  const buildRes = await Bun.build({
    entrypoints: [virtualEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-client-worker-preview-harness",
        setup(build) {
          build.onResolve({ filter: /__worker_preview_time_entry__\.tsx$/ }, () => ({
            path: virtualEntryPath,
          }));
          build.onLoad({ filter: /__worker_preview_time_entry__\.tsx$/ }, async () => {
            const out = await transformAsync(entryCode, {
              filename: virtualEntryPath,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? entryCode, loader: "js" };
          });
          build.onResolve({ filter: /^solid-js$/ }, () => ({ path: solidClientPath }));
          build.onResolve({ filter: /^solid-js\/store$/ }, () => ({ path: solidStorePath }));
          build.onResolve({ filter: /^solid-js\/web$/ }, () => ({ path: solidWebPath }));
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__worker_preview_time_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "dom", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              sourceMaps: false,
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? code, loader: "js" };
          });
        },
      },
    ],
  });
  if (!buildRes.success || buildRes.outputs.length === 0) {
    throw new Error(`Failed to bundle client Solid harness: ${JSON.stringify(buildRes.logs)}`);
  }
  const jsText = await buildRes.outputs[0]!.text();
  const mod = await import(`data:text/javascript;base64,${Buffer.from(jsText, "utf8").toString("base64")}`);
  createRoot = mod.createRoot;
  createSignal = mod.createSignal;
  createEffect = mod.createEffect;
  createReconciledRenderBlocks = mod.createReconciledRenderBlocks;
  createChildInspector = mod.createChildInspector;
  useRelativeNow = mod.useRelativeNow;

  // SSR bundle for MsgActions DOM order & hover-container verification
  const ssrEntryPath = join(ROOT, "web/src/indirect-code/__ssr_msg_actions_entry__.tsx");
  const ssrEntryCode = `
    import { renderToString } from "solid-js/web";
    import { UserMsgActions, AssistantMsgActions } from "./components/MsgActions";
    export function renderUserMsgActionsSsr(opts) {
      return renderToString(() => (
        <UserMsgActions
          forking={false}
          canFork={true}
          showFork={opts.showFork}
          showCopy={opts.showCopy !== false}
          showEdit={opts.showEdit}
          copied={false}
          timestamp={opts.timestamp}
          now={opts.now}
          onFork={() => {}}
          onCopy={() => {}}
          onEdit={() => {}}
        />
      ));
    }
    export function renderAssistantMsgActionsSsr(opts) {
      return renderToString(() => (
        <AssistantMsgActions
          forking={false}
          canFork={true}
          showFork={opts.showFork}
          showCopy={opts.showCopy !== false}
          showRegenerate={opts.showRegenerate}
          copied={false}
          duration={opts.duration}
          timestamp={opts.timestamp}
          now={opts.now}
          onFork={() => {}}
          onCopy={() => {}}
          onRegenerate={() => {}}
        />
      ));
    }
  `;
  const ssrRes = await Bun.build({
    entrypoints: [ssrEntryPath],
    target: "bun",
    format: "esm",
    plugins: [
      {
        name: "solid-ssr-msg-actions-harness",
        setup(build) {
          build.onResolve({ filter: /^virtual:icons$/ }, () => ({ path: "virtual:icons", namespace: "virt" }));
          build.onLoad({ filter: /.*/, namespace: "virt" }, () => ({
            contents: "export const registry = {};",
            loader: "js",
          }));
          build.onResolve({ filter: /__ssr_msg_actions_entry__\.tsx$/ }, () => ({ path: ssrEntryPath }));
          build.onLoad({ filter: /__ssr_msg_actions_entry__\.tsx$/ }, async () => {
            const out = await transformAsync(ssrEntryCode, {
              filename: ssrEntryPath,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? ssrEntryCode, loader: "js" };
          });
          build.onLoad({ filter: /\.(js|ts)x$/ }, async (args) => {
            if (args.path.endsWith("__ssr_msg_actions_entry__.tsx")) return undefined;
            const code = await readFile(args.path, "utf8");
            const out = await transformAsync(code, {
              filename: args.path,
              presets: [
                [solidPreset, { generate: "ssr", hydratable: false }],
                [tsPreset, { isTSX: true, allExtensions: true }],
              ],
              sourceMaps: false,
              babelrc: false,
              configFile: false,
            });
            return { contents: out?.code ?? code, loader: "js" };
          });
        },
      },
    ],
  });
  if (!ssrRes.success || ssrRes.outputs.length === 0) {
    throw new Error(`Failed to bundle SSR MsgActions harness: ${JSON.stringify(ssrRes.logs)}`);
  }
  const ssrJs = await ssrRes.outputs[0]!.text();
  const ssrMod = await import(`data:text/javascript;base64,${Buffer.from(ssrJs, "utf8").toString("base64")}`);
  renderUserMsgActionsSsr = ssrMod.renderUserMsgActionsSsr;
  renderAssistantMsgActionsSsr = ssrMod.renderAssistantMsgActionsSsr;
});

afterEach(() => {
  vi.useRealTimers();
  setSystemTime();
});

afterAll(() => {
  if (!savedGlobals) return;
  const g = globalThis as Record<string, unknown>;
  for (const [key, desc] of savedGlobals.entries()) {
    if (desc) {
      Object.defineProperty(globalThis, key, desc);
    } else {
      delete g[key];
    }
  }
  savedGlobals = null;
});

describe("Part B — Message timestamp parsing, formatting, blockTimestamp & shared clock", () => {
  test("parseMessageTime rejects Go zero-time, negative, NaN, and accepts RFC3339Nano / positive ms", () => {
    // Go zero time ("0001-01-01T00:00:00Z") parses to -62135596800000 (truthy!) — must return 0.
    expect(Date.parse("0001-01-01T00:00:00Z")).toBeLessThan(0);
    expect(parseMessageTime("0001-01-01T00:00:00Z")).toBe(0);
    expect(parseMessageTime("0001-01-01T00:00:00.000000000Z")).toBe(0);
    expect(parseMessageTime("1970-01-01T00:00:00Z")).toBe(0);
    expect(parseMessageTime(-1000)).toBe(0);
    expect(parseMessageTime(0)).toBe(0);
    expect(parseMessageTime(Number.NaN)).toBe(0);
    expect(parseMessageTime(Number.POSITIVE_INFINITY)).toBe(0);
    expect(parseMessageTime(Number.NEGATIVE_INFINITY)).toBe(0);
    expect(parseMessageTime("")).toBe(0);
    expect(parseMessageTime("   ")).toBe(0);
    expect(parseMessageTime("not-a-timestamp")).toBe(0);
    expect(parseMessageTime(null)).toBe(0);
    expect(parseMessageTime(undefined)).toBe(0);
    expect(parseMessageTime({})).toBe(0);

    // Accepts RFC3339Nano, timezone offsets, and positive epoch ms
    const rfcNano = "2026-12-18T12:51:23.456789123Z";
    expect(parseMessageTime(rfcNano)).toBe(Date.parse(rfcNano));
    expect(parseMessageTime(rfcNano)).toBeGreaterThan(0);
    expect(parseMessageTime("2026-06-01T09:30:00-03:00")).toBe(Date.parse("2026-06-01T09:30:00-03:00"));
    expect(parseMessageTime(1_700_000_000_000)).toBe(1_700_000_000_000);
  });

  test("normalizeSessionMessages never stamps Date.now() on historical zero-time/orphan tool carriers; live mergeAssistantMessage falls back to Date.now()", () => {
    const normalized = normalizeSessionMessages([
      { id: "u1", role: "user", time: "0001-01-01T00:00:00Z", content: "Old user prompt" },
      { id: "a1", role: "assistant", time: "0001-01-01T00:00:00Z", content: "Old reply" },
      { id: "t1", role: "tool", content: [{ type: "tool_result", call_id: "orphan-call", content: "output" }] },
      { id: "u2", role: "user", time: "2026-12-18T10:00:00.123456789Z", content: "Stamped prompt" },
    ]);

    expect(normalized[0]?.id).toBe("u1");
    expect(normalized[0]?.time).toBe(0);
    expect(normalized[1]?.id).toBe("a1");
    expect(normalized[1]?.time).toBe(0);
    expect(normalized[2]?.id).toBe("u2");
    expect(normalized[2]?.time).toBe(Date.parse("2026-12-18T10:00:00.123456789Z"));

    // Orphan tool carrier created by ensureCarrier without any prior assistant must keep time = 0, not Date.now()
    const orphanOnly = normalizeSessionMessages([
      { id: "t-orphan", role: "tool", content: [{ type: "tool_result", call_id: "c1", content: "ok" }] },
    ]);
    expect(orphanOnly).toHaveLength(1);
    expect(orphanOnly[0]?.time).toBe(0);

    // Live mergeAssistantMessage with valid server timestamp uses server timestamp
    const before = Date.now();
    const withServer = mergeAssistantMessage([], {
      index: 0,
      message: { id: "live-1", role: "assistant", time: "2026-12-18T11:30:00Z", content: [{ text: "Hi" }] },
    });
    expect(withServer[0]?.time).toBe(Date.parse("2026-12-18T11:30:00Z"));

    // Live mergeAssistantMessage with Go zero time falls back to Date.now()
    const fallbackLive = mergeAssistantMessage([], {
      index: 1,
      message: { id: "live-2", role: "assistant", time: "0001-01-01T00:00:00Z", content: [{ text: "Fresh" }] },
    });
    const after = Date.now();
    expect(fallbackLive[0]?.time).toBeGreaterThanOrEqual(before);
    expect(fallbackLive[0]?.time).toBeLessThanOrEqual(after);
  });

  test("relativeTimeAgo & formatExactTimestamp format all ranges and reject invalid timestamps", () => {
    const now = Date.parse("2026-12-18T12:00:00Z");
    const SEC = 1000;
    const MIN = 60 * SEC;
    const HOUR = 60 * MIN;
    const DAY = 24 * HOUR;

    expect(relativeTimeAgo(0, now)).toBe("");
    expect(relativeTimeAgo(-5000, now)).toBe("");
    expect(relativeTimeAgo(Number.NaN, now)).toBe("");
    expect(relativeTimeAgo(Date.parse("0001-01-01T00:00:00Z"), now)).toBe("");

    // Future clock skew clamps cleanly to "just now"
    expect(relativeTimeAgo(now + 5 * SEC, now)).toBe("just now");
    expect(relativeTimeAgo(now, now)).toBe("just now");
    expect(relativeTimeAgo(now - 59 * SEC, now)).toBe("just now");
    expect(relativeTimeAgo(now - 60 * SEC, now)).toBe("1m ago");
    expect(relativeTimeAgo(now - 4 * MIN, now)).toBe("4m ago");
    expect(relativeTimeAgo(now - 59 * MIN, now)).toBe("59m ago");
    expect(relativeTimeAgo(now - 1 * HOUR, now)).toBe("1h ago");
    expect(relativeTimeAgo(now - 2 * HOUR, now)).toBe("2h ago");
    expect(relativeTimeAgo(now - 23 * HOUR, now)).toBe("23h ago");
    expect(relativeTimeAgo(now - 1 * DAY, now)).toBe("1d ago");
    expect(relativeTimeAgo(now - 21 * DAY, now)).toBe("21d ago");
    expect(relativeTimeAgo(now - 364 * DAY, now)).toBe("364d ago");
    expect(relativeTimeAgo(now - 365 * DAY, now)).toBe("1y ago");
    expect(relativeTimeAgo(now - 800 * DAY, now)).toBe("2y ago");

    expect(formatExactTimestamp(0)).toBe("");
    expect(formatExactTimestamp(-1)).toBe("");
    expect(formatExactTimestamp(Number.NaN)).toBe("");
    const exact = formatExactTimestamp(now);
    const expected = new Intl.DateTimeFormat(undefined, {
      dateStyle: "medium",
      timeStyle: "short",
    }).format(new Date(now));
    expect(exact).toBe(expected);
    expect(exact.length).toBeGreaterThan(4);
  });

  test("blockTimestamp handles single messages and series completion-time precedence", () => {
    const tLead = Date.parse("2026-12-18T10:00:00Z");
    const tExtra1 = Date.parse("2026-12-18T10:01:00Z");
    const tExtra2 = Date.parse("2026-12-18T10:02:00Z");
    const tFinal = Date.parse("2026-12-18T10:03:00Z");

    // Single user & assistant
    const singleBlocks = buildRenderBlocks([
      { id: "u1", role: "user", time: tLead, blocks: [{ type: "text", text: "Hello" }] },
      { id: "a1", role: "assistant", time: tExtra1, blocks: [{ type: "text", text: "Hi" }] },
      { id: "u2", role: "user", time: 0, blocks: [{ type: "text", text: "No stamp" }] },
    ]);
    expect(blockTimestamp(singleBlocks[0]!)).toBe(tLead);
    expect(blockTimestamp(singleBlocks[1]!)).toBe(tExtra1);
    expect(blockTimestamp(singleBlocks[2]!)).toBeUndefined();

    // Series with textMsg -> prefers textMsg.time
    const seriesWithText = buildRenderBlocks([
      { id: "s1", role: "assistant", time: tLead, blocks: [{ type: "tool_call", toolId: "c1", toolName: "read" }] },
      { id: "s2", role: "assistant", time: tExtra1, blocks: [{ type: "tool_call", toolId: "c2", toolName: "bash" }] },
      { id: "s3", role: "assistant", time: tFinal, blocks: [{ type: "text", text: "Done." }] },
    ]);
    expect(seriesWithText).toHaveLength(1);
    expect(seriesWithText[0]!.kind).toBe("series");
    expect(blockTimestamp(seriesWithText[0]!)).toBe(tFinal);

    // Series where textMsg has zero/missing time -> falls back to last extras item with time > 0
    const seriesFallbackExtras = buildRenderBlocks([
      { id: "f1", role: "assistant", time: tLead, blocks: [{ type: "tool_call", toolId: "c1", toolName: "read" }] },
      { id: "f2", role: "assistant", time: tExtra2, blocks: [{ type: "tool_call", toolId: "c2", toolName: "bash" }] },
      { id: "f3", role: "assistant", time: 0, blocks: [{ type: "text", text: "Done without stamp." }] },
    ]);
    expect(seriesFallbackExtras[0]!.kind).toBe("series");
    expect(blockTimestamp(seriesFallbackExtras[0]!)).toBe(tExtra2);

    // Series where only lead msg has time > 0 -> falls back to msg.time
    const seriesFallbackLead = buildRenderBlocks([
      { id: "l1", role: "assistant", time: tLead, blocks: [{ type: "tool_call", toolId: "c1", toolName: "read" }] },
      { id: "l2", role: "assistant", time: 0, blocks: [{ type: "tool_call", toolId: "c2", toolName: "bash" }] },
    ]);
    expect(seriesFallbackLead[0]!.kind).toBe("series");
    expect(blockTimestamp(seriesFallbackLead[0]!)).toBe(tLead);
  });

  test("useRelativeNow shares a single ref-counted timer across consumers and cleans up on last unmount", () => {
    vi.useFakeTimers();
    const env = installBrowserEnv();
    const setIntervalSpy = vi.spyOn(globalThis, "setInterval");
    const clearIntervalSpy = vi.spyOn(globalThis, "clearInterval");

    try {
      const startTime = Date.parse("2026-12-18T12:00:00Z");
      setSystemTime(new Date(startTime));

      let dispose1!: () => void;
      let dispose2!: () => void;
      let clock1!: () => number;
      let clock2!: () => number;

      createRoot((d) => {
        dispose1 = d;
        clock1 = useRelativeNow(30_000);
      });
      createRoot((d) => {
        dispose2 = d;
        clock2 = useRelativeNow(30_000);
      });

      // Exactly ONE shared interval and ONE visibilitychange listener for both consumers
      expect(setIntervalSpy).toHaveBeenCalledTimes(1);
      expect(env.listenerCount("visibilitychange")).toBe(1);
      expect(clock1()).toBe(startTime);
      expect(clock2()).toBe(startTime);

      // Advancing 30s ticks both consumers via the single shared clock
      vi.advanceTimersByTime(30_000);
      expect(clock1()).toBe(startTime + 30_000);
      expect(clock2()).toBe(startTime + 30_000);

      // Disposing first consumer keeps shared timer alive
      dispose1();
      expect(clearIntervalSpy).toHaveBeenCalledTimes(0);
      vi.advanceTimersByTime(30_000);
      expect(clock2()).toBe(startTime + 60_000);

      // Returning from hidden tab refreshes immediately
      setSystemTime(new Date(startTime + 120_000));
      env.setHidden(true);
      env.setHidden(false);
      expect(clock2()).toBe(startTime + 120_000);

      // Disposing last consumer tears down interval and visibility listener cleanly
      dispose2();
      expect(clearIntervalSpy).toHaveBeenCalledTimes(1);
      expect(env.listenerCount("visibilitychange")).toBe(0);
    } finally {
      setIntervalSpy.mockRestore();
      clearIntervalSpy.mockRestore();
    }
  });
});

describe("Part A — createReconciledRenderBlocks & useChildInspector parity", () => {
  test("createReconciledRenderBlocks preserves exact proxy identities across text_delta, tool_call/tool_result, and snapshot refreshes", () => {
    installBrowserEnv();

    const ctx = createRoot((dispose) => {
      const [messages, setMessages] = createSignal<ChatMessage[]>([
        { id: "u1", role: "user", turnIndex: 1, srcIdx: 0, time: 1_700_000_000_000, blocks: [{ type: "text", text: "Inspect repo" }] },
        { id: "a1", role: "assistant", turnIndex: 1, srcIdx: 1, time: 1_700_000_005_000, blocks: [{ type: "text", text: "Initial reply" }] },
      ]);
      const [visible, setVisible] = createSignal(true);
      let beforeApplyCalls = 0;

      const reconciled = createReconciledRenderBlocks(messages, {
        enabled: visible,
        onBeforeApply: () => {
          beforeApplyCalls++;
        },
      });

      const initialBlocks = reconciled.blocks();
      expect(initialBlocks).toHaveLength(2);
      const u1Proxy = initialBlocks[0]!;
      const a1Proxy = initialBlocks[1]!;

      // Track <For>-like stability: effect watching u1Proxy's text must NOT re-run as other blocks stream
      let u1MsgReads = 0;
      createEffect(() => {
        void u1Proxy.msg.blocks[0]?.text;
        u1MsgReads++;
      });

      return {
        dispose,
        setMessages,
        setVisible,
        reconciled,
        u1Proxy,
        a1Proxy,
        getU1MsgReads: () => u1MsgReads,
        getBeforeApplyCalls: () => beforeApplyCalls,
      };
    });

    try {
      const { setMessages, setVisible, reconciled, u1Proxy, a1Proxy, getU1MsgReads, getBeforeApplyCalls } = ctx;
      expect(reconciled.lastBlockId()).toBe("a1");
      expect(getU1MsgReads()).toBe(1);

      // 1. Append a new turn and stream multiple text_delta chunks
      setMessages((prev) => [
        ...prev,
        { id: "u2", role: "user", turnIndex: 2, srcIdx: 2, time: 1_700_000_010_000, blocks: [{ type: "text", text: "Run checks" }] },
        { id: "a2", role: "assistant", turnIndex: 2, srcIdx: 3, streaming: true, time: 1_700_000_011_000, blocks: [{ type: "text", text: "Hello" }] },
      ]);
      expect(reconciled.blocks()).toHaveLength(4);
      expect(reconciled.blocks()[0]).toBe(u1Proxy);
      expect(reconciled.blocks()[1]).toBe(a1Proxy);
      const a2Proxy = reconciled.blocks()[3]!;
      expect(reconciled.lastBlockId()).toBe("a2");

      for (const chunk of [" world", " from", " streaming"]) {
        setMessages((prev) => appendTextDelta(prev, chunk, "a2"));
        expect(reconciled.blocks()[0]).toBe(u1Proxy);
        expect(reconciled.blocks()[1]).toBe(a1Proxy);
        expect(reconciled.blocks()[3]).toBe(a2Proxy);
      }
      expect(a2Proxy.msg.blocks[0]?.text).toBe("Hello world from streaming");
      // Historical u1 never re-triggered!
      expect(getU1MsgReads()).toBe(1);

      // 2. Stream a tool-using turn (tool_call -> tool_use_args -> tool_result)
      setMessages((prev) => [
        ...prev,
        { id: "u3", role: "user", turnIndex: 3, srcIdx: 4, blocks: [{ type: "text", text: "Check git" }] },
        { id: "a3", role: "assistant", turnIndex: 3, srcIdx: 5, streaming: true, blocks: [{ type: "tool_call", toolId: "tc1", toolName: "bash", toolArgs: "" }] },
      ]);
      expect(reconciled.blocks()).toHaveLength(6);
      const a3Proxy = reconciled.blocks()[5]!;
      expect(a3Proxy.kind).toBe("series");

      setMessages((prev) => appendToolArgsDelta(prev, "tc1", '{"command":"git status"}', "a3"));
      expect(reconciled.blocks()[5]).toBe(a3Proxy);
      setMessages((prev) => upsertToolCall(prev, "tc1", "bash", { command: "git status" }, "a3"));
      expect(reconciled.blocks()[5]).toBe(a3Proxy);
      setMessages((prev) => appendToolResult(prev, "tc1", "clean", false, 1000, 25, undefined, "a3"));
      expect(reconciled.blocks()[5]).toBe(a3Proxy);
      if (a3Proxy.kind === "series") {
        expect(a3Proxy.units[0]?.result?.toolResult).toBe("clean");
      }

      // 3. Full snapshot refresh with brand-new ChatMessage objects (same IDs) preserves ALL proxies
      setMessages((prev) => prev.map((m) => ({ ...m, blocks: m.blocks.map((b) => ({ ...b })) })));
      expect(reconciled.blocks()[0]).toBe(u1Proxy);
      expect(reconciled.blocks()[1]).toBe(a1Proxy);
      expect(reconciled.blocks()[3]).toBe(a2Proxy);
      expect(reconciled.blocks()[5]).toBe(a3Proxy);
      expect(getU1MsgReads()).toBe(1);

      // 4. Visibility gate pauses reconciliation while hidden, resumes cleanly on visible
      const applyBeforeHide = getBeforeApplyCalls();
      setVisible(false);
      setMessages((prev) => appendTextDelta(prev, " (while hidden)", "a2"));
      expect(getBeforeApplyCalls()).toBe(applyBeforeHide);
      expect(a2Proxy.msg.blocks[0]?.text).toBe("Hello world from streaming");
      setVisible(true);
      expect(getBeforeApplyCalls()).toBeGreaterThan(applyBeforeHide);
      expect(reconciled.blocks()[3]).toBe(a2Proxy);
      expect(a2Proxy.msg.blocks[0]?.text).toBe("Hello world from streaming (while hidden)");
    } finally {
      ctx.dispose();
    }
  });

  test("useChildInspector deduplicates idle snapshots, hydrates mid-turn live state, orders cursors, interns blobs, and gates on document.hidden", () => {
    const env = installBrowserEnv();
    const origCreateUrl = URL.createObjectURL;
    const origRevokeUrl = URL.revokeObjectURL;
    let blobSeq = 0;
    URL.createObjectURL = () => `blob:child-test/${++blobSeq}`;
    URL.revokeObjectURL = () => {};

    try {
      createRoot((dispose) => {
        const sent: DaemonCommand[] = [];
        const inspector = createChildInspector({
          send: (cmd) => sent.push(cmd),
          isOpen: () => true,
          getActiveSessionId: () => "parent-session",
        });

        inspector.inspect("worker-1");
        const firstGet = sent.find((c) => c.type === "get_session") as any;
        expect(firstGet?.sessionId).toBe("worker-1");

        // 1. Mid-turn hydration: liveMessage, pendingToolResults, toolStarts, toolProgress (envelope stripped), thinkingStartedAt, inline image interned
        const b64 = Buffer.from("tiny-png").toString("base64");
        const thinkingStartedAt = Date.now() - 3500;
        const consumedMidTurn = inspector.handleMessage({
          type: "session_data",
          requestId: firstGet.requestId,
          sessionId: "worker-1",
          session: {
            id: "worker-1",
            status: "running",
            transcript: { stream: "st-1", seq: 10 },
            thinkingStartedAt,
            toolStarts: { "call-run": Date.now() - 1200 },
            toolProgress: {
              "call-run": '<tool_result status="running">Compiling widgets...</tool_result>',
            },
            messages: [
              {
                id: "w-u1",
                role: "user",
                time: "2026-12-18T12:00:00Z",
                content: [
                  { type: "text", text: "Fix preview" },
                  { type: "image", data: b64, mediaType: "image/png" },
                ],
              },
            ],
            liveMessage: {
              id: "w-a1",
              role: "assistant",
              streaming: true,
              content: [
                { type: "reasoning", reasoning: "Checking reconciler..." },
                { type: "tool_call", id: "call-done", name: "read", arguments: { path: "a.ts" } },
                { type: "tool_call", id: "call-run", name: "bash", arguments: { command: "bun test" } },
              ],
            },
            pendingToolResults: [
              { call_id: "call-done", content: "file body" },
              { call_id: "unrelated-old-call", content: "should be filtered" },
            ],
          },
        } as DaemonMessage);

        expect(consumedMidTurn).toBe(true);
        expect(inspector.status()).toBe("running");
        expect(inspector.loading()).toBe(false);
        expect(inspector.thinkingStart()).toBe(thinkingStartedAt);
        expect(inspector.thinkingElapsed()).toBeGreaterThanOrEqual(3);
        expect(inspector.toolStarts()["call-run"]).toBeGreaterThan(0);
        expect(inspector.toolProgress()["call-run"]).toBe("Compiling widgets...");
        expect(inspector.messages()).toHaveLength(2);
        // Inline image was interned into blobKey with imageData stripped
        const imgBlock = inspector.messages()[0]!.blocks.find((b) => b.type === "image");
        expect(imgBlock?.blobKey).toBeTruthy();
        expect(imgBlock?.imageData).toBeUndefined();
        // Matching pendingToolResult was hoisted onto liveMessage carrier
        const hoistedResult = inspector.messages()[1]!.blocks.find(
          (b) => b.type === "tool_result" && b.toolId === "call-done",
        );
        expect(hoistedResult?.toolResult).toBe("file body");
        expect(
          inspector.messages()[1]!.blocks.some((b) => b.toolId === "unrelated-old-call"),
        ).toBe(false);

        const blocksBefore = inspector.renderBlocks();
        expect(blocksBefore).toHaveLength(2);
        const userBlockProxy = blocksBefore[0]!;
        const liveSeriesProxy = blocksBefore[1]!;
        expect(inspector.lastBlockId()).toBe("w-a1");

        // 2. Cursor ordering & deduplication: seq 11 applies, duplicate seq 11 ignored, seq 13 gap requests resync
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "worker-1",
          transcript: { stream: "st-1", seq: 11 },
          event: { type: "tool_result", id: "call-run", result: "All tests pass", messageId: "w-a1" },
        } as DaemonMessage);
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "worker-1",
          transcript: { stream: "st-1", seq: 11 },
          event: { type: "text_delta", delta: "DUPLICATE_SHOULD_DROP", messageId: "w-a1" },
        } as DaemonMessage);
        expect(inspector.renderBlocks()[0]).toBe(userBlockProxy);
        expect(inspector.renderBlocks()[1]).toBe(liveSeriesProxy);
        expect(inspector.messages()[1]!.blocks.some((b) => b.text?.includes("DUPLICATE"))).toBe(false);

        // Seq gap (13 without 12) triggers resync get_session
        const getsBeforeGap = sent.filter((c) => c.type === "get_session").length;
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "worker-1",
          transcript: { stream: "st-1", seq: 13 },
          event: { type: "text_delta", delta: " + replayed", messageId: "w-a1" },
        } as DaemonMessage);
        expect(sent.filter((c) => c.type === "get_session").length).toBe(getsBeforeGap + 1);

        // Authoritative snapshot at seq 12 replays buffered seq 13
        const idlePayloadMsgs = [
          { id: "w-u1", role: "user", time: "2026-12-18T12:00:00Z", content: "Fix preview" },
          { id: "w-a1", role: "assistant", time: "2026-12-18T12:00:10Z", content: "Done" },
        ];
        inspector.handleMessage({
          type: "session_data",
          sessionId: "worker-1",
          session: {
            id: "worker-1",
            status: "idle",
            transcript: { stream: "st-1", seq: 12 },
            messages: idlePayloadMsgs,
          },
        } as DaemonMessage);
        expect(inspector.status()).toBe("idle");
        expect(inspector.messages()[1]!.blocks[0]?.text).toBe("Done + replayed");

        // 3. Idle payload dedup via hashTranscriptPayload: repeated identical idle session_data & session_content keep EXACT messages() reference!
        inspector.handleMessage({
          type: "session_data",
          sessionId: "worker-1",
          session: {
            id: "worker-1",
            status: "idle",
            transcript: { stream: "st-1", seq: 13 },
            messages: idlePayloadMsgs,
          },
        } as DaemonMessage);
        const msgsRefAfterIdle = inspector.messages();
        const block0Ref = inspector.renderBlocks()[0]!;
        const block1Ref = inspector.renderBlocks()[1]!;

        // Identical idle session_data arrives again -> skipped without rebuilding messages()!
        inspector.handleMessage({
          type: "session_data",
          sessionId: "worker-1",
          session: {
            id: "worker-1",
            status: "idle",
            transcript: { stream: "st-1", seq: 13 },
            messages: [
              { id: "w-u1", role: "user", time: "2026-12-18T12:00:00Z", content: "Fix preview" },
              { id: "w-a1", role: "assistant", time: "2026-12-18T12:00:10Z", content: "Done" },
            ],
          },
        } as DaemonMessage);
        expect(inspector.messages()).toBe(msgsRefAfterIdle);
        expect(inspector.renderBlocks()[0]).toBe(block0Ref);
        expect(inspector.renderBlocks()[1]).toBe(block1Ref);

        // Identical idle session_content arrives -> also skipped without rebuilding messages()!
        inspector.handleMessage({
          type: "session_content",
          sessionId: "worker-1",
          transcript: { stream: "st-1", seq: 13 },
          messages: [
            { id: "w-u1", role: "user", time: "2026-12-18T12:00:00Z", content: "Fix preview" },
            { id: "w-a1", role: "assistant", time: "2026-12-18T12:00:10Z", content: "Done" },
          ],
        } as DaemonMessage);
        expect(inspector.messages()).toBe(msgsRefAfterIdle);
        expect(inspector.renderBlocks()[0]).toBe(block0Ref);
        expect(inspector.renderBlocks()[1]).toBe(block1Ref);

        // 4. document.hidden gates renderBlocks reconciliation while still ingesting state
        env.setHidden(true);
        inspector.handleMessage({
          type: "agent_event",
          sessionId: "worker-1",
          transcript: { stream: "st-1", seq: 14 },
          event: { type: "text_delta", delta: " (background)", messageId: "w-a1" },
        } as DaemonMessage);
        expect(inspector.messages()[1]!.blocks[0]?.text).toBe("Done (background)");
        // renderBlocks hasn't flushed yet while hidden
        expect(inspector.renderBlocks()[1]!.msg.blocks[0]?.text).toBe("Done");

        env.setHidden(false);
        expect(inspector.renderBlocks()[1]).toBe(block1Ref);
        expect(inspector.renderBlocks()[1]!.msg.blocks[0]?.text).toBe("Done (background)");

        // Pure hashTranscriptPayload determinism check
        const h1 = hashTranscriptPayload(idlePayloadMsgs, null, null);
        const h2 = hashTranscriptPayload(
          idlePayloadMsgs.map((m) => ({ ...m })),
          null,
          null,
        );
        const h3 = hashTranscriptPayload([...idlePayloadMsgs, { id: "w-u2", role: "user", content: "More" }], null, null);
        expect(h1).toBe(h2);
        expect(h1).not.toBe(h3);

        dispose();
      });
    } finally {
      URL.createObjectURL = origCreateUrl;
      URL.revokeObjectURL = origRevokeUrl;
    }
  });

  test("SwarmWorkerPreview, TranscriptView, and MsgActions parity & timestamp contracts", () => {
    const previewSrc = readFileSync(
      join(ROOT, "web/src/indirect-code/components/swarm/SwarmWorkerPreview.tsx"),
      "utf8",
    );
    // Static render context constructed once (not getter function)
    expect(previewSrc).toContain("const previewRenderCtx: TranscriptRenderCtx = {");
    expect(previewSrc).not.toContain("const previewRenderCtx = (): TranscriptRenderCtx =>");
    // Uses createTranscriptScroll (via inspector.transcriptScroll) + isPinned instead of raw followTail
    expect(previewSrc).not.toContain("followTail");
    expect(previewSrc).toContain("isPinned: inspector.transcriptScroll.isPinned");
    expect(previewSrc).toContain("data-transcript-id={blockId()}");
    // Per-block finished prop checks !isLast() || inspector.status() !== "running"
    expect(previewSrc).toContain('finished={!isLast() || inspector.status() !== "running"}');
    // Memoized PreviewUserBubble text
    expect(previewSrc).toContain("createMemo(() => messageText(props.msg).trim())");
    // Delegated swarm link click handler
    expect(previewSrc).toContain("a[data-swarm-link]");
    expect(previewSrc).toContain("parseSwarmHref");
    expect(previewSrc).toContain("swarm.openAtSeq(parsed.seq)");

    const transcriptViewSrc = readFileSync(
      join(ROOT, "web/src/indirect-code/components/TranscriptView.tsx"),
      "utf8",
    );
    expect(transcriptViewSrc).toContain("const renderCtx: TranscriptRenderCtx = {");
    expect(transcriptViewSrc).not.toContain("const renderCtx = (): TranscriptRenderCtx =>");
    expect(transcriptViewSrc).toContain("const relativeNow = useRelativeNow();");
    expect(transcriptViewSrc).toContain("timestamp={blockTimestamp(getBlock())}");
    expect(transcriptViewSrc).toContain("now={relativeNow}");

    const msgActionsSrc = readFileSync(
      join(ROOT, "web/src/indirect-code/components/MsgActions.tsx"),
      "utf8",
    );
    expect(msgActionsSrc).toContain("data-msg-timestamp");
    expect(msgActionsSrc).toContain("data-turn-duration");
    expect(msgActionsSrc).toContain("data-rc-tip={exactTime() || undefined}");
    expect(msgActionsSrc).not.toMatch(/\btitle=/);

    // Hover-only timestamps live strictly INSIDE .rc-message-actions (no outer always-visible wrapper):
    // User: [timestamp] -> [Fork/Copy/Edit] with mr-1.5 spacing and -mr-1.5 flush-right edge alignment;
    // Assistant: [Fork/Copy/Regenerate] -> [duration · timestamp] with ml-1.5 spacing and -ml-1.5 flush-left alignment.
    const userFnIdx = msgActionsSrc.indexOf("export function UserMsgActions");
    const asstFnIdx = msgActionsSrc.indexOf("export function AssistantMsgActions");
    const userBody = msgActionsSrc.slice(userFnIdx, asstFnIdx);
    const asstBody = msgActionsSrc.slice(asstFnIdx);
    expect(userBody.indexOf("rc-message-actions")).toBeGreaterThan(-1);
    expect(userBody.indexOf("rc-message-actions")).toBeLessThan(userBody.indexOf("data-msg-timestamp"));
    expect(userBody.indexOf("data-msg-timestamp")).toBeLessThan(userBody.indexOf("<MsgIconBtn"));
    expect(userBody).toContain("-mr-1.5");
    expect(userBody).toContain("mr-1.5");

    expect(asstBody.indexOf("rc-message-actions")).toBeGreaterThan(-1);
    expect(asstBody.indexOf("rc-message-actions")).toBeLessThan(asstBody.indexOf("<MsgIconBtn"));
    expect(asstBody.lastIndexOf("<MsgIconBtn")).toBeLessThan(asstBody.indexOf("data-turn-duration"));
    expect(asstBody.indexOf("data-turn-duration")).toBeLessThan(asstBody.indexOf("data-msg-timestamp"));
    expect(asstBody).toContain("-ml-1.5");
    expect(asstBody).toContain("ml-1.5");

    // SSR markup verification: root element IS .rc-message-actions (no outer wrapper) and exact child order holds
    const fixedNow = Date.parse("2026-12-18T14:00:00Z");
    const twoHoursAgo = fixedNow - 2 * 60 * 60 * 1000;
    const oneHourAgo = fixedNow - 1 * 60 * 60 * 1000;

    const userHtml = renderUserMsgActionsSsr({ timestamp: twoHoursAgo, now: () => fixedNow });
    expect(userHtml.trimStart()).toMatch(/^<div[^>]*class="[^"]*rc-message-actions[^"]*-mr-1\.5[^"]*"/);
    const userTsIdx = userHtml.indexOf("data-msg-timestamp");
    const userForkIdx = userHtml.indexOf('aria-label="Fork conversation from here"');
    const userCopyIdx = userHtml.indexOf('aria-label="Copy"');
    const userEditIdx = userHtml.indexOf('aria-label="Edit and resend"');
    expect(userTsIdx).toBeGreaterThan(-1);
    expect(userTsIdx).toBeLessThan(userForkIdx);
    expect(userForkIdx).toBeLessThan(userCopyIdx);
    expect(userCopyIdx).toBeLessThan(userEditIdx);
    expect(userHtml).toContain("2h ago");
    expect(userHtml).toContain(`data-rc-tip="${formatExactTimestamp(twoHoursAgo)}"`);

    const asstHtml = renderAssistantMsgActionsSsr({
      timestamp: oneHourAgo,
      now: () => fixedNow,
      duration: "12s",
    });
    expect(asstHtml.trimStart()).toMatch(/^<div[^>]*class="[^"]*rc-message-actions[^"]*-ml-1\.5[^"]*"/);
    const asstForkIdx = asstHtml.indexOf('aria-label="Fork conversation from here"');
    const asstCopyIdx = asstHtml.indexOf('aria-label="Copy"');
    const asstRegenIdx = asstHtml.indexOf('aria-label="Regenerate response"');
    const asstDurIdx = asstHtml.indexOf("data-turn-duration");
    const asstTsIdx = asstHtml.indexOf("data-msg-timestamp");
    expect(asstForkIdx).toBeGreaterThan(-1);
    expect(asstForkIdx).toBeLessThan(asstCopyIdx);
    expect(asstCopyIdx).toBeLessThan(asstRegenIdx);
    expect(asstRegenIdx).toBeLessThan(asstDurIdx);
    expect(asstDurIdx).toBeLessThan(asstTsIdx);
    expect(asstHtml).toContain("12s");
    expect(asstHtml).toContain("·");
    expect(asstHtml).toContain("1h ago");

    // Assistant with timestamp only (no duration, no dot separator)
    const asstTimeOnlyHtml = renderAssistantMsgActionsSsr({
      timestamp: oneHourAgo,
      now: () => fixedNow,
    });
    expect(asstTimeOnlyHtml.trimStart()).toMatch(/^<div[^>]*class="[^"]*rc-message-actions[^"]*-ml-1\.5[^"]*"/);
    expect(asstTimeOnlyHtml).toContain("data-msg-timestamp");
    expect(asstTimeOnlyHtml).not.toContain("data-turn-duration");
    expect(asstTimeOnlyHtml).not.toContain(">·<");

    // Assistant with duration only (no timestamp, no dot separator)
    const asstDurOnlyHtml = renderAssistantMsgActionsSsr({ duration: "8s" });
    expect(asstDurOnlyHtml.trimStart()).toMatch(/^<div[^>]*class="[^"]*rc-message-actions[^"]*-ml-1\.5[^"]*"/);
    expect(asstDurOnlyHtml).toContain("data-turn-duration");
    expect(asstDurOnlyHtml).not.toContain("data-msg-timestamp");
    expect(asstDurOnlyHtml).not.toContain(">·<");
  });
});
