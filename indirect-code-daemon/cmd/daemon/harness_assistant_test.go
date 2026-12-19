package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/italoalmeida0/unish/pkg/unish"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/skills"
)

func TestHarnessAssistant_HardBlockedDaemonSecretPaths(t *testing.T) {
	daemonRoot := t.TempDir()
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	skillsDirPath := filepath.Join(slotDir, "skills")
	logsDir := filepath.Join(daemonRoot, "logs")
	mcpPidsDir := filepath.Join(daemonRoot, "mcp_pids")
	wsDir := t.TempDir()

	for _, d := range []string{skillsDirPath, logsDir, mcpPidsDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tools.RegisterProtectedDaemonRoot(daemonRoot)

	hardBlockedFiles := []string{
		filepath.Join(daemonRoot, "secrets.json"),
		filepath.Join(daemonRoot, "secrets.enc"),
		filepath.Join(daemonRoot, "secrets_transport.key"),
		filepath.Join(daemonRoot, "mcp_secrets.json"),
		filepath.Join(daemonRoot, "mcp_oauth_tokens.json"),
		filepath.Join(daemonRoot, "admin-ipc.json"),
		filepath.Join(slotDir, "config.json"),
		filepath.Join(skillsDirPath, "private.key"),
		filepath.Join(skillsDirPath, "cert.pem"),
		filepath.Join(skillsDirPath, "bundle.p12"),
		filepath.Join(skillsDirPath, "bundle.pfx"),
		filepath.Join(mcpPidsDir, "srv.pid"),
	}
	for _, p := range hardBlockedFiles {
		if err := os.WriteFile(p, []byte("TOP_SECRET_VALUE"), 0o600); err != nil {
			t.Fatal(err)
		}
		if !tools.IsHardBlockedDaemonSecretPath(p) {
			t.Fatalf("IsHardBlockedDaemonSecretPath(%q) = false, want true", p)
		}
	}

	customSkill := filepath.Join(skillsDirPath, "custom.js")
	if err := os.WriteFile(customSkill, []byte(`export default { name: "custom", description: "ok", body: "hi" };`), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(logsDir, "daemon.log")
	if err := os.WriteFile(logFile, []byte("daemon boot ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// HarnessAssistant sandbox EVEN in "full" mode and EVEN if daemonRoot/slotDir are in ExtraRoots
	// MUST unconditionally deny EVERY hard-blocked secret/config path!
	for _, mode := range []string{"ask", "auto", "full"} {
		sb := tools.NewSandbox(wsDir)
		sb.SetHarnessAssistant(true)
		sb.AllowExtra(daemonRoot) // adversarial broad ExtraRoot
		sb.AllowExtra(skillsDirPath)
		sb.AllowReadOnlyExtra(logsDir)
		sb.SetInteractivePolicy(mode, nil)

		for _, secretPath := range hardBlockedFiles {
			if err := sb.CheckReadPath(secretPath); err == nil {
				t.Fatalf("mode=%s HarnessAssistant CheckReadPath(%q) unexpectedly succeeded", mode, secretPath)
			}
			if err := sb.CheckWritePath(secretPath); err == nil {
				t.Fatalf("mode=%s HarnessAssistant CheckWritePath(%q) unexpectedly succeeded", mode, secretPath)
			}
			if err := sb.CheckWalkedReadEntry(secretPath, nil); err == nil {
				t.Fatalf("mode=%s HarnessAssistant CheckWalkedReadEntry(%q) unexpectedly succeeded", mode, secretPath)
			}
		}

		// PolicyRuntime (unish) must also hard-deny all secret paths even in full mode!
		spec := sb.BuildRuntimeJail(filepath.Join(daemonRoot, "brain", "sess_ha"))
		if spec == nil {
			t.Fatalf("mode=%s BuildRuntimeJail returned nil", mode)
		}
		rt, err := tools.NewPolicyRuntime(*spec, nil, func(ctx context.Context, req tools.MidExecApprovalReq) (tools.MidExecApprovalResp, error) {
			return tools.MidExecApprovalResp{Decision: "once"}, nil
		})
		if err != nil {
			t.Fatalf("mode=%s NewPolicyRuntime: %v", mode, err)
		}
		for _, secretPath := range hardBlockedFiles {
			for _, op := range []unish.AccessOp{unish.OpRead, unish.OpWrite, unish.OpDelete} {
				if err := rt.Hook().CheckAccess(context.Background(), unish.AccessRequest{
					Op:      op,
					Path:    secretPath,
					RawPath: secretPath,
				}); err == nil {
					t.Fatalf("mode=%s PolicyRuntime op=%v on hard-blocked %q unexpectedly succeeded", mode, op, secretPath)
				}
			}
		}
	}

	// Symlink inside <slot>/skills pointing at <slot>/config.json must ALSO be hard-blocked!
	symlinkPath := filepath.Join(skillsDirPath, "sneaky.js")
	if err := os.Symlink(filepath.Join(slotDir, "config.json"), symlinkPath); err == nil {
		if !tools.IsHardBlockedDaemonSecretPath(symlinkPath) {
			t.Fatalf("IsHardBlockedDaemonSecretPath(symlink->config.json) = false, want true")
		}
		sb := tools.NewSandbox(wsDir)
		sb.SetHarnessAssistant(true)
		sb.AllowExtra(skillsDirPath)
		sb.SetInteractivePolicy("full", nil)
		if err := sb.CheckReadPath(symlinkPath); err == nil {
			t.Fatal("HarnessAssistant CheckReadPath followed symlink to config.json")
		}
		if err := sb.CheckWritePath(symlinkPath); err == nil {
			t.Fatal("HarnessAssistant CheckWritePath followed symlink to config.json")
		}
	}
}

func TestHarnessAssistant_ScopedSandboxAndLoopbackPortIsolation(t *testing.T) {
	daemonRoot := t.TempDir()
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	skillsDirPath := filepath.Join(slotDir, "skills")
	logsDir := filepath.Join(daemonRoot, "logs")
	wsDir := t.TempDir()
	brainDir := filepath.Join(daemonRoot, "brain", "sess_test")

	for _, d := range []string{skillsDirPath, logsDir, brainDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	tools.RegisterProtectedDaemonRoot(daemonRoot)

	customSkill := filepath.Join(skillsDirPath, "custom.js")
	if err := os.WriteFile(customSkill, []byte(`export default { name: "custom", description: "ok", body: "hi" };`), 0o644); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(logsDir, "daemon.log")
	if err := os.WriteFile(logFile, []byte("boot ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ipcFile := filepath.Join(daemonRoot, "admin-ipc.json")
	if err := os.WriteFile(ipcFile, []byte(`{"token":"secret-ipc-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	const adminPort = 43219

	// 1. HarnessAssistant sandbox: allows read/write <slot>/skills/custom.js, read <root>/logs/daemon.log,
	//    denies write <root>/logs/daemon.log, allows loopback connect to adminPort, preserves harness env vars!
	haSB := tools.NewSandbox(wsDir)
	haSB.SetHarnessAssistant(true)
	haSB.AllowExtra(skillsDirPath)
	haSB.AllowReadOnlyExtra(logsDir)
	haSB.AllowLoopbackPort(adminPort)
	haSB.SetExtraEnv(map[string]string{
		envIndirectBin:    "/bin/indirect-code",
		envAdminIPCAddr:   fmt.Sprintf("127.0.0.1:%d", adminPort),
		envAdminIPCToken:  "tok-harness-secret",
	})
	haSB.SetInteractivePolicy("auto", nil)

	if err := haSB.CheckReadPath(customSkill); err != nil {
		t.Fatalf("HarnessAssistant CheckReadPath(custom.js) failed: %v", err)
	}
	if err := haSB.CheckWritePath(customSkill); err != nil {
		t.Fatalf("HarnessAssistant CheckWritePath(custom.js) failed: %v", err)
	}
	if err := haSB.CheckReadPath(logFile); err != nil {
		t.Fatalf("HarnessAssistant CheckReadPath(daemon.log) failed: %v", err)
	}
	if err := haSB.CheckWritePath(logFile); err == nil {
		t.Fatal("HarnessAssistant CheckWritePath(daemon.log) MUST be denied (read-only root)")
	}

	haSpec := haSB.BuildRuntimeJail(brainDir)
	haRT, err := tools.NewPolicyRuntime(*haSpec, nil, nil)
	if err != nil {
		t.Fatalf("HarnessAssistant NewPolicyRuntime: %v", err)
	}
	if err := haRT.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:         unish.OpNetConnect,
		Host:       "127.0.0.1",
		Port:       adminPort,
		ResolvedIP: "127.0.0.1",
	}); err != nil {
		t.Fatalf("HarnessAssistant OpNetConnect(127.0.0.1:%d) failed: %v", adminPort, err)
	}
	// Non-loopback host on the same port must still NOT be auto-allowed by AllowedLoopbackPorts.
	if err := haRT.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:         unish.OpNetConnect,
		Host:       "169.254.169.254",
		Port:       adminPort,
		ResolvedIP: "169.254.169.254",
	}); err == nil {
		t.Fatal("HarnessAssistant OpNetConnect to cloud metadata MUST remain denied")
	}
	// PrepareEnv in HarnessAssistant preserves INDIRECT_ADMIN_IPC_* while scrubbing other secrets.
	preparedHA := haRT.PrepareEnv([]string{
		"PATH=/usr/bin",
		envAdminIPCAddr + "=127.0.0.1:43219",
		envAdminIPCToken + "=tok-harness-secret",
		"META_API_KEY=should-be-stripped",
		"INDIRECT_OTHER=should-be-stripped",
	})
	joinedHA := strings.Join(preparedHA, "\n")
	if !strings.Contains(joinedHA, envAdminIPCToken+"=tok-harness-secret") {
		t.Fatalf("HarnessAssistant PrepareEnv stripped %s", envAdminIPCToken)
	}
	if strings.Contains(joinedHA, "META_API_KEY") || strings.Contains(joinedHA, "INDIRECT_OTHER") {
		t.Fatalf("HarnessAssistant PrepareEnv failed to scrub non-harness secrets: %s", joinedHA)
	}

	// 2. Normal session sandbox: MUST hard-block <slot>/skills/custom.js writes, admin-ipc.json,
	//    and dialing adminPort (even in full mode!).
	for _, mode := range []string{"auto", "full"} {
		normSB := tools.NewSandbox(wsDir)
		normSB.AllowExtra(brainDir)
		normSB.BlockLoopbackPort(adminPort)
		normSB.SetInteractivePolicy(mode, nil)

		if err := normSB.CheckWritePath(customSkill); err == nil {
			t.Fatalf("mode=%s normal session CheckWritePath(custom.js) MUST be denied", mode)
		}
		if err := normSB.CheckReadPath(ipcFile); err == nil {
			t.Fatalf("mode=%s normal session CheckReadPath(admin-ipc.json) MUST be denied", mode)
		}
		normSpec := normSB.BuildRuntimeJail(brainDir)
		normRT, err := tools.NewPolicyRuntime(*normSpec, nil, nil)
		if err != nil {
			t.Fatalf("mode=%s normal NewPolicyRuntime: %v", mode, err)
		}
		if err := normRT.Hook().CheckAccess(context.Background(), unish.AccessRequest{
			Op:         unish.OpNetConnect,
			Host:       "127.0.0.1",
			Port:       adminPort,
			ResolvedIP: "127.0.0.1",
		}); err == nil {
			t.Fatalf("mode=%s normal session OpNetConnect to blocked admin IPC port %d MUST be denied", mode, adminPort)
		}
		if err := normRT.Hook().CheckAccess(context.Background(), unish.AccessRequest{
			Op:      unish.OpRead,
			Path:    ipcFile,
			RawPath: ipcFile,
		}); err == nil {
			t.Fatalf("mode=%s normal session OpRead(admin-ipc.json) MUST be denied", mode)
		}
		if mode == "auto" {
			preparedNorm := normRT.PrepareEnv([]string{
				envAdminIPCToken + "=must-be-stripped",
			})
			if strings.Contains(strings.Join(preparedNorm, "\n"), "must-be-stripped") {
				t.Fatal("normal session PrepareEnv failed to strip INDIRECT_ADMIN_IPC_TOKEN")
			}
		}
	}
}

func TestHarnessAssistant_SessionCreationHomePinningAndModeLock(t *testing.T) {
	dataDir := t.TempDir()
	projectDir := t.TempDir()
	homeDir, err := os.UserHomeDir()
	if err != nil || homeDir == "" {
		t.Skip("os.UserHomeDir unavailable")
	}

	skillRegistry().initFrom(dataDir)

	origSel := &ModelSelection{
		Model: "claude-orig",
		SessionOptions: SessionOptions{
			Mode:   "agentic",
			Effort: "high",
			Access: "auto",
		},
	}
	cfg := defaultConfig()
	cfg.HostID = "host-test-ha"
	cfg.Name = "test-host"
	cfg.LastSelection = origSel
	if err := saveDaemonConfig(dataDir, cfg); err != nil {
		t.Fatal(err)
	}
	var cfgCell configCell
	cfgCell.store(cfg)

	var evMu sync.Mutex
	var emitted []map[string]any
	wsAct := newWSActor()
	wsAct.send = func(ev any) error {
		if m, ok := ev.(map[string]any); ok {
			evMu.Lock()
			emitted = append(emitted, m)
			evMu.Unlock()
		}
		return nil
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go wsAct.run(&wg)

	sup := newSessionSupervisor(dataDir, &cfgCell, wsAct, nil)
	sup.emitFn = func(ev any) { wsAct.emit(ev) }
	sup.notifyFn = func(string) {}
	wg.Add(1)
	go sup.run(&wg)
	defer func() {
		sup.control <- shutdownMsg{}
		wsAct.control <- shutdownMsg{}
		wg.Wait()
	}()

	admin := &sessionAdmin{
		dataDir: dataDir,
		route:   sup.route,
		purge:   sup.purge,
		cfg:     &cfgCell,
		emit:    func(ev any) { wsAct.emit(ev) },
	}
	ws := &wsServer{
		dataDir:   dataDir,
		configDir: dataDir,
		cfg:       &cfgCell,
		ws:        wsAct,
		sessions:  sup,
		admin:     admin,
	}

	// Send create_session with sessionKind: "harness_assistant", a non-home CWD, and mode "talk".
	createRaw, _ := json.Marshal(map[string]any{
		"type":        "create_session",
		"requestId":   "req-ha-1",
		"cwd":         projectDir,
		"model":       "claude-ha-override",
		"sessionKind": SessionKindHarnessAssist,
		"options": map[string]any{
			"mode":   "talk",
			"effort": "low",
			"access": "auto",
			"skills": []map[string]any{
				{"name": "talk"},
				{"name": "build"},
			},
		},
	})
	ws.handleRaw(createRaw)

	var createdID string
	var createdSess map[string]any
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && createdID == "" {
		evMu.Lock()
		for _, ev := range emitted {
			if ev["type"] == "session_created" {
				if sess, ok := ev["session"].(map[string]any); ok {
					createdSess = sess
					createdID, _ = sess["id"].(string)
				}
			}
		}
		evMu.Unlock()
		if createdID == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if createdID == "" {
		t.Fatalf("expected session_created event, got %+v", emitted)
	}

	// 1. Pinned to Home CWD (NOT projectDir), mode forced to agentic, kind == harness_assistant.
	gotCWD, _ := createdSess["cwd"].(string)
	absHome, _ := filepath.Abs(homeDir)
	absGot, _ := filepath.Abs(gotCWD)
	if !pathSamePlatform(absGot, absHome) {
		t.Fatalf("harness_assistant CWD = %q, want Home %q", absGot, absHome)
	}
	if kind, _ := createdSess["kind"].(string); kind != SessionKindHarnessAssist {
		t.Fatalf("session_created kind = %q, want %q", kind, SessionKindHarnessAssist)
	}

	// 2. Does NOT overwrite LastSelection.
	afterCfg := cfgCell.load()
	if afterCfg.LastSelection == nil || afterCfg.LastSelection.Model != "claude-orig" || afterCfg.LastSelection.Effort != "high" {
		t.Fatalf("harness_assistant creation overwrote LastSelection: %+v", afterCfg.LastSelection)
	}

	// 3. Visible in listSessionSummaries with Kind == "harness_assistant" (NOT hidden as child).
	if isChildSessionKind(SessionKindHarnessAssist) {
		t.Fatal("isChildSessionKind(harness_assistant) MUST be false")
	}
	summaries := listSessionSummaries(dataDir)
	var found *SessionSummary
	for i := range summaries {
		if summaries[i].ID == createdID {
			found = &summaries[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("harness_assistant session %q missing from listSessionSummaries", createdID)
	}
	if found.Kind != SessionKindHarnessAssist {
		t.Fatalf("summary.Kind = %q, want %q", found.Kind, SessionKindHarnessAssist)
	}
	if found.Options == nil || found.Options.Mode != "agentic" {
		t.Fatalf("summary.Options.Mode = %+v, want agentic", found.Options)
	}
	haSk, ok := found.Skills["harness_assistant"]
	if !ok || !haSk.Active || haSk.Priority != 1 || haSk.Usable != "never" {
		t.Fatalf("harness_assistant skill not locked active@1: %+v", found.Skills)
	}
	if found.Skills["build"].Active || found.Skills["talk"].Active {
		t.Fatalf("competing base skills should not be active: %+v", found.Skills)
	}

	// 4. Hard Mode Lock: configure_session trying to switch to "talk" must keep mode "agentic"!
	res := sup.route(createdID, false)
	if res.Error != "" {
		t.Fatalf("route harness_assistant session failed: %s", res.Error)
	}
	res.Inbox <- Envelope{Payload: configureMsg{
		Model:   "claude-ha-override",
		Options: SessionOptions{Mode: "talk", Effort: "medium", Access: "auto"},
	}}
	// Attempt to deactivate/unset harness_assistant and activate "build" / "plan" via skillsUpdateMsg.
	res.Inbox <- Envelope{Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{
			"harness_assistant": {Active: false},
			"build":             {Active: true},
			"plan":              {Active: true},
		},
		Unset: []string{"harness_assistant"},
	}}

	rr := make(chan any, 1)
	res.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr}}
	select {
	case out := <-rr:
		rd := out.(readResult)
		rec := rd.Payload.(*SessionRecord)
		if rec.Options.Mode != "agentic" {
			t.Fatalf("after configure_session(talk), Mode = %q, want agentic", rec.Options.Mode)
		}
		st := rec.Skills["harness_assistant"]
		if !st.Active || st.Priority != 1 || st.Usable != "never" {
			t.Fatalf("after skillsUpdateMsg(deactivate/unset), harness_assistant = %+v, want active@1", st)
		}
		if rec.Skills["build"].Active || rec.Skills["plan"].Active {
			t.Fatalf("after skillsUpdateMsg(build/plan), competing base skills activated: %+v", rec.Skills)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout reading harness_assistant actor state")
	}

	// 5. Normal session MUST NEVER be allowed to activate "harness_assistant".
	if !admin.createSession(projectDir, "Normal", "claude-orig", SessionOptions{Mode: "agentic", Access: "auto", Skills: []SkillChoice{{Name: "build"}}}, "req-norm") {
		t.Fatal("failed creating normal session")
	}
	var normID string
	deadline2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline2) && normID == "" {
		evMu.Lock()
		for _, ev := range emitted {
			if ev["type"] == "session_created" && ev["requestId"] == "req-norm" {
				if sess, ok := ev["session"].(map[string]any); ok {
					normID, _ = sess["id"].(string)
				}
			}
		}
		evMu.Unlock()
		if normID == "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	normRoute := sup.route(normID, false)
	normRoute.Inbox <- Envelope{Payload: skillsUpdateMsg{
		Set: map[string]skills.SessionSkill{
			"harness_assistant": {Active: true},
		},
	}}
	rr2 := make(chan any, 1)
	normRoute.Inbox <- Envelope{Payload: readReqMsg{What: "session", Reply: rr2}}
	select {
	case out := <-rr2:
		rec := out.(readResult).Payload.(*SessionRecord)
		if rec.Skills["harness_assistant"].Active {
			t.Fatalf("normal session unexpectedly activated harness_assistant: %+v", rec.Skills)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timeout reading normal actor state")
	}

	// 6. Dynamic <harness_context> renders non-secret paths/status without any bearer token.
	ctxBlock := buildHarnessContext(dataDir, dataDir, "slot-a", true, "127.0.0.1:49999", 2)
	if !strings.Contains(ctxBlock, "<harness_context>") ||
		!strings.Contains(ctxBlock, "platform: "+runtime.GOOS+"/"+runtime.GOARCH) ||
		!strings.Contains(ctxBlock, "skill_errors: 2") ||
		!strings.Contains(ctxBlock, "online (127.0.0.1:49999") {
		t.Fatalf("unexpected <harness_context>: %s", ctxBlock)
	}
}

func TestAdminIPCServer_AuthConfigRedactionSkillsAndSelfFencingCleanup(t *testing.T) {
	rootDir := t.TempDir()
	dataDir := filepath.Join(rootDir, "slots", "slot-a")
	if err := os.MkdirAll(filepath.Join(dataDir, "skills"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}

	const rawDaemonToken = "super-secret-daemon-token-xyz-999"
	const rawAPIKey = "sk-ant-super-secret-api-key-888"

	cfg := defaultConfig()
	cfg.HostID = "host-ipc-1"
	cfg.Name = "ipc-host"
	cfg.GatewayURL = "https://gateway.example.com"
	cfg.DaemonToken = rawDaemonToken
	cfg.APIKey = rawAPIKey
	if err := saveDaemonConfig(dataDir, cfg); err != nil {
		t.Fatal(err)
	}
	var cfgCell configCell
	cfgCell.store(cfg)

	skillRegistry().initFrom(dataDir)

	wsAct := newWSActor()
	wsAct.send = func(ev any) error { return nil }
	var wg sync.WaitGroup
	wg.Add(1)
	go wsAct.run(&wg)
	defer func() {
		wsAct.control <- shutdownMsg{}
		wg.Wait()
	}()

	ws := &wsServer{
		dataDir:   dataDir,
		configDir: dataDir,
		cfg:       &cfgCell,
		ws:        wsAct,
	}

	ipc, err := startAdminIPCServer(ws, rootDir, dataDir, "slot-a")
	if err != nil {
		t.Fatalf("startAdminIPCServer: %v", err)
	}
	defer ipc.Close()

	baseURL := "http://" + ipc.addr
	client := &http.Client{Timeout: 5 * time.Second}

	doReq := func(method, path, token string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			raw, merr := json.Marshal(body)
			if merr != nil {
				t.Fatal(merr)
			}
			rdr = bytes.NewReader(raw)
		}
		req, err := http.NewRequest(method, baseURL+path, rdr)
		if err != nil {
			t.Fatal(err)
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. Auth rejection: missing token -> 401; wrong token -> 401; non-loopback RemoteAddr -> 403.
	if resp, _ := doReq("GET", "/v1/status", "", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing bearer token status = %d, want 401", resp.StatusCode)
	}
	if resp, _ := doReq("GET", "/v1/status", "wrong-token", nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong bearer token status = %d, want 401", resp.StatusCode)
	}
	{
		rr := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/status", nil)
		req.RemoteAddr = "192.168.1.55:44444"
		req.Header.Set("Authorization", "Bearer "+ipc.token)
		ipc.ServeHTTP(rr, req)
		if rr.Code != http.StatusForbidden {
			t.Fatalf("non-loopback RemoteAddr status = %d, want 403", rr.Code)
		}
	}

	// 2. GET /v1/status & GET /v1/paths
	resp, body := doReq("GET", "/v1/status", ipc.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/status = %d (%s)", resp.StatusCode, string(body))
	}
	var statusMap map[string]any
	if err := json.Unmarshal(body, &statusMap); err != nil {
		t.Fatal(err)
	}
	if statusMap["online"] != true || statusMap["slot"] != "slot-a" {
		t.Fatalf("unexpected /v1/status payload: %+v", statusMap)
	}
	if strings.Contains(string(body), rawDaemonToken) || strings.Contains(string(body), ipc.token) {
		t.Fatal("/v1/status leaked secret token!")
	}

	resp, body = doReq("GET", "/v1/paths", ipc.token, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "skills") {
		t.Fatalf("GET /v1/paths = %d (%s)", resp.StatusCode, string(body))
	}

	// 3. GET /v1/config redacts daemonToken & apiKey (ZERO leak!).
	resp, body = doReq("GET", "/v1/config", ipc.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/config = %d (%s)", resp.StatusCode, string(body))
	}
	if strings.Contains(string(body), rawDaemonToken) || strings.Contains(string(body), rawAPIKey) {
		t.Fatalf("GET /v1/config leaked credentials: %s", string(body))
	}

	// 4. POST /v1/config refuses protected fields and validates settings with rollback on failure.
	for _, forbidden := range []map[string]any{
		{"daemon_token": "hijack"},
		{"host_id": "hijack"},
		{"gateway_url": "https://evil.example"},
	} {
		resp, _ = doReq("POST", "/v1/config", ipc.token, forbidden)
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST /v1/config with %v status = %d, want 400", forbidden, resp.StatusCode)
		}
	}
	// Invalid setting must fail validation and keep RAM untouched.
	resp, _ = doReq("POST", "/v1/config", ipc.token, map[string]any{
		"settings": map[string]any{"default_access": "not-a-valid-mode"},
	})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid default_access status = %d, want 400", resp.StatusCode)
	}
	// Valid setting persists and updates live config.
	resp, body = doReq("POST", "/v1/config", ipc.token, map[string]any{
		"settings": map[string]any{"reasoning": "high"},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid POST /v1/config status = %d (%s)", resp.StatusCode, string(body))
	}
	if cfgCell.load().Settings.Reasoning != "high" {
		t.Fatalf("live config not updated: %+v", cfgCell.load().Settings)
	}
	if strings.Contains(string(body), rawDaemonToken) {
		t.Fatal("POST /v1/config response leaked daemonToken")
	}

	// 5. POST /v1/skills/validate + POST /v1/skills live reload + refuse builtin shadow.
	resp, body = doReq("POST", "/v1/skills/validate", ipc.token, map[string]any{
		"stem":   "build",
		"source": `export default { name: "build", description: "shadow", body: "bad" };`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/skills/validate status = %d", resp.StatusCode)
	}
	var valRes map[string]any
	_ = json.Unmarshal(body, &valRes)
	if valRes["ok"] != false {
		t.Fatalf("expected builtin shadow validate to return ok=false, got %+v", valRes)
	}

	validSkillSrc := `export default { name: "ipc_custom", description: "Created via IPC", usable: "yolo", body: "Follow custom steps." };`
	resp, body = doReq("POST", "/v1/skills", ipc.token, map[string]any{
		"stem":   "ipc_custom",
		"source": validSkillSrc,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/skills status = %d (%s)", resp.StatusCode, string(body))
	}
	if sk, ok := skillRegistry().get("ipc_custom"); !ok || sk.Description != "Created via IPC" {
		t.Fatalf("POST /v1/skills did not live-reload ipc_custom into skillRegistry: ok=%v sk=%+v", ok, sk)
	}

	resp, body = doReq("DELETE", "/v1/skills/ipc_custom", ipc.token, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE /v1/skills/ipc_custom status = %d (%s)", resp.StatusCode, string(body))
	}
	if _, ok := skillRegistry().get("ipc_custom"); ok {
		t.Fatal("DELETE /v1/skills/ipc_custom did not remove skill from skillRegistry")
	}

	// 6. Self-fencing admin-ipc.json cleanup!
	descPath := filepath.Join(rootDir, adminIPCFileName)
	if _, err := os.Stat(descPath); err != nil {
		t.Fatalf("expected %s to exist while server running: %v", descPath, err)
	}
	// Case A: Descriptor overwritten by another OwnerID -> Close() MUST NOT delete it!
	otherDesc := adminIPCDescriptor{
		Version: adminIPCVersion,
		PID:     os.Getpid(),
		OwnerID: "different-owner-id",
		Addr:    "127.0.0.1:65432",
		Token:   "other-token",
	}
	otherRaw, _ := json.Marshal(otherDesc)
	if err := os.WriteFile(descPath, otherRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	ipc.Close()
	if _, err := os.Stat(descPath); err != nil {
		t.Fatalf("self-fencing failed: Close() deleted another owner's %s: %v", adminIPCFileName, err)
	}

	// Case B: Fresh server owns descriptor -> Close() MUST remove admin-ipc.json!
	ipc2, err := startAdminIPCServer(ws, rootDir, dataDir, "slot-a")
	if err != nil {
		t.Fatalf("startAdminIPCServer(2): %v", err)
	}
	ipc2.Close()
	if _, err := os.Stat(descPath); !os.IsNotExist(err) {
		t.Fatalf("expected Close() to remove owned %s, stat err=%v", adminIPCFileName, err)
	}
}
