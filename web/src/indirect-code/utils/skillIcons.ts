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

export const DEFAULT_BASE_SKILL_ICON = "iconoven:layers";
export const DEFAULT_ADDON_SKILL_ICON = "iconoven:sparkles";

/**
 * Curated offline skill icon catalog. Every `"iconoven:..."` literal below is
 * discovered at build time by `plugins/iconify-solid-plugin.ts` and bundled
 * into `virtual:icons`, keeping skill icon rendering 100% CSP-safe and
 * zero-network.
 */
export const SKILL_ICON_CATALOG: readonly SkillIconOption[] = [
  // Modes & Roles
  { id: "iconoven:hammer", label: "Hammer", category: "modes", keywords: ["build", "implement", "craft", "work"] },
  { id: "iconoven:list-checks", label: "Checklist", category: "modes", keywords: ["plan", "tasks", "steps", "spec"] },
  { id: "iconoven:graduation-cap", label: "Learning", category: "modes", keywords: ["tutor", "teach", "study", "school"] },
  { id: "iconoven:messages", label: "Conversation", category: "modes", keywords: ["talk", "chat", "discuss", "assistant"] },
  { id: "iconoven:layers", label: "Layers", category: "modes", keywords: ["base", "stack", "architecture", "mode"] },
  { id: "iconoven:sparkles", label: "Sparkles", category: "modes", keywords: ["skill", "addon", "ai", "magic"] },
  { id: "iconoven:brain", label: "Brain", category: "modes", keywords: ["think", "reason", "coach", "mentor"] },
  { id: "iconoven:bot", label: "Agent", category: "modes", keywords: ["ai", "automation", "robot", "assistant"] },
  { id: "iconoven:compass", label: "Compass", category: "modes", keywords: ["explore", "navigate", "guide", "spatial"] },
  { id: "iconoven:message", label: "Chat", category: "modes", keywords: ["talk", "reply", "dialogue"] },
  { id: "iconoven:school", label: "Academy", category: "modes", keywords: ["education", "learn", "course"] },
  { id: "iconoven:translate", label: "Languages", category: "modes", keywords: ["translate", "locale", "tutor", "i18n"] },
  { id: "iconoven:lightbulb", label: "Idea", category: "modes", keywords: ["brainstorm", "hint", "insight"] },
  { id: "iconoven:target", label: "Target", category: "modes", keywords: ["focus", "goal", "precision"] },

  // Code & Engineering
  { id: "iconoven:terminal", label: "Terminal", category: "code", keywords: ["cli", "shell", "bash", "command"] },
  { id: "iconoven:code", label: "Code", category: "code", keywords: ["dev", "programming", "syntax", "script"] },
  { id: "iconoven:braces", label: "Code Brackets", category: "code", keywords: ["developer", "source", "editor"] },
  { id: "iconoven:file-code", label: "Code File", category: "code", keywords: ["module", "script", "js", "ts"] },
  { id: "iconoven:folder-code", label: "Workspace", category: "code", keywords: ["project", "repo", "codebase"] },
  { id: "iconoven:bug", label: "Debug", category: "code", keywords: ["fix", "issue", "troubleshoot", "error"] },
  { id: "iconoven:wrench", label: "Wrench", category: "code", keywords: ["repair", "refactor", "tools", "fix"] },
  { id: "iconoven:git-branch", label: "Git Branch", category: "code", keywords: ["git", "vcs", "fork", "branch"] },
  { id: "iconoven:git-fork", label: "Subagents", category: "code", keywords: ["subagents", "fork", "delegate", "parallel", "agents"] },
  { id: "iconoven:folder-stack", label: "Worktree", category: "code", keywords: ["git", "worktree", "repo", "isolated", "workspace"] },
  { id: "iconoven:git-pull-request", label: "Pull Request", category: "code", keywords: ["review", "pr", "diff", "git"] },
  { id: "iconoven:git-merge", label: "Git Merge", category: "code", keywords: ["merge", "integrate", "release"] },
  { id: "iconoven:cpu", label: "Systems", category: "code", keywords: ["engineering", "hardware", "perf", "compute"] },
  { id: "iconoven:building-blocks", label: "Blocks", category: "code", keywords: ["widgets", "ui", "components", "generative"] },
  { id: "iconoven:package", label: "Package", category: "code", keywords: ["bundle", "deps", "npm", "release"] },
  { id: "iconoven:puzzle", label: "Plugin", category: "code", keywords: ["extension", "addon", "integration"] },
  { id: "iconoven:plug", label: "Connector", category: "code", keywords: ["mcp", "api", "integration", "hook"] },
  { id: "iconoven:workflow", label: "Workflow", category: "code", keywords: ["pipeline", "ci", "automation", "graph"] },
  { id: "iconoven:test-tube", label: "Tests", category: "code", keywords: ["qa", "unit", "testing", "verify"] },
  { id: "iconoven:rocket", label: "Deploy", category: "code", keywords: ["ship", "launch", "release", "fast"] },
  { id: "iconoven:inference-bolt", label: "Fast", category: "code", keywords: ["speed", "quick", "bolt", "perf"] },
  { id: "iconoven:cube", label: "Container", category: "code", keywords: ["docker", "sandbox", "module"] },

  // Research & Docs
  { id: "iconoven:search", label: "Search", category: "research", keywords: ["find", "lookup", "investigate"] },
  { id: "iconoven:eye-scan", label: "Inspect", category: "research", keywords: ["audit", "review", "analyze"] },
  { id: "iconoven:eye", label: "Review", category: "research", keywords: ["read-only", "watch", "inspect"] },
  { id: "iconoven:globe", label: "Web", category: "research", keywords: ["internet", "browser", "fetch", "docs"] },
  { id: "iconoven:book-open", label: "Docs", category: "research", keywords: ["education", "documentation", "read", "manual"] },
  { id: "iconoven:library", label: "Library", category: "research", keywords: ["knowledge", "reference", "books"] },
  { id: "iconoven:file-text", label: "Document", category: "research", keywords: ["markdown", "notes", "spec", "report"] },
  { id: "iconoven:notebook-edit", label: "Notes", category: "research", keywords: ["write", "journal", "draft", "study"] },
  { id: "iconoven:scroll", label: "Spec", category: "research", keywords: ["rfc", "policy", "contract", "rules"] },
  { id: "iconoven:flask", label: "Science", category: "research", keywords: ["experiment", "lab", "chemistry", "research"] },
  { id: "iconoven:microscope", label: "Deep Dive", category: "research", keywords: ["analyze", "lab", "inspect", "science"] },
  { id: "iconoven:atom", label: "Physics", category: "research", keywords: ["science", "quantum", "stem"] },
  { id: "iconoven:dna", label: "Biology", category: "research", keywords: ["science", "genetics", "bio"] },
  { id: "iconoven:orbit", label: "Visualizers", category: "research", keywords: ["simulation", "space", "graph", "physics"] },

  // Data, Finance & Business
  { id: "iconoven:database", label: "Database", category: "data", keywords: ["sql", "postgres", "sqlite", "storage"] },
  { id: "iconoven:share-nodes", label: "Graph", category: "data", keywords: ["graphology", "nodes", "edges", "network", "relations"] },
  { id: "iconoven:repeat", label: "Iterators", category: "code", keywords: ["obliterator", "loop", "cycle", "stream", "iterate"] },
  { id: "iconoven:spell-check", label: "NLP", category: "research", keywords: ["talisman", "text", "phonetics", "metrics", "language"] },
  { id: "iconoven:dice-pair", label: "Random", category: "data", keywords: ["pandemonium", "dice", "probability", "sampling", "chance"] },
  { id: "iconoven:chart-bar", label: "Dashboard", category: "data", keywords: ["analytics", "metrics", "charts", "kpi", "bar"] },
  { id: "iconoven:chart-combo", label: "Bar Chart", category: "data", keywords: ["stats", "report", "metrics"] },
  { id: "iconoven:chart-line", label: "Trends", category: "data", keywords: ["timeseries", "forecast", "growth", "line"] },
  { id: "iconoven:pie-chart", label: "Breakdown", category: "data", keywords: ["ratio", "share", "budget", "pie"] },
  { id: "iconoven:table", label: "Table", category: "data", keywords: ["spreadsheet", "csv", "grid", "rows"] },
  { id: "iconoven:calculator", label: "Math", category: "data", keywords: ["finance", "compute", "numbers"] },
  { id: "iconoven:clipboard-list", label: "Forms", category: "data", keywords: ["survey", "checklist", "intake"] },
  { id: "iconoven:clipboard-check", label: "Verify", category: "data", keywords: ["qa", "compliance", "audit"] },
  { id: "iconoven:briefcase", label: "Business", category: "data", keywords: ["enterprise", "work", "product", "strategy"] },
  { id: "iconoven:balance-scale", label: "Compare", category: "data", keywords: ["tradeoffs", "legal", "balance"] },
  { id: "iconoven:gavel", label: "Policy", category: "data", keywords: ["legal", "governance", "rules"] },
  { id: "iconoven:gauge", label: "Benchmark", category: "data", keywords: ["performance", "latency", "speed"] },
  { id: "iconoven:activity", label: "Monitor", category: "data", keywords: ["telemetry", "health", "pulse"] },

  // Security & Ops
  { id: "iconoven:shield", label: "Shield", category: "security", keywords: ["security", "protect", "guard"] },
  { id: "iconoven:shield-check", label: "Verified", category: "security", keywords: ["safe", "audit", "trust", "security"] },
  { id: "iconoven:lock", label: "Lock", category: "security", keywords: ["private", "auth", "secret", "readonly"] },
  { id: "iconoven:key", label: "Key", category: "security", keywords: ["credentials", "token", "crypto", "auth"] },
  { id: "iconoven:server", label: "Server", category: "security", keywords: ["infra", "backend", "ops", "host"] },
  { id: "iconoven:cloud", label: "Cloud", category: "security", keywords: ["aws", "gcp", "deploy", "infra"] },
  { id: "iconoven:network", label: "Network", category: "security", keywords: ["http", "dns", "routing", "mesh", "swarm"] },
  { id: "iconoven:hexagon", label: "Hive", category: "modes", keywords: ["swarm", "hive", "cells", "graph", "cluster"] },
  { id: "iconoven:graph-nodes", label: "Orchestrate", category: "modes", keywords: ["swarm", "nodes", "graph", "subagents", "route"] },
  { id: "iconoven:sidebar-right", label: "Inspect Open", category: "general", keywords: ["inspector", "pane", "sidebar", "split"] },
  { id: "iconoven:arrow-right-to-line", label: "Inspect Close", category: "general", keywords: ["inspector", "pane", "close", "collapse"] },
  { id: "iconoven:at-sign", label: "Mention", category: "general", keywords: ["mention", "handle", "tag", "board"] },
  { id: "iconoven:hashtag", label: "Channel", category: "general", keywords: ["channel", "seq", "number", "board"] },
  { id: "iconoven:play", label: "Play", category: "general", keywords: ["start", "replay", "run", "resume"] },
  { id: "iconoven:pause", label: "Pause", category: "general", keywords: ["pause", "hold", "replay", "wait"] },
  { id: "iconoven:images", label: "Gallery", category: "design", keywords: ["screenshots", "timeline", "media", "photos"] },
  { id: "iconoven:radar", label: "Scanner", category: "security", keywords: ["pentest", "detect", "monitor"] },
  { id: "iconoven:stethoscope", label: "Diagnostics", category: "security", keywords: ["health", "debug", "triage"] },
  { id: "iconoven:heart-pulse", label: "Health", category: "security", keywords: ["sre", "uptime", "vital"] },
  { id: "iconoven:settings", label: "Config", category: "security", keywords: ["setup", "preferences", "admin"] },
  { id: "iconoven:sliders", label: "Tuning", category: "security", keywords: ["controls", "adjust", "options"] },
  { id: "iconoven:filter", label: "Filter", category: "security", keywords: ["triage", "query", "sort", "filter"] },

  // Design & Creative
  { id: "iconoven:palette", label: "Design", category: "design", keywords: ["creative", "art", "color", "theme", "css"] },
  { id: "iconoven:pen-tool", label: "Vector", category: "design", keywords: ["svg", "draw", "illustrate", "ui"] },
  { id: "iconoven:pencil", label: "Edit", category: "design", keywords: ["write", "copy", "revise", "draft"] },
  { id: "iconoven:magic-wand", label: "Polish", category: "design", keywords: ["enhance", "magic", "ux", "refine"] },
  { id: "iconoven:gamepad", label: "Games", category: "design", keywords: ["interactive", "play", "canvas", "simulation"] },
  { id: "iconoven:image", label: "Image", category: "design", keywords: ["photo", "media", "visual", "graphics"] },
  { id: "iconoven:video", label: "Video", category: "design", keywords: ["media", "animation", "motion"] },
  { id: "iconoven:audio-wave", label: "Audio", category: "design", keywords: ["sound", "voice", "music", "audio"] },
  { id: "iconoven:feather", label: "Writing", category: "design", keywords: ["prose", "author", "editorial", "blog"] },

  // General
  { id: "iconoven:star", label: "Favorite", category: "general", keywords: ["featured", "top", "highlight"] },
  { id: "iconoven:fire", label: "Hot", category: "general", keywords: ["fire", "intense", "priority"] },
  { id: "iconoven:check-circle", label: "Done", category: "general", keywords: ["approve", "ready", "success"] },
  { id: "iconoven:flag", label: "Flag", category: "general", keywords: ["milestone", "mark", "feature"] },
  { id: "iconoven:bookmark", label: "Bookmark", category: "general", keywords: ["save", "reference", "pin"] },
  { id: "iconoven:tag", label: "Tag", category: "general", keywords: ["label", "category", "classify"] },
  { id: "iconoven:megaphone", label: "Announce", category: "general", keywords: ["release", "marketing", "comms"] },
  { id: "iconoven:map", label: "Map", category: "general", keywords: ["roadmap", "plan", "geography"] },
  { id: "iconoven:navigation", label: "Route", category: "general", keywords: ["guide", "direction", "navigate"] },
  { id: "iconoven:clock", label: "Schedule", category: "general", keywords: ["time", "cron", "timer"] },
  { id: "iconoven:calendar", label: "Calendar", category: "general", keywords: ["date", "agenda", "events"] },
  { id: "iconoven:bell", label: "Alerts", category: "general", keywords: ["notify", "reminder", "watch"] },
  { id: "iconoven:mail", label: "Email", category: "general", keywords: ["message", "outreach", "draft"] },
  { id: "iconoven:inbox", label: "Inbox", category: "general", keywords: ["triage", "queue", "messages"] },
  { id: "iconoven:send", label: "Send", category: "general", keywords: ["publish", "dispatch", "deliver"] },
  { id: "iconoven:leaf", label: "Clean", category: "general", keywords: ["green", "minimal", "fresh"] },
  { id: "iconoven:sun", label: "Day", category: "general", keywords: ["light", "bright", "morning"] },
  { id: "iconoven:moon", label: "Night", category: "general", keywords: ["dark", "focus", "quiet"] },
  { id: "iconoven:crown", label: "Expert", category: "general", keywords: ["lead", "principal", "master"] },
  { id: "iconoven:gem", label: "Gem", category: "general", keywords: ["craft", "quality", "ruby"] },
  { id: "iconoven:award", label: "Award", category: "general", keywords: ["badge", "quality", "certified"] },
  { id: "iconoven:trophy", label: "Champion", category: "general", keywords: ["winner", "best", "benchmark"] },
  { id: "iconoven:coffee", label: "Casual", category: "general", keywords: ["chat", "relaxed", "break"] },
  { id: "iconoven:anchor", label: "Stable", category: "general", keywords: ["reliable", "pin", "core"] },
] as const;

const CURATED_ICON_SET = new Set<string>(SKILL_ICON_CATALOG.map((item) => item.id));
const BARE_ICON_RE = /^[a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?$/;
const QUALIFIED_ICON_RE = /^(iconoven|mdi):([a-z0-9](?:[a-z0-9-]{0,46}[a-z0-9])?)$/;

/**
 * Normalizes a daemon/user skill icon string to a canonical Iconify key
 * (`"iconoven:<name>"` or `"mdi:<name>"`). Rejects unsafe strings, URLs, HTML,
 * and unsupported icon sets.
 */
export function normalizeSkillIcon(raw?: string): string | null {
  if (typeof raw !== "string") return null;
  const trimmed = raw.trim().toLowerCase();
  if (!trimmed || trimmed.length > 64) return null;
  const qualified = trimmed.match(QUALIFIED_ICON_RE);
  if (qualified) return `${qualified[1]}:${qualified[2]}`;
  if (BARE_ICON_RE.test(trimmed)) return `iconoven:${trimmed}`;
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
