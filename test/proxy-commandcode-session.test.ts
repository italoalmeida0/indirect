import { describe, expect, test, beforeAll, afterAll, beforeEach } from "bun:test";
import { mkdtempSync } from "fs";
import { tmpdir } from "os";
import path from "path";

process.env.GATEWAY_SECRET = "test-secret-that-is-long-enough-32+";
process.env.DATA_DIR = mkdtempSync(path.join(tmpdir(), "gw-cc-sess-"));

const { db } = await import("../server/db");
const { encryptSecret, sha256Hex, randomToken } = await import("../server/crypto");
const { GATEWAY_SECRET } = await import("../server/config");
const { handleProxy } = await import("../server/proxy/index");
const { flushUsage } = await import("../server/usage");
const { invalidateModelCache } = await import("../server/models");
const { stickyClearAll } = await import("../server/failover");
const {
  COMMAND_CODE_SESSION_HEADER,
  extractResponsesIdFromJson,
  extractResponsesIdFromSseChunk,
  isCommandCodeProvider,
  isSessionIdRequiredError,
  rememberCommandCodeProvider,
  rememberResponsesChainSession,
  resetSessionIdStateForTests,
  resolveConversationSessionId,
  sanitizeCommandCodeSessionId,
} = await import("../server/proxy/session-id");

const RUN = randomToken(6);
const UID_A = `u-cc-a-${RUN}`;
const UID_B = `u-cc-b-${RUN}`;
const KEYID_A = `key-cc-a-${RUN}`;
const KEYID_B = `key-cc-b-${RUN}`;
const GW_KEY_A = `gw_${RUN}a${"b".repeat(47 - RUN.length)}`;
const GW_KEY_B = `gw_${RUN}b${"c".repeat(47 - RUN.length)}`;
const UP_KEY = "sk-upstream-cc";
const now = Date.now();
const enc = await encryptSecret(UP_KEY, GATEWAY_SECRET);

interface CapturedCall {
  url: string;
  host: string;
  method: string;
  ccSession: string | null;
  xSession: string | null;
}

let realFetch: typeof fetch;
const calls: CapturedCall[] = [];
const handlers = new Map<string, (url: string, init: RequestInit) => Response | Promise<Response>>();

const stubbedFetch = (async (input: any, init: any = {}) => {
  const url = String(input);
  const host = new URL(url).hostname;
  const h = new Headers(init.headers);
  calls.push({
    url,
    host,
    method: init.method ?? "GET",
    ccSession: h.get("commandcode-session-id"),
    xSession: h.get("x-session-id"),
  });
  const handler = handlers.get(host);
  if (!handler) throw new Error(`unexpected upstream call: ${url}`);
  return await handler(url, init as RequestInit);
}) as typeof fetch;

const enc8 = new TextEncoder();

function strictCommandCodeHandler(proto: "openai" | "anthropic" | "responses" = "openai", responseId = "resp_cc_1") {
  return (_url: string, init: RequestInit) => {
    const h = new Headers(init.headers);
    const sid = h.get("commandcode-session-id");
    if (!sid || !/^[\x21-\x7E]{1,256}$/.test(sid)) {
      return Response.json(
        { error: { message: "CommandCode-Session-Id header is required", type: "invalid_request_error", code: "session_id_required" } },
        { status: 400 },
      );
    }
    const body = init.body ? JSON.parse(String(init.body)) : {};
    if (proto === "responses") {
      if (body.stream === true) {
        const sse =
          `event: response.created\ndata: ${JSON.stringify({ type: "response.created", response: { id: responseId, status: "in_progress" } })}\n\n` +
          `event: response.completed\ndata: ${JSON.stringify({ type: "response.completed", response: { id: responseId, status: "completed", output: [{ type: "message", role: "assistant", content: [{ type: "output_text", text: "ok" }] }], usage: { input_tokens: 10, output_tokens: 2 } } })}\n\n`;
        return new Response(
          new ReadableStream<Uint8Array>({
            start(c) {
              c.enqueue(enc8.encode(sse));
              c.close();
            },
          }),
          { status: 200, headers: { "content-type": "text/event-stream" } },
        );
      }
      return Response.json({
        id: responseId,
        object: "response",
        status: "completed",
        model: body.model ?? "fake-cc",
        output: [{ type: "message", role: "assistant", content: [{ type: "output_text", text: "ok" }] }],
        usage: { input_tokens: 10, output_tokens: 2 },
      });
    }
    if (proto === "anthropic") {
      return Response.json({
        id: "msg_cc_1",
        type: "message",
        role: "assistant",
        model: body.model ?? "fake-cc",
        content: [{ type: "text", text: "ok" }],
        stop_reason: "end_turn",
        usage: { input_tokens: 10, output_tokens: 2 },
      });
    }
    return Response.json({
      id: "chatcmpl-cc-1",
      object: "chat.completion",
      created: 0,
      model: body.model ?? "fake-cc",
      choices: [{ index: 0, message: { role: "assistant", content: "ok" }, finish_reason: "stop" }],
      usage: { prompt_tokens: 10, completion_tokens: 2 },
    });
  };
}

let prevRoutingMode: string | null = null;
const seededProviders: string[] = [];
const seededModels: string[] = [];

function seedProviderModel(opts: {
  suffix: string;
  providerName: string;
  openaiBase?: string | null;
  anthropicBase?: string | null;
  responsesBase?: string | null;
}) {
  const pid = `p-cc-${RUN}-${opts.suffix}`;
  const model = `m-cc-${RUN}-${opts.suffix}`;
  const host = `${pid}.up.test`;
  const openaiUrl = opts.openaiBase === undefined ? `http://${host}/provider/v1` : opts.openaiBase?.replace("{host}", host) ?? null;
  const anthropicUrl = opts.anthropicBase === undefined ? null : opts.anthropicBase?.replace("{host}", host) ?? null;
  const responsesUrl = opts.responsesBase === undefined ? null : opts.responsesBase?.replace("{host}", host) ?? null;

  db.transaction(() => {
    db.prepare(
      "INSERT INTO providers (id, name, openai_base_url, anthropic_base_url, responses_base_url, api_key_enc, enabled, priority, created_at) VALUES (?, ?, ?, ?, ?, ?, 1, 10, ?)",
    ).run(pid, opts.providerName, openaiUrl, anthropicUrl, responsesUrl, enc, now);
    db.prepare(
      "INSERT INTO provider_keys (id, provider_id, label, api_key_enc, priority, status, created_at, updated_at) VALUES (?, ?, 'primary', ?, 0, 'active', ?, ?)",
    ).run(`k-${pid}`, pid, enc, now, now);
    db.prepare(
      "INSERT INTO models (id, provider_id, upstream_model, enabled, created_at, updated_at) VALUES (?, ?, 'cc-upstream-model', 1, ?, ?)",
    ).run(model, pid, now, now);
    db.prepare(
      "INSERT INTO model_targets (model_id, provider_id, upstream_model, priority, enabled, created_at) VALUES (?, ?, 'cc-upstream-model', 0, 1, ?)",
    ).run(model, pid, now);
  })();

  seededProviders.push(pid);
  seededModels.push(model);
  invalidateModelCache();
  return { pid, model, host };
}

const FAKE_SERVER = { requestIP: () => ({ address: "127.0.0.1" }) };

async function callProxy(
  pathname: string,
  body: Record<string, unknown>,
  extraHeaders: Record<string, string> = {},
  gwKey = GW_KEY_A,
) {
  const url = new URL(`http://gw.test${pathname}`);
  const isAnthropic = pathname.includes("/messages");
  const headers: Record<string, string> = {
    "content-type": "application/json",
    ...(isAnthropic ? { "x-api-key": gwKey, "anthropic-version": "2023-06-01" } : { authorization: `Bearer ${gwKey}` }),
    ...extraHeaders,
  };
  const req = new Request(url.toString(), { method: "POST", headers, body: JSON.stringify(body) });
  return await handleProxy(req, url, FAKE_SERVER);
}

beforeAll(() => {
  realFetch = globalThis.fetch;
  globalThis.fetch = stubbedFetch;
  prevRoutingMode = db.prepare<{ value: string }, []>("SELECT value FROM settings WHERE key = 'routing_mode'").get()?.value ?? null;
  db.prepare("INSERT INTO users (id, email, status, created_at) VALUES (?, ?, 'active', ?)").run(UID_A, `a-${RUN}@t.test`, now);
  db.prepare("INSERT INTO users (id, email, status, created_at) VALUES (?, ?, 'active', ?)").run(UID_B, `b-${RUN}@t.test`, now);
  db.prepare("INSERT INTO api_keys (id, user_id, name, prefix, hash, status, created_at) VALUES (?, ?, 'k-a', ?, ?, 'active', ?)").run(
    KEYID_A, UID_A, GW_KEY_A.slice(0, 8), sha256Hex(GW_KEY_A), now,
  );
  db.prepare("INSERT INTO api_keys (id, user_id, name, prefix, hash, status, created_at) VALUES (?, ?, 'k-b', ?, ?, 'active', ?)").run(
    KEYID_B, UID_B, GW_KEY_B.slice(0, 8), sha256Hex(GW_KEY_B), now,
  );
  db.prepare(
    "INSERT INTO settings (key, value) VALUES ('routing_mode', 'router') ON CONFLICT(key) DO UPDATE SET value='router'",
  ).run();
  invalidateModelCache();
});

afterAll(() => {
  flushUsage();
  globalThis.fetch = realFetch;
  resetSessionIdStateForTests();
  stickyClearAll();
  db.transaction(() => {
    db.prepare("DELETE FROM usage_events WHERE key_id IN (?, ?)").run(KEYID_A, KEYID_B);
    db.prepare("DELETE FROM usage_daily WHERE key_id IN (?, ?)").run(KEYID_A, KEYID_B);
    for (const m of seededModels) {
      db.prepare("DELETE FROM model_targets WHERE model_id = ?").run(m);
      db.prepare("DELETE FROM models WHERE id = ?").run(m);
    }
    for (const p of seededProviders) {
      db.prepare("DELETE FROM provider_keys WHERE provider_id = ?").run(p);
      db.prepare("DELETE FROM providers WHERE id = ?").run(p);
    }
    db.prepare("DELETE FROM api_keys WHERE id IN (?, ?)").run(KEYID_A, KEYID_B);
    db.prepare("DELETE FROM users WHERE id IN (?, ?)").run(UID_A, UID_B);
    const restoreMode = prevRoutingMode ?? "passthrough";
    db.prepare(
      "INSERT INTO settings (key, value) VALUES ('routing_mode', ?) ON CONFLICT(key) DO UPDATE SET value=excluded.value",
    ).run(restoreMode);
  })();
  invalidateModelCache();
});

beforeEach(() => {
  calls.length = 0;
  handlers.clear();
  resetSessionIdStateForTests();
  stickyClearAll();
});

describe("CommandCode-Session-Id unit helpers", () => {
  test("sanitizes printable ASCII <= 256 verbatim and hashes over-long/non-ASCII deterministically", () => {
    expect(sanitizeCommandCodeSessionId("  sess_123-abc  ")).toBe("sess_123-abc");
    expect(sanitizeCommandCodeSessionId("   ")).toBeNull();
    expect(sanitizeCommandCodeSessionId(null)).toBeNull();

    const longVal = "a".repeat(260);
    const h1 = sanitizeCommandCodeSessionId(longVal);
    const h2 = sanitizeCommandCodeSessionId(longVal);
    expect(h1).toBe(h2);
    expect(h1!.startsWith("ind-sid-")).toBe(true);
    expect(h1!.length).toBeLessThanOrEqual(256);

    const nonAscii = "conversa café";
    const h3 = sanitizeCommandCodeSessionId(nonAscii);
    expect(h3).toMatch(/^[\x21-\x7E]{1,256}$/);
  });

  test("detects Command Code targets by host, /provider/v1, /inference/v1, name, or learned provider id", () => {
    expect(isCommandCodeProvider({ baseUrl: "https://api.commandcode.ai/provider/v1" })).toBe(true);
    expect(isCommandCodeProvider({ baseUrl: "https://api.commandcode.ai/inference/v1" })).toBe(true);
    expect(isCommandCodeProvider({ baseUrl: "https://proxy.example.com/provider/v1" })).toBe(true);
    expect(isCommandCodeProvider({ baseUrl: "https://proxy.example.com/inference/v1/" })).toBe(true);
    expect(isCommandCodeProvider({ baseUrl: "https://custom.example.com/v1", providerName: "Command Code GOAT" })).toBe(true);
    expect(isCommandCodeProvider({ baseUrl: "https://api.openai.com/v1", providerName: "OpenAI" })).toBe(false);
    expect(isCommandCodeProvider({ baseUrl: "https://api.anthropic.com/v1", providerName: "Anthropic" })).toBe(false);

    expect(isCommandCodeProvider({ baseUrl: "https://custom.example.com/v1", providerName: "Custom", providerId: "p-custom-1" })).toBe(false);
    rememberCommandCodeProvider("p-custom-1");
    expect(isCommandCodeProvider({ baseUrl: "https://custom.example.com/v1", providerName: "Custom", providerId: "p-custom-1" })).toBe(true);
  });

  test("classifies HTTP 400 session_id_required errors accurately", () => {
    expect(isSessionIdRequiredError(400, '{"error":{"code":"session_id_required"}}')).toBe(true);
    expect(isSessionIdRequiredError(400, "Missing CommandCode-Session-Id header")).toBe(true);
    expect(isSessionIdRequiredError(400, '{"error":{"code":"invalid_model"}}')).toBe(false);
    expect(isSessionIdRequiredError(500, "session_id_required")).toBe(false);
  });

  test("extracts session ids in priority order: headers > body session fields > responses chain > prefix fingerprint", () => {
    const reqHeader = new Request("http://gw.test/v1/chat/completions", {
      method: "POST",
      headers: { "x-session-id": "sess_from_header", "session_id": "codex_lower_prio" },
    });
    expect(resolveConversationSessionId({ req: reqHeader, bodyJson: { prompt_cache_key: "pck_1" }, proto: "openai", tenantScope: "u1" })).toBe("sess_from_header");

    const reqExplicitCc = new Request("http://gw.test/v1/chat/completions", {
      method: "POST",
      headers: { [COMMAND_CODE_SESSION_HEADER]: "cc_explicit", "x-session-id": "sess_lower" },
    });
    expect(resolveConversationSessionId({ req: reqExplicitCc, bodyJson: null, proto: "openai", tenantScope: "u1" })).toBe("cc_explicit");

    const reqClaude = new Request("http://gw.test/v1/messages", { method: "POST" });
    expect(
      resolveConversationSessionId({
        req: reqClaude,
        bodyJson: { metadata: { user_id: "user_abcdef_account__session_11111111-2222-3333-4444-555555555555" } },
        proto: "anthropic",
        tenantScope: "u1",
      }),
    ).toBe("11111111-2222-3333-4444-555555555555");

    expect(
      resolveConversationSessionId({
        req: reqClaude,
        bodyJson: { metadata: { user_id: JSON.stringify({ device_id: "d1", session_id: "claude-json-sid" }) } },
        proto: "anthropic",
        tenantScope: "u1",
      }),
    ).toBe("claude-json-sid");

    // Plain static user_id does NOT collapse two different conversations into one session id.
    const conv1 = resolveConversationSessionId({
      req: reqClaude,
      bodyJson: { metadata: { user_id: "alice" }, messages: [{ role: "user", content: "First topic" }] },
      proto: "anthropic",
      tenantScope: "u1",
    });
    const conv2 = resolveConversationSessionId({
      req: reqClaude,
      bodyJson: { metadata: { user_id: "alice" }, messages: [{ role: "user", content: "Second topic" }] },
      proto: "anthropic",
      tenantScope: "u1",
    });
    expect(conv1).not.toBe("alice");
    expect(conv1).not.toBe(conv2);
  });

  test("conversation prefix fingerprint stays stable across turns even when Anthropic dynamic system[1] changes", () => {
    const req = new Request("http://gw.test/v1/messages", { method: "POST" });
    const turn1 = resolveConversationSessionId({
      req,
      bodyJson: {
        system: [
          { type: "text", text: "Immutable static system prompt" },
          { type: "text", text: "Current time: 12:00:01" },
        ],
        messages: [{ role: "user", content: "Build a chess clock" }],
      },
      proto: "anthropic",
      tenantScope: "user-1",
    });
    const turn2 = resolveConversationSessionId({
      req,
      bodyJson: {
        system: [
          { type: "text", text: "Immutable static system prompt" },
          { type: "text", text: "Current time: 12:05:44" },
        ],
        messages: [
          { role: "user", content: "Build a chess clock" },
          { role: "assistant", content: "Here is your clock." },
          { role: "user", content: "Add Fischer increment." },
        ],
      },
      proto: "anthropic",
      tenantScope: "user-1",
    });
    const otherUser = resolveConversationSessionId({
      req,
      bodyJson: {
        system: [{ type: "text", text: "Immutable static system prompt" }],
        messages: [{ role: "user", content: "Build a chess clock" }],
      },
      proto: "anthropic",
      tenantScope: "user-2",
    });
    expect(turn1).toBe(turn2);
    expect(turn1.startsWith("ind-conv-")).toBe(true);
    expect(turn1).not.toBe(otherUser);
  });

  test("extracts Responses ids from JSON and SSE head chunks and resolves previous_response_id chain", () => {
    expect(extractResponsesIdFromJson(JSON.stringify({ id: "resp_abc" }))).toBe("resp_abc");
    expect(extractResponsesIdFromSseChunk('event: response.created\ndata: {"type":"response.created","response":{"id":"resp_sse_9"}}\n\n')).toBe("resp_sse_9");

    rememberResponsesChainSession("u1", "resp_sse_9", "ind-conv-chain");
    const req = new Request("http://gw.test/v1/responses", { method: "POST" });
    expect(
      resolveConversationSessionId({
        req,
        bodyJson: { previous_response_id: "resp_sse_9", input: "follow-up" },
        proto: "responses",
        tenantScope: "u1",
      }),
    ).toBe("ind-conv-chain");
  });
});

describe("Gateway proxy CommandCode-Session-Id integration", () => {
  test("generic OpenAI client without headers gets a stable CommandCode-Session-Id across turns, isolated per tenant", async () => {
    const { model, host } = seedProviderModel({
      suffix: "chat-multi",
      providerName: "Command Code",
      openaiBase: "http://{host}/provider/v1",
    });
    handlers.set(host, strictCommandCodeHandler("openai"));

    const r1 = await callProxy("/v1/chat/completions", {
      model,
      messages: [
        { role: "system", content: "You are concise." },
        { role: "user", content: "Explain Raft consensus." },
      ],
    });
    expect(r1.status).toBe(200);

    const r2 = await callProxy("/v1/chat/completions", {
      model,
      messages: [
        { role: "system", content: "You are concise." },
        { role: "user", content: "Explain Raft consensus." },
        { role: "assistant", content: "Raft elects a leader..." },
        { role: "user", content: "Now explain log compaction." },
      ],
    });
    expect(r2.status).toBe(200);

    // Different conversation by same user -> different session id.
    const r3 = await callProxy("/v1/chat/completions", {
      model,
      messages: [
        { role: "system", content: "You are concise." },
        { role: "user", content: "Explain Paxos instead." },
      ],
    });
    expect(r3.status).toBe(200);

    // Same opening prompt by different gateway user -> different session id.
    const r4 = await callProxy(
      "/v1/chat/completions",
      {
        model,
        messages: [
          { role: "system", content: "You are concise." },
          { role: "user", content: "Explain Raft consensus." },
        ],
      },
      {},
      GW_KEY_B,
    );
    expect(r4.status).toBe(200);

    expect(calls).toHaveLength(4);
    expect(calls[0]!.ccSession).toMatch(/^ind-conv-[0-9a-f]{32}$/);
    expect(calls[1]!.ccSession).toBe(calls[0]!.ccSession);
    expect(calls[2]!.ccSession).not.toBe(calls[0]!.ccSession);
    expect(calls[3]!.ccSession).not.toBe(calls[0]!.ccSession);
  });

  test("Indirect Code daemon (x-session-id and legacy metadata.user_id) maps directly to CommandCode-Session-Id even across Anthropic->OpenAI translation", async () => {
    const { model, host } = seedProviderModel({
      suffix: "daemon-trans",
      providerName: "CC MOAT",
      openaiBase: "http://{host}/inference/v1",
    });
    handlers.set(host, strictCommandCodeHandler("openai"));

    // Updated daemon sending x-session-id on Anthropic /v1/messages (translated to OpenAI /chat/completions).
    const r1 = await callProxy(
      "/anthropic/v1/messages",
      {
        model,
        max_tokens: 128,
        messages: [{ role: "user", content: "Fix bug" }],
      },
      { "x-session-id": "sess_indirect_new_1" },
    );
    expect(r1.status).toBe(200);

    // Older daemon sending only metadata.user_id without x-session-id header.
    const r2 = await callProxy("/anthropic/v1/messages", {
      model,
      max_tokens: 128,
      metadata: { user_id: "sess_indirect_legacy_2" },
      messages: [{ role: "user", content: "Fix another bug" }],
    });
    expect(r2.status).toBe(200);

    expect(calls).toHaveLength(2);
    expect(calls[0]!.ccSession).toBe("sess_indirect_new_1");
    expect(calls[1]!.ccSession).toBe("sess_indirect_legacy_2");
  });

  test("stateful /v1/responses streaming chain keeps the exact same CommandCode-Session-Id via previous_response_id", async () => {
    const { model, host } = seedProviderModel({
      suffix: "responses-chain",
      providerName: "Command Code",
      openaiBase: null,
      responsesBase: "http://{host}/provider/v1",
    });
    let seq = 0;
    handlers.set(host, (url, init) => {
      seq++;
      return strictCommandCodeHandler("responses", `resp_chain_${seq}`)(url, init);
    });

    const r1 = await callProxy("/v1/responses", {
      model,
      stream: true,
      instructions: "Be helpful.",
      input: "Start a multi-step task",
    });
    expect(r1.status).toBe(200);
    const sseText = await r1.text(); // drain SSE so response.created id is captured
    const clientRespId = extractResponsesIdFromSseChunk(sseText);
    expect(clientRespId).toBeTruthy();

    // Follow-up using the client-visible SSE response id keeps the exact same session id.
    const r2 = await callProxy("/v1/responses", {
      model,
      previous_response_id: clientRespId!,
      input: "Step 2 please",
    });
    expect(r2.status).toBe(200);
    const r2Json = (await r2.json()) as { id: string };
    expect(r2Json.id).toBe("resp_chain_2");

    // Follow-up using the buffered response id (`resp_chain_2`) also keeps the exact same session id.
    const r3 = await callProxy("/v1/responses", {
      model,
      previous_response_id: r2Json.id,
      input: "Step 3 please",
    });
    expect(r3.status).toBe(200);
    await r3.text();

    expect(calls).toHaveLength(3);
    expect(calls[0]!.ccSession).toMatch(/^ind-conv-[0-9a-f]{32}$/);
    expect(calls[1]!.ccSession).toBe(calls[0]!.ccSession);
    expect(calls[2]!.ccSession).toBe(calls[0]!.ccSession);
  });

  test("unknown custom-domain upstream returning 400 session_id_required self-heals transparently and remembers provider", async () => {
    const { model, host } = seedProviderModel({
      suffix: "self-heal",
      providerName: "My Custom Relay",
      openaiBase: "http://{host}/v1",
    });
    handlers.set(host, strictCommandCodeHandler("openai"));

    // Request 1: first upstream hit lacks header (unknown URL/name), gets 400 session_id_required,
    // gateway learns provider and transparently retries with CommandCode-Session-Id -> client sees 200!
    const r1 = await callProxy("/v1/chat/completions", {
      model,
      messages: [{ role: "user", content: "Hello custom relay" }],
    });
    expect(r1.status).toBe(200);
    expect(calls).toHaveLength(2);
    expect(calls[0]!.ccSession).toBeNull();
    expect(calls[1]!.ccSession).toMatch(/^ind-conv-[0-9a-f]{32}$/);

    // Request 2 (follow-up turn): provider is already remembered -> sends header on try #1 (only 1 call!).
    const r2 = await callProxy("/v1/chat/completions", {
      model,
      messages: [
        { role: "user", content: "Hello custom relay" },
        { role: "assistant", content: "ok" },
        { role: "user", content: "Follow up" },
      ],
    });
    expect(r2.status).toBe(200);
    expect(calls).toHaveLength(3);
    expect(calls[2]!.ccSession).toBe(calls[1]!.ccSession);
  });

  test("plain non-Command-Code upstream receives no unsolicited CommandCode-Session-Id header", async () => {
    const { model, host } = seedProviderModel({
      suffix: "plain-openai",
      providerName: "Plain OpenAI",
      openaiBase: "http://{host}/v1",
    });
    handlers.set(host, () =>
      Response.json({
        id: "chatcmpl-plain",
        object: "chat.completion",
        created: 0,
        model: "cc-upstream-model",
        choices: [{ index: 0, message: { role: "assistant", content: "plain ok" }, finish_reason: "stop" }],
        usage: { prompt_tokens: 5, completion_tokens: 2 },
      }),
    );

    const res = await callProxy("/v1/chat/completions", {
      model,
      messages: [{ role: "user", content: "Hi" }],
    });
    expect(res.status).toBe(200);
    expect(calls).toHaveLength(1);
    expect(calls[0]!.ccSession).toBeNull();
  });
});
