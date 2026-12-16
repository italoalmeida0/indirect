export type McpCallKind = "call" | "list_resources" | "read_resource" | "tool_schema";

export interface McpCallMeta {
  kind: McpCallKind;
  serverId?: string;
  serverName: string;
  remoteToolName?: string;
  uri?: string;
  argumentsObj?: unknown;
  authNeeded: boolean;
  resourceCount?: number;
}

export interface ParsedMcpResourceItem {
  uri: string;
  name?: string;
  description?: string;
  mimeType?: string;
}

/** Matches all native MCP bridge tools and eager MCP tools (mcp_<srv>_<tool> and legacy mcp__). */
export function isMcpToolName(name?: string): boolean {
  if (!name) return false;
  return (
    name === "call_mcp_tool" ||
    name === "list_resources" ||
    name === "read_resource" ||
    name === "mcp_tool_schema" ||
    name.startsWith("mcp_")
  );
}

function firstStr(...vals: unknown[]): string {
  for (const v of vals) {
    if (typeof v === "string" && v.trim()) return v.trim();
  }
  return "";
}

function splitEagerToolName(rawName: string): { server: string; tool: string } {
  if (rawName.startsWith("mcp__")) {
    const body = rawName.slice(5).replace(/_[a-f0-9]{12}$/, "");
    const idx = body.indexOf("__");
    if (idx > 0) {
      return { server: body.slice(0, idx), tool: body.slice(idx + 2) };
    }
    return { server: body, tool: "" };
  }
  if (rawName.startsWith("mcp_")) {
    const body = rawName.slice(4);
    const idx = body.indexOf("_");
    if (idx > 0) {
      return { server: body.slice(0, idx), tool: body.slice(idx + 1) };
    }
    return { server: body, tool: "" };
  }
  return { server: "", tool: rawName };
}

export function parseMcpCallMeta(
  toolName: string,
  args: Record<string, unknown> | undefined,
  details: Record<string, unknown> | undefined,
): McpCallMeta {
  const a = args && typeof args === "object" ? args : {};
  const d = details && typeof details === "object" ? details : {};
  const authNeeded = Boolean(d.auth_needed ?? d.authNeeded);
  const serverId = firstStr(d.server_id, d.serverId) || undefined;

  if (toolName === "list_resources") {
    const serverName = firstStr(
      d.server_name,
      d.serverName,
      a.server_name,
      a.ServerName,
      a.server,
    );
    const resourceCount =
      typeof d.resource_count === "number"
        ? d.resource_count
        : Array.isArray(d.resources)
          ? d.resources.length
          : undefined;
    return { kind: "list_resources", serverId, serverName, authNeeded, resourceCount };
  }

  if (toolName === "read_resource") {
    const serverName = firstStr(
      d.server_name,
      d.serverName,
      a.server_name,
      a.ServerName,
      a.server,
    );
    const uri = firstStr(d.uri, a.uri, a.Uri);
    return { kind: "read_resource", serverId, serverName, uri: uri || undefined, authNeeded };
  }

  if (toolName === "mcp_tool_schema") {
    const serverName = firstStr(
      d.server_name,
      d.serverName,
      a.server_name,
      a.ServerName,
      a.server,
    );
    const remoteToolName = firstStr(
      d.tool_name,
      d.toolName,
      a.tool_name,
      a.ToolName,
      a.tool,
    );
    return {
      kind: "tool_schema",
      serverId,
      serverName,
      remoteToolName: remoteToolName || undefined,
      authNeeded,
    };
  }

  if (toolName === "call_mcp_tool") {
    const serverName = firstStr(
      d.server_name,
      d.serverName,
      a.server_name,
      a.ServerName,
      a.server,
    );
    const remoteToolName = firstStr(
      d.tool_name,
      d.toolName,
      a.tool_name,
      a.ToolName,
      a.tool,
    );
    const argumentsObj = a.arguments ?? a.Arguments ?? a.args;
    return {
      kind: "call",
      serverId,
      serverName,
      remoteToolName: remoteToolName || undefined,
      argumentsObj,
      authNeeded,
    };
  }

  // Eager mcp_<server>_<tool> (or legacy mcp__<server>__<tool>): prefer daemon-stamped details.
  const fallback = splitEagerToolName(toolName);
  const serverName = firstStr(d.server_name, d.serverName) || fallback.server;
  const remoteToolName = firstStr(d.tool_name, d.toolName) || fallback.tool;
  return {
    kind: "call",
    serverId,
    serverName,
    remoteToolName: remoteToolName || undefined,
    argumentsObj: Object.keys(a).length > 0 ? a : undefined,
    authNeeded,
  };
}

export function parseMcpResourcesList(
  output: string,
  details?: Record<string, unknown>,
): ParsedMcpResourceItem[] {
  const fromDetails = details?.resources;
  if (Array.isArray(fromDetails)) {
    return fromDetails
      .filter((r): r is Record<string, unknown> => Boolean(r && typeof r === "object"))
      .map((r) => ({
        uri: String(r.uri || ""),
        ...(typeof r.name === "string" ? { name: r.name } : {}),
        ...(typeof r.description === "string" ? { description: r.description } : {}),
        ...(typeof (r.mimeType ?? r.mime_type) === "string"
          ? { mimeType: String(r.mimeType ?? r.mime_type) }
          : {}),
      }))
      .filter((r) => r.uri.length > 0);
  }
  const trimmed = (output || "").trim();
  if (!trimmed.startsWith("[") && !trimmed.startsWith("{")) return [];
  try {
    const parsed = JSON.parse(trimmed);
    const arr = Array.isArray(parsed)
      ? parsed
      : parsed && typeof parsed === "object" && Array.isArray((parsed as any).resources)
        ? (parsed as any).resources
        : [];
    return arr
      .filter((r: unknown): r is Record<string, unknown> => Boolean(r && typeof r === "object"))
      .map((r: Record<string, unknown>) => ({
        uri: String(r.uri || ""),
        ...(typeof r.name === "string" ? { name: r.name } : {}),
        ...(typeof r.description === "string" ? { description: r.description } : {}),
        ...(typeof (r.mimeType ?? r.mime_type) === "string"
          ? { mimeType: String(r.mimeType ?? r.mime_type) }
          : {}),
      }))
      .filter((r: ParsedMcpResourceItem) => r.uri.length > 0);
  } catch {
    return [];
  }
}
