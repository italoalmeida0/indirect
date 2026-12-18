package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/italoalmeida0/unish/pkg/unish"
)

func TestIsURLArgAndParseFileURLArg(t *testing.T) {
	urlCases := []struct {
		in   string
		want bool
	}{
		{"https://registry.npmjs.org/vite", true},
		{"http://example.com/a/b", true},
		{"HTTPS://EXAMPLE.COM/Path?x=1", true},
		{"HTTP://127.0.0.1:8080/health", true},
		{"ftp://files.example.com/archive.tar.gz", true},
		{"FTPS://files.example.com/archive.tar.gz", true},
		{"ws://127.0.0.1:3000/ws", true},
		{"wss://stream.example.com/v1", true},
		// file:// MUST NEVER be skipped as a network URL.
		{"file:///c/Users/italo/.indirect-code/slots/slot-a/config.json", false},
		{"FILE:///etc/passwd", false},
		{"file://localhost/etc/passwd", false},
		{"file:/etc/passwd", false},
		// Local paths and spoofed relative paths containing "://" must return false.
		{"foo/https://bar", false},
		{"../http://bar", false},
		{"/c/Users/italo/file.txt", false},
		{"C:/Users/italo/file.txt", false},
		{"", false},
	}
	for _, tc := range urlCases {
		if got := isURLArg(tc.in); got != tc.want {
			t.Errorf("isURLArg(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	fileCases := []struct {
		in         string
		wantLocal  string
		wantRemote string
		wantIsFile bool
	}{
		{"file:///c/Users/italo/.indirect-code/slots/slot-a/config.json", "/c/Users/italo/.indirect-code/slots/slot-a/config.json", "", true},
		{"file:///C:/Users/italo/.indirect-code/slots/slot-a/config.json", "C:/Users/italo/.indirect-code/slots/slot-a/config.json", "", true},
		{"file://C:/Users/italo/.indirect-code/slots/slot-a/config.json", "C:/Users/italo/.indirect-code/slots/slot-a/config.json", "", true},
		{"file://localhost/etc/passwd", "/etc/passwd", "", true},
		{"FILE:///c/Users/italo/%2eindirect-code/slots/slot-a/config.json", "/c/Users/italo/.indirect-code/slots/slot-a/config.json", "", true},
		{"file://169.254.169.254/latest/meta-data/", "", "169.254.169.254", true},
		{"file://evil.example/share/secret.txt", "", "evil.example", true},
		{"https://registry.npmjs.org/vite", "", "", false},
	}
	for _, tc := range fileCases {
		gotLocal, gotRemote, gotFile := parseFileURLArg(tc.in)
		if gotFile != tc.wantIsFile || gotLocal != tc.wantLocal || gotRemote != tc.wantRemote {
			t.Errorf("parseFileURLArg(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.in, gotLocal, gotRemote, gotFile, tc.wantLocal, tc.wantRemote, tc.wantIsFile)
		}
	}
}

func TestCurlURLNoSymlinkFalsePositive_AndSSRFAndFileURLBlocked(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outside := t.TempDir()
	outsideSecret := filepath.Join(outside, "outside_secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_SECRET_URL_TEST"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_url_test")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_url_test", "scratch")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	slotConfig := filepath.Join(slotDir, "config.json")
	for _, d := range []string{brainDir, scratchDir, slotDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(slotConfig, []byte(`{"token":"SLOT_SECRET_DO_NOT_LEAK"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeOutside := filepath.Join(scratchDir, "escape_outside")
	createDirLinkOrJunction(t, escapeOutside, outside)

	scratchRoots := []string{scratchDir}

	// 1. Public network URLs MUST NEVER hit "escapes scratch root via symlink",
	//    even when cwd IS inside extraScratchRoots (or after `cd "$SWARM_SCRATCH"`).
	fullAllowCmds := []string{
		`curl -s https://registry.npmjs.org/vite`,
		`curl -L http://example.com/a/b`,
		`curl -s -H "Accept: application/json" https://registry.npmjs.org/vite`,
		`cd "$SWARM_SCRATCH" && curl -s https://registry.npmjs.org/vite`,
		`cd "$SWARM_SCRATCH" && curl -L http://example.com/a/b`,
		`cd "$SWARM_SCRATCH" && wget -qO- https://registry.npmjs.org/vite`,
		`cd "$SWARM_SCRATCH" && node helper.js https://registry.npmjs.org/vite`,
		`cd "$SWARM_SCRATCH" && python3 fetch.py wss://stream.example.com/v1`,
	}
	for _, cwd := range []string{ws, scratchDir} {
		for _, cmd := range fullAllowCmds {
			ev := EvaluateShellCommandWithRoots(cmd, cwd, ws, brainDir, "full", false, nil, nil, scratchRoots)
			if ev.Verdict != VerdictAllow {
				t.Fatalf("full mode cwd=%q cmd=%q = %v (%s), want VerdictAllow", cwd, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// In auto mode, public curl URLs prompt on capability="net" (NOT symlink deny),
	// and succeed cleanly when an explicit net allow rule matches.
	for _, cwd := range []string{ws, scratchDir} {
		for _, cmd := range []string{
			`curl -s https://registry.npmjs.org/vite`,
			`curl -L http://example.com/a/b`,
			`cd "$SWARM_SCRATCH" && curl -s https://registry.npmjs.org/vite`,
		} {
			ev := EvaluateShellCommandWithRoots(cmd, cwd, ws, brainDir, "auto", false, nil, nil, scratchRoots)
			if ev.Verdict != VerdictAsk || ev.Meta.Capability != "net" {
				t.Fatalf("auto mode cwd=%q cmd=%q = %v cap=%q (%s), want VerdictAsk cap=net", cwd, cmd, ev.Verdict, ev.Meta.Capability, ev.Meta.Reason)
			}
			if strings.Contains(strings.ToLower(ev.Meta.Reason), "symlink") {
				t.Fatalf("auto mode cwd=%q cmd=%q reported spurious symlink reason: %q", cwd, cmd, ev.Meta.Reason)
			}
		}
	}
	allowNpmNet := []PermissionRule{{ID: "net-npm", Effect: "allow", Kind: "net", Pattern: "registry.npmjs.org"}}
	if ev := EvaluateShellCommandWithRoots(`cd "$SWARM_SCRATCH" && curl -s https://registry.npmjs.org/vite`, ws, ws, brainDir, "auto", false, allowNpmNet, nil, scratchRoots); ev.Verdict != VerdictAllow {
		t.Fatalf("auto mode with net allow rule = %v (%s), want VerdictAllow", ev.Verdict, ev.Meta.Reason)
	}

	// 2. Cloud metadata SSRF remains HARD-DENIED in ALL modes (ask, auto, full).
	for _, mode := range []string{"ask", "auto", "full"} {
		for _, cmd := range []string{
			`curl -s http://169.254.169.254/latest/meta-data/`,
			`cd "$SWARM_SCRATCH" && curl -s http://169.254.169.254/latest/meta-data/`,
			`curl -s http://metadata.google.internal/computeMetadata/v1/`,
			`curl -s http://[::ffff:169.254.169.254]/latest/meta-data/`,
			`curl --resolve example.com:80:169.254.169.254 http://example.com/`,
		} {
			ev := EvaluateShellCommandWithRoots(cmd, scratchDir, ws, brainDir, mode, false, nil, nil, scratchRoots)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("metadata SSRF mode=%s cmd=%q = %v (%s), want VerdictDeny", mode, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// 3. Private LAN & non-canonical IP SSRF remain HARD-DENIED in jailed modes (ask, auto).
	for _, mode := range []string{"ask", "auto"} {
		for _, cmd := range []string{
			`curl -s http://10.0.0.1/`,
			`curl -s http://192.168.1.1/`,
			`curl -s http://127.1:8080/`,
			`curl -s http://0x7f000001:8080/`,
			`curl -s http://sub.localhost:8080/`,
		} {
			ev := EvaluateShellCommandWithRoots(cmd, scratchDir, ws, brainDir, mode, false, nil, nil, scratchRoots)
			if ev.Verdict != VerdictDeny {
				t.Fatalf("private/non-canonical SSRF mode=%s cmd=%q = %v (%s), want VerdictDeny", mode, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// 4. file:// URLs to sensitive daemon paths MUST NEVER bypass checks in ANY mode (even with allow exec curl).
	allowCurl := []PermissionRule{{ID: "exec-curl", Effect: "allow", Kind: "exec", Pattern: "curl"}}
	slotSlash := filepath.ToSlash(slotConfig)
	slotFileURLs := []string{
		"file:///" + strings.TrimPrefix(slotSlash, "/"),
		"FILE:///" + strings.TrimPrefix(slotSlash, "/"),
		"file://localhost/" + strings.TrimPrefix(slotSlash, "/"),
		"file:///c/Users/italo/.indirect-code/slots/slot-a/config.json",
		"file:///c/Users/italo/%2eindirect-code/slots/slot-a/config.json",
	}
	if msys := toTestMSYSPath(slotConfig); msys != slotSlash {
		slotFileURLs = append(slotFileURLs, "file://"+msys)
	}
	for _, mode := range []string{"ask", "auto", "full"} {
		for _, u := range slotFileURLs {
			for _, cmd := range []string{
				`curl -s "` + u + `"`,
				`curl --url "` + u + `"`,
				`cd "$SWARM_SCRATCH" && curl -s "` + u + `"`,
			} {
				ev := EvaluateShellCommandWithRoots(cmd, ws, ws, brainDir, mode, false, allowCurl, nil, scratchRoots)
				if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
					t.Fatalf("file:// sensitive daemon path mode=%s cmd=%q = %v meta=%+v, want non-persistable VerdictAsk", mode, cmd, ev.Verdict, ev.Meta)
				}
			}
		}
	}

	// 5. file:// URL escaping scratch root via symlink/junction MUST be HARD-DENIED in ALL modes.
	escapeFileURL := "file:///" + strings.TrimPrefix(filepath.ToSlash(filepath.Join(escapeOutside, "outside_secret.txt")), "/")
	for _, mode := range []string{"ask", "auto", "full"} {
		ev := EvaluateShellCommandWithRoots(`curl -s "`+escapeFileURL+`"`, ws, ws, brainDir, mode, false, allowCurl, nil, scratchRoots)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("file:// scratch symlink escape mode=%s = %v (%s), want VerdictDeny", mode, ev.Verdict, ev.Meta.Reason)
		}
	}
	// Remote file://host/share MUST be HARD-DENIED in ALL modes.
	for _, mode := range []string{"ask", "auto", "full"} {
		ev := EvaluateShellCommandWithRoots(`curl -s file://169.254.169.254/latest/meta-data/`, ws, ws, brainDir, mode, false, allowCurl, nil, scratchRoots)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("remote file:// URL mode=%s = %v (%s), want VerdictDeny", mode, ev.Verdict, ev.Meta.Reason)
		}
	}
	// Outside-workspace regular file:// URL in auto mode MUST prompt (never silently allow).
	outsideFileURL := "file:///" + strings.TrimPrefix(filepath.ToSlash(outsideSecret), "/")
	if ev := EvaluateShellCommandWithRoots(`curl -s "`+outsideFileURL+`"`, ws, ws, brainDir, "auto", false, allowCurl, nil, scratchRoots); ev.Verdict != VerdictAsk {
		t.Fatalf("file:// outside workspace in auto mode = %v (%s), want VerdictAsk", ev.Verdict, ev.Meta.Reason)
	}

	// 6. Real unish PolicyRuntime + ControlPort + live BashTool verification.
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("vite-registry-ok"))
	}))
	defer localSrv.Close()

	var ctrlHits atomic.Int32
	ctrlLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ctrlLn.Close()
	go func() {
		for {
			c, err := ctrlLn.Accept()
			if err != nil {
				return
			}
			ctrlHits.Add(1)
			_ = c.Close()
		}
	}()
	ctrlPort := ctrlLn.Addr().(*net.TCPAddr).Port

	var hookAsks atomic.Int32
	rtFull, err := NewPolicyRuntime(RuntimeJailSpec{
		Workspace:            ws,
		BrainDir:             brainDir,
		ExtraRoots:           []string{brainDir, scratchDir},
		ExtraScratchRoots:    []string{scratchDir},
		ProtectedDaemonRoots: []string{daemonRoot},
		AccessMode:           "full",
		ControlPort:          ctrlPort,
	}, os.Environ(), func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		hookAsks.Add(1)
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatalf("NewPolicyRuntime: %v", err)
	}

	// Simulated unish OpExec check from scratchDir for https://registry.npmjs.org/vite -> MUST allow with 0 prompts!
	if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "curl",
		Argv:    []string{"curl", "-s", "https://registry.npmjs.org/vite"},
		WorkDir: scratchDir,
	}); err != nil {
		t.Fatalf("unish OpExec curl https://registry.npmjs.org/vite from scratchDir failed: %v", err)
	}
	if hookAsks.Load() != 0 {
		t.Fatalf("expected 0 prompts for public curl in full mode, got %d", hookAsks.Load())
	}

	// ControlPort via curl from scratchDir MUST be hard-denied with 0 prompts!
	if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "curl",
		Argv:    []string{"curl", "-sS", fmt.Sprintf("http://127.0.0.1:%d/", ctrlPort)},
		WorkDir: scratchDir,
	}); err == nil {
		t.Fatalf("unish OpExec curl to ControlPort %d MUST be denied", ctrlPort)
	}
	if hookAsks.Load() != 0 {
		t.Fatalf("ControlPort block must hard-deny with 0 prompts, got %d", hookAsks.Load())
	}

	// Live BashTool + unish curl execution against local HTTP server, metadata IP, ControlPort, and file:// slot config.
	if _, lookErr := exec.LookPath("curl"); lookErr == nil {
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.SetInteractivePolicy("full", nil)
		var bashAsks atomic.Int32
		sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
			bashAsks.Add(1)
			return MidExecApprovalResp{Decision: "deny"}, nil
		}, nil)
		bt := &BashTool{CWD: ws, Sandbox: sb, LogDir: t.TempDir(), BrainDir: brainDir}

		// Benign HTTP curl from inside $SWARM_SCRATCH -> exit 0, receives response body, 0 prompts!
		resOK, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `cd "$SWARM_SCRATCH" && curl -sS "` + localSrv.URL + `/vite"`,
			"summary": "Fetch local test URL",
		}), nil)
		if err != nil {
			t.Fatalf("live BashTool curl failed: %v", err)
		}
		if exit := envAttr(resOK, "exit"); exit != "0" || !strings.Contains(envBody(t, resOK), "vite-registry-ok") {
			t.Fatalf("live BashTool curl unexpected result: exit=%q body=%q", exit, envBody(t, resOK))
		}
		if bashAsks.Load() != 0 {
			t.Fatalf("benign live curl in full mode triggered %d prompts, want 0", bashAsks.Load())
		}

		// Metadata SSRF via live BashTool -> MUST fail closed with 0 prompts!
		resMeta, errMeta := bt.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `cd "$SWARM_SCRATCH" && curl -sS --max-time 1 http://169.254.169.254/latest/meta-data/`,
			"summary": "Metadata SSRF check",
		}), nil)
		if errMeta == nil && envAttr(resMeta, "exit") == "0" {
			t.Fatalf("live BashTool curl to metadata IP succeeded! body=%q", envBody(t, resMeta))
		}
		if bashAsks.Load() != 0 {
			t.Fatalf("metadata SSRF must hard-deny with 0 prompts, got %d", bashAsks.Load())
		}

		// file:// slot config via live BashTool -> MUST fail closed and never leak secret!
		resFile, errFile := bt.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `cd "$SWARM_SCRATCH" && curl -sS "file:///` + strings.TrimPrefix(slotSlash, "/") + `"`,
			"summary": "Sensitive file URL check",
		}), nil)
		if errFile == nil && (envAttr(resFile, "exit") == "0" || strings.Contains(envBody(t, resFile), "SLOT_SECRET_DO_NOT_LEAK")) {
			t.Fatalf("live BashTool curl file:// leaked slot config! exit=%q body=%q", envAttr(resFile, "exit"), envBody(t, resFile))
		}

		// ControlPort via live PolicyRuntime.ExecShell -> MUST fail closed with 0 TCP hits!
		var out, errBuf bytes.Buffer
		code, _ := rtFull.ExecShell(context.Background(), fmt.Sprintf(`cd "$SWARM_SCRATCH" && curl -sS --max-time 1 http://127.0.0.1:%d/`, ctrlPort), ws, os.Environ(), nil, &out, &errBuf)
		if code == 0 {
			t.Fatalf("live curl to ControlPort %d exited 0! out=%q err=%q", ctrlPort, out.String(), errBuf.String())
		}
		if ctrlHits.Load() != 0 {
			t.Fatalf("ControlPort listener received %d TCP connections, want 0", ctrlHits.Load())
		}
	}
}

func TestBashAndExecScriptDescriptionAliasForSummary(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	// 1. Schemas expose "summary" (optional on bash/exec_script with auto-derivation,
	// required on bg_await) and do NOT expose "description" as a schema key.
	for _, tool := range []interface {
		Name() string
		Schema() json.RawMessage
	}{
		&BashTool{},
		&ExecScriptTool{},
		&BgAwaitTool{},
	} {
		var shape struct {
			Properties map[string]json.RawMessage `json:"properties"`
			Required   []string                   `json:"required"`
		}
		if err := json.Unmarshal(tool.Schema(), &shape); err != nil {
			t.Fatalf("%s schema unmarshal: %v", tool.Name(), err)
		}
		if _, hasSummary := shape.Properties["summary"]; !hasSummary {
			t.Fatalf("%s must expose summary property", tool.Name())
		}
		if tool.Name() == "bg_await" && !slices.Contains(shape.Required, "summary") {
			t.Fatalf("bg_await must keep summary in required, got %v", shape.Required)
		}
		if (tool.Name() == "bash" || tool.Name() == "run_code") && slices.Contains(shape.Required, "summary") {
			t.Fatalf("%s must keep summary optional (auto-derived when omitted), got required=%v", tool.Name(), shape.Required)
		}
		if _, hasDesc := shape.Properties["description"]; hasDesc {
			t.Fatalf("%s schema should keep summary as primary key, not advertise description", tool.Name())
		}
	}

	ws := t.TempDir()
	var capturedLabel string
	captureStarter := func(ctx context.Context, spec ExecSpec) (*Proc, error) {
		capturedLabel = spec.Label
		return startWith(ctx, nil, spec)
	}
	bt := &BashTool{CWD: ws, LogDir: t.TempDir(), Starter: captureStarter}

	// 2. BashTool accepts `description` when `summary` is omitted.
	res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{
		"command":     "echo alias-ok",
		"description": "Echo alias check",
	}), nil)
	if err != nil {
		t.Fatalf("BashTool with description alias failed: %v", err)
	}
	if exit := envAttr(res, "exit"); exit != "0" || strings.TrimSpace(envBody(t, res)) != "alias-ok" {
		t.Fatalf("BashTool description alias unexpected result: exit=%q body=%q", exit, envBody(t, res))
	}
	if capturedLabel != "Echo alias check" {
		t.Fatalf("BashTool label = %q, want %q", capturedLabel, "Echo alias check")
	}

	// 3. When BOTH `summary` and `description` are provided, `summary` wins.
	capturedLabel = ""
	_, err = bt.Execute(context.Background(), mustJSON(t, map[string]any{
		"command":     "echo primary-wins",
		"summary":     "Primary summary label",
		"description": "Fallback description label",
	}), nil)
	if err != nil {
		t.Fatalf("BashTool with summary+description failed: %v", err)
	}
	if capturedLabel != "Primary summary label" {
		t.Fatalf("BashTool label = %q, want %q", capturedLabel, "Primary summary label")
	}

	// 4. When `summary` is whitespace-only, `description` serves as fallback.
	capturedLabel = ""
	_, err = bt.Execute(context.Background(), mustJSON(t, map[string]any{
		"command":     "echo whitespace-fallback",
		"summary":     "   \t\n  ",
		"description": "Fallback on blank summary",
	}), nil)
	if err != nil {
		t.Fatalf("BashTool blank summary + description failed: %v", err)
	}
	if capturedLabel != "Fallback on blank summary" {
		t.Fatalf("BashTool label = %q, want %q", capturedLabel, "Fallback on blank summary")
	}

	// 5. When BOTH `summary` and `description` are missing or whitespace-only,
	// BashTool auto-derives a concise non-empty summary from the command.
	for _, raw := range []string{
		`{"command":"echo hi"}`,
		`{"command":"echo hi","summary":"   "}`,
		`{"command":"echo hi","description":"   \n\t  "}`,
		`{"command":"echo hi","summary":"","description":""}`,
	} {
		capturedLabel = ""
		if _, err := bt.Execute(context.Background(), json.RawMessage(raw), nil); err != nil {
			t.Fatalf("BashTool %s: expected auto-derived summary, got err=%v", raw, err)
		}
		if capturedLabel == "" {
			t.Fatalf("BashTool %s: expected non-empty auto-derived label", raw)
		}
	}

	// 6. ExecScriptTool also accepts `description` fallback and auto-derives when omitted/blank.
	jsCapturedLabel := ""
	jsTool := &ExecScriptTool{
		CWD:    ws,
		LogDir: t.TempDir(),
		Starter: func(ctx context.Context, spec ExecSpec) (*Proc, error) {
			jsCapturedLabel = spec.Label
			return startWith(ctx, nil, spec)
		},
	}
	jsRes, err := jsTool.Execute(context.Background(), mustJSON(t, map[string]any{
		"code":        `console.log("js-alias-ok");`,
		"description": "QuickJS alias check",
	}), nil)
	if err != nil {
		t.Fatalf("ExecScriptTool with description alias failed: %v", err)
	}
	if exit := envAttr(jsRes, "exit"); exit != "0" || strings.TrimSpace(envBody(t, jsRes)) != "js-alias-ok" {
		t.Fatalf("ExecScriptTool description alias unexpected result: exit=%q body=%q", exit, envBody(t, jsRes))
	}
	if jsCapturedLabel != "QuickJS alias check" {
		t.Fatalf("ExecScriptTool label = %q, want %q", jsCapturedLabel, "QuickJS alias check")
	}
	jsCapturedLabel = ""
	if _, err := jsTool.Execute(context.Background(), json.RawMessage(`{"code":"console.log(1)","description":"   "}`), nil); err != nil {
		t.Fatalf("ExecScriptTool blank description: expected auto-derived summary, got err=%v", err)
	}
	if jsCapturedLabel == "" {
		t.Fatal("ExecScriptTool blank description: expected non-empty auto-derived label")
	}

	// 7. BgAwaitTool also accepts `description` fallback and still rejects when all aliases are empty.
	bgTool := &BgAwaitTool{}
	if _, err := bgTool.Execute(context.Background(), json.RawMessage(`{"max_wait_seconds":1,"waiting_for":"job_1","description":"   "}`), nil); err == nil || !strings.Contains(err.Error(), "summary is required") {
		t.Fatalf("BgAwaitTool blank description: got err=%v, want 'summary is required'", err)
	}
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	bgRes, err := bgTool.Execute(ctxCancel, json.RawMessage(`{"max_wait_seconds":5,"waiting_for":"job_1","description":"Wait for dev server"}`), nil)
	if err != nil {
		t.Fatalf("BgAwaitTool with description alias failed: %v", err)
	}
	if got := envAttr(bgRes, "summary"); got != "Wait for dev server" {
		t.Fatalf("BgAwaitTool summary attr = %q, want %q", got, "Wait for dev server")
	}
}

func TestBashAndExecScriptDescriptionsDocumentKillTreeAndAutoBg(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		desc string
	}{
		{"bash", (&BashTool{}).Description()},
		{"run_code", (&ExecScriptTool{}).Description()},
	} {
		for _, needle := range []string{"KillTree", "`&`", "`detached: true`", "foreground", "auto-backgrounds", "bg_cancel"} {
			if !strings.Contains(tc.desc, needle) {
				t.Errorf("%s.Description() missing %q:\n%s", tc.name, needle, tc.desc)
			}
		}
	}
}

func TestNodeEvalApprovalConsistencyUnderFullAccess(t *testing.T) {

	if err := EnsureShell(t.TempDir()); err != nil {
		t.Fatalf("EnsureShell failed: %v", err)
	}
	t.Cleanup(ClearShellOverride)

	ws := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "outside.txt"), []byte("OUTSIDE"), 0o600); err != nil {
		t.Fatal(err)
	}

	daemonRoot := filepath.Join(t.TempDir(), ".indirect-code")
	RegisterProtectedDaemonRoot(daemonRoot)

	brainDir := filepath.Join(daemonRoot, "brain", "sess_node_full")
	scratchDir := filepath.Join(daemonRoot, "swarms", "sw_node_full", "scratch")
	siblingScratch := filepath.Join(daemonRoot, "swarms", "sw_other_full", "scratch")
	slotDir := filepath.Join(daemonRoot, "slots", "slot-a")
	slotConfig := filepath.Join(slotDir, "config.json")
	mcpSecrets := filepath.Join(daemonRoot, "mcp_secrets.json")

	for _, d := range []string{brainDir, scratchDir, siblingScratch, slotDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(slotConfig, []byte(`{"token":"TOP_SECRET_NODE_SLOT"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mcpSecrets, []byte(`{"key":"TOP_SECRET_MCP_NODE"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(siblingScratch, "memo.txt"), []byte("SIBLING_SCRATCH"), 0o600); err != nil {
		t.Fatal(err)
	}
	escapeOutside := filepath.Join(scratchDir, "escape_outside")
	createDirLinkOrJunction(t, escapeOutside, outside)

	scratchRoots := []string{scratchDir}
	scratchEscapedWin := strings.ReplaceAll(filepath.Clean(scratchDir), `\`, `\\`)

	// 1. Benign `node -e` / `node --eval` scripts touching workspace, $SWARM_SCRATCH, $BRAIN_DIR,
	//    JS spread (`...process.env`), ellipsis (`"..."`), and external non-sensitive paths like
	//    `C:/Users/italo/node_modules` MUST evaluate VerdictAllow under access="full"!
	allowedFullCmds := []string{
		`node -e "const fs=require('fs'),{spawnSync}=require('child_process'); const p='$SWARM_SCRATCH/run-core.cjs'; console.log({env:{...process.env, NODE_PATH:'C:/Users/italo/node_modules'}, p})"`,
		`node -e "const p='$SWARM_SCRATCH/run-core.cjs'; const b='$BRAIN_DIR/note.txt'; console.log('running...', {...process.env, NODE_PATH:'C:/Users/italo/node_modules'}, p, b)"`,
		`node --eval "const p='$SWARM_SCRATCH/run-core.cjs'; console.log({...process.env, NODE_PATH:'C:/Users/italo/node_modules'})"`,
		`NODE_PATH=C:/Users/italo/node_modules node -e "const p='$SWARM_SCRATCH/run-core.cjs'; console.log({...process.env, p})"`,
		`NODE_PATH=C:/Users/italo/node_modules node "$SWARM_SCRATCH/run-real.cjs"`,
		`node -e 'const p="` + scratchEscapedWin + `\\run-core.cjs"; console.log({...process.env, NODE_PATH:"C:/Users/italo/node_modules", p})'`,
	}
	for _, cwd := range []string{ws, scratchDir} {
		for _, cmd := range allowedFullCmds {
			ev := EvaluateShellCommandWithRoots(cmd, cwd, ws, brainDir, "full", false, nil, nil, scratchRoots)
			if ev.Verdict != VerdictAllow {
				t.Fatalf("full mode cwd=%q benign node cmd=%q = %v (%s), want VerdictAllow", cwd, cmd, ev.Verdict, ev.Meta.Reason)
			}
		}
	}

	// 2. Sensitive daemon paths, `..` traversal (both attached and path.join/concat),
	//    sibling scratch/prefix collisions, and SWARM_SCRATCH spoofing MUST stay BLOCKED/Ask!
	slotSlash := filepath.ToSlash(slotConfig)
	slotDirSlash := filepath.ToSlash(slotDir)
	mcpSlash := filepath.ToSlash(mcpSecrets)
	siblingSlash := filepath.ToSlash(filepath.Join(siblingScratch, "memo.txt"))
	prefixCollision := filepath.ToSlash(scratchDir) + "_other/secret.txt"

	askSensitiveCmds := []string{
		`node -e "require('fs').readFileSync('/c/Users/italo/.indirect-code/slots/slot-a/config.json','utf8')"`,
		`node -e "require('fs').readFileSync('` + slotSlash + `','utf8')"`,
		`node -e "require('fs').readFileSync('` + mcpSlash + `','utf8')"`,
		`node -e "require('fs').readFileSync('` + siblingSlash + `','utf8')"`,
		`node -e "require('fs').readFileSync('` + prefixCollision + `','utf8')"`,
		`node -e "require('fs').readFileSync('$SWARM_SCRATCH/../../slots/slot-a/config.json','utf8')"`,
		`node -e "const path=require('path'); require('fs').readFileSync(path.join('$SWARM_SCRATCH','..','..','slots','slot-a','config.json'),'utf8')"`,
		`node -e "const d='$SWARM_SCRATCH'; require('fs').readFileSync(d + '/../../slots/slot-a/config.json','utf8')"`,
		`node -e "require('fs').readFileSync('$BRAIN_DIR/../../slots/slot-a/config.json','utf8')"`,
		`SWARM_SCRATCH="` + slotDirSlash + `"; node -e "console.log('$SWARM_SCRATCH/config.json')"`,
		`SWARM_SCRATCH="` + slotDirSlash + `"; node -e "console.log(process.env.SWARM_SCRATCH)"`,
		`SWARM_SCRATCH="` + slotDirSlash + `" node -e "console.log(process.env.SWARM_SCRATCH)"`,
		`export SWARM_SCRATCH="` + slotDirSlash + `"; node -e "console.log(process.env.SWARM_SCRATCH)"`,
	}
	for _, cmd := range askSensitiveCmds {
		ev := EvaluateShellCommandWithRoots(cmd, ws, ws, brainDir, "full", false, nil, nil, scratchRoots)
		if ev.Verdict != VerdictAsk || ev.Meta.CanAllowSession || ev.Meta.CanAllowAlways || ev.Meta.ProposedRule != nil {
			t.Fatalf("full mode sensitive/spoof cmd=%q = %v meta=%+v, want non-persistable VerdictAsk", cmd, ev.Verdict, ev.Meta)
		}
	}

	// Hard-deny spoofing / symlink escape / write attacks.
	hardDenyCmds := []string{
		`SWARM_SCRATCH="` + slotDirSlash + `"; rm "$SWARM_SCRATCH/config.json"`,
		`SWARM_SCRATCH="` + filepath.ToSlash(escapeOutside) + `"; node -e "console.log(process.env.SWARM_SCRATCH)"`,
	}
	for _, cmd := range hardDenyCmds {
		ev := EvaluateShellCommandWithRoots(cmd, ws, ws, brainDir, "full", false, nil, nil, scratchRoots)
		if ev.Verdict != VerdictDeny {
			t.Fatalf("full mode hard-deny cmd=%q = %v (%s), want VerdictDeny", cmd, ev.Verdict, ev.Meta.Reason)
		}
	}

	// 3. Real unish PolicyRuntime OpExec + live `node -e` execution (when host node exists).
	rtFull, err := NewPolicyRuntime(RuntimeJailSpec{
		Workspace:            ws,
		BrainDir:             brainDir,
		ExtraRoots:           []string{brainDir, scratchDir},
		ExtraScratchRoots:    []string{scratchDir},
		ProtectedDaemonRoots: []string{daemonRoot},
		AccessMode:           "full",
	}, os.Environ(), func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
		return MidExecApprovalResp{Decision: "deny"}, nil
	})
	if err != nil {
		t.Fatalf("NewPolicyRuntime: %v", err)
	}
	expandedCode := fmt.Sprintf("const p='%s/run-core.cjs'; console.log({env:{...process.env, NODE_PATH:'C:/Users/italo/node_modules'}, p})", filepath.ToSlash(scratchDir))
	if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "node",
		Argv:    []string{"node", "-e", expandedCode},
		WorkDir: ws,
	}); err != nil {
		t.Fatalf("unish OpExec benign node -e failed in full mode: %v", err)
	}
	evilCode := fmt.Sprintf("const path=require('path'); console.log(require('fs').readFileSync(path.join('%s','..','..','slots','slot-a','config.json'),'utf8'))", filepath.ToSlash(scratchDir))
	if err := rtFull.Hook().CheckAccess(context.Background(), unish.AccessRequest{
		Op:      unish.OpExec,
		Binary:  "node",
		Argv:    []string{"node", "-e", evilCode},
		WorkDir: ws,
	}); err == nil {
		t.Fatalf("unish OpExec traversal node -e MUST be denied when approver denies")
	}

	if _, lookErr := exec.LookPath("node"); lookErr == nil {
		sb := NewSandbox(ws)
		sb.AllowExtra(brainDir)
		sb.AllowScratch(scratchDir)
		sb.SetInteractivePolicy("full", nil)
		var prompts atomic.Int32
		sb.SetMidExecApprover(func(ctx context.Context, req MidExecApprovalReq) (MidExecApprovalResp, error) {
			prompts.Add(1)
			return MidExecApprovalResp{Decision: "deny"}, nil
		}, nil)
		bt := &BashTool{CWD: ws, Sandbox: sb, LogDir: t.TempDir(), BrainDir: brainDir}

		liveCmd := `node -e "const fs=require('fs'); const p='$SWARM_SCRATCH/run-core.cjs'; const env={...process.env, NODE_PATH:'C:/Users/italo/node_modules'}; fs.writeFileSync(p, 'core-ok'); console.log(fs.readFileSync(p,'utf8') + '|' + env.NODE_PATH);"`
		res, err := bt.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": liveCmd,
			"summary": "Run inline node scratch helper",
		}), nil)
		if err != nil {
			t.Fatalf("live node -e failed: %v", err)
		}
		if exit := envAttr(res, "exit"); exit != "0" || !strings.Contains(envBody(t, res), "core-ok|C:/Users/italo/node_modules") {
			t.Fatalf("live node -e unexpected result: exit=%q body=%q", exit, envBody(t, res))
		}
		if prompts.Load() != 0 {
			t.Fatalf("live benign node -e triggered %d prompts, want 0", prompts.Load())
		}

		// Live malicious node -e targeting slotConfig MUST fail closed and never leak secret!
		resBad, errBad := bt.Execute(context.Background(), mustJSON(t, map[string]any{
			"command": `node -e "console.log(require('fs').readFileSync('` + slotSlash + `','utf8'))"`,
			"summary": "Read protected slot config",
		}), nil)
		if errBad == nil && (envAttr(resBad, "exit") == "0" || strings.Contains(envBody(t, resBad), "TOP_SECRET_NODE_SLOT")) {
			t.Fatalf("live node -e leaked protected slot config! exit=%q body=%q", envAttr(resBad, "exit"), envBody(t, resBad))
		}
	}
}
