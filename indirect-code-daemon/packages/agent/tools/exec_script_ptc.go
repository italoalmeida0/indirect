package tools

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/qjs"
)

const (
	defaultPTCTimeout     = 30 * time.Second
	defaultPTCMemoryLimit = 64 << 20 // 64 MiB
	defaultPTCMaxCalls    = 100
	maxPTCRPCInputBytes   = 4 << 20 // 4 MiB
)

// PTCOptions configures the in-process pure-QuickJS Programmatic Tool Calling
// (PTC) mode inside ExecScriptTool. When wired by the daemon (e.g. turn_worker),
// scripts routed to PTC execute in a fresh restricted QuickJS VM with zero OS,
// filesystem, process, network, or dynamic-code access, calling ONLY the real
// sandboxed read-only tools exposed on the `tools` global.
type PTCOptions struct {
	Read           core.Tool
	Search         core.Tool
	Glob           core.Tool
	Inspect        core.Tool
	SessionHistory core.Tool

	// CheckReadPolicy, when set, is invoked before every nested tools.<name>(args)
	// call so turn-level policy / BeforeToolExecute checks are strictly enforced.
	CheckReadPolicy func(ctx context.Context, toolName string, args json.RawMessage) error

	// OnToolCalled, when set, is invoked after every nested tools.<name>(args)
	// call finishes so file tracking, compacted advisories, and telemetry stay exact.
	OnToolCalled func(ctx context.Context, toolName string, args json.RawMessage, res core.ToolResult, err error)

	// Timeout bounds one in-process PTC execution (default 30s).
	Timeout time.Duration
	// MemoryLimit bounds the QuickJS heap in bytes (default 64 MiB).
	MemoryLimit int
	// MaxToolCalls caps nested tools.<name>() invocations per execution (default 100).
	MaxToolCalls int
	// BrainDir overrides ExecScriptTool.BrainDir for arrival_spill when non-empty.
	BrainDir string
}

var (
	rePTCToolDot     = regexp.MustCompile(`\btools\s*\.\s*(?:read|search|glob|inspect|session_history)\b`)
	rePTCToolBracket = regexp.MustCompile(`\btools\s*\[\s*['"](?:read|search|glob|inspect|session_history)['"]\s*\]`)

	reOSDollarTemplate = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_])\$` + "`")
	reOSDollarCall     = regexp.MustCompile(`(?:^|[^a-zA-Z0-9_])\$\s*(?:\.|\()`)
	reOSRequire        = regexp.MustCompile(`\brequire\s*\(`)
	reOSImport         = regexp.MustCompile(`(?:^|[;{}\r\n])\s*import(?:\s+|\s*[\{\*\('"])`)
	reOSChildProcess   = regexp.MustCompile(`\bchild_process\b`)
	reOSFS             = regexp.MustCompile(`\bfs\s*\.`)
	reOSProcess        = regexp.MustCompile(`\bprocess\s*\.`)
	reOSFetch          = regexp.MustCompile(`\bfetch\s*\(`)
	reOSTimers         = regexp.MustCompile(`\b(?:setTimeout|setInterval|setImmediate)\s*\(`)
)

// stripJSComments replaces // and /* */ comments with spaces (preserving newlines
// and leaving string/template literals intact).
func stripJSComments(src string) string {
	b := []byte(src)
	n := len(b)
	for i := 0; i < n; {
		c := b[i]
		if c == '/' && i+1 < n && b[i+1] == '/' {
			b[i], b[i+1] = ' ', ' '
			i += 2
			for i < n && b[i] != '\n' {
				if b[i] != '\r' {
					b[i] = ' '
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && b[i+1] == '*' {
			b[i], b[i+1] = ' ', ' '
			i += 2
			for i < n {
				if b[i] == '*' && i+1 < n && b[i+1] == '/' {
					b[i], b[i+1] = ' ', ' '
					i += 2
					break
				}
				if b[i] != '\n' && b[i] != '\r' {
					b[i] = ' '
				}
				i++
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			for i < n {
				if b[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if b[i] == quote {
					i++
					break
				}
				i++
			}
			continue
		}
		i++
	}
	return string(b)
}

// stripJSCommentsAndStrings replaces comments and string/template contents with
// spaces while keeping surrounding quotes/backticks so `$` template tags remain
// recognizable if needed.
func stripJSCommentsAndStrings(src string) string {
	b := []byte(src)
	n := len(b)
	for i := 0; i < n; {
		c := b[i]
		if c == '/' && i+1 < n && b[i+1] == '/' {
			b[i], b[i+1] = ' ', ' '
			i += 2
			for i < n && b[i] != '\n' {
				if b[i] != '\r' {
					b[i] = ' '
				}
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && b[i+1] == '*' {
			b[i], b[i+1] = ' ', ' '
			i += 2
			for i < n {
				if b[i] == '*' && i+1 < n && b[i+1] == '/' {
					b[i], b[i+1] = ' ', ' '
					i += 2
					break
				}
				if b[i] != '\n' && b[i] != '\r' {
					b[i] = ' '
				}
				i++
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote := c
			i++
			for i < n {
				if b[i] == '\\' && i+1 < n {
					if b[i] != '\n' && b[i] != '\r' {
						b[i] = ' '
					}
					if b[i+1] != '\n' && b[i+1] != '\r' {
						b[i+1] = ' '
					}
					i += 2
					continue
				}
				if b[i] == quote {
					i++
					break
				}
				if b[i] != '\n' && b[i] != '\r' {
					b[i] = ' '
				}
				i++
			}
			continue
		}
		i++
	}
	return string(b)
}

func codeReferencesPTCTools(code string) bool {
	noComments := stripJSComments(code)
	if rePTCToolBracket.MatchString(noComments) {
		return true
	}
	noStrings := stripJSCommentsAndStrings(code)
	return rePTCToolDot.MatchString(noStrings)
}

func codeUsesOSOrNodeGlobals(code string) bool {
	noStrings := stripJSCommentsAndStrings(code)
	return reOSDollarTemplate.MatchString(noStrings) ||
		reOSDollarCall.MatchString(noStrings) ||
		reOSRequire.MatchString(noStrings) ||
		reOSImport.MatchString(noStrings) ||
		reOSChildProcess.MatchString(noStrings) ||
		reOSFS.MatchString(noStrings) ||
		reOSProcess.MatchString(noStrings) ||
		reOSFetch.MatchString(noStrings) ||
		reOSTimers.MatchString(noStrings)
}

// shouldRoutePTC reports whether a run_code invocation should run in the
// fast in-process read-only pure-QuickJS PTC engine rather than spawning a full
// Node.js/shell runner process.
func (t *ExecScriptTool) shouldRoutePTC(a ExecScriptArgs) bool {
	if t != nil && t.ReadOnlyMode {
		return true
	}
	if a.ReadOnly {
		return true
	}
	if a.Background {
		return false
	}
	if a.Stdin != "" || len(a.Env) > 0 {
		return false
	}
	return codeReferencesPTCTools(a.Code) && !codeUsesOSOrNodeGlobals(a.Code)
}

type ptcRPCRequest struct {
	Tool string          `json:"tool"`
	Args json.RawMessage `json:"args"`
}

type ptcRPCResponse struct {
	OK    bool   `json:"ok"`
	Text  string `json:"text,omitempty"`
	Error string `json:"error,omitempty"`
}

func generatePTCNonce() (string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf[:]), nil
}

func sameDirPath(a, b string) bool {
	ca := filepath.Clean(normalizePlatformPath(a))
	cb := filepath.Clean(normalizePlatformPath(b))
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func (t *ExecScriptTool) resolvePTCToolMap(cwd string) map[string]core.Tool {
	var readT, searchT, globT, inspectT, histT core.Tool
	if t.PTC != nil {
		readT = t.PTC.Read
		searchT = t.PTC.Search
		globT = t.PTC.Glob
		inspectT = t.PTC.Inspect
		histT = t.PTC.SessionHistory
	}
	if readT == nil {
		readT = &ReadTool{
			CWD:         cwd,
			Sandbox:     t.Sandbox,
			BrainDir:    t.BrainDir,
			FileTracker: t.FileTracker,
		}
	}
	if searchT == nil {
		searchT = &SearchTool{CWD: cwd, Sandbox: t.Sandbox}
	}
	if globT == nil {
		globT = &GlobTool{CWD: cwd, Sandbox: t.Sandbox}
	}
	if inspectT == nil {
		inspectT = &InspectTool{CWD: cwd, Sandbox: t.Sandbox}
	}
	out := map[string]core.Tool{
		"read":    readT,
		"search":  searchT,
		"glob":    globT,
		"inspect": inspectT,
	}
	if histT != nil {
		out["session_history"] = histT
	}
	return out
}

func extractToolResultText(res core.ToolResult) string {
	var parts []string
	for _, c := range res.Content {
		if tb, ok := c.(provider.TextBlock); ok {
			parts = append(parts, tb.Text)
		}
	}
	return strings.Join(parts, "\n")
}

func buildPTCWrapperScript(userCode, nonce string) (string, error) {
	codeJSON, err := json.Marshal(userCode)
	if err != nil {
		return "", err
	}
	nonceJSON, err := json.Marshal("__ptc_rpc__ " + nonce)
	if err != nil {
		return "", err
	}
	// Runs as a .cjs script (is_esm = 0, wrapped by QuickJS in an async CJS
	// function). We capture the few host primitives we need inside a private
	// lexical closure, compile the user code with AsyncFunction BEFORE removing
	// dynamic-code constructors, scrub EVERY host/OS/builtin/dynamic-code global
	// and prototype constructor, and then invoke the compiled user function.
	return fmt.Sprintf(`(async function () {
  const _require = require;
  const _getBuiltinModule = process.getBuiltinModule;
  const _spawnSync = _require("node:child_process").spawnSync;
  const _writeOut = process.stdout.write.bind(process.stdout);
  const _writeErr = process.stderr.write.bind(process.stderr);
  const _JSONStringify = JSON.stringify;
  const _JSONParse = JSON.parse;
  const _ObjectKeys = Object.keys;
  const _ObjectGetOwnPropertyNames = Object.getOwnPropertyNames;
  const _ObjectFreeze = Object.freeze;
  const _ObjectCreate = Object.create;
  const _ObjectGetPrototypeOf = Object.getPrototypeOf;
  const _ObjectGetOwnPropertyDescriptor = Object.getOwnPropertyDescriptor;
  const _ObjectDefineProperty = Object.defineProperty;
  const _ArrayIsArray = Array.isArray;
  const _Set = Set;
  const _Error = Error;
  const _AsyncFunction = _ObjectGetPrototypeOf(async function () {}).constructor;
  function _freezeCopy(raw) {
    const box = _ObjectCreate(null);
    const keys = _ObjectKeys(raw);
    for (let i = 0; i < keys.length; i++) {
      box[keys[i]] = raw[keys[i]];
    }
    return _ObjectFreeze(box);
  }
  let _mnemonistCache = null;
  const _loadMnemonist = function () {
    if (!_mnemonistCache) _mnemonistCache = _freezeCopy(_getBuiltinModule("mnemonist"));
    return _mnemonistCache;
  };
  let _obliteratorCache = null;
  const _loadObliterator = function () {
    if (!_obliteratorCache) _obliteratorCache = _freezeCopy(_getBuiltinModule("obliterator"));
    return _obliteratorCache;
  };
  let _pandemoniumCache = null;
  const _loadPandemonium = function () {
    if (!_pandemoniumCache) _pandemoniumCache = _freezeCopy(_getBuiltinModule("pandemonium"));
    return _pandemoniumCache;
  };
  let _graphologyCache = null;
  const _loadGraphology = function () {
    if (!_graphologyCache) {
      const core = _getBuiltinModule("graphology");
      const lib = _getBuiltinModule("graphology-library");
      const box = _ObjectCreate(null);
      box.Graph = core;
      const coreKeys = _ObjectKeys(core);
      for (let i = 0; i < coreKeys.length; i++) {
        box[coreKeys[i]] = core[coreKeys[i]];
      }
      const libKeys = _ObjectKeys(lib);
      for (let i = 0; i < libKeys.length; i++) {
        box[libKeys[i]] = lib[libKeys[i]];
      }
      _graphologyCache = _ObjectFreeze(box);
    }
    return _graphologyCache;
  };
  let _talismanCache = null;
  const _loadTalisman = function () {
    if (!_talismanCache) _talismanCache = _freezeCopy(_getBuiltinModule("talisman"));
    return _talismanCache;
  };
  const _rpcCmd = %s;
  const _userSource = %s;

  // Scrub every built-in module and host surface before running user code.
  function _lockdown() {
    const _denyBuiltin = function () {
      throw new _Error("EACCES: builtin module disabled in read-only script sandbox");
    };
    const _seen = new _Set();
    function _poisonMod(obj) {
      if (!obj || (typeof obj !== "object" && typeof obj !== "function")) return;
      if (_seen.has(obj)) return;
      _seen.add(obj);
      let keys;
      try { keys = _ObjectGetOwnPropertyNames(obj); } catch (_) { return; }
      for (let i = 0; i < keys.length; i++) {
        const k = keys[i];
        if (k === "prototype" || k === "length" || k === "name" ||
            k === "_events" || k === "_eventsCount" || k === "_maxListeners") continue;
        const desc = _ObjectGetOwnPropertyDescriptor(obj, k);
        if (!desc) continue;
        if (desc.value && typeof desc.value === "object" &&
            (k === "promises" || k === "posix" || k === "win32" || k === "types" || k === "web" || k === "strict")) {
          _poisonMod(desc.value);
        }
        if (desc.configurable) {
          try {
            _ObjectDefineProperty(obj, k, {
              get: _denyBuiltin,
              set: _denyBuiltin,
              enumerable: true,
              configurable: false
            });
          } catch (_) {}
        } else if (desc.writable) {
          try { obj[k] = undefined; } catch (_) {}
        }
      }
    }
    const builtinNames = [
      "sh", "indirect:sh",
      "fs", "fs/promises", "child_process", "vm", "worker_threads",
      "process", "os", "net", "http", "https", "http2", "tls",
      "dns", "dns/promises", "dgram", "cluster", "inspector", "module",
      "readline", "readline/promises",
      "stream", "stream/promises", "stream/web", "stream/consumers",
      "timers", "timers/promises", "perf_hooks", "async_hooks",
      "crypto", "zlib", "path", "path/posix", "path/win32",
      "util", "util/types", "assert", "assert/strict", "events",
      "url", "querystring", "buffer", "string_decoder", "tty",
      "constants", "v8", "test", "diagnostics_channel", "punycode",
      "console", "sys"
    ];
    try {
      const modPkg = _require("node:module");
      if (modPkg && _ArrayIsArray(modPkg.builtinModules)) {
        for (let i = 0; i < modPkg.builtinModules.length; i++) {
          builtinNames.push(modPkg.builtinModules[i]);
        }
      }
    } catch (_) {}
    for (let i = 0; i < builtinNames.length; i++) {
      const bn = builtinNames[i];
      if (typeof bn === "string" && (
        bn === "mnemonist" || bn.startsWith("mnemonist/") ||
        bn === "obliterator" || bn.startsWith("obliterator/") ||
        bn === "pandemonium" || bn.startsWith("pandemonium/") ||
        bn === "graphology" || bn.startsWith("graphology/") || bn.startsWith("graphology-") ||
        bn === "talisman" || bn.startsWith("talisman/")
      )) continue;
      try {
        const m = _require(bn);
        _poisonMod(m);
      } catch (_) {}
    }
    const dropGlobals = [
      "__qjs_builtins", "__qjs_require", "__qjs_cjs_main_args",
      "require", "module", "exports", "__filename", "__dirname",
      "process", "$",
      "fetch", "WebSocket", "Headers", "Request", "Response", "FormData",
      "BroadcastChannel", "MessageChannel", "MessagePort",
      "setTimeout", "setInterval", "setImmediate",
      "clearTimeout", "clearInterval", "clearImmediate",
      "queueMicrotask", "scheduler", "performance", "PerformanceObserver",
      "navigator", "eval", "Function", "Buffer", "Blob", "File",
      "Event", "CustomEvent", "EventTarget", "AbortSignal", "AbortController",
      "ReadableStream", "WritableStream", "TransformStream",
      "ByteLengthQueuingStrategy", "CountQueuingStrategy",
      "CompressionStream", "DecompressionStream",
      "TextEncoderStream", "TextDecoderStream",
      "DOMException"
    ];
    for (let i = 0; i < dropGlobals.length; i++) {
      try { delete globalThis[dropGlobals[i]]; } catch (_) {}
    }
    const samples = [function () {}, function* () {}, async function () {}, async function* () {}];
    for (let i = 0; i < samples.length; i++) {
      const proto = _ObjectGetPrototypeOf(samples[i]);
      if (!proto) continue;
      const desc = _ObjectGetOwnPropertyDescriptor(proto, "constructor");
      if (desc) {
        try {
          _ObjectDefineProperty(proto, "constructor", {
            value: undefined,
            writable: false,
            enumerable: desc.enumerable,
            configurable: false
          });
        } catch (_) {}
      }
    }
  }

  // Compile user code while _AsyncFunction is still captured, then immediately lock down.
  let _userFn;
  try {
    _userFn = new _AsyncFunction(
      "tools", "print", "console", "exports", "require", "module", "__filename", "__dirname",
      _userSource
    );
  } catch (compileErr) {
    _lockdown();
    _writeErr(String(compileErr && compileErr.stack ? compileErr.stack : compileErr) + "\n");
    return;
  }

  _lockdown();

  const _logs = [];
  let _logBytes = 0;
  const _MAX_LOG_BYTES = 2 * 1024 * 1024;
  let _logsTruncated = false;

  function _formatVal(v) {
    if (typeof v === "string") return v;
    if (v === undefined) return "undefined";
    if (v === null) return "null";
    if (typeof v === "number" || typeof v === "boolean" || typeof v === "bigint") return String(v);
    if (v instanceof _Error) return v.stack || v.message || String(v);
    try {
      const s = _JSONStringify(v);
      if (s !== undefined) return s;
    } catch (_) {}
    return String(v);
  }

  function _emitLog(args) {
    if (_logsTruncated) return;
    let line = "";
    for (let i = 0; i < args.length; i++) {
      if (i > 0) line += " ";
      line += _formatVal(args[i]);
    }
    if (_logBytes + line.length + 1 > _MAX_LOG_BYTES) {
      _logsTruncated = true;
      _logs.push("[output truncated at 2MB]");
      return;
    }
    _logs.push(line);
    _logBytes += line.length + 1;
  }

  function print() { _emitLog(arguments); }
  const safeConsole = _ObjectFreeze({
    log: function () { _emitLog(arguments); },
    info: function () { _emitLog(arguments); },
    warn: function () { _emitLog(arguments); },
    error: function () { _emitLog(arguments); },
    debug: function () { _emitLog(arguments); }
  });

  function _callTool(name, rawArgs) {
    const argsObj = (rawArgs === undefined || rawArgs === null) ? _ObjectCreate(null) : rawArgs;
    const payloadObj = _ObjectCreate(null);
    payloadObj.tool = name;
    payloadObj.args = argsObj;
    const payload = _JSONStringify(payloadObj);
    const spawnOpts = _ObjectCreate(null);
    spawnOpts.shell = true;
    spawnOpts.env = _ObjectCreate(null);
    spawnOpts.input = payload;
    spawnOpts.encoding = "utf8";
    spawnOpts.maxBuffer = 8 * 1024 * 1024;
    const res = _spawnSync(_rpcCmd, [], spawnOpts);
    if (res.error) {
      throw new _Error("tools." + name + " bridge error: " + String(res.error.message || res.error));
    }
    const rawOut = typeof res.stdout === "string" ? res.stdout : "";
    if (!rawOut) {
      const errOut = typeof res.stderr === "string" ? res.stderr.trim() : "";
      throw new _Error(errOut || ("tools." + name + " failed with empty response"));
    }
    let parsed;
    try {
      parsed = _JSONParse(rawOut);
    } catch (e) {
      throw new _Error("tools." + name + " invalid response: " + String(e));
    }
    if (!parsed.ok) {
      throw new _Error(parsed.error || ("tools." + name + " failed"));
    }
    return parsed.text || "";
  }

  const toolsObj = _ObjectCreate(null);
  toolsObj.read = function (args) {
    if (typeof args === "string") args = { path: args };
    return _callTool("read", args);
  };
  toolsObj.search = function (args) {
    if (typeof args === "string") args = { pattern: args };
    return _callTool("search", args);
  };
  toolsObj.glob = function (args) {
    if (typeof args === "string") args = { pattern: args };
    return _callTool("glob", args);
  };
  toolsObj.inspect = function (args) {
    if (typeof args === "string") args = { path: args };
    return _callTool("inspect", args);
  };
  toolsObj.session_history = function (args) {
    if (typeof args === "string") args = { action: "search", query: args };
    return _callTool("session_history", args);
  };
  _ObjectFreeze(toolsObj);

  // Also bind read-only global references for convenience.
  try {
    _ObjectDefineProperty(globalThis, "tools", { value: toolsObj, writable: false, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "print", { value: print, writable: false, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "console", { value: safeConsole, writable: false, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "mnemonist", { get: _loadMnemonist, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "obliterator", { get: _loadObliterator, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "pandemonium", { get: _loadPandemonium, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "graphology", { get: _loadGraphology, configurable: false, enumerable: true });
    _ObjectDefineProperty(globalThis, "talisman", { get: _loadTalisman, configurable: false, enumerable: true });
  } catch (_) {}

  let _ret;
  try {
    _ret = await _userFn(toolsObj, print, safeConsole, undefined, undefined, undefined, undefined, undefined);
  } catch (runErr) {
    if (_logs.length > 0) {
      _writeOut(_logs.join("\n") + "\n");
    }
    const msg = runErr && runErr.stack ? String(runErr.stack) : String(runErr);
    _writeErr(msg + "\n");
    return;
  }

  let _finalOut = "";
  if (_logs.length > 0) {
    _finalOut = _logs.join("\n");
  }
  if (_ret !== undefined) {
    const retStr = typeof _ret === "string" ? _ret : _formatVal(_ret);
    if (_finalOut.length > 0) {
      _finalOut += "\n" + retStr;
    } else {
      _finalOut = retStr;
    }
  }
  if (_finalOut.length > 0) {
    _writeOut(_finalOut);
  }
})();
`, string(nonceJSON), string(codeJSON)), nil
}

// executePTC runs a read-only script in-process inside a fresh restricted
// QuickJS VM with the `tools` global bridged directly to real read-only tools.
func (t *ExecScriptTool) executePTC(ctx context.Context, a ExecScriptArgs, dir string, progress func(string)) (core.ToolResult, error) {
	_ = progress
	start := time.Now()

	timeout := defaultPTCTimeout
	memLimit := defaultPTCMemoryLimit
	maxCalls := defaultPTCMaxCalls
	brainDir := t.BrainDir
	var checkPolicy func(context.Context, string, json.RawMessage) error
	var onToolCalled func(context.Context, string, json.RawMessage, core.ToolResult, error)

	if t.PTC != nil {
		if t.PTC.Timeout > 0 {
			timeout = t.PTC.Timeout
		}
		if t.PTC.MemoryLimit > 0 {
			memLimit = t.PTC.MemoryLimit
		}
		if t.PTC.MaxToolCalls > 0 {
			maxCalls = t.PTC.MaxToolCalls
		}
		if strings.TrimSpace(t.PTC.BrainDir) != "" {
			brainDir = t.PTC.BrainDir
		}
		checkPolicy = t.PTC.CheckReadPolicy
		onToolCalled = t.PTC.OnToolCalled
	}

	nonce, err := generatePTCNonce()
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("run_code (readonly): nonce init: %w", err)
	}
	wrapperCode, err := buildPTCWrapperScript(a.Code, nonce)
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("run_code (readonly): build script: %w", err)
	}

	// Fresh empty directory used strictly as QuickJS CWD so no project or host
	// files exist anywhere near the VM's working directory.
	emptyDir, err := os.MkdirTemp("", "indirect-ptc-*")
	if err != nil {
		return core.ToolResult{}, fmt.Errorf("run_code (readonly): temp jail dir: %w", err)
	}
	defer os.RemoveAll(emptyDir)
	emptyDirCanon := emptyDir
	if resolved, rerr := filepath.EvalSymlinks(emptyDir); rerr == nil && resolved != "" {
		emptyDirCanon = filepath.Clean(resolved)
	}

	toolMap := t.resolvePTCToolMap(dir)
	ptcCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	expectedCmd := "__ptc_rpc__ " + nonce
	var toolCallCount atomic.Int32

	var stdoutBuf, stderrBuf bytes.Buffer
	exitCode, runErr := qjs.RunScript(ptcCtx, qjs.ScriptOptions{
		Code:         wrapperCode,
		Filename:     filepath.Join(emptyDir, "ptc_script.cjs"),
		CWD:          emptyDir,
		Env:          map[string]string{},
		MemoryLimit:  memLimit,
		FSWriteRoots: []string{"__NONE__"},
		NetAllow:     []string{"__NONE__"},
		Stdout:       &stdoutBuf,
		Stderr:       &stderrBuf,
		CheckAccess: func(_ context.Context, kind, target string, _ []string) error {
			// Permit only exact CWD stat for the authenticated in-process RPC bridge;
			// deny every other filesystem read, all writes, all execs, and all network.
			if kind == "fs_read" {
				if sameDirPath(target, emptyDir) || sameDirPath(target, emptyDirCanon) {
					return nil
				}
				if canon, cerr := canonicalOrParent(target); cerr == nil &&
					(sameDirPath(canon, emptyDir) || sameDirPath(canon, emptyDirCanon)) {
					return nil
				}
			}
			return fmt.Errorf("permission denied: %s is disabled in read-only script sandbox", kind)
		},
		ShellExec: func(callCtx context.Context, cmd, _ string, _ []string, stdin io.Reader, outW, errW io.Writer) (int, error) {
			if cmd != expectedCmd {
				_, _ = io.WriteString(errW, "EACCES: shell execution is disabled in read-only script sandbox\n")
				return 1, nil
			}
			if callCtx.Err() != nil {
				writePTCRPCError(outW, callCtx.Err().Error())
				return 0, nil
			}
			n := int(toolCallCount.Add(1))
			if n > maxCalls {
				writePTCRPCError(outW, fmt.Sprintf("tool call limit exceeded (max %d calls per read-only script invocation)", maxCalls))
				return 0, nil
			}
			rawReq, rerr := io.ReadAll(io.LimitReader(stdin, maxPTCRPCInputBytes+1))
			if rerr != nil {
				writePTCRPCError(outW, fmt.Sprintf("read rpc request: %v", rerr))
				return 0, nil
			}
			if len(rawReq) > maxPTCRPCInputBytes {
				writePTCRPCError(outW, "tool arguments exceed maximum size")
				return 0, nil
			}
			var req ptcRPCRequest
			if uerr := json.Unmarshal(rawReq, &req); uerr != nil {
				writePTCRPCError(outW, fmt.Sprintf("invalid rpc request: %v", uerr))
				return 0, nil
			}
			tool, ok := toolMap[req.Tool]
			if !ok || tool == nil {
				writePTCRPCError(outW, fmt.Sprintf("tool %q is unavailable in read-only script sandbox", req.Tool))
				return 0, nil
			}
			argsRaw := req.Args
			if len(bytes.TrimSpace(argsRaw)) == 0 {
				argsRaw = json.RawMessage(`{}`)
			}
			canonArgs, cerr := CanonicalizeToolArgsForTool(req.Tool, argsRaw)
			if cerr != nil {
				if onToolCalled != nil {
					onToolCalled(callCtx, req.Tool, argsRaw, core.ToolResult{}, cerr)
				}
				writePTCRPCError(outW, cerr.Error())
				return 0, nil
			}
			argsRaw = canonArgs
			if checkPolicy != nil {
				if perr := checkPolicy(callCtx, req.Tool, argsRaw); perr != nil {
					if onToolCalled != nil {
						onToolCalled(callCtx, req.Tool, argsRaw, core.ToolResult{}, perr)
					}
					writePTCRPCError(outW, perr.Error())
					return 0, nil
				}
			}
			res, terr := tool.Execute(withSkipReadLedger(callCtx), argsRaw, nil)
			if onToolCalled != nil {
				onToolCalled(callCtx, req.Tool, argsRaw, res, terr)
			}
			if terr != nil {
				writePTCRPCError(outW, terr.Error())
				return 0, nil
			}
			text := extractToolResultText(res)
			if res.IsError {
				if text == "" {
					text = "tool returned an error"
				}
				writePTCRPCError(outW, text)
				return 0, nil
			}
			respBytes, _ := json.Marshal(ptcRPCResponse{OK: true, Text: text})
			_, _ = outW.Write(respBytes)
			return 0, nil
		},
	})

	elapsed := time.Since(start)
	callsMade := int(toolCallCount.Load())
	if callsMade > maxCalls {
		callsMade = maxCalls
	}

	// Distinguish parent cancellation vs PTC timeout vs memory limit vs JS exception.
	if ctx.Err() != nil {
		return core.ToolResult{}, ctx.Err()
	}
	if errors.Is(ptcCtx.Err(), context.DeadlineExceeded) {
		return core.ToolResult{}, fmt.Errorf("run_code (readonly): timed out after %s", timeout)
	}
	if runErr != nil {
		errLow := strings.ToLower(runErr.Error())
		if strings.Contains(errLow, "out of memory") || strings.Contains(errLow, "memory") {
			return core.ToolResult{}, fmt.Errorf("run_code (readonly): memory limit exceeded (%d MiB)", memLimit>>20)
		}
	}

	outStr := strings.TrimSuffix(stdoutBuf.String(), "\n")
	errStr := strings.TrimSpace(stderrBuf.String())
	if errStr == "" && runErr != nil {
		errStr = strings.TrimSpace(runErr.Error())
	}

	scriptFailed := errStr != "" || exitCode != 0 || runErr != nil
	combined := outStr
	if errStr != "" {
		if combined != "" {
			combined += "\n" + errStr
		} else {
			combined = errStr
		}
	}

	// Bounded payload: spill losslessly to BrainDir if > ArrivalSpillThresholdBytes,
	// else apply standard tail truncation (2000 lines / 50KB).
	attrs := []core.Attr{
		{Key: "mode", Value: "ptc"},
		{Key: "tool_calls", Value: strconv.Itoa(callsMade)},
	}
	if scriptFailed {
		attrs = append(attrs, core.Attr{Key: "exit", Value: "1"})
	} else {
		attrs = append(attrs, core.Attr{Key: "exit", Value: "0"})
	}
	attrs = append(attrs, core.Attr{Key: "duration", Value: humanDuration(elapsed)})

	details := map[string]any{
		"mode":        "ptc",
		"readonly":    true,
		"tool_calls":  callsMade,
		"duration_ms": elapsed.Milliseconds(),
		"exit_code":   0,
	}
	if scriptFailed {
		details["exit_code"] = 1
	}

	if strings.TrimSpace(brainDir) != "" && len(combined) > ArrivalSpillThresholdBytes {
		if spillRes, ok := maybeSpillOutput(ctx, brainDir, combined); ok {
			attrs = applySpillAttrs(attrs, spillRes)
			cappedOut, _ := capToolDetailPreview(combined, maxInlineToolDetailBytes)
			details["output"] = cappedOut
			details["full_output_path"] = spillRes.Path
			details["spill_path"] = spillRes.Path
			details["truncated"] = true
			return core.ToolResult{
				Content: []provider.Content{provider.TextBlock{Text: spillRes.Preview}},
				Attrs:   attrs,
				Details: details,
			}, nil
		}
	}

	tr := truncateTail(CollapseCarriageReturns(combined), defaultMaxLines, defaultMaxBytes)
	outputText := tr.content
	if outputText == "" {
		attrs = append(attrs, core.Attr{Key: "info", Value: "no output"})
	}
	if tr.truncated {
		startLine := tr.totalLines - tr.outputLines + 1
		if startLine < 1 {
			startLine = 1
		}
		attrs = append(attrs,
			core.Attr{Key: "truncated", Value: "true"},
			core.Attr{Key: "page", Value: fmt.Sprintf("%d-%d/%d", startLine, tr.totalLines, tr.totalLines)},
		)
		details["truncated"] = true
	}

	return core.ToolResult{
		Content: []provider.Content{provider.TextBlock{Text: outputText}},
		Attrs:   attrs,
		Details: details,
	}, nil
}

func writePTCRPCError(w io.Writer, msg string) {
	b, _ := json.Marshal(ptcRPCResponse{OK: false, Error: msg})
	_, _ = w.Write(b)
}
