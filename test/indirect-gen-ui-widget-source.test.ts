import { describe, expect, test } from "bun:test";

import {
  failWidgetFetch,
  fetchWidgetSource,
  invalidateWidgetSources,
  noteWidgetData,
  widgetSourceVersion,
  type GetWidgetCommand,
  type WidgetSourceRecord,
} from "../web/src/indirect-code/components/generative-ui/widget-source";

/**
 * Widget source cache semantics. Each case here is a regression guard for
 * the "returning to a session shows a stale/missing widget" bug:
 *   - late daemon answers must refill the RIGHT cache entry (never a dead
 *     synthetic key) and bump the version so renderers retry;
 *   - null answers are never cached;
 *   - invalidation drops entries AND stale in-flight answers.
 */

type Sent = GetWidgetCommand[];

function rec(id: string, source: string): WidgetSourceRecord {
  return { id, source };
}

function drain() {
  return new Promise((r) => setTimeout(r, 0));
}

describe("widget source cache", () => {
  test("serves a cached answer without a second request", async () => {
    const sent: Sent = [];
    const p1 = fetchWidgetSource((c) => sent.push(c), "h1", "s1", "w1");
    expect(sent).toHaveLength(1);
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s1", widget: rec("w1", "v1") });
    const r1 = await p1;
    expect(r1.status).toBe("ok");
    if (r1.status === "ok") expect(r1.widget.source).toBe("v1");

    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s1", "w1");
    expect(sent).toHaveLength(1); // cache hit: no new command
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("v1");
    invalidateWidgetSources("s1");
    await drain();
  });

  test("a late answer refills the real entry and bumps the version", async () => {
    const sent: Sent = [];
    const before = widgetSourceVersion.get();
    const p = fetchWidgetSource((c) => sent.push(c), "h1", "s2", "w2", 0);
    // Simulate the request timing out, then the daemon answering late.
    expect(await p).toEqual({ status: "unavailable", reason: "timeout" });
    await drain();
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s2", widget: rec("w2", "late") });
    expect(widgetSourceVersion.get()).toBeGreaterThan(before);
    // The next fetch must be a cache hit carrying the late source —
    // the old bug cached it under key("", session, id) and the real entry
    // stayed empty forever.
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s2", "w2");
    expect(sent).toHaveLength(1);
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("late");
    invalidateWidgetSources("s2");
    await drain();
  });

  test("confirmed missing answers are never cached (widget_set later must be visible)", async () => {
    const sent: Sent = [];
    const p = fetchWidgetSource((c) => sent.push(c), "h1", "s3", "w3", 5000);
    // Daemon confirms "no widget".
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s3", found: false });
    expect(await p).toEqual({ status: "missing" });

    // widget_set happens (invalidates), then a fence re-renders.
    invalidateWidgetSources("s3", "w3");
    await drain();
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s3", "w3");
    expect(sent).toHaveLength(2); // a fresh request, NOT a cached missing
    noteWidgetData({ requestId: sent[1].requestId, sessionId: "s3", widget: rec("w3", "fresh") });
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("fresh");
    invalidateWidgetSources("s3");
    await drain();
  });

  test("busy daemon answers resolve unavailable (not missing) and never cache", async () => {
    const sent: Sent = [];
    const before = widgetSourceVersion.get();
    const p = fetchWidgetSource((c) => sent.push(c), "h1", "s3b", "w3b", 5000);
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s3b", busy: true });
    expect(await p).toEqual({ status: "unavailable", reason: "busy" });

    // A follow-up retry sends a fresh request (busy was not cached).
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s3b", "w3b", 5000);
    expect(sent).toHaveLength(2);
    noteWidgetData({ requestId: sent[1].requestId, sessionId: "s3b", widget: rec("w3b", "recovered") });
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("recovered");
    expect(widgetSourceVersion.get()).toBeGreaterThanOrEqual(before);
    invalidateWidgetSources("s3b");
    await drain();
  });

  test("invalidation drops in-flight answers (stale fetch cannot refill)", async () => {
    const sent: Sent = [];
    const p = fetchWidgetSource((c) => sent.push(c), "h1", "s4", "w4");
    invalidateWidgetSources("s4", "w4"); // widget_set while the fetch is in flight
    await drain();
    // The stale answer arrives after the invalidation: must NOT cache.
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s4", widget: rec("w4", "stale") });
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s4", "w4");
    expect(sent).toHaveLength(2); // re-fetched after invalidation
    noteWidgetData({ requestId: sent[1].requestId, sessionId: "s4", widget: rec("w4", "new") });
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("new");
    expect((await p).status).toBe("unavailable"); // the invalidated request resolved unavailable
    invalidateWidgetSources("s4");
    await drain();
  });

  test("invalidation scopes by session and widget id", async () => {
    const sent: Sent = [];
    const a = fetchWidgetSource((c) => sent.push(c), "h1", "s5", "wa");
    const b = fetchWidgetSource((c) => sent.push(c), "h1", "s5", "wb");
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "s5", widget: rec("wa", "A") });
    noteWidgetData({ requestId: sent[1].requestId, sessionId: "s5", widget: rec("wb", "B") });
    await Promise.all([a, b]);

    invalidateWidgetSources("s5", "wa");
    await drain();
    // wb survives; wa must be re-fetched.
    const a2 = fetchWidgetSource((c) => sent.push(c), "h1", "s5", "wa");
    const b2 = fetchWidgetSource((c) => sent.push(c), "h1", "s5", "wb");
    expect(sent).toHaveLength(3); // only wa re-requested
    const rb2 = await b2;
    expect(rb2.status).toBe("ok");
    if (rb2.status === "ok") expect(rb2.widget.source).toBe("B");
    noteWidgetData({ requestId: sent[2].requestId, sessionId: "s5", widget: rec("wa", "A2") });
    const ra2 = await a2;
    expect(ra2.status).toBe("ok");
    if (ra2.status === "ok") expect(ra2.widget.source).toBe("A2");
    invalidateWidgetSources("s5");
    await drain();
  });

  test("session switching invalidates that session's widgets only", async () => {
    const sent: Sent = [];
    const p = fetchWidgetSource((c) => sent.push(c), "h1", "gone", "w");
    noteWidgetData({ requestId: sent[0].requestId, sessionId: "gone", widget: rec("w", "old") });
    const r1 = await p;
    expect(r1.status).toBe("ok");
    if (r1.status === "ok") expect(r1.widget.source).toBe("old");

    // Re-entering the session drops its cache (fresh source on return).
    invalidateWidgetSources("gone");
    await drain();
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "gone", "w");
    expect(sent).toHaveLength(2);
    noteWidgetData({ requestId: sent[1].requestId, sessionId: "gone", widget: rec("w", "updated") });
    const r2 = await p2;
    expect(r2.status).toBe("ok");
    if (r2.status === "ok") expect(r2.widget.source).toBe("updated");
    invalidateWidgetSources("gone");
    await drain();
  });

  test("widgetSourceVersion.subscribe notifies listeners and unsubscribes cleanly", () => {
    const seen: number[] = [];
    const unsub = widgetSourceVersion.subscribe((v) => seen.push(v));
    invalidateWidgetSources("sub-session", "w1");
    expect(seen.length).toBe(1);
    expect(seen[0]).toBe(widgetSourceVersion.get());
    unsub();
    invalidateWidgetSources("sub-session", "w1");
    expect(seen.length).toBe(1);
  });

  test("failWidgetFetch settles matching pending request(s) without caching and supports wildcard failure", async () => {
    const sent: Sent = [];
    const p1 = fetchWidgetSource((c) => sent.push(c), "h1", "s6", "w1", 5000);
    const p2 = fetchWidgetSource((c) => sent.push(c), "h1", "s6", "w2", 5000);
    expect(sent).toHaveLength(2);

    // Unknown requestId returns false and leaves pending requests untouched.
    expect(failWidgetFetch("wg-does-not-exist", "busy")).toBe(false);

    // Specific requestId fails only that entry with the given reason and does not cache.
    expect(failWidgetFetch(sent[0].requestId, "offline")).toBe(true);
    expect(await p1).toEqual({ status: "unavailable", reason: "offline" });
    // Repeating on already-settled id returns false.
    expect(failWidgetFetch(sent[0].requestId, "offline")).toBe(false);

    // Wildcard (undefined requestId) settles all remaining pending requests.
    expect(failWidgetFetch(undefined, "busy")).toBe(true);
    expect(await p2).toEqual({ status: "unavailable", reason: "busy" });
    expect(failWidgetFetch(undefined, "busy")).toBe(false);

    // Retrying w1 sends a fresh request (negative result was never cached) and succeeds.
    const p3 = fetchWidgetSource((c) => sent.push(c), "h1", "s6", "w1", 5000);
    expect(sent).toHaveLength(3);
    noteWidgetData({ requestId: sent[2].requestId, sessionId: "s6", widget: rec("w1", "ok-after-fail") });
    expect(await p3).toEqual({ status: "ok", widget: rec("w1", "ok-after-fail") });
    invalidateWidgetSources("s6");
    await drain();
  });
});
