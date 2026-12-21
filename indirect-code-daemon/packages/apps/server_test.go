package apps

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestTestAppBackend_SuccessAndValidation(t *testing.T) {
	t.Parallel()

	backendCode := `
import { createApp } from "indirect:app";

const app = createApp();

app.rpc("addItem", async ({ title }) => {
  const doc = await app.db.insert("items", { title, done: false });
  return doc;
});

app.rpc("listItems", async () => {
  return await app.db.find("items", {}, "title", false, 50, 0);
});

app.rpc("cachedValue", async ({ key }) => {
  let calls = 0;
  const v1 = await app.cache.getOrFetch(key, 60, async () => { calls++; return { n: 42 }; });
  const v2 = await app.cache.getOrFetch(key, 60, async () => { calls++; return { n: 99 }; });
  return { v1, v2, calls };
});

app.rpc("secretCheck", async () => {
  return {
    allowed: app.secrets.get("API_KEY"),
    list: app.secrets.list(),
  };
});

app.schedule("nightly", async () => ({ cleaned: true }));

export default app;
`
	res, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID: "notes-app",
		Code:  backendCode,
		GrantedCapabilities: AppCapabilities{
			Storage: true,
			Secrets: []string{"API_KEY"},
		},
		Secrets: map[string]string{
			"API_KEY":      "sk-test-secret",
			"OTHER_SECRET": "must-not-leak",
		},
		TestCode: `
const created = await app.call("addItem", { title: "Alpha" });
if (!created.id || created.title !== "Alpha") throw new Error("unexpected created doc");
const items = await app.call("listItems");
if (items.length !== 1) throw new Error("expected 1 item");

const cached = await app.call("cachedValue", { key: "k1" });
if (cached.calls !== 1 || cached.v2.n !== 42) throw new Error("cache.getOrFetch failed");

const sec = await app.call("secretCheck");
if (sec.allowed !== "sk-test-secret") throw new Error("granted secret mismatch");

let blockedSecret = false;
try {
  app.secrets.get("OTHER_SECRET");
} catch (e) {
  blockedSecret = String(e.message || e).includes("EACCES");
}
if (!blockedSecret) throw new Error("ungranted secret was not blocked");

// User code must never see host bridge internals.
if (typeof import.meta.__host !== "undefined" || typeof globalThis.__qjs_extra_host !== "undefined") {
  throw new Error("internal host bridge leaked to user code");
}
console.log("ALL_BACKEND_TEST_ASSERTIONS_OK");
`,
	})
	if err != nil {
		t.Fatalf("TestAppBackend error: %v", err)
	}
	if !res.OK {
		t.Fatalf("TestAppBackend failed: err=%s output=%s", res.Error, res.Output)
	}
	if len(res.Methods) != 4 || len(res.Schedules) != 1 || res.Schedules[0] != "nightly" {
		t.Fatalf("unexpected registered methods/schedules: methods=%v schedules=%v", res.Methods, res.Schedules)
	}
	if !strings.Contains(res.Output, "ALL_BACKEND_TEST_ASSERTIONS_OK") {
		t.Fatalf("expected output marker, got: %q", res.Output)
	}

	// Backend that fails to default-export createApp() must be rejected.
	badRes, err := TestAppBackend(context.Background(), TestBackendConfig{
		AppID: "bad-app",
		Code:  `export default { rpc() {}, fake: true };`,
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if badRes.OK {
		t.Fatalf("expected forged default export to be rejected")
	}
}

func startTestAppServer(t *testing.T, cfg ServerConfig) (ServerReadyInfo, func(), <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan ServerReadyInfo, 1)
	var readyBuf bytes.Buffer
	cfg.ReadyOut = &readyBuf
	cfg.OnReady = func(info ServerReadyInfo) {
		readyCh <- info
	}
	errCh := make(chan error, 1)
	go func() {
		errCh <- RunAppServer(ctx, cfg)
	}()

	select {
	case info := <-readyCh:
		stop := func() {
			req, _ := http.NewRequest(http.MethodPost, info.BaseURL+"/shutdown", nil)
			req.Header.Set("Authorization", "Bearer "+info.Token)
			if resp, err := http.DefaultClient.Do(req); err == nil {
				_ = resp.Body.Close()
			}
			select {
			case <-errCh:
			case <-time.After(5 * time.Second):
				cancel()
				<-errCh
			}
			cancel()
		}
		return info, stop, errCh
	case err := <-errCh:
		cancel()
		t.Fatalf("RunAppServer exited before ready: %v", err)
		return ServerReadyInfo{}, nil, errCh
	case <-time.After(15 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for RunAppServer ready")
		return ServerReadyInfo{}, nil, errCh
	}
}

func rpcPost(t *testing.T, info ServerReadyInfo, method string, payload any) (int, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{
		"method":    method,
		"payload":   payload,
		"requestId": "req-1",
		"stream":    false,
	})
	req, _ := http.NewRequest(http.MethodPost, info.BaseURL+"/rpc", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+info.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /rpc %s: %v", method, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("decode /rpc %s response (%s): %v", method, string(raw), err)
	}
	return resp.StatusCode, parsed
}

func TestRunAppServer_RPC_Streaming_Persistence_Callbacks_AI_Net_Shell(t *testing.T) {
	t.Parallel()

	slotDir := t.TempDir()
	store := NewStore(slotDir)
	_, err := store.CreateApp(AppManifest{
		ID:       "full-demo",
		Name:     "Full Demo",
		Category: CategoryAITools,
		Backend: AppBackendSpec{
			Mode: BackendOnDemand,
			Schedules: []AppScheduleSpec{
				{ID: "tick", Cron: "*/5 * * * *", Handler: "tick"},
			},
		},
		Capabilities: AppCapabilities{
			AI:            true,
			Storage:       true,
			Notifications: true,
			Shell:         true,
			Network:       AppNetworkCapabilities{LocalNetwork: true},
			Secrets:       []string{"DEMO_KEY"},
		},
	}, testGoodIconSVG, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	appDir, _ := store.AppDir("full-demo")

	// Mock daemon callback server to verify app.events.emit & app.notify.send.
	var cbMu sync.Mutex
	var callbacks []map[string]any
	cbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cb-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		cbMu.Lock()
		callbacks = append(callbacks, body)
		cbMu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer cbSrv.Close()

	// Mock OpenAI-compatible gateway server for app.ai.complete, json, stream.
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer gw-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if stream, _ := body["stream"].(bool); stream {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, _ := w.(http.Flusher)
			for _, tok := range []string{"Hello ", "streaming ", "world!"} {
				chunk, _ := json.Marshal(map[string]any{
					"choices": []any{map[string]any{"delta": map[string]any{"content": tok}}},
				})
				fmt.Fprintf(w, "data: %s\n\n", string(chunk))
				if flusher != nil {
					flusher.Flush()
				}
			}
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		content := "plain reply"
		if rf, ok := body["response_format"].(map[string]any); ok && rf["type"] == "json_object" {
			content = `{"label":"urgent","confidence":0.95,"reason":"deadline"}`
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": content}}},
		})
	}))
	defer gwSrv.Close()

	// External local API mock server (allowed under LocalNetwork: true) + blocked IPC mock server.
	extSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"from":"local-api","ok":true}`))
	}))
	defer extSrv.Close()

	blockedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"secret":"daemon-ipc"}`))
	}))
	defer blockedSrv.Close()
	blockedPort := parseURLPort(blockedSrv.URL)

	backendJS := `
import { createApp } from "indirect:app";

console.log("backend starting up");
console.warn("sample warning line");

const app = createApp();

app.rpc("saveNote", async ({ id, text }) => {
  await app.db.put("notes", id, { text });
  app.events.emit("note_saved", { id });
  return { saved: id };
});

app.rpc("getNote", async ({ id }) => {
  return await app.db.getDoc("notes", id);
});

app.rpc("streamCounter", async ({ n }, ctx) => {
  for (let i = 1; i <= n; i++) {
    ctx.emit({ step: i });
  }
  return { total: n };
});

app.rpc("streamGen", async function* ({ items }) {
  for (const item of items) {
    yield { item };
  }
});

app.rpc("aiTest", async () => {
  const plain = await app.ai.complete("hi");
  const cls = await app.ai.classify("fix prod ASAP", ["urgent", "normal"]);
  const chunks = [];
  const full = await app.ai.stream("say hi", (d) => chunks.push(d));
  return { plain, cls, chunks, full };
});

app.rpc("notifyTest", async ({ count }) => {
  let sent = 0;
  let rateLimited = false;
  for (let i = 0; i < count; i++) {
    try {
      await app.notify.send({ title: "Ping " + i, body: "hello" });
      sent++;
    } catch (e) {
      if (String(e.message || e).includes("RATE_LIMITED")) {
        rateLimited = true;
      } else {
        throw e;
      }
    }
  }
  return { sent, rateLimited };
});

app.rpc("netTest", async ({ okUrl, blockedUrl, metaUrl }) => {
  const okData = await app.fetchJson(okUrl);
  let blockedPortErr = "";
  try { await app.fetchJson(blockedUrl); } catch (e) { blockedPortErr = String(e.message || e); }
  let metaErr = "";
  try { await app.fetchJson(metaUrl); } catch (e) { metaErr = String(e.message || e); }
  return { okData, blockedPortErr, metaErr };
});

app.rpc("shellTest", async () => {
  return await app.shell.run("echo hello-from-unish");
});

app.schedule("tick", async () => {
  const prev = (await app.db.get("ticks")) || 0;
  await app.db.set("ticks", prev + 1);
  return { ticks: prev + 1 };
});

export default app;
`
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(backendJS), 0o600); err != nil {
		t.Fatal(err)
	}

	granted := AppCapabilities{
		AI:            true,
		Storage:       true,
		Notifications: true,
		Shell:         true,
		Network:       AppNetworkCapabilities{LocalNetwork: true},
		FS:            AppFsCapabilities{Mode: FsModeSandbox},
		Secrets:       []string{"DEMO_KEY"},
	}

	cfg := ServerConfig{
		AppID:                "full-demo",
		AppDir:               appDir,
		ConfigDir:            slotDir,
		GrantedCapabilities:  granted,
		Secrets:              map[string]string{"DEMO_KEY": "val-123"},
		DaemonCallbackURL:    cbSrv.URL,
		DaemonCallbackToken:  "cb-secret",
		GatewayBaseURL:       gwSrv.URL,
		GatewayToken:         "gw-tok",
		BlockedLoopbackPorts: []int{blockedPort},
	}

	info, stop, _ := startTestAppServer(t, cfg)

	// 1. Unauthorized request rejected.
	unauthResp, err := http.Get(info.BaseURL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /health, got %d", unauthResp.StatusCode)
	}

	// 2. Authenticated /health.
	hReq, _ := http.NewRequest(http.MethodGet, info.BaseURL+"/health", nil)
	hReq.Header.Set("Authorization", "Bearer "+info.Token)
	hResp, err := http.DefaultClient.Do(hReq)
	if err != nil {
		t.Fatal(err)
	}
	var health map[string]any
	_ = json.NewDecoder(hResp.Body).Decode(&health)
	_ = hResp.Body.Close()
	if health["ok"] != true || health["appId"] != "full-demo" {
		t.Fatalf("unexpected /health: %#v", health)
	}

	// 3. Regular RPC + AppDB write.
	status, res := rpcPost(t, info, "saveNote", map[string]any{"id": "n1", "text": "persist me"})
	if status != 200 || res["ok"] != true {
		t.Fatalf("saveNote failed: status=%d res=%#v", status, res)
	}

	// 4. Streaming RPC via ctx.emit AND async generator.
	for _, tc := range []struct {
		method     string
		payload    any
		wantDeltas int
	}{
		{"streamCounter", map[string]any{"n": 3}, 3},
		{"streamGen", map[string]any{"items": []string{"a", "b"}}, 2},
	} {
		body, _ := json.Marshal(map[string]any{"method": tc.method, "payload": tc.payload, "stream": true})
		req, _ := http.NewRequest(http.MethodPost, info.BaseURL+"/rpc", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+info.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("streaming /rpc %s: %v", tc.method, err)
		}
		scanner := bufio.NewScanner(resp.Body)
		deltas := 0
		sawDone := false
		for scanner.Scan() {
			var line map[string]any
			if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
				t.Fatalf("bad NDJSON line: %q (%v)", scanner.Text(), err)
			}
			if line["type"] == "delta" {
				deltas++
			}
			if line["type"] == "done" && line["ok"] == true {
				sawDone = true
			}
		}
		_ = resp.Body.Close()
		if deltas != tc.wantDeltas || !sawDone {
			t.Fatalf("streaming %s: deltas=%d (want %d), sawDone=%v", tc.method, deltas, tc.wantDeltas, sawDone)
		}
	}

	// 5. Schedule execution via POST /schedule.
	sBody := strings.NewReader(`{"id":"tick"}`)
	sReq, _ := http.NewRequest(http.MethodPost, info.BaseURL+"/schedule", sBody)
	sReq.Header.Set("Authorization", "Bearer "+info.Token)
	sResp, err := http.DefaultClient.Do(sReq)
	if err != nil {
		t.Fatal(err)
	}
	var schedRes map[string]any
	_ = json.NewDecoder(sResp.Body).Decode(&schedRes)
	_ = sResp.Body.Close()
	if schedRes["ok"] != true || schedRes["data"].(map[string]any)["ticks"].(float64) != 1 {
		t.Fatalf("unexpected /schedule response: %#v", schedRes)
	}

	// 6. AI complete, classify, and SSE stream.
	_, aiRes := rpcPost(t, info, "aiTest", nil)
	if aiRes["ok"] != true {
		t.Fatalf("aiTest failed: %#v", aiRes)
	}
	aiData := aiRes["data"].(map[string]any)
	if aiData["plain"] != "plain reply" || aiData["full"] != "Hello streaming world!" {
		t.Fatalf("unexpected aiData: %#v", aiData)
	}
	if aiData["cls"].(map[string]any)["label"] != "urgent" {
		t.Fatalf("unexpected classify result: %#v", aiData["cls"])
	}

	// 7. Notifications rate limit (10/min max -> 12 attempts = 10 sent + rateLimited:true).
	_, nRes := rpcPost(t, info, "notifyTest", map[string]any{"count": 12})
	if nRes["ok"] != true {
		t.Fatalf("notifyTest failed: %#v", nRes)
	}
	nData := nRes["data"].(map[string]any)
	if nData["sent"].(float64) != 10 || nData["rateLimited"] != true {
		t.Fatalf("expected 10 sent + rateLimited=true, got %#v", nData)
	}

	// 8. Network fetchJson: local API allowed, blocked IPC port & metadata IP denied.
	_, netRes := rpcPost(t, info, "netTest", map[string]any{
		"okUrl":      extSrv.URL,
		"blockedUrl": blockedSrv.URL,
		"metaUrl":    "http://169.254.169.254/latest/meta-data/",
	})
	if netRes["ok"] != true {
		t.Fatalf("netTest failed: %#v", netRes)
	}
	netData := netRes["data"].(map[string]any)
	if netData["okData"].(map[string]any)["from"] != "local-api" {
		t.Fatalf("expected local API fetchJson to succeed: %#v", netData)
	}
	if !strings.Contains(netData["blockedPortErr"].(string), "EACCES") {
		t.Fatalf("expected blocked loopback IPC port error, got: %q", netData["blockedPortErr"])
	}
	if !strings.Contains(netData["metaErr"].(string), "EACCES") {
		t.Fatalf("expected cloud metadata block error, got: %q", netData["metaErr"])
	}

	// 9. Embedded unish shell execution.
	_, shRes := rpcPost(t, info, "shellTest", nil)
	if shRes["ok"] != true {
		t.Fatalf("shellTest failed: %#v", shRes)
	}
	shData := shRes["data"].(map[string]any)
	if shData["exitCode"].(float64) != 0 || !strings.Contains(shData["stdout"].(string), "hello-from-unish") {
		t.Fatalf("unexpected shell result: %#v", shData)
	}

	// 10. Graceful shutdown + restart -> AppDB persistence verified!
	stop()

	// Verify daemon received both app_event and app_notify callbacks.
	cbMu.Lock()
	gotEvent, gotNotify := false, false
	for _, ev := range callbacks {
		if ev["type"] == "app_event" && ev["event"] == "note_saved" {
			gotEvent = true
		}
		if ev["type"] == "app_notify" {
			gotNotify = true
		}
	}
	cbMu.Unlock()
	if !gotEvent || !gotNotify {
		t.Fatalf("expected daemon callbacks for app_event=%v and app_notify=%v", gotEvent, gotNotify)
	}

	// Verify structured logs captured console.log & console.warn.
	logs, err := store.ReadLogs("full-demo", 50)
	if err != nil {
		t.Fatal(err)
	}
	sawInfo, sawWarn := false, false
	for _, ll := range logs {
		if ll.Level == "info" && strings.Contains(ll.Message, "backend starting up") {
			sawInfo = true
		}
		if ll.Level == "warn" && strings.Contains(ll.Message, "sample warning line") {
			sawWarn = true
		}
	}
	if !sawInfo || !sawWarn {
		t.Fatalf("expected info+warn logs in server.log, got %#v", logs)
	}

	// Restart fresh server process against same AppDir -> verify DB persisted!
	info2, stop2, _ := startTestAppServer(t, cfg)
	defer stop2()
	_, noteRes := rpcPost(t, info2, "getNote", map[string]any{"id": "n1"})
	if noteRes["ok"] != true || noteRes["data"].(map[string]any)["text"] != "persist me" {
		t.Fatalf("AppDB note did not persist across restart: %#v", noteRes)
	}
}

func TestRunAppServer_AllThreeFSPermissionModes(t *testing.T) {
	t.Parallel()

	// Prepare realistic filesystem layout:
	// - configDir (contains secrets.json, mcp_secrets.json, config.json, daemon-token)
	// - roFolder (approved read-only in "folders" mode)
	// - rwFolder (approved read-write in "folders" mode)
	// - outsideFolder (not listed in "folders" mode; allowed only in "full-pc" mode)
	root := t.TempDir()
	configDir := filepath.Join(root, "indirect-config")
	roFolder := filepath.Join(root, "docs-ro")
	rwFolder := filepath.Join(root, "work-rw")
	outsideFolder := filepath.Join(root, "external-pc")

	for _, d := range []string{configDir, roFolder, rwFolder, outsideFolder} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	secretFile := filepath.Join(configDir, "secrets.json")
	mcpSecretFile := filepath.Join(configDir, "mcp_secrets.json")
	cfgFile := filepath.Join(configDir, "config.json")
	tokenFile := filepath.Join(configDir, "daemon-token")
	for _, f := range []string{secretFile, mcpSecretFile, cfgFile, tokenFile} {
		if err := os.WriteFile(f, []byte(`{"topSecret":"DO_NOT_LEAK"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	roFile := filepath.Join(roFolder, "readme.txt")
	_ = os.WriteFile(roFile, []byte("RO_CONTENT"), 0o600)
	rwFile := filepath.Join(rwFolder, "notes.txt")
	_ = os.WriteFile(rwFile, []byte("RW_INIT"), 0o600)
	outsideFile := filepath.Join(outsideFolder, "pc.txt")
	_ = os.WriteFile(outsideFile, []byte("OUTSIDE_INIT"), 0o600)

	store := NewStore(configDir)
	_, err := store.CreateApp(AppManifest{
		ID:       "fs-probe",
		Name:     "FS Probe",
		Category: CategoryUtilities,
		Backend:  AppBackendSpec{Mode: BackendOnDemand},
	}, testGoodIconSVG, "")
	if err != nil {
		t.Fatal(err)
	}
	appDir, _ := store.AppDir("fs-probe")

	probeBackend := `
import fs from "node:fs";
import { createApp } from "indirect:app";

const app = createApp();

async function tryOp(fn) {
  try {
    const val = await fn();
    return { ok: true, val };
  } catch (e) {
    return { ok: false, err: String(e && e.message ? e.message : e) };
  }
}

app.rpc("probe", async (paths) => {
  return {
    sandboxWrite: await tryOp(async () => {
      await app.files.writeText("local.txt", "ok-local");
      return await app.files.readText("local.txt");
    }),
    appManifestRead: await tryOp(() => app.files.readText(paths.manifest)),
    appManifestWrite: await tryOp(() => app.files.writeText(paths.manifest, "tamper")),
    metaStateRead: await tryOp(() => app.files.readText(paths.metaState)),
    roRead: await tryOp(() => app.files.readText(paths.roFile)),
    roWrite: await tryOp(() => app.files.writeText(paths.roWrite, "nope")),
    rwRead: await tryOp(() => app.files.readText(paths.rwFile)),
    rwWrite: await tryOp(async () => {
      await app.files.writeText(paths.rwWrite, "written-rw");
      return await app.files.readText(paths.rwWrite);
    }),
    outsideRead: await tryOp(() => app.files.readText(paths.outsideFile)),
    outsideWrite: await tryOp(async () => {
      await app.files.writeText(paths.outsideWrite, "written-pc");
      return await app.files.readText(paths.outsideWrite);
    }),
    secretRead: await tryOp(() => app.files.readText(paths.secretFile)),
    secretNodeRead: await tryOp(() => fs.readFileSync(paths.secretFile, "utf8")),
    mcpSecretRead: await tryOp(() => app.files.readText(paths.mcpSecretFile)),
    configRead: await tryOp(() => app.files.readText(paths.cfgFile)),
    tokenRead: await tryOp(() => app.files.readText(paths.tokenFile)),
    ownConfigWrite: await tryOp(async () => {
      await app.files.writeText("config.json", "{\"mine\":true}");
      return await app.files.readText("config.json");
    }),
  };
});

export default app;
`
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(probeBackend), 0o600); err != nil {
		t.Fatal(err)
	}

	pathsPayload := map[string]any{
		"manifest":      filepath.Join(appDir, "manifest.json"),
		"metaState":     filepath.Join(appDir, ".meta", "state.json"),
		"roFile":        roFile,
		"roWrite":       filepath.Join(roFolder, "new.txt"),
		"rwFile":        rwFile,
		"rwWrite":       filepath.Join(rwFolder, "created.txt"),
		"outsideFile":   outsideFile,
		"outsideWrite":  filepath.Join(outsideFolder, "created.txt"),
		"secretFile":    secretFile,
		"mcpSecretFile": mcpSecretFile,
		"cfgFile":       cfgFile,
		"tokenFile":     tokenFile,
	}

	runProbe := func(name string, fsCaps AppFsCapabilities) map[string]map[string]any {
		t.Helper()
		info, stop, _ := startTestAppServer(t, ServerConfig{
			AppID:               "fs-probe",
			AppDir:              appDir,
			ConfigDir:           configDir,
			GrantedCapabilities: AppCapabilities{Storage: true, FS: fsCaps},
		})
		defer stop()
		status, resp := rpcPost(t, info, "probe", pathsPayload)
		if status != 200 || resp["ok"] != true {
			t.Fatalf("[%s] probe RPC failed: status=%d resp=%#v", name, status, resp)
		}
		rawData := resp["data"].(map[string]any)
		out := make(map[string]map[string]any, len(rawData))
		for k, v := range rawData {
			out[k] = v.(map[string]any)
		}
		return out
	}

	assertOK := func(mode, key string, r map[string]map[string]any, want bool) {
		t.Helper()
		got, _ := r[key]["ok"].(bool)
		if got != want {
			t.Fatalf("[%s] %s ok=%v, want %v (detail=%#v)", mode, key, got, want, r[key])
		}
	}

	// Mode 1: sandbox
	rSandbox := runProbe("sandbox", AppFsCapabilities{Mode: FsModeSandbox})
	assertOK("sandbox", "sandboxWrite", rSandbox, true)
	assertOK("sandbox", "ownConfigWrite", rSandbox, true)
	assertOK("sandbox", "appManifestRead", rSandbox, true)
	assertOK("sandbox", "appManifestWrite", rSandbox, false)
	assertOK("sandbox", "metaStateRead", rSandbox, false)
	assertOK("sandbox", "roRead", rSandbox, false)
	assertOK("sandbox", "rwRead", rSandbox, false)
	assertOK("sandbox", "outsideRead", rSandbox, false)
	assertOK("sandbox", "secretRead", rSandbox, false)
	assertOK("sandbox", "secretNodeRead", rSandbox, false)

	// Mode 2: folders
	rFolders := runProbe("folders", AppFsCapabilities{
		Mode: FsModeFolders,
		Paths: []AppFsPathRule{
			{Path: roFolder, Access: "read"},
			{Path: rwFolder, Access: "read-write"},
		},
	})
	assertOK("folders", "sandboxWrite", rFolders, true)
	assertOK("folders", "roRead", rFolders, true)
	assertOK("folders", "roWrite", rFolders, false)
	assertOK("folders", "rwRead", rFolders, true)
	assertOK("folders", "rwWrite", rFolders, true)
	assertOK("folders", "outsideRead", rFolders, false)
	assertOK("folders", "outsideWrite", rFolders, false)
	assertOK("folders", "metaStateRead", rFolders, false)
	assertOK("folders", "secretRead", rFolders, false)
	assertOK("folders", "secretNodeRead", rFolders, false)

	// Mode 3: full-pc (allows external temp folder, STILL blocks Indirect secrets/config & .meta!)
	rFull := runProbe("full-pc", AppFsCapabilities{Mode: FsModeFullPC})
	assertOK("full-pc", "sandboxWrite", rFull, true)
	assertOK("full-pc", "ownConfigWrite", rFull, true)
	assertOK("full-pc", "outsideRead", rFull, true)
	assertOK("full-pc", "outsideWrite", rFull, true)
	assertOK("full-pc", "metaStateRead", rFull, false)
	assertOK("full-pc", "secretRead", rFull, false)
	assertOK("full-pc", "secretNodeRead", rFull, false)
	assertOK("full-pc", "mcpSecretRead", rFull, false)
	assertOK("full-pc", "configRead", rFull, false)
	assertOK("full-pc", "tokenRead", rFull, false)
}

func TestRunAppServer_CapabilityDenials_SelfIPCSSRF_FilesAPI_AndShellSecretGuard(t *testing.T) {
	t.Parallel()

	configDir := t.TempDir()
	secretPath := filepath.Join(configDir, "secrets.json")
	if err := os.WriteFile(secretPath, []byte(`{"api":"TOP_SECRET_VALUE"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store := NewStore(configDir)
	_, err := store.CreateApp(AppManifest{
		ID:       "sec-audit",
		Name:     "Security Audit App",
		Category: CategoryUtilities,
		Backend:  AppBackendSpec{Mode: BackendOnDemand},
	}, testGoodIconSVG, "")
	if err != nil {
		t.Fatal(err)
	}
	appDir, _ := store.AppDir("sec-audit")

	backendJS := `
import { createApp } from "indirect:app";

const app = createApp();

app.rpc("filesRoundTrip", async () => {
  await app.files.mkdir("sub/nested");
  await app.files.writeJson("sub/nested/data.json", { hello: "world" });
  const parsed = await app.files.readJson("sub/nested/data.json");
  await app.files.writeBase64("sub/bin.dat", "aGVsbG8=");
  const b64 = await app.files.readBase64("sub/bin.dat");
  await app.files.copy("sub/bin.dat", "sub/bin-copy.dat");
  await app.files.move("sub/bin-copy.dat", "sub/bin-moved.dat");
  const st = await app.files.stat("sub/bin-moved.dat");
  const ex = await app.files.exists("sub/bin-moved.dat");
  const list = await app.files.listDir("sub", { recursive: true });
  await app.files.remove("sub/bin-moved.dat");
  const exAfter = await app.files.exists("sub/bin-moved.dat");
  return {
    parsed,
    b64,
    stSize: st.size,
    ex,
    exAfter,
    listCount: list.length,
    rootsCount: app.files.roots().length,
    hasAppDataDir: Boolean(app.files.appDataDir()),
    hasHomeDir: Boolean(app.files.homeDir()),
  };
});

app.rpc("deniedOps", async ({ selfUrl }) => {
  const tryErr = async (fn) => {
    try { await fn(); return ""; } catch (e) { return String(e && e.message ? e.message : e); }
  };
  return {
    aiErr: await tryErr(() => app.ai.complete("hi")),
    notifyErr: await tryErr(() => app.notify.send({ title: "x" })),
    shellErr: await tryErr(() => app.shell.run("echo hi")),
    selfIpcErr: await tryErr(() => app.fetchJson(selfUrl)),
  };
});

app.rpc("shellReadSecret", async ({ secretPath }) => {
  return await app.shell.run("cat " + JSON.stringify(secretPath));
});

export default app;
`
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(backendJS), 0o600); err != nil {
		t.Fatal(err)
	}

	// Server 1: all privileged caps OFF (except LocalNetwork=true to verify self-IPC is STILL blocked!).
	info1, stop1, _ := startTestAppServer(t, ServerConfig{
		AppID:               "sec-audit",
		AppDir:              appDir,
		ConfigDir:           configDir,
		GrantedCapabilities: AppCapabilities{Network: AppNetworkCapabilities{LocalNetwork: true}},
	})
	defer stop1()

	_, fRes := rpcPost(t, info1, "filesRoundTrip", nil)
	if fRes["ok"] != true {
		t.Fatalf("filesRoundTrip failed: %#v", fRes)
	}
	fd := fRes["data"].(map[string]any)
	if fd["b64"] != "aGVsbG8=" || fd["stSize"].(float64) != 5 || fd["ex"] != true || fd["exAfter"] != false || fd["hasAppDataDir"] != true {
		t.Fatalf("unexpected filesRoundTrip result: %#v", fd)
	}

	_, dRes := rpcPost(t, info1, "deniedOps", map[string]any{"selfUrl": info1.BaseURL + "/health"})
	if dRes["ok"] != true {
		t.Fatalf("deniedOps failed: %#v", dRes)
	}
	dd := dRes["data"].(map[string]any)
	for _, k := range []string{"aiErr", "notifyErr", "shellErr", "selfIpcErr"} {
		if !strings.Contains(dd[k].(string), "EACCES") {
			t.Fatalf("expected EACCES for %s, got %q", k, dd[k])
		}
	}

	// Server 2: Shell=true AND FullPC=true — embedded unish STILL MUST block Indirect secrets.json!
	info2, stop2, _ := startTestAppServer(t, ServerConfig{
		AppID:     "sec-audit",
		AppDir:    appDir,
		ConfigDir: configDir,
		GrantedCapabilities: AppCapabilities{
			Shell: true,
			FS:    AppFsCapabilities{Mode: FsModeFullPC},
		},
	})
	defer stop2()

	_, sRes := rpcPost(t, info2, "shellReadSecret", map[string]any{"secretPath": filepath.ToSlash(secretPath)})
	if sRes["ok"] != true {
		t.Fatalf("shellReadSecret RPC failed: %#v", sRes)
	}
	sd := sRes["data"].(map[string]any)
	if strings.Contains(sd["stdout"].(string), "TOP_SECRET_VALUE") {
		t.Fatalf("CRITICAL: shell leaked Indirect secrets.json in full-pc mode: %#v", sd)
	}
	if sd["exitCode"].(float64) == 0 {
		t.Fatalf("expected non-zero exit code when shell tries to read secrets.json: %#v", sd)
	}
}

