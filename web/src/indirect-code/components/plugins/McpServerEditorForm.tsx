import { createEffect, createMemo, createSignal, createUniqueId, For, Index, onCleanup, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse } from "../../../ds/components/overlay";
import { SegmentedControl, type SegmentOption } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession } from "../../ctx";
import type { McpServerDetail } from "../../types";
import { revealFormResult } from "./Inventory";
import { workspaceDisplayName } from "./pluginHelpers";

interface KeyValRow {
  id: string;
  key: string;
  value: string;
  isSecret: boolean;
  configured: boolean;
  replacing: boolean;
  revealed: boolean;
  /** Safe `${VAR}` template from daemon (e.g. `Bearer ${MY_TOKEN}`). */
  template?: string;
  /** Secret store variable name when backed by `${VAR}`. */
  varName?: string;
  /** True when mcp_config.json holds a raw literal secret for this key. */
  literalSecret?: boolean;
}

interface SavedRowMeta {
  template?: string;
  varName?: string;
  literalSecret?: boolean;
}

const SERVER_NAME_RE = /^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$/;
const SECRET_SENTINEL = "__INDIRECT_SECRET_SAVED__";
const SECRET_KEY_RE =
  /authorization|token|secret|api[-_]?key|apikey|password|passwd|cookie|credential|private[-_]?key/i;

const MCP_EDITOR_MODE_OPTIONS: SegmentOption<"visual" | "json">[] = [
  { value: "visual", label: "Visual form" },
  { value: "json", label: "Raw JSON" },
];

const MCP_SCOPE_OPTIONS: SegmentOption<"global" | "workspace">[] = [
  { value: "global", label: "Global" },
  { value: "workspace", label: "Workspace" },
];

function makeRowId(): string {
  try {
    return crypto.randomUUID().slice(0, 8);
  } catch {
    return Math.random().toString(36).slice(2, 10);
  }
}

function splitCsv(raw: string): string[] {
  return raw
    .split(/[,\n]/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function splitScopes(raw: string): string[] {
  return raw
    .split(/[\s,]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function defaultSecretVarName(kind: "env" | "header", key: string): string {
  const cleaned = key.trim().replace(/[^a-zA-Z0-9_]+/g, "_");
  if (kind === "env") {
    return cleaned || "ENV_SECRET";
  }
  const upper = key.trim().replace(/[^a-zA-Z0-9]+/g, "_").toUpperCase();
  return `HEADER_${upper || "SECRET"}`;
}

function extractAllVarRefs(val: string): string[] {
  const refs: string[] = [];
  const re = /\$\{([A-Za-z0-9_]+)\}/g;
  let m: RegExpExecArray | null;
  while ((m = re.exec(val)) !== null) {
    if (m[1]) refs.push(m[1]);
  }
  return refs;
}

function extractSingleVarRef(val: string): string | undefined {
  const refs = extractAllVarRefs(val);
  return refs.length === 1 ? refs[0] : undefined;
}

function collectReferencedVarsFromConfig(cfg: Record<string, unknown>): Set<string> {
  const refs = new Set<string>();
  const scanStr = (v: unknown) => {
    if (typeof v !== "string") return;
    for (const name of extractAllVarRefs(v)) refs.add(name);
  };
  const scanMap = (obj: unknown) => {
    if (!obj || typeof obj !== "object" || Array.isArray(obj)) return;
    for (const v of Object.values(obj as Record<string, unknown>)) scanStr(v);
  };
  scanMap(cfg.env);
  scanMap(cfg.headers);
  if (cfg.oauth && typeof cfg.oauth === "object" && !Array.isArray(cfg.oauth)) {
    const oa = cfg.oauth as Record<string, unknown>;
    scanStr(oa.clientId);
    scanStr(oa.clientSecret);
  }
  return refs;
}

export interface McpServerEditorFormProps {
  mode: "add" | "edit";
  initial?: McpServerDetail | null;
  detailVersion?: number;
  hostOnline: () => boolean;
  /** Optional HTML id applied to `<form>` so external sticky modal footer buttons can submit it. */
  formId?: string;
  /** Hide the inline submit/cancel action bar when hosted inside a Dialog with its own sticky footer. */
  hideActions?: boolean;
  /** Emits current submit/disabled state to an external modal footer. */
  onActionStateChange?: (state: { submitting: boolean; saveDisabled: boolean }) => void;
  onSaved?: (serverName: string, serverId?: string) => void;
  onCancel?: () => void;
}

export function McpServerEditorForm(props: McpServerEditorFormProps) {
  const fieldPrefix = createUniqueId();
  const p = usePluginsCtx();
  const s = useSession();

  const currentProject = () => s.currentProject?.() ?? s.activeProject?.() ?? null;
  const hasWorkspace = () => Boolean(currentProject() && !currentProject()!.protected);

  const [editorMode, setEditorMode] = createSignal<"visual" | "json">("visual");
  const [scope, setScope] = createSignal<"global" | "workspace">("global");
  const [serverName, setServerName] = createSignal("");
  const [transport, setTransport] = createSignal<"stdio" | "streamable-http">("stdio");

  // stdio fields
  const [command, setCommand] = createSignal("");
  const [args, setArgs] = createSignal<string[]>([]);
  const [argInput, setArgInput] = createSignal("");
  const [cwd, setCwd] = createSignal("");
  const [envRows, setEnvRows] = createSignal<KeyValRow[]>([]);

  // streamable-http fields
  const [serverUrl, setServerUrl] = createSignal("");
  const [headerRows, setHeaderRows] = createSignal<KeyValRow[]>([]);
  const [oauthOpen, setOauthOpen] = createSignal(false);
  const [oauthClientId, setOauthClientId] = createSignal("");
  const [oauthClientIdTouched, setOauthClientIdTouched] = createSignal(false);
  const [oauthScopesText, setOauthScopesText] = createSignal("");
  const [oauthClientSecret, setOauthClientSecret] = createSignal("");
  const [oauthSecretConfigured, setOauthSecretConfigured] = createSignal(false);
  const [oauthSecretReplacing, setOauthSecretReplacing] = createSignal(false);
  const [oauthSecretCleared, setOauthSecretCleared] = createSignal(false);
  const [oauthSecretRevealed, setOauthSecretRevealed] = createSignal(false);
  const [oauthSecretTemplate, setOauthSecretTemplate] = createSignal<string | undefined>(undefined);
  const [oauthSecretVarName, setOauthSecretVarName] = createSignal<string | undefined>(undefined);
  const [oauthSecretLiteral, setOauthSecretLiteral] = createSignal(false);

  // common & advanced fields
  const [timeoutSeconds, setTimeoutSeconds] = createSignal("");
  const [advancedOpen, setAdvancedOpen] = createSignal(false);
  const [enabledToolsText, setEnabledToolsText] = createSignal("");
  const [disabledToolsText, setDisabledToolsText] = createSignal("");
  const [defaultEager, setDefaultEager] = createSignal(false);
  const [allowLoopback, setAllowLoopback] = createSignal(false);
  const [allowPrivateLAN, setAllowPrivateLAN] = createSignal(false);

  // raw JSON editor
  const [rawJson, setRawJson] = createSignal("");
  const [jsonError, setJsonError] = createSignal("");
  const [jsonWarning, setJsonWarning] = createSignal("");

  const [submitting, setSubmitting] = createSignal(false);
  const [formError, setFormError] = createSignal("");
  let advancedEl: HTMLDivElement | undefined;
  let oauthEl: HTMLDivElement | undefined;
  let disposed = false;
  onCleanup(() => { disposed = true; });

  createEffect(() => {
    if (!advancedOpen()) return;
    const timer = window.setTimeout(() => {
      if (advancedEl?.isConnected) revealFormResult(advancedEl);
    }, 180);
    onCleanup(() => window.clearTimeout(timer));
  });

  createEffect(() => {
    if (!oauthOpen()) return;
    const timer = window.setTimeout(() => {
      if (oauthEl?.isConnected) revealFormResult(oauthEl);
    }, 180);
    onCleanup(() => window.clearTimeout(timer));
  });
  // Keep fields that have no visual controls through a JSON → Visual → JSON trip.
  let extraConfig: Record<string, unknown> = {};

  // Track genuinely configured daemon secret vars, unsaved Visual secrets
  // across Visual <-> JSON switches, and deleted/cleared secret vars.
  let initialConfiguredVars = new Set<string>();
  let initialFieldSecretVars = new Set<string>();
  let initialRowMeta = new Map<string, SavedRowMeta>();
  let stagedSecrets: Record<string, string> = {};
  let removedSecretVars = new Set<string>();

  // Reset add-mode scope when the active project has no workspace.
  createEffect(() => {
    if (props.mode === "add" && !hasWorkspace() && scope() === "workspace") {
      setScope("global");
    }
  });

  // Re-hydrate whenever a fresh detail object or detailVersion arrives.
  createEffect(() => {
    const init = props.initial;
    void props.detailVersion;
    if (!init) return;

    extraConfig = {};
    initialConfiguredVars = new Set<string>();
    initialFieldSecretVars = new Set<string>();
    initialRowMeta = new Map<string, SavedRowMeta>();
    stagedSecrets = {};
    removedSecretVars = new Set<string>();

    for (const v of init.variables ?? []) {
      if (v.configured) initialConfiguredVars.add(v.name);
    }

    const hydrateRows = (
      list: McpServerDetail["env"] | undefined,
      prefix: "env:" | "header:",
    ): KeyValRow[] =>
      (list ?? []).map((row) => {
        const inferredVar =
          row.varName || (row.template ? extractSingleVarRef(row.template) : undefined);
        if (row.isSecret && row.configured && inferredVar) {
          initialConfiguredVars.add(inferredVar);
          initialFieldSecretVars.add(inferredVar);
        }
        initialRowMeta.set(prefix + row.key, {
          template: row.template,
          varName: inferredVar,
          literalSecret: row.literalSecret,
        });
        return {
          id: makeRowId(),
          key: row.key,
          value: row.isSecret ? "" : row.value || "",
          isSecret: row.isSecret,
          configured: row.configured,
          replacing: false,
          revealed: false,
          template: row.template,
          varName: inferredVar,
          literalSecret: row.literalSecret,
        };
      });

    setScope(init.scope === "workspace" ? "workspace" : "global");
    setServerName(init.name);
    setTransport(init.transport);
    setCommand(init.command || "");
    setArgs(init.args ? [...init.args] : []);
    setArgInput("");
    setCwd(init.cwd || "");
    setEnvRows(hydrateRows(init.env, "env:"));
    setServerUrl(init.url || "");
    setHeaderRows(hydrateRows(init.headers, "header:"));

    const oa = init.oauth;
    const clientId = oa?.clientId ?? init.oauthClientId ?? "";
    const hasSecret = Boolean(oa?.hasClientSecret ?? init.hasOauthClientSecret);
    const secretVar =
      oa?.clientSecretVarName ||
      (oa?.clientSecretTemplate ? extractSingleVarRef(oa.clientSecretTemplate) : undefined);
    if (hasSecret && secretVar) {
      initialConfiguredVars.add(secretVar);
      initialFieldSecretVars.add(secretVar);
    }
    setOauthClientId(clientId);
    setOauthClientIdTouched(false);
    setOauthScopesText((oa?.scopes ?? []).join(", "));
    setOauthClientSecret("");
    setOauthSecretConfigured(hasSecret);
    setOauthSecretReplacing(false);
    setOauthSecretCleared(false);
    setOauthSecretRevealed(false);
    setOauthSecretTemplate(oa?.clientSecretTemplate);
    setOauthSecretVarName(secretVar);
    setOauthSecretLiteral(Boolean(oa?.clientSecretLiteral));
    setOauthOpen(
      Boolean(clientId || oa?.clientIdTemplate || hasSecret || (oa?.scopes?.length ?? 0) > 0),
    );

    setTimeoutSeconds(
      typeof init.timeoutSeconds === "number" && init.timeoutSeconds !== 0
        ? String(init.timeoutSeconds)
        : "",
    );
    setEnabledToolsText((init.enabledTools ?? []).join(", "));
    setDisabledToolsText((init.disabledTools ?? []).join(", "));
    setDefaultEager(Boolean(init.defaultEager));
    setAllowLoopback(Boolean(init.allowLoopback));
    setAllowPrivateLAN(Boolean(init.allowPrivateLAN));

    setEditorMode("visual");
    setRawJson("");
    setJsonError("");
    setJsonWarning("");
    setFormError("");
  });

  const hadInitialOauth = () => {
    const init = props.initial;
    if (!init) return false;
    return Boolean(
      init.oauth || init.oauthClientId || init.hasOauthClientSecret,
    );
  };

  const legacySseHint = createMemo(() => {
    const u = serverUrl().trim().toLowerCase();
    if (!u) return "";
    if (/\/sse(?:$|[/?#])/.test(u)) {
      return "This URL looks like legacy HTTP+SSE. Indirect Code uses Streamable HTTP. For legacy SSE servers, use a stdio bridge such as: npx -y mcp-remote <url>.";
    }
    return "";
  });

  const nameError = createMemo(() => {
    const n = serverName().trim();
    if (!n) return "";
    if (!SERVER_NAME_RE.test(n)) {
      return "Use 1–64 characters: letters, numbers, dots, underscores, or hyphens, starting with a letter or number.";
    }
    return "";
  });

  const saveDisabled = () =>
    !props.hostOnline() ||
    submitting() ||
    !serverName().trim() ||
    Boolean(nameError()) ||
    (editorMode() === "json" && Boolean(jsonError()));

  createEffect(() => {
    props.onActionStateChange?.({
      submitting: submitting(),
      saveDisabled: saveDisabled(),
    });
  });

  function buildPayloadFromVisual(): {
    config: Record<string, unknown>;
    secrets: Record<string, string | null>;
    unsetSecrets: string[];
  } {
    const secrets: Record<string, string | null> = {};
    const unsetSet = new Set<string>(removedSecretVars);
    const cfg: Record<string, unknown> = { ...extraConfig };
    const init = props.initial;

    const processRows = (rows: KeyValRow[], kind: "env" | "header"): Record<string, string> => {
      const out: Record<string, string> = {};
      for (const row of rows) {
        const k = row.key.trim();
        if (!k) continue;
        if (row.isSecret) {
          if (row.configured && (!row.replacing || !row.value)) {
            if (row.literalSecret) {
              out[k] = SECRET_SENTINEL;
            } else if (row.template) {
              out[k] = row.template;
            } else if (row.varName) {
              out[k] = `\${${row.varName}}`;
            } else {
              out[k] = SECRET_SENTINEL;
            }
            if (row.varName) unsetSet.delete(row.varName);
          } else {
            const vName = row.varName || defaultSecretVarName(kind, k);
            if (row.value.length > 0) {
              out[k] = row.template && row.varName ? row.template : `\${${vName}}`;
              secrets[vName] = row.value;
              stagedSecrets[vName] = row.value;
              unsetSet.delete(vName);
            } else if (row.template) {
              // Unconfigured ${VAR} template (e.g. from Raw JSON) preserved as template.
              out[k] = row.template;
            }
          }
        } else {
          out[k] = row.value;
          if (row.varName && initialConfiguredVars.has(row.varName)) {
            secrets[row.varName] = null;
            unsetSet.add(row.varName);
          }
        }
      }
      return out;
    };

    if (transport() === "stdio") {
      cfg.command = command().trim();
      // Existing argv entries are literal, including empty and space-padded values.
      const pendingArg = argInput().trim();
      const argv = pendingArg ? [...args(), pendingArg] : args();
      if (argv.length > 0) cfg.args = argv;
      if (cwd().trim()) cfg.cwd = cwd().trim();
      const envObj = processRows(envRows(), "env");
      if (Object.keys(envObj).length > 0) cfg.env = envObj;
    } else {
      cfg.serverUrl = serverUrl().trim();
      const headersObj = processRows(headerRows(), "header");
      if (Object.keys(headersObj).length > 0) cfg.headers = headersObj;

      const cid = oauthClientId().trim();
      const scopes = splitScopes(oauthScopesText());
      const newSecret = oauthClientSecret().trim();
      const oauthObj: Record<string, unknown> = {};

      if (cid) {
        oauthObj.clientId = cid;
      } else if (!oauthClientIdTouched() && init?.oauth?.clientIdTemplate) {
        oauthObj.clientId = init.oauth.clientIdTemplate;
      }

      if (scopes.length > 0) {
        oauthObj.scopes = scopes;
      } else if (props.mode === "edit" && (init?.oauth?.scopes?.length ?? 0) > 0) {
        oauthObj.scopes = [];
      }

      if (newSecret) {
        const vName = oauthSecretVarName() || "OAUTH_CLIENT_SECRET";
        oauthObj.clientSecret =
          oauthSecretTemplate() && oauthSecretVarName()
            ? oauthSecretTemplate()!
            : `\${${vName}}`;
        secrets[vName] = newSecret;
        stagedSecrets[vName] = newSecret;
        unsetSet.delete(vName);
      } else if (oauthSecretConfigured() && !oauthSecretCleared()) {
        if (oauthSecretLiteral()) {
          oauthObj.clientSecret = SECRET_SENTINEL;
        } else if (oauthSecretTemplate()) {
          oauthObj.clientSecret = oauthSecretTemplate()!;
        } else if (oauthSecretVarName()) {
          oauthObj.clientSecret = `\${${oauthSecretVarName()!}}`;
        } else {
          oauthObj.clientSecret = SECRET_SENTINEL;
        }
        if (oauthSecretVarName()) unsetSet.delete(oauthSecretVarName()!);
      } else if (oauthSecretTemplate() && !oauthSecretCleared()) {
        oauthObj.clientSecret = oauthSecretTemplate();
      } else if (
        oauthSecretCleared() &&
        oauthSecretVarName() &&
        initialConfiguredVars.has(oauthSecretVarName()!)
      ) {
        secrets[oauthSecretVarName()!] = null;
        unsetSet.add(oauthSecretVarName()!);
      }

      const hasMeaningfulOauth =
        Boolean(oauthObj.clientId) ||
        Boolean(oauthObj.clientSecret) ||
        (Array.isArray(oauthObj.scopes) && oauthObj.scopes.length > 0);
      if (hasMeaningfulOauth) {
        cfg.oauth = oauthObj;
      } else if (props.mode === "edit" && hadInitialOauth()) {
        cfg.oauth = null;
      }
    }

    const parsedTimeout = timeoutSeconds().trim() ? Number(timeoutSeconds().trim()) : NaN;
    if (Number.isInteger(parsedTimeout) && parsedTimeout !== 0) {
      cfg.timeoutSeconds = parsedTimeout;
    }

    const en = splitCsv(enabledToolsText());
    if (en.length > 0) {
      cfg.enabledTools = en;
    } else if (props.mode === "edit" && (init?.enabledTools?.length ?? 0) > 0) {
      cfg.enabledTools = [];
    }

    const dis = splitCsv(disabledToolsText());
    if (dis.length > 0) {
      cfg.disabledTools = dis;
    } else if (props.mode === "edit" && (init?.disabledTools?.length ?? 0) > 0) {
      cfg.disabledTools = [];
    }

    if (defaultEager()) {
      cfg.defaultEager = true;
    } else if (props.mode === "edit" && init?.defaultEager) {
      cfg.defaultEager = false;
    }

    if (allowLoopback()) {
      cfg.allowLoopback = true;
    } else if (props.mode === "edit" && init?.allowLoopback) {
      cfg.allowLoopback = false;
    }

    if (allowPrivateLAN()) {
      cfg.allowPrivateLAN = true;
    } else if (props.mode === "edit" && init?.allowPrivateLAN) {
      cfg.allowPrivateLAN = false;
    }

    // Any initially configured env/header/oauth secret var no longer referenced is unset.
    const referenced = collectReferencedVarsFromConfig(cfg);
    for (const vName of referenced) unsetSet.delete(vName);
    for (const vName of initialFieldSecretVars) {
      if (!referenced.has(vName) && !(vName in secrets)) {
        secrets[vName] = null;
        unsetSet.add(vName);
      }
    }
    for (const vName of unsetSet) {
      if (!referenced.has(vName) && !(vName in secrets)) {
        secrets[vName] = null;
      }
    }

    return { config: cfg, secrets, unsetSecrets: Array.from(unsetSet) };
  }

  function syncVisualToRawJson() {
    const { config } = buildPayloadFromVisual();
    const displayCfg: Record<string, unknown> = { ...config };
    const init = props.initial;
    if (props.mode === "edit" && init) {
      if (init.disabled && !("disabled" in displayCfg)) {
        displayCfg.disabled = true;
      }
      if (init.toolPolicies && Object.keys(init.toolPolicies).length > 0 && !("tools" in displayCfg)) {
        displayCfg.tools = init.toolPolicies;
      }
    }
    setRawJson(JSON.stringify(displayCfg, null, 2));
    setJsonError("");
    setJsonWarning("");
  }

  function validateRawJsonText(text: string): Record<string, unknown> | null {
    setJsonError("");
    setJsonWarning("");
    try {
      const parsed = JSON.parse(text);
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        setJsonError("Configuration must be a JSON object.");
        return null;
      }
      const obj = parsed as Record<string, unknown>;
      if ("sseUrl" in obj || "httpUrl" in obj) {
        setJsonWarning(
          "Legacy keys 'sseUrl' and 'httpUrl' are not supported. Use 'serverUrl' for remote HTTP servers or a stdio bridge.",
        );
      }
      return obj;
    } catch (err) {
      setJsonError(err instanceof Error ? err.message : "Invalid JSON syntax");
      return null;
    }
  }

  function parseJsonKeyValRows(
    obj: Record<string, unknown>,
    prefix: "env:" | "header:",
  ): KeyValRow[] {
    return Object.entries(obj).map(([k, v]) => {
      const val = String(v ?? "");
      const meta = initialRowMeta.get(prefix + k);
      if (val === SECRET_SENTINEL) {
        return {
          id: makeRowId(),
          key: k,
          value: "",
          isSecret: true,
          configured: true,
          replacing: false,
          revealed: false,
          template: meta?.template,
          varName: meta?.varName,
          literalSecret: meta?.literalSecret ?? true,
        };
      }
      const refVar = extractSingleVarRef(val);
      if (refVar) {
        const hasStaged = typeof stagedSecrets[refVar] === "string" && stagedSecrets[refVar]!.length > 0;
        const isConfiguredOnDaemon = initialConfiguredVars.has(refVar);
        return {
          id: makeRowId(),
          key: k,
          value: hasStaged ? stagedSecrets[refVar]! : "",
          isSecret: true,
          configured: isConfiguredOnDaemon,
          replacing: hasStaged && isConfiguredOnDaemon,
          revealed: false,
          template: val,
          varName: refVar,
        };
      }
      return {
        id: makeRowId(),
        key: k,
        value: val,
        isSecret: SECRET_KEY_RE.test(k),
        configured: false,
        replacing: false,
        revealed: false,
      };
    });
  }

  function applyRawJsonToVisual(text: string): boolean {
    const obj = validateRawJsonText(text);
    if (!obj) return false;
    extraConfig = {};
    for (const key of ["tools", "disabled", "variables"]) {
      if (key in obj) extraConfig[key] = obj[key];
    }
    if (props.initial?.disabled && !("disabled" in obj)) extraConfig.disabled = false;
    if (props.initial?.toolPolicies && !("tools" in obj)) extraConfig.tools = {};
    setOauthSecretRevealed(false);
    if (typeof obj.serverUrl === "string" || typeof obj.url === "string") {
      setTransport("streamable-http");
      setServerUrl(String(obj.serverUrl ?? obj.url ?? ""));
      if (obj.headers && typeof obj.headers === "object" && !Array.isArray(obj.headers)) {
        setHeaderRows(parseJsonKeyValRows(obj.headers as Record<string, unknown>, "header:"));
      } else {
        setHeaderRows([]);
      }
      if (obj.oauth && typeof obj.oauth === "object" && !Array.isArray(obj.oauth)) {
        const oa = obj.oauth as Record<string, unknown>;
        setOauthClientId(typeof oa.clientId === "string" ? oa.clientId : "");
        setOauthClientIdTouched(true);
        setOauthScopesText(Array.isArray(oa.scopes) ? oa.scopes.map(String).join(", ") : "");
        if (typeof oa.clientSecret === "string" && oa.clientSecret.length > 0) {
          if (oa.clientSecret === SECRET_SENTINEL) {
            setOauthClientSecret("");
            setOauthSecretConfigured(true);
            setOauthSecretReplacing(false);
            setOauthSecretCleared(false);
          } else {
            const refVar = extractSingleVarRef(oa.clientSecret);
            if (refVar) {
              const hasStaged =
                typeof stagedSecrets[refVar] === "string" && stagedSecrets[refVar]!.length > 0;
              const isConfiguredOnDaemon = initialConfiguredVars.has(refVar);
              setOauthSecretVarName(refVar);
              setOauthSecretTemplate(oa.clientSecret);
              setOauthSecretLiteral(false);
              setOauthSecretConfigured(isConfiguredOnDaemon);
              setOauthSecretReplacing(hasStaged && isConfiguredOnDaemon);
              setOauthSecretCleared(false);
              setOauthClientSecret(hasStaged ? stagedSecrets[refVar]! : "");
            } else {
              setOauthClientSecret(oa.clientSecret);
              setOauthSecretReplacing(true);
              setOauthSecretCleared(false);
            }
          }
        } else {
          setOauthClientSecret("");
          setOauthSecretConfigured(false);
          setOauthSecretReplacing(false);
          setOauthSecretCleared(true);
        }
        setOauthOpen(true);
      } else {
        setOauthClientId("");
        setOauthClientIdTouched(true);
        setOauthScopesText("");
        setOauthClientSecret("");
        setOauthSecretConfigured(false);
        setOauthSecretReplacing(false);
        setOauthSecretCleared(true);
      }
    } else {
      setTransport("stdio");
      setCommand(typeof obj.command === "string" ? obj.command : "");
      if (Array.isArray(obj.args)) setArgs(obj.args.map(String));
      else setArgs([]);
      setArgInput("");
      setCwd(typeof obj.cwd === "string" ? obj.cwd : "");
      if (obj.env && typeof obj.env === "object" && !Array.isArray(obj.env)) {
        setEnvRows(parseJsonKeyValRows(obj.env as Record<string, unknown>, "env:"));
      } else {
        setEnvRows([]);
      }
    }
    setTimeoutSeconds(typeof obj.timeoutSeconds === "number" ? String(obj.timeoutSeconds) : "");
    setEnabledToolsText(
      Array.isArray(obj.enabledTools) ? obj.enabledTools.map(String).join(", ") : "",
    );
    setDisabledToolsText(
      Array.isArray(obj.disabledTools) ? obj.disabledTools.map(String).join(", ") : "",
    );
    setDefaultEager(Boolean(obj.defaultEager));
    setAllowLoopback(Boolean(obj.allowLoopback));
    setAllowPrivateLAN(Boolean(obj.allowPrivateLAN));
    return true;
  }

  const switchEditorMode = (next: "visual" | "json") => {
    if (next === editorMode()) return;
    if (next === "json") {
      syncVisualToRawJson();
      setEditorMode("json");
    } else {
      if (!rawJson().trim() || applyRawJsonToVisual(rawJson())) {
        setEditorMode("visual");
      }
    }
  };

  const addArg = () => {
    const val = argInput().trim();
    if (!val) return;
    setArgs((prev) => [...prev, val]);
    setArgInput("");
  };

  const handleSubmit = async (e: Event) => {
    e.preventDefault();
    if (submitting() || !props.hostOnline()) return;
    setFormError("");
    const name = serverName().trim();
    if (!name || !SERVER_NAME_RE.test(name)) {
      setFormError(
        "Enter a valid server name (letters, numbers, dots, underscores, or hyphens).",
      );
      return;
    }

    let config: Record<string, unknown>;
    let secrets: Record<string, string | null>;
    let unsetSecrets: string[];

    if (editorMode() === "json") {
      secrets = {};
      const parsed = validateRawJsonText(rawJson());
      if (!parsed) return;
      if ("sseUrl" in parsed || "httpUrl" in parsed) {
        setFormError("Legacy sseUrl/httpUrl transport is not supported. Use serverUrl instead.");
        return;
      }
      if (!parsed.command && !parsed.serverUrl && !parsed.url) {
        setFormError("Provide either 'command' (stdio) or 'serverUrl' (Streamable HTTP).");
        return;
      }
      config = { ...parsed };
      const init = props.initial;
      if (props.mode === "edit" && init) {
        if (init.disabled && !("disabled" in config)) {
          config.disabled = false;
        }
        if (init.defaultEager && !("defaultEager" in config)) {
          config.defaultEager = false;
        }
        if ((init.enabledTools?.length ?? 0) > 0 && !("enabledTools" in config)) {
          config.enabledTools = [];
        }
        if ((init.disabledTools?.length ?? 0) > 0 && !("disabledTools" in config)) {
          config.disabledTools = [];
        }
        if (
          init.toolPolicies &&
          Object.keys(init.toolPolicies).length > 0 &&
          !("tools" in config)
        ) {
          config.tools = {};
        }
        if (init.allowLoopback && !("allowLoopback" in config)) {
          config.allowLoopback = false;
        }
        if (init.allowPrivateLAN && !("allowPrivateLAN" in config)) {
          config.allowPrivateLAN = false;
        }
        if (hadInitialOauth() && !("oauth" in config)) {
          config.oauth = null;
        } else if (
          config.oauth &&
          typeof config.oauth === "object" &&
          !Array.isArray(config.oauth) &&
          (init.oauth?.scopes?.length ?? 0) > 0 &&
          !("scopes" in (config.oauth as Record<string, unknown>))
        ) {
          config.oauth = {
            ...(config.oauth as Record<string, unknown>),
            scopes: [],
          };
        }
      }
      const referenced = collectReferencedVarsFromConfig(config);
      for (const [vName, secretVal] of Object.entries(stagedSecrets)) {
        if (referenced.has(vName) && secretVal.length > 0) {
          secrets[vName] = secretVal;
        }
      }
      const unsetSet = new Set<string>(removedSecretVars);
      for (const vName of referenced) unsetSet.delete(vName);
      for (const vName of initialFieldSecretVars) {
        if (!referenced.has(vName) && !(vName in secrets)) {
          secrets[vName] = null;
          unsetSet.add(vName);
        }
      }
      for (const vName of unsetSet) {
        if (!(vName in secrets)) {
          secrets[vName] = null;
        }
      }
      unsetSecrets = Array.from(unsetSet);
    } else {
      if (transport() === "stdio" && !command().trim()) {
        setFormError("Enter the executable command to launch this stdio server.");
        return;
      }
      if (transport() === "streamable-http") {
        const url = serverUrl().trim();
        if (!url) {
          setFormError("Enter the Streamable HTTP server URL.");
          return;
        }
        try {
          const parsedUrl = new URL(url);
          if (parsedUrl.protocol !== "https:" && parsedUrl.protocol !== "http:") {
            setFormError("Server URL must start with https:// or http://.");
            return;
          }
        } catch {
          setFormError("Enter a valid URL (for example https://api.example.com/mcp).");
          return;
        }
      }
      const built = buildPayloadFromVisual();
      config = built.config;
      secrets = built.secrets;
      unsetSecrets = built.unsetSecrets;
    }

    const targetWorkspacePath =
      scope() === "workspace"
        ? props.mode === "edit"
          ? props.initial?.workspacePath
          : currentProject()?.path
        : undefined;

    if (scope() === "workspace" && !targetWorkspacePath) {
      setFormError("Workspace path is unavailable for this workspace MCP server.");
      return;
    }

    setSubmitting(true);
    try {
      const res = await p.upsertMcpServer({
        scope: scope(),
        workspacePath: targetWorkspacePath,
        serverName: name,
        config,
        secrets,
        unsetSecrets,
      });
      if (disposed) return;
      if (res.ok) {
        props.onSaved?.(name, res.serverId);
      } else if (res.error) {
        setFormError(res.error);
      }
    } finally {
      setSubmitting(false);
    }
  };

  const renderKeyValSection = (opts: {
    kind: "env" | "header";
    label: string;
    rows: () => KeyValRow[];
    setRows: (fn: (prev: KeyValRow[]) => KeyValRow[]) => void;
    keyPlaceholder: string;
    valuePlaceholder: string;
    addLabel: string;
  }) => (
    <div class="space-y-2">
      <div class="flex items-center justify-between gap-2">
        <span class="text-xs font-medium text-fg">{opts.label}</span>
        <button
          type="button"
          ref={press}
          onClick={() =>
            opts.setRows((prev) => [
              ...prev,
              {
                id: makeRowId(),
                key: "",
                value: "",
                isSecret: false,
                configured: false,
                replacing: false,
                revealed: false,
              },
            ])
          }
          class="inline-flex items-center gap-1 rounded-control border border-border bg-surface-subtle hover:bg-surface-muted px-2 py-0.5 text-2xs font-medium text-fg-secondary hover:text-fg transition-colors cursor-pointer"
        >
          <Iconify icon="iconoven:plus" size={11} />
          <span>{opts.addLabel}</span>
        </button>
      </div>
      <Show when={opts.rows().length > 0}>
        <div class="space-y-1.5">
          <Index each={opts.rows()}>
            {(row) => {
              const update = (patch: Partial<KeyValRow>) =>
                opts.setRows((prev) =>
                  prev.map((item) => (item.id === row().id ? { ...item, ...patch } : item)),
                );
              const clearRowStaged = (r: KeyValRow) => {
                if (r.varName) delete stagedSecrets[r.varName];
                if (r.key.trim()) {
                  delete stagedSecrets[defaultSecretVarName(opts.kind, r.key)];
                }
              };
              const removeSecret = () => {
                const name = row().varName;
                if (name && initialConfiguredVars.has(name)) removedSecretVars.add(name);
                clearRowStaged(row());
              };
              const remove = () => {
                removeSecret();
                opts.setRows((prev) => prev.filter((item) => item.id !== row().id));
              };
              const hasCustomTemplate = () =>
                Boolean(row().template && row().varName && row().template !== `\${${row().varName}}`);
              return (
                <div class="rounded-lg border border-border bg-surface-subtle p-2 space-y-1">
                  <div class="flex flex-col sm:flex-row sm:items-center gap-1.5">
                    <input
                      type="text"
                      aria-label={`${opts.label} key`}
                      value={row().key}
                      onInput={(e) => update({ key: e.currentTarget.value })}
                      placeholder={opts.keyPlaceholder}
                      class="h-7 sm:w-40 rounded-control border border-border-strong bg-surface px-2 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                    <Show
                      when={!(row().isSecret && row().configured && !row().replacing)}
                      fallback={
                        <div class="flex h-7 flex-1 items-center justify-between gap-2 rounded-control border border-border bg-surface px-2.5 text-2xs">
                          <span class="inline-flex items-center gap-1.5 text-fg-muted min-w-0 truncate">
                            <Iconify icon="iconoven:lock" size={11} class="text-success shrink-0" />
                            <span class="truncate">Configured (hidden)</span>
                          </span>
                          <div class="flex items-center gap-2 shrink-0">
                            <button
                              type="button"
                              onClick={() => update({ replacing: true, value: "" })}
                              class="text-accent hover:underline cursor-pointer font-medium"
                            >
                              Replace
                            </button>
                            <button
                              type="button"
                              onClick={() => {
                                removeSecret();
                                update({
                                  configured: false,
                                  replacing: false,
                                  literalSecret: false,
                                  template: undefined,
                                  varName: undefined,
                                  value: "",
                                });
                              }}
                              class="text-fg-muted hover:text-danger cursor-pointer font-medium"
                            >
                              Clear
                            </button>
                          </div>
                        </div>
                      }
                    >
                      <div class="flex flex-1 items-center gap-1 min-w-0">
                        <input
                          type={row().isSecret && !row().revealed ? "password" : "text"}
                          aria-label={`${opts.label} value`}
                          autocomplete="off"
                          value={row().value}
                          onInput={(e) => {
                            const nextVal = e.currentTarget.value;
                            if (row().isSecret && nextVal.length === 0) {
                              clearRowStaged(row());
                            }
                            update({ value: nextVal });
                          }}
                          placeholder={
                            row().isSecret
                              ? row().varName
                                ? `Value for \${${row().varName}}`
                                : "Secret value"
                              : opts.valuePlaceholder
                          }
                          class="h-7 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                        />
                        <Show when={row().isSecret}>
                          <button
                            type="button"
                            onClick={() => update({ revealed: !row().revealed })}
                            class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:text-fg"
                            aria-label={row().revealed ? "Hide value" : "Reveal value"}
                          >
                            <Show
                              when={row().revealed}
                              fallback={<Iconify icon="iconoven:eye" size={13} />}
                            >
                              <Iconify icon="iconoven:eye-off" size={13} />
                            </Show>
                          </button>
                        </Show>
                        <Show when={row().isSecret && row().configured && row().replacing}>
                          <button
                            type="button"
                            onClick={() => {
                              clearRowStaged(row());
                              update({ replacing: false, revealed: false, value: "" });
                            }}
                            class="px-1.5 text-2xs font-medium text-fg-muted hover:text-fg cursor-pointer shrink-0"
                          >
                            Cancel
                          </button>
                        </Show>
                      </div>
                    </Show>
                    <div class="flex items-center justify-end gap-1.5 shrink-0">
                      <button
                        type="button"
                        aria-pressed={row().isSecret}
                        onClick={() => {
                          const nextSecret = !row().isSecret;
                          if (!nextSecret) removeSecret();
                          update({
                            isSecret: nextSecret,
                            revealed: false,
                            ...(nextSecret
                              ? {}
                              : {
                                  configured: false,
                                  replacing: false,
                                  literalSecret: false,
                                  template: undefined,
                                  varName: undefined,
                                }),
                          });
                        }}
                        class={`inline-flex h-7 items-center gap-1 rounded-control border px-2 text-2xs font-medium transition-colors cursor-pointer ${
                          row().isSecret
                            ? "border-accent/40 bg-accent-subtle text-accent"
                            : "border-border bg-surface text-fg-muted hover:text-fg"
                        }`}
                        data-rc-tip="Store this value in the host secret vault"
                      >
                        <Iconify icon="iconoven:lock" size={11} />
                        <span>Secret</span>
                      </button>
                      <button
                        type="button"
                        onClick={remove}
                        class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:bg-danger-subtle hover:text-danger"
                        aria-label="Remove entry"
                      >
                        <Iconify icon="iconoven:trash" size={13} />
                      </button>
                    </div>
                  </div>
                  <Show when={row().isSecret && hasCustomTemplate()}>
                    <p class="px-0.5 font-mono text-2xs text-fg-muted truncate">
                      Template preserved: {row().template}
                    </p>
                  </Show>
                </div>
              );
            }}
          </Index>
        </div>
      </Show>
    </div>
  );

  return (
    <form id={props.formId} onSubmit={(e) => void handleSubmit(e)} class="rc-inventory-form space-y-4 pb-5">
      <div
        class={`grid grid-cols-1 gap-4 items-start ${
          props.mode === "edit" || hasWorkspace() ? "sm:grid-cols-2" : ""
        }`}
      >
        <div class="space-y-1.5 min-w-0">
          <span class="block text-xs font-medium text-fg">Editor</span>
          <SegmentedControl
            size="sm"
            label="MCP editor mode"
            class="rc-segmented-fill"
            value={editorMode()}
            onChange={switchEditorMode}
            options={MCP_EDITOR_MODE_OPTIONS}
          />
          <p class="text-2xs text-fg-muted truncate">
            {editorMode() === "json"
              ? "Edit server configuration as JSON"
              : "Structured fields for server settings"}
          </p>
        </div>
        <Show when={props.mode === "add" && hasWorkspace()}>
          <div class="space-y-1.5 min-w-0">
            <span class="block text-xs font-medium text-fg">Scope</span>
            <SegmentedControl
              size="sm"
              label="MCP server scope"
              class="rc-segmented-fill"
              value={scope()}
              onChange={setScope}
              options={MCP_SCOPE_OPTIONS}
            />
            <p
              class="text-2xs text-fg-muted truncate"
              data-rc-tip={scope() === "workspace" ? currentProject()!.path : undefined}
            >
              {scope() === "workspace"
                ? `Scoped to ${currentProject()!.name}`
                : "Available across all projects"}
            </p>
          </div>
        </Show>
        <Show when={props.mode === "edit"}>
          <div class="space-y-1.5 min-w-0">
            <span class="block text-xs font-medium text-fg">Scope</span>
            <div
              class="flex h-8 w-full items-center justify-between gap-2 rounded-control border border-border bg-surface-subtle px-2.5 text-xs text-fg"
              data-rc-tip={
                scope() === "workspace"
                  ? props.initial?.workspacePath || "Workspace scope cannot be changed after creation"
                  : "Scope cannot be changed after creation"
              }
            >
              <span class="truncate">
                {scope() === "workspace"
                  ? `Workspace (${workspaceDisplayName(s.projects?.() ?? [], props.initial?.workspacePath)})`
                  : "Global"}
              </span>
              <Iconify icon="iconoven:lock" size={12} class="shrink-0 text-fg-muted" />
            </div>
            <Show
              when={scope() === "workspace" && props.initial?.workspacePath}
              fallback={
                <Show when={scope() !== "workspace"}>
                  <p class="text-2xs text-fg-muted truncate">Available across all projects</p>
                </Show>
              }
            >
              <p class="font-mono text-2xs text-fg-muted truncate" data-rc-tip={props.initial!.workspacePath}>
                {props.initial!.workspacePath}
              </p>
            </Show>
          </div>
        </Show>
      </div>

      {/* Server name */}
      <div class="space-y-1">
        <label for={`${fieldPrefix}-name`} class="block text-xs font-medium text-fg">Server name</label>
        <div class="relative">
          <input id={`${fieldPrefix}-name`}
            type="text"
            required
            disabled={props.mode === "edit"}
            value={serverName()}
            onInput={(e) => {
              setServerName(e.currentTarget.value);
              if (formError()) setFormError("");
            }}
            placeholder="e.g. github or postgres-local"
            class={
              props.mode === "edit"
                ? "h-8 w-full rounded-control border border-border bg-surface-subtle pl-2.5 pr-8 font-mono text-xs text-fg cursor-default focus:outline-none disabled:opacity-100"
                : "h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
            }
          />
          <Show when={props.mode === "edit"}>
            <span
              class="pointer-events-none absolute inset-y-0 right-2.5 inline-flex items-center text-fg-muted"
              aria-hidden="true"
            >
              <Iconify icon="iconoven:lock" size={12} />
            </span>
          </Show>
        </div>
        <Show when={nameError()}>
          <p class="text-2xs text-danger">{nameError()}</p>
        </Show>
      </div>

      <Show
        when={editorMode() === "visual"}
        fallback={
          <div class="space-y-2">
            <div class="flex items-center justify-between gap-2">
              <span class="text-xs font-medium text-fg">Server JSON configuration</span>
              <button
                type="button"
                ref={press}
                onClick={() => {
                  const parsed = validateRawJsonText(rawJson());
                  if (parsed) setRawJson(JSON.stringify(parsed, null, 2));
                }}
                class="inline-flex items-center gap-1 rounded-control border border-border bg-surface-subtle hover:bg-surface-muted px-2 py-0.5 text-2xs font-medium text-fg-secondary hover:text-fg cursor-pointer"
              >
                <Iconify icon="iconoven:braces" size={11} />
                <span>Format</span>
              </button>
            </div>
            <textarea
              rows={11}
              aria-label="MCP server JSON configuration"
              value={rawJson()}
              onInput={(e) => {
                setRawJson(e.currentTarget.value);
                validateRawJsonText(e.currentTarget.value);
              }}
              spellcheck={false}
              class="w-full rounded-control border border-border-strong bg-surface p-3 font-mono text-xs text-fg focus:border-accent focus:outline-none resize-y"
            />
            <p class="text-2xs text-fg-muted">
              Saved secrets are referenced by placeholder and never rendered in plaintext.
            </p>
            <Show when={jsonWarning()}>
              <Alert tone="warning">{jsonWarning()}</Alert>
            </Show>
            <Show when={jsonError()}>
              <Alert tone="danger">{jsonError()}</Alert>
            </Show>
          </div>
        }
      >
        <div class="space-y-4">
          {/* Transport choice */}
          <div class="space-y-1.5">
            <span class="block text-xs font-medium text-fg">Transport</span>
            <div class="grid grid-cols-1 sm:grid-cols-2 gap-2">
              <button
                type="button"
                ref={press}
                aria-pressed={transport() === "stdio"}
                onClick={() => setTransport("stdio")}
                class={`flex items-start gap-2.5 rounded-lg border p-2.5 text-left transition-colors cursor-pointer ${
                  transport() === "stdio"
                    ? "border-accent/35 bg-accent-subtle text-fg"
                    : "border-border-subtle bg-surface-subtle hover:bg-surface-muted text-fg-secondary"
                }`}
              >
                <Iconify
                  icon="iconoven:terminal"
                  size={15}
                  class={`mt-0.5 shrink-0 ${transport() === "stdio" ? "text-accent" : "text-fg-muted"}`}
                />
                <span class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Local command (stdio)</span>
                  <span class="block text-2xs text-fg-muted mt-0.5">
                    Run a local command on this host.
                  </span>
                </span>
              </button>
              <button
                type="button"
                ref={press}
                aria-pressed={transport() === "streamable-http"}
                onClick={() => setTransport("streamable-http")}
                class={`flex items-start gap-2.5 rounded-lg border p-2.5 text-left transition-colors cursor-pointer ${
                  transport() === "streamable-http"
                    ? "border-accent/35 bg-accent-subtle text-fg"
                    : "border-border-subtle bg-surface-subtle hover:bg-surface-muted text-fg-secondary"
                }`}
              >
                <Iconify
                  icon="iconoven:globe"
                  size={15}
                  class={`mt-0.5 shrink-0 ${transport() === "streamable-http" ? "text-accent" : "text-fg-muted"}`}
                />
                <span class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Remote HTTP</span>
                  <span class="block text-2xs text-fg-muted mt-0.5">
                    Connect to a remote HTTP MCP server with optional OAuth.
                  </span>
                </span>
              </button>
            </div>
          </div>

          <Show
            when={transport() === "stdio"}
            fallback={
              <div class="space-y-3.5">
                <div class="space-y-1">
                  <label for={`${fieldPrefix}-url`} class="block text-xs font-medium text-fg">Server URL</label>
                  <input id={`${fieldPrefix}-url`}
                    type="url"
                    required
                    value={serverUrl()}
                    onInput={(e) => setServerUrl(e.currentTarget.value)}
                    placeholder="https://api.example.com/mcp"
                    class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                  />
                  <Show when={legacySseHint()}>
                    <Alert tone="warning" class="mt-2">
                      <span class="text-2xs">{legacySseHint()}</span>
                    </Alert>
                  </Show>
                </div>

                {renderKeyValSection({
                  kind: "header",
                  label: "HTTP headers",
                  rows: headerRows,
                  setRows: setHeaderRows,
                  keyPlaceholder: "Authorization",
                  valuePlaceholder: "Bearer …",
                  addLabel: "Add header",
                })}

                {/* Optional manual OAuth credentials */}
                <div class="rounded-xl border border-border-subtle bg-surface-subtle/30 overflow-hidden">
                  <button
                    type="button"
                    onClick={() => setOauthOpen((v) => !v)}
                    aria-expanded={oauthOpen()}
                    class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-subtle/70 transition-colors cursor-pointer"
                  >
                    <span class="inline-flex items-center gap-1.5">
                      <Iconify icon="iconoven:key" size={13} class="text-fg-muted" />
                      <span>Manual OAuth credentials (optional)</span>
                    </span>
                    <Iconify
                      icon="iconoven:chevron-right"
                      size={13}
                      class={`text-fg-muted transition-transform ${oauthOpen() ? "rotate-90" : ""}`}
                    />
                  </button>
                  <Collapse open={oauthOpen()}>
                    <div ref={oauthEl} class="border-t border-border-subtle p-3 pb-4 space-y-3 bg-surface">
                      <p class="text-2xs text-fg-muted">
                        Leave empty to use automatic OAuth discovery (CIMD or Dynamic Client Registration).
                      </p>
                      <div class="space-y-1">
                        <label for={`${fieldPrefix}-client`} class="block text-xs font-medium text-fg">Client ID</label>
                        <input id={`${fieldPrefix}-client`}
                          type="text"
                          value={oauthClientId()}
                          onInput={(e) => {
                            setOauthClientId(e.currentTarget.value);
                            setOauthClientIdTouched(true);
                          }}
                          placeholder="oauth-client-id"
                          class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                        />
                      </div>
                      <div class="space-y-1">
                        <label for={`${fieldPrefix}-scopes`} class="block text-xs font-medium text-fg">OAuth scopes (optional)</label>
                        <input id={`${fieldPrefix}-scopes`}
                          type="text"
                          value={oauthScopesText()}
                          onInput={(e) => setOauthScopesText(e.currentTarget.value)}
                          placeholder="read, write"
                          class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                        />
                      </div>
                      <div class="space-y-1">
                        <label for={`${fieldPrefix}-secret`} class="block text-xs font-medium text-fg">Client secret (optional)</label>
                        <Show
                          when={!(oauthSecretConfigured() && !oauthSecretReplacing() && !oauthSecretCleared())}
                          fallback={
                            <div class="flex h-7 items-center justify-between gap-2 rounded-control border border-border bg-surface-subtle px-2.5 text-2xs">
                              <span class="inline-flex items-center gap-1.5 text-fg-muted">
                                <Iconify icon="iconoven:lock" size={11} class="text-success" />
                                <span>Configured (hidden)</span>
                              </span>
                              <div class="flex items-center gap-2 shrink-0">
                                <button
                                  type="button"
                                  onClick={() => {
                                    setOauthSecretReplacing(true);
                                    setOauthSecretCleared(false);
                                  }}
                                  class="text-accent hover:underline cursor-pointer font-medium"
                                >
                                  Replace
                                </button>
                                <button
                                  type="button"
                                  onClick={() => {
                                    const vName = oauthSecretVarName();
                                    if (vName) {
                                      if (initialConfiguredVars.has(vName)) removedSecretVars.add(vName);
                                      delete stagedSecrets[vName];
                                    }
                                    delete stagedSecrets.OAUTH_CLIENT_SECRET;
                                    setOauthSecretCleared(true);
                                    setOauthSecretConfigured(false);
                                    setOauthSecretReplacing(false);
                                    setOauthSecretTemplate(undefined);
                                    setOauthSecretVarName(undefined);
                                    setOauthSecretLiteral(false);
                                    setOauthClientSecret("");
                                  }}
                                  class="text-fg-muted hover:text-danger cursor-pointer font-medium"
                                >
                                  Clear
                                </button>
                              </div>
                            </div>
                          }
                        >
                          <div class="flex items-center gap-1">
                            <input id={`${fieldPrefix}-secret`}
                              type={oauthSecretRevealed() ? "text" : "password"}
                              autocomplete="off"
                              value={oauthClientSecret()}
                              onInput={(e) => {
                                const nextVal = e.currentTarget.value;
                                setOauthClientSecret(nextVal);
                                if (nextVal) {
                                  setOauthSecretCleared(false);
                                } else {
                                  const vName = oauthSecretVarName() || "OAUTH_CLIENT_SECRET";
                                  delete stagedSecrets[vName];
                                  delete stagedSecrets.OAUTH_CLIENT_SECRET;
                                }
                              }}
                              placeholder="Confidential client secret"
                              class="h-7 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                            />
                            <button
                              type="button"
                              onClick={() => setOauthSecretRevealed((v) => !v)}
                              class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:text-fg"
                              aria-label={oauthSecretRevealed() ? "Hide secret" : "Reveal secret"}
                            >
                              <Show
                                when={oauthSecretRevealed()}
                                fallback={<Iconify icon="iconoven:eye" size={13} />}
                              >
                                <Iconify icon="iconoven:eye-off" size={13} />
                              </Show>
                            </button>
                            <Show when={oauthSecretConfigured() && oauthSecretReplacing()}>
                              <button
                                type="button"
                                onClick={() => {
                                  const vName = oauthSecretVarName() || "OAUTH_CLIENT_SECRET";
                                  delete stagedSecrets[vName];
                                  delete stagedSecrets.OAUTH_CLIENT_SECRET;
                                  setOauthSecretReplacing(false);
                                  setOauthSecretRevealed(false);
                                  setOauthClientSecret("");
                                }}
                                class="px-1.5 text-2xs font-medium text-fg-muted hover:text-fg cursor-pointer shrink-0"
                              >
                                Cancel
                              </button>
                            </Show>
                          </div>
                        </Show>
                      </div>
                    </div>
                  </Collapse>
                </div>
              </div>
            }
          >
            <div class="space-y-3">
              <div class="space-y-1">
                <label for={`${fieldPrefix}-command`} class="block text-xs font-medium text-fg">Command</label>
                <input id={`${fieldPrefix}-command`}
                  type="text"
                  required
                  value={command()}
                  onInput={(e) => setCommand(e.currentTarget.value)}
                  placeholder="e.g. npx, node, uvx, or /usr/local/bin/my-mcp"
                  class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                />
              </div>

              <div class="space-y-1.5">
                <label for={`${fieldPrefix}-args`} class="block text-xs font-medium text-fg">Arguments</label>
                <div class="flex items-center gap-1.5">
                  <input id={`${fieldPrefix}-args`}
                    type="text"
                    value={argInput()}
                    onInput={(e) => setArgInput(e.currentTarget.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" && !e.isComposing) {
                        e.preventDefault();
                        addArg();
                      }
                    }}
                    placeholder="Add argument and press Enter (e.g. -y or @modelcontextprotocol/server-filesystem)"
                    class="h-7 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                  />
                  <Button variant="secondary" size="xs" disabled={!argInput().trim()} onClick={addArg}>
                    Add
                  </Button>
                </div>
                <Show when={args().length > 0}>
                  <div class="flex flex-wrap gap-1.5 pt-0.5">
                    <For each={args()}>
                      {(arg, idx) => (
                        <span class="inline-flex items-center gap-1 rounded-md border border-border-strong/75 bg-surface-muted/75 pl-2 pr-1 py-0.5 font-mono text-2xs text-fg">
                          <span class="max-w-60 truncate whitespace-pre" data-rc-tip={JSON.stringify(arg)}>{arg || '""'}</span>
                          <button
                            type="button"
                            onClick={() => setArgs((prev) => prev.filter((_, i) => i !== idx()))}
                            class="inline-flex h-4 w-4 items-center justify-center rounded text-fg-muted hover:text-danger cursor-pointer"
                            aria-label={`Remove argument ${arg}`}
                          >
                            <Iconify icon="iconoven:close" size={11} />
                          </button>
                        </span>
                      )}
                    </For>
                  </div>
                </Show>
              </div>

              <div class="space-y-1">
                <label for={`${fieldPrefix}-cwd`} class="block text-xs font-medium text-fg">Working directory (optional)</label>
                <input id={`${fieldPrefix}-cwd`}
                  type="text"
                  value={cwd()}
                  onInput={(e) => setCwd(e.currentTarget.value)}
                  placeholder="/path/to/working/dir"
                  class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                />
              </div>

              {renderKeyValSection({
                kind: "env",
                label: "Environment variables",
                rows: envRows,
                setRows: setEnvRows,
                keyPlaceholder: "API_KEY",
                valuePlaceholder: "value",
                addLabel: "Add variable",
              })}
            </div>
          </Show>

          {/* Advanced tool loading, timeout & network policy */}
          <div class="rounded-xl border border-border-subtle bg-surface-subtle/30 overflow-hidden">
            <button
              type="button"
              onClick={() => setAdvancedOpen((v) => !v)}
              aria-expanded={advancedOpen()}
              class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg hover:bg-surface-subtle/70 transition-colors cursor-pointer"
            >
              <span class="inline-flex items-center gap-1.5">
                <Iconify icon="iconoven:sliders" size={13} class="text-fg-muted" />
                <span>
                  {transport() === "streamable-http"
                    ? "Advanced (timeout, tool loading, and network)"
                    : "Advanced (timeout and tool loading)"}
                </span>
              </span>
              <Iconify
                icon="iconoven:chevron-right"
                size={13}
                class={`text-fg-muted transition-transform ${advancedOpen() ? "rotate-90" : ""}`}
              />
            </button>
            <Collapse open={advancedOpen()}>
              <div
                ref={advancedEl}
                class="border-t border-border-subtle p-3 space-y-3 bg-surface"
              >
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 items-start">
                  <div class="space-y-1">
                    <label for={`${fieldPrefix}-timeout`} class="block text-xs font-medium text-fg">
                      Timeout (seconds)
                    </label>
                    <input id={`${fieldPrefix}-timeout`}
                      type="number"
                      value={timeoutSeconds()}
                      onInput={(e) => setTimeoutSeconds(e.currentTarget.value)}
                      placeholder="300 (default; -1 disables)"
                      class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                    <p class="text-2xs text-fg-muted">Per-request limit (300s default, -1 disables)</p>
                  </div>
                  <div class="space-y-1">
                    <span class="block text-xs font-medium text-fg">Tool loading</span>
                    <div class="flex h-8 items-center justify-between gap-2 rounded-control border border-border-subtle bg-surface-subtle/50 px-2.5">
                      <span
                        class="text-xs text-fg-secondary truncate"
                        data-rc-tip="On demand by default to save context tokens"
                      >
                        Preload by default
                      </span>
                      <Switch
                        checked={defaultEager()}
                        ariaLabel="Default eager tool loading"
                        onChange={setDefaultEager}
                      />
                    </div>
                    <p class="text-2xs text-fg-muted">
                      {defaultEager()
                        ? "Preloads new tools; per-tool overrides apply"
                        : "On demand by default; per-tool overrides apply"}
                    </p>
                  </div>
                </div>
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div class="space-y-1">
                    <label for={`${fieldPrefix}-allow`} class="block text-xs font-medium text-fg">
                      Enabled tools allowlist
                    </label>
                    <input id={`${fieldPrefix}-allow`}
                      type="text"
                      value={enabledToolsText()}
                      onInput={(e) => setEnabledToolsText(e.currentTarget.value)}
                      placeholder="tool_a, tool_b"
                      class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                  </div>
                  <div class="space-y-1">
                    <label for={`${fieldPrefix}-deny`} class="block text-xs font-medium text-fg">
                      Disabled tools denylist
                    </label>
                    <input id={`${fieldPrefix}-deny`}
                      type="text"
                      value={disabledToolsText()}
                      onInput={(e) => setDisabledToolsText(e.currentTarget.value)}
                      placeholder="delete_all"
                      class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                  </div>
                </div>
                <Show when={transport() === "streamable-http"}>
                  <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                    <div class="flex items-center justify-between gap-2 py-1.5">
                      <div>
                        <span class="block text-xs font-medium text-fg">Allow loopback</span>
                        <span class="block text-2xs text-fg-muted">Permit localhost / 127.0.0.1</span>
                      </div>
                      <Switch
                        checked={allowLoopback()}
                        ariaLabel="Allow loopback connections"
                        onChange={setAllowLoopback}
                      />
                    </div>
                    <div class="flex items-center justify-between gap-2 py-1.5">
                      <div>
                        <span class="block text-xs font-medium text-fg">Allow private LAN</span>
                        <span class="block text-2xs text-fg-muted">Permit RFC1918 / LAN hosts</span>
                      </div>
                      <Switch
                        checked={allowPrivateLAN()}
                        ariaLabel="Allow private LAN connections"
                        onChange={setAllowPrivateLAN}
                      />
                    </div>
                  </div>
                </Show>
              </div>
            </Collapse>
          </div>
        </div>
      </Show>

      <Show when={formError()}>
        <div ref={revealFormResult}>
          <Alert tone="danger">{formError()}</Alert>
        </div>
      </Show>

      <Show when={!props.hideActions}>
        <div class="rc-inventory-footer flex items-center justify-end gap-2">
          <Show when={props.onCancel}>
            <Button variant="secondary" size="sm" disabled={submitting()} onClick={props.onCancel}>
              Cancel
            </Button>
          </Show>
          <Button
            type="submit"
            variant="primary"
            size="sm"
            loading={submitting()}
            disabled={saveDisabled()}
          >
            {props.mode === "edit" ? "Save server" : "Add MCP server"}
          </Button>
        </div>
      </Show>
    </form>
  );
}
