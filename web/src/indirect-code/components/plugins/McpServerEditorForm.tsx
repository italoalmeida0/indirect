import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { Alert, Switch } from "../../../ds/components/controls";
import { Button } from "../../../ds/components/button";
import { Collapse } from "../../../ds/components/overlay";
import { SegmentedControl } from "../../../ds/components/segmented";
import { press } from "../../../ds/motion/press";
import { usePluginsCtx, useSession } from "../../ctx";
import type { McpServerDetail } from "../../types";

interface KeyValRow {
  id: string;
  key: string;
  value: string;
  isSecret: boolean;
  configured: boolean;
  replacing: boolean;
  revealed: boolean;
}

const SERVER_NAME_RE = /^[a-z0-9]+(?:-[a-z0-9]+)*$/;
const SECRET_SENTINEL = "__INDIRECT_SECRET_SAVED__";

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

export interface McpServerEditorFormProps {
  mode: "add" | "edit";
  initial?: McpServerDetail | null;
  hostOnline: () => boolean;
  onSaved?: (serverName: string) => void;
  onCancel?: () => void;
}

export function McpServerEditorForm(props: McpServerEditorFormProps) {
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
  const [oauthClientSecret, setOauthClientSecret] = createSignal("");
  const [oauthSecretConfigured, setOauthSecretConfigured] = createSignal(false);
  const [oauthSecretReplacing, setOauthSecretReplacing] = createSignal(false);
  const [oauthSecretRevealed, setOauthSecretRevealed] = createSignal(false);

  // common & advanced fields
  const [timeoutSeconds, setTimeoutSeconds] = createSignal("");
  const [advancedOpen, setAdvancedOpen] = createSignal(false);
  const [enabledToolsText, setEnabledToolsText] = createSignal("");
  const [disabledToolsText, setDisabledToolsText] = createSignal("");
  const [defaultEager, setDefaultEager] = createSignal(false);

  // raw JSON editor
  const [rawJson, setRawJson] = createSignal("");
  const [jsonError, setJsonError] = createSignal("");
  const [jsonWarning, setJsonWarning] = createSignal("");

  const [submitting, setSubmitting] = createSignal(false);
  const [formError, setFormError] = createSignal("");

  let hydratedId = "";
  createEffect(() => {
    const init = props.initial;
    if (!init || hydratedId === init.id) return;
    hydratedId = init.id;
    setScope(init.scope === "workspace" ? "workspace" : "global");
    setServerName(init.name);
    setTransport(init.transport);
    setCommand(init.command || "");
    setArgs(init.args ? [...init.args] : []);
    setCwd(init.cwd || "");
    setEnvRows(
      (init.env ?? []).map((row) => ({
        id: makeRowId(),
        key: row.key,
        value: row.isSecret ? "" : row.value || "",
        isSecret: row.isSecret,
        configured: row.configured,
        replacing: false,
        revealed: false,
      })),
    );
    setServerUrl(init.url || "");
    setHeaderRows(
      (init.headers ?? []).map((row) => ({
        id: makeRowId(),
        key: row.key,
        value: row.isSecret ? "" : row.value || "",
        isSecret: row.isSecret,
        configured: row.configured,
        replacing: false,
        revealed: false,
      })),
    );
    setOauthClientId(init.oauthClientId || "");
    setOauthClientSecret("");
    setOauthSecretConfigured(Boolean(init.hasOauthClientSecret));
    setOauthSecretReplacing(false);
    setOauthOpen(Boolean(init.oauthClientId || init.hasOauthClientSecret));
    setTimeoutSeconds(
      typeof init.timeoutSeconds === "number" && init.timeoutSeconds !== 0
        ? String(init.timeoutSeconds)
        : "",
    );
  });

  const legacySseHint = createMemo(() => {
    const u = serverUrl().trim().toLowerCase();
    if (!u) return "";
    if (/\/sse(?:$|[/?#])/.test(u)) {
      return "This URL looks like legacy HTTP+SSE (2024-11-05). Indirect Code uses Streamable HTTP (2025-03-26). For legacy SSE servers, use a stdio bridge such as: npx -y mcp-remote <url>.";
    }
    return "";
  });

  const nameError = createMemo(() => {
    const n = serverName().trim();
    if (!n) return "";
    if (!SERVER_NAME_RE.test(n)) {
      return "Use lowercase kebab-case (letters, numbers, and hyphens, e.g. github-tools).";
    }
    return "";
  });

  function buildPayloadFromVisual(): {
    config: Record<string, unknown>;
    secrets: Record<string, string | null>;
  } {
    const secrets: Record<string, string | null> = {};
    const cfg: Record<string, unknown> = {};

    if (transport() === "stdio") {
      cfg.command = command().trim();
      const cleanedArgs = args().map((a) => a.trim()).filter((a) => a.length > 0);
      if (cleanedArgs.length > 0) cfg.args = cleanedArgs;
      if (cwd().trim()) cfg.cwd = cwd().trim();
      const envObj: Record<string, string> = {};
      for (const row of envRows()) {
        const k = row.key.trim();
        if (!k) continue;
        if (row.isSecret) {
          envObj[k] = `\${${k}}`;
          if (row.replacing || !row.configured) {
            if (row.value.length > 0) secrets[k] = row.value;
          }
        } else {
          envObj[k] = row.value;
        }
      }
      if (Object.keys(envObj).length > 0) cfg.env = envObj;
    } else {
      cfg.serverUrl = serverUrl().trim();
      const headersObj: Record<string, string> = {};
      for (const row of headerRows()) {
        const k = row.key.trim();
        if (!k) continue;
        if (row.isSecret) {
          const varName = `HEADER_${k.replace(/[^a-zA-Z0-9]+/g, "_").toUpperCase()}`;
          headersObj[k] = `\${${varName}}`;
          if (row.replacing || !row.configured) {
            if (row.value.length > 0) secrets[varName] = row.value;
          }
        } else {
          headersObj[k] = row.value;
        }
      }
      if (Object.keys(headersObj).length > 0) cfg.headers = headersObj;
      if (oauthClientId().trim() || oauthSecretConfigured() || oauthClientSecret().trim()) {
        const oauth: Record<string, string> = {};
        if (oauthClientId().trim()) oauth.clientId = oauthClientId().trim();
        if (oauthClientSecret().trim()) {
          oauth.clientSecret = "${OAUTH_CLIENT_SECRET}";
          secrets.OAUTH_CLIENT_SECRET = oauthClientSecret().trim();
        } else if (oauthSecretConfigured() && !oauthSecretReplacing()) {
          oauth.clientSecret = "${OAUTH_CLIENT_SECRET}";
        }
        if (Object.keys(oauth).length > 0) cfg.oauth = oauth;
      }
    }

    const parsedTimeout = timeoutSeconds().trim() ? Number(timeoutSeconds().trim()) : NaN;
    if (Number.isInteger(parsedTimeout) && parsedTimeout !== 0) {
      cfg.timeoutSeconds = parsedTimeout;
    }
    const en = splitCsv(enabledToolsText());
    if (en.length > 0) cfg.enabledTools = en;
    const dis = splitCsv(disabledToolsText());
    if (dis.length > 0) cfg.disabledTools = dis;
    if (defaultEager()) cfg.defaultEager = true;

    return { config: cfg, secrets };
  }

  function syncVisualToRawJson() {
    const { config } = buildPayloadFromVisual();
    const displayCfg: Record<string, unknown> = { ...config };
    // Never leak new secret plaintext accidentally if switching back & forth;
    // visual secret inputs use ${VAR} placeholders already.
    if (
      displayCfg.oauth &&
      typeof displayCfg.oauth === "object" &&
      (displayCfg.oauth as Record<string, unknown>).clientSecret === "${OAUTH_CLIENT_SECRET}"
    ) {
      displayCfg.oauth = {
        ...(displayCfg.oauth as Record<string, unknown>),
        clientSecret: SECRET_SENTINEL,
      };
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
          "Legacy keys 'sseUrl' and 'httpUrl' are not supported. Use 'serverUrl' for Streamable HTTP (2025-03-26) or a stdio bridge.",
        );
      }
      return obj;
    } catch (err) {
      setJsonError(err instanceof Error ? err.message : "Invalid JSON syntax");
      return null;
    }
  }

  function applyRawJsonToVisual(text: string): boolean {
    const obj = validateRawJsonText(text);
    if (!obj) return false;
    if (typeof obj.serverUrl === "string" || typeof obj.url === "string") {
      setTransport("streamable-http");
      setServerUrl(String(obj.serverUrl ?? obj.url ?? ""));
      if (obj.headers && typeof obj.headers === "object" && !Array.isArray(obj.headers)) {
        setHeaderRows(
          Object.entries(obj.headers as Record<string, unknown>).map(([k, v]) => {
            const val = String(v ?? "");
            const isRef = /^\$\{[A-Za-z0-9_]+\}$/.test(val);
            return {
              id: makeRowId(),
              key: k,
              value: isRef ? "" : val,
              isSecret: isRef || /authorization|token|secret|api-key/i.test(k),
              configured: isRef,
              replacing: false,
              revealed: false,
            };
          }),
        );
      }
      if (obj.oauth && typeof obj.oauth === "object") {
        const oa = obj.oauth as Record<string, unknown>;
        setOauthClientId(typeof oa.clientId === "string" ? oa.clientId : "");
        if (typeof oa.clientSecret === "string" && oa.clientSecret !== SECRET_SENTINEL) {
          setOauthClientSecret(oa.clientSecret);
          setOauthSecretReplacing(true);
        }
        setOauthOpen(true);
      }
    } else {
      setTransport("stdio");
      if (typeof obj.command === "string") setCommand(obj.command);
      if (Array.isArray(obj.args)) setArgs(obj.args.map(String));
      if (typeof obj.cwd === "string") setCwd(obj.cwd);
      if (obj.env && typeof obj.env === "object" && !Array.isArray(obj.env)) {
        setEnvRows(
          Object.entries(obj.env as Record<string, unknown>).map(([k, v]) => {
            const val = String(v ?? "");
            const isRef = /^\$\{[A-Za-z0-9_]+\}$/.test(val);
            return {
              id: makeRowId(),
              key: k,
              value: isRef ? "" : val,
              isSecret: isRef || /token|secret|key|password/i.test(k),
              configured: isRef,
              replacing: false,
              revealed: false,
            };
          }),
        );
      }
    }
    if (typeof obj.timeoutSeconds === "number") {
      setTimeoutSeconds(String(obj.timeoutSeconds));
    }
    if (Array.isArray(obj.enabledTools)) {
      setEnabledToolsText(obj.enabledTools.map(String).join(", "));
    }
    if (Array.isArray(obj.disabledTools)) {
      setDisabledToolsText(obj.disabledTools.map(String).join(", "));
    }
    setDefaultEager(Boolean(obj.defaultEager));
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
    setFormError("");
    const name = serverName().trim();
    if (!name || !SERVER_NAME_RE.test(name)) {
      setFormError("Enter a valid kebab-case server name.");
      return;
    }

    let config: Record<string, unknown>;
    let secrets: Record<string, string | null> = {};

    if (editorMode() === "json") {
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
      if (
        config.oauth &&
        typeof config.oauth === "object" &&
        (config.oauth as Record<string, unknown>).clientSecret === SECRET_SENTINEL
      ) {
        config.oauth = {
          ...(config.oauth as Record<string, unknown>),
          clientSecret: "${OAUTH_CLIENT_SECRET}",
        };
      }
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
    }

    setSubmitting(true);
    try {
      const res = await p.upsertMcpServer({
        scope: scope(),
        workspacePath: scope() === "workspace" ? currentProject()?.path : undefined,
        serverName: name,
        config,
        secrets,
      });
      if (res.ok) {
        props.onSaved?.(name);
      } else if (res.error) {
        setFormError(res.error);
      }
    } finally {
      setSubmitting(false);
    }
  };

  const renderKeyValSection = (opts: {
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
          <Iconify icon="lucide:plus" size={11} />
          <span>{opts.addLabel}</span>
        </button>
      </div>
      <Show when={opts.rows().length > 0}>
        <div class="space-y-1.5">
          <For each={opts.rows()}>
            {(row) => {
              const update = (patch: Partial<KeyValRow>) =>
                opts.setRows((prev) =>
                  prev.map((item) => (item.id === row.id ? { ...item, ...patch } : item)),
                );
              const remove = () =>
                opts.setRows((prev) => prev.filter((item) => item.id !== row.id));
              return (
                <div class="flex flex-col sm:flex-row sm:items-center gap-1.5 rounded-lg border border-border bg-surface-subtle p-2">
                  <input
                    type="text"
                    aria-label={`${opts.label} key`}
                    value={row.key}
                    onInput={(e) => update({ key: e.currentTarget.value })}
                    placeholder={opts.keyPlaceholder}
                    class="h-7 sm:w-40 rounded-control border border-border-strong bg-surface px-2 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                  />
                  <Show
                    when={!(row.isSecret && row.configured && !row.replacing)}
                    fallback={
                      <div class="flex h-7 flex-1 items-center justify-between gap-2 rounded-control border border-border bg-surface px-2.5 text-2xs">
                        <span class="inline-flex items-center gap-1.5 text-fg-muted">
                          <Iconify icon="lucide:lock" size={11} class="text-success shrink-0" />
                          <span>Configured (hidden)</span>
                        </span>
                        <button
                          type="button"
                          onClick={() => update({ replacing: true, value: "" })}
                          class="text-accent hover:underline cursor-pointer font-medium"
                        >
                          Replace
                        </button>
                      </div>
                    }
                  >
                    <div class="flex flex-1 items-center gap-1 min-w-0">
                      <input
                        type={row.isSecret && !row.revealed ? "password" : "text"}
                        aria-label={`${opts.label} value`}
                        autocomplete="off"
                        value={row.value}
                        onInput={(e) => update({ value: e.currentTarget.value })}
                        placeholder={row.isSecret ? "Secret value" : opts.valuePlaceholder}
                        class="h-7 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                      />
                      <Show when={row.isSecret}>
                        <button
                          type="button"
                          onClick={() => update({ revealed: !row.revealed })}
                          class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:text-fg"
                          aria-label={row.revealed ? "Hide value" : "Reveal value"}
                        >
                          <Iconify icon={row.revealed ? "lucide:eye-off" : "lucide:eye"} size={13} />
                        </button>
                      </Show>
                    </div>
                  </Show>
                  <div class="flex items-center justify-end gap-1.5 shrink-0">
                    <button
                      type="button"
                      aria-pressed={row.isSecret}
                      onClick={() => update({ isSecret: !row.isSecret })}
                      class={`inline-flex h-7 items-center gap-1 rounded-control border px-2 text-2xs font-medium transition-colors cursor-pointer ${
                        row.isSecret
                          ? "border-accent/40 bg-accent-subtle text-accent"
                          : "border-border bg-surface text-fg-muted hover:text-fg"
                      }`}
                      data-rc-tip="Store value in encrypted host secret store (never shown again)"
                    >
                      <Iconify icon="lucide:lock" size={11} />
                      <span>Secret</span>
                    </button>
                    <button
                      type="button"
                      onClick={remove}
                      class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:bg-danger-subtle hover:text-danger"
                      aria-label="Remove entry"
                    >
                      <Iconify icon="lucide:trash-2" size={13} />
                    </button>
                  </div>
                </div>
              );
            }}
          </For>
        </div>
      </Show>
    </div>
  );

  return (
    <form onSubmit={(e) => void handleSubmit(e)} class="space-y-4">
      <div class="flex items-center justify-between gap-3 flex-wrap">
        <SegmentedControl
          size="sm"
          label="MCP editor mode"
          value={editorMode()}
          onChange={switchEditorMode}
          options={[
            { value: "visual" as const, label: "Visual form" },
            { value: "json" as const, label: "Raw JSON" },
          ]}
        />
        <Show when={props.mode === "add" && hasWorkspace()}>
          <SegmentedControl
            size="sm"
            label="MCP server scope"
            value={scope()}
            onChange={setScope}
            options={[
              { value: "global" as const, label: "Global" },
              { value: "workspace" as const, label: `Workspace (${currentProject()!.name})` },
            ]}
          />
        </Show>
      </div>

      {/* Server name */}
      <div class="space-y-1">
        <label class="block text-xs font-medium text-fg">Server name</label>
        <input
          type="text"
          required
          disabled={props.mode === "edit"}
          value={serverName()}
          onInput={(e) => {
            setServerName(e.currentTarget.value);
            if (formError()) setFormError("");
          }}
          placeholder="e.g. github or postgres-local"
          class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none disabled:opacity-60"
        />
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
                <Iconify icon="lucide:braces" size={11} />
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
                    ? "border-accent bg-accent-subtle/40 text-fg"
                    : "border-border bg-surface hover:border-border-strong hover:bg-surface-subtle text-fg-secondary"
                }`}
              >
                <Iconify
                  icon="lucide:terminal"
                  size={15}
                  class={`mt-0.5 shrink-0 ${transport() === "stdio" ? "text-accent" : "text-fg-muted"}`}
                />
                <span class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Local command (stdio)</span>
                  <span class="block text-2xs text-fg-muted mt-0.5">
                    Spawn a local process on the host over stdin/stdout.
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
                    ? "border-accent bg-accent-subtle/40 text-fg"
                    : "border-border bg-surface hover:border-border-strong hover:bg-surface-subtle text-fg-secondary"
                }`}
              >
                <Iconify
                  icon="lucide:globe"
                  size={15}
                  class={`mt-0.5 shrink-0 ${transport() === "streamable-http" ? "text-accent" : "text-fg-muted"}`}
                />
                <span class="min-w-0">
                  <span class="block text-xs font-medium text-fg">Remote (Streamable HTTP)</span>
                  <span class="block text-2xs text-fg-muted mt-0.5">
                    Connect to an MCP 2025-03-26 endpoint with optional OAuth.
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
                  <label class="block text-xs font-medium text-fg">Server URL</label>
                  <input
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
                  label: "HTTP headers",
                  rows: headerRows,
                  setRows: setHeaderRows,
                  keyPlaceholder: "Authorization",
                  valuePlaceholder: "Bearer …",
                  addLabel: "Add header",
                })}

                {/* Optional manual OAuth credentials */}
                <div class="rounded-lg border border-border bg-surface-subtle overflow-hidden">
                  <button
                    type="button"
                    onClick={() => setOauthOpen((v) => !v)}
                    aria-expanded={oauthOpen()}
                    class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg cursor-pointer"
                  >
                    <span class="inline-flex items-center gap-1.5">
                      <Iconify icon="lucide:key-round" size={13} class="text-fg-muted" />
                      <span>Manual OAuth credentials (optional)</span>
                    </span>
                    <Iconify
                      icon="lucide:chevron-right"
                      size={13}
                      class={`text-fg-muted transition-transform ${oauthOpen() ? "rotate-90" : ""}`}
                    />
                  </button>
                  <Collapse open={oauthOpen()}>
                    <div class="border-t border-border-subtle p-3 space-y-2.5 bg-surface">
                      <p class="text-2xs text-fg-muted">
                        Leave empty to use automatic OAuth discovery (CIMD or Dynamic Client Registration).
                      </p>
                      <div class="space-y-1">
                        <label class="block text-2xs font-medium text-fg">Client ID</label>
                        <input
                          type="text"
                          value={oauthClientId()}
                          onInput={(e) => setOauthClientId(e.currentTarget.value)}
                          placeholder="oauth-client-id"
                          class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                        />
                      </div>
                      <div class="space-y-1">
                        <label class="block text-2xs font-medium text-fg">Client secret (optional)</label>
                        <Show
                          when={!(oauthSecretConfigured() && !oauthSecretReplacing())}
                          fallback={
                            <div class="flex h-7 items-center justify-between gap-2 rounded-control border border-border bg-surface-subtle px-2.5 text-2xs">
                              <span class="inline-flex items-center gap-1.5 text-fg-muted">
                                <Iconify icon="lucide:lock" size={11} class="text-success" />
                                <span>Configured (hidden)</span>
                              </span>
                              <button
                                type="button"
                                onClick={() => setOauthSecretReplacing(true)}
                                class="text-accent hover:underline cursor-pointer font-medium"
                              >
                                Replace
                              </button>
                            </div>
                          }
                        >
                          <div class="flex items-center gap-1">
                            <input
                              type={oauthSecretRevealed() ? "text" : "password"}
                              autocomplete="off"
                              value={oauthClientSecret()}
                              onInput={(e) => setOauthClientSecret(e.currentTarget.value)}
                              placeholder="Confidential client secret"
                              class="h-7 min-w-0 flex-1 rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                            />
                            <button
                              type="button"
                              onClick={() => setOauthSecretRevealed((v) => !v)}
                              class="ui-icon-button h-7 w-7 rounded-control text-fg-muted hover:text-fg"
                              aria-label={oauthSecretRevealed() ? "Hide secret" : "Reveal secret"}
                            >
                              <Iconify icon={oauthSecretRevealed() ? "lucide:eye-off" : "lucide:eye"} size={13} />
                            </button>
                          </div>
                        </Show>
                      </div>
                    </div>
                  </Collapse>
                </div>
              </div>
            }
          >
            <div class="space-y-3.5">
              <div class="space-y-1">
                <label class="block text-xs font-medium text-fg">Command</label>
                <input
                  type="text"
                  required
                  value={command()}
                  onInput={(e) => setCommand(e.currentTarget.value)}
                  placeholder="e.g. npx, node, uvx, or /usr/local/bin/my-mcp"
                  class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                />
              </div>

              <div class="space-y-1.5">
                <label class="block text-xs font-medium text-fg">Arguments</label>
                <div class="flex items-center gap-1.5">
                  <input
                    type="text"
                    value={argInput()}
                    onInput={(e) => setArgInput(e.currentTarget.value)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter") {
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
                        <span class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle pl-2 pr-1 py-0.5 font-mono text-2xs text-fg">
                          <span class="max-w-60 truncate">{arg}</span>
                          <button
                            type="button"
                            onClick={() => setArgs((prev) => prev.filter((_, i) => i !== idx()))}
                            class="inline-flex h-4 w-4 items-center justify-center rounded text-fg-muted hover:text-danger cursor-pointer"
                            aria-label={`Remove argument ${arg}`}
                          >
                            <Iconify icon="lucide:x" size={11} />
                          </button>
                        </span>
                      )}
                    </For>
                  </div>
                </Show>
              </div>

              <div class="space-y-1">
                <label class="block text-xs font-medium text-fg">Working directory (optional)</label>
                <input
                  type="text"
                  value={cwd()}
                  onInput={(e) => setCwd(e.currentTarget.value)}
                  placeholder="/path/to/working/dir"
                  class="h-8 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                />
              </div>

              {renderKeyValSection({
                label: "Environment variables",
                rows: envRows,
                setRows: setEnvRows,
                keyPlaceholder: "API_KEY",
                valuePlaceholder: "value",
                addLabel: "Add variable",
              })}
            </div>
          </Show>

          {/* Advanced tool loading & timeout */}
          <div class="rounded-lg border border-border bg-surface-subtle overflow-hidden">
            <button
              type="button"
              onClick={() => setAdvancedOpen((v) => !v)}
              aria-expanded={advancedOpen()}
              class="flex w-full items-center justify-between gap-2 px-3 py-2 text-left text-xs font-medium text-fg-secondary hover:text-fg cursor-pointer"
            >
              <span class="inline-flex items-center gap-1.5">
                <Iconify icon="lucide:sliders-horizontal" size={13} class="text-fg-muted" />
                <span>Advanced (timeout and tool loading)</span>
              </span>
              <Iconify
                icon="lucide:chevron-right"
                size={13}
                class={`text-fg-muted transition-transform ${advancedOpen() ? "rotate-90" : ""}`}
              />
            </button>
            <Collapse open={advancedOpen()}>
              <div class="border-t border-border-subtle p-3 space-y-3 bg-surface">
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div class="space-y-1">
                    <label class="block text-2xs font-medium text-fg">Timeout (seconds)</label>
                    <input
                      type="number"
                      value={timeoutSeconds()}
                      onInput={(e) => setTimeoutSeconds(e.currentTarget.value)}
                      placeholder="300 (default; -1 disables)"
                      class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                  </div>
                  <div class="flex items-center justify-between gap-2 rounded-lg border border-border bg-surface-subtle px-2.5 py-1.5">
                    <div>
                      <span class="block text-2xs font-medium text-fg">Eager tool loading</span>
                      <span class="block text-2xs text-fg-muted">Lazy by default to save tokens</span>
                    </div>
                    <Switch
                      checked={defaultEager()}
                      ariaLabel="Default eager tool loading"
                      onChange={setDefaultEager}
                    />
                  </div>
                </div>
                <div class="grid grid-cols-1 sm:grid-cols-2 gap-3">
                  <div class="space-y-1">
                    <label class="block text-2xs font-medium text-fg">Enabled tools allowlist (optional)</label>
                    <input
                      type="text"
                      value={enabledToolsText()}
                      onInput={(e) => setEnabledToolsText(e.currentTarget.value)}
                      placeholder="tool_a, tool_b"
                      class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                  </div>
                  <div class="space-y-1">
                    <label class="block text-2xs font-medium text-fg">Disabled tools denylist (optional)</label>
                    <input
                      type="text"
                      value={disabledToolsText()}
                      onInput={(e) => setDisabledToolsText(e.currentTarget.value)}
                      placeholder="delete_all"
                      class="h-7 w-full rounded-control border border-border-strong bg-surface px-2.5 font-mono text-xs text-fg placeholder:font-sans placeholder:text-fg-muted focus:border-accent focus:outline-none"
                    />
                  </div>
                </div>
              </div>
            </Collapse>
          </div>
        </div>
      </Show>

      <Show when={formError()}>
        <Alert tone="danger">{formError()}</Alert>
      </Show>

      <div class="flex items-center justify-end gap-2 pt-1">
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
          disabled={!props.hostOnline() || Boolean(nameError()) || (editorMode() === "json" && Boolean(jsonError()))}
        >
          {props.mode === "edit" ? "Save server" : "Add MCP server"}
        </Button>
      </div>
    </form>
  );
}
