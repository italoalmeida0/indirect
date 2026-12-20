import { describe, expect, test } from "bun:test";
import { db } from "../server/db";
import { randomToken, sha256Hex } from "../server/crypto";
import { buildTurnPayload, type TurnPush } from "../server/push";
import {
  shouldCompressRelayEvent,
  relayFrameSessionId,
  isChildRelayFrame,
  remoteRelayWsHandlers,
  setRelayPushDispatcherForTest,
  type WsData,
} from "../server/routes/relay";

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

describe("Goal Mode terminal Web Push and idle suppression", () => {
  test("buildTurnPayload formats Goal Mode terminal dispositions matching in-tab copy", () => {
    const completed = JSON.parse(
      buildTurnPayload({ title: "Ship v2", host: "Workbox", disposition: "goal_complete", url: "/#/code" }),
    );
    expect(completed.title).toBe("Goal completed — Ship v2");
    expect(completed.body).toBe("Workbox · tap to open");
    expect(completed.tag).toMatch(/^goal-Workbox-Ship v2-[0-9a-f]{6}$/);

    const blocked = JSON.parse(
      buildTurnPayload({ title: "Ship v2", host: "Workbox", disposition: "goal_blocked", url: "/#/code" }),
    );
    expect(blocked.title).toBe("Goal blocked — Ship v2");

    const timeLimited = JSON.parse(
      buildTurnPayload({ title: "Ship v2", host: "Workbox", disposition: "goal_time_limited", url: "/#/code" }),
    );
    expect(timeLimited.title).toBe("Goal time limit reached — Ship v2");
  });

  test("goal_updated terminal transitions fire Web Push when zero tabs are open, deduplicate repeats, and stay silent with an open tab", () => {
    const userId = `u_goal_push_${randomToken(6)}`;
    const hostId = `host_goal_push_${randomToken(6)}`;
    const tokenHash = sha256Hex(`dmt_${randomToken(12)}`);
    const jti = `jti_goal_push_${randomToken(6)}`;
    const now = Date.now();
    const sent: Array<{ userId: string; push: TurnPush }> = [];

    db.prepare("INSERT INTO users (id, email, name, role, status, created_at) VALUES (?, ?, 'GoalUser', 'user', 'active', ?)").run(
      userId,
      `${userId}@test.local`,
      now,
    );
    db.prepare(
      `INSERT INTO remote_hosts (id, user_id, name, hostname, os, arch, daemon_token_hash, status, last_seen_at, created_at)
       VALUES (?, ?, 'GoalHost', 'goal.local', 'linux', 'amd64', ?, 'offline', ?, ?)`,
    ).run(hostId, userId, tokenHash, now, now);
    db.prepare(
      `INSERT INTO sessions (jti, user_id, refresh_hash, created_at, last_used_at, expires_at, abs_expires_at, revoked, family)
       VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
    ).run(jti, userId, sha256Hex("refresh"), now, now, now + 60_000, now + 120_000, jti);

    const fakeDaemonWs = {
      data: {
        type: "daemon",
        hostId,
        userId,
        tokenHash,
        revalidateAt: now + 60_000,
      } satisfies WsData,
      send() {},
      close() {},
    } as any;

    const fakeClientWs = {
      data: {
        type: "client",
        userId,
        jti,
        family: jti,
        accessExpiresAt: now + 60_000,
        expiresAt: now + 60_000,
        revalidateAt: now + 60_000,
      } satisfies WsData,
      send() {},
      close() {},
    } as any;

    setRelayPushDispatcherForTest(async (uid, push) => {
      sent.push({ userId: uid, push });
    });

    try {
      remoteRelayWsHandlers.open(fakeDaemonWs);

      const emit = (frame: Record<string, unknown>) => {
        remoteRelayWsHandlers.message(fakeDaemonWs, JSON.stringify(frame));
      };

      // Cache session title for push display text.
      emit({ type: "session_data", hostId, session: { id: "s_goal_1", title: "Release audit" } });

      // Non-terminal phase never pushes.
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g1", revision: 1, phase: "active" } });
      expect(sent.length).toBe(0);

      // Child goal_updated frame is ignored.
      emit({
        type: "goal_updated",
        hostId,
        sessionId: "s_child_1",
        parentSessionId: "s_goal_1",
        goal: { id: "g_child", revision: 1, phase: "complete" },
      });
      expect(sent.length).toBe(0);

      // Terminal transition -> complete fires Web Push with zero tabs open.
      emit({ type: "agent_event", hostId, sessionId: "s_goal_1", event: { type: "turn_end", cancelled: false } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g1", revision: 2, phase: "complete" } });
      expect(sent).toEqual([
        {
          userId,
          push: { title: "Release audit", host: "GoalHost", disposition: "goal_complete", url: "/#/code" },
        },
      ]);

      // Trailing session_status: idle right after Goal terminal push does not emit a duplicate turn push.
      emit({ type: "session_status", hostId, sessionId: "s_goal_1", status: "idle" });
      expect(sent.length).toBe(1);

      // Repeated same-rev event is deduplicated even if goal is cleared in between.
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g1", revision: 2, phase: "complete" } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: null });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g1", revision: 2, phase: "complete" } });
      expect(sent.length).toBe(1);

      // Transition into blocked and time_limited both fire distinct pushes.
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g2", revision: 1, phase: "active" } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g2", revision: 2, phase: "blocked" } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_1", goal: { id: "g2", revision: 3, phase: "time_limited" } });
      expect(sent.map((s) => s.push.disposition)).toEqual(["goal_complete", "goal_blocked", "goal_time_limited"]);

      // With an open browser tab, Goal terminal transition must NOT send Web Push.
      remoteRelayWsHandlers.open(fakeClientWs);
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_2", goal: { id: "g3", revision: 1, phase: "active" } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_2", goal: { id: "g3", revision: 2, phase: "complete" } });
      expect(sent.length).toBe(3);

      // Closing the tab does not retroactively replay rev 2, but a new terminal transition pushes.
      remoteRelayWsHandlers.close(fakeClientWs, 1000, "done");
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_2", goal: { id: "g3", revision: 2, phase: "complete" } });
      expect(sent.length).toBe(3);
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_2", goal: { id: "g4", revision: 1, phase: "active" } });
      emit({ type: "goal_updated", hostId, sessionId: "s_goal_2", goal: { id: "g4", revision: 2, phase: "complete" } });
      expect(sent.length).toBe(4);
      expect(sent[3]!.push.disposition).toBe("goal_complete");
    } finally {
      setRelayPushDispatcherForTest(null);
      remoteRelayWsHandlers.close(fakeClientWs, 1000, "cleanup");
      remoteRelayWsHandlers.close(fakeDaemonWs, 1000, "cleanup");
      db.prepare("DELETE FROM sessions WHERE jti = ?").run(jti);
      db.prepare("DELETE FROM remote_hosts WHERE id = ?").run(hostId);
      db.prepare("DELETE FROM users WHERE id = ?").run(userId);
    }
  });

  test("session_status idle with activeChildren or goalActive suppresses done push while still pushing error", () => {
    const userId = `u_idle_push_${randomToken(6)}`;
    const hostId = `host_idle_push_${randomToken(6)}`;
    const tokenHash = sha256Hex(`dmt_${randomToken(12)}`);
    const now = Date.now();
    const sent: Array<{ userId: string; push: TurnPush }> = [];

    db.prepare("INSERT INTO users (id, email, name, role, status, created_at) VALUES (?, ?, 'IdleUser', 'user', 'active', ?)").run(
      userId,
      `${userId}@test.local`,
      now,
    );
    db.prepare(
      `INSERT INTO remote_hosts (id, user_id, name, hostname, os, arch, daemon_token_hash, status, last_seen_at, created_at)
       VALUES (?, ?, 'IdleHost', 'idle.local', 'linux', 'amd64', ?, 'offline', ?, ?)`,
    ).run(hostId, userId, tokenHash, now, now);

    const fakeDaemonWs = {
      data: {
        type: "daemon",
        hostId,
        userId,
        tokenHash,
        revalidateAt: now + 60_000,
      } satisfies WsData,
      send() {},
      close() {},
    } as any;

    setRelayPushDispatcherForTest(async (uid, push) => {
      sent.push({ userId: uid, push });
    });

    try {
      remoteRelayWsHandlers.open(fakeDaemonWs);

      const emit = (frame: Record<string, unknown>) => {
        remoteRelayWsHandlers.message(fakeDaemonWs, JSON.stringify(frame));
      };

      emit({ type: "session_data", hostId, session: { id: "s_idle_1", title: "Parallel work" } });

      // Intermediate idle with activeChildren suppresses "done".
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "running" });
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "idle", activeChildren: true });
      expect(sent.length).toBe(0);

      // Intermediate idle with goalActive suppresses "done".
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "running" });
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "idle", goalActive: true });
      expect(sent.length).toBe(0);

      // Error disposition still pushes even when activeChildren is true.
      emit({
        type: "agent_event",
        hostId,
        sessionId: "s_idle_1",
        event: { type: "turn_end", error: "provider error", cancelled: false },
      });
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "idle", activeChildren: true });
      expect(sent.length).toBe(1);
      expect(sent[0]!.push.disposition).toBe("error");

      // Error disposition still pushes even when goalActive is true.
      emit({
        type: "agent_event",
        hostId,
        sessionId: "s_idle_1",
        event: { type: "turn_end", error: "context limit", cancelled: false },
      });
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "idle", goalActive: true });
      expect(sent.length).toBe(2);
      expect(sent[1]!.push.disposition).toBe("error");

      // Final idle without activeChildren or goalActive fires "done".
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "running" });
      emit({ type: "session_status", hostId, sessionId: "s_idle_1", status: "idle" });
      expect(sent.length).toBe(3);
      expect(sent[2]!.push).toEqual({
        title: "Parallel work",
        host: "IdleHost",
        disposition: "done",
        url: "/#/code",
      });
    } finally {
      setRelayPushDispatcherForTest(null);
      remoteRelayWsHandlers.close(fakeDaemonWs, 1000, "cleanup");
      db.prepare("DELETE FROM remote_hosts WHERE id = ?").run(hostId);
      db.prepare("DELETE FROM users WHERE id = ?").run(userId);
    }
  });
});
