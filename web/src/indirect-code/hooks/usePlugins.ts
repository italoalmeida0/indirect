import {
  batch,
  createEffect,
  createMemo,
  createSignal,
  onCleanup,
  untrack,
} from "solid-js";
import type { DaemonCommand, DaemonMessage } from "../daemon-protocol";
import { findParentPlugin } from "../components/plugins/pluginHelpers";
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

interface PendingRpc<T = any> {
  resolve: (value: T) => void;
  reject: (err: Error) => void;
  timer: ReturnType<typeof setTimeout>;
  hostId: string;
}

export function createPlugins(opts: {
  send: (payload: DaemonCommand) => void;
  isOpen: () => boolean;
  isHostOnline: () => boolean;
  getHostId: () => string;
  plugins: () => PluginSummary[];
  mcps: () => McpServerSummary[];
  toast: (message: string, kind?: "ok" | "err") => void;
}) {
  const pendingRpcs = new Map<string, PendingRpc>();
  const pendingToggleTimers = new Map<string, ReturnType<typeof setTimeout>>();

  // Short-lived in-flight toggle overlays (never mutating SignalDB directly).
  const [pendingPluginToggles, setPendingPluginToggles] = createSignal<Record<string, boolean>>({});
  const [pendingMcpToggles, setPendingMcpToggles] = createSignal<Record<string, boolean>>({});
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

  // Lazy logo data URLs keyed by `${hostId}:${scope}:${workspacePath}:${dir}:${logoHash}`
  const [logoDataUrls, setLogoDataUrls] = createSignal<Record<string, string>>({});
  const logoInFlight = new Set<string>();
  const logoFailed = new Set<string>();
  const logoReqMap = new Map<string, string>();

  // Edit existing standalone MCP server modal state
  const [editingMcpServer, setEditingMcpServer] = createSignal<McpServerSummary | null>(null);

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

  function settleRpc(requestId: string | undefined, value: any, error?: string): boolean {
    if (!requestId || !pendingRpcs.has(requestId)) return false;
    const entry = pendingRpcs.get(requestId)!;
    pendingRpcs.delete(requestId);
    clearTimeout(entry.timer);
    if (error) entry.reject(new Error(error));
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
    opts.send({
      type: "get_plugin_detail",
      requestId,
      dir,
      scope,
      ...(workspacePath ? { workspacePath } : {}),
    });
    try {
      const detail = await promise;
      if (detail) {
        setPluginDetails((prev) => ({ ...prev, [key]: detail }));
      }
      return detail;
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Could not load plugin details";
      setPluginDetailErrors((prev) => ({ ...prev, [key]: msg }));
      return null;
    } finally {
      setPluginDetailLoading((prev) => ({ ...prev, [key]: false }));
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
    opts.send({
      type: "get_mcp_server_detail",
      requestId,
      serverId,
    });
    try {
      const detail = await promise;
      if (detail) {
        batch(() => {
          setMcpDetails((prev) => ({ ...prev, [serverId]: detail }));
          setMcpDetailVersions((prev) => ({ ...prev, [serverId]: (prev[serverId] ?? 0) + 1 }));
        });
      }
      return detail;
    } catch (err) {
      const msg = err instanceof Error ? err.message : "Could not load MCP server details";
      setMcpDetailErrors((prev) => ({ ...prev, [serverId]: msg }));
      return null;
    } finally {
      setMcpDetailLoading((prev) => ({ ...prev, [serverId]: false }));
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
      setPluginDetails((prev) => {
        if (!(key in prev)) return prev;
        const next = { ...prev };
        delete next[key];
        return next;
      });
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
      opts.toast(
        params.trusted
          ? "Workspace trusted. Executable customizations enabled"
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
      void fetchMcpServerDetail(params.serverId, true);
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
          return settleRpc(msg.requestId, null, msg.message || "Request failed");
        }
        return false;
      }
      default:
        return false;
    }
  }

  function onDisconnected() {
    for (const entry of pendingRpcs.values()) {
      clearTimeout(entry.timer);
      entry.reject(new Error("Host disconnected"));
    }
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
    logoInFlight.clear();
    logoReqMap.clear();
    logoFailed.clear();
    const hadFolderReq = Boolean(activeFolderReqId);
    activeFolderReqId = "";
    batch(() => {
      setPendingPluginToggles({});
      setPendingMcpToggles({});
      setRefreshingAll(false);
      setRefreshingServers({});
      setPluginDetailLoading({});
      setMcpDetailLoading({});
      setPluginFolderLoading(false);
      if (hadFolderReq && untrack(showPluginFolderModal)) {
        setPluginFolderError("Host disconnected. Reconnect to browse folders.");
      }
    });
  }

  function reset() {
    for (const entry of pendingRpcs.values()) {
      clearTimeout(entry.timer);
      entry.reject(new Error("Host changed"));
    }
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
    logoInFlight.clear();
    logoFailed.clear();
    logoReqMap.clear();
    clearOAuthState();
    closePluginFolderBrowser();
    batch(() => {
      setPendingPluginToggles({});
      setPendingMcpToggles({});
      setRefreshingAll(false);
      setRefreshingServers({});
      setPluginDetails({});
      setPluginDetailLoading({});
      setPluginDetailErrors({});
      setMcpDetails({});
      setMcpDetailVersions({});
      setMcpDetailLoading({});
      setMcpDetailErrors({});
      setLogoDataUrls({});
      setEditingMcpServer(null);
    });
  }

  onCleanup(() => {
    for (const entry of pendingRpcs.values()) clearTimeout(entry.timer);
    pendingRpcs.clear();
    for (const timer of pendingToggleTimers.values()) clearTimeout(timer);
    pendingToggleTimers.clear();
  });

  // --- Attention & summary rollup memos (all getters declared above!) ---
  const errorCount = createMemo(() => {
    let n = 0;
    for (const p of opts.plugins()) {
      if (p.status === "error" || (p.enabled && p.errorCount > 0)) n++;
    }
    for (const m of opts.mcps()) {
      if (m.enabled && m.status === "error") n++;
    }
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
      return errs === 1 ? "1 plugin or MCP error" : `${errs} plugin or MCP errors`;
    }
    const warns = warningCount();
    if (warns > 0) {
      return warns === 1 ? "1 item needs setup or sign-in" : `${warns} items need setup or sign-in`;
    }
    const init = initializingCount();
    if (init > 0) {
      return init === 1 ? "1 MCP server connecting" : `${init} MCP servers connecting`;
    }
    return "Plugins and MCP servers";
  });

  return {
    plugins: opts.plugins,
    mcps: opts.mcps,
    isPluginEnabled,
    isPluginToggling,
    isMcpEnabled,
    isMcpToggling,
    refreshingAll,
    refreshingServers,
    pluginDetails,
    pluginDetailLoading,
    pluginDetailErrors,
    mcpDetails,
    mcpDetailVersions,
    mcpDetailLoading,
    mcpDetailErrors,
    getLogoDataUrl,
    fetchPluginDetail,
    fetchMcpServerDetail,
    setPluginEnabled,
    installPlugin,
    uninstallPlugin,
    savePluginVariables,
    saveMcpVariables,
    validatePlugin,
    refreshPlugins,
    setWorkspaceTrust,
    setMcpEnabled,
    upsertMcpServer,
    removeMcpServer,
    updateMcpToolPolicy,
    refreshMcpServer,
    oauthPending,
    startMcpOAuth,
    cancelMcpOAuth: clearOAuthState,
    signOutMcpOAuth,
    editingMcpServer,
    openEditMcpModal: (srv: McpServerSummary) => setEditingMcpServer(srv),
    closeEditMcpModal: () => setEditingMcpServer(null),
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
