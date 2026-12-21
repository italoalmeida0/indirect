// Embedded "indirect:app" ES module SDK for Indirect Code v3 Personal Apps.
// Loaded via qjs.ScriptOptions.ExtraModules; receives import.meta.__host
// exclusively (never exposed to user modules or globalThis).

const host = import.meta.__host;
if (!host || typeof host.call !== "function" || typeof host.callAsync !== "function") {
  throw new Error("indirect:app requires an app runtime host");
}

const _jsonStringify = JSON.stringify;
const _jsonParse = JSON.parse;
const _String = String;

function callSync(op, args) {
  const raw = host.call(op, args === undefined ? "" : _jsonStringify(args));
  return raw ? _jsonParse(raw) : null;
}

async function callAsync(op, args, signal) {
  const raw = await host.callAsync(op, args === undefined ? "" : _jsonStringify(args), undefined, signal);
  return raw ? _jsonParse(raw) : null;
}

const internalKey = host.call("app.internalKey", "");
const kAppInternal = Symbol.for(internalKey);
const metaSnapshot = Object.freeze(callSync("app.meta") || {});

function normalizeFindArgs(filterOrOpts, sortField, sortDesc, limit, offset) {
  if (
    arguments.length === 1 &&
    filterOrOpts &&
    typeof filterOrOpts === "object" &&
    !Array.isArray(filterOrOpts)
  ) {
    const keys = Object.keys(filterOrOpts);
    const optKeys = new Set(["filter", "where", "sort", "sortField", "sortDesc", "desc", "limit", "offset"]);
    const hasOpt = keys.some((k) => optKeys.has(k));
    const allOpt = keys.length > 0 && keys.every((k) => optKeys.has(k));
    if (hasOpt && allOpt) {
      let sf = filterOrOpts.sortField || "";
      let sd = Boolean(filterOrOpts.sortDesc || filterOrOpts.desc);
      if (!sf && typeof filterOrOpts.sort === "string") {
        if (filterOrOpts.sort.startsWith("-")) {
          sf = filterOrOpts.sort.slice(1);
          sd = true;
        } else {
          sf = filterOrOpts.sort;
        }
      } else if (!sf && filterOrOpts.sort && typeof filterOrOpts.sort === "object") {
        sf = filterOrOpts.sort.field || "";
        sd = filterOrOpts.sort.desc !== undefined ? Boolean(filterOrOpts.sort.desc) : String(filterOrOpts.sort.dir || "").toLowerCase() === "desc";
      }
      return {
        filter: filterOrOpts.filter || filterOrOpts.where || {},
        sortField: sf,
        sortDesc: sd,
        limit: Number(filterOrOpts.limit || 0),
        offset: Number(filterOrOpts.offset || 0),
      };
    }
  }
  return {
    filter: filterOrOpts && typeof filterOrOpts === "object" ? filterOrOpts : {},
    sortField: typeof sortField === "string" ? sortField : "",
    sortDesc: Boolean(sortDesc),
    limit: Number(limit || 0),
    offset: Number(offset || 0),
  };
}

function normalizeAIRequest(promptOrOpts, extraOpts = {}) {
  const base = typeof promptOrOpts === "string"
    ? { prompt: promptOrOpts, ...extraOpts }
    : { ...(promptOrOpts || {}), ...extraOpts };
  return {
    prompt: base.prompt !== undefined ? String(base.prompt) : "",
    system: base.system !== undefined ? String(base.system) : "",
    messages: Array.isArray(base.messages) ? base.messages : undefined,
    model: base.model ? String(base.model) : "",
    temperature: typeof base.temperature === "number" ? base.temperature : undefined,
    maxTokens: typeof base.maxTokens === "number" ? base.maxTokens : undefined,
    jsonMode: Boolean(base.jsonMode),
  };
}

function stripMarkdownJSONFence(raw) {
  const s = String(raw || "").trim();
  const match = s.match(/^```(?:json)?\s*\r?\n([\s\S]*?)\r?\n```$/i);
  return match ? match[1].trim() : s;
}

export function createApp() {
  const rpcHandlers = new Map();
  const scheduleHandlers = new Map();

  function syncRegistrations() {
    callSync("app.register", {
      methods: Array.from(rpcHandlers.keys()).sort(),
      schedules: Array.from(scheduleHandlers.keys()).sort(),
    });
  }

  const db = {
    async get(key) {
      const res = callSync("db.get", { key: String(key) });
      return res && res.found ? res.value : null;
    },
    async set(key, value) {
      callSync("db.set", { key: String(key), value });
    },
    async del(key) {
      callSync("db.del", { key: String(key) });
    },
    async list(prefix = "", limit = 0) {
      return callSync("db.list", { prefix: String(prefix || ""), limit: Number(limit || 0) }) || [];
    },
    async put(col, id, doc) {
      return callSync("db.col.put", { col: String(col), id: String(id), doc: doc || {} });
    },
    async getDoc(col, id) {
      const res = callSync("db.col.get", { col: String(col), id: String(id) });
      return res && res.found ? res.doc : null;
    },
    async insert(col, doc) {
      return callSync("db.col.insert", { col: String(col), doc: doc || {} });
    },
    async update(col, id, patch) {
      return callSync("db.col.update", { col: String(col), id: String(id), patch: patch || {} });
    },
    async remove(col, id) {
      const res = callSync("db.col.remove", { col: String(col), id: String(id) });
      return Boolean(res && res.removed);
    },
    async find(col, ...rest) {
      const norm = normalizeFindArgs(...rest);
      return callSync("db.col.find", { col: String(col), ...norm }) || [];
    },
    async count(col, filter = {}) {
      const res = callSync("db.col.count", { col: String(col), filter: filter || {} });
      return Number(res && res.count ? res.count : 0);
    },
    async search(col, query, fields = [], limit = 50) {
      return callSync("db.col.search", {
        col: String(col),
        query: String(query || ""),
        fields: Array.isArray(fields) ? fields.map(String) : [],
        limit: Number(limit || 50),
      }) || [];
    },
    async batch(ops) {
      const list = Array.isArray(ops)
        ? ops.map((op) => {
            if (!op || typeof op !== "object") return op;
            if (op.collection === undefined && op.col !== undefined) {
              return { ...op, collection: _String(op.col) };
            }
            return op;
          })
        : [];
      callSync("db.batch", { ops: list });
    },
    async exportJson() {
      return callSync("db.export");
    },
    async importJson(data) {
      const raw = typeof data === "string" ? data : _jsonStringify(data);
      callSync("db.import", { raw });
    },
    collection(name) {
      const col = _String(name);
      return {
        put: (id, doc) => db.put(col, id, doc),
        get: (id) => db.getDoc(col, id),
        insert: (doc) => db.insert(col, doc),
        update: (id, patch) => db.update(col, id, patch),
        remove: (id) => db.remove(col, id),
        find: (...args) => db.find(col, ...args),
        count: (filter = {}) => db.count(col, filter),
        search: (query, fields = [], limit = 50) => db.search(col, query, fields, limit),
        batch: (ops) => {
          const list = Array.isArray(ops)
            ? ops.map((op) => {
                if (!op || typeof op !== "object") return op;
                let opName = op.op;
                if (opName === "put" || opName === "insert" || opName === "update" || opName === "remove") {
                  opName = "col." + opName;
                }
                const targetCol = op.collection !== undefined ? _String(op.collection) : (op.col !== undefined ? _String(op.col) : col);
                return { ...op, op: opName, col: targetCol, collection: targetCol };
              })
            : [];
          return db.batch(list);
        },
      };
    },
  };

  const cache = {
    async get(key) {
      const res = callSync("cache.get", { key: String(key) });
      return res && res.found ? res.value : null;
    },
    async set(key, value, ttlSec = 0) {
      callSync("cache.set", { key: String(key), value, ttlSec: Number(ttlSec || 0) });
    },
    async del(key) {
      callSync("cache.del", { key: String(key) });
    },
    async getOrFetch(key, ttlSec, asyncFn) {
      const res = callSync("cache.get", { key: String(key) });
      if (res && res.found) return res.value;
      const val = await asyncFn();
      callSync("cache.set", { key: String(key), value: val, ttlSec: Number(ttlSec || 0) });
      return val;
    },
  };

  const files = {
    async readText(path) {
      const res = await callAsync("files.readText", { path: String(path) });
      return res ? String(res.content || "") : "";
    },
    async writeText(path, content) {
      await callAsync("files.writeText", { path: String(path), content: String(content ?? "") });
    },
    async readJson(path) {
      const text = await files.readText(path);
      return _jsonParse(text);
    },
    async writeJson(path, data, pretty = true) {
      const text = pretty ? _jsonStringify(data, null, 2) : _jsonStringify(data);
      await files.writeText(path, text);
    },
    async readBase64(path) {
      const res = await callAsync("files.readBase64", { path: String(path) });
      return res ? String(res.data || "") : "";
    },
    async writeBase64(path, b64) {
      await callAsync("files.writeBase64", { path: String(path), data: String(b64 ?? "") });
    },
    async listDir(dir = ".", opts = {}) {
      return await callAsync("files.listDir", {
        dir: String(dir || "."),
        recursive: Boolean(opts && opts.recursive),
        limit: Number((opts && opts.limit) || 0),
        excludeDirs: Array.isArray(opts && opts.excludeDirs) ? opts.excludeDirs.map(String) : undefined,
        skipHidden: Boolean(opts && opts.skipHidden),
        callId: opts && opts.callId ? String(opts.callId) : "",
      }, opts && opts.signal) || [];
    },
    async stat(path) {
      return await callAsync("files.stat", { path: String(path) });
    },
    async mkdir(path) {
      await callAsync("files.mkdir", { path: String(path) });
    },
    async move(src, dst) {
      await callAsync("files.move", { src: String(src), dst: String(dst) });
    },
    async copy(src, dst) {
      await callAsync("files.copy", { src: String(src), dst: String(dst) });
    },
    async remove(path, opts = {}) {
      await callAsync("files.remove", {
        path: String(path),
        recursive: Boolean(opts && opts.recursive),
      });
    },
    async exists(path) {
      const res = await callAsync("files.exists", { path: String(path) });
      return Boolean(res && res.exists);
    },
    roots() {
      return callSync("files.roots") || [];
    },
    homeDir() {
      const res = callSync("files.homeDir");
      return res ? String(res.path || "") : "";
    },
    appDataDir() {
      const res = callSync("files.appDataDir");
      return res ? String(res.path || "") : "";
    },
  };

  async function fetchJson(url, opts = {}) {
    const body = opts && opts.body !== undefined
      ? (typeof opts.body === "string" ? opts.body : _jsonStringify(opts.body))
      : undefined;
    const headers = opts && opts.headers && typeof opts.headers === "object" ? opts.headers : {};
    const res = await callAsync("net.fetchJson", {
      url: String(url),
      method: opts && opts.method ? String(opts.method) : "GET",
      headers,
      body,
      bodyIsJson: opts && opts.body !== undefined && typeof opts.body !== "string",
      timeoutMs: Number((opts && opts.timeoutMs) || 0),
      retries: opts && opts.retries !== undefined ? Number(opts.retries) : -1,
    }, opts && opts.signal);
    return res ? res.data : null;
  }

  const ai = {
    async complete(promptOrOpts, opts = {}) {
      const req = normalizeAIRequest(promptOrOpts, opts);
      const res = await callAsync("ai.complete", req, opts && opts.signal);
      return res ? String(res.text || "") : "";
    },
    async json(promptOrOpts, opts = {}) {
      const req = normalizeAIRequest(promptOrOpts, { ...opts, jsonMode: true });
      const res = await callAsync("ai.complete", req, opts && opts.signal);
      const raw = stripMarkdownJSONFence(res ? res.text : "");
      return _jsonParse(raw);
    },
    async stream(promptOrOpts, onDelta, opts = {}) {
      const req = normalizeAIRequest(promptOrOpts, opts);
      const started = await callAsync("ai.streamStart", req, opts && opts.signal);
      const streamId = started && started.streamId;
      if (!streamId) {
        throw new Error("failed to start AI stream");
      }
      let full = "";
      try {
        for (;;) {
          const chunk = await callAsync("ai.streamNext", { streamId }, opts && opts.signal);
          if (!chunk) break;
          if (chunk.error) {
            throw new Error(chunk.error);
          }
          if (chunk.delta) {
            full += chunk.delta;
            if (typeof onDelta === "function") {
              await onDelta(chunk.delta);
            }
          }
          if (chunk.done) break;
        }
      } finally {
        try {
          callSync("ai.streamClose", { streamId });
        } catch (_) {}
      }
      return full;
    },
    async summarize(text, opts = {}) {
      const maxSentences = Number((opts && opts.maxSentences) || 3);
      const style = opts && opts.style ? ` Style: ${opts.style}.` : "";
      return ai.complete({
        system: `Summarize the provided text concisely in at most ${maxSentences} sentences.${style} Output only the summary.`,
        prompt: String(text || ""),
        model: opts && opts.model,
        temperature: opts && opts.temperature,
        maxTokens: opts && opts.maxTokens,
      }, opts);
    },
    async classify(text, labels, opts = {}) {
      const list = Array.isArray(labels) ? labels.map(String) : [];
      if (list.length === 0) {
        throw new Error("classify requires a non-empty labels array");
      }
      return ai.json({
        system: `Classify the text into exactly one of these labels: ${_jsonStringify(list)}. Return a JSON object with keys "label" (string from the list), "confidence" (number 0..1), and "reason" (short string).`,
        prompt: String(text || ""),
        model: opts && opts.model,
        temperature: opts && opts.temperature !== undefined ? opts.temperature : 0,
      }, opts);
    },
  };

  const events = {
    emit(event, payload = null) {
      callSync("events.emit", { event: String(event), payload });
    },
  };

  const notify = {
    async send(opts = {}) {
      return await callAsync("notify.send", {
        title: String((opts && opts.title) || ""),
        body: String((opts && opts.body) || ""),
        tag: String((opts && opts.tag) || ""),
      });
    },
  };

  const secrets = {
    get(name) {
      const res = callSync("secrets.get", { name: String(name) });
      return res && res.found ? String(res.value) : null;
    },
    has(name) {
      const res = callSync("secrets.has", { name: String(name) });
      return Boolean(res && res.has);
    },
    list() {
      return callSync("secrets.list") || [];
    },
  };

  const shell = {
    async run(cmd, opts = {}) {
      return await callAsync("shell.run", {
        cmd: String(cmd || ""),
        cwd: opts && opts.cwd ? String(opts.cwd) : "",
        timeoutMs: Number((opts && opts.timeoutMs) || 0),
        env: opts && opts.env && typeof opts.env === "object" ? opts.env : undefined,
        callId: opts && opts.callId ? String(opts.callId) : "",
      }, opts && opts.signal);
    },
  };

  const app = {
    rpc(method, handler) {
      const name = String(method || "").trim();
      if (!name) throw new Error("app.rpc requires a non-empty method name");
      if (typeof handler !== "function") throw new Error(`app.rpc(${name}) requires a handler function`);
      rpcHandlers.set(name, handler);
      syncRegistrations();
      return app;
    },
    schedule(id, handler) {
      const name = String(id || "").trim();
      if (!name) throw new Error("app.schedule requires a non-empty schedule id");
      if (typeof handler !== "function") throw new Error(`app.schedule(${name}) requires a handler function`);
      scheduleHandlers.set(name, handler);
      syncRegistrations();
      return app;
    },
    async call(method, payload = null) {
      const name = String(method || "").trim();
      const handler = rpcHandlers.get(name);
      if (!handler) {
        const err = new Error(`RPC method not found: ${name}`);
        err.code = "METHOD_NOT_FOUND";
        throw err;
      }
      const ctx = {
        requestId: "",
        stream: false,
        emit() {},
        write() {},
        call: app.call,
      };
      return await handler(payload, ctx);
    },
    db,
    cache,
    files,
    ai,
    events,
    notify,
    secrets,
    shell,
    fetchJson,
    meta: metaSnapshot,
  };

  Object.defineProperty(app, kAppInternal, {
    enumerable: false,
    configurable: false,
    writable: false,
    value: Object.freeze({
      rpcHandlers,
      scheduleHandlers,
      listMethods: () => Array.from(rpcHandlers.keys()).sort(),
      listSchedules: () => Array.from(scheduleHandlers.keys()).sort(),
    }),
  });

  return app;
}

export default { createApp };
