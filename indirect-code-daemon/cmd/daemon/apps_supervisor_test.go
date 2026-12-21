package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/filetrack"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/skills"
)

const testAppleIconSVG = `<svg viewBox="0 0 128 128" xmlns="http://www.w3.org/2000/svg">
  <defs>
    <linearGradient id="bg" x1="0" y1="0" x2="1" y2="1">
      <stop offset="0%" stop-color="#3B82F6"/>
      <stop offset="100%" stop-color="#1D4ED8"/>
    </linearGradient>
  </defs>
  <rect x="0" y="0" width="128" height="128" rx="28" fill="url(#bg)"/>
  <circle cx="64" cy="64" r="30" fill="#FFFFFF" opacity="0.92"/>
  <path d="M52 64 L61 73 L78 55" fill="none" stroke="#1D4ED8" stroke-width="8" stroke-linecap="round" stroke-linejoin="round"/>
</svg>`

const testEmojiIconSVG = `<svg viewBox="0 0 128 128" xmlns="http://www.w3.org/2000/svg"><text x="32" y="80">🚀</text></svg>`

const testAppBackendJS = `
import { createApp } from "indirect:app";

const app = createApp();

app.rpc("ping", async ({ msg }) => {
  console.log("ping called: " + (msg || ""));
  return { pong: msg || "ok" };
});

app.rpc("echoSecrets", async () => {
  let blocked = false;
  try {
    app.secrets.get("FORBIDDEN_KEY");
  } catch (e) {
    blocked = String(e.message || e).includes("EACCES");
  }
  return {
    allowed: app.secrets.get("ALLOWED_KEY"),
    list: app.secrets.list(),
    blocked,
  };
});

app.rpc("streamWords", async ({ words }, ctx) => {
  for (const w of (words || [])) {
    ctx.emit(w);
  }
  return { count: (words || []).length };
});

app.rpc("saveNote", async ({ id, text }) => {
  await app.db.put("notes", id, { text });
  return { saved: id };
});

app.rpc("getNote", async ({ id }) => {
  return await app.db.getDoc("notes", id);
});

app.rpc("fireEvents", async () => {
  app.events.emit("item_updated", { id: "n1" });
  await app.notify.send({ title: "Sync complete", body: "1 item updated", tag: "sync" });
  return { fired: true };
});

export default app;
`

type appsTestHarness struct {
	t        *testing.T
	dataDir  string
	cfgCell  *configCell
	wsAct    *wsActor
	bgSup    *bgSupervisor
	sessSup  *sessionSupervisor
	admin    *sessionAdmin
	secrets  *secretsStore
	appsSup  *appsSupervisor
	wsSrv    *wsServer
	wg       sync.WaitGroup
	evMu     sync.Mutex
	events   []map[string]any
	notified []string
}

func newAppsTestHarness(t *testing.T, gatewayURL string) *appsTestHarness {
	t.Helper()
	dataDir := t.TempDir()
	cfg := defaultConfig()
	cfg.HostID = "host-test-apps"
	cfg.GatewayURL = gatewayURL
	cfg.DaemonToken = "daemon-tok-test"
	cfg.APIKey = "api-key-test"
	cell := &configCell{configDir: dataDir}
	cell.store(cfg)

	wsAct := newWSActor()
	bgSup := newBGSupervisor(dataDir)
	projAct := newProjectsActor(dataDir)
	sessSup := newSessionSupervisor(dataDir, cell, wsAct, bgSup)
	sec := newSecretsStore(dataDir)
	sessSup.secrets = sec

	h := &appsTestHarness{
		t:       t,
		dataDir: dataDir,
		cfgCell: cell,
		wsAct:   wsAct,
		bgSup:   bgSup,
		sessSup: sessSup,
		secrets: sec,
	}

	emitFn := func(ev any) {
		wsAct.emit(ev)
	}
	wsAct.send = func(ev any) error {
		if m, ok := ev.(map[string]any); ok {
			h.evMu.Lock()
			h.events = append(h.events, m)
			h.evMu.Unlock()
		}
		return nil
	}
	notifyFn := func(col string) {
		h.evMu.Lock()
		h.notified = append(h.notified, col)
		h.evMu.Unlock()
	}
	hostFn := func() string { return cell.load().HostID }

	sessSup.emitFn = emitFn
	sessSup.notifyFn = notifyFn

	admin := &sessionAdmin{
		dataDir: dataDir,
		route:   sessSup.route,
		purge:   sessSup.purge,
		bg:      bgSup,
		cfg:     cell,
		emit:    emitFn,
		onEvent: notifyFn,
		search:  sessSup.searchRef(),
	}
	h.admin = admin

	appsSup := newAppsSupervisor(dataDir, dataDir, dataDir, cell, sec, nil)
	appsSup.admin = admin
	appsSup.emit = emitFn
	appsSup.notify = notifyFn
	appsSup.hostID = hostFn
	h.appsSup = appsSup
	sessSup.appsSup = appsSup

	wsSrv := newWSServer(dataDir, cell, sessSup, bgSup, projAct, admin, wsAct)
	wsSrv.appsSup = appsSup
	h.wsSrv = wsSrv

	h.wg.Add(4)
	go wsAct.run(&h.wg)
	go bgSup.run(&h.wg)
	go sessSup.run(&h.wg)
	go appsSup.run(&h.wg)

	t.Cleanup(func() {
		appsSup.Stop()
		sessSup.control <- shutdownMsg{}
		bgSup.control <- shutdownMsg{}
		wsAct.control <- shutdownMsg{}
		h.wg.Wait()
	})

	// Wait briefly for callback server listener to bind.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(appsSup.ActiveControlPorts()) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	return h
}

func (h *appsTestHarness) findEvent(pred func(map[string]any) bool) map[string]any {
	h.evMu.Lock()
	defer h.evMu.Unlock()
	for i := len(h.events) - 1; i >= 0; i-- {
		if pred(h.events[i]) {
			return h.events[i]
		}
	}
	return nil
}

func (h *appsTestHarness) waitEvent(timeout time.Duration, pred func(map[string]any) bool) map[string]any {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ev := h.findEvent(pred); ev != nil {
			return ev
		}
		time.Sleep(15 * time.Millisecond)
	}
	return nil
}

func TestAppsLifecycleCreateSetManifestTestDeployRPCAndCallbacks(t *testing.T) {
	// Mock gateway lint server to verify LintFrontend POST payload & auth.
	var lintAuth string
	var lintReqBody map[string]any
	gwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/indirect-code/apps/lint" && r.Method == http.MethodPost {
			lintAuth = r.Header.Get("Authorization")
			_ = json.NewDecoder(r.Body).Decode(&lintReqBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true,"errors":[],"warnings":["minor note"]}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer gwSrv.Close()

	h := newAppsTestHarness(t, gwSrv.URL)

	// Setup and unlock secrets vault with one granted and one ungranted secret.
	if _, err := h.secrets.Setup("test-passphrase-123"); err != nil {
		t.Fatalf("setup secrets: %v", err)
	}
	if _, err := h.secrets.SetSecrets([]SecretEntry{
		{Name: "ALLOWED_KEY", Value: "val-allowed-123"},
		{Name: "FORBIDDEN_KEY", Value: "val-forbidden-999"},
	}); err != nil {
		t.Fatalf("SetSecrets: %v", err)
	}

	ctx := context.Background()
	rec, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{
		Name:        "Focus Tracker",
		Description: "Personal focus timer",
		Category:    "productivity",
	})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	if rec.ID == "" || sessionID == "" {
		t.Fatalf("expected non-empty appID and sessionID, got app=%q sess=%q", rec.ID, sessionID)
	}
	if rec.Phase != apps.PhaseDraft {
		t.Fatalf("expected phase=draft, got %q", rec.Phase)
	}

	// Verify 1:1 linked app_builder session metadata on disk.
	disk := newDiskStore(h.dataDir)
	meta, err := disk.readMeta(sessionID)
	if err != nil {
		t.Fatalf("readMeta(%s): %v", sessionID, err)
	}
	if meta.SessionKind != SessionKindAppBuilder || meta.AppID != rec.ID {
		t.Fatalf("unexpected builder session meta: kind=%q appId=%q", meta.SessionKind, meta.AppID)
	}
	if !meta.Skills["app_builder"].Active || meta.Skills["app_builder"].Priority != 1 {
		t.Fatalf("expected locked app_builder skill at priority 1, got %+v", meta.Skills)
	}
	appDir, _ := h.appsSup.store.AppDir(rec.ID)
	if filepath.Clean(meta.CWD) != filepath.Clean(appDir) {
		t.Fatalf("expected builder CWD=%q, got %q", appDir, meta.CWD)
	}

	// Verify skill locking: app_builder cannot be removed or switched on app_builder session,
	// and cannot be activated on a regular session.
	if !isSkillForbiddenForSession("app_builder", SessionKindMain, nil) {
		t.Fatalf("app_builder must be forbidden on main sessions")
	}
	if isSkillForbiddenForSession("app_builder", SessionKindAppBuilder, nil) {
		t.Fatalf("app_builder must be allowed on app_builder sessions")
	}
	resRoute := h.sessSup.route(sessionID, false)
	if resRoute.Error != "" {
		t.Fatalf("route builder session: %s", resRoute.Error)
	}
	resRoute.Inbox <- Envelope{
		SessionID: sessionID,
		Payload: skillsUpdateMsg{
			Set: map[string]skills.SessionSkill{
				"build": {Priority: 1, Active: true},
			},
			Unset: []string{"app_builder"},
		},
	}
	syncCh := make(chan struct{})
	resRoute.Inbox <- Envelope{
		SessionID: sessionID,
		Payload:   hookMsg{fn: func() { close(syncCh) }},
	}
	<-syncCh
	metaAfterSkill, err := disk.readMeta(sessionID)
	if err != nil {
		t.Fatalf("readMeta after skillsUpdate: %v", err)
	}
	if !metaAfterSkill.Skills["app_builder"].Active || metaAfterSkill.Skills["app_builder"].Priority != 1 {
		t.Fatalf("expected app_builder to remain locked at priority 1, got %+v", metaAfterSkill.Skills)
	}
	if metaAfterSkill.Skills["build"].Active {
		t.Fatalf("base skill build must not be active on app_builder session: %+v", metaAfterSkill.Skills)
	}

	// Build a minimal turnBridge for appToolBridge tests.
	tb := &turnBridge{
		cfg: *h.cfgCell.load(),
		snap: workerSnapshot{
			sessionKind: SessionKindAppBuilder,
			appID:       rec.ID,
			cwd:         appDir,
		},
		env: workerEnv{
			cfg:     h.cfgCell,
			appsSup: h.appsSup,
			secrets: h.secrets,
		},
		sessionCWD: appDir,
	}
	bridge := newAppToolBridge(tb)

	// Verify .meta/ write refusal defense-in-depth.
	refusal := tb.appBuilderMetaWriteRefusal(provider.ToolCallBlock{
		Name:      "write",
		Arguments: json.RawMessage(`{"path":".meta/state.json","content":"{}"}`),
	})
	if refusal == "" {
		t.Fatalf("expected write to .meta/state.json to be refused in app_builder session")
	}

	// Reject emoji SVG icon.
	manifestRaw, _ := json.Marshal(apps.AppManifest{
		ID:          rec.ID,
		Name:        "Focus Pro",
		Description: "Local focus tracker",
		Category:    "productivity",
		Backend:     apps.AppBackendSpec{Mode: apps.BackendOnDemand, Entry: "backend/server.js"},
		Capabilities: apps.AppCapabilities{
			AI:            true,
			Storage:       true,
			Notifications: true,
			Secrets:       []string{"ALLOWED_KEY"},
		},
	})
	if _, _, err := bridge.SetManifest(ctx, tools.AppManifestInput{
		Manifest: manifestRaw,
		IconSVG:  testEmojiIconSVG,
	}); err == nil {
		t.Fatalf("expected emoji icon_svg to be rejected")
	}

	// Accept valid Apple-style 128x128 SVG icon.
	summaryOut, pending, err := bridge.SetManifest(ctx, tools.AppManifestInput{
		Manifest: manifestRaw,
		IconSVG:  testAppleIconSVG,
	})
	if err != nil {
		t.Fatalf("SetManifest valid: %v", err)
	}
	if !strings.Contains(summaryOut, "Focus Pro") || !pending {
		t.Fatalf("expected summary mentioning Focus Pro and pending=true, got summary=%q pending=%v", summaryOut, pending)
	}

	// Linked session should be renamed to manifest.Name.
	renamedEv := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		return m["type"] == "session_renamed" && m["sessionId"] == sessionID && m["title"] == "Focus Pro"
	})
	if renamedEv == nil {
		t.Fatalf("expected session_renamed event for Focus Pro")
	}

	// Write frontend/App.tsx and backend/server.js.
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte(`export default function App() { return <div>Focus Pro v1</div>; }`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(testAppBackendJS), 0o600); err != nil {
		t.Fatal(err)
	}

	// TestBackend via bridge.
	testRes, err := bridge.TestBackend(ctx, `
const p = await app.call("ping", { msg: "hello" });
if (p.pong !== "hello") throw new Error("ping failed");
`)
	if err != nil {
		t.Fatalf("TestBackend error: %v", err)
	}
	if !testRes.OK {
		t.Fatalf("TestBackend not OK: err=%s output=%s", testRes.Error, testRes.Output)
	}

	// LintFrontend via bridge against mock gateway.
	lintRes, err := bridge.LintFrontend(ctx, tools.AppFrontendLintOptions{Test: "console.log('ok');"})
	if err != nil {
		t.Fatalf("LintFrontend error: %v", err)
	}
	if !lintRes.OK || len(lintRes.Warnings) != 1 {
		t.Fatalf("unexpected LintFrontend result: %+v", lintRes)
	}
	if lintAuth != "Bearer daemon-tok-test" {
		t.Fatalf("expected Bearer daemon-tok-test auth header, got %q", lintAuth)
	}
	if lintReqBody["appId"] != rec.ID || lintReqBody["entry"] != "App.tsx" {
		t.Fatalf("unexpected lint request body: %+v", lintReqBody)
	}

	// Deploy while still pendingApproval: deploys cleanly, phase=ready, backend does NOT start yet.
	deployRes, err := bridge.Deploy(ctx)
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if deployRes.BuildHash == "" || !deployRes.PendingApproval {
		t.Fatalf("unexpected deploy result: %+v", deployRes)
	}
	if _, err := h.appsSup.CallRPC(ctx, rec.ID, "ping", map[string]any{"msg": "blocked"}, "req-blocked", false, nil); err == nil {
		t.Fatalf("expected CallRPC to fail while pendingApproval=true")
	}

	// Approve pending capabilities -> enables backend start!
	updatedRec, err := h.appsSup.UpdateSettings(ctx, rec.ID, appSettingsPatch{ApprovePending: true})
	if err != nil {
		t.Fatalf("UpdateSettings ApprovePending: %v", err)
	}
	if updatedRec.PendingApproval {
		t.Fatalf("expected pendingApproval=false after approval")
	}

	// Unary CallRPC auto-starts real child `--app-server` subprocess!
	pongAny, err := h.appsSup.CallRPC(ctx, rec.ID, "ping", map[string]any{"msg": "live-child"}, "req-ping", false, nil)
	if err != nil {
		t.Fatalf("CallRPC ping: %v", err)
	}
	pongMap, _ := pongAny.(map[string]any)
	if pongMap["pong"] != "live-child" {
		t.Fatalf("unexpected ping response: %#v", pongAny)
	}

	// Verify ActiveControlPorts includes both callback server + running worker port!
	ports := h.appsSup.ActiveControlPorts()
	if len(ports) < 2 {
		t.Fatalf("expected >= 2 active control ports (callback + worker), got %v", ports)
	}

	// Secret scoping: worker ONLY receives granted secret ALLOWED_KEY, never FORBIDDEN_KEY.
	secAny, err := h.appsSup.CallRPC(ctx, rec.ID, "echoSecrets", nil, "req-sec", false, nil)
	if err != nil {
		t.Fatalf("CallRPC echoSecrets: %v", err)
	}
	secMap, _ := secAny.(map[string]any)
	if secMap["allowed"] != "val-allowed-123" || secMap["blocked"] != true {
		t.Fatalf("unexpected secret scoping result: %#v", secAny)
	}

	// Streaming CallRPC receives deltas + final result.
	var gotDeltas []string
	streamRes, err := h.appsSup.CallRPC(ctx, rec.ID, "streamWords", map[string]any{
		"words": []string{"alpha", "beta", "gamma"},
	}, "req-stream", true, func(delta any) {
		if s, ok := delta.(string); ok {
			gotDeltas = append(gotDeltas, s)
		}
	})
	if err != nil {
		t.Fatalf("CallRPC streamWords: %v", err)
	}
	if strings.Join(gotDeltas, ",") != "alpha,beta,gamma" {
		t.Fatalf("unexpected streamed deltas: %v", gotDeltas)
	}
	if sm, _ := streamRes.(map[string]any); sm["count"] != float64(3) {
		t.Fatalf("unexpected stream final result: %#v", streamRes)
	}

	// Callback server: fireEvents triggers app_event and app_push_notify on WS!
	if _, err := h.appsSup.CallRPC(ctx, rec.ID, "fireEvents", nil, "req-ev", false, nil); err != nil {
		t.Fatalf("CallRPC fireEvents: %v", err)
	}
	appEv := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "app_event" && m["appId"] == rec.ID && m["event"] == "item_updated"
	})
	if appEv == nil {
		t.Fatalf("expected app_event callback to emit WS event")
	}
	notifyEv := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "app_push_notify" && m["appId"] == rec.ID && m["title"] == "Sync complete"
	})
	if notifyEv == nil {
		t.Fatalf("expected app_push_notify callback to emit WS event")
	}

	// Verify PullPayload contains live runtime status and frontend-aligned fields (alongside built-in apps).
	pull := h.appsSup.PullPayload("host-test-apps")
	var foundPull map[string]any
	for _, item := range pull {
		if item["id"] == rec.ID {
			foundPull = item
			break
		}
	}
	if foundPull == nil {
		t.Fatalf("expected app %q in PullPayload (got %d items)", rec.ID, len(pull))
	}
	if foundPull["runtimeStatus"] != "running" || foundPull["sessionId"] != sessionID {
		t.Fatalf("unexpected PullPayload item for %q: %+v", rec.ID, foundPull)
	}

	// StopApp cleanly shuts down child worker.
	if err := h.appsSup.StopApp(rec.ID); err != nil {
		t.Fatalf("StopApp: %v", err)
	}
	if h.appsSup.IsRunning(rec.ID) {
		t.Fatalf("expected worker to be stopped")
	}
}

func TestAppsClearSessionResetDataRollbackUpdateSettingsDelete(t *testing.T) {
	h := newAppsTestHarness(t, "http://127.0.0.1:1")
	ctx := context.Background()

	rec, sessionID, err := h.appsSup.CreateApp(ctx, appCreateRequest{Name: "Notes Vault"})
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}
	rec.Manifest.Backend = apps.AppBackendSpec{Mode: apps.BackendOnDemand, Entry: "server.js"}
	if err := h.appsSup.store.SaveManifest(rec.ID, rec.Manifest); err != nil {
		t.Fatalf("SaveManifest: %v", err)
	}
	appDir, _ := h.appsSup.store.AppDir(rec.ID)
	v1Code := `export default function App() { return <div>v1</div>; }`
	v2Code := `export default function App() { return <div>v2</div>; }`
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte(v1Code), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(appDir, "backend", "server.js"), []byte(testAppBackendJS), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.appsSup.DeployApp(ctx, rec.ID); err != nil {
		t.Fatalf("Deploy v1: %v", err)
	}

	// Save persistent app data via live RPC.
	if _, err := h.appsSup.CallRPC(ctx, rec.ID, "saveNote", map[string]any{"id": "n1", "text": "persist me"}, "req-save", false, nil); err != nil {
		t.Fatalf("saveNote: %v", err)
	}

	// Populate linked app_builder session with messages, todos, compaction, and file balloons.
	res := h.sessSup.route(sessionID, false)
	if res.Error != "" {
		t.Fatalf("route builder session: %s", res.Error)
	}
	doneHook := make(chan struct{})
	res.Inbox <- Envelope{
		SessionID: sessionID,
		Payload: hookMsg{fnActor: func(a *sessionActor) {
			a.rec.Messages = []provider.Message{
				{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Build notes app"}}, TurnIndex: 1},
				{Role: provider.RoleAssistant, Content: []provider.Content{provider.TextBlock{Text: "Done"}}, TurnIndex: 1},
			}
			a.rec.TurnSeq = 1
			a.rec.Todos = []tools.TodoItem{{ID: "1", Text: "Build", Status: "completed"}}
			a.rec.Compaction = &core.CompactionState{PreviousSummary: "old summary"}
			a.rec.FileBalloons = []filetrack.TurnChanges{{TurnIndex: 1}}
			_ = a.store.saveSessionSync(a.rec)
			close(doneHook)
		}},
	}
	<-doneHook

	// ClearAppSession wipes conversation ONLY — keeps AppID, SessionKind, skills, code, AND data!
	if err := h.appsSup.ClearAppSession(rec.ID); err != nil {
		t.Fatalf("ClearAppSession: %v", err)
	}
	disk := newDiskStore(h.dataDir)
	reloaded, _, err := disk.loadSessionHotFused(sessionID, true)
	if err != nil {
		t.Fatalf("reload cleared session: %v", err)
	}
	if len(reloaded.Messages) != 0 || len(reloaded.Todos) != 0 || reloaded.Compaction != nil || len(reloaded.FileBalloons) != 0 {
		t.Fatalf("expected cleared conversation state, got msgs=%d todos=%d comp=%v balloons=%d",
			len(reloaded.Messages), len(reloaded.Todos), reloaded.Compaction, len(reloaded.FileBalloons))
	}
	if reloaded.SessionKind != SessionKindAppBuilder || reloaded.AppID != rec.ID || !reloaded.Skills["app_builder"].Active {
		t.Fatalf("ClearAppSession corrupted builder session identity: kind=%q appId=%q skills=%+v",
			reloaded.SessionKind, reloaded.AppID, reloaded.Skills)
	}
	// Verify app files and DB data survived ClearAppSession!
	feBytes, err := os.ReadFile(filepath.Join(appDir, "frontend", "App.tsx"))
	if err != nil || string(feBytes) != v1Code {
		t.Fatalf("frontend/App.tsx did not survive ClearAppSession: %v %q", err, string(feBytes))
	}
	noteDoc, err := h.appsSup.CallRPC(ctx, rec.ID, "getNote", map[string]any{"id": "n1"}, "req-get1", false, nil)
	if err != nil {
		t.Fatalf("getNote after ClearAppSession: %v", err)
	}
	if nm, _ := noteDoc.(map[string]any); nm["text"] != "persist me" {
		t.Fatalf("app data did not survive ClearAppSession: %#v", noteDoc)
	}

	// Verify buildAppBuilderContext still describes the entire app after ClearAppSession.
	appCtx := buildAppBuilderContext(h.appsSup.store, rec.ID, apps.RuntimeRunning, "")
	if !strings.Contains(appCtx, "frontend/App.tsx") || !strings.Contains(appCtx, "backend/server.js") || !strings.Contains(appCtx, "app_id: "+rec.ID) {
		t.Fatalf("buildAppBuilderContext missing expected summary:\n%s", appCtx)
	}

	// Upgrade to v2 and Deploy -> RollbackApp restores v1!
	if err := os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte(v2Code), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := h.appsSup.DeployApp(ctx, rec.ID); err != nil {
		t.Fatalf("Deploy v2: %v", err)
	}
	rolled, err := h.appsSup.RollbackApp(ctx, rec.ID)
	if err != nil {
		t.Fatalf("RollbackApp: %v", err)
	}
	if rolled == nil || rolled.BuildHash == "" {
		t.Fatalf("expected rolled back record with buildHash")
	}
	feAfterRollback, _ := os.ReadFile(filepath.Join(appDir, "frontend", "App.tsx"))
	if string(feAfterRollback) != v1Code {
		t.Fatalf("expected v1 code after rollback, got %q", string(feAfterRollback))
	}

	// ResetAppData clears DB and restarts backend cleanly!
	if err := h.appsSup.ResetAppData(ctx, rec.ID); err != nil {
		t.Fatalf("ResetAppData: %v", err)
	}
	noteAfterReset, err := h.appsSup.CallRPC(ctx, rec.ID, "getNote", map[string]any{"id": "n1"}, "req-get2", false, nil)
	if err != nil {
		t.Fatalf("getNote after ResetAppData: %v", err)
	}
	if noteAfterReset != nil {
		t.Fatalf("expected note to be cleared after ResetAppData, got %#v", noteAfterReset)
	}

	// UpdateSettings with full-pc mode persists cleanly.
	caps := apps.AppCapabilities{
		AI:      true,
		Storage: true,
		FS:      apps.AppFsCapabilities{Mode: apps.FsModeFullPC},
	}
	updated, err := h.appsSup.UpdateSettings(ctx, rec.ID, appSettingsPatch{
		Capabilities:   &caps,
		ApprovePending: true,
		BackendMode:    apps.BackendAlwaysOn,
		MemoryMB:       128,
	})
	if err != nil {
		t.Fatalf("UpdateSettings full-pc: %v", err)
	}
	if updated.GrantedCapabilities.FS.Mode != apps.FsModeFullPC || updated.Manifest.Backend.Mode != apps.BackendAlwaysOn || updated.Manifest.Backend.MemoryMB != 128 {
		t.Fatalf("unexpected updated settings: %+v", updated)
	}

	// DeleteApp stops worker, deletes app directory, and purges linked session!
	if err := h.appsSup.DeleteApp(rec.ID); err != nil {
		t.Fatalf("DeleteApp: %v", err)
	}
	if h.appsSup.IsRunning(rec.ID) {
		t.Fatalf("worker still running after DeleteApp")
	}
	if _, err := os.Stat(appDir); !os.IsNotExist(err) {
		t.Fatalf("app directory still exists after DeleteApp")
	}
	if _, err := disk.readMeta(sessionID); err == nil {
		t.Fatalf("linked app_builder session still exists after DeleteApp")
	}
}

func TestAppsWSCommandsAndPull(t *testing.T) {
	h := newAppsTestHarness(t, "http://127.0.0.1:1")

	// create_session with sessionKind=app_builder must be rejected.
	h.wsSrv.handleRaw([]byte(`{"type":"create_session","requestId":"bad-1","sessionKind":"app_builder"}`))
	errEv := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		return m["type"] == "error" && m["requestId"] == "bad-1"
	})
	if errEv == nil {
		t.Fatalf("expected error rejecting create_session for app_builder")
	}

	// create_app via WS.
	h.wsSrv.handleRaw([]byte(`{"type":"create_app","requestId":"req-create","name":"Habit Lab","category":"health"}`))
	createdEv := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "app_created" && m["requestId"] == "req-create"
	})
	if createdEv == nil || createdEv["ok"] != true {
		t.Fatalf("expected app_created ok=true, got %+v", createdEv)
	}
	appMap, _ := createdEv["app"].(map[string]any)
	appID, _ := appMap["id"].(string)
	if appID == "" {
		t.Fatalf("missing appId in app_created: %+v", createdEv)
	}

	// Write frontend/App.tsx so app_get_bundle returns it.
	appDir, _ := h.appsSup.store.AppDir(appID)
	_ = os.WriteFile(filepath.Join(appDir, "frontend", "App.tsx"), []byte(`export default () => <div/>`), 0o600)

	// pull "apps" collection.
	h.wsSrv.handleRaw([]byte(`{"type":"pull","id":"pull-1","collection":"apps"}`))
	pullEv := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		return m["type"] == "pull-response" && m["collection"] == "apps"
	})
	if pullEv == nil {
		t.Fatalf("expected pull-response for apps")
	}
	items, _ := pullEv["items"].([]map[string]any)
	foundAppInPull := false
	for _, it := range items {
		if it["id"] == appID {
			foundAppInPull = true
			break
		}
	}
	if !foundAppInPull {
		t.Fatalf("expected app %q in pull items: %#v", appID, pullEv["items"])
	}

	// app_get_bundle via WS.
	h.wsSrv.handleRaw([]byte(fmt.Sprintf(`{"type":"app_get_bundle","requestId":"req-b","appId":%q}`, appID)))
	bundleEv := h.waitEvent(2*time.Second, func(m map[string]any) bool {
		return m["type"] == "app_bundle" && m["requestId"] == "req-b"
	})
	if bundleEv == nil || bundleEv["ok"] != true || bundleEv["entry"] != "App.tsx" {
		t.Fatalf("unexpected app_bundle response: %+v", bundleEv)
	}

	// delete_app via WS.
	h.wsSrv.handleRaw([]byte(fmt.Sprintf(`{"type":"delete_app","requestId":"req-del","appId":%q}`, appID)))
	delEv := h.waitEvent(3*time.Second, func(m map[string]any) bool {
		return m["type"] == "app_deleted" && m["requestId"] == "req-del"
	})
	if delEv == nil || delEv["ok"] != true {
		t.Fatalf("unexpected app_deleted response: %+v", delEv)
	}
	h.wsSrv.waitForLanes()
}

func TestCLIAppsListInspectDoctorDelete(t *testing.T) {
	dataDir := t.TempDir()
	st := apps.NewStore(dataDir)
	_, err := st.CreateApp(apps.AppManifest{
		ID:          "cli-demo",
		Name:        "CLI Demo",
		Description: "Test app for CLI",
		Category:    "utilities",
		Backend:     apps.AppBackendSpec{Mode: apps.BackendNone},
	}, testAppleIconSVG, "")
	if err != nil {
		t.Fatalf("CreateApp: %v", err)
	}

	runCLI := func(args ...string) (int, string, string) {
		var out, errBuf bytes.Buffer
		full := append([]string{"--data-dir", dataDir, "--json"}, args...)
		handled, code := runCLIWithIO(full, strings.NewReader(""), &out, &errBuf)
		if !handled {
			t.Fatalf("CLI did not handle %v", args)
		}
		return code, out.String(), errBuf.String()
	}

	// apps list --json
	code, out, errOut := runCLI("apps", "list")
	if code != 0 {
		t.Fatalf("apps list exit=%d err=%s out=%s", code, errOut, out)
	}
	var listResp map[string]any
	if err := json.Unmarshal([]byte(out), &listResp); err != nil {
		t.Fatalf("invalid json from apps list: %v\n%s", err, out)
	}
	if listResp["count"] != float64(1) {
		t.Fatalf("expected count=1, got %+v", listResp)
	}

	// apps inspect cli-demo --json
	code, out, errOut = runCLI("apps", "inspect", "cli-demo")
	if code != 0 {
		t.Fatalf("apps inspect exit=%d err=%s out=%s", code, errOut, out)
	}
	if !strings.Contains(out, `"CLI Demo"`) {
		t.Fatalf("expected CLI Demo in inspect output:\n%s", out)
	}

	// apps doctor --json
	code, out, errOut = runCLI("apps", "doctor")
	if code != 0 {
		t.Fatalf("apps doctor exit=%d err=%s out=%s", code, errOut, out)
	}
	var docResp map[string]any
	if err := json.Unmarshal([]byte(out), &docResp); err != nil {
		t.Fatalf("invalid json from apps doctor: %v", err)
	}
	if docResp["healthy"] != true || docResp["total"] != float64(1) {
		t.Fatalf("unexpected apps doctor report: %+v", docResp)
	}

	// apps delete without --yes requires confirmation (exit code 2).
	code, _, _ = runCLI("apps", "delete", "cli-demo")
	if code != 2 {
		t.Fatalf("expected exit code 2 without --yes, got %d", code)
	}

	// apps delete with --yes succeeds.
	code, out, errOut = runCLI("apps", "delete", "cli-demo", "--yes")
	if code != 0 {
		t.Fatalf("apps delete --yes exit=%d err=%s out=%s", code, errOut, out)
	}
}
