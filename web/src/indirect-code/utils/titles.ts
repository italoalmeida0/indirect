import type { ToolUnit } from "../types";
import { toolSummary } from "../transcript";
import { formatDurationSecs } from "./format";
import { isMcpToolName } from "./mcpTools";
import { tryParseArgs } from "./tools";

const TALK_TITLE_MAX_LEN = 96;

function clipTalkTitle(raw: string, maxLen = TALK_TITLE_MAX_LEN): string {
  const clean = raw.replace(/\s+/g, " ").trim();
  if (!clean) return "";
  return clean.length > maxLen ? `${clean.slice(0, maxLen - 1).trimEnd()}…` : clean;
}

/**
 * Human-readable single-line label for one tool call in Talk mode's collapsed
 * turn aggregate header (e.g. "Searching web: React 19 compiler",
 * "Fetching react.dev", "Saved widget compound_growth").
 *
 * Prefers an explicit `summary` argument when present on non-MCP/non-goal tools
 * (and `description` on shell/script tools), otherwise derives a crisp action
 * label from `toolSummary`.
 */
function talkToolLabel(u: ToolUnit): string {
  const name = u.call?.toolName || "";
  const args = tryParseArgs(u.call?.toolArgs);
  const isMcp = isMcpToolName(name);

  if (args && !isMcp && name !== "goal") {
    const rawSummary =
      typeof args.summary === "string" && args.summary.trim()
        ? args.summary
        : (name === "bash" || name === "run_code") &&
            typeof args.description === "string" &&
            args.description.trim()
          ? args.description
          : "";
    if (rawSummary) {
      return clipTalkTitle(rawSummary);
    }
  }

  const sum = toolSummary(u);
  const done = Boolean(u.result);
  let verb = sum.verb.trim();
  const target = sum.target.replace(/\s+/g, " ").trim();

  if (name === "widget_read" && !done && verb === "Read widget") {
    verb = "Reading widget";
  } else if (name === "widget_list") {
    return done ? "Listed widgets" : "Listing widgets";
  } else if ((name === "bash" || name === "run_code") && !done && verb === "Ran") {
    verb = "Running";
  } else if (isMcp && verb === "MCP") {
    verb = "Used MCP";
  }

  if (!target) return clipTalkTitle(verb || "Working");

  // Avoid stuttering placeholder nouns during early tool_use_start streaming
  // (e.g. "Saving widget widget", "Loading skill skill", "Updating goal Goal").
  const verbLower = verb.toLowerCase();
  const targetLower = target.toLowerCase();
  if (verbLower === targetLower || verbLower.endsWith(` ${targetLower}`)) {
    return clipTalkTitle(verb);
  }

  if (name === "web_search") {
    if (target === "query") return clipTalkTitle(verb);
    return clipTalkTitle(`${verb}: ${target}`);
  }
  if (name === "session_history") {
    if (target === "transcript") return clipTalkTitle(`${verb} ${target}`);
    return clipTalkTitle(`${verb}: ${target}`);
  }
  if (name === "question") {
    if (targetLower === "questions") return clipTalkTitle(`${verb} questions`);
    return clipTalkTitle(`${verb}: ${target}`);
  }
  if (name === "widget_lint" && verb === "Lint failed") {
    return clipTalkTitle(`${verb}: ${target}`);
  }

  return clipTalkTitle(`${verb} ${target}`);
}

interface TalkAggregateTitleOptions {
  /** Whether the aggregate block is currently live/running. */
  running?: boolean;
  /** True when the tail entry is actively streaming thinking right now. */
  thinkingLive?: boolean;
  /** Live elapsed thinking seconds while `thinkingLive` is true. */
  thinkingElapsedSecs?: number;
  /** Total thinking entries in the series (used when there are no tool units). */
  thoughts?: number;
  /** Completed duration in seconds of the final thinking entry (thinking-only turns). */
  lastThinkingDurationSecs?: number;
}

/**
 * Single-line header title for Talk mode's collapsed tool/thinking aggregate.
 * Always reflects the latest activity instead of bucketed counts:
 *   - Live thinking at the tail -> "Thinking 4s"
 *   - Tool activity present     -> latest active (or final) tool description
 *   - Thinking-only completed   -> "Thought 4s" / "Thought"
 */
export function talkAggregateTitle(units: ToolUnit[], opts?: TalkAggregateTitleOptions): string {
  if (opts?.thinkingLive) {
    return `Thinking ${formatDurationSecs(opts.thinkingElapsedSecs ?? 0)}`;
  }

  if (units.length > 0) {
    let targetUnit = units[units.length - 1]!;
    if (opts?.running) {
      for (let i = units.length - 1; i >= 0; i--) {
        if (!units[i]!.result) {
          targetUnit = units[i]!;
          break;
        }
      }
    }
    const label = talkToolLabel(targetUnit);
    if (label) return label;
  }

  if ((opts?.thoughts ?? 0) > 0) {
    if (opts?.running) {
      return "Thinking…";
    }
    return opts?.lastThinkingDurationSecs !== undefined
      ? `Thought ${formatDurationSecs(opts.lastThinkingDurationSecs)}`
      : "Thought";
  }

  return specialTitle(units, { thoughts: opts?.thoughts });
}

export function groupTitle(cat: "explore" | "command", units: ToolUnit[]): string {
  if (cat === "command") {
    return `Ran ${units.length} command${units.length === 1 ? "" : "s"}`;
  }
  const files = units.filter((u) => u.call?.toolName === "read").length;
  const searches = units.filter((u) => u.call?.toolName === "glob" || u.call?.toolName === "search").length;
  const inspections = units.filter((u) => u.call?.toolName === "inspect").length;
  const history = units.filter((u) => u.call?.toolName === "session_history").length;
  const parts: string[] = [];
  if (files > 0) parts.push(`${files} file${files === 1 ? "" : "s"}`);
  if (searches > 0) parts.push(`${searches} search${searches === 1 ? "" : "es"}`);
  if (inspections > 0) parts.push(`${inspections} director${inspections === 1 ? "y" : "ies"}`);
  if (history > 0) parts.push(`${history} history ${history === 1 ? "lookup" : "lookups"}`);
  return parts.length > 0 ? `Explored ${parts.join(", ")}` : "Explored workspace";
}

/**
 * One-line activity summary for the turn aggregate card: counts per
 * activity (explored files, searches, directories, commands, edits, skills,
 * background jobs, task plans, widgets…) so a 20-call turn stays one readable
 * line and daemon builtins never degrade to generic "N calls".
 */
export function specialTitle(units: ToolUnit[], extra?: { texts?: number; thoughts?: number }): string {
  const plural = (n: number, one: string, many?: string) => `${n} ${n === 1 ? one : (many || `${one}s`)}`;
  const names = units.map((u) => u.call?.toolName || "");
  const count = (...ns: string[]) => names.filter((n) => ns.includes(n)).length;

  const files = count("read");
  const searches = count("glob", "search");
  const inspections = count("inspect");
  const commands = count("bash", "run_code");
  const waits = count("bg_await");
  const edits = count("edit", "write");
  const questions = count("question");
  const webPages = count("fetch_url");
  const webSearches = count("web_search");
  const bgChecks = count("bg_check");
  const bgCancels = count("bg_cancel");
  const todoWrites = count("todo");
  let goalChecks = 0;
  let goalUpdates = 0;
  for (const u of units) {
    if (u.call?.toolName !== "goal") continue;
    const args = tryParseArgs(u.call.toolArgs);
    const op = String(args?.op || (u.result?.toolDetails as any)?.op || (u.result?.toolDetails as any)?.env?.op || "")
      .trim()
      .toLowerCase();
    if (op === "get") goalChecks++;
    else goalUpdates++;
  }
  const skills = count("use_skill");
  const widgetUpdates = count("widget_set", "widget_edit");
  const widgetLints = count("widget_lint");
  const widgetInspects = count("widget_read", "widget_list");
  const checkpoints = count("checkpoint");
  const userMessages = count("message_user");
  const finishes = count("finish_entire_request");
  const historyLookups = count("session_history");
  const explorations = count("explore");
  const imageInspections = count("inspect_images");
  const subagentSpawns = count("invoke_subagent");
  const subagentMessages = count("send_message");
  const subagentWaits = count("await_subagents");
  const subagentManages = count("manage_subagents");
  const swarmOps = count("swarm");
  const swarmPosts = count("post_message");
  const swarmReads = count("read_board");
  const swarmWaits = count("swarm_wait");
  const swarmPlans = count("swarm_plan");
  const appStages = count("app_stage");
  const appManifests = count("app_manifest_set");
  const appBackendTests = count("app_backend_test");
  const appFrontendChecks = count("app_frontend_lint");
  const appDeploys = count("app_deploy");
  const appLogs = count("app_server_logs");
  const mcp = names.filter((n) => isMcpToolName(n)).length;

  const accounted =
    files +
    searches +
    inspections +
    commands +
    waits +
    edits +
    questions +
    webPages +
    webSearches +
    bgChecks +
    bgCancels +
    todoWrites +
    goalChecks +
    goalUpdates +
    skills +
    widgetUpdates +
    widgetLints +
    widgetInspects +
    checkpoints +
    userMessages +
    finishes +
    historyLookups +
    explorations +
    imageInspections +
    subagentSpawns +
    subagentMessages +
    subagentWaits +
    subagentManages +
    swarmOps +
    swarmPosts +
    swarmReads +
    swarmWaits +
    swarmPlans +
    appStages +
    appManifests +
    appBackendTests +
    appFrontendChecks +
    appDeploys +
    appLogs +
    mcp;
  const others = Math.max(0, units.length - accounted);

  type SummaryBucket = { label: string; count: number; order: number };
  const buckets: SummaryBucket[] = [];
  const push = (label: string, bucketCount: number) => {
    if (bucketCount > 0) {
      buckets.push({ label, count: bucketCount, order: buckets.length });
    }
  };

  const exploreParts: string[] = [];
  if (files > 0) exploreParts.push(plural(files, "file"));
  if (searches > 0) exploreParts.push(plural(searches, "search", "searches"));
  if (inspections > 0) exploreParts.push(plural(inspections, "directory", "directories"));
  const exploreTotal = files + searches + inspections;
  if (exploreTotal > 0) push(`Explored ${exploreParts.join(", ")}`, exploreTotal);

  if (commands > 0) push(`Ran ${plural(commands, "command")}`, commands);
  if (waits > 0) push("Waited", waits);
  if (edits > 0) push(`Made ${plural(edits, "edit")}`, edits);
  if (questions > 0) push(`Asked ${plural(questions, "question")}`, questions);
  if (webSearches > 0) push(`Ran ${plural(webSearches, "web search", "web searches")}`, webSearches);
  if (webPages > 0) push(`Fetched ${plural(webPages, "page")}`, webPages);
  if (bgChecks > 0) push(`Checked ${plural(bgChecks, "job")}`, bgChecks);
  if (bgCancels > 0) push(`Stopped ${plural(bgCancels, "job")}`, bgCancels);
  if (todoWrites > 0) push("Updated task plan", todoWrites);
  if (goalUpdates > 0) push("Updated goal", goalUpdates);
  if (goalChecks > 0) push("Checked goal", goalChecks);
  if (skills > 0) push(`Loaded ${plural(skills, "skill")}`, skills);
  if (widgetUpdates > 0) push(`Updated ${plural(widgetUpdates, "widget")}`, widgetUpdates);
  if (widgetLints > 0) push(`Linted ${plural(widgetLints, "widget")}`, widgetLints);
  if (widgetInspects > 0) push(`Inspected ${plural(widgetInspects, "widget")}`, widgetInspects);
  if (checkpoints > 0) push(`Recorded ${plural(checkpoints, "checkpoint")}`, checkpoints);
  if (userMessages > 0) push(`Sent ${plural(userMessages, "message")}`, userMessages);
  if (finishes > 0) push("Completed response", finishes);
  if (historyLookups > 0) push(`Checked history${historyLookups > 1 ? ` (${historyLookups})` : ""}`, historyLookups);
  if (explorations > 0) push(`Investigated ${plural(explorations, "area")}`, explorations);
  if (imageInspections > 0) push(`Inspected images${imageInspections > 1 ? ` (${imageInspections})` : ""}`, imageInspections);
  if (subagentSpawns > 0) push(`Delegated ${plural(subagentSpawns, "subagent")}`, subagentSpawns);
  if (subagentMessages > 0) push(`Messaged ${plural(subagentMessages, "subagent")}`, subagentMessages);
  if (subagentWaits > 0) push("Awaited subagents", subagentWaits);
  if (subagentManages > 0) push("Managed subagents", subagentManages);
  if (swarmOps > 0) push(`Coordinated swarm${swarmOps > 1 ? ` (${swarmOps})` : ""}`, swarmOps);
  if (swarmPosts > 0) push(`Posted ${plural(swarmPosts, "board update")}`, swarmPosts);
  if (swarmReads > 0) push(`Read board${swarmReads > 1 ? ` (${swarmReads})` : ""}`, swarmReads);
  if (swarmPlans > 0) push("Updated swarm plan", swarmPlans);
  if (swarmWaits > 0) push("Waited on board", swarmWaits);
  if (appDeploys > 0) push("Launched app", appDeploys);
  if (appManifests > 0) push("Updated app details", appManifests);
  if (appBackendTests > 0) push(`Tested app logic${appBackendTests > 1 ? ` (${appBackendTests})` : ""}`, appBackendTests);
  if (appFrontendChecks > 0) push(`Checked app interface${appFrontendChecks > 1 ? ` (${appFrontendChecks})` : ""}`, appFrontendChecks);
  if (appLogs > 0) push(`Checked app logs${appLogs > 1 ? ` (${appLogs})` : ""}`, appLogs);
  if (appStages > 0) push("Updated build progress", appStages);
  if (mcp > 0) push(`Used ${plural(mcp, "MCP tool")}`, mcp);
  if (others > 0) push(plural(others, "call"), others);
  if ((extra?.texts || 0) > 0) push(plural(extra!.texts!, "note"), extra!.texts!);
  if (buckets.length === 0) return (extra?.thoughts || 0) > 0 ? "Thinking" : "Tools";

  const selected =
    buckets.length > 3
      ? [...buckets]
          .sort((a, b) => b.count - a.count || a.order - b.order)
          .slice(0, 3)
      : buckets;
  return selected.map((b) => b.label).join(" · ");
}
export function toolRowKey(msgId: string, u: ToolUnit, fallback: number) {
  return `${msgId}:${u.call?.toolId || u.result?.toolId || "u" + fallback}`;
}
