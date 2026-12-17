import { describe, expect, test } from "bun:test";
import { shouldCompressRelayEvent, relayFrameSessionId, isChildRelayFrame } from "../server/routes/relay";

// Regression: audit bugs 5, 64 — the compression whitelist and the push
// session-id extraction. Both are pure (exported test seams).

describe("Bug 64 — compression whitelist matches the real frame types", () => {
  test("large payload frames compress and phantom/small signals do not", () => {
    // Real transcript, snapshot, and plugin/MCP/skill detail frames from the daemon:
    expect(shouldCompressRelayEvent({ type: "turn_file_changes" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "session_data" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "session_content" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "agent_event" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "pull-response" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "plugin_detail" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "mcp_server_detail" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "skill_detail" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "swarm_state" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "swarm_board_page" })).toBe(true);
    expect(shouldCompressRelayEvent({ type: "swarm_screenshot_data" })).toBe(true);
    // file_balloon exists nowhere else in the repo (phantom type).
    expect(shouldCompressRelayEvent({ type: "file_balloon" })).toBe(false);
    // Small status and invalidation signals stay uncompressed.
    expect(shouldCompressRelayEvent({ type: "session_status" })).toBe(false);
    expect(shouldCompressRelayEvent({ type: "change" })).toBe(false);
  });

  test("non-record input is not compressed", () => {
    expect(shouldCompressRelayEvent(null)).toBe(false);
    expect(shouldCompressRelayEvent("x")).toBe(false);
    expect(shouldCompressRelayEvent(42)).toBe(false);
  });
});

describe("Bug 5 — push title reads the session id from nested session", () => {
  test("realtime session_data (no top-level sessionId) falls back to session.id", () => {
    // The daemon's realtime session_data frames carry hostId + session only
    // (session_actor.go / turn_worker.go) — the old top-level read returned
    // "" and the title cache never filled.
    const realtime = { type: "session_data", hostId: "h1", session: { id: "s42", title: "My session" } };
    expect(relayFrameSessionId(realtime)).toBe("s42");
  });

  test("top-level sessionId wins when present", () => {
    expect(relayFrameSessionId({ type: "session_status", sessionId: "s7" })).toBe("s7");
  });

  test("frames without any session id return empty", () => {
    expect(relayFrameSessionId({ type: "health" })).toBe("");
    expect(relayFrameSessionId(null)).toBe("");
    expect(relayFrameSessionId("x")).toBe("");
    expect(relayFrameSessionId({ type: "session_data", session: {} })).toBe("");
  });
});

describe("Subagent / swarm worker relay push suppression", () => {
  test("identifies child and worker frames from top-level or nested session metadata", () => {
    expect(isChildRelayFrame({ type: "session_status", sessionId: "child1", parentSessionId: "parent1", status: "idle" })).toBe(true);
    expect(isChildRelayFrame({ type: "agent_event", sessionId: "child1", sessionKind: "subagent", event: { type: "turn_end" } })).toBe(true);
    expect(isChildRelayFrame({ type: "session_status", sessionId: "w1", sessionKind: "swarm_worker", status: "idle" })).toBe(true);
    expect(isChildRelayFrame({ type: "session_status", sessionId: "child1", kind: "subagent", status: "idle" })).toBe(true);
    expect(isChildRelayFrame({ type: "session_data", session: { id: "child1", parentSessionId: "parent1" } })).toBe(true);
    expect(isChildRelayFrame({ type: "session_data", session: { id: "w1", kind: "swarm_worker" } })).toBe(true);
  });

  test("does not suppress main session frames", () => {
    expect(isChildRelayFrame({ type: "session_status", sessionId: "main1", status: "idle" })).toBe(false);
    expect(isChildRelayFrame({ type: "session_status", sessionId: "main1", sessionKind: "main", status: "idle" })).toBe(false);
    expect(isChildRelayFrame({ type: "session_data", session: { id: "main1", title: "Main" } })).toBe(false);
    expect(isChildRelayFrame({ type: "session_data", session: { id: "main1", kind: "main" } })).toBe(false);
    expect(isChildRelayFrame(null)).toBe(false);
  });
});
