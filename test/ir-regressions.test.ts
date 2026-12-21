import { describe, expect, test } from "bun:test";
import { readdirSync } from "node:fs";
import { tmpdir } from "node:os";
import { clampReasoningEffort, decodeToIR, encodeIR, decodeResponseToIR, encodeResponseFromIR, IRStreamTranslator, type Proto } from "../server/proxy/gateway-ir";
import { compactToolIds, applyOutputLimitKey, normalizeAttemptBody } from "../server/proxy/target-profile";
import { StreamText } from "../server/proxy/stream-text";

const enc = new TextEncoder();
const dec = new TextDecoder();
const frame = (event: string, body: unknown) => `${event ? `event: ${event}\n` : ""}data: ${JSON.stringify(body)}\n\n`;
function translate(up: Proto, down: Proto, wire: string, bytewise = false): any[] {
  const t = new IRStreamTranslator(up, down, "test-model");
  const chunks: Uint8Array[] = [];
  const bytes = enc.encode(wire);
  try {
    if (bytewise) for (const byte of bytes) chunks.push(...t.feed(new Uint8Array([byte])));
    else chunks.push(...t.feed(bytes));
    chunks.push(...t.flush());
    return chunks.map((b) => dec.decode(b)).join("").split("\n").filter((s) => s.startsWith("data: {")).map((s) => JSON.parse(s.slice(6)));
  } finally { t.dispose(); }
}
const chatParallel = frame("", { choices: [{ delta: { tool_calls: [
  { index: 0, id: "call_a", type: "function", function: { name: "first", arguments: '{"a":' } },
  { index: 1, id: "call_b", type: "function", function: { name: "second", arguments: '{"b":' } },
] } }] }) + frame("", { choices: [{ delta: { tool_calls: [
  { index: 0, function: { arguments: "1}" } }, { index: 1, function: { arguments: "2}" } },
] } }] }) + frame("", { choices: [{ delta: {}, finish_reason: "tool_calls" }] }) + "data: [DONE]\n\n";
const responseTool = frame("response.output_item.added", { output_index: 0, item: { id: "fc_1", call_id: "call_1", type: "function_call", name: "echo", arguments: "" } }) +
  frame("response.function_call_arguments.delta", { item_id: "fc_1", output_index: 0, delta: '{"value":' }) +
  frame("response.function_call_arguments.delta", { item_id: "fc_1", output_index: 0, delta: '"OK"}' }) +
  frame("response.function_call_arguments.done", { item_id: "fc_1", output_index: 0, arguments: '{"value":"OK"}' }) +
  frame("response.output_item.done", { output_index: 0, item: { id: "fc_1", call_id: "call_1", type: "function_call", name: "echo", arguments: '{"value":"OK"}' } }) +
  frame("response.completed", { response: { usage: { input_tokens: 5, output_tokens: 4 } } });
function calls(events: any[], proto: Proto): Array<{ id: string; name: string; args: string }> {
  if (proto === "responses") return events.find((e) => e.type === "response.completed").response.output.filter((i: any) => i.type === "function_call").map((i: any) => ({ id: i.call_id, name: i.name, args: i.arguments }));
  const found = new Map<number, { id: string; name: string; args: string }>();
  for (const e of events) {
    if (proto === "anthropic") {
      if (e.type === "content_block_start" && e.content_block.type === "tool_use") found.set(e.index, { id: e.content_block.id, name: e.content_block.name, args: "" });
      if (e.delta?.type === "input_json_delta") found.get(e.index)!.args += e.delta.partial_json;
    } else for (const t of e.choices?.[0]?.delta?.tool_calls ?? []) {
      if (!found.has(t.index)) found.set(t.index, { id: "", name: "", args: "" });
      const c = found.get(t.index)!;
      c.id += t.id ?? "";
      c.name += t.function?.name ?? "";
      c.args += t.function?.arguments ?? "";
    }
  }
  return [...found.values()];
}
describe("IR streaming regressions", () => {
  for (const proto of ["openai", "anthropic", "responses"] as const) {
    test(`Responses argument snapshots do not duplicate deltas into ${proto}`, () => {
      expect(calls(translate("responses", proto, responseTool, true), proto)).toEqual([{ id: "call_1", name: "echo", args: '{"value":"OK"}' }]);
    });
    test(`parallel tools remain independent into ${proto}`, () => {
      const events = translate("openai", proto, chatParallel, true);
      expect(calls(events, proto)).toEqual([{ id: "call_a", name: "first", args: '{"a":1}' }, { id: "call_b", name: "second", args: '{"b":2}' }]);
      if (proto === "anthropic") expect(events.filter((e) => e.type === "content_block_stop").map((e) => e.index)).toEqual([0, 1]);
    });
    test(`upstream errors remain failures into ${proto}`, () => {
      for (const [source, wire] of [
        ["anthropic", frame("error", { type: "error", error: { type: "overloaded_error", message: "Busy" } })],
        ["responses", frame("response.failed", { response: { error: { code: "server_error", message: "Busy" } } })],
        ["openai", frame("", { error: { type: "server_error", message: "Busy" } })],
      ] as const) {
        const events = translate(source, proto, wire);
        expect(JSON.stringify(events)).toContain("Busy");
        expect(events.some((e) => e.type === "message_stop" || e.type === "response.completed" || e.choices?.[0]?.finish_reason)).toBe(false);
        if (proto === "responses") expect(events.at(-1).response.status).toBe("failed");
      }
    });
    test(`reasoning remains distinct from the answer into ${proto}`, () => {
      const wire = frame("", { choices: [{ delta: { reasoning_content: "Thinking" } }] }) + frame("", { choices: [{ delta: { content: "Answer" } }] }) + "data: [DONE]\n\n";
      const events = translate("openai", proto, wire);
      if (proto === "openai") {
        expect(events.flatMap((e) => e.choices ?? []).map((c) => c.delta?.content).filter(Boolean)).toEqual(["Answer"]);
        expect(JSON.stringify(events)).toContain('"reasoning_content":"Thinking"');
      } else if (proto === "anthropic") expect(events.filter((e) => e.delta?.type === "text_delta").map((e) => e.delta.text)).toEqual(["Answer"]);
      else expect(events.filter((e) => e.type === "response.output_text.delta").map((e) => e.delta)).toEqual(["Answer"]);
    });
  }
  test("Anthropic parallel blocks survive every destination", () => {
    const wire = frame("content_block_start", { index: 2, content_block: { type: "tool_use", id: "a", name: "first", input: {} } }) + frame("content_block_start", { index: 3, content_block: { type: "tool_use", id: "b", name: "second", input: {} } }) + frame("content_block_delta", { index: 2, delta: { type: "input_json_delta", partial_json: '{"a":1}' } }) + frame("content_block_delta", { index: 3, delta: { type: "input_json_delta", partial_json: '{"b":2}' } }) + frame("message_delta", { delta: { stop_reason: "tool_use" }, usage: { output_tokens: 9 } });
    for (const proto of ["openai", "anthropic", "responses"] as const) expect(calls(translate("anthropic", proto, wire), proto)).toEqual([{ id: "a", name: "first", args: '{"a":1}' }, { id: "b", name: "second", args: '{"b":2}' }]);
  });
  test("length and tool_calls survive a trailing usage chunk", () => {
    for (const reason of ["length", "tool_calls"]) {
      const wire = frame("", { choices: [{ delta: {}, finish_reason: reason }] }) + frame("", { choices: [], usage: { prompt_tokens: 5, completion_tokens: 2 } }) + "data: [DONE]\n\n";
      const event = translate("openai", "openai", wire).at(-1);
      expect(event.choices[0].finish_reason).toBe(reason);
      expect(event.usage.completion_tokens).toBe(2);
    }
  });
  test("vLLM `reasoning` deltas surface as thinking, distinct from the answer", () => {
    // Dialect split (live, Synthetic hf:*): GLM/Kimi/Qwen stream
    // `reasoning_content`, vLLM serving gpt-oss/DeepSeek-V4/Nemotron
    // streams `reasoning`, OpenRouter adds `reasoning_details[]`.
    const wire = frame("", { choices: [{ delta: { reasoning: "Thinking" } }] }) + frame("", { choices: [{ delta: { content: "Answer" } }] }) + "data: [DONE]\n\n";
    const anth = translate("openai", "anthropic", wire);
    expect(anth.filter((e) => e.delta?.type === "thinking_delta").map((e) => e.delta.thinking)).toEqual(["Thinking"]);
    expect(anth.filter((e) => e.delta?.type === "text_delta").map((e) => e.delta.text)).toEqual(["Answer"]);
    expect(JSON.stringify(translate("openai", "openai", wire))).toContain('"reasoning_content":"Thinking"');
    const details = frame("", { choices: [{ delta: { reasoning_details: [{ type: "reasoning.text", text: "Thinking" }] } }] }) + frame("", { choices: [{ delta: { content: "Answer" } }] }) + "data: [DONE]\n\n";
    expect(translate("openai", "anthropic", details).filter((e) => e.delta?.type === "thinking_delta").map((e) => e.delta.thinking)).toEqual(["Thinking"]);
  });
  test("terminal cached_tokens survive a finish chunk that already carried cumulative usage", () => {
    // vLLM dialect (live): EVERY chunk carries cumulative usage WITHOUT
    // the cache split; only the trailing usage-only chunk (sent AFTER
    // finish_reason) breaks out cached_tokens + reasoning_tokens.
    // Terminating on the finish chunk must not discard it, and the
    // (in, cache) pair must come from that final snapshot (no
    // full-prompt + cached double count).
    const wire =
      frame("", { choices: [{ delta: { reasoning: "ponder" } }], usage: { prompt_tokens: 100, completion_tokens: 4 } }) +
      frame("", { choices: [{ delta: { content: "42" } }], usage: { prompt_tokens: 100, completion_tokens: 9 } }) +
      frame("", { choices: [{ delta: { content: "!" }, finish_reason: "stop" }], usage: { prompt_tokens: 100, completion_tokens: 10 } }) +
      frame("", { choices: [], usage: { prompt_tokens: 100, completion_tokens: 10, prompt_tokens_details: { cached_tokens: 80 }, reasoning_tokens: 4 } }) +
      "data: [DONE]\n\n";
    const md = translate("openai", "anthropic", wire).find((e) => e.type === "message_delta");
    expect(md.usage).toEqual({ input_tokens: 20, cache_read_input_tokens: 80, cache_creation_input_tokens: 0, output_tokens: 6 });
    const term = translate("openai", "openai", wire).filter((e) => e.usage).at(-1);
    expect(term.usage.prompt_tokens).toBe(100);
    expect(term.usage.prompt_tokens_details.cached_tokens).toBe(80);
    expect(term.usage.completion_tokens).toBe(6);
  });
  test("Anthropic terminal usage reaches the client before message_stop", () => {
    const wire = frame("message_start", { message: { usage: { input_tokens: 10 } } }) + frame("message_delta", { delta: { stop_reason: "end_turn" }, usage: { output_tokens: 5 } });
    expect(translate("anthropic", "anthropic", wire).find((e) => e.type === "message_delta").usage.output_tokens).toBe(5);
    expect(translate("anthropic", "openai", wire).at(-1).usage.completion_tokens).toBe(5);
  });
  test("Responses upstream without SSE event names still streams text and tools", () => {
    // OpenRouter's Responses API (like several OpenAI-compatible bridges)
    // sends data-only frames: the event kind rides ONLY the payload `type`,
    // never an `event:` field. Reading the field alone used to drop every
    // event — no text, no function_call, no terminal — so Codex stalled
    // after announcing a tool call it never received.
    const bare = (body: unknown) => `data: ${JSON.stringify(body)}\n\n`;
    const wire =
      bare({ type: "response.created", response: { id: "resp_1", status: "in_progress", output: [] } }) +
      bare({ type: "response.output_item.added", output_index: 0, item: { id: "msg_1", type: "message", role: "assistant", status: "in_progress", content: [] } }) +
      bare({ type: "response.output_text.delta", output_index: 0, item_id: "msg_1", content_index: 0, delta: "Running ls" }) +
      bare({ type: "response.output_item.added", output_index: 1, item: { id: "fc_1", type: "function_call", call_id: "call_1", name: "exec_command", arguments: "" } }) +
      bare({ type: "response.function_call_arguments.delta", output_index: 1, item_id: "fc_1", delta: '{"cmd":' }) +
      bare({ type: "response.function_call_arguments.delta", output_index: 1, item_id: "fc_1", delta: '"ls"}' }) +
      bare({ type: "response.function_call_arguments.done", output_index: 1, item_id: "fc_1", name: "exec_command", arguments: '{"cmd":"ls"}' }) +
      bare({ type: "response.output_item.done", output_index: 1, item: { id: "fc_1", type: "function_call", call_id: "call_1", name: "exec_command", arguments: '{"cmd":"ls"}' } }) +
      bare({ type: "response.completed", response: { id: "resp_1", status: "completed", output: [], usage: { input_tokens: 5, output_tokens: 4 } } }) +
      "data: [DONE]\n\n";
    for (const proto of ["openai", "anthropic", "responses"] as const) {
      const events = translate("responses", proto, wire);
      expect(events.some((e) => e.type === "response.failed")).toBe(false);
      expect(calls(events, proto)).toEqual([{ id: "call_1", name: "exec_command", args: '{"cmd":"ls"}' }]);
      if (proto === "responses") {
        expect(events.filter((e) => e.type === "response.output_text.delta").map((e) => e.delta)).toEqual(["Running ls"]);
        expect(events.at(-1).response.status).toBe("completed");
      }
    }
    // Event-less terminal failures must still fail, never fabricate success.
    const failed = translate("responses", "responses", bare({ type: "response.failed", response: { error: { code: "server_error", message: "Busy" } } }));
    expect(JSON.stringify(failed)).toContain("Busy");
    expect(failed.some((e) => e.type === "response.completed")).toBe(false);
    // Some SSE proxies label every frame with a generic event name and keep
    // the real kind in the payload only; the payload type must still win.
    const generic = translate("responses", "responses", wire.replace(/^data: /gm, "event: message\ndata: "));
    expect(generic.some((e) => e.type === "response.failed")).toBe(false);
    expect(calls(generic, "responses")).toEqual([{ id: "call_1", name: "exec_command", args: '{"cmd":"ls"}' }]);
    expect(generic.at(-1).response.status).toBe("completed");
  });
  test("Responses incomplete and abrupt EOF never become completed", () => {
    const events = translate("responses", "responses", frame("response.incomplete", { response: { incomplete_details: { reason: "max_output_tokens" }, usage: { input_tokens: 3, output_tokens: 2 } } }));
    expect(events.at(-1).response.status).toBe("incomplete");
    const abrupt = translate("openai", "responses", frame("", { choices: [{ delta: { content: "partial" } }] }));
    expect(abrupt.at(-1).response.status).toBe("failed");
  });
  test("buffered chat usage reads DeepSeek-native cache + top-level reasoning fields", () => {
    const ir = decodeResponseToIR("openai", JSON.stringify({
      model: "m",
      choices: [{ message: { role: "assistant", content: "42", reasoning_content: "ponder" }, finish_reason: "stop" }],
      usage: { prompt_tokens: 100, prompt_cache_hit_tokens: 80, completion_tokens: 10, reasoning_tokens: 4 },
    }), "m");
    expect(ir.inTok).toBe(20);
    expect(ir.cacheTok).toBe(80);
    expect(ir.outTok).toBe(6);
    expect(ir.reasonTok).toBe(4);
    expect(ir.thinking.map((t) => t.data)).toEqual(["ponder"]);
  });
  test("buffered Responses preserves incomplete and failed status", () => {
    for (const status of ["incomplete", "failed"]) {
      const ir = decodeResponseToIR("responses", JSON.stringify({ status, output: [], error: status === "failed" ? { code: "server_error", message: "Busy" } : null }), "m");
      expect(JSON.parse(encodeResponseFromIR("responses", ir, "m")).status).toBe(status);
    }
  });
});
describe("IR request and target regressions", () => {
  test("developer instructions remain instructions", async () => {
    const ir = await decodeToIR("openai", { model: "m", messages: [{ role: "developer", content: "Answer JSON" }, { role: "user", content: "hello" }] });
    expect(encodeIR("anthropic", ir, "m").system).toBe("Answer JSON");
    expect(encodeIR("responses", ir, "m").instructions).toBe("Answer JSON");
  });
  test("thinking budgets respect capability, output budget and forced tool choice", async () => {
    for (const max of [128, 1024, 1025, 4096]) {
      const ir = await decodeToIR("openai", { model: "m", messages: [{ role: "user", content: "hi" }], max_tokens: max, reasoning_effort: "high", temperature: 0.2 });
      const body: any = encodeIR("anthropic", ir, "claude-haiku-4-5");
      expect(body.max_tokens).toBe(max);
      if (max <= 1024) expect(body.thinking).toBeUndefined();
      else { expect(body.thinking.budget_tokens).toBeLessThan(max); expect(body.temperature).toBeUndefined(); }
      expect(encodeIR("anthropic", ir, "claude-3-haiku").thinking).toBeUndefined();
      ir.toolChoice = { mode: "required" };
      expect(encodeIR("anthropic", ir, "claude-haiku-4-5").thinking).toBeUndefined();
    }
  });
  test("chat encode emits reasoning_effort only for reasoning targets or explicit client effort (live 2026-09-26: gpt-4o-mini 400s it)", async () => {
    const base = { model: "m", system: "", warnings: [], messages: [{ role: "user" as const, blocks: [{ type: "text" as const, text: "hi" }] }], tools: [], toolChoice: { mode: "auto" as const }, params: {} };
    expect((encodeIR("openai", base, "gpt-4o-mini") as any).reasoning_effort).toBeUndefined();
    expect((encodeIR("openai", base, "gpt-5.6-luna") as any).reasoning_effort).toBe("high");
    const asked = { ...base, params: { reasoningEffort: "high" } };
    expect((encodeIR("openai", asked, "gpt-4o-mini") as any).reasoning_effort).toBe("high");
  });
  test("anthropic effort survives translation: output_config tier, budget tiers, explicit off", async () => {
    const base = { model: "hf:zai-org/GLM-5.3-Flash", max_tokens: 64000, messages: [{ role: "user", content: "hi" }] };
    // Adaptive output_config carries the exact tier (daemon sessions).
    const max = await decodeToIR("anthropic", { ...base, thinking: { type: "enabled", budget_tokens: 32768 }, output_config: { effort: "max" } });
    expect(max.params.reasoningEffort).toBe("max");
    expect((encodeIR("openai", max, "hf:zai-org/GLM-5.3-Flash") as any).reasoning_effort).toBe("max");
    expect((encodeIR("responses", max, "hf:zai-org/GLM-5.3-Flash") as any).reasoning).toEqual({ effort: "max" });
    // Manual budgets map onto tiers instead of a blanket "high".
    for (const [budget, want] of [[512, "low"], [2048, "medium"], [8192, "high"], [16384, "xhigh"], [32768, "max"]] as const) {
      const ir = await decodeToIR("anthropic", { ...base, thinking: { type: "enabled", budget_tokens: budget } });
      expect(ir.params.reasoningEffort).toBe(want);
    }
    // Explicit off: no effort hint on ANY egress and no family default.
    const off = await decodeToIR("anthropic", { ...base, thinking: { type: "disabled" } });
    expect(off.params.reasoningEffort).toBe("none");
    expect((encodeIR("openai", off, "hf:zai-org/GLM-5.3-Flash") as any).reasoning_effort).toBeUndefined();
    expect((encodeIR("responses", off, "hf:zai-org/GLM-5.3-Flash") as any).reasoning).toBeUndefined();
  });
  test("native anthropic attempts keep manual thinking and drop the gateway tier", () => {
    const dual = { model: "m", thinking: { type: "enabled", budget_tokens: 32768 }, output_config: { effort: "max" }, messages: [] };
    const out: any = normalizeAttemptBody(dual, { via: "anthropic", upstreamModel: "m" });
    expect(out.output_config).toBeUndefined();
    expect(out.thinking).toEqual({ type: "enabled", budget_tokens: 32768 });
    const offOut: any = normalizeAttemptBody({ model: "m", output_config: { effort: "none" }, messages: [] }, { via: "anthropic", upstreamModel: "m" });
    expect(offOut.output_config).toBeUndefined();
    expect(offOut.thinking).toEqual({ type: "disabled" });
    // Chat wires represent explicit off by absence, never effort:"none".
    const chat: any = normalizeAttemptBody({ model: "m", reasoning_effort: "none", messages: [] }, { via: "openai", upstreamModel: "gpt-5.6-luna" });
    expect(chat.reasoning_effort).toBeUndefined();
  });
  test("compacted tool ids cannot collide with existing ids", () => {
    const long = "a".repeat(100);
    const body: any = compactToolIds({ input: [{ type: "function_call", call_id: long }, { type: "function_call", call_id: "tc1" }, { type: "function_call_output", call_id: long }] });
    expect(body.input.map((i: any) => i.call_id)).toEqual(["tc2", "tc1", "tc2"]);
  });
  test("chat output-limit normalization never renames Anthropic max_tokens", () => {
    expect(normalizeAttemptBody({ max_tokens: 128 }, { via: "anthropic", upstreamModel: "luna", anthropic_base_url: "https://custom.test/v1" })).toEqual({ max_tokens: 128 });
  });
  test("deduplication emits the target key with the modern value", () => {
    expect(applyOutputLimitKey({ max_tokens: 1, max_completion_tokens: 2 }, "max_tokens")).toEqual({ max_tokens: 2 });
  });
  test("large snapshots spill and are removed on completion or cancellation", () => {
    const before = new Set(readdirSync(tmpdir()).filter((f) => f.startsWith("llmgw-stream-")));
    const buffer = new StreamText();
    const text = "á🙂".repeat(40000);
    try { buffer.append(text); expect(buffer.text()).toBe(text); }
    finally { buffer.dispose(); }
    for (const cancel of [false, true]) {
      const t = new IRStreamTranslator("openai", "responses", "m");
      t.feed(enc.encode(frame("", { choices: [{ delta: { content: text } }] })));
      if (!cancel) {
        const tail = t.feed(enc.encode("data: [DONE]\n\n")).map((b) => dec.decode(b)).join("");
        expect(tail).toContain(text);
      }
      t.dispose();
    }
    expect(new Set(readdirSync(tmpdir()).filter((f) => f.startsWith("llmgw-stream-")))).toEqual(before);
  }, 15_000);
  test("effort clamping maps medium cleanly to high on models without medium and preserves explicit off", async () => {
    const supported = ["low", "high", "xhigh", "max"];
    expect(clampReasoningEffort("medium", supported)).toBe("high");
    expect(clampReasoningEffort("low", supported)).toBe("low");
    expect(clampReasoningEffort("high", supported)).toBe("high");
    expect(clampReasoningEffort("xhigh", supported)).toBe("xhigh");
    expect(clampReasoningEffort("max", supported)).toBe("max");
    expect(clampReasoningEffort("minimum", supported)).toBe("low");
    expect(clampReasoningEffort("none", supported)).toBe("none");
    expect(clampReasoningEffort("high", ["off"])).toBe("none");

    const medIR = await decodeToIR("anthropic", {
      model: "deepseek-flash",
      max_tokens: 64000,
      thinking: { type: "enabled", budget_tokens: 8192 },
      output_config: { effort: "medium" },
      messages: [{ role: "user", content: "hi" }],
    });
    expect(medIR.params.reasoningEffort).toBe("medium");
    expect((encodeIR("openai", medIR, "deepseek-flash", { supportedEfforts: supported }) as any).reasoning_effort).toBe("high");
    expect((encodeIR("responses", medIR, "deepseek-flash", { supportedEfforts: supported }) as any).reasoning).toEqual({ effort: "high" });

    // Direct chat/responses passthrough normalization also clamps against supportedEfforts.
    const directChat: any = normalizeAttemptBody(
      { model: "deepseek-flash", reasoning_effort: "medium", messages: [] },
      { via: "openai", upstreamModel: "deepseek-flash", supportedEfforts: supported },
    );
    expect(directChat.reasoning_effort).toBe("high");
    const directResp: any = normalizeAttemptBody(
      { model: "deepseek-flash", reasoning: { effort: "medium" }, input: "hi" },
      { via: "responses", upstreamModel: "deepseek-flash", supportedEfforts: supported },
    );
    expect(directResp.reasoning).toEqual({ effort: "high" });

    // Explicit off stays off (never replaced by a supported tier or default).
    const offIR = await decodeToIR("anthropic", {
      model: "deepseek-flash",
      max_tokens: 1536,
      thinking: { type: "disabled" },
      messages: [{ role: "user", content: "hi" }],
    });
    expect((encodeIR("openai", offIR, "deepseek-flash", { supportedEfforts: supported }) as any).reasoning_effort).toBeUndefined();
    expect((encodeIR("openai", offIR, "deepseek-flash", { supportedEfforts: supported }) as any).chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });
    expect((encodeIR("responses", offIR, "deepseek-flash", { supportedEfforts: supported }) as any).reasoning).toBeUndefined();

    // Family-aware reasoning-off wire adaptation:
    // - OpenRouter converts chat_template_kwargs thinking/enable_thinking=false into reasoning:{enabled:false}
    // - Strict OpenAI strips chat_template_kwargs
    // - Synthetic/generic keeps chat_template_kwargs:{thinking:false,enable_thinking:false}
    const offChat = encodeIR("openai", offIR, "deepseek-flash", { supportedEfforts: supported }) as Record<string, unknown>;
    const orOff = normalizeAttemptBody(offChat, {
      via: "openai",
      openai_base_url: "https://openrouter.ai/api/v1",
      upstreamModel: "deepseek/deepseek-v4.1-flash",
    }) as any;
    expect(orOff.chat_template_kwargs).toBeUndefined();
    expect(orOff.reasoning).toEqual({ enabled: false });

    const oaiOff = normalizeAttemptBody(offChat, {
      via: "openai",
      openai_base_url: "https://api.openai.com/v1",
      upstreamModel: "gpt-5",
    }) as any;
    expect(oaiOff.chat_template_kwargs).toBeUndefined();

    const synOff = normalizeAttemptBody(offChat, {
      via: "openai",
      openai_base_url: "https://api.synthetic.new/v1",
      upstreamModel: "hf:deepseek-ai/DeepSeek-V4.1-Flash",
    }) as any;
    expect(synOff.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });

    // OpenRouter must preserve reasoning: { enabled: false } for ALL open-weight
    // thinking families (including gpt-oss and minimax) on both translated and
    // passthrough chat requests.
    for (const modelId of ["openai/gpt-oss-120b", "minimax/minimax-m2.5"]) {
      const orTranslated = normalizeAttemptBody(offChat, {
        via: "openai",
        openai_base_url: "https://openrouter.ai/api/v1",
        upstreamModel: modelId,
      }) as any;
      expect(orTranslated.chat_template_kwargs).toBeUndefined();
      expect(orTranslated.reasoning).toEqual({ enabled: false });

      const orPassthrough = normalizeAttemptBody(
        { model: modelId, messages: [{ role: "user", content: "hi" }], reasoning_effort: "none" },
        {
          via: "openai",
          openai_base_url: "https://openrouter.ai/api/v1",
          upstreamModel: modelId,
        },
      ) as any;
      expect(orPassthrough.reasoning_effort).toBeUndefined();
      expect(orPassthrough.reasoning).toEqual({ enabled: false });
    }
  });
  test("buffered chat decoder deduplicates reasoning + reasoning_content and stream parser keeps reasoning_details signature", () => {
    const dup = decodeResponseToIR(
      "openai",
      JSON.stringify({
        id: "c1",
        choices: [{
          finish_reason: "stop",
          message: {
            role: "assistant",
            content: "ok",
            reasoning: "same thought",
            reasoning_content: "same thought",
          },
        }],
        usage: { prompt_tokens: 10, completion_tokens: 5 },
      }),
      "deepseek-flash",
    );
    expect(dup.thinking).toHaveLength(1);
    expect(dup.thinking[0]?.data).toBe("same thought");

    const tStream = new IRStreamTranslator("openai", "anthropic", "deepseek-flash");
    try {
      const chunks = tStream.feed(
        enc.encode(
          frame("", {
            choices: [{
              delta: {
                reasoning: "step 1",
                reasoning_details: [{ type: "reasoning.text", text: "step 1", signature: "sig_abc" }],
              },
            }],
          }),
        ),
      );
      const wire = chunks.map((c) => (typeof c === "string" ? c : new TextDecoder().decode(c))).join("");
      expect(wire).toContain("step 1");
      expect(wire).toContain("sig_abc");
    } finally {
      tStream.dispose();
    }
  });
  test("SSE error frames preserve attached usage and set terminalErrorUsage on OpenAI and Anthropic streams", () => {
    const chatErrWire = frame("", {
      error: { type: "server_error", message: "Upstream 502" },
      usage: { prompt_tokens: 138021, prompt_tokens_details: { cached_tokens: 137216 }, completion_tokens: 0 },
    });
    const tChat = new IRStreamTranslator("openai", "anthropic", "deepseek-flash");
    try {
      tChat.feed(enc.encode(chatErrWire));
      tChat.flush();
      expect(tChat.failed).toBe(true);
      expect(tChat.terminalErrorUsage).toBe(true);
      expect(tChat.result()).toMatchObject({ inTok: 805, cacheTok: 137216, outTok: 0, reportedUsage: true });
    } finally {
      tChat.dispose();
    }

    const anthErrWire = frame("error", {
      type: "error",
      error: {
        type: "overloaded_error",
        message: "Overloaded",
        usage: { input_tokens: 805, cache_read_input_tokens: 137216, output_tokens: 0 },
      },
    });
    const tAnth = new IRStreamTranslator("anthropic", "anthropic", "claude-sonnet-4-6");
    try {
      tAnth.feed(enc.encode(anthErrWire));
      tAnth.flush();
      expect(tAnth.failed).toBe(true);
      expect(tAnth.terminalErrorUsage).toBe(true);
      expect(tAnth.result()).toMatchObject({ inTok: 805, cacheTok: 137216, outTok: 0, reportedUsage: true });
    } finally {
      tAnth.dispose();
    }
  });
  test("buffered response decoders extract nested error.usage across protocols", () => {
    const chat = decodeResponseToIR(
      "openai",
      JSON.stringify({
        error: {
          message: "upstream 502",
          usage: { prompt_tokens: 138021, prompt_tokens_details: { cached_tokens: 137216 }, completion_tokens: 0 },
        },
      }),
      "m",
    );
    expect(chat).toMatchObject({ inTok: 805, cacheTok: 137216, outTok: 0, reportedUsage: true });

    const anth = decodeResponseToIR(
      "anthropic",
      JSON.stringify({
        type: "error",
        error: {
          type: "api_error",
          message: "upstream 502",
          usage: { input_tokens: 805, cache_read_input_tokens: 137216, output_tokens: 0 },
        },
      }),
      "m",
    );
    expect(anth).toMatchObject({ inTok: 805, cacheTok: 137216, outTok: 0, reportedUsage: true });
  });
  test("chat thinking-off dialects decode to reasoningEffort:'none' and survive cross-provider failover", async () => {
    const base = { model: "qwen3-32b", messages: [{ role: "user", content: "hi" }] };
    const offBodies: Record<string, unknown>[] = [
      { ...base, chat_template_kwargs: { thinking: false } },
      { ...base, chat_template_kwargs: { enable_thinking: false } },
      { ...base, reasoning: { enabled: false } },
      { ...base, reasoning: { effort: "none" } },
      { ...base, thinking: { type: "disabled" } },
    ];
    for (const body of offBodies) {
      const ir = await decodeToIR("openai", body);
      expect(ir.params.reasoningEffort).toBe("none");

      // Failover to open-weight Chat target keeps thinking off (never resets to "high").
      const chatOut = encodeIR("openai", ir, "Qwen/Qwen3-32B") as any;
      expect(chatOut.reasoning_effort).toBeUndefined();
      expect(chatOut.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });

      // Failover to Anthropic keeps thinking disabled.
      const anthOut = encodeIR("anthropic", ir, "claude-haiku-4-5") as any;
      expect(anthOut.thinking).toEqual({ type: "disabled" });

      // Failover to Responses omits reasoning instead of defaulting to "high".
      const respOut = encodeIR("responses", ir, "deepseek-flash") as any;
      expect(respOut.reasoning).toBeUndefined();
    }

    // normalizeForTarget: generic open-weight completes missing flag when only one is set,
    // preserves extra kwargs, and stays reference-identical when already normalized.
    const onlyThinking = normalizeAttemptBody(
      { ...base, chat_template_kwargs: { thinking: false, add_generation_prompt: true } },
      { via: "openai", openai_base_url: "https://llm.hezz.it/v1", upstreamModel: "Qwen/Qwen3-32B" },
    ) as any;
    expect(onlyThinking.chat_template_kwargs).toEqual({
      thinking: false,
      enable_thinking: false,
      add_generation_prompt: true,
    });
    expect(
      normalizeAttemptBody(onlyThinking, {
        via: "openai",
        openai_base_url: "https://llm.hezz.it/v1",
        upstreamModel: "Qwen/Qwen3-32B",
      }),
    ).toBe(onlyThinking);

    const onlyEnable = normalizeAttemptBody(
      { ...base, chat_template_kwargs: { enable_thinking: false } },
      { via: "openai", openai_base_url: "https://llm.hezz.it/v1", upstreamModel: "deepseek-v3.2" },
    ) as any;
    expect(onlyEnable.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });

    const reqEffortNone = normalizeAttemptBody(
      { ...base, reasoning_effort: "none" },
      { via: "openai", openai_base_url: "https://llm.hezz.it/v1", upstreamModel: "deepseek-v3.2" },
    ) as any;
    expect(reqEffortNone.reasoning_effort).toBeUndefined();
    expect(reqEffortNone.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });

    // OpenRouter strips BOTH thinking and enable_thinking when mapping to reasoning:{enabled:false},
    // preserving unrelated chat_template_kwargs entries.
    const orBoth = normalizeAttemptBody(
      { ...base, chat_template_kwargs: { thinking: false, enable_thinking: false, add_generation_prompt: true } },
      { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: "qwen/qwen3-32b" },
    ) as any;
    expect(orBoth.chat_template_kwargs).toEqual({ add_generation_prompt: true });
    expect(orBoth.reasoning).toEqual({ enabled: false });

    const orEnableOnly = normalizeAttemptBody(
      { ...base, chat_template_kwargs: { enable_thinking: false } },
      { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: "qwen/qwen3-32b" },
    ) as any;
    expect(orEnableOnly.chat_template_kwargs).toBeUndefined();
    expect(orEnableOnly.reasoning).toEqual({ enabled: false });

    // Same-protocol Chat Completions passthrough preserves ALL Chat thinking-off dialects
    // (reasoning:{effort:"none"}, reasoning:{enabled:false}, thinking:{type:"disabled"})
    // for both OpenRouter and generic/Synthetic open-weight backends.
    for (const modelId of ["deepseek/deepseek-v4.1-flash", "openai/gpt-oss-120b", "minimax/minimax-m2.5"]) {
      const orEffortNone = normalizeAttemptBody(
        { ...base, model: modelId, reasoning: { effort: "none" } },
        { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: modelId },
      ) as any;
      expect(orEffortNone.reasoning).toEqual({ enabled: false });

      const orEffortNoneExtra = normalizeAttemptBody(
        { ...base, model: modelId, reasoning: { effort: "none", exclude: true } },
        { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: modelId },
      ) as any;
      expect(orEffortNoneExtra.reasoning).toEqual({ exclude: true, enabled: false });

      // Already-normalized { reasoning: { enabled: false } } stays reference-identical on OpenRouter.
      const alreadyOrOff = { ...base, model: modelId, reasoning: { enabled: false } };
      const orDisabled = normalizeAttemptBody(alreadyOrOff, {
        via: "openai",
        openai_base_url: "https://openrouter.ai/api/v1",
        upstreamModel: modelId,
      });
      expect(orDisabled).toBe(alreadyOrOff);

      const orThinkingDisabled = normalizeAttemptBody(
        { ...base, model: modelId, thinking: { type: "disabled" } },
        { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: modelId },
      ) as any;
      expect(orThinkingDisabled.thinking).toBeUndefined();
      expect(orThinkingDisabled.reasoning).toEqual({ enabled: false });

      const orCtkAndThinkingDisabled = normalizeAttemptBody(
        {
          ...base,
          model: modelId,
          chat_template_kwargs: { thinking: false, add_generation_prompt: true },
          thinking: { type: "disabled" },
        },
        { via: "openai", openai_base_url: "https://openrouter.ai/api/v1", upstreamModel: modelId },
      ) as any;
      expect(orCtkAndThinkingDisabled.thinking).toBeUndefined();
      expect(orCtkAndThinkingDisabled.chat_template_kwargs).toEqual({ add_generation_prompt: true });
      expect(orCtkAndThinkingDisabled.reasoning).toEqual({ enabled: false });
    }

    for (const [baseUrl, modelId] of [
      ["https://llm.hezz.it/v1", "Qwen/Qwen3-32B"],
      ["https://api.synthetic.new/v1", "hf:deepseek-ai/DeepSeek-V4.1-Flash"],
    ] as const) {
      const genEffortNone = normalizeAttemptBody(
        { ...base, model: modelId, reasoning: { effort: "none" } },
        { via: "openai", openai_base_url: baseUrl, upstreamModel: modelId },
      ) as any;
      expect(genEffortNone.reasoning).toBeUndefined();
      expect(genEffortNone.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });

      const genReasoningDisabled = normalizeAttemptBody(
        { ...base, model: modelId, reasoning: { enabled: false }, chat_template_kwargs: { add_generation_prompt: true } },
        { via: "openai", openai_base_url: baseUrl, upstreamModel: modelId },
      ) as any;
      expect(genReasoningDisabled.reasoning).toBeUndefined();
      expect(genReasoningDisabled.chat_template_kwargs).toEqual({
        add_generation_prompt: true,
        thinking: false,
        enable_thinking: false,
      });

      const genThinkingDisabled = normalizeAttemptBody(
        { ...base, model: modelId, thinking: { type: "disabled" } },
        { via: "openai", openai_base_url: baseUrl, upstreamModel: modelId },
      ) as any;
      expect(genThinkingDisabled.thinking).toBeUndefined();
      expect(genThinkingDisabled.chat_template_kwargs).toEqual({ thinking: false, enable_thinking: false });
    }

    // Active reasoning effort tiers (low/medium/high/xhigh/max) remain untouched on passthrough.
    for (const tier of ["low", "medium", "high", "xhigh", "max"] as const) {
      const orActive = { ...base, model: "deepseek/deepseek-v4.1-flash", reasoning_effort: tier };
      expect(
        normalizeAttemptBody(orActive, {
          via: "openai",
          openai_base_url: "https://openrouter.ai/api/v1",
          upstreamModel: "deepseek/deepseek-v4.1-flash",
        }),
      ).toBe(orActive);

      const genActive = { ...base, model: "Qwen/Qwen3-32B", reasoning_effort: tier };
      expect(
        normalizeAttemptBody(genActive, {
          via: "openai",
          openai_base_url: "https://llm.hezz.it/v1",
          upstreamModel: "Qwen/Qwen3-32B",
        }),
      ).toBe(genActive);
    }
  });
});
