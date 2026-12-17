import type { BadgeTone } from "../../../ds/components/controls";
import type { IconTileTone } from "./Inventory";
import type {
  McpServerStatus,
  McpServerSummary,
  PluginStatus,
  PluginSummary,
  Project,
  SkillConfig,
  WorkspaceTrustState,
} from "../../types";

export function isPluginExceptionStatus(status: PluginStatus): boolean {
  return (
    status === "setup_needed" ||
    status === "auth_needed" ||
    status === "trust_required" ||
    status === "reapproval_required" ||
    status === "error" ||
    status === "warning"
  );
}

export function isMcpExceptionStatus(status: McpServerStatus): boolean {
  return (
    status === "auth_needed" ||
    status === "setup_needed" ||
    status === "trust_required" ||
    status === "reapproval_required" ||
    status === "error"
  );
}

export function skillIconTone(
  sk: Pick<SkillConfig, "name" | "base" | "mode">,
  active = true,
): IconTileTone {
  if (!active) return "muted";
  if (sk.base) {
    if (sk.name === "build") return "accent";
    if (sk.name === "plan") return "violet";
    if (sk.name === "learning") return "amber";
    if (sk.name === "talk" || sk.mode === "talk") return "green";
    return "sky";
  }
  return "neutral";
}

/**
 * Concise, human-facing UI description for skills: prevents raw model-prompt
 * instructions from leaking into list rows and normalizes sentence punctuation.
 */
export function formatSkillDescription(
  sk: Pick<SkillConfig, "name" | "description">,
): string {
  const raw = (sk.description || "").trim();
  if (!raw) return "";
  if (
    sk.name === "generative_ui_agentic" ||
    /^activate when an interactive visual widget\b/i.test(raw)
  ) {
    return "Render interactive diagrams, simulators, and visual widgets inline in agentic answers.";
  }
  return /[.!?…)]$/.test(raw) ? raw : `${raw}.`;
}

/** Turn internal icon tokens like `lucide:rocket` into clean human labels (`Rocket`). */
export function formatIconLabel(raw?: string | null): string {
  const cleaned = (raw || "").trim().replace(/^(?:lucide|mdi):/i, "");
  if (!cleaned) return "";
  const words = cleaned.split(/[-_]+/).filter(Boolean);
  if (words.length === 0) return "";
  return words
    .map((word, idx) =>
      idx === 0 ? word.charAt(0).toUpperCase() + word.slice(1) : word.toLowerCase(),
    )
    .join(" ");
}

export function pluginStatusMeta(status: PluginStatus): { tone: BadgeTone; label: string } {
  switch (status) {
    case "enabled":
      return { tone: "success", label: "Enabled" };
    case "setup_needed":
      return { tone: "warning", label: "Setup required" };
    case "auth_needed":
      return { tone: "warning", label: "Auth needed" };
    case "trust_required":
      return { tone: "warning", label: "Restricted" };
    case "reapproval_required":
      return { tone: "warning", label: "Re-approval needed" };
    case "error":
      return { tone: "danger", label: "Error" };
    case "warning":
      return { tone: "warning", label: "Warning" };
    default:
      return { tone: "neutral", label: "Disabled" };
  }
}

export const MCP_IDLE_TOOLTIP =
  "Connects automatically when a session opens in this workspace";

export function mcpStatusMeta(
  status: McpServerStatus,
): { tone: BadgeTone; label: string; tip?: string } {
  switch (status) {
    case "connected":
      return { tone: "success", label: "Connected" };
    case "initializing":
      return { tone: "info", label: "Connecting" };
    case "idle":
      return { tone: "neutral", label: "On demand", tip: MCP_IDLE_TOOLTIP };
    case "auth_needed":
      return { tone: "warning", label: "Auth needed" };
    case "setup_needed":
      return { tone: "warning", label: "Setup needed" };
    case "trust_required":
      return { tone: "warning", label: "Restricted" };
    case "reapproval_required":
      return { tone: "warning", label: "Re-approval needed" };
    case "error":
      return { tone: "danger", label: "Error" };
    default:
      return { tone: "neutral", label: "Disabled" };
  }
}

export function normalizeWorkspacePath(raw?: string): string {
  if (!raw) return "";
  let s = raw.trim().replace(/\\/g, "/");
  if (s.length > 1) s = s.replace(/\/+$/, "");
  if (/^[a-zA-Z]:(?:\/|$)/.test(s)) s = s.toLowerCase();
  return s;
}

export function findProjectForWorkspace(
  projects: Project[],
  workspacePath?: string,
  projectId?: string,
): Project | undefined {
  if (projectId) {
    const byId = projects.find((proj) => proj.id === projectId);
    if (byId) return byId;
  }
  if (!workspacePath) return undefined;
  const exact = projects.find((proj) => proj.path === workspacePath);
  if (exact) return exact;
  const target = normalizeWorkspacePath(workspacePath);
  if (!target) return undefined;
  return projects.find((proj) => normalizeWorkspacePath(proj.path) === target);
}

export function workspaceDisplayName(
  projects: Project[],
  workspacePath?: string,
  projectId?: string,
): string {
  const proj = findProjectForWorkspace(projects, workspacePath, projectId);
  if (proj?.name) return proj.name;
  if (!workspacePath) return "Workspace";
  const cleaned = workspacePath.trim().replace(/[\\/]+$/, "");
  const parts = cleaned.split(/[\\/]/).filter(Boolean);
  return parts[parts.length - 1] || cleaned || "Workspace";
}

export function resolveWorkspaceTrustState(
  project: Project | undefined,
  statuses: Array<PluginStatus | McpServerStatus>,
): WorkspaceTrustState {
  if (statuses.some((st) => st === "reapproval_required")) {
    return "reapproval_required";
  }
  if (statuses.some((st) => st === "trust_required")) {
    return "untrusted";
  }
  if (project?.trustState) return project.trustState;
  if (project?.trusted === true) return "trusted";
  return "untrusted";
}

export function findParentPlugin(
  plugins: PluginSummary[],
  srv: Pick<McpServerSummary, "pluginDir" | "workspacePath">,
): PluginSummary | undefined {
  if (!srv.pluginDir) return undefined;
  if (srv.workspacePath) {
    const normWs = normalizeWorkspacePath(srv.workspacePath);
    return plugins.find(
      (pl) =>
        pl.dir === srv.pluginDir &&
        pl.scope === "workspace" &&
        (pl.workspacePath === srv.workspacePath ||
          normalizeWorkspacePath(pl.workspacePath) === normWs),
    );
  }
  return (
    plugins.find(
      (pl) => pl.dir === srv.pluginDir && pl.scope !== "workspace" && !pl.workspacePath,
    ) ??
    plugins.find((pl) => pl.dir === srv.pluginDir && !pl.workspacePath)
  );
}

function extractUrlHost(raw: string): string | null {
  const quoted = raw.match(/https?:\/\/([^/"'\s:]+(?::\d+)?)/i);
  if (quoted?.[1]) return quoted[1];
  return null;
}

/**
 * Turn raw Go transport / MCP error chains into a calm, readable 1-line summary.
 * Full raw text stays available in tooltips and the Diagnostics tab.
 */
export function formatCompactError(raw?: string): string {
  const text = (raw || "").trim().replace(/\s+/g, " ");
  if (!text) return "";

  const host = extractUrlHost(text);

  // DNS lookup failure
  const dnsMatch = text.match(/lookup\s+([^\s:]+):\s*(no such host|server misbehaving|temporary failure)/i);
  if (dnsMatch?.[1]) {
    return `Cannot reach ${dnsMatch[1]} — host not found`;
  }

  // Connection refused
  if (/connection refused|actively refused/i.test(text)) {
    return host ? `Cannot connect to ${host} — connection refused` : "Connection refused";
  }

  // Timeout
  if (/context deadline exceeded|i\/o timeout|timed?\s*out/i.test(text)) {
    return host ? `Timed out connecting to ${host}` : "Connection timed out";
  }

  // TLS / certificate
  if (/\bx509:|tls:|certificate/i.test(text)) {
    return host ? `TLS error connecting to ${host}` : "TLS certificate error";
  }

  // Missing executable
  const execMatch = text.match(/exec:\s*"([^"]+)":\s*(?:executable file not found|file does not exist)/i);
  if (execMatch?.[1]) {
    return `Command "${execMatch[1]}" not found`;
  }

  // HTTP status codes
  const statusMatch = text.match(/\b(?:http|status)\s*(?:code\s*)?([45]\d{2})\b/i);
  if (statusMatch?.[1]) {
    const code = Number(statusMatch[1]);
    if (code === 401) return "Authentication failed (401)";
    if (code === 403) return "Access denied (403)";
    if (code === 404) return host ? `Endpoint not found on ${host} (404)` : "Endpoint not found (404)";
    if (code === 429) return "Rate limited by server (429)";
    if (code >= 500) return `Server returned HTTP ${code}`;
  }

  // Unexpected EOF / process exit
  if (/\bunexpected eof\b|\beof\b/i.test(text)) {
    return "Server closed the connection unexpectedly";
  }

  // Strip repetitive Go transport prefixes
  let cleaned = text
    .replace(/^(?:mcp\s+(?:http|stdio)\s+[a-z_-]+:\s*)+/i, "")
    .replace(/^(?:(?:Post|Get|Put|Delete|Head)\s+"[^"]+":\s*)+/i, "")
    .replace(/^(?:dial\s+tcp(?:\s+[^:]+)?:\s*)+/i, "")
    .trim();

  if (!cleaned) cleaned = text;
  return cleaned.charAt(0).toUpperCase() + cleaned.slice(1);
}

/**
 * Strip redundant file/path prefixes from QuickJS skill load errors into a crisp 1-line summary.
 * Example: "skill broken_demo.js: skills/broken_demo.js: at skills/broken_demo.js:5:1: unexpected token"
 * -> "Line 5:1 · unexpected token"
 */
export function formatCompactSkillError(raw?: string, file?: string): string {
  const text = (raw || "").trim().replace(/\s+/g, " ");
  if (!text) return "Failed to load skill module";

  const baseName = (file || "").replace(/^.*[\\/]/, "");
  let lineCol = "";
  const locMatch = text.match(/(?:\.js|\.mjs):(\d+):(\d+)/i) ?? text.match(/\bline\s+(\d+)(?::(\d+))?/i);
  if (locMatch?.[1]) {
    lineCol = locMatch[2] ? `Line ${locMatch[1]}:${locMatch[2]}` : `Line ${locMatch[1]}`;
  }

  let cleaned = text
    .replace(/^(?:skill\s+[^\s:]+:\s*)+/i, "")
    .replace(/^(?:(?:at\s+)?(?:skills\/)?[^\s:]+\.m?js(?::\d+(?::\d+)?)?:?\s*)+/gi, "")
    .replace(/\s+at\s+(?:skills\/)?[^\s)]+\.m?js(?::\d+(?::\d+)?)?/gi, "")
    .replace(/\((?:skills\/)?[^\s)]+\.m?js(?::\d+(?::\d+)?)?\)/gi, "")
    .replace(/^(?:SyntaxError|ReferenceError|TypeError|Error):\s*/i, "")
    .replace(/^[:\s-]+/, "")
    .trim();

  if (baseName) {
    const escaped = baseName.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
    cleaned = cleaned.replace(new RegExp(`^(?:skills\\/)?${escaped}(?::\\d+(?::\\d+)?)?:?\\s*`, "i"), "").trim();
  }

  if (!cleaned) cleaned = text;
  if (lineCol) {
    return `${lineCol} · ${cleaned}`;
  }
  return cleaned.charAt(0).toUpperCase() + cleaned.slice(1);
}

export function formatPluginCounts(counts: PluginSummary["counts"]): string {
  const parts: string[] = [];
  if (counts.mcps > 0) parts.push(`${counts.mcps} MCP`);
  if (counts.skills > 0) parts.push(`${counts.skills} ${counts.skills === 1 ? "skill" : "skills"}`);
  if (counts.rules > 0) parts.push(`${counts.rules} ${counts.rules === 1 ? "rule" : "rules"}`);
  if (counts.hooks > 0) parts.push(`${counts.hooks} ${counts.hooks === 1 ? "hook" : "hooks"}`);
  return parts.join(" · ");
}
