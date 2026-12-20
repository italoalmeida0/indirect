import { For, Show, useContext } from "solid-js";
import { Icon as Iconify } from "../../../components/icon";
import { CopyButton } from "../../../ds/components/tabs";
import { press } from "../../../ds/motion/press";
import { ModalCtx, PluginsCtx, UICtx } from "../../ctx";
import type { LightboxItem } from "../../hooks/useImageLightbox";
import { isMcpToolName, parseMcpCallMeta, parseMcpResourcesList } from "../../utils/mcpTools";
import { CodeBlock } from "../CodeBlock";
import { StreamingMarkdown } from "../StreamingMarkdown";
import type { ToolPartProps } from "./toolUnitModel";

function looksLikeJson(raw: string): boolean {
  const s = raw.trim();
  if (!s) return false;
  if (!(s.startsWith("{") && s.endsWith("}")) && !(s.startsWith("[") && s.endsWith("]"))) {
    return false;
  }
  try {
    JSON.parse(s);
    return true;
  } catch {
    return false;
  }
}

function looksLikeProseOrMarkdown(raw: string): boolean {
  const s = raw.trim();
  if (!s || looksLikeJson(s)) return false;
  if (/(?:^|\n)(?:#{1,6}\s+|(?:[-*+]|\d+\.)\s+|>\s+|```)/.test(s)) return true;
  const lines = s.split(/\r?\n/).filter((l) => l.trim().length > 0);
  if (lines.length === 0) return false;
  return lines.some(
    (l) =>
      l.length >= 80 &&
      /\s/.test(l) &&
      !/^\s*(?:at\s+|[{[\]|+]|---|\+\+\+|@@|\d+:\s)/.test(l),
  );
}

function compactJsonString(raw: string): string | null {
  const s = raw.trim();
  if (!s) return null;
  try {
    return JSON.stringify(JSON.parse(s));
  } catch {
    return null;
  }
}

export function ToolMcpBodies(props: ToolPartProps) {
  const ui = useContext(UICtx);
  const plugins = useContext(PluginsCtx);
  const modal = useContext(ModalCtx);
  const name = () => props.m.name();
  const isMcp = () => isMcpToolName(name());
  const details = () => props.u.result?.toolDetails as Record<string, unknown> | undefined;
  const meta = () => parseMcpCallMeta(name(), props.m.args(), details());

  const resolvedServerId = () => {
    const explicit = meta().serverId;
    if (explicit) return explicit;
    const srvName = meta().serverName;
    if (!srvName) return "";
    const list = plugins?.mcps?.() ?? [];
    const byId = list.find((m) => m.id === srvName);
    if (byId) return byId.id;
    const byNameAuth = list.find(
      (m) => m.name === srvName && (m.status === "auth_needed" || m.authStatus === "auth_needed"),
    );
    if (byNameAuth) return byNameAuth.id;
    const byName = list.find((m) => m.name === srvName);
    return byName?.id ?? srvName;
  };

  const outputText = () =>
    props.m.isDetachedBg()
      ? props.m.bgDisplayOutput()
      : props.m.output() || props.m.prog() || "";

  const uiResourceUri = () => {
    const d = details();
    const raw = d?.uiResourceUri ?? d?.ui_resource_uri;
    return typeof raw === "string" && raw.trim() ? raw.trim() : "";
  };

  const structuredContentJson = () => {
    const d = details();
    const raw = d?.structuredContent ?? d?.structured_content;
    if (raw === undefined || raw === null) return "";
    let formatted: string;
    let compact: string | null = null;
    if (typeof raw === "string") {
      const trimmed = raw.trim();
      if (!trimmed) return "";
      try {
        const parsed = JSON.parse(trimmed);
        formatted = JSON.stringify(parsed, null, 2);
        compact = JSON.stringify(parsed);
      } catch {
        formatted = trimmed;
      }
    } else {
      try {
        formatted = JSON.stringify(raw, null, 2);
        compact = JSON.stringify(raw);
      } catch {
        formatted = String(raw);
      }
    }
    if (!formatted) return "";
    const out = outputText().trim();
    if (out) {
      if (out === formatted.trim()) return "";
      const outCompact = compactJsonString(out);
      if (compact !== null && outCompact !== null && outCompact === compact) {
        return "";
      }
    }
    return formatted;
  };

  const formattedInputArgs = () => {
    const obj = meta().argumentsObj;
    if (obj === undefined || obj === null) return "";
    if (typeof obj === "string") return obj.trim();
    if (typeof obj === "object" && Object.keys(obj as Record<string, unknown>).length === 0) {
      return "";
    }
    try {
      return JSON.stringify(obj, null, 2);
    } catch {
      return String(obj);
    }
  };

  const resources = () =>
    meta().kind === "list_resources" && !props.u.result?.isError
      ? parseMcpResourcesList(outputText(), details())
      : [];

  const images = () => {
    const raw = details()?.images;
    if (!Array.isArray(raw)) return [] as Array<{ mime: string; dataUrl: string }>;
    const out: Array<{ mime: string; dataUrl: string }> = [];
    for (const item of raw) {
      if (!item || typeof item !== "object") continue;
      const rec = item as Record<string, unknown>;
      const mime = String(rec.mimeType ?? rec.mime_type ?? rec.mime ?? "").toLowerCase();
      const data = typeof rec.data === "string" ? rec.data.trim() : "";
      if (data && /^image\/(?:png|jpeg|jpg|webp|gif)$/.test(mime)) {
        out.push({ mime, dataUrl: `data:${mime};base64,${data}` });
      }
    }
    return out;
  };

  const isJsonOutput = () => looksLikeJson(outputText());
  const isProseOutput = () =>
    !isJsonOutput() && meta().kind !== "tool_schema" && looksLikeProseOrMarkdown(outputText());
  const isAuthError = () =>
    Boolean(props.u.result?.isError && (meta().authNeeded || /auth_needed|unauthorized|sign in/i.test(outputText())));

  return (
    <Show
      when={
        props.m.name() === "call_mcp_tool" ||
        props.m.name() === "list_resources" ||
        props.m.name() === "read_resource" ||
        props.m.name() === "mcp_tool_schema" ||
        isMcp()
      }
    >
      <div class="w-full min-w-0 divide-y divide-border-subtle">
        {/* Compact server/tool metadata strip */}
        <div class="flex items-center justify-between gap-2 px-3 py-1.5 bg-surface text-2xs">
          <div class="flex items-center gap-1.5 min-w-0 flex-wrap">
            <span class="inline-flex items-center gap-1 rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-fg-secondary shrink-0">
              <Iconify icon="iconoven:plug" size={10} class="text-fg-muted shrink-0" />
              <span>{meta().serverName || "mcp"}</span>
            </span>
            <Show when={meta().remoteToolName}>
              <span class="text-fg-muted" aria-hidden="true">/</span>
              <span class="font-mono font-medium text-fg truncate">
                {meta().remoteToolName}
              </span>
            </Show>
            <Show when={meta().uri}>
              <span class="text-fg-muted" aria-hidden="true">·</span>
              <span class="font-mono text-fg-secondary truncate">
                {meta().uri}
              </span>
            </Show>
            <Show when={uiResourceUri()}>
              {(uri) => (
                <span
                  class="inline-flex items-center gap-1 rounded-inner border border-accent/30 bg-accent-subtle px-1.5 py-px text-2xs text-accent shrink-0"
                  data-rc-tip={`MCP UI resource: ${uri()}`}
                >
                  <Iconify icon="iconoven:app-window" size={10} class="shrink-0" />
                  <span>MCP UI</span>
                </span>
              )}
            </Show>
          </div>
          <Show when={outputText().trim().length > 0}>
            <CopyButton value={outputText} size="xs" label="Copy MCP output" />
          </Show>
        </div>

        {/* Collapsible input arguments */}
        <Show when={formattedInputArgs().length > 0}>
          <details class="group bg-surface-subtle/60">
            <summary class="list-none [&::-webkit-details-marker]:hidden px-3 py-1.5 flex items-center gap-1.5 text-2xs text-fg-muted hover:text-fg-secondary cursor-pointer select-none">
              <Iconify
                icon="iconoven:chevron-right"
                size={11}
                class="shrink-0 transition-transform duration-150 group-open:rotate-90"
              />
              <span>Arguments</span>
            </summary>
            <div class="border-t border-border-subtle">
              <CodeBlock
                embedded
                text={formattedInputArgs()}
                language="json"
                wrap={false}
                scrollKey={`${props.m.key()}:args`}
              />
            </div>
          </details>
        </Show>

        {/* Arrival spillover banner (> 10 KiB written to brain/) */}
        <Show when={props.m.spill().spilled && !props.m.bgRunning()}>
          <div class="flex items-center gap-2 px-3 py-1.5 bg-surface text-2xs text-fg-secondary">
            <Iconify icon="iconoven:file-text" size={12} class="text-accent shrink-0" />
            <span class="min-w-0 truncate">
              Full MCP output saved to{" "}
              <code class="font-mono text-fg">
                {props.m.spill().fullPath || props.m.spill().fileName || "brain log"}
              </code>
            </span>
          </div>
        </Show>

        {/* Auth-needed quick action */}
        <Show when={isAuthError() && resolvedServerId() && ui?.openPluginsView}>
          <div class="flex items-center justify-between gap-2 px-3 py-2 bg-warning-subtle text-xs">
            <span class="inline-flex items-center gap-1.5 text-fg min-w-0">
              <Iconify icon="iconoven:key" size={13} class="text-warning shrink-0" />
              <span class="truncate">Server {meta().serverName || resolvedServerId()} requires authentication.</span>
            </span>
            <button
              type="button"
              ref={press}
              onClick={() =>
                ui?.openPluginsView?.({
                  tab: "mcps",
                  mcpServerId: resolvedServerId(),
                })
              }
              class="shrink-0 inline-flex items-center gap-1 rounded-control bg-fg text-background px-2.5 py-1 text-2xs font-medium hover:opacity-90 cursor-pointer"
            >
              <span>Authenticate {meta().serverName || resolvedServerId()}</span>
            </button>
          </div>
        </Show>

        {/* Structured list_resources output */}
        <Show when={resources().length > 0}>
          <div class="max-h-72 overflow-y-auto overscroll-contain divide-y divide-border-subtle bg-surface">
            <For each={resources()}>
              {(res) => (
                <div class="px-3 py-2 text-2xs space-y-0.5 min-w-0">
                  <div class="flex items-center justify-between gap-2">
                    <span class="font-mono text-fg truncate">{res.uri}</span>
                    <Show when={res.mimeType}>
                      <span class="shrink-0 rounded-inner border border-border bg-surface-subtle px-1.5 py-px font-mono text-fg-muted">
                        {res.mimeType}
                      </span>
                    </Show>
                  </div>
                  <Show when={res.name && res.name !== res.uri}>
                    <p class="text-fg-secondary font-medium [overflow-wrap:anywhere] break-words">{res.name}</p>
                  </Show>
                  <Show when={res.description}>
                    <div class="rc-markdown text-2xs text-fg-muted leading-snug [overflow-wrap:anywhere] break-words">
                      <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-2xs leading-snug">
                        {res.description!}
                      </StreamingMarkdown>
                    </div>
                  </Show>
                </div>
              )}
            </For>
          </div>
        </Show>

        {/* Embedded image blocks */}
        <Show when={images().length > 0}>
          <div class="flex flex-wrap gap-2 p-3 bg-surface">
            <For each={images()}>
              {(img, idx) => (
                <button
                  type="button"
                  ref={press}
                  data-mcp-image-btn={idx()}
                  data-rc-tip="Open fullscreen"
                  aria-label={`Open MCP image ${idx() + 1} fullscreen`}
                  onClick={() => {
                    const opener = props.ctx.openLightbox ?? modal?.openLightbox;
                    if (!opener) return;
                    const list = images();
                    const toolLabel = meta().remoteToolName || meta().serverName || "MCP image";
                    const lbItems: LightboxItem[] = list.map((it, i) => ({
                      id: `mcp-img:${props.m.key()}:${i}`,
                      title: list.length > 1 ? `${toolLabel} (${i + 1})` : toolLabel,
                      mime: it.mime,
                      downloadName: `${toolLabel.replace(/[^a-zA-Z0-9._-]+/g, "_")}-${i + 1}`,
                      src: () => it.dataUrl,
                    }));
                    opener(lbItems, idx());
                  }}
                  class="group/mcpimg relative rounded-lg border border-border hover:border-border-strong overflow-hidden bg-surface-subtle cursor-zoom-in transition-colors"
                >
                  <img
                    src={img.dataUrl}
                    alt="MCP tool image output"
                    class="max-h-56 object-contain block"
                  />
                  <span
                    aria-hidden="true"
                    class="rc-image-expand-overlay pointer-events-none absolute top-1.5 right-1.5 inline-flex h-7 w-7 items-center justify-center rounded-inner border border-border bg-surface/90 text-fg shadow-raised backdrop-blur-xs opacity-0 group-hover/mcpimg:opacity-100 group-focus-visible/mcpimg:opacity-100 transition-opacity"
                  >
                    <Iconify icon="iconoven:maximize" size={12} />
                  </span>
                </button>
              )}
            </For>
          </div>
        </Show>

        {/* Main output or status fallback */}
        <Show when={resources().length === 0}>
          <Show
            when={outputText().trim().length > 0}
            fallback={
              <div
                class={`px-3 py-2 text-2xs ${
                  props.u.result?.isError
                    ? "bg-danger-subtle text-danger font-mono whitespace-pre-wrap break-words"
                    : "text-fg-muted"
                }`}
              >
                {props.ctx.pendingApproval()?.callId === props.u.call?.toolId
                  ? "Waiting for approval…"
                  : props.m.bgRunning()
                    ? "Running in background…"
                    : !props.u.result
                      ? props.active
                        ? "Running…"
                        : "MCP call did not complete."
                      : props.u.result.isError
                        ? String(props.m.mergedEnv()?.error || "MCP call failed.")
                        : String(props.m.mergedEnv()?.info || "Completed (no output).")}
              </div>
            }
          >
            <Show
              when={!props.u.result?.isError}
              fallback={
                <div class="px-3 py-2 max-h-64 overflow-y-auto overscroll-contain bg-danger-subtle text-danger font-mono text-xs whitespace-pre-wrap break-words [overflow-wrap:anywhere]">
                  {outputText()}
                </div>
              }
            >
              <Show
                when={isProseOutput()}
                fallback={
                  <CodeBlock
                    embedded
                    follow={() => props.m.open() && props.running}
                    text={outputText()}
                    language={isJsonOutput() ? "json" : undefined}
                    plain={!isJsonOutput()}
                    wrap={false}
                    scrollKey={props.m.key()}
                  />
                }
              >
                <div
                  data-mcp-prose-output
                  class="px-3 py-2 bg-surface max-h-72 overflow-y-auto overscroll-contain rc-markdown text-xs text-fg-secondary leading-relaxed min-w-0 max-w-full [overflow-wrap:anywhere] break-words"
                >
                  <StreamingMarkdown compact streaming={false} active={true} noNestedScroll class="text-xs leading-relaxed">
                    {outputText()}
                  </StreamingMarkdown>
                </div>
              </Show>
            </Show>
          </Show>
        </Show>

        {/* Collapsible structuredContent JSON when distinct from text output */}
        <Show when={structuredContentJson().length > 0}>
          <details class="group bg-surface-subtle/60">
            <summary class="list-none [&::-webkit-details-marker]:hidden px-3 py-1.5 flex items-center justify-between gap-2 text-2xs text-fg-muted hover:text-fg-secondary cursor-pointer select-none">
              <span class="inline-flex items-center gap-1.5">
                <Iconify
                  icon="iconoven:chevron-right"
                  size={11}
                  class="shrink-0 transition-transform duration-150 group-open:rotate-90"
                />
                <span>Structured output</span>
              </span>
              <CopyButton value={structuredContentJson} size="xs" label="Copy structured output" />
            </summary>
            <div class="border-t border-border-subtle">
              <CodeBlock
                embedded
                text={structuredContentJson()}
                language="json"
                wrap={false}
                scrollKey={`${props.m.key()}:structured`}
              />
            </div>
          </details>
        </Show>
      </div>
    </Show>
  );
}
