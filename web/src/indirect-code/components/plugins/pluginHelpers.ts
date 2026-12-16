import type { BadgeTone } from "../../../ds/components/controls";
import type {
  McpServerStatus,
  McpServerSummary,
  PluginStatus,
  PluginSummary,
  Project,
  WorkspaceTrustState,
} from "../../types";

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
