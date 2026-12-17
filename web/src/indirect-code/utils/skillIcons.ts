import { registry } from "virtual:icons";

export type SkillIconCategory =
  | "modes"
  | "code"
  | "research"
  | "data"
  | "security"
  | "design"
  | "general";

export interface SkillIconOption {
  id: string;
  label: string;
  category: SkillIconCategory;
  keywords: readonly string[];
}

export const SKILL_ICON_CATEGORIES: readonly { id: "all" | SkillIconCategory; label: string }[] = [
  { id: "all", label: "All" },
  { id: "modes", label: "Modes" },
  { id: "code", label: "Code" },
  { id: "research", label: "Research" },
  { id: "data", label: "Data" },
  { id: "security", label: "Security" },
  { id: "design", label: "Design" },
  { id: "general", label: "General" },
];

export const DEFAULT_BASE_SKILL_ICON = "lucide:layers";
export const DEFAULT_ADDON_SKILL_ICON = "lucide:sparkles";

/**
 * Curated offline skill icon catalog. Every `"lucide:..."` literal below is
 * discovered at build time by `plugins/iconify-solid-plugin.ts` and bundled
 * into `virtual:icons`, keeping skill icon rendering 100% CSP-safe and
 * zero-network.
 */
export const SKILL_ICON_CATALOG: readonly SkillIconOption[] = [
  // Modes & Roles
  { id: "lucide:hammer", label: "Hammer", category: "modes", keywords: ["build", "implement", "craft", "work"] },
  { id: "lucide:list-checks", label: "Checklist", category: "modes", keywords: ["plan", "tasks", "steps", "spec"] },
  { id: "lucide:graduation-cap", label: "Learning", category: "modes", keywords: ["tutor", "teach", "study", "school"] },
  { id: "lucide:messages-square", label: "Conversation", category: "modes", keywords: ["talk", "chat", "discuss", "assistant"] },
  { id: "lucide:layers", label: "Layers", category: "modes", keywords: ["base", "stack", "architecture", "mode"] },
  { id: "lucide:sparkles", label: "Sparkles", category: "modes", keywords: ["skill", "addon", "ai", "magic"] },
  { id: "lucide:brain", label: "Brain", category: "modes", keywords: ["think", "reason", "coach", "mentor"] },
  { id: "lucide:bot", label: "Agent", category: "modes", keywords: ["ai", "automation", "robot", "assistant"] },
  { id: "lucide:compass", label: "Compass", category: "modes", keywords: ["explore", "navigate", "guide", "spatial"] },
  { id: "lucide:message-circle", label: "Chat", category: "modes", keywords: ["talk", "reply", "dialogue"] },
  { id: "lucide:school", label: "Academy", category: "modes", keywords: ["education", "learn", "course"] },
  { id: "lucide:languages", label: "Languages", category: "modes", keywords: ["translate", "locale", "tutor", "i18n"] },
  { id: "lucide:lightbulb", label: "Idea", category: "modes", keywords: ["brainstorm", "hint", "insight"] },
  { id: "lucide:target", label: "Target", category: "modes", keywords: ["focus", "goal", "precision"] },

  // Code & Engineering
  { id: "lucide:terminal", label: "Terminal", category: "code", keywords: ["cli", "shell", "bash", "command"] },
  { id: "lucide:code", label: "Code", category: "code", keywords: ["dev", "programming", "syntax", "script"] },
  { id: "lucide:code-2", label: "Code Brackets", category: "code", keywords: ["developer", "source", "editor"] },
  { id: "lucide:file-code", label: "Code File", category: "code", keywords: ["module", "script", "js", "ts"] },
  { id: "lucide:folder-code", label: "Workspace", category: "code", keywords: ["project", "repo", "codebase"] },
  { id: "lucide:bug", label: "Debug", category: "code", keywords: ["fix", "issue", "troubleshoot", "error"] },
  { id: "lucide:wrench", label: "Wrench", category: "code", keywords: ["repair", "refactor", "tools", "fix"] },
  { id: "lucide:git-branch", label: "Git Branch", category: "code", keywords: ["git", "vcs", "fork", "branch"] },
  { id: "lucide:git-fork", label: "Subagents", category: "code", keywords: ["subagents", "fork", "delegate", "parallel", "agents"] },
  { id: "lucide:folder-git-2", label: "Worktree", category: "code", keywords: ["git", "worktree", "repo", "isolated", "workspace"] },
  { id: "lucide:git-pull-request", label: "Pull Request", category: "code", keywords: ["review", "pr", "diff", "git"] },
  { id: "lucide:git-merge", label: "Git Merge", category: "code", keywords: ["merge", "integrate", "release"] },
  { id: "lucide:cpu", label: "Systems", category: "code", keywords: ["engineering", "hardware", "perf", "compute"] },
  { id: "lucide:blocks", label: "Blocks", category: "code", keywords: ["widgets", "ui", "components", "generative"] },
  { id: "lucide:package", label: "Package", category: "code", keywords: ["bundle", "deps", "npm", "release"] },
  { id: "lucide:puzzle", label: "Plugin", category: "code", keywords: ["extension", "addon", "integration"] },
  { id: "lucide:plug", label: "Connector", category: "code", keywords: ["mcp", "api", "integration", "hook"] },
  { id: "lucide:workflow", label: "Workflow", category: "code", keywords: ["pipeline", "ci", "automation", "graph"] },
  { id: "lucide:test-tube-2", label: "Tests", category: "code", keywords: ["qa", "unit", "testing", "verify"] },
  { id: "lucide:rocket", label: "Deploy", category: "code", keywords: ["ship", "launch", "release", "fast"] },
  { id: "lucide:zap", label: "Fast", category: "code", keywords: ["speed", "quick", "bolt", "perf"] },
  { id: "lucide:box", label: "Container", category: "code", keywords: ["docker", "sandbox", "module"] },

  // Research & Docs
  { id: "lucide:search", label: "Search", category: "research", keywords: ["find", "lookup", "investigate"] },
  { id: "lucide:scan-search", label: "Inspect", category: "research", keywords: ["audit", "review", "analyze"] },
  { id: "lucide:eye", label: "Review", category: "research", keywords: ["read-only", "watch", "inspect"] },
  { id: "lucide:globe", label: "Web", category: "research", keywords: ["internet", "browser", "fetch", "docs"] },
  { id: "lucide:book-open", label: "Docs", category: "research", keywords: ["education", "documentation", "read", "manual"] },
  { id: "lucide:library", label: "Library", category: "research", keywords: ["knowledge", "reference", "books"] },
  { id: "lucide:file-text", label: "Document", category: "research", keywords: ["markdown", "notes", "spec", "report"] },
  { id: "lucide:notebook-pen", label: "Notes", category: "research", keywords: ["write", "journal", "draft", "study"] },
  { id: "lucide:scroll-text", label: "Spec", category: "research", keywords: ["rfc", "policy", "contract", "rules"] },
  { id: "lucide:flask-conical", label: "Science", category: "research", keywords: ["experiment", "lab", "chemistry", "research"] },
  { id: "lucide:microscope", label: "Deep Dive", category: "research", keywords: ["analyze", "lab", "inspect", "science"] },
  { id: "lucide:atom", label: "Physics", category: "research", keywords: ["science", "quantum", "stem"] },
  { id: "lucide:dna", label: "Biology", category: "research", keywords: ["science", "genetics", "bio"] },
  { id: "lucide:orbit", label: "Visualizers", category: "research", keywords: ["simulation", "space", "graph", "physics"] },

  // Data, Finance & Business
  { id: "lucide:database", label: "Database", category: "data", keywords: ["sql", "postgres", "sqlite", "storage"] },
  { id: "lucide:chart-column", label: "Dashboard", category: "data", keywords: ["analytics", "metrics", "charts", "kpi", "bar"] },
  { id: "lucide:bar-chart-2", label: "Bar Chart", category: "data", keywords: ["stats", "report", "metrics"] },
  { id: "lucide:chart-line", label: "Trends", category: "data", keywords: ["timeseries", "forecast", "growth", "line"] },
  { id: "lucide:chart-pie", label: "Breakdown", category: "data", keywords: ["ratio", "share", "budget", "pie"] },
  { id: "lucide:table", label: "Table", category: "data", keywords: ["spreadsheet", "csv", "grid", "rows"] },
  { id: "lucide:calculator", label: "Math", category: "data", keywords: ["finance", "compute", "numbers"] },
  { id: "lucide:clipboard-list", label: "Forms", category: "data", keywords: ["survey", "checklist", "intake"] },
  { id: "lucide:clipboard-check", label: "Verify", category: "data", keywords: ["qa", "compliance", "audit"] },
  { id: "lucide:briefcase", label: "Business", category: "data", keywords: ["enterprise", "work", "product", "strategy"] },
  { id: "lucide:scale", label: "Compare", category: "data", keywords: ["tradeoffs", "legal", "balance"] },
  { id: "lucide:gavel", label: "Policy", category: "data", keywords: ["legal", "governance", "rules"] },
  { id: "lucide:gauge", label: "Benchmark", category: "data", keywords: ["performance", "latency", "speed"] },
  { id: "lucide:activity", label: "Monitor", category: "data", keywords: ["telemetry", "health", "pulse"] },

  // Security & Ops
  { id: "lucide:shield", label: "Shield", category: "security", keywords: ["security", "protect", "guard"] },
  { id: "lucide:shield-check", label: "Verified", category: "security", keywords: ["safe", "audit", "trust", "security"] },
  { id: "lucide:lock", label: "Lock", category: "security", keywords: ["private", "auth", "secret", "readonly"] },
  { id: "lucide:key", label: "Key", category: "security", keywords: ["credentials", "token", "crypto", "auth"] },
  { id: "lucide:server", label: "Server", category: "security", keywords: ["infra", "backend", "ops", "host"] },
  { id: "lucide:cloud", label: "Cloud", category: "security", keywords: ["aws", "gcp", "deploy", "infra"] },
  { id: "lucide:network", label: "Network", category: "security", keywords: ["http", "dns", "routing", "mesh", "swarm"] },
  { id: "lucide:hexagon", label: "Hive", category: "modes", keywords: ["swarm", "hive", "cells", "graph", "cluster"] },
  { id: "lucide:waypoints", label: "Orchestrate", category: "modes", keywords: ["swarm", "nodes", "graph", "subagents", "route"] },
  { id: "lucide:panel-right-open", label: "Inspect Open", category: "general", keywords: ["inspector", "pane", "sidebar", "split"] },
  { id: "lucide:panel-right-close", label: "Inspect Close", category: "general", keywords: ["inspector", "pane", "close", "collapse"] },
  { id: "lucide:at-sign", label: "Mention", category: "general", keywords: ["mention", "handle", "tag", "board"] },
  { id: "lucide:hash", label: "Channel", category: "general", keywords: ["channel", "seq", "number", "board"] },
  { id: "lucide:play", label: "Play", category: "general", keywords: ["start", "replay", "run", "resume"] },
  { id: "lucide:pause", label: "Pause", category: "general", keywords: ["pause", "hold", "replay", "wait"] },
  { id: "lucide:images", label: "Gallery", category: "design", keywords: ["screenshots", "timeline", "media", "photos"] },
  { id: "lucide:radar", label: "Scanner", category: "security", keywords: ["pentest", "detect", "monitor"] },
  { id: "lucide:stethoscope", label: "Diagnostics", category: "security", keywords: ["health", "debug", "triage"] },
  { id: "lucide:heart-pulse", label: "Health", category: "security", keywords: ["sre", "uptime", "vital"] },
  { id: "lucide:settings", label: "Config", category: "security", keywords: ["setup", "preferences", "admin"] },
  { id: "lucide:sliders-horizontal", label: "Tuning", category: "security", keywords: ["controls", "adjust", "options"] },
  { id: "lucide:funnel", label: "Filter", category: "security", keywords: ["triage", "query", "sort", "filter"] },

  // Design & Creative
  { id: "lucide:palette", label: "Design", category: "design", keywords: ["creative", "art", "color", "theme", "css"] },
  { id: "lucide:pen-tool", label: "Vector", category: "design", keywords: ["svg", "draw", "illustrate", "ui"] },
  { id: "lucide:pencil", label: "Edit", category: "design", keywords: ["write", "copy", "revise", "draft"] },
  { id: "lucide:wand-sparkles", label: "Polish", category: "design", keywords: ["enhance", "magic", "ux", "refine"] },
  { id: "lucide:gamepad-2", label: "Games", category: "design", keywords: ["interactive", "play", "canvas", "simulation"] },
  { id: "lucide:image", label: "Image", category: "design", keywords: ["photo", "media", "visual", "graphics"] },
  { id: "lucide:video", label: "Video", category: "design", keywords: ["media", "animation", "motion"] },
  { id: "lucide:audio-lines", label: "Audio", category: "design", keywords: ["sound", "voice", "music", "audio"] },
  { id: "lucide:feather", label: "Writing", category: "design", keywords: ["prose", "author", "editorial", "blog"] },

  // General
  { id: "lucide:star", label: "Favorite", category: "general", keywords: ["featured", "top", "highlight"] },
  { id: "lucide:flame", label: "Hot", category: "general", keywords: ["fire", "intense", "priority"] },
  { id: "lucide:check-circle", label: "Done", category: "general", keywords: ["approve", "ready", "success"] },
  { id: "lucide:flag", label: "Flag", category: "general", keywords: ["milestone", "mark", "feature"] },
  { id: "lucide:bookmark", label: "Bookmark", category: "general", keywords: ["save", "reference", "pin"] },
  { id: "lucide:tag", label: "Tag", category: "general", keywords: ["label", "category", "classify"] },
  { id: "lucide:megaphone", label: "Announce", category: "general", keywords: ["release", "marketing", "comms"] },
  { id: "lucide:map", label: "Map", category: "general", keywords: ["roadmap", "plan", "geography"] },
  { id: "lucide:navigation", label: "Route", category: "general", keywords: ["guide", "direction", "navigate"] },
  { id: "lucide:clock", label: "Schedule", category: "general", keywords: ["time", "cron", "timer"] },
  { id: "lucide:calendar", label: "Calendar", category: "general", keywords: ["date", "agenda", "events"] },
  { id: "lucide:bell", label: "Alerts", category: "general", keywords: ["notify", "reminder", "watch"] },
  { id: "lucide:mail", label: "Email", category: "general", keywords: ["message", "outreach", "draft"] },
  { id: "lucide:inbox", label: "Inbox", category: "general", keywords: ["triage", "queue", "messages"] },
  { id: "lucide:send", label: "Send", category: "general", keywords: ["publish", "dispatch", "deliver"] },
  { id: "lucide:leaf", label: "Clean", category: "general", keywords: ["green", "minimal", "fresh"] },
  { id: "lucide:sun", label: "Day", category: "general", keywords: ["light", "bright", "morning"] },
  { id: "lucide:moon", label: "Night", category: "general", keywords: ["dark", "focus", "quiet"] },
  { id: "lucide:crown", label: "Expert", category: "general", keywords: ["lead", "principal", "master"] },
  { id: "lucide:gem", label: "Gem", category: "general", keywords: ["craft", "quality", "ruby"] },
  { id: "lucide:award", label: "Award", category: "general", keywords: ["badge", "quality", "certified"] },
  { id: "lucide:trophy", label: "Champion", category: "general", keywords: ["winner", "best", "benchmark"] },
  { id: "lucide:coffee", label: "Casual", category: "general", keywords: ["chat", "relaxed", "break"] },
  { id: "lucide:anchor", label: "Stable", category: "general", keywords: ["reliable", "pin", "core"] },
] as const;

const CURATED_ICON_SET = new Set<string>(SKILL_ICON_CATALOG.map((item) => item.id));
const BARE_ICON_RE = /^[a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?$/;
const QUALIFIED_ICON_RE = /^(lucide|mdi):([a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?)$/;

/**
 * Normalizes a daemon/user skill icon string to a canonical Iconify key
 * (`"lucide:<name>"` or `"mdi:<name>"`). Rejects unsafe strings, URLs, HTML,
 * and unsupported icon sets.
 */
export function normalizeSkillIcon(raw?: string): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim().toLowerCase();
  if (!trimmed || trimmed.length > 64) return null;
  const qualified = trimmed.match(QUALIFIED_ICON_RE);
  if (qualified) return `${qualified[1]}:${qualified[2]}`;
  if (BARE_ICON_RE.test(trimmed)) return `lucide:${trimmed}`;
  return null;
}

/**
 * True when the canonical icon key is present in the offline build-time
 * `virtual:icons` registry (or in `SKILL_ICON_CATALOG` when running under a
 * unit-test stub with an empty registry).
 */
export function isBundledSkillIcon(icon: string): boolean {
  const normalized = normalizeSkillIcon(icon);
  if (!normalized) return false;
  if (Object.keys(registry).length === 0) {
    return CURATED_ICON_SET.has(normalized);
  }
  return Boolean(registry[normalized]);
}

/**
 * Resolves a skill's icon with full inspection metadata: returns the canonical
 * bundled icon to render plus whether a safe fallback was applied.
 */
export function inspectSkillIcon(
  raw?: string,
  isBase = false,
  fallback?: string,
): { icon: string; normalized: string | null; isFallback: boolean } {
  const defaultIcon = fallback ?? (isBase ? DEFAULT_BASE_SKILL_ICON : DEFAULT_ADDON_SKILL_ICON);
  const normalized = normalizeSkillIcon(raw);
  if (normalized && isBundledSkillIcon(normalized)) {
    return { icon: normalized, normalized, isFallback: false };
  }
  return { icon: defaultIcon, normalized, isFallback: true };
}

/** Resolves a skill icon string directly to a guaranteed-bundled Iconify id. */
export function resolveSkillIcon(raw?: string, isBase = false, fallback?: string): string {
  return inspectSkillIcon(raw, isBase, fallback).icon;
}
