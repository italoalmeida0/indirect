package main

import (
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
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"indirect/indirect-code-daemon/internal/durable"
	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/apps"
	"indirect/indirect-code-daemon/packages/mcp"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/skills"
)

const (
	adminIPCMaxBodyBytes  = 4 << 20
	adminIPCMCPProbeLimit = 20 * time.Second
)

// adminIPCInfo exposes the live local Admin IPC server endpoint to in-process
// callers (such as turnBridge configuring HarnessAssistant sandbox env/ports
// and normal session loopback port blocks) without modifying root.go.
type adminIPCInfo struct {
	Running        bool
	Addr           string
	Port           int
	Token          string
	AssistantToken string
	Slot           string
	RootDir        string
}

var (
	adminIPCRegMu    sync.RWMutex
	adminIPCRegistry = map[string]*adminIPCServer{}
	defaultAdminIPC  *adminIPCServer
)

func adminIPCRegistryKey(rootDir string) string {
	clean := filepath.Clean(strings.TrimSpace(rootDir))
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	return strings.ToLower(clean)
}

func registerActiveAdminIPC(srv *adminIPCServer) {
	if srv == nil {
		return
	}
	key := adminIPCRegistryKey(srv.rootDir)
	adminIPCRegMu.Lock()
	adminIPCRegistry[key] = srv
	defaultAdminIPC = srv
	adminIPCRegMu.Unlock()
}

func unregisterActiveAdminIPC(srv *adminIPCServer) {
	if srv == nil {
		return
	}
	key := adminIPCRegistryKey(srv.rootDir)
	adminIPCRegMu.Lock()
	if adminIPCRegistry[key] == srv {
		delete(adminIPCRegistry, key)
	}
	if defaultAdminIPC == srv {
		defaultAdminIPC = nil
		for _, other := range adminIPCRegistry {
			defaultAdminIPC = other
			break
		}
	}
	adminIPCRegMu.Unlock()
}

func currentAdminIPCInfo(rootDir string) adminIPCInfo {
	adminIPCRegMu.RLock()
	defer adminIPCRegMu.RUnlock()
	var srv *adminIPCServer
	if strings.TrimSpace(rootDir) != "" {
		srv = adminIPCRegistry[adminIPCRegistryKey(rootDir)]
	}
	if srv == nil {
		srv = defaultAdminIPC
	}
	if srv == nil {
		return adminIPCInfo{}
	}
	return adminIPCInfo{
		Running:        true,
		Addr:           srv.addr,
		Port:           srv.port,
		Token:          srv.token,
		AssistantToken: srv.assistantToken,
		Slot:           srv.slot,
		RootDir:        srv.rootDir,
	}
}

func stopActiveAdminIPC(rootDir string) {
	adminIPCRegMu.RLock()
	var srv *adminIPCServer
	if strings.TrimSpace(rootDir) != "" {
		srv = adminIPCRegistry[adminIPCRegistryKey(rootDir)]
	}
	if srv == nil {
		srv = defaultAdminIPC
	}
	adminIPCRegMu.RUnlock()
	if srv != nil {
		srv.Close()
	}
}

// adminIPCServer serves authenticated local loopback JSON administrative APIs
// for the `indirect-code` CLI and Harness Assistant sessions.
type adminIPCServer struct {
	rootDir        string
	dataDir        string
	configDir      string
	slot           string
	ownerID        string
	token          string
	assistantToken string
	addr           string
	port           int
	startedAt      int64

	server    *wsServer
	ln        net.Listener
	httpSrv   *http.Server
	closeOnce sync.Once
}

func randomHexBytes(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// startAdminIPCServer binds 127.0.0.1:0, writes <rootDir>/admin-ipc.json
// atomically with 0600 permissions, and starts serving authenticated /v1/* routes.
func startAdminIPCServer(ws *wsServer, rootDir, dataDir, slot string) (*adminIPCServer, error) {
	if strings.TrimSpace(rootDir) == "" {
		if dataDir != "" {
			rootDir = newDiskStore(dataDir).rootDir()
		} else if ws != nil {
			rootDir = ws.rootDir()
		}
	}
	if strings.TrimSpace(dataDir) == "" {
		if ws != nil && ws.dataDir != "" {
			dataDir = ws.dataDir
		} else {
			dataDir = rootDir
		}
	}
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("admin IPC requires rootDir")
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create admin IPC rootDir: %w", err)
	}
	configDir := dataDir
	if ws != nil && ws.configDir != "" {
		configDir = ws.configDir
	}
	if strings.TrimSpace(slot) == "" {
		slot = inferSlotName(rootDir, dataDir)
	}

	token, err := randomHexBytes(32)
	if err != nil {
		return nil, fmt.Errorf("generate admin IPC token: %w", err)
	}
	assistantToken, err := randomHexBytes(32)
	if err != nil {
		return nil, fmt.Errorf("generate admin IPC assistant token: %w", err)
	}
	ownerID, err := randomHexBytes(16)
	if err != nil {
		return nil, fmt.Errorf("generate admin IPC owner id: %w", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen loopback admin IPC: %w", err)
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.Port <= 0 {
		_ = ln.Close()
		return nil, fmt.Errorf("invalid loopback listener address %v", ln.Addr())
	}

	now := time.Now().UnixMilli()
	srv := &adminIPCServer{
		rootDir:        filepath.Clean(rootDir),
		dataDir:        filepath.Clean(dataDir),
		configDir:      filepath.Clean(configDir),
		slot:           slot,
		ownerID:        ownerID,
		token:          token,
		assistantToken: assistantToken,
		addr:           fmt.Sprintf("127.0.0.1:%d", tcpAddr.Port),
		port:           tcpAddr.Port,
		startedAt:      now,
		server:         ws,
		ln:             ln,
	}
	srv.httpSrv = &http.Server{
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	procIdentity, _ := processutil.Identity(os.Getpid())
	desc := adminIPCDescriptor{
		Version:         adminIPCVersion,
		PID:             os.Getpid(),
		ProcessIdentity: procIdentity,
		OwnerID:         srv.ownerID,
		Slot:            srv.slot,
		DataDir:         srv.dataDir,
		RootDir:         srv.rootDir,
		DaemonVersion:   daemonVersion,
		Addr:            srv.addr,
		Token:           srv.token,
		StartedAt:       srv.startedAt,
	}
	rawDesc, err := json.MarshalIndent(desc, "", "  ")
	if err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("marshal admin IPC descriptor: %w", err)
	}
	rawDesc = append(rawDesc, '\n')
	descPath := filepath.Join(srv.rootDir, adminIPCFileName)
	if err := atomicWriteFile0600(descPath, rawDesc); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("write %s: %w", adminIPCFileName, err)
	}

	registerActiveAdminIPC(srv)
	go func() {
		if err := srv.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			trace("admin_ipc.serve.error", map[string]any{"err": err.Error()})
		}
	}()
	return srv, nil
}

// Close stops the HTTP server and removes <rootDir>/admin-ipc.json ONLY if the
// descriptor on disk still belongs to this exact process + OwnerID (self-fencing).
func (s *adminIPCServer) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		unregisterActiveAdminIPC(s)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if s.httpSrv != nil {
			_ = s.httpSrv.Shutdown(ctx)
		}
		if s.ln != nil {
			_ = s.ln.Close()
		}
		s.removeDescriptorIfOwned()
	})
}

func (s *adminIPCServer) removeDescriptorIfOwned() {
	descPath := filepath.Join(s.rootDir, adminIPCFileName)
	raw, err := os.ReadFile(descPath)
	if err != nil {
		return
	}
	var desc adminIPCDescriptor
	if err := json.Unmarshal(raw, &desc); err != nil {
		return
	}
	if desc.OwnerID == s.ownerID && desc.PID == os.Getpid() {
		_ = os.Remove(descPath)
	}
}

func (s *adminIPCServer) writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func atomicWriteFile0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".admin-ipc-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpPath) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		// Windows fails Rename if target exists in some cases; fallback to durable.Write.
		cleanup()
		if werr := durable.Write(path, data); werr != nil {
			return werr
		}
		_ = os.Chmod(path, 0o600)
		return nil
	}
	_ = os.Chmod(path, 0o600)
	return nil
}

func (s *adminIPCServer) writeError(w http.ResponseWriter, status int, code, msg, nextStep string) {
	s.writeJSON(w, status, adminIPCError{
		OK:       false,
		Code:     code,
		Error:    redactSecretText(msg),
		NextStep: nextStep,
	})
}

func decodeAdminJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	limited := io.LimitReader(r.Body, adminIPCMaxBodyBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if int64(len(raw)) > adminIPCMaxBodyBytes {
		return fmt.Errorf("request body exceeds maximum size")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func isLoopbackRemoteAddr(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(strings.TrimSpace(remoteAddr))
	if err != nil {
		host = strings.Trim(strings.TrimSpace(remoteAddr), "[]")
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// splitEscapedPathAfter parses path segments from r.URL.EscapedPath() after
// prefix before unescaping each segment once (preventing double-unescaping
// and encoded-slash segment splits).
func splitEscapedPathAfter(r *http.Request, prefix string) ([]string, bool) {
	ep := r.URL.EscapedPath()
	if !strings.HasPrefix(ep, prefix) {
		return nil, false
	}
	rest := strings.TrimPrefix(ep, prefix)
	if rest == "" {
		return nil, false
	}
	rawParts := strings.Split(rest, "/")
	out := make([]string, len(rawParts))
	for i, rp := range rawParts {
		u, err := url.PathUnescape(rp)
		if err != nil {
			return nil, false
		}
		out[i] = u
	}
	return out, true
}

func (s *adminIPCServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !isLoopbackRemoteAddr(r.RemoteAddr) {
		s.writeError(w, http.StatusForbidden, "forbidden", "admin IPC accepts loopback connections only", "")
		return
	}
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	const bearerPrefix = "Bearer "
	if !strings.HasPrefix(auth, bearerPrefix) {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "missing bearer token", "")
		return
	}
	gotTok := auth[len(bearerPrefix):]
	isAdmin := len(s.token) > 0 && subtle.ConstantTimeCompare([]byte(gotTok), []byte(s.token)) == 1
	isAssistant := !isAdmin && len(s.assistantToken) > 0 && subtle.ConstantTimeCompare([]byte(gotTok), []byte(s.assistantToken)) == 1
	if !isAdmin && !isAssistant {
		s.writeError(w, http.StatusUnauthorized, "unauthorized", "invalid bearer token", "")
		return
	}

	p := r.URL.Path
	switch {
	case p == "/v1/status":
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		s.handleStatus(w, r)
	case p == "/v1/paths":
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		s.handlePaths(w, r)
	case p == "/v1/doctor":
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required", "")
			return
		}
		s.handleDoctor(w, r, false)
	case p == "/v1/doctor/fix":
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		s.handleDoctor(w, r, true)
	case p == "/v1/config":
		switch r.Method {
		case http.MethodGet:
			s.handleGetConfig(w, r)
		case http.MethodPost, http.MethodPatch:
			s.handlePostConfig(w, r, isAssistant)
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required", "")
		}
	case p == "/v1/projects" || strings.HasPrefix(p, "/v1/projects/"):
		s.routeProjects(w, r)
	case p == "/v1/sessions" || strings.HasPrefix(p, "/v1/sessions/"):
		s.routeSessions(w, r)
	case p == "/v1/plugins" || strings.HasPrefix(p, "/v1/plugins/"):
		s.routePlugins(w, r, isAssistant)
	case p == "/v1/mcps" || strings.HasPrefix(p, "/v1/mcps/"):
		s.routeMCPs(w, r)
	case p == "/v1/skills" || strings.HasPrefix(p, "/v1/skills/"):
		s.routeSkills(w, r)
	case p == "/v1/apps" || strings.HasPrefix(p, "/v1/apps/"):
		s.routeApps(w, r)
	case p == "/v1/logs":
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		s.handleLogs(w, r)
	default:
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown admin IPC route %q", p), "")
	}
}

func (s *adminIPCServer) safePathsMap() map[string]string {
	return map[string]string{
		"root":        s.rootDir,
		"slot":        s.dataDir,
		"config":      filepath.Join(s.configDir, "config.json"),
		"sessions":    filepath.Join(s.dataDir, "sessions"),
		"apps":        filepath.Join(s.dataDir, "apps"),
		"skills":      filepath.Join(s.dataDir, "skills"),
		"plugins":     filepath.Join(s.rootDir, "plugins"),
		"logs":        filepath.Join(s.rootDir, "logs"),
		"backups":     filepath.Join(s.dataDir, "backups"),
		"brain":       filepath.Join(s.rootDir, "brain"),
		"dataDir":     s.dataDir,
		"slotDir":     s.dataDir,
		"slotPlugins": filepath.Join(s.dataDir, "plugins"),
		"mcpConfig":   filepath.Join(s.rootDir, "mcp_config.json"),
	}
}

func (s *adminIPCServer) activeRunningSessionIDs() map[string]bool {
	out := map[string]bool{}
	if s.server == nil || s.server.sessions == nil {
		return out
	}
	sup := s.server.sessions
	sup.mu.Lock()
	for id, ent := range sup.resident {
		if ent != nil && ent.active.Load() {
			out[id] = true
		}
	}
	sup.mu.Unlock()
	return out
}

func (s *adminIPCServer) isSessionActive(id string) bool {
	if s.server == nil || s.server.sessions == nil {
		return false
	}
	sup := s.server.sessions
	sup.mu.Lock()
	ent := sup.resident[id]
	sup.mu.Unlock()
	return ent != nil && ent.active.Load()
}

func (s *adminIPCServer) liveSkillErrorMap() map[string]string {
	entries := skillFileErrorsListing()
	out := make(map[string]string, len(entries))
	for _, fe := range entries {
		key := fe.File
		if key == "" {
			key = fe.Stem + ".js"
		}
		out[key] = fe.Error
	}
	return out
}

// ---- /v1/status & /v1/paths & /v1/logs ----

func (s *adminIPCServer) handleStatus(w http.ResponseWriter, _ *http.Request) {
	var hostID, hostName, gatewayOrigin string
	paired := false
	if s.server != nil && s.server.cfg != nil {
		if cfg := s.server.cfg.load(); cfg != nil {
			hostID = cfg.HostID
			hostName = cfg.Name
			paired = strings.TrimSpace(cfg.GatewayURL) != "" && strings.TrimSpace(cfg.HostID) != ""
			if base, err := gatewayHTTPBaseURL(cfg.GatewayURL); err == nil {
				gatewayOrigin = base
			}
		}
	}

	projCount := 0
	if s.server != nil && s.server.projects != nil {
		projCount = len(s.server.projects.snapshot())
	}
	sessCount := len(newDiskStore(s.dataDir).listSessionIDs())
	activeSess := s.activeRunningSessionIDs()

	pluginCount := 0
	if s.server != nil && s.server.plugins != nil {
		pluginCount = len(s.server.plugins.Snapshot().Plugins)
	}
	mcpCount := 0
	if s.server != nil && s.server.mcpSup != nil {
		mcpCount = len(s.server.mcpSup.Snapshot().Servers)
	}
	baseMap, enabledPlugins, disabledPlugins, _ := skillRegistry().allLoadedSnapshots()
	skillCount := len(baseMap) + len(enabledPlugins) + len(disabledPlugins)
	skillErrs := skillFileErrorsListing()

	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"online":     true,
		"mode":       "online",
		"pid":        os.Getpid(),
		"ownerId":    s.ownerID,
		"version":    daemonVersion,
		"slot":       s.slot,
		"startedAt":  s.startedAt,
		"uptimeMs":   time.Now().UnixMilli() - s.startedAt,
		"hostId":     hostID,
		"hostName":   hostName,
		"paired":     paired,
		"gatewayUrl": gatewayOrigin,
		"addr":       s.addr,
		"paths":      s.safePathsMap(),
		"counts": map[string]any{
			"projects":       projCount,
			"sessions":       sessCount,
			"activeSessions": len(activeSess),
			"plugins":        pluginCount,
			"mcps":           mcpCount,
			"skills":         skillCount,
			"skillErrors":    len(skillErrs),
		},
	})
}

func (s *adminIPCServer) handlePaths(w http.ResponseWriter, _ *http.Request) {
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"online": true,
		"slot":   s.slot,
		"paths":  s.safePathsMap(),
	})
}

func (s *adminIPCServer) handleLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	source := strings.TrimSpace(q.Get("source"))
	if source == "" {
		source = "daemon"
	}
	lines := 100
	if rawLines := strings.TrimSpace(q.Get("lines")); rawLines != "" {
		n, err := strconv.Atoi(rawLines)
		if err != nil || n <= 0 {
			s.writeError(w, http.StatusBadRequest, "invalid_argument", "lines must be a positive integer", "")
			return
		}
		if n > 2000 {
			n = 2000
		}
		lines = n
	}
	grepPat := q.Get("grep")
	outLines, logPath, err := tailRedactedLog(s.rootDir, source, lines, grepPat)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "log_error", err.Error(), "")
		return
	}
	if outLines == nil {
		outLines = []string{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"source": source,
		"path":   logPath,
		"lines":  outLines,
	})
}

// ---- /v1/doctor & /v1/doctor/fix ----

func parseQueryBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *adminIPCServer) handleDoctor(w http.ResponseWriter, r *http.Request, defaultFix bool) {
	fix := defaultFix
	dryRun := parseQueryBool(r.URL.Query().Get("dryRun")) || parseQueryBool(r.URL.Query().Get("dry_run"))
	if !defaultFix && (parseQueryBool(r.URL.Query().Get("fix"))) {
		fix = true
	}
	if r.Method == http.MethodPost {
		var body struct {
			Fix    *bool `json:"fix"`
			DryRun *bool `json:"dryRun"`
		}
		if err := decodeAdminJSONBody(r, &body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
			return
		}
		if body.Fix != nil {
			fix = *body.Fix
		}
		if body.DryRun != nil {
			dryRun = *body.DryRun
		}
	}

	var sessionLock func(id string) (func(), bool)
	if fix && !dryRun && s.server != nil {
		if s.server.cfg != nil {
			mu := s.server.cfg.writeLock()
			mu.Lock()
			defer mu.Unlock()
		}
		if s.server.sessions != nil {
			sessionLock = s.server.sessions.acquireSessionMaintenance
		}
	}

	rep := runDoctorOnDiskWithSessionLock(
		s.rootDir,
		s.dataDir,
		s.slot,
		true,
		s.liveSkillErrorMap(),
		s.activeRunningSessionIDs(),
		fix,
		dryRun,
		sessionLock,
	)
	if fix && !dryRun && s.server != nil {
		skillRegistry().reload()
		s.server.notifyChange("config")
		s.server.notifyChange("sessions")
	}
	s.writeJSON(w, http.StatusOK, rep)
}

// ---- /v1/config ----

var forbiddenAdminConfigFields = map[string]bool{
	"daemontoken":        true,
	"daemon_token":       true,
	"hostid":             true,
	"host_id":            true,
	"gatewayurl":         true,
	"gateway_url":        true,
	"apikey":             true,
	"api_key":            true,
	"token":              true,
	"plugins":            true,
	"workspace_plugins":  true,
	"trusted_workspaces": true,
	"mcp_server_overrides": true,
	"disabled_skills":    true,
}

func (s *adminIPCServer) handleGetConfig(w http.ResponseWriter, _ *http.Request) {
	var cfg *DaemonConfig
	if s.server != nil && s.server.cfg != nil {
		cfg = s.server.cfg.load()
	}
	if cfg == nil {
		loaded, err := loadDaemonConfig(s.configDir)
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "config_load_failed", err.Error(), "")
			return
		}
		cfg = loaded
	}
	cp := *cfg
	cp.Settings = normalizedHarness(cp.Settings)
	redacted := redactConfigForAdmin(&cp)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"revision": configRevision(&cp),
		"config":   redacted,
		"settings": redacted["settings"],
	})
}

func unsetSettingsKey(dst *HarnessSettings, key string) error {
	def := defaultConfig().Settings
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "model":
		dst.Model = def.Model
	case "reasoning":
		dst.Reasoning = def.Reasoning
	case "auto_compact_threshold", "autocompactthreshold":
		dst.AutoCompactThreshold = def.AutoCompactThreshold
	case "no_auto_title", "noautotitle":
		dst.NoAutoTitle = def.NoAutoTitle
	case "jail_by_default", "jailbydefault":
		dst.JailByDefault = def.JailByDefault
	case "default_access", "defaultaccess":
		dst.DefaultAccess = def.DefaultAccess
	case "sensitive_daemon_read_policy", "sensitivedaemonreadpolicy":
		dst.SensitiveDaemonReadPolicy = def.SensitiveDaemonReadPolicy
	case "shell_pipe_to_interpreter_policy", "shellpipetointerpreterpolicy":
		dst.ShellPipeToInterpreterPolicy = def.ShellPipeToInterpreterPolicy
	case "permission_rules", "permissionrules":
		dst.PermissionRules = nil
	case "tool_render", "toolrender":
		dst.ToolRender = def.ToolRender
	case "mid_turn_send", "midturnsend":
		dst.MidTurnSend = def.MidTurnSend
	case "compact_input", "compactinput":
		dst.CompactInput = def.CompactInput
	case "compact_mode", "compactmode":
		dst.CompactMode = def.CompactMode
	case "recursive_file_suggest", "recursivefilesuggest":
		dst.RecursiveFileSuggest = def.RecursiveFileSuggest
	case "respect_gitignore", "respectgitignore":
		dst.RespectGitignore = def.RespectGitignore
	case "insecure":
		dst.Insecure = def.Insecure
	case "http_proxy", "httpproxy":
		dst.HTTPProxy = def.HTTPProxy
	default:
		return fmt.Errorf("unknown or non-unsettable setting key %q", key)
	}
	return nil
}

func hasNonASCIIByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return true
		}
	}
	return false
}

func permissionRulesEqual(a, b []tools.PermissionRule) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func trustedWorkspacesEqual(a, b map[string]WorkspaceTrustEntry) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	return reflect.DeepEqual(a, b)
}

func isAssistantForbiddenConfigKey(key string) bool {
	k := strings.ToLower(strings.TrimSpace(key))
	k = strings.TrimPrefix(k, "settings.")
	switch k {
	case "permission_rules", "permissionrules",
		"default_access", "defaultaccess",
		"jail_by_default", "jailbydefault",
		"sensitive_daemon_read_policy", "sensitivedaemonreadpolicy",
		"shell_pipe_to_interpreter_policy", "shellpipetointerpreterpolicy",
		"trusted_workspaces", "trustedworkspaces":
		return true
	}
	return false
}

func (s *adminIPCServer) handlePostConfig(w http.ResponseWriter, r *http.Request, isAssistant bool) {
	if s.server == nil || s.server.cfg == nil {
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "daemon config unavailable", "")
		return
	}
	var raw map[string]any
	if err := decodeAdminJSONBody(r, &raw); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
		return
	}
	if len(raw) == 0 {
		s.writeError(w, http.StatusBadRequest, "empty_patch", "settings patch is required", "")
		return
	}

	var expectedRev *string
	if er, ok := raw["expectedRevision"].(string); ok {
		expectedRev = &er
	}
	var unsetKeys []string
	if u, ok := raw["unset"]; ok {
		unsetKeys = parseStringSlice(u)
	}
	var patch map[string]any
	if sub, ok := raw["settings"].(map[string]any); ok {
		patch = sub
	} else if sub, ok := raw["patch"].(map[string]any); ok {
		patch = sub
	} else {
		patch = make(map[string]any, len(raw))
		for k, v := range raw {
			if k == "expectedRevision" || k == "unset" || k == "auto_update" || k == "autoUpdate" || k == "name" {
				continue
			}
			patch[k] = v
		}
	}

	for k := range raw {
		if hasNonASCIIByte(k) {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", fmt.Sprintf("setting key %q must be ASCII", k), "")
			return
		}
	}
	for k := range patch {
		if hasNonASCIIByte(k) {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", fmt.Sprintf("setting key %q must be ASCII", k), "")
			return
		}
	}
	for _, k := range unsetKeys {
		if hasNonASCIIByte(k) {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", fmt.Sprintf("setting key %q must be ASCII", k), "")
			return
		}
	}

	if isAssistant {
		const assistantNext = "Ask the user to change security/permission settings directly in Host Settings."
		for k := range raw {
			if isAssistantForbiddenConfigKey(k) {
				s.writeError(w, http.StatusForbidden, "forbidden_for_assistant", fmt.Sprintf("setting %q cannot be modified by the Harness Assistant", k), assistantNext)
				return
			}
		}
		for k := range patch {
			if isAssistantForbiddenConfigKey(k) {
				s.writeError(w, http.StatusForbidden, "forbidden_for_assistant", fmt.Sprintf("setting %q cannot be modified by the Harness Assistant", k), assistantNext)
				return
			}
		}
		for _, k := range unsetKeys {
			if isAssistantForbiddenConfigKey(k) {
				s.writeError(w, http.StatusForbidden, "forbidden_for_assistant", fmt.Sprintf("setting %q cannot be modified by the Harness Assistant", k), assistantNext)
				return
			}
		}
	}

	for k := range raw {
		lk := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(k)), "settings.")
		if forbiddenAdminConfigFields[lk] {
			s.writeError(w, http.StatusBadRequest, "forbidden_field", fmt.Sprintf("field %q cannot be modified via admin IPC", k), "")
			return
		}
	}
	for k := range patch {
		lk := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(k)), "settings.")
		if forbiddenAdminConfigFields[lk] {
			s.writeError(w, http.StatusBadRequest, "forbidden_field", fmt.Sprintf("field %q cannot be modified via admin IPC", k), "")
			return
		}
	}
	for _, k := range unsetKeys {
		lk := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(k)), "settings.")
		if forbiddenAdminConfigFields[lk] {
			s.writeError(w, http.StatusBadRequest, "forbidden_field", fmt.Sprintf("field %q cannot be modified via admin IPC", k), "")
			return
		}
	}

	mu := s.server.cfg.writeLock()
	mu.Lock()
	unlocked := false
	defer func() {
		if !unlocked {
			mu.Unlock()
		}
	}()

	cur := s.server.cfg.load()
	if cur == nil {
		s.writeError(w, http.StatusInternalServerError, "no_config", "daemon config is not loaded", "")
		return
	}
	if expectedRev != nil && *expectedRev != configRevision(cur) {
		s.writeError(w, http.StatusConflict, "revision_conflict", "configuration changed; reload before saving", "")
		return
	}

	next := *cur
	// Deep-copy slice so validation errors never alias cur.Settings.
	if len(cur.Settings.PermissionRules) > 0 {
		next.Settings.PermissionRules = append([]tools.PermissionRule(nil), cur.Settings.PermissionRules...)
	}
	for _, k := range unsetKeys {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "auto_update", "autoupdate":
			next.AutoUpdate = nil
		case "name":
			next.Name = ""
		default:
			if err := unsetSettingsKey(&next.Settings, strings.TrimPrefix(lk, "settings.")); err != nil {
				s.writeError(w, http.StatusBadRequest, "invalid_setting", err.Error(), "")
				return
			}
		}
	}
	if rawName, exists := raw["name"]; exists {
		if rawName == nil {
			next.Name = ""
		} else if nameVal, ok := rawName.(string); ok {
			next.Name = strings.TrimSpace(nameVal)
		} else {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", "name must be a string or null", "")
			return
		}
	}
	if rawAU, exists := raw["auto_update"]; exists {
		if rawAU == nil {
			next.AutoUpdate = nil
		} else if au, ok := rawAU.(bool); ok {
			v := au
			next.AutoUpdate = &v
		} else {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", "auto_update must be a boolean or null", "")
			return
		}
	} else if rawAU, exists := raw["autoUpdate"]; exists {
		if rawAU == nil {
			next.AutoUpdate = nil
		} else if au, ok := rawAU.(bool); ok {
			v := au
			next.AutoUpdate = &v
		} else {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", "autoUpdate must be a boolean or null", "")
			return
		}
	}
	if len(patch) > 0 {
		if err := applySettingsMap(&next.Settings, patch); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_setting", "invalid settings patch: "+err.Error(), "")
			return
		}
	}
	if err := validateEditableConfig(&next); err != nil {
		s.writeError(w, http.StatusBadRequest, "validation_failed", err.Error(), "")
		return
	}
	next.Settings = normalizedHarness(next.Settings)
	if isAssistant {
		curNorm := normalizedHarness(cur.Settings)
		if next.Settings.SensitiveDaemonReadPolicy != curNorm.SensitiveDaemonReadPolicy ||
			next.Settings.ShellPipeToInterpreterPolicy != curNorm.ShellPipeToInterpreterPolicy ||
			next.Settings.DefaultAccess != curNorm.DefaultAccess ||
			next.Settings.JailByDefault != curNorm.JailByDefault ||
			!permissionRulesEqual(next.Settings.PermissionRules, curNorm.PermissionRules) ||
			!trustedWorkspacesEqual(next.TrustedWorkspaces, cur.TrustedWorkspaces) {
			s.writeError(w, http.StatusForbidden, "forbidden_for_assistant", "security/permission settings cannot be modified by the Harness Assistant", "Ask the user to change security/permission settings directly in Host Settings.")
			return
		}
	}
	if err := saveDaemonConfig(s.configDir, &next); err != nil {
		s.writeError(w, http.StatusInternalServerError, "save_failed", err.Error(), "")
		return
	}
	s.server.cfg.store(&next)
	unlocked = true
	mu.Unlock()
	s.server.notifyChange("config")
	if s.server.sessions != nil {
		s.server.sessions.notifyResidentsConfigPolicyChanged()
	}

	redacted := redactConfigForAdmin(&next)
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"revision": configRevision(&next),
		"config":   redacted,
		"settings": redacted["settings"],
	})
}

// ---- /v1/projects ----

func (s *adminIPCServer) routeProjects(w http.ResponseWriter, r *http.Request) {
	if s.server == nil || s.server.projects == nil {
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "projects actor unavailable", "")
		return
	}
	p := r.URL.Path
	if p == "/v1/projects" {
		switch r.Method {
		case http.MethodGet:
			list := s.server.projects.snapshot()
			if list == nil {
				list = []ProjectEntry{}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "projects": list})
		case http.MethodPost:
			var body struct {
				Path string `json:"path"`
				Name string `json:"name"`
			}
			if err := decodeAdminJSONBody(r, &body); err != nil {
				s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
				return
			}
			if strings.TrimSpace(body.Path) == "" {
				s.writeError(w, http.StatusBadRequest, "invalid_argument", "path is required", "")
				return
			}
			reply := make(chan any, 1)
			select {
			case s.server.projects.inbox <- Envelope{Payload: projCreateMsg{Path: body.Path, Name: body.Name, Reply: reply}}:
			case <-time.After(replyTimeout):
				s.writeError(w, http.StatusServiceUnavailable, "busy", "projects actor busy", "")
				return
			}
			select {
			case res := <-reply:
				if err, ok := res.(error); ok && err != nil {
					s.writeError(w, http.StatusBadRequest, "project_create_failed", err.Error(), "")
					return
				}
				if m, ok := res.(map[string]any); ok {
					if typ, _ := m["type"].(string); typ == "error" {
						msg, _ := m["message"].(string)
						if strings.TrimSpace(msg) == "" {
							msg = "failed to create project"
						}
						s.writeError(w, http.StatusBadRequest, "project_create_failed", msg, "")
						return
					}
					if proj, exists := m["project"]; exists && proj != nil {
						s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": proj})
						return
					}
				}
				s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "project": res})
			case <-time.After(replyTimeout):
				s.writeError(w, http.StatusGatewayTimeout, "timeout", "project create timed out", "")
			}
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required", "")
		}
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/projects/")
	if !ok || len(parts) != 1 || strings.TrimSpace(parts[0]) == "" || strings.Contains(parts[0], "/") {
		s.writeError(w, http.StatusBadRequest, "invalid_id", "invalid project id", "")
		return
	}
	id := parts[0]
	if r.Method != http.MethodDelete {
		s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "DELETE required", "")
		return
	}
	reply := make(chan any, 1)
	select {
	case s.server.projects.inbox <- Envelope{Payload: projDeleteMsg{ProjectID: id, Reply: reply}}:
	case <-time.After(replyTimeout):
		s.writeError(w, http.StatusServiceUnavailable, "busy", "projects actor busy", "")
		return
	}
	select {
	case res := <-reply:
		if err, ok := res.(error); ok && err != nil {
			s.writeError(w, http.StatusBadRequest, "project_delete_failed", err.Error(), "")
			return
		}
		if m, ok := res.(map[string]any); ok {
			if typ, _ := m["type"].(string); typ == "error" {
				msg, _ := m["message"].(string)
				if strings.TrimSpace(msg) == "" {
					msg = "failed to delete project"
				}
				status := http.StatusBadRequest
				code := "project_delete_failed"
				lowMsg := strings.ToLower(msg)
				if strings.Contains(lowMsg, "cannot be deleted") || strings.Contains(lowMsg, "protected") || strings.EqualFold(id, "home") {
					status = http.StatusForbidden
					code = "project_protected"
				}
				s.writeError(w, status, code, msg, "")
				return
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id, "deleted": true})
	case <-time.After(replyTimeout):
		s.writeError(w, http.StatusGatewayTimeout, "timeout", "project delete timed out", "")
	}
}

// ---- /v1/sessions ----

func (s *adminIPCServer) routeSessions(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if p == "/v1/sessions" {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		q := r.URL.Query()
		statusFilter := strings.ToLower(strings.TrimSpace(q.Get("status")))
		includeAll := parseQueryBool(q.Get("all"))
		limit := 0
		if rawLimit := strings.TrimSpace(q.Get("limit")); rawLimit != "" {
			n, err := strconv.Atoi(rawLimit)
			if err != nil || n < 0 {
				s.writeError(w, http.StatusBadRequest, "invalid_argument", "limit must be a non-negative integer", "")
				return
			}
			limit = n
		}

		st := newDiskStore(s.dataDir)
		var summaries []SessionSummary
		if includeAll {
			for _, id := range st.listSessionIDs() {
				meta, merr := st.readMeta(id)
				if merr != nil || meta.ID == "" || meta.ID != id {
					continue
				}
				summaries = append(summaries, summaryFromMeta(meta))
			}
			sort.Slice(summaries, func(i, j int) bool { return summaries[i].UpdatedAt > summaries[j].UpdatedAt })
		} else {
			summaries = listSessionSummaries(s.dataDir)
		}

		activeMap := s.activeRunningSessionIDs()
		items := make([]map[string]any, 0, len(summaries))
		for _, sm := range summaries {
			if statusFilter != "" && strings.ToLower(sm.Status) != statusFilter {
				continue
			}
			row := sessionListItem(sm)
			row["active"] = activeMap[sm.ID]
			if _, walErr := os.Stat(st.walPath(sm.ID)); walErr == nil {
				row["walExists"] = true
			}
			items = append(items, row)
		}
		total := len(items)
		if limit > 0 && len(items) > limit {
			items = items[:limit]
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"mode":     "online",
			"total":    total,
			"sessions": items,
		})
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/sessions/")
	if !ok || len(parts) == 0 || !validSessionID(parts[0]) {
		rawID := ""
		if len(parts) > 0 {
			rawID = parts[0]
		}
		s.writeError(w, http.StatusBadRequest, "invalid_id", fmt.Sprintf("invalid session id %q", rawID), "")
		return
	}
	id := parts[0]

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			limit := 20
			if rawLimit := strings.TrimSpace(r.URL.Query().Get("limit")); rawLimit != "" {
				n, err := strconv.Atoi(rawLimit)
				if err != nil || n < 0 {
					s.writeError(w, http.StatusBadRequest, "invalid_argument", "limit must be a non-negative integer", "")
					return
				}
				limit = n
			}
			st := newDiskStore(s.dataDir)
			meta, merr := st.readMeta(id)
			if merr != nil || meta.ID == "" {
				s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("session %q not found", id), "")
				return
			}
			active := s.isSessionActive(id)
			row := sessionListItem(summaryFromMeta(meta))
			row["active"] = active

			safeMsgs := []cliSafeMessage{}
			totalMsgs := 0
			start := 0
			title, cwd, status, model, sessMode, sessKind := meta.Title, resolvePath(meta.CWD), meta.Status, meta.Model, meta.Options.Mode, meta.SessionKind
			if rec, _, lerr := loadSessionBestEffort(st, id); lerr == nil && rec != nil {
				safeMsgs, totalMsgs, start = sliceSafeMessagesForCLI(rec.Messages, limit, 2000)
				if rec.Title != "" {
					title = rec.Title
				}
				if rec.CWD != "" {
					cwd = rec.CWD
				}
				if rec.Status != "" {
					status = rec.Status
				}
				if rec.Model != "" {
					model = rec.Model
				}
				if rec.Options.Mode != "" {
					sessMode = rec.Options.Mode
				}
				if rec.SessionKind != "" {
					sessKind = rec.SessionKind
				}
			}

			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"mode":         "online",
				"id":           id,
				"active":       active,
				"title":        title,
				"cwd":          cwd,
				"status":       status,
				"model":        model,
				"sessionMode":  sessMode,
				"sessionKind":  sessKind,
				"totalMsgs":    totalMsgs,
				"shownFromIdx": start,
				"messages":     safeMsgs,
				"session":      row,
			})
		case http.MethodDelete:
			if s.server == nil || s.server.admin == nil {
				s.writeError(w, http.StatusServiceUnavailable, "unavailable", "session admin unavailable", "")
				return
			}
			if err := s.server.admin.purgeSession(id); err != nil {
				s.writeError(w, http.StatusInternalServerError, "delete_failed", err.Error(), "")
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"sessionId": id,
				"deleted":   true,
			})
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or DELETE required", "")
		}
		return
	}

	if len(parts) != 2 {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown session route %q", p), "")
		return
	}
	action := parts[1]
	switch action {
	case "inspect":
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		rep := inspectSessionOnDisk(s.rootDir, s.dataDir, id, s.isSessionActive(id))
		if !rep.Exists {
			s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("session %q not found", id), "")
			return
		}
		s.writeJSON(w, http.StatusOK, rep)

	case "backup":
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		backupDir, berr := backupSessionOnDisk(s.dataDir, id)
		if berr != nil {
			s.writeError(w, http.StatusBadRequest, "backup_failed", berr.Error(), "")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"sessionId": id,
			"backupDir": backupDir,
		})

	case "repair":
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		var req sessionRepairRequest
		if err := decodeAdminJSONBody(r, &req); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
			return
		}
		var active bool
		if !req.DryRun && s.server != nil && s.server.sessions != nil {
			var release func()
			release, active = s.server.sessions.acquireSessionMaintenance(id)
			if release != nil {
				defer release()
			}
		} else {
			active = s.isSessionActive(id)
		}
		if active {
			res := repairSessionOnDisk(s.rootDir, s.dataDir, id, true, req)
			if res.Code == "" {
				res.Code = "session_active"
			}
			s.writeJSON(w, http.StatusConflict, res)
			return
		}
		res := repairSessionOnDisk(s.rootDir, s.dataDir, id, false, req)
		if res.Changed && !req.DryRun && s.server != nil {
			s.server.notifyChange("sessions")
		}
		status := http.StatusOK
		if !res.OK && res.Error != "" {
			if res.Code == "" {
				res.Code = "repair_failed"
			}
			status = http.StatusBadRequest
			if res.Code == "session_active" {
				status = http.StatusConflict
			} else if res.Code == "session_not_found" {
				status = http.StatusNotFound
			}
		}
		s.writeJSON(w, status, res)

	default:
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown session action %q", action), "")
	}
}

// ---- /v1/plugins ----

func (s *adminIPCServer) findResolvedPluginByID(id string) *resolvedPlugin {
	if s.server == nil || s.server.plugins == nil || strings.TrimSpace(id) == "" {
		return nil
	}
	snap := s.server.plugins.Snapshot()
	if rp := snap.ByKey[id]; rp != nil {
		return rp
	}
	for _, rp := range snap.Plugins {
		if rp == nil || rp.Plugin == nil {
			continue
		}
		if rp.ID == id || rp.Plugin.Dir == id || rp.Plugin.EffectiveName() == id {
			return rp
		}
	}
	return nil
}

func (s *adminIPCServer) routePlugins(w http.ResponseWriter, r *http.Request, isAssistant bool) {
	if s.server == nil || s.server.plugins == nil {
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "plugins subsystem unavailable", "")
		return
	}
	hostID := s.server.hostID()
	p := r.URL.Path

	if p == "/v1/plugins" {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		snap := s.server.plugins.Snapshot()
		items := make([]map[string]any, 0, len(snap.Plugins))
		for _, rp := range snap.Plugins {
			if rp == nil || rp.Plugin == nil {
				continue
			}
			items = append(items, rp.toWirePluginRecord(hostID))
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "plugins": items})
		return
	}

	if p == "/v1/plugins/reload" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		var body struct {
			WorkspacePath string `json:"workspacePath"`
		}
		_ = decodeAdminJSONBody(r, &body)
		if _, err := s.server.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: strings.TrimSpace(body.WorkspacePath), Notify: true}, replyTimeout); err != nil {
			s.writeError(w, http.StatusInternalServerError, "reload_failed", err.Error(), "")
			return
		}
		s.server.notifyChange("plugins")
		s.server.notifyChange("config")
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reloaded": true})
		return
	}

	if p == "/v1/plugins/install" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		s.handlePluginInstall(w, r, isAssistant)
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/plugins/")
	if !ok || len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		s.writeError(w, http.StatusBadRequest, "invalid_id", "invalid plugin id", "")
		return
	}
	id := parts[0]
	rp := s.findResolvedPluginByID(id)
	if rp == nil {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("plugin %q not found", id), "")
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			snap := s.server.plugins.Snapshot()
			configured := rp.ConfiguredVars
			if configured == nil {
				configured = map[string]bool{}
			}
			if s.server.mcpSup != nil {
				for k, v := range s.server.mcpSup.ConfiguredKeys(rp.SecretScope) {
					configured[k] = v
				}
			}
			vars := []map[string]any{}
			seenVars := map[string]bool{}
			for _, ds := range snap.DesiredServers {
				if ds.Scope != "plugin" || ds.PluginDir != rp.Plugin.Dir || ds.PluginScope != rp.Plugin.Scope || ds.WorkspaceKey != rp.WorkspaceKey {
					continue
				}
				for _, v := range ds.Config.Variables {
					if seenVars[v.Name] {
						continue
					}
					seenVars[v.Name] = true
					vars = append(vars, map[string]any{
						"name":        v.Name,
						"title":       v.Title,
						"description": v.Description,
						"secret":      v.IsSecret(),
						"configured":  configured[v.Name],
					})
				}
			}
			findings := rp.Plugin.Findings
			if findings == nil {
				findings = []plugins.ValidationFinding{}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"plugin":    rp.toWirePluginRecord(hostID),
				"findings":  findings,
				"variables": vars,
			})
		case http.MethodDelete:
			if rp.Plugin.IsBuiltin || rp.Plugin.Scope == plugins.ScopeBuiltin {
				s.writeError(w, http.StatusBadRequest, "forbidden", "built-in plugins cannot be uninstalled", "")
				return
			}
			if rp.Plugin.Scope == plugins.ScopeWorkspace {
				s.writeError(w, http.StatusBadRequest, "forbidden", "workspace plugins live in .indirect/plugins/ and cannot be uninstalled from the daemon", "")
				return
			}
			dir := rp.Plugin.Dir
			if !plugins.IsValidInstallDir(dir) {
				s.writeError(w, http.StatusBadRequest, "invalid_dir", fmt.Sprintf("invalid plugin directory %q", dir), "")
				return
			}
			purgeData := parseQueryBool(r.URL.Query().Get("purgeData"))
			if s.server.mcpSup != nil {
				s.server.mcpSup.StopPluginServers(rp.Plugin.Scope, rp.WorkspaceKey, dir)
			}
			targetDir := filepath.Join(s.rootDir, "plugins", dir)
			if st, serr := os.Lstat(targetDir); serr == nil {
				if st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
					if rerr := os.Remove(targetDir); rerr != nil {
						s.writeError(w, http.StatusInternalServerError, "uninstall_failed", rerr.Error(), "")
						return
					}
				} else if rerr := plugins.RemoveDirWithRetry(targetDir); rerr != nil {
					s.writeError(w, http.StatusInternalServerError, "uninstall_failed", rerr.Error(), "")
					return
				}
			}
			if purgeData {
				_ = plugins.RemoveDirWithRetry(filepath.Join(s.rootDir, "plugin_data", dir))
			}
			if s.server.mcpSup != nil {
				_ = s.server.mcpSup.DeletePluginCredentials(rp.SecretScope, rp.Plugin.Scope, rp.WorkspaceKey, dir)
			}
			if _, serr := s.server.sendPluginsCall(pluginsDeleteStateMsg{
				Dir:           dir,
				PluginName:    rp.Plugin.EffectiveName(),
				Scope:         rp.Plugin.Scope,
				WorkspacePath: rp.WorkspacePath,
			}, replyTimeout); serr != nil {
				s.writeError(w, http.StatusInternalServerError, "state_failed", serr.Error(), "")
				return
			}
			s.server.notifyChange("plugins")
			s.server.notifyChange("config")
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":          true,
				"id":          rp.ID,
				"dir":         dir,
				"uninstalled": true,
			})
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or DELETE required", "")
		}
		return
	}

	if len(parts) != 2 || r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
		return
	}
	switch parts[1] {
	case "enable", "disable":
		enabled := parts[1] == "enable"
		if _, err := s.server.sendPluginsCall(pluginsSetEnabledMsg{
			Dir:           rp.Plugin.Dir,
			Scope:         rp.Plugin.Scope,
			WorkspacePath: rp.WorkspacePath,
			Enabled:       enabled,
		}, replyTimeout); err != nil {
			s.writeError(w, http.StatusBadRequest, "toggle_failed", err.Error(), "")
			return
		}
		s.server.notifyChange("plugins")
		s.server.notifyChange("config")
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":      true,
			"id":      rp.ID,
			"dir":     rp.Plugin.Dir,
			"enabled": enabled,
		})

	case "vars":
		if s.server.mcpSup == nil {
			s.writeError(w, http.StatusServiceUnavailable, "unavailable", "MCP secret store unavailable", "")
			return
		}
		var body struct {
			Variables   map[string]any `json:"variables"`
			EnableAfter bool           `json:"enableAfter"`
		}
		if err := decodeAdminJSONBody(r, &body); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
			return
		}
		setVals := map[string]string{}
		var setKeys []string
		var unsetKeys []string
		for k, v := range body.Variables {
			name := strings.TrimSpace(k)
			if name == "" {
				continue
			}
			if v == nil {
				unsetKeys = append(unsetKeys, name)
				continue
			}
			sv, ok := v.(string)
			if !ok || sv == "" {
				unsetKeys = append(unsetKeys, name)
				continue
			}
			setVals[name] = sv
			setKeys = append(setKeys, name)
		}
		sort.Strings(setKeys)
		sort.Strings(unsetKeys)
		if err := s.server.mcpSup.SetSecrets(rp.SecretScope, setVals, unsetKeys); err != nil {
			s.writeError(w, http.StatusInternalServerError, "vars_failed", err.Error(), "")
			return
		}
		_, _ = s.server.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: rp.WorkspacePath, Notify: true}, replyTimeout)
		if body.EnableAfter {
			_, _ = s.server.sendPluginsCall(pluginsSetEnabledMsg{
				Dir:           rp.Plugin.Dir,
				Scope:         rp.Plugin.Scope,
				WorkspacePath: rp.WorkspacePath,
				Enabled:       true,
			}, replyTimeout)
		}
		s.server.mcpSup.RefreshPluginServers(rp.Plugin.Scope, rp.WorkspaceKey, rp.Plugin.Dir)
		s.server.notifyChange("plugins")
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":        true,
			"id":        rp.ID,
			"dir":       rp.Plugin.Dir,
			"setKeys":   setKeys,
			"unsetKeys": unsetKeys,
		})

	default:
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown plugin action %q", parts[1]), "")
	}
}

func pluginHasHooksOrStdioMCP(pl *plugins.Plugin) bool {
	if pl == nil {
		return false
	}
	if pl.Hooks != nil && (pl.Hooks.HandlerCount > 0 || pl.Hooks.Groups > 0) {
		return true
	}
	if pl.MCPConfig != nil {
		for _, srv := range pl.MCPConfig.MCPServers {
			if srv.Transport() == "stdio" || strings.TrimSpace(srv.Command) != "" {
				return true
			}
		}
	}
	return false
}

func (s *adminIPCServer) handlePluginInstall(w http.ResponseWriter, r *http.Request, isAssistant bool) {
	var body struct {
		SourceType    string `json:"sourceType"`
		Source        string `json:"source"`
		Scope         string `json:"scope"`
		WorkspacePath string `json:"workspacePath"`
		Mode          string `json:"mode"`
		Ref           string `json:"ref"`
		Subpath       string `json:"subpath"`
		Dir           string `json:"dir"`
		DryRun        bool   `json:"dryRun"`
		Overwrite     bool   `json:"overwrite"`
	}
	if err := decodeAdminJSONBody(r, &body); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
		return
	}
	source := strings.TrimSpace(body.Source)
	if source == "" {
		s.writeError(w, http.StatusBadRequest, "invalid_argument", "source is required", "")
		return
	}
	sourceType := strings.TrimSpace(strings.ToLower(body.SourceType))
	if sourceType == "" {
		if strings.HasPrefix(source, "http://") || strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "git@") || strings.HasSuffix(strings.ToLower(source), ".git") {
			sourceType = "git"
		} else if strings.HasSuffix(strings.ToLower(source), ".zip") || strings.HasSuffix(strings.ToLower(source), ".tar.gz") || strings.HasSuffix(strings.ToLower(source), ".tgz") {
			sourceType = "archive"
		} else {
			sourceType = "local"
		}
	}
	scope := normalizePluginScope(body.Scope)
	if scope == plugins.ScopeBuiltin {
		s.writeError(w, http.StatusBadRequest, "forbidden", "cannot install plugins into builtin scope", "")
		return
	}

	var pluginsDir, canonWS string
	if scope == plugins.ScopeWorkspace {
		wsPath := strings.TrimSpace(body.WorkspacePath)
		if wsPath == "" {
			s.writeError(w, http.StatusBadRequest, "invalid_argument", "workspacePath is required for workspace scope", "")
			return
		}
		var err error
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", fmt.Sprintf("invalid workspacePath: %v", err), "")
			return
		}
		if broad, reason := isBroadTrustRoot(canonWS, s.rootDir, s.dataDir); broad {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", "cannot install workspace plugin into broad/protected directory: "+reason, "")
			return
		}
		pluginsDir, err = ensureConfinedWorkspaceSubpath(canonWS, true, ".indirect", "plugins")
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", err.Error(), "")
			return
		}
	} else {
		pluginsDir = filepath.Join(s.rootDir, "plugins")
	}

	opts := plugins.InstallOptions{
		PluginsDir: pluginsDir,
		Dir:        strings.TrimSpace(body.Dir),
		Mode:       strings.TrimSpace(strings.ToLower(body.Mode)),
		Ref:        strings.TrimSpace(body.Ref),
		Subpath:    strings.TrimSpace(body.Subpath),
		Scope:      scope,
		DryRun:     body.DryRun,
		Overwrite:  body.Overwrite,
	}
	if body.Overwrite && !body.DryRun && s.server.mcpSup != nil {
		wsKey := ""
		if canonWS != "" {
			wsKey = workspaceKey(canonWS)
		}
		opts.BeforeCommit = func(targetDir string) {
			if targetDir != "" {
				s.server.mcpSup.StopPluginServers(scope, wsKey, targetDir)
			}
		}
	}

	var (
		res *plugins.InstallResult
		err error
	)
	switch sourceType {
	case "local":
		ctx, cancel := context.WithTimeout(r.Context(), pluginInstallLocalTimeout)
		defer cancel()
		res, err = plugins.InstallLocal(ctx, resolvePath(source), opts)
	case "git":
		ctx, cancel := context.WithTimeout(r.Context(), pluginInstallGitTimeout)
		defer cancel()
		res, err = plugins.InstallGit(ctx, source, opts)
	case "archive":
		ctx, cancel := context.WithTimeout(r.Context(), pluginInstallLocalTimeout)
		defer cancel()
		res, err = plugins.InstallArchive(ctx, resolvePath(source), opts)
	default:
		s.writeError(w, http.StatusBadRequest, "invalid_argument", fmt.Sprintf("unsupported sourceType %q", sourceType), "")
		return
	}
	findings := []plugins.ValidationFinding{}
	if res != nil && res.Findings != nil {
		findings = res.Findings
	}
	if err != nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":       false,
			"code":     "install_failed",
			"error":    redactSecretText(err.Error()),
			"findings": findings,
		})
		return
	}
	if body.DryRun {
		out := map[string]any{
			"ok":       true,
			"dryRun":   true,
			"dir":      res.Dir,
			"findings": findings,
		}
		if res.Plugin != nil {
			out["plugin"] = previewPluginPayload(res.Plugin, s.server.hostID(), scope, canonWS)
		}
		s.writeJSON(w, http.StatusOK, out)
		return
	}

	en := true
	nextStep := ""
	if isAssistant && pluginHasHooksOrStdioMCP(res.Plugin) {
		en = false
		nextStep = "Plugin installed disabled for safety because it defines hooks or stdio MCP servers. Ask the user to review and enable it in Addons."
	}
	now := time.Now().UnixMilli()
	digest := ""
	if res.Plugin != nil {
		digest = res.Plugin.Digest
	}
	state := PluginState{
		Enabled:        &en,
		Source:         sourceType,
		SourceRef:      redactSecretText(source),
		Mode:           opts.Mode,
		InstalledAt:    now,
		UpdatedAt:      now,
		ApprovedDigest: digest,
	}
	if _, err := s.server.sendPluginsCall(pluginsRecordInstallMsg{
		Dir:           res.Dir,
		Scope:         scope,
		WorkspacePath: canonWS,
		State:         state,
	}, replyTimeout); err != nil {
		s.writeError(w, http.StatusInternalServerError, "state_failed", err.Error(), "")
		return
	}
	s.server.notifyChange("plugins")
	s.server.notifyChange("config")

	out := map[string]any{
		"ok":       true,
		"dir":      res.Dir,
		"enabled":  en,
		"findings": findings,
	}
	if nextStep != "" {
		out["nextStep"] = nextStep
	}
	if rp := s.server.lookupResolvedPlugin(scope, canonWS, res.Dir); rp != nil {
		out["plugin"] = rp.toWirePluginRecord(s.server.hostID())
	}
	s.writeJSON(w, http.StatusOK, out)
}

// ---- /v1/mcps ----

func (s *adminIPCServer) redactedMCPDetail(srv *mcpServerSnapshot) map[string]any {
	cfg := srv.Spec.Config
	configured := map[string]bool{}
	if s.server != nil && s.server.mcpSup != nil {
		configured = s.server.mcpSup.ConfiguredKeys(srv.Spec.SecretScope)
	}
	secretVarNames := map[string]bool{}
	varSpecs := make([]map[string]any, 0, len(cfg.Variables))
	for _, v := range cfg.Variables {
		if v.IsSecret() {
			secretVarNames[v.Name] = true
		}
		varSpecs = append(varSpecs, map[string]any{
			"name":        v.Name,
			"title":       v.Title,
			"description": v.Description,
			"configured":  configured[v.Name],
			"secret":      v.IsSecret(),
		})
	}
	toolsList := make([]map[string]any, 0, len(srv.Tools))
	for _, rt := range srv.Tools {
		toolsList = append(toolsList, map[string]any{
			"name":        rt.Tool.Name,
			"description": rt.Tool.Description,
			"enabled":     rt.Enabled,
			"eager":       rt.Eager,
			"background":  rt.Background,
		})
	}
	transport := cfg.Transport()
	if transport == "" {
		transport = "stdio"
	}
	detail := map[string]any{
		"id":              srv.Spec.ID,
		"name":            srv.Spec.Name,
		"transport":       transport,
		"scope":           srv.Spec.Scope,
		"enabled":         srv.Spec.Enabled,
		"disabled":        cfg.Disabled,
		"status":          srv.Status,
		"authStatus":      srv.AuthStatus,
		"allowLoopback":   cfg.AllowLoopback,
		"allowPrivateLAN": cfg.AllowPrivateLAN,
		"tools":           toolsList,
		"variables":       varSpecs,
	}
	if cfg.Command != "" {
		detail["command"] = cfg.Command
	}
	if len(cfg.Args) > 0 {
		redArgs := make([]string, len(cfg.Args))
		for i, a := range cfg.Args {
			redArgs[i] = redactSecretText(a)
		}
		detail["args"] = redArgs
	}
	if cfg.Cwd != "" {
		detail["cwd"] = cfg.Cwd
	}
	if len(cfg.Env) > 0 {
		detail["env"] = sanitizeConfigKV(cfg.Env, secretVarNames, configured)
	}
	if u := cfg.EffectiveURL(); u != "" {
		detail["url"] = redactSecretText(u)
	}
	if len(cfg.Headers) > 0 {
		detail["headers"] = sanitizeConfigKV(cfg.Headers, secretVarNames, configured)
	}
	if srv.LastError != "" {
		detail["lastError"] = redactSecretText(srv.LastError)
	}
	if srv.Spec.PluginDir != "" {
		detail["pluginDir"] = srv.Spec.PluginDir
	}
	if srv.Spec.WorkspacePath != "" {
		detail["workspacePath"] = srv.Spec.WorkspacePath
	}
	return detail
}

func (s *adminIPCServer) routeMCPs(w http.ResponseWriter, r *http.Request) {
	if s.server == nil || s.server.mcpSup == nil {
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "MCP subsystem unavailable", "")
		return
	}
	p := r.URL.Path

	if p == "/v1/mcps" {
		switch r.Method {
		case http.MethodGet:
			list := s.server.mcpSup.pullPayload(s.server.hostID())
			if list == nil {
				list = []map[string]any{}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"servers": list,
				"mcps":    list,
			})
		case http.MethodPost:
			s.handleMCPUpsert(w, r, "")
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required", "")
		}
		return
	}

	if p == "/v1/mcps/reload" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		if s.server.plugins != nil {
			_, _ = s.server.sendPluginsCall(pluginsRefreshMsg{Notify: true}, replyTimeout)
		}
		snap := s.server.mcpSup.Snapshot()
		for _, srv := range snap.Servers {
			if srv != nil && srv.Spec.Enabled {
				_ = s.server.mcpSup.RefreshServer(srv.Spec.ID)
			}
		}
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reloaded": true})
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/mcps/")
	if !ok || len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		s.writeError(w, http.StatusBadRequest, "invalid_id", "invalid MCP server id", "")
		return
	}
	id := parts[0]

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			srv, ok := s.server.lookupMCPServerSnapshot(id)
			if !ok {
				s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("MCP server %q not found", id), "")
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":     true,
				"server": s.redactedMCPDetail(srv),
			})
		case http.MethodPatch, http.MethodPut, http.MethodPost:
			s.handleMCPUpsert(w, r, id)
		case http.MethodDelete:
			s.handleMCPDelete(w, r, id)
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET, PATCH, or DELETE required", "")
		}
		return
	}

	if len(parts) != 2 || r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
		return
	}
	switch parts[1] {
	case "test":
		srv, ok := s.server.lookupMCPServerSnapshot(id)
		if !ok {
			s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("MCP server %q not found", id), "")
			return
		}
		var body struct {
			TimeoutSeconds int `json:"timeoutSeconds"`
		}
		_ = decodeAdminJSONBody(r, &body)
		res := probeMCPServer(r.Context(), s.server.mcpSup, srv.Spec, body.TimeoutSeconds)
		s.writeJSON(w, http.StatusOK, res)
	case "enable", "disable":
		enabled := parts[1] == "enable"
		s.handleMCPToggle(w, id, enabled)
	default:
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown MCP action %q", parts[1]), "")
	}
}

func (s *adminIPCServer) handleMCPUpsert(w http.ResponseWriter, r *http.Request, defaultName string) {
	var raw map[string]any
	if err := decodeAdminJSONBody(r, &raw); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
		return
	}
	serverName := strings.TrimSpace(stringField(raw, "serverName"))
	if serverName == "" {
		serverName = strings.TrimSpace(stringField(raw, "name"))
	}
	if serverName == "" {
		serverName = strings.TrimSpace(defaultName)
	}
	if serverName == "" {
		s.writeError(w, http.StatusBadRequest, "invalid_argument", "serverName is required", "")
		return
	}
	scope := strings.TrimSpace(strings.ToLower(stringField(raw, "scope")))
	if scope == "" {
		scope = "global"
	}
	wsPath := strings.TrimSpace(stringField(raw, "workspacePath"))
	rawCfg, ok := raw["config"].(map[string]any)
	if !ok || rawCfg == nil {
		s.writeError(w, http.StatusBadRequest, "invalid_argument", "config object is required", "")
		return
	}
	if err := mcp.ValidateTransportConfig(
		stringField(rawCfg, "type"),
		stringField(rawCfg, "sseUrl"),
		stringField(rawCfg, "httpUrl"),
	); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_transport", err.Error(), "")
		return
	}

	var configFilePath, canonWS, wsKey string
	var wasTrusted bool
	var err error
	switch scope {
	case "global":
		configFilePath = filepath.Join(s.rootDir, "mcp_config.json")
	case "workspace":
		if wsPath == "" {
			s.writeError(w, http.StatusBadRequest, "invalid_argument", "workspacePath is required for workspace scope", "")
			return
		}
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", fmt.Sprintf("invalid workspacePath: %v", err), "")
			return
		}
		if broad, reason := isBroadTrustRoot(canonWS, s.rootDir, s.dataDir); broad {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", "cannot configure workspace MCP server in broad/protected directory: "+reason, "")
			return
		}
		wsKey = workspaceKey(canonWS)
		if s.server.plugins != nil {
			wasTrusted = s.server.plugins.EvaluateTrust(canonWS).State == "trusted"
		}
		configFilePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", err.Error(), "")
			return
		}
	default:
		s.writeError(w, http.StatusBadRequest, "invalid_scope", fmt.Sprintf("unsupported MCP scope %q", scope), "")
		return
	}

	serverID := makeStandaloneMCPServerID(scope, wsKey, serverName)
	secScope := standaloneSecretScope(scope, wsKey, serverName)

	var existingCfg plugins.MCPServerConfig
	hasExisting := false
	if existingDoc, rerr := readExistingStandaloneMCPConfig(configFilePath); rerr != nil {
		s.writeError(w, http.StatusBadRequest, "config_read_failed", rerr.Error(), "")
		return
	} else if existingDoc != nil {
		existingCfg, hasExisting = existingDoc.MCPServers[serverName]
	}

	if r.Method == http.MethodPatch && !hasExisting {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("MCP server %q not found", serverName), "")
		return
	}
	if createOnly, _ := raw["createOnly"].(bool); createOnly && hasExisting {
		s.writeError(w, http.StatusConflict, "already_exists", fmt.Sprintf("MCP server %q already exists (use 'indirect-code mcp update %s')", serverName, serverName), "")
		return
	}

	parseCfg := make(map[string]any, len(rawCfg))
	if r.Method == http.MethodPatch && hasExisting {
		// Partial PATCH update: seed existing fields before overlaying supplied keys.
		if rawPrev, merr := json.Marshal(existingCfg); merr == nil {
			var prevMap map[string]any
			if json.Unmarshal(rawPrev, &prevMap) == nil {
				for k, v := range prevMap {
					parseCfg[k] = v
				}
			}
		}
		if _, hasCmd := rawCfg["command"]; hasCmd {
			delete(parseCfg, "serverUrl")
			delete(parseCfg, "url")
		}
		if _, hasURL := rawCfg["serverUrl"]; hasURL {
			delete(parseCfg, "command")
			delete(parseCfg, "args")
		}
		if _, hasURL := rawCfg["url"]; hasURL {
			delete(parseCfg, "command")
			delete(parseCfg, "args")
		}
	}
	for k, v := range rawCfg {
		if r.Method == http.MethodPatch && hasExisting && (k == "env" || k == "headers") {
			if patchMap, ok := v.(map[string]any); ok {
				merged := map[string]any{}
				if prevSub, ok := parseCfg[k].(map[string]any); ok {
					for pk, pv := range prevSub {
						merged[pk] = pv
					}
				}
				for pk, pv := range patchMap {
					if pv == nil {
						delete(merged, pk)
					} else {
						merged[pk] = pv
					}
				}
				parseCfg[k] = merged
				continue
			}
		}
		parseCfg[k] = v
	}
	clearOAuth := false
	if rawOA, hasOA := parseCfg["oauth"]; hasOA && rawOA == nil {
		clearOAuth = true
		delete(parseCfg, "oauth")
	}

	wrapperBytes, err := json.Marshal(map[string]any{"mcpServers": map[string]any{serverName: parseCfg}})
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_config", err.Error(), "")
		return
	}
	parsed, findings := plugins.ParseMCPConfig(wrapperBytes, "mcp_config.json", false)
	if plugins.HasErrorFindings(findings) || parsed == nil {
		var msgs []string
		for _, f := range findings {
			if f.Severity == plugins.SeverityError {
				msgs = append(msgs, f.Message)
			}
		}
		if len(msgs) == 0 {
			msgs = append(msgs, "invalid MCP server config")
		}
		s.writeError(w, http.StatusBadRequest, "validation_failed", strings.Join(msgs, "; "), "")
		return
	}
	srvCfg := parsed.MCPServers[serverName]
	if hasExisting {
		if _, ok := rawCfg["disabled"]; !ok {
			srvCfg.Disabled = existingCfg.Disabled
		}
		if _, ok := rawCfg["defaultEager"]; !ok {
			srvCfg.DefaultEager = existingCfg.DefaultEager
		}
		if _, ok := rawCfg["tools"]; !ok {
			srvCfg.Tools = existingCfg.Tools
		}
		if _, ok := rawCfg["enabledTools"]; !ok {
			srvCfg.EnabledTools = existingCfg.EnabledTools
		}
		if _, ok := rawCfg["disabledTools"]; !ok {
			srvCfg.DisabledTools = existingCfg.DisabledTools
		}
		if _, ok := rawCfg["allowLoopback"]; !ok {
			srvCfg.AllowLoopback = existingCfg.AllowLoopback
		}
		if _, ok := rawCfg["allowPrivateLAN"]; !ok {
			srvCfg.AllowPrivateLAN = existingCfg.AllowPrivateLAN
		}
		if clearOAuth {
			srvCfg.OAuth = nil
		}
	}

	rawSecretKeys := map[string]bool{}
	setVals := map[string]string{}
	var unsetKeys []string
	if rawSecrets, ok := raw["secrets"].(map[string]any); ok {
		for k, v := range rawSecrets {
			name := strings.TrimSpace(k)
			if name == "" {
				continue
			}
			if v == nil {
				unsetKeys = append(unsetKeys, name)
				continue
			}
			if sv, isStr := v.(string); isStr && sv != "" {
				rawSecretKeys[name] = true
				setVals[name] = sv
			} else {
				unsetKeys = append(unsetKeys, name)
			}
		}
	}
	if rawUnset, exists := raw["unsetSecrets"]; exists {
		unsetKeys = append(unsetKeys, parseStringSlice(rawUnset)...)
	}
	if len(setVals) > 0 || len(unsetKeys) > 0 {
		if err := s.server.mcpSup.SetSecrets(secScope, setVals, unsetKeys); err != nil {
			s.writeError(w, http.StatusInternalServerError, "secrets_failed", err.Error(), "")
			return
		}
	}
	configuredAfter := s.server.mcpSup.ConfiguredKeys(secScope)
	ensureStandaloneSecretVariables(&srvCfg, configuredAfter, rawSecretKeys)

	if err := mutateStandaloneMCPConfigFile(configFilePath, func(doc *plugins.MCPConfig) error {
		if doc.MCPServers == nil {
			doc.MCPServers = map[string]plugins.MCPServerConfig{}
		}
		doc.MCPServers[serverName] = srvCfg
		return nil
	}); err != nil {
		s.writeError(w, http.StatusInternalServerError, "write_failed", err.Error(), "")
		return
	}
	if scope == "workspace" && wasTrusted && s.server.plugins != nil {
		_, _ = s.server.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
			WorkspacePath: canonWS,
			OnlyKey:       ".indirect/mcp_config.json",
		}, replyTimeout)
	}
	if s.server.plugins != nil {
		_, _ = s.server.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: canonWS, Notify: true}, replyTimeout)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"serverId":   serverID,
		"serverName": serverName,
		"scope":      scope,
	})
}

func (s *adminIPCServer) handleMCPDelete(w http.ResponseWriter, r *http.Request, id string) {
	scope := strings.TrimSpace(strings.ToLower(r.URL.Query().Get("scope")))
	wsPath := strings.TrimSpace(r.URL.Query().Get("workspacePath"))
	serverName := id
	if srv, ok := s.server.lookupMCPServerSnapshot(id); ok {
		scope = srv.Spec.Scope
		wsPath = srv.Spec.WorkspacePath
		serverName = srv.Spec.Name
	}
	if scope == "" {
		scope = "global"
	}
	var configFilePath, canonWS, wsKey string
	var wasTrusted bool
	var err error
	switch scope {
	case "global":
		configFilePath = filepath.Join(s.rootDir, "mcp_config.json")
	case "workspace":
		canonWS, err = canonicalTrustPath(wsPath)
		if err != nil || canonWS == "" {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", "valid workspacePath is required", "")
			return
		}
		wsKey = workspaceKey(canonWS)
		if s.server.plugins != nil {
			wasTrusted = s.server.plugins.EvaluateTrust(canonWS).State == "trusted"
		}
		configFilePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
		if err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_workspace", err.Error(), "")
			return
		}
	default:
		s.writeError(w, http.StatusBadRequest, "forbidden", "only standalone global or workspace MCP servers can be removed", "")
		return
	}
	serverID := makeStandaloneMCPServerID(scope, wsKey, serverName)
	if err := mutateStandaloneMCPConfigFile(configFilePath, func(doc *plugins.MCPConfig) error {
		if doc.MCPServers != nil {
			delete(doc.MCPServers, serverName)
		}
		return nil
	}); err != nil {
		s.writeError(w, http.StatusInternalServerError, "write_failed", err.Error(), "")
		return
	}
	s.server.mcpSup.DeleteServerCredentials(serverID, standaloneSecretScope(scope, wsKey, serverName))
	if s.server.plugins != nil {
		_, _ = s.server.sendPluginsCall(pluginsSetServerOverrideMsg{
			ServerID: serverID,
			Update: func(_ MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
				return MCPServerPolicyOverride{}, false
			},
		}, replyTimeout)
		if scope == "workspace" && wasTrusted {
			_, _ = s.server.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
				WorkspacePath: canonWS,
				OnlyKey:       ".indirect/mcp_config.json",
			}, replyTimeout)
		}
		_, _ = s.server.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: canonWS, Notify: true}, replyTimeout)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"serverId": serverID,
		"removed":  true,
	})
}

func (s *adminIPCServer) handleMCPToggle(w http.ResponseWriter, id string, enabled bool) {
	srv, ok := s.server.lookupMCPServerSnapshot(id)
	if !ok {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("MCP server %q not found", id), "")
		return
	}
	disabled := !enabled
	if srv.Spec.Scope == "global" || srv.Spec.Scope == "workspace" {
		var filePath, canonWS string
		wasTrusted := false
		if srv.Spec.Scope == "global" {
			filePath = filepath.Join(s.rootDir, "mcp_config.json")
		} else {
			var err error
			canonWS, err = canonicalTrustPath(srv.Spec.WorkspacePath)
			if err != nil || canonWS == "" {
				s.writeError(w, http.StatusBadRequest, "invalid_workspace", "invalid workspacePath", "")
				return
			}
			if s.server.plugins != nil {
				wasTrusted = s.server.plugins.EvaluateTrust(canonWS).State == "trusted"
			}
			filePath, err = ensureConfinedWorkspaceSubpath(canonWS, false, ".indirect", "mcp_config.json")
			if err != nil {
				s.writeError(w, http.StatusBadRequest, "invalid_workspace", err.Error(), "")
				return
			}
		}
		if err := mutateStandaloneMCPConfigFile(filePath, func(doc *plugins.MCPConfig) error {
			cfg, exists := doc.MCPServers[srv.Spec.Name]
			if !exists {
				return fmt.Errorf("MCP server %q not found in mcp_config.json", srv.Spec.Name)
			}
			cfg.Disabled = disabled
			doc.MCPServers[srv.Spec.Name] = cfg
			return nil
		}); err != nil {
			s.writeError(w, http.StatusInternalServerError, "write_failed", err.Error(), "")
			return
		}
		if srv.Spec.Scope == "workspace" && wasTrusted && s.server.plugins != nil {
			_, _ = s.server.sendPluginsCall(pluginsRefreshWorkspaceDigestMsg{
				WorkspacePath: canonWS,
				OnlyKey:       ".indirect/mcp_config.json",
			}, replyTimeout)
		}
	}
	if s.server.plugins != nil {
		_, _ = s.server.sendPluginsCall(pluginsSetServerOverrideMsg{
			ServerID: srv.Spec.ID,
			Update: func(cur MCPServerPolicyOverride) (MCPServerPolicyOverride, bool) {
				d := disabled
				cur.Disabled = &d
				return cur, true
			},
		}, replyTimeout)
		_, _ = s.server.sendPluginsCall(pluginsRefreshMsg{WorkspacePath: srv.Spec.WorkspacePath, Notify: true}, replyTimeout)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"serverId": srv.Spec.ID,
		"enabled":  enabled,
	})
}

// probeMCPServer executes a bounded one-shot Initialize + ListTools probe
// against spec (working even when spec.Enabled is false) and closes the
// temporary client immediately.
func probeMCPServer(parentCtx context.Context, sup *mcpSupervisor, spec mcpDesiredServer, reqTimeoutSec int) map[string]any {
	start := time.Now()
	timeout := adminIPCMCPProbeLimit
	if reqTimeoutSec > 0 {
		if reqTimeoutSec > 60 {
			reqTimeoutSec = 60
		}
		timeout = time.Duration(reqTimeoutSec) * time.Second
	} else if spec.Config.TimeoutSeconds > 0 && time.Duration(spec.Config.TimeoutSeconds)*time.Second < timeout {
		timeout = time.Duration(spec.Config.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	secrets := sup.secrets.GetScope(spec.SecretScope)
	expanded, missing := plugins.ExpandServerConfig(spec.Config, spec.PluginRoot, spec.PluginData, secrets, spec.PluginScoped)
	if len(missing) > 0 {
		return map[string]any{
			"ok":        false,
			"serverId":  spec.ID,
			"status":    "setup_needed",
			"tools":     []map[string]any{},
			"latencyMs": time.Since(start).Milliseconds(),
			"error":     fmt.Sprintf("missing required variables: %s", strings.Join(missing, ", ")),
			"nextStep":  "Configure the missing variable(s) via Addons -> MCP or 'indirect-code plugins set-var' / 'indirect-code mcp update', then re-run 'indirect-code mcp test'.",
		}
	}

	var transport mcp.Transport
	switch expanded.Transport() {
	case "stdio":
		if spec.PluginData != "" {
			_ = os.MkdirAll(spec.PluginData, 0o700)
		}
		cwd := expanded.Cwd
		if cwd == "" {
			if spec.WorkspacePath != "" {
				cwd = spec.WorkspacePath
			} else if spec.PluginRoot != "" {
				cwd = spec.PluginRoot
			}
		}
		transport = mcp.NewStdioTransport(mcp.StdioConfig{
			ServerID:       spec.ID + "__probe",
			Command:        expanded.Command,
			Args:           expanded.Args,
			Env:            expanded.Env,
			Cwd:            cwd,
			PluginRoot:     spec.PluginRoot,
			PluginData:     spec.PluginData,
			PreExpanded:    true,
			IsPlugin:       spec.PluginScoped,
			PIDDir:         sup.pidDir(),
			Redact:         sup.redact,
			TimeoutSeconds: expanded.TimeoutSeconds,
		})
	case "streamable-http":
		var insecureTLS bool
		var httpProxy string
		if sup.cfg != nil {
			if c := sup.cfg.load(); c != nil {
				insecureTLS = c.Settings.Insecure
				httpProxy = c.Settings.HTTPProxy
			}
		}
		allowLoopback := expanded.AllowLoopback
		if !allowLoopback {
			if u, err := url.Parse(expanded.EffectiveURL()); err == nil && isLoopbackHost(u.Hostname()) {
				allowLoopback = true
			}
		}
		transport = mcp.NewHTTPTransport(mcp.HTTPConfig{
			ServerID:           spec.ID,
			URL:                expanded.EffectiveURL(),
			Headers:            expanded.Headers,
			AllowLoopback:      allowLoopback,
			AllowPrivateLAN:    expanded.AllowPrivateLAN,
			AllowInsecureHTTP:  false,
			InsecureTLS:        insecureTLS,
			HTTPProxy:          httpProxy,
			ActiveControlPorts: sup.activeControlPorts,
			TokenProvider: func(tctx context.Context) (string, error) {
				if sup.oauthMgr == nil {
					return "", nil
				}
				return sup.oauthMgr.ValidToken(tctx, spec.ID)
			},
			RefreshToken: func(tctx context.Context) (string, error) {
				if sup.oauthMgr == nil {
					return "", nil
				}
				tok, err := sup.oauthMgr.RefreshToken(tctx, spec.ID)
				if err == nil {
					sup.refreshRedactor()
				}
				return tok, err
			},
			Redact:         sup.redact,
			TimeoutSeconds: expanded.TimeoutSeconds,
		})
	default:
		return map[string]any{
			"ok":        false,
			"serverId":  spec.ID,
			"status":    "error",
			"tools":     []map[string]any{},
			"latencyMs": time.Since(start).Milliseconds(),
			"error":     "invalid MCP server config: must set either command or serverUrl",
			"nextStep":  "Fix the MCP server transport definition and retry.",
		}
	}

	client := mcp.NewClient(transport, mcp.ClientOptions{
		ClientInfo: mcp.ClientInfo{
			Name:    "indirect-code",
			Version: daemonVersion,
		},
		TimeoutSeconds: expanded.TimeoutSeconds,
	})
	defer func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = client.Close(closeCtx)
		closeCancel()
	}()

	if _, err := client.Initialize(ctx); err != nil {
		return classifyMCPProbeError(spec.ID, err, time.Since(start))
	}
	toolsList, err := client.ListTools(ctx)
	if err != nil {
		return classifyMCPProbeError(spec.ID, err, time.Since(start))
	}
	toolItems := make([]map[string]any, 0, len(toolsList))
	for _, t := range toolsList {
		toolItems = append(toolItems, map[string]any{
			"name":        t.Name,
			"description": t.Description,
		})
	}
	return map[string]any{
		"ok":        true,
		"serverId":  spec.ID,
		"status":    "connected",
		"tools":     toolItems,
		"toolCount": len(toolItems),
		"latencyMs": time.Since(start).Milliseconds(),
		"nextStep":  "",
	}
}

func classifyMCPProbeError(serverID string, err error, elapsed time.Duration) map[string]any {
	status := "error"
	nextStep := "Check server command/URL, arguments, and daemon logs ('indirect-code logs')."
	if errors.Is(err, mcp.ErrUnauthorized) {
		status = "auth_needed"
		nextStep = fmt.Sprintf("Sign in via Addons -> MCP in the UI, then re-run 'indirect-code mcp test %s --json'.", serverID)
	}
	return map[string]any{
		"ok":        false,
		"serverId":  serverID,
		"status":    status,
		"tools":     []map[string]any{},
		"latencyMs": elapsed.Milliseconds(),
		"error":     redactSecretText(err.Error()),
		"nextStep":  nextStep,
	}
}

// ---- /v1/skills ----

func (s *adminIPCServer) routeSkills(w http.ResponseWriter, r *http.Request) {
	if s.server == nil {
		s.writeError(w, http.StatusServiceUnavailable, "unavailable", "daemon server unavailable", "")
		return
	}
	p := r.URL.Path

	if p == "/v1/skills" {
		switch r.Method {
		case http.MethodGet:
			s.handleSkillsList(w)
		case http.MethodPost:
			s.handleSkillCreate(w, r)
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or POST required", "")
		}
		return
	}
	if p == "/v1/skills/validate" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		s.handleSkillValidate(w, r)
		return
	}
	if p == "/v1/skills/reload" {
		if r.Method != http.MethodPost {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
			return
		}
		skillRegistry().reload()
		s.server.notifyChange("config")
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":          true,
			"reloaded":    true,
			"skillErrors": skillFileErrorsListing(),
		})
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/skills/")
	if !ok || len(parts) != 1 || strings.TrimSpace(parts[0]) == "" || strings.Contains(parts[0], "/") {
		s.writeError(w, http.StatusBadRequest, "invalid_id", "invalid skill name or stem", "")
		return
	}
	key := parts[0]
	switch r.Method {
	case http.MethodGet:
		s.handleSkillShow(w, key)
	case http.MethodDelete:
		s.handleSkillDelete(w, key)
	default:
		s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or DELETE required", "")
	}
}

func (s *adminIPCServer) handleSkillsList(w http.ResponseWriter) {
	builtins, _ := builtinSkills()
	baseMap, enabledPlugins, disabledPlugins, disabledMask := skillRegistry().allLoadedSnapshots()
	var items []map[string]any
	appendSkill := func(sk skills.Skill, source string, enabled bool) {
		usable, _ := skills.UsableValue(sk, "")
		stem := skills.ModuleStem(sk.Path)
		if stem == "" {
			stem = sk.Name
		}
		row := map[string]any{
			"name":        sk.Name,
			"stem":        stem,
			"description": sk.Description,
			"usable":      usable,
			"base":        sk.Base,
			"mode":        sk.Mode,
			"source":      source,
			"enabled":     enabled,
		}
		if sk.DisplayName != "" {
			row["displayName"] = sk.DisplayName
		}
		if sk.Icon != "" {
			row["icon"] = sk.Icon
		}
		if sk.Order != 0 {
			row["order"] = sk.Order
		}
		if sk.PluginDir != "" {
			row["pluginDir"] = sk.PluginDir
		}
		items = append(items, row)
	}
	for name, sk := range baseMap {
		if _, isB := builtins[name]; isB {
			appendSkill(sk, "builtin", true)
		} else if sk.PluginDir != "" {
			appendSkill(sk, "plugin", !disabledMask[name])
		} else {
			appendSkill(sk, "global", !disabledMask[name])
		}
	}
	for name, sk := range enabledPlugins {
		if _, exists := baseMap[name]; exists {
			continue
		}
		appendSkill(sk, "plugin", !disabledMask[name])
	}
	for name, sk := range disabledPlugins {
		if _, exists := baseMap[name]; exists {
			continue
		}
		appendSkill(sk, "plugin", false)
	}
	sort.Slice(items, func(i, j int) bool {
		return fmt.Sprint(items[i]["name"]) < fmt.Sprint(items[j]["name"])
	})
	errs := skillFileErrorsListing()
	if errs == nil {
		errs = []SkillFileErrorEntry{}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"skills":      items,
		"skillErrors": errs,
	})
}

func (s *adminIPCServer) handleSkillShow(w http.ResponseWriter, key string) {
	builtins, _ := builtinSkills()
	baseMap, enabledPlugins, disabledPlugins, disabledMask := skillRegistry().allLoadedSnapshots()
	var (
		sk      skills.Skill
		found   bool
		source  string
		enabled bool
	)
	if v, ok := baseMap[key]; ok {
		sk, found = v, true
		if _, isB := builtins[key]; isB {
			source = "builtin"
			enabled = true
		} else if v.PluginDir != "" {
			source = "plugin"
			enabled = !disabledMask[key]
		} else {
			source = "global"
			enabled = !disabledMask[key]
		}
	} else if v, ok := enabledPlugins[key]; ok {
		sk, found, source, enabled = v, true, "plugin", !disabledMask[key]
	} else if v, ok := disabledPlugins[key]; ok {
		sk, found, source, enabled = v, true, "plugin", false
	}
	if !found {
		for k, v := range baseMap {
			if v.PluginDir == "" && strings.EqualFold(skills.ModuleStem(v.Path), key) {
				sk, found = v, true
				if _, isB := builtins[k]; isB {
					source = "builtin"
					enabled = true
				} else {
					source = "global"
					enabled = !disabledMask[k]
				}
				break
			}
		}
	}
	if !found {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("skill %q not found", key), "")
		return
	}
	stem := skills.ModuleStem(sk.Path)
	if stem == "" {
		stem = sk.Name
	}
	var srcCode string
	switch source {
	case "builtin":
		if src, ok := builtinSkillSourceByName(sk.Name); ok {
			srcCode = string(src.Data)
		}
	case "global":
		if targetPath, exists, err := checkConfinedSkillFile(s.server.standaloneSkillsDir(), stem, false, true); err == nil && exists {
			srcCode, _ = readRegularFileBounded(targetPath, skillMaxSourceBytes)
		}
	case "plugin":
		srcCode = s.server.readPluginSkillSourceBounded(sk)
	}
	usable, _ := skills.UsableValue(sk, "")
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok": true,
		"skill": map[string]any{
			"name":        sk.Name,
			"stem":        stem,
			"displayName": sk.DisplayName,
			"description": sk.Description,
			"usable":      usable,
			"base":        sk.Base,
			"mode":        sk.Mode,
			"icon":        sk.Icon,
			"order":       sk.Order,
			"source":      source,
			"enabled":     enabled,
			"permissions": sk.Permissions,
			"body":        sk.Body,
			"sourceCode":  srcCode,
		},
	})
}

func (s *adminIPCServer) handleSkillValidate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Stem         string `json:"stem"`
		Source       string `json:"source"`
		Code         string `json:"code"`
		PreviousStem string `json:"previousStem"`
	}
	if err := decodeAdminJSONBody(r, &body); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
		return
	}
	source := body.Source
	if source == "" {
		source = body.Code
	}
	sk, imports, warnings, errs := s.server.validateStandaloneSkillCandidate(strings.TrimSpace(body.Stem), source, strings.TrimSpace(body.PreviousStem))
	if warnings == nil {
		warnings = []string{}
	}
	if len(errs) > 0 {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":       false,
			"stem":     strings.TrimSpace(body.Stem),
			"errors":   errs,
			"warnings": warnings,
		})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"stem":     strings.TrimSpace(body.Stem),
		"errors":   []string{},
		"warnings": warnings,
		"preview":  skillPreviewPayload(sk, imports),
	})
}

func (s *adminIPCServer) handleSkillCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Stem         string `json:"stem"`
		Source       string `json:"source"`
		Code         string `json:"code"`
		PreviousStem string `json:"previousStem"`
		Overwrite    *bool  `json:"overwrite"`
		CreateOnly   bool   `json:"createOnly"`
	}
	if err := decodeAdminJSONBody(r, &body); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_json", err.Error(), "")
		return
	}
	stem := strings.TrimSpace(body.Stem)
	prevStem := strings.TrimSpace(body.PreviousStem)
	source := body.Source
	if source == "" {
		source = body.Code
	}
	sk, imports, warnings, errs := s.server.validateStandaloneSkillCandidate(stem, source, prevStem)
	if len(errs) > 0 {
		s.writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":       false,
			"code":     "validation_failed",
			"error":    strings.Join(errs, "; "),
			"errors":   errs,
			"warnings": warnings,
		})
		return
	}
	dir := s.server.standaloneSkillsDir()
	targetPath, exists, err := checkConfinedSkillFile(dir, stem, true, true)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_path", err.Error(), "")
		return
	}
	if exists && (body.CreateOnly || (body.Overwrite != nil && !*body.Overwrite)) {
		s.writeError(w, http.StatusConflict, "already_exists", fmt.Sprintf("skill %q already exists (pass overwrite: true to replace)", stem), "")
		return
	}
	if prevStem != "" && !strings.EqualFold(prevStem, stem) {
		if err := validateExistingSkillStem(prevStem); err != nil {
			s.writeError(w, http.StatusBadRequest, "invalid_stem", err.Error(), "")
			return
		}
	}
	if err := durable.Write(targetPath, []byte(source)); err != nil {
		s.writeError(w, http.StatusInternalServerError, "write_failed", err.Error(), "")
		return
	}
	if prevStem != "" && !strings.EqualFold(prevStem, stem) {
		if oldPath, oldExists, oerr := checkConfinedSkillFile(dir, prevStem, false, true); oerr == nil && oldExists {
			_ = os.Remove(oldPath)
		}
	}
	skillRegistry().reload()
	s.server.notifyChange("config")
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"stem":     stem,
		"name":     sk.Name,
		"path":     targetPath,
		"warnings": warnings,
		"preview":  skillPreviewPayload(sk, imports),
	})
}

func (s *adminIPCServer) handleSkillDelete(w http.ResponseWriter, stem string) {
	if err := validateExistingSkillStem(stem); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_stem", err.Error(), "")
		return
	}
	dir := s.server.standaloneSkillsDir()
	targetPath, exists, err := checkConfinedSkillFile(dir, stem, false, true)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_path", err.Error(), "")
		return
	}
	if !exists {
		s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("skill %q not found", stem), "")
		return
	}
	if err := os.Remove(targetPath); err != nil {
		s.writeError(w, http.StatusInternalServerError, "delete_failed", err.Error(), "")
		return
	}
	skillRegistry().reload()
	s.server.notifyChange("config")
	s.writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"stem":    stem,
		"deleted": true,
	})
}

// ---- Personal Apps Admin IPC routes (/v1/apps*) ----

type appDoctorIssue struct {
	AppID    string `json:"appId,omitempty"`
	Severity string `json:"severity"` // "error" | "warn"
	Code     string `json:"code"`
	Message  string `json:"message"`
}

type appDoctorReport struct {
	OK      bool             `json:"ok"`
	Healthy bool             `json:"healthy"`
	AppsDir string           `json:"appsDir"`
	Total   int              `json:"total"`
	Running int              `json:"running"`
	Issues  []appDoctorIssue `json:"issues"`
}

func diagnoseApps(dataDir string, sup *appsSupervisor) appDoctorReport {
	st := apps.NewStore(dataDir)
	appsDir := filepath.Join(dataDir, "apps")
	rep := appDoctorReport{
		OK:      true,
		Healthy: true,
		AppsDir: appsDir,
		Issues:  []appDoctorIssue{},
	}
	entries, err := os.ReadDir(appsDir)
	if err != nil {
		if !os.IsNotExist(err) {
			rep.Healthy = false
			rep.Issues = append(rep.Issues, appDoctorIssue{
				Severity: "error",
				Code:     "apps_dir_unreadable",
				Message:  err.Error(),
			})
		}
		return rep
	}

	sessStore := newDiskStore(dataDir)
	for _, ent := range entries {
		if !ent.IsDir() || strings.HasPrefix(ent.Name(), ".") {
			continue
		}
		id := ent.Name()
		if err := apps.ValidateAppID(id); err != nil {
			rep.Healthy = false
			rep.Issues = append(rep.Issues, appDoctorIssue{
				AppID:    id,
				Severity: "error",
				Code:     "invalid_app_id",
				Message:  err.Error(),
			})
			continue
		}
		rep.Total++
		rec, err := st.LoadApp(id)
		if err != nil {
			rep.Healthy = false
			rep.Issues = append(rep.Issues, appDoctorIssue{
				AppID:    id,
				Severity: "error",
				Code:     "load_failed",
				Message:  err.Error(),
			})
			continue
		}
		if err := apps.ValidateManifest(&rec.Manifest); err != nil {
			rep.Healthy = false
			rep.Issues = append(rep.Issues, appDoctorIssue{
				AppID:    id,
				Severity: "error",
				Code:     "invalid_manifest",
				Message:  err.Error(),
			})
		}
		if strings.TrimSpace(rec.IconSvg) != "" {
			if _, err := apps.ValidateAndSanitizeIconSVG(rec.IconSvg); err != nil {
				rep.Healthy = false
				rep.Issues = append(rep.Issues, appDoctorIssue{
					AppID:    id,
					Severity: "warn",
					Code:     "invalid_icon_svg",
					Message:  err.Error(),
				})
			}
		}
		appDir, _ := st.AppDir(id)
		if rec.Phase == apps.PhaseReady {
			if _, serr := os.Stat(filepath.Join(appDir, "frontend", "App.tsx")); serr != nil {
				rep.Healthy = false
				rep.Issues = append(rep.Issues, appDoctorIssue{
					AppID:    id,
					Severity: "error",
					Code:     "missing_frontend",
					Message:  "ready app is missing frontend/App.tsx",
				})
			}
		}
		if rec.SessionID != "" {
			if _, merr := sessStore.readMeta(rec.SessionID); merr != nil {
				rep.Issues = append(rep.Issues, appDoctorIssue{
					AppID:    id,
					Severity: "warn",
					Code:     "missing_builder_session",
					Message:  fmt.Sprintf("linked session %q not found on disk", rec.SessionID),
				})
			}
		}
		if rec.PendingApproval {
			rep.Issues = append(rep.Issues, appDoctorIssue{
				AppID:    id,
				Severity: "warn",
				Code:     "pending_approval",
				Message:  "app requests elevated capabilities pending user approval",
			})
		}
		if sup != nil {
			status, lastErr, _ := sup.RuntimeSnapshot(id)
			if status == apps.RuntimeRunning {
				rep.Running++
			}
			if status == apps.RuntimeCrashed {
				rep.Healthy = false
				msg := "backend crashed"
				if lastErr != "" {
					msg = lastErr
				}
				rep.Issues = append(rep.Issues, appDoctorIssue{
					AppID:    id,
					Severity: "error",
					Code:     "runtime_crashed",
					Message:  msg,
				})
			}
		}
	}
	return rep
}

func listAppSourceFiles(appDir string) map[string][]string {
	out := map[string][]string{
		"frontend": {},
		"backend":  {},
	}
	for _, sub := range []string{"frontend", "backend"} {
		root := filepath.Join(appDir, sub)
		var files []string
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, werr error) error {
			if werr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if rel, rerr := filepath.Rel(appDir, p); rerr == nil {
				files = append(files, filepath.ToSlash(rel))
			}
			return nil
		})
		sort.Strings(files)
		out[sub] = files
	}
	return out
}

func (s *adminIPCServer) routeApps(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	var sup *appsSupervisor
	if s.server != nil {
		sup = s.server.appsSup
	}
	hostID := ""
	if s.server != nil {
		hostID = s.server.host()
	}

	if p == "/v1/apps" {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		if sup != nil {
			items := sup.PullPayload(hostID)
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":    true,
				"apps":  items,
				"count": len(items),
			})
			return
		}
		st := apps.NewStore(s.dataDir)
		list, err := st.ListApps()
		if err != nil {
			s.writeError(w, http.StatusInternalServerError, "apps_list_failed", err.Error(), "")
			return
		}
		s.writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"apps":  list,
			"count": len(list),
		})
		return
	}

	if p == "/v1/apps/doctor" {
		if r.Method != http.MethodGet {
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
			return
		}
		rep := diagnoseApps(s.dataDir, sup)
		s.writeJSON(w, http.StatusOK, rep)
		return
	}

	parts, ok := splitEscapedPathAfter(r, "/v1/apps/")
	if !ok || len(parts) == 0 || strings.TrimSpace(parts[0]) == "" {
		s.writeError(w, http.StatusNotFound, "not_found", "unknown apps route", "")
		return
	}
	appID := strings.TrimSpace(parts[0])
	if err := apps.ValidateAppID(appID); err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_app_id", err.Error(), "")
		return
	}

	if len(parts) == 1 {
		switch r.Method {
		case http.MethodGet:
			st := apps.NewStore(s.dataDir)
			rec, err := st.LoadApp(appID)
			if err != nil {
				if os.IsNotExist(err) {
					s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("app %q not found", appID), "")
					return
				}
				s.writeError(w, http.StatusInternalServerError, "load_failed", err.Error(), "")
				return
			}
			appDir, _ := st.AppDir(appID)
			var wire any = rec
			if sup != nil {
				wire = sup.appWireMap(sup.enrichRecord(rec), hostID)
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":    true,
				"app":   wire,
				"dir":   appDir,
				"files": listAppSourceFiles(appDir),
			})
			return
		case http.MethodDelete:
			if sup == nil {
				s.writeError(w, http.StatusServiceUnavailable, "unavailable", "apps supervisor unavailable", "")
				return
			}
			if err := sup.DeleteApp(appID); err != nil {
				s.writeError(w, http.StatusInternalServerError, "delete_failed", err.Error(), "")
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":      true,
				"appId":   appID,
				"deleted": true,
			})
			return
		default:
			s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET or DELETE required", "")
			return
		}
	}

	if len(parts) == 2 {
		action := parts[1]
		switch action {
		case "logs":
			if r.Method != http.MethodGet {
				s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required", "")
				return
			}
			tail := 200
			if rawTail := strings.TrimSpace(r.URL.Query().Get("tail")); rawTail != "" {
				if n, err := strconv.Atoi(rawTail); err == nil && n > 0 {
					tail = n
				}
			}
			clearLogs := r.URL.Query().Get("clear") == "1" || strings.EqualFold(r.URL.Query().Get("clear"), "true")
			var (
				lines []apps.LogLine
				err   error
			)
			if sup != nil {
				lines, err = sup.ReadLogs(appID, tail, clearLogs)
			} else {
				st := apps.NewStore(s.dataDir)
				if clearLogs {
					err = st.ClearLogs(appID)
				} else {
					lines, err = st.ReadLogs(appID, tail)
				}
			}
			if err != nil {
				s.writeError(w, http.StatusInternalServerError, "logs_failed", err.Error(), "")
				return
			}
			if lines == nil {
				lines = []apps.LogLine{}
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":    true,
				"appId": appID,
				"logs":  lines,
			})
			return

		case "start":
			if r.Method != http.MethodPost {
				s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
				return
			}
			if sup == nil {
				s.writeError(w, http.StatusServiceUnavailable, "unavailable", "apps supervisor unavailable", "")
				return
			}
			if err := sup.StartApp(r.Context(), appID); err != nil {
				s.writeError(w, http.StatusBadRequest, "start_failed", err.Error(), "")
				return
			}
			st, _, _ := sup.RuntimeSnapshot(appID)
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"appId":         appID,
				"runtimeStatus": string(st),
			})
			return

		case "stop":
			if r.Method != http.MethodPost {
				s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
				return
			}
			if sup == nil {
				s.writeError(w, http.StatusServiceUnavailable, "unavailable", "apps supervisor unavailable", "")
				return
			}
			if err := sup.StopApp(appID); err != nil {
				s.writeError(w, http.StatusBadRequest, "stop_failed", err.Error(), "")
				return
			}
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"appId":         appID,
				"runtimeStatus": string(apps.RuntimeStopped),
			})
			return

		case "restart":
			if r.Method != http.MethodPost {
				s.writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required", "")
				return
			}
			if sup == nil {
				s.writeError(w, http.StatusServiceUnavailable, "unavailable", "apps supervisor unavailable", "")
				return
			}
			if err := sup.RestartApp(r.Context(), appID); err != nil {
				s.writeError(w, http.StatusBadRequest, "restart_failed", err.Error(), "")
				return
			}
			st, _, _ := sup.RuntimeSnapshot(appID)
			s.writeJSON(w, http.StatusOK, map[string]any{
				"ok":            true,
				"appId":         appID,
				"runtimeStatus": string(st),
			})
			return
		}
	}

	s.writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("unknown apps route %q", p), "")
}
