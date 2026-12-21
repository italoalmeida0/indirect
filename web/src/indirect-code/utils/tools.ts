import { displayToolArgs } from "../live";
import type { ToolCat } from "../types";

export function tryParseArgs(a?: string): any {
  return displayToolArgs(a);
}

/** Authoritative catalog of canonical Go daemon builtin tool names. */
export const DAEMON_BUILTIN_TOOLS = [
  "read",
  "write",
  "edit",
  "glob",
  "search",
  "inspect",
  "bash",
  "run_code",
  "web_search",
  "fetch_url",
  "bg_check",
  "bg_await",
  "bg_cancel",
  "question",
  "todo",
  "goal",
  "use_skill",
  "widget_set",
  "widget_list",
  "widget_lint",
  "widget_read",
  "widget_edit",
  "checkpoint",
  "message_user",
  "finish_entire_request",
  "session_history",
  "explore",
  "inspect_images",
  "invoke_subagent",
  "send_message",
  "await_subagents",
  "manage_subagents",
  "swarm",
  "post_message",
  "read_board",
  "swarm_wait",
  "swarm_plan",
  "call_mcp_tool",
  "list_resources",
  "read_resource",
  "mcp_tool_schema",
  "app_stage",
  "app_manifest_set",
  "app_backend_test",
  "app_frontend_lint",
  "app_deploy",
  "app_server_logs",
] as const;

const DAEMON_BUILTIN_SET: ReadonlySet<string> = new Set<string>(DAEMON_BUILTIN_TOOLS);

export function isDaemonBuiltinTool(name?: string): boolean {
  return Boolean(name && DAEMON_BUILTIN_SET.has(name));
}

interface NormalizedTodoItem {
  id: string;
  text: string;
  status: "pending" | "in_progress" | "completed";
}

function normalizeTodoStatus(raw: unknown): "pending" | "in_progress" | "completed" {
  const s = String(raw || "").trim().toLowerCase();
  if (s === "completed" || s === "done") return "completed";
  if (s === "in_progress" || s === "in-progress" || s === "active" || s === "running") return "in_progress";
  return "pending";
}

function normalizeTodoArray(arr: unknown[]): NormalizedTodoItem[] {
  const out: NormalizedTodoItem[] = [];
  for (let i = 0; i < arr.length; i++) {
    const it = arr[i] as any;
    if (!it || typeof it !== "object") continue;
    const text = String(it.text ?? it.content ?? it.title ?? "").trim();
    if (!text) continue;
    const id = String(it.id ?? i + 1).trim() || String(i + 1);
    out.push({ id, text, status: normalizeTodoStatus(it.status) });
  }
  return out;
}

/** Extracts normalized checklist items from toolDetails, call args, or JSON result text. */
export function extractTodoItems(args: any, resText?: string, details?: any): NormalizedTodoItem[] {
  if (Array.isArray(details?.items)) {
    const items = normalizeTodoArray(details.items);
    if (items.length > 0 || details.items.length === 0) return items;
  }
  if (Array.isArray(args?.items)) {
    return normalizeTodoArray(args.items);
  }
  const trimmed = String(resText || "").trim();
  if (trimmed.startsWith("[") || trimmed.startsWith("{")) {
    try {
      const parsed = JSON.parse(trimmed);
      if (Array.isArray(parsed)) return normalizeTodoArray(parsed);
      if (parsed && typeof parsed === "object" && Array.isArray(parsed.items)) {
        return normalizeTodoArray(parsed.items);
      }
    } catch {
      // ignore non-JSON or partial stream text
    }
  }
  return [];
}

/** Resolves widget identifier across args (`id` or `widget_id`) and `toolDetails`. */
export function resolveWidgetId(args: any, details?: any): string {
  return String(args?.id || args?.widget_id || details?.id || details?.path || "").trim();
}

export function toolCatOf(name?: string): ToolCat {
  if (
    name === "read" ||
    name === "glob" ||
    name === "search" ||
    name === "inspect" ||
    name === "session_history"
  ) {
    return "explore";
  }
  if (name === "bash" || name === "run_code") return "command";
  if (name === "edit" || name === "write") return "edit";
  return "other";
}
