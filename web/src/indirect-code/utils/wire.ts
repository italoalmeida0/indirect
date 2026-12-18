import type { ContentBlock } from "../types";
import { stripToolEnvelopeDetailed, footerFromAttrs } from "./envelope";

export function prettyArgs(v: any): string {
  if (v == null) return "";
  if (typeof v === "string") return v;
  try {
    return JSON.stringify(v, null, 2);
  } catch {
    return String(v);
  }
}

export function toolResultText(c: any): string {
  return stripToolEnvelopeDetailed(rawToolResultText(c)).body;
}

/** Envelope facts of a raw tool result ({} for legacy results). */
export function toolResultEnvAttrs(c: any): Record<string, string> {
  return stripToolEnvelopeDetailed(rawToolResultText(c)).attrs;
}

export interface ToolResultImageBlock {
  blobSha256?: string;
  mediaType?: string;
  width?: number;
  height?: number;
  byteLen?: number;
  data?: string;
}

const FULL_SHA256_RE = /^[a-f0-9]{64}$/i;

function isImagePart(p: any): boolean {
  if (!p || typeof p !== "object" || typeof p.text === "string") return false;
  return (
    p.type === "image" ||
    typeof p.mime_type === "string" ||
    typeof p.mediaType === "string" ||
    typeof p.blobSha256 === "string" ||
    typeof p.blob_sha256 === "string"
  );
}

function extractToolResultImages(c: any): ToolResultImageBlock[] {
  const content = c?.content ?? c?.result;
  if (!Array.isArray(content)) return [];
  const images: ToolResultImageBlock[] = [];
  for (const p of content) {
    if (!isImagePart(p)) continue;
    const rawSha =
      typeof p.blobSha256 === "string" && p.blobSha256.trim()
        ? p.blobSha256.trim()
        : typeof p.blob_sha256 === "string" && p.blob_sha256.trim()
          ? p.blob_sha256.trim()
          : typeof p.sha256 === "string" && FULL_SHA256_RE.test(p.sha256.trim())
            ? p.sha256.trim()
            : undefined;
    const mediaType =
      (typeof p.mediaType === "string" && p.mediaType.trim()) ||
      (typeof p.mime_type === "string" && p.mime_type.trim()) ||
      undefined;
    const width = typeof p.width === "number" && Number.isFinite(p.width) && p.width > 0 ? Math.round(p.width) : undefined;
    const height = typeof p.height === "number" && Number.isFinite(p.height) && p.height > 0 ? Math.round(p.height) : undefined;
    const byteLenRaw = p.byteLen ?? p.byte_len;
    const byteLen =
      typeof byteLenRaw === "number" && Number.isFinite(byteLenRaw) && byteLenRaw > 0
        ? Math.round(byteLenRaw)
        : undefined;
    const data = typeof p.data === "string" && p.data ? p.data : undefined;
    if (rawSha || mediaType || data) {
      images.push({
        ...(rawSha ? { blobSha256: rawSha } : {}),
        ...(mediaType ? { mediaType } : {}),
        ...(width ? { width } : {}),
        ...(height ? { height } : {}),
        ...(byteLen ? { byteLen } : {}),
        ...(data ? { data } : {}),
      });
    }
  }
  return images;
}

function rawToolResultText(c: any): string {
  const content = c.content ?? c.result;
  if (typeof content === "string") return content;
  const partText = (p: any): string => {
    if (typeof p === "string") return p;
    if (typeof p?.text === "string") return p.text;
    if (isImagePart(p)) {
      const mime = p.mediaType || p.mime_type || "";
      return `[image${mime ? ` ${mime}` : ""}]`;
    }
    return prettyArgs(p);
  };
  if (Array.isArray(content)) {
    const hasTextPart = content.some((p: any) => typeof p === "string" || typeof p?.text === "string");
    const filtered = hasTextPart
      ? content.filter((p: any) => !isImagePart(p))
      : content;
    return filtered.map(partText).join("\n");
  }
  return prettyArgs(content);
}

export function parseToolDetails(d: any): any {
  if (d == null) return undefined;
  if (typeof d === "object") return d;
  if (typeof d === "string") {
    try {
      return JSON.parse(d);
    } catch {
      return undefined;
    }
  }
  return undefined;
}

export function parseContentBlocks(m: any): ContentBlock[] {
  const blocks: ContentBlock[] = [];
  const pushBlock = (c: any) => {
    if (c == null) return;
    if (typeof c === "string") {
      blocks.push({ type: "text", text: c });
      return;
    }
    // Reasoning / thinking (Go ReasoningBlock has no `type`).
    if (
      c.type === "reasoning" ||
      c.type === "thinking" ||
      typeof c.summary === "string" ||
      typeof c.reasoning_id === "string" ||
      typeof c.encrypted_content === "string"
    ) {
      // Encrypted-only blobs (redacted_thinking) have no readable text and
      // stay in daemon history for replay — nothing to display.
      if (typeof c.encrypted_content === "string" && !c.summary && !c.thinking && !c.reasoning && !c.text && !c.reasoning_id) {
        return;
      }
      const txt = c.summary || c.thinking || c.reasoning || c.text || "";
      if (txt || typeof c.reasoning_id === "string" || typeof c.encrypted_content === "string") {
        blocks.push({ type: "reasoning", reasoning: txt });
      }
      return;
    }
    // Tool call: Anthropic {type:"tool_use",id,name,input} or Go {id,name,arguments}.
    if (c.type === "tool_use" || (typeof c.name === "string" && typeof c.id === "string")) {
      blocks.push({
        type: "tool_call",
        toolId: c.id,
        toolName: c.name,
        toolArgs: prettyArgs(c.input ?? c.arguments ?? c.args),
      });
      return;
    }
    // Tool result: Anthropic {type:"tool_result",tool_use_id/content/is_error}
    // or Go {call_id, content:[{text}], is_error} or flat {id,result,isError}.
    if (
      c.type === "tool_result" ||
      typeof c.call_id === "string" ||
      (typeof c.tool_use_id === "string" && c.content !== undefined)
    ) {
      const envAttrs = toolResultEnvAttrs(c);
      const details = parseToolDetails(c.details);
      const footer = footerFromAttrs(envAttrs);
      const resultImages = extractToolResultImages(c);
      const primaryImg = resultImages[0];
      const baseDetails =
        details && typeof details === "object" ? { ...details } : {};
      if (resultImages.length > 0) {
        (baseDetails as any).resultImages = resultImages;
        if (primaryImg?.blobSha256 && !(baseDetails as any).blob_sha256) {
          (baseDetails as any).blob_sha256 = primaryImg.blobSha256;
        }
        if (primaryImg?.mediaType && !(baseDetails as any).media) {
          (baseDetails as any).media = primaryImg.mediaType;
        }
        if (primaryImg?.width && !(baseDetails as any).width) {
          (baseDetails as any).width = primaryImg.width;
        }
        if (primaryImg?.height && !(baseDetails as any).height) {
          (baseDetails as any).height = primaryImg.height;
        }
        if (primaryImg?.byteLen && !(baseDetails as any).bytes) {
          (baseDetails as any).bytes = primaryImg.byteLen;
        }
      }
      const hasEnv = Object.keys(envAttrs).length > 0;
      const mergedDetails =
        hasEnv
          ? {
              ...baseDetails,
              ...(envAttrs.truncated === "true" ? { truncated: true, ...(envAttrs.page ? { page: envAttrs.page } : {}) } : {}),
              env: envAttrs,
              footer: [...(Array.isArray((details as any)?.footer) ? (details as any).footer : []), ...footer],
            }
          : resultImages.length > 0
            ? baseDetails
            : details;
      blocks.push({
        type: "tool_result",
        toolId: c.tool_use_id || c.call_id || c.id,
        toolResult: toolResultText(c),
        toolStartedAt:c.started_at, toolDurationMs:c.started_at ? (c.duration_ms || 0) : undefined,
        isError: !!(c.is_error ?? c.isError ?? c.is_error === true),
        ...(primaryImg?.blobSha256 ? { imageSha256: primaryImg.blobSha256 } : {}),
        ...(primaryImg?.mediaType ? { imageMime: primaryImg.mediaType } : {}),
        ...(primaryImg?.data ? { imageData: primaryImg.data } : {}),
        toolDetails: mergedDetails,
      });
      return;
    }
    // Image (Go ImageBlock {mime_type, data, blobSha256/sha256}) — render inline or CAS blob.
    if (
      typeof c.mime_type === "string" ||
      typeof c.mediaType === "string" ||
      c.type === "image" ||
      typeof c.blobSha256 === "string" ||
      typeof c.blob_sha256 === "string"
    ) {
      const mime = c.mime_type || c.mediaType;
      const sha =
        typeof c.blobSha256 === "string" && c.blobSha256
          ? c.blobSha256
          : typeof c.blob_sha256 === "string" && c.blob_sha256
            ? c.blob_sha256
            : typeof c.sha256 === "string" && c.sha256
              ? c.sha256
              : undefined;
      blocks.push({
        type: "image",
        text: mime || "image",
        imageMime: mime,
        imageData: typeof c.data === "string" && c.data ? c.data : undefined,
        ...(sha ? { imageSha256: sha } : {}),
      });
      return;
    }
    // Plain text (both dialects).
    if (c.type === "text" || typeof c.text === "string") {
      blocks.push({ type: "text", text: c.text });
      return;
    }
  };
  if (Array.isArray(m.content)) {
    for (const c of m.content) pushBlock(c);
  } else if (typeof m.content === "string") {
    blocks.push({ type: "text", text: m.content });
  }
  return blocks;
}
