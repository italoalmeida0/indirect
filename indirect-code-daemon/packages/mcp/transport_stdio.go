package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"indirect/indirect-code-daemon/packages/linereader"
	"indirect/indirect-code-daemon/packages/processutil"
)

const (
	stdioRingMaxLines = 200
	stdioRingMaxBytes = 64 * 1024

	stdioStdinGrace = 1500 * time.Millisecond
	stdioTermGrace  = 2 * time.Second
)

// StdioConfig configures a local child-process stdio MCP transport.
type StdioConfig struct {
	ServerID       string
	Command        string
	Args           []string
	Env            map[string]string
	Cwd            string
	PluginRoot     string
	PluginData     string
	Variables      map[string]string
	PreExpanded    bool
	IsPlugin       bool
	PIDDir         string
	Redact         func(string) string
	TimeoutSeconds int
	OnStderrLine   func(line string)
}

// PIDRecord is persisted at <PIDDir>/<hash>.pid.json (0600) while a stdio MCP
// child is running so SweepOrphanPIDs can safely reap orphaned trees after a
// crash or --update-start SIGKILL.
type PIDRecord struct {
	ServerID  string `json:"serverId"`
	PID       int    `json:"pid"`
	PGID      int    `json:"pgid"`
	Identity  string `json:"identity"`
	StartedAt int64  `json:"startedAt"`
}

// StdioTransport runs a local MCP server over stdin/stdout JSON-RPC lines.
type StdioTransport struct {
	cfg StdioConfig

	mu              sync.Mutex
	cmd             *exec.Cmd
	stdin           io.WriteCloser
	writeMu         sync.Mutex
	pid             int
	pgid            int
	pidFile         string
	procHandle      *osProcHandle
	started         bool
	closing         bool
	closed          bool
	waitDone        chan struct{}
	waitErr         error
	readersWG       sync.WaitGroup
	onUnexpectedEnd func(error)

	stderrRing *stderrRingBuffer
}

// NewStdioTransport constructs a StdioTransport (child starts on Start).
func NewStdioTransport(cfg StdioConfig) *StdioTransport {
	return &StdioTransport{
		cfg:        cfg,
		stderrRing: newStderrRingBuffer(stdioRingMaxLines, stdioRingMaxBytes),
	}
}

// SetOnUnexpectedClose registers a callback invoked if the child exits
// unexpectedly before Close is called.
func (t *StdioTransport) SetOnUnexpectedClose(fn func(error)) {
	t.mu.Lock()
	t.onUnexpectedEnd = fn
	t.mu.Unlock()
}

// StderrTail returns a copy of the bounded, redacted stderr ring buffer.
func (t *StdioTransport) StderrTail() []string {
	if t == nil || t.stderrRing == nil {
		return nil
	}
	return t.stderrRing.Lines()
}

// PID returns the live child PID (0 if not started).
func (t *StdioTransport) PID() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pid
}

// Start spawns the stdio child process and starts its stdout/stderr reader loops.
func (t *StdioTransport) Start(_ context.Context, onMessage MessageHandler) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return ErrClosed
	}
	if t.started {
		t.mu.Unlock()
		return nil
	}
	t.mu.Unlock()

	cmdStr, args, cwd, env, err := prepareStdioLaunch(t.cfg)
	if err != nil {
		return err
	}

	cmd := exec.Command(cmdStr, args...)
	cmd.Dir = cwd
	cmd.Env = env
	configureProcAttr(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("mcp stdio stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("mcp stdio stdout pipe: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("mcp stdio stderr pipe: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("mcp stdio start %q: %w", cmdStr, err)
	}

	pid := cmd.Process.Pid
	pgid := processGroupOf(pid)
	handle, hErr := attachProcOwnership(cmd)
	if hErr != nil {
		// Still proceed with PID/proctable tracking even if Job Object attachment
		// fails in a restricted nested job environment, but log it to stderr ring.
		t.recordStderr(fmt.Sprintf("mcp: process ownership notice: %v", hErr))
	}

	pidFile := writeServerPIDFile(t.cfg.PIDDir, t.cfg.ServerID, pid, pgid)

	waitDone := make(chan struct{})
	t.mu.Lock()
	t.cmd = cmd
	t.stdin = stdin
	t.pid = pid
	t.pgid = pgid
	t.pidFile = pidFile
	t.procHandle = handle
	t.started = true
	t.waitDone = waitDone
	t.mu.Unlock()

	t.readersWG.Add(2)
	go t.readStdout(stdout, onMessage)
	go t.readStderr(stderr)

	go func() {
		// Wait for pipe readers to finish before cmd.Wait (Go exec.Cmd contract).
		t.readersWG.Wait()
		werr := cmd.Wait()
		t.mu.Lock()
		t.waitErr = werr
		closing := t.closing || t.closed
		pf := t.pidFile
		t.pidFile = ""
		cb := t.onUnexpectedEnd
		t.mu.Unlock()
		if pf != "" {
			_ = os.Remove(pf)
		}
		close(waitDone)
		if !closing && cb != nil {
			if werr != nil {
				cb(fmt.Errorf("mcp stdio process exited: %w", werr))
			} else {
				cb(errors.New("mcp stdio process exited unexpectedly (EOF)"))
			}
		}
	}()

	return nil
}

func (t *StdioTransport) readStdout(r io.Reader, onMessage MessageHandler) {
	defer t.readersWG.Done()
	sc := linereader.New(r)
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		if onMessage != nil {
			onMessage([]byte(line))
		}
	}
	if err := sc.Err(); err != nil && !t.isClosing() {
		t.recordStderr(fmt.Sprintf("mcp stdout read error: %v", err))
	}
}

func (t *StdioTransport) readStderr(r io.Reader) {
	defer t.readersWG.Done()
	sc := linereader.New(r)
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		t.recordStderr(line)
	}
}

func (t *StdioTransport) recordStderr(line string) {
	if t.cfg.Redact != nil {
		line = t.cfg.Redact(line)
	}
	t.stderrRing.Push(line)
	if t.cfg.OnStderrLine != nil {
		t.cfg.OnStderrLine(line)
	}
}

func (t *StdioTransport) isClosing() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.closing || t.closed
}

// Send writes one newline-delimited JSON-RPC request frame to stdin.
func (t *StdioTransport) Send(ctx context.Context, _ uint64, _ string, payload []byte) error {
	return t.writeFrame(ctx, payload)
}

// Notify writes one newline-delimited JSON-RPC notification/response frame to stdin.
func (t *StdioTransport) Notify(ctx context.Context, _ string, payload []byte) error {
	return t.writeFrame(ctx, payload)
}

func (t *StdioTransport) writeFrame(ctx context.Context, payload []byte) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	t.mu.Lock()
	if t.closed || t.closing || !t.started || t.stdin == nil {
		t.mu.Unlock()
		return ErrClosed
	}
	stdin := t.stdin
	t.mu.Unlock()

	// Strip embedded newlines so each JSON-RPC message is strictly one line.
	frame := make([]byte, 0, len(payload)+1)
	for _, b := range payload {
		if b == '\n' || b == '\r' {
			frame = append(frame, ' ')
			continue
		}
		frame = append(frame, b)
	}
	frame = append(frame, '\n')

	t.writeMu.Lock()
	defer t.writeMu.Unlock()
	if _, err := stdin.Write(frame); err != nil {
		return fmt.Errorf("mcp stdio write: %w", err)
	}
	return nil
}

// Close shuts down the child gracefully (stdin EOF -> SIGTERM/KillTree -> SIGKILL/KillTree
// on Unix; stdin EOF -> JobObject terminate / taskkill + KillTree on Windows) and removes
// its PID file.
func (t *StdioTransport) Close(_ context.Context) error {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return nil
	}
	t.closing = true
	started := t.started
	stdin := t.stdin
	t.stdin = nil
	pid := t.pid
	pgid := t.pgid
	handle := t.procHandle
	t.procHandle = nil
	waitDone := t.waitDone
	pidFile := t.pidFile
	t.pidFile = ""
	t.mu.Unlock()

	if !started {
		t.mu.Lock()
		t.closed = true
		t.mu.Unlock()
		return nil
	}

	// Step 1: Close stdin (standard MCP graceful EOF shutdown).
	if stdin != nil {
		t.writeMu.Lock()
		_ = stdin.Close()
		t.writeMu.Unlock()
	}

	// Wait briefly for voluntary exit on stdin EOF.
	exited := false
	if waitDone != nil {
		select {
		case <-waitDone:
			exited = true
		case <-time.After(stdioStdinGrace):
		}
	}

	// Step 2: Escalating tree termination + reap if still running (or ensure any
	// detached descendants are reaped even if leader exited).
	if !exited {
		stopProcessTree(pid, pgid, handle, waitDone)
	} else {
		// Leader exited voluntarily; still sweep any surviving group/job descendants.
		cleanupExitedTree(pid, pgid, handle)
	}

	if handle != nil {
		handle.Close()
	}
	if waitDone != nil {
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
		}
	}
	if pidFile != "" {
		_ = os.Remove(pidFile)
	}

	t.mu.Lock()
	t.closed = true
	t.mu.Unlock()
	return nil
}

// ExpandVariables performs single-pass substitution of `${PLUGIN_ROOT}`,
// `${PLUGIN_DATA}` (when allowPluginPaths is true), and `${VAR}` ONLY for keys
// present in vars. Undeclared `${...}` tokens are preserved verbatim and NEVER
// fall back to OS environment variables.
func ExpandVariables(s string, vars map[string]string, pluginRoot, pluginData string, allowPluginPaths bool) string {
	if !strings.Contains(s, "${") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && s[i+1] == '{' {
			end := strings.IndexByte(s[i+2:], '}')
			if end > 0 {
				name := s[i+2 : i+2+end]
				if val, ok := lookupExpandedVar(name, vars, pluginRoot, pluginData, allowPluginPaths); ok {
					b.WriteString(val)
					i = i + 2 + end + 1
					continue
				}
				// Undeclared variable: emit verbatim without re-scanning.
				b.WriteString(s[i : i+2+end+1])
				i = i + 2 + end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

func lookupExpandedVar(name string, vars map[string]string, pluginRoot, pluginData string, allowPluginPaths bool) (string, bool) {
	if allowPluginPaths {
		if name == "PLUGIN_ROOT" && pluginRoot != "" {
			return pluginRoot, true
		}
		if name == "PLUGIN_DATA" && pluginData != "" {
			return pluginData, true
		}
	}
	if vars != nil {
		if v, ok := vars[name]; ok {
			return v, true
		}
	}
	return "", false
}

func prepareStdioLaunch(cfg StdioConfig) (cmdStr string, args []string, cwd string, env []string, err error) {
	allowPluginPaths := cfg.PluginRoot != "" || cfg.PluginData != ""
	if cfg.PreExpanded {
		cmdStr = strings.TrimSpace(cfg.Command)
	} else {
		// Command expands declared variables only (not PLUGIN_ROOT/PLUGIN_DATA unless explicitly allowed;
		// Antigravity Section 4.4 expands ${VAR} in command and ${PLUGIN_ROOT}/${PLUGIN_DATA}/${VAR} in args, cwd, env).
		cmdStr = strings.TrimSpace(ExpandVariables(cfg.Command, cfg.Variables, cfg.PluginRoot, cfg.PluginData, false))
	}
	if cmdStr == "" {
		return "", nil, "", nil, fmt.Errorf("mcp stdio: command is required")
	}

	args = make([]string, len(cfg.Args))
	for i, a := range cfg.Args {
		if cfg.PreExpanded {
			args[i] = a
		} else {
			args[i] = ExpandVariables(a, cfg.Variables, cfg.PluginRoot, cfg.PluginData, allowPluginPaths)
		}
	}

	if err := validateCommandArgsForPlatform(cmdStr, args); err != nil {
		return "", nil, "", nil, err
	}

	if cfg.PreExpanded {
		cwd = strings.TrimSpace(cfg.Cwd)
	} else {
		cwd = strings.TrimSpace(ExpandVariables(cfg.Cwd, cfg.Variables, cfg.PluginRoot, cfg.PluginData, allowPluginPaths))
	}
	if cwd != "" && !filepath.IsAbs(cwd) && cfg.PluginRoot != "" {
		cwd = filepath.Join(cfg.PluginRoot, cwd)
	}
	if cwd == "" && cfg.IsPlugin && cfg.PluginRoot != "" {
		cwd = cfg.PluginRoot
	}

	env = buildStdioEnv(cfg, allowPluginPaths)
	return cmdStr, args, cwd, env, nil
}

func buildStdioEnv(cfg StdioConfig, allowPluginPaths bool) []string {
	env := scrubDaemonEnv(os.Environ())

	// On Windows, default Python/stdio child processes to UTF-8 unless overridden.
	if runtime.GOOS == "windows" {
		env = setEnvDefault(env, "PYTHONUTF8", "1")
		env = setEnvDefault(env, "PYTHONIOENCODING", "utf-8")
	}
	if cfg.PluginRoot != "" {
		env = setEnvVar(env, "PLUGIN_ROOT", cfg.PluginRoot)
	}
	if cfg.PluginData != "" {
		env = setEnvVar(env, "PLUGIN_DATA", cfg.PluginData)
	}
	for k, v := range cfg.Env {
		if strings.TrimSpace(k) == "" {
			continue
		}
		val := v
		if !cfg.PreExpanded {
			val = ExpandVariables(v, cfg.Variables, cfg.PluginRoot, cfg.PluginData, allowPluginPaths)
		}
		env = setEnvVar(env, k, val)
	}
	return env
}

// scrubDaemonEnv strips daemon-internal and gateway secret environment variables
// before passing the inherited environment to a child MCP server.
func scrubDaemonEnv(raw []string) []string {
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := strings.ToUpper(kv[:eq])
		if isScrubbedDaemonEnvKey(key) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func isScrubbedDaemonEnvKey(upperKey string) bool {
	if strings.HasPrefix(upperKey, "INDIRECT_") || strings.HasPrefix(upperKey, "__INDIRECT_") {
		return true
	}
	switch upperKey {
	case "GATEWAY_SECRET", "META_API_KEY", "ADMIN_PASSWORD":
		return true
	}
	return false
}

func envKeyEqual(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func setEnvVar(env []string, key, value string) []string {
	for i, kv := range env {
		if eq := strings.IndexByte(kv, '='); eq > 0 && envKeyEqual(kv[:eq], key) {
			env[i] = key + "=" + value
			return env
		}
	}
	return append(env, key+"="+value)
}

func setEnvDefault(env []string, key, value string) []string {
	for _, kv := range env {
		if eq := strings.IndexByte(kv, '='); eq > 0 && envKeyEqual(kv[:eq], key) {
			return env
		}
	}
	return append(env, key+"="+value)
}

// validateWindowsBatchArgs rejects shell metacharacters when invoking .cmd/.bat
// shims on Windows (preventing cmd.exe argument injection).
func validateWindowsBatchArgs(cmdPath string, args []string) error {
	ext := strings.ToLower(filepath.Ext(cmdPath))
	if ext != ".cmd" && ext != ".bat" {
		return nil
	}
	for _, a := range args {
		if strings.ContainsAny(a, "&|<>^%!\r\n\x00") {
			return fmt.Errorf("mcp stdio: refusing to pass shell metacharacters to Windows batch shim %q (invoke the target binary such as node directly or pass URLs containing '&' via an environment variable)", filepath.Base(cmdPath))
		}
	}
	return nil
}

func writeServerPIDFile(pidDir, serverID string, pid, pgid int) string {
	if strings.TrimSpace(pidDir) == "" || pid <= 0 {
		return ""
	}
	ident, err := processutil.Identity(pid)
	if err != nil || ident == "" {
		return ""
	}
	rec := PIDRecord{
		ServerID:  serverID,
		PID:       pid,
		PGID:      pgid,
		Identity:  ident,
		StartedAt: time.Now().UnixMilli(),
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return ""
	}
	name := sha256Hex(serverID)
	if len(name) > 16 {
		name = name[:16]
	}
	dst := filepath.Join(pidDir, name+".pid.json")
	if err := atomicWriteFile(dst, data, 0o600); err != nil {
		return ""
	}
	return dst
}

// SweepOrphanPIDs scans pidDir for *.pid.json files left behind by a crashed
// or SIGKILLed daemon (e.g. brutal --update-start), verifies process identity
// with processutil.Matches, reaps matching orphan trees, and cleans up stale
// PID files. Returns the number of live orphan trees reaped.
func SweepOrphanPIDs(pidDir string) int {
	if strings.TrimSpace(pidDir) == "" {
		return 0
	}
	entries, err := os.ReadDir(pidDir)
	if err != nil {
		return 0
	}
	reaped := 0
	selfPID := os.Getpid()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".pid.json") {
			continue
		}
		path := filepath.Join(pidDir, e.Name())
		data, rerr := os.ReadFile(path)
		if rerr != nil {
			_ = os.Remove(path)
			continue
		}
		var rec PIDRecord
		if jerr := json.Unmarshal(data, &rec); jerr != nil || rec.PID <= 0 || rec.PID == selfPID {
			_ = os.Remove(path)
			continue
		}
		if processutil.Matches(rec.PID, rec.Identity) {
			reapOrphanProcess(rec.PID, rec.PGID)
			reaped++
		}
		_ = os.Remove(path)
	}
	return reaped
}

// stderrRingBuffer keeps the latest maxLines / maxBytes of redacted stderr lines.
type stderrRingBuffer struct {
	mu       sync.Mutex
	maxLines int
	maxBytes int
	lines    []string
	bytes    int
}

func newStderrRingBuffer(maxLines, maxBytes int) *stderrRingBuffer {
	return &stderrRingBuffer{
		maxLines: maxLines,
		maxBytes: maxBytes,
	}
}

func (r *stderrRingBuffer) Push(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(line) > r.maxBytes {
		start := len(line) - r.maxBytes
		for start < len(line) && !utf8.RuneStart(line[start]) {
			start++
		}
		line = line[start:]
	}
	r.lines = append(r.lines, line)
	r.bytes += len(line)
	for len(r.lines) > r.maxLines || (r.bytes > r.maxBytes && len(r.lines) > 1) {
		r.bytes -= len(r.lines[0])
		r.lines = r.lines[1:]
	}
}

func (r *stderrRingBuffer) Lines() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.lines) == 0 {
		return nil
	}
	out := make([]string, len(r.lines))
	copy(out, r.lines)
	return out
}
