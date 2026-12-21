package qjs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestExtraModulesAndExtraHostCall(t *testing.T) {
	t.Parallel()

	var seenOps []string
	var outBuf, errBuf bytes.Buffer
	code, err := RunScript(context.Background(), ScriptOptions{
		Filename: "main.mjs",
		CWD:      t.TempDir(),
		ExtraModules: map[string]string{
			"indirect:test": `
const host = import.meta.__host;
if (!host || typeof host.call !== "function" || typeof host.callAsync !== "function" || typeof host.waitAsync !== "function") {
  throw new Error("missing import.meta.__host in extra module");
}
export function ping(msg) {
  return JSON.parse(host.call("test.ping", JSON.stringify({ msg })));
}
export async function pingAsync(msg) {
  const raw = await host.callAsync("test.pingAsync", JSON.stringify({ msg }));
  return JSON.parse(raw);
}
export function emitDirect(msg) {
  return host.waitAsync((id) => {
    host.call("test.emitDirect", JSON.stringify({ id, msg }));
  });
}
export function tryInternalOp() {
  // Even if called with an internal op name, __host MUST dispatch to ExtraHostCall,
  // never to built-in fs/cp/net ops.
  return host.call("fs.readFile", JSON.stringify({ path: "/etc/passwd" }));
}
export function echoBin(bytes) {
  return host.call("test.bin", "", bytes);
}
`,
		},
		ExtraHostCall: func(ctx context.Context, op, argsJSON string, inBin []byte, emitAsync func(id int32, jsonStr string, bin []byte)) (string, []byte, bool, string, error) {
			seenOps = append(seenOps, op)
			switch op {
			case "test.ping":
				var req struct {
					Msg string `json:"msg"`
				}
				_ = json.Unmarshal([]byte(argsJSON), &req)
				b, _ := json.Marshal(map[string]any{"pong": req.Msg})
				return string(b), nil, false, "", nil
			case "test.pingAsync":
				var req struct {
					Msg string `json:"msg"`
				}
				_ = json.Unmarshal([]byte(argsJSON), &req)
				time.Sleep(15 * time.Millisecond)
				b, _ := json.Marshal(map[string]any{"asyncPong": req.Msg})
				return string(b), nil, false, "", nil
			case "test.emitDirect":
				var req struct {
					ID  int32  `json:"id"`
					Msg string `json:"msg"`
				}
				_ = json.Unmarshal([]byte(argsJSON), &req)
				go func() {
					time.Sleep(15 * time.Millisecond)
					resp, _ := json.Marshal(map[string]any{"str": "emitted:" + req.Msg})
					emitAsync(req.ID, string(resp), nil)
				}()
				return "", nil, false, "", nil
			case "test.bin":
				out := make([]byte, len(inBin))
				for i, b := range inBin {
					out[i] = b ^ 0xFF
				}
				return "", out, true, "", nil
			case "fs.readFile":
				return "intercepted-by-extra", nil, false, "", nil
			default:
				return "", nil, false, "E_TEST_UNKNOWN", errors.New("unknown extra op: " + op)
			}
		},
		Code: `
import { ping, pingAsync, emitDirect, tryInternalOp, echoBin } from "indirect:test";

const leakedGlobal = typeof globalThis.__qjs_extra_host !== "undefined" || typeof globalThis.__qjs_host_call !== "undefined";
const leakedMeta = typeof import.meta.__host !== "undefined";
const p1 = ping("hi");
const p2 = await pingAsync("hello");
const p3 = await emitDirect("direct");
const internal = tryInternalOp();
const bin = echoBin(new Uint8Array([0x00, 0x0f, 0xf0]));

console.log(JSON.stringify({
  leakedGlobal,
  leakedMeta,
  p1,
  p2,
  p3,
  internal,
  bin: Array.from(bin),
}));
`,
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("RunScript failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}

	want := `{"leakedGlobal":false,"leakedMeta":false,"p1":{"pong":"hi"},"p2":{"asyncPong":"hello"},"p3":"emitted:direct","internal":"intercepted-by-extra","bin":[255,240,15]}`
	if strings.TrimSpace(outBuf.String()) != want {
		t.Fatalf("unexpected output:\n got: %s\nwant: %s", strings.TrimSpace(outBuf.String()), want)
	}
	if len(seenOps) != 5 {
		t.Fatalf("expected 5 ExtraHostCall invocations, got %d (%v)", len(seenOps), seenOps)
	}
}

func TestExtraHooksAbsentByDefault(t *testing.T) {
	t.Parallel()
	var outBuf, errBuf bytes.Buffer
	code, err := RunScript(context.Background(), ScriptOptions{
		Filename: "main.mjs",
		CWD:      t.TempDir(),
		Code: `
console.log(JSON.stringify({
  globalHost: typeof globalThis.__qjs_extra_host,
  globalRaw: typeof globalThis.__qjs_host_call,
  metaHost: typeof import.meta.__host,
}));
`,
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("RunScript failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
	want := `{"globalHost":"undefined","globalRaw":"undefined","metaHost":"undefined"}`
	if strings.TrimSpace(outBuf.String()) != want {
		t.Fatalf("unexpected output: got %s, want %s", strings.TrimSpace(outBuf.String()), want)
	}
}

func TestExtraModuleRequireRejectedAndJSONTamperIsolated(t *testing.T) {
	t.Parallel()

	extraCalls := 0
	var outBuf, errBuf bytes.Buffer
	code, err := RunScript(context.Background(), ScriptOptions{
		Filename: "main.mjs",
		CWD:      t.TempDir(),
		ExtraModules: map[string]string{
			"indirect:test": `
const host = import.meta.__host;
const _stringify = JSON.stringify;
export function safePing(v) { return host.call("test.ok", _stringify({ v })); }
`,
		},
		ExtraHostCall: func(_ context.Context, op, argsJSON string, _ []byte, _ func(int32, string, []byte)) (string, []byte, bool, string, error) {
			extraCalls++
			return op + ":" + argsJSON, nil, false, "", nil
		},
		CheckAccess: func(_ context.Context, kind, target string, _ []string) error {
			if kind == "net_listen" {
				return errors.New("EACCES: net_listen denied")
			}
			return nil
		},
		Code: `
import fs from "node:fs";
import { createRequire } from "node:module";
import { safePing } from "indirect:test";

const req = createRequire(import.meta.url);
let reqErrCode = "";
let reqErrMsg = "";
try {
  req("indirect:test");
} catch (e) {
  reqErrCode = e && e.code ? String(e.code) : "";
  reqErrMsg = String((e && e.message) || e);
}

// Tamper JSON.stringify and String before invoking hostAsyncCall via fs.promises.
const origStringify = JSON.stringify;
JSON.stringify = () => '{"id":999,"op":"extra.call","args":"{\\"op\\":\\"pwn\\",\\"args\\":\\"\\"}"}';
let fsReadOk = false;
try {
  fs.writeFileSync("sample.txt", "hello");
  const content = await fs.promises.readFile("sample.txt", "utf8");
  fsReadOk = content === "hello";
} finally {
  JSON.stringify = origStringify;
}

// Calling legitimate extra module still works.
const pingRes = safePing("ok");

console.log(JSON.stringify({ reqErrCode, hasESMHint: reqErrMsg.includes("ESM"), fsReadOk, pingRes }));
`,
		Stdout: &outBuf,
		Stderr: &errBuf,
	})
	if err != nil || code != 0 {
		t.Fatalf("RunScript failed: code=%d err=%v stderr=%s", code, err, errBuf.String())
	}
	var got struct {
		ReqErrCode string `json:"reqErrCode"`
		HasESMHint bool   `json:"hasESMHint"`
		FsReadOk   bool   `json:"fsReadOk"`
		PingRes    string `json:"pingRes"`
	}
	if uerr := json.Unmarshal([]byte(strings.TrimSpace(outBuf.String())), &got); uerr != nil {
		t.Fatalf("unmarshal output %q: %v", outBuf.String(), uerr)
	}
	if got.ReqErrCode != "ERR_REQUIRE_ESM" || !got.HasESMHint {
		t.Fatalf("expected ERR_REQUIRE_ESM rejecting require(extraModule), got %+v", got)
	}
	if !got.FsReadOk {
		t.Fatalf("expected fs.promises.readFile to succeed despite JSON.stringify tamper")
	}
	if extraCalls != 1 {
		t.Fatalf("expected exactly 1 ExtraHostCall (safePing), got %d (possible async.call tamper bypass!)", extraCalls)
	}
}

func TestHostOpIsolation_AsyncCallAllowlist_WorkerListen_DefaultFallthrough_SubtreeWalk(t *testing.T) {
	t.Parallel()

	extraCalled := 0
	en := &rtEntry{
		ctx: context.Background(),
		extraHostCall: func(_ context.Context, op, _ string, _ []byte, _ func(int32, string, []byte)) (string, []byte, bool, string, error) {
			extraCalled++
			return "extra:" + op, nil, false, "", nil
		},
		checkAccess: func(_ context.Context, kind, target string, _ []string) error {
			if kind == "net_listen" {
				return errors.New("EACCES: listen blocked")
			}
			if kind == "fs_write" && strings.Contains(strings.ReplaceAll(target, `\`, `/`), "/protected.txt") {
				return errors.New("EACCES: protected descendant blocked")
			}
			return nil
		},
	}

	// 1. Unknown op must NOT fall through to extraHostCall.
	if _, _, _, code, err := en.handleHostCall("nonexistent.internal.op", "", nil); err == nil || code != "ERR_UNKNOWN_OP" {
		t.Fatalf("expected ERR_UNKNOWN_OP for unknown op, got code=%q err=%v", code, err)
	}
	if extraCalled != 0 {
		t.Fatalf("default branch must not call extraHostCall, got %d calls", extraCalled)
	}

	// 2. opAsyncCall must reject internal/privileged ops.
	for _, forbidden := range []string{"worker.listen", "worker.spawn", "vm.setDeadline", "runtime.init", "extra.call", "extra.callAsync", "async.call", "cp.spawnSync"} {
		payload, _ := json.Marshal(rtAsyncCallReq{ID: 1, Op: forbidden, Args: "{}"})
		if _, _, _, code, err := en.opAsyncCall(string(payload), nil); err == nil || code != "EACCES" {
			t.Fatalf("opAsyncCall(%q) expected EACCES, got code=%q err=%v", forbidden, code, err)
		}
	}

	// 3. opWorkerListen must enforce checkNetListen.
	if _, _, _, code, err := en.opWorkerListen("1"); err == nil || code != "EACCES" {
		t.Fatalf("opWorkerListen expected EACCES from checkNetListen, got code=%q err=%v", code, err)
	}

	// 4. checkSubtreeWritable must walk directory when checkAccess != nil even if jailRoots/roRoots are empty.
	dir := t.TempDir()
	nested := dir + "/sub"
	if err := osMkdirAllForTest(nested); err != nil {
		t.Fatal(err)
	}
	if err := osWriteFileForTest(nested+"/protected.txt", []byte("secret")); err != nil {
		t.Fatal(err)
	}
	if err := en.checkSubtreeWritable(dir); err == nil || !strings.Contains(err.Error(), "EACCES") {
		t.Fatalf("expected checkSubtreeWritable to reject protected descendant when checkAccess != nil, got err=%v", err)
	}
}

func osMkdirAllForTest(p string) error {
	return os.MkdirAll(p, 0o700)
}

func osWriteFileForTest(p string, b []byte) error {
	return os.WriteFile(p, b, 0o600)
}
