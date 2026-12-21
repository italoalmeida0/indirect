import type { RcMcpServer, RcPlugin, RcProject, RcSession, SessionKind } from "./store/sessions";
import type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  GuardPolicy,
  MidTurnDelivery,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
} from "./utils/settingsValidation";

export type {
  AccessMode,
  ApprovalDecision,
  ApprovalRuleScope,
  GuardPolicy,
  PermissionCapability,
  PermissionEffect,
  PermissionRule,
  SessionKind,
};

export type HarnessStarterSource = "plugins" | "mcps" | "skills" | "secrets" | "settings";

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
  pinnedInitialGoal?: string;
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

export type GoalPhase =
  | "clarifying"
  | "active"
  | "paused"
  | "blocked"
  | "time_limited"
  | "complete";

export type GoalJudgeVerdict =
  | "complete"
  | "continue"
  | "blocked"
  | "wait"
  | (string & {});

export interface GoalJudgeRecord {
  round: number;
  at: number;
  agentSummary?: string;
  verdict: GoalJudgeVerdict;
  reason?: string;
  feedback?: string;
  missingItems?: string[];
  checkedFiles?: string[];
}

export interface GoalSummary {
  id: string;
  revision: number;
  phase: GoalPhase;
  pausedByHuman?: boolean;
  objective?: string;
  deadlineAt?: number;
  totalDurationMs?: number;
  judgeRounds?: number;
  maxJudgeRounds?: number;
}

export interface GoalState {
  id: string;
  revision: number;
  phase: GoalPhase;
  pausedByHuman?: boolean;
  appBuilder?: boolean;
  periodicIntervalMs?: number;
  rawPrompt?: string;
  objective?: string;
  completionCriteria?: string[];
  notes?: string;
  progressNotes?: string[];
  createdAt?: number;
  updatedAt?: number;
  totalDurationMs?: number;
  deadlineAt?: number;
  firedMilestones?: string[];
  judgeRounds?: number;
  maxJudgeRounds?: number;
  stallRounds?: number;
  lastActivityHash?: string;
  consecutiveBlockAttempts?: number;
  judgeHistory?: GoalJudgeRecord[];
  wrapUpRequested?: boolean;
  lastCompactionRev?: number;
  lastMissingSignature?: string;
  lastJudgeMsgIdx?: number;
  agentClaimedComplete?: boolean;
  agentCompleteSummary?: string;
  agentBlockedReason?: string;
  agentBlockedNeedsHuman?: boolean;
}

export type GoalDeliveryKind =
  | "judge_continue"
  | "milestone"
  | "wrap_up"
  | "boot_recover"
  | "updated"
  | "resume";

export interface GoalDeliveryEvent {
  kind: GoalDeliveryKind;
  title: string;
  subtitle?: string;
  objective?: string;
  round?: number;
  verdict?: string;
  reason?: string;
  feedback?: string;
  missingItems?: string[];
  milestoneKey?: string;
  remaining?: string;
  guidance?: string;
  userUpdate?: string;
  deadline?: string;
  detail?: string;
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
  /** True when this message included a deliberate mid-turn message_user signal. */
  hasUserMessage?: boolean;
  /** True when this assistant text chunk ended at StopLength and continues in a following step. */
  hasContinuationText?: boolean;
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
  /** Structured Goal Mode transcript event notice (never rendered as a user bubble). */
  goalDelivery?: GoalDeliveryEvent;
}

export type SubagentStatus = "running" | "waiting" | "done" | "error" | "cancelled";

export type SubagentWorkspaceMode = "inherit" | "share" | "branch";

export interface SubagentStep {
  tool: string;
  summary: string;
  status: "running" | "done" | "error";
}

export interface SubagentInfo {
  sessionId: string;
  parentSessionId: string;
  rootSessionId: string;
  role: string;
  agent: string;
  model?: string;
  workspaceMode?: SubagentWorkspaceMode;
  workspacePath?: string;
  status: SubagentStatus;
  currentTool?: string;
  recentSteps?: SubagentStep[];
  startedAt: number;
  updatedAt: number;
  finishedAt?: number;
  summary?: string;
  error?: string;
  depth?: number;
  hasPendingApproval?: boolean;
  killed?: boolean;
}

export type SwarmPhase = "open" | "closed";

export type SwarmMemberRole = "coordinator" | "worker" | "monitor";

export type SwarmRunState = "working" | "waiting" | "stopped" | "killed";

export type SwarmWakeMode = "working" | "mentions" | "anything";

export type SwarmWorkspaceMode = "inherit" | "share" | "branch";

export type SwarmErrorKind = "quota" | "error" | "";

export type SwarmTab = "overview" | "board" | "members" | "graph";

export interface SwarmMember {
  name: string;
  conversationId: string;
  role: SwarmMemberRole;
  addedBy?: string;
  runState: SwarmRunState;
  wakeMode: SwarmWakeMode;
  waitSince: number;
  lastReadSeq: number;
  lastPostSeq?: number;
  lastPostTime?: string;
  model: string;
  modelDisplayName?: string;
  workspaceMode: SwarmWorkspaceMode;
  workspacePath?: string;
  baseRevision?: string;
  channels?: string[];
  activeBgCount?: number;
  activeBgLabel?: string;
  lastError?: string;
  lastErrorKind?: SwarmErrorKind;
  hasPendingApproval?: boolean;
  killed: boolean;
  createdAt: number;
}

export type SwarmBoardMessageKind = "brief" | "post" | "control";

export interface SwarmBoardControl {
  op: string;
  channel: string;
  topic?: string;
  members?: string[];
  prev?: Record<string, string[]> | string;
  next?: Record<string, string[]> | string;
}

export interface SwarmBoardMessage {
  seq: number;
  agent: string;
  text: string;
  time: string;
  requestId?: string;
  kind?: SwarmBoardMessageKind;
  channel?: string;
  control?: SwarmBoardControl;
  refs?: number[];
}

export interface SwarmChannelInfo {
  name: string;
  topic?: string;
  createdBy: string;
  createdSeq: number;
  archivedSeq?: number;
  members: string[];
}

export interface SwarmPlanThread {
  id: string;
  title: string;
  goal?: string;
  tasks: string[];
}

export interface SwarmPlan {
  goal?: {
    title: string;
    line?: string;
  };
  tasks?: Record<string, string>;
  threads?: SwarmPlanThread[];
}

export interface SwarmScreenshotRef {
  id: string;
  seq: number;
  agent: string;
  path: string;
  caption: string;
  time: string;
}

export interface SwarmStallAlert {
  seq: number;
  agent: string;
  target: string;
  text: string;
  time: string;
  resolved?: boolean;
}

export interface SwarmStateSnapshot {
  swarmId: string;
  coordinatorSessionId: string;
  title: string;
  phase: SwarmPhase;
  headSeq: number;
  tailFromSeq: number;
  totalMessages: number;
  members: SwarmMember[];
  messages: SwarmBoardMessage[];
  pinnedMessages?: SwarmBoardMessage[];
  channels?: SwarmChannelInfo[];
  plan?: SwarmPlan | null;
  screenshots?: SwarmScreenshotRef[];
  stallBanner?: SwarmStallAlert | null;
  replyAsk?: string;
  createdAt: number;
  updatedAt: number;
}

export interface PendingApproval {
  callId: string;
  tool: string;
  args: string;
  /** Target session owning this approval (parent or child sessionId). */
  sessionId?: string;
  /** Immediate parent session id when raised by a child subagent or swarm worker. */
  parentSessionId?: string;
  /** Root conversation session id when raised by a nested descendant. */
  rootSessionId?: string;
  /** Human role / name of the child agent requesting approval. */
  agentName?: string;
  /** Agent profile/template (e.g. "general", "explore", "worker"). */
  agentRole?: string;
  /** Origin of a delegated approval request. */
  source?: "subagent" | "swarm";
  deadline?: number;
  capability?: PermissionCapability;
  target?: string;
  reason?: string;
  risk?: "low" | "medium" | "high";
  accessMode?: AccessMode;
  guardKind?: "sensitive_daemon_read" | "shell_pipe_to_interpreter";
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
  sensitiveDaemonReadPolicy: GuardPolicy;
  shellPipeToInterpreterPolicy: GuardPolicy;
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
  /** True when this skill is a mutually exclusive base/mode skill. */
  base?: boolean;
  /** Iconify icon identifier (e.g. "iconoven:hammer"). */
  icon?: string;
  /** File stem (e.g. "build" for build.js). */
  stem?: string;
  /** Optional human-friendly display label. */
  displayName?: string;
  /** Optional display order (positive numbers sort ascending before unset). */
  order?: number;
  /** True when turn-end notifications stay silent while this skill is primary. */
  silentNotify?: boolean;
  /** True only for editable custom standalone skills (source === "global"). */
  editable?: boolean;
  /** True only for deletable custom standalone skills (source === "global"). */
  deletable?: boolean;
  /** True for custom & plugin skills; false for built-in core skills. */
  canDisable?: boolean;
  /** Present on plugin-owned skills: whether the parent plugin is enabled. */
  parentEnabled?: boolean;
  /** Present on plugin-owned skills: saved per-skill disabled state independent of parent. */
  skillDisabled?: boolean;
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
  /** Plugin provenance metadata when contributed by an enabled or disabled plugin. */
  pluginDir?: string;
  pluginName?: string;
  pluginDisplayName?: string;
  pluginNs?: string;
  scope?: PluginScope;
  workspacePath?: string;
  source?: "builtin" | "global" | "workspace" | "plugin";
  disableSlashCommand?: boolean;
  disableModelInvocation?: boolean;
}

export interface SkillFileErrorEntry {
  stem: string;
  file: string;
  source: "global";
  editable: boolean;
  deletable: boolean;
  error: string;
}

export interface SkillTemplateEntry {
  stem: string;
  name: string;
  description: string;
  mode?: string;
  source: "builtin" | "global";
  editable: boolean;
  deletable: boolean;
}

export interface SkillPreview {
  name: string;
  displayName?: string;
  description: string;
  mode?: string;
  usable: string;
  approvalMode?: string;
  base: boolean;
  icon?: string;
  order?: number;
  silentNotify?: boolean;
  gated?: boolean;
  imports?: string[];
  permissions?: Record<string, unknown>;
}

export interface SkillValidationResult {
  ok: boolean;
  stem: string;
  errors: string[];
  warnings: string[];
  skill?: SkillPreview;
}

export interface SkillDetail {
  name: string;
  stem: string;
  file: string;
  displayName?: string;
  description: string;
  mode?: string;
  usable: string;
  approvalMode?: string;
  base: boolean;
  icon?: string;
  order?: number;
  silentNotify?: boolean;
  gated?: boolean;
  source: "builtin" | "global" | "workspace" | "plugin";
  pluginDir?: string;
  pluginName?: string;
  pluginDisplayName?: string;
  pluginNs?: string;
  scope?: PluginScope;
  workspacePath?: string;
  enabled: boolean;
  parentEnabled?: boolean;
  skillDisabled?: boolean;
  editable: boolean;
  deletable: boolean;
  canDisable: boolean;
  disableSlashCommand?: boolean;
  disableModelInvocation?: boolean;
  imports?: string[];
  permissions?: Record<string, unknown>;
  body?: string;
  sourceCode: string;
  loadError?: string;
  provides?: string[];
  requires?: string[];
  requiresAny?: string[];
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
  base?: boolean;
  icon?: string;
  displayName?: string;
  order?: number;
  enabled?: boolean;
  parentEnabled?: boolean;
  skillDisabled?: boolean;
  canDisable?: boolean;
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
  tab: "plugins" | "mcps" | "skills" | "secrets";
  pluginTab?: "skills" | "mcps";
  pluginDir?: string;
  pluginScope?: PluginScope;
  pluginWorkspacePath?: string;
  mcpServerId?: string;
  skillName?: string;
  skillStem?: string;
  scrollToVariables?: boolean;
  backToPlugin?: {
    dir: string;
    scope: PluginScope;
    workspacePath?: string;
    displayName: string;
  };
}

export type AppCategory =
  | "games"
  | "dashboards"
  | "productivity"
  | "ai"
  | "utilities"
  | "media"
  | "other";

export type AppBackendMode = "none" | "on-demand" | "always-on";

export type AppRuntimeStatus =
  | "running"
  | "starting"
  | "sleeping"
  | "stopped"
  | "error"
  | "ready";

export type AppPhase = "draft" | "building" | "ready";

export type AppBuildStageId =
  | "manifest"
  | "backend"
  | "frontend"
  | "verify"
  | "ready";

export type AppFsAccessMode = "sandbox" | "folders" | "full-pc";

export interface AppFsPathRule {
  path: string;
  access: "read" | "read-write";
}

export interface AppScheduleSpec {
  id?: string;
  name?: string;
  cron?: string;
  intervalMs?: number;
  enabled?: boolean;
  nextRunAt?: number;
  lastRunAt?: number;
  description?: string;
}

export interface AppCapabilities {
  fsMode: AppFsAccessMode;
  fsPaths: AppFsPathRule[];
  allowAllWebsites: boolean;
  allowedDomains: string[];
  allowLocalNetwork: boolean;
  ai: boolean;
  notifications: boolean;
  runCommands: boolean;
  secrets: string[];
}

export interface AppBuildProgress {
  stage: AppBuildStageId;
  label?: string;
  percent?: number;
  updatedAt?: number;
}

export interface AppLogLine {
  ts: number;
  level: "info" | "warn" | "error" | "debug";
  message: string;
  source?: string;
}

export interface AppRecord {
  id: string;
  hostId: string;
  name: string;
  description: string;
  category: AppCategory;
  icon?: string;
  iconSvg?: string;
  accent?: string;
  sessionId: string;
  phase: AppPhase;
  hasBackend: boolean;
  backendMode: AppBackendMode;
  runtimeStatus: AppRuntimeStatus;
  buildHash: string;
  version?: string | number;
  hasSnapshot?: boolean;
  pendingApproval?: boolean;
  requestedCapabilities?: AppCapabilities;
  capabilities: AppCapabilities;
  schedules: AppScheduleSpec[];
  buildProgress?: AppBuildProgress;
  lastError?: string;
  memoryMb?: number;
  createdAt: number;
  updatedAt: number;
  lastOpenedAt?: number;
}

export interface AppsRouteState {
  appId: string;
  viewMode: "app" | "session";
  inspectorOpen: boolean;
  inspectorTab: "status" | "permissions" | "logs";
  draftNew?: boolean;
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

/** Display-only file preview payload for attachments, local markdown links, and project explorer files. */
export interface PreviewFile {
  name: string;
  mime: string;
  kind?: "markdown" | "code" | "text" | "image" | "pdf" | "video" | "audio" | "binary";
  path?: string;
  relPath?: string;
  mediaType?: string;
  modTimeMs?: number;
  width?: number;
  height?: number;
  highlightLines?: { start: number; end: number };
  text?: string;
  dataUrl?: string;
  dataB64?: string;
  streamUrl?: string;
  downloadUrl?: string;
  blob?: Blob;
  bytes?: Uint8Array;
  size?: number;
  totalBytes?: number;
  serverTruncated?: boolean;
  loading?: boolean;
  loadProgress?: { loadedBytes: number; totalBytes: number };
  loadError?: string;
  requestId?: string;
  sessionId?: string;
  /** hljs language id (undefined = auto-detect). */
  language?: string;
}
