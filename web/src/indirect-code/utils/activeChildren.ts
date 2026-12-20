import type { SwarmMember, SwarmPhase } from "../types";

export interface LiveSwarmLike {
  phase: SwarmPhase | string;
  members: ReadonlyArray<Pick<SwarmMember, "role" | "killed" | "runState" | "activeBgCount">>;
}

export interface LiveSubagentsLike {
  subagentsOf: (parentSid: string) => ReadonlyArray<unknown>;
  runningCount: (parentSid?: string) => number;
}

export interface ActiveChildrenSessionLike {
  swarmSummary?: { active?: boolean; working?: number } | null;
  subagentCount?: { running?: number } | null;
}

/** Counts actively working non-coordinator/non-monitor workers in an open swarm. */
export function countWorkingSwarmWorkers(sw: LiveSwarmLike | null | undefined): number {
  if (!sw || sw.phase !== "open") return 0;
  let count = 0;
  for (const m of sw.members) {
    if (
      m.role !== "coordinator" &&
      m.role !== "monitor" &&
      !m.killed &&
      (m.runState === "working" || (m.activeBgCount ?? 0) > 0)
    ) {
      count++;
    }
  }
  return count;
}

/** Counts live (non-killed) non-coordinator/non-monitor workers in a swarm. */
export function countLiveSwarmWorkersTotal(
  sw: Pick<LiveSwarmLike, "members"> | null | undefined,
): number {
  if (!sw) return 0;
  let count = 0;
  for (const m of sw.members) {
    if (m.role !== "coordinator" && m.role !== "monitor" && !m.killed) {
      count++;
    }
  }
  return count;
}

/**
 * Resolves working swarm worker count for a session.
 * When live swarm state is loaded (`liveSwarm != null`), it is authoritative and
 * never falls back to a potentially stale mirrored `session.swarmSummary`.
 */
export function resolveActiveSwarmWorkers(
  session: ActiveChildrenSessionLike | null | undefined,
  liveSwarm: LiveSwarmLike | null | undefined,
): number {
  if (liveSwarm != null) {
    return liveSwarm.phase === "open" ? countWorkingSwarmWorkers(liveSwarm) : 0;
  }
  const sum = session?.swarmSummary;
  return sum?.active ? (sum.working ?? 0) : 0;
}

/**
 * Resolves running subagent count for a session.
 * When live subagent state for `sessionId` is loaded (`subagentsOf(sessionId).length > 0`),
 * it is authoritative and never falls back to a potentially stale mirrored `session.subagentCount`.
 */
export function resolveActiveSubagents(
  sessionId: string,
  session: ActiveChildrenSessionLike | null | undefined,
  liveSubagents: LiveSubagentsLike | null | undefined,
): number {
  if (sessionId && liveSubagents && liveSubagents.subagentsOf(sessionId).length > 0) {
    return liveSubagents.runningCount(sessionId);
  }
  return session?.subagentCount?.running ?? 0;
}

/** True when a session has at least one active swarm worker or running subagent. */
export function hasSessionActiveChildren(
  sessionId: string,
  session: ActiveChildrenSessionLike | null | undefined,
  liveSwarm?: LiveSwarmLike | null,
  liveSubagents?: LiveSubagentsLike | null,
): boolean {
  return (
    resolveActiveSwarmWorkers(session, liveSwarm) > 0 ||
    resolveActiveSubagents(sessionId, session, liveSubagents) > 0
  );
}
