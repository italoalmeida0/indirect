import { Show } from "solid-js";
import type { ToolPartProps } from "./toolUnitModel";

const STAGE_TITLES: Record<string, string> = {
  manifest: "Setting up",
  backend: "Logic & data",
  frontend: "Interface",
  verify: "Launching",
  ready: "Ready",
};

function friendlyStageTitle(stage: unknown): string {
  const key = typeof stage === "string" ? stage.trim().toLowerCase() : "";
  return STAGE_TITLES[key] || "";
}

function extractDurationLabel(text: string, ms?: unknown): string {
  if (typeof ms === "number" && Number.isFinite(ms) && ms > 0) {
    return `${Math.round(ms)}ms`;
  }
  const m = text.match(/\((\d+\s*ms)\)/i);
  return m ? m[1]!.replace(/\s+/g, "") : "";
}

function summarizeBackendTest(
  raw: string,
  details: Record<string, any> | undefined,
  running: boolean,
): { headline: string; body: string; failed: boolean } {
  if (running) return { headline: "Testing app logic…", body: "", failed: false };
  const trimmed = raw.trim();
  const result =
    details?.result && typeof details.result === "object"
      ? (details.result as Record<string, any>)
      : undefined;
  const failed =
    details?.ok === false ||
    result?.ok === false ||
    /^BACKEND TEST FAILED/i.test(trimmed);
  const dur = extractDurationLabel(trimmed, result?.durationMs);
  if (failed) {
    const errDetail =
      (typeof result?.error === "string" && result.error.trim()) ||
      trimmed
        .replace(/^BACKEND TEST FAILED[^\n]*\n?/i, "")
        .replace(/^Error:\s*/i, "")
        .trim();
    return {
      headline: dur ? `App logic check found an issue (${dur})` : "App logic check found an issue",
      body: errDetail,
      failed: true,
    };
  }
  const methodCount = Array.isArray(result?.methods) ? result.methods.length : 0;
  const parts = ["App logic checks passed"];
  if (methodCount > 0) {
    parts.push(`${methodCount} ${methodCount === 1 ? "action" : "actions"}`);
  }
  if (dur) parts.push(dur);
  const outFromDetails = typeof result?.output === "string" ? result.output.trim() : "";
  const outFromText = trimmed.match(/\nOutput:\n([\s\S]+)$/i)?.[1]?.trim() || "";
  return {
    headline: parts.join(" · "),
    body: outFromDetails || outFromText,
    failed: false,
  };
}

function summarizeFrontendLint(
  raw: string,
  details: Record<string, any> | undefined,
  running: boolean,
): { headline: string; body: string; failed: boolean } {
  if (running) return { headline: "Checking app interface…", body: "", failed: false };
  const trimmed = raw.trim();
  const failed = details?.ok === false || /FRONTEND LINT FAILED/i.test(trimmed);
  const hasWarnings = !failed && /FRONTEND LINT OK\s*[—-]\s*WARNINGS/i.test(trimmed);
  const dur = extractDurationLabel(trimmed, details?.lint?.durationMs);
  if (failed) {
    const body = trimmed
      .split("\n")
      .filter((line) => !/^FRONTEND LINT FAILED/i.test(line.trim()))
      .join("\n")
      .trim();
    return {
      headline: dur ? `Interface check found issues (${dur})` : "Interface check found issues",
      body,
      failed: true,
    };
  }
  if (hasWarnings) {
    const body = trimmed
      .replace(/^FRONTEND LINT OK[^\n]*\n?/i, "")
      .trim();
    return {
      headline: dur ? `Interface check passed with notes (${dur})` : "Interface check passed with notes",
      body,
      failed: false,
    };
  }
  return {
    headline: dur ? `Interface check passed · ${dur}` : "Interface check passed",
    body: "",
    failed: false,
  };
}

function summarizeDeploy(
  raw: string,
  details: Record<string, any> | undefined,
  running: boolean,
): { text: string; failed: boolean } {
  if (running) return { text: "Launching app…", failed: false };
  const trimmed = raw.trim();
  if (/PENDING APPROVAL/i.test(trimmed)) {
    return { text: "Ready to launch once permissions are approved.", failed: false };
  }
  if (details?.ok === false || /^APP DEPLOY FAILED/i.test(trimmed)) {
    const detail = trimmed
      .replace(/^APP DEPLOY FAILED[^\n]*\n?/i, "")
      .replace(/^Error:\s*/i, "")
      .trim();
    return {
      text: detail ? `Could not launch app: ${detail}` : "Could not launch app.",
      failed: true,
    };
  }
  return { text: "App launched and ready.", failed: false };
}

function summarizeManifest(
  raw: string,
  details: Record<string, any> | undefined,
  running: boolean,
): string {
  if (running) return "Saving app settings…";
  if (details?.pending_approval || /pending user approval/i.test(raw)) {
    return "App settings saved — waiting for permission approval.";
  }
  return "App settings saved.";
}

function formatErrorText(res: string, fallback: string): string {
  const trimmed = (res || "").trim();
  return trimmed || fallback;
}

/** Bodies for the personal app builder tools (`app_*`) shown inside Session view. */
export function ToolAppBodies(props: ToolPartProps) {
  const toolName = () => props.m.name();
  const args = () => props.m.args();
  const details = () => props.u.result?.toolDetails as Record<string, any> | undefined;
  const resText = () => props.m.output() || props.m.rawOutput() || "";
  const isError = () => Boolean(props.u.result?.isError);

  const stageTitle = () =>
    String(args()?.label || "").trim() ||
    friendlyStageTitle(args()?.stage) ||
    (props.m.running() ? "Updating app progress…" : "Updated app progress");

  const backendSummary = () => summarizeBackendTest(resText(), details(), props.m.running());
  const frontendSummary = () => summarizeFrontendLint(resText(), details(), props.m.running());
  const deploySummary = () => summarizeDeploy(resText(), details(), props.m.running());

  const logsBody = () => {
    if (isError()) return formatErrorText(resText(), "Could not read app activity.");
    if (props.m.running()) return "Loading app activity…";
    const trimmed = resText().trim();
    if (!trimmed || /^\(no runtime logs yet\)$/i.test(trimmed)) {
      return "No app activity recorded yet.";
    }
    return trimmed;
  };

  return (
    <>
      <Show when={toolName() === "app_stage"}>
        <div class="p-3 text-xs text-fg-secondary space-y-1">
          <div class="font-medium text-fg">{stageTitle()}</div>
          <Show when={args()?.detail}>
            <div class="text-fg-muted">{String(args().detail)}</div>
          </Show>
          <Show when={isError()}>
            <div class="text-danger whitespace-pre-wrap">
              {formatErrorText(resText(), "Could not update app progress.")}
            </div>
          </Show>
        </div>
      </Show>

      <Show when={toolName() === "app_manifest_set"}>
        <div class="p-3 text-xs space-y-1.5">
          <Show when={args()?.manifest?.name}>
            <div class="font-medium text-fg">{String(args().manifest.name)}</div>
          </Show>
          <Show when={args()?.manifest?.description}>
            <div class="text-fg-secondary">{String(args().manifest.description)}</div>
          </Show>
          <div class={isError() ? "text-danger whitespace-pre-wrap" : "text-fg-muted whitespace-pre-wrap"}>
            {isError()
              ? formatErrorText(resText(), "Could not save app settings.")
              : summarizeManifest(resText(), details(), props.m.running())}
          </div>
        </div>
      </Show>

      <Show when={toolName() === "app_backend_test"}>
        <div class="p-3 text-xs space-y-1.5">
          <Show
            when={!isError()}
            fallback={
              <pre class="font-mono text-2xs text-danger whitespace-pre-wrap break-words">
                {formatErrorText(resText(), "App logic check failed.")}
              </pre>
            }
          >
            <div class={backendSummary().failed ? "font-medium text-danger" : "font-medium text-fg-secondary"}>
              {backendSummary().headline}
            </div>
            <Show when={backendSummary().body}>
              <pre
                class={`font-mono text-2xs whitespace-pre-wrap break-words ${
                  backendSummary().failed ? "text-danger" : "text-fg-muted"
                }`}
              >
                {backendSummary().body}
              </pre>
            </Show>
          </Show>
        </div>
      </Show>

      <Show when={toolName() === "app_frontend_lint"}>
        <div class="p-3 text-xs space-y-1.5">
          <Show
            when={!isError()}
            fallback={
              <pre class="font-mono text-2xs text-danger whitespace-pre-wrap break-words">
                {formatErrorText(resText(), "Interface check failed.")}
              </pre>
            }
          >
            <div class={frontendSummary().failed ? "font-medium text-danger" : "font-medium text-fg-secondary"}>
              {frontendSummary().headline}
            </div>
            <Show when={frontendSummary().body}>
              <pre
                class={`font-mono text-2xs whitespace-pre-wrap break-words ${
                  frontendSummary().failed ? "text-danger" : "text-fg-muted"
                }`}
              >
                {frontendSummary().body}
              </pre>
            </Show>
          </Show>
        </div>
      </Show>

      <Show when={toolName() === "app_deploy"}>
        <div class="p-3 text-xs">
          <Show
            when={!isError()}
            fallback={
              <div class="text-danger whitespace-pre-wrap">
                {formatErrorText(resText(), "Could not launch app.")}
              </div>
            }
          >
            <div class={deploySummary().failed ? "text-danger whitespace-pre-wrap" : "text-fg-secondary whitespace-pre-wrap"}>
              {deploySummary().text}
            </div>
          </Show>
        </div>
      </Show>

      <Show when={toolName() === "app_server_logs"}>
        <div class="p-3 text-xs">
          <pre
            class={`font-mono text-2xs whitespace-pre-wrap break-words ${
              isError() ? "text-danger" : "text-fg-secondary"
            }`}
          >
            {logsBody()}
          </pre>
        </div>
      </Show>
    </>
  );
}
