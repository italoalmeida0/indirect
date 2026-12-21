package apps

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/italoalmeida0/unish/pkg/unish"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/unishcli"
)

//go:embed sdk_module.js
var appSDKModuleSource string

func buildAppBootstrapModuleSource(bootstrapToken string) string {
	tokJSON, _ := json.Marshal(bootstrapToken)
	return `
const host = import.meta.__host;
if (!host) throw new Error("missing host bridge in app bootstrap");
const _jsonStringify = JSON.stringify;
const _jsonParse = JSON.parse;
const _String = String;
const _bootToken = ` + string(tokJSON) + `;
const internalKey = host.call("app.internalKey", "");
const kAppInternal = Symbol.for(internalKey);

function resolveAppInstance(mod) {
  const candidate = mod && mod.default !== undefined ? mod.default : mod;
  if (!candidate || !candidate[kAppInternal]) {
    throw new Error("backend entry must default-export the app created by createApp() from \"indirect:app\"");
  }
  return candidate;
}

function formatLogArgs(args) {
  return args.map((a) => {
    if (typeof a === "string") return a;
    if (a instanceof Error) return a.stack || a.message || _String(a);
    try { return _jsonStringify(a); } catch (_) { return _String(a); }
  }).join(" ");
}

export function installConsoleBridge() {
  if (typeof console === "undefined") return;
  const levels = [
    ["log", "info"],
    ["info", "info"],
    ["debug", "debug"],
    ["warn", "warn"],
    ["error", "error"],
  ];
  for (const [fn, level] of levels) {
    console[fn] = (...args) => {
      try {
        host.call("app.log", _jsonStringify({ level, message: formatLogArgs(args) }));
      } catch (_) {}
    };
  }
}

export async function runServer(mod) {
  const app = resolveAppInstance(mod);
  const internal = app[kAppInternal];
  host.call("app.ready", _jsonStringify({
    token: _bootToken,
    methods: internal.listMethods(),
    schedules: internal.listSchedules(),
  }));

  const inflight = new Set();

  async function runTask(task) {
    if (task.type === "rpc") {
      const handler = internal.rpcHandlers.get(task.method);
      if (!handler) {
        host.call("app.rpcDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: false,
          code: "METHOD_NOT_FOUND",
          error: "RPC method not found: " + task.method,
        }));
        return;
      }
      const ctx = {
        callId: task.callId || "",
        requestId: task.requestId || "",
        stream: Boolean(task.stream),
        emit(delta) {
          host.call("app.rpcDelta", _jsonStringify({ token: _bootToken, callId: task.callId, delta }));
        },
        write(delta) {
          host.call("app.rpcDelta", _jsonStringify({ token: _bootToken, callId: task.callId, delta }));
        },
        call: app.call,
      };
      try {
        let result = await handler(task.payload, ctx);
        if (result !== null && result !== undefined && typeof result[Symbol.asyncIterator] === "function") {
          for await (const chunk of result) {
            ctx.emit(chunk);
          }
          result = null;
        }
        host.call("app.rpcDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: true,
          data: result === undefined ? null : result,
        }));
      } catch (err) {
        host.call("app.rpcDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: false,
          code: (err && err.code) ? _String(err.code) : "RPC_ERROR",
          error: (err && err.message) ? _String(err.message) : _String(err),
        }));
      }
      return;
    }

    if (task.type === "schedule") {
      const handler = internal.scheduleHandlers.get(task.id);
      if (!handler) {
        host.call("app.scheduleDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: false,
          code: "SCHEDULE_NOT_FOUND",
          error: "Schedule handler not found: " + task.id,
        }));
        return;
      }
      try {
        const result = await handler({ id: task.id, callId: task.callId || "", call: app.call });
        host.call("app.scheduleDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: true,
          data: result === undefined ? null : result,
        }));
      } catch (err) {
        host.call("app.scheduleDone", _jsonStringify({
          token: _bootToken,
          callId: task.callId,
          ok: false,
          code: (err && err.code) ? _String(err.code) : "SCHEDULE_ERROR",
          error: (err && err.message) ? _String(err.message) : _String(err),
        }));
      }
    }
  }

  for (;;) {
    const raw = await host.callAsync("app.nextTask", _jsonStringify({ token: _bootToken }));
    if (!raw) break;
    const task = _jsonParse(raw);
    if (task.type === "shutdown") {
      break;
    }
    const p = runTask(task);
    inflight.add(p);
    p.finally(() => inflight.delete(p));
  }

  if (inflight.size > 0) {
    await Promise.allSettled(Array.from(inflight));
  }
}

export async function runTestHarness(mod, runTestFn) {
  const app = resolveAppInstance(mod);
  const internal = app[kAppInternal];
  host.call("app.register", _jsonStringify({
    methods: internal.listMethods(),
    schedules: internal.listSchedules(),
  }));
  if (typeof runTestFn === "function") {
    const rpc = (method, payload) => app.call(method, payload);
    const assert = (cond, msg) => {
      if (!cond) {
        throw new Error(msg ? "Assertion failed: " + _String(msg) : "Assertion failed");
      }
    };
    const out = await runTestFn(app, { rpc, call: rpc, assert });
    if (out !== undefined) {
      try {
        console.log(typeof out === "string" ? out : _jsonStringify(out, null, 2));
      } catch {
        console.log(_String(out));
      }
    }
  }
  host.call("app.register", _jsonStringify({
    methods: internal.listMethods(),
    schedules: internal.listSchedules(),
  }));
}
`
}

const (
	maxAppFileReadBytes = 16 << 20 // 16 MiB
	maxFetchRespBytes   = 10 << 20 // 10 MiB
	maxShellOutputBytes = 512 << 10
	defaultShellTimeout = 30 * time.Second
	maxShellTimeout     = 120 * time.Second
	defaultFetchTimeout = 15 * time.Second
	maxFetchTimeout     = 120 * time.Second
)

type vmTask struct {
	Type      string `json:"type"` // "rpc" | "schedule" | "shutdown"
	CallID    string `json:"callId,omitempty"`
	Method    string `json:"method,omitempty"`
	ID        string `json:"id,omitempty"`
	RequestID string `json:"requestId,omitempty"`
	Payload   any    `json:"payload,omitempty"`
	Stream    bool   `json:"stream,omitempty"`
}

type rpcResult struct {
	OK    bool   `json:"ok"`
	Data  any    `json:"data,omitempty"`
	Error string `json:"error,omitempty"`
	Code  string `json:"code,omitempty"`
}

type activeRPCCall struct {
	mu     sync.Mutex
	callID string
	stream bool
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
	stopCh chan struct{}
	deltas chan any
	done   chan rpcResult
}

func (c *activeRPCCall) pushDelta(delta any) {
	if !c.stream || c.deltas == nil {
		return
	}
	select {
	case <-c.stopCh:
		return
	default:
	}
	select {
	case c.deltas <- delta:
		return
	case <-c.stopCh:
		return
	default:
	}
	// Bounded short wait (150ms) so slow/disconnected readers never freeze the JS event loop.
	timer := time.NewTimer(150 * time.Millisecond)
	defer timer.Stop()
	select {
	case c.deltas <- delta:
	case <-c.stopCh:
	case <-timer.C:
	}
}

func (c *activeRPCCall) finish(res rpcResult) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	cancelFn := c.cancel
	c.done <- res
	close(c.stopCh)
	c.mu.Unlock()
	if cancelFn != nil {
		cancelFn()
	}
}

type aiStreamChunk struct {
	Delta string `json:"delta,omitempty"`
	Done  bool   `json:"done,omitempty"`
	Error string `json:"error,omitempty"`
}

type aiStreamState struct {
	cancel context.CancelFunc
	chunks chan aiStreamChunk
}

type appHost struct {
	appID      string
	appDir     string
	dataDir    string
	filesDir   string
	manifest   AppManifest
	policy     *AppPolicy
	db         *AppDB
	secrets    map[string]string
	callbackFn     func(payload map[string]any)
	aiClient       *http.Client
	aiStreamClient *http.Client
	gatewayURL     string
	gatewayTok     string
	defaultMod     string
	shellExec      func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	logSink        func(level, msg string)

	internalKey    string
	bootstrapToken string
	bootstrapModID string

	regMu     sync.RWMutex
	methods   []string
	schedules []string

	readyOnce    sync.Once
	readyCh      chan struct{}
	shutdownOnce sync.Once
	shutdownCh   chan struct{}

	taskCh chan vmTask

	callsMu sync.Mutex
	calls   map[string]*activeRPCCall
	callSeq int64

	streamsMu sync.Mutex
	streams   map[string]*aiStreamState
	streamSeq int64
}

func newAppHost(cfg appHostConfig) *appHost {
	var rnd [24]byte
	_, _ = rand.Read(rnd[:])
	var bootTok [32]byte
	_, _ = rand.Read(bootTok[:])
	var bootMod [16]byte
	_, _ = rand.Read(bootMod[:])
	secretsCopy := make(map[string]string, len(cfg.Secrets))
	for k, v := range cfg.Secrets {
		secretsCopy[k] = v
	}
	aiClient := cfg.HTTPClient
	if aiClient == nil {
		aiClient = &http.Client{Timeout: 120 * time.Second}
	}
	var aiStreamClient *http.Client
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		cp.Timeout = 0
		aiStreamClient = &cp
	} else {
		aiStreamClient = &http.Client{
			Transport: &http.Transport{
				ResponseHeaderTimeout: 60 * time.Second,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   10 * time.Second,
			},
		}
	}
	return &appHost{
		appID:          cfg.AppID,
		appDir:         cfg.AppDir,
		dataDir:        cfg.DataDir,
		filesDir:       cfg.FilesDir,
		manifest:       cfg.Manifest,
		policy:         cfg.Policy,
		db:             cfg.DB,
		secrets:        secretsCopy,
		callbackFn:     cfg.CallbackFn,
		aiClient:       aiClient,
		aiStreamClient: aiStreamClient,
		gatewayURL:     strings.TrimRight(strings.TrimSpace(cfg.GatewayBaseURL), "/"),
		gatewayTok:     strings.TrimSpace(cfg.GatewayToken),
		defaultMod:     strings.TrimSpace(cfg.DefaultAIModel),
		shellExec:      cfg.ShellExec,
		logSink:        cfg.LogSink,
		internalKey:    "__indirect_app_internal_" + hex.EncodeToString(rnd[:]),
		bootstrapToken: hex.EncodeToString(bootTok[:]),
		bootstrapModID: hex.EncodeToString(bootMod[:]),
		readyCh:        make(chan struct{}),
		shutdownCh:     make(chan struct{}),
		taskCh:         make(chan vmTask, 64),
		calls:          make(map[string]*activeRPCCall),
		streams:        make(map[string]*aiStreamState),
	}
}

type appHostConfig struct {
	AppID          string
	AppDir         string
	DataDir        string
	FilesDir       string
	Manifest       AppManifest
	Policy         *AppPolicy
	DB             *AppDB
	Secrets        map[string]string
	CallbackFn     func(payload map[string]any)
	HTTPClient     *http.Client
	GatewayBaseURL string
	GatewayToken   string
	DefaultAIModel string
	ShellExec      func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
	LogSink        func(level, msg string)
}

func (h *appHost) registered() (methods []string, schedules []string) {
	h.regMu.RLock()
	defer h.regMu.RUnlock()
	methods = append([]string(nil), h.methods...)
	schedules = append([]string(nil), h.schedules...)
	return methods, schedules
}

func (h *appHost) verifyBootToken(tok string) error {
	if tok == "" || subtle.ConstantTimeCompare([]byte(tok), []byte(h.bootstrapToken)) != 1 {
		return errors.New("EACCES: unauthorized internal app lifecycle call")
	}
	return nil
}

func (h *appHost) cancelCall(callID, code, errMsg string) {
	if callID == "" {
		return
	}
	h.callsMu.Lock()
	call := h.calls[callID]
	delete(h.calls, callID)
	h.callsMu.Unlock()
	if call != nil {
		if call.cancel != nil {
			call.cancel()
		}
		call.finish(rpcResult{OK: false, Code: code, Error: errMsg})
	}
}

// callContext derives a child context linked to the originating RPC/schedule call
// so cancelling an RPC immediately cancels in-flight shell runs and directory walks.
func (h *appHost) callContext(baseCtx context.Context, callID string) (context.Context, context.CancelFunc) {
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	childCtx, cancel := context.WithCancel(baseCtx)
	var linkedCtx context.Context
	h.callsMu.Lock()
	if callID != "" {
		if call := h.calls[callID]; call != nil && call.ctx != nil {
			linkedCtx = call.ctx
		} else {
			h.callsMu.Unlock()
			cancel()
			return childCtx, cancel
		}
	} else if len(h.calls) == 1 {
		for _, call := range h.calls {
			if call != nil && call.ctx != nil {
				linkedCtx = call.ctx
			}
		}
	}
	h.callsMu.Unlock()
	if linkedCtx == nil {
		return childCtx, cancel
	}
	stopWatch := context.AfterFunc(linkedCtx, cancel)
	return childCtx, func() {
		stopWatch()
		cancel()
	}
}

func (h *appHost) enqueueRPC(ctx context.Context, method string, payload any, requestID string, stream bool) *activeRPCCall {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, callCancel := context.WithCancel(ctx)
	call := &activeRPCCall{
		stream: stream,
		ctx:    callCtx,
		cancel: callCancel,
		stopCh: make(chan struct{}),
		deltas: nil,
		done:   make(chan rpcResult, 1),
	}
	if stream {
		call.deltas = make(chan any, 64)
	}
	select {
	case <-h.shutdownCh:
		call.finish(rpcResult{OK: false, Code: "SERVER_STOPPED", Error: "app server shutting down"})
		return call
	case <-ctx.Done():
		call.finish(rpcResult{OK: false, Code: "ABORT_ERR", Error: "request canceled"})
		return call
	default:
	}

	h.callsMu.Lock()
	h.callSeq++
	callID := fmt.Sprintf("rpc_%d", h.callSeq)
	call.callID = callID
	h.calls[callID] = call
	h.callsMu.Unlock()

	task := vmTask{
		Type:      "rpc",
		CallID:    callID,
		Method:    method,
		RequestID: requestID,
		Payload:   payload,
		Stream:    stream,
	}
	select {
	case h.taskCh <- task:
	case <-h.shutdownCh:
		h.cancelCall(callID, "SERVER_STOPPED", "app server shutting down")
	case <-ctx.Done():
		h.cancelCall(callID, "ABORT_ERR", "request canceled")
	}
	return call
}

func (h *appHost) enqueueSchedule(ctx context.Context, id string) *activeRPCCall {
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, callCancel := context.WithCancel(ctx)
	call := &activeRPCCall{
		ctx:    callCtx,
		cancel: callCancel,
		stopCh: make(chan struct{}),
		done:   make(chan rpcResult, 1),
	}
	select {
	case <-h.shutdownCh:
		call.finish(rpcResult{OK: false, Code: "SERVER_STOPPED", Error: "app server shutting down"})
		return call
	case <-ctx.Done():
		call.finish(rpcResult{OK: false, Code: "ABORT_ERR", Error: "request canceled"})
		return call
	default:
	}

	h.callsMu.Lock()
	h.callSeq++
	callID := fmt.Sprintf("sched_%d", h.callSeq)
	call.callID = callID
	h.calls[callID] = call
	h.callsMu.Unlock()

	task := vmTask{
		Type:   "schedule",
		CallID: callID,
		ID:     id,
	}
	select {
	case h.taskCh <- task:
	case <-h.shutdownCh:
		h.cancelCall(callID, "SERVER_STOPPED", "app server shutting down")
	case <-ctx.Done():
		h.cancelCall(callID, "ABORT_ERR", "request canceled")
	}
	return call
}

func (h *appHost) requestShutdown() {
	h.shutdownOnce.Do(func() {
		close(h.shutdownCh)
	})
}

func (h *appHost) failAllPending(reason string) {
	h.requestShutdown()
	h.callsMu.Lock()
	pending := make([]*activeRPCCall, 0, len(h.calls))
	for id, c := range h.calls {
		pending = append(pending, c)
		delete(h.calls, id)
	}
	h.callsMu.Unlock()
	for _, c := range pending {
		c.finish(rpcResult{OK: false, Code: "SERVER_STOPPED", Error: reason})
	}

	h.streamsMu.Lock()
	for id, st := range h.streams {
		st.cancel()
		delete(h.streams, id)
	}
	h.streamsMu.Unlock()
}

func (h *appHost) handleCall(ctx context.Context, op, argsJSON string, _ []byte, _ func(id int32, jsonStr string, bin []byte)) (string, []byte, bool, string, error) {
	switch op {
	case "app.internalKey":
		return h.internalKey, nil, false, "", nil

	case "app.meta":
		meta := map[string]any{
			"id":           h.appID,
			"name":         h.manifest.Name,
			"version":      h.manifest.Version,
			"category":     h.manifest.Category,
			"appDir":       h.appDir,
			"dataDir":      h.dataDir,
			"filesDir":     h.filesDir,
			"capabilities": h.policy.caps,
		}
		return mustJSON(meta), nil, false, "", nil

	case "app.log":
		var req struct {
			Level   string `json:"level"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if h.logSink != nil {
			h.logSink(req.Level, req.Message)
		}
		return `{"ok":true}`, nil, false, "", nil

	case "app.register":
		var req struct {
			Methods   []string `json:"methods"`
			Schedules []string `json:"schedules"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		h.regMu.Lock()
		h.methods = append([]string(nil), req.Methods...)
		h.schedules = append([]string(nil), req.Schedules...)
		h.regMu.Unlock()
		return `{"ok":true}`, nil, false, "", nil

	case "app.ready":
		var req struct {
			Token     string   `json:"token"`
			Methods   []string `json:"methods"`
			Schedules []string `json:"schedules"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.verifyBootToken(req.Token); err != nil {
			return "", nil, false, "EACCES", err
		}
		h.regMu.Lock()
		h.methods = append([]string(nil), req.Methods...)
		h.schedules = append([]string(nil), req.Schedules...)
		h.regMu.Unlock()
		h.readyOnce.Do(func() { close(h.readyCh) })
		return `{"ok":true}`, nil, false, "", nil

	case "app.nextTask":
		var req struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.verifyBootToken(req.Token); err != nil {
			return "", nil, false, "EACCES", err
		}
		select {
		case <-h.shutdownCh:
			return mustJSON(vmTask{Type: "shutdown"}), nil, false, "", nil
		default:
		}
		select {
		case task := <-h.taskCh:
			return mustJSON(task), nil, false, "", nil
		case <-h.shutdownCh:
			return mustJSON(vmTask{Type: "shutdown"}), nil, false, "", nil
		case <-ctx.Done():
			return mustJSON(vmTask{Type: "shutdown"}), nil, false, "", nil
		}

	case "app.rpcDelta":
		var req struct {
			Token  string `json:"token"`
			CallID string `json:"callId"`
			Delta  any    `json:"delta"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.verifyBootToken(req.Token); err != nil {
			return "", nil, false, "EACCES", err
		}
		h.callsMu.Lock()
		call := h.calls[req.CallID]
		h.callsMu.Unlock()
		if call != nil {
			call.pushDelta(req.Delta)
		}
		return `{"ok":true}`, nil, false, "", nil

	case "app.rpcDone", "app.scheduleDone":
		var req struct {
			Token  string `json:"token"`
			CallID string `json:"callId"`
			OK     bool   `json:"ok"`
			Data   any    `json:"data"`
			Error  string `json:"error"`
			Code   string `json:"code"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.verifyBootToken(req.Token); err != nil {
			return "", nil, false, "EACCES", err
		}
		h.callsMu.Lock()
		call := h.calls[req.CallID]
		delete(h.calls, req.CallID)
		h.callsMu.Unlock()
		if call != nil {
			call.finish(rpcResult{OK: req.OK, Data: req.Data, Error: req.Error, Code: req.Code})
		}
		return `{"ok":true}`, nil, false, "", nil

	// ---- AppDB ----
	case "db.get":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		v, ok := h.db.Get(req.Key)
		return mustJSON(map[string]any{"found": ok, "value": v}), nil, false, "", nil

	case "db.set":
		var req struct {
			Key   string `json:"key"`
			Value any    `json:"value"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.Set(req.Key, req.Value); err != nil {
			return "", nil, false, "EIO", err
		}
		return `{"ok":true}`, nil, false, "", nil

	case "db.del":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.Del(req.Key); err != nil {
			return "", nil, false, "EIO", err
		}
		return `{"ok":true}`, nil, false, "", nil

	case "db.list":
		var req struct {
			Prefix string `json:"prefix"`
			Limit  int    `json:"limit"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		return mustJSON(h.db.List(req.Prefix, req.Limit)), nil, false, "", nil

	case "db.col.put":
		var req struct {
			Col string         `json:"col"`
			ID  string         `json:"id"`
			Doc map[string]any `json:"doc"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		doc, err := h.db.Put(req.Col, req.ID, req.Doc)
		if err != nil {
			return "", nil, false, "EIO", err
		}
		return mustJSON(doc), nil, false, "", nil

	case "db.col.get":
		var req struct {
			Col string `json:"col"`
			ID  string `json:"id"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		doc, ok := h.db.GetDoc(req.Col, req.ID)
		return mustJSON(map[string]any{"found": ok, "doc": doc}), nil, false, "", nil

	case "db.col.insert":
		var req struct {
			Col string         `json:"col"`
			Doc map[string]any `json:"doc"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		doc, err := h.db.Insert(req.Col, req.Doc)
		if err != nil {
			return "", nil, false, "EEXIST", err
		}
		return mustJSON(doc), nil, false, "", nil

	case "db.col.update":
		var req struct {
			Col   string         `json:"col"`
			ID    string         `json:"id"`
			Patch map[string]any `json:"patch"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		doc, err := h.db.Update(req.Col, req.ID, req.Patch)
		if err != nil {
			code := "EIO"
			if errors.Is(err, os.ErrNotExist) {
				code = "ENOENT"
			}
			return "", nil, false, code, err
		}
		return mustJSON(doc), nil, false, "", nil

	case "db.col.remove":
		var req struct {
			Col string `json:"col"`
			ID  string `json:"id"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		removed, err := h.db.Remove(req.Col, req.ID)
		if err != nil {
			return "", nil, false, "EIO", err
		}
		return mustJSON(map[string]any{"removed": removed}), nil, false, "", nil

	case "db.col.find":
		var req struct {
			Col       string         `json:"col"`
			Filter    map[string]any `json:"filter"`
			SortField string         `json:"sortField"`
			SortDesc  bool           `json:"sortDesc"`
			Limit     int            `json:"limit"`
			Offset    int            `json:"offset"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		docs, err := h.db.Find(req.Col, req.Filter, req.SortField, req.SortDesc, req.Limit, req.Offset)
		if err != nil {
			return "", nil, false, "EIO", err
		}
		return mustJSON(docs), nil, false, "", nil

	case "db.col.count":
		var req struct {
			Col    string         `json:"col"`
			Filter map[string]any `json:"filter"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		return mustJSON(map[string]any{"count": h.db.Count(req.Col, req.Filter)}), nil, false, "", nil

	case "db.col.search":
		var req struct {
			Col    string   `json:"col"`
			Query  string   `json:"query"`
			Fields []string `json:"fields"`
			Limit  int      `json:"limit"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		return mustJSON(h.db.Search(req.Col, req.Query, req.Fields, req.Limit)), nil, false, "", nil

	case "db.batch":
		var req struct {
			Ops []BatchOp `json:"ops"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.Batch(req.Ops); err != nil {
			return "", nil, false, "EIO", err
		}
		return `{"ok":true}`, nil, false, "", nil

	case "db.export":
		raw, err := h.db.ExportJSON()
		if err != nil {
			return "", nil, false, "EIO", err
		}
		return string(raw), nil, false, "", nil

	case "db.import":
		var req struct {
			Raw string `json:"raw"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.ImportJSON([]byte(req.Raw)); err != nil {
			return "", nil, false, "EINVAL", err
		}
		return `{"ok":true}`, nil, false, "", nil

	// ---- TTL Cache ----
	case "cache.get":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		v, ok := h.db.CacheGet(req.Key)
		return mustJSON(map[string]any{"found": ok, "value": v}), nil, false, "", nil

	case "cache.set":
		var req struct {
			Key    string `json:"key"`
			Value  any    `json:"value"`
			TTLSec int    `json:"ttlSec"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.CacheSet(req.Key, req.Value, req.TTLSec); err != nil {
			return "", nil, false, "EIO", err
		}
		return `{"ok":true}`, nil, false, "", nil

	case "cache.del":
		var req struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.db.CacheDel(req.Key); err != nil {
			return "", nil, false, "EIO", err
		}
		return `{"ok":true}`, nil, false, "", nil

	// ---- Files ----
	case "files.readText":
		return h.opFilesRead(argsJSON, false)
	case "files.readBase64":
		return h.opFilesRead(argsJSON, true)
	case "files.writeText":
		return h.opFilesWrite(argsJSON, false)
	case "files.writeBase64":
		return h.opFilesWrite(argsJSON, true)
	case "files.listDir":
		return h.opFilesListDir(ctx, argsJSON)
	case "files.stat":
		return h.opFilesStat(argsJSON)
	case "files.mkdir":
		return h.opFilesMkdir(argsJSON)
	case "files.move":
		return h.opFilesMove(argsJSON)
	case "files.copy":
		return h.opFilesCopy(argsJSON)
	case "files.remove":
		return h.opFilesRemove(argsJSON)
	case "files.exists":
		return h.opFilesExists(argsJSON)
	case "files.roots":
		return mustJSON(h.policy.Roots()), nil, false, "", nil
	case "files.homeDir":
		home, _ := os.UserHomeDir()
		return mustJSON(map[string]any{"path": home}), nil, false, "", nil
	case "files.appDataDir":
		return mustJSON(map[string]any{"path": h.policy.AppDataDir()}), nil, false, "", nil

	// ---- Network ----
	case "net.fetchJson":
		return h.opFetchJSON(ctx, argsJSON)

	// ---- AI ----
	case "ai.complete":
		return h.opAIComplete(ctx, argsJSON)
	case "ai.streamStart":
		return h.opAIStreamStart(ctx, argsJSON)
	case "ai.streamNext":
		return h.opAIStreamNext(ctx, argsJSON)
	case "ai.streamClose":
		return h.opAIStreamClose(argsJSON)

	// ---- Events & Notifications ----
	case "events.emit":
		var req struct {
			Event   string `json:"event"`
			Payload any    `json:"payload"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if strings.TrimSpace(req.Event) == "" {
			return "", nil, false, "EINVAL", errors.New("event name is required")
		}
		if h.callbackFn != nil {
			h.callbackFn(map[string]any{
				"type":    "app_event",
				"appId":   h.appID,
				"event":   req.Event,
				"payload": req.Payload,
				"ts":      time.Now().UnixMilli(),
			})
		}
		return `{"ok":true}`, nil, false, "", nil

	case "notify.send":
		if err := h.policy.AllowNotification(time.Now()); err != nil {
			code := "EACCES"
			if strings.HasPrefix(err.Error(), "RATE_LIMITED:") {
				code = "RATE_LIMITED"
			}
			return "", nil, false, code, err
		}
		var req struct {
			Title string `json:"title"`
			Body  string `json:"body"`
			Tag   string `json:"tag"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		req.Title = strings.TrimSpace(req.Title)
		req.Body = strings.TrimSpace(req.Body)
		req.Tag = strings.TrimSpace(req.Tag)
		if req.Title == "" {
			return "", nil, false, "EINVAL", errors.New("notification title is required")
		}
		if len(req.Title) > 140 {
			req.Title = req.Title[:140]
		}
		if len(req.Body) > 500 {
			req.Body = req.Body[:500]
		}
		if len(req.Tag) > 64 {
			req.Tag = req.Tag[:64]
		}
		if h.callbackFn != nil {
			h.callbackFn(map[string]any{
				"type":  "app_notify",
				"appId": h.appID,
				"title": req.Title,
				"body":  req.Body,
				"tag":   req.Tag,
				"ts":    time.Now().UnixMilli(),
			})
		}
		return `{"ok":true}`, nil, false, "", nil

	// ---- Secrets ----
	case "secrets.get":
		var req struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if err := h.policy.CheckSecret(req.Name); err != nil {
			return "", nil, false, "EACCES", err
		}
		val, ok := h.secrets[req.Name]
		return mustJSON(map[string]any{"found": ok && val != "", "value": val}), nil, false, "", nil

	case "secrets.has":
		var req struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
			return "", nil, false, "EINVAL", err
		}
		if h.policy.CheckSecret(req.Name) != nil {
			return `{"has":false}`, nil, false, "", nil
		}
		val, ok := h.secrets[req.Name]
		return mustJSON(map[string]any{"has": ok && val != ""}), nil, false, "", nil

	case "secrets.list":
		names := append([]string(nil), h.policy.caps.Secrets...)
		sort.Strings(names)
		return mustJSON(names), nil, false, "", nil

	// ---- Shell ----
	case "shell.run":
		return h.opShellRun(ctx, argsJSON)

	default:
		return "", nil, false, "ERR_UNKNOWN_OP", fmt.Errorf("unknown app host op %q", op)
	}
}

// ---- Files host implementations ----

func (h *appHost) opFilesRead(argsJSON string, asBase64 bool) (string, []byte, bool, string, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSRead(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	fi, err := os.Stat(realPath)
	if err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	if fi.IsDir() {
		return "", nil, false, "EISDIR", fmt.Errorf("cannot read directory %q as a file", req.Path)
	}
	if !fi.Mode().IsRegular() {
		return "", nil, false, "EINVAL", fmt.Errorf("cannot read non-regular file %q (mode %s)", req.Path, fi.Mode())
	}
	f, err := os.Open(realPath)
	if err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxAppFileReadBytes+1))
	if err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	if len(data) > maxAppFileReadBytes {
		return "", nil, false, "EFBIG", fmt.Errorf("file exceeds %d byte read limit", maxAppFileReadBytes)
	}
	if asBase64 {
		return mustJSON(map[string]any{"data": base64.StdEncoding.EncodeToString(data)}), nil, false, "", nil
	}
	return mustJSON(map[string]any{"content": string(data)}), nil, false, "", nil
}

func (h *appHost) opFilesWrite(argsJSON string, fromBase64 bool) (string, []byte, bool, string, error) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Data    string `json:"data"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSWrite(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	var payload []byte
	if fromBase64 {
		payload, err = base64.StdEncoding.DecodeString(req.Data)
		if err != nil {
			return "", nil, false, "EINVAL", fmt.Errorf("invalid base64 data: %w", err)
		}
	} else {
		payload = []byte(req.Content)
	}
	if err := durable.Write(realPath, payload); err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	return `{"ok":true}`, nil, false, "", nil
}

func (h *appHost) opFilesListDir(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Dir         string   `json:"dir"`
		Recursive   bool     `json:"recursive"`
		Limit       int      `json:"limit"`
		ExcludeDirs []string `json:"excludeDirs"`
		SkipHidden  bool     `json:"skipHidden"`
		CallID      string   `json:"callId"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Dir)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realDir, err := h.policy.CheckFSRead(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	limit := req.Limit
	if limit <= 0 || limit > 5000 {
		limit = 1000
	}

	walkCtx, cancel := h.callContext(ctx, req.CallID)
	defer cancel()

	excludeSet := make(map[string]bool, len(req.ExcludeDirs))
	for _, ex := range req.ExcludeDirs {
		ex = strings.TrimSpace(ex)
		if ex == "" {
			continue
		}
		if runtime.GOOS == "windows" {
			ex = strings.ToLower(ex)
		}
		excludeSet[ex] = true
	}
	isExcludedName := func(name string) bool {
		if len(excludeSet) == 0 {
			return false
		}
		if runtime.GOOS == "windows" {
			return excludeSet[strings.ToLower(name)]
		}
		return excludeSet[name]
	}

	type dirItem struct {
		Name    string `json:"name"`
		Path    string `json:"path"`
		IsDir   bool   `json:"isDir"`
		Size    int64  `json:"size"`
		MtimeMs int64  `json:"mtimeMs"`
	}

	resolveEntryMeta := func(d fs.DirEntry, targetReal string) (isDir bool, size int64, mtime int64) {
		isDir = d.IsDir()
		fi, ferr := d.Info()
		if ferr == nil {
			size = fi.Size()
			mtime = fi.ModTime().UnixMilli()
		}
		isLink := d.Type()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && d.Type()&os.ModeIrregular != 0)
		if isLink && targetReal != "" {
			if sfi, serr := os.Stat(targetReal); serr == nil {
				isDir = sfi.IsDir()
				size = sfi.Size()
				mtime = sfi.ModTime().UnixMilli()
			}
		}
		return isDir, size, mtime
	}

	items := make([]dirItem, 0)
	if !req.Recursive {
		if walkCtx.Err() != nil {
			return "", nil, false, "ABORT_ERR", walkCtx.Err()
		}
		entries, err := os.ReadDir(realDir)
		if err != nil {
			return "", nil, false, fsErrCode(err), err
		}
		for _, e := range entries {
			if walkCtx.Err() != nil {
				return "", nil, false, "ABORT_ERR", walkCtx.Err()
			}
			name := e.Name()
			if req.SkipHidden && strings.HasPrefix(name, ".") {
				continue
			}
			full := filepath.Join(realDir, name)
			targetReal, perr := h.policy.CheckFSRead(full)
			if perr != nil {
				continue
			}
			isDir, size, mtime := resolveEntryMeta(e, targetReal)
			if isDir && isExcludedName(name) {
				continue
			}
			items = append(items, dirItem{
				Name:    name,
				Path:    full,
				IsDir:   isDir,
				Size:    size,
				MtimeMs: mtime,
			})
			if len(items) >= limit {
				break
			}
		}
		return mustJSON(items), nil, false, "", nil
	}

	const maxVisitedEntries = 25000
	visited := 0
	stopWalk := errors.New("limit reached")
	err = filepath.WalkDir(realDir, func(p string, d fs.DirEntry, werr error) error {
		if walkCtx.Err() != nil {
			return walkCtx.Err()
		}
		if werr != nil {
			return nil
		}
		if p == realDir {
			return nil
		}
		visited++
		if visited > maxVisitedEntries {
			return stopWalk
		}
		name := d.Name()
		if req.SkipHidden && strings.HasPrefix(name, ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() && isExcludedName(name) {
			return filepath.SkipDir
		}
		targetReal, perr := h.policy.CheckFSRead(p)
		if perr != nil {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		isDir, size, mtime := resolveEntryMeta(d, targetReal)
		if isDir && isExcludedName(name) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(realDir, p)
		items = append(items, dirItem{
			Name:    filepath.ToSlash(rel),
			Path:    p,
			IsDir:   isDir,
			Size:    size,
			MtimeMs: mtime,
		})
		if len(items) >= limit {
			return stopWalk
		}
		return nil
	})
	if err != nil && !errors.Is(err, stopWalk) {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return "", nil, false, "ABORT_ERR", err
		}
		return "", nil, false, fsErrCode(err), err
	}
	return mustJSON(items), nil, false, "", nil
}

func (h *appHost) opFilesStat(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSRead(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	fi, err := os.Stat(realPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return mustJSON(map[string]any{"exists": false, "path": realPath}), nil, false, "", nil
		}
		return "", nil, false, fsErrCode(err), err
	}
	return mustJSON(map[string]any{
		"exists":  true,
		"path":    realPath,
		"isDir":   fi.IsDir(),
		"isFile":  fi.Mode().IsRegular(),
		"size":    fi.Size(),
		"mtimeMs": fi.ModTime().UnixMilli(),
		"mode":    fi.Mode().String(),
	}), nil, false, "", nil
}

func (h *appHost) opFilesMkdir(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSWrite(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	if err := os.MkdirAll(realPath, 0o700); err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	return `{"ok":true}`, nil, false, "", nil
}

func (h *appHost) opFilesMove(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	srcRes, err := h.policy.ResolveAppFilePath(req.Src)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	dstRes, err := h.policy.ResolveAppFilePath(req.Dst)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realSrc, err := h.policy.CheckFSWriteNoFollowLeaf(srcRes)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	if filepath.Dir(realSrc) == realSrc {
		return "", nil, false, "EACCES", errors.New("EACCES: cannot move filesystem root directory")
	}
	realDst, err := h.policy.CheckFSWrite(dstRes)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	if err := os.MkdirAll(filepath.Dir(realDst), 0o700); err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	if err := os.Rename(realSrc, realDst); err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	return `{"ok":true}`, nil, false, "", nil
}

func (h *appHost) opFilesCopy(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Src string `json:"src"`
		Dst string `json:"dst"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	srcRes, err := h.policy.ResolveAppFilePath(req.Src)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	dstRes, err := h.policy.ResolveAppFilePath(req.Dst)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realSrc, err := h.policy.CheckFSRead(srcRes)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	fi, err := os.Stat(realSrc)
	if err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	if fi.IsDir() {
		return "", nil, false, "EISDIR", fmt.Errorf("cannot copy directory %q with files.copy", req.Src)
	}
	if !fi.Mode().IsRegular() {
		return "", nil, false, "EINVAL", fmt.Errorf("cannot copy non-regular file %q (mode %s)", req.Src, fi.Mode())
	}
	realDst, err := h.policy.CheckFSWrite(dstRes)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	if err := durable.Copy(realSrc, realDst); err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	return `{"ok":true}`, nil, false, "", nil
}

func (h *appHost) opFilesRemove(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Path      string `json:"path"`
		Recursive bool   `json:"recursive"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSWriteNoFollowLeaf(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	if filepath.Dir(realPath) == realPath {
		return "", nil, false, "EACCES", errors.New("EACCES: cannot remove filesystem root directory")
	}
	if isSamePath(realPath, h.policy.filesDirReal) {
		return "", nil, false, "EACCES", errors.New("EACCES: cannot remove app files root directory")
	}
	isLeafLink := false
	if lfi, lerr := os.Lstat(realPath); lerr == nil {
		isLeafLink = lfi.Mode()&os.ModeSymlink != 0 || (runtime.GOOS == "windows" && lfi.Mode()&os.ModeIrregular != 0)
	}
	if isLeafLink || !req.Recursive {
		err = os.Remove(realPath)
	} else {
		err = os.RemoveAll(realPath)
	}
	if err != nil {
		return "", nil, false, fsErrCode(err), err
	}
	return `{"ok":true}`, nil, false, "", nil
}

func (h *appHost) opFilesExists(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	resolved, err := h.policy.ResolveAppFilePath(req.Path)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	realPath, err := h.policy.CheckFSRead(resolved)
	if err != nil {
		return "", nil, false, "EACCES", err
	}
	_, serr := os.Stat(realPath)
	return mustJSON(map[string]any{"exists": serr == nil}), nil, false, "", nil
}

func isCrossDeviceErr(err error) bool {
	if errors.Is(err, syscall.EXDEV) {
		return true
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		if errno == syscall.EXDEV {
			return true
		}
		if runtime.GOOS == "windows" && errno == 0x11 { // ERROR_NOT_SAME_DEVICE
			return true
		}
	}
	return false
}

func fsErrCode(err error) string {
	switch {
	case isCrossDeviceErr(err):
		return "EXDEV"
	case errors.Is(err, os.ErrNotExist):
		return "ENOENT"
	case errors.Is(err, os.ErrPermission):
		return "EACCES"
	case errors.Is(err, os.ErrExist):
		return "EEXIST"
	default:
		return "EIO"
	}
}

// ---- Network fetchJson implementation ----

func (h *appHost) opFetchJSON(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		URL        string            `json:"url"`
		Method     string            `json:"method"`
		Headers    map[string]string `json:"headers"`
		Body       *string           `json:"body"`
		BodyIsJson bool              `json:"bodyIsJson"`
		TimeoutMs  int               `json:"timeoutMs"`
		Retries    int               `json:"retries"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	if err := h.policy.CheckNetworkURL(req.URL); err != nil {
		return "", nil, false, "EACCES", err
	}
	method := strings.ToUpper(strings.TrimSpace(req.Method))
	if method == "" {
		method = http.MethodGet
	}
	timeout := defaultFetchTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > maxFetchTimeout {
			timeout = maxFetchTimeout
		}
	}
	retries := 1
	if req.Retries >= 0 {
		retries = req.Retries
		if retries > 3 {
			retries = 3
		}
	}

	client := h.policy.NewGuardedHTTPClient(timeout)
	var lastErr error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*150) * time.Millisecond
			select {
			case <-time.After(backoff):
			case <-ctx.Done():
				return "", nil, false, "ABORT_ERR", ctx.Err()
			}
		}

		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		var bodyReader io.Reader
		if req.Body != nil {
			bodyReader = strings.NewReader(*req.Body)
		}
		httpReq, err := http.NewRequestWithContext(reqCtx, method, req.URL, bodyReader)
		if err != nil {
			cancel()
			return "", nil, false, "EINVAL", err
		}
		hasContentType := false
		for k, v := range req.Headers {
			if strings.EqualFold(k, "content-type") {
				hasContentType = true
			}
			httpReq.Header.Set(k, v)
		}
		if req.BodyIsJson && !hasContentType {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		if httpReq.Header.Get("Accept") == "" {
			httpReq.Header.Set("Accept", "application/json")
		}

		resp, err := client.Do(httpReq)
		if err != nil {
			cancel()
			lastErr = err
			if strings.Contains(err.Error(), "EACCES:") {
				return "", nil, false, "EACCES", err
			}
			continue
		}
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, maxFetchRespBytes+1))
		_ = resp.Body.Close()
		cancel()
		if rerr != nil {
			lastErr = rerr
			continue
		}
		if len(raw) > maxFetchRespBytes {
			return "", nil, false, "EFBIG", fmt.Errorf("response exceeds %d byte limit", maxFetchRespBytes)
		}
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", nil, false, fmt.Sprintf("HTTP_%d", resp.StatusCode), fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		var parsed any
		if len(bytesTrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &parsed); err != nil {
				return "", nil, false, "EPARSE", fmt.Errorf("response is not valid JSON: %w", err)
			}
		}
		return mustJSON(map[string]any{"data": parsed}), nil, false, "", nil
	}

	if lastErr == nil {
		lastErr = errors.New("request failed")
	}
	return "", nil, false, "ENETWORK", lastErr
}

// ---- AI gateway implementations ----

type aiChatReq struct {
	Prompt      string           `json:"prompt"`
	System      string           `json:"system"`
	Messages    []map[string]any `json:"messages"`
	Model       string           `json:"model"`
	Temperature *float64         `json:"temperature"`
	MaxTokens   *int             `json:"maxTokens"`
	JsonMode    bool             `json:"jsonMode"`
}

func (h *appHost) buildAIChatBody(req aiChatReq, stream bool) ([]byte, error) {
	if h.gatewayURL == "" {
		return nil, errors.New("gatewayBaseURL is not configured for AI requests")
	}
	var msgs []map[string]any
	if len(req.Messages) > 0 {
		msgs = req.Messages
	} else {
		if strings.TrimSpace(req.System) != "" {
			msgs = append(msgs, map[string]any{"role": "system", "content": req.System})
		}
		msgs = append(msgs, map[string]any{"role": "user", "content": req.Prompt})
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = h.defaultMod
	}
	if model == "" {
		model = "default"
	}
	payload := map[string]any{
		"model":    model,
		"messages": msgs,
		"stream":   stream,
	}
	if req.Temperature != nil {
		payload["temperature"] = *req.Temperature
	}
	if req.MaxTokens != nil && *req.MaxTokens > 0 {
		payload["max_tokens"] = *req.MaxTokens
	}
	if req.JsonMode {
		payload["response_format"] = map[string]any{"type": "json_object"}
	}
	return json.Marshal(payload)
}

func (h *appHost) opAIComplete(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	if err := h.policy.CheckAI(); err != nil {
		return "", nil, false, "EACCES", err
	}
	var req aiChatReq
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	body, err := h.buildAIChatBody(req, false)
	if err != nil {
		return "", nil, false, "ECONFIG", err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, h.gatewayURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", nil, false, "EINVAL", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if h.gatewayTok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+h.gatewayTok)
	}
	resp, err := h.aiClient.Do(httpReq)
	if err != nil {
		return "", nil, false, "EAI", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFetchRespBytes))
	if err != nil {
		return "", nil, false, "EAI", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, false, fmt.Sprintf("HTTP_%d", resp.StatusCode), fmt.Errorf("AI gateway HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", nil, false, "EAI", fmt.Errorf("parse AI response: %w", err)
	}
	var text string
	if len(parsed.Choices) > 0 {
		text = parsed.Choices[0].Message.Content
	}
	return mustJSON(map[string]any{"text": text}), nil, false, "", nil
}

func (h *appHost) opAIStreamStart(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	if err := h.policy.CheckAI(); err != nil {
		return "", nil, false, "EACCES", err
	}
	var req aiChatReq
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	body, err := h.buildAIChatBody(req, true)
	if err != nil {
		return "", nil, false, "ECONFIG", err
	}

	sCtx, cancel := context.WithCancel(ctx)
	httpReq, err := http.NewRequestWithContext(sCtx, http.MethodPost, h.gatewayURL+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		cancel()
		return "", nil, false, "EINVAL", err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if h.gatewayTok != "" {
		httpReq.Header.Set("Authorization", "Bearer "+h.gatewayTok)
	}
	resp, err := h.aiStreamClient.Do(httpReq)
	if err != nil {
		cancel()
		return "", nil, false, "EAI", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		_ = resp.Body.Close()
		cancel()
		return "", nil, false, fmt.Sprintf("HTTP_%d", resp.StatusCode), fmt.Errorf("AI gateway HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}

	st := &aiStreamState{
		cancel: cancel,
		chunks: make(chan aiStreamChunk, 32),
	}
	h.streamsMu.Lock()
	h.streamSeq++
	streamID := fmt.Sprintf("ais_%d", h.streamSeq)
	h.streams[streamID] = st
	h.streamsMu.Unlock()

	go func() {
		defer resp.Body.Close()
		defer close(st.chunks)
		reader := bufio.NewReader(resp.Body)
		for {
			line, rerr := reader.ReadString('\n')
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if data == "[DONE]" {
					select {
					case st.chunks <- aiStreamChunk{Done: true}:
					case <-sCtx.Done():
					}
					return
				}
				var ev struct {
					Choices []struct {
						Delta struct {
							Content string `json:"content"`
						} `json:"delta"`
					} `json:"choices"`
				}
				if json.Unmarshal([]byte(data), &ev) == nil && len(ev.Choices) > 0 && ev.Choices[0].Delta.Content != "" {
					select {
					case st.chunks <- aiStreamChunk{Delta: ev.Choices[0].Delta.Content}:
					case <-sCtx.Done():
						return
					}
				}
			}
			if rerr != nil {
				if !errors.Is(rerr, io.EOF) && sCtx.Err() == nil {
					select {
					case st.chunks <- aiStreamChunk{Error: rerr.Error(), Done: true}:
					case <-sCtx.Done():
					}
					return
				}
				select {
				case st.chunks <- aiStreamChunk{Done: true}:
				case <-sCtx.Done():
				}
				return
			}
		}
	}()

	return mustJSON(map[string]any{"streamId": streamID}), nil, false, "", nil
}

func (h *appHost) opAIStreamNext(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		StreamID string `json:"streamId"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	h.streamsMu.Lock()
	st := h.streams[req.StreamID]
	h.streamsMu.Unlock()
	if st == nil {
		return mustJSON(aiStreamChunk{Done: true}), nil, false, "", nil
	}
	select {
	case chunk, ok := <-st.chunks:
		if !ok {
			return mustJSON(aiStreamChunk{Done: true}), nil, false, "", nil
		}
		return mustJSON(chunk), nil, false, "", nil
	case <-ctx.Done():
		return "", nil, false, "ABORT_ERR", ctx.Err()
	}
}

func (h *appHost) opAIStreamClose(argsJSON string) (string, []byte, bool, string, error) {
	var req struct {
		StreamID string `json:"streamId"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	h.streamsMu.Lock()
	st := h.streams[req.StreamID]
	delete(h.streams, req.StreamID)
	h.streamsMu.Unlock()
	if st != nil {
		st.cancel()
	}
	return `{"ok":true}`, nil, false, "", nil
}

// ---- Embedded unish shell execution ----

func (h *appHost) opShellRun(ctx context.Context, argsJSON string) (string, []byte, bool, string, error) {
	if err := h.policy.CheckShell(); err != nil {
		return "", nil, false, "EACCES", err
	}
	var req struct {
		Cmd       string            `json:"cmd"`
		CWD       string            `json:"cwd"`
		TimeoutMs int               `json:"timeoutMs"`
		Env       map[string]string `json:"env"`
		CallID    string            `json:"callId"`
	}
	if err := json.Unmarshal([]byte(argsJSON), &req); err != nil {
		return "", nil, false, "EINVAL", err
	}
	if strings.TrimSpace(req.Cmd) == "" {
		return "", nil, false, "EINVAL", errors.New("shell command is empty")
	}

	cwd := h.filesDir
	if strings.TrimSpace(req.CWD) != "" {
		resolved, err := h.policy.ResolveAppFilePath(req.CWD)
		if err != nil {
			return "", nil, false, "EACCES", err
		}
		realCWD, err := h.policy.CheckFSRead(resolved)
		if err != nil {
			return "", nil, false, "EACCES", err
		}
		cwd = realCWD
	}

	timeout := defaultShellTimeout
	if req.TimeoutMs > 0 {
		timeout = time.Duration(req.TimeoutMs) * time.Millisecond
		if timeout > maxShellTimeout {
			timeout = maxShellTimeout
		}
	}
	callCtx, cancelCall := h.callContext(ctx, req.CallID)
	defer cancelCall()
	runCtx, cancel := context.WithTimeout(callCtx, timeout)
	defer cancel()

	env := buildSafeAppShellEnv(req.Env)
	stdout := &cappedBuffer{max: maxShellOutputBytes}
	stderr := &cappedBuffer{max: maxShellOutputBytes}

	var exitCode int
	var execErr error
	finalCwd := cwd
	if h.shellExec != nil {
		exitCode, execErr = h.shellExec(runCtx, req.Cmd, cwd, env, strings.NewReader(""), stdout, stderr)
	} else {
		exitCode, finalCwd, execErr = runEmbeddedUnishWithCwd(runCtx, h.policy, req.Cmd, cwd, env, strings.NewReader(""), stdout, stderr)
	}
	if strings.TrimSpace(finalCwd) == "" {
		finalCwd = cwd
	}

	timedOut := errors.Is(runCtx.Err(), context.DeadlineExceeded)
	if !timedOut && errors.Is(runCtx.Err(), context.Canceled) {
		return "", nil, false, "ABORT_ERR", context.Canceled
	}
	if execErr != nil && !timedOut && exitCode == 0 {
		exitCode = 1
		if stderr.buf.Len() == 0 {
			_, _ = stderr.Write([]byte(execErr.Error()))
		}
	}
	return mustJSON(map[string]any{
		"exitCode": exitCode,
		"stdout":   stdout.String(),
		"stderr":   stderr.String(),
		"cwd":      finalCwd,
		"timedOut": timedOut,
	}), nil, false, "", nil
}

func runEmbeddedUnish(ctx context.Context, policy *AppPolicy, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	code, _, err := runEmbeddedUnishWithCwd(ctx, policy, cmd, cwd, env, stdin, stdout, stderr)
	return code, err
}

func runEmbeddedUnishWithCwd(ctx context.Context, policy *AppPolicy, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, string, error) {
	sysRoots := unishcli.SystemReadOnlyRoots(env, policy.appDir, policy.configDir, policy.rootDir, policy.daemonDataDir)
	selfExe, _ := os.Executable()
	var selfExeReal string
	if selfExe != "" {
		if r, err := canonicalOrParent(selfExe); err == nil {
			selfExeReal = r
		} else {
			selfExeReal = filepath.Clean(selfExe)
		}
	}
	hook := &appUnishHook{
		policy:      policy,
		sysRoots:    sysRoots,
		cwd:         cwd,
		selfExeReal: selfExeReal,
	}
	sess, err := unish.NewSession(
		unish.WithWorkDir(cwd),
		unish.WithInheritEnv(false),
		unish.WithEnv(env),
		unish.WithHook(hook),
	)
	if err != nil {
		return 1, cwd, err
	}
	defer func() { _ = sess.Close() }()

	res, execErr := sess.ExecWith(ctx, cmd, unish.ExecOptions{
		Stdin:  stdin,
		Stdout: stdout,
		Stderr: stderr,
	})
	finalCwd := cwd
	if res != nil && strings.TrimSpace(res.WorkDir) != "" {
		finalCwd = res.WorkDir
	} else if cur := strings.TrimSpace(sess.Cwd()); cur != "" {
		finalCwd = cur
	}
	if _, perr := policy.CheckFSRead(finalCwd); perr != nil {
		finalCwd = cwd
	}
	if res != nil {
		if execErr != nil && res.ExitCode == 0 {
			return 1, finalCwd, execErr
		}
		return res.ExitCode, finalCwd, execErr
	}
	if execErr != nil {
		return 1, finalCwd, execErr
	}
	return 0, finalCwd, nil
}

var (
	blockedAppShellInterpreters = map[string]bool{
		"sh": true, "bash": true, "zsh": true, "dash": true,
		"ash": true, "ksh": true, "csh": true, "tcsh": true, "fish": true,
		"cmd": true, "powershell": true, "pwsh": true,
		"wscript": true, "cscript": true, "mshta": true,
		"python": true, "python2": true, "python3": true, "py": true, "pypy": true, "pypy3": true,
		"node": true, "nodejs": true, "bun": true, "deno": true, "tsx": true, "ts-node": true,
		"perl": true, "ruby": true, "irb": true, "php": true,
		// External shell-escape host binaries (note: unish's built-in awk runs in-process without OpExec).
		"awk": true, "gawk": true, "nawk": true, "mawk": true,
		"busybox": true, "wsl": true, "lua": true, "tclsh": true,
		"expect": true, "socat": true, "sqlite3": true,
		"rundll32": true, "reg": true, "certutil": true,
	}

	blockedAppNetworkBinaries = map[string]bool{
		"curl": true, "wget": true, "nc": true, "ncat": true, "netcat": true,
		"ssh": true, "scp": true, "sftp": true, "ftp": true, "telnet": true,
	}

	dangerousAppShellEnvKeys = map[string]bool{
		"GIT_PAGER":             true,
		"GIT_SSH":               true,
		"GIT_SSH_COMMAND":       true,
		"GIT_EDITOR":            true,
		"GIT_SEQUENCE_EDITOR":   true,
		"GIT_EXTERNAL_DIFF":     true,
		"GIT_ASKPASS":           true,
		"GIT_EXEC_PATH":         true,
		"GIT_CONFIG_PARAMETERS": true,
		"GIT_CONFIG_COUNT":      true,
		"LD_PRELOAD":            true,
		"LD_LIBRARY_PATH":       true,
		"DYLD_INSERT_LIBRARIES": true,
		"DYLD_LIBRARY_PATH":     true,
		"DYLD_FRAMEWORK_PATH":   true,
		"NODE_OPTIONS":          true,
		"BASH_ENV":              true,
		"ENV":                   true,
		"IFS":                   true,
	}
)

func isDangerousAppShellEnvKey(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	if upper == "" {
		return false
	}
	if dangerousAppShellEnvKeys[upper] {
		return true
	}
	if strings.HasPrefix(upper, "GIT_CONFIG_KEY_") || strings.HasPrefix(upper, "GIT_CONFIG_VALUE_") {
		return true
	}
	return false
}

type appUnishHook struct {
	policy      *AppPolicy
	sysRoots    []string
	cwd         string
	selfExeReal string
}

func normalizeExecBinStem(raw string) string {
	base := strings.ToLower(filepath.Base(strings.TrimSpace(raw)))
	for _, ext := range []string{".exe", ".cmd", ".bat", ".com"} {
		base = strings.TrimSuffix(base, ext)
	}
	return base
}

func isBlockedAppInterpreter(bin string) bool {
	stem := normalizeExecBinStem(bin)
	if stem == "" {
		return false
	}
	if blockedAppShellInterpreters[stem] {
		return true
	}
	if strings.HasPrefix(stem, "python3.") || strings.HasPrefix(stem, "python2.") || strings.HasPrefix(stem, "lua5.") {
		return true
	}
	return false
}

func isNetworkBinary(bin string) bool {
	return blockedAppNetworkBinaries[normalizeExecBinStem(bin)]
}

func (u *appUnishHook) networkDenied() bool {
	return !u.policy.caps.Network.AllowAllHttps &&
		!u.policy.caps.Network.LocalNetwork &&
		len(u.policy.caps.Network.Domains) == 0
}

func (u *appUnishHook) resolveExecArgPath(workDir, candidate string) string {
	s := stripWindowsExtendedPrefix(strings.TrimSpace(candidate))
	if s == "" {
		return ""
	}
	s = expandTildePath(s)
	if filepath.IsAbs(s) {
		return filepath.Clean(s)
	}
	base := workDir
	if base == "" {
		base = u.cwd
	}
	if base == "" {
		base = u.policy.filesDir
	}
	return filepath.Clean(filepath.Join(base, filepath.FromSlash(s)))
}

func looksLikePathArg(s string) bool {
	if s == "" || s == "-" {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return false
	}
	if s == ".." || s == "~" || strings.HasPrefix(s, "~/") || strings.HasPrefix(s, `~\`) {
		return true
	}
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") ||
		strings.HasPrefix(s, `.\`) || strings.HasPrefix(s, `..\`) {
		return true
	}
	if len(s) >= 2 && isASCIIAlpha(s[0]) && s[1] == ':' {
		return true
	}
	if !strings.HasPrefix(s, "-") && (strings.ContainsRune(s, '/') || strings.ContainsRune(s, '\\')) {
		return true
	}
	return false
}

func isNullDevArg(s string) bool {
	lower := strings.ToLower(strings.TrimSpace(s))
	return lower == "/dev/null" || (runtime.GOOS == "windows" && (lower == "nul" || lower == `\\.\nul`))
}

func (u *appUnishHook) checkExecArgCandidate(workDir, cand string, enforcePolicyIfPath bool) error {
	c := strings.TrimSpace(cand)
	if c == "" || isNullDevArg(c) {
		return nil
	}
	if runtime.GOOS == "windows" && hasWindowsADS(c) {
		return fmt.Errorf("EACCES: shell exec argument %q uses forbidden NTFS ADS", cand)
	}
	// Check protected daemon/meta paths whenever the candidate looks like a path
	// OR matches a protected filename / .meta token.
	baseNorm := normalizeBaseForSecretMatch(filepath.Base(stripWindowsExtendedPrefix(c)))
	isPathLike := looksLikePathArg(c)
	isProtectedName := alwaysProtectedFileNames[baseNorm] || daemonDirProtectedFileNames[baseNorm] || baseNorm == ".meta"

	if isPathLike || isProtectedName {
		resolved := u.resolveExecArgPath(workDir, c)
		realP, err := canonicalOrParent(resolved)
		if err != nil {
			if isPathLike || isProtectedName {
				return fmt.Errorf("EACCES: shell exec argument %q cannot be resolved: %w", cand, err)
			}
		} else {
			if isUnderPath(u.policy.metaDirReal, realP) || isAnyAppMetaPath(realP) || isAnyAppMetaPath(resolved) ||
				u.policy.isOwnAppDBPath(realP) || u.policy.isOwnAppDBPath(resolved) ||
				u.policy.isProtectedIndirectPath(realP, false) || u.policy.isProtectedIndirectPath(resolved, false) {
				return fmt.Errorf("EACCES: shell exec argument %q targets protected path", cand)
			}
			if enforcePolicyIfPath && isPathLike {
				if _, perr := u.policy.CheckFSRead(resolved); perr != nil {
					return fmt.Errorf("EACCES: shell exec path argument %q is outside app policy", cand)
				}
			}
		}
		return nil
	}

	// Non-flag bare token: if it resolves to an existing entry (especially a symlink)
	// inside workDir, verify its canonical target against AppPolicy so symlinks
	// inside the sandbox cannot be used to read outside via external binaries.
	if !strings.HasPrefix(c, "-") {
		resolved := u.resolveExecArgPath(workDir, c)
		if _, lerr := os.Lstat(resolved); lerr == nil {
			if _, perr := u.policy.CheckFSRead(resolved); perr != nil {
				return fmt.Errorf("EACCES: shell exec target %q escapes app policy", cand)
			}
		}
	}
	return nil
}

func (u *appUnishHook) isUnderSysRoots(realPath string) bool {
	for _, sr := range u.sysRoots {
		if isUnderPath(sr, realPath) {
			return true
		}
	}
	return false
}

func (u *appUnishHook) checkExecBinary(workDir, bin string) error {
	trimmed := strings.TrimSpace(bin)
	if trimmed == "" {
		return nil
	}
	if isBlockedAppInterpreter(trimmed) {
		return fmt.Errorf("EACCES: executing unjailed interpreter/shell %q is denied for apps", trimmed)
	}
	if isNetworkBinary(trimmed) && u.networkDenied() {
		return fmt.Errorf("EACCES: executing network binary %q is denied (network capability not granted)", trimmed)
	}
	hasSep := strings.ContainsAny(trimmed, `/\`)
	lookupTarget := trimmed
	if hasSep && !filepath.IsAbs(trimmed) {
		lookupTarget = u.resolveExecArgPath(workDir, trimmed)
	}
	realB, err := canonicalOrParent(lookupTarget)
	if err != nil {
		if hasSep {
			return fmt.Errorf("EACCES: executing binary %q cannot be resolved: %w", trimmed, err)
		}
		return nil
	}
	if u.selfExeReal != "" && isSamePath(realB, u.selfExeReal) {
		return fmt.Errorf("EACCES: executing daemon binary %q is denied for apps", trimmed)
	}
	if isBlockedAppInterpreter(realB) {
		return fmt.Errorf("EACCES: executing unjailed interpreter/shell %q is denied for apps", trimmed)
	}
	if isNetworkBinary(realB) && u.networkDenied() {
		return fmt.Errorf("EACCES: executing network binary %q is denied (network capability not granted)", trimmed)
	}
	if isUnderPath(u.policy.metaDirReal, realB) || isAnyAppMetaPath(realB) || u.policy.isOwnAppDBPath(realB) || u.policy.isProtectedIndirectPath(realB, false) {
		return fmt.Errorf("EACCES: exec of protected path %q is denied", trimmed)
	}
	if hasSep {
		// Restrict path-specified executable binaries strictly to read-only sysRoots
		// (never allow executing binaries dropped into writable paths like /tmp/h even in full-pc mode).
		if !u.isUnderSysRoots(realB) {
			return fmt.Errorf("EACCES: executing binary %q outside read-only system roots is denied", trimmed)
		}
	}
	return nil
}

func isDangerousAppGitConfigKV(kv string) bool {
	s := strings.ToLower(strings.TrimSpace(kv))
	if s == "" {
		return true
	}
	key := s
	if eq := strings.IndexByte(s, '='); eq >= 0 {
		key = strings.TrimSpace(s[:eq])
	}
	for _, exact := range []string{
		"core.pager",
		"core.editor",
		"core.sshcommand",
		"core.fsmonitor",
		"core.hookspath",
		"core.askpass",
		"diff.external",
		"credential.helper",
		"sequence.editor",
	} {
		if key == exact {
			return true
		}
	}
	for _, prefix := range []string{
		"alias.",
		"pager.",
		"filter.",
		"include.",
		"includeif.",
		"gpg.",
		"credential.",
	} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for _, substr := range []string{
		".command",
		".driver",
		".cmd",
		"sshcommand",
		"fsmonitor",
		"hookspath",
		"textconv",
		"uploadpack",
		"receivepack",
		"askpass",
	} {
		if strings.Contains(key, substr) {
			return true
		}
	}
	return false
}

func checkAppGitExecArgs(argv []string) error {
	for i := 1; i < len(argv); i++ {
		a := strings.TrimSpace(argv[i])
		if a == "--" {
			break
		}
		if a == "-c" {
			if i+1 >= len(argv) {
				return errors.New("EACCES: git -c without argument is denied for apps")
			}
			i++
			if isDangerousAppGitConfigKV(argv[i]) {
				return fmt.Errorf("EACCES: git -c %q overrides executable git hooks/helpers and is denied for apps", argv[i])
			}
			continue
		}
		if strings.HasPrefix(a, "-c") && len(a) > 2 {
			cfgVal := a[2:]
			if isDangerousAppGitConfigKV(cfgVal) {
				return fmt.Errorf("EACCES: git -c %q overrides executable git hooks/helpers and is denied for apps", cfgVal)
			}
			continue
		}
		if a == "--config-env" {
			if i+1 >= len(argv) {
				return errors.New("EACCES: git --config-env without argument is denied for apps")
			}
			i++
			if isDangerousAppGitConfigKV(argv[i]) {
				return fmt.Errorf("EACCES: git --config-env %q overrides executable git hooks/helpers and is denied for apps", argv[i])
			}
			continue
		}
		if strings.HasPrefix(a, "--config-env=") {
			cfgVal := strings.TrimPrefix(a, "--config-env=")
			if isDangerousAppGitConfigKV(cfgVal) {
				return fmt.Errorf("EACCES: git --config-env=%q overrides executable git hooks/helpers and is denied for apps", cfgVal)
			}
			continue
		}
		if a == "--exec-path" || strings.HasPrefix(a, "--exec-path=") {
			return fmt.Errorf("EACCES: git %q overrides executable helper path and is denied for apps", a)
		}
		// Stop inspecting global git flags once the subcommand token is reached.
		if a == "-C" || a == "--git-dir" || a == "--work-tree" || a == "--namespace" || a == "--super-prefix" || a == "--list-cmds" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			break
		}
	}
	return nil
}

// unwrapDelegatorCommand inspects wrapper binaries (env, xargs, nohup, nice,
// timeout, stdbuf, setsid), blocks dangerous wrapper flags (such as env -S /
// --split-string or dangerous env overrides), and returns the delegated argv slice.
func (u *appUnishHook) unwrapDelegatorCommand(workDir, bin string, argv []string) (string, []string, bool, error) {
	stem := normalizeExecBinStem(bin)
	if len(argv) <= 1 {
		return "", nil, false, nil
	}
	switch stem {
	case "env":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if a == "-S" || a == "--split-string" || strings.HasPrefix(a, "--split-string=") {
				return "", nil, false, fmt.Errorf("EACCES: env %q is denied for apps", a)
			}
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && len(a) > 1 {
				if strings.ContainsRune(a[1:], 'S') {
					return "", nil, false, fmt.Errorf("EACCES: env %q is denied for apps", a)
				}
				if (a == "-u" || a == "-C" || a == "-P" || a == "-a") && i+1 < len(argv) {
					i += 2
					continue
				}
				i++
				continue
			}
			if strings.HasPrefix(a, "--") {
				if (a == "--unset" || a == "--chdir" || a == "--argv0" ||
					a == "--block-signal" || a == "--default-signal" ||
					a == "--ignore-signal" || a == "--list-signal-handling") && i+1 < len(argv) {
					i += 2
					continue
				}
				i++
				continue
			}
			if eq := strings.IndexByte(a, '='); eq > 0 {
				if isDangerousAppShellEnvKey(a[:eq]) {
					return "", nil, false, fmt.Errorf("EACCES: env assignment %q is denied for apps", a[:eq])
				}
				i++
				continue
			}
			break
		}
		if i < len(argv) {
			return argv[i], argv[i:], true, nil
		}
		return "", nil, false, nil

	case "nohup", "setsid":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i < len(argv) {
			return argv[i], argv[i:], true, nil
		}
		return "", nil, false, nil

	case "nice":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if (a == "-n" || a == "--adjustment") && i+1 < len(argv) {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i < len(argv) {
			return argv[i], argv[i:], true, nil
		}
		return "", nil, false, nil

	case "timeout":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if (a == "-k" || a == "--kill-after" || a == "-s" || a == "--signal") && i+1 < len(argv) {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		// Skip the <DURATION> positional argument.
		if i+1 < len(argv) {
			return argv[i+1], argv[i+1:], true, nil
		}
		return "", nil, false, nil

	case "stdbuf":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if (a == "-i" || a == "-o" || a == "-e" || a == "--input" || a == "--output" || a == "--error") && i+1 < len(argv) {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i < len(argv) {
			return argv[i], argv[i:], true, nil
		}
		return "", nil, false, nil

	case "xargs":
		i := 1
		for i < len(argv) {
			a := argv[i]
			if a == "--" {
				i++
				break
			}
			if (a == "-a" || a == "--arg-file") && i+1 < len(argv) {
				if err := u.checkExecArgCandidate(workDir, argv[i+1], true); err != nil {
					return "", nil, false, err
				}
				i += 2
				continue
			}
			if (a == "-d" || a == "--delimiter" ||
				a == "-E" || a == "--eof" ||
				a == "-I" || a == "--replace" ||
				a == "-L" || a == "--max-lines" ||
				a == "-n" || a == "--max-args" ||
				a == "-P" || a == "--max-procs" ||
				a == "-s" || a == "--max-chars" ||
				a == "-R" || a == "-J" || a == "--process-slot-var") && i+1 < len(argv) {
				i += 2
				continue
			}
			if strings.HasPrefix(a, "-") {
				i++
				continue
			}
			break
		}
		if i < len(argv) {
			return argv[i], argv[i:], true, nil
		}
		return "", nil, false, nil
	}
	return "", nil, false, nil
}

func (u *appUnishHook) checkOpExec(req unish.AccessRequest) error {
	if err := u.policy.CheckShell(); err != nil {
		return err
	}
	workDir := req.WorkDir
	if workDir == "" {
		workDir = u.cwd
	}

	bin := strings.TrimSpace(req.Binary)
	if bin == "" && len(req.Argv) > 0 {
		bin = strings.TrimSpace(req.Argv[0])
	}
	if err := u.checkExecBinary(workDir, bin); err != nil {
		return err
	}
	if len(req.Argv) > 0 && req.Argv[0] != "" && req.Argv[0] != bin {
		if err := u.checkExecBinary(workDir, req.Argv[0]); err != nil {
			return err
		}
	}

	// Unwrap chained delegators (env, xargs, nohup, nice, timeout, stdbuf, setsid)
	// and validate every delegated binary + git subshell hooks.
	effBin := bin
	effArgv := req.Argv
	if len(effArgv) == 0 && bin != "" {
		effArgv = []string{bin}
	}
	for depth := 0; depth < 10; depth++ {
		nextBin, nextArgv, unwrapped, err := u.unwrapDelegatorCommand(workDir, effBin, effArgv)
		if err != nil {
			return err
		}
		if !unwrapped {
			break
		}
		if err := u.checkExecBinary(workDir, nextBin); err != nil {
			return err
		}
		effBin = nextBin
		effArgv = nextArgv
	}

	if normalizeExecBinStem(effBin) == "git" {
		if err := checkAppGitExecArgs(effArgv); err != nil {
			return err
		}
	}

	netBin := isNetworkBinary(bin) || isNetworkBinary(effBin)
	for idx, rawArg := range req.Argv {
		if idx == 0 {
			continue
		}
		// If network binary is allowed (network granted), still enforce URL policy on http(s) args.
		if netBin {
			lower := strings.ToLower(strings.TrimSpace(rawArg))
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
				if err := u.policy.CheckNetworkURL(rawArg); err != nil {
					return err
				}
			}
		}
		if err := u.checkExecArgCandidate(workDir, rawArg, true); err != nil {
			return err
		}
		// Inspect `--flag=value` / `key=path` RHS values as well.
		if eq := strings.IndexByte(rawArg, '='); eq > 0 && eq+1 < len(rawArg) {
			rhs := rawArg[eq+1:]
			if netBin {
				lowerRHS := strings.ToLower(strings.TrimSpace(rhs))
				if strings.HasPrefix(lowerRHS, "http://") || strings.HasPrefix(lowerRHS, "https://") {
					if err := u.policy.CheckNetworkURL(rhs); err != nil {
						return err
					}
				}
			}
			if err := u.checkExecArgCandidate(workDir, rhs, true); err != nil {
				return err
			}
		}
	}
	return nil
}

func (u *appUnishHook) CheckAccess(_ context.Context, req unish.AccessRequest) error {
	switch req.Op {
	case unish.OpRead, unish.OpList, unish.OpStat, unish.OpChdir:
		p := req.Path
		if p == "" {
			p = req.RawPath
		}
		if p == "" {
			return nil
		}
		if _, err := u.policy.CheckFSRead(p); err == nil {
			return nil
		}
		// Allow read-only system binary/library roots for PATH lookups.
		if realP, err := canonicalOrParent(p); err == nil {
			for _, sr := range u.sysRoots {
				if isUnderPath(sr, realP) && !u.policy.isProtectedIndirectPath(realP, false) {
					return nil
				}
			}
		}
		return fmt.Errorf("EACCES: shell %s denied for %q", req.Op, p)
	case unish.OpWrite, unish.OpDelete, unish.OpLink:
		p := req.Path
		if p == "" {
			p = req.RawPath
		}
		if _, err := u.policy.CheckFSWrite(p); err != nil {
			return err
		}
		if req.TargetPath != "" {
			if _, err := u.policy.CheckFSWrite(req.TargetPath); err != nil {
				return err
			}
		}
		return nil
	case unish.OpNetConnect:
		addr := req.Host
		if req.Port > 0 {
			addr = net.JoinHostPort(req.Host, strconv.Itoa(req.Port))
		}
		return u.policy.CheckDialTarget(addr, addr)
	case unish.OpNetListen:
		return errors.New("EACCES: listening on network sockets is denied for apps")
	case unish.OpProc:
		return errors.New("EACCES: host process inspection/signaling is denied for apps")
	case unish.OpExec:
		return u.checkOpExec(req)
	default:
		return nil
	}
}

func (u *appUnishHook) DialContext(ctx context.Context, _, network, address string) (net.Conn, error) {
	if err := u.policy.CheckDialTarget(address, address); err != nil {
		return nil, err
	}
	return u.policy.SafeDialContext(ctx, network, address)
}

func (u *appUnishHook) Listen(_ context.Context, _, _, _ string) (net.Listener, error) {
	return nil, errors.New("EACCES: listening on network sockets is denied for apps")
}

func (u *appUnishHook) ListenPacket(_ context.Context, _, _, _ string) (net.PacketConn, error) {
	return nil, errors.New("EACCES: listening on network sockets is denied for apps")
}

func buildSafeAppShellEnv(extra map[string]string) []string {
	allowPass := map[string]bool{
		"PATH": true, "LANG": true, "LC_ALL": true, "TZ": true,
		"SYSTEMROOT": true, "WINDIR": true, "COMSPEC": true, "PATHEXT": true,
	}
	merged := make(map[string]string)
	for _, kv := range os.Environ() {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		k, v := kv[:eq], kv[eq+1:]
		upper := strings.ToUpper(k)
		if allowPass[upper] && !isDangerousAppShellEnvKey(upper) {
			merged[k] = v
		}
	}
	for k, v := range extra {
		upper := strings.ToUpper(strings.TrimSpace(k))
		if upper == "" || strings.HasPrefix(upper, "__INDIRECT_") || strings.HasPrefix(upper, "INDIRECT_APP_") || isDangerousAppShellEnvKey(upper) {
			continue
		}
		merged[k] = v
	}
	out := make([]string, 0, len(merged))
	for k, v := range merged {
		out = append(out, k+"="+v)
	}
	sort.Strings(out)
	return out
}

type cappedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rem := c.max - c.buf.Len()
	if rem > 0 {
		if len(p) <= rem {
			_, _ = c.buf.Write(p)
		} else {
			_, _ = c.buf.Write(p[:rem])
			c.truncated = true
		}
	} else {
		c.truncated = true
	}
	return len(p), nil
}

func (c *cappedBuffer) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.truncated {
		return c.buf.String() + "\n...(output truncated)"
	}
	return c.buf.String()
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
