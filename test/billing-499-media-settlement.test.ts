import { afterAll, beforeAll, expect, test } from "bun:test";
import { Database } from "bun:sqlite";
import path from "node:path";
import { createUser, login, request, startGateway, waitUntil } from "./gateway-enterprise-fixture";

/**
 * Black-box regression tests for P0 Bug #2 (status=499 client-abort phantom
 * overcharge & containsMedia full-context over-reservation):
 *
 * 1. Countable image blocks reserve a realistic per-image upper bound (with
 *    inline base64 image bytes excluded from textBytes) instead of blindly
 *    reserving the entire model context_length (524,288 tokens = $0.316+).
 *    Non-image media (PDF documents, etc.) and stateful previous_response_id
 *    requests still conservatively reserve the full registered context.
 * 2. Truly unlimited accounts/keys (!hasFiniteBudgetNow at admission AND
 *    settlement) settle observed/estimated usage (or $0 if aborted before
 *    upstream responded) on status=499 client aborts, reconciling
 *    billing_reservations with usage_events.
 * 3. Finite-budget accounts/keys (including limits attached mid-flight) retain
 *    full conservative protection on status=499 client aborts (734e9290).
 */

let gateway: Awaited<ReturnType<typeof startGateway>>;
let upstream: ReturnType<typeof Bun.serve>;
let sql: Database;
let admin: Awaited<ReturnType<typeof login>>;
let user: Awaited<ReturnType<typeof createUser>>;

let holdHeaderEntered = false;
let releaseHeaderHold: (() => void) | undefined;
let streamEntered = false;
let bufferedBodyEntered = false;
let releaseBufferedBody: (() => void) | undefined;

/** Build a realistic ~320 KB base64 PNG (valid PNG signature + 1280x720 IHDR)
 *  so bodyBytes is >320 KB AND btdby4 counts real image dimensions. */
function makeScreenshotBase64(rawBytes = 240_000): string {
  const buf = new Uint8Array(rawBytes);
  // PNG signature
  buf.set([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a], 0);
  // IHDR chunk: length=13, type="IHDR", width=1280, height=720, depth=8, color=2
  const dv = new DataView(buf.buffer);
  dv.setUint32(8, 13);
  buf.set([0x49, 0x48, 0x44, 0x52], 12);
  dv.setUint32(16, 1280);
  dv.setUint32(20, 720);
  buf.set([8, 2, 0, 0, 0], 24);
  return Buffer.from(buf).toString("base64");
}

const SCREENSHOT_B64 = makeScreenshotBase64();
const SCREENSHOT_DATA_URL = `data:image/png;base64,${SCREENSHOT_B64}`;

// Pricing modeled on deepseek-flash with cache write pricing ($0.60/1M):
//   input: $0.28/1M (280 picos/tok)
//   cache read: $0.028/1M (28 picos/tok)
//   cache write: $0.60/1M (600 picos/tok -> maxInputRate at admission!)
//   output: $0.42/1M (420 picos/tok)
// Full 524,288-token context reservation at maxInputRate would be:
//   524,288 * 600 + 4,096 * 420 = 316,293,120 nanos (~$0.3163) per call!
const FULL_CONTEXT_INPUT_NANOS = 524_288 * 600; // 314,572,800 nanos

beforeAll(async () => {
  upstream = Bun.serve({
    port: 0,
    hostname: "127.0.0.1",
    async fetch(req) {
      const pathname = new URL(req.url).pathname;
      if (req.method === "GET") return Response.json({ data: [] });
      const body = (await req.json()) as any;
      const extractText = (val: unknown): string => {
        if (typeof val === "string") return val;
        if (Array.isArray(val)) return val.map(extractText).join(" ");
        if (val && typeof val === "object") {
          const r = val as Record<string, unknown>;
          return [r.text, r.content].map(extractText).join(" ");
        }
        return "";
      };
      const combined = extractText(body.messages ?? body.input ?? "");
      const modeMatch = combined.match(/mode:([a-z0-9-]+)/);
      const mode = body.test_mode || (modeMatch ? modeMatch[1] : "");

      // Mode 1: hang BEFORE sending HTTP headers (client aborts during fetch())
      if (mode === "hang-before-headers") {
        holdHeaderEntered = true;
        await new Promise<void>((resolve) => {
          releaseHeaderHold = resolve;
          req.signal.addEventListener("abort", () => resolve(), { once: true });
        });
        return Response.json({
          id: "late",
          model: body.model,
          choices: [{ index: 0, message: { role: "assistant", content: "late" }, finish_reason: "stop" }],
          usage: { prompt_tokens: 10, completion_tokens: 5 },
        });
      }

      // Mode 2: OpenAI Chat SSE stream emitting reasoning_content (exact Run-1 vision_digest 499 shape!)
      if (mode === "chat-reasoning-hang") {
        const chunk = `data: ${JSON.stringify({
          id: "chat_vd",
          object: "chat.completion.chunk",
          model: body.model,
          choices: [{ index: 0, delta: { reasoning_content: "Inspecting the screenshot UI layout and visible text carefully..." } }],
        })}\n\n`;
        return new Response(
          new ReadableStream({
            start(controller) {
              streamEntered = true;
              controller.enqueue(new TextEncoder().encode(chunk));
            },
          }),
          { headers: { "Content-Type": "text/event-stream" } },
        );
      }

      // Mode 3: Anthropic SSE stream emitting message_start with input_tokens=2174, then hanging
      if (mode === "anth-start-hang") {
        const start = `event: message_start\ndata: ${JSON.stringify({
          type: "message_start",
          message: {
            id: "msg_vd",
            type: "message",
            role: "assistant",
            model: body.model,
            usage: { input_tokens: 2174, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, output_tokens: 0 },
          },
        })}\n\n`;
        return new Response(
          new ReadableStream({
            start(controller) {
              streamEntered = true;
              controller.enqueue(new TextEncoder().encode(start));
            },
          }),
          { headers: { "Content-Type": "text/event-stream" } },
        );
      }

      // Mode 4: Buffered 200 OK that sends headers + partial body then stalls
      if (mode === "buffered-body-hang") {
        return new Response(
          new ReadableStream({
            start(controller) {
              bufferedBodyEntered = true;
              controller.enqueue(new TextEncoder().encode('{"id":"partial",'));
              releaseBufferedBody = () => {
                try { controller.close(); } catch {}
              };
            },
          }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }

      // Default 200 OK
      if (pathname.endsWith("/messages")) {
        return Response.json({
          id: "msg_ok",
          type: "message",
          role: "assistant",
          model: body.model,
          content: [{ type: "text", text: "ok" }],
          stop_reason: "end_turn",
          usage: { input_tokens: 2174, output_tokens: 50 },
        });
      }
      if (pathname.endsWith("/responses")) {
        return Response.json({
          id: "resp_ok",
          model: body.model,
          status: "completed",
          output: [{ type: "message", role: "assistant", content: [{ type: "output_text", text: "ok" }] }],
          usage: { input_tokens: 2174, output_tokens: 50 },
        });
      }
      return Response.json({
        id: "chat_ok",
        model: body.model,
        choices: [{ index: 0, message: { role: "assistant", content: "ok" }, finish_reason: "stop" }],
        usage: { prompt_tokens: 2174, completion_tokens: 50 },
      });
    },
  });

  gateway = await startGateway();
  admin = await login(gateway.base, "admin@enterprise.test");
  user = await createUser(gateway.base, admin.accessToken, "billing-499@enterprise.test");

  const mkProvider = async (name: string, urls: Record<string, string>) => {
    const res = await request(gateway.base, "/api/admin/providers", {
      token: admin.accessToken,
      body: { name, apiKey: "test-key", ...urls },
    });
    expect(res.response.status, res.text).toBe(200);
    return res.data.provider.id as string;
  };

  const pChat = await mkProvider("p499-chat", { openaiBaseUrl: `http://127.0.0.1:${upstream.port}/chat/v1` });
  const pAll = await mkProvider("p499-all", {
    openaiBaseUrl: `http://127.0.0.1:${upstream.port}/all/v1`,
    anthropicBaseUrl: `http://127.0.0.1:${upstream.port}/all/v1`,
    responsesBaseUrl: `http://127.0.0.1:${upstream.port}/all/v1`,
  });

  const pricing = {
    prompt: 0.00000028,
    input_cache_reads: 0.000000028,
    input_cache_writes: 0.0000006,
    completion: 0.00000042,
  };
  const mkModel = async (id: string, providerId: string) => {
    const res = await request(gateway.base, "/api/admin/models", {
      token: admin.accessToken,
      body: {
        id,
        contextLength: 524288,
        maxOutputLength: 65536,
        pricing,
        targets: [{ providerId, upstreamModel: id }],
      },
    });
    expect(res.response.status, res.text).toBe(200);
  };

  await mkModel("vision-chat-translated", pChat);
  await mkModel("vision-native", pAll);

  expect(
    (await request(gateway.base, "/api/admin/settings", { token: admin.accessToken, method: "PATCH", body: { routingMode: "router" } })).response.status,
  ).toBe(200);
  sql = new Database(path.join(gateway.dir, "gateway.db"));
  sql.exec("PRAGMA busy_timeout = 5000");
}, 60_000);

afterAll(async () => {
  releaseHeaderHold?.();
  releaseBufferedBody?.();
  sql?.close();
  upstream?.stop(true);
  if (gateway) await gateway.stop();
});

async function makeKey(body: Record<string, unknown> = {}) {
  const made = await request(gateway.base, "/api/keys", {
    token: user.accessToken,
    body: { name: `k499-${crypto.randomUUID()}`, ...body },
  });
  expect(made.response.status, made.text).toBe(200);
  return { token: made.data.token as string, id: made.data.key.id as string };
}

async function post(token: string, route: string, body: unknown, signal?: AbortSignal) {
  const res = await fetch(gateway.base + route, {
    method: "POST",
    headers: { Authorization: `Bearer ${token}`, "Content-Type": "application/json" },
    body: JSON.stringify(body),
    signal,
  });
  return { status: res.status, text: await res.text(), headers: res.headers };
}

function lastHold(keyId: string) {
  return sql
    .query<any, [string]>(
      "SELECT id,state,amount_nanos,uncertain_nanos,cost_in_nanos,cost_cache_nanos,cost_out_nanos FROM billing_reservations WHERE key_id=? ORDER BY rowid DESC LIMIT 1",
    )
    .get(keyId);
}

function keyCounter(keyId: string) {
  return sql
    .query<any, [string]>("SELECT spent_nanos,reserved_nanos FROM billing_periods WHERE scope='key' AND kind='lifetime' AND owner_id=?")
    .get(keyId);
}

async function lastUsageEvent(keyId: string) {
  await waitUntil(() => !!sql.query("SELECT 1 FROM usage_events WHERE key_id=?").get(keyId), "usage event not flushed", 10_000);
  return sql
    .query<any, [string]>(
      "SELECT status,in_tok,cache_tok,out_tok,estimated,cost_in_nanos,cost_cache_nanos,cost_out_nanos FROM usage_events WHERE key_id=? ORDER BY id DESC LIMIT 1",
    )
    .get(keyId);
}

const anthropicImageBody = (text: string, count = 1, extra: Record<string, unknown> = {}) => ({
  model: "vision-native",
  max_tokens: 4096,
  messages: [
    {
      role: "user",
      content: [
        { type: "text", text },
        ...Array.from({ length: count }, () => ({
          type: "image",
          source: { type: "base64", media_type: "image/png", data: SCREENSHOT_B64 },
        })),
      ],
    },
  ],
  ...extra,
});

const chatImageBody = (text: string, extra: Record<string, unknown> = {}) => ({
  model: "vision-native",
  max_tokens: 4096,
  messages: [
    {
      role: "user",
      content: [
        { type: "text", text },
        { type: "image_url", image_url: { url: SCREENSHOT_DATA_URL } },
      ],
    },
  ],
  ...extra,
});

const responsesImageBody = (text: string, extra: Record<string, unknown> = {}) => ({
  model: "vision-native",
  max_output_tokens: 4096,
  input: [
    {
      role: "user",
      content: [
        { type: "input_text", text },
        { type: "input_image", image_url: SCREENSHOT_DATA_URL },
      ],
    },
  ],
  ...extra,
});

test("1-image requests reserve a realistic bounded hold instead of 524,288 context tokens, while non-image media and previous_response_id keep full context bound", async () => {
  const key = await makeKey();

  // 1. Single ~320KB base64 screenshot across all 3 protocols must NOT reserve 524,288 tokens (~$0.316).
  //    Expected bound: (~textBytes < 1k + 4,352 framing + 16,384 image) * 600 + 4,096 * 420 ~= 14.5M nanos (~$0.0145).
  const oneImgHolds: number[] = [];
  for (const [route, body] of [
    ["/anthropic/v1/messages", anthropicImageBody("Transcribe this screenshot")],
    ["/v1/chat/completions", chatImageBody("Transcribe this screenshot")],
    ["/v1/responses", responsesImageBody("Transcribe this screenshot")],
  ] as const) {
    const res = await post(key.token, route, body);
    expect(res.status, `${route}: ${res.text}`).toBe(200);
    const hold = lastHold(key.id);
    expect(hold.state).toBe("settled");
    // Must be realistic (~$0.014-$0.016), nowhere near full context (~$0.316).
    expect(hold.amount_nanos).toBeGreaterThan(10_000_000);
    expect(hold.amount_nanos).toBeLessThan(25_000_000);
    expect(hold.amount_nanos).toBeLessThan(FULL_CONTEXT_INPUT_NANOS / 10);
    oneImgHolds.push(hold.amount_nanos);
  }

  // 2. 2-image request scales linearly by ~16,384 * 600 (~9.83M nanos) over 1-image request.
  const twoRes = await post(key.token, "/anthropic/v1/messages", anthropicImageBody("Compare both", 2));
  expect(twoRes.status, twoRes.text).toBe(200);
  const twoHold = lastHold(key.id);
  const delta = twoHold.amount_nanos - oneImgHolds[0]!;
  expect(delta).toBeGreaterThan(9_000_000);
  expect(delta).toBeLessThan(11_000_000);

  // 3. Non-image media (PDF document) MUST fall back to full model.context_length (524,288 tokens).
  const pdfRes = await post(key.token, "/anthropic/v1/messages", {
    model: "vision-native",
    max_tokens: 4096,
    messages: [
      {
        role: "user",
        content: [
          { type: "text", text: "Summarize PDF" },
          { type: "document", source: { type: "base64", media_type: "application/pdf", data: "JVBERi0xLjQ=" } },
        ],
      },
    ],
  });
  expect(pdfRes.status, pdfRes.text).toBe(200);
  expect(lastHold(key.id).amount_nanos).toBeGreaterThanOrEqual(FULL_CONTEXT_INPUT_NANOS);

  // 4. Stateful Responses previous_response_id MUST fall back to full model.context_length.
  const statefulRes = await post(key.token, "/v1/responses", {
    model: "vision-native",
    max_output_tokens: 4096,
    previous_response_id: "resp_prev_123",
    input: "Continue",
  });
  expect(statefulRes.status, statefulRes.text).toBe(200);
  expect(lastHold(key.id).amount_nanos).toBeGreaterThanOrEqual(FULL_CONTEXT_INPUT_NANOS);

  // 5. Non-image MIME disguised inside an image block (or data:application/pdf) MUST fall back to full context.
  for (const sneaky of [
    {
      route: "/anthropic/v1/messages",
      body: {
        model: "vision-native",
        max_tokens: 4096,
        messages: [
          {
            role: "user",
            content: [{ type: "image", source: { type: "base64", media_type: "application/pdf", data: "JVBERi0xLjQ=" } }],
          },
        ],
      },
    },
    {
      route: "/v1/chat/completions",
      body: {
        model: "vision-native",
        max_tokens: 4096,
        messages: [
          {
            role: "user",
            content: [{ type: "image_url", image_url: { url: "data:application/pdf;base64,JVBERi0xLjQ=" } }],
          },
        ],
      },
    },
  ]) {
    const res = await post(key.token, sneaky.route, sneaky.body);
    expect(res.status, res.text).toBe(200);
    expect(lastHold(key.id).amount_nanos).toBeGreaterThanOrEqual(FULL_CONTEXT_INPUT_NANOS);
  }

  // 6. Huge text payload alongside a tiny image MUST still reserve the text bytes (no text smuggling!).
  const hugeTextRes = await post(key.token, "/anthropic/v1/messages", {
    model: "vision-native",
    max_tokens: 4096,
    messages: [
      {
        role: "user",
        content: [
          { type: "text", text: "x".repeat(200_000) },
          { type: "image", source: { type: "base64", media_type: "image/png", data: "AAAA" } },
        ],
      },
    ],
  });
  expect(hugeTextRes.status, hugeTextRes.text).toBe(200);
  // At least 200,000 text bytes + 16,384 image tokens at 600 nanos/tok => >= 129,830,400 nanos.
  expect(lastHold(key.id).amount_nanos).toBeGreaterThan(129_000_000);

  // 7. Finite key with $0.05 cap admits a 1-image request (~$0.015 hold) but still blocks a PDF ($0.316 hold).
  const tightKey = await makeKey({ totalLimitUsd: 0.05 });
  expect((await post(tightKey.token, "/anthropic/v1/messages", anthropicImageBody("Transcribe"))).status).toBe(200);
  expect(
    (
      await post(tightKey.token, "/anthropic/v1/messages", {
        model: "vision-native",
        max_tokens: 4096,
        messages: [
          {
            role: "user",
            content: [{ type: "document", source: { type: "base64", media_type: "application/pdf", data: "JVBERi0xLjQ=" } }],
          },
        ],
      })
    ).status,
  ).toBe(429);
}, 30_000);

test("unlimited account/key settles observed/estimated usage on status=499 client aborts and reconciles billing_reservations with usage_events", async () => {
  // Case A: Exact Run-1 #397 vision_digest repro — Anthropic client -> translated OpenAI Chat upstream
  // streaming reasoning_content for a 1-image base64 request, client aborts mid-stream (499).
  {
    const key = await makeKey();
    streamEntered = false;
    const res = await fetch(gateway.base + "/anthropic/v1/messages", {
      method: "POST",
      headers: { Authorization: `Bearer ${key.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(
        anthropicImageBody("mode:chat-reasoning-hang", 1, {
          model: "vision-chat-translated",
          stream: true,
        }),
      ),
    });
    expect(res.status).toBe(200);
    const reader = res.body!.getReader();
    await waitUntil(() => streamEntered, "upstream stream did not start");
    await reader.read();
    await reader.cancel();

    await waitUntil(() => lastHold(key.id)?.state === "settled", "aborted stream hold did not settle");
    const hold = lastHold(key.id);
    const ev = await lastUsageEvent(key.id);

    expect(ev.status).toBe(499);
    expect(ev.in_tok).toBeGreaterThan(500);
    expect(ev.in_tok).toBeLessThan(8_000);
    // Exact reconciliation: billing_reservations cost matches usage_events cost and token pricing ($0.28/1M = 280 nanos/tok).
    const expectedInNanos = ev.in_tok * 280;
    expect(hold.cost_in_nanos).toBe(expectedInNanos);
    expect(hold.cost_cache_nanos).toBe(0);
    expect(hold.cost_out_nanos).toBe(0);
    expect(ev.cost_in_nanos).toBe(expectedInNanos);
    expect(ev.cost_cache_nanos).toBe(0);
    expect(ev.cost_out_nanos).toBe(0);
    // Vastly below both the old $0.316 phantom charge AND the bounded ~$0.015 hold!
    expect(hold.cost_in_nanos).toBeLessThan(hold.amount_nanos / 5);
    expect(keyCounter(key.id)).toEqual({ spent_nanos: expectedInNanos, reserved_nanos: 0 });
  }

  // Case B: Native Anthropic SSE stream reporting message_start input_tokens=2174, client aborts mid-stream (499).
  {
    const key = await makeKey();
    streamEntered = false;
    const res = await fetch(gateway.base + "/anthropic/v1/messages", {
      method: "POST",
      headers: { Authorization: `Bearer ${key.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(anthropicImageBody("mode:anth-start-hang", 1, { stream: true })),
    });
    expect(res.status).toBe(200);
    const reader = res.body!.getReader();
    await waitUntil(() => streamEntered, "anthropic stream did not start");
    await reader.read();
    await reader.cancel();

    await waitUntil(() => lastHold(key.id)?.state === "settled", "aborted anthropic stream hold did not settle");
    const hold = lastHold(key.id);
    const ev = await lastUsageEvent(key.id);
    const expectedNanos = 2174 * 280; // 608,720 nanos ($0.00060872)
    expect(hold).toMatchObject({
      state: "settled",
      cost_in_nanos: expectedNanos,
      cost_cache_nanos: 0,
      cost_out_nanos: 0,
    });
    expect(ev).toMatchObject({
      status: 499,
      in_tok: 2174,
      cache_tok: 0,
      out_tok: 0,
      cost_in_nanos: expectedNanos,
      cost_cache_nanos: 0,
      cost_out_nanos: 0,
    });
    expect(keyCounter(key.id)).toEqual({ spent_nanos: expectedNanos, reserved_nanos: 0 });
  }

  // Case C: Client aborts BEFORE upstream sends headers (499 during fetch) -> settles $0 on unlimited key.
  {
    const key = await makeKey();
    holdHeaderEntered = false;
    const ac = new AbortController();
    const pending = post(key.token, "/anthropic/v1/messages", anthropicImageBody("mode:hang-before-headers"), ac.signal).catch(() => null);
    await waitUntil(() => holdHeaderEntered, "upstream did not receive request");
    ac.abort();
    await pending;
    releaseHeaderHold?.();
    releaseHeaderHold = undefined;

    await waitUntil(() => lastHold(key.id)?.state === "settled", "pre-header abort hold did not settle");
    const hold = lastHold(key.id);
    const ev = await lastUsageEvent(key.id);
    expect(hold).toMatchObject({ state: "settled", cost_in_nanos: 0, cost_cache_nanos: 0, cost_out_nanos: 0 });
    expect(ev).toMatchObject({ status: 499, in_tok: 0, cache_tok: 0, out_tok: 0, cost_in_nanos: 0 });
    expect(keyCounter(key.id)).toEqual({ spent_nanos: 0, reserved_nanos: 0 });
  }

  // Case D: Client aborts while reading a buffered 200 OK body -> settles $0 on unlimited key.
  {
    const key = await makeKey();
    bufferedBodyEntered = false;
    const ac = new AbortController();
    const pending = post(key.token, "/v1/chat/completions", chatImageBody("mode:buffered-body-hang"), ac.signal).catch(() => null);
    await waitUntil(() => bufferedBodyEntered, "buffered upstream did not start");
    ac.abort();
    await pending;
    releaseBufferedBody?.();
    releaseBufferedBody = undefined;

    await waitUntil(() => lastHold(key.id)?.state === "settled", "buffered abort hold did not settle");
    const hold = lastHold(key.id);
    const ev = await lastUsageEvent(key.id);
    expect(hold).toMatchObject({ state: "settled", cost_in_nanos: 0, cost_cache_nanos: 0, cost_out_nanos: 0 });
    expect(ev).toMatchObject({ status: 499, in_tok: 0, cache_tok: 0, out_tok: 0, cost_in_nanos: 0 });
    expect(keyCounter(key.id)).toEqual({ spent_nanos: 0, reserved_nanos: 0 });
  }
}, 45_000);

test("finite-budget keys (including caps added mid-flight) retain full conservative protection on status=499 client aborts", async () => {
  // Case A: Finite key aborts mid-stream on 1-image SSE stream -> MUST charge full conservative bound (734e9290).
  {
    const key = await makeKey({ totalLimitUsd: 1 });
    streamEntered = false;
    const res = await fetch(gateway.base + "/anthropic/v1/messages", {
      method: "POST",
      headers: { Authorization: `Bearer ${key.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(
        anthropicImageBody("mode:chat-reasoning-hang", 1, {
          model: "vision-chat-translated",
          stream: true,
        }),
      ),
    });
    expect(res.status).toBe(200);
    const reader = res.body!.getReader();
    await waitUntil(() => streamEntered, "finite upstream stream did not start");
    await reader.read();
    await reader.cancel();

    await waitUntil(() => lastHold(key.id)?.state === "settled", "finite aborted stream hold did not settle");
    const hold = lastHold(key.id);
    expect(hold.state).toBe("settled");
    // Bound is realistically sized (~$0.015, NOT $0.316), AND fully forfeited on finite key abort!
    expect(hold.amount_nanos).toBeLessThan(25_000_000);
    expect(hold.cost_in_nanos).toBe(hold.amount_nanos);
    expect(hold.cost_cache_nanos).toBe(0);
    expect(hold.cost_out_nanos).toBe(0);
    expect(keyCounter(key.id)).toEqual({ spent_nanos: hold.amount_nanos, reserved_nanos: 0 });
    const audited = sql
      .query<any, [string]>("SELECT action FROM audit_log WHERE action='billing.reservation.cancelled_without_usage' AND target=?")
      .get(hold.id);
    expect(audited).not.toBeNull();
  }

  // Case B: Finite key aborts BEFORE upstream responds (499 during fetch) -> MUST charge full conservative bound.
  {
    const key = await makeKey({ totalLimitUsd: 1 });
    holdHeaderEntered = false;
    const ac = new AbortController();
    const pending = post(key.token, "/anthropic/v1/messages", anthropicImageBody("mode:hang-before-headers"), ac.signal).catch(() => null);
    await waitUntil(() => holdHeaderEntered, "finite pre-header upstream did not receive request");
    ac.abort();
    await pending;
    releaseHeaderHold?.();
    releaseHeaderHold = undefined;

    await waitUntil(() => lastHold(key.id)?.state === "settled", "finite pre-header abort did not settle");
    const hold = lastHold(key.id);
    expect(hold.cost_in_nanos).toBe(hold.amount_nanos);
    expect(keyCounter(key.id)).toEqual({ spent_nanos: hold.amount_nanos, reserved_nanos: 0 });
  }

  // Case C: Key starts unlimited at admission, finite cap is attached mid-flight before client aborts -> MUST charge conservative bound!
  {
    const key = await makeKey();
    streamEntered = false;
    const res = await fetch(gateway.base + "/anthropic/v1/messages", {
      method: "POST",
      headers: { Authorization: `Bearer ${key.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(anthropicImageBody("mode:anth-start-hang", 1, { stream: true })),
    });
    expect(res.status).toBe(200);
    const reader = res.body!.getReader();
    await waitUntil(() => streamEntered, "mid-flight stream did not start");
    await reader.read();

    // Attach a finite cap mid-flight before the client cancels.
    const patched = await request(gateway.base, `/api/keys/${key.id}`, {
      token: user.accessToken,
      method: "PATCH",
      body: { totalLimitUsd: 1 },
    });
    expect(patched.response.status, patched.text).toBe(200);

    await reader.cancel();
    await waitUntil(() => lastHold(key.id)?.state === "settled", "mid-flight finite abort did not settle");
    const hold = lastHold(key.id);
    expect(hold.cost_in_nanos).toBe(hold.amount_nanos);
    expect(keyCounter(key.id)).toEqual({ spent_nanos: hold.amount_nanos, reserved_nanos: 0 });
  }

  // Case D: Unlimited key under a FINITE account plan aborts mid-stream (499) -> MUST charge conservative bound!
  {
    const planRes = await request(gateway.base, "/api/admin/plans", {
      token: admin.accessToken,
      body: { name: "Finite499Plan", monthlyUsd: 10 },
    });
    expect(planRes.response.status, planRes.text).toBe(200);
    const planId = planRes.data.plans.find((p: any) => p.name === "Finite499Plan").id as string;
    const planUser = await createUser(gateway.base, admin.accessToken, "billing-499-plan@enterprise.test");
    expect(
      (await request(gateway.base, `/api/admin/users/${planUser.user.id}/billing`, {
        token: admin.accessToken,
        method: "PATCH",
        body: { planId },
      })).response.status,
    ).toBe(200);
    const made = await request(gateway.base, "/api/keys", {
      token: planUser.accessToken,
      body: { name: `k499-plan-${crypto.randomUUID()}` },
    });
    expect(made.response.status, made.text).toBe(200);
    const planKey = { token: made.data.token as string, id: made.data.key.id as string };

    streamEntered = false;
    const res = await fetch(gateway.base + "/anthropic/v1/messages", {
      method: "POST",
      headers: { Authorization: `Bearer ${planKey.token}`, "Content-Type": "application/json" },
      body: JSON.stringify(anthropicImageBody("mode:anth-start-hang", 1, { stream: true })),
    });
    expect(res.status).toBe(200);
    const reader = res.body!.getReader();
    await waitUntil(() => streamEntered, "plan stream did not start");
    await reader.read();
    await reader.cancel();

    await waitUntil(() => lastHold(planKey.id)?.state === "settled", "plan aborted stream did not settle");
    const hold = lastHold(planKey.id);
    expect(hold.cost_in_nanos).toBe(hold.amount_nanos);
    expect(hold.amount_nanos).toBeLessThan(25_000_000);
    expect(keyCounter(planKey.id)).toEqual({ spent_nanos: hold.amount_nanos, reserved_nanos: 0 });
  }
}, 45_000);
