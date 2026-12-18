import type { ToolUnit } from "../types";
import { isMcpToolName } from "./mcpTools";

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
  const commands = count("bash", "exec_script", "python");
  const waits = count("bg_await");
  const edits = count("edit", "write", "patch");
  const questions = count("question");
  const webPages = count("fetch_url");
  const webSearches = count("search_web");
  const bgChecks = count("bg_check", "bg_list", "bg_tail");
  const bgCancels = count("bg_cancel");
  const todoWrites = count("todo", "todowrite");
  const todoReads = count("todoread");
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

  const parts: string[] = [];
  const exploreParts: string[] = [];
  if (files > 0) exploreParts.push(plural(files, "file"));
  if (searches > 0) exploreParts.push(plural(searches, "search", "searches"));
  if (inspections > 0) exploreParts.push(plural(inspections, "directory", "directories"));
  if (exploreParts.length > 0) parts.push(`Explored ${exploreParts.join(", ")}`);

  if (commands > 0) parts.push(`Ran ${plural(commands, "command")}`);
  if (waits > 0) parts.push("Waited");
  if (edits > 0) parts.push(`Made ${plural(edits, "edit")}`);
  if (questions > 0) parts.push(`Asked ${plural(questions, "question")}`);
  if (webSearches > 0) parts.push(`Ran ${plural(webSearches, "web search", "web searches")}`);
  if (webPages > 0) parts.push(`Fetched ${plural(webPages, "page")}`);
  if (bgChecks > 0) parts.push(`Checked ${plural(bgChecks, "job")}`);
  if (bgCancels > 0) parts.push(`Stopped ${plural(bgCancels, "job")}`);
  if (todoWrites > 0) parts.push("Updated task plan");
  if (todoReads > 0) parts.push("Checked task plan");
  if (skills > 0) parts.push(`Loaded ${plural(skills, "skill")}`);
  if (widgetUpdates > 0) parts.push(`Updated ${plural(widgetUpdates, "widget")}`);
  if (widgetLints > 0) parts.push(`Linted ${plural(widgetLints, "widget")}`);
  if (widgetInspects > 0) parts.push(`Inspected ${plural(widgetInspects, "widget")}`);
  if (summaries > 0) parts.push(`Recorded ${plural(summaries, "summary", "summaries")}`);
  if (userMessages > 0) parts.push(`Sent ${plural(userMessages, "message")}`);
  if (finishes > 0) parts.push("Completed response");
  if (historyLookups > 0) parts.push(`Checked history${historyLookups > 1 ? ` (${historyLookups})` : ""}`);
  if (explorations > 0) parts.push(`Investigated ${plural(explorations, "area")}`);
  if (imageInspections > 0) parts.push(`Inspected images${imageInspections > 1 ? ` (${imageInspections})` : ""}`);
  if (subagentSpawns > 0) parts.push(`Delegated ${plural(subagentSpawns, "subagent")}`);
  if (subagentMessages > 0) parts.push(`Messaged ${plural(subagentMessages, "subagent")}`);
  if (subagentWaits > 0) parts.push("Awaited subagents");
  if (subagentManages > 0) parts.push("Managed subagents");
  if (swarmOps > 0) parts.push(`Coordinated swarm${swarmOps > 1 ? ` (${swarmOps})` : ""}`);
  if (swarmPosts > 0) parts.push(`Posted ${plural(swarmPosts, "board update")}`);
  if (swarmReads > 0) parts.push(`Read board${swarmReads > 1 ? ` (${swarmReads})` : ""}`);
  if (swarmPlans > 0) parts.push("Updated swarm plan");
  if (swarmWaits > 0) parts.push("Waited on board");
  if (mcp > 0) parts.push(`Used ${plural(mcp, "MCP tool")}`);
  if (others > 0) parts.push(plural(others, "call"));
  if ((extra?.texts || 0) > 0) parts.push(plural(extra!.texts!, "note"));
  if (parts.length === 0) return (extra?.thoughts || 0) > 0 ? "Thinking" : "Tools";
  return parts.join(" · ");
}
export function toolRowKey(msgId: string, u: ToolUnit, fallback: number) {
  return `${msgId}:${u.call?.toolId || u.result?.toolId || "u" + fallback}`;
}
