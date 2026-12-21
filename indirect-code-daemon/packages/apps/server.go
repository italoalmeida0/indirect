package apps

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/packages/qjs"
)

// ServerConfig configures RunAppServer for one `indirect-code --app-server` process.
type ServerConfig struct {
	AppID                string
	AppDir               string
	RootDir              string // Indirect daemon root dir (e.g. ~/.indirect-code) always isolated from app code
	DataDir              string // Indirect daemon active slot/data dir always isolated from app code
	ConfigDir            string // Indirect daemon config/slot dir always isolated from app code
	Manifest             AppManifest
	GrantedCapabilities  AppCapabilities
	Secrets              map[string]string
	IPCToken             string // Bearer token; falls back to env INDIRECT_APP_IPC_TOKEN or random token
	DaemonCallbackURL    string
	DaemonCallbackToken  string
	GatewayBaseURL       string
	GatewayToken         string
	DefaultAIModel       string
	BlockedLoopbackPorts []int
	ReadyOut             io.Writer
	OnReady              func(ServerReadyInfo)
	HTTPClient           *http.Client
	ShellExec            func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

// ServerReadyInfo is emitted once the loopback IPC server and QuickJS VM are live.
type ServerReadyInfo struct {
	Ready   bool     `json:"ready"`
	AppID   string   `json:"appId"`
	Port    int      `json:"port"`
	PID     int      `json:"pid"`
	Token   string   `json:"-"` // never printed to stdout
	BaseURL string   `json:"-"`
	Methods []string `json:"methods,omitempty"`
}

// RunAppServer starts the isolated QuickJS backend runtime for one Personal App
// and serves authenticated loopback HTTP IPC (/health, /rpc, /schedule, /shutdown)
// until /shutdown is called, ctx is canceled, or the VM exits.
func RunAppServer(ctx context.Context, cfg ServerConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(cfg.AppDir) == "" {
		return errors.New("AppDir is required")
	}
	absAppDir, err := filepath.Abs(cfg.AppDir)
	if err != nil {
		return err
	}

	manifest := cfg.Manifest
	if manifest.ID == "" {
		raw, rerr := os.ReadFile(filepath.Join(absAppDir, "manifest.json"))
		if rerr != nil {
			return fmt.Errorf("read manifest.json: %w", rerr)
		}
		if uerr := json.Unmarshal(raw, &manifest); uerr != nil {
			return fmt.Errorf("parse manifest.json: %w", uerr)
		}
	}
	if err := ValidateManifest(&manifest); err != nil {
		return fmt.Errorf("invalid manifest: %w", err)
	}
	appID := cfg.AppID
	if appID == "" {
		appID = manifest.ID
	}

	entryRel := manifest.Backend.Entry
	if entryRel == "" {
		entryRel = "server.js"
	}
	backendEntry := filepath.Join(absAppDir, "backend", filepath.FromSlash(entryRel))
	if _, err := os.Stat(backendEntry); err != nil {
		return fmt.Errorf("backend entry %s: %w", backendEntry, err)
	}

	dataDir := filepath.Join(absAppDir, "data")
	filesDir := filepath.Join(dataDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return fmt.Errorf("create data/files dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "logs"), 0o700); err != nil {
		return fmt.Errorf("create data/logs dir: %w", err)
	}

	db, err := OpenAppDB(dataDir)
	if err != nil {
		return fmt.Errorf("open app db: %w", err)
	}
	defer func() { _ = db.Close() }()

	ipcToken := strings.TrimSpace(cfg.IPCToken)
	if ipcToken == "" {
		ipcToken = strings.TrimSpace(os.Getenv("INDIRECT_APP_IPC_TOKEN"))
	}
	if ipcToken == "" {
		var rnd [32]byte
		_, _ = rand.Read(rnd[:])
		ipcToken = hex.EncodeToString(rnd[:])
	}

	// Collect all loopback ports that MUST be blocked from app code.
	blockedPorts := append([]int(nil), cfg.BlockedLoopbackPorts...)
	if port := parseURLPort(cfg.DaemonCallbackURL); port > 0 {
		blockedPorts = append(blockedPorts, port)
	}

	policy := NewAppPolicyWithDaemonDirs(absAppDir, filesDir, DaemonProtectedDirs{
		RootDir:   cfg.RootDir,
		DataDir:   cfg.DataDir,
		ConfigDir: cfg.ConfigDir,
	}, cfg.GrantedCapabilities, blockedPorts)

	// Bind authenticated loopback IPC listener on 127.0.0.1:0.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen loopback IPC: %w", err)
	}
	defer func() { _ = ln.Close() }()
	ipcPort := ln.Addr().(*net.TCPAddr).Port
	policy.BlockLoopbackPort(ipcPort)

	// Structured logger writing to <appDir>/data/logs/server.log with secret redaction.
	logRedactor := buildAppLogRedactor(cfg.Secrets, cfg.GatewayToken, ipcToken, cfg.DaemonCallbackToken)
	logStore := &Store{
		slotDir:  filepath.Dir(filepath.Dir(absAppDir)),
		appsDir:  filepath.Dir(absAppDir),
		logLocks: make(map[string]*sync.Mutex),
	}
	appendLog := func(level, msg string) {
		msg = strings.TrimRight(msg, "\r\n")
		if msg == "" {
			return
		}
		if logRedactor != nil {
			msg = logRedactor.Replace(msg)
		}
		_ = logStore.AppendLog(appID, LogLine{
			TS:      time.Now().UnixMilli(),
			Level:   level,
			Message: msg,
		})
	}

	// Async callback dispatcher back to the daemon (bounded worker so JS never stalls).
	callbackClient := cfg.HTTPClient
	if callbackClient == nil {
		callbackClient = &http.Client{Timeout: 5 * time.Second}
	}
	var cbCh chan map[string]any
	var cbWg sync.WaitGroup
	var callbackFn func(payload map[string]any)
	if strings.TrimSpace(cfg.DaemonCallbackURL) != "" {
		cbCh = make(chan map[string]any, 64)
		cbWg.Add(1)
		go func() {
			defer cbWg.Done()
			for ev := range cbCh {
				raw, merr := json.Marshal(ev)
				if merr != nil {
					continue
				}
				cbCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				req, rerr := http.NewRequestWithContext(cbCtx, http.MethodPost, cfg.DaemonCallbackURL, bytes.NewReader(raw))
				if rerr == nil {
					req.Header.Set("Content-Type", "application/json")
					if cfg.DaemonCallbackToken != "" {
						req.Header.Set("Authorization", "Bearer "+cfg.DaemonCallbackToken)
					}
					if resp, derr := callbackClient.Do(req); derr == nil {
						_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
						_ = resp.Body.Close()
					}
				}
				cancel()
			}
		}()
		callbackFn = func(payload map[string]any) {
			select {
			case cbCh <- payload:
			default:
			}
		}
	}
	defer func() {
		if cbCh != nil {
			close(cbCh)
			cbWg.Wait()
		}
	}()

	host := newAppHost(appHostConfig{
		AppID:          appID,
		AppDir:         absAppDir,
		DataDir:        dataDir,
		FilesDir:       filesDir,
		Manifest:       manifest,
		Policy:         policy,
		DB:             db,
		Secrets:        cfg.Secrets,
		CallbackFn:     callbackFn,
		HTTPClient:     cfg.HTTPClient,
		GatewayBaseURL: cfg.GatewayBaseURL,
		GatewayToken:   cfg.GatewayToken,
		DefaultAIModel: cfg.DefaultAIModel,
		ShellExec:      cfg.ShellExec,
		LogSink:        appendLog,
	})

	// Separate VM context from parent ctx so ctx cancellation triggers graceful
	// shutdown (3s drain for inflight tasks + clean AppDB close) before hard cancel.
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()

	startTime := time.Now()
	mux := http.NewServeMux()
	authCheck := func(w http.ResponseWriter, r *http.Request) bool {
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			writeJSONResp(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return false
		}
		got := auth[len(prefix):]
		if subtle.ConstantTimeCompare([]byte(got), []byte(ipcToken)) != 1 {
			writeJSONResp(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "unauthorized"})
			return false
		}
		return true
	}

	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if !authCheck(w, r) {
			return
		}
		if r.Method != http.MethodGet {
			writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		methods, schedules := host.registered()
		writeJSONResp(w, http.StatusOK, map[string]any{
			"ok":        true,
			"appId":     appID,
			"uptimeSec": int64(time.Since(startTime).Seconds()),
			"methods":   methods,
			"schedules": schedules,
		})
	})

	mux.HandleFunc("/rpc", func(w http.ResponseWriter, r *http.Request) {
		if !authCheck(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req struct {
			Method    string `json:"method"`
			Payload   any    `json:"payload"`
			RequestID string `json:"requestId"`
			Stream    bool   `json:"stream"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
			return
		}
		req.Method = strings.TrimSpace(req.Method)
		if req.Method == "" {
			writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "method is required"})
			return
		}

		call := host.enqueueRPC(r.Context(), req.Method, req.Payload, req.RequestID, req.Stream)
		if !req.Stream {
			select {
			case res := <-call.done:
				status := http.StatusOK
				if !res.OK {
					switch res.Code {
					case "METHOD_NOT_FOUND":
						status = http.StatusNotFound
					case "EACCES":
						status = http.StatusForbidden
					}
				}
				writeJSONResp(w, status, res)
			case <-r.Context().Done():
				host.cancelCall(call.callID, "ABORT_ERR", "request canceled")
				writeJSONResp(w, http.StatusRequestTimeout, map[string]any{"ok": false, "error": "request canceled"})
			case <-runCtx.Done():
				writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "app server shutting down"})
			}
			return
		}

		// Streaming NDJSON response.
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)

		writeLine := func(v any) {
			b, err := json.Marshal(v)
			if err != nil {
				return
			}
			b = append(b, '\n')
			_, _ = w.Write(b)
			if flusher != nil {
				flusher.Flush()
			}
		}

		streaming := true
		for streaming {
			select {
			case delta := <-call.deltas:
				writeLine(map[string]any{"type": "delta", "delta": delta})
			case <-call.stopCh:
			drainLoop:
				for {
					select {
					case delta := <-call.deltas:
						writeLine(map[string]any{"type": "delta", "delta": delta})
					default:
						break drainLoop
					}
				}
				streaming = false
			case <-r.Context().Done():
				host.cancelCall(call.callID, "ABORT_ERR", "request canceled")
				return
			case <-runCtx.Done():
				writeLine(map[string]any{"type": "done", "ok": false, "error": "app server shutting down"})
				return
			}
		}
		select {
		case res := <-call.done:
			line := map[string]any{"type": "done", "ok": res.OK}
			if res.OK {
				line["data"] = res.Data
			} else {
				line["error"] = res.Error
				if res.Code != "" {
					line["code"] = res.Code
				}
			}
			writeLine(line)
		case <-r.Context().Done():
			host.cancelCall(call.callID, "ABORT_ERR", "request canceled")
		case <-runCtx.Done():
			writeLine(map[string]any{"type": "done", "ok": false, "error": "app server shutting down"})
		}
	})

	mux.HandleFunc("/schedule", func(w http.ResponseWriter, r *http.Request) {
		if !authCheck(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		var req struct {
			ID string `json:"id"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "invalid JSON body"})
			return
		}
		req.ID = strings.TrimSpace(req.ID)
		if req.ID == "" {
			writeJSONResp(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "schedule id is required"})
			return
		}
		call := host.enqueueSchedule(r.Context(), req.ID)
		select {
		case res := <-call.done:
			status := http.StatusOK
			if !res.OK && res.Code == "SCHEDULE_NOT_FOUND" {
				status = http.StatusNotFound
			}
			writeJSONResp(w, status, res)
		case <-r.Context().Done():
			host.cancelCall(call.callID, "ABORT_ERR", "request canceled")
			writeJSONResp(w, http.StatusRequestTimeout, map[string]any{"ok": false, "error": "request canceled"})
		case <-runCtx.Done():
			writeJSONResp(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "app server shutting down"})
		}
	})

	var shutdownOnce sync.Once
	triggerShutdown := func() {
		shutdownOnce.Do(func() {
			host.requestShutdown()
		})
	}

	mux.HandleFunc("/shutdown", func(w http.ResponseWriter, r *http.Request) {
		if !authCheck(w, r) {
			return
		}
		if r.Method != http.MethodPost {
			writeJSONResp(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
			return
		}
		writeJSONResp(w, http.StatusOK, map[string]any{"ok": true})
		triggerShutdown()
	})

	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	httpErrCh := make(chan error, 1)
	go func() {
		if serr := httpSrv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			httpErrCh <- serr
		}
		close(httpErrCh)
	}()
	defer func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = httpSrv.Shutdown(shutCtx)
		cancel()
	}()

	// Build QuickJS execution environment for the app backend.
	memLimit := manifest.Backend.MemoryMB
	if memLimit <= 0 {
		memLimit = DefaultMemoryMB
	}
	bootstrapSpec := "indirect:app-bootstrap:" + host.bootstrapModID
	bootstrapSpecJSON, _ := json.Marshal(bootstrapSpec)
	entrySpec, _ := json.Marshal(filepath.ToSlash(backendEntry))
	bootstrapCode := fmt.Sprintf(`
import { installConsoleBridge, runServer } from %s;
installConsoleBridge();
const appMod = await import(%s);
await runServer(appMod);
`, string(bootstrapSpecJSON), string(entrySpec))

	stdoutW := newLogLineWriter("info", appendLog)
	stderrW := newLogLineWriter("error", appendLog)

	vmDoneCh := make(chan error, 1)
	go func() {
		code, runErr := qjs.RunScript(runCtx, buildAppScriptOptions(appScriptParams{
			Filename:    filepath.Join(absAppDir, "backend", "__app_entry__.mjs"),
			Code:        bootstrapCode,
			CWD:         filesDir,
			MemoryBytes: memLimit * 1024 * 1024,
			Host:        host,
			Policy:      policy,
			Stdout:      stdoutW,
			Stderr:      stderrW,
		}))
		stdoutW.Flush()
		stderrW.Flush()
		if runErr != nil {
			vmDoneCh <- runErr
		} else if code != 0 {
			vmDoneCh <- fmt.Errorf("app backend exited with code %d", code)
		} else {
			vmDoneCh <- nil
		}
	}()

	// Wait until VM registers handlers & signals ready, or fails early.
	select {
	case <-host.readyCh:
		methods, _ := host.registered()
		info := ServerReadyInfo{
			Ready:   true,
			AppID:   appID,
			Port:    ipcPort,
			PID:     os.Getpid(),
			Token:   ipcToken,
			BaseURL: fmt.Sprintf("http://127.0.0.1:%d", ipcPort),
			Methods: methods,
		}
		readyOut := cfg.ReadyOut
		if readyOut == nil {
			readyOut = os.Stdout
		}
		if b, merr := json.Marshal(info); merr == nil {
			_, _ = readyOut.Write(append(b, '\n'))
		}
		if cfg.OnReady != nil {
			cfg.OnReady(info)
		}
	case vmErr := <-vmDoneCh:
		host.failAllPending("app backend exited before ready")
		if vmErr != nil {
			appendLog("error", vmErr.Error())
			return vmErr
		}
		return errors.New("app backend exited before ready")
	case <-ctx.Done():
		triggerShutdown()
		runCancel()
		<-vmDoneCh
		host.failAllPending("canceled")
		return ctx.Err()
	}

	// Main lifecycle wait: VM exit, HTTP listener failure, or parent ctx cancellation.
	select {
	case vmErr := <-vmDoneCh:
		host.failAllPending("app backend stopped")
		if vmErr != nil && ctx.Err() == nil {
			appendLog("error", vmErr.Error())
			return vmErr
		}
		return nil
	case herr := <-httpErrCh:
		triggerShutdown()
		runCancel()
		host.failAllPending("IPC server failed")
		<-vmDoneCh
		return herr
	case <-ctx.Done():
		triggerShutdown()
		select {
		case <-vmDoneCh:
		case <-time.After(3 * time.Second):
			runCancel()
			<-vmDoneCh
		}
		host.failAllPending("server shutdown")
		return nil
	}
}

// TestBackendConfig configures an ephemeral in-process backend verification run.
type TestBackendConfig struct {
	AppID               string
	AppDir              string
	Code                string // optional inline backend/server.js source
	Entry               string // default "server.js"
	Manifest            AppManifest
	GrantedCapabilities AppCapabilities
	Secrets             map[string]string
	RootDir             string
	DataDir             string
	ConfigDir           string
	TestCode            string // optional JS test body receiving `app`
	Timeout             time.Duration
	GatewayBaseURL      string
	GatewayToken        string
	DefaultAIModel      string
	HTTPClient          *http.Client
	ShellExec           func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error)
}

// TestBackendResult is the structured outcome of TestAppBackend.
type TestBackendResult struct {
	OK         bool     `json:"ok"`
	Methods    []string `json:"methods"`
	Schedules  []string `json:"schedules"`
	Output     string   `json:"output,omitempty"`
	Error      string   `json:"error,omitempty"`
	DurationMs int64    `json:"durationMs"`
}

// TestAppBackend runs an app's backend/server.js in an ephemeral QuickJS VM
// backed by a temporary AppDB and sandbox directory, verifies default export
// createApp(), lists registered RPC methods/schedules, and optionally executes
// TestCode against `app`.
func TestAppBackend(ctx context.Context, cfg TestBackendConfig) (TestBackendResult, error) {
	start := time.Now()
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "indirect-app-test-*")
	if err != nil {
		return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
	}
	defer os.RemoveAll(tmpDir)

	dataDir := filepath.Join(tmpDir, "data")
	filesDir := filepath.Join(dataDir, "files")
	if err := os.MkdirAll(filesDir, 0o700); err != nil {
		return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
	}

	appDir := cfg.AppDir
	entry := strings.TrimSpace(cfg.Entry)
	if entry == "" {
		entry = cfg.Manifest.Backend.Entry
	}
	if entry == "" {
		entry = "server.js"
	}

	var backendEntry string
	if cfg.Code != "" {
		if appDir == "" {
			appDir = tmpDir
		}
		tmpBackend := filepath.Join(tmpDir, "backend")
		if err := os.MkdirAll(tmpBackend, 0o700); err != nil {
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
		backendEntry = filepath.Join(tmpBackend, filepath.FromSlash(entry))
		if err := os.MkdirAll(filepath.Dir(backendEntry), 0o700); err != nil {
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
		if err := os.WriteFile(backendEntry, []byte(cfg.Code), 0o600); err != nil {
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
	} else {
		if strings.TrimSpace(appDir) == "" {
			err := errors.New("either AppDir or Code is required")
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
		absApp, err := filepath.Abs(appDir)
		if err != nil {
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
		appDir = absApp
		backendEntry = filepath.Join(appDir, "backend", filepath.FromSlash(entry))
		if _, err := os.Stat(backendEntry); err != nil {
			return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
		}
	}

	manifest := cfg.Manifest
	if manifest.ID == "" {
		manifest.ID = cfg.AppID
	}
	if manifest.ID == "" {
		manifest.ID = "test-app"
	}
	if manifest.Name == "" {
		manifest.Name = manifest.ID
	}
	if manifest.Category == "" {
		manifest.Category = CategoryUtilities
	}
	if manifest.Backend.Mode == "" {
		manifest.Backend.Mode = BackendOnDemand
	}

	db, err := OpenAppDB(dataDir)
	if err != nil {
		return TestBackendResult{OK: false, Error: err.Error(), DurationMs: time.Since(start).Milliseconds()}, err
	}
	defer func() { _ = db.Close() }()

	policy := NewAppPolicyWithDaemonDirs(appDir, filesDir, DaemonProtectedDirs{
		RootDir:   cfg.RootDir,
		DataDir:   cfg.DataDir,
		ConfigDir: cfg.ConfigDir,
	}, cfg.GrantedCapabilities, nil)

	host := newAppHost(appHostConfig{
		AppID:          manifest.ID,
		AppDir:         appDir,
		DataDir:        dataDir,
		FilesDir:       filesDir,
		Manifest:       manifest,
		Policy:         policy,
		DB:             db,
		Secrets:        cfg.Secrets,
		HTTPClient:     cfg.HTTPClient,
		GatewayBaseURL: cfg.GatewayBaseURL,
		GatewayToken:   cfg.GatewayToken,
		DefaultAIModel: cfg.DefaultAIModel,
		ShellExec:      cfg.ShellExec,
	})

	bootstrapSpec := "indirect:app-bootstrap:" + host.bootstrapModID
	bootstrapSpecJSON, _ := json.Marshal(bootstrapSpec)
	entrySpec, _ := json.Marshal(filepath.ToSlash(backendEntry))
	var harness strings.Builder
	fmt.Fprintf(&harness, "import { runTestHarness } from %s;\n", string(bootstrapSpecJSON))
	fmt.Fprintf(&harness, "import * as appMod from %s;\n", string(entrySpec))
	if strings.TrimSpace(cfg.TestCode) != "" {
		harness.WriteString("await runTestHarness(appMod, async (app, { rpc, call, assert }) => {\n")
		harness.WriteString(cfg.TestCode)
		harness.WriteString("\n});\n")
	} else {
		harness.WriteString("await runTestHarness(appMod, null);\n")
	}

	var outBuf, errBuf bytes.Buffer
	memLimit := manifest.Backend.MemoryMB
	if memLimit <= 0 {
		memLimit = DefaultMemoryMB
	}

	// If Code was written into tmpDir while AppDir is elsewhere, allow reading tmpDir/backend too.
	extraReadRoot := ""
	if cfg.Code != "" && appDir != tmpDir {
		extraReadRoot = filepath.Join(tmpDir, "backend")
	}

	code, runErr := qjs.RunScript(runCtx, buildAppScriptOptions(appScriptParams{
		Filename:      filepath.Join(tmpDir, "__test_entry__.mjs"),
		Code:          harness.String(),
		CWD:           filesDir,
		MemoryBytes:   memLimit * 1024 * 1024,
		Host:          host,
		Policy:        policy,
		ExtraReadRoot: extraReadRoot,
		Stdout:        &outBuf,
		Stderr:        &errBuf,
	}))

	methods, schedules := host.registered()
	if methods == nil {
		methods = []string{}
	}
	if schedules == nil {
		schedules = []string{}
	}

	var combinedOut strings.Builder
	if outBuf.Len() > 0 {
		combinedOut.WriteString(outBuf.String())
	}
	if errBuf.Len() > 0 {
		if combinedOut.Len() > 0 && !strings.HasSuffix(combinedOut.String(), "\n") {
			combinedOut.WriteByte('\n')
		}
		combinedOut.WriteString(errBuf.String())
	}

	res := TestBackendResult{
		OK:         runErr == nil && code == 0,
		Methods:    methods,
		Schedules:  schedules,
		Output:     strings.TrimSpace(combinedOut.String()),
		DurationMs: time.Since(start).Milliseconds(),
	}
	if runErr != nil {
		res.Error = runErr.Error()
	} else if code != 0 {
		res.Error = fmt.Sprintf("backend test exited with code %d", code)
	}
	return res, nil
}

type appScriptParams struct {
	Filename      string
	Code          string
	CWD           string
	MemoryBytes   int
	Host          *appHost
	Policy        *AppPolicy
	ExtraReadRoot string
	Stdout        io.Writer
	Stderr        io.Writer
}

func buildAppScriptOptions(p appScriptParams) qjs.ScriptOptions {
	var extraReadReal string
	if p.ExtraReadRoot != "" {
		if r, err := canonicalOrParent(p.ExtraReadRoot); err == nil {
			extraReadReal = r
		}
	}

	return qjs.ScriptOptions{
		Filename:    p.Filename,
		Code:        p.Code,
		CWD:         p.CWD,
		MemoryLimit: p.MemoryBytes,
		Env: map[string]string{
			"NODE_ENV":        "production",
			"INDIRECT_APP_ID": p.Host.appID,
		},
		Stdout: p.Stdout,
		Stderr: p.Stderr,
		ExtraModules: map[string]string{
			"indirect:app":                             appSDKModuleSource,
			"indirect:app-bootstrap:" + p.Host.bootstrapModID: buildAppBootstrapModuleSource(p.Host.bootstrapToken),
		},
		ExtraHostCall: p.Host.handleCall,
		CheckAccess: func(_ context.Context, kind, target string, argv []string) error {
			switch kind {
			case "fs_read":
				if extraReadReal != "" {
					if rt, err := canonicalOrParent(target); err == nil && isUnderPath(extraReadReal, rt) {
						return nil
					}
				}
				_, err := p.Policy.CheckFSRead(target)
				return err
			case "fs_write":
				_, err := p.Policy.CheckFSWrite(target)
				return err
			case "net":
				orig := ""
				if len(argv) > 0 {
					orig = argv[0]
				}
				return p.Policy.CheckDialTarget(target, orig)
			case "net_listen":
				return errors.New("EACCES: listening on network sockets is denied for apps")
			case "exec":
				return errors.New("EACCES: direct process spawning is denied; use app.shell.run")
			default:
				return nil
			}
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if err := p.Policy.CheckDialTarget(addr, addr); err != nil {
				return nil, err
			}
			return p.Policy.SafeDialContext(ctx, network, addr)
		},
		Listen: func(context.Context, string, string) (net.Listener, error) {
			return nil, errors.New("EACCES: listening on network sockets is denied for apps")
		},
		ListenPacket: func(context.Context, string, string) (net.PacketConn, error) {
			return nil, errors.New("EACCES: listening on network sockets is denied for apps")
		},
		ShellExec: func(ctx context.Context, cmd, cwd string, env []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
			if err := p.Policy.CheckShell(); err != nil {
				return 126, err
			}
			if p.Host.shellExec != nil {
				return p.Host.shellExec(ctx, cmd, cwd, env, stdin, stdout, stderr)
			}
			return runEmbeddedUnish(ctx, p.Policy, cmd, cwd, env, stdin, stdout, stderr)
		},
	}
}

func buildAppLogRedactor(secrets map[string]string, extraTokens ...string) *strings.Replacer {
	seen := make(map[string]struct{}, len(secrets)+len(extraTokens))
	vals := make([]string, 0, len(secrets)+len(extraTokens))
	add := func(v string) {
		if v == "" {
			return
		}
		if _, dup := seen[v]; dup {
			return
		}
		seen[v] = struct{}{}
		vals = append(vals, v)
	}
	for _, v := range secrets {
		add(v)
	}
	for _, tok := range extraTokens {
		add(strings.TrimSpace(tok))
	}
	if len(vals) == 0 {
		return nil
	}
	// Replace longest secrets first so shorter substrings do not partially mask longer tokens.
	sort.Slice(vals, func(i, j int) bool {
		if len(vals[i]) != len(vals[j]) {
			return len(vals[i]) > len(vals[j])
		}
		return vals[i] < vals[j]
	})
	pairs := make([]string, 0, len(vals)*2)
	for _, v := range vals {
		pairs = append(pairs, v, "[REDACTED]")
	}
	return strings.NewReplacer(pairs...)
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func parseURLPort(rawURL string) int {
	if strings.TrimSpace(rawURL) == "" {
		return 0
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return 0
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

type logLineWriter struct {
	mu    sync.Mutex
	level string
	sink  func(level, msg string)
	buf   bytes.Buffer
}

func newLogLineWriter(level string, sink func(level, msg string)) *logLineWriter {
	return &logLineWriter{level: level, sink: sink}
}

func (w *logLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, b := range p {
		if b == '\n' {
			line := w.buf.String()
			w.buf.Reset()
			if w.sink != nil {
				w.sink(w.level, line)
			}
		} else {
			w.buf.WriteByte(b)
		}
	}
	return len(p), nil
}

func (w *logLineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() > 0 {
		line := w.buf.String()
		w.buf.Reset()
		if w.sink != nil {
			w.sink(w.level, line)
		}
	}
}
