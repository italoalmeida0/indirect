package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/proctable"
)

const (
	appStartReadyTimeout   = 10 * time.Second
	appShutdownHTTPTimeout = 2 * time.Second
	appCrashWindow         = 60 * time.Second
	appMaxCrashesInWindow  = 5
	appStderrRingMaxBytes  = 4096
)

var (
	// appsSupervisorTick controls the background supervision tick interval
	// (var so unit tests can shorten it).
	appsSupervisorTick = 15 * time.Second

	reSlugNonAlnum = regexp.MustCompile(`[^a-z0-9]+`)
)

// appServerStdinConfig is the JSON-only startup payload piped over stdin to
// `indirect-code --app-server`. Keeping it separate from apps.ServerConfig
// guarantees bearer tokens, gateway keys, and secrets never appear in CLI args
// and avoids JSON-marshaling unserializable hook fields on apps.ServerConfig.
type appServerStdinConfig struct {
	AppID                string               `json:"appId"`
	AppDir               string               `json:"appDir"`
	RootDir              string               `json:"rootDir,omitempty"`
	DataDir              string               `json:"dataDir,omitempty"`
	ConfigDir            string               `json:"configDir,omitempty"`
	Manifest             apps.AppManifest     `json:"manifest"`
	GrantedCapabilities  apps.AppCapabilities `json:"grantedCapabilities"`
	Secrets              map[string]string    `json:"secrets,omitempty"`
	IPCToken             string               `json:"ipcToken"`
	DaemonCallbackURL    string               `json:"daemonCallbackUrl,omitempty"`
	DaemonCallbackToken  string               `json:"daemonCallbackToken,omitempty"`
	GatewayBaseURL       string               `json:"gatewayBaseUrl,omitempty"`
	GatewayToken         string               `json:"gatewayToken,omitempty"`
	DefaultAIModel       string               `json:"defaultAiModel,omitempty"`
	BlockedLoopbackPorts []int                `json:"blockedLoopbackPorts,omitempty"`
}

func (c appServerStdinConfig) toServerConfig() apps.ServerConfig {
	return apps.ServerConfig{
		AppID:                c.AppID,
		AppDir:               c.AppDir,
		RootDir:              c.RootDir,
		DataDir:              c.DataDir,
		ConfigDir:            c.ConfigDir,
		Manifest:             c.Manifest,
		GrantedCapabilities:  c.GrantedCapabilities,
		Secrets:              c.Secrets,
		IPCToken:             c.IPCToken,
		DaemonCallbackURL:    c.DaemonCallbackURL,
		DaemonCallbackToken:  c.DaemonCallbackToken,
		GatewayBaseURL:       c.GatewayBaseURL,
		GatewayToken:         c.GatewayToken,
		DefaultAIModel:       c.DefaultAIModel,
		BlockedLoopbackPorts: c.BlockedLoopbackPorts,
		ReadyOut:             os.Stdout,
	}
}

// appCreateRequest mirrors the frontend `create_app` WS command payload.
type appCreateRequest struct {
	Name        string               `json:"name"`
	Description string               `json:"description"`
	Category    string               `json:"category"`
	FsMode      apps.AppFsAccessMode `json:"fsMode"`
	FsPaths     []apps.AppFsPathRule `json:"fsPaths"`
	Model       string               `json:"model"`
	Effort      string               `json:"effort"`
}

// appSettingsPatch mirrors the frontend `app_update_settings` WS command payload.
type appSettingsPatch struct {
	Capabilities   *apps.AppCapabilities `json:"capabilities,omitempty"`
	ApprovePending bool                  `json:"approvePending,omitempty"`
	BackendMode    apps.AppBackendMode   `json:"backendMode,omitempty"`
	MemoryMB       int                   `json:"memoryMb,omitempty"`
	MemoryMBAlt    int                   `json:"memoryMB,omitempty"`
}

// appBundleResponse is returned by GetBundle / `app_get_bundle`.
type appBundleResponse struct {
	Entry     string            `json:"entry"`
	Files     map[string]string `json:"files"`
	BuildHash string            `json:"buildHash"`
	Meta      map[string]any    `json:"meta"`
}

type boundedTailBuf struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func newBoundedTailBuf(max int) *boundedTailBuf {
	if max <= 0 {
		max = appStderrRingMaxBytes
	}
	return &boundedTailBuf{max: max}
}

func (b *boundedTailBuf) Append(s string) {
	if s == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, s...)
	if !strings.HasSuffix(s, "\n") {
		b.buf = append(b.buf, '\n')
	}
	if len(b.buf) > b.max {
		b.buf = append([]byte(nil), b.buf[len(b.buf)-b.max:]...)
	}
}

func (b *boundedTailBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.buf))
}

type appServerPIDFile struct {
	PID       int    `json:"pid"`
	Identity  string `json:"identity,omitempty"`
	StartedAt int64  `json:"startedAt,omitempty"`
}

type appWorker struct {
	appID      string
	appDir     string
	cmd        *exec.Cmd
	pid        int
	port       int
	ipcToken   string
	baseURL    string
	startedAt  time.Time
	doneCh     chan struct{}
	exitCh     <-chan struct{} // read-only broadcast alias of doneCh; never steals waitErr
	waitErrPtr *error          // written before close(doneCh); safe to read after <-doneCh
	stdinPipe  io.WriteCloser
	stdinOnce  sync.Once
	stopping   atomic.Bool
	stderrTail *boundedTailBuf
}

func (w *appWorker) waitErr() error {
	if w == nil || w.waitErrPtr == nil {
		return nil
	}
	return *w.waitErrPtr
}

func (w *appWorker) closeStdin() {
	if w == nil || w.stdinPipe == nil {
		return
	}
	w.stdinOnce.Do(func() {
		_ = w.stdinPipe.Close()
	})
}

type appRuntimeInfo struct {
	Status        apps.AppRuntimeStatus
	Error         string
	StartedAt     time.Time
	LastActivity  time.Time
	Subscribers   int
	InFlightRPCs  int
	ManualStopped bool
	CrashTimes    []time.Time
	BackoffUntil  time.Time
}

// appsSupervisor manages all Personal Apps on this host: on-disk CRUD via
// apps.Store, child `--app-server` process supervision, idle sleep, cron
// schedules, authenticated loopback callbacks (events + push notifications),
// and unary/streaming RPC proxying.
type appsSupervisor struct {
	rootDir           string
	dataDir           string
	configDir         string
	store             *apps.Store
	cfg               *configCell
	secrets           *secretsStore
	admin             *sessionAdmin
	emit              func(any)
	notify            func(string)
	hostID            func() string
	extraBlockedPorts func() map[int]struct{}
	exePath           string

	control  chan any
	done     chan struct{}
	stopCh   chan struct{}
	stopOnce sync.Once

	cbMu    sync.Mutex
	cbLn    net.Listener
	cbSrv   *http.Server
	cbPort  int
	cbURL   string
	cbToken string

	opMuMapMu sync.Mutex
	opLocks   map[string]*sync.Mutex

	mu              sync.Mutex
	workers         map[string]*appWorker
	statuses        map[string]*appRuntimeInfo
	schedLastMinute map[string]string
	stopped         bool

	httpClient   *http.Client
	streamClient *http.Client
}

func newAppsSupervisor(rootDir, dataDir, configDir string, cfg *configCell, secrets *secretsStore, extraBlockedPorts func() map[int]struct{}) *appsSupervisor {
	if strings.TrimSpace(configDir) == "" {
		configDir = dataDir
	}
	noProxyTransport := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        32,
		IdleConnTimeout:     30 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	return &appsSupervisor{
		rootDir:           rootDir,
		dataDir:           dataDir,
		configDir:         configDir,
		store:             apps.NewStore(dataDir),
		cfg:               cfg,
		secrets:           secrets,
		extraBlockedPorts: extraBlockedPorts,
		control:           make(chan any, controlCap),
		done:              make(chan struct{}),
		stopCh:            make(chan struct{}),
		opLocks:           make(map[string]*sync.Mutex),
		workers:           make(map[string]*appWorker),
		statuses:          make(map[string]*appRuntimeInfo),
		schedLastMinute:   make(map[string]string),
		httpClient: &http.Client{
			Transport: noProxyTransport,
		},
		streamClient: &http.Client{
			Transport: noProxyTransport,
		},
	}
}

func (s *appsSupervisor) appOpMutex(appID string) *sync.Mutex {
	s.opMuMapMu.Lock()
	defer s.opMuMapMu.Unlock()
	m := s.opLocks[appID]
	if m == nil {
		m = &sync.Mutex{}
		s.opLocks[appID] = m
	}
	return m
}

func (s *appsSupervisor) host() string {
	if s == nil {
		return ""
	}
	if s.hostID != nil {
		return s.hostID()
	}
	if s.cfg != nil {
		if c := s.cfg.load(); c != nil {
			return c.HostID
		}
	}
	return ""
}

func (s *appsSupervisor) emitEvent(ev any) {
	if s != nil && s.emit != nil {
		s.emit(ev)
	}
}

func (s *appsSupervisor) notifyApps() {
	if s != nil && s.notify != nil {
		s.notify("apps")
	}
}

func (s *appsSupervisor) notifySessions() {
	if s != nil && s.notify != nil {
		s.notify("sessions")
	}
}

func (s *appsSupervisor) runtimeInfoLocked(appID string) *appRuntimeInfo {
	info := s.statuses[appID]
	if info == nil {
		info = &appRuntimeInfo{Status: apps.RuntimeIdle}
		s.statuses[appID] = info
	}
	return info
}

// ActiveControlPorts returns the callback HTTP server port plus every running
// app worker's loopback IPC port so neither agent sandboxes nor sibling apps
// can connect to them.
func (s *appsSupervisor) ActiveControlPorts() map[int]struct{} {
	if s == nil {
		return nil
	}
	s.cbMu.Lock()
	cbPort := s.cbPort
	s.cbMu.Unlock()

	s.mu.Lock()
	n := len(s.workers)
	if cbPort > 0 {
		n++
	}
	if n == 0 {
		s.mu.Unlock()
		return nil
	}
	out := make(map[int]struct{}, n)
	if cbPort > 0 {
		out[cbPort] = struct{}{}
	}
	for _, w := range s.workers {
		if w != nil && w.port > 0 {
			out[w.port] = struct{}{}
		}
	}
	s.mu.Unlock()
	return out
}

func (s *appsSupervisor) collectBlockedPortsForApp(excludeAppID string) []int {
	seen := make(map[int]struct{})
	if s.extraBlockedPorts != nil {
		for p := range s.extraBlockedPorts() {
			if p > 0 {
				seen[p] = struct{}{}
			}
		}
	}
	s.cbMu.Lock()
	if s.cbPort > 0 {
		seen[s.cbPort] = struct{}{}
	}
	s.cbMu.Unlock()

	s.mu.Lock()
	for id, w := range s.workers {
		if id == excludeAppID || w == nil || w.port <= 0 {
			continue
		}
		seen[w.port] = struct{}{}
	}
	s.mu.Unlock()

	if len(seen) == 0 {
		return nil
	}
	out := make([]int, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}

// ---- Authenticated local callback server ----

func (s *appsSupervisor) ensureCallbackServer() error {
	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	if s.cbSrv != nil && s.cbPort > 0 {
		return nil
	}
	var rnd [32]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return fmt.Errorf("generate app callback token: %w", err)
	}
	token := hex.EncodeToString(rnd[:])
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen app callback server: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return fmt.Errorf("invalid app callback listener addr %v", ln.Addr())
	}

	mux := http.NewServeMux()
	authOK := func(w http.ResponseWriter, r *http.Request) bool {
		if !isLoopbackRemoteAddr(r.RemoteAddr) {
			http.Error(w, `{"ok":false,"error":"forbidden"}`, http.StatusForbidden)
			return false
		}
		if r.Method != http.MethodPost {
			http.Error(w, `{"ok":false,"error":"method not allowed"}`, http.StatusMethodNotAllowed)
			return false
		}
		auth := strings.TrimSpace(r.Header.Get("Authorization"))
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			http.Error(w, `{"ok":false,"error":"unauthorized"}`, http.StatusUnauthorized)
			return false
		}
		if subtle.ConstantTimeCompare([]byte(auth[len(prefix):]), []byte(token)) != 1 {
			http.Error(w, `{"ok":false,"error":"unauthorized"}`, http.StatusUnauthorized)
			return false
		}
		return true
	}

	handleEvent := func(body map[string]any) {
		appID := strings.TrimSpace(stringField(body, "appId"))
		evName := strings.TrimSpace(stringField(body, "event"))
		if appID == "" || evName == "" {
			return
		}
		ts := time.Now().UnixMilli()
		if rawTS, ok := body["ts"].(float64); ok && rawTS > 0 {
			ts = int64(rawTS)
		}
		s.emitEvent(map[string]any{
			"type":    "app_event",
			"hostId":  s.host(),
			"appId":   appID,
			"event":   evName,
			"payload": body["payload"],
			"ts":      ts,
		})
	}

	handleNotify := func(body map[string]any) {
		appID := strings.TrimSpace(stringField(body, "appId"))
		title := strings.TrimSpace(stringField(body, "title"))
		if appID == "" || title == "" {
			return
		}
		appName := strings.TrimSpace(stringField(body, "appName"))
		if appName == "" {
			if rec, err := s.store.LoadApp(appID); err == nil && rec != nil && strings.TrimSpace(rec.Manifest.Name) != "" {
				appName = rec.Manifest.Name
			} else {
				appName = appID
			}
		}
		s.emitEvent(map[string]any{
			"type":    "app_push_notify",
			"hostId":  s.host(),
			"appId":   appID,
			"appName": appName,
			"title":   title,
			"body":    strings.TrimSpace(stringField(body, "body")),
			"tag":     strings.TrimSpace(stringField(body, "tag")),
		})
	}

	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		var body map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, `{"ok":false,"error":"invalid json"}`, http.StatusBadRequest)
			return
		}
		handleEvent(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/notify", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		var body map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, `{"ok":false,"error":"invalid json"}`, http.StatusBadRequest)
			return
		}
		handleNotify(body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if !authOK(w, r) {
			return
		}
		var body map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
			http.Error(w, `{"ok":false,"error":"invalid json"}`, http.StatusBadRequest)
			return
		}
		switch strings.TrimSpace(stringField(body, "type")) {
		case "app_event":
			handleEvent(body)
		case "app_notify", "app_push_notify":
			handleNotify(body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	s.cbLn = ln
	s.cbSrv = srv
	s.cbPort = tcpAddr.Port
	s.cbToken = token
	s.cbURL = fmt.Sprintf("http://127.0.0.1:%d/callback", tcpAddr.Port)

	go func() {
		if serr := srv.Serve(ln); serr != nil && !errors.Is(serr, http.ErrServerClosed) {
			trace("apps.callback.serve_error", map[string]any{"err": serr.Error()})
		}
	}()
	return nil
}

func (s *appsSupervisor) stopCallbackServer() {
	s.cbMu.Lock()
	srv := s.cbSrv
	ln := s.cbLn
	s.cbSrv = nil
	s.cbLn = nil
	s.cbPort = 0
	s.cbURL = ""
	s.cbToken = ""
	s.cbMu.Unlock()

	if srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = srv.Shutdown(ctx)
		cancel()
	}
	if ln != nil {
		_ = ln.Close()
	}
}

// ---- Actor / Supervision Loop ----

type appsPingMsg struct {
	Reply chan any
}

func (s *appsSupervisor) run(wg *sync.WaitGroup) {
	defer wg.Done()
	defer close(s.done)

	if err := s.ensureCallbackServer(); err != nil {
		fmt.Printf("[WARN] apps supervisor callback server: %v\n", err)
	}

	// Reap any orphaned --app-server child processes recorded in .meta/server.pid
	// from an abrupt previous daemon crash before booting always-on apps.
	s.reapOrphanAppServers()

	// Materialize any embedded built-in Personal Apps not already on disk or dismissed.
	s.ensureBuiltinApps()

	// Boot pass: auto-start all ready, approved "always-on" apps asynchronously.
	go s.bootAlwaysOnApps()

	interval := appsSupervisorTick
	if interval <= 0 {
		interval = 15 * time.Second
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()

	for {
		select {
		case msg := <-s.control:
			switch m := msg.(type) {
			case shutdownMsg:
				s.shutdownAll()
				return
			case appsPingMsg:
				select {
				case m.Reply <- true:
				default:
				}
			}
		case <-s.stopCh:
			s.shutdownAll()
			return
		case <-tick.C:
			s.superviseTick()
		}
	}
}

// Stop terminates the supervision loop (when running), shuts down the callback
// server, and stops all running app backend child processes cleanly.
func (s *appsSupervisor) Stop() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	s.shutdownAll()
}

func (s *appsSupervisor) shutdownAll() {
	s.mu.Lock()
	s.stopped = true
	ids := make([]string, 0, len(s.workers))
	for id := range s.workers {
		ids = append(ids, id)
	}
	s.mu.Unlock()

	var stopWg sync.WaitGroup
	for _, id := range ids {
		stopWg.Add(1)
		go func(appID string) {
			defer stopWg.Done()
			_ = s.stopAppWithStatus(appID, apps.RuntimeStopped, false)
		}(id)
	}
	stopWg.Wait()
	s.stopCallbackServer()
}

func (s *appsSupervisor) bootAlwaysOnApps() {
	list, err := s.store.ListApps()
	if err != nil {
		return
	}
	for _, rec := range list {
		s.mu.Lock()
		stopped := s.stopped
		s.mu.Unlock()
		if stopped {
			return
		}
		if rec.Phase != apps.PhaseReady || !rec.HasBackend || rec.PendingApproval {
			continue
		}
		if rec.Manifest.Backend.Mode != apps.BackendAlwaysOn {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		_ = s.StartApp(ctx, rec.ID)
		cancel()
	}
}

func (s *appsSupervisor) superviseTick() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	list, err := s.store.ListApps()
	if err != nil {
		return
	}
	now := time.Now()
	minKey := now.Format("2006-01-02T15:04")

	for _, rec := range list {
		if rec.Phase != apps.PhaseReady || !rec.HasBackend || rec.PendingApproval {
			continue
		}
		appID := rec.ID

		// 1. Always-on auto-restart with exponential backoff (cap 5 crashes / 60s).
		if rec.Manifest.Backend.Mode == apps.BackendAlwaysOn {
			s.mu.Lock()
			_, running := s.workers[appID]
			info := s.runtimeInfoLocked(appID)
			manualStopped := info.ManualStopped
			backoffUntil := info.BackoffUntil
			recentCrashes := pruneRecentTimes(info.CrashTimes, now, appCrashWindow)
			info.CrashTimes = recentCrashes
			shouldStart := !running && !manualStopped && len(recentCrashes) < appMaxCrashesInWindow && !now.Before(backoffUntil)
			if !running && !manualStopped && len(recentCrashes) >= appMaxCrashesInWindow && info.Status != apps.RuntimeCrashed {
				info.Status = apps.RuntimeCrashed
				if info.Error == "" {
					info.Error = "app backend crashed repeatedly (5 times in 60s)"
				}
			}
			s.mu.Unlock()
			if shouldStart {
				go func(id string) {
					ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
					defer cancel()
					_ = s.StartApp(ctx, id)
				}(appID)
			}
		}

		// 2. On-demand idle sleep when subscribers == 0 and no RPC in flight.
		if rec.Manifest.Backend.Mode == apps.BackendOnDemand {
			idleSec := rec.Manifest.Backend.IdleTimeoutSec
			if idleSec <= 0 {
				idleSec = apps.DefaultIdleSec
			}
			s.mu.Lock()
			_, running := s.workers[appID]
			info := s.runtimeInfoLocked(appID)
			shouldSleep := running && info.Subscribers <= 0 && info.InFlightRPCs <= 0 &&
				!info.LastActivity.IsZero() && now.Sub(info.LastActivity) >= time.Duration(idleSec)*time.Second
			s.mu.Unlock()
			if shouldSleep {
				go func(id string) {
					_ = s.stopAppWithStatus(id, apps.RuntimeSleeping, false)
				}(appID)
			}
		}

		// 3. Cron schedules (evaluated once per minute, deduplicated per minute key).
		for _, sc := range rec.Manifest.Backend.Schedules {
			parsed, perr := apps.ParseCron(sc.Cron)
			if perr != nil || !parsed.Matches(now) {
				continue
			}
			dedupeKey := appID + ":" + sc.ID
			s.mu.Lock()
			alreadyRan := s.schedLastMinute[dedupeKey] == minKey
			if !alreadyRan {
				s.schedLastMinute[dedupeKey] = minKey
			}
			s.mu.Unlock()
			if alreadyRan {
				continue
			}
			handler := strings.TrimSpace(sc.Handler)
			if handler == "" {
				handler = sc.ID
			}
			go s.runSchedule(appID, handler)
		}
	}
}

func (s *appsSupervisor) runSchedule(appID, scheduleID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if err := s.StartApp(ctx, appID); err != nil {
		_ = s.store.AppendLog(appID, apps.LogLine{
			TS:      time.Now().UnixMilli(),
			Level:   "error",
			Message: fmt.Sprintf("schedule %s failed to start backend: %v", scheduleID, err),
		})
		return
	}
	s.mu.Lock()
	w := s.workers[appID]
	if w != nil {
		info := s.runtimeInfoLocked(appID)
		info.LastActivity = time.Now()
		info.InFlightRPCs++
	}
	s.mu.Unlock()
	if w == nil {
		return
	}
	defer func() {
		s.mu.Lock()
		info := s.runtimeInfoLocked(appID)
		if info.InFlightRPCs > 0 {
			info.InFlightRPCs--
		}
		info.LastActivity = time.Now()
		s.mu.Unlock()
	}()

	body, _ := json.Marshal(map[string]any{"id": scheduleID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.baseURL+"/schedule", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Authorization", "Bearer "+w.ipcToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		_ = s.store.AppendLog(appID, apps.LogLine{
			TS:      time.Now().UnixMilli(),
			Level:   "error",
			Message: fmt.Sprintf("schedule %s request error: %v", scheduleID, err),
		})
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 16*1024))
	if resp.StatusCode >= 300 {
		_ = s.store.AppendLog(appID, apps.LogLine{
			TS:      time.Now().UnixMilli(),
			Level:   "error",
			Message: fmt.Sprintf("schedule %s HTTP %d: %s", scheduleID, resp.StatusCode, strings.TrimSpace(string(raw))),
		})
	}
}

// ---- Process Management (Start / Stop / Restart) ----

func (s *appsSupervisor) resolveGrantedSecrets(names []string) map[string]string {
	if len(names) == 0 || s.secrets == nil {
		return nil
	}
	snap := s.secrets.snapshot()
	if snap == nil || !snap.configured || snap.locked || len(snap.byName) == 0 {
		return nil
	}
	out := make(map[string]string, len(names))
	for _, rawName := range names {
		name := strings.TrimSpace(rawName)
		if name == "" {
			continue
		}
		if entry, ok := snap.byName[name]; ok && entry.Value != "" {
			out[name] = entry.Value
			continue
		}
		if norm, err := NormalizeSecretName(name); err == nil {
			if entry, ok := snap.byName[norm]; ok && entry.Value != "" {
				out[name] = entry.Value
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *appsSupervisor) gatewayAIParams() (baseURL, token, defaultModel string) {
	if s.cfg == nil {
		return "", "", ""
	}
	cfg := s.cfg.load()
	if cfg == nil {
		return "", "", ""
	}
	if base, err := gatewayHTTPBaseURL(cfg.GatewayURL); err == nil {
		baseURL = base
	}
	token = strings.TrimSpace(cfg.APIKey)
	if token == "" {
		token = strings.TrimSpace(cfg.DaemonToken)
	}
	defaultModel = strings.TrimSpace(cfg.Settings.Model)
	if defaultModel == "" && cfg.LastSelection != nil {
		defaultModel = strings.TrimSpace(cfg.LastSelection.Model)
	}
	return baseURL, token, defaultModel
}

func (s *appsSupervisor) IsRunning(appID string) bool {
	s.mu.Lock()
	w := s.workers[appID]
	s.mu.Unlock()
	if w == nil {
		return false
	}
	select {
	case <-w.doneCh:
		return false
	default:
		return true
	}
}

func (s *appsSupervisor) RuntimeSnapshot(appID string) (apps.AppRuntimeStatus, string, int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.workers[appID]; w != nil {
		select {
		case <-w.doneCh:
		default:
			uptime := int64(time.Since(w.startedAt).Seconds())
			if uptime < 0 {
				uptime = 0
			}
			return apps.RuntimeRunning, "", uptime
		}
	}
	if info := s.statuses[appID]; info != nil {
		return info.Status, info.Error, 0
	}
	return apps.RuntimeIdle, "", 0
}

func serverPIDFilePath(appDir string) string {
	return filepath.Join(appDir, ".meta", "server.pid")
}

func writeServerPIDFile(appDir string, pid int) {
	if appDir == "" || pid <= 0 {
		return
	}
	id, _ := processutil.Identity(pid)
	pf := appServerPIDFile{
		PID:       pid,
		Identity:  id,
		StartedAt: time.Now().UnixMilli(),
	}
	if raw, err := json.Marshal(pf); err == nil {
		_ = durable.Write(serverPIDFilePath(appDir), raw)
	}
}

func removeServerPIDFileIfMatch(appDir string, pid int) {
	if appDir == "" {
		return
	}
	p := serverPIDFilePath(appDir)
	raw, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var pf appServerPIDFile
	if json.Unmarshal(raw, &pf) == nil && pf.PID > 0 && pid > 0 && pf.PID != pid {
		return
	}
	_ = os.Remove(p)
}

func (s *appsSupervisor) reapOrphanAppServers() {
	entries, err := os.ReadDir(s.store.AppsDir())
	if err != nil {
		return
	}
	selfPID := os.Getpid()
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		appDir := filepath.Join(s.store.AppsDir(), entry.Name())
		pidPath := serverPIDFilePath(appDir)
		raw, rerr := os.ReadFile(pidPath)
		if rerr != nil {
			continue
		}
		var pf appServerPIDFile
		if jerr := json.Unmarshal(bytes.TrimSpace(raw), &pf); jerr != nil {
			if n, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && n > 0 {
				pf.PID = n
			}
		}
		if pf.PID > 0 && pf.PID != selfPID && pf.Identity != "" && processutil.Matches(pf.PID, pf.Identity) {
			proctable.KillTree(pf.PID, 9)
		}
		_ = os.Remove(pidPath)
	}
}

func buildWorkerSecretRedactor(secrets map[string]string, extraTokens ...string) *strings.Replacer {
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
	for _, t := range extraTokens {
		add(strings.TrimSpace(t))
	}
	if len(vals) == 0 {
		return nil
	}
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

func (s *appsSupervisor) StartApp(ctx context.Context, appID string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()
	return s.startAppLocked(ctx, appID)
}

func (s *appsSupervisor) startAppLocked(ctx context.Context, appID string) error {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("apps supervisor is shutting down")
	}
	if existing := s.workers[appID]; existing != nil {
		select {
		case <-existing.doneCh:
			delete(s.workers, appID)
		default:
			info := s.runtimeInfoLocked(appID)
			info.ManualStopped = false
			info.LastActivity = time.Now()
			s.mu.Unlock()
			return nil
		}
	}
	s.mu.Unlock()

	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return err
	}
	if !rec.HasBackend {
		return errors.New("app has no backend")
	}
	if rec.PendingApproval {
		return errors.New("app capabilities require approval before starting")
	}
	appDir, err := s.store.AppDir(appID)
	if err != nil {
		return err
	}
	if err := s.ensureCallbackServer(); err != nil {
		return err
	}

	var tokBytes [32]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return fmt.Errorf("generate app IPC token: %w", err)
	}
	ipcToken := hex.EncodeToString(tokBytes[:])

	s.cbMu.Lock()
	cbURL, cbToken := s.cbURL, s.cbToken
	s.cbMu.Unlock()

	var gwBase, gwToken, defaultModel string
	if rec.GrantedCapabilities.AI {
		gwBase, gwToken, defaultModel = s.gatewayAIParams()
	}
	grantedSecrets := s.resolveGrantedSecrets(rec.GrantedCapabilities.Secrets)
	stdinCfg := appServerStdinConfig{
		AppID:                appID,
		AppDir:               appDir,
		RootDir:              s.rootDir,
		DataDir:              s.dataDir,
		ConfigDir:            s.configDir,
		Manifest:             rec.Manifest,
		GrantedCapabilities:  rec.GrantedCapabilities,
		Secrets:              grantedSecrets,
		IPCToken:             ipcToken,
		DaemonCallbackURL:    cbURL,
		DaemonCallbackToken:  cbToken,
		GatewayBaseURL:       gwBase,
		GatewayToken:         gwToken,
		DefaultAIModel:       defaultModel,
		BlockedLoopbackPorts: s.collectBlockedPortsForApp(appID),
	}
	cfgBytes, err := json.Marshal(stdinCfg)
	if err != nil {
		return fmt.Errorf("marshal app server config: %w", err)
	}
	cfgLine := append(cfgBytes, '\n')
	workerRedactor := buildWorkerSecretRedactor(grantedSecrets, ipcToken, cbToken, gwToken)
	redactLine := func(line string) string {
		clean := redactSecretText(line)
		if workerRedactor != nil {
			clean = workerRedactor.Replace(clean)
		}
		return clean
	}

	exe := strings.TrimSpace(s.exePath)
	if exe == "" {
		exe, err = os.Executable()
		if err != nil {
			return fmt.Errorf("resolve executable: %w", err)
		}
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return errors.New("apps supervisor is shutting down")
	}
	info := s.runtimeInfoLocked(appID)
	info.Status = apps.RuntimeStarting
	info.Error = ""
	info.ManualStopped = false
	s.mu.Unlock()
	s.emitRuntimeEvent(appID, apps.RuntimeStarting, "", rec.PendingApproval)

	cmd := exec.Command(exe, "--app-server")
	cmd.Dir = appDir
	configureHiddenCmd(cmd)
	setChildPgid(cmd)

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return s.failAppStart(appID, fmt.Errorf("open app stdin pipe: %w", err), rec.PendingApproval)
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return s.failAppStart(appID, fmt.Errorf("open app stdout pipe: %w", err), rec.PendingApproval)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		return s.failAppStart(appID, fmt.Errorf("open app stderr pipe: %w", err), rec.PendingApproval)
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		_ = stdoutPipe.Close()
		_ = stderrPipe.Close()
		return s.failAppStart(appID, fmt.Errorf("spawn app server: %w", err), rec.PendingApproval)
	}
	pid := cmd.Process.Pid
	writeServerPIDFile(appDir, pid)

	// Write newline-delimited JSON config on line 1 and KEEP stdinPipe open as a
	// parent-death liveness channel (closing on StopApp or parent daemon crash).
	writeErrCh := make(chan error, 1)
	go func() {
		_, werr := stdinPipe.Write(cfgLine)
		writeErrCh <- werr
	}()

	var ioWg sync.WaitGroup
	ioWg.Add(2)

	stderrTail := newBoundedTailBuf(appStderrRingMaxBytes)
	go func() {
		defer ioWg.Done()
		reader := bufio.NewReader(stderrPipe)
		for {
			line, rerr := reader.ReadString('\n')
			if trimmed := strings.TrimSpace(line); trimmed != "" {
				safeLine := redactLine(trimmed)
				stderrTail.Append(safeLine)
				_ = s.store.AppendLog(appID, apps.LogLine{
					TS:      time.Now().UnixMilli(),
					Level:   "error",
					Message: safeLine,
				})
			}
			if rerr != nil {
				return
			}
		}
	}()

	type readyOutcome struct {
		info apps.ServerReadyInfo
		err  error
	}
	readyCh := make(chan readyOutcome, 1)
	go func() {
		defer ioWg.Done()
		reader := bufio.NewReader(stdoutPipe)
		for {
			line, rerr := reader.ReadBytes('\n')
			trimmed := bytes.TrimSpace(line)
			if len(trimmed) > 0 {
				var ready apps.ServerReadyInfo
				if jerr := json.Unmarshal(trimmed, &ready); jerr == nil && ready.Ready && ready.Port > 0 {
					readyCh <- readyOutcome{info: ready}
					// Keep draining stdout so child never blocks on pipe writes.
					_, _ = io.Copy(io.Discard, reader)
					return
				}
			}
			if rerr != nil {
				readyCh <- readyOutcome{err: rerr}
				return
			}
		}
	}()

	doneCh := make(chan struct{})
	var waitErr error
	go func() {
		// Wait for both stdout and stderr pipe readers to hit EOF before cmd.Wait()
		// per os/exec StdoutPipe/StderrPipe contract, then publish waitErr before
		// closing the broadcast doneCh.
		ioWg.Wait()
		waitErr = cmd.Wait()
		close(doneCh)
	}()

	cleanupFailedChild := func() {
		_ = stdinPipe.Close()
		proctable.KillTree(pid, 9)
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-doneCh
		removeServerPIDFileIfMatch(appDir, pid)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(appStartReadyTimeout)
	defer timer.Stop()

	var ready apps.ServerReadyInfo
	select {
	case out := <-readyCh:
		if out.err != nil {
			cleanupFailedChild()
			detail := stderrTail.String()
			if detail != "" {
				return s.failAppStart(appID, fmt.Errorf("app backend failed to start: %s", detail), rec.PendingApproval)
			}
			return s.failAppStart(appID, fmt.Errorf("app backend exited before ready: %w", out.err), rec.PendingApproval)
		}
		ready = out.info
	case <-doneCh:
		_ = stdinPipe.Close()
		removeServerPIDFileIfMatch(appDir, pid)
		detail := stderrTail.String()
		if detail != "" {
			return s.failAppStart(appID, fmt.Errorf("app backend exited before ready: %s", detail), rec.PendingApproval)
		}
		if waitErr != nil {
			return s.failAppStart(appID, fmt.Errorf("app backend exited before ready: %w", waitErr), rec.PendingApproval)
		}
		return s.failAppStart(appID, errors.New("app backend exited before ready"), rec.PendingApproval)
	case <-timer.C:
		cleanupFailedChild()
		return s.failAppStart(appID, fmt.Errorf("app backend timed out waiting for ready signal after %s", appStartReadyTimeout), rec.PendingApproval)
	case <-ctx.Done():
		cleanupFailedChild()
		return s.failAppStart(appID, ctx.Err(), rec.PendingApproval)
	}
	<-writeErrCh

	now := time.Now()
	worker := &appWorker{
		appID:      appID,
		appDir:     appDir,
		cmd:        cmd,
		pid:        pid,
		port:       ready.Port,
		ipcToken:   ipcToken,
		baseURL:    fmt.Sprintf("http://127.0.0.1:%d", ready.Port),
		startedAt:  now,
		doneCh:     doneCh,
		exitCh:     doneCh,
		waitErrPtr: &waitErr,
		stdinPipe:  stdinPipe,
		stderrTail: stderrTail,
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		cleanupFailedChild()
		return errors.New("apps supervisor is shutting down")
	}
	s.workers[appID] = worker
	info = s.runtimeInfoLocked(appID)
	info.Status = apps.RuntimeRunning
	info.Error = ""
	info.StartedAt = now
	info.LastActivity = now
	info.ManualStopped = false
	info.BackoffUntil = time.Time{}
	s.mu.Unlock()

	go s.watchWorkerExit(worker)

	s.emitRuntimeEvent(appID, apps.RuntimeRunning, "", rec.PendingApproval)
	s.notifyApps()
	return nil
}

func (s *appsSupervisor) failAppStart(appID string, err error, pendingApproval bool) error {
	now := time.Now()
	msg := redactSecretText(err.Error())
	s.mu.Lock()
	info := s.runtimeInfoLocked(appID)
	info.Status = apps.RuntimeCrashed
	info.Error = msg
	info.CrashTimes = append(pruneRecentTimes(info.CrashTimes, now, appCrashWindow), now)
	backoff := crashBackoffDuration(len(info.CrashTimes))
	info.BackoffUntil = now.Add(backoff)
	s.mu.Unlock()

	_ = s.store.AppendLog(appID, apps.LogLine{
		TS:      now.UnixMilli(),
		Level:   "error",
		Message: msg,
	})
	s.emitRuntimeEvent(appID, apps.RuntimeCrashed, msg, pendingApproval)
	s.notifyApps()
	return errors.New(msg)
}

func (s *appsSupervisor) watchWorkerExit(w *appWorker) {
	<-w.doneCh
	waitErr := w.waitErr()
	w.closeStdin()
	removeServerPIDFileIfMatch(w.appDir, w.pid)

	s.mu.Lock()
	cur := s.workers[w.appID]
	if cur == w {
		delete(s.workers, w.appID)
	}
	intentional := w.stopping.Load() || s.stopped
	if intentional {
		s.mu.Unlock()
		return
	}
	now := time.Now()
	detail := w.stderrTail.String()
	if detail == "" && waitErr != nil {
		detail = waitErr.Error()
	}
	if detail == "" {
		detail = "app backend exited unexpectedly"
	}
	detail = redactSecretText(detail)

	info := s.runtimeInfoLocked(w.appID)
	info.Status = apps.RuntimeCrashed
	info.Error = detail
	info.CrashTimes = append(pruneRecentTimes(info.CrashTimes, now, appCrashWindow), now)
	info.BackoffUntil = now.Add(crashBackoffDuration(len(info.CrashTimes)))
	s.mu.Unlock()

	_ = s.store.AppendLog(w.appID, apps.LogLine{
		TS:      now.UnixMilli(),
		Level:   "error",
		Message: "backend crashed: " + detail,
	})
	s.emitRuntimeEvent(w.appID, apps.RuntimeCrashed, detail, false)
	s.notifyApps()
}

func (s *appsSupervisor) StopApp(appID string) error {
	return s.stopAppWithStatus(appID, apps.RuntimeStopped, true)
}

func (s *appsSupervisor) stopAppWithStatus(appID string, targetStatus apps.AppRuntimeStatus, manual bool) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()
	return s.stopAppWithStatusLocked(appID, targetStatus, manual)
}

func (s *appsSupervisor) stopAppWithStatusLocked(appID string, targetStatus apps.AppRuntimeStatus, manual bool) error {
	s.mu.Lock()
	w := s.workers[appID]
	info := s.runtimeInfoLocked(appID)
	if manual {
		info.ManualStopped = true
		info.CrashTimes = nil
		info.BackoffUntil = time.Time{}
	}
	if w == nil {
		info.Status = targetStatus
		if targetStatus == apps.RuntimeStopped || targetStatus == apps.RuntimeSleeping {
			info.Error = ""
		}
		s.mu.Unlock()
		s.emitRuntimeEvent(appID, targetStatus, "", false)
		s.notifyApps()
		return nil
	}
	w.stopping.Store(true)
	s.mu.Unlock()

	// Graceful authenticated HTTP shutdown (2s timeout), then close stdin pipe.
	shutCtx, cancel := context.WithTimeout(context.Background(), appShutdownHTTPTimeout)
	if req, err := http.NewRequestWithContext(shutCtx, http.MethodPost, w.baseURL+"/shutdown", nil); err == nil {
		req.Header.Set("Authorization", "Bearer "+w.ipcToken)
		if resp, derr := s.httpClient.Do(req); derr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
		}
	}
	cancel()
	w.closeStdin()

	exited := false
	select {
	case <-w.doneCh:
		exited = true
	case <-time.After(2 * time.Second):
	}
	if !exited {
		proctable.KillTree(w.pid, 9)
		if w.cmd != nil && w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		select {
		case <-w.doneCh:
		case <-time.After(2 * time.Second):
		}
	}
	removeServerPIDFileIfMatch(w.appDir, w.pid)

	s.mu.Lock()
	if s.workers[appID] == w {
		delete(s.workers, appID)
	}
	info = s.runtimeInfoLocked(appID)
	info.Status = targetStatus
	info.Error = ""
	if manual {
		info.ManualStopped = true
	}
	s.mu.Unlock()

	s.emitRuntimeEvent(appID, targetStatus, "", false)
	s.notifyApps()
	return nil
}

func (s *appsSupervisor) RestartApp(ctx context.Context, appID string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()
	return s.restartAppLocked(ctx, appID)
}

func (s *appsSupervisor) restartAppLocked(ctx context.Context, appID string) error {
	if err := s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false); err != nil {
		return err
	}
	// Reset crash history on explicit restart/redeploy.
	s.mu.Lock()
	info := s.runtimeInfoLocked(appID)
	info.CrashTimes = nil
	info.BackoffUntil = time.Time{}
	info.ManualStopped = false
	s.mu.Unlock()
	return s.startAppLocked(ctx, appID)
}

func (s *appsSupervisor) emitRuntimeEvent(appID string, status apps.AppRuntimeStatus, errMsg string, pendingApproval bool) {
	ev := map[string]any{
		"type":            "app_runtime_event",
		"hostId":          s.host(),
		"appId":           appID,
		"runtimeStatus":   string(status),
		"status":          string(status),
		"pendingApproval": pendingApproval,
	}
	if strings.TrimSpace(errMsg) != "" {
		ev["error"] = strings.TrimSpace(errMsg)
		ev["lastError"] = strings.TrimSpace(errMsg)
	}
	s.emitEvent(ev)
}

// ---- RPC & Subscriptions ----

func (s *appsSupervisor) Subscribe(appID string) {
	if apps.ValidateAppID(appID) != nil {
		return
	}
	s.mu.Lock()
	info := s.runtimeInfoLocked(appID)
	info.Subscribers++
	info.LastActivity = time.Now()
	s.mu.Unlock()
}

func (s *appsSupervisor) Unsubscribe(appID string) {
	if apps.ValidateAppID(appID) != nil {
		return
	}
	s.mu.Lock()
	if info := s.statuses[appID]; info != nil {
		if info.Subscribers > 0 {
			info.Subscribers--
		}
		info.LastActivity = time.Now()
	}
	s.mu.Unlock()
}

// CallRPC proxies one unary or NDJSON-streaming RPC request to the app backend,
// auto-starting an on-demand (or not-yet-started always-on) backend if needed.
func (s *appsSupervisor) CallRPC(
	ctx context.Context,
	appID string,
	method string,
	payload any,
	requestID string,
	stream bool,
	onDelta func(any),
) (any, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return nil, err
	}
	method = strings.TrimSpace(method)
	if method == "" {
		return nil, errors.New("RPC method is required")
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}
	if !rec.HasBackend {
		return nil, errors.New("this app does not have a backend")
	}
	if rec.PendingApproval {
		return nil, errors.New("app capabilities require approval before running")
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}

	// Decouple shared app-server startup from an individual RPC caller's
	// cancellation context so one aborted request cannot kill a booting backend
	// or mark the app as crashed.
	startCtx, startCancel := context.WithTimeout(context.Background(), appStartReadyTimeout+5*time.Second)
	go func() {
		select {
		case <-s.stopCh:
			startCancel()
		case <-startCtx.Done():
		}
	}()
	startDone := make(chan error, 1)
	go func() {
		defer startCancel()
		startDone <- s.StartApp(startCtx, appID)
	}()
	if ctx != nil {
		select {
		case err := <-startDone:
			if err != nil {
				return nil, err
			}
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	} else if err := <-startDone; err != nil {
		return nil, err
	}

	s.mu.Lock()
	w := s.workers[appID]
	if w != nil {
		info := s.runtimeInfoLocked(appID)
		info.LastActivity = time.Now()
		info.InFlightRPCs++
	}
	s.mu.Unlock()
	if w == nil {
		return nil, errors.New("app backend is not running")
	}
	defer func() {
		s.mu.Lock()
		info := s.runtimeInfoLocked(appID)
		if info.InFlightRPCs > 0 {
			info.InFlightRPCs--
		}
		info.LastActivity = time.Now()
		s.mu.Unlock()
	}()

	reqBody, err := json.Marshal(map[string]any{
		"method":    method,
		"payload":   payload,
		"requestId": requestID,
		"stream":    stream,
	})
	if err != nil {
		return nil, fmt.Errorf("encode RPC payload: %w", err)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, w.baseURL+"/rpc", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Authorization", "Bearer "+w.ipcToken)
	httpReq.Header.Set("Content-Type", "application/json")

	client := s.httpClient
	if stream {
		client = s.streamClient
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("app RPC request failed: %w", err)
	}
	defer resp.Body.Close()

	if !stream {
		raw, rerr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if rerr != nil {
			return nil, rerr
		}
		var out struct {
			OK    bool   `json:"ok"`
			Data  any    `json:"data"`
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if jerr := json.Unmarshal(raw, &out); jerr != nil {
			return nil, fmt.Errorf("invalid RPC response (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
		}
		if !out.OK {
			msg := strings.TrimSpace(out.Error)
			if msg == "" {
				msg = fmt.Sprintf("RPC failed (HTTP %d)", resp.StatusCode)
			}
			return nil, errors.New(msg)
		}
		return out.Data, nil
	}

	// Streaming NDJSON response.
	reader := bufio.NewReader(resp.Body)
	for {
		line, rerr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			var ev struct {
				Type  string `json:"type"`
				Delta any    `json:"delta"`
				OK    bool   `json:"ok"`
				Data  any    `json:"data"`
				Error string `json:"error"`
			}
			if jerr := json.Unmarshal(trimmed, &ev); jerr == nil {
				switch ev.Type {
				case "delta":
					if onDelta != nil {
						onDelta(ev.Delta)
					}
				case "done":
					if !ev.OK {
						msg := strings.TrimSpace(ev.Error)
						if msg == "" {
							msg = "streaming RPC failed"
						}
						return nil, errors.New(msg)
					}
					return ev.Data, nil
				}
			}
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(rerr, io.EOF) {
				return nil, nil
			}
			return nil, rerr
		}
	}
}

// ---- Pull Payloads & CRUD ----

func (s *appsSupervisor) enrichRecord(rec *apps.AppRecord) *apps.AppRecord {
	if rec == nil {
		return nil
	}
	cp := *rec
	if !cp.HasBackend {
		if cp.Phase == apps.PhaseReady {
			cp.RuntimeStatus = "ready"
		} else {
			cp.RuntimeStatus = apps.RuntimeStopped
		}
		cp.RuntimeError = ""
		cp.UptimeSec = 0
		return &cp
	}
	st, errStr, uptime := s.RuntimeSnapshot(cp.ID)
	cp.RuntimeStatus = st
	cp.RuntimeError = errStr
	cp.UptimeSec = uptime
	return &cp
}

func (s *appsSupervisor) appWireMap(rec *apps.AppRecord, hostID string) map[string]any {
	enriched := s.enrichRecord(rec)
	if enriched == nil {
		return nil
	}
	m := map[string]any{
		"id":                  enriched.ID,
		"hostId":              hostID,
		"manifest":            enriched.Manifest,
		"name":                enriched.Manifest.Name,
		"description":         enriched.Manifest.Description,
		"category":            string(enriched.Manifest.Category),
		"accent":              enriched.Manifest.Accent,
		"icon":                enriched.Manifest.Icon,
		"iconSvg":             enriched.IconSvg,
		"sessionId":           enriched.SessionID,
		"phase":               string(enriched.Phase),
		"buildProgress":       enriched.BuildProgress,
		"grantedCapabilities": enriched.GrantedCapabilities,
		"buildHash":           enriched.BuildHash,
		"createdAt":           enriched.CreatedAt,
		"updatedAt":           enriched.UpdatedAt,
		"lastOpenedAt":        enriched.LastOpenedAt,
		"hasBackend":          enriched.HasBackend,
		"backendMode":         string(enriched.Manifest.Backend.Mode),
		"memoryMb":            enriched.Manifest.Backend.MemoryMB,
		"runtimeStatus":       string(enriched.RuntimeStatus),
		"runtimeError":        enriched.RuntimeError,
		"uptimeSec":           enriched.UptimeSec,
		"pendingApproval":     enriched.PendingApproval,
		"hasSnapshot":         enriched.HasSnapshot,
		"schedules":           enriched.Manifest.Backend.Schedules,
	}
	if enriched.PendingApproval {
		m["requestedCapabilities"] = enriched.Manifest.Capabilities
	}
	return m
}

func (s *appsSupervisor) ensureBuiltinApps() {
	if s == nil || s.store == nil {
		return
	}
	ids := apps.BuiltinAppIDs()
	if len(ids) == 0 {
		return
	}
	createdAny := false
	for _, id := range ids {
		opMu := s.appOpMutex(id)
		opMu.Lock()
		var createSession func(appDir, title string) (string, error)
		var purgeSession func(sessionID string)
		if s.admin != nil {
			appID := id
			createSession = func(appDir, title string) (string, error) {
				return s.admin.createAppBuilderSession(appID, appDir, title, "", "")
			}
			purgeSession = func(sessionID string) {
				if sessionID != "" {
					_ = s.admin.purgeSession(sessionID)
				}
			}
		}
		created, err := apps.EnsureBuiltinOnDisk(s.store, id, createSession, purgeSession)
		opMu.Unlock()
		if err != nil {
			fmt.Printf("[WARN] builtin app %s: %v\n", id, err)
			continue
		}
		if created {
			createdAny = true
		}
	}
	if createdAny {
		s.notifyApps()
		if s.admin != nil {
			s.notifySessions()
		}
	}
}

func (s *appsSupervisor) PullPayload(hostID string) []map[string]any {
	s.ensureBuiltinApps()
	list, err := s.store.ListApps()
	if err != nil || len(list) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(list))
	for _, rec := range list {
		if m := s.appWireMap(rec, hostID); m != nil {
			out = append(out, m)
		}
	}
	return out
}

func normalizeIncomingAppCategory(raw string) apps.AppCategory {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "games", "game":
		return apps.CategoryGames
	case "dashboards", "dashboard":
		return apps.CategoryDashboards
	case "productivity":
		return apps.CategoryProductivity
	case "ai", "ai-tools", "ai_tools", "ai tools":
		return apps.CategoryAITools
	case "media":
		return apps.CategoryMedia
	default:
		return apps.CategoryUtilities
	}
}

func (s *appsSupervisor) allocateAppID(name string) (string, error) {
	base := strings.ToLower(strings.TrimSpace(name))
	if base == "" || base == "untitled app" || base == "new app" {
		base = "app"
	} else {
		base = reSlugNonAlnum.ReplaceAllString(base, "-")
		base = strings.Trim(base, "-")
		if len(base) > 36 {
			base = strings.TrimRight(base[:36], "-")
		}
		if base == "" {
			base = "app"
		}
	}
	for i := 0; i < 16; i++ {
		suffix := randomID8()
		if len(suffix) > 8 {
			suffix = suffix[:8]
		}
		cand := base + "-" + suffix
		if len(cand) > 48 {
			cand = cand[:48]
		}
		cand = strings.TrimRight(cand, "-")
		if err := apps.ValidateAppID(cand); err != nil {
			cand = "app-" + suffix
		}
		dir, err := s.store.AppDir(cand)
		if err != nil {
			continue
		}
		if _, statErr := os.Stat(dir); os.IsNotExist(statErr) {
			return cand, nil
		}
	}
	return "", errors.New("could not allocate unique app id")
}

func (s *appsSupervisor) CreateApp(ctx context.Context, req appCreateRequest) (*apps.AppRecord, string, error) {
	_ = ctx
	name := truncateGoalText(req.Name, 78)
	if name == "" {
		name = "Untitled App"
	}
	draftDescription := truncateGoalText(req.Description, 480)
	appID, err := s.allocateAppID(name)
	if err != nil {
		return nil, "", err
	}

	fsCaps := apps.AppFsCapabilities{Mode: apps.FsModeSandbox}
	switch req.FsMode {
	case apps.FsModeFullPC:
		fsCaps.Mode = apps.FsModeFullPC
	case apps.FsModeFolders:
		if len(req.FsPaths) > 0 {
			fsCaps.Mode = apps.FsModeFolders
			fsCaps.Paths = append([]apps.AppFsPathRule(nil), req.FsPaths...)
		}
	}

	caps := apps.AppCapabilities{
		AI:      true,
		Storage: true,
		FS:      fsCaps,
	}
	if err := apps.NormalizeCapabilities(&caps); err != nil {
		return nil, "", err
	}

	manifest := apps.AppManifest{
		SchemaVersion: apps.CurrentManifestSchemaVersion,
		ID:            appID,
		Name:          name,
		Description:   draftDescription,
		Category:      normalizeIncomingAppCategory(req.Category),
		Icon:          "icon.svg",
		Version:       "1.0.0",
		Frontend:      apps.AppFrontendSpec{Entry: "App.tsx"},
		Backend:       apps.AppBackendSpec{Mode: apps.BackendNone},
		Capabilities:  caps,
	}
	rec, err := s.store.CreateApp(manifest, "", "")
	if err != nil {
		return nil, "", err
	}
	appDir, err := s.store.AppDir(appID)
	if err != nil {
		_ = s.store.DeleteApp(appID)
		return nil, "", err
	}

	var sessionID string
	if s.admin != nil {
		sessionID, err = s.admin.createAppBuilderSession(appID, appDir, manifest.Name, req.Model, req.Effort)
		if err != nil {
			_ = s.store.DeleteApp(appID)
			return nil, "", fmt.Errorf("create app builder session: %w", err)
		}
	}

	state := apps.AppState{
		SessionID:           sessionID,
		Phase:               apps.PhaseDraft,
		GrantedCapabilities: caps,
		CreatedAt:           rec.CreatedAt,
		UpdatedAt:           time.Now().UnixMilli(),
	}
	if err := s.store.SaveState(appID, state); err != nil {
		if sessionID != "" && s.admin != nil {
			_ = s.admin.purgeSession(sessionID)
		}
		_ = s.store.DeleteApp(appID)
		return nil, "", err
	}

	loaded, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, "", err
	}
	s.notifyApps()
	s.notifySessions()
	return s.enrichRecord(loaded), sessionID, nil
}

func (s *appsSupervisor) DeleteApp(appID string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}

	// Read linked session ID and purge it OUTSIDE opMu so any unwinding
	// sessionActor shutdown/OnBuilderTurnFinished cannot deadlock on opMu
	// and open file handles inside the app dir are released before DeleteApp.
	var linkedSessionID string
	if rec, err := s.store.LoadApp(appID); err == nil && rec != nil {
		linkedSessionID = strings.TrimSpace(rec.SessionID)
	}
	if linkedSessionID != "" && s.admin != nil {
		_ = s.admin.purgeSession(linkedSessionID)
	}

	opMu := s.appOpMutex(appID)
	opMu.Lock()
	_ = s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, true)

	if apps.IsBuiltinAppID(appID) {
		if err := apps.MarkBuiltinDismissed(s.store, appID); err != nil {
			opMu.Unlock()
			return fmt.Errorf("mark built-in app %q dismissed: %w", appID, err)
		}
	}

	if err := s.store.DeleteApp(appID); err != nil && !os.IsNotExist(err) {
		opMu.Unlock()
		return err
	}

	s.mu.Lock()
	delete(s.statuses, appID)
	for k := range s.schedLastMinute {
		if strings.HasPrefix(k, appID+":") {
			delete(s.schedLastMinute, k)
		}
	}
	s.mu.Unlock()
	opMu.Unlock()

	s.notifyApps()
	s.notifySessions()
	return nil
}

func (s *appsSupervisor) ClearAppSession(appID string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(rec.SessionID) == "" {
		return errors.New("app has no linked builder session")
	}
	if s.admin == nil {
		return errors.New("session admin unavailable")
	}
	return s.admin.clearAppSession(rec.SessionID, appID)
}

func (s *appsSupervisor) ResetAppData(ctx context.Context, appID string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()

	wasRunning := s.IsRunning(appID)
	if wasRunning {
		if err := s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false); err != nil {
			return err
		}
	}
	if err := s.store.ResetAppData(appID); err != nil {
		return err
	}
	if wasRunning {
		if err := s.startAppLocked(ctx, appID); err != nil {
			return err
		}
	}
	s.notifyApps()
	return nil
}

func (s *appsSupervisor) RollbackApp(ctx context.Context, appID string) (*apps.AppRecord, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return nil, err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()

	wasRunning := s.IsRunning(appID)
	if wasRunning {
		_ = s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false)
	}
	if err := s.store.RollbackLastGood(appID); err != nil {
		return nil, err
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}
	appDir, err := s.store.AppDir(appID)
	if err != nil {
		return nil, err
	}
	newHash, err := computeAppBuildHash(appDir)
	if err != nil {
		return nil, err
	}
	_ = snapshotCurrentBuild(appDir)

	state := s.readAppState(appID, rec)
	state.BuildHash = newHash
	state.Phase = apps.PhaseReady
	state.BuildProgress = &apps.AppBuildProgress{
		Stage:     apps.BuildStageReady,
		Label:     "Restored previous version",
		Percent:   100,
		UpdatedAt: time.Now().UnixMilli(),
	}
	if err := s.store.SaveState(appID, state); err != nil {
		return nil, err
	}
	rec, err = s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}

	// Unconditionally reset crash/backoff/error runtime state on rollback.
	s.mu.Lock()
	info := s.runtimeInfoLocked(appID)
	info.Error = ""
	info.CrashTimes = nil
	info.BackoffUntil = time.Time{}
	info.ManualStopped = false
	if !rec.HasBackend {
		info.Status = "ready"
	} else {
		info.Status = apps.RuntimeStopped
	}
	s.mu.Unlock()

	if rec.HasBackend && !rec.PendingApproval {
		if wasRunning || rec.Manifest.Backend.Mode == apps.BackendAlwaysOn {
			if serr := s.startAppLocked(ctx, appID); serr != nil {
				return s.enrichRecord(rec), serr
			}
		} else {
			s.emitRuntimeEvent(appID, apps.RuntimeStopped, "", false)
		}
	} else {
		status := apps.RuntimeStopped
		if !rec.HasBackend {
			status = "ready"
		}
		s.emitRuntimeEvent(appID, status, "", rec.PendingApproval)
	}
	s.notifyApps()
	return s.enrichRecord(rec), nil
}

func (s *appsSupervisor) UpdateSettings(ctx context.Context, appID string, patch appSettingsPatch) (*apps.AppRecord, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return nil, err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()

	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}
	wasRunning := s.IsRunning(appID)
	manifest := rec.Manifest
	state := s.readAppState(appID, rec)
	manifestChanged := false

	if patch.BackendMode != "" {
		manifest.Backend.Mode = patch.BackendMode
		manifestChanged = true
	}
	memMB := patch.MemoryMB
	if memMB <= 0 {
		memMB = patch.MemoryMBAlt
	}
	if memMB > 0 {
		manifest.Backend.MemoryMB = memMB
		manifestChanged = true
	}

	if patch.Capabilities != nil {
		nextCaps := *patch.Capabilities
		if err := apps.NormalizeCapabilities(&nextCaps); err != nil {
			return nil, err
		}
		state.GrantedCapabilities = nextCaps
		manifest.Capabilities = nextCaps
		manifestChanged = true
	} else if patch.ApprovePending {
		approved := manifest.Capabilities
		if err := apps.NormalizeCapabilities(&approved); err != nil {
			return nil, err
		}
		state.GrantedCapabilities = approved
	}

	if manifestChanged {
		if err := apps.ValidateManifest(&manifest); err != nil {
			return nil, err
		}
		if err := s.store.SaveManifest(appID, manifest); err != nil {
			return nil, err
		}
	}
	if err := s.store.SaveState(appID, state); err != nil {
		return nil, err
	}

	updated, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}

	switch {
	case !updated.HasBackend || updated.PendingApproval:
		if wasRunning {
			_ = s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false)
		}
	case wasRunning:
		if rerr := s.restartAppLocked(ctx, appID); rerr != nil {
			s.notifyApps()
			return s.enrichRecord(updated), rerr
		}
	case updated.Phase == apps.PhaseReady && updated.Manifest.Backend.Mode == apps.BackendAlwaysOn && !updated.PendingApproval:
		if serr := s.startAppLocked(ctx, appID); serr != nil {
			s.notifyApps()
			return s.enrichRecord(updated), serr
		}
	}

	s.notifyApps()
	return s.enrichRecord(updated), nil
}

func (s *appsSupervisor) GetBundle(appID string) (*appBundleResponse, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return nil, err
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return nil, err
	}
	bundle, err := s.store.ReadFrontendBundle(appID)
	if err != nil {
		return nil, err
	}
	enriched := s.enrichRecord(rec)
	backendStatus := string(enriched.RuntimeStatus)
	if !enriched.HasBackend {
		backendStatus = "ready"
	} else if enriched.RuntimeStatus == apps.RuntimeRunning {
		backendStatus = "connected"
	}
	return &appBundleResponse{
		Entry:     bundle.Entry,
		Files:     bundle.Files,
		BuildHash: enriched.BuildHash,
		Meta: map[string]any{
			"id":            enriched.ID,
			"name":          enriched.Manifest.Name,
			"description":   enriched.Manifest.Description,
			"capabilities":  capabilitySummaryTokens(enriched.GrantedCapabilities),
			"backendStatus": backendStatus,
		},
	}, nil
}

func (s *appsSupervisor) ReadLogs(appID string, tail int, clear bool) ([]apps.LogLine, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return nil, err
	}
	if clear {
		if err := s.store.ClearLogs(appID); err != nil {
			return nil, err
		}
		return []apps.LogLine{}, nil
	}
	if tail <= 0 {
		tail = 200
	}
	if tail > 500 {
		tail = 500
	}
	return s.store.ReadLogs(appID, tail)
}

// ---- Build Stage & Deploy Operations ----

func stageDefaultPercent(stage apps.AppBuildStageId) int {
	switch stage {
	case apps.BuildStageManifest:
		return 18
	case apps.BuildStageBackend:
		return 45
	case apps.BuildStageFrontend:
		return 72
	case apps.BuildStageVerify:
		return 92
	case apps.BuildStageReady:
		return 100
	default:
		return 18
	}
}

func (s *appsSupervisor) readAppState(appID string, fallback *apps.AppRecord) apps.AppState {
	if appDir, err := s.store.AppDir(appID); err == nil {
		if raw, rerr := os.ReadFile(filepath.Join(appDir, ".meta", "state.json")); rerr == nil {
			var st apps.AppState
			if json.Unmarshal(raw, &st) == nil {
				return st
			}
		}
	}
	if fallback != nil {
		return apps.AppState{
			SessionID:           fallback.SessionID,
			Phase:               fallback.Phase,
			BuildProgress:       fallback.BuildProgress,
			GrantedCapabilities: fallback.GrantedCapabilities,
			BuildHash:           fallback.BuildHash,
			CreatedAt:           fallback.CreatedAt,
			UpdatedAt:           fallback.UpdatedAt,
			LastOpenedAt:        fallback.LastOpenedAt,
		}
	}
	return apps.AppState{Phase: apps.PhaseDraft}
}

// MarkBuilding transitions an app currently in phase=="draft" or phase=="error"
// into "building" when the user sends a prompt on the linked app_builder session
// so the UI enters the Focused Build Stage right away.
func (s *appsSupervisor) MarkBuilding(appID string, stage apps.AppBuildStageId, label string) {
	if apps.ValidateAppID(appID) != nil {
		return
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil || rec == nil || (rec.Phase != apps.PhaseDraft && rec.Phase != apps.PhaseError) {
		return
	}
	_ = s.UpdateBuildStage(appID, stage, label, "")
}

// OnBuilderTurnFinished reconciles an app stuck in PhaseBuilding once its linked
// builder turn settles to idle without completing app_deploy:
//   - on non-user-canceled turn error -> transitions to PhaseError (recording errMsg in BuildProgress)
//   - on cancel or idle-without-deploy -> transitions back to PhaseDraft
func (s *appsSupervisor) OnBuilderTurnFinished(appID string, ok bool, cancelReason, errMsg string) {
	if apps.ValidateAppID(appID) != nil {
		return
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()

	rec, err := s.store.LoadApp(appID)
	if err != nil || rec == nil || rec.Phase != apps.PhaseBuilding {
		return
	}
	state := s.readAppState(appID, rec)
	if state.Phase != apps.PhaseBuilding {
		return
	}

	now := time.Now().UnixMilli()
	trimmedErr := redactSecretText(strings.TrimSpace(errMsg))
	isErr := !ok && trimmedErr != "" && !isUserCancelReason(cancelReason)

	ev := map[string]any{
		"type":   "app_build_stage",
		"hostId": s.host(),
		"appId":  appID,
	}
	if isErr {
		stage := apps.BuildStageManifest
		pct := 0
		if state.BuildProgress != nil {
			if state.BuildProgress.Stage != "" {
				stage = state.BuildProgress.Stage
			}
			pct = state.BuildProgress.Percent
		}
		state.Phase = apps.PhaseError
		state.BuildProgress = &apps.AppBuildProgress{
			Stage:     stage,
			Label:     "Build encountered an error",
			Detail:    trimmedErr,
			Percent:   pct,
			UpdatedAt: now,
		}
		ev["phase"] = string(apps.PhaseError)
		ev["stage"] = string(stage)
		ev["label"] = state.BuildProgress.Label
		ev["detail"] = trimmedErr
		ev["error"] = trimmedErr
		ev["percent"] = pct
	} else {
		state.Phase = apps.PhaseDraft
		state.BuildProgress = nil
		ev["phase"] = string(apps.PhaseDraft)
		ev["stage"] = string(apps.BuildStageManifest)
		ev["label"] = ""
		ev["detail"] = ""
		ev["percent"] = 0
	}

	if err := s.store.SaveState(appID, state); err != nil {
		return
	}
	s.emitEvent(ev)
	s.notifyApps()
}

func (s *appsSupervisor) UpdateBuildStage(appID string, stage apps.AppBuildStageId, label, detail string) error {
	if err := apps.ValidateAppID(appID); err != nil {
		return err
	}
	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return err
	}
	state := s.readAppState(appID, rec)
	now := time.Now().UnixMilli()
	pct := stageDefaultPercent(stage)
	state.BuildProgress = &apps.AppBuildProgress{
		Stage:     stage,
		Label:     strings.TrimSpace(label),
		Detail:    strings.TrimSpace(detail),
		Percent:   pct,
		UpdatedAt: now,
	}
	if state.Phase != apps.PhaseReady {
		state.Phase = apps.PhaseBuilding
	}
	if err := s.store.SaveState(appID, state); err != nil {
		return err
	}
	s.emitEvent(map[string]any{
		"type":    "app_build_stage",
		"hostId":  s.host(),
		"appId":   appID,
		"stage":   string(stage),
		"label":   state.BuildProgress.Label,
		"detail":  state.BuildProgress.Detail,
		"percent": pct,
		"phase":   string(state.Phase),
	})
	s.notifyApps()
	return nil
}

func (s *appsSupervisor) renameLinkedSession(sessionID, title string) {
	sessionID = strings.TrimSpace(sessionID)
	title = strings.TrimSpace(title)
	if sessionID == "" || title == "" || s.admin == nil {
		return
	}
	s.admin.renameAppBuilderSession(sessionID, title)
}

func (s *appsSupervisor) DeployApp(ctx context.Context, appID string) (tools.AppDeployResult, error) {
	if err := apps.ValidateAppID(appID); err != nil {
		return tools.AppDeployResult{}, err
	}
	opMu := s.appOpMutex(appID)
	opMu.Lock()
	defer opMu.Unlock()

	rec, err := s.store.LoadApp(appID)
	if err != nil {
		return tools.AppDeployResult{}, fmt.Errorf("manifest.json missing or invalid: %w", err)
	}
	appDir, err := s.store.AppDir(appID)
	if err != nil {
		return tools.AppDeployResult{}, err
	}

	feEntry := strings.TrimSpace(rec.Manifest.Frontend.Entry)
	if feEntry == "" {
		feEntry = "App.tsx"
	}
	fePath := filepath.Join(appDir, "frontend", filepath.FromSlash(feEntry))
	fi, serr := os.Stat(fePath)
	if serr != nil || fi.IsDir() || fi.Size() == 0 {
		return tools.AppDeployResult{}, fmt.Errorf("frontend entry frontend/%s is missing or empty", feEntry)
	}
	if rec.HasBackend {
		beEntry := strings.TrimSpace(rec.Manifest.Backend.Entry)
		if beEntry == "" {
			beEntry = "server.js"
		}
		bePath := filepath.Join(appDir, "backend", filepath.FromSlash(beEntry))
		if bfi, berr := os.Stat(bePath); berr != nil || bfi.IsDir() || bfi.Size() == 0 {
			return tools.AppDeployResult{}, fmt.Errorf("backend entry backend/%s is missing or empty", beEntry)
		}
	}

	newHash, err := computeAppBuildHash(appDir)
	if err != nil {
		return tools.AppDeployResult{}, fmt.Errorf("compute build hash: %w", err)
	}

	// 1. Stage the candidate build into a temporary snapshot directory BEFORE
	//    touching current/, last-good/, or state.json.
	stageDir, err := stageBuildSnapshot(appDir)
	if err != nil {
		return tools.AppDeployResult{}, fmt.Errorf("stage build snapshot: %w", err)
	}
	defer os.RemoveAll(stageDir)

	res := tools.AppDeployResult{
		OK:              true,
		BuildHash:       newHash,
		PendingApproval: rec.PendingApproval,
	}

	// 2. Verify runtime startup BEFORE rotating snapshots or marking PhaseReady.
	switch {
	case !rec.HasBackend:
		if s.IsRunning(appID) {
			_ = s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false)
		}
		res.RuntimeStatus = "ready"
		s.emitRuntimeEvent(appID, "ready", "", false)
	case rec.PendingApproval:
		if s.IsRunning(appID) {
			_ = s.stopAppWithStatusLocked(appID, apps.RuntimeStopped, false)
		}
		res.RuntimeStatus = string(apps.RuntimeStopped)
		s.emitRuntimeEvent(appID, apps.RuntimeStopped, "", true)
	default:
		if rerr := s.restartAppLocked(ctx, appID); rerr != nil {
			res.OK = false
			res.RuntimeStatus = string(apps.RuntimeCrashed)
			res.Error = rerr.Error()
			s.notifyApps()
			return res, nil
		}
		res.RuntimeStatus = string(apps.RuntimeRunning)
	}

	// 3. Verification succeeded: ONLY NOW rotate current -> last-good (when
	//    upgrading from a prior verified build), publish staged -> current,
	//    and persist PhaseReady + BuildHash.
	curSnapManifest := filepath.Join(appDir, ".meta", "snapshots", "current", "manifest.json")
	if _, curErr := os.Stat(curSnapManifest); curErr == nil && rec.Phase == apps.PhaseReady && rec.BuildHash != "" && rec.BuildHash != newHash {
		_ = promoteCurrentSnapshotToLastGood(appDir)
	}
	if err := publishStagedCurrentSnapshot(appDir, stageDir); err != nil {
		return tools.AppDeployResult{}, fmt.Errorf("publish current snapshot: %w", err)
	}
	if !rec.HasSnapshot {
		_ = promoteCurrentSnapshotToLastGood(appDir)
	}

	state := s.readAppState(appID, rec)
	now := time.Now().UnixMilli()
	state.Phase = apps.PhaseReady
	state.BuildHash = newHash
	state.BuildProgress = &apps.AppBuildProgress{
		Stage:     apps.BuildStageReady,
		Label:     "Your app is ready",
		Percent:   100,
		UpdatedAt: now,
	}
	if err := s.store.SaveState(appID, state); err != nil {
		return tools.AppDeployResult{}, err
	}

	updated, err := s.store.LoadApp(appID)
	if err != nil {
		return tools.AppDeployResult{}, err
	}

	s.emitBuildReadyStage(updated, newHash)
	s.notifyApps()
	return res, nil
}

func (s *appsSupervisor) emitBuildReadyStage(rec *apps.AppRecord, buildHash string) {
	ev := map[string]any{
		"type":        "app_build_stage",
		"hostId":      s.host(),
		"appId":       rec.ID,
		"stage":       string(apps.BuildStageReady),
		"label":       "Your app is ready",
		"percent":     100,
		"phase":       string(apps.PhaseReady),
		"buildHash":   buildHash,
		"name":        rec.Manifest.Name,
		"description": rec.Manifest.Description,
	}
	if rec.IconSvg != "" {
		ev["iconSvg"] = rec.IconSvg
	}
	s.emitEvent(ev)
}

// ---- Build Hash & Snapshot Helpers ----

func computeAppBuildHash(appDir string) (string, error) {
	h := sha256.New()
	addFile := func(rel, abs string) error {
		raw, err := os.ReadFile(abs)
		if err != nil {
			return err
		}
		h.Write([]byte(rel))
		h.Write([]byte{0})
		h.Write(raw)
		h.Write([]byte{0})
		return nil
	}
	if err := addFile("manifest.json", filepath.Join(appDir, "manifest.json")); err != nil {
		return "", err
	}
	iconPath := filepath.Join(appDir, "icon.svg")
	if _, err := os.Stat(iconPath); err == nil {
		_ = addFile("icon.svg", iconPath)
	}
	for _, sub := range []string{"frontend", "backend"} {
		subDir := filepath.Join(appDir, sub)
		if _, err := os.Stat(subDir); os.IsNotExist(err) {
			continue
		}
		var files []string
		err := filepath.WalkDir(subDir, func(p string, d fs.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			rel, rerr := filepath.Rel(appDir, p)
			if rerr != nil {
				return nil
			}
			files = append(files, filepath.ToSlash(rel))
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Strings(files)
		for _, rel := range files {
			if err := addFile(rel, filepath.Join(appDir, filepath.FromSlash(rel))); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil)[:12]), nil
}

func stageBuildSnapshot(appDir string) (string, error) {
	snapshotsDir := filepath.Join(appDir, ".meta", "snapshots")
	if err := os.MkdirAll(snapshotsDir, 0o700); err != nil {
		return "", err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	stageDir := filepath.Join(snapshotsDir, ".stage-cur-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return "", err
	}
	if err := durable.Copy(filepath.Join(appDir, "manifest.json"), filepath.Join(stageDir, "manifest.json")); err != nil {
		_ = os.RemoveAll(stageDir)
		return "", err
	}
	if _, err := os.Stat(filepath.Join(appDir, "icon.svg")); err == nil {
		if err := durable.Copy(filepath.Join(appDir, "icon.svg"), filepath.Join(stageDir, "icon.svg")); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", err
		}
	}
	for _, sub := range []string{"frontend", "backend"} {
		dstSub := filepath.Join(stageDir, sub)
		if err := os.MkdirAll(dstSub, 0o700); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", err
		}
		if err := copyAppDirFlat(filepath.Join(appDir, sub), dstSub); err != nil {
			_ = os.RemoveAll(stageDir)
			return "", err
		}
	}
	return stageDir, nil
}

func publishStagedCurrentSnapshot(appDir, stageDir string) error {
	snapshotsDir := filepath.Join(appDir, ".meta", "snapshots")
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	finalDir := filepath.Join(snapshotsDir, "current")
	backupDir := filepath.Join(snapshotsDir, ".prev-cur-"+hex.EncodeToString(rnd[:]))
	hadPrev := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return err
		}
		hadPrev = true
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if hadPrev {
			_ = os.Rename(backupDir, finalDir)
		}
		return err
	}
	if hadPrev {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func snapshotCurrentBuild(appDir string) error {
	stageDir, err := stageBuildSnapshot(appDir)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)
	return publishStagedCurrentSnapshot(appDir, stageDir)
}

func promoteCurrentSnapshotToLastGood(appDir string) error {
	snapshotsDir := filepath.Join(appDir, ".meta", "snapshots")
	curDir := filepath.Join(snapshotsDir, "current")
	if _, err := os.Stat(filepath.Join(curDir, "manifest.json")); err != nil {
		return err
	}
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	stageDir := filepath.Join(snapshotsDir, ".stage-lg-"+hex.EncodeToString(rnd[:]))
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	defer os.RemoveAll(stageDir)

	if err := copyAppDirFlat(curDir, stageDir); err != nil {
		return err
	}
	finalDir := filepath.Join(snapshotsDir, "last-good")
	backupDir := filepath.Join(snapshotsDir, ".prev-lg-"+hex.EncodeToString(rnd[:]))
	hadPrev := false
	if _, err := os.Stat(finalDir); err == nil {
		if err := os.Rename(finalDir, backupDir); err != nil {
			return err
		}
		hadPrev = true
	}
	if err := os.Rename(stageDir, finalDir); err != nil {
		if hadPrev {
			_ = os.Rename(backupDir, finalDir)
		}
		return err
	}
	if hadPrev {
		_ = os.RemoveAll(backupDir)
	}
	return nil
}

func copyAppDirFlat(srcRoot, dstRoot string) error {
	info, err := os.Stat(srcRoot)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return nil
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil || rel == "." {
			return nil
		}
		dst := filepath.Join(dstRoot, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		return durable.Copy(p, dst)
	})
}

func capabilitySummaryTokens(c apps.AppCapabilities) []string {
	var out []string
	if c.AI {
		out = append(out, "ai")
	}
	if c.Notifications {
		out = append(out, "notifications")
	}
	if c.Shell {
		out = append(out, "shell")
	}
	switch c.FS.Mode {
	case apps.FsModeFullPC:
		out = append(out, "fs:full-pc")
	case apps.FsModeFolders:
		out = append(out, "fs:folders")
	default:
		out = append(out, "fs:sandbox")
	}
	if c.Network.AllowAllHttps {
		out = append(out, "network:all")
	} else if len(c.Network.Domains) > 0 {
		out = append(out, "network:domains")
	}
	if c.Network.LocalNetwork {
		out = append(out, "network:local")
	}
	if len(c.Secrets) > 0 {
		out = append(out, "secrets")
	}
	return out
}

func pruneRecentTimes(in []time.Time, now time.Time, window time.Duration) []time.Time {
	cutoff := now.Add(-window)
	out := in[:0]
	for _, t := range in {
		if t.After(cutoff) {
			out = append(out, t)
		}
	}
	return out
}

func crashBackoffDuration(crashes int) time.Duration {
	if crashes <= 1 {
		return 2 * time.Second
	}
	d := 2 * time.Second
	for i := 1; i < crashes && d < 30*time.Second; i++ {
		d *= 2
	}
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}
