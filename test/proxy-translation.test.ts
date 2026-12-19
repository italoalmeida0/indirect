import { describe, expect, test, beforeAll, afterAll } from "bun:test";
import { mkdtempSync } from "fs";
import { tmpdir } from "os";
import path from "path";

/**
 * In-process translation suite: the real `handleProxy` with the upstream
 * fetch stubbed as an OpenAI-only provider. No sockets — runs anywhere.
 * The stub records what the gateway sent upstream so the Anthropic→OpenAI
 * conversion is asserted on the wire.
 *
 * Hermeticity: test files share the server module registry, so the backing
 * DB depends on import order. Ids are unique per run and afterAll removes
 * every row created here (and restores the routing mode).
 */

process.env.GATEWAY_SECRET = "test-secret-that-is-long-enough-32+";
process.env.DATA_DIR = mkdtempSync(path.join(tmpdir(), "gw-px-"));

const { db } = await import("../server/db");
const { encryptSecret, sha256Hex, randomToken } = await import("../server/crypto");
const { GATEWAY_SECRET } = await import("../server/config");
const { handleProxy } = await import("../server/proxy/index");
const { flushUsage } = await import("../server/usage");
const { invalidateModelCache } = await import("../server/models");

const RUN = randomToken(6);
const UID = `u-px-${RUN}`;
const PID = `p-px-${RUN}`;
const KID = `k-px-${RUN}`;
const KEYID = `key-px-${RUN}`;
const ALIAS = `alias-px-${RUN}`;
const GW_KEY = `gw_${RUN}${"a".repeat(48 - RUN.length)}`;
const UP_KEY = "sk-upstream-test";

interface Seen {
  url: string;
  auth: string | null;
  xkey: string | null;
  version: string | null;
  body: any;
}
let seen: Seen[] = [];
let upstreamMode: "ok" | "error400" = "ok";
const STUB_REPLY = "Hello from the stub upstream.";

const realFetch = globalThis.fetch;
globalThis.fetch = (async (input: any, init: any) => {
  const url = String(input?.url ?? input);
  const raw = typeof init?.body === "string" ? init.body : "";
  const h = new Headers(init?.headers);
  seen.push({
    url,
    auth: h.get("authorization"),
    xkey: h.get("x-api-key"),
    version: h.get("anthropic-version"),
    body: raw ? JSON.parse(raw) : null,
  });
  if (upstreamMode === "error400") {
    return new Response(
      JSON.stringify({ error: { message: "bad request demo", type: "invalid_request_error" } }),
      { status: 400, headers: { "Content-Type": "application/json" } },
    );
  }
  const reqBody = raw ? JSON.parse(raw) : {};
  if (reqBody.stream) {
    const enc = (o: unknown) => `data: ${JSON.stringify(o)}\n\n`;
    const s = new ReadableStream<string>({
      start(c) {
        c.enqueue(enc({ id: "chatcmpl-stub", model: reqBody.model, choices: [{ index: 0, delta: { content: "Hello " } }] }));
        c.enqueue(enc({ id: "chatcmpl-stub", model: reqBody.model, choices: [{ index: 0, delta: { content: "from the stub upstream." } }] }));
        c.enqueue(
          enc({
            choices: [{ index: 0, delta: {}, finish_reason: "stop" }],
            usage: { prompt_tokens: 40, completion_tokens: 10 },
          }),
        );
        c.enqueue("data: [DONE]\n\n");
        c.close();
      },
    });
    return new Response(s.pipeThrough(new TextEncoderStream()), {
      headers: { "Content-Type": "text/event-stream" },
    });
  }
  return Response.json({
    id: "chatcmpl-stub",
    model: reqBody.model,
    choices: [{ index: 0, message: { role: "assistant", content: STUB_REPLY }, finish_reason: "stop" }],
    usage: { prompt_tokens: 40, completion_tokens: 10 },
  });
}) as typeof fetch;

afterAll(() => {
  globalThis.fetch = realFetch;
  flushUsage();
  db.transaction(() => {
    db.prepare("DELETE FROM usage_daily WHERE key_id = ?").run(KEYID);
    db.prepare("DELETE FROM usage_events WHERE key_id = ?").run(KEYID);
    db.prepare("DELETE FROM models WHERE id = ?").run(ALIAS);
    db.prepare("DELETE FROM providers WHERE id = ?").run(PID);
    db.prepare("DELETE FROM users WHERE id = ?").run(UID);
    db.prepare("INSERT INTO settings (key, value) VALUES ('routing_mode', 'passthrough') ON CONFLICT(key) DO UPDATE SET value='passthrough'").run();
  })();
  invalidateModelCache();
});

const now = Date.now();
let enc: string;
beforeAll(async () => {
  enc = await encryptSecret(UP_KEY, GATEWAY_SECRET);
  db.prepare("INSERT INTO users (id, email, status, created_at) VALUES (?, 'u@x.com', 'active', ?)").run(UID, now);
  db.prepare(
    "INSERT INTO providers (id, name, openai_base_url, anthropic_base_url, api_key_enc, enabled, priority, created_at) VALUES (?, 'openai-only', 'http://up.test/openai/v1', NULL, ?, 1, 100, ?)",
  ).run(PID, enc, now);
  db.prepare(
    "INSERT INTO provider_keys (id, provider_id, label, api_key_enc, priority, status, created_at, updated_at) VALUES (?, ?, 'primary', ?, 0, 'active', ?, ?)",
  ).run(KID, PID, enc, now, now);
  db.prepare(
    "INSERT INTO api_keys (id, user_id, name, prefix, hash, status, created_at) VALUES (?, ?, 't', ?, ?, 'active', ?)",
  ).run(KEYID, UID, GW_KEY.slice(0, 8), sha256Hex(GW_KEY), now);
});

function anthReq(pathname: string, body: unknown): { req: Request; url: URL } {
  const req = new Request(`http://gw${pathname}`, {
    method: "POST",
    headers: {
      "Content-Type": "application/json",
      "x-api-key": GW_KEY,
      "anthropic-version": "2023-06-01",
    },
    body: JSON.stringify(body),
  });
  return { req, url: new URL(`http://gw${pathname}`) };
}

describe("proxy Anthropic→OpenAI translation (in-process)", () => {
  test("non-stream messages translate both ways", async () => {
    seen = [];
    const { req, url } = anthReq("/v1/messages", {
      model: "fake-llm-1",
      max_tokens: 100,
      system: "You are helpful",
      messages: [{ role: "user", content: "hi translated" }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    const j = await res.json();
    expect(j.type).toBe("message");
    expect(j.role).toBe("assistant");
    expect(j.content[0]).toEqual({ type: "text", text: STUB_REPLY });
    expect(j.stop_reason).toBe("end_turn");
    expect(j.usage).toEqual({ input_tokens: 40, output_tokens: 10, cache_read_input_tokens: 0 });

    expect(seen).toHaveLength(1);
    expect(seen[0]!.url).toBe("http://up.test/openai/v1/chat/completions");
    expect(seen[0]!.auth).toBe(`Bearer ${UP_KEY}`);
    expect(seen[0]!.xkey).toBeNull();
    expect(seen[0]!.body.messages[0]).toEqual({ role: "system", content: "You are helpful" });
    expect(seen[0]!.body.messages[1]).toEqual({ role: "user", content: "hi translated" });
    expect(seen[0]!.body.stream_options).toBeUndefined();
    expect(seen[0]!.body.system).toBeUndefined();
    expect(seen[0]!.body.model).toBe("fake-llm-1");

    flushUsage();
    const row = db.query("SELECT proto, model, in_tok, out_tok, status FROM usage_events WHERE key_id = ? ORDER BY id DESC LIMIT 1").get(KEYID) as any;
    expect(row).toMatchObject({ proto: "anthropic", model: "fake-llm-1", in_tok: 40, out_tok: 10, status: 200 });
  });

  test("tool calls translate both ways", async () => {
    seen = [];
    const { req, url } = anthReq("/v1/messages", {
      model: "fake-llm-1",
      max_tokens: 100,
      messages: [{ role: "user", content: "list files" }],
      tools: [{ name: "bash", description: "run", input_schema: { type: "object" } }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    expect(seen[0]!.body.tools).toEqual([
      { type: "function", function: { name: "bash", description: "run", parameters: { type: "object" } } },
    ]);
    expect(seen[0]!.body.tool_choice).toBe("auto");
  });

  test("streams arrive as Anthropic SSE", async () => {
    seen = [];
    const { req, url } = anthReq("/v1/messages", {
      model: "fake-llm-1",
      max_tokens: 100,
      stream: true,
      messages: [{ role: "user", content: "hi stream" }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    // Incremental read (what Bun.serve does in production): Response.text()
    // hangs on pull-driven streams under bun:test, so pump manually.
    const rdr = res.body!.getReader();
    const dec = new TextDecoder();
    let text = "";
    let closed = false;
    for (let i = 0; i < 200 && !closed; i++) {
      const r: any = await Promise.race([
        rdr.read(),
        new Promise((_, rej) => setTimeout(() => rej(new Error(`stuck at read ${i}, bytes=${text.length}`)), 1500)),
      ]);
      if (r.value) text += dec.decode(r.value);
      closed = r.done;
    }
    expect(closed).toBe(true);
    for (const needle of [
      "event: message_start",
      "event: content_block_start",
      "text_delta",
      "event: message_delta",
      "event: message_stop",
      "Hello",
      "from the stub upstream.",
    ]) {
      expect(text).toContain(needle);
    }
    expect(text).not.toContain("[DONE]");
    flushUsage();
    const row = db.query("SELECT proto, out_tok, stream FROM usage_events WHERE key_id = ? ORDER BY id DESC LIMIT 1").get(KEYID) as any;
    expect(row).toMatchObject({ proto: "anthropic", out_tok: 10, stream: 1 });
  });

  test("reasoning overflow in a translated stream is not billed as output", async () => {
    // Reasoning-only truncation from an OpenAI upstream, served to an
    // Anthropic client: completion_tokens spent on thinking (content null)
    // must not consume the key's output budget.
    seen = [];
    const { req, url } = anthReq("/v1/messages", {
      model: "fake-llm-1",
      max_tokens: 8,
      stream: true,
      messages: [{ role: "user", content: "hi" }],
    });
    const { IRStreamTranslator } = await import("../server/proxy/gateway-ir");
    const tr = new IRStreamTranslator("openai", "anthropic", "fake-llm-1");
    const enc = new TextEncoder();
    const usage = { prompt_tokens: 13, completion_tokens: 48, completion_tokens_details: { reasoning_tokens: 48 } };
    for (const piece of tr.feed(enc.encode(`data: ${JSON.stringify({ choices: [{ index: 0, delta: {}, finish_reason: "length" }] })}\n\n`))) void piece;
    for (const piece of tr.feed(enc.encode(`data: ${JSON.stringify({ choices: [{ index: 0, delta: {} }], usage })}\n\n`))) void piece;
    expect(tr.result().outTok).toBe(0);
    void req;
    void url;
  });

  test("forced-prefix /anthropic/v1/messages translates too", async () => {
    const { req, url } = anthReq("/anthropic/v1/messages", {
      model: "fake-llm-1",
      max_tokens: 50,
      messages: [{ role: "user", content: "prefixed" }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    expect((await res.json()).type).toBe("message");
  });

  test("count_tokens is answered without upstream", async () => {
    seen = [];
    const { req, url } = anthReq("/v1/messages/count_tokens", {
      model: "fake-llm-1",
      messages: [{ role: "user", content: "count me please" }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    const j = await res.json();
    expect(j.input_tokens).toBeGreaterThan(0);
    expect(seen).toHaveLength(0);
  });

  test("upstream client errors keep their status in the Anthropic envelope", async () => {
    upstreamMode = "error400";
    try {
      const { req, url } = anthReq("/v1/messages", {
        model: "fake-llm-1",
        max_tokens: 10,
        messages: [{ role: "user", content: "boom" }],
      });
      const res = await handleProxy(req, url, undefined);
      expect(res.status).toBe(400);
      const j = await res.json();
      expect(j).toEqual({ type: "error", error: { type: "invalid_request_error", message: "bad request demo" } });
    } finally {
      upstreamMode = "ok";
    }
  });

  test("router mode serves a translated model under its public id", async () => {
    db.prepare("INSERT INTO settings (key, value) VALUES ('routing_mode', 'router') ON CONFLICT(key) DO UPDATE SET value='router'").run();
    db.prepare(
      "INSERT INTO models (id, provider_id, upstream_model, enabled, created_at, updated_at) VALUES (?, ?, 'fake-llm-1', 1, ?, ?)",
    ).run(ALIAS, PID, now, now);
    db.prepare(
      "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, 'fake-llm-1', 0, 1, ?)",
    ).run(ALIAS, PID, now);
    invalidateModelCache();

    const { req, url } = anthReq("/v1/messages", {
      model: ALIAS,
      max_tokens: 50,
      messages: [{ role: "user", content: "routed please" }],
    });
    const res = await handleProxy(req, url, undefined);
    expect(res.status).toBe(200);
    const j = await res.json();
    expect(j.type).toBe("message");
    expect(j.content[0].text).toContain("stub upstream");

    flushUsage();
    const row = db.query("SELECT model FROM usage_events WHERE key_id = ? ORDER BY id DESC LIMIT 1").get(KEYID) as any;
    expect(row.model).toBe(ALIAS);

    const listReq = new Request("http://gw/v1/models", {
      headers: { "x-api-key": GW_KEY, "anthropic-version": "2023-06-01" },
    });
    const list = await handleProxy(listReq, new URL("http://gw/v1/models"), undefined);
    const listed = await list.json();
    expect(listed.data.map((m: any) => m.id)).toContain(ALIAS);
  });

  test("translates Google-style tool call stream omitting [DONE] and preserves thought signature", async () => {
    const { IRStreamTranslator, decodeToIR, encodeIR } = await import("../server/proxy/gateway-ir");
    const stream = new IRStreamTranslator("openai", "anthropic", "test-model");
    const chunk1 = new TextEncoder().encode(
      'data: {"choices":[{"delta":{"role":"assistant","tool_calls":[{"extra_content":{"google":{"thought_signature":"sig123"}},"function":{"name":"run","arguments":"{\\"cmd\\":\\"ls\\"}"},"id":"call_1","type":"function"}]},"index":0}],"usage":{"prompt_tokens":50,"completion_tokens":20}}\n\n',
    );
    const chunk2 = new TextEncoder().encode(
      'data: {"choices":[{"delta":{"role":"assistant"},"finish_reason":"stop","index":0}],"usage":{"prompt_tokens":50,"completion_tokens":20}}\n\n',
    );
    const p1 = stream.feed(chunk1);
    const p2 = stream.feed(chunk2);
    // The finish is held for a possible trailing usage-only chunk (vLLM
    // stacks break out cached_tokens only there); with [DONE] omitted,
    // the EOF flush — exactly what the proxy pump does on upstream EOF —
    // emits the terminal sequence.
    const tail = stream.flush();
    expect(stream.isDone).toBe(true);

    const fullSse = [...p1, ...p2, ...tail].map((p) => new TextDecoder().decode(p)).join("");
    expect(fullSse).toContain('"type":"redacted_thinking","data":"sig123"');
    expect(fullSse).toContain('"type":"tool_use","id":"call_1","name":"run"');
    expect(fullSse).toContain('"stop_reason":"tool_use"');
    expect(fullSse).toContain('"type":"message_stop"');

    // Test multi-turn replay attaching thought signature to tool_calls
    const req = {
      model: "test-model",
      messages: [
        { role: "user", content: "hello" },
        {
          role: "assistant",
          content: [
            { type: "redacted_thinking", data: "sig123" },
            { type: "tool_use", id: "call_1", name: "run", input: { cmd: "ls" } },
          ],
        },
        {
          role: "user",
          content: [{ type: "tool_result", tool_use_id: "call_1", content: "file.txt" }],
        },
      ],
    };
    const translated = encodeIR("openai", await decodeToIR("anthropic", req as any), "test-model") as any;
    const assistantMsg = (translated.messages as any[])[1];
    expect(assistantMsg.extra_content?.google?.thought_signature).toBe("sig123");
    expect(assistantMsg.tool_calls?.[0]?.extra_content?.google?.thought_signature).toBe("sig123");
  });

  test("Anthropic thinking blocks (signed and unsigned) translate to Chat reasoning_content and preserve signatures on Anthropic egress", async () => {
    const { decodeToIR, encodeIR, decodeResponseToIR, encodeResponseFromIR, IRStreamTranslator } = await import(
      "../server/proxy/gateway-ir"
    );
    const { normalizeAttemptBody } = await import("../server/proxy/target-profile");

    // 1. Signed + unsigned Anthropic thinking -> OpenAI Chat reasoning_content (DeepSeek/vLLM)
    const anthBody = {
      model: "deepseek-flash",
      max_tokens: 4096,
      messages: [
        { role: "user", content: "inspect repo" },
        {
          role: "assistant",
          content: [
            { type: "thinking", thinking: "Step 1: read main.go", signature: "sig_abc" },
            { type: "tool_use", id: "tu_1", name: "read", input: { path: "main.go" } },
          ],
        },
        {
          role: "user",
          content: [{ type: "tool_result", tool_use_id: "tu_1", content: "package main" }],
        },
        {
          role: "assistant",
          content: [
            { type: "thinking", thinking: "Step 2: summarize cleanly" },
            { type: "text", text: "It is a Go main package." },
          ],
        },
        { role: "user", content: "thanks" },
      ],
    };

    const ir = await decodeToIR("anthropic", anthBody as any);
    const chatOut = encodeIR("openai", ir, "deepseek-flash") as any;
    expect(chatOut.messages[1].reasoning_content).toBe("Step 1: read main.go");
    expect(chatOut.messages[1].tool_calls[0].id).toBe("tu_1");
    expect(chatOut.messages[3].reasoning_content).toBe("Step 2: summarize cleanly");
    expect(chatOut.messages[3].content).toBe("It is a Go main package.");

    // 2. IR -> Anthropic preserves signature on signed thinking blocks
    const anthOut = encodeIR("anthropic", ir, "claude-sonnet-4-6") as any;
    expect(anthOut.messages[1].content[0]).toEqual({
      type: "thinking",
      thinking: "Step 1: read main.go",
      signature: "sig_abc",
    });

    // 3. Target-profile strips unsigned thinking for native Claude while keeping signed thinking verbatim
    const normalizedClaude = normalizeAttemptBody(anthOut, {
      via: "anthropic",
      upstreamModel: "claude-sonnet-4-6",
    }) as any;
    expect(normalizedClaude.messages[1].content[0]).toEqual({
      type: "thinking",
      thinking: "Step 1: read main.go",
      signature: "sig_abc",
    });
    expect(normalizedClaude.messages[3].content).toEqual([{ type: "text", text: "It is a Go main package." }]);

    // 4. Buffered Anthropic response round-trip preserves thinking signature
    const respIR = decodeResponseToIR(
      "anthropic",
      JSON.stringify({
        id: "msg_1",
        model: "claude-sonnet-4-6",
        content: [
          { type: "thinking", thinking: "ponder", signature: "sig_resp_1" },
          { type: "text", text: "done" },
        ],
        stop_reason: "end_turn",
        usage: { input_tokens: 10, output_tokens: 5 },
      }),
      "claude-sonnet-4-6",
    );
    const respReEncoded = JSON.parse(encodeResponseFromIR("anthropic", respIR, "claude-sonnet-4-6"));
    expect(respReEncoded.content[0]).toEqual({ type: "thinking", thinking: "ponder", signature: "sig_resp_1" });

    // 5. Streaming Anthropic -> Anthropic preserves interleaved thinking + signature_delta at separate indices
    const enc = new TextEncoder();
    const dec = new TextDecoder();
    const tr = new IRStreamTranslator("anthropic", "anthropic", "claude-sonnet-4-6");
    const sse =
      'event: message_start\ndata: {"type":"message_start","message":{"usage":{"input_tokens":10}}}\n\n' +
      'event: content_block_start\ndata: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"t1"}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig_1"}}\n\n' +
      'event: content_block_start\ndata: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"c1","name":"read","input":{}}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\\"path\\":\\"a\\"}"}}\n\n' +
      'event: content_block_start\ndata: {"type":"content_block_start","index":2,"content_block":{"type":"thinking","thinking":""}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":2,"delta":{"type":"thinking_delta","thinking":"t2"}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":2,"delta":{"type":"signature_delta","signature":"sig_2"}}\n\n' +
      'event: content_block_start\ndata: {"type":"content_block_start","index":3,"content_block":{"type":"text","text":""}}\n\n' +
      'event: content_block_delta\ndata: {"type":"content_block_delta","index":3,"delta":{"type":"text_delta","text":"ok"}}\n\n' +
      'event: message_delta\ndata: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":8}}\n\n' +
      'event: message_stop\ndata: {"type":"message_stop"}\n\n';
    const outEvents = [...tr.feed(enc.encode(sse)), ...tr.flush()]
      .map((b) => dec.decode(b))
      .join("")
      .split("\n")
      .filter((l) => l.startsWith("data: {"))
      .map((l) => JSON.parse(l.slice(6)));
    const sigEvents = outEvents.filter((e) => e.delta?.type === "signature_delta");
    expect(sigEvents.map((e) => ({ index: e.index, signature: e.delta.signature }))).toEqual([
      { index: 0, signature: "sig_1" },
      { index: 2, signature: "sig_2" },
    ]);
  });

  test("adaptive Claude 4.6+ keeps output_config.effort without budget_tokens and strips images from is_error tool_results", async () => {
    const { decodeToIR, encodeIR } = await import("../server/proxy/gateway-ir");
    const { normalizeAttemptBody } = await import("../server/proxy/target-profile");

    // Adaptive Claude 4.6 normalizes dual-encoded enabled+budget_tokens to adaptive while keeping output_config.effort
    const adaptiveNorm = normalizeAttemptBody(
      {
        model: "claude-opus-4-6",
        thinking: { type: "enabled", budget_tokens: 16384 },
        output_config: { effort: "high" },
        messages: [],
      },
      { via: "anthropic", upstreamModel: "claude-opus-4-6" },
    ) as any;
    expect(adaptiveNorm.thinking).toEqual({ type: "adaptive" });
    expect(adaptiveNorm.output_config).toEqual({ effort: "high" });

    // Adaptive Claude 4.7 also converts budget-less type:"enabled" to type:"adaptive"
    const adaptive47 = normalizeAttemptBody(
      {
        model: "claude-opus-4-7",
        thinking: { type: "enabled" },
        output_config: { effort: "high" },
        messages: [],
      },
      { via: "anthropic", upstreamModel: "claude-opus-4-7" },
    ) as any;
    expect(adaptive47.thinking).toEqual({ type: "adaptive" });
    expect(adaptive47.output_config).toEqual({ effort: "high" });

    // Clean adaptive form without budget_tokens survives unchanged on any Anthropic target
    const cleanAdaptive = normalizeAttemptBody(
      {
        model: "custom-model",
        thinking: { type: "adaptive" },
        output_config: { effort: "high" },
        messages: [],
      },
      { via: "anthropic", upstreamModel: "custom-model" },
    ) as any;
    expect(cleanAdaptive.thinking).toEqual({ type: "adaptive" });
    expect(cleanAdaptive.output_config).toEqual({ effort: "high" });

    // Chat -> Anthropic targeting Claude 4.6 emits clean adaptive effort without budget_tokens
    const ir = await decodeToIR("openai", {
      model: "claude-sonnet-4-6",
      max_tokens: 8192,
      reasoning_effort: "high",
      messages: [{ role: "user", content: "solve" }],
    });
    const anth46 = encodeIR("anthropic", ir, "claude-sonnet-4-6") as any;
    expect(anth46.thinking).toEqual({ type: "adaptive" });
    expect(anth46.output_config).toEqual({ effort: "high" });

    // is_error tool_result strips images on Anthropic egress
    const errIR = await decodeToIR("anthropic", {
      model: "claude-sonnet-4-6",
      max_tokens: 1024,
      messages: [
        { role: "user", content: "check" },
        { role: "assistant", content: [{ type: "tool_use", id: "tu_e", name: "read", input: {} }] },
        {
          role: "user",
          content: [
            {
              type: "tool_result",
              tool_use_id: "tu_e",
              is_error: true,
              content: [
                { type: "text", text: "decode failed" },
                { type: "image", source: { type: "base64", media_type: "image/png", data: "AQID" } },
              ],
            },
          ],
        },
      ],
    });
    const encodedErr = encodeIR("anthropic", errIR, "claude-sonnet-4-6") as any;
    const tr = encodedErr.messages[2].content[0];
    expect(tr.is_error).toBe(true);
    expect(JSON.stringify(tr)).not.toContain('"type":"image"');
    expect(tr.content).toContain("decode failed");
    expect(tr.content).toContain("[image omitted from error tool_result]");
  });
});

