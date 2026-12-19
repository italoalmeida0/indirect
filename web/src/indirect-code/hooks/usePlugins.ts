import {
  batch,
  createEffect,
  createMemo,
  createSignal,
  on,
  onCleanup,
  untrack,
} from "solid-js";
import type { DaemonCommand, DaemonMessage, SecretEntry } from "../daemon-protocol";
import { findParentPlugin } from "../components/plugins/pluginHelpers";
import {
  createEphemeralSecretsKeypair,
  deriveSecretsTransportKey,
  openSecretsPayload,
  sealSecretsPayload,
  supportsSealedSecretsTransport,
} from "../utils/secretsCrypto";
import type {
  McpConfigKeyValue,
  McpOAuthDetail,
  McpResourceSpec,
  McpServerDetail,
  McpServerSummary,
  McpToolPolicyConfig,
  McpToolSpec,
  PluginDetail,
  PluginHookDetail,
  PluginMcpSummary,
  PluginRuleDetail,
  PluginScope,
  PluginSkillDetail,
  PluginSummary,
  PluginVariableSpec,
  SkillConfig,
  SkillDetail,
  SkillFileErrorEntry,
  SkillPreview,
  SkillTemplateEntry,
  SkillValidationResult,
  ValidationFinding,
} from "../types";

const OAUTH_CHANNEL = "indirect-mcp-oauth";
const OAUTH_STORAGE_PREFIX = "rc-mcp-oauth:";
const PENDING_TOGGLE_TIMEOUT_MS = 12_000;
const REQUEST_TIMEOUT_MS = 30_000;
const INSTALL_TIMEOUT_MS = 135_000;

const ALLOWED_LOGO_MIMES = new Set([
  "image/png",
  "image/jpeg",
  "image/webp",
  "image/svg+xml",
]);

export interface PluginInstallRequest {
  sourceType: "local" | "git" | "archive";
  source: string;
  scope: "global" | "workspace";
  workspacePath?: string;
  mode?: "copy" | "link";
  ref?: string;
  subpath?: string;
  dir?: string;
  dryRun?: boolean;
  overwrite?: boolean;
}

export interface PluginInstallOutcome {
  ok: boolean;
  dir?: string;
  plugin?: PluginSummary;
  findings: ValidationFinding[];
  error?: string;
}

export interface OAuthPendingState {
  serverId: string;
  state: string;
  authorizeUrl: string;
  popupBlocked: boolean;
  phase: "starting" | "waiting" | "completing";
  error?: string;
}

export interface HostFolderEntry {
  name: string;
  path: string;
}

export interface SkillEditTarget {
  mode: "create" | "edit" | "duplicate" | "fix";
  name?: string;
  stem?: string;
}

export type McpModalTarget =
  | { mode: "create" }
  | { mode: "edit"; server: McpServerSummary };

export interface SkillActionOutcome {
  ok: boolean;
  name?: string;
  stem?: string;
  warnings?: string[];
  error?: string;
  errors?: string[];
}

export function safeHttpsUrl(raw?: string): string | null {
  if (!raw || typeof raw !== "string") return null;
  const trimmed = raw.trim();
  if (!trimmed) return null;
  try {
    const parsed = new URL(trimmed);
    return parsed.protocol === "https:" ? parsed.toString() : null;
  } catch {
    return null;
  }
}

export function isValidOAuthAuthorizeUrl(raw?: string): boolean {
  if (!raw || typeof raw !== "string") return false;
  try {
    const parsed = new URL(raw.trim());
    if (parsed.protocol === "https:") return true;
    if (parsed.protocol === "http:") {
      const h = parsed.hostname.toLowerCase();
      return h === "localhost" || h === "127.0.0.1" || h === "[::1]" || h === "::1";
    }
    return false;
  } catch {
    return false;
  }
}

function normalizeFindings(raw: unknown): ValidationFinding[] {
  if (!Array.isArray(raw)) return [];
  const out: ValidationFinding[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const r = item as Record<string, unknown>;
    const sevRaw = String(r.severity ?? r.level ?? "warning").toLowerCase();
    const severity: ValidationFinding["severity"] =
      sevRaw === "error" || sevRaw === "err"
        ? "error"
        : sevRaw === "note" || sevRaw === "info"
          ? "note"
          : "warning";
    const message = String(r.message ?? "").trim();
    if (!message) continue;
    out.push({
      severity,
      ...(typeof r.code === "string" && r.code ? { code: r.code } : {}),
      ...(typeof r.file === "string" && r.file ? { file: r.file } : {}),
      message,
    });
  }
  return out;
}

function normalizeVariables(raw: unknown, serverName?: string): PluginVariableSpec[] {
  if (!Array.isArray(raw)) return [];
  const out: PluginVariableSpec[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const r = item as Record<string, unknown>;
    const name = String(r.name ?? "").trim();
    if (!name) continue;
    const rawLink = typeof r.link === "string" ? safeHttpsUrl(r.link) : null;
    out.push({
      name,
      ...(typeof r.title === "string" && r.title.trim() ? { title: r.title.trim() } : {}),
      ...(typeof r.description === "string" && r.description.trim()
        ? { description: r.description.trim() }
        : {}),
      ...(rawLink ? { link: rawLink } : {}),
      configured: Boolean(r.configured),
      ...(typeof r.secret === "boolean" ? { secret: r.secret } : {}),
      ...(typeof (r.serverName ?? r.server_name) === "string" && (r.serverName ?? r.server_name)
        ? { serverName: String(r.serverName ?? r.server_name) }
        : serverName
          ? { serverName }
          : {}),
    });
  }
  return out;
}

function normalizeKeyValues(raw: unknown): McpConfigKeyValue[] {
  if (!Array.isArray(raw)) return [];
  const out: McpConfigKeyValue[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const r = item as Record<string, unknown>;
    const key = String(r.key ?? r.name ?? "").trim();
    if (!key) continue;
    const isSecret = Boolean(r.isSecret ?? r.is_secret ?? r.secret);
    const configured = Boolean(r.configured ?? (!isSecret && typeof r.value === "string" && r.value.length > 0));
    const template = typeof r.template === "string" && r.template ? r.template : undefined;
    const varName =
      typeof (r.varName ?? r.var_name) === "string" && String(r.varName ?? r.var_name).trim()
        ? String(r.varName ?? r.var_name).trim()
        : undefined;
    const literalSecret = Boolean(r.literalSecret ?? r.literal_secret);
    out.push({
      key,
      isSecret,
      configured,
      // Never retain plaintext value on secret entries even if an older payload included one.
      ...(!isSecret && typeof r.value === "string" ? { value: r.value } : {}),
      ...(template ? { template } : {}),
      ...(varName ? { varName } : {}),
      ...(literalSecret ? { literalSecret: true } : {}),
    });
  }
  return out;
}

function normalizeToolPolicies(raw: unknown): Record<string, McpToolPolicyConfig> | undefined {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return undefined;
  const out: Record<string, McpToolPolicyConfig> = {};
  for (const [k, v] of Object.entries(raw as Record<string, unknown>)) {
    if (!k || !v || typeof v !== "object") continue;
    const rec = v as Record<string, unknown>;
    const policy: McpToolPolicyConfig = {};
    if (typeof rec.eager === "boolean") policy.eager = rec.eager;
    if (rec.background === "always" || rec.background === "off") {
      policy.background = rec.background;
    }
    if (policy.eager !== undefined || policy.background !== undefined) {
      out[k] = policy;
    }
  }
  return Object.keys(out).length > 0 ? out : undefined;
}

function normalizeOAuthDetail(raw: any): McpOAuthDetail | undefined {
  const oa = raw?.oauth && typeof raw.oauth === "object" ? (raw.oauth as Record<string, unknown>) : null;
  const legacyClientId =
    typeof (raw?.oauthClientId ?? raw?.oauth_client_id) === "string"
      ? String(raw.oauthClientId ?? raw.oauth_client_id)
      : undefined;
  const legacyHasSecret = Boolean(raw?.hasOauthClientSecret ?? raw?.has_oauth_client_secret);
  if (!oa && !legacyClientId && !legacyHasSecret) return undefined;
  const clientId =
    typeof (oa?.clientId ?? oa?.client_id) === "string"
      ? String(oa?.clientId ?? oa?.client_id)
      : legacyClientId;
  const clientIdTemplate =
    typeof (oa?.clientIdTemplate ?? oa?.client_id_template) === "string" &&
    String(oa?.clientIdTemplate ?? oa?.client_id_template)
      ? String(oa?.clientIdTemplate ?? oa?.client_id_template)
      : undefined;
  const scopes = Array.isArray(oa?.scopes)
    ? oa!.scopes.filter((x): x is string => typeof x === "string" && x.trim().length > 0).map((x) => x.trim())
    : undefined;
  const hasClientSecret = Boolean(oa?.hasClientSecret ?? oa?.has_client_secret ?? legacyHasSecret);
  const clientSecretTemplate =
    typeof (oa?.clientSecretTemplate ?? oa?.client_secret_template) === "string" &&
    String(oa?.clientSecretTemplate ?? oa?.client_secret_template)
      ? String(oa?.clientSecretTemplate ?? oa?.client_secret_template)
      : undefined;
  const clientSecretVarName =
    typeof (oa?.clientSecretVarName ?? oa?.client_secret_var_name) === "string" &&
    String(oa?.clientSecretVarName ?? oa?.client_secret_var_name)
      ? String(oa?.clientSecretVarName ?? oa?.client_secret_var_name)
      : undefined;
  const clientSecretLiteral = Boolean(oa?.clientSecretLiteral ?? oa?.client_secret_literal);
  return {
    ...(clientId ? { clientId } : {}),
    ...(clientIdTemplate ? { clientIdTemplate } : {}),
    ...(scopes && scopes.length > 0 ? { scopes } : {}),
    hasClientSecret,
    ...(clientSecretTemplate ? { clientSecretTemplate } : {}),
    ...(clientSecretVarName ? { clientSecretVarName } : {}),
    ...(clientSecretLiteral ? { clientSecretLiteral: true } : {}),
  };
}

function normalizePluginDetail(raw: any): PluginDetail | null {
  if (!raw || typeof raw !== "object") return null;
  const dir = String(raw.dir || "").trim();
  const name = String(raw.name || dir).trim();
  if (!dir && !name) return null;
  const rawScope = String(raw.scope || "global");
  const scope: PluginScope =
    rawScope === "builtin" || rawScope === "workspace" ? rawScope : "global";
  const rawAuthor = raw.author;
  const author =
    typeof rawAuthor === "string"
      ? rawAuthor.trim() || undefined
      : rawAuthor && typeof rawAuthor === "object" && typeof rawAuthor.name === "string"
        ? rawAuthor.name.trim() || undefined
        : undefined;
  const authorUrl =
    rawAuthor && typeof rawAuthor === "object" && typeof rawAuthor.url === "string"
      ? safeHttpsUrl(rawAuthor.url) ?? undefined
      : undefined;
  const rawRepo = raw.repository;
  const repository =
    typeof rawRepo === "string"
      ? safeHttpsUrl(rawRepo) ?? undefined
      : rawRepo && typeof rawRepo === "object" && typeof rawRepo.url === "string"
        ? safeHttpsUrl(rawRepo.url) ?? undefined
        : undefined;
  const mcpServers: PluginMcpSummary[] = Array.isArray(raw.mcpServers ?? raw.mcp_servers)
    ? (raw.mcpServers ?? raw.mcp_servers).map((m: any) => ({
        serverId: String(m.serverId ?? m.server_id ?? m.id ?? m.name ?? ""),
        serverKey: String(m.serverKey ?? m.server_key ?? m.key ?? m.name ?? ""),
        transport:
          String(m.transport || "").toLowerCase() === "streamable-http" ||
          String(m.transport || "").toLowerCase() === "http"
            ? "streamable-http"
            : "stdio",
        status: (m.status || "disabled") as PluginMcpSummary["status"],
        authStatus: (m.authStatus ?? m.auth_status ?? "none") as PluginMcpSummary["authStatus"],
        enabled: typeof m.enabled === "boolean" ? m.enabled : !m.disabled,
        toolCount: Number(m.toolCount ?? m.tool_count ?? 0) || 0,
        eagerToolCount: Number(m.eagerToolCount ?? m.eager_tool_count ?? 0) || 0,
        lazyToolCount: Number(m.lazyToolCount ?? m.lazy_tool_count ?? 0) || 0,
        variables: normalizeVariables(m.variables, String(m.serverKey ?? m.server_key ?? m.name ?? "")),
        ...(typeof (m.lastError ?? m.last_error ?? m.error) === "string" && (m.lastError ?? m.last_error ?? m.error)
          ? { lastError: String(m.lastError ?? m.last_error ?? m.error) }
          : {}),
      }))
    : [];
  const skills: PluginSkillDetail[] = Array.isArray(raw.skills)
    ? raw.skills.map((s: any) => ({
        name: String(s.name || ""),
        ...(typeof s.description === "string" ? { description: s.description } : {}),
        ...(typeof s.usable === "string" ? { usable: s.usable } : {}),
        ...(typeof s.mode === "string" ? { mode: s.mode } : {}),
        ...(typeof (s.approvalMode ?? s.approval_mode) === "string"
          ? { approvalMode: String(s.approvalMode ?? s.approval_mode) }
          : {}),
        ...(typeof s.body === "string" ? { body: s.body } : {}),
        ...(typeof s.file === "string" ? { file: s.file } : {}),
        ...(typeof s.base === "boolean" ? { base: s.base } : {}),
        ...(typeof s.icon === "string" && s.icon ? { icon: s.icon } : {}),
        ...(typeof (s.displayName ?? s.display_name) === "string" && (s.displayName ?? s.display_name)
          ? { displayName: String(s.displayName ?? s.display_name) }
          : {}),
        ...(typeof s.order === "number" && Number.isFinite(s.order) ? { order: s.order } : {}),
        ...(typeof s.enabled === "boolean" ? { enabled: s.enabled } : {}),
        ...(typeof (s.parentEnabled ?? s.parent_enabled) === "boolean"
          ? { parentEnabled: Boolean(s.parentEnabled ?? s.parent_enabled) }
          : {}),
        ...(typeof (s.skillDisabled ?? s.skill_disabled) === "boolean"
          ? { skillDisabled: Boolean(s.skillDisabled ?? s.skill_disabled) }
          : {}),
        ...(typeof (s.canDisable ?? s.can_disable) === "boolean"
          ? { canDisable: Boolean(s.canDisable ?? s.can_disable) }
          : {}),
        disableSlashCommand: Boolean(s.disableSlashCommand ?? s.disable_slash_command),
        disableModelInvocation: Boolean(s.disableModelInvocation ?? s.disable_model_invocation),
      }))
    : [];
  const rules: PluginRuleDetail[] = Array.isArray(raw.rules)
    ? raw.rules.map((r: any) => ({
        file: String(r.file || r.path || "AGENTS.md"),
        ...(typeof r.trigger === "string" ? { trigger: r.trigger } : {}),
        ...(typeof r.globs === "string" ? { globs: r.globs } : {}),
        ...(typeof r.description === "string" ? { description: r.description } : {}),
        ...(typeof r.bytes === "number" ? { bytes: r.bytes } : {}),
        ...(typeof r.content === "string" ? { content: r.content } : {}),
      }))
    : [];
  const hooks: PluginHookDetail[] = Array.isArray(raw.hooks)
    ? raw.hooks.map((h: any) => ({
        event: String(h.event || ""),
        ...(typeof h.matcher === "string" && h.matcher ? { matcher: h.matcher } : {}),
        command: String(h.command || ""),
        ...(typeof h.timeout === "number" ? { timeout: h.timeout } : {}),
        ...(typeof (h.phaseNote ?? h.phase_note) === "string"
          ? { phaseNote: String(h.phaseNote ?? h.phase_note) }
          : {}),
      }))
    : [];
  const topVars = normalizeVariables(raw.variables);
  const mergedVars = topVars.length > 0 ? topVars : mcpServers.flatMap((m) => m.variables);
  const prompts = Array.isArray(raw.suggestedPrompts ?? raw.suggested_prompts)
    ? (raw.suggestedPrompts ?? raw.suggested_prompts)
        .filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0)
        .map((x: string) => x.trim())
        .slice(0, 3)
    : [];
  return {
    dir,
    name,
    displayName: String(raw.displayName ?? raw.display_name ?? name),
    description: String(raw.description || ""),
    version: String(raw.version || ""),
    ...(author ? { author } : {}),
    ...(authorUrl ? { authorUrl } : {}),
    ...(typeof raw.homepage === "string" && safeHttpsUrl(raw.homepage)
      ? { homepage: safeHttpsUrl(raw.homepage)! }
      : {}),
    ...(repository ? { repository } : {}),
    ...(typeof raw.license === "string" && raw.license ? { license: raw.license } : {}),
    keywords: Array.isArray(raw.keywords)
      ? raw.keywords.filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0)
      : [],
    scope,
    ...(typeof (raw.workspacePath ?? raw.workspace_path) === "string"
      ? { workspacePath: String(raw.workspacePath ?? raw.workspace_path) }
      : {}),
    ...(typeof (raw.installPath ?? raw.install_path ?? raw.path) === "string"
      ? { installPath: String(raw.installPath ?? raw.install_path ?? raw.path) }
      : {}),
    ...(typeof (raw.dataPath ?? raw.data_path) === "string"
      ? { dataPath: String(raw.dataPath ?? raw.data_path) }
      : {}),
    isBuiltin: Boolean(raw.isBuiltin ?? raw.is_builtin ?? scope === "builtin"),
    enabled: Boolean(raw.enabled),
    status: (raw.status || (raw.enabled ? "enabled" : "disabled")) as PluginDetail["status"],
    suggestedPrompts: prompts,
    ...(typeof raw.readme === "string" ? { readme: raw.readme } : {}),
    findings: normalizeFindings(raw.findings ?? raw.validationFindings ?? raw.validation_findings),
    variables: mergedVars,
    mcpServers,
    skills,
    rules,
    hooks,
  };
}

function normalizeMcpServerDetail(raw: any): McpServerDetail | null {
  if (!raw || typeof raw !== "object") return null;
  const id = String(raw.id ?? raw.serverId ?? raw.server_id ?? raw.name ?? "").trim();
  if (!id) return null;
  const tools: McpToolSpec[] = Array.isArray(raw.tools)
    ? raw.tools.map((t: any) => ({
        name: String(t.name || ""),
        ...(typeof t.description === "string" ? { description: t.description } : {}),
        ...(t.inputSchema && typeof t.inputSchema === "object"
          ? { inputSchema: t.inputSchema }
          : t.input_schema && typeof t.input_schema === "object"
            ? { inputSchema: t.input_schema }
            : t.parameters && typeof t.parameters === "object"
              ? { inputSchema: t.parameters }
              : {}),
        enabled: typeof t.enabled === "boolean" ? t.enabled : true,
        eager: Boolean(t.eager),
        background: t.background === "always" ? "always" : "off",
        hasUI: Boolean(t.hasUI ?? t.has_ui),
        appOnly: Boolean(t.appOnly ?? t.app_only),
      }))
    : [];
  const resources: McpResourceSpec[] = Array.isArray(raw.resources)
    ? raw.resources.map((r: any) => ({
        uri: String(r.uri || ""),
        ...(typeof r.name === "string" ? { name: r.name } : {}),
        ...(typeof r.description === "string" ? { description: r.description } : {}),
        ...(typeof (r.mimeType ?? r.mime_type) === "string"
          ? { mimeType: String(r.mimeType ?? r.mime_type) }
          : {}),
      }))
    : [];
  const rawScope = String(raw.scope || "global").toLowerCase();
  const scope: McpServerDetail["scope"] =
    rawScope === "plugin" || rawScope === "workspace" ? rawScope : "global";
  const oauth = normalizeOAuthDetail(raw);
  const toolPolicies = normalizeToolPolicies(raw.toolPolicies ?? raw.tool_policies);
  const enabledTools = Array.isArray(raw.enabledTools ?? raw.enabled_tools)
    ? (raw.enabledTools ?? raw.enabled_tools)
        .filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0)
        .map((x: string) => x.trim())
    : undefined;
  const disabledTools = Array.isArray(raw.disabledTools ?? raw.disabled_tools)
    ? (raw.disabledTools ?? raw.disabled_tools)
        .filter((x: unknown): x is string => typeof x === "string" && x.trim().length > 0)
        .map((x: string) => x.trim())
    : undefined;
  return {
    id,
    name: String(raw.name ?? raw.displayKey ?? raw.display_key ?? id),
    transport:
      String(raw.transport || "").toLowerCase() === "streamable-http" ||
      String(raw.transport || "").toLowerCase() === "http"
        ? "streamable-http"
        : "stdio",
    scope,
    ...(typeof (raw.pluginDir ?? raw.plugin_dir) === "string"
      ? { pluginDir: String(raw.pluginDir ?? raw.plugin_dir) }
      : {}),
    ...(typeof (raw.pluginName ?? raw.plugin_name) === "string"
      ? { pluginName: String(raw.pluginName ?? raw.plugin_name) }
      : {}),
    ...(typeof (raw.workspacePath ?? raw.workspace_path) === "string"
      ? { workspacePath: String(raw.workspacePath ?? raw.workspace_path) }
      : {}),
    enabled: typeof raw.enabled === "boolean" ? raw.enabled : !raw.disabled,
    ...(typeof raw.disabled === "boolean" ? { disabled: raw.disabled } : {}),
    ...(typeof (raw.defaultEager ?? raw.default_eager) === "boolean"
      ? { defaultEager: Boolean(raw.defaultEager ?? raw.default_eager) }
      : {}),
    ...(enabledTools ? { enabledTools } : {}),
    ...(disabledTools ? { disabledTools } : {}),
    ...(toolPolicies ? { toolPolicies } : {}),
    ...(typeof (raw.allowLoopback ?? raw.allow_loopback) === "boolean"
      ? { allowLoopback: Boolean(raw.allowLoopback ?? raw.allow_loopback) }
      : {}),
    ...(typeof (raw.allowPrivateLAN ?? raw.allow_private_lan) === "boolean"
      ? { allowPrivateLAN: Boolean(raw.allowPrivateLAN ?? raw.allow_private_lan) }
      : {}),
    status: (raw.status || "disabled") as McpServerDetail["status"],
    authStatus: (raw.authStatus ?? raw.auth_status ?? "none") as McpServerDetail["authStatus"],
    ...(typeof (raw.oauthExpiresAt ?? raw.oauth_expires_at) === "number"
      ? { oauthExpiresAt: Number(raw.oauthExpiresAt ?? raw.oauth_expires_at) }
      : {}),
    ...(typeof raw.command === "string" ? { command: raw.command } : {}),
    ...(Array.isArray(raw.args) ? { args: raw.args.map(String) } : {}),
    ...(typeof raw.cwd === "string" ? { cwd: raw.cwd } : {}),
    ...(Array.isArray(raw.env) ? { env: normalizeKeyValues(raw.env) } : {}),
    ...(typeof (raw.url ?? raw.serverUrl ?? raw.server_url) === "string"
      ? { url: String(raw.url ?? raw.serverUrl ?? raw.server_url) }
      : {}),
    ...(Array.isArray(raw.headers) ? { headers: normalizeKeyValues(raw.headers) } : {}),
    ...(oauth ? { oauth } : {}),
    ...(oauth?.clientId
      ? { oauthClientId: oauth.clientId }
      : typeof (raw.oauthClientId ?? raw.oauth_client_id) === "string"
        ? { oauthClientId: String(raw.oauthClientId ?? raw.oauth_client_id) }
        : {}),
    hasOauthClientSecret: Boolean(oauth?.hasClientSecret ?? raw.hasOauthClientSecret ?? raw.has_oauth_client_secret),
    ...(typeof (raw.timeoutSeconds ?? raw.timeout_seconds) === "number"
      ? { timeoutSeconds: Number(raw.timeoutSeconds ?? raw.timeout_seconds) }
      : {}),
    ...(typeof raw.instructions === "string" ? { instructions: raw.instructions } : {}),
    tools,
    resources,
    variables: normalizeVariables(raw.variables, String(raw.name ?? id)),
    stderrTail: Array.isArray(raw.stderrTail ?? raw.stderr_tail)
      ? (raw.stderrTail ?? raw.stderr_tail).map(String)
      : [],
    ...(typeof (raw.lastError ?? raw.last_error ?? raw.error) === "string" && (raw.lastError ?? raw.last_error ?? raw.error)
      ? { lastError: String(raw.lastError ?? raw.last_error ?? raw.error) }
      : {}),
    ...(typeof (raw.lastConnectedAt ?? raw.last_connected_at) === "number"
      ? { lastConnectedAt: Number(raw.lastConnectedAt ?? raw.last_connected_at) }
      : {}),
    ...(typeof (raw.connectLatencyMs ?? raw.connect_latency_ms) === "number"
      ? { connectLatencyMs: Number(raw.connectLatencyMs ?? raw.connect_latency_ms) }
      : {}),
  };
}

export function pluginKeyOf(dir: string, scope: PluginScope, workspacePath?: string): string {
  return `${scope}:${workspacePath || ""}:${dir}`;
}

function normalizeStringList(raw: unknown): string[] | undefined {
  if (!Array.isArray(raw)) return undefined;
  const out = raw
    .filter((x): x is string => typeof x === "string" && x.trim().length > 0)
    .map((x) => x.trim());
  return out.length > 0 ? out : undefined;
}

function normalizeSkillPreview(raw: any): SkillPreview | undefined {
  if (!raw || typeof raw !== "object") return undefined;
  const name = String(raw.name || "").trim();
  if (!name) return undefined;
  const imports = normalizeStringList(raw.imports);
  return {
    name,
    ...(typeof (raw.displayName ?? raw.display_name) === "string" && (raw.displayName ?? raw.display_name)
      ? { displayName: String(raw.displayName ?? raw.display_name) }
      : {}),
    description: String(raw.description || ""),
    ...(typeof raw.mode === "string" && raw.mode ? { mode: raw.mode } : {}),
    usable: typeof raw.usable === "string" && raw.usable ? raw.usable : "deny",
    ...(typeof (raw.approvalMode ?? raw.approval_mode) === "string" && (raw.approvalMode ?? raw.approval_mode)
      ? { approvalMode: String(raw.approvalMode ?? raw.approval_mode) }
      : {}),
    base: Boolean(raw.base),
    ...(typeof raw.icon === "string" && raw.icon ? { icon: raw.icon } : {}),
    ...(typeof raw.order === "number" && Number.isFinite(raw.order) ? { order: raw.order } : {}),
    ...(typeof (raw.silentNotify ?? raw.silent_notify) === "boolean"
      ? { silentNotify: Boolean(raw.silentNotify ?? raw.silent_notify) }
      : {}),
    ...(typeof raw.gated === "boolean" ? { gated: raw.gated } : {}),
    ...(imports ? { imports } : {}),
    ...(raw.permissions && typeof raw.permissions === "object" && !Array.isArray(raw.permissions)
      ? { permissions: raw.permissions as Record<string, unknown> }
      : {}),
  };
}

function normalizeSkillDetail(raw: any): SkillDetail | null {
  if (!raw || typeof raw !== "object") return null;
  const name = String(raw.name || "").trim();
  const stem = String(raw.stem || "").trim();
  if (!name && !stem) return null;
  const rawSource = String(raw.source || "global").toLowerCase();
  const source: SkillDetail["source"] =
    rawSource === "builtin" || rawSource === "plugin" || rawSource === "workspace"
      ? rawSource
      : "global";
  const rawScope = String(raw.scope || "").toLowerCase();
  const scope: PluginScope | undefined =
    rawScope === "builtin" || rawScope === "global" || rawScope === "workspace"
      ? rawScope
      : undefined;
  const imports = normalizeStringList(raw.imports);
  const provides = normalizeStringList(raw.provides);
  const requires = normalizeStringList(raw.requires);
  const requiresAny = normalizeStringList(raw.requiresAny ?? raw.requires_any);
  const loadError =
    typeof (raw.loadError ?? raw.load_error) === "string" && (raw.loadError ?? raw.load_error)
      ? String(raw.loadError ?? raw.load_error)
      : "";
  return {
    name: name || (loadError ? "" : stem),
    stem: stem || name,
    file: String(raw.file || (stem ? `skills/${stem}.js` : "")),
    ...(typeof (raw.displayName ?? raw.display_name) === "string" && (raw.displayName ?? raw.display_name)
      ? { displayName: String(raw.displayName ?? raw.display_name) }
      : {}),
    description: String(raw.description || ""),
    ...(typeof raw.mode === "string" && raw.mode ? { mode: raw.mode } : {}),
    usable: typeof raw.usable === "string" && raw.usable ? raw.usable : "deny",
    ...(typeof (raw.approvalMode ?? raw.approval_mode) === "string" && (raw.approvalMode ?? raw.approval_mode)
      ? { approvalMode: String(raw.approvalMode ?? raw.approval_mode) }
      : {}),
    base: Boolean(raw.base),
    ...(typeof raw.icon === "string" && raw.icon ? { icon: raw.icon } : {}),
    ...(typeof raw.order === "number" && Number.isFinite(raw.order) ? { order: raw.order } : {}),
    ...(typeof (raw.silentNotify ?? raw.silent_notify) === "boolean"
      ? { silentNotify: Boolean(raw.silentNotify ?? raw.silent_notify) }
      : {}),
    ...(typeof raw.gated === "boolean" ? { gated: raw.gated } : {}),
    source,
    ...(typeof (raw.pluginDir ?? raw.plugin_dir) === "string" && (raw.pluginDir ?? raw.plugin_dir)
      ? { pluginDir: String(raw.pluginDir ?? raw.plugin_dir) }
      : {}),
    ...(typeof (raw.pluginName ?? raw.plugin_name) === "string" && (raw.pluginName ?? raw.plugin_name)
      ? { pluginName: String(raw.pluginName ?? raw.plugin_name) }
      : {}),
    ...(typeof (raw.pluginDisplayName ?? raw.plugin_display_name) === "string" && (raw.pluginDisplayName ?? raw.plugin_display_name)
      ? { pluginDisplayName: String(raw.pluginDisplayName ?? raw.plugin_display_name) }
      : {}),
    ...(typeof (raw.pluginNs ?? raw.plugin_ns) === "string" && (raw.pluginNs ?? raw.plugin_ns)
      ? { pluginNs: String(raw.pluginNs ?? raw.plugin_ns) }
      : {}),
    ...(scope ? { scope } : {}),
    ...(typeof (raw.workspacePath ?? raw.workspace_path) === "string" && (raw.workspacePath ?? raw.workspace_path)
      ? { workspacePath: String(raw.workspacePath ?? raw.workspace_path) }
      : {}),
    enabled: source === "builtin" || raw.enabled === true,
    ...(typeof (raw.parentEnabled ?? raw.parent_enabled) === "boolean"
      ? { parentEnabled: Boolean(raw.parentEnabled ?? raw.parent_enabled) }
      : {}),
    ...(typeof (raw.skillDisabled ?? raw.skill_disabled) === "boolean"
      ? { skillDisabled: Boolean(raw.skillDisabled ?? raw.skill_disabled) }
      : {}),
    editable: source === "global" && raw.editable !== false,
    deletable: source === "global" && raw.deletable !== false,
    canDisable: source !== "builtin" && scope !== "workspace" && (raw.canDisable ?? raw.can_disable) !== false,
    disableSlashCommand: Boolean(raw.disableSlashCommand ?? raw.disable_slash_command),
    disableModelInvocation: Boolean(raw.disableModelInvocation ?? raw.disable_model_invocation),
    ...(imports ? { imports } : {}),
    ...(provides ? { provides } : {}),
    ...(requires ? { requires } : {}),
    ...(requiresAny ? { requiresAny } : {}),
    ...(raw.permissions && typeof raw.permissions === "object" && !Array.isArray(raw.permissions)
      ? { permissions: raw.permissions as Record<string, unknown> }
      : {}),
    ...(typeof raw.body === "string" ? { body: raw.body } : {}),
    sourceCode: String(raw.sourceCode ?? raw.source_code ?? ""),
    ...(loadError ? { loadError } : {}),
  };
}

function skillDetailKey(params: { name?: string; stem?: string }): string {
  if (params.name) return `name:${params.name}`;
  if (params.stem) return `stem:${params.stem}`;
  return "";
}

interface PendingRpc<T = any> {
  resolve: (value: T) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
  hostId: string;
}

interface SecretsVaultPayload {
  configured: boolean;
  locked: boolean;
  secrets: SecretEntry[];
}

const SECRETS_RPC_TYPES = new Set([
  "get_secrets",
  "set_secrets",
  "secrets_setup",
  "secrets_unlock",
  "secrets_lock",
  "secrets_change_password",
  "secrets_recover",
  "secrets_reset",
  "secrets_key_exchange",
  "secrets_sealed",
]);

class SecretsTransportError extends Error {
  code?: string;
  constructor(message: string, code?: string) {
    super(message);
    this.code = code;
  }
}

function normalizeSecretsList(raw: unknown): SecretEntry[] {
  if (!Array.isArray(raw)) return [];
  const out: SecretEntry[] = [];
  for (const item of raw) {
    if (!item || typeof item !== "object") continue;
    const rec = item as Record<string, unknown>;
    const name = typeof rec.name === "string" ? rec.name.trim() : "";
    if (!name) continue;
    out.push({
      name,
      value: typeof rec.value === "string" ? rec.value : "",
      ask: Boolean(rec.ask),
    });
  }
  return out;
}

export function createPlugins(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  getHostId: () => string;
  plugins: () => PluginSummary[];
  mcps: () => McpServerSummary[];
  skills?: () => Record<string, SkillConfig>;
  skillErrors?: () => string[];
  skillFileErrors?: () => SkillFileErrorEntry[];
  skillTemplates?: () => SkillTemplateEntry[];
  secretsConfigured?: () => boolean | undefined;
  secretsLocked?: () => boolean | undefined;
  secretsCount?: () => number;
  secretsRev?: () => number | undefined;
  refreshConfig?: () => Promise<void>;
  toast: (message: string, kind?: "ok" | "err") => void;
}) {
  const skillsGetter = () => opts.skills?.() ?? {};
  const skillErrorsGetter = () => opts.skillErrors?.() ?? [];
  const skillFileErrorsGetter = () => opts.skillFileErrors?.() ?? [];
  const skillTemplatesGetter = () => opts.skillTemplates?.() ?? [];

  const pendingRpcs = new Map<string, PendingRpc>();
  const pendingToggleTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const coalescedToastTimers = new Map<string, ReturnType<typeof setTimeout>>();

  function clearCoalescedToasts() {
    for (const timer of coalescedToastTimers.values()) clearTimeout(timer);
    coalescedToastTimers.clear();
  }

  /**
   * Coalesce rapid opposing foreground confirmations (e.g. Disable all -> Enable all)
   * so only the latest settled action surfaces to the user.
   */
  function toastCoalesced(key: string, message: string, kind: "ok" | "err" = "ok", delayMs = 220) {
    const existing = coalescedToastTimers.get(key);
    if (existing !== undefined) clearTimeout(existing);
    coalescedToastTimers.set(
      key,
      setTimeout(() => {
        coalescedToastTimers.delete(key);
        opts.toast(message, kind);
      }, delayMs),
    );
  }

  // A drawer, an editor and a post-mutation refresh can all read the same
  // detail concurrently. Only the newest request owns its cache and spinner.
  const detailRequests = new Map<string, string>();
  function trackDetail(key: string, requestId: string) {
    detailRequests.set(key, requestId);
    return () => detailRequests.get(key) === requestId;
  }

  // Short-lived in-flight toggle overlays (never mutating SignalDB directly).
  const [pendingPluginToggles, setPendingPluginToggles] = createSignal<Record<string, boolean>>({});
  const [pendingMcpToggles, setPendingMcpToggles] = createSignal<Record<string, boolean>>({});
  const [pendingSkillToggles, setPendingSkillToggles] = createSignal<Record<string, boolean>>({});
  const [pluginSkillsBusy, setPluginSkillsBusy] = createSignal<Record<string, boolean>>({});
  const [refreshingAll, setRefreshingAll] = createSignal(false);
  const [refreshingServers, setRefreshingServers] = createSignal<Record<string, boolean>>({});

  // Lazy caches (per active host; cleared on host switch).
  const [pluginDetails, setPluginDetails] = createSignal<Record<string, PluginDetail>>({});
  const [pluginDetailLoading, setPluginDetailLoading] = createSignal<Record<string, boolean>>({});
  const [pluginDetailErrors, setPluginDetailErrors] = createSignal<Record<string, string>>({});

  const [mcpDetails, setMcpDetails] = createSignal<Record<string, McpServerDetail>>({});
  const [mcpDetailVersions, setMcpDetailVersions] = createSignal<Record<string, number>>({});
  const [mcpDetailLoading, setMcpDetailLoading] = createSignal<Record<string, boolean>>({});
  const [mcpDetailErrors, setMcpDetailErrors] = createSignal<Record<string, string>>({});

  const [skillDetails, setSkillDetails] = createSignal<Record<string, SkillDetail>>({});
  const [skillDetailLoading, setSkillDetailLoading] = createSignal<Record<string, boolean>>({});
  const [skillDetailErrors, setSkillDetailErrors] = createSignal<Record<string, string>>({});

  // Host encrypted secrets vault state (decrypted entries live only in memory
  // while unlocked; wiped immediately on lock, reset, or host switch).
  const [secrets, setSecrets] = createSignal<SecretEntry[]>([]);
  const [secretsVaultConfigured, setSecretsVaultConfigured] = createSignal(false);
  const [secretsVaultLocked, setSecretsVaultLocked] = createSignal(false);
  const [secretsLoaded, setSecretsLoaded] = createSignal(false);
  const [secretsLoading, setSecretsLoading] = createSignal(false);
  const [secretsSaving, setSecretsSaving] = createSignal(false);
  const [secretsError, setSecretsError] = createSignal("");
  const [secretAddTrigger, setSecretAddTrigger] = createSignal(0);
  let activeSecretsFetchReqId = "";

  // Ephemeral disposable ECDH P-256 + AES-256-GCM transport session so vault
  // passwords and secret values stay end-to-end encrypted through the relay.
  type SecretsTransportSession = { hostId: string; exchangeId: string; key: CryptoKey };
  let secretsTransport: SecretsTransportSession | null = null;
  let secretsTransportInFlight: Promise<SecretsTransportSession | null> | null = null;
  let secretsSealedUnsupportedHost = "";
  const sealedRpcSessions = new Map<string, SecretsTransportSession>();

  function clearSecretsTransport() {
    secretsTransport = null;
    secretsTransportInFlight = null;
    sealedRpcSessions.clear();
  }

  function noteSecretsLockedFromDaemon() {
    clearSecretsTransport();
    batch(() => {
      setSecrets([]);
      setSecretsVaultConfigured(true);
      setSecretsVaultLocked(true);
      setSecretsLoaded(true);
    });
  }

  // Reconcile cross-tab vault state, count, and revision changes from the config mirror.
  let lastSeenSecretsRev: number | undefined;
  createEffect(
    on(
      () => [
        opts.secretsConfigured?.(),
        opts.secretsLocked?.(),
        opts.secretsCount?.(),
        opts.secretsRev?.(),
      ] as const,
      ([cfgConfigured, cfgLocked, cfgCount, cfgRev]) => {
        const revChanged = cfgRev !== undefined && lastSeenSecretsRev !== undefined && cfgRev !== lastSeenSecretsRev;
        if (cfgRev !== undefined) lastSeenSecretsRev = cfgRev;
        if (untrack(secretsSaving)) return;
        // If another client locked or reset the vault, immediately wipe decrypted RAM entries.
        if (cfgLocked === true && untrack(secretsLoaded) && !untrack(secretsVaultLocked)) {
          clearSecretsTransport();
          batch(() => {
            setSecrets([]);
            setSecretsVaultConfigured(cfgConfigured ?? true);
            setSecretsVaultLocked(true);
          });
          return;
        }
        if (cfgConfigured === false && untrack(secretsLoaded) && untrack(secretsVaultConfigured)) {
          clearSecretsTransport();
          batch(() => {
            setSecrets([]);
            setSecretsVaultConfigured(false);
            setSecretsVaultLocked(false);
          });
          return;
        }
        if (!untrack(secretsLoaded)) return;
        if (
          revChanged ||
          (cfgConfigured !== undefined && cfgConfigured !== untrack(secretsVaultConfigured)) ||
          (cfgLocked !== undefined && cfgLocked !== untrack(secretsVaultLocked)) ||
          (cfgCount !== undefined && !untrack(secretsVaultLocked) && cfgCount !== untrack(secrets).length)
        ) {
          setSecretsLoaded(false);
        }
      },
      { defer: true },
    ),
  );

  // Lazy logo data URLs keyed by `${hostId}:${scope}:${workspacePath}:${dir}:${logoHash}`
  const [logoDataUrls, setLogoDataUrls] = createSignal<Record<string, string>>({});
  const logoInFlight = new Set<string>();
  const logoFailed = new Set<string>();
  const logoReqMap = new Map<string, string>();

  // Install plugin modal state
  const [showInstallPluginModal, setShowInstallPluginModal] = createSignal(false);
  // Create / edit standalone MCP server modal state
  const [mcpModal, setMcpModal] = createSignal<McpModalTarget | null>(null);
  const editingMcpServer = (): McpServerSummary | null => {
    const target = mcpModal();
    return target?.mode === "edit" ? target.server : null;
  };
  // Create / edit / duplicate / fix custom skill modal state
  const [editingSkill, setEditingSkill] = createSignal<SkillEditTarget | null>(null);

  // Active OAuth sign-in flow state
  const [oauthPending, setOauthPending] = createSignal<OAuthPendingState | null>(null);
  let oauthPopupRef: Window | null = null;

  // Isolated host folder browser for Local Plugin install (never collides with NewProjectModal).
  const [showPluginFolderModal, setShowPluginFolderModal] = createSignal(false);
  const [pluginFolderCurrent, setPluginFolderCurrent] = createSignal("");
  const [pluginFolderParent, setPluginFolderParent] = createSignal("");
  const [pluginFolderEntries, setPluginFolderEntries] = createSignal<HostFolderEntry[]>([]);
  const [pluginFolderLoading, setPluginFolderLoading] = createSignal(false);
  const [pluginFolderError, setPluginFolderError] = createSignal("");
  let activeFolderReqId = "";
  let onFolderPicked: ((path: string) => void) | null = null;

  function requireOnline(): boolean {
    if (!opts.isOpen() || !opts.isHostOnline()) {
      opts.toast("Reconnect the host before making changes", "err");
      return false;
    }
    return true;
  }

  function startRpc<T>(timeoutMs = REQUEST_TIMEOUT_MS): { requestId: string; promise: Promise<T> } {
    const requestId = crypto.randomUUID();
    const hostId = opts.getHostId();
    const promise = new Promise<T>((resolve, reject) => {
      const timer = setTimeout(() => {
        pendingRpcs.delete(requestId);
        reject(new Error("Host did not respond in time"));
      }, timeoutMs);
      pendingRpcs.set(requestId, { resolve, reject, timer, hostId });
    });
    return { requestId, promise };
  }

  function settleRpc(requestId: string | undefined, value: any, error?: string, code?: string): boolean {
    if (!requestId || !pendingRpcs.has(requestId)) return false;
    const entry = pendingRpcs.get(requestId)!;
    pendingRpcs.delete(requestId);
    clearTimeout(entry.timer);
    if (error) entry.reject(code ? new SecretsTransportError(error, code) : new Error(error));
    else entry.resolve(value);
    return true;
  }

  function clearToggleTimer(key: string) {
    const t = pendingToggleTimers.get(key);
    if (t !== undefined) {
      clearTimeout(t);
      pendingToggleTimers.delete(key);
    }
  }

  function clearPendingPluginToggle(key: string) {
    clearToggleTimer(`plugin:${key}`);
    setPendingPluginToggles((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      return next;
    });
  }

  function clearPendingMcpToggle(serverId: string) {
    clearToggleTimer(`mcp:${serverId}`);
    setPendingMcpToggles((prev) => {
      if (!(serverId in prev)) return prev;
      const next = { ...prev };
      delete next[serverId];
      return next;
    });
  }

  function clearPendingSkillToggle(name: string) {
    clearToggleTimer(`skill:${name}`);
    setPendingSkillToggles((prev) => {
      if (!(name in prev)) return prev;
      const next = { ...prev };
      delete next[name];
      return next;
    });
  }

  // Reconcile pending skill toggles as config mirror updates arrive.
  createEffect(() => {
    const map = skillsGetter();
    const pending = untrack(pendingSkillToggles);
    const keys = Object.keys(pending);
    if (keys.length === 0) return;
    for (const name of keys) {
      const sk = map[name];
      if (!sk) continue;
      const savedEnabled = sk.source === "plugin" ? !sk.skillDisabled : sk.enabled !== false;
      if (savedEnabled === pending[name]) {
        clearPendingSkillToggle(name);
      }
    }
  });

  // Reconcile pending toggle overlays automatically as mirror updates arrive.
  createEffect(() => {
    const list = opts.plugins();
    const pending = untrack(pendingPluginToggles);
    const keys = Object.keys(pending);
    if (keys.length === 0) return;
    for (const p of list) {
      const key = pluginKeyOf(p.dir, p.scope, p.workspacePath);
      if (key in pending && p.enabled === pending[key]) {
        clearPendingPluginToggle(key);
      }
    }
  });

  createEffect(() => {
    const list = opts.mcps();
    const pending = untrack(pendingMcpToggles);
    const keys = Object.keys(pending);
    if (keys.length > 0) {
      for (const m of list) {
        if (m.id in pending && m.enabled === pending[m.id]) {
          clearPendingMcpToggle(m.id);
        }
      }
    }
    // Clear active OAuth banner if the server transitioned to connected/authed.
    const oa = untrack(oauthPending);
    if (oa) {
      const match = list.find((m) => m.id === oa.serverId);
      if (match && (match.status === "connected" || match.authStatus === "authed")) {
        clearOAuthState();
      }
    }
  });

  function isPluginEnabled(p: PluginSummary): boolean {
    const key = pluginKeyOf(p.dir, p.scope, p.workspacePath);
    const pending = pendingPluginToggles();
    return key in pending ? pending[key]! : p.enabled;
  }

  function isPluginToggling(p: PluginSummary): boolean {
    const key = pluginKeyOf(p.dir, p.scope, p.workspacePath);
    return key in pendingPluginToggles();
  }

  function isMcpEnabled(m: McpServerSummary): boolean {
    const pending = pendingMcpToggles();
    return m.id in pending ? pending[m.id]! : m.enabled;
  }

  function isMcpToggling(serverId: string): boolean {
    return serverId in pendingMcpToggles();
  }

  function isSkillSavedEnabled(sk: Pick<SkillConfig, "name" | "source" | "enabled" | "skillDisabled">): boolean {
    if (sk.source === "builtin") return true;
    const pending = pendingSkillToggles();
    if (sk.name in pending) return pending[sk.name]!;
    if (sk.source === "plugin") return !sk.skillDisabled;
    return sk.enabled !== false;
  }

  function isSkillEnabled(sk: Pick<SkillConfig, "name" | "source" | "enabled" | "parentEnabled" | "skillDisabled">): boolean {
    const saved = isSkillSavedEnabled(sk);
    if (sk.source === "plugin" && sk.parentEnabled === false) return false;
    return saved;
  }

  function isSkillToggling(name: string): boolean {
    return name in pendingSkillToggles();
  }

  function isPluginSkillsBusy(pluginDir: string): boolean {
    return Boolean(pluginSkillsBusy()[pluginDir]);
  }

  function logoCacheKey(p: Pick<PluginSummary, "dir" | "scope" | "workspacePath" | "logoHash">): string {
    return `${opts.getHostId()}:${p.scope}:${p.workspacePath || ""}:${p.dir}:${p.logoHash || ""}`;
  }

  // Prefetch plugin logos reactively (never during JSX render) and record
  // failures in `logoFailed` so broken logos never loop on unrelated updates.
  createEffect(() => {
    const list = opts.plugins();
    const hostId = opts.getHostId();
    if (!hostId || !opts.isOpen() || !opts.isHostOnline()) return;
    const cached = untrack(logoDataUrls);
    for (const p of list) {
      if (!p.hasLogo) continue;
      const key = `${hostId}:${p.scope}:${p.workspacePath || ""}:${p.dir}:${p.logoHash || ""}`;
      if (cached[key] || logoInFlight.has(key) || logoFailed.has(key)) continue;
      logoInFlight.add(key);
      const requestId = crypto.randomUUID();
      logoReqMap.set(requestId, key);
      opts.send({
        type: "get_plugin_logo",
        requestId,
        dir: p.dir,
        scope: p.scope,
        ...(p.workspacePath ? { workspacePath: p.workspacePath } : {}),
      });
    }
  });

  function getLogoDataUrl(p: Pick<PluginSummary, "dir" | "scope" | "workspacePath" | "hasLogo" | "logoHash">): string | undefined {
    if (!p.hasLogo) return undefined;
    const key = logoCacheKey(p);
    return logoDataUrls()[key];
  }

  async function fetchPluginDetail(
    dir: string,
    scope: PluginScope,
    workspacePath?: string,
    force = false,
  ): Promise<PluginDetail | null> {
    const key = pluginKeyOf(dir, scope, workspacePath);
    if (!force && pluginDetails()[key]) return pluginDetails()[key]!;
    if (!opts.isOpen() || !opts.isHostOnline()) return pluginDetails()[key] ?? null;

    setPluginDetailLoading((prev) => ({ ...prev, [key]: true }));
    setPluginDetailErrors((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      return next;
    });
    const { requestId, promise } = startRpc<PluginDetail | null>();
    const requestKey = `plugin:${key}`;
    const current = trackDetail(requestKey, requestId);
    opts.send({
      type: "get_plugin_detail",
      requestId,
      dir,
      scope,
      ...(workspacePath ? { workspacePath } : {}),
    });
    try {
      const detail = await promise;
      if (!current()) return null;
      if (detail) {
        setPluginDetails((prev) => ({ ...prev, [key]: detail }));
      }
      return detail;
    } catch (err) {
      if (!current()) return null;
      const msg = err instanceof Error ? err.message : "Could not load plugin details";
      setPluginDetailErrors((prev) => ({ ...prev, [key]: msg }));
      return null;
    } finally {
      if (current()) {
        detailRequests.delete(requestKey);
        setPluginDetailLoading((prev) => ({ ...prev, [key]: false }));
      }
    }
  }

  async function fetchMcpServerDetail(serverId: string, force = false): Promise<McpServerDetail | null> {
    if (!force && mcpDetails()[serverId]) return mcpDetails()[serverId]!;
    if (!opts.isOpen() || !opts.isHostOnline()) return force ? null : (mcpDetails()[serverId] ?? null);

    setMcpDetailLoading((prev) => ({ ...prev, [serverId]: true }));
    setMcpDetailErrors((prev) => {
      if (!(serverId in prev)) return prev;
      const next = { ...prev };
      delete next[serverId];
      return next;
    });
    const { requestId, promise } = startRpc<McpServerDetail | null>();
    const requestKey = `mcp:${serverId}`;
    const current = trackDetail(requestKey, requestId);
    opts.send({
      type: "get_mcp_server_detail",
      requestId,
      serverId,
    });
    try {
      const detail = await promise;
      if (!current()) return null;
      if (detail) {
        batch(() => {
          setMcpDetails((prev) => ({ ...prev, [serverId]: detail }));
          setMcpDetailVersions((prev) => ({ ...prev, [serverId]: (prev[serverId] ?? 0) + 1 }));
        });
      }
      return detail;
    } catch (err) {
      if (!current()) return null;
      const msg = err instanceof Error ? err.message : "Could not load MCP server details";
      setMcpDetailErrors((prev) => ({ ...prev, [serverId]: msg }));
      return null;
    } finally {
      if (current()) {
        detailRequests.delete(requestKey);
        setMcpDetailLoading((prev) => ({ ...prev, [serverId]: false }));
      }
    }
  }

  async function setPluginEnabled(
    dir: string,
    scope: PluginScope,
    enabled: boolean,
    workspacePath?: string,
  ): Promise<boolean> {
    if (!requireOnline()) return false;
    const key = pluginKeyOf(dir, scope, workspacePath);
    clearToggleTimer(`plugin:${key}`);
    setPendingPluginToggles((prev) => ({ ...prev, [key]: enabled }));
    pendingToggleTimers.set(
      `plugin:${key}`,
      setTimeout(() => {
        clearPendingPluginToggle(key);
      }, PENDING_TOGGLE_TIMEOUT_MS),
    );
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "plugin_set_enabled",
      requestId,
      dir,
      scope,
      ...(workspacePath ? { workspacePath } : {}),
      enabled,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        clearPendingPluginToggle(key);
        opts.toast(res.error || "Could not update plugin state", "err");
        return false;
      }
      void fetchPluginDetail(dir, scope, workspacePath, true);
      refreshCachedPluginSkillDetails(dir);
      return true;
    } catch (err) {
      clearPendingPluginToggle(key);
      opts.toast(err instanceof Error ? err.message : "Could not update plugin state", "err");
      return false;
    }
  }

  async function installPlugin(req: PluginInstallRequest): Promise<PluginInstallOutcome> {
    if (!requireOnline()) {
      return { ok: false, findings: [], error: "Host is offline" };
    }
    const { requestId, promise } = startRpc<PluginInstallOutcome>(INSTALL_TIMEOUT_MS);
    opts.send({
      type: "plugin_install",
      requestId,
      sourceType: req.sourceType,
      source: req.source,
      scope: req.scope,
      ...(req.workspacePath ? { workspacePath: req.workspacePath } : {}),
      ...(req.mode ? { mode: req.mode } : {}),
      ...(req.ref ? { ref: req.ref } : {}),
      ...(req.subpath ? { subpath: req.subpath } : {}),
      ...(req.dir ? { dir: req.dir } : {}),
      ...(req.dryRun ? { dryRun: true } : {}),
      ...(req.overwrite ? { overwrite: true } : {}),
    });
    try {
      const outcome = await promise;
      if (outcome.ok && !req.dryRun) {
        opts.toast(`Installed plugin ${outcome.plugin?.displayName || outcome.dir || ""}`.trim(), "ok");
      }
      return outcome;
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Plugin installation failed";
      if (!req.dryRun) opts.toast(msg, "err");
      return { ok: false, findings: [], error: msg };
    }
  }

  async function uninstallPlugin(
    dir: string,
    scope: "global" | "workspace",
    workspacePath?: string,
    purgeData = false,
  ): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "plugin_uninstall",
      requestId,
      dir,
      scope,
      ...(workspacePath ? { workspacePath } : {}),
      purgeData,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not uninstall plugin", "err");
        return false;
      }
      const key = pluginKeyOf(dir, scope, workspacePath);
      detailRequests.delete(`plugin:${key}`);
      setPluginDetailLoading((prev) => ({ ...prev, [key]: false }));
      setPluginDetails((prev) => {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      });
      invalidateSkillDetailCache({ pluginDir: dir });
      opts.toast("Plugin uninstalled", "ok");
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not uninstall plugin", "err");
      return false;
    }
  }

  async function savePluginVariables(params: {
    dir: string;
    scope: PluginScope;
    workspacePath?: string;
    serverName?: string;
    mcpServerId?: string;
    variables: Record<string, string | null>;
    enableAfter?: boolean;
  }): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{
      ok: boolean;
      enabled?: boolean;
      warning?: string;
      error?: string;
    }>();
    opts.send({
      type: "plugin_set_variables",
      requestId,
      dir: params.dir,
      scope: params.scope,
      ...(params.workspacePath ? { workspacePath: params.workspacePath } : {}),
      ...(params.serverName ? { serverName: params.serverName } : {}),
      variables: params.variables,
      ...(params.enableAfter ? { enableAfter: true } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not save variables", "err");
        return false;
      }
      if (params.enableAfter) {
        if (res.enabled === false) {
          opts.toast(
            res.warning || "Variables saved, but the plugin could not be enabled yet",
            "err",
          );
        } else if (res.warning) {
          opts.toast(res.warning, "ok");
        } else {
          opts.toast("Variables saved and plugin enabled", "ok");
        }
      } else {
        opts.toast(res.warning || "Variables saved", "ok");
      }
      void fetchPluginDetail(params.dir, params.scope, params.workspacePath, true);
      const refreshMcpIds = new Set<string>();
      if (params.mcpServerId) refreshMcpIds.add(params.mcpServerId);
      const cachedMcps = untrack(mcpDetails);
      for (const [id, detail] of Object.entries(cachedMcps)) {
        if (
          detail.pluginDir === params.dir &&
          (!params.workspacePath || detail.workspacePath === params.workspacePath)
        ) {
          refreshMcpIds.add(id);
        }
      }
      for (const id of refreshMcpIds) {
        void fetchMcpServerDetail(id, true);
      }
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not save variables", "err");
      return false;
    }
  }

  async function saveMcpVariables(params: {
    serverId: string;
    variables: Record<string, string | null>;
  }): Promise<boolean> {
    if (!requireOnline()) return false;
    const values: Record<string, string | null> = {};
    const unset: string[] = [];
    for (const [k, v] of Object.entries(params.variables)) {
      if (v === null || v === "") {
        values[k] = null;
        unset.push(k);
      } else {
        values[k] = v;
      }
    }
    const { requestId, promise } = startRpc<{ ok: boolean; serverId?: string; error?: string }>();
    opts.send({
      type: "mcp_set_variables",
      requestId,
      serverId: params.serverId,
      values,
      ...(unset.length > 0 ? { unset } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not save variables", "err");
        return false;
      }
      opts.toast("Variables saved", "ok");
      void fetchMcpServerDetail(res.serverId || params.serverId, true);
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not save variables", "err");
      return false;
    }
  }

  async function validatePlugin(
    dir: string,
    scope: PluginScope,
    workspacePath?: string,
  ): Promise<{ ok: boolean; findings: ValidationFinding[] }> {
    if (!requireOnline()) return { ok: false, findings: [] };
    const { requestId, promise } = startRpc<{ ok: boolean; findings: ValidationFinding[]; error?: string }>();
    opts.send({
      type: "plugin_validate",
      requestId,
      dir,
      scope,
      ...(workspacePath ? { workspacePath } : {}),
    });
    try {
      const res = await promise;
      void fetchPluginDetail(dir, scope, workspacePath, true);
      if (res.ok && res.findings.length === 0) {
        opts.toast("Plugin validated with no issues", "ok");
      }
      return { ok: res.ok, findings: res.findings };
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Validation failed", "err");
      return { ok: false, findings: [] };
    }
  }

  async function refreshPlugins(workspacePath?: string): Promise<void> {
    if (!requireOnline()) return;
    setRefreshingAll(true);
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "plugin_refresh",
      requestId,
      ...(workspacePath ? { workspacePath } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) opts.toast(res.error || "Could not refresh plugins", "err");
      else opts.toast("Plugins refreshed", "ok");
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not refresh plugins", "err");
    } finally {
      setRefreshingAll(false);
    }
  }

  async function setWorkspaceTrust(params: {
    projectId?: string;
    path?: string;
    trusted: boolean;
  }): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "set_workspace_trust",
      requestId,
      ...(params.projectId ? { projectId: params.projectId } : {}),
      ...(params.path ? { path: params.path } : {}),
      trusted: params.trusted,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not update workspace trust", "err");
        return false;
      }
      toastCoalesced(
        `workspace-trust:${params.projectId || params.path || "default"}`,
        params.trusted
          ? "Workspace trusted — workspace servers and plugins enabled"
          : "Workspace trust revoked",
        "ok",
      );
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not update workspace trust", "err");
      return false;
    }
  }

  async function setMcpEnabled(serverId: string, enabled: boolean): Promise<boolean> {
    if (!requireOnline()) return false;
    clearToggleTimer(`mcp:${serverId}`);
    setPendingMcpToggles((prev) => ({ ...prev, [serverId]: enabled }));
    pendingToggleTimers.set(
      `mcp:${serverId}`,
      setTimeout(() => {
        clearPendingMcpToggle(serverId);
      }, PENDING_TOGGLE_TIMEOUT_MS),
    );
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_set_enabled",
      requestId,
      serverId,
      enabled,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        clearPendingMcpToggle(serverId);
        opts.toast(res.error || "Could not update MCP server state", "err");
        return false;
      }
      if (mcpDetails()[serverId]) void fetchMcpServerDetail(serverId, true);
      return true;
    } catch (err) {
      clearPendingMcpToggle(serverId);
      opts.toast(err instanceof Error ? err.message : "Could not update MCP server state", "err");
      return false;
    }
  }

  async function upsertMcpServer(params: {
    scope: "global" | "workspace";
    workspacePath?: string;
    serverName: string;
    config: Record<string, unknown>;
    secrets?: Record<string, string | null>;
    unsetSecrets?: string[];
  }): Promise<{ ok: boolean; serverId?: string; error?: string }> {
    if (!requireOnline()) return { ok: false, error: "Host is offline" };
    const { requestId, promise } = startRpc<{ ok: boolean; serverId?: string; error?: string }>();
    opts.send({
      type: "mcp_upsert_server",
      requestId,
      scope: params.scope,
      ...(params.workspacePath ? { workspacePath: params.workspacePath } : {}),
      serverName: params.serverName,
      config: params.config,
      ...(params.secrets && Object.keys(params.secrets).length > 0 ? { secrets: params.secrets } : {}),
      ...(params.unsetSecrets && params.unsetSecrets.length > 0 ? { unsetSecrets: params.unsetSecrets } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not save MCP server", "err");
        return { ok: false, error: res.error };
      }
      const resolvedId = res.serverId || params.serverName;
      if (resolvedId) {
        void fetchMcpServerDetail(resolvedId, true);
      }
      opts.toast(`Saved MCP server ${params.serverName}`, "ok");
      return { ok: true, serverId: res.serverId };
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Could not save MCP server";
      opts.toast(msg, "err");
      return { ok: false, error: msg };
    }
  }

  async function removeMcpServer(params: {
    scope: "global" | "workspace";
    workspacePath?: string;
    serverName: string;
    serverId?: string;
  }): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_remove_server",
      requestId,
      scope: params.scope,
      ...(params.workspacePath ? { workspacePath: params.workspacePath } : {}),
      serverName: params.serverName,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not remove MCP server", "err");
        return false;
      }
      if (params.serverId) {
        detailRequests.delete(`mcp:${params.serverId}`);
        setMcpDetailLoading((prev) => ({ ...prev, [params.serverId!]: false }));
        setMcpDetails((prev) => {
          if (!(params.serverId! in prev)) return prev;
          const next = { ...prev };
          delete next[params.serverId!];
          return next;
        });
      }
      opts.toast(`Removed MCP server ${params.serverName}`, "ok");
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not remove MCP server", "err");
      return false;
    }
  }

  async function updateMcpToolPolicy(params: {
    serverId: string;
    enabledTools?: string[];
    clearEnabledTools?: boolean;
    disabledTools?: string[];
    tools?: Record<string, { eager?: boolean; background?: "off" | "always" }>;
  }): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_update_tool_policy",
      requestId,
      serverId: params.serverId,
      ...(params.enabledTools !== undefined ? { enabledTools: params.enabledTools } : {}),
      ...(params.clearEnabledTools ? { clearEnabledTools: true } : {}),
      ...(params.disabledTools !== undefined ? { disabledTools: params.disabledTools } : {}),
      ...(params.tools !== undefined ? { tools: params.tools } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not update tool settings", "err");
        return false;
      }
      // Keep tool controls busy until the updated policy is available.
      await fetchMcpServerDetail(params.serverId, true);
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not update tool settings", "err");
      return false;
    }
  }

  async function refreshMcpServer(serverId?: string): Promise<void> {
    if (!requireOnline()) return;
    if (serverId) {
      setRefreshingServers((prev) => ({ ...prev, [serverId]: true }));
    } else {
      setRefreshingAll(true);
    }
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_refresh_server",
      requestId,
      ...(serverId ? { serverId } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not refresh MCP server", "err");
      } else {
        if (serverId && mcpDetails()[serverId]) void fetchMcpServerDetail(serverId, true);
        opts.toast(serverId ? "MCP server restarted" : "MCP servers refreshed", "ok");
      }
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not refresh MCP server", "err");
    } finally {
      if (serverId) {
        setRefreshingServers((prev) => ({ ...prev, [serverId]: false }));
      } else {
        setRefreshingAll(false);
      }
    }
  }

  function clearOAuthState() {
    const cur = untrack(oauthPending);
    if (cur?.state) {
      try {
        sessionStorage.removeItem(`${OAUTH_STORAGE_PREFIX}${cur.state}`);
      } catch {}
    }
    try {
      if (oauthPopupRef && !oauthPopupRef.closed) oauthPopupRef.close();
    } catch {}
    oauthPopupRef = null;
    setOauthPending(null);
  }

  async function startMcpOAuth(serverId: string): Promise<void> {
    if (!requireOnline()) return;
    clearOAuthState();
    setOauthPending({
      serverId,
      state: "",
      authorizeUrl: "",
      popupBlocked: false,
      phase: "starting",
    });
    const { requestId, promise } = startRpc<{
      authorizeUrl?: string;
      state?: string;
      error?: string;
    }>();
    // Never pass redirectUri from the browser: the daemon derives it from GatewayURL.
    opts.send({
      type: "mcp_oauth_start",
      requestId,
      serverId,
    });
    try {
      const res = await promise;
      if (res.error || !res.authorizeUrl || !res.state) {
        setOauthPending(null);
        opts.toast(res.error || "Could not start OAuth sign-in", "err");
        return;
      }
      if (!isValidOAuthAuthorizeUrl(res.authorizeUrl)) {
        setOauthPending(null);
        opts.toast("Blocked invalid OAuth authorization URL", "err");
        return;
      }
      const hostId = opts.getHostId();
      try {
        sessionStorage.setItem(
          `${OAUTH_STORAGE_PREFIX}${res.state}`,
          JSON.stringify({ state: res.state, hostId, serverId, createdAt: Date.now() }),
        );
      } catch {}
      let popup: Window | null = null;
      try {
        popup = window.open(
          res.authorizeUrl,
          "indirect-mcp-oauth",
          "width=560,height=720,popup=yes",
        );
      } catch {
        popup = null;
      }
      oauthPopupRef = popup;
      setOauthPending({
        serverId,
        state: res.state,
        authorizeUrl: res.authorizeUrl,
        popupBlocked: !popup,
        phase: "waiting",
      });
    } catch (err) {
      setOauthPending(null);
      opts.toast(err instanceof Error ? err.message : "Could not start OAuth sign-in", "err");
    }
  }

  async function completeMcpOAuthCallback(payload: {
    state?: string;
    code?: string;
    error?: string;
    errorDescription?: string;
  }): Promise<void> {
    const state = typeof payload.state === "string" ? payload.state.trim() : "";
    if (!state) return;
    let storedRaw: string | null = null;
    try {
      storedRaw = sessionStorage.getItem(`${OAUTH_STORAGE_PREFIX}${state}`);
    } catch {}
    if (!storedRaw) return;
    let stored: { state?: string; hostId?: string; serverId?: string } | null;
    try {
      stored = JSON.parse(storedRaw);
    } catch {
      return;
    }
    if (!stored || stored.state !== state || !stored.serverId) return;
    if (stored.hostId && stored.hostId !== opts.getHostId()) return;
    // Consume single-use state immediately (CSRF defense).
    try {
      sessionStorage.removeItem(`${OAUTH_STORAGE_PREFIX}${state}`);
    } catch {}

    const serverId = stored.serverId;
    if (payload.error) {
      clearOAuthState();
      opts.toast(
        payload.errorDescription
          ? `Sign-in cancelled: ${payload.errorDescription}`
          : `Sign-in failed: ${payload.error}`,
        "err",
      );
      return;
    }

    setOauthPending((prev) =>
      prev && prev.serverId === serverId ? { ...prev, phase: "completing" } : prev,
    );
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_oauth_complete",
      requestId,
      serverId,
      state,
      ...(typeof payload.code === "string" ? { code: payload.code } : {}),
    });
    try {
      const res = await promise;
      clearOAuthState();
      if (!res.ok) {
        opts.toast(res.error || "Could not finish OAuth sign-in", "err");
      } else {
        opts.toast("Connected MCP server", "ok");
        void fetchMcpServerDetail(serverId, true);
      }
    } catch (err) {
      clearOAuthState();
      opts.toast(err instanceof Error ? err.message : "Could not finish OAuth sign-in", "err");
    }
  }

  async function signOutMcpOAuth(serverId: string): Promise<boolean> {
    if (!requireOnline()) return false;
    const { requestId, promise } = startRpc<{ ok: boolean; error?: string }>();
    opts.send({
      type: "mcp_oauth_signout",
      requestId,
      serverId,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not sign out", "err");
        return false;
      }
      opts.toast("Signed out of MCP server", "ok");
      void fetchMcpServerDetail(serverId, true);
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not sign out", "err");
      return false;
    }
  }

  // Listen for OAuth callbacks over BroadcastChannel + same-origin postMessage fallback.
  if (typeof window !== "undefined") {
    let channel: BroadcastChannel | null = null;
    try {
      if (typeof BroadcastChannel !== "undefined") {
        channel = new BroadcastChannel(OAUTH_CHANNEL);
        channel.onmessage = (event: MessageEvent) => {
          const data = event.data;
          if (!data || typeof data !== "object" || data.type !== "mcp_oauth_callback") return;
          void completeMcpOAuthCallback({
            state: typeof data.state === "string" ? data.state : undefined,
            code: typeof data.code === "string" ? data.code : undefined,
            error: typeof data.error === "string" ? data.error : undefined,
            errorDescription:
              typeof data.errorDescription === "string" ? data.errorDescription : undefined,
          });
        };
      }
    } catch {}

    const onWindowMessage = (event: MessageEvent) => {
      if (event.origin !== window.location.origin) return;
      const data = event.data;
      if (!data || typeof data !== "object" || data.type !== "mcp_oauth_callback") return;
      void completeMcpOAuthCallback({
        state: typeof data.state === "string" ? data.state : undefined,
        code: typeof data.code === "string" ? data.code : undefined,
        error: typeof data.error === "string" ? data.error : undefined,
        errorDescription:
          typeof data.errorDescription === "string" ? data.errorDescription : undefined,
      });
    };
    window.addEventListener("message", onWindowMessage);
    onCleanup(() => {
      window.removeEventListener("message", onWindowMessage);
      try {
        channel?.close();
      } catch {}
    });
  }

  // Isolated folder browser for Local Plugin installation
  function browsePluginFolders(path: string) {
    if (!opts.isOpen() || !opts.isHostOnline()) {
      setPluginFolderError("Host is offline. Reconnect to browse folders.");
      return;
    }
    const reqId = crypto.randomUUID();
    activeFolderReqId = reqId;
    setPluginFolderLoading(true);
    setPluginFolderError("");
    opts.send({ type: "browse_folders", path, requestId: reqId });
  }

  function openPluginFolderBrowser(initialPath: string, onPick: (path: string) => void) {
    onFolderPicked = onPick;
    setShowPluginFolderModal(true);
    browsePluginFolders(initialPath || "");
  }

  function closePluginFolderBrowser() {
    activeFolderReqId = "";
    onFolderPicked = null;
    setShowPluginFolderModal(false);
    setPluginFolderLoading(false);
    setPluginFolderError("");
  }

  function confirmPluginFolderPick(path: string) {
    const cb = onFolderPicked;
    closePluginFolderBrowser();
    if (cb && path.trim()) cb(path.trim());
  }

  async function fetchSkillDetail(
    params: { name?: string; stem?: string },
    force = false,
  ): Promise<SkillDetail | null> {
    const key = skillDetailKey(params);
    if (!key) return null;
    if (!force && skillDetails()[key]) return skillDetails()[key]!;
    if (!opts.isOpen() || !opts.isHostOnline()) return force ? null : (skillDetails()[key] ?? null);

    setSkillDetailLoading((prev) => ({ ...prev, [key]: true }));
    setSkillDetailErrors((prev) => {
      if (!(key in prev)) return prev;
      const next = { ...prev };
      delete next[key];
      return next;
    });
    const { requestId, promise } = startRpc<SkillDetail | null>();
    const requestKey = `skill:${key}`;
    const current = trackDetail(requestKey, requestId);
    opts.send({
      type: "get_skill_detail",
      requestId,
      ...(params.name ? { name: params.name } : {}),
      ...(params.stem ? { stem: params.stem } : {}),
    });
    try {
      const detail = await promise;
      if (!current()) return null;
      if (detail) {
        setSkillDetails((prev) => {
          const next = { ...prev, [key]: detail };
          if (detail.name && !detail.loadError) next[`name:${detail.name}`] = detail;
          // A plugin module's local stem can also belong to a standalone file.
          if (detail.stem && detail.source !== "plugin") next[`stem:${detail.stem}`] = detail;
          return next;
        });
      }
      return detail;
    } catch (err) {
      if (!current()) return null;
      const msg = err instanceof Error ? err.message : "Could not load skill details";
      setSkillDetailErrors((prev) => ({ ...prev, [key]: msg }));
      return null;
    } finally {
      if (current()) {
        detailRequests.delete(requestKey);
        setSkillDetailLoading((prev) => ({ ...prev, [key]: false }));
      }
    }
  }

  function invalidateSkillDetailCache(params: { name?: string; stem?: string; pluginDir?: string }) {
    for (const key of Object.keys(untrack(skillDetailLoading))) {
      const match = key === `name:${params.name ?? ""}` || key === `stem:${params.stem ?? ""}`;
      const plugin = params.pluginDir && skillsGetter()[key.slice(5)]?.pluginDir === params.pluginDir;
      if ((match || plugin) && detailRequests.delete(`skill:${key}`)) {
        setSkillDetailLoading((prev) => ({ ...prev, [key]: false }));
      }
    }
    setSkillDetails((prev) => {
      const next = { ...prev };
      let changed = false;
      for (const [k, d] of Object.entries(prev)) {
        const hitName = Boolean(params.name && (k === `name:${params.name}` || d.name === params.name));
        const hitStem = Boolean(d.source !== "plugin" && params.stem && (k === `stem:${params.stem}` || d.stem === params.stem));
        const hitPlugin = Boolean(params.pluginDir && d.pluginDir === params.pluginDir);
        if (hitName || hitStem || hitPlugin) {
          delete next[k];
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }

  function hasCachedSkillDetail(params: { name?: string; stem?: string }): boolean {
    const cached = untrack(skillDetails);
    if (params.name && cached[`name:${params.name}`]) return true;
    if (params.stem && cached[`stem:${params.stem}`]) return true;
    for (const d of Object.values(cached)) {
      if (params.name && d.name === params.name) return true;
      if (params.stem && d.source !== "plugin" && d.stem === params.stem) return true;
    }
    return false;
  }

  function refreshCachedPluginSkillDetails(pluginDir: string) {
    const cached = untrack(skillDetails);
    const seen = new Set<string>();
    for (const d of Object.values(cached)) {
      if (d.pluginDir !== pluginDir) continue;
      const req = d.name ? { name: d.name } : d.stem ? { stem: d.stem } : null;
      const key = req ? skillDetailKey(req) : "";
      if (!req || !key || seen.has(key)) continue;
      seen.add(key);
      void fetchSkillDetail(req, true);
    }
  }

  async function validateSkill(params: {
    stem: string;
    source: string;
    previousStem?: string;
  }): Promise<SkillValidationResult> {
    if (!requireOnline()) {
      return { ok: false, stem: params.stem, errors: ["Host is offline"], warnings: [] };
    }
    const { requestId, promise } = startRpc<SkillValidationResult>();
    opts.send({
      type: "skill_validate",
      requestId,
      stem: params.stem,
      source: params.source,
      ...(params.previousStem ? { previousStem: params.previousStem } : {}),
    });
    try {
      return await promise;
    } catch (err) {
      return {
        ok: false,
        stem: params.stem,
        errors: [err instanceof Error ? err.message : "Skill validation failed"],
        warnings: [],
      };
    }
  }

  async function upsertSkill(params: {
    stem: string;
    source: string;
    createOnly?: boolean;
    previousStem?: string;
    enabled?: boolean;
  }): Promise<SkillActionOutcome> {
    if (!requireOnline()) {
      return { ok: false, error: "Host is offline" };
    }
    const { requestId, promise } = startRpc<SkillActionOutcome>();
    opts.send({
      type: "skill_upsert",
      requestId,
      stem: params.stem,
      source: params.source,
      ...(params.createOnly ? { createOnly: true } : {}),
      ...(params.previousStem ? { previousStem: params.previousStem } : {}),
      ...(typeof params.enabled === "boolean" ? { enabled: params.enabled } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        const msg = res.error || res.errors?.[0] || "Could not save skill";
        opts.toast(msg, "err");
        return res;
      }
      const hadCached = hasCachedSkillDetail({ name: res.name, stem: params.stem });
      if (params.previousStem && params.previousStem !== params.stem) {
        invalidateSkillDetailCache({ stem: params.previousStem });
      }
      if (hadCached) {
        void fetchSkillDetail(
          { ...(res.name ? { name: res.name } : {}), stem: params.stem },
          true,
        );
      } else {
        invalidateSkillDetailCache({ name: res.name, stem: params.stem });
      }
      opts.toast(
        params.createOnly ? `Created skill ${res.name || params.stem}` : `Saved skill ${res.name || params.stem}`,
        "ok",
      );
      void opts.refreshConfig?.();
      return res;
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Could not save skill";
      opts.toast(msg, "err");
      return { ok: false, error: msg };
    }
  }

  async function deleteSkill(params: { name?: string; stem?: string }): Promise<boolean> {
    if (!requireOnline()) return false;
    const skill = params.name ? skillsGetter()[params.name] : undefined;
    if (skill && (skill.source === "builtin" || skill.source === "plugin" || skill.deletable === false)) return false;
    const { requestId, promise } = startRpc<SkillActionOutcome>();
    opts.send({
      type: "skill_delete",
      requestId,
      ...(params.name ? { name: params.name } : {}),
      ...(params.stem ? { stem: params.stem } : {}),
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not delete skill", "err");
        return false;
      }
      invalidateSkillDetailCache({ name: params.name ?? res.name, stem: params.stem ?? res.stem });
      opts.toast(`Deleted skill ${params.name || params.stem || ""}`.trim(), "ok");
      void opts.refreshConfig?.();
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not delete skill", "err");
      return false;
    }
  }

  async function setSkillEnabled(name: string, enabled: boolean): Promise<boolean> {
    if (!requireOnline()) return false;
    const skill = skillsGetter()[name];
    if (skill?.source === "builtin" || skill?.canDisable === false || skill?.scope === "workspace") return false;
    if (isSkillToggling(name) || (skill?.pluginDir && isPluginSkillsBusy(skill.pluginDir))) return false;
    clearToggleTimer(`skill:${name}`);
    setPendingSkillToggles((prev) => ({ ...prev, [name]: enabled }));
    pendingToggleTimers.set(
      `skill:${name}`,
      setTimeout(() => {
        clearPendingSkillToggle(name);
      }, PENDING_TOGGLE_TIMEOUT_MS),
    );
    const { requestId, promise } = startRpc<SkillActionOutcome>();
    opts.send({
      type: "skill_set_enabled",
      requestId,
      name,
      enabled,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        clearPendingSkillToggle(name);
        opts.toast(res.error || "Could not update skill state", "err");
        return false;
      }
      if (hasCachedSkillDetail({ name })) {
        void fetchSkillDetail({ name }, true);
      } else {
        invalidateSkillDetailCache({ name });
      }
      void opts.refreshConfig?.();
      // Keep any open parent plugin detail in sync with the skill toggle.
      const sk = skillsGetter()[name];
      if (sk?.pluginDir) {
        const match = opts.plugins().find(
          (pl) => pl.dir === sk.pluginDir && (pl.workspacePath ?? "") === (sk.workspacePath ?? ""),
        );
        if (match) {
          const pk = pluginKeyOf(match.dir, match.scope, match.workspacePath);
          if (untrack(pluginDetails)[pk]) {
            void fetchPluginDetail(match.dir, match.scope, match.workspacePath, true);
          }
        }
      }
      return true;
    } catch (err) {
      clearPendingSkillToggle(name);
      opts.toast(err instanceof Error ? err.message : "Could not update skill state", "err");
      return false;
    }
  }

  async function setPluginSkillsEnabledAll(pluginDir: string, enabled: boolean): Promise<boolean> {
    if (!requireOnline()) return false;
    if (isPluginSkillsBusy(pluginDir)) return false;
    if (Object.values(skillsGetter()).some((sk) => sk.pluginDir === pluginDir && isSkillToggling(sk.name))) return false;
    setPluginSkillsBusy((prev) => ({ ...prev, [pluginDir]: true }));
    const { requestId, promise } = startRpc<SkillActionOutcome>();
    opts.send({
      type: "skill_set_plugin_enabled_all",
      requestId,
      pluginDir,
      enabled,
    });
    try {
      const res = await promise;
      if (!res.ok) {
        opts.toast(res.error || "Could not update plugin skills", "err");
        return false;
      }
      void opts.refreshConfig?.();
      const cachedPlugins = untrack(pluginDetails);
      for (const detail of Object.values(cachedPlugins)) {
        if (detail.dir === pluginDir) {
          void fetchPluginDetail(detail.dir, detail.scope, detail.workspacePath, true);
        }
      }
      refreshCachedPluginSkillDetails(pluginDir);
      return true;
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not update plugin skills", "err");
      return false;
    } finally {
      setPluginSkillsBusy((prev) => {
        if (!(pluginDir in prev)) return prev;
        const next = { ...prev };
        delete next[pluginDir];
        return next;
      });
    }
  }

  async function refreshSkills(): Promise<void> {
    if (!requireOnline()) return;
    setRefreshingAll(true);
    try {
      await opts.refreshConfig?.();
    } catch (err) {
      opts.toast(err instanceof Error ? err.message : "Could not refresh skills", "err");
    } finally {
      setRefreshingAll(false);
    }
  }

  function applySecretsVaultPayload(payload: SecretsVaultPayload) {
    const unlocked = payload.configured && !payload.locked;
    batch(() => {
      setSecretsVaultConfigured(payload.configured);
      setSecretsVaultLocked(payload.configured ? payload.locked : false);
      setSecrets(unlocked ? payload.secrets : []);
      setSecretsLoaded(true);
      setSecretsError("");
      setSecretsLoading(false);
      setSecretsSaving(false);
    });
  }

  function parseSecretsVaultPayload(raw: {
    configured?: boolean;
    locked?: boolean;
    secrets?: unknown;
  }): SecretsVaultPayload {
    const hasSecretsArray = Array.isArray(raw.secrets);
    const list = hasSecretsArray ? normalizeSecretsList(raw.secrets) : untrack(secrets);
    const configured =
      typeof raw.configured === "boolean" ? raw.configured : hasSecretsArray && list.length > 0;
    const locked = typeof raw.locked === "boolean" ? raw.locked : false;
    return {
      configured,
      locked: configured ? locked : false,
      secrets: configured && !locked ? list : [],
    };
  }

  async function ensureSecretsTransport(hostId: string): Promise<SecretsTransportSession | null> {
    if (!supportsSealedSecretsTransport() || secretsSealedUnsupportedHost === hostId) {
      return null;
    }
    if (secretsTransport && secretsTransport.hostId === hostId) {
      return secretsTransport;
    }
    if (secretsTransportInFlight) {
      const pending = await secretsTransportInFlight;
      if (pending && pending.hostId === hostId) return pending;
    }
    let task: Promise<SecretsTransportSession | null> | null = null;
    task = (async (): Promise<SecretsTransportSession | null> => {
      try {
        const kp = await createEphemeralSecretsKeypair();
        if (opts.getHostId() !== hostId || !opts.isOpen() || !opts.isHostOnline()) return null;
        const { requestId, promise } = startRpc<{ exchangeId: string; daemonPub: string }>(8_000);
        opts.send({
          type: "secrets_key_exchange",
          requestId,
          clientPub: kp.publicKeyBase64,
        });
        const reply = await promise;
        if (opts.getHostId() !== hostId) return null;
        const key = await deriveSecretsTransportKey(kp.privateKey, reply.daemonPub, reply.exchangeId);
        if (opts.getHostId() !== hostId) return null;
        const session: SecretsTransportSession = {
          hostId,
          exchangeId: reply.exchangeId,
          key,
        };
        secretsTransport = session;
        return session;
      } catch (err) {
        const msg = err instanceof Error ? err.message : "";
        // Graceful fallback ONLY if an explicit daemon error reply reports key
        // exchange is unimplemented. NEVER downgrade or latch on timeouts
        // ("did not respond"), bad daemon keys, or WebCrypto errors (fail closed).
        if (
          /^(?:unknown command|unsupported|not implemented)/i.test(msg.trim()) &&
          opts.getHostId() === hostId
        ) {
          secretsSealedUnsupportedHost = hostId;
          return null;
        }
        throw err instanceof Error ? err : new Error(msg || "Encrypted secrets channel failed");
      } finally {
        if (secretsTransportInFlight === task) {
          secretsTransportInFlight = null;
        }
      }
    })();
    secretsTransportInFlight = task;
    return task;
  }

  async function sendSecretsRpc(
    hostId: string,
    op: string,
    body: Record<string, unknown>,
    buildFallbackCmd: (requestId: string) => DaemonCommand,
    onRequestId?: (requestId: string) => void,
    retryOnExpired = true,
  ): Promise<SecretsVaultPayload> {
    const session = await ensureSecretsTransport(hostId);
    if (opts.getHostId() !== hostId || !opts.isOpen() || !opts.isHostOnline()) {
      throw new Error("Host is offline");
    }
    if (session) {
      const { requestId, promise } = startRpc<SecretsVaultPayload>();
      onRequestId?.(requestId);
      sealedRpcSessions.set(requestId, session);
      try {
        const sealed = await sealSecretsPayload(session.key, session.exchangeId, "c2d", {
          op,
          ...body,
        });
        if (opts.getHostId() !== hostId || !opts.isOpen() || !opts.isHostOnline()) {
          sealedRpcSessions.delete(requestId);
          settleRpc(requestId, null, "Host is offline");
          throw new Error("Host is offline");
        }
        opts.send({
          type: "secrets_sealed",
          requestId,
          exchangeId: session.exchangeId,
          nonce: sealed.nonce,
          ciphertext: sealed.ciphertext,
        });
        return await promise;
      } catch (err) {
        sealedRpcSessions.delete(requestId);
        if (
          retryOnExpired &&
          err instanceof SecretsTransportError &&
          err.code === "secrets_exchange_expired" &&
          opts.getHostId() === hostId
        ) {
          clearSecretsTransport();
          return sendSecretsRpc(hostId, op, body, buildFallbackCmd, onRequestId, false);
        }
        throw err;
      }
    }
    const { requestId, promise } = startRpc<SecretsVaultPayload>();
    onRequestId?.(requestId);
    opts.send(buildFallbackCmd(requestId));
    return await promise;
  }

  async function fetchSecrets(fetchOpts?: { silent?: boolean }): Promise<SecretsVaultPayload | null> {
    if (!opts.isOpen() || !opts.isHostOnline()) {
      if (!fetchOpts?.silent) {
        const msg = "Reconnect the host to load secrets";
        setSecretsError(msg);
        opts.toast(msg, "err");
      }
      return null;
    }
    const hostId = opts.getHostId();
    const fetchToken = crypto.randomUUID();
    activeSecretsFetchReqId = fetchToken;
    setSecretsLoading(true);
    setSecretsError("");
    try {
      const payload = await sendSecretsRpc(
        hostId,
        "get_secrets",
        {},
        (requestId) => ({ type: "get_secrets", requestId }),
      );
      if (activeSecretsFetchReqId !== fetchToken || opts.getHostId() !== hostId) return payload;
      applySecretsVaultPayload(payload);
      return payload;
    } catch (err) {
      if (activeSecretsFetchReqId !== fetchToken || opts.getHostId() !== hostId) return null;
      const msg = err instanceof Error ? err.message : "Could not load secrets";
      batch(() => {
        setSecretsError(msg);
        setSecretsLoading(false);
      });
      if (!fetchOpts?.silent) opts.toast(msg, "err");
      return null;
    }
  }

  async function runSecretsMutation(
    op: string,
    body: Record<string, unknown>,
    buildCmd: (requestId: string) => DaemonCommand,
    successMessage: string,
    fallbackErr: string,
    toastOnError = true,
    clearTransportAfter = false,
  ): Promise<{ ok: boolean; secrets?: SecretEntry[]; error?: string }> {
    if (!requireOnline()) {
      return { ok: false, error: "Host is offline" };
    }
    const hostId = opts.getHostId();
    setSecretsSaving(true);
    setSecretsError("");
    try {
      const payload = await sendSecretsRpc(hostId, op, body, buildCmd);
      if (opts.getHostId() !== hostId) return { ok: true, secrets: payload.secrets };
      activeSecretsFetchReqId = "";
      if (clearTransportAfter) {
        clearSecretsTransport();
      }
      applySecretsVaultPayload(payload);
      opts.toast(successMessage, "ok");
      void opts.refreshConfig?.();
      return { ok: true, secrets: payload.secrets };
    } catch (err) {
      const msg = err instanceof Error ? err.message : fallbackErr;
      if (opts.getHostId() === hostId) {
        batch(() => {
          setSecretsError(msg);
          setSecretsSaving(false);
        });
      }
      if (toastOnError) opts.toast(msg, "err");
      return { ok: false, error: msg };
    }
  }

  async function setupSecretsVault(password: string): Promise<{ ok: boolean; error?: string }> {
    return runSecretsMutation(
      "secrets_setup",
      { password },
      (requestId) => ({ type: "secrets_setup", requestId, password }),
      "Encrypted vault created",
      "Could not create secrets vault",
      false,
    );
  }

  async function unlockSecretsVault(
    password: string,
  ): Promise<{ ok: boolean; secrets?: SecretEntry[]; error?: string }> {
    return runSecretsMutation(
      "secrets_unlock",
      { password },
      (requestId) => ({ type: "secrets_unlock", requestId, password }),
      "Secrets vault unlocked",
      "Could not unlock secrets vault",
      false,
    );
  }

  async function lockSecretsVault(): Promise<{ ok: boolean; error?: string }> {
    return runSecretsMutation(
      "secrets_lock",
      {},
      (requestId) => ({ type: "secrets_lock", requestId }),
      "Secrets vault locked",
      "Could not lock secrets vault",
      true,
      true,
    );
  }

  async function changeSecretsPassword(
    currentPassword: string,
    newPassword: string,
  ): Promise<{ ok: boolean; error?: string }> {
    return runSecretsMutation(
      "secrets_change_password",
      { currentPassword, newPassword },
      (requestId) => ({
        type: "secrets_change_password",
        requestId,
        currentPassword,
        newPassword,
      }),
      "Vault password updated",
      "Could not update vault password",
      false,
    );
  }

  async function recoverSecretsVault(
    recoveryKey: string,
    newPassword: string,
  ): Promise<{ ok: boolean; secrets?: SecretEntry[]; error?: string }> {
    return runSecretsMutation(
      "secrets_recover",
      { recoveryKey, newPassword },
      (requestId) => ({
        type: "secrets_recover",
        requestId,
        recoveryKey,
        newPassword,
      }),
      "Vault recovered and unlocked",
      "Could not recover secrets vault",
      false,
    );
  }

  async function resetSecretsVault(): Promise<{ ok: boolean; error?: string }> {
    return runSecretsMutation(
      "secrets_reset",
      {},
      (requestId) => ({ type: "secrets_reset", requestId }),
      "Secrets vault reset",
      "Could not reset secrets vault",
      true,
      true,
    );
  }

  async function saveSecrets(
    nextSecrets: SecretEntry[],
    successMessage?: string,
  ): Promise<{ ok: boolean; secrets?: SecretEntry[]; error?: string }> {
    const cleanSecrets = nextSecrets.map((s) => ({
      name: s.name,
      value: s.value,
      ask: Boolean(s.ask),
    }));
    return runSecretsMutation(
      "set_secrets",
      { secrets: cleanSecrets },
      (requestId) => ({
        type: "set_secrets",
        requestId,
        secrets: cleanSecrets,
      }),
      successMessage || "Secrets saved",
      "Could not save secrets",
      true,
    );
  }

  async function refreshSecrets(): Promise<void> {
    if (!requireOnline()) return;
    setRefreshingAll(true);
    try {
      await fetchSecrets();
    } finally {
      setRefreshingAll(false);
    }
  }

  function requestAddSecret(): void {
    setSecretAddTrigger((n) => n + 1);
  }

  function handleMessage(msg: DaemonMessage): boolean {
    if (msg.hostId && msg.hostId !== opts.getHostId()) return false;
    switch (msg.type) {
      case "plugin_install_result": {
        const outcome: PluginInstallOutcome = {
          ok: Boolean(msg.ok),
          ...(typeof msg.dir === "string" ? { dir: msg.dir } : {}),
          ...(msg.plugin ? { plugin: msg.plugin as PluginSummary } : {}),
          findings: normalizeFindings(msg.findings),
          ...(typeof msg.error === "string" && msg.error ? { error: msg.error } : {}),
        };
        return settleRpc(msg.requestId, outcome);
      }
      case "plugin_action_result": {
        return settleRpc(msg.requestId, {
          ok: Boolean(msg.ok),
          dir: msg.dir,
          action: msg.action,
          enabled: msg.enabled,
          warning: msg.warning,
          findings: normalizeFindings(msg.findings),
          error: msg.error,
        });
      }
      case "plugin_validation_result": {
        return settleRpc(msg.requestId, {
          ok: Boolean(msg.ok),
          findings: normalizeFindings(msg.findings),
          error: msg.error,
        });
      }
      case "plugin_detail": {
        if (msg.error) {
          return settleRpc(msg.requestId, null, msg.error);
        }
        const detail = normalizePluginDetail(msg.detail);
        return settleRpc(msg.requestId, detail, detail ? undefined : "Plugin details unavailable");
      }
      case "plugin_logo_data": {
        const reqId = msg.requestId;
        if (!reqId || !logoReqMap.has(reqId)) return false;
        const key = logoReqMap.get(reqId)!;
        logoReqMap.delete(reqId);
        logoInFlight.delete(key);
        const mime = String(msg.mediaType || "").trim().toLowerCase();
        const data = typeof msg.data === "string" ? msg.data.trim() : "";
        if (!msg.error && data && ALLOWED_LOGO_MIMES.has(mime)) {
          logoFailed.delete(key);
          setLogoDataUrls((prev) => ({
            ...prev,
            [key]: `data:${mime};base64,${data}`,
          }));
        } else {
          logoFailed.add(key);
        }
        return true;
      }
      case "workspace_trust_updated": {
        return settleRpc(msg.requestId, {
          ok: Boolean(msg.ok),
          projectId: msg.projectId,
          path: msg.path,
          trusted: msg.trusted,
          trustState: msg.trustState,
          error: msg.error,
        });
      }
      case "mcp_action_result": {
        return settleRpc(msg.requestId, {
          ok: Boolean(msg.ok),
          serverId: msg.serverId,
          action: msg.action,
          error: msg.error,
        });
      }
      case "mcp_server_detail": {
        if (msg.error) {
          return settleRpc(msg.requestId, null, msg.error);
        }
        const detail = normalizeMcpServerDetail(msg.detail);
        return settleRpc(
          msg.requestId,
          detail,
          detail ? undefined : "MCP server details unavailable",
        );
      }
      case "mcp_oauth_authorize": {
        return settleRpc(msg.requestId, {
          authorizeUrl: msg.authorizeUrl,
          state: msg.state,
          error: msg.error,
        });
      }
      case "skill_validation_result": {
        const result: SkillValidationResult = {
          ok: Boolean(msg.ok),
          stem: typeof msg.stem === "string" ? msg.stem : "",
          errors: Array.isArray(msg.errors) ? msg.errors.map(String).filter(Boolean) : [],
          warnings: Array.isArray(msg.warnings) ? msg.warnings.map(String).filter(Boolean) : [],
          ...(msg.skill ? { skill: normalizeSkillPreview(msg.skill) } : {}),
        };
        return settleRpc(msg.requestId, result);
      }
      case "skill_action_result": {
        const outcome: SkillActionOutcome = {
          ok: Boolean(msg.ok),
          ...(typeof msg.name === "string" && msg.name ? { name: msg.name } : {}),
          ...(typeof msg.stem === "string" && msg.stem ? { stem: msg.stem } : {}),
          ...(Array.isArray(msg.warnings) ? { warnings: msg.warnings.map(String).filter(Boolean) } : {}),
          ...(typeof msg.error === "string" && msg.error ? { error: msg.error } : {}),
          ...(Array.isArray(msg.errors) ? { errors: msg.errors.map(String).filter(Boolean) } : {}),
        };
        return settleRpc(msg.requestId, outcome);
      }
      case "skill_detail": {
        if (msg.error) {
          return settleRpc(msg.requestId, null, msg.error);
        }
        const detail = normalizeSkillDetail(msg.detail);
        return settleRpc(msg.requestId, detail, detail ? undefined : "Skill details unavailable");
      }
      case "secrets_key_exchange_ok": {
        if (msg.error || !msg.exchangeId || !msg.daemonPub) {
          return settleRpc(
            msg.requestId,
            null,
            msg.error || "Secrets key exchange failed",
          );
        }
        return settleRpc(msg.requestId, {
          exchangeId: msg.exchangeId,
          daemonPub: msg.daemonPub,
        });
      }
      case "secrets_sealed_data": {
        const reqId = msg.requestId;
        if (!reqId) return false;
        const session = sealedRpcSessions.get(reqId);
        sealedRpcSessions.delete(reqId);
        if (msg.error) {
          return settleRpc(reqId, null, msg.error);
        }
        if (!session || !msg.nonce || !msg.ciphertext || msg.exchangeId !== session.exchangeId) {
          return settleRpc(
            reqId,
            null,
            "Secrets transport response could not be verified",
            "secrets_exchange_expired",
          );
        }
        void openSecretsPayload<{
          configured?: boolean;
          locked?: boolean;
          secrets?: SecretEntry[];
          error?: string;
        }>(session.key, session.exchangeId, "d2c", msg.nonce, msg.ciphertext)
          .then((plain) => {
            if (plain?.error) {
              settleRpc(reqId, null, plain.error);
              return;
            }
            settleRpc(reqId, parseSecretsVaultPayload(plain ?? {}));
          })
          .catch(() => {
            clearSecretsTransport();
            settleRpc(
              reqId,
              null,
              "Could not decrypt secrets response",
              "secrets_exchange_expired",
            );
          });
        return true;
      }
      case "secrets_data": {
        if (msg.error) {
          return settleRpc(msg.requestId, null, msg.error);
        }
        const payload = parseSecretsVaultPayload(msg);
        if (settleRpc(msg.requestId, payload)) return true;
        if (!msg.requestId) {
          if (!payload.configured || payload.locked) {
            clearSecretsTransport();
          }
          applySecretsVaultPayload(payload);
          return true;
        }
        return false;
      }
      case "folders": {
        if (!activeFolderReqId || msg.requestId !== activeFolderReqId) return false;
        setPluginFolderLoading(false);
        if (msg.error) {
          setPluginFolderError(msg.error);
          return true;
        }
        setPluginFolderError("");
        setPluginFolderCurrent(String(msg.path || ""));
        setPluginFolderParent(String(msg.parent || ""));
        const entries: HostFolderEntry[] = Array.isArray(msg.folders)
          ? msg.folders
              .filter((f: any) => f && typeof f.path === "string")
              .map((f: any) => ({
                name: String(f.name || f.path),
                path: String(f.path),
              }))
          : [];
        setPluginFolderEntries(entries);
        return true;
      }
      case "error": {
        if (msg.requestId && activeFolderReqId && msg.requestId === activeFolderReqId) {
          setPluginFolderLoading(false);
          setPluginFolderError(msg.message || "Could not browse folders");
          return true;
        }
        if (msg.requestId && logoReqMap.has(msg.requestId)) {
          const key = logoReqMap.get(msg.requestId)!;
          logoReqMap.delete(msg.requestId);
          logoInFlight.delete(key);
          logoFailed.add(key);
          return true;
        }
        if (msg.requestId && pendingRpcs.has(msg.requestId)) {
          sealedRpcSessions.delete(msg.requestId);
          const errText = msg.message || msg.error || "Request failed";
          const isSecretsOffline =
            errText === "Remote host is offline" &&
            typeof msg.replyTo === "string" &&
            SECRETS_RPC_TYPES.has(msg.replyTo);
          return settleRpc(
            msg.requestId,
            null,
            isSecretsOffline
              ? "The host went offline. Reconnect to manage secrets."
              : errText,
            typeof msg.code === "string" ? msg.code : undefined,
          );
        }
        if (typeof msg.replyTo === "string" && SECRETS_RPC_TYPES.has(msg.replyTo)) {
          activeSecretsFetchReqId = "";
          batch(() => {
            setSecretsLoading(false);
            setSecretsSaving(false);
            setSecretsError(
              msg.message === "Remote host is offline"
                ? "The host went offline. Reconnect to manage secrets."
                : msg.message || "Secrets request failed",
            );
          });
          return true;
        }
        return false;
      }
      default:
        return false;
    }
  }

  function onDisconnected() {
    detailRequests.clear();
    for (const entry of pendingRpcs.values()) {
      clearTimeout(entry.timer);
      entry.reject(new Error("Host disconnected"));
    }
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
    clearCoalescedToasts();
    logoInFlight.clear();
    logoReqMap.clear();
    logoFailed.clear();
    const hadFolderReq = Boolean(activeFolderReqId);
    activeFolderReqId = "";
    activeSecretsFetchReqId = "";
    clearSecretsTransport();
    batch(() => {
      setPendingPluginToggles({});
      setPendingMcpToggles({});
      setPendingSkillToggles({});
      setPluginSkillsBusy({});
      setRefreshingAll(false);
      setRefreshingServers({});
      setPluginDetailLoading({});
      setMcpDetailLoading({});
      setSkillDetailLoading({});
      setSecretsLoading(false);
      setSecretsSaving(false);
      setPluginFolderLoading(false);
      if (hadFolderReq && untrack(showPluginFolderModal)) {
        setPluginFolderError("Host disconnected. Reconnect to browse folders.");
      }
    });
  }

  function reset() {
    detailRequests.clear();
    for (const entry of pendingRpcs.values()) {
      clearTimeout(entry.timer);
      entry.reject(new Error("Host changed"));
    }
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
    clearCoalescedToasts();
    logoInFlight.clear();
    logoFailed.clear();
    logoReqMap.clear();
    clearOAuthState();
    closePluginFolderBrowser();
    activeSecretsFetchReqId = "";
    clearSecretsTransport();
    secretsSealedUnsupportedHost = "";
    batch(() => {
      setPendingPluginToggles({});
      setPendingMcpToggles({});
      setPendingSkillToggles({});
      setPluginSkillsBusy({});
      setRefreshingAll(false);
      setRefreshingServers({});
      setPluginDetails({});
      setPluginDetailLoading({});
      setPluginDetailErrors({});
      setMcpDetails({});
      setMcpDetailVersions({});
      setMcpDetailLoading({});
      setMcpDetailErrors({});
      setSkillDetails({});
      setSkillDetailLoading({});
      setSkillDetailErrors({});
      setSecrets([]);
      setSecretsVaultConfigured(false);
      setSecretsVaultLocked(false);
      setSecretsLoaded(false);
      setSecretsLoading(false);
      setSecretsSaving(false);
      setSecretsError("");
      setLogoDataUrls({});
      setShowInstallPluginModal(false);
      setMcpModal(null);
      setEditingSkill(null);
    });
  }

  onCleanup(() => {
    detailRequests.clear();
    for (const entry of pendingRpcs.values()) clearTimeout(entry.timer);
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
    clearCoalescedToasts();
  });

  // --- Attention & summary rollup memos (all getters declared above!) ---
  const secretsConfigured = () =>
    secretsLoaded() ? secretsVaultConfigured() : (opts.secretsConfigured?.() ?? false);
  const secretsLocked = () =>
    secretsConfigured()
      ? secretsLoaded()
        ? secretsVaultLocked()
        : (opts.secretsLocked?.() ?? false)
      : false;
  const secretsCount = () => {
    if (secretsConfigured() && secretsLocked()) return 0;
    return secretsLoaded() ? secrets().length : (opts.secretsCount?.() ?? 0);
  };

  const skillErrorCount = createMemo(() => {
    const fileErrs = skillFileErrorsGetter();
    return fileErrs.length > 0 ? fileErrs.length : skillErrorsGetter().length;
  });

  const errorCount = createMemo(() => {
    let n = 0;
    for (const p of opts.plugins()) {
      if (p.status === "error" || (p.enabled && p.errorCount > 0)) n++;
    }
    for (const m of opts.mcps()) {
      if (m.enabled && m.status === "error") n++;
    }
    n += skillErrorCount();
    return n;
  });

  const warningCount = createMemo(() => {
    const pluginsList = opts.plugins();
    let n = 0;
    for (const p of pluginsList) {
      if (
        p.status === "setup_needed" ||
        p.status === "auth_needed" ||
        p.status === "trust_required" ||
        p.status === "reapproval_required" ||
        p.status === "warning" ||
        (p.enabled && p.warningCount > 0)
      ) {
        n++;
      }
    }
    for (const m of opts.mcps()) {
      if (
        m.status === "auth_needed" ||
        m.status === "setup_needed" ||
        m.status === "trust_required" ||
        m.status === "reapproval_required"
      ) {
        // Avoid double-counting a plugin-owned MCP server when its parent plugin
        // is already counted for the exact same attention state.
        if (m.scope === "plugin" && m.pluginDir) {
          const parent = findParentPlugin(pluginsList, m);
          if (parent && parent.status === m.status) {
            continue;
          }
        }
        n++;
      }
    }
    return n;
  });

  const initializingCount = createMemo(
    () => opts.mcps().filter((m) => m.status === "initializing").length,
  );

  const activeCount = createMemo(() => {
    const enabledPlugins = opts.plugins().filter((p) => p.enabled).length;
    const enabledStandaloneMcps = opts
      .mcps()
      .filter((m) => m.scope !== "plugin" && m.enabled).length;
    return enabledPlugins + enabledStandaloneMcps;
  });

  const attentionTone = createMemo<"danger" | "warning" | "initializing" | "none">(() => {
    if (errorCount() > 0) return "danger";
    if (warningCount() > 0) return "warning";
    if (initializingCount() > 0) return "initializing";
    return "none";
  });

  const attentionLabel = createMemo(() => {
    const errs = errorCount();
    if (errs > 0) {
      return errs === 1 ? "1 plugin, MCP, or skill error" : `${errs} plugin, MCP, or skill errors`;
    }
    const warns = warningCount();
    if (warns > 0) {
      return warns === 1 ? "1 item needs setup or sign-in" : `${warns} items need setup or sign-in`;
    }
    const init = initializingCount();
    if (init > 0) {
      return init === 1 ? "1 MCP server connecting" : `${init} MCP servers connecting`;
    }
    return "Plugins, MCP servers, and skills";
  });

  return {
    plugins: opts.plugins,
    mcps: opts.mcps,
    skills: skillsGetter,
    skillErrors: skillErrorsGetter,
    skillFileErrors: skillFileErrorsGetter,
    skillTemplates: skillTemplatesGetter,
    skillErrorCount,
    secrets,
    secretsConfigured,
    secretsLocked,
    secretsCount,
    secretsLoaded,
    secretsLoading,
    secretsSaving,
    secretsError,
    secretAddTrigger,
    fetchSecrets,
    setupSecretsVault,
    unlockSecretsVault,
    lockSecretsVault,
    changeSecretsPassword,
    recoverSecretsVault,
    resetSecretsVault,
    noteSecretsLockedFromDaemon,
    saveSecrets,
    refreshSecrets,
    requestAddSecret,
    toast: opts.toast,
    isPluginEnabled,
    isPluginToggling,
    isMcpEnabled,
    isMcpToggling,
    isSkillEnabled,
    isSkillSavedEnabled,
    isSkillToggling,
    isPluginSkillsBusy,
    refreshingAll,
    refreshingServers,
    pluginDetails,
    pluginDetailLoading,
    pluginDetailErrors,
    mcpDetails,
    mcpDetailVersions,
    mcpDetailLoading,
    mcpDetailErrors,
    skillDetails,
    skillDetailLoading,
    skillDetailErrors,
    getLogoDataUrl,
    fetchPluginDetail,
    fetchMcpServerDetail,
    fetchSkillDetail,
    setPluginEnabled,
    installPlugin,
    uninstallPlugin,
    savePluginVariables,
    saveMcpVariables,
    validatePlugin,
    refreshPlugins,
    refreshSkills,
    setWorkspaceTrust,
    setMcpEnabled,
    upsertMcpServer,
    removeMcpServer,
    updateMcpToolPolicy,
    refreshMcpServer,
    validateSkill,
    upsertSkill,
    deleteSkill,
    setSkillEnabled,
    setPluginSkillsEnabledAll,
    oauthPending,
    startMcpOAuth,
    cancelMcpOAuth: clearOAuthState,
    signOutMcpOAuth,
    showInstallPluginModal,
    openInstallPluginModal: () => setShowInstallPluginModal(true),
    closeInstallPluginModal: () => setShowInstallPluginModal(false),
    mcpModal,
    editingMcpServer,
    openAddMcpModal: () => setMcpModal({ mode: "create" }),
    openEditMcpModal: (srv: McpServerSummary) => setMcpModal({ mode: "edit", server: srv }),
    closeEditMcpModal: () => setMcpModal(null),
    editingSkill,
    openEditSkillModal: (target: SkillEditTarget) => setEditingSkill(target),
    closeEditSkillModal: () => setEditingSkill(null),
    showPluginFolderModal,
    pluginFolderCurrent,
    pluginFolderParent,
    pluginFolderEntries,
    pluginFolderLoading,
    pluginFolderError,
    browsePluginFolders,
    openPluginFolderBrowser,
    closePluginFolderBrowser,
    confirmPluginFolderPick,
    errorCount,
    warningCount,
    initializingCount,
    activeCount,
    attentionTone,
    attentionLabel,
    handleMessage,
    onDisconnected,
    reset,
  };
}

export type PluginsDomain = ReturnType<typeof createPlugins>;
