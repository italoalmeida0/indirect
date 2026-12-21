/**
 * Universal request profile (IR): per-upstream-target normalization rules.
 *
 * Thesis: protocol equality does NOT imply semantic equality. Anthropic from
 * provider XYZ is a different *dialect* than Anthropic from provider ABC
 * (id formats, supported blocks, output-limit names, temperature policy).
 * So EVERY attempt — including same-protocol ("passthrough") ones — goes
 * through normalizeForTarget(): parse to a canonical shape, apply the
 * target's profile rules, serialize for the wire. Fixes live here, once,
 * instead of scattered across point-to-point bridges.
 *
 * Design notes:
 * - Profiles are DERIVED from data the gateway already has (base URLs,
 *   strip_params blocklist, model id heuristics). No new DB columns, no
 *   migration, no admin UI changes: existing providers get sane defaults,
 *   and strip_params keeps working as the manual override escape hatch.
 * - Normalization is idempotent and conservative: bodies that already
 *   comply are returned untouched (same object reference), so well-behaved
 *   providers see byte-identical payloads to before.
 * - compactToolIds() lives HERE (moved from the deleted pairwise bridge);
 *   the profile decides WHEN it applies (strict targets), the function
 *   decides HOW.
 */

import type { Proto } from "../db";

const asRecord = (v: unknown): Record<string, unknown> =>
  v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : {};

const asArr = (v: unknown): unknown[] => (Array.isArray(v) ? v : []);

export const MAX_TOOL_ID_LENGTH = 64;

/** Strict OpenAI-compatible upstreams (openai.com) reject `tool_calls[].id`
 *  longer than 64 chars (`string_above_max_length`). Foreign ids replayed
 *  mid-conversation (failover/model-swap, accumulated prefixes) can exceed
 *  that, so the gateway compacts over-long ids per attempt: `tc1`, `tc2`, …
 *  in first-seen order, applied consistently to the call and its result.
 *  Ids within the limit pass through untouched (byte-fidelity rule stands
 *  for every well-behaved provider).
 *
 *  `maxLen` is the target's accepted cap (profile.maxToolIdLength);
 *  `Infinity` (or any non-finite value) disables compaction entirely.
 *  Never mutates the input: failover reuses one body across attempts, so
 *  each attempt gets its own containers and the caller's stays intact. */
export function compactToolIds(
  body: Record<string, unknown>,
  maxLen: number = MAX_TOOL_ID_LENGTH,
): Record<string, unknown> {
  if (!Number.isFinite(maxLen)) return body;
  const map = new Map<string, string>();
  let seq = 0;
  // Reserve existing ids before allocating replacements, including results
  // that precede their calls in the input.
  const reserved = new Set<string>();
  const visit = (value: unknown): void => {
    if (!value || typeof value !== "object") return;
    if (Array.isArray(value)) { for (const item of value) visit(item); return; }
    for (const [key, child] of Object.entries(value)) {
      if (["id", "call_id", "tool_call_id", "tool_use_id"].includes(key) && typeof child === "string") reserved.add(child);
      else visit(child);
    }
  };
  visit(body);
  const short = (id: unknown): unknown => {
    if (typeof id !== "string") return id;
    const known = map.get(id);
    if (known) return known;
    if (id.length <= maxLen) return id;
    do { seq += 1; } while (reserved.has(`tc${seq}`));
    const replacement = `tc${seq}`;
    reserved.add(replacement);
    map.set(id, replacement);
    return replacement;
  };
  // Copy-on-write: rebuild only the arrays/objects whose ids changed.
  // Unchanged siblings keep their exact references (and the whole body is
  // returned as-is when nothing needed a shorter id).
  const compactArray = (items: unknown[], compact: (item: unknown) => unknown): unknown[] | null => {
    let next: unknown[] | null = null;
    items.forEach((item, idx) => {
      const compacted = compact(item);
      if (compacted === item) return;
      if (!next) next = [...items];
      next[idx] = compacted;
    });
    return next;
  };
  // Chat + Anthropic-messages shapes share role/message layout; Responses
  // `input` items carry the same ids under different keys.
  const compactMessage = (raw: unknown): unknown => {
    if (!raw || typeof raw !== "object" || Array.isArray(raw)) return raw;
    const m = raw as Record<string, unknown>;
    let next: Record<string, unknown> | null = null;
    const replace = (key: string, value: unknown): void => {
      if (!next) next = { ...m };
      next[key] = value;
    };
    if (m.role === "assistant") {
      const calls = m.tool_calls;
      if (Array.isArray(calls)) {
        const compacted = compactArray(calls, (rawCall) => {
          const tc = asRecord(rawCall);
          if (!("id" in tc)) return rawCall;
          const id = short(tc.id);
          return id === tc.id ? rawCall : { ...tc, id };
        });
        if (compacted) replace("tool_calls", compacted);
      }
      const blocks = m.content;
      if (Array.isArray(blocks)) {
        const compacted = compactArray(blocks, (rawBlock) => {
          const block = asRecord(rawBlock);
          if (block.type !== "tool_use" || !("id" in block)) return rawBlock;
          const id = short(block.id);
          return id === block.id ? rawBlock : { ...block, id };
        });
        if (compacted) replace("content", compacted);
      }
    } else if (m.role === "tool" && "tool_call_id" in m) {
      const id = short(m.tool_call_id);
      if (id !== m.tool_call_id) replace("tool_call_id", id);
    } else {
      const blocks = m.content;
      if (Array.isArray(blocks)) {
        const compacted = compactArray(blocks, (rawBlock) => {
          const block = asRecord(rawBlock);
          if (block.type !== "tool_result" || !("tool_use_id" in block)) return rawBlock;
          const id = short(block.tool_use_id);
          return id === block.tool_use_id ? rawBlock : { ...block, tool_use_id: id };
        });
        if (compacted) replace("content", compacted);
      }
    }
    return next ?? raw;
  };
  let out: Record<string, unknown> | null = null;
  const messages = body.messages;
  if (Array.isArray(messages)) {
    const compacted = compactArray(messages, compactMessage);
    if (compacted) out = { ...body, messages: compacted };
  }
  const input = body.input;
  if (Array.isArray(input)) {
    const compacted = compactArray(input, (rawItem) => {
      const item = asRecord(rawItem);
      if (!("call_id" in item)) return rawItem;
      const id = short(item.call_id);
      return id === item.call_id ? rawItem : { ...item, call_id: id };
    });
    if (compacted) out = { ...(out ?? body), input: compacted };
  }
  return out ?? body;
}
/** Per-target normalization profile: what THIS upstream attempt accepts. */
export interface TargetProfile {
  /** Forward the `reasoning_effort` hint (MuseSpark-class models need it to
   *  terminate; others ignore unknown keys or have it stripped below). */
  forwardReasoningEffort: boolean;
  /** Max accepted tool-call id length (strict OpenAI-likes: 64). Above this,
   *  ids are compacted to tc1, tc2, … per attempt. Infinity = no cap. */
  maxToolIdLength: number;
  /** Output-limit key the target accepts on chat bodies. Strict new models
   *  (gpt-5.6-luna class) take only `max_completion_tokens`; legacy models
   *  take only `max_tokens`. "both" is never emitted: strict upstreams 400
   *  on the unknown sibling either way. */
  outputLimitKey: "max_completion_tokens" | "max_tokens";
  /** Anthropic `temperature` policy on translated requests: reasoning-only
   *  models 400 non-default values, so only `1` (the default) is forwarded. */
  temperaturePolicy: "drop-non-default" | "pass";
  /** Block types that must be dropped when rendering for this target
   *  (Anthropic-dialect targets that never implemented them, e.g.
   *  citations/document/mcp on narrow providers). Names are the Anthropic
   *  content-block `type` values. Empty = keep everything. */
  dropBlockTypes: string[];
  /** Upstream API family derived from the attempt's base URL (used for
   *  family-specific reasoning-off wire hints without breaking strict APIs). */
  apiFamily?: ApiFamily;
}

/** Conservative default: classic `max_tokens` (portable chat name),
 *  cap ids at 64 (the strictest known upstream limit — harmless for
 *  providers without the cap since compacted ids are still valid ids).
 *  Strict upstreams (luna class) are renamed per attempt by
 *  profileForTarget; unknown-param-strict upstreams (Meta chat rejects
 *  `max_completion_tokens`) accept the classic name as-is. */
export const DEFAULT_PROFILE: TargetProfile = {
  forwardReasoningEffort: true,
  maxToolIdLength: 64,
  outputLimitKey: "max_tokens",
  temperaturePolicy: "drop-non-default",
  dropBlockTypes: [],
};

export interface ProfileSource {
  openai_base_url?: string | null;
  anthropic_base_url?: string | null;
  responses_base_url?: string | null;
  strip_params?: unknown;
  /** Egress capability of this attempt (selects the API family from the
   *  matching base URL). The caller in server/proxy/index.ts sets it per
   *  attempt; defaults to "openai" when omitted. */
  via?: WireProto;
  /** Upstream model id for this attempt. ONLY model-level exceptions live
   *  here (a model that defies its own API's rules) — the API family from
   *  `via` + base URLs owns every rule. */
  upstreamModel?: string;
  /** Advertised reasoning effort tiers for the routed model (from gateway
   *  models.reasoning_efforts), used to clamp unsupported tiers cleanly. */
  supportedEfforts?: readonly string[] | null;
}

/** Derive a target profile: the API family (from `via` + base URLs) owns
 *  every rule; the model id contributes ONLY documented exceptions (a
 *  model that defies its own API). Live A/B 2026-09-22: the "luna"
 *  strictness (max_tokens/temperature 400s) belongs to api.openai.com —
 *  the same luna via OpenRouter accepts both — so strictness moved to the
 *  `openai` family and the model check below is a backstop for custom
 *  OpenAI-compatible bases that behave strictly. */
export function profileForTarget(src: ProfileSource): TargetProfile {
  const profile: TargetProfile = { ...DEFAULT_PROFILE, dropBlockTypes: [] };
  const via: WireProto = src.via ?? "openai";
  const base =
    via === "responses" ? src.responses_base_url : via === "anthropic" ? src.anthropic_base_url : src.openai_base_url;
  const family = apiFamilyForBaseUrl(base);
  profile.apiFamily = family;
  const model = (src.upstreamModel ?? "").toLowerCase();
  if (family === "openai") {
    // api.openai.com: strict output-limit name + default temperature only.
    // (Detected live: max_tokens -> 400 unsupported_parameter;
    // temperature 0.5 -> 400 unsupported_value; same luna via OpenRouter
    // accepts both, so this is API behavior, not model behavior.)
    profile.outputLimitKey = "max_completion_tokens";
    profile.temperaturePolicy = "drop-non-default";
  } else if (family === "meta") {
    // api.meta.ai: strict classic — max_tokens only (the modern name is
    // an unknown parameter), mutually-exclusive pair is deduped by
    // applyOutputLimitKey regardless of family.
    profile.outputLimitKey = "max_tokens";
  }
  // Model-level EXCEPTION (backstop): a strictly-behaving custom
  // OpenAI-compatible base serving a luna-class model still gets the
  // strict rule even though the family is unknown.
  if (family !== "openai" && family !== "openrouter" && model.includes("luna")) {
    profile.outputLimitKey = "max_completion_tokens";
    profile.temperaturePolicy = "drop-non-default";
  }
  // NOTE (corrected by live A/B 2026-09-22): an earlier revision stripped
  // `reasoning_effort` for glm/z-ai targets, assuming it caused infinite
  // thinking. A controlled A/B on z-ai/glm-5.3-flash proved the opposite —
  // WITHOUT effort: 4000/4000 reasoning, finish:length, zero text (28s);
  // WITH effort:"low": finish:stop, 3388 chars of code, 0 reasoning (8s).
  // So effort is FORWARDED (including the IR default "high").
  return profile;
}

/** True when the upstream Anthropic model is a Claude 4.6+ adaptive-effort
 *  model where `output_config.effort` controls reasoning depth instead of
 *  deprecated manual `budget_tokens`. */
export function isAnthropicAdaptiveTarget(upstreamModel: string): boolean {
  const m = upstreamModel.trim();
  return (
    /(?:^|[/:_-])claude.*(?:opus|sonnet|haiku)[.-](?:4[.-][6-9]|[5-9])(?:[^0-9]|$)/i.test(m) ||
    /(?:^|[/:_-])claude[.-](?:4[.-][6-9]|[5-9])(?:[.-](?:opus|sonnet|haiku)|[^0-9]|$)/i.test(m)
  );
}

/** True when the upstream model is an open-weight thinking model commonly
 *  served by vLLM/SGLang/Synthetic/OpenRouter where omitting reasoning_effort
 *  defaults to thinking ON and `chat_template_kwargs: { thinking: false, enable_thinking: false }`
 *  (or OpenRouter `reasoning: { enabled: false }`) is needed to turn thinking off. */
export function isOpenWeightThinkingModel(upstreamModel: string): boolean {
  const m = upstreamModel.toLowerCase();
  return (
    m.includes("deepseek") ||
    m.includes("qwen") ||
    m.includes("qwq") ||
    m.includes("glm") ||
    m.includes("kimi") ||
    m.includes("minimax") ||
    m.includes("nemotron") ||
    m.includes("gpt-oss")
  );
}

/** True when the upstream model accepts a Responses `reasoning` object
 *  (reasoning families only — gpt-4o-mini class 400s it). */
export function isReasoningTarget(upstreamModel: string): boolean {
  const m = upstreamModel.toLowerCase();
  return (
    m.includes("luna") ||
    m.includes("muse-spark") ||
    m.includes("muse-spark") ||
    m.startsWith("o1") ||
    m.startsWith("o3") ||
    m.startsWith("o4") ||
    m.includes("reasoner") ||
    m.includes("thinking") ||
    m.includes("reasoning") ||
    m.includes("deepseek") ||
    m.includes("qwen") ||
    m.includes("kimi") ||
    m.includes("glm") ||
    m.includes("grok") ||
    m.includes("gemini") ||
    m.includes("claude") ||
    m.includes("gpt-5")
  );
}

/** Rename the Anthropic output-limit key to the target's accepted name.
 *  Returns the same object when already compliant (or absent). Both keys
 *  present is a hard 400 upstream (Meta: "mutually exclusive") — drop the
 *  legacy one whenever the modern one exists, whatever the target key. */
export function applyOutputLimitKey(
  body: Record<string, unknown>,
  key: TargetProfile["outputLimitKey"],
): Record<string, unknown> {
  const legacy = body.max_tokens;
  const modern = body.max_completion_tokens;
  if (typeof modern === "number" && typeof legacy === "number") {
    const { max_tokens: _drop, ...rest } = body;
    if (key === "max_completion_tokens") return rest;
    const { max_completion_tokens: _modern, ...withoutLimits } = rest;
    return { ...withoutLimits, max_tokens: modern };
  }
  if (key === "max_completion_tokens") {
    if (typeof legacy === "number" && typeof modern !== "number") {
      const { max_tokens: _drop, ...rest } = body;
      return { ...rest, max_completion_tokens: legacy };
    }
    return body;
  }
  if (typeof modern === "number" && typeof legacy !== "number") {
    const { max_completion_tokens: _drop, ...rest } = body;
    return { ...rest, max_tokens: modern };
  }
  return body;
}

/** Drop non-portable Anthropic content blocks for narrow targets.
 *  Returns the same object when nothing matches (or no messages). */
export function applyBlockFilter(body: Record<string, unknown>, dropTypes: string[]): Record<string, unknown> {
  if (dropTypes.length === 0) return body;
  const drop = new Set(dropTypes);
  let changed = false;
  const filterBlocks = (blocks: unknown[]): unknown[] => {
    const kept = blocks.filter((b) => !drop.has(asRecord(b).type as string));
    if (kept.length !== blocks.length) {
      changed = true;
      return kept;
    }
    return blocks;
  };
  for (const m of asArr(body.messages)) {
    const msg = asRecord(m);
    const content = msg.content;
    if (Array.isArray(content)) {
      const kept = filterBlocks(content);
      if (kept !== content) msg.content = kept;
    }
  }
  if (!changed) return body;
  return { ...body };
}

const REASONING_EFFORT_ORDER = ["minimum", "low", "medium", "high", "xhigh", "max"] as const;

/** Canonicalize a client reasoning-effort value. Known aliases map to
 *  the shared tier names; unknown provider-specific strings pass
 *  through trimmed. Empty/non-string input stays undefined. */
export function normalizeReasoningEffortValue(raw: unknown): string | undefined {
  if (typeof raw !== "string") return undefined;
  const trimmed = raw.trim();
  if (!trimmed) return undefined;
  switch (trimmed.toLowerCase()) {
    case "off":
    case "none":
    case "disabled":
      return "none";
    case "min":
    case "minimal":
    case "minimum":
      return "minimum";
    case "low":
    case "medium":
    case "high":
    case "xhigh":
    case "max":
      return trimmed.toLowerCase();
    case "maximum":
      return "xhigh";
    default:
      return trimmed;
  }
}

/** Clamp a reasoning effort tier to the nearest tier supported by the model.
 *  Ties prefer the higher tier (matching daemon ClampReasoningForModel) so
 *  requesting "medium" on a model advertising ["low","high","xhigh","max"]
 *  maps cleanly to "high" instead of downgrading to "low" or forwarding an
 *  unsupported tier. Explicit off ("none") is preserved verbatim. Unknown or
 *  empty supportedEfforts leaves effort unchanged. */
export function clampReasoningEffort(
  effort: string | undefined,
  supportedEfforts?: readonly string[] | null,
): string | undefined {
  const normalized = normalizeReasoningEffortValue(effort);
  if (normalized === undefined || normalized === "none") return normalized;
  if (!supportedEfforts || supportedEfforts.length === 0) return normalized;

  const available = new Set<string>();
  let sawAnyEntry = false;
  for (const raw of supportedEfforts) {
    const n = normalizeReasoningEffortValue(raw);
    if (n === undefined) continue;
    sawAnyEntry = true;
    if (n !== "none") available.add(n);
  }
  if (!sawAnyEntry) return normalized;
  if (available.size === 0) return "none";
  if (available.has(normalized)) return normalized;

  const reqRank = REASONING_EFFORT_ORDER.indexOf(normalized as (typeof REASONING_EFFORT_ORDER)[number]);
  if (reqRank < 0) return normalized;

  let best: string | undefined;
  let bestDist = Infinity;
  for (let i = 0; i < REASONING_EFFORT_ORDER.length; i++) {
    const candidate = REASONING_EFFORT_ORDER[i]!;
    if (!available.has(candidate)) continue;
    const dist = Math.abs(i - reqRank);
    if (dist <= bestDist) {
      best = candidate;
      bestDist = dist;
    }
  }
  return best ?? normalized;
}

/** Strip unsigned Anthropic `thinking` blocks (no `signature`) from assistant
 *  messages when targeting native Claude endpoints that reject them with 400.
 *  Copy-on-write: compliant bodies return the exact same object reference. */
function stripUnsignedAnthropicThinking(body: Record<string, unknown>): Record<string, unknown> {
  if (!Array.isArray(body.messages)) return body;
  let nextMessages: unknown[] | null = null;
  for (let i = 0; i < body.messages.length; i++) {
    const rawMsg = body.messages[i];
    if (!rawMsg || typeof rawMsg !== "object" || Array.isArray(rawMsg)) continue;
    const msg = rawMsg as Record<string, unknown>;
    if (msg.role !== "assistant" || !Array.isArray(msg.content)) continue;
    const hasUnsigned = msg.content.some((rawBlk) => {
      const blk = asRecord(rawBlk);
      return blk.type === "thinking" && !(typeof blk.signature === "string" && blk.signature.length > 0);
    });
    if (!hasUnsigned) continue;
    const kept = msg.content.filter((rawBlk) => {
      const blk = asRecord(rawBlk);
      return !(blk.type === "thinking" && !(typeof blk.signature === "string" && blk.signature.length > 0));
    });
    if (!nextMessages) nextMessages = [...body.messages];
    nextMessages[i] = {
      ...msg,
      content: kept.length > 0 ? kept : [{ type: "text", text: "..." }],
    };
  }
  return nextMessages ? { ...body, messages: nextMessages } : body;
}

/** True for an explicit reasoning-off value in any client dialect. */
function effortIsOff(v: unknown): boolean {
  return typeof v === "string" && ["off", "none", "disabled"].includes(v.trim().toLowerCase());
}

/**
 * Normalize ANY request body for a concrete upstream attempt — including
 * same-protocol ("passthrough") ones. This is the universal pass every
 * attempt flows through:
 *   1. output-limit key rename (max_tokens <-> max_completion_tokens),
 *   2. over-long tool-id compaction (see compactToolIds),
 *   3. non-portable block filtering for narrow targets,
 *   4. clamping of reasoning effort to the model's supported tiers.
 * Bodies already compliant are returned untouched (same reference).
 */
export function normalizeForTarget(
  body: Record<string, unknown>,
  profile: TargetProfile,
  upstreamModel?: string,
  via: WireProto = "openai",
  supportedEfforts?: readonly string[] | null,
): Record<string, unknown> {
  let out = via === "openai" ? applyOutputLimitKey(body, profile.outputLimitKey) : body;
  // Explicit reasoning-off is represented by ABSENCE of `reasoning_effort` on
  // chat/responses wires (strict upstreams reject "none" as an effort value)
  // and by thinking:{type:"disabled"} on Anthropic wires. For open-weight
  // always-thinking targets (DeepSeek/Qwen/GLM/Kimi on Synthetic/vLLM or
  // OpenRouter), preserve an explicit disable hint in the target's dialect so
  // off actually disables thinking instead of falling back to unbounded CoT.
  const reasoningObj = asRecord(out.reasoning);
  const chatReasoningEffortOff = via === "openai" && effortIsOff(reasoningObj.effort);
  const chatReasoningDisabled = via === "openai" && reasoningObj.enabled === false;
  const chatThinkingDisabled = via === "openai" && asRecord(out.thinking).type === "disabled";
  const chatRequestedOff = via === "openai" && (effortIsOff(out.reasoning_effort) || chatReasoningEffortOff);
  if (effortIsOff(out.reasoning_effort)) {
    const { reasoning_effort: _dropOff, ...rest } = out;
    out = rest;
  }
  if (effortIsOff(reasoningObj.effort)) {
    const { reasoning: _dropOffReasoning, ...rest } = out;
    out = rest;
  }
  if (via === "openai") {
    const family = profile.apiFamily ?? "generic";
    const openWeight = isOpenWeightThinkingModel(upstreamModel ?? "");
    const ctk = asRecord(out.chat_template_kwargs);
    const hasCtkThinkingOff = ctk.thinking === false || ctk.enable_thinking === false;
    const strictProprietary =
      family === "openai" || family === "meta" || family === "google" || family === "anthropic" || family === "xai";

    if (family === "openrouter") {
      if (hasCtkThinkingOff) {
        const { effort: _dropEffortKey, ...restReasoning } = chatReasoningEffortOff
          ? reasoningObj
          : asRecord(out.reasoning);
        const { thinking: _t, enable_thinking: _et, ...otherCtk } = ctk;
        const { chat_template_kwargs: _dropCtk, ...rest } = out;
        let next = rest;
        if (chatThinkingDisabled && "thinking" in next) {
          const { thinking: _dropThinking, ...withoutThinking } = next;
          next = withoutThinking;
        }
        out = {
          ...next,
          ...(Object.keys(otherCtk).length > 0 ? { chat_template_kwargs: otherCtk } : {}),
          reasoning: { ...restReasoning, enabled: false },
        };
      } else if ((chatRequestedOff || chatThinkingDisabled) && (isReasoningTarget(upstreamModel ?? "") || openWeight)) {
        const { effort: _dropEffortKey, ...restReasoning } = chatReasoningEffortOff
          ? reasoningObj
          : asRecord(out.reasoning);
        let next = out;
        if (chatThinkingDisabled && "thinking" in next) {
          const { thinking: _dropThinking, ...withoutThinking } = next;
          next = withoutThinking;
        }
        out = { ...next, reasoning: { ...restReasoning, enabled: false } };
      }
    } else if (strictProprietary) {
      if ("chat_template_kwargs" in out) {
        const { chat_template_kwargs: _dropCtk, ...rest } = out;
        out = rest;
      }
    } else if (openWeight && (chatRequestedOff || hasCtkThinkingOff || chatReasoningDisabled || chatThinkingDisabled)) {
      const needsCtk = ctk.thinking !== false || ctk.enable_thinking !== false;
      const dropForeignReasoning = chatReasoningDisabled && "reasoning" in out;
      const dropForeignThinking = chatThinkingDisabled && "thinking" in out;
      if (needsCtk || dropForeignReasoning || dropForeignThinking) {
        let next = out;
        if (dropForeignReasoning) {
          const { reasoning: _dropReasoning, ...rest } = next;
          next = rest;
        }
        if (dropForeignThinking) {
          const { thinking: _dropThinking, ...rest } = next;
          next = rest;
        }
        if (needsCtk) {
          next = { ...next, chat_template_kwargs: { ...ctk, thinking: false, enable_thinking: false } };
        }
        out = next;
      }
    }
  }
  if (via === "anthropic" && "output_config" in out) {
    const thinking = asRecord(out.thinking);
    const hasBudget = typeof thinking.budget_tokens === "number" && thinking.budget_tokens > 0;
    if (effortIsOff(asRecord(out.output_config).effort)) {
      const { output_config: _dropCfg, ...rest } = out;
      out = "thinking" in rest ? rest : { ...rest, thinking: { type: "disabled" } };
    } else if (isAnthropicAdaptiveTarget(upstreamModel ?? "")) {
      // Adaptive Anthropic models (Claude 4.6+) control reasoning depth via
      // thinking: { type: "adaptive" } + output_config.effort and deprecate/reject
      // manual budget_tokens or type: "enabled" without budget_tokens.
      if (thinking.type === "enabled" || hasBudget) {
        const { budget_tokens: _dropBudget, ...cleanThinking } = thinking;
        out = {
          ...out,
          thinking: {
            ...cleanThinking,
            ...(thinking.type === "enabled" ? { type: "adaptive" } : {}),
          },
        };
      }
    } else if (thinking.type === "enabled" && hasBudget) {
      // Dual-encoded clients (manual budget + adaptive tier): a non-adaptive
      // native Anthropic attempt speaks the manual form; the tier is for the
      // gateway's translated egresses and must not ride along.
      const { output_config: _dropCfg, ...rest } = out;
      out = rest;
    }
  }
  if (via === "anthropic" && (upstreamModel ?? "").toLowerCase().includes("claude")) {
    out = stripUnsignedAnthropicThinking(out);
  }
  if (supportedEfforts && supportedEfforts.length > 0) {
    if (via === "openai" && typeof out.reasoning_effort === "string") {
      const clamped = clampReasoningEffort(out.reasoning_effort, supportedEfforts);
      if (clamped === "none") {
        const { reasoning_effort: _dropUnsupported, ...rest } = out;
        out = rest;
      } else if (clamped && clamped !== out.reasoning_effort) {
        out = { ...out, reasoning_effort: clamped };
      }
    }
    if (via === "responses" && typeof asRecord(out.reasoning).effort === "string") {
      const reasoningObj = asRecord(out.reasoning);
      const clamped = clampReasoningEffort(reasoningObj.effort as string, supportedEfforts);
      if (clamped === "none") {
        const { reasoning: _dropUnsupportedReasoning, ...rest } = out;
        out = rest;
      } else if (clamped && clamped !== reasoningObj.effort) {
        out = { ...out, reasoning: { ...reasoningObj, effort: clamped } };
      }
    }
    if (via === "anthropic" && typeof asRecord(out.output_config).effort === "string") {
      const cfg = asRecord(out.output_config);
      const clamped = clampReasoningEffort(cfg.effort as string, supportedEfforts);
      if (clamped === "none") {
        const { output_config: _dropCfg, ...rest } = out;
        out = "thinking" in rest ? rest : { ...rest, thinking: { type: "disabled" } };
      } else if (clamped && clamped !== cfg.effort) {
        out = { ...out, output_config: { ...cfg, effort: clamped } };
      }
    }
  }
  if (!profile.forwardReasoningEffort && "reasoning_effort" in out) {
    const { reasoning_effort: _drop, ...rest } = out;
    out = rest;
  }
  // `reasoning_effort` is rejected by strict non-reasoning models
  // (gpt-4o-mini class: 400 "Unrecognized request argument supplied" —
  // live 2026-09-26 on an anthropic->chat translation). Mirror the
  // `reasoning` rule below: only reasoning families keep it, whether it
  // came from the client or the IR default.
  if (via === "openai" && "reasoning_effort" in out && !isReasoningTarget(upstreamModel ?? "")) {
    const { reasoning_effort: _dropEffort, ...rest } = out;
    out = rest;
  }
  // Responses `reasoning: {effort}` is rejected by non-reasoning models
  // (gpt-4o-mini class: 400 unsupported_parameter). Only reasoning families
  // (luna, muse-spark, o-series, deepseek-reasoner, gemini-thinking, grok
  // reasoning, qwen reasoning...) accept it — default is to strip.
  if (
    "reasoning" in out &&
    !isReasoningTarget(upstreamModel ?? "") &&
    !(
      via === "openai" &&
      profile.apiFamily === "openrouter" &&
      asRecord(out.reasoning).enabled === false &&
      isOpenWeightThinkingModel(upstreamModel ?? "")
    )
  ) {
    const { reasoning: _drop2, ...rest } = out;
    out = rest;
  }
  // compactToolIds is itself conservative (same reference when compliant).
  // The profile owns the cap: Infinity means the target accepts any length.
  if (Number.isFinite(profile.maxToolIdLength)) {
    out = compactToolIds(out, profile.maxToolIdLength);
  }
  out = applyBlockFilter(out, profile.dropBlockTypes);
  return out;
}

/** Convenience: derive the profile and normalize in one call. */
export function normalizeAttemptBody(body: Record<string, unknown>, src: ProfileSource): Record<string, unknown> {
  return normalizeForTarget(body, profileForTarget(src), src.upstreamModel ?? undefined, src.via, src.supportedEfforts);
}

/** Which upstream API family serves this attempt, derived from the
 *  provider's base URL for the egress capability. Model quirks are the
 *  EXCEPTION, never the rule: live A/B (2026-09-22) proved the "luna"
 *  strictness (max_tokens/temperature 400s) belongs to api.openai.com,
 *  not to the model — the same luna via OpenRouter accepts both.
 *  Unknown/custom bases fall back to "generic" (portable defaults). */
export type ApiFamily =
  | "openai" // api.openai.com: strict (max_completion_tokens, default temperature only)
  | "openrouter" // openrouter.ai: tolerant normalizer (accepts legacy names/values)
  | "meta" // api.meta.ai: strict classic (max_tokens only, never the modern name)
  | "synthetic" // api.synthetic.new: hf: namespace, reasoning-heavy
  | "google" // generativelanguage: thought_signature rules
  | "xai" // api.x.ai: well-behaved OpenAI dialect
  | "anthropic" // api.anthropic.com: native
  | "generic";

export function apiFamilyForBaseUrl(baseUrl: string | null | undefined): ApiFamily {
  const u = (baseUrl ?? "").toLowerCase();
  if (!u) return "generic";
  if (u.includes("api.openai.com")) return "openai";
  if (u.includes("openrouter.ai")) return "openrouter";
  if (u.includes("api.meta.ai")) return "meta";
  if (u.includes("api.synthetic.new") || u.includes("synthetic")) return "synthetic";
  if (u.includes("generativelanguage") || u.includes("googleapis")) return "google";
  if (u.includes("api.x.ai") || u.includes("x.ai")) return "xai";
  if (u.includes("api.anthropic.com")) return "anthropic";
  return "generic";
}

/** Wire protocol of this attempt (selects the egress base URL). */
export type WireProto = Proto;

/** Egress capability of this attempt (selects the profile's API family).
 *  Defaults to "openai" — the caller in server/proxy/index.ts overrides
 *  per attempt. */
