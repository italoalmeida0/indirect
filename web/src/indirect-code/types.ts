import type { RcMcpServer, RcPlugin, RcProject, RcSession } from "./store/sessions";
import type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  MidTurnDelivery,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
} from "./utils/settingsValidation";

export type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
};

/**
 * Interfaces
 */

/** Mirrored daemon data comes from the SignalDB layer (RcSession/RcProject/RcPlugin/RcMcpServer). */
export type SessionSummary = RcSession;
export type Project = RcProject;
export type PluginSummary = RcPlugin;
export type McpServerSummary = RcMcpServer;

export interface ContentBlock {
  type: "text" | "tool_call" | "tool_result" | "reasoning" | "image";
  text?: string;
  toolId?: string;
  toolName?: string;
  toolArgs?: string;
  /** Raw transcript index of the message this block was parsed from (set on
   * hoisted tool_result blocks — their carrier's srcIdx may be far older, so
   * edit/delete/regenerate cuts must compare against this, not the carrier). */
  srcIdx?: number;
  toolResult?: string;
  toolProgress?: string;
  toolStartedAt?: number;
  toolDurationMs?: number;
  isError?: boolean;
  reasoning?: string;
  imageMime?: string;
  imageData?: string;
  imageSha256?: string;
  blobKey?: string;
  /** Structured Details forwarded by the daemon (web results, exit codes...). */
  toolDetails?: any;
}

export interface SessionUsage {
  inTok: number;
  outTok: number;
  cacheTok: number;
  reasoningTok: number;
  costUsd: number;
  /** Per-bucket cost split (USD), when the daemon knows model pricing.
   * costOutUsd covers the whole output bucket including reasoning. */
  costInUsd?: number;
  costCacheUsd?: number;
  costOutUsd?: number;
}

export interface CompactionUsage {
  input_tokens?: number;
  output_tokens?: number;
  reasoning_tokens?: number;
  reasoning_tokens_known?: boolean;
  cache_read_tokens?: number;
  cache_write_tokens?: number;
  cost_usd?: number;
}

export interface FoldBlockFailedCommand {
  command: string;
  exitCode?: string;
  firstError?: string;
}

export interface FoldBlockInfo {
  id: string;
  tier: number;
  startIdx: number;
  endIdx: number;
  topic?: string;
  summary: string;
  readFiles?: string[];
  modifiedFiles?: string[];
  activatedTools?: string[];
  failedCommands?: FoldBlockFailedCommand[];
  sourceBlockIds?: string[];
  retiredByBlockId?: string;
  rawTokens?: number;
  blockTokens?: number;
  createdAt?: number;
}

export interface CompactionState {
  previousSummary?: string;
  readFiles?: string[];
  modifiedFiles?: string[];
  firstKeptEntryId?: string;
  count?: number;
  keepFrom?: number;
  usage?: CompactionUsage;
  blocks?: FoldBlockInfo[];
  prunedBefore?: number;
  imageDigestCount?: number;
  evictedImageCount?: number;
  imageDigests?: Record<string, string>;
  evictedImages?: Record<string, boolean>;
  learnedMaxImages?: number | null;
}

export interface TurnChangedFile {
  path: string;
  rel?: string;
  status: "new" | "modified" | "deleted" | "binary" | "too_large";
  diff?: string;
  additions?: number;
  deletions?: number;
}

export interface TurnBalloon {
  turnIndex: number;
  files: TurnChangedFile[];
  messageIndex?: number;
  /** True while the turn is still running (floats above the composer). */
  live?: boolean;
}

export interface ChatMessage {
  id: string;
  role: "user" | "assistant" | "tool";
  blocks: ContentBlock[];
  time?: number;
  attachments?: import("./viewTypes").StoredAttachment[];
  thinkingDuration?: number;
  /** Wall-clock duration of the finished turn in ms (daemon-stamped `turn_ms`
   * meta; only present on messages of completed/cancelled turns). */
  turnDurationMs?: number;
  /** True only while this model response is streaming. */
  streaming?: boolean;
  /** True when this message included a completion signal (finish_entire_request). */
  hasCompletion?: boolean;
  /** True when this message included a progress summary signal. */
  hasSummary?: boolean;
  /**
   * Index of the source message in the daemon's raw transcript. Display
   * normalization merges/drops raw messages (tool results are hoisted onto
   * their assistant carrier), so per-message ops (edit/delete/regenerate)
   * must send this index, never the rendered position.
   */
  srcIdx?: number;
  /** Explicit turn boundary markers (future-proofs mid-turn messages). */
  isTurnStart?: boolean;
  midTurn?: boolean;
  turnIndex?: number;
}

export interface PendingApproval {
  callId: string;
  tool: string;
  args: string;
  deadline?: number;
  capability?: PermissionCapability;
  target?: string;
  reason?: string;
  risk?: "low" | "medium" | "high";
  accessMode?: "ask" | "auto";
  proposedRule?: PermissionRule;
  alternateRule?: PermissionRule;
  canAllowSession?: boolean;
  canAllowAlways?: boolean;
}

export interface AgentSettings {
  autoCompactPercent: number;
  noAutoTitle: boolean;
  defaultAccess: AccessMode;
  jailByDefault: boolean;
  permissionRules: PermissionRule[];
  insecureTls: boolean;
  httpProxy: string;
  midTurnSend: MidTurnDelivery;
}

export interface SkillConfig {
  name: string;
  description: string;
  body: string;
  enabled: boolean;
  /** The skill module's ORIGINAL activation policy: "ask", "yolo",
   * "deny" (AI-hidden, user-activatable) or "never" (omitted by the
   * daemon). There is no file-level "inherit": a file without the key
   * resolves to "deny". Session entries use "inherit" (or omit the key)
   * to mean "use this original without overriding it". */
  usable?: string;
  /** Skill main mode ("agentic" | "talk"); omitted = inherit. */
  mode?: string;
  /** The skill's own approvalMode ("ask" | "yolo"); omitted = "ask". On the
   * PRIMARY skill, "yolo" auto-approves resolved asks and hides the
   * ASK/YOLO selector. */
  approvalMode?: string;
  /** Optional parent skill/identity requirements (ALL must be active).
   * Presence of `requires` or `requiresAny` marks an internal/conditional
   * subskill that unlocks via use_skill when its parent is active and stays
   * hidden from the user's manual additional-skills checkbox list. */
  requires?: string[];
  /** Optional parent skill/identity requirements (AT LEAST ONE must be active). */
  requiresAny?: string[];
  /** Optional extra capability/parent identities this skill satisfies when active. */
  provides?: string[];
  /** Plugin provenance metadata when contributed by an enabled plugin. */
  pluginDir?: string;
  pluginName?: string;
  pluginDisplayName?: string;
  source?: "builtin" | "global" | "workspace" | "plugin";
  disableSlashCommand?: boolean;
  disableModelInvocation?: boolean;
}

export type PluginScope = "builtin" | "global" | "workspace";

export type PluginStatus =
  | "enabled"
  | "disabled"
  | "setup_needed"
  | "auth_needed"
  | "trust_required"
  | "reapproval_required"
  | "error"
  | "warning";

export type McpServerStatus =
  | "connected"
  | "initializing"
  | "idle"
  | "auth_needed"
  | "setup_needed"
  | "trust_required"
  | "reapproval_required"
  | "error"
  | "disabled";

export type McpAuthStatus = "none" | "authed" | "auth_needed";

export type WorkspaceTrustState = "trusted" | "untrusted" | "reapproval_required";

export interface ValidationFinding {
  severity: "error" | "warning" | "note";
  code?: string;
  file?: string;
  message: string;
}

export interface PluginVariableSpec {
  name: string;
  title?: string;
  description?: string;
  link?: string;
  configured: boolean;
  secret?: boolean;
  serverName?: string;
}

export interface PluginSkillDetail {
  name: string;
  description?: string;
  usable?: string;
  mode?: string;
  approvalMode?: string;
  body?: string;
  file?: string;
  disableSlashCommand?: boolean;
  disableModelInvocation?: boolean;
}

export interface PluginRuleDetail {
  file: string;
  trigger?: string;
  globs?: string;
  description?: string;
  bytes?: number;
  content?: string;
}

export interface PluginHookDetail {
  event: string;
  matcher?: string;
  command: string;
  timeout?: number;
  phaseNote?: string;
}

export interface PluginMcpSummary {
  serverId: string;
  serverKey: string;
  transport: "stdio" | "streamable-http";
  status: McpServerStatus;
  authStatus: McpAuthStatus;
  enabled: boolean;
  toolCount: number;
  eagerToolCount: number;
  lazyToolCount: number;
  variables: PluginVariableSpec[];
  lastError?: string;
}

export interface PluginDetail {
  dir: string;
  name: string;
  displayName: string;
  description: string;
  version: string;
  author?: string;
  authorUrl?: string;
  homepage?: string;
  repository?: string;
  license?: string;
  keywords: string[];
  scope: PluginScope;
  workspacePath?: string;
  installPath?: string;
  dataPath?: string;
  isBuiltin: boolean;
  enabled: boolean;
  status: PluginStatus;
  suggestedPrompts: string[];
  readme?: string;
  findings: ValidationFinding[];
  variables: PluginVariableSpec[];
  mcpServers: PluginMcpSummary[];
  skills: PluginSkillDetail[];
  rules: PluginRuleDetail[];
  hooks: PluginHookDetail[];
}

export interface McpToolSpec {
  name: string;
  description?: string;
  inputSchema?: Record<string, unknown>;
  enabled: boolean;
  eager: boolean;
  background?: "off" | "always";
  hasUI?: boolean;
  appOnly?: boolean;
}

export interface McpResourceSpec {
  uri: string;
  name?: string;
  description?: string;
  mimeType?: string;
}

export interface McpConfigKeyValue {
  key: string;
  value?: string;
  isSecret: boolean;
  configured: boolean;
  template?: string;
  varName?: string;
  literalSecret?: boolean;
}

export interface McpToolPolicyConfig {
  eager?: boolean;
  background?: "off" | "always";
}

export interface McpOAuthDetail {
  clientId?: string;
  clientIdTemplate?: string;
  scopes?: string[];
  hasClientSecret: boolean;
  clientSecretTemplate?: string;
  clientSecretVarName?: string;
  clientSecretLiteral?: boolean;
}

export interface McpServerDetail {
  id: string;
  name: string;
  transport: "stdio" | "streamable-http";
  scope: "global" | "workspace" | "plugin";
  pluginDir?: string;
  pluginName?: string;
  workspacePath?: string;
  enabled: boolean;
  disabled?: boolean;
  defaultEager?: boolean;
  enabledTools?: string[];
  disabledTools?: string[];
  toolPolicies?: Record<string, McpToolPolicyConfig>;
  allowLoopback?: boolean;
  allowPrivateLAN?: boolean;
  status: McpServerStatus;
  authStatus: McpAuthStatus;
  oauthExpiresAt?: number;
  command?: string;
  args?: string[];
  cwd?: string;
  env?: McpConfigKeyValue[];
  url?: string;
  headers?: McpConfigKeyValue[];
  oauth?: McpOAuthDetail;
  oauthClientId?: string;
  hasOauthClientSecret?: boolean;
  timeoutSeconds?: number;
  instructions?: string;
  tools: McpToolSpec[];
  resources: McpResourceSpec[];
  variables: PluginVariableSpec[];
  stderrTail: string[];
  lastError?: string;
  lastConnectedAt?: number;
  connectLatencyMs?: number;
}

export interface PluginsRouteState {
  tab: "plugins" | "mcps" | "add";
  addKind?: "plugin" | "mcp";
  pluginDir?: string;
  pluginScope?: PluginScope;
  pluginWorkspacePath?: string;
  mcpServerId?: string;
  scrollToVariables?: boolean;
  backToPlugin?: {
    dir: string;
    scope: PluginScope;
    workspacePath?: string;
    displayName: string;
  };
}

export interface ToolUnit {
  id?: string;
  call?: ContentBlock;
  result?: ContentBlock;
}

export type ToolCat = "explore" | "command" | "edit" | "other";

/** One ordered row inside a tool/thinking aggregate: thinking, image and
 * tool runs render in event order. Text messages separate as distinct single blocks. */
export type TurnEntry = { id?: string } & (
  | { kind: "thinking"; msg: ChatMessage; block: ContentBlock; /** stored newest-first index (0 = newest/live) */ nth: number; isNewest: boolean }
  | { kind: "image"; msg: ChatMessage; block: ContentBlock }
  | { kind: "tools"; msg: ChatMessage; units: ToolUnit[] });

/**
 * Display-only turn aggregate. Contiguous tool executions and thinkings
 * form a series aggregate block, while visible text messages (summaries,
 * completions, or normal messages) render as distinct single bubbles.
 */
export type RenderBlockKind = "single" | "series";

export interface RenderBlockBase {
  kind: RenderBlockKind;
  id?: string;
  /** Identity of the rendered turn this block belongs to (stable across
   * rebuilds and cache hits). Identity only: live state is decided by
   * `isBlockRunning` (the silent tail aggregate runs; a block that carries —
   * or is followed by — a visible message is done), never by matching this
   * key alone. */
  turnKey: string;
}

export interface RenderBlockSingle extends RenderBlockBase {
  kind: "single";
  msg: ChatMessage;
}

export interface RenderBlockSeries extends RenderBlockBase {
  kind: "series";
  /** Lead message (first of the tool group). */
  msg: ChatMessage;
  /** Fused-in following messages of the same tool group. */
  extras: ChatMessage[];
  /** Every ToolUnit of this tool group, in display order. */
  units: ToolUnit[];
  /** Ordered aggregate rows (thinkings, images, tool runs). */
  entries: TurnEntry[];
  /** Associated message text delivered for this balloon (if any). */
  textMsg?: ChatMessage;
  finalMsgId?: null;
}

export type RenderBlock = RenderBlockSingle | RenderBlockSeries;

/** Display-only file preview payload with an optional highlight language. */
export interface PreviewFile {
  name: string;
  mime: string;
  text?: string;
  dataUrl?: string;
  dataB64?: string;
  blob?: Blob;
  size?: number;
  truncated?: boolean;
  fullText?: string;
  /** hljs language id (undefined = auto-detect). */
  language?: string;
}
