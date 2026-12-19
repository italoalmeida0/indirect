import type { ToolUnit } from "../types";
import { isMcpToolName } from "./mcpTools";
import { tryParseArgs } from "./tools";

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
  const commands = count("bash", "run_code", "exec_script", "python");
  const waits = count("bg_await");
  const edits = count("edit", "write", "patch");
  const questions = count("question");
  const webPages = count("fetch_url");
  const webSearches = count("search_web");
  const bgChecks = count("bg_check", "bg_list", "bg_tail");
  const bgCancels = count("bg_cancel");
  const todoWrites = count("todo", "todowrite");
  const todoReads = count("todoread");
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
  const summaries = count("summary");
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
    todoReads +
    goalChecks +
    goalUpdates +
    skills +
    widgetUpdates +
    widgetLints +
    widgetInspects +
    summaries +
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
  if (todoReads > 0) push("Checked task plan", todoReads);
  if (goalUpdates > 0) push("Updated goal", goalUpdates);
  if (goalChecks > 0) push("Checked goal", goalChecks);
  if (skills > 0) push(`Loaded ${plural(skills, "skill")}`, skills);
  if (widgetUpdates > 0) push(`Updated ${plural(widgetUpdates, "widget")}`, widgetUpdates);
  if (widgetLints > 0) push(`Linted ${plural(widgetLints, "widget")}`, widgetLints);
  if (widgetInspects > 0) push(`Inspected ${plural(widgetInspects, "widget")}`, widgetInspects);
  if (summaries > 0) push(`Recorded ${plural(summaries, "summary", "summaries")}`, summaries);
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
