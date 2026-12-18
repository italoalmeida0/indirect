import { afterAll, beforeAll, expect, test } from "bun:test";
import { Database } from "bun:sqlite";
import path from "node:path";
import { createUser, login, request, startGateway, waitUntil } from "./gateway-enterprise-fixture";

/**
 * Black-box regression tests for:
 * 1. Upstream HTTP 502 / 5xx & interrupted SSE stream billing settlement (Option B):
 *    - Truly unlimited accounts/keys settle actual observed token cost (or $0 if zero
 *      tokens were consumed) on upstream 5xx / interrupted streams instead of charging
 *      a phantom conservative max_tokens hold (reproducing live gateway.db id=436).
 *    - Finite-budget keys/accounts retain full conservative protection on unmetered
 *      502s and interrupted streams without terminal error usage (734e9290 defense).
 *    - Authoritative usage on OpenAI/Anthropic SSE error frames and nested error.usage
 *      / non-JSON-header JSON 502 bodies settles exact actual cost on ALL keys.
 * 2. End-to-end gateway effort clamping for models advertising ["low","high","xhigh","max"]
 *    (mapping "medium" cleanly to "high", preserving explicit off).
 */

let gateway: Awaited<ReturnType<typeof startGateway>>;
let upstream: ReturnType<typeof Bun.serve>;
let sql: Database;
let admin: Awaited<ReturnType<typeof login>>;
let user: Awaited<ReturnType<typeof createUser>>;
let hits: Array<{ path: string; body: any }> = [];

beforeAll(async () => {
  upstream = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(req) {
      const pathname = new URL(req.url).pathname;
      if (req.method === "GET") return Response.json({ data: [] });
      const body = (await req.json()) as any;
      hits.push({ path: pathname, body });
      const rawContent = body.messages?.[0]?.content;
      const firstText = typeof rawContent === "string"
        ? rawContent
        : Array.isArray(rawContent)
          ? rawContent.map((p: any) => p?.text ?? "").join("")
          : "";
      const mode = body.test_mode || (firstText.startsWith("mode:") ? firstText.slice(5) : "");

      // Mode 1: interrupted SSE stream after reporting prompt + cached usage (exact id=436 shape)
      if (mode === "sse-interrupted-with-usage") {
        if (pathname.endsWith("/messages")) {
          const start = `event: message_start\ndata: ${JSON.stringify({
            type: "message_start",
            message: {
              id: "msg_436",
              type: "message",
              role: "assistant",
              model: body.model,
              usage: { input_tokens: 805, cache_read_input_tokens: 137216, cache_creation_input_tokens: 0, output_tokens: 0 },
            },
          })}\n\n`;
          // Abrupt EOF before message_delta / message_stop -> gateway finalizes as status 502
          return new Response(start, { headers: { "Content-Type": "text/event-stream" } });
        }
        const chatChunk = `data: ${JSON.stringify({
          id: "chat_436",
          object: "chat.completion.chunk",
          choices: [{ index: 0, delta: { reasoning_content: "checking" } }],
          usage: {
            prompt_tokens: 138021,
            prompt_tokens_details: { cached_tokens: 137216 },
            completion_tokens: 0,
          },
        })}\n\n`;
        return new Response(chatChunk, { headers: { "Content-Type": "text/event-stream" } });
      }

      // Mode 2: SSE error frame carrying authoritative usage (OpenAI Chat & Anthropic)
      if (mode === "sse-error-with-usage") {
        if (pathname.endsWith("/messages")) {
          const frame = `event: error\ndata: ${JSON.stringify({
            type: "error",
            error: { type: "api_error", message: "upstream overloaded" },
            usage: { input_tokens: 805, cache_read_input_tokens: 137216, output_tokens: 0 },
          })}\n\n`;
          return new Response(frame, { headers: { "Content-Type": "text/event-stream" } });
        }
        const frame = `data: ${JSON.stringify({
          error: { type: "server_error", message: "upstream 502 in stream" },
          usage: {
            prompt_tokens: 138021,
            prompt_tokens_details: { cached_tokens: 137216 },
            completion_tokens: 0,
          },
        })}\n\n`;
        return new Response(frame, { headers: { "Content-Type": "text/event-stream" } });
      }

      // Mode 3: HTTP 502 with zero usage
      if (mode === "http-502-zero") {
        return Response.json({ error: { message: "Bad Gateway", type: "server_error" } }, { status: 502 });
      }

      // Mode 4: HTTP 502 with nested error.usage + text/plain content-type
      if (mode === "http-502-nested-usage-plain") {
        return new Response(
          JSON.stringify({
            error: {
              message: "Upstream gateway error",
              type: "server_error",
              usage: {
                prompt_tokens: 138021,
                prompt_tokens_details: { cached_tokens: 137216 },
                completion_tokens: 0,
              },
            },
          }),
          { status: 502, headers: { "Content-Type": "text/plain" } },
        );
      }

      // Mode 5: Failover attempt 1 = 502 zero usage, attempt 2 = 200 OK
      if (mode === "failover-502-then-ok") {
        if (pathname.startsWith("/p1/")) {
          return Response.json({ error: { message: "Bad Gateway", type: "server_error" } }, { status: 502 });
        }
        return Response.json({
          id: "chat_ok",
          model: body.model,
          choices: [{ index: 0, message: { role: "assistant", content: "ok" }, finish_reason: "stop" }],
          usage: { prompt_tokens: 1000, prompt_tokens_details: { cached_tokens: 500 }, completion_tokens: 100 },
        });
      }

      // Default 200 OK
      return Response.json({
        id: "chat_ok",
        model: body.model,
        choices: [{ index: 0, message: { role: "assistant", content: "ok" }, finish_reason: "stop" }],
        usage: { prompt_tokens: 100, completion_tokens: 20 },
      });
    },
  });

  gateway = await startGateway();
  admin = await login(gateway.base, "admin@enterprise.test");
  user = await createUser(gateway.base, admin.accessToken, "billing-502@enterprise.test");

  const mkProvider = async (name: string, urls: Record<string, string>) => {
    const res = await request(gateway.base, "/api/admin/providers", {
      token: admin.accessToken,
      body: { name, apiKey: "test-key", ...urls },
    });
    expect(res.response.status, res.text).toBe(200);
    return res.data.provider.id as string;
  };

  const p1 = await mkProvider("p502-1", {
    openaiBaseUrl: `http://127.0.0.1:${upstream.port}/p1/v1`,
    anthropicBaseUrl: `http://127.0.0.1:${upstream.port}/p1/v1`,
  });
  const p2 = await mkProvider("p502-2", {
    openaiBaseUrl: `http://127.0.0.1:${upstream.port}/p2/v1`,
  });
  const pChatOnly = await mkProvider("p502-chat", {
    openaiBaseUrl: `http://127.0.0.1:${upstream.port}/chat/v1`,
  });

  // Pricing modeled on deepseek-flash: $0.28/1M input, $0.028/1M cache read, $0.42/1M output.
  // With max_tokens=64000 and contextLength=524288, conservative reservation is huge (~$0.03-$0.17+),
  // while actual usage of in=805, cache=137216, out=0 is:
  //   input: ceil(805 * 280 / 1000) = 225,400 nanos ($0.0002254)
  //   cache: ceil(137216 * 28 / 1000) = 3,842,048 nanos ($0.003842048)
  //   output: 0 nanos
  //   total = 4,067,448 nanos ($0.004067448)
  const pricing = {
    prompt: 0.00000028,
    input_cache_reads: 0.000000028,
    completion: 0.00000042,
  };
  const mkModel = async (id: string, targets: string[], reasoningEfforts?: string[]) => {
    const res = await request(gateway.base, "/api/admin/models", {
      token: admin.accessToken,
      body: {
        id,
        contextLength: 524288,
        maxOutputLength: 65536,
        pricing,
        ...(reasoningEfforts ? { reasoningEfforts } : {}),
        targets: targets.map((providerId) => ({ providerId, upstreamModel: id })),
      },
    });
    expect(res.response.status, res.text).toBe(200);
  };

  await mkModel("deepseek-flash", [pChatOnly], ["low", "high", "xhigh", "max"]);
  await mkModel("deepseek-anth", [p1]);
  await mkModel("deepseek-failover", [p1, p2]);

  expect(
    (await request(gateway.base, "/api/admin/settings", { token: admin.accessToken, method: "PATCH", body: { routingMode: "router" } })).response.status,
  ).toBe(200);
  sql = new Database(path.join(gateway.dir, "gateway.db"));
  sql.exec("PRAGMA busy_timeout = 5000");
}, 60_000);

afterAll(async () => {
  sql?.close();
  upstream?.stop(true);
  if (gateway) await gateway.stop();
});

async function makeKey(body: Record<string, unknown> = {}) {
  const made = await request(gateway.base, "/api/keys", {
    token: user.accessToken,
    body: { name: `k502-${crypto.randomUUID()}`, ...body },
  });
  expect(made.response.status, made.text).toBe(200);
  return { token: made.data.token as string, id: made.data.key.id as string };
}

async function post(token: string, route: string, body: unknown) {
  const res = await fetch(gateway.base + route, {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  return { status: res.status, text: await res.text(), headers: res.headers };
}

function lastHold(keyId: string) {
  return sql
    .query<any, [string]>(
      "SELECT state,amount_nanos,uncertain_nanos,cost_in_nanos,cost_cache_nanos,cost_out_nanos FROM billing_reservations WHERE key_id=? ORDER BY rowid DESC LIMIT 1",
    )
    .get(keyId);
}

function keyCounter(keyId: string) {
  return sql
    .query<any, [string]>("SELECT spent_nanos,reserved_nanos FROM billing_periods WHERE scope='key' AND kind='lifetime' AND owner_id=?")
    .get(keyId);
}

// Expected exact cost for in=805, cache=137216, out=0 at $0.28/1M in, $0.028/1M cache:
const EXPECTED_IN_NANOS = 225_400; // 805 * 280
const EXPECTED_CACHE_NANOS = 3_842_048; // 137216 * 28
const EXPECTED_TOTAL_NANOS = EXPECTED_IN_NANOS + EXPECTED_CACHE_NANOS; // 4,067,448

test("unlimited account settles exact actual cost on upstream-interrupted SSE stream (id=436 repro)", async () => {
  for (const [route, model] of [
    ["/anthropic/v1/messages", "deepseek-flash"],
    ["/anthropic/v1/messages", "deepseek-anth"],
  ] as const) {
    const key = await makeKey();
    const res = await post(key.token, route, {
      model,
      max_tokens: 64000,
      stream: true,
      messages: [{ role: "user", content: "mode:sse-interrupted-with-usage" }],
    });
    expect(res.status).toBe(200);
    expect(res.text).toContain("Upstream stream ended before its terminal event");

    const hold = lastHold(key.id);
    expect(hold.state).toBe("settled");
    // Conservative reservation was far larger than actual cost (64k max_tokens bound).
    expect(hold.amount_nanos).toBeGreaterThan(EXPECTED_TOTAL_NANOS * 5);
    expect(hold.cost_in_nanos).toBe(EXPECTED_IN_NANOS);
    expect(hold.cost_cache_nanos).toBe(EXPECTED_CACHE_NANOS);
    expect(hold.cost_out_nanos).toBe(0);
    expect(keyCounter(key.id)).toEqual({ spent_nanos: EXPECTED_TOTAL_NANOS, reserved_nanos: 0 });

    await waitUntil(() => !!sql.query("SELECT 1 FROM usage_events WHERE key_id=?").get(key.id), "usage event not flushed", 10_000);
    const ev = sql
      .query<any, [string]>("SELECT status,in_tok,cache_tok,out_tok,cost_in_nanos,cost_cache_nanos,cost_out_nanos FROM usage_events WHERE key_id=? ORDER BY id DESC LIMIT 1")
      .get(key.id);
    expect(ev).toEqual({
      status: 502,
      in_tok: 805,
      cache_tok: 137216,
      out_tok: 0,
      cost_in_nanos: EXPECTED_IN_NANOS,
      cost_cache_nanos: EXPECTED_CACHE_NANOS,
      cost_out_nanos: 0,
    });
  }
}, 30_000);

test("unlimited account releases $0 on zero-usage HTTP 502 and charges only winning attempt on failover", async () => {
  const zeroKey = await makeKey();
  const res = await post(zeroKey.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 64000,
    messages: [{ role: "user", content: "mode:http-502-zero" }],
  });
  expect(res.status).toBe(502);
  const hold = lastHold(zeroKey.id);
  expect(hold.state).toBe("settled");
  expect(hold.amount_nanos).toBeGreaterThan(20_000_000);
  expect(hold.cost_in_nanos).toBe(0);
  expect(hold.cost_cache_nanos).toBe(0);
  expect(hold.cost_out_nanos).toBe(0);
  expect(keyCounter(zeroKey.id)).toEqual({ spent_nanos: 0, reserved_nanos: 0 });

  // Failover: attempt 1 gets 502 (zero usage), attempt 2 succeeds 200 OK (in=500, cache=500, out=100).
  const failoverKey = await makeKey();
  const ok = await post(failoverKey.token, "/v1/chat/completions", {
    model: "deepseek-failover",
    max_tokens: 64000,
    messages: [{ role: "user", content: "mode:failover-502-then-ok" }],
  });
  expect(ok.status).toBe(200);
  const fHold = lastHold(failoverKey.id);
  // in: 500 * 280 = 140,000; cache: 500 * 28 = 14,000; out: 100 * 420 = 42,000 -> total 196,000
  expect(fHold).toMatchObject({
    state: "settled",
    cost_in_nanos: 140_000,
    cost_cache_nanos: 14_000,
    cost_out_nanos: 42_000,
  });
  expect(keyCounter(failoverKey.id)).toEqual({ spent_nanos: 196_000, reserved_nanos: 0 });
}, 30_000);

test("finite-budget keys settle exact cost on SSE error-frame usage and nested error.usage, while preserving conservative hold on unmetered 502", async () => {
  // 1. Finite key + OpenAI Chat SSE error frame carrying usage (translated to Anthropic client)
  const sseChatKey = await makeKey({ totalLimitUsd: 5 });
  const r1 = await post(sseChatKey.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 64000,
    stream: true,
    messages: [{ role: "user", content: "mode:sse-error-with-usage" }],
  });
  expect(r1.status).toBe(200);
  expect(r1.text).toContain("upstream 502 in stream");
  expect(lastHold(sseChatKey.id)).toMatchObject({
    state: "settled",
    cost_in_nanos: EXPECTED_IN_NANOS,
    cost_cache_nanos: EXPECTED_CACHE_NANOS,
    cost_out_nanos: 0,
  });
  expect(keyCounter(sseChatKey.id)).toEqual({ spent_nanos: EXPECTED_TOTAL_NANOS, reserved_nanos: 0 });

  // 2. Finite key + native Anthropic SSE error frame carrying usage
  const sseAnthKey = await makeKey({ totalLimitUsd: 5 });
  const r2 = await post(sseAnthKey.token, "/anthropic/v1/messages", {
    model: "deepseek-anth",
    max_tokens: 64000,
    stream: true,
    messages: [{ role: "user", content: "mode:sse-error-with-usage" }],
  });
  expect(r2.status).toBe(200);
  expect(r2.text).toContain("upstream overloaded");
  expect(lastHold(sseAnthKey.id)).toMatchObject({
    state: "settled",
    cost_in_nanos: EXPECTED_IN_NANOS,
    cost_cache_nanos: EXPECTED_CACHE_NANOS,
    cost_out_nanos: 0,
  });

  // 3. Finite key + HTTP 502 with nested error.usage & text/plain content-type
  const nestedKey = await makeKey({ totalLimitUsd: 5 });
  const r3 = await post(nestedKey.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 64000,
    messages: [{ role: "user", content: "mode:http-502-nested-usage-plain" }],
  });
  expect(r3.status).toBe(502);
  expect(lastHold(nestedKey.id)).toMatchObject({
    state: "settled",
    uncertain_nanos: 0,
    cost_in_nanos: EXPECTED_IN_NANOS,
    cost_cache_nanos: EXPECTED_CACHE_NANOS,
    cost_out_nanos: 0,
  });

  // 4. Finite key + unmetered zero-usage HTTP 502 MUST still settle conservatively (734e9290 defense)
  const finiteUnmeteredKey = await makeKey({ totalLimitUsd: 5 });
  const r4 = await post(finiteUnmeteredKey.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 64000,
    messages: [{ role: "user", content: "mode:http-502-zero" }],
  });
  expect(r4.status).toBe(502);
  const fHold = lastHold(finiteUnmeteredKey.id);
  expect(fHold.state).toBe("settled");
  expect(fHold.cost_in_nanos).toBe(fHold.amount_nanos);
  expect(fHold.amount_nanos).toBeGreaterThan(20_000_000);
}, 30_000);

test("gateway clamps effort=medium cleanly to high on models advertising [low,high,xhigh,max] and preserves explicit off", async () => {
  const key = await makeKey();

  // Anthropic translated -> OpenAI Chat with output_config.effort = "medium"
  hits = [];
  const r1 = await post(key.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 4096,
    thinking: { type: "enabled", budget_tokens: 8192 },
    output_config: { effort: "medium" },
    messages: [{ role: "user", content: "hi" }],
  });
  expect(r1.status).toBe(200);
  expect(hits).toHaveLength(1);
  expect(hits[0]!.body.reasoning_effort).toBe("high");

  // Direct OpenAI Chat with reasoning_effort = "medium"
  hits = [];
  const r2 = await post(key.token, "/v1/chat/completions", {
    model: "deepseek-flash",
    max_tokens: 4096,
    reasoning_effort: "medium",
    messages: [{ role: "user", content: "hi" }],
  });
  expect(r2.status).toBe(200);
  expect(hits).toHaveLength(1);
  expect(hits[0]!.body.reasoning_effort).toBe("high");

  // Anthropic vision_digest style thinking:{type:"disabled"} -> omits reasoning_effort
  hits = [];
  const r3 = await post(key.token, "/anthropic/v1/messages", {
    model: "deepseek-flash",
    max_tokens: 1536,
    thinking: { type: "disabled" },
    messages: [{ role: "user", content: "describe" }],
  });
  expect(r3.status).toBe(200);
  expect(hits).toHaveLength(1);
  expect(hits[0]!.body.reasoning_effort).toBeUndefined();
  expect(hits[0]!.body.max_tokens).toBe(1536);
}, 30_000);
