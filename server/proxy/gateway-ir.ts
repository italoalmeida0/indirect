/**
 * Gateway IR — the hub of the hub-and-spoke protocol translation.
 *
 * Architecture: every client protocol (openai/chat, anthropic, responses)
 * DECODEs lazily once when cross-protocol translation is needed; translated
 * attempts ENCODE from that shared IR. Native requests preserve opaque fields
 * and receive only target-profile normalization (limit keys, ids, ...). Adding protocol N+1 means writing
 * ONE decoder + ONE encoder (+ response/stream/error hooks), never N new
 * pairwise bridges. Translators are pure/sync over JSON; streaming uses the
 * per-egress incremental writers below; async work (image fetch) lives only
 * at the decode edge.
 *
 * Coverage: text, images (base64 data URLs and http(s) URLs across user turns
 * and tool results), tool calls + results across multi-turn conversations,
 * tool_choice, system prompts, stop sequences, sampling params, output limits,
 * stream flags. Drops are documented at each site (hosted/server tools,
 * citations, service-tier metadata...).
 */

import { StreamText } from "./stream-text";
import { clampReasoningEffort, isAnthropicAdaptiveTarget, isOpenWeightThinkingModel, isReasoningTarget, normalizeReasoningEffortValue } from "./target-profile";
import { countTextTokens, estimateThinkingTokens } from "../tokens";
import { dsmlRecoverer, type DsmlToolHint } from "./dsml";
import type { StreamEmit, StreamRecoverer } from "./recovery";
import { safeExternalFetch } from "../safe-fetch";

export { clampReasoningEffort };

export interface IRTextBlock {
  type: "text";
  text: string;
}

export interface IRImageBlock {
  type: "image";
  url: string;
  mediaType?: string;
}

export interface IRToolResultImage {
  url: string;
  mediaType?: string;
}

export interface IRToolUseBlock {
  type: "tool_use";
  id: string;
  name: string;
  input: unknown;
}

export interface IRToolResultBlock {
  type: "tool_result";
  toolUseId: string;
  content: string;
  isError?: boolean;
  images?: IRToolResultImage[];
}

/** Opaque or signed reasoning passthrough (thought_signature / encrypted /
 *  Anthropic thinking + signature / plain-text reasoning_content). Kept so
 *  same-family and cross-protocol reasoning round-trips stay lossless. */
export interface IRThinkingBlock {
  type: "thinking";
  format: "google" | "responses" | "text";
  data: string;
  /** Cryptographic signature accompanying an Anthropic `thinking` block. */
  signature?: string;
}

/** Canonical content block. `text` is shared; media/tool blocks are typed. */
export type IRBlock =
  | IRTextBlock
  | IRImageBlock
  | IRToolUseBlock
  | IRToolResultBlock
  | IRThinkingBlock;

export interface IRMessage {
  role: "user" | "assistant";
  blocks: IRBlock[];
}

export interface IRTool {
  name: string;
  description?: string;
  parameters: unknown; // JSON schema object
}

export type IRToolChoice =
  | { mode: "auto" }
  | { mode: "none" }
  | { mode: "required" }
  | { mode: "named"; name: string };

export interface IRParams {
  maxTokens?: number;
  temperature?: number;
  topP?: number;
  stopSequences?: string[];
  stream?: boolean;
  /** Reasoning effort hint ("none"|"minimum"|"low"|"medium"|"high"|
   *  "xhigh"|"max"| custom string). "none" is an EXPLICIT client choice
   *  (encoders omit the hint instead of applying their default). */
  reasoningEffort?: string;
}

export interface GatewayRequest {
  model: string;
  system: string;
  messages: IRMessage[];
  tools: IRTool[];
  toolChoice: IRToolChoice;
  params: IRParams;
  /** Warnings for dropped/unsupported input (hosted tools, citations...). */
  warnings: string[];
}

export type Proto = "openai" | "anthropic" | "responses";

// ---------------------------------------------------------------------------
// small helpers
// ---------------------------------------------------------------------------

const asRecord = (v: unknown): Record<string, unknown> =>
  v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {};

const asArr = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);

function isReasoningOff(effort: string | undefined): boolean {
  return normalizeReasoningEffortValue(effort) === "none";
}

/** Extract the client's requested reasoning effort from a Chat Completions body.
 *  When `reasoning_effort` is absent, also recognize explicit thinking-off
 *  signals from open-weight (vLLM/SGLang), OpenRouter, and Anthropic-compat
 *  dialects so cross-provider failover preserves `"none"` instead of falling
 *  back to a target's default `"high"`. */
function chatReasoningEffort(body: Record<string, unknown>): string | undefined {
  const direct = normalizeReasoningEffortValue(body.reasoning_effort);
  if (direct !== undefined) return direct;
  const ctk = asRecord(body.chat_template_kwargs);
  if (ctk.thinking === false || ctk.enable_thinking === false) return "none";
  const reasoning = asRecord(body.reasoning);
  if (reasoning.enabled === false || normalizeReasoningEffortValue(reasoning.effort) === "none") return "none";
  if (asRecord(body.thinking).type === "disabled") return "none";
  return undefined;
}

/** Map an Anthropic manual thinking budget onto the nearest effort
 *  tier (no/invalid budget = the historical "high"). */
function effortFromThinkingBudget(budget: unknown): string {
  if (typeof budget !== "number" || !Number.isFinite(budget) || budget <= 0) return "high";
  if (budget <= 1024) return "low";
  if (budget <= 4096) return "medium";
  if (budget <= 8192) return "high";
  if (budget <= 16384) return "xhigh";
  return "max";
}

/** The effort an Anthropic-messages client actually asked for:
 *  `thinking:{type:"disabled"}` is explicit off; adaptive
 *  `output_config.effort` carries the exact tier; manual
 *  `thinking:{type:"enabled",budget_tokens}` maps by budget. */
function anthropicReasoningEffort(body: Record<string, unknown>): string | undefined {
  const thinking = asRecord(body.thinking);
  if (thinking.type === "disabled") return "none";
  const adaptive = normalizeReasoningEffortValue(asRecord(body.output_config).effort);
  if (adaptive !== undefined) return adaptive;
  if (thinking.type === "enabled" || thinking.type === "adaptive") return effortFromThinkingBudget(thinking.budget_tokens);
  return undefined;
}

function blockText(v: unknown): string {
  const r = asRecord(v);
  if (r.type === "text" && typeof r.text === "string") return r.text;
  if (r.type === "input_text" && typeof r.text === "string") return r.text;
  if (r.type === "output_text" && typeof r.text === "string") return r.text;
  return "";
}

function systemToString(system: unknown): string {
  if (typeof system === "string") return system;
  return asArr(system)
    .map((b) => {
      const t = blockText(b);
      if (t) return t;
      const r = asRecord(b);
      if (typeof (r as any).text === "string") return (r as any).text as string;
      return "";
    })
    .filter(Boolean)
    .join("\n");
}

/**
 * Parse any supported image source shape into a canonical `{ url, mediaType? }`:
 *  - Anthropic base64: `{ type: "base64", media_type?: string, data: string }`
 *  - Anthropic URL: `{ type: "url", url: "https://..." }`
 *  - Direct string URL (`"data:<mime>;base64,..."` or `"http(s)://..."`)
 *  - OpenAI `{ image_url: { url } }`, `{ image_url: "..." }`, or `{ url }`
 */
export function parseImageSource(source: unknown): IRToolResultImage | null {
  if (typeof source === "string") {
    const trimmed = source.trim();
    if (!trimmed) return null;
    const m = /^data:([^;,]*);base64,(.*)$/is.exec(trimmed);
    if (m) {
      const mediaType = m[1]!.trim() || "image/png";
      const cleanData = m[2]!.replace(/\s+/g, "");
      if (!cleanData) return null;
      return { url: `data:${mediaType};base64,${cleanData}`, mediaType };
    }
    if (trimmed.startsWith("data:")) return null;
    if (/^https?:\/\/\S+$/i.test(trimmed)) return { url: trimmed };
    return null;
  }
  if (!source || typeof source !== "object" || Array.isArray(source)) return null;
  const r = source as Record<string, unknown>;
  const explicitMime =
    typeof r.media_type === "string" && r.media_type.trim()
      ? r.media_type.trim()
      : typeof r.mediaType === "string" && r.mediaType.trim()
        ? r.mediaType.trim()
        : undefined;

  if (r.type === "base64" || (r.type === undefined && typeof r.data === "string")) {
    if (typeof r.data !== "string") return null;
    const trimmedData = r.data.trim();
    if (!trimmedData) return null;
    if (trimmedData.startsWith("data:")) {
      const parsed = parseImageSource(trimmedData);
      if (!parsed) return null;
      const mediaType = explicitMime ?? parsed.mediaType;
      return { url: parsed.url, ...(mediaType ? { mediaType } : {}) };
    }
    const cleanData = trimmedData.replace(/\s+/g, "");
    if (!cleanData) return null;
    const mediaType = explicitMime ?? "image/png";
    return { url: `data:${mediaType};base64,${cleanData}`, mediaType };
  }

  if (r.type === "url") {
    if (typeof r.url !== "string") return null;
    const parsed = parseImageSource(r.url);
    if (!parsed) return null;
    const mediaType = explicitMime ?? parsed.mediaType;
    return { url: parsed.url, ...(mediaType ? { mediaType } : {}) };
  }

  if (typeof r.image_url === "string") {
    const parsed = parseImageSource(r.image_url);
    if (!parsed) return null;
    const mediaType = explicitMime ?? parsed.mediaType;
    return { url: parsed.url, ...(mediaType ? { mediaType } : {}) };
  }

  if (r.image_url && typeof r.image_url === "object" && !Array.isArray(r.image_url)) {
    const iu = r.image_url as Record<string, unknown>;
    const iuMime =
      typeof iu.media_type === "string" && iu.media_type.trim()
        ? iu.media_type.trim()
        : explicitMime;
    const parsed = parseImageSource(iu.url);
    if (!parsed) return null;
    const mediaType = iuMime ?? parsed.mediaType;
    return { url: parsed.url, ...(mediaType ? { mediaType } : {}) };
  }

  if (r.type === undefined && typeof r.url === "string") {
    const parsed = parseImageSource(r.url);
    if (!parsed) return null;
    const mediaType = explicitMime ?? parsed.mediaType;
    return { url: parsed.url, ...(mediaType ? { mediaType } : {}) };
  }

  return null;
}

const BINARY_FIELD_NAMES = new Set(["data", "base64", "b64_json", "bytes", "blob", "raw"]);
const MAX_INLINE_DATA_CHARS = 1024;

/** Scrub oversized base64/binary fields inside unknown objects before JSON serialization. */
function scrubOversizedBinaryFields(val: unknown, depth = 0): unknown {
  if (depth > 8 || !val || typeof val !== "object") return val;
  if (Array.isArray(val)) return val.map((item) => scrubOversizedBinaryFields(item, depth + 1));
  const src = val as Record<string, unknown>;
  let copy: Record<string, unknown> | null = null;
  for (const [k, v] of Object.entries(src)) {
    if (typeof v === "string" && v.length > MAX_INLINE_DATA_CHARS) {
      const lower = k.toLowerCase();
      if (
        BINARY_FIELD_NAMES.has(lower) ||
        v.startsWith("data:") ||
        /^[A-Za-z0-9+/=\s_-]+$/.test(v)
      ) {
        if (!copy) copy = { ...src };
        copy[k] = `[omitted binary data: ${v.length} chars]`;
        continue;
      }
    } else if (v && typeof v === "object") {
      const next = scrubOversizedBinaryFields(v, depth + 1);
      if (next !== v) {
        if (!copy) copy = { ...src };
        copy[k] = next;
      }
    }
  }
  return copy ?? val;
}

/**
 * Extract structured `{ text, images }` from a `tool_result` / `function_call_output`
 * / `role: "tool"` payload without ever `JSON.stringify`ing image blocks or huge
 * inline base64 blobs into plain text.
 */
export function extractToolResultPayload(rawContent: unknown): {
  text: string;
  images: IRToolResultImage[];
} {
  if (rawContent === null || rawContent === undefined) return { text: "", images: [] };
  if (typeof rawContent === "string") return { text: rawContent, images: [] };
  const parts = Array.isArray(rawContent)
    ? rawContent
    : typeof rawContent === "object"
      ? [rawContent]
      : [String(rawContent)];
  const textParts: string[] = [];
  const images: IRToolResultImage[] = [];

  for (const b of parts) {
    if (typeof b === "string") {
      if (b) textParts.push(b);
      continue;
    }
    if (!b || typeof b !== "object") continue;
    if (Array.isArray(b)) {
      const nested = extractToolResultPayload(b);
      if (nested.text) textParts.push(nested.text);
      images.push(...nested.images);
      continue;
    }
    const r = b as Record<string, unknown>;
    const t = blockText(r);
    if (r.type === "text" || r.type === "input_text" || r.type === "output_text") {
      if (t) textParts.push(t);
      continue;
    }
    if (r.type === "image") {
      const parsed = parseImageSource(r.source !== undefined ? r.source : r);
      if (parsed) images.push(parsed);
      else textParts.push("[omitted malformed image]");
      continue;
    }
    if (r.type === "input_image" || r.type === "image_url") {
      const rawImg = r.image_url !== undefined ? r.image_url : r.url !== undefined ? r.url : r.source;
      const parsed = parseImageSource(rawImg);
      if (parsed) images.push(parsed);
      else textParts.push("[omitted malformed image]");
      continue;
    }
    if (typeof r.text === "string") {
      if (r.text) textParts.push(r.text);
      continue;
    }
    try {
      const safe = scrubOversizedBinaryFields(r);
      const s = JSON.stringify(safe);
      if (s) textParts.push(s);
    } catch {
      /* ignore unserializable object */
    }
  }

  return {
    text: textParts.filter(Boolean).join("\n"),
    images,
  };
}

const REVERSE_IMAGE_TIMEOUT_MS = 15_000;
const REVERSE_MAX_IMAGE_BYTES = 5 * 1024 * 1024;

/** Verbatim cap for the stream output-estimate samples (text + tool args).
 *  500KB ≈ 125k tokens — beyond any realistic single-turn model output —
 *  so counting is exact in practice; only the excess past the cap
 *  extrapolates by per-char ratio. Bounds per-stream memory. */
const OUT_SAMPLE_CAP = 500 * 1024;

async function fetchImageToDataUrl(url: string, signal?: AbortSignal): Promise<string> {
  const res = await safeExternalFetch(url, {
    maxBytes: REVERSE_MAX_IMAGE_BYTES,
    timeoutMs: REVERSE_IMAGE_TIMEOUT_MS,
    maxRedirects: 3,
    signal,
  });
  const ct = (res.contentType || "image/jpeg").split(";")[0]!.trim() || "image/jpeg";
  return `data:${ct};base64,${Buffer.from(res.bytes).toString("base64")}`;
}

/** Resolve an image URL-ish value to a `data:` URL (`data:` passthrough, `http(s):` fetch). */
export async function imageToDataUrl(url: unknown, signal?: AbortSignal): Promise<string | null> {
  const parsed = parseImageSource(url);
  if (!parsed) return null;
  if (parsed.url.startsWith("data:")) return parsed.url;
  if (/^https?:\/\//i.test(parsed.url)) {
    try {
      return await fetchImageToDataUrl(parsed.url, signal);
    } catch (err) {
      if (signal?.aborted) throw err;
      return null;
    }
  }
  return null;
}

// ---------------------------------------------------------------------------
// ingress: chat (OpenAI) -> IR
// ---------------------------------------------------------------------------

function openAIPartToText(p: unknown): string {
  const r = asRecord(p);
  if ((r.type === "text" || r.type === "input_text") && typeof r.text === "string") return r.text;
  return "";
}

function openAIToolChoiceToIR(choice: unknown): IRToolChoice {
  if (choice === "required") return { mode: "required" };
  if (choice === "none") return { mode: "none" };
  const r = asRecord(choice);
  if (r.type === "function") {
    const fn = asRecord(r.function);
    if (typeof fn.name === "string") return { mode: "named", name: fn.name };
  }
  return { mode: "auto" };
}

/** Decode an OpenAI chat-completions request body into the gateway IR. */
export async function decodeChatToIR(
  body: Record<string, unknown>,
  opts?: { signal?: AbortSignal },
): Promise<GatewayRequest> {
  const warnings: string[] = [];
  const systemParts: string[] = [];
  const messages: IRMessage[] = [];
  // OpenAI packs tool results as `role: tool` messages between turns;
  // accumulate their text per tool_call_id for the next assistant turn.
  let pendingResults: IRBlock[] = [];
  const flushResults = (): IRBlock[] => {
    const r = pendingResults;
    pendingResults = [];
    return r;
  };
  // Text fragments of the current user turn accumulate until a tool message
  // (or the message end) forces a flush.
  let textBuf = "";
  let media: IRBlock[] = [];
  const flushUser = () => {
    const blocks: IRBlock[] = [];
    if (textBuf) blocks.push({ type: "text", text: textBuf });
    blocks.push(...media);
    if (blocks.length) messages.push({ role: "user", blocks });
    textBuf = "";
    media = [];
  };

  for (const raw of asArr(body.messages)) {
    const m = asRecord(raw);
    const role = m.role;
    if (role === "system" || role === "developer") {
      const t = typeof m.content === "string" ? m.content : asArr(m.content).map(openAIPartToText).filter(Boolean).join("\n");
      if (t) systemParts.push(t);
      continue;
    }
    if (role === "tool") {
      const toolId = m.tool_call_id;
      if (typeof toolId !== "string" || !toolId) throw new Error("tool message is missing tool_call_id");
      const payload = extractToolResultPayload(m.content);
      pendingResults.push({
        type: "tool_result",
        toolUseId: toolId,
        content: payload.text,
        ...(payload.images.length > 0 ? { images: payload.images } : {}),
      });
      continue;
    }
    if (role === "assistant") {
      flushUser();
      const blocks: IRBlock[] = [];
      if (typeof m.content === "string" && m.content) blocks.push({ type: "text", text: m.content });
      for (const tc of asArr(m.tool_calls)) {
        const r = asRecord(tc);
        const fn = asRecord(r.function);
        if (typeof r.id !== "string" || typeof fn.name !== "string") continue;
        let input: unknown = {};
        if (typeof fn.arguments === "string" && fn.arguments) {
          try {
            input = JSON.parse(fn.arguments);
          } catch {
            input = {};
          }
        }
        blocks.push({ type: "tool_use", id: r.id, name: fn.name, input });
      }
      // Opaque reasoning passthrough (Google thought_signature, Responses).
      const extra = asRecord(m.extra_content);
      const rr = asRecord(extra.responses_reasoning ?? (m as any).responses_reasoning);
      if (rr && (rr.id || rr.encrypted_content)) {
        blocks.push({
          type: "thinking",
          format: "responses",
          data: JSON.stringify({
            type: "reasoning",
            id: typeof rr.id === "string" ? rr.id : "",
            ...(typeof rr.encrypted_content === "string" ? { encrypted_content: rr.encrypted_content } : {}),
          }),
        });
      } else {
        let sig: unknown = asRecord(extra.google).thought_signature;
        if (!sig)
          for (const tc of asArr(m.tool_calls)) {
            const s = asRecord(asRecord(asRecord(tc).extra_content).google).thought_signature;
            if (typeof s === "string" && s) {
              sig = s;
              break;
            }
          }
        if (typeof sig === "string" && sig) blocks.push({ type: "thinking", format: "google", data: sig });
      }
      // Plain-text reasoning variants some providers attach (prefer reasoning_content
      // when both fields echo the same text).
      if (typeof (m as any).reasoning_content === "string" && (m as any).reasoning_content) {
        blocks.push({ type: "thinking", format: "text", data: (m as any).reasoning_content });
      } else if (typeof (m as any).reasoning === "string" && (m as any).reasoning) {
        blocks.push({ type: "thinking", format: "text", data: (m as any).reasoning });
      }
      const results = flushResults();
      if (results.length) {
        // Tool results belong to the turn BEFORE this assistant message;
        // attach them as a synthetic user turn ahead of it.
        messages.push({ role: "user", blocks: results });
      }
      if (blocks.length) messages.push({ role: "assistant", blocks });
      continue;
    }
    // user role (anything else with string content is user text)
    flushUser();
    const results = flushResults();
    if (results.length) messages.push({ role: "user", blocks: results });
    if (typeof m.content === "string") {
      if (m.content) messages.push({ role: "user", blocks: [{ type: "text", text: m.content }] });
      continue;
    }
    for (const p of asArr(m.content)) {
      const r = asRecord(p);
      if (r.type === "image_url" || r.type === "input_image" || r.type === "image") {
        const rawImg = r.type === "image" ? (r.source !== undefined ? r.source : r) : (r.image_url !== undefined ? r.image_url : r);
        const resolvedUrl = await imageToDataUrl(rawImg, opts?.signal);
        if (!resolvedUrl) throw new Error("unsupported image_url (only base64 data: URLs and reachable image http(s) URLs are supported)");
        const parsed = parseImageSource(resolvedUrl);
        media.push({ type: "image", url: resolvedUrl, ...(parsed?.mediaType ? { mediaType: parsed.mediaType } : {}) });
      } else {
        const t = openAIPartToText(p);
        if (t) textBuf += (textBuf ? "\n" : "") + t;
        else if (r.type && r.type !== "text") warnings.push(`dropped unsupported chat content part: ${String(r.type)}`);
      }
    }
    flushUser();
  }
  // Trailing tool results with no following assistant turn still form a turn.
  const tail = flushResults();
  if (tail.length) messages.push({ role: "user", blocks: tail });
  flushUser();

  const tools: IRTool[] = asArr(body.tools).map((t) => {
    const fn = asRecord(asRecord(t).function);
    return {
      name: String(fn.name ?? ""),
      description: typeof fn.description === "string" ? fn.description : undefined,
      parameters: fn.parameters ?? { type: "object" },
    };
  }).filter((t) => t.name);

  const maxTok = body.max_tokens ?? body.max_completion_tokens;
  const stop = body.stop;
  const stops = (Array.isArray(stop) ? stop : typeof stop === "string" ? [stop] : []).filter(
    (s): s is string => typeof s === "string" && s.length > 0,
  );
  return {
    model: String(body.model ?? ""),
    system: systemParts.join("\n"),
    messages,
    tools,
    toolChoice: openAIToolChoiceToIR(body.tool_choice),
    params: {
      maxTokens: typeof maxTok === "number" && maxTok > 0 ? Math.floor(maxTok) : undefined,
      temperature: typeof body.temperature === "number" ? body.temperature : undefined,
      topP: typeof body.top_p === "number" ? body.top_p : undefined,
      stopSequences: stops.length ? stops : undefined,
      stream: body.stream === true ? true : undefined,
      reasoningEffort: chatReasoningEffort(body),
    },
    warnings,
  };
}

// ---------------------------------------------------------------------------
// ingress: anthropic -> IR
// ---------------------------------------------------------------------------

function anthropicToolChoiceToIR(choice: unknown): IRToolChoice {
  const r = asRecord(choice);
  if (r.type === "any") return { mode: "required" };
  if (r.type === "none") return { mode: "none" };
  if (r.type === "tool" && typeof r.name === "string") return { mode: "named", name: r.name };
  if (r.type === "auto") return { mode: "auto" };
  return { mode: "auto" };
}

/** Decode an Anthropic messages request body into the gateway IR. */
export async function decodeAnthropicToIR(body: Record<string, unknown>): Promise<GatewayRequest> {
  const warnings: string[] = [];
  const messages: IRMessage[] = [];
  let textBuf = "";
  let media: IRBlock[] = [];
  const flushUser = () => {
    const blocks: IRBlock[] = [];
    if (textBuf) blocks.push({ type: "text", text: textBuf });
    blocks.push(...media);
    if (blocks.length) messages.push({ role: "user", blocks });
    textBuf = "";
    media = [];
  };

  for (const raw of asArr(body.messages)) {
    const m = asRecord(raw);
    if (m.role === "assistant") {
      flushUser();
      const blocks: IRBlock[] = [];
      const content = asArr(m.content);
      if (typeof m.content === "string" && m.content) blocks.push({ type: "text", text: m.content });
      for (const b of content) {
        const block = asRecord(b);
        if (block.type === "text" && typeof block.text === "string") {
          blocks.push({ type: "text", text: block.text });
        } else if (block.type === "tool_use") {
          blocks.push({
            type: "tool_use",
            id: String(block.id ?? ""),
            name: String(block.name ?? ""),
            input: block.input ?? {},
          });
        } else if (block.type === "thinking" && (typeof block.thinking === "string" || typeof block.signature === "string")) {
          const thinkingText = typeof block.thinking === "string" ? block.thinking : "";
          const sig = typeof block.signature === "string" && block.signature ? block.signature : undefined;
          if (thinkingText || sig) {
            blocks.push({ type: "thinking", format: "text", data: thinkingText, ...(sig ? { signature: sig } : {}) });
          }
        } else if (block.type === "redacted_thinking" && typeof block.data === "string" && block.data) {
          let isResponses = false;
          try {
            if (block.data.startsWith("{")) {
              const parsed = JSON.parse(block.data);
              if (parsed && parsed.type === "reasoning" && typeof parsed.id === "string" && parsed.id.startsWith("rs_")) {
                blocks.push({ type: "thinking", format: "responses", data: block.data });
                isResponses = true;
              }
            }
          } catch {}
          if (!isResponses) blocks.push({ type: "thinking", format: "google", data: block.data });
        } else if (block.type) {
          warnings.push(`dropped unsupported anthropic content block: ${String(block.type)}`);
        }
      }
      if (blocks.length) messages.push({ role: "assistant", blocks });
    } else {
      // user role (tool_result blocks arrive nested here)
      if (typeof m.content === "string") {
        textBuf += (textBuf ? "\n" : "") + m.content;
        continue;
      }
      for (const b of asArr(m.content)) {
        const block = asRecord(b);
        if (block.type === "text" && typeof block.text === "string") {
          textBuf += (textBuf ? "\n" : "") + block.text;
        } else if (block.type === "image") {
          const parsed = parseImageSource(block.source !== undefined ? block.source : block);
          if (parsed) media.push({ type: "image", url: parsed.url, ...(parsed.mediaType ? { mediaType: parsed.mediaType } : {}) });
          else warnings.push("dropped unsupported anthropic image source");
        } else if (block.type === "tool_result") {
          flushUser();
          const payload = extractToolResultPayload(block.content);
          messages.push({
            role: "user",
            blocks: [
              {
                type: "tool_result",
                toolUseId: String(block.tool_use_id ?? ""),
                content: payload.text,
                ...(block.is_error === true ? { isError: true as const } : {}),
                ...(payload.images.length > 0 ? { images: payload.images } : {}),
              },
            ],
          });
        } else if (block.type) {
          warnings.push(`dropped unsupported anthropic content block: ${String(block.type)}`);
        }
      }
    }
  }
  flushUser();

  const tools: IRTool[] = asArr(body.tools).map((t) => {
    const r = asRecord(t);
    return {
      name: String(r.name ?? ""),
      description: typeof r.description === "string" ? r.description : undefined,
      parameters: r.input_schema ?? { type: "object" },
    };
  }).filter((t) => t.name);

  return {
    model: String(body.model ?? ""),
    system: systemToString(body.system),
    messages,
    tools,
    toolChoice: anthropicToolChoiceToIR(body.tool_choice),
    params: {
      maxTokens: typeof body.max_tokens === "number" && body.max_tokens > 0 ? Math.floor(body.max_tokens) : undefined,
      temperature: typeof body.temperature === "number" ? body.temperature : undefined,
      topP: typeof body.top_p === "number" ? body.top_p : undefined,
      stopSequences: asArr(body.stop_sequences).filter((s): s is string => typeof s === "string"),
      stream: body.stream === true ? true : undefined,
      reasoningEffort: anthropicReasoningEffort(body),
    },
    warnings,
  };
}

// ---------------------------------------------------------------------------
// ingress: responses -> IR
// ---------------------------------------------------------------------------

/** Decode an OpenAI Responses request body into the gateway IR. */
export async function decodeResponsesToIR(
  body: Record<string, unknown>,
  opts?: { signal?: AbortSignal },
): Promise<GatewayRequest> {
  const warnings: string[] = [];
  const systemParts: string[] = [];
  const instr = body.instructions;
  if (typeof instr === "string" && instr) systemParts.push(instr);
  else if (Array.isArray(instr)) {
    const t = instr.map(blockText).filter(Boolean).join("\n");
    if (t) systemParts.push(t);
  }
  const messages: IRMessage[] = [];

  // `input` may be a plain string, a message list, or a free-form item list.
  const input = body.input;
  const items: unknown[] = typeof input === "string" ? [{ type: "message", role: "user", content: input }] : asArr(input);
  // Responses reuse function_call_output items as tool results; they may
  // arrive BEFORE/AFTER their turn — buffer by call_id until flushed.
  const pendingOutputs = new Map<string, IRBlock>();
  // Text of the current turn accumulates across adjacent message items.
  let textBuf = "";
  let media: IRBlock[] = [];
  const flushTurn = () => {
    const blocks: IRBlock[] = [];
    if (textBuf) blocks.push({ type: "text", text: textBuf });
    blocks.push(...media);
    if (blocks.length) messages.push({ role: "user", blocks });
    textBuf = "";
    media = [];
  };
  const flushOutputs = () => {
    if (pendingOutputs.size) {
      messages.push({ role: "user", blocks: [...pendingOutputs.values()] });
      pendingOutputs.clear();
    }
  };

  for (const raw of items) {
    const item = asRecord(raw);
    const itype = typeof item.type === "string" ? item.type : "message";
    if (itype === "message") {
      const role = item.role;
      if (role === "system" || role === "developer") {
        const t = typeof item.content === "string" ? item.content : asArr(item.content).map(blockText).filter(Boolean).join("\n");
        if (t) systemParts.push(t);
        continue;
      }
      if (role === "assistant") {
        flushTurn();
        flushOutputs();
        const blocks: IRBlock[] = [];
        if (typeof item.content === "string" && item.content) blocks.push({ type: "text", text: item.content });
        for (const p of asArr(item.content)) {
          const t = blockText(p);
          if (t) blocks.push({ type: "text", text: t });
        }
        if (blocks.length) messages.push({ role: "assistant", blocks });
        continue;
      }
      // user message
      flushOutputs();
      if (typeof item.content === "string") {
        textBuf += (textBuf ? "\n" : "") + item.content;
        continue;
      }
      for (const p of asArr(item.content)) {
        const r = asRecord(p);
        if ((r.type === "input_text" || r.type === "text") && typeof r.text === "string") {
          textBuf += (textBuf ? "\n" : "") + r.text;
        } else if (r.type === "input_image" || r.type === "image_url" || r.type === "image") {
          const rawImg = r.type === "image" ? (r.source !== undefined ? r.source : r) : (r.image_url !== undefined ? r.image_url : r);
          const resolvedUrl = await imageToDataUrl(rawImg, opts?.signal);
          if (!resolvedUrl) throw new Error("unsupported input_image (only base64 data: URLs and reachable image http(s) URLs are supported)");
          const parsed = parseImageSource(resolvedUrl);
          media.push({ type: "image", url: resolvedUrl, ...(parsed?.mediaType ? { mediaType: parsed.mediaType } : {}) });
        } else if (r.type) {
          warnings.push(`dropped unsupported responses input part: ${String(r.type)}`);
        }
      }
      continue;
    }
    if (itype === "function_call") {
      flushTurn();
      flushOutputs();
      let args: unknown = {};
      if (typeof item.arguments === "string" && item.arguments) {
        try {
          args = JSON.parse(item.arguments);
        } catch {
          args = {};
        }
      } else if (item.arguments !== undefined) args = item.arguments;
      const last = messages[messages.length - 1];
      const call: IRBlock = {
        type: "tool_use",
        id: typeof item.call_id === "string" ? item.call_id : typeof item.id === "string" ? item.id : "",
        name: typeof item.name === "string" ? item.name : "",
        input: args,
      };
      if (last && last.role === "assistant") last.blocks.push(call);
      else messages.push({ role: "assistant", blocks: [call] });
      continue;
    }
    if (itype === "function_call_output") {
      flushTurn();
      const payload = extractToolResultPayload(item.output);
      pendingOutputs.set(typeof item.call_id === "string" ? item.call_id : `out_${pendingOutputs.size}`, {
        type: "tool_result",
        toolUseId: typeof item.call_id === "string" ? item.call_id : "",
        content: payload.text,
        ...(payload.images.length > 0 ? { images: payload.images } : {}),
      });
      continue;
    }
    if (itype === "reasoning") {
      // Provider thinking summaries are visibility-only; keep as text thinking.
      const texts: string[] = [];
      for (const s of asArr(item.summary)) texts.push(blockText(s));
      for (const c of asArr(item.content)) texts.push(blockText(c));
      const t = texts.filter(Boolean).join("\n");
      if (t) {
        const last = messages[messages.length - 1];
        const blk: IRBlock = { type: "thinking", format: "text", data: t };
        if (last && last.role === "assistant") last.blocks.push(blk);
        else messages.push({ role: "assistant", blocks: [blk] });
      }
      continue;
    }
    warnings.push(`dropped unsupported responses item: ${itype}`);
  }
  flushTurn();
  flushOutputs();

  const tools: IRTool[] = [];
  for (const t of asArr(body.tools)) {
    const r = asRecord(t);
    if (r.type === "function" || (typeof r.name === "string" && r.parameters !== undefined)) {
      tools.push({
        name: String(r.name ?? ""),
        description: typeof r.description === "string" ? r.description : undefined,
        parameters: r.parameters ?? { type: "object" },
      });
    } else if (typeof r.type === "string") {
      // Hosted/server tools (web_search, file_search, mcp, computer...).
      warnings.push(`dropped hosted responses tool: ${String(r.type)}`);
    }
  }

  const tc = body.tool_choice;
  let toolChoice: IRToolChoice = { mode: "auto" };
  if (tc === "required") toolChoice = { mode: "required" };
  else if (tc === "none") toolChoice = { mode: "none" };
  else {
    const r = asRecord(tc);
    if (r.type === "function" && typeof r.name === "string") toolChoice = { mode: "named", name: r.name };
  }

  if (body.previous_response_id !== undefined) {
    throw new Error("previous_response_id requires a native Responses upstream (no translation available)");
  }

  return {
    model: String(body.model ?? ""),
    system: systemParts.join("\n"),
    messages: messages.filter((m) => m.blocks.length > 0),
    tools: tools.filter((t) => t.name),
    toolChoice,
    params: {
      maxTokens: typeof body.max_output_tokens === "number" && body.max_output_tokens > 0 ? Math.floor(body.max_output_tokens) : undefined,
      temperature: typeof body.temperature === "number" ? body.temperature : undefined,
      topP: typeof body.top_p === "number" ? body.top_p : undefined,
      stream: body.stream === true ? true : undefined,
      reasoningEffort: normalizeReasoningEffortValue(asRecord(body.reasoning).effort),
    },
    warnings,
  };
}

/** Decode any ingress protocol body into the gateway IR. */
export async function decodeToIR(
  proto: Proto,
  body: Record<string, unknown>,
  opts?: { signal?: AbortSignal },
): Promise<GatewayRequest> {
  if (proto === "anthropic") return decodeAnthropicToIR(body);
  if (proto === "responses") return decodeResponsesToIR(body, opts);
  return decodeChatToIR(body, opts);
}

// ---------------------------------------------------------------------------
// egress: IR -> chat (OpenAI)
// ---------------------------------------------------------------------------

function irToolChoiceToChat(c: IRToolChoice): string | Record<string, unknown> {
  if (c.mode === "required") return "required";
  if (c.mode === "none") return "none";
  if (c.mode === "named") return { type: "function", function: { name: c.name } };
  return "auto";
}

/** Encode the gateway IR as an OpenAI chat-completions request body. */
export function encodeIRToChat(
  ir: GatewayRequest,
  model: string,
  supportedEfforts?: readonly string[] | null,
): Record<string, unknown> {
  const out: Record<string, unknown> = { model, stream: ir.params.stream === true };
  // Classic `max_tokens` is the portable chat output-limit name: strict
  // upstreams (luna class) are renamed to `max_completion_tokens` by the
  // universal target-profile pass per attempt; unknown-param-strict
  // upstreams (Meta chat: "unknown parameter `max_completion_tokens`")
  // accept the classic name as-is.
  if (ir.params.maxTokens !== undefined) out.max_tokens = ir.params.maxTokens;
  const messages: Record<string, unknown>[] = [];
  if (ir.system) messages.push({ role: "system", content: ir.system });

  // OpenAI Chat Completions rejects `image_url` inside `role: "tool"` with 400
  // AND requires all `role: "tool"` responses for an assistant's `tool_calls`
  // to stay contiguous immediately after that assistant message. Collect tool
  // images across the contiguous tool_result batch and hoist ONE synthetic
  // `role: "user"` message immediately after the batch completes.
  const pendingToolImages: Array<{ toolUseId: string; images: IRToolResultImage[] }> = [];
  const flushPendingToolImages = () => {
    if (pendingToolImages.length === 0) return;
    const parts: Record<string, unknown>[] = [];
    for (const entry of pendingToolImages) {
      parts.push({
        type: "text",
        text: `[Attached image(s) from tool call ${entry.toolUseId}]`,
      });
      for (const img of entry.images) {
        parts.push({
          type: "image_url",
          image_url: { url: img.url },
        });
      }
    }
    pendingToolImages.length = 0;
    messages.push({ role: "user", content: parts });
  };

  for (const m of ir.messages) {
    if (m.role === "user") {
      type UserSegment =
        | { type: "text"; text: string }
        | { type: "image_url"; image_url: { url: string } };
      const segments: UserSegment[] = [];
      let hasMedia = false;
      const flushUserSegments = () => {
        if (segments.length === 0) return;
        if (!hasMedia) {
          messages.push({
            role: "user",
            content: segments.map((s) => (s as { type: "text"; text: string }).text).join("\n"),
          });
        } else {
          const content: Record<string, unknown>[] = [];
          let textRun: string[] = [];
          const flushTextRun = () => {
            if (textRun.length > 0) {
              content.push({ type: "text", text: textRun.join("\n") });
              textRun = [];
            }
          };
          for (const seg of segments) {
            if (seg.type === "text") textRun.push(seg.text);
            else {
              flushTextRun();
              content.push(seg);
            }
          }
          flushTextRun();
          messages.push({ role: "user", content });
        }
        segments.length = 0;
        hasMedia = false;
      };

      for (const b of m.blocks) {
        if (b.type === "tool_result") {
          const baseContent =
            b.content || (b.images && b.images.length > 0 ? "[Image attached in following user message]" : "");
          messages.push({
            role: "tool",
            tool_call_id: b.toolUseId,
            content: baseContent + (b.isError ? " [error]" : ""),
          });
          if (b.images && b.images.length > 0) {
            pendingToolImages.push({ toolUseId: b.toolUseId, images: b.images });
          }
        }
      }
      for (const b of m.blocks) {
        if (b.type === "text") {
          flushPendingToolImages();
          segments.push({ type: "text", text: b.text });
        } else if (b.type === "image") {
          flushPendingToolImages();
          hasMedia = true;
          segments.push({ type: "image_url", image_url: { url: b.url } });
        }
      }
      flushUserSegments();
    } else {
      flushPendingToolImages();
      const msg: Record<string, unknown> = { role: "assistant" };
      const texts: string[] = [];
      const reasonings: string[] = [];
      const toolCalls: Record<string, unknown>[] = [];
      for (const b of m.blocks) {
        if (b.type === "text") texts.push(b.text);
        else if (b.type === "tool_use") {
          toolCalls.push({
            id: b.id,
            type: "function",
            function: { name: b.name, arguments: JSON.stringify(b.input ?? {}) },
          });
        } else if (b.type === "thinking") {
          if (b.format === "google") {
            msg.extra_content = { ...asRecord(msg.extra_content), google: { thought_signature: b.data } };
            // Tool calls replay the signature too (Gemini requirement).
            for (const tc of toolCalls) {
              tc.extra_content = { ...asRecord(tc.extra_content), google: { thought_signature: b.data } };
            }
          } else if (b.format === "responses") {
            try {
              const parsed = JSON.parse(b.data);
              msg.responses_reasoning = parsed;
              msg.extra_content = { ...asRecord(msg.extra_content), responses_reasoning: parsed };
            } catch {}
          } else if (b.format === "text" && b.data) {
            reasonings.push(b.data);
          }
        }
      }
      // Attach google signature to tool calls that came after the block.
      // Gemini hard-requires thought_signature on functionCall parts: when
      // the IR turn carries one, replay it on EVERY tool call in the turn
      // (message-level extra_content AND each tool_calls[] entry). When the
      // turn has tool_calls but NO signature (fresh client multi-turn being
      // fanned out to a Gemini egress), encodeIR runs demoteUnsignedToolCalls
      // beforehand so signature-less tool turns become plain-text + image recap.
      const gsig = asRecord(asRecord(msg.extra_content).google).thought_signature;
      if (typeof gsig === "string" && gsig) {
        for (const tc of toolCalls) {
          if (!asRecord(asRecord(tc.extra_content).google).thought_signature) {
            tc.extra_content = { ...asRecord(tc.extra_content), google: { thought_signature: gsig } };
          }
        }
      }
      if (reasonings.length) msg.reasoning_content = reasonings.join("\n");
      if (texts.length) msg.content = texts.join("\n");
      if (toolCalls.length) msg.tool_calls = toolCalls;
      if (texts.length || toolCalls.length || msg.extra_content || msg.responses_reasoning) messages.push(msg);
    }
  }
  flushPendingToolImages();
  out.messages = messages;
  if (ir.tools.length) {
    out.tools = ir.tools.map((t) => ({
      type: "function",
      function: { name: t.name, description: t.description, parameters: t.parameters ?? {} },
    }));
    out.tool_choice = irToolChoiceToChat(ir.toolChoice);
  }
  if (ir.params.temperature !== undefined) out.temperature = ir.params.temperature;
  if (ir.params.topP !== undefined) out.top_p = ir.params.topP;
  if (ir.params.stopSequences?.length) out.stop = ir.params.stopSequences;
  // Reasoning-effort passthrough: MuseSpark-class reasoning models burn the
  // whole output budget on thinking unless told otherwise — a client that
  // says effort=low (chat `reasoning_effort`, Anthropic `thinking`,
  // Responses `reasoning.effort`) must have it honored on EVERY egress so
  // translated attempts don't 400/length where the native one succeeds.
  // Emit only when the client asked or the target is a reasoning family:
  // strict non-reasoning models (gpt-4o-mini class) 400 unknown params
  // (live 2026-09-26: anthropic->chat translation to gpt-4o-mini failed
  // with "Unrecognized request argument supplied: reasoning_effort").
  // normalizeForTarget strips any remainder for non-reasoning targets.
  const rawEffort =
    ir.params.reasoningEffort !== undefined
      ? ir.params.reasoningEffort
      : isReasoningTarget(model)
        ? "high"
        : undefined;
  const effectiveEffort = clampReasoningEffort(rawEffort, supportedEfforts);
  if (effectiveEffort !== undefined && !isReasoningOff(effectiveEffort)) {
    out.reasoning_effort = effectiveEffort;
  } else if (isReasoningOff(effectiveEffort) && isOpenWeightThinkingModel(model)) {
    // Open-weight always-thinking models (DeepSeek/Qwen/GLM/Kimi on vLLM/SGLang/Synthetic)
    // ignore absent reasoning_effort and think unconditionally unless given
    // chat_template_kwargs thinking-off flags. Different templates check
    // `thinking: false` (DeepSeek/SGLang) or `enable_thinking: false` (Qwen/vLLM),
    // so emit both. normalizeForTarget converts this to reasoning:{enabled:false}
    // for OpenRouter and strips it for strict proprietary APIs.
    out.chat_template_kwargs = { thinking: false, enable_thinking: false };
  }
  if (out.stream === true) out.stream_options = { include_usage: true };
  return out;
}

// ---------------------------------------------------------------------------
// egress: IR -> anthropic
// ---------------------------------------------------------------------------

function irToolChoiceToAnthropic(c: IRToolChoice): Record<string, unknown> | undefined {
  if (c.mode === "required") return { type: "any" };
  if (c.mode === "none") return { type: "none" };
  if (c.mode === "named") return { type: "tool", name: c.name };
  return undefined; // default auto — omit
}

/** Convert a `data:` or `http(s):` URL into an Anthropic `image.source` object. */
export function dataUrlToAnthropicSource(url: string, fallbackMediaType?: string): Record<string, unknown> | null {
  if (typeof url !== "string") return null;
  const trimmed = url.trim();
  if (!trimmed) return null;
  const m = /^data:([^;,]*);base64,(.*)$/is.exec(trimmed);
  if (m) {
    const mediaType = m[1]!.trim() || fallbackMediaType?.trim() || "image/png";
    const data = m[2]!.replace(/\s+/g, "");
    if (!data) return null;
    return { type: "base64", media_type: mediaType, data };
  }
  if (/^https?:\/\/\S+$/i.test(trimmed)) {
    return { type: "url", url: trimmed };
  }
  return null;
}

function dataUrlToAnthropicImage(url: string, mediaType?: string): Record<string, unknown> | null {
  const source = dataUrlToAnthropicSource(url, mediaType);
  if (!source) return null;
  return { type: "image", source };
}

/** Encode the gateway IR as an Anthropic messages request body. */
export function encodeIRToAnthropic(
  ir: GatewayRequest,
  model: string,
  supportedEfforts?: readonly string[] | null,
): Record<string, unknown> {
  const out: Record<string, unknown> = { model, stream: ir.params.stream === true };
  out.max_tokens = ir.params.maxTokens ?? 4096;
  // Pending user fragments accumulate until a tool_result (or the message
  // end) forces a flush — Anthropic nests tool_result blocks inside a user
  // message while chat/responses want one message per result.
  const messages: Record<string, unknown>[] = [];
  let textBuf = "";
  let media: Record<string, unknown>[] = [];
  const flushUser = () => {
    if (!textBuf && media.length === 0) return;
    const prev = messages[messages.length - 1];
    if (prev && prev.role === "user") {
      if (typeof prev.content === "string") {
        const parts: Record<string, unknown>[] = [];
        const mergedText = prev.content && textBuf ? `${prev.content}\n${textBuf}` : prev.content || textBuf;
        if (media.length === 0) {
          prev.content = mergedText;
        } else {
          if (mergedText) parts.push({ type: "text", text: mergedText });
          parts.push(...media);
          prev.content = parts;
        }
      } else if (Array.isArray(prev.content)) {
        if (textBuf) (prev.content as Record<string, unknown>[]).push({ type: "text", text: textBuf });
        (prev.content as Record<string, unknown>[]).push(...media);
      }
    } else if (media.length === 0) {
      messages.push({ role: "user", content: textBuf });
    } else {
      const parts: Record<string, unknown>[] = [];
      if (textBuf) parts.push({ type: "text", text: textBuf });
      parts.push(...media);
      messages.push({ role: "user", content: parts });
    }
    textBuf = "";
    media = [];
  };

  for (const m of ir.messages) {
    if (m.role === "assistant") {
      flushUser();
      const content: Record<string, unknown>[] = [];
      for (const b of m.blocks) {
        if (b.type === "text" && b.text) content.push({ type: "text", text: b.text });
        else if (b.type === "tool_use") {
          content.push({ type: "tool_use", id: b.id, name: b.name, input: b.input ?? {} });
        } else if (b.type === "thinking") {
          if (b.format === "text") {
            content.push({
              type: "thinking",
              thinking: b.data,
              ...(b.signature ? { signature: b.signature } : {}),
            });
          } else {
            content.push({ type: "redacted_thinking", data: b.data });
          }
        }
      }
      if (content.length) messages.push({ role: "assistant", content });
    } else {
      for (const b of m.blocks) {
        if (b.type === "text") textBuf += (textBuf ? "\n" : "") + b.text;
        else if (b.type === "image") {
          const img = dataUrlToAnthropicImage(b.url, b.mediaType);
          if (img) media.push(img);
        } else if (b.type === "tool_result") {
          flushUser();
          const hasImages = (b.images ?? []).length > 0;
          // Anthropic rejects image blocks inside is_error: true tool_results.
          const validImages = b.isError
            ? []
            : (b.images ?? [])
                .map((img) => dataUrlToAnthropicImage(img.url, img.mediaType))
                .filter((x): x is Record<string, unknown> => x !== null);
          const textBody =
            b.isError && hasImages
              ? b.content
                ? `${b.content}\n[image omitted from error tool_result]`
                : "[image omitted from error tool_result]"
              : b.content;
          const toolContent: string | Record<string, unknown>[] =
            validImages.length > 0
              ? [
                  ...(textBody ? [{ type: "text", text: textBody }] : []),
                  ...validImages,
                ]
              : textBody;
          const trBlock: Record<string, unknown> = {
            type: "tool_result",
            tool_use_id: b.toolUseId,
            content: toolContent,
            ...(b.isError ? { is_error: true as const } : {}),
          };
          const prev = messages[messages.length - 1];
          if (prev && prev.role === "user") {
            if (typeof prev.content === "string") {
              prev.content = prev.content ? [trBlock, { type: "text", text: prev.content }] : [trBlock];
            } else if (Array.isArray(prev.content)) {
              const arr = prev.content as Record<string, unknown>[];
              // Keep tool_result blocks grouped at the start of the user turn.
              let insertIdx = 0;
              while (insertIdx < arr.length && asRecord(arr[insertIdx]).type === "tool_result") {
                insertIdx++;
              }
              arr.splice(insertIdx, 0, trBlock);
            }
          } else {
            messages.push({ role: "user", content: [trBlock] });
          }
        }
      }
    }
  }
  flushUser();
  out.messages = messages;
  if (ir.system) out.system = ir.system;
  if (ir.tools.length) {
    out.tools = ir.tools.map((t) => ({
      name: t.name,
      description: t.description,
      input_schema: t.parameters ?? { type: "object" },
    }));
    const choice = irToolChoiceToAnthropic(ir.toolChoice);
    if (choice !== undefined) out.tool_choice = choice;
  }
  if (ir.params.temperature !== undefined) out.temperature = ir.params.temperature;
  if (ir.params.topP !== undefined) out.top_p = ir.params.topP;
  if (ir.params.stopSequences?.length) out.stop_sequences = ir.params.stopSequences;
  // Manual thinking needs at least 1024 tokens, strictly below max_tokens.
  // Only enable it for known capable Claude families; small output budgets
  // and forced tool choice cannot support manual thinking.
  const effort = clampReasoningEffort(ir.params.reasoningEffort, supportedEfforts);
  const adaptiveTarget = isAnthropicAdaptiveTarget(model);
  const supportsThinking =
    adaptiveTarget || /claude.*(?:3[.-]7|(?:sonnet|opus|haiku)[.-]4|4[.-](?:sonnet|opus))/.test(model.toLowerCase());
  const budget = Math.min(({ minimum: 1024, low: 1024, medium: 4096, high: 8192, xhigh: 10000, max: 10000 } as Record<string, number>)[effort ?? ""] ?? 1024, Number(out.max_tokens) - 1);
  if (supportsThinking && isReasoningOff(effort)) {
    out.thinking = { type: "disabled" };
  } else if (supportsThinking && effort && budget >= 1024 && !["required", "named"].includes(ir.toolChoice.mode)) {
    if (adaptiveTarget) {
      const adaptiveEffort = effort === "minimum" ? "low" : effort;
      out.thinking = { type: "adaptive" };
      out.output_config = { effort: adaptiveEffort };
    } else {
      out.thinking = { type: "enabled", budget_tokens: budget };
    }
    delete out.temperature;
    delete out.top_p;
  }
  return out;
}

// ---------------------------------------------------------------------------
// egress: IR -> responses
// ---------------------------------------------------------------------------

/** Encode the gateway IR as an OpenAI Responses request body. */
export function encodeIRToResponses(
  ir: GatewayRequest,
  model: string,
  supportedEfforts?: readonly string[] | null,
): Record<string, unknown> {
  const out: Record<string, unknown> = { model, stream: ir.params.stream === true };
  if (ir.params.maxTokens !== undefined) out.max_output_tokens = ir.params.maxTokens;
  if (ir.system) out.instructions = ir.system;
  const input: Record<string, unknown>[] = [];
  for (const m of ir.messages) {
    if (m.role === "user") {
      const content: Record<string, unknown>[] = [];
      for (const b of m.blocks) {
        if (b.type === "text") content.push({ type: "input_text", text: b.text });
        else if (b.type === "image") content.push({ type: "input_image", image_url: b.url });
        else if (b.type === "tool_result") {
          if (content.length) {
            input.push({ type: "message", role: "user", content });
            content.length = 0;
          }
          const outText = b.content + (b.isError ? " [error]" : "");
          const output: string | Record<string, unknown>[] =
            b.images && b.images.length > 0
              ? [
                  ...(outText ? [{ type: "input_text", text: outText }] : []),
                  ...b.images.map((img) => ({ type: "input_image", image_url: img.url })),
                ]
              : outText;
          input.push({
            type: "function_call_output",
            call_id: b.toolUseId,
            output,
          });
        }
      }
      if (content.length) input.push({ type: "message", role: "user", content });
    } else {
      const assistantTexts: string[] = [];
      for (const b of m.blocks) {
        if (b.type === "text") assistantTexts.push(b.text);
        else if (b.type === "tool_use") {
          if (assistantTexts.length) {
            input.push({ type: "message", role: "assistant", content: assistantTexts.join("\n") });
            assistantTexts.length = 0;
          }
          input.push({
            type: "function_call",
            call_id: b.id,
            name: b.name,
            arguments: JSON.stringify(b.input ?? {}),
          });
        } else if (b.type === "thinking" && b.format === "text") {
          if (assistantTexts.length) {
            input.push({ type: "message", role: "assistant", content: assistantTexts.join("\n") });
            assistantTexts.length = 0;
          }
          input.push({ type: "reasoning", summary: [{ type: "summary_text", text: b.data }] });
        }
        // google/responses opaque thinking has no Responses input
        // representation — dropped (same-proto round-trip keeps it via
        // the response path, not the request path).
      }
      if (assistantTexts.length) input.push({ type: "message", role: "assistant", content: assistantTexts.join("\n") });
    }
  }
  out.input = input;
  if (ir.tools.length) {
    out.tools = ir.tools.map((t) => ({
      type: "function",
      name: t.name,
      description: t.description,
      parameters: t.parameters ?? { type: "object" },
    }));
    const c = ir.toolChoice;
    out.tool_choice = c.mode === "required" ? "required" : c.mode === "none" ? "none" : c.mode === "named" ? { type: "function", name: c.name } : "auto";
  }
  if (ir.params.temperature !== undefined) out.temperature = ir.params.temperature;
  if (ir.params.topP !== undefined) out.top_p = ir.params.topP;
  const effectiveEffort = clampReasoningEffort(ir.params.reasoningEffort, supportedEfforts);
  if (effectiveEffort !== undefined && !isReasoningOff(effectiveEffort)) out.reasoning = { effort: effectiveEffort };
  return out;
}

/** Encode the gateway IR to any egress protocol body. */
export function encodeIR(
  proto: Proto,
  ir: GatewayRequest,
  model: string,
  opts?: { supportedEfforts?: readonly string[] | null },
): Record<string, unknown> {
  // Empty model = keep the ingress model id (the loop only passes "" when
  // the target has no model override); the legacy bridges preserved it too.
  const m = model || ir.model;
  const supportedEfforts = opts?.supportedEfforts;
  if (proto === "anthropic") return encodeIRToAnthropic(ir, m, supportedEfforts);
  if (proto === "responses") return encodeIRToResponses(ir, m, supportedEfforts);
  const effectiveIR = isGeminiModel(m) ? demoteUnsignedToolCalls(ir) : ir;
  return encodeIRToChat(effectiveIR, m, supportedEfforts);
}

/** Gemini chat models hard-require thought_signature on functionCall parts. */
function isGeminiModel(model: string): boolean {
  const m = model.toLowerCase();
  return m.includes("gemini") || m.includes("gemma");
}

/**
 * Demote signature-less tool_use and tool_result IR blocks to user/assistant
 * recap blocks so Gemini answers without functionCall parts when no replayable
 * Google thought_signature is present. Any images attached to a demoted
 * tool_result are preserved as IRImageBlocks immediately after the
 * `[tool result <id>]` IRTextBlock. Non-mutating (safe across failover).
 */
export function demoteUnsignedToolCalls(ir: GatewayRequest): GatewayRequest {
  const signedToolCallIds = new Set<string>();
  let changed = false;

  const pass1: IRMessage[] = ir.messages.map((m) => {
    if (m.role !== "assistant") return m;
    const hasToolUse = m.blocks.some((b) => b.type === "tool_use");
    if (!hasToolUse) return m;
    const hasGoogleSig = m.blocks.some(
      (b) => b.type === "thinking" && b.format === "google" && typeof b.data === "string" && b.data.length > 0,
    );
    if (hasGoogleSig) {
      for (const b of m.blocks) {
        if (b.type === "tool_use" && b.id) signedToolCallIds.add(b.id);
      }
      return m;
    }
    changed = true;
    const blocks: IRBlock[] = m.blocks.map((b) => {
      if (b.type === "tool_use") {
        return {
          type: "text",
          text: `[tool call ${b.name || "unknown"}: ${JSON.stringify(b.input ?? {})}]`,
        };
      }
      return b;
    });
    return { role: "assistant", blocks };
  });

  const outMessages: IRMessage[] = [];
  let prevWasDemoted = false;
  for (const m of pass1) {
    if (m.role !== "user") {
      outMessages.push(m);
      prevWasDemoted = false;
      continue;
    }
    let msgDemoted = false;
    const nextBlocks: IRBlock[] = [];
    for (const b of m.blocks) {
      if (b.type === "tool_result" && !signedToolCallIds.has(b.toolUseId)) {
        msgDemoted = true;
        changed = true;
        const suffix = b.isError ? " [error]" : "";
        nextBlocks.push({
          type: "text",
          text: `[tool result ${b.toolUseId}]: ${b.content}${suffix}`,
        });
        if (b.images && b.images.length > 0) {
          for (const img of b.images) {
            nextBlocks.push({
              type: "image",
              url: img.url,
              ...(img.mediaType ? { mediaType: img.mediaType } : {}),
            });
          }
        }
      } else {
        nextBlocks.push(b);
      }
    }
    const prev = outMessages[outMessages.length - 1];
    if (
      prev &&
      prev.role === "user" &&
      (msgDemoted || prevWasDemoted) &&
      !prev.blocks.some((x) => x.type === "tool_result") &&
      !nextBlocks.some((x) => x.type === "tool_result")
    ) {
      outMessages[outMessages.length - 1] = {
        ...prev,
        blocks: [...prev.blocks, ...nextBlocks],
      };
      prevWasDemoted = true;
    } else {
      outMessages.push(msgDemoted ? { role: "user", blocks: nextBlocks } : m);
      prevWasDemoted = msgDemoted;
    }
  }

  if (!changed) return ir;
  return { ...ir, messages: outMessages };
}

// ---------------------------------------------------------------------------
// response path: upstream body (buffered JSON) -> IR -> client body
// ---------------------------------------------------------------------------

export interface IRResponse {
  id: string;
  model: string;
  /** Visible text. Reasoning has its own token metric and remains billable. */
  text: string;
  toolUses: Array<{ id: string; name: string; input: unknown }>;
  /** Opaque thinking for same-family round-trips. */
  thinking: Extract<IRBlock, { type: "thinking" }>[];
  finish: "stop" | "length" | "tool_calls" | "content_filter";
  inTok: number;
  cacheTok: number;
  cacheCreation?: number;
  billableOutTok?: number;
  outTok: number;
  /** Reasoning tokens (visible-text-excluded). Emitted as real
   *  `reasoning_tokens` in responses usage — strict clients (codex) 500
   *  when the field is missing. */
  reasonTok: number;
  /** True when usage was absent and had to be estimated. */
  usageEstimated: boolean;
  /** Whether any upstream usage category was nonzero before estimation. */
  reportedUsage: boolean;
  /** Raw request-body size (chars) — reserved for future input guards. */
  requestChars?: number;
  error?: { type: string; message: string };
}

function parseJsonObject(text: string): Record<string, unknown> {
  try {
    const v = JSON.parse(text);
    return asRecord(Array.isArray(v) ? v[0] : v);
  } catch {
    return {};
  }
}

/** Parse a buffered upstream response of any protocol into an IRResponse.
 *
 *  The caller owns input estimation. An entirely zero usage report with
 *  actual content may be flagged for the record() fallback; any nonzero
 *  reported category remains authoritative. */
export function decodeResponseToIR(
  via: Proto,
  text: string,
  fallbackModel: string,
  bodyInEstimate?: number,
): IRResponse {
  const dec =
    via === "anthropic"
      ? decodeAnthropicResponseToIR(text, fallbackModel)
      : via === "responses"
        ? decodeResponsesResponseToIR(text, fallbackModel)
        : decodeChatResponseToIR(text, fallbackModel);
  if (bodyInEstimate !== undefined && bodyInEstimate > 0 && !dec.reportedUsage && (!!dec.text || dec.toolUses.length > 0 || dec.thinking.length > 0)) {
    dec.usageEstimated = true;
  }
  return dec;
}

function decodeChatResponseToIR(text: string, fallbackModel: string): IRResponse {
  const j = parseJsonObject(text);
  const choices = asArr(j.choices);
  const first = asRecord(choices[0]);
  const message = asRecord(first.message);
  const toolUses: IRResponse["toolUses"] = [];
  for (const tc of asArr(message.tool_calls)) {
    const r = asRecord(tc);
    const fn = asRecord(r.function);
    let input: unknown = {};
    if (typeof fn.arguments === "string" && fn.arguments) {
      try {
        input = JSON.parse(fn.arguments);
      } catch {
        input = {};
      }
    }
    if (typeof r.id === "string" && typeof fn.name === "string") {
      toolUses.push({ id: r.id, name: fn.name, input });
    }
  }
  const thinking: Extract<IRBlock, { type: "thinking" }>[] = [];
  const extra = asRecord(message.extra_content);
  const rr = asRecord(extra.responses_reasoning ?? (message as any).responses_reasoning);
  if (rr && (rr.id || rr.encrypted_content)) {
    thinking.push({
      type: "thinking",
      format: "responses",
      data: JSON.stringify({
        type: "reasoning",
        id: typeof rr.id === "string" ? rr.id : "",
        ...(typeof rr.encrypted_content === "string" ? { encrypted_content: rr.encrypted_content } : {}),
      }),
    });
  } else {
    let sig: unknown = asRecord(extra.google).thought_signature;
    if (!sig) {
      for (const tc of asArr(message.tool_calls)) {
        const s = asRecord(asRecord(asRecord(tc).extra_content).google).thought_signature;
        if (typeof s === "string" && s) {
          sig = s;
          break;
        }
      }
    }
    if (typeof sig === "string" && sig) thinking.push({ type: "thinking", format: "google", data: sig });
  }
  const plainReasoning =
    typeof (message as any).reasoning_content === "string" && (message as any).reasoning_content
      ? ((message as any).reasoning_content as string)
      : typeof (message as any).reasoning === "string" && (message as any).reasoning
        ? ((message as any).reasoning as string)
        : "";
  if (plainReasoning) {
    thinking.push({ type: "thinking", format: "text", data: plainReasoning });
  }
  const u = asRecord(j.usage ?? asRecord(j.error).usage);
  const prompt = Number(u.prompt_tokens ?? 0) || 0;
  // Same dialect split as the stream parser: `prompt_cache_hit_tokens`
  // is the DeepSeek-native cache field, top-level `reasoning_tokens`
  // the GLM/Kimi/Qwen one.
  const cached = Number(asRecord(u.prompt_tokens_details).cached_tokens ?? u.prompt_cache_hit_tokens ?? 0) || 0;
  const completion = Number(u.completion_tokens ?? 0) || 0;
  const reasonTok = Math.min(completion, Math.max(0, Number(asRecord(u.completion_tokens_details).reasoning_tokens ?? u.reasoning_tokens ?? 0) || 0));
  const outTok = Math.max(0, completion - reasonTok);
  const visibleText = typeof message.content === "string" ? message.content : typeof first.text === "string" ? first.text : "";
  // Estimate output only when every reported category is zero and content
  // arrived. Input/cache estimation is handled by record().
  const reportedUsage = prompt > 0 || cached > 0 || completion > 0 || reasonTok > 0;
  let estimated = false;
  let finalOut = outTok;
  if (!reportedUsage && (visibleText.length > 0 || toolUses.length > 0)) {
    finalOut = estimateBufferedOutTok(visibleText, toolUses, thinking);
    estimated = true;
  }
  const finish = String(first.finish_reason ?? "stop");
  return {
    id: typeof j.id === "string" ? j.id : "",
    model: typeof j.model === "string" && j.model ? j.model : fallbackModel,
    text: visibleText,
    toolUses,
    thinking,
    finish: finish === "length" ? "length" : finish === "tool_calls" ? "tool_calls" : finish === "content_filter" ? "content_filter" : "stop",
    inTok: Math.max(0, prompt - cached),
    cacheTok: Math.max(0, cached),
    outTok: finalOut,
    billableOutTok: completion > 0 ? completion : finalOut,
    reasonTok,
    usageEstimated: estimated,
    reportedUsage,
  };
}

function decodeAnthropicResponseToIR(text: string, fallbackModel: string): IRResponse {
  const j = parseJsonObject(text);
  let outText = "";
  const toolUses: IRResponse["toolUses"] = [];
  const thinking: Extract<IRBlock, { type: "thinking" }>[] = [];
  for (const b of asArr(j.content)) {
    const block = asRecord(b);
    if (block.type === "text" && typeof block.text === "string") outText += (outText ? "\n" : "") + block.text;
    else if (block.type === "tool_use") {
      toolUses.push({
        id: String(block.id ?? ""),
        name: String(block.name ?? ""),
        input: block.input ?? {},
      });
    } else if (block.type === "thinking" && (typeof block.thinking === "string" || typeof block.signature === "string")) {
      const thinkingText = typeof block.thinking === "string" ? block.thinking : "";
      const sig = typeof block.signature === "string" && block.signature ? block.signature : undefined;
      if (thinkingText || sig) {
        thinking.push({ type: "thinking", format: "text", data: thinkingText, ...(sig ? { signature: sig } : {}) });
      }
    } else if (block.type === "redacted_thinking" && typeof block.data === "string" && block.data) {
      let isResponses = false;
      try {
        if (block.data.startsWith("{")) {
          const parsed = JSON.parse(block.data);
          if (parsed && parsed.type === "reasoning" && typeof parsed.id === "string" && parsed.id.startsWith("rs_")) {
            thinking.push({ type: "thinking", format: "responses", data: block.data });
            isResponses = true;
          }
        }
      } catch {}
      if (!isResponses) thinking.push({ type: "thinking", format: "google", data: block.data });
    }
  }
  const u = asRecord(j.usage ?? asRecord(j.error).usage);
  const input = Number(u.input_tokens ?? 0) || 0;
  const cacheRead = Number(u.cache_read_input_tokens ?? 0) || 0;
  const cacheCreation = Number(u.cache_creation_input_tokens ?? 0) || 0;
  const stop = String(j.stop_reason ?? "end_turn");
  const outReported = Number(u.output_tokens ?? 0) || 0;
  // Estimate output only when every reported category is zero and content
  // arrived. Input/cache estimation is handled by record().
  const reasonTok = Math.max(0, Number(asRecord(u.output_tokens_details).thinking_tokens ?? 0) || 0);
  const reportedUsage = input > 0 || cacheRead > 0 || cacheCreation > 0 || outReported > 0 || reasonTok > 0;
  let estimated = false;
  let finalOut = outReported;
  if (!reportedUsage && (outText.length > 0 || toolUses.length > 0)) {
    finalOut = estimateBufferedOutTok(outText, toolUses, thinking);
    estimated = true;
  }
  return {
    id: typeof j.id === "string" ? j.id : "",
    model: typeof j.model === "string" && j.model ? j.model : fallbackModel,
    text: outText,
    toolUses,
    thinking,
    finish: stop === "max_tokens" ? "length" : toolUses.length ? "tool_calls" : stop === "refusal" ? "content_filter" : "stop",
    inTok: input,
    cacheTok: cacheRead + cacheCreation,
    cacheCreation,
    outTok: finalOut,
    billableOutTok: outReported > 0 ? outReported : finalOut,
    reasonTok,
    usageEstimated: estimated,
    reportedUsage,
  };
}

function decodeResponsesResponseToIR(text: string, fallbackModel: string): IRResponse {
  const j = parseJsonObject(text);
  let outText = "";
  const toolUses: IRResponse["toolUses"] = [];
  const thinking: Extract<IRBlock, { type: "thinking" }>[] = [];
  for (const item of asArr(j.output)) {
    const r = asRecord(item);
    if (r.type === "message") {
      for (const p of asArr(r.content)) {
        const t = blockText(p);
        if (t) outText += (outText ? "\n" : "") + t;
      }
    } else if (r.type === "function_call") {
      let args: unknown = {};
      if (typeof r.arguments === "string" && r.arguments) {
        try {
          args = JSON.parse(r.arguments);
        } catch {
          args = {};
        }
      }
      toolUses.push({
        id: typeof r.call_id === "string" ? r.call_id : typeof r.id === "string" ? r.id : "",
        name: typeof r.name === "string" ? r.name : "",
        input: args,
      });
    } else if (r.type === "reasoning") {
      const texts: string[] = [];
      for (const s of asArr(r.summary)) texts.push(blockText(s));
      for (const c of asArr(r.content)) texts.push(blockText(c));
      const t = texts.filter(Boolean).join("\n");
      if (t) thinking.push({ type: "thinking", format: "text", data: t });
    }
  }
  // Fallback: some providers echo output_text at the top level.
  if (!outText && !toolUses.length && typeof j.output_text === "string") outText = j.output_text;
  const u = asRecord(j.usage ?? asRecord(j.response).usage ?? asRecord(j.error).usage);
  const input = Number(u.input_tokens ?? 0) || 0;
  const cached = Number(asRecord(u.input_tokens_details).cached_tokens ?? 0) || 0;
  const output = Number(u.output_tokens ?? 0) || 0;
  const reasonTok = Math.max(0, Number(asRecord(u.output_tokens_details).reasoning_tokens ?? 0) || 0);
  const outTok = Math.max(0, output - reasonTok);
  // Estimate output only when every reported category is zero and content
  // arrived. Input/cache estimation is handled by record().
  const reportedUsage = input > 0 || cached > 0 || output > 0 || reasonTok > 0;
  let estimated = false;
  let finalOut = outTok;
  if (!reportedUsage && (outText.length > 0 || toolUses.length > 0)) {
    finalOut = estimateBufferedOutTok(outText, toolUses, thinking);
    estimated = true;
  }
  return {
    id: typeof j.id === "string" ? j.id : "",
    model: typeof j.model === "string" && j.model ? j.model : fallbackModel,
    text: outText,
    toolUses,
    thinking,
    finish: j.status === "incomplete" ? "length" : toolUses.length ? "tool_calls" : "stop",
    ...(j.status === "failed" ? { error: { type: String(asRecord(j.error).code ?? "api_error"), message: String(asRecord(j.error).message ?? "Upstream response failed") } } : {}),
    inTok: Math.max(0, input - cached),
    cacheTok: Math.max(0, cached),
    outTok: finalOut,
    billableOutTok: output > 0 ? output : finalOut,
    reasonTok,
    usageEstimated: estimated,
    reportedUsage,
  };
}

/** Full output estimate for the buffered path: text + tool-arg JSON
 *  (both via the btdby4 text counter) + opaque thinking payloads. */
function estimateBufferedOutTok(
  text: string,
  toolUses: Array<{ input: unknown }>,
  thinking: Array<{ format: string; data: string }>,
): number {
  let total = 0;
  if (text) total += countTextTokens(text);
  for (const t of toolUses) {
    try {
      total += countTextTokens(JSON.stringify(t.input ?? {}));
    } catch {
      total += 1;
    }
  }
  for (const th of thinking) {
    if (th.format === "text") total += countTextTokens(th.data);
    else total += estimateThinkingTokens(th.data);
  }
  return Math.max(1, total);
}

// ---------------------------------------------------------------------------
// response path: IR -> client body (buffered JSON)
// ---------------------------------------------------------------------------

/** Encode an IRResponse as the client's protocol (buffered JSON body). */
export function encodeResponseFromIR(proto: Proto, r: IRResponse, fallbackModel: string): string {
  const model = r.model || fallbackModel;
  if (r.error && proto !== "responses") return envelopeErrorIR(proto, 502, r.error.message, r.error.type);
  if (proto === "anthropic") {
    const content: Record<string, unknown>[] = [];
    for (const t of r.thinking) {
      if (t.format === "text") {
        content.push({
          type: "thinking",
          thinking: t.data,
          ...(t.signature ? { signature: t.signature } : {}),
        });
      } else {
        content.push({ type: "redacted_thinking", data: t.data });
      }
    }
    if (r.text) content.push({ type: "text", text: r.text });
    for (const t of r.toolUses) content.push({ type: "tool_use", id: t.id, name: t.name, input: t.input ?? {} });
    return JSON.stringify({
      id: r.id || `msg_${Date.now().toString(36)}`,
      type: "message",
      role: "assistant",
      model,
      content,
      stop_reason: r.toolUses.length ? "tool_use" : r.finish === "length" ? "max_tokens" : r.finish === "content_filter" ? "refusal" : "end_turn",
      stop_sequence: null,
      usage: {
        input_tokens: r.inTok,
        output_tokens: r.outTok + r.toolUses.length * 0, // tool JSON is provider-side; usage comes from upstream
        cache_read_input_tokens: r.cacheTok,
      },
    });
  }
  if (proto === "responses") {
    const output: Record<string, unknown>[] = [];
    for (const t of r.thinking) {
      if (t.format === "text") output.push({ type: "reasoning", summary: [{ type: "summary_text", text: t.data }] });
    }
    if (r.text || !r.toolUses.length) {
      output.push({
        type: "message",
        id: `msg_${(r.id || "tmp").replace(/[^a-zA-Z0-9]/g, "").slice(0, 24) || "tmp"}`,
        role: "assistant",
        status: "completed",
        content: [{ type: "output_text", text: r.text, annotations: [] }],
      });
    }
    for (const t of r.toolUses) {
      output.push({
        type: "function_call",
        id: t.id,
        call_id: t.id,
        name: t.name,
        arguments: JSON.stringify(t.input ?? {}),
        status: "completed",
      });
    }
    return JSON.stringify({
      id: r.id || `resp_${Date.now().toString(36)}`,
      object: "response",
      created_at: Date.now() / 1000,
      model,
      status: r.error ? "failed" : r.finish === "length" || r.finish === "content_filter" ? "incomplete" : "completed",
      error: r.error ? { code: r.error.type, message: r.error.message } : null,
      incomplete_details: r.finish === "length" || r.finish === "content_filter" ? { reason: r.finish === "length" ? "max_output_tokens" : "content_filter" } : null,
      output,
      usage: {
        input_tokens: r.inTok + r.cacheTok,
        input_tokens_details: { cached_tokens: r.cacheTok },
        output_tokens: r.outTok,
        output_tokens_details: { reasoning_tokens: r.reasonTok },
        total_tokens: r.inTok + r.cacheTok + r.outTok,
      },
    });
  }
  // chat
  const message: Record<string, unknown> = { role: "assistant", content: r.text };
  if (r.toolUses.length) {
    message.tool_calls = r.toolUses.map((t) => ({
      id: t.id,
      type: "function",
      function: { name: t.name, arguments: JSON.stringify(t.input ?? {}) },
    }));
  }
  for (const t of r.thinking) {
    if (t.format === "google") {
      (message as any).extra_content = { ...(message as any).extra_content, google: { thought_signature: t.data } };
    } else if (t.format === "responses") {
      try {
        const parsed = JSON.parse(t.data);
        (message as any).responses_reasoning = parsed;
        (message as any).extra_content = { ...(message as any).extra_content, responses_reasoning: parsed };
      } catch {}
    } else if (t.format === "text") {
      (message as any).reasoning_content = t.data;
    }
  }
  return JSON.stringify({
    id: r.id || `chatcmpl-${Date.now().toString(36)}`,
    object: "chat.completion",
    created: Math.floor(Date.now() / 1000),
    model,
    choices: [
      {
        index: 0,
        message,
        finish_reason: r.finish,
        logprobs: null,
      },
    ],
    usage: {
      prompt_tokens: r.inTok + r.cacheTok,
      completion_tokens: r.outTok,
      total_tokens: r.inTok + r.cacheTok + r.outTok,
      prompt_tokens_details: { cached_tokens: r.cacheTok },
    },
  });
}


// ---------------------------------------------------------------------------
// errors: upstream body -> client envelope (via IR message extraction)
// ---------------------------------------------------------------------------

/** Extract a human message from an upstream error body of any protocol. */
export function errorMessageFromBody(via: Proto, bodyText: string): string {
  void via;
  let message = bodyText.slice(0, 2000);
  try {
    const parsed = JSON.parse(bodyText);
    const j = asRecord(Array.isArray(parsed) ? parsed[0] : parsed);
    const err = asRecord(j.error);
    if (typeof err.message === "string" && err.message) message = err.message;
    else if (typeof j.message === "string" && j.message) message = j.message;
    // Aggregators (e.g. OpenRouter) wrap the actionable upstream 4xx reason
    // inside `error.metadata.raw` while leaving `error.message` generic
    // ("Provider returned error"). Preserve that detail across protocol
    // re-enveloping so downstream classifiers (overflow/vision/quota) still see it.
    const meta = asRecord(err.metadata);
    if (typeof meta.raw === "string" && meta.raw.trim()) {
      let detail = meta.raw.trim();
      try {
        const inner = JSON.parse(detail);
        const ij = asRecord(Array.isArray(inner) ? inner[0] : inner);
        const ierr = asRecord(ij.error);
        if (typeof ierr.message === "string" && ierr.message.trim()) detail = ierr.message.trim();
        else if (typeof ij.message === "string" && ij.message.trim()) detail = ij.message.trim();
      } catch {
        /* keep raw detail string */
      }
      if (detail && !message.includes(detail)) {
        message = `${message}: ${detail}`.slice(0, 2000);
      }
    }
  } catch {
    /* keep raw text */
  }
  return message;
}

/** Envelope an error message in the client's protocol. */
export function envelopeErrorIR(proto: Proto, status: number, message: string, type?: string): string {
  if (proto === "openai" || proto === "responses") {
    return JSON.stringify({
      error: { message, type: type ?? (status === 401 ? "authentication_error" : "invalid_request_error"), code: null },
    });
  }
  const aType =
    type ??
    (status === 401
      ? "authentication_error"
      : status === 429
        ? "rate_limit_error"
        : status >= 500
          ? "api_error"
          : "invalid_request_error");
  return JSON.stringify({ type: "error", error: { type: aType, message } });
}

/** Re-envelope an upstream error body (any protocol) to the client's protocol. */
export function reEnvelopeErrorIR(clientProto: Proto, via: Proto, _status: number, body: string): string {
  return envelopeErrorIR(clientProto, _status, errorMessageFromBody(via, body));
}

// ---------------------------------------------------------------------------
// streaming: generic IR stream translator (any upstream SSE -> any client SSE)
//
// Any new protocol plugs in ONE SSE event parser (upstream -> IR delta) and
// ONE SSE event writer (IR delta -> client) and instantly gets the full
// matrix in both directions. Parsers are line-oriented: each upstream chunk
// is split into lines and the protocol parser extracts text/tool/usage
// deltas; the writer emits the client protocol's event sequence.
// ---------------------------------------------------------------------------

export interface IRStreamDelta {
  text?: string;
  /** True for thinking text (reasoning_content), shown separately from visible output. */
  thinking?: boolean;
  /** Cryptographic signature delta for an Anthropic `thinking` block. */
  thinkingSignature?: string;
  toolUse?: { id: string; name: string; inputDelta: string; thoughtSignature?: string; index?: number };
  usage?: { inTok: number; cacheTok: number; outTok: number; cacheCreation?: number; reasonTok?: number; billableOutTok?: number };
  finish?: "stop" | "length" | "tool_calls";
  error?: { type: string; message: string };
}

/** Serialize IR deltas into client SSE frames. Stateful per stream. */
export interface IRStreamWriter {
  feed(deltas: IRStreamDelta[]): Uint8Array[];
  flush(): Uint8Array[];
  dispose?(): void;
}

const te = new TextEncoder();
const sseBytes = (payload: string): Uint8Array => te.encode(payload);

/** Adopt an (in, cache) split from a cumulative usage snapshot. Chat
 *  stacks differ: some report usage once at the end, vLLM-style stacks
 *  attach a cumulative usage object to EVERY chunk — early snapshots
 *  carry the full prompt as fresh input and only the terminal chunk
 *  breaks out `cached_tokens`. Per-key max() would keep the early
 *  inTok AND the late cacheTok (double-counting the prompt); instead
 *  the pair comes from the snapshot with the largest prompt total,
 *  ties going to the snapshot with more cached detail. Returns true
 *  when the pair was adopted. */
function adoptInputPair(state: { inTok: number; cacheTok: number }, d: { inTok: number; cacheTok: number }): boolean {
  const total = d.inTok + d.cacheTok;
  const cur = state.inTok + state.cacheTok;
  if (total > cur || (total === cur && d.cacheTok > state.cacheTok)) {
    state.inTok = d.inTok;
    state.cacheTok = d.cacheTok;
    return true;
  }
  return false;
}

/** Output-side twin of adoptInputPair: cumulative snapshots grow
 *  completion monotonically, but the reasoning split may only appear
 *  in the terminal snapshot — max(outTok) would keep the pre-split
 *  (thinking-inclusive) figure. Adopt (out, reasoning) from the
 *  snapshot with the largest completion total, ties to more reasoning. */
function adoptOutputPair(state: { outTok: number; reasonTok: number }, d: { outTok: number; reasonTok?: number }): void {
  const reason = d.reasonTok ?? 0;
  const total = d.outTok + reason;
  const cur = state.outTok + state.reasonTok;
  if (total > cur || (total === cur && reason > state.reasonTok)) {
    state.outTok = d.outTok;
    state.reasonTok = reason;
  }
}

function chatStreamParser(data: string): IRStreamDelta[] {
  if (data === "[DONE]") return [{ finish: "stop" }];
  try {
    const j = JSON.parse(data) as any;
    const out: IRStreamDelta[] = [];
    const choice = j.choices?.[0];
    const delta = choice?.delta ?? {};
    if (typeof delta.content === "string" && delta.content) out.push({ text: delta.content });
    // Reasoning models stream thinking under dialect-specific keys:
    // `reasoning_content` (DeepSeek/GLM/Kimi/Qwen native), `reasoning`
    // (vLLM serving gpt-oss/DeepSeek-V4/Nemotron on aggregators), or
    // structured `reasoning_details[]` (OpenRouter). They are alternate
    // encodings of the same text — take the first that yields any, so
    // stream clients see progress and nothing is silently dropped.
    // The visible-output metric keeps it separate (reasoning_tokens split at
    // the terminal).
    let thinkingText = "";
    let thinkingSignature = "";
    if (typeof delta.reasoning_content === "string" && delta.reasoning_content) thinkingText = delta.reasoning_content;
    else if (typeof delta.reasoning === "string" && delta.reasoning) thinkingText = delta.reasoning;
    if (Array.isArray(delta.reasoning_details)) {
      const collectText = !thinkingText;
      for (const it of delta.reasoning_details) {
        if (collectText && it && typeof it.text === "string") thinkingText += it.text;
        if (it && typeof it.signature === "string" && it.signature) thinkingSignature += it.signature;
      }
    }
    if (!thinkingSignature) {
      if (typeof delta.thinking_signature === "string" && delta.thinking_signature) thinkingSignature = delta.thinking_signature;
      else if (typeof delta.reasoning_signature === "string" && delta.reasoning_signature) thinkingSignature = delta.reasoning_signature;
    }
    if (thinkingText) out.push({ text: thinkingText, thinking: true });
    if (thinkingSignature) out.push({ thinking: true, thinkingSignature });
    const tc = asArr(delta.tool_calls);
    for (const rawTc of tc) {
      const t = asRecord(rawTc) as any;
      const sig =
        typeof t.extra_content?.google?.thought_signature === "string"
          ? t.extra_content.google.thought_signature
          : undefined;
      out.push({
        toolUse: {
          id: typeof t.id === "string" ? t.id : "",
          name: typeof t.function?.name === "string" ? t.function.name : "",
          inputDelta: typeof t.function?.arguments === "string" ? t.function.arguments : "",
          // Upstream call index (parallel calls); synthesized recoveries
          // carry their own, the writers fall back to id/name tracking.
          ...(typeof t.index === "number" ? { index: t.index } : {}),
          ...(sig ? { thoughtSignature: sig } : {}),
        },
      });
    }
    if (choice?.finish_reason === "tool_calls") out.push({ finish: "tool_calls" });
    else if (choice?.finish_reason === "length") out.push({ finish: "length" });
    else if (choice?.finish_reason) out.push({ finish: "stop" });
    // A bare finish frame (no usage yet — usage rides the NEXT chunk) is
    // only terminal when nothing follows. The translator tracks
    // pendingFinish and emits the terminal sequence on flush / next usage.
    // (The usage-only terminal chunk below still merges immediately.)
    const u = j.usage;
    // Usage-only terminal chunk (choices: [], usage: {...}): the canonical
    // OpenAI streaming usage frame. It carries no finish_reason, so merge
    // the usage INTO a finish delta — the writer emits exactly one terminal
    // chunk (finish + usage) + [DONE], legacy parity.
    if (u && (u.prompt_tokens !== undefined || u.completion_tokens !== undefined)) {
      const prompt = Number(u.prompt_tokens ?? 0) || 0;
      // Cache split dialects: OpenAI-style `prompt_tokens_details`, or the
      // DeepSeek-native top-level `prompt_cache_hit_tokens`. Reasoning
      // tokens likewise ride either `completion_tokens_details` or a
      // top-level `reasoning_tokens` (GLM/Kimi/Qwen stacks); clamp to
      // completion — some stacks report reasoning one above it.
      const cached = Number(u.prompt_tokens_details?.cached_tokens ?? u.prompt_cache_hit_tokens ?? 0) || 0;
      const completion = Number(u.completion_tokens ?? 0) || 0;
      const reasonTok = Math.min(completion, Math.max(0, Number(u.completion_tokens_details?.reasoning_tokens ?? u.reasoning_tokens ?? 0) || 0));
      const usage = {
        inTok: Math.max(0, prompt - cached),
        cacheTok: Math.max(0, cached),
        outTok: Math.max(0, completion - reasonTok),
        billableOutTok: completion,
        reasonTok,
      };
      // Lying-zero terminal chunk (all counters 0 while content flowed):
      // drop it so result() estimates from the wire. Nonzero figures
      // always flow through.
      const allZero = usage.inTok <= 0 && usage.cacheTok <= 0 && usage.outTok <= 0 && usage.reasonTok <= 0 && usage.billableOutTok <= 0;
      if (allZero) return out;
      const hasFinish = out.some((d) => d.finish);
      if (!hasFinish && (!j.choices || j.choices.length === 0)) {
        out.push({ finish: "stop", usage });
      } else {
        out.push({ usage });
      }
    }
    return out;
  } catch {
    return [];
  }
}

function anthropicStreamParser(event: string, data: string): IRStreamDelta[] {
  try {
    const j = JSON.parse(data) as any;
    if (event === "content_block_delta") {
      if (j.delta?.type === "thinking_delta" && typeof j.delta.thinking === "string") {
        return [{ text: j.delta.thinking, thinking: true }];
      }
      if (j.delta?.type === "signature_delta" && typeof j.delta.signature === "string" && j.delta.signature) {
        return [{ thinking: true, thinkingSignature: j.delta.signature }];
      }
      if (j.delta?.type === "text_delta" && typeof j.delta.text === "string") return [{ text: j.delta.text }];
      if (j.delta?.type === "input_json_delta" && typeof j.delta.partial_json === "string") {
        return [{ toolUse: { id: "", name: "", inputDelta: j.delta.partial_json, index: j.index } }];
      }
      return [];
    }
    if (event === "content_block_start") {
      const b = j.content_block ?? {};
      if (b.type === "tool_use") {
        return [{ toolUse: { id: String(b.id ?? ""), name: String(b.name ?? ""), inputDelta: "", index: j.index } }];
      }
      if (b.type === "thinking") {
        const out: IRStreamDelta[] = [];
        if (typeof b.thinking === "string" && b.thinking) out.push({ text: b.thinking, thinking: true });
        if (typeof b.signature === "string" && b.signature) out.push({ thinking: true, thinkingSignature: b.signature });
        return out;
      }
      return [];
    }
    if (event === "message_delta") {
      const out: IRStreamDelta[] = [];
      if (j.delta?.stop_reason === "tool_use") out.push({ finish: "tool_calls" });
      else if (j.delta?.stop_reason === "max_tokens") out.push({ finish: "length" });
      else if (j.delta?.stop_reason) out.push({ finish: "stop" });
      if (j.usage?.output_tokens !== undefined) {
        // output_tokens:0 with no other signal is the "lying zero" case
        // (usage block present but empty) — treat as absent so the
        // zero-output guard in result() estimates from the wire instead
        // of trusting the zero. A nonzero figure always flows through.
        const outTok = Number(j.usage.output_tokens ?? 0) || 0;
        const cache = Number(j.usage.cache_read_input_tokens ?? 0) || 0;
        const inTok = Number(j.usage.input_tokens ?? 0) || 0;
        const reasonTok = Number(j.usage.output_tokens_details?.thinking_tokens ?? j.usage.output_tokens_details?.reasoning_tokens ?? j.usage.reasoning_tokens ?? 0) || 0;
        if (outTok > 0 || cache > 0 || inTok > 0 || reasonTok > 0) {
          out.push({
            usage: { inTok, cacheTok: cache, outTok: Math.max(0, outTok - reasonTok), reasonTok, billableOutTok: outTok },
          });
        }
      }
      return out;
    }
    if (event === "message_start") {
      const u = j.message?.usage ?? {};
      if (u.input_tokens !== undefined || u.cache_read_input_tokens !== undefined || u.cache_creation_input_tokens !== undefined) {
        // Cache_creation is kept separate (not folded into cacheTok) so
        // the Anthropic writer can replay the native field split on
        // message_start; the translator still sums both into cacheTok.
        // All-zero input+cache (the lying-zero stream) is NOT trusted:
        // skip the delta so the zero-output guard in result() estimates
        // from the wire instead. Nonzero figures flow through untouched.
        const inTok = Number(u.input_tokens ?? 0) || 0;
        const cacheTok =
          (Number(u.cache_read_input_tokens ?? 0) || 0) + (Number(u.cache_creation_input_tokens ?? 0) || 0);
        if (inTok <= 0 && cacheTok <= 0) return [];
        return [
          {
            usage: {
              inTok,
              cacheTok,
              outTok: 0,
              cacheCreation: Number(u.cache_creation_input_tokens ?? 0) || 0,
            },
          },
        ];
      }
    }
    return [];
  } catch {
    return [];
  }
}

function responsesStreamParser(): (event: string, data: string) => IRStreamDelta[] {
  const calls = new Map<string, { id: string; name: string; index: number; chars: number; announced: boolean }>();
  return (event, data) => {
    const j = JSON.parse(data) as any;
    if (event === "response.output_text.delta" && typeof j.delta === "string") return [{ text: j.delta }];
    if (event === "response.reasoning_summary_text.delta" && typeof j.delta === "string") return [{ text: j.delta, thinking: true }];
    const item = j.item;
    const isItem = (event === "response.output_item.added" || event === "response.output_item.done") && item?.type === "function_call";
    const isArgs = event === "response.function_call_arguments.delta" || event === "response.function_call_arguments.done";
    if (isItem || isArgs) {
      const key = String(item?.id ?? j.item_id ?? item?.call_id ?? j.call_id ?? j.output_index ?? "");
      let call = calls.get(key);
      if (!call) {
        call = { id: String(item?.call_id ?? j.call_id ?? key), name: String(item?.name ?? j.name ?? ""), index: j.output_index ?? calls.size, chars: 0, announced: false };
        calls.set(key, call);
      }
      if (item?.call_id) call.id = item.call_id;
      if (item?.name || j.name) call.name = item?.name ?? j.name;
      const snapshot = String(item?.arguments ?? j.arguments ?? "");
      // Done events contain the full arguments, not another delta. Only a
      // previously unseen suffix can be emitted (also covers snapshot-only APIs).
      const delta = event.endsWith(".delta") ? String(j.delta ?? "") : snapshot.slice(call.chars);
      call.chars += delta.length;
      if (!delta && event !== "response.output_item.added") return [];
      const announce = !call.announced;
      call.announced = true;
      return [{ toolUse: { id: announce ? call.id : "", name: announce ? call.name : "", index: call.index, inputDelta: delta } }];
    }
    if (event === "response.failed") {
      const e = j.response?.error ?? {};
      const u = j.response?.usage;
      const input = Number(u?.input_tokens ?? 0) || 0;
      const cached = Number(u?.input_tokens_details?.cached_tokens ?? 0) || 0;
      const output = Number(u?.output_tokens ?? 0) || 0;
      const reasonTok = Math.max(0, Number(u?.output_tokens_details?.reasoning_tokens ?? 0) || 0);
      return [{ error: { type: String(e.code ?? "api_error"), message: String(e.message ?? "Upstream response failed") },
        ...(u && (input > 0 || cached > 0 || output > 0 || reasonTok > 0) ? { usage: { inTok: Math.max(0, input - cached), cacheTok: cached, outTok: Math.max(0, output - reasonTok), reasonTok, billableOutTok: output } } : {}) }];
    }
    if (event === "response.completed" || event === "response.incomplete") {
      const u = j.response?.usage;
      const finish = event === "response.incomplete" ? "length" : calls.size ? "tool_calls" : "stop";
      if (!u) return [{ finish }];
      const input = Number(u.input_tokens ?? 0) || 0;
      const cached = Number(u.input_tokens_details?.cached_tokens ?? 0) || 0;
      const output = Number(u.output_tokens ?? 0) || 0;
      const reasonTok = Math.max(0, Number(u.output_tokens_details?.reasoning_tokens ?? 0) || 0);
      return [{ finish, usage: { inTok: Math.max(0, input - cached), cacheTok: cached, outTok: Math.max(0, output - reasonTok), reasonTok, billableOutTok: output } }];
    }
    return [];
  };
}

class ChatStreamWriter implements IRStreamWriter {
  private lastUsage: { inTok: number; cacheTok: number; outTok: number; reasonTok: number } | null = null;
  private sentRole = false;
  private headerSent = false;
  private id = `chatcmpl-${Date.now().toString(36)}`;
  /** Parallel tool-call index bookkeeping for sources that carry none. */
  private callIdx = -1;
  private lastCallKey = "";
  constructor(private model: string) {}
  feed(deltas: IRStreamDelta[]): Uint8Array[] {
    const out: Uint8Array[] = [];
    // First-byte liveness: emit the role chunk on the first upstream chunk
    // even when it carries no IR deltas (reasoning-only prefixes).
    if (!this.headerSent && deltas.length === 0) {
      this.headerSent = true;
      this.sentRole = true;
      out.push(sseBytes(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: { role: "assistant" } }] })}\n\n`));
    }
    for (const d of deltas) {
      if (d.error) {
        out.push(sseBytes(`data: ${JSON.stringify({ error: d.error })}\n\n`));
        continue;
      }
      if (d.finish) {
        const fr = d.finish === "tool_calls" ? "tool_calls" : d.finish === "length" ? "length" : "stop";
        // Usage may ride on the finish delta itself (Responses combined
        // frame) or on a preceding usage-only delta (chat terminal chunk):
        // either way the terminal chunk carries it (legacy finish() parity).
        const u = d.usage ?? this.lastUsage;
        this.lastUsage = null;
        if (u) {
          out.push(sseBytes(`data: ${JSON.stringify({ choices: [{ index: 0, delta: {}, finish_reason: fr }], usage: { prompt_tokens: u.inTok + u.cacheTok, completion_tokens: u.outTok, prompt_tokens_details: { cached_tokens: u.cacheTok } } })}\n\n`));
        } else {
          out.push(sseBytes(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: {}, finish_reason: fr }] })}\n\n`));
        }
        out.push(sseBytes("data: [DONE]\n\n"));
        continue;
      }
      if (d.text) {
        if (!this.sentRole) {
          this.sentRole = true;
          out.push(sseBytes(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: { role: "assistant" } }] })}\n\n`));
        }
        out.push(sseBytes(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: d.thinking ? { reasoning_content: d.text } : { content: d.text } }] })}\n\n`));
      }
      if (d.toolUse && (d.toolUse.id || d.toolUse.name || d.toolUse.inputDelta)) {
        if (!this.sentRole) {
          this.sentRole = true;
          out.push(sseBytes(`data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: { role: "assistant" } }] })}\n\n`));
        }
        // Every tool call needs its OWN `index` — clients accumulate
        // parallel calls per index, so a hardcoded 0 would merge them.
        const t = d.toolUse;
        let idx: number;
        if (typeof t.index === "number") {
          idx = t.index;
          if (idx > this.callIdx) this.callIdx = idx;
        } else if (t.id || t.name) {
          const key = t.id || t.name;
          if (key !== this.lastCallKey) {
            this.callIdx++;
            this.lastCallKey = key;
          }
          idx = Math.max(0, this.callIdx);
        } else {
          idx = Math.max(0, this.callIdx);
        }
        out.push(
          sseBytes(
            `data: ${JSON.stringify({ id: this.id, object: "chat.completion.chunk", created: Math.floor(Date.now() / 1000), model: this.model, choices: [{ index: 0, delta: { tool_calls: [{ index: idx, id: t.id || undefined, type: "function", ...(t.thoughtSignature ? { extra_content: { google: { thought_signature: t.thoughtSignature } } } : {}), function: { name: t.name || undefined, arguments: t.inputDelta } }] } }] })}\n\n`,
          ),
        );
      }
      if (d.usage && !d.finish) {
        const u = d.usage;
        if (!this.lastUsage) this.lastUsage = { inTok: 0, cacheTok: 0, outTok: 0, reasonTok: 0 };
        adoptInputPair(this.lastUsage, u);
        adoptOutputPair(this.lastUsage, u);
      }
    }
    return out;
  }
  flush(): Uint8Array[] {
    // Chat SSE always terminates with the usage-bearing finish chunk
    // (whenever upstream gave usage) + `data: [DONE]` — legacy parity
    // (ResponsesToChatStream.finish): a translated stream never ends on a
    // bare usage chunk.
    const out: Uint8Array[] = [];
    if (this.lastUsage) {
      out.push(sseBytes(`data: ${JSON.stringify({ choices: [{ index: 0, delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: this.lastUsage.inTok + this.lastUsage.cacheTok, completion_tokens: this.lastUsage.outTok, prompt_tokens_details: { cached_tokens: this.lastUsage.cacheTok } } })}\n\n`));
      this.lastUsage = null;
    }
    out.push(sseBytes("data: [DONE]\n\n"));
    return out;
  }
}

class AnthropicStreamWriter implements IRStreamWriter {
  private id = `msg_${crypto.randomUUID()}`;
  private started = false;
  private next = 0;
  private texts = new Map<boolean, number>();
  private calls = new Map<string, number>();
  private open = new Set<number>();
  private lastCall = "";
  private usage = { inTok: 0, cacheTok: 0, outTok: 0, cacheCreation: 0, reasonTok: 0 };
  constructor(private model: string) {}
  feed(deltas: IRStreamDelta[]): Uint8Array[] {
    const out: Uint8Array[] = [];
    const ev = (type: string, fields: Record<string, unknown>) => out.push(sseBytes(`event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`));
    for (const d of deltas) if (d.usage) {
      const adopted = adoptInputPair(this.usage, d.usage);
      // cacheCreation rides the same snapshot as the (in, cache) pair;
      // an equal-total repeat of that snapshot (the translator also
      // pre-applies it via setInputUsage) must still land it.
      if (d.usage.cacheCreation !== undefined && (adopted || d.usage.inTok + d.usage.cacheTok === this.usage.inTok + this.usage.cacheTok)) {
        this.usage.cacheCreation = d.usage.cacheCreation;
      }
      adoptOutputPair(this.usage, d.usage);
    }
    if (!this.started) {
      this.started = true;
      ev("message_start", { message: { id: this.id, type: "message", role: "assistant", content: [], model: this.model, stop_reason: null, stop_sequence: null, usage: { input_tokens: this.usage.inTok, output_tokens: 0, cache_read_input_tokens: this.usage.cacheTok - this.usage.cacheCreation, cache_creation_input_tokens: this.usage.cacheCreation } } });
      ev("ping", {});
    }
    const closeThinkingBlock = () => {
      const thinkingIdx = this.texts.get(true);
      if (thinkingIdx !== undefined) {
        if (this.open.has(thinkingIdx)) {
          ev("content_block_stop", { index: thinkingIdx });
          this.open.delete(thinkingIdx);
        }
        this.texts.delete(true);
      }
    };
    for (const d of deltas) {
      if (d.text) {
        const thinking = d.thinking === true;
        if (!thinking) closeThinkingBlock();
        let index = this.texts.get(thinking);
        if (index === undefined) {
          index = this.next++;
          this.texts.set(thinking, index);
          this.open.add(index);
          ev("content_block_start", { index, content_block: thinking ? { type: "thinking", thinking: "" } : { type: "text", text: "" } });
        }
        ev("content_block_delta", { index, delta: thinking ? { type: "thinking_delta", thinking: d.text } : { type: "text_delta", text: d.text } });
      }
      if (d.thinkingSignature) {
        let index = this.texts.get(true);
        if (index === undefined) {
          index = this.next++;
          this.texts.set(true, index);
          this.open.add(index);
          ev("content_block_start", { index, content_block: { type: "thinking", thinking: "" } });
        }
        ev("content_block_delta", { index, delta: { type: "signature_delta", signature: d.thinkingSignature } });
      }
      if (d.toolUse) {
        closeThinkingBlock();
        const t = d.toolUse;
        const key = t.index !== undefined ? `index:${t.index}` : t.id || t.name || this.lastCall;
        this.lastCall = key;
        let index = this.calls.get(key);
        if (index === undefined) {
          if (t.thoughtSignature) {
            const signatureIndex = this.next++;
            ev("content_block_start", { index: signatureIndex, content_block: { type: "redacted_thinking", data: t.thoughtSignature } });
            ev("content_block_stop", { index: signatureIndex });
          }
          index = this.next++;
          this.calls.set(key, index);
          this.open.add(index);
          ev("content_block_start", { index, content_block: { type: "tool_use", id: t.id, name: t.name, input: {} } });
        }
        if (t.inputDelta) ev("content_block_delta", { index, delta: { type: "input_json_delta", partial_json: t.inputDelta } });
      }
      if (d.error) { ev("error", { error: d.error }); continue; }
      if (d.finish) {
        for (const index of this.open) ev("content_block_stop", { index });
        this.open.clear();
        ev("message_delta", {
          delta: {
            stop_reason: d.finish === "length" ? "max_tokens" : d.finish === "tool_calls" || this.calls.size ? "tool_use" : "end_turn",
            stop_sequence: null,
          },
          usage: {
            input_tokens: this.usage.inTok,
            cache_read_input_tokens: this.usage.cacheTok - this.usage.cacheCreation,
            cache_creation_input_tokens: this.usage.cacheCreation,
            output_tokens: this.usage.outTok,
          },
        });
        ev("message_stop", {});
      }
    }
    return out;
  }
  flush(): Uint8Array[] { return []; }
  setInputUsage(inTok: number, cacheTok: number): void {
    adoptInputPair(this.usage, { inTok, cacheTok });
  }
}

class ResponsesStreamWriter implements IRStreamWriter {
  private id = `resp_${crypto.randomUUID()}`;
  private started = false;
  private seq = 0;
  private items: Array<{ index: number; id: string; kind: "text" | "thinking" | "tool"; name?: string; callId?: string; text: StreamText }> = [];
  private texts = new Map<boolean, number>();
  private calls = new Map<string, number>();
  private lastCall = "";
  private usage = { inTok: 0, cacheTok: 0, outTok: 0, reasonTok: 0 };
  constructor(private model: string) {}
  feed(deltas: IRStreamDelta[]): Uint8Array[] {
    const out: Uint8Array[] = [];
    const ev = (type: string, fields: Record<string, unknown>) => out.push(sseBytes(`event: ${type}\ndata: ${JSON.stringify({ type, sequence_number: this.seq++, ...fields })}\n\n`));
    const base = { id: this.id, object: "response", created_at: Math.floor(Date.now() / 1000), model: this.model };
    if (!this.started) {
      this.started = true;
      ev("response.created", { response: { ...base, status: "in_progress", output: [], usage: null } });
    }
    const snapshot = (item: typeof this.items[number], status: string, text: string) => item.kind === "tool"
      ? { type: "function_call", id: item.id, call_id: item.callId, name: item.name, arguments: text, status }
      : item.kind === "thinking" ? { type: "reasoning", id: item.id, summary: text ? [{ type: "summary_text", text }] : [] }
      : { type: "message", id: item.id, role: "assistant", status, content: text ? [{ type: "output_text", text, annotations: [] }] : [] };
    for (const d of deltas) {
      if (d.usage) {
        adoptInputPair(this.usage, d.usage);
        adoptOutputPair(this.usage, d.usage);
      }
      if (d.text) {
        const thinking = d.thinking === true;
        let index = this.texts.get(thinking);
        if (index === undefined) {
          index = this.items.length;
          this.texts.set(thinking, index);
          const item = { index, id: `${thinking ? "rs" : "msg"}_${index}`, kind: thinking ? "thinking" as const : "text" as const, text: new StreamText() };
          this.items.push(item);
          ev("response.output_item.added", { output_index: index, item: snapshot(item, "in_progress", "") });
          ev(thinking ? "response.reasoning_summary_part.added" : "response.content_part.added", { item_id: item.id, output_index: index, ...(thinking ? { summary_index: 0 } : { content_index: 0 }), part: thinking ? { type: "summary_text", text: "" } : { type: "output_text", text: "", annotations: [] } });
        }
        const item = this.items[index];
        item.text.append(d.text);
        ev(thinking ? "response.reasoning_summary_text.delta" : "response.output_text.delta", { item_id: item.id, output_index: index, ...(thinking ? { summary_index: 0 } : { content_index: 0 }), delta: d.text });
      }
      if (d.toolUse) {
        const t = d.toolUse;
        const key = t.index !== undefined ? `index:${t.index}` : t.id || t.name || this.lastCall;
        this.lastCall = key;
        let index = this.calls.get(key);
        if (index === undefined) {
          index = this.items.length;
          this.calls.set(key, index);
          const item = { index, id: `fc_${index}`, kind: "tool" as const, callId: t.id, name: t.name, text: new StreamText() };
          this.items.push(item);
          ev("response.output_item.added", { output_index: index, item: snapshot(item, "in_progress", "") });
        }
        const item = this.items[index];
        if (t.id) item.callId = t.id;
        if (t.name) item.name = t.name;
        item.text.append(t.inputDelta);
        if (t.inputDelta) ev("response.function_call_arguments.delta", { item_id: item.id, output_index: index, delta: t.inputDelta });
      }
      if (d.finish || d.error) {
        const status = d.error ? "failed" : d.finish === "length" ? "incomplete" : "completed";
        const output = this.items.map((item) => {
          const text = item.text.text();
          const full = snapshot(item, status === "completed" ? "completed" : "incomplete", text);
          if (!d.error) {
            if (item.kind === "tool") ev("response.function_call_arguments.done", { item_id: item.id, output_index: item.index, name: item.name, arguments: text });
            else {
              const thinking = item.kind === "thinking";
              ev(thinking ? "response.reasoning_summary_text.done" : "response.output_text.done", { item_id: item.id, output_index: item.index, ...(thinking ? { summary_index: 0 } : { content_index: 0 }), text });
              ev(thinking ? "response.reasoning_summary_part.done" : "response.content_part.done", { item_id: item.id, output_index: item.index, ...(thinking ? { summary_index: 0 } : { content_index: 0 }), part: thinking ? { type: "summary_text", text } : { type: "output_text", text, annotations: [] } });
            }
            ev("response.output_item.done", { output_index: item.index, item: full });
          }
          return full;
        });
        ev(`response.${status}`, { response: { ...base, status, output, error: d.error ? { code: d.error.type, message: d.error.message } : null, incomplete_details: status === "incomplete" ? { reason: "max_output_tokens" } : null, usage: { input_tokens: this.usage.inTok + this.usage.cacheTok, input_tokens_details: { cached_tokens: this.usage.cacheTok }, output_tokens: this.usage.outTok, output_tokens_details: { reasoning_tokens: this.usage.reasonTok }, total_tokens: this.usage.inTok + this.usage.cacheTok + this.usage.outTok } } });
        this.dispose();
      }
    }
    return out;
  }
  flush(): Uint8Array[] { return []; }
  dispose(): void { for (const item of this.items) item.text.dispose(); }
}

/**
 * Generic any-to-any SSE translator: feed raw upstream bytes, get client
 * protocol bytes. Protocol N+1 plugs in one parser + one writer above.
 * Usage accumulates from IR usage deltas (with the same estimation rules
 * as the buffered path when upstream omits usage).
 */
/** Extract authoritative usage attached to an upstream SSE error frame
 *  (top-level `usage`, `error.usage`, or `response.usage`) across OpenAI Chat,
 *  Anthropic, and Responses dialects. Returns undefined if absent or all-zero. */
function extractStreamErrorUsage(
  upstream: Proto,
  eventBody: Record<string, unknown>,
): IRStreamDelta["usage"] | undefined {
  const raw = eventBody.usage ?? asRecord(eventBody.error).usage ?? asRecord(eventBody.response).usage;
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return undefined;
  const u = raw as Record<string, unknown>;
  const hasChatFields = u.prompt_tokens !== undefined || u.completion_tokens !== undefined;
  const hasAnthropicOrResponsesFields =
    u.input_tokens !== undefined ||
    u.output_tokens !== undefined ||
    u.cache_read_input_tokens !== undefined ||
    u.cache_creation_input_tokens !== undefined;

  if (
    upstream === "anthropic" ||
    (!hasChatFields && (u.cache_read_input_tokens !== undefined || u.cache_creation_input_tokens !== undefined))
  ) {
    const inTok = Number(u.input_tokens ?? 0) || 0;
    const cacheRead = Number(u.cache_read_input_tokens ?? 0) || 0;
    const cacheCreation = Number(u.cache_creation_input_tokens ?? 0) || 0;
    const cacheTok = cacheRead + cacheCreation;
    const outReported = Number(u.output_tokens ?? 0) || 0;
    const details = asRecord(u.output_tokens_details);
    const reasonTok = Math.max(
      0,
      Number(details.thinking_tokens ?? details.reasoning_tokens ?? u.reasoning_tokens ?? 0) || 0,
    );
    if (inTok > 0 || cacheTok > 0 || outReported > 0 || reasonTok > 0) {
      return {
        inTok,
        cacheTok,
        cacheCreation,
        outTok: Math.max(0, outReported - reasonTok),
        reasonTok,
        billableOutTok: outReported,
      };
    }
    return undefined;
  }

  if (upstream === "responses" || (!hasChatFields && hasAnthropicOrResponsesFields)) {
    const input = Number(u.input_tokens ?? 0) || 0;
    const cached = Number(asRecord(u.input_tokens_details).cached_tokens ?? 0) || 0;
    const output = Number(u.output_tokens ?? 0) || 0;
    const reasonTok = Math.max(0, Number(asRecord(u.output_tokens_details).reasoning_tokens ?? 0) || 0);
    if (input > 0 || cached > 0 || output > 0 || reasonTok > 0) {
      return {
        inTok: Math.max(0, input - cached),
        cacheTok: Math.max(0, cached),
        outTok: Math.max(0, output - reasonTok),
        reasonTok,
        billableOutTok: output,
      };
    }
    return undefined;
  }

  const prompt = Number(u.prompt_tokens ?? 0) || 0;
  const cached = Number(asRecord(u.prompt_tokens_details).cached_tokens ?? u.prompt_cache_hit_tokens ?? 0) || 0;
  const completion = Number(u.completion_tokens ?? 0) || 0;
  const reasonTok = Math.min(
    completion,
    Math.max(0, Number(asRecord(u.completion_tokens_details).reasoning_tokens ?? u.reasoning_tokens ?? 0) || 0),
  );
  if (prompt > 0 || cached > 0 || completion > 0 || reasonTok > 0) {
    return {
      inTok: Math.max(0, prompt - cached),
      cacheTok: Math.max(0, cached),
      outTok: Math.max(0, completion - reasonTok),
      reasonTok,
      billableOutTok: completion,
    };
  }
  return undefined;
}

export class IRStreamTranslator {
  private pending = "";
  private decoder = new TextDecoder();
  private done = false;
  failed = false;
  /** A terminal error may itself contain the provider's final usage. */
  terminalErrorUsage = false;
  private sawFinish = false;
  /** A bare finish frame arrived but usage may still ride the NEXT chunk
   *  (canonical OpenAI pattern: finish chunk THEN usage-only chunk THEN
   *  [DONE]). While pending, the terminal sequence is held back. */
  private pendingFinish: "stop" | "length" | "tool_calls" | null = null;
  private currentEvent = "";
  private writer: IRStreamWriter;
  private parser: (event: string, data: string) => IRStreamDelta[];
  inTok = 0;
  cacheTok = 0;
  private cacheCreation = 0;
  private billedOutput = 0;
  outTok = 0;
  reasonTok = 0;
  /** Streamed thinking chars (reasoning_content deltas): visible to the
   *  client for progress, but never part of the visible-output metric (same rule as the
   *  buffered reasoning_tokens split). */
  private thinkingChars = 0;
  private sawUsage = false;
  private reportedNonzeroUsage = false;
  private model = "";
  private outChars = 0;
  /** Capped verbatim sample of streamed text/tool-arg JSON. 500KB covers
   *  any realistic model output (~125k tokens) with exact counting; only
   *  beyond that does the estimator fall back to per-char extrapolation.
   *  Kept as chunk arrays (not += string concat) so accumulation is O(n):
   *  blocks are pushed per delta and joined ONCE at estimate time; past
   *  the cap only the char length is counted, never stored. */
  private outChunks: string[] = [];
  private outSampleLen = 0;
  private toolJsonChars = 0;
  /** Bounded chunks of the streamed tool-arg JSON (extrapolation sample). */
  private toolArgsChunks: string[] = [];
  private toolArgsLen = 0;
  /** Opaque thinking payloads (thought_signature / encrypted blobs): billed
   *  output the upstream never itemizes — estimated via btdby4. */
  private opaqueThinking: string[] = [];
  /** Tool-call recovery (markup leaking into content): the dialect is
   *  chosen by the TARGET (DSML for DeepSeek V4, Xiaomi XML for MiMo) and
   *  passed in as a ready StreamRecoverer; bare hints select DSML. */
  private recover: StreamRecoverer;

  constructor(
    private upstream: Proto,
    client: Proto,
    private fallbackModel: string,
    /** Declared-tool hints (DSML dialect) OR a prepared recoverer for the
     *  attempt's target dialect. */
    dsmlTools?: DsmlToolHint[] | StreamRecoverer,
  ) {
    this.writer =
      client === "anthropic"
        ? new AnthropicStreamWriter(fallbackModel)
        : client === "responses"
          ? new ResponsesStreamWriter(fallbackModel)
          : new ChatStreamWriter(fallbackModel);
    this.parser =
      upstream === "anthropic"
        ? anthropicStreamParser
        : upstream === "responses"
          ? responsesStreamParser()
          : (_ev, data) => chatStreamParser(data);
    this.recover = Array.isArray(dsmlTools) ? dsmlRecoverer(dsmlTools).stream() : (dsmlTools ?? dsmlRecoverer([]).stream());
  }

  /** Map one DSML emit to IR deltas (a recovered call streams as one
   *  combined tool_use delta — the writers handle id+name+args together). */
  private static emitToDeltas(e: StreamEmit): IRStreamDelta[] {
    if ("call" in e) {
      return [{ toolUse: { id: e.call.id, name: e.call.name, inputDelta: e.call.argsJson, index: e.call.index } }];
    }
    return e.text ? [{ text: e.text }] : [];
  }

  /**
   * Expand parsed deltas: DSML marker text is recovered into tool calls
   * (held tails land BEFORE any terminal frame) and a recovered call
   * upgrades a plain `stop` finish into `tool_calls`.
   */
  private expand(deltas: IRStreamDelta[]): IRStreamDelta[] {
    const out: IRStreamDelta[] = [];
    // Apply usage/content before emitting any terminal event in this frame.
    const ordered = [...deltas.filter((d) => !d.finish && !d.error), ...deltas.filter((d) => d.finish || d.error)];
    for (const d of ordered) {
      const content: IRStreamDelta = {};
      // Anti-duplicate guard: a native tool-use delta means the model called a
      // tool natively — release any held marker tail as plain text and stop
      // recovering markup for the rest of this message.
      if (d.toolUse && this.recover.active) {
        for (const e of this.recover.disable()) out.push(...IRStreamTranslator.emitToDeltas(e));
      }
      if (d.text && !d.thinking && this.recover.active) {
        for (const e of this.recover.feed(d.text)) out.push(...IRStreamTranslator.emitToDeltas(e));
      } else if (d.text) {
        content.text = d.text;
      }
      if (d.thinking) content.thinking = d.thinking;
      if (d.thinkingSignature) content.thinkingSignature = d.thinkingSignature;
      if (d.toolUse) content.toolUse = d.toolUse;
      if (d.usage) content.usage = d.usage;
      if (content.text || content.thinking || content.thinkingSignature || content.toolUse || content.usage) out.push(content);
      if (d.error) out.push({ error: d.error });
      if (d.finish) {
        for (const e of this.recover.flush()) out.push(...IRStreamTranslator.emitToDeltas(e));
        out.push({ finish: d.finish === "stop" && this.recover.committed > 0 ? "tool_calls" : d.finish });
      }
    }
    return out;
  }

  /** Terminal sequence: flush the held DSML tail first, then the finish. */
  private terminal(finish: "stop" | "length" | "tool_calls"): IRStreamDelta[] {
    const out: IRStreamDelta[] = [];
    for (const e of this.recover.flush()) out.push(...IRStreamTranslator.emitToDeltas(e));
    out.push({ finish: finish === "stop" && this.recover.committed > 0 ? "tool_calls" : finish });
    return out;
  }

  get isDone(): boolean {
    return this.done;
  }

  feed(chunk: Uint8Array): Uint8Array[] {
    if (this.done) return [];
    this.pending += this.decoder.decode(chunk, { stream: true });
    const out: Uint8Array[] = [];
    const lines = this.pending.split("\n");
    this.pending = lines.pop() ?? "";
    for (let line of lines) {
      if (line.endsWith("\r")) line = line.slice(0, -1);
      if (!line) {
        this.currentEvent = "";
        continue;
      }
      if (line.startsWith(":")) continue;
      if (line.startsWith("event:")) {
        this.currentEvent = line.slice(6).trim();
        continue;
      }
      if (!line.startsWith("data:")) continue;
      const data = line.slice(5).trim();
      if (!data) continue;
      if (this.upstream === "openai" && data === "[DONE]") {
        // [DONE] after a held bare finish: emit the terminal sequence now
        // (usage arrived or not — flush the pending finish first).
        const pf = this.pendingFinish ?? "stop";
        this.pendingFinish = null;
        for (const b of this.writer.feed(this.terminal(pf))) out.push(b);
        // Chat-client writers terminate with [DONE] on the finish delta
        // itself (legacy finish() parity); other writers terminate on
        // flush() below. Either way the upstream terminator ends the stream.
        for (const b of this.writer.flush()) out.push(b);
        this.done = true;
        this.sawFinish = true;
        break;
      }
      let deltas: IRStreamDelta[];
      try {
        const eventBody = JSON.parse(data);
        // The canonical event kind is the payload `type` whenever present:
        // OpenAI Responses frames repeat it in an `event:` field, but
        // compatible servers (OpenRouter, LiteLLM-style bridges, vLLM) send
        // data-only frames — or one generic `event: message` for all — and
        // keep the real kind only in the payload. Anthropic payloads repeat
        // their SSE type; chat chunks carry none and fall back to the SSE
        // name. Reading the `event:` field alone silently dropped EVERY
        // response event from those upstreams: no text, no tool calls, no
        // terminal — the client saw an empty broken stream.
        const eventName =
          (typeof eventBody.type === "string" && eventBody.type) || this.currentEvent;
        if (eventBody.error || eventName === "error") {
          const errUsage = extractStreamErrorUsage(this.upstream, asRecord(eventBody));
          deltas = [{
            error: {
              type: String(eventBody.error?.type ?? eventBody.error?.code ?? eventBody.code ?? "api_error"),
              message: String(eventBody.error?.message ?? eventBody.message ?? "Upstream stream failed"),
            },
            ...(errUsage ? { usage: errUsage } : {}),
          }];
        } else {
          deltas = this.parser(eventName, data);
        }
      } catch {
        deltas = [];
      }
      // Finish frames may carry text/tool_use deltas in the SAME chunk
      // (DeepSeek/Google style: final content or tool_calls together
      // with finish_reason). The pending finish must not swallow them:
      // content/tool/usage deltas process immediately (below), only
      // the finish itself is held for a trailing usage chunk. Holding
      // matters even when the finish chunk carries usage — vLLM-style
      // stacks attach cumulative usage (without the cache split) to it
      // and break out cached_tokens only in a TRAILING usage-only
      // chunk; terminating now would discard that chunk entirely. The
      // held finish fires on the next frame, [DONE], or flush.
      // Non-chat protocols and error frames pass through untouched.
      const finishDelta = deltas.find((d) => d.finish);
      const holdableFinish = finishDelta !== undefined && !deltas.some((d) => d.error);
      // A finish held from a PREVIOUS frame merges into this one; a
      // finish held by THIS frame must not merge into itself.
      const heldBefore = this.pendingFinish;
      if (holdableFinish && this.upstream === "openai" && heldBefore === null) {
        this.pendingFinish = finishDelta.finish!;
        const heldUsage = finishDelta.usage;
        deltas = deltas.filter((d) => !d.finish);
        if (heldUsage && !deltas.some((d) => d.usage)) deltas.push({ usage: heldUsage });
        if (!deltas.length) {
          // Pure bare finish: still feed the writer for first-byte/
          // liveness side effects? No: the writer would emit the
          // terminal chunk now, before usage. Just hold it — text
          // already flowed, TTFB is satisfied.
          continue;
        }
      }
      if (heldBefore !== null) {
        const pf = heldBefore;
        this.pendingFinish = null;
        // The usage-only Chat parser's synthetic stop cannot overwrite a
        // real length/tool_calls finish received in the preceding frame.
        deltas = deltas.map((d) => d.finish ? { ...d, finish: pf } : d);
        if (!deltas.some((d) => d.finish || d.error)) deltas.push({ finish: pf });
      }
      if (!deltas.length) continue;
      if (deltas.some((d) => d.error && d.usage && (d.usage.inTok > 0 || d.usage.cacheTok > 0 || d.usage.outTok > 0 || (d.usage.reasonTok ?? 0) > 0))) this.terminalErrorUsage = true;
      const expanded = this.expand(deltas);
      for (const d of expanded) {
        if (d.text) {
          // Thinking text feeds the estimate sample ONLY when no visible
          // text exists yet (pure-reasoning streams still estimate
          // something); visible text always wins for the sample.
          if (d.thinking) {
            this.thinkingChars += d.text.length;
            if (this.outChars === 0 && this.outSampleLen < OUT_SAMPLE_CAP) {
              const room = OUT_SAMPLE_CAP - this.outSampleLen;
              this.outChunks.push(d.text.slice(0, room));
              this.outSampleLen += Math.min(d.text.length, room);
            }
          } else {
            if (this.thinkingChars > 0 && this.outChars === 0) {
              this.outChunks = [];
              this.outSampleLen = 0;
            }
            this.outChars += d.text.length;
            if (this.outSampleLen < OUT_SAMPLE_CAP) {
              const room = OUT_SAMPLE_CAP - this.outSampleLen;
              this.outChunks.push(d.text.slice(0, room));
              this.outSampleLen += Math.min(d.text.length, room);
            }
          }
        }
        if (d.toolUse?.inputDelta) {
          this.toolJsonChars += d.toolUse.inputDelta.length;
          if (this.toolArgsLen < OUT_SAMPLE_CAP) {
            const room = OUT_SAMPLE_CAP - this.toolArgsLen;
            this.toolArgsChunks.push(d.toolUse.inputDelta.slice(0, room));
            this.toolArgsLen += Math.min(d.toolUse.inputDelta.length, room);
          }
        }
        if (d.toolUse?.thoughtSignature) this.opaqueThinking.push(d.toolUse.thoughtSignature);
        // Text/tool bytes on the wire count as output activity even when the
        // upstream zeroed (or dropped) every usage figure — the zero-output
        // guard in result() needs to know content flowed. sawUsage marks
        // the translator ACTIVE (not: the upstream reported honest usage).
        if (d.text || d.toolUse?.inputDelta) this.sawUsage = true;
        if (d.usage) {
          this.sawUsage = true;
          if ([d.usage.inTok, d.usage.cacheTok, d.usage.outTok, d.usage.reasonTok ?? 0, d.usage.billableOutTok ?? 0, d.usage.cacheCreation ?? 0].some((count) => count !== 0)) this.reportedNonzeroUsage = true;
          if (d.usage.billableOutTok !== undefined) this.billedOutput = Math.max(this.billedOutput, d.usage.billableOutTok);
          const adopted = adoptInputPair(this, d.usage);
          if (d.usage.cacheCreation !== undefined && (adopted || d.usage.inTok + d.usage.cacheTok === this.inTok + this.cacheTok)) this.cacheCreation = d.usage.cacheCreation;
          adoptOutputPair(this, d.usage);
          const w = this.writer as unknown as { setInputUsage?: (a: number, b: number) => void };
          if (d.usage.inTok > 0 || d.usage.cacheTok > 0) w.setInputUsage?.(d.usage.inTok, d.usage.cacheTok);
          void this.toolJsonChars;
        }
      }
      // Same-proto streams: upstream usage events pass through the IR
      // counters above, and the writer re-emits them in canonical form.
      // Empty-delta feeds still reach the writer: it emits first-byte
      // liveness frames (role/message_start/response.created) so TTFB
      // timeouts never fire on reasoning-only prefixes.
      for (const b of this.writer.feed(expanded)) out.push(b);
      if (expanded.some((d) => d.error)) this.failed = true;
      if (expanded.some((d) => d.finish || d.error)) {
        this.sawFinish = true;
        this.done = true;
      }
      if (this.done) break;
    }
    return out;
  }

  flush(): Uint8Array[] {
    if (this.done) return [];
    this.done = true;
    const out: Uint8Array[] = [];
    if (this.pendingFinish !== null) {
      const pf = this.pendingFinish;
      this.pendingFinish = null;
      for (const b of this.writer.feed(this.terminal(pf))) out.push(b);
      this.sawFinish = true;
    }
    if (!this.sawFinish) {
      this.failed = true;
      for (const b of this.writer.feed([{ error: { type: "api_error", message: "Upstream stream ended before its terminal event" } }])) out.push(b);
    }
    for (const b of this.writer.flush()) out.push(b);
    return out;
  }

  fail(message: string): Uint8Array[] {
    if (this.done) return [];
    this.failed = true;
    this.done = true;
    return this.writer.feed([{ error: { type: "api_error", message } }]);
  }

  dispose(): void { this.writer.dispose?.(); }

  setModel(m: string): void {
    if (m && !this.model) this.model = m;
  }

  result(): { inTok: number; cacheTok: number; cacheCreation?: number; billableOutTok?: number; outTok: number; reasonTok?: number; model: string; estimated: boolean; reportedUsage: boolean; contentCrossed: boolean } {
    const evidence = { reportedUsage: this.reportedNonzeroUsage, contentCrossed: this.outChars > 0 || this.toolJsonChars > 0 || this.thinkingChars > 0 };
    // sawUsage now ALSO means "bytes crossed the wire" (text/tool deltas
    // mark it — see feed()). The second branch below therefore covers the
    // lying-zero stream: upstream usage said 0/0/0 but content flowed.
    if (this.sawUsage && (this.inTok > 0 || this.outTok > 0 || this.cacheTok > 0 || this.outChars > 0 || this.toolJsonChars > 0)) {
      // Only an entirely zero report with streamed content permits an output
      // estimate. Preserve zero output when any category is nonzero.
      let outTok = this.outTok;
      let estimated = false;
      if (!this.reportedNonzeroUsage && outTok <= 0 && (this.outChars > 0 || this.toolJsonChars > 0)) {
        outTok = this.estimateOutTok();
        estimated = true;
      }
      return { inTok: this.inTok, cacheTok: this.cacheTok, cacheCreation: this.cacheCreation, billableOutTok: this.billedOutput || outTok + this.reasonTok, outTok, reasonTok: this.reasonTok, model: this.model, estimated, ...evidence };
    }
    // Anthropic reports input usage at message_start; tool-only streams may
    // carry no text — still bill the reported counters, not an estimate.
    if (this.sawUsage) {
      return { inTok: this.inTok, cacheTok: this.cacheTok, cacheCreation: this.cacheCreation, billableOutTok: this.billedOutput || this.outTok + this.reasonTok, outTok: this.outTok, reasonTok: this.reasonTok, model: this.model, estimated: false, ...evidence };
    }
    return {
      inTok: 0,
      cacheTok: 0,
      outTok: this.outChars > 0 && this.outSampleLen > 0 ? this.estimateOutTok() : 0,
      reasonTok: this.reasonTok,
      model: this.model,
      estimated: true,
      ...evidence,
    };
  }

  private estimateOutTok(): number {
    // Full output estimate (btdby4 engine throughout — the project's own
    // estimator, shared with the daemon):
    //   text / tool args: exact BPE count while the stream fits in the
    //     500KB sample cap (~125k tokens — beyond any realistic model
    //     output); only the excess past the cap extrapolates by per-char
    //     ratio (rule of three over the remainder);
    //   opaque thinking (thought_signature / encrypted blobs): the wasm's
    //     payload estimator — billed output the upstream never itemizes.
    // Pure tool-call turns carry no text: their JSON args still cost output
    // tokens, so they estimate from the arg bytes instead of defaulting.
    let total = 0;
    if (this.outSampleLen > 0) {
      // Single join of the capped blocks, counted once by the BPE engine;
      // the tail past the cap (length-only) scales by the sample density.
      const sample = this.outChunks.join("");
      const sampleTokens = countTextTokens(sample);
      total += sampleTokens;
      if (this.outChars > sample.length) {
        // Remainder past the cap: scale by the sample's own density.
        total += Math.round(
          (sampleTokens * (this.outChars - sample.length)) / sample.length,
        );
      }
    }
    if (this.toolJsonChars > 0) {
      const slice = this.toolArgsLen > 0 ? this.toolArgsChunks.join("") : "{}";
      const sliceTokens = countTextTokens(slice);
      total += Math.max(1, sliceTokens);
      if (this.toolJsonChars > slice.length) {
        total += Math.round(
          (sliceTokens * (this.toolJsonChars - slice.length)) / slice.length,
        );
      }
    }
    for (const blob of this.opaqueThinking) total += estimateThinkingTokens(blob);
    return Math.max(1, total);
  }
}
