package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"indirect/indirect-code-daemon/packages/processutil"
)

const (
	cliDefaultIPCTimeout    = 15 * time.Second
	cliLongIPCTimeout       = 90 * time.Second
	cliMaxIPCResponseBytes  = 16 * 1024 * 1024
	cliOfflineLockTimeout   = 3 * time.Second
	cliStaleLockCorruptAge  = 5 * time.Second
)

// cliResolvedPaths captures the resolved root, active slot (or flat dataDir),
// and slot letter ("a", "b", or "") for CLI operations.
type cliResolvedPaths struct {
	RootDir string `json:"rootDir"`
	DataDir string `json:"dataDir"`
	Slot    string `json:"slot,omitempty"`
}

// safePathMap returns operator-safe filesystem locations, explicitly excluding
// secret/credential files (admin-ipc.json, secrets.json, secrets.enc,
// mcp_secrets.json, mcp_oauth_tokens.json).
func (p cliResolvedPaths) safePathMap() map[string]string {
	return map[string]string{
		"root":     p.RootDir,
		"slot":     p.DataDir,
		"config":   filepath.Join(p.DataDir, "config.json"),
		"sessions": filepath.Join(p.DataDir, "sessions"),
		"apps":     filepath.Join(p.DataDir, "apps"),
		"skills":   filepath.Join(p.DataDir, "skills"),
		"plugins":  filepath.Join(p.RootDir, "plugins"),
		"logs":     filepath.Join(p.RootDir, "logs"),
		"backups":  filepath.Join(p.DataDir, "backups"),
		"brain":    filepath.Join(p.RootDir, "brain"),
	}
}

func resolveCLIPaths(dataDirFlag string) cliResolvedPaths {
	cleanAbs := func(raw string) string {
		s := strings.TrimSpace(raw)
		if s == "" {
			return ""
		}
		s = resolvePath(s)
		if abs, err := filepath.Abs(s); err == nil {
			s = abs
		}
		return filepath.Clean(s)
	}

	if explicit := cleanAbs(dataDirFlag); explicit != "" {
		return resolvePathsFromBase(explicit)
	}

	envRoot := cleanAbs(os.Getenv(envIndirectRootDir))
	envData := cleanAbs(os.Getenv(envIndirectDataDir))
	if envRoot != "" && envData != "" {
		slot := extractSlotLetter(envData)
		return cliResolvedPaths{
			RootDir: envRoot,
			DataDir: envData,
			Slot:    slot,
		}
	}
	if envData != "" {
		return resolvePathsFromBase(envData)
	}
	if envRoot != "" {
		return resolvePathsFromBase(envRoot)
	}

	return resolvePathsFromBase(cleanAbs(defaultDataDir()))
}

func extractSlotLetter(dir string) string {
	if filepath.Base(filepath.Dir(dir)) != "slots" {
		return ""
	}
	base := filepath.Base(dir)
	if !strings.HasPrefix(base, "slot-") {
		return ""
	}
	letter := strings.TrimPrefix(base, "slot-")
	if letter == "a" || letter == "b" {
		return letter
	}
	return ""
}

func resolvePathsFromBase(base string) cliResolvedPaths {
	if base == "" {
		return cliResolvedPaths{}
	}
	// Case 1: Caller passed a slot dir directly (<root>/slots/slot-a|b).
	if slot := extractSlotLetter(base); slot != "" {
		return cliResolvedPaths{
			RootDir: filepath.Dir(filepath.Dir(base)),
			DataDir: base,
			Slot:    slot,
		}
	}

	// Case 2: Caller passed a root dir containing slots/.
	slotsDir := filepath.Join(base, "slots")
	if st, err := os.Stat(slotsDir); err == nil && st.IsDir() {
		slot := readActiveSlot(slotsDir)
		if slot == "" {
			slot = slotWithLivePid(slotsDir)
		}
		if slot == "" {
			slot = freshestSlot(slotsDir)
		}
		if slot == "" {
			if stA, errA := os.Stat(filepath.Join(slotsDir, "slot-a")); errA == nil && stA.IsDir() {
				slot = "a"
			} else if stB, errB := os.Stat(filepath.Join(slotsDir, "slot-b")); errB == nil && stB.IsDir() {
				slot = "b"
			}
		}
		if slot != "" {
			return cliResolvedPaths{
				RootDir: base,
				DataDir: filepath.Join(slotsDir, "slot-"+slot),
				Slot:    slot,
			}
		}
	}

	// Case 3: Flat data directory (fresh install or isolated test tempdir).
	return cliResolvedPaths{
		RootDir: base,
		DataDir: base,
		Slot:    "",
	}
}

// isLoopbackAdminAddr validates that rawAddr points strictly to a local loopback
// host:port (with optional http:// scheme, no path/query/userinfo) so bearer
// tokens are never transmitted off-host.
func isLoopbackAdminAddr(rawAddr string) (string, bool) {
	s := strings.TrimSpace(rawAddr)
	if s == "" {
		return "", false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || !strings.EqualFold(u.Scheme, "http") {
			return "", false
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return "", false
		}
		s = u.Host
	}
	host, portStr, err := net.SplitHostPort(s)
	if err != nil || !isLoopbackHost(host) {
		return "", false
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 || port > 65535 {
		return "", false
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), true
}

// ipcCallError strictly separates neverConnected (safe for offline fallback),
// unanswered (TCP connected then timed out/reset — NEVER fall back to offline
// writes), and http_error (daemon responded with 4xx/5xx).
type ipcCallError struct {
	Kind       string // "never_connected" | "unanswered" | "http_error"
	StatusCode int
	APIError   *adminIPCError
	Err        error
}

func (e *ipcCallError) Error() string {
	if e == nil {
		return ""
	}
	if e.APIError != nil && e.APIError.Error != "" {
		return e.APIError.Error
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("admin IPC %s (status %d)", e.Kind, e.StatusCode)
}

func (e *ipcCallError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NeverConnected reports whether the request failed BEFORE a TCP connection to
// the daemon was established (missing descriptor, dead PID, ECONNREFUSED).
func (e *ipcCallError) NeverConnected() bool {
	return e != nil && e.Kind == "never_connected"
}

// IsUnanswered reports whether the request connected to the daemon and then
// timed out, reset, or failed mid-flight so the server state is indeterminate.
func (e *ipcCallError) IsUnanswered() bool {
	return e != nil && e.Kind == "unanswered"
}

func asIPCCallError(err error) (*ipcCallError, bool) {
	var ie *ipcCallError
	if errors.As(err, &ie) {
		return ie, true
	}
	return nil, false
}

// adminIPCClient talks to the live daemon's local loopback Admin IPC server.
type adminIPCClient struct {
	addr    string
	token   string
	desc    *adminIPCDescriptor
	fromEnv bool
	timeout time.Duration
}

func newAdminIPCClient(addr, token string, desc *adminIPCDescriptor, fromEnv bool) (*adminIPCClient, error) {
	hostPort, ok := isLoopbackAdminAddr(addr)
	if !ok {
		return nil, fmt.Errorf("refusing non-loopback admin IPC address %q", addr)
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("admin IPC bearer token is empty")
	}
	return &adminIPCClient{
		addr:    hostPort,
		token:   token,
		desc:    desc,
		fromEnv: fromEnv,
		timeout: cliDefaultIPCTimeout,
	}, nil
}

// readAdminIPCDescriptor loads <rootDir>/admin-ipc.json without checking PID liveness.
func readAdminIPCDescriptor(rootDir string) (*adminIPCDescriptor, string, error) {
	path := filepath.Join(rootDir, adminIPCFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, path, err
	}
	var desc adminIPCDescriptor
	if err := json.Unmarshal(raw, &desc); err != nil {
		return nil, path, fmt.Errorf("parse %s: %w", adminIPCFileName, err)
	}
	return &desc, path, nil
}

// isAdminIPCDescriptorAlive verifies that desc refers to a currently running
// process matching its recorded ProcessIdentity (falling back to PID liveness
// only for legacy descriptors without ProcessIdentity).
func isAdminIPCDescriptorAlive(desc *adminIPCDescriptor) bool {
	if desc == nil || desc.PID <= 0 {
		return false
	}
	return processutil.Matches(desc.PID, desc.ProcessIdentity) || (desc.ProcessIdentity == "" && processutil.Alive(desc.PID))
}

// discoverAdminIPC resolves an online Admin IPC client:
//  1. Environment variables INDIRECT_ADMIN_IPC_ADDR + INDIRECT_ADMIN_IPC_TOKEN
//     (used by harness_assistant sessions where admin-ipc.json is sandbox-blocked),
//     unless an explicit --data-dir targets a different installation.
//  2. <root>/admin-ipc.json, strictly verifying descriptor PID + ProcessIdentity
//     BEFORE ever constructing a client or sending the bearer token.
func discoverAdminIPC(paths cliResolvedPaths, explicitDataDir bool) (*adminIPCClient, *adminIPCDescriptor, error) {
	envAddr := strings.TrimSpace(os.Getenv(envAdminIPCAddr))
	envTok := strings.TrimSpace(os.Getenv(envAdminIPCToken))
	useEnv := envAddr != "" && envTok != ""
	if useEnv && explicitDataDir {
		// Do not hijack an explicit --data-dir targeting another directory.
		envRoot := strings.TrimSpace(os.Getenv(envIndirectRootDir))
		envData := strings.TrimSpace(os.Getenv(envIndirectDataDir))
		matches := false
		if envRoot != "" && sameCleanPath(paths.RootDir, envRoot) {
			matches = true
		}
		if envData != "" && sameCleanPath(paths.DataDir, envData) {
			matches = true
		}
		if !matches {
			useEnv = false
		}
	}
	if useEnv {
		cl, err := newAdminIPCClient(envAddr, envTok, nil, true)
		if err != nil {
			return nil, nil, &ipcCallError{Kind: "never_connected", Err: err}
		}
		return cl, nil, nil
	}

	desc, _, err := readAdminIPCDescriptor(paths.RootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, &ipcCallError{Kind: "never_connected", Err: err}
		}
		return nil, nil, &ipcCallError{Kind: "never_connected", Err: err}
	}
	if desc.Version != adminIPCVersion || desc.PID <= 0 || strings.TrimSpace(desc.Addr) == "" || strings.TrimSpace(desc.Token) == "" {
		return nil, desc, &ipcCallError{Kind: "never_connected", Err: fmt.Errorf("invalid admin-ipc.json descriptor")}
	}
	// Security invariant: verify PID + ProcessIdentity BEFORE dialing with the bearer token.
	if !isAdminIPCDescriptorAlive(desc) {
		return nil, desc, &ipcCallError{Kind: "never_connected", Err: fmt.Errorf("daemon pid %d in admin-ipc.json is not alive or identity mismatched", desc.PID)}
	}
	cl, err := newAdminIPCClient(desc.Addr, desc.Token, desc, false)
	if err != nil {
		return nil, desc, &ipcCallError{Kind: "never_connected", Err: err}
	}
	return cl, desc, nil
}

func sameCleanPath(a, b string) bool {
	ca := filepath.Clean(resolvePath(a))
	cb := filepath.Clean(resolvePath(b))
	if abs, err := filepath.Abs(ca); err == nil {
		ca = abs
	}
	if abs, err := filepath.Abs(cb); err == nil {
		cb = abs
	}
	return pathSamePlatform(ca, cb)
}

func (cl *adminIPCClient) doJSON(ctx context.Context, method, path string, reqBody any, respOut any) error {
	if cl == nil {
		return &ipcCallError{Kind: "never_connected", Err: errors.New("daemon is offline")}
	}
	timeout := cl.timeout
	if timeout <= 0 {
		timeout = cliDefaultIPCTimeout
	}
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal IPC request: %w", err)
		}
		bodyReader = bytes.NewReader(raw)
	}

	targetURL := "http://" + cl.addr + path
	req, err := http.NewRequestWithContext(ctx, method, targetURL, bodyReader)
	if err != nil {
		return &ipcCallError{Kind: "never_connected", Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+cl.token)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	var dialed atomic.Bool
	baseDialer := &net.Dialer{Timeout: 3 * time.Second}
	tr := &http.Transport{
		Proxy:             nil, // NEVER send loopback bearer tokens through HTTP_PROXY
		DisableKeepAlives: true,
		DialContext: func(dctx context.Context, network, addr string) (net.Conn, error) {
			conn, derr := baseDialer.DialContext(dctx, network, addr)
			if derr == nil {
				dialed.Store(true)
			}
			return conn, derr
		},
	}
	defer tr.CloseIdleConnections()

	httpClient := &http.Client{Transport: tr}
	resp, err := httpClient.Do(req)
	if err != nil {
		if !dialed.Load() {
			return &ipcCallError{Kind: "never_connected", Err: err}
		}
		return &ipcCallError{Kind: "unanswered", Err: err}
	}
	defer resp.Body.Close()

	rawResp, rerr := io.ReadAll(io.LimitReader(resp.Body, cliMaxIPCResponseBytes+1))
	if rerr != nil {
		return &ipcCallError{Kind: "unanswered", Err: rerr}
	}
	if len(rawResp) > cliMaxIPCResponseBytes {
		return &ipcCallError{Kind: "unanswered", Err: fmt.Errorf("admin IPC response exceeded %d bytes", cliMaxIPCResponseBytes)}
	}

	if resp.StatusCode >= 400 {
		var apiErr adminIPCError
		if json.Unmarshal(rawResp, &apiErr) == nil && (apiErr.Error != "" || apiErr.Code != "" || len(apiErr.Findings) > 0) {
			apiErr.OK = false
			if strings.TrimSpace(apiErr.Error) == "" {
				apiErr.Error = http.StatusText(resp.StatusCode)
			}
			if strings.TrimSpace(apiErr.Code) == "" {
				if resp.StatusCode == http.StatusConflict {
					apiErr.Code = "conflict"
				} else if resp.StatusCode == http.StatusNotFound {
					apiErr.Code = "not_found"
				} else {
					apiErr.Code = "ipc_error"
				}
			}
			if apiErr.ExitCode == 0 {
				apiErr.ExitCode = defaultExitCodeForHTTPStatus(resp.StatusCode, apiErr.Code)
			}
			return &ipcCallError{
				Kind:       "http_error",
				StatusCode: resp.StatusCode,
				APIError:   &apiErr,
			}
		}
		msg := strings.TrimSpace(string(rawResp))
		if msg == "" {
			msg = http.StatusText(resp.StatusCode)
		}
		if len(msg) > 400 {
			msg = msg[:400]
		}
		code := "ipc_error"
		if resp.StatusCode == http.StatusConflict {
			code = "conflict"
		} else if resp.StatusCode == http.StatusNotFound {
			code = "not_found"
		}
		return &ipcCallError{
			Kind:       "http_error",
			StatusCode: resp.StatusCode,
			APIError: &adminIPCError{
				OK:       false,
				Code:     code,
				Error:    redactSecretLine(msg),
				ExitCode: defaultExitCodeForHTTPStatus(resp.StatusCode, code),
			},
		}
	}

	if respOut != nil && len(bytes.TrimSpace(rawResp)) > 0 {
		if err := json.Unmarshal(rawResp, respOut); err != nil {
			return &ipcCallError{Kind: "unanswered", Err: fmt.Errorf("decode IPC response: %w", err)}
		}
	}
	return nil
}

func defaultExitCodeForHTTPStatus(status int, code string) int {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "auth_needed", "setup_needed", "session_active", "active_session", "trust_required", "reapproval_required", "needs_action":
		return 2
	}
	if status == http.StatusConflict || status == http.StatusPreconditionRequired {
		return 2
	}
	return 1
}

type offlineLockPayload struct {
	PID             int    `json:"pid"`
	ProcessIdentity string `json:"processIdentity,omitempty"`
	Nonce           string `json:"nonce"`
	CreatedAt       int64  `json:"createdAt"`
}

// isOfflineLockStale inspects <rootDir>/cli-offline.lock and reports whether it
// belongs to a dead/mismatched process or is a corrupt lock older than the grace age.
func isOfflineLockStale(lockPath string) (stale bool, holderPID int, reason string) {
	raw, rerr := os.ReadFile(lockPath)
	if rerr != nil {
		return false, 0, ""
	}
	var cur offlineLockPayload
	if json.Unmarshal(raw, &cur) == nil && cur.PID > 0 {
		holderPID = cur.PID
		alive := processutil.Matches(cur.PID, cur.ProcessIdentity) || (cur.ProcessIdentity == "" && processutil.Alive(cur.PID))
		if !alive {
			return true, holderPID, fmt.Sprintf("stale %s references dead pid %d", adminIPCOfflineLockName, cur.PID)
		}
		return false, holderPID, ""
	}
	if fi, serr := os.Stat(lockPath); serr == nil && time.Since(fi.ModTime()) > cliStaleLockCorruptAge {
		return true, 0, fmt.Sprintf("corrupt %s older than %s", adminIPCOfflineLockName, cliStaleLockCorruptAge)
	}
	return false, 0, ""
}

// reapStaleOfflineLock atomically renames lockPath aside to a unique stale name
// before deleting it, avoiding TOCTOU unlinking of a concurrent CLI's fresh lock.
func reapStaleOfflineLock(lockPath string) error {
	stalePath := lockPath + ".stale." + randomID8() + randomID8()
	if err := os.Rename(lockPath, stalePath); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := os.Remove(stalePath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// acquireOfflineLock acquires an exclusive cross-platform lock file at
// <rootDir>/cli-offline.lock using atomic O_CREATE|O_EXCL, automatically
// reaping stale locks whose owner PID is no longer alive.
func acquireOfflineLock(rootDir string, timeout time.Duration) (func(), error) {
	if strings.TrimSpace(rootDir) == "" {
		return nil, fmt.Errorf("root directory is required for offline lock")
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return nil, fmt.Errorf("create root directory for lock: %w", err)
	}
	if timeout <= 0 {
		timeout = cliOfflineLockTimeout
	}
	lockPath := filepath.Join(rootDir, adminIPCOfflineLockName)
	nonce := randomID8() + randomID8()
	procID, _ := processutil.Identity(os.Getpid())
	payload, _ := json.Marshal(offlineLockPayload{
		PID:             os.Getpid(),
		ProcessIdentity: procID,
		Nonce:           nonce,
		CreatedAt:       time.Now().UnixMilli(),
	})

	deadline := time.Now().Add(timeout)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_, werr := f.Write(payload)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(lockPath)
				if werr != nil {
					return nil, werr
				}
				return nil, cerr
			}
			unlock := func() {
				if raw, rerr := os.ReadFile(lockPath); rerr == nil {
					var cur offlineLockPayload
					if json.Unmarshal(raw, &cur) == nil && cur.Nonce == nonce {
						_ = os.Remove(lockPath)
					}
				}
			}
			return unlock, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("acquire offline lock: %w", err)
		}

		// Inspect existing lock for stale owner.
		if _, serr := os.Stat(lockPath); os.IsNotExist(serr) {
			continue
		}
		stale, holderPID, _ := isOfflineLockStale(lockPath)
		if stale {
			_ = reapStaleOfflineLock(lockPath)
			continue
		}
		if time.Now().After(deadline) {
			if holderPID > 0 {
				return nil, fmt.Errorf("another offline CLI operation is in progress (pid %d holds %s)", holderPID, adminIPCOfflineLockName)
			}
			return nil, fmt.Errorf("timed out waiting for %s", adminIPCOfflineLockName)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (c *cliContext) failWithFindings(exitCode int, code, msg, nextStep string, findings []any) int {
	if len(findings) == 0 {
		return c.fail(exitCode, code, msg, nextStep)
	}
	if exitCode == 0 {
		exitCode = 1
	}
	cleanMsg := redactSecretLine(msg)
	if c.jsonMode {
		env := adminIPCError{
			OK:       false,
			Code:     code,
			Error:    cleanMsg,
			NextStep: nextStep,
			ExitCode: exitCode,
			Findings: findings,
		}
		_ = c.writeJSON(env)
		if c.brokenPipe {
			return 0
		}
		return exitCode
	}
	_, _ = fmt.Fprintf(c.stderr, "Error (%s): %s\n", code, cleanMsg)
	for _, f := range findings {
		if fm, ok := f.(map[string]any); ok {
			_, _ = fmt.Fprintf(c.stderr, "  - [%v] %v (%v): %v\n", fm["severity"], fm["code"], fm["file"], fm["message"])
		} else {
			_, _ = fmt.Fprintf(c.stderr, "  - %v\n", f)
		}
	}
	if nextStep != "" {
		_, _ = fmt.Fprintf(c.stderr, "Next: %s\n", nextStep)
	}
	return exitCode
}

// handleIPCErrorOrFallback inspects an IPC call error for a CLI command:
//   - If err == nil: returns (false, 0) — caller already succeeded online!
//   - If NeverConnected: returns (true, 0) — safe to execute offline fallback!
//   - If IsUnanswered: NEVER falls back! Emits an explicit error (exit 1) warning
//     the caller to inspect state before retrying.
//   - If HTTP error: emits the daemon's structured adminIPCError with its ExitCode.
func (c *cliContext) handleIPCErrorOrFallback(err error, allowOffline bool) (fallback bool, exitCode int) {
	if err == nil {
		return false, 0
	}
	ie, ok := asIPCCallError(err)
	if !ok {
		return false, c.fail(1, "ipc_error", err.Error(), "Check daemon status with 'indirect-code status'.")
	}
	if ie.NeverConnected() {
		if allowOffline {
			return true, 0
		}
		return false, c.fail(1, "daemon_offline", "daemon is not running", "Start the daemon with 'indirect-code' or run an offline-capable command.")
	}
	if ie.IsUnanswered() {
		return false, c.fail(
			1,
			"ipc_unanswered",
			fmt.Sprintf("daemon accepted the IPC connection but did not finish responding (%v); state may already have changed", ie.Err),
			"Do NOT blindly retry mutations. Inspect current state with 'indirect-code status' or 'indirect-code doctor' first.",
		)
	}
	if ie.APIError != nil {
		errCode := strings.TrimSpace(ie.APIError.Code)
		if errCode == "" {
			if ie.StatusCode == http.StatusConflict {
				errCode = "conflict"
			} else if ie.StatusCode == http.StatusNotFound {
				errCode = "not_found"
			} else {
				errCode = "ipc_error"
			}
		}
		code := ie.APIError.ExitCode
		if code == 0 {
			code = defaultExitCodeForHTTPStatus(ie.StatusCode, errCode)
		}
		return false, c.failWithFindings(code, errCode, ie.APIError.Error, ie.APIError.NextStep, ie.APIError.Findings)
	}
	return false, c.fail(1, "ipc_error", ie.Error(), "")
}

func probeTCPAlive(addr string, timeout time.Duration) bool {
	if strings.TrimSpace(addr) == "" {
		return false
	}
	conn, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// withOfflineWriteLock wraps offline mutations with <root>/cli-offline.lock and
// double-checks that a daemon did not come online right before acquiring the lock.
func (c *cliContext) withOfflineWriteLock(fn func() int) int {
	unlock, err := acquireOfflineLock(c.paths.RootDir, cliOfflineLockTimeout)
	if err != nil {
		return c.fail(2, "offline_lock_busy", err.Error(), "Wait for the other CLI command to finish, then retry.")
	}
	defer unlock()

	// Re-check for a newly started live daemon so offline writes never race it.
	if cl, desc, derr := discoverAdminIPC(c.paths, c.explicitDataDir); derr == nil && cl != nil {
		daemonAlive := false
		if cl.fromEnv {
			// Env IPC vars can outlive a shut-down daemon; probe TCP and check
			// admin-ipc.json liveness before refusing offline fallback.
			if probeTCPAlive(cl.addr, 500*time.Millisecond) {
				daemonAlive = true
			} else if diskDesc, _, rerr := readAdminIPCDescriptor(c.paths.RootDir); rerr == nil && isAdminIPCDescriptorAlive(diskDesc) {
				daemonAlive = true
			}
		} else if desc != nil && isAdminIPCDescriptorAlive(desc) {
			daemonAlive = true
		}
		if daemonAlive {
			return c.fail(2, "daemon_online", "a live daemon became active while acquiring the offline lock", "Re-run the command so it executes safely through the live daemon IPC.")
		}
	}
	return fn()
}
