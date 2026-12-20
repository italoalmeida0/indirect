package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"indirect/indirect-code-daemon/packages/agent/tools"
	"indirect/indirect-code-daemon/packages/core"
	"indirect/indirect-code-daemon/packages/plugins"
	"indirect/indirect-code-daemon/packages/processutil"
	"indirect/indirect-code-daemon/packages/provider"
	"indirect/indirect-code-daemon/packages/runner"
)

type brokenPipeWriter struct {
	limit int
	wrote int
}

func (w *brokenPipeWriter) Write(p []byte) (int, error) {
	if w.wrote >= w.limit {
		return 0, syscall.EPIPE
	}
	rem := w.limit - w.wrote
	if len(p) <= rem {
		w.wrote += len(p)
		return len(p), nil
	}
	w.wrote += rem
	return rem, syscall.EPIPE
}

func runTestCLI(t *testing.T, args ...string) (handled bool, exitCode int, stdout, stderr string) {
	t.Helper()
	var outBuf, errBuf bytes.Buffer
	handled, exitCode = runCLIWithIO(args, strings.NewReader(""), &outBuf, &errBuf)
	return handled, exitCode, outBuf.String(), errBuf.String()
}

func seedTestConfig(t *testing.T, dataDir string) *DaemonConfig {
	t.Helper()
	cfg := defaultConfig()
	cfg.Name = "test-host"
	cfg.HostID = "host_123"
	cfg.GatewayURL = "https://gw.example.com"
	cfg.DaemonToken = "super-secret-daemon-token-99999"
	cfg.APIKey = "sk-ant-secret-api-key-1234567890"
	cfg.Settings.HTTPProxy = "http://alice:proxy-secret-pw@proxy.local:8080?token=querysecret123"
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatalf("mkdir dataDir: %v", err)
	}
	if err := saveDaemonConfig(dataDir, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	return cfg
}

func TestCLIRoutingAndEPIPE(t *testing.T) {
	// Daemon/boot/worker/runtime invocations MUST NOT be hijacked.
	nonCLI := [][]string{
		{},
		{"--worker"},
		{"--worker", "--slot", "a"},
		{"--stop"},
		{"--connect", "https://example.com/connect/tok"},
		{"--version"},
		{"--check-only"},
		{"--migrate-only"},
		{"--verify-only"},
		{"--runner"},
		{"--runner-command"},
		{"--sh", "-c", "echo hi"},
		{"--js", "-e", "1+1"},
		{"--data-dir", "/tmp/x"},
		{"--data-dir", "/tmp/x", "--worker"},
		{"--data-dir", "/tmp/x", "--stop"},
		{"--data-dir", "/tmp/x", "--check-only"},
		{"--update-start"},
		{"--update-end"},
	}
	for _, argv := range nonCLI {
		handled, code, _, _ := runTestCLI(t, argv...)
		if handled || code != 0 {
			t.Fatalf("args %v should NOT be handled by CLI, got handled=%v code=%d", argv, handled, code)
		}
	}

	// Recognized CLI commands + leading flags MUST be handled.
	tmp := t.TempDir()
	cliCases := [][]string{
		{"help"},
		{"cli-help"},
		{"--help"},
		{"docs", "list", "--json"},
		{"--data-dir", tmp, "status", "--json"},
		{"--json", "--data-dir", tmp, "paths"},
		{"paths", "skills", "--data-dir", tmp},
		{"session", "--help"},
		{"plugin", "--help"},
		{"skill", "--help"},
		{"project", "--help"},
		{"mcp", "--help"},
		{"config", "--help"},
		{"logs", "--help"},
	}
	for _, argv := range cliCases {
		handled, code, out, errOut := runTestCLI(t, argv...)
		if !handled {
			t.Fatalf("args %v should be handled by CLI", argv)
		}
		if code != 0 {
			t.Fatalf("args %v failed with code=%d stdout=%q stderr=%q", argv, code, out, errOut)
		}
	}

	// EPIPE / broken pipe must exit cleanly with code 0.
	bp := &brokenPipeWriter{limit: 16}
	var errBuf bytes.Buffer
	handled, code := runCLIWithIO([]string{"docs", "overview"}, strings.NewReader(""), bp, &errBuf)
	if !handled || code != 0 {
		t.Fatalf("expected EPIPE to be swallowed cleanly with code 0, got handled=%v code=%d stderr=%q", handled, code, errBuf.String())
	}

	// Non-OK --json responses must emit canonical adminIPCError on stdout.
	handled, code, out, errOut := runTestCLI(t, "docs", "nonexistent-topic", "--json")
	if !handled || code != 1 {
		t.Fatalf("expected exit 1 for unknown doc, got handled=%v code=%d", handled, code)
	}
	if errOut != "" {
		t.Fatalf("expected empty stderr under --json, got %q", errOut)
	}
	var env adminIPCError
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("stdout under --json must be pure JSON, got err=%v out=%q", err, out)
	}
	if env.OK || env.Code != "doc_not_found" || env.ExitCode != 1 || env.NextStep == "" {
		t.Fatalf("unexpected adminIPCError envelope: %+v", env)
	}
}

func TestCLIPathsAndDocs(t *testing.T) {
	root := t.TempDir()
	slotA := filepath.Join(root, "slots", "slot-a")
	if err := os.MkdirAll(slotA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "slots", "active"), []byte("a\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Bare single path lookup.
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "paths", "skills")
	if code != 0 {
		t.Fatalf("paths skills failed: code=%d out=%q", code, out)
	}
	if strings.TrimSpace(out) != filepath.Join(slotA, "skills") {
		t.Fatalf("unexpected skills path: got %q want %q", strings.TrimSpace(out), filepath.Join(slotA, "skills"))
	}

	// JSON map must never contain secret file keys.
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "paths", "--json")
	if code != 0 {
		t.Fatalf("paths --json failed: %d", code)
	}
	if strings.Contains(out, "admin-ipc.json") || strings.Contains(out, "secrets") || strings.Contains(out, "oauth") {
		t.Fatalf("paths --json leaked secret file path: %s", out)
	}

	// Restricted secret path lookup must fail.
	_, code, _, _ = runTestCLI(t, "--data-dir", root, "paths", "secrets", "--json")
	if code != 1 {
		t.Fatalf("expected paths secrets to fail with exit 1, got %d", code)
	}

	// Docs list, outline, and section extraction.
	_, code, out, _ = runTestCLI(t, "docs", "list", "--json")
	if code != 0 {
		t.Fatalf("docs list failed: %d", code)
	}
	var listResp struct {
		OK     bool `json:"ok"`
		Topics []struct {
			Topic string `json:"topic"`
		} `json:"topics"`
	}
	if err := json.Unmarshal([]byte(out), &listResp); err != nil || !listResp.OK || len(listResp.Topics) != 7 {
		t.Fatalf("expected 7 embedded docs topics, got err=%v resp=%+v", err, listResp)
	}

	_, code, out, _ = runTestCLI(t, "docs", "skills", "--outline", "--json")
	if code != 0 {
		t.Fatalf("docs skills --outline failed: %d", code)
	}
	if !strings.Contains(out, "QuickJS Pure Sandbox Limits") || !strings.Contains(out, "Export Schema") {
		t.Fatalf("docs skills --outline missing expected headings: %s", out)
	}

	_, code, out, _ = runTestCLI(t, "docs", "plugins", "--section", "Hooks Schema")
	if code != 0 {
		t.Fatalf("docs plugins --section failed: %d", code)
	}
	if !strings.Contains(out, "SessionStart") || !strings.Contains(out, "PreToolUse") {
		t.Fatalf("docs plugins --section did not extract Hooks Schema: %s", out)
	}
}

func TestCLIRedactConfigAndTailLogs(t *testing.T) {
	root := t.TempDir()
	cfg := seedTestConfig(t, root)
	cfg.MCPServerOverrides = map[string]MCPServerPolicyOverride{}

	red := redactConfigForAdmin(cfg)
	raw, err := json.Marshal(red)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, secret := range []string{
		"super-secret-daemon-token-99999",
		"sk-ant-secret-api-key-1234567890",
		"proxy-secret-pw",
		"querysecret123",
	} {
		if strings.Contains(s, secret) {
			t.Fatalf("redactConfigForAdmin leaked secret %q in: %s", secret, s)
		}
	}
	if red["daemon_token"] != "[REDACTED]" {
		t.Fatalf("expected daemon_token=[REDACTED], got %v", red["daemon_token"])
	}
	if settings, ok := red["settings"].(map[string]any); ok {
		proxyStr, _ := settings["http_proxy"].(string)
		if !strings.Contains(proxyStr, "http://***@proxy.local:8080") || !strings.Contains(proxyStr, "token=[REDACTED]") {
			t.Fatalf("unexpected redacted http_proxy: %q", proxyStr)
		}
	}

	// Verify nested headers redaction via helper directly.
	nested := redactAdminValue("", "", map[string]any{
		"headers": map[string]any{
			"X-Custom-Header": "my-header-secret",
			"Authorization":   "Bearer abc123456789",
		},
		"private_key": "pem-data",
	})
	nestedBytes, _ := json.Marshal(nested)
	if strings.Contains(string(nestedBytes), "my-header-secret") || strings.Contains(string(nestedBytes), "pem-data") {
		t.Fatalf("redactAdminValue leaked header/private_key: %s", string(nestedBytes))
	}

	// Verify tailRedactedLog redacts tokens, URLs, and daemon_token from config.
	logsDir := filepath.Join(root, "logs")
	if err := os.MkdirAll(logsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logContent := strings.Join([]string{
		"2026-01-01 INFO boot ok",
		"2026-01-01 WARN Authorization: Bearer topsecretbearer12345",
		"2026-01-01 WARN proxy https://bob:myproxypass@corp.example.com/path?api_key=xyz987",
		"2026-01-01 WARN leaked token super-secret-daemon-token-99999 here",
		"2026-01-01 INFO ready",
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(logsDir, "daemon.log"), []byte(logContent), 0o600); err != nil {
		t.Fatal(err)
	}

	lines, logPath, err := tailRedactedLog(root, "daemon", 10, "WARN")
	if err != nil {
		t.Fatalf("tailRedactedLog failed: %v", err)
	}
	if !strings.HasSuffix(logPath, "daemon.log") || len(lines) != 3 {
		t.Fatalf("expected 3 WARN lines, got %d (%v)", len(lines), lines)
	}
	joined := strings.Join(lines, "\n")
	for _, secret := range []string{"topsecretbearer12345", "myproxypass", "xyz987", "super-secret-daemon-token-99999"} {
		if strings.Contains(joined, secret) {
			t.Fatalf("tailRedactedLog leaked %q in:\n%s", secret, joined)
		}
	}
}

func TestCLISessionsInspectBackupRepairAndSafeExport(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)
	st := newDiskStore(root)

	sid := "sess_forensic01"
	now := time.Now().UnixMilli()
	rec := &SessionRecord{
		ID:        sid,
		Title:     "Broken Crash Session",
		CWD:       root,
		Status:    "running",
		Model:     "claude-sonnet-4",
		Options:   SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now,
		UpdatedAt: now,
		TurnSeq:   1,
		Turn:      &TurnActivity{StartedAt: now, Status: "running"},
		ApprovalDeadlineUnix: time.Now().Add(10 * time.Minute).Unix(),
		Messages: []provider.Message{
			{
				ID:        "m1",
				Role:      provider.RoleUser,
				TurnIndex: 1,
				Content:   []provider.Content{provider.TextBlock{Text: "Run tests please"}},
			},
			{
				ID:        "m2",
				Role:      provider.RoleAssistant,
				TurnIndex: 1,
				Content: []provider.Content{
					provider.ReasoningBlock{
						Summary:   "Thinking about tests",
						Signature: "SIG_SECRET_CRYPTO_9999",
						Encrypted: "ENC_SECRET_BLOB_8888",
					},
					provider.ToolCallBlock{
						ID:               "call_dangling_1",
						Name:             "bash",
						Arguments:        json.RawMessage(`{"command":"echo hi"}`),
						ThoughtSignature: "TOOL_SIG_SECRET_7777",
					},
				},
			},
		},
	}
	if err := st.checkpointRecordV2(rec); err != nil {
		t.Fatalf("checkpointRecordV2: %v", err)
	}

	// Write a WAL with valid header + torn trailing line.
	headerEvent, _ := json.Marshal(walEvent{
		V:      walVersion,
		Type:   walTypeHeader,
		Header: &walHeader{TurnIndex: 1, StartedAt: now, Prompt: "Run tests please"},
	})
	walBytes := append(headerEvent, '\n')
	walBytes = append(walBytes, []byte(`{"v":1,"type":"msg","msg":{"id":"torn_partial`)...)
	if err := os.WriteFile(st.walPath(sid), walBytes, 0o600); err != nil {
		t.Fatalf("write WAL: %v", err)
	}

	// Write a dead orphan runner state referencing this session.
	deadRunner := &runner.State{
		JobID:           "job_orphan_1",
		SessionID:       sid,
		Kind:            "bash",
		Label:           "echo hi",
		PID:             999999999,
		ProcessIdentity: "dead-identity",
		StartedAt:       now,
		Status:          runner.StatusRunning,
		LogPath:         filepath.Join(runner.OutDir(root), sid+"__job_orphan_1__1.log"),
	}
	if err := runner.WriteState(root, deadRunner); err != nil {
		t.Fatalf("WriteState: %v", err)
	}

	// 1. Inspect detects all issues.
	rep := inspectSessionOnDisk(root, root, sid, false)
	if !rep.Exists || !rep.MetaValid {
		t.Fatalf("expected existing valid meta, got %+v", rep)
	}
	if !rep.WALExists || !rep.WALTornTail || rep.WALCorruptLines != 1 {
		t.Fatalf("expected torn WAL tail (1 corrupt line), got %+v", rep)
	}
	if len(rep.DanglingToolCalls) != 1 || !strings.Contains(rep.DanglingToolCalls[0], "call_dangling_1") {
		t.Fatalf("expected dangling tool call call_dangling_1, got %v", rep.DanglingToolCalls)
	}
	if len(rep.OrphanRunnerStates) != 1 || !strings.Contains(rep.OrphanRunnerStates[0], "job_orphan_1") {
		t.Fatalf("expected orphan runner job_orphan_1, got %v", rep.OrphanRunnerStates)
	}
	if rep.Status != "running" {
		t.Fatalf("expected stuck running status, got %q", rep.Status)
	}

	// 2. Active session repair MUST be refused cleanly.
	activeRes := repairSessionOnDisk(root, root, sid, true, sessionRepairRequest{})
	if activeRes.OK || !strings.Contains(strings.ToLower(activeRes.NextStep), "stop or cancel") {
		t.Fatalf("expected repair refusal for active session, got %+v", activeRes)
	}

	// 3. Dry-run repair MUST NOT touch disk or create backups.
	dryRes := repairSessionOnDisk(root, root, sid, false, sessionRepairRequest{DryRun: true})
	if !dryRes.OK || !dryRes.DryRun || !dryRes.Changed || len(dryRes.Actions) < 3 {
		t.Fatalf("unexpected dry-run repair result: %+v", dryRes)
	}
	if _, err := os.Stat(filepath.Join(root, "backups")); !os.IsNotExist(err) {
		t.Fatalf("dry-run repair must not create backups directory")
	}

	// 4. Real repair backs up, strips torn WAL, closes dangling tool call, resets status.
	fixRes := repairSessionOnDisk(root, root, sid, false, sessionRepairRequest{})
	if !fixRes.OK || !fixRes.Changed || fixRes.BackupDir == "" {
		t.Fatalf("repair failed: %+v", fixRes)
	}
	if _, err := os.Stat(filepath.Join(fixRes.BackupDir, sid+".wal.jsonl")); err != nil {
		t.Fatalf("expected WAL backup inside %s: %v", fixRes.BackupDir, err)
	}

	// Re-inspect: WAL removed, status idle, dangling tool closed!
	post := inspectSessionOnDisk(root, root, sid, false)
	if post.WALExists || post.Status != "idle" || len(post.DanglingToolCalls) != 0 {
		t.Fatalf("expected clean session post-repair, got %+v", post)
	}
	loaded, err := st.loadSession(sid)
	if err != nil {
		t.Fatalf("loadSession post-repair: %v", err)
	}
	foundSynthetic := false
	for _, m := range loaded.Messages {
		for _, c := range m.Content {
			if tr, ok := c.(provider.ToolResultBlock); ok && tr.CallID == "call_dangling_1" && tr.IsError {
				for _, inner := range tr.Content {
					if tb, ok := inner.(provider.TextBlock); ok && strings.Contains(tb.Text, "TOOL_OUTCOME_UNKNOWN") {
						foundSynthetic = true
					}
				}
			}
		}
	}
	if !foundSynthetic {
		t.Fatalf("expected synthetic TOOL_OUTCOME_UNKNOWN tool_result for call_dangling_1")
	}

	// 5. Safe export strips thinking signatures and wraps transcript text in data framing.
	_, code, expOut, _ := runTestCLI(t, "--data-dir", root, "sessions", "export", sid, "--format", "json")
	if code != 0 {
		t.Fatalf("sessions export failed: code=%d out=%q", code, expOut)
	}
	for _, sig := range []string{"SIG_SECRET_CRYPTO_9999", "ENC_SECRET_BLOB_8888", "TOOL_SIG_SECRET_7777"} {
		if strings.Contains(expOut, sig) {
			t.Fatalf("sessions export leaked thinking signature %q", sig)
		}
	}
	if !strings.Contains(expOut, "<<<TRANSCRIPT_DATA") {
		t.Fatalf("sessions export missing quoted-data transcript framing")
	}
}

func TestCLIDoctorDryRunAndFix(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)
	st := newDiskStore(root)

	// 1. Seed a broken skill file (QuickJS syntax error).
	sDir := skillsDir(root)
	if err := os.MkdirAll(sDir, 0o700); err != nil {
		t.Fatal(err)
	}
	brokenSkillPath := filepath.Join(sDir, "broken.js")
	if err := os.WriteFile(brokenSkillPath, []byte(`export default { name: "broken",`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed a session with torn WAL tail + stuck running status.
	sid := "sess_doc01"
	now := time.Now().UnixMilli()
	if err := st.checkpointRecordV2(&SessionRecord{
		ID: sid, Title: "Doc Session", CWD: root, Status: "running",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now, UpdatedAt: now, TurnSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}
	hdr, _ := json.Marshal(walEvent{V: walVersion, Type: walTypeHeader, Header: &walHeader{TurnIndex: 1, StartedAt: now}})
	if err := os.WriteFile(st.walPath(sid), append(append(hdr, '\n'), []byte(`{"broken_tail`)...), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Seed an orphan dead runner state + GC-exempt runners/out log.
	outLog := filepath.Join(runner.OutDir(root), sid+"__job_doc_dead__1.log")
	if err := os.MkdirAll(filepath.Dir(outLog), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outLog, []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runner.WriteState(root, &runner.State{
		JobID: "job_doc_dead", SessionID: sid, Kind: "bash", Label: "sleep",
		PID: 999999998, ProcessIdentity: "dead", StartedAt: now,
		Status: runner.StatusRunning, LogPath: outLog,
	}); err != nil {
		t.Fatal(err)
	}

	// Run doctor --json: fail checks MUST sort before warning, which MUST sort before ok.
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "doctor", "--json")
	if code != 1 {
		t.Fatalf("expected doctor exit 1 with broken skill, got %d out=%s", code, out)
	}
	if strings.Contains(out, "super-secret-daemon-token-99999") {
		t.Fatalf("doctor output leaked daemon_token!")
	}
	var rep doctorReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal doctorReport: %v", err)
	}
	if rep.OverallStatus != "fail" || len(rep.Checks) != 6 {
		t.Fatalf("expected 6 checks and overall fail, got status=%s count=%d", rep.OverallStatus, len(rep.Checks))
	}
	for i := 1; i < len(rep.Checks); i++ {
		if doctorStatusRank(rep.Checks[i-1].Status) > doctorStatusRank(rep.Checks[i].Status) {
			t.Fatalf("checks not sorted fail -> warning -> ok: %+v", rep.Checks)
		}
	}
	if rep.Checks[0].ID != "skills" || rep.Checks[0].Status != "fail" {
		t.Fatalf("expected broken skills check to sort first as fail, got %+v", rep.Checks[0])
	}

	// Run doctor --dry-run --fix --json: MUST NOT create backups or delete orphan runner.
	_, _, dryOut, _ := runTestCLI(t, "--data-dir", root, "doctor", "--dry-run", "--fix", "--json")
	var dryRep doctorReport
	if err := json.Unmarshal([]byte(dryOut), &dryRep); err != nil {
		t.Fatalf("unmarshal dry doctor: %v", err)
	}
	if dryRep.BackupDir != "" || len(dryRep.AppliedFixes) != 0 {
		t.Fatalf("dry-run must not apply fixes or create backup dir: %+v", dryRep)
	}
	if _, err := os.Stat(filepath.Join(root, "backups")); !os.IsNotExist(err) {
		t.Fatalf("dry-run must not create backups dir")
	}

	// Run doctor --fix --json: applies safe repairs, creates backup, preserves broken user skill & runners/out log!
	_, _, fixOut, _ := runTestCLI(t, "--data-dir", root, "doctor", "--fix", "--json")
	var fixRep doctorReport
	if err := json.Unmarshal([]byte(fixOut), &fixRep); err != nil {
		t.Fatalf("unmarshal fix doctor: %v", err)
	}
	if fixRep.BackupDir == "" || len(fixRep.AppliedFixes) == 0 {
		t.Fatalf("expected BackupDir and AppliedFixes on doctor --fix, got %+v", fixRep)
	}
	if _, err := os.Stat(fixRep.BackupDir); err != nil {
		t.Fatalf("expected BackupDir to exist on disk: %v", err)
	}
	if _, err := os.Stat(brokenSkillPath); err != nil {
		t.Fatalf("doctor --fix must NEVER delete user skill files: %v", err)
	}
	if _, err := os.Stat(outLog); err != nil {
		t.Fatalf("doctor --fix must NEVER delete GC-exempt runners/out logs: %v", err)
	}
	if _, err := os.Stat(runner.StatePath(root, "job_doc_dead")); !os.IsNotExist(err) {
		t.Fatalf("expected dead orphan runner state to be cleaned up")
	}
	postSess := inspectSessionOnDisk(root, root, sid, false)
	if postSess.Status != "idle" || postSess.WALExists {
		t.Fatalf("expected session %s repaired to idle without torn WAL, got %+v", sid, postSess)
	}
}

func TestCLISkillsBuiltinValidateAndCRUD(t *testing.T) {
	root := t.TempDir()

	// 1. skills builtin build prints exact embedded source.
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "skills", "builtin", "build")
	if code != 0 || !strings.Contains(out, `skill:agentic_base`) || !strings.Contains(out, `name: "build"`) {
		t.Fatalf("skills builtin build failed: code=%d out=%q", code, out)
	}

	// 2. skills validate valid JS skill importing builtin.
	validPath := filepath.Join(t.TempDir(), "my_reviewer.js")
	validSrc := `import base from "skill:agentic_base";
export default {
  ...base,
  name: "my-reviewer",
  description: "Read-only code review.",
  usable: "ask",
  mode: "agentic",
  permissions: { ...base.permissions, edit: "deny", write: "deny" },
  body: "Review carefully.\n" + base.body,
};
`
	if err := os.WriteFile(validPath, []byte(validSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "skills", "validate", validPath, "--json")
	if code != 0 || !strings.Contains(out, `"valid": true`) {
		t.Fatalf("expected valid skill to pass, code=%d out=%s", code, out)
	}

	// 3. Syntax error fails.
	synPath := filepath.Join(t.TempDir(), "bad_syntax.js")
	_ = os.WriteFile(synPath, []byte(`export default { name: "x",`), 0o600)
	_, code, _, _ = runTestCLI(t, "--data-dir", root, "skills", "validate", synPath, "--json")
	if code != 1 {
		t.Fatalf("expected syntax error skill to exit 1, got %d", code)
	}

	// 4. Builtin shadow fails.
	shadowPath := filepath.Join(t.TempDir(), "custom_shadow.js")
	_ = os.WriteFile(shadowPath, []byte(`export default { name: "build", description: "shadow", body: "x" };`), 0o600)
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "skills", "validate", shadowPath, "--json")
	if code != 1 || !strings.Contains(out, "reserved") {
		t.Fatalf("expected builtin shadow skill to exit 1 with reserved error, got code=%d out=%s", code, out)
	}

	// 5. Function export rejected by QuickJS plain-data snapshot boundary.
	fnPath := filepath.Join(t.TempDir(), "bad_fn.js")
	_ = os.WriteFile(fnPath, []byte(`export default { name: "bad-fn", description: "x", body: () => "nope" };`), 0o600)
	_, code, _, _ = runTestCLI(t, "--data-dir", root, "skills", "validate", fnPath, "--json")
	if code != 1 {
		t.Fatalf("expected function export skill to exit 1, got %d", code)
	}

	// 6. Create + delete round-trip + builtin delete refusal.
	_, code, _, errOut := runTestCLI(t, "--data-dir", root, "skills", "create", "my_reviewer", "--file", validPath, "--json")
	if code != 0 {
		t.Fatalf("skills create failed: code=%d err=%s", code, errOut)
	}
	_, code, _, _ = runTestCLI(t, "--data-dir", root, "skills", "delete", "build", "--yes", "--json")
	if code != 1 {
		t.Fatalf("expected deleting builtin skill to fail with exit 1, got %d", code)
	}
	_, code, _, _ = runTestCLI(t, "--data-dir", root, "skills", "delete", "my_reviewer", "--yes", "--json")
	if code != 0 {
		t.Fatalf("skills delete failed: code=%d", code)
	}
}

func TestCLIPluginsScaffoldValidateRoundTrip(t *testing.T) {
	root := t.TempDir()
	plugDir := filepath.Join(t.TempDir(), "demo-helper")

	// Scaffold a full plugin with skill, hook, mcp, and rule.
	_, code, out, errOut := runTestCLI(t, "--data-dir", root, "plugins", "scaffold", "demo-helper",
		"--dir", plugDir, "--with-skill", "--with-hook", "--with-mcp", "--with-rule", "--json")
	if code != 0 {
		t.Fatalf("plugins scaffold failed: code=%d out=%s err=%s", code, out, errOut)
	}

	// Strict validation must pass cleanly.
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "plugins", "validate", plugDir, "--strict", "--json")
	if code != 0 || !strings.Contains(out, `"valid": true`) {
		t.Fatalf("expected scaffolded plugin to validate cleanly, code=%d out=%s", code, out)
	}

	// Injecting a broken QuickJS skill inside the plugin must fail validation!
	badSkill := filepath.Join(plugDir, "skills", "broken_mod.js")
	_ = os.WriteFile(badSkill, []byte(`export default { name: "broken", description: "x", body: () => "bad" };`), 0o600)
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "plugins", "validate", plugDir, "--json")
	if code != 1 || !strings.Contains(out, "invalid_skill") {
		t.Fatalf("expected broken plugin skill to fail validation, code=%d out=%s", code, out)
	}
	_ = os.Remove(badSkill)

	// Injecting a reserved builtin stem collision inside the plugin must fail validation!
	collisionSkill := filepath.Join(plugDir, "skills", "build.js")
	_ = os.WriteFile(collisionSkill, []byte(`export default { name: "build", description: "x", body: "hi" };`), 0o600)
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "plugins", "validate", plugDir, "--json")
	if code != 1 || !strings.Contains(out, "reserved_builtin_collision") {
		t.Fatalf("expected reserved builtin collision to fail validation, code=%d out=%s", code, out)
	}
	_ = os.Remove(collisionSkill)

	// Injecting dangerous env var in mcp_config.json must fail validation!
	_ = os.WriteFile(filepath.Join(plugDir, "mcp_config.json"), []byte(`{"mcpServers":{"bad":{"command":"node","env":{"LD_PRELOAD":"/tmp/x.so"}}}}`), 0o600)
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "plugins", "validate", plugDir, "--json")
	if code != 1 || !strings.Contains(out, "dangerous_mcp_env") {
		t.Fatalf("expected dangerous MCP env var to fail plugin validation, code=%d out=%s", code, out)
	}
}

func TestCLIConfigAndMCPGuards(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)

	// Protected config keys MUST be refused.
	for _, key := range []string{"daemon_token", "daemonToken", "gateway_url", "host_id", "api_key"} {
		_, code, _, _ := runTestCLI(t, "--data-dir", root, "config", "set", key, "hacked", "--json")
		if code != 1 {
			t.Fatalf("expected config set %s to be refused, got code=%d", key, code)
		}
	}

	// Editable setting works offline with backup.
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "config", "set", "settings.reasoning", "high", "--json")
	if code != 0 || !strings.Contains(out, `"value": "high"`) {
		t.Fatalf("config set settings.reasoning failed: code=%d out=%s", code, out)
	}

	// MCP add rejects dangerous env vars, legacy SSE, and ambiguous transport.
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "mcp", "add", "evil", "--env", "LD_PRELOAD=/tmp/x.so", "--", "node", "s.js")
	if code != 1 || !strings.Contains(out, "dangerous_env") {
		t.Fatalf("expected LD_PRELOAD to be rejected, code=%d out=%s", code, out)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "mcp", "add", "legacy", "--transport", "sse", "--url", "https://example.com/sse")
	if code != 1 || !strings.Contains(out, "legacy_sse_unsupported") {
		t.Fatalf("expected sse transport to be rejected, code=%d out=%s", code, out)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "mcp", "add", "both", "--url", "https://example.com/mcp", "--", "node", "s.js")
	if code != 1 || !strings.Contains(out, "ambiguous_transport") {
		t.Fatalf("expected ambiguous transport to be rejected, code=%d out=%s", code, out)
	}

	// Offline MCP test against a disabled Streamable HTTP server returning 401 MUST probe it and exit 2 (auth_needed)!
	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer authSrv.Close()
	_, code, out, errOut := runTestCLI(t, "--data-dir", root, "--json", "mcp", "add", "oauth_disabled", "--url", authSrv.URL, "--disabled", "--allow-loopback")
	if code != 0 {
		t.Fatalf("mcp add oauth_disabled failed: code=%d out=%s err=%s", code, out, errOut)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "mcp", "test", "oauth_disabled")
	if code != 2 || !strings.Contains(out, "auth_needed") {
		t.Fatalf("expected disabled MCP server returning 401 to exit 2 auth_needed, got code=%d out=%s", code, out)
	}

	// Projects add/list/remove with cascade session purge!
	projDir := filepath.Join(t.TempDir(), "myproj")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "projects", "add", projDir, "--name", "MyProj")
	if code != 0 {
		t.Fatalf("projects add failed: code=%d out=%s", code, out)
	}
	var addProjResp struct {
		OK      bool         `json:"ok"`
		Project ProjectEntry `json:"project"`
	}
	if err := json.Unmarshal([]byte(out), &addProjResp); err != nil || !addProjResp.OK || addProjResp.Project.ID == "" {
		t.Fatalf("unexpected projects add response: %s", out)
	}
	// Seed a session in projDir and verify project removal cascades purgeSession.
	st := newDiskStore(root)
	now := time.Now().UnixMilli()
	if err := st.checkpointRecordV2(&SessionRecord{
		ID: "sess_proj_cascade", Title: "In Proj", CWD: projDir, Status: "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "--json", "projects", "remove", addProjResp.Project.ID, "--yes")
	if code != 0 || !strings.Contains(out, `"purgedSessions": 1`) {
		t.Fatalf("expected projects remove to cascade purge 1 session, got code=%d out=%s", code, out)
	}
	if inspectSessionOnDisk(root, root, "sess_proj_cascade", false).Exists {
		t.Fatalf("expected sess_proj_cascade to be purged on project remove")
	}

	// MCP add preserves trailing `--json` after `--` as an argument to the stdio command!
	_, code, _, errOut = runTestCLI(t, "--data-dir", root, "--json", "mcp", "add", "local_tool", "--", "node", "srv.js", "--json")
	if code != 0 {
		t.Fatalf("mcp add failed: code=%d err=%s", code, errOut)
	}
	rawCfg, err := os.ReadFile(filepath.Join(root, "mcp_config.json"))
	if err != nil {
		t.Fatalf("read mcp_config.json: %v", err)
	}
	if !strings.Contains(string(rawCfg), `"--json"`) {
		t.Fatalf("expected trailing --json arg after '--' to be preserved in mcp_config.json, got:\n%s", string(rawCfg))
	}
}

func TestCLIOnlineIPCAndNeverConnectedVsUnanswered(t *testing.T) {
	// 1. Live online IPC server with matching PID.
	root := t.TempDir()
	seedTestConfig(t, root)
	const secretTok = "test-admin-ipc-token-0123456789"
	var gotAuth atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":      true,
				"online":  true,
				"mode":    "online",
				"pid":     os.Getpid(),
				"version": "v2-test",
			})
		case "/v1/mcps/oauth_srv/test":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":       false,
				"serverId": "oauth_srv",
				"status":   "auth_needed",
				"nextStep": "Sign in via UI",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	addr := strings.TrimPrefix(srv.URL, "http://")
	desc := adminIPCDescriptor{
		Version: adminIPCVersion,
		PID:     os.Getpid(),
		OwnerID: "owner1",
		DataDir: root,
		RootDir: root,
		Addr:    addr,
		Token:   secretTok,
	}
	rawDesc, _ := json.Marshal(desc)
	if err := os.WriteFile(filepath.Join(root, adminIPCFileName), rawDesc, 0o600); err != nil {
		t.Fatal(err)
	}

	_, code, out, _ := runTestCLI(t, "--data-dir", root, "status", "--json")
	if code != 0 || !strings.Contains(out, `"online": true`) {
		t.Fatalf("expected online status via IPC, code=%d out=%s", code, out)
	}
	if got, _ := gotAuth.Load().(string); got != "Bearer "+secretTok {
		t.Fatalf("expected bearer token auth, got %q", got)
	}

	// mcp test returning auth_needed MUST exit with code 2!
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "mcp", "test", "oauth_srv", "--json")
	if code != 2 || !strings.Contains(out, "auth_needed") {
		t.Fatalf("expected exit 2 on auth_needed, got code=%d out=%s", code, out)
	}

	// 2. Dead PID in admin-ipc.json MUST NEVER dial or leak the bearer token!
	deadRoot := t.TempDir()
	var decoyHits atomic.Int32
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer decoy.Close()

	deadDesc := adminIPCDescriptor{
		Version: adminIPCVersion,
		PID:     999999997, // dead PID
		OwnerID: "dead",
		DataDir: deadRoot,
		RootDir: deadRoot,
		Addr:    strings.TrimPrefix(decoy.URL, "http://"),
		Token:   "must-never-be-sent",
	}
	rawDead, _ := json.Marshal(deadDesc)
	_ = os.WriteFile(filepath.Join(deadRoot, adminIPCFileName), rawDead, 0o600)

	_, code, out, _ = runTestCLI(t, "--data-dir", deadRoot, "status", "--json")
	if code != 0 || !strings.Contains(out, `"online": false`) {
		t.Fatalf("expected offline fallback for dead PID descriptor, code=%d out=%s", code, out)
	}
	if decoyHits.Load() != 0 {
		t.Fatalf("SECURITY VIOLATION: CLI dialed dead-PID descriptor and sent bearer token (%d hits)!", decoyHits.Load())
	}

	// 3. Direct neverConnected check against closed loopback port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	clClosed, err := newAdminIPCClient(closedAddr, "tok", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	callErr := clClosed.doJSON(context.Background(), "GET", "/v1/status", nil, nil)
	ie, ok := asIPCCallError(callErr)
	if !ok || !ie.NeverConnected() || ie.IsUnanswered() {
		t.Fatalf("expected NeverConnected=true, IsUnanswered=false for closed port, got %#v", callErr)
	}

	// 4. Unanswered mid-flight drop (accepts TCP, then resets without reply):
	//    MUST report IsUnanswered=true AND MUST NEVER fall back to offline writes!
	unansweredRoot := t.TempDir()
	seedTestConfig(t, unansweredRoot)
	dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			return
		}
		conn, _, err := hj.Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer dropSrv.Close()

	dropAddr := strings.TrimPrefix(dropSrv.URL, "http://")
	clDrop, err := newAdminIPCClient(dropAddr, "tok", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	dropErr := clDrop.doJSON(context.Background(), "POST", "/v1/config", map[string]any{"settings": map[string]any{"reasoning": "high"}}, nil)
	ieDrop, ok := asIPCCallError(dropErr)
	if !ok || !ieDrop.IsUnanswered() || ieDrop.NeverConnected() {
		t.Fatalf("expected IsUnanswered=true, NeverConnected=false for mid-flight reset, got %#v (err=%v)", ieDrop, dropErr)
	}

	// Now exercise via CLI `config set`: MUST fail with ipc_unanswered and MUST NOT modify config.json!
	dropDesc := adminIPCDescriptor{
		Version: adminIPCVersion,
		PID:     os.Getpid(),
		OwnerID: "drop",
		DataDir: unansweredRoot,
		RootDir: unansweredRoot,
		Addr:    dropAddr,
		Token:   "tok",
	}
	rawDropDesc, _ := json.Marshal(dropDesc)
	_ = os.WriteFile(filepath.Join(unansweredRoot, adminIPCFileName), rawDropDesc, 0o600)

	_, code, out, _ = runTestCLI(t, "--data-dir", unansweredRoot, "config", "set", "settings.reasoning", "high", "--json")
	if code != 1 || !strings.Contains(out, "ipc_unanswered") {
		t.Fatalf("expected ipc_unanswered failure on mid-flight reset, got code=%d out=%s", code, out)
	}
	afterCfg, err := loadDaemonConfig(unansweredRoot)
	if err != nil {
		t.Fatal(err)
	}
	if afterCfg.Settings.Reasoning == "high" {
		t.Fatalf("SAFETY VIOLATION: unanswered IPC request fell back to offline mutation and overwrote config.json!")
	}
	_ = errors.New
	_ = io.EOF
}

func TestAdminIPC_ScopedAssistantTokenAndConfigUnset(t *testing.T) {
	env := newPluginsTestEnv(t)
	defer env.close()

	autoUp := true
	cur := env.cfg.load()
	next := *cur
	next.Name = "my-custom-host"
	next.AutoUpdate = &autoUp
	if err := saveDaemonConfig(env.dataDir, &next); err != nil {
		t.Fatal(err)
	}
	env.cfg.store(&next)

	ipc, err := startAdminIPCServer(env.server, env.rootDir, env.dataDir, "a")
	if err != nil {
		t.Fatalf("startAdminIPCServer: %v", err)
	}
	defer ipc.Close()

	// 1. Two distinct tokens: admin token in admin-ipc.json with ProcessIdentity;
	//    assistant token ONLY in memory (currentAdminIPCInfo), NEVER on disk!
	if ipc.token == "" || ipc.assistantToken == "" || ipc.token == ipc.assistantToken {
		t.Fatalf("expected two distinct non-empty tokens")
	}
	info := currentAdminIPCInfo(env.rootDir)
	if !info.Running || info.Token != ipc.token || info.AssistantToken != ipc.assistantToken {
		t.Fatalf("unexpected currentAdminIPCInfo: %+v", info)
	}
	rawDesc, err := os.ReadFile(filepath.Join(env.rootDir, adminIPCFileName))
	if err != nil {
		t.Fatalf("read admin-ipc.json: %v", err)
	}
	if strings.Contains(string(rawDesc), ipc.assistantToken) {
		t.Fatalf("SECURITY VIOLATION: assistantToken was written to admin-ipc.json!")
	}
	var diskDesc adminIPCDescriptor
	if err := json.Unmarshal(rawDesc, &diskDesc); err != nil {
		t.Fatalf("unmarshal admin-ipc.json: %v", err)
	}
	if diskDesc.PID != os.Getpid() || diskDesc.Token != ipc.token {
		t.Fatalf("unexpected admin-ipc.json descriptor: %+v", diskDesc)
	}
	if myID, idErr := processutil.Identity(os.Getpid()); idErr == nil && myID != "" && diskDesc.ProcessIdentity != myID {
		t.Fatalf("admin-ipc.json ProcessIdentity = %q, want %q", diskDesc.ProcessIdentity, myID)
	}

	baseURL := "http://" + ipc.addr
	httpClient := &http.Client{Timeout: 5 * time.Second}
	doReq := func(method, path, token string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, merr := json.Marshal(body)
			if merr != nil {
				t.Fatal(merr)
			}
			rdr = bytes.NewReader(b)
		}
		req, rerr := http.NewRequest(method, baseURL+path, rdr)
		if rerr != nil {
			t.Fatal(rerr)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := httpClient.Do(req)
		if derr != nil {
			t.Fatalf("%s %s failed: %v", method, path, derr)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 2. Scoped assistantToken MUST get 403 forbidden_for_assistant on POST and PATCH
	//    modifying permission_rules, default_access, jail_by_default, or trusted_workspaces.
	forbiddenPayloads := []map[string]any{
		{"settings": map[string]any{"default_access": "full"}},
		{"settings": map[string]any{"jail_by_default": false}},
		{"settings": map[string]any{"sensitive_daemon_read_policy": "allow"}},
		{"settings": map[string]any{"shell_pipe_to_interpreter_policy": "allow"}},
		{"settings": map[string]any{"permission_rules": []tools.PermissionRule{{ID: "r_deny", Effect: "allow", Kind: "exec", Pattern: "echo"}}}},
		{"trusted_workspaces": map[string]any{}},
		{"unset": []string{"default_access"}},
		{"unset": []string{"sensitive_daemon_read_policy"}},
		{"unset": []string{"shell_pipe_to_interpreter_policy"}},
	}
	for _, method := range []string{"POST", "PATCH"} {
		for _, payload := range forbiddenPayloads {
			resp, body := doReq(method, "/v1/config", ipc.assistantToken, payload)
			if resp.StatusCode != http.StatusForbidden {
				t.Fatalf("assistant %s /v1/config %v: status=%d want 403 body=%s", method, payload, resp.StatusCode, string(body))
			}
			var apiErr adminIPCError
			if err := json.Unmarshal(body, &apiErr); err != nil || apiErr.Code != "forbidden_for_assistant" || !strings.Contains(apiErr.NextStep, "Host Settings") {
				t.Fatalf("unexpected assistant 403 envelope: %s", string(body))
			}
		}
	}

	// 2b. Non-ASCII keys (e.g. Unicode long-s \u017f SimpleFold bypass) MUST be rejected with 400 invalid_setting.
	respFold, bodyFold := doReq("POST", "/v1/config", ipc.assistantToken, map[string]any{
		"settings": map[string]any{
			"\u017fen\u017fitive_daemon_read_policy": "allow",
		},
	})
	if respFold.StatusCode != http.StatusBadRequest {
		t.Fatalf("assistant Unicode fold key: status=%d want 400 body=%s", respFold.StatusCode, string(bodyFold))
	}
	if env.cfg.load().Settings.SensitiveDaemonReadPolicy == "allow" {
		t.Fatal("Unicode fold key must NEVER mutate sensitive_daemon_read_policy")
	}

	// 2c. GET /v1/config returns normalized default guard policies ("ask").
	respGet, bodyGet := doReq("GET", "/v1/config", ipc.assistantToken, nil)
	if respGet.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/config failed: status=%d body=%s", respGet.StatusCode, string(bodyGet))
	}
	var gotCfg struct {
		Revision string          `json:"revision"`
		Settings HarnessSettings `json:"settings"`
	}
	if err := json.Unmarshal(bodyGet, &gotCfg); err != nil {
		t.Fatalf("decode GET /v1/config: %v", err)
	}
	if gotCfg.Settings.SensitiveDaemonReadPolicy != "ask" || gotCfg.Settings.ShellPipeToInterpreterPolicy != "ask" {
		t.Fatalf("expected GET /v1/config normalized guard defaults=ask, got %+v", gotCfg.Settings)
	}
	if gotCfg.Revision == "" {
		t.Fatalf("expected non-empty revision from GET /v1/config")
	}

	// 3. Full adminToken SUCCEEDS changing default_access, guard policies, and permission_rules
	//    using expectedRevision directly from GET /v1/config (no normalized vs raw revision mismatch)!
	resp, body := doReq("POST", "/v1/config", ipc.token, map[string]any{
		"expectedRevision": gotCfg.Revision,
		"settings": map[string]any{
			"default_access":                   "ask",
			"sensitive_daemon_read_policy":     "deny",
			"shell_pipe_to_interpreter_policy": "allow",
			"permission_rules": []tools.PermissionRule{
				{ID: "r_read", Effect: "allow", Kind: "tool", Pattern: "read"},
			},
		},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin POST /v1/config failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	if env.cfg.load().Settings.DefaultAccess != "ask" ||
		env.cfg.load().Settings.SensitiveDaemonReadPolicy != "deny" ||
		env.cfg.load().Settings.ShellPipeToInterpreterPolicy != "allow" ||
		len(env.cfg.load().Settings.PermissionRules) != 1 {
		t.Fatalf("admin config update did not persist: %+v", env.cfg.load().Settings)
	}

	// 4. Scoped assistantToken installing a plugin with hooks or stdio MCP MUST install DISABLED!
	hookPlugDir := filepath.Join(t.TempDir(), "hook-plug")
	_, code, out, errOut := runTestCLI(t, "--data-dir", env.rootDir, "plugins", "scaffold", "hook-plug", "--dir", hookPlugDir, "--with-hook", "--json")
	if code != 0 {
		t.Fatalf("scaffold hook-plug failed: code=%d out=%s err=%s", code, out, errOut)
	}
	resp, body = doReq("POST", "/v1/plugins/install", ipc.assistantToken, map[string]any{
		"source":     hookPlugDir,
		"sourceType": "local",
		"scope":      plugins.ScopeGlobal,
		"mode":       "copy",
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("assistant plugin install failed: status=%d body=%s", resp.StatusCode, string(body))
	}
	var instResp map[string]any
	if err := json.Unmarshal(body, &instResp); err != nil {
		t.Fatal(err)
	}
	if instResp["enabled"] != false {
		t.Fatalf("expected assistant-installed hook plugin to be forced disabled, got %+v", instResp)
	}
	if ns, _ := instResp["nextStep"].(string); !strings.Contains(ns, "disabled for safety") {
		t.Fatalf("expected safety nextStep on assistant hook plugin install, got %q", ns)
	}
	if ps, ok := env.cfg.load().Plugins["hook-plug"]; !ok || ps.Enabled == nil || *ps.Enabled {
		t.Fatalf("expected persisted PluginState.Enabled=false for hook-plug, got %+v", ps)
	}

	// 5. Online `config set` does NOT double-nest config.config, and `config unset auto_update` / `config unset name` work online!
	_, code, out, _ = runTestCLI(t, "--data-dir", env.rootDir, "config", "set", "settings.reasoning", "high", "--json")
	if code != 0 {
		t.Fatalf("online config set reasoning failed: code=%d out=%s", code, out)
	}
	var setResp map[string]any
	if err := json.Unmarshal([]byte(out), &setResp); err != nil {
		t.Fatalf("unmarshal config set response: %v out=%s", err, out)
	}
	if setResp["value"] != "high" {
		t.Fatalf("expected top-level value=high, got %+v", setResp)
	}
	if cfgSub, ok := setResp["config"].(map[string]any); ok {
		if _, doubleNested := cfgSub["config"]; doubleNested {
			t.Fatalf("online config set double-nested config.config: %s", out)
		}
	}

	_, code, out, _ = runTestCLI(t, "--data-dir", env.rootDir, "config", "unset", "auto_update", "--json")
	if code != 0 {
		t.Fatalf("online config unset auto_update failed: code=%d out=%s", code, out)
	}
	if env.cfg.load().AutoUpdate != nil {
		t.Fatalf("expected AutoUpdate == nil after online unset, got %v", *env.cfg.load().AutoUpdate)
	}

	_, code, out, _ = runTestCLI(t, "--data-dir", env.rootDir, "config", "unset", "name", "--json")
	if code != 0 {
		t.Fatalf("online config unset name failed: code=%d out=%s", code, out)
	}
	if env.cfg.load().Name != "" {
		t.Fatalf("expected Name == \"\" after online unset, got %q", env.cfg.load().Name)
	}
}

func TestAdminIPC_ProjectsDeleteHomeAndMCPPatchParity(t *testing.T) {
	env := newPluginsTestEnv(t)
	defer env.close()

	ipc, err := startAdminIPCServer(env.server, env.rootDir, env.dataDir, "a")
	if err != nil {
		t.Fatalf("startAdminIPCServer: %v", err)
	}
	defer ipc.Close()

	baseURL := "http://" + ipc.addr
	httpClient := &http.Client{Timeout: 5 * time.Second}
	doReq := func(method, path string, body any) (*http.Response, []byte) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, baseURL+path, rdr)
		req.Header.Set("Authorization", "Bearer "+ipc.token)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, derr := httpClient.Do(req)
		if derr != nil {
			t.Fatalf("%s %s failed: %v", method, path, derr)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	// 1. DELETE /v1/projects/home MUST return HTTP 4xx error (NOT 200 ok:true)!
	resp, body := doReq("DELETE", "/v1/projects/home", nil)
	if resp.StatusCode < 400 {
		t.Fatalf("DELETE /v1/projects/home returned HTTP %d (expected 4xx error): %s", resp.StatusCode, string(body))
	}
	var projErr adminIPCError
	if err := json.Unmarshal(body, &projErr); err != nil || projErr.OK || projErr.Code == "" {
		t.Fatalf("expected structured error on DELETE /v1/projects/home, got: %s", string(body))
	}

	// POST /v1/projects unwraps project object cleanly (no double-wrapping).
	newProjDir := filepath.Join(t.TempDir(), "alpha")
	if err := os.MkdirAll(newProjDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resp, body = doReq("POST", "/v1/projects", map[string]any{"path": newProjDir, "name": "Alpha"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/projects failed: %d %s", resp.StatusCode, string(body))
	}
	var createProjResp struct {
		OK      bool           `json:"ok"`
		Project map[string]any `json:"project"`
	}
	if err := json.Unmarshal(body, &createProjResp); err != nil || !createProjResp.OK || createProjResp.Project["id"] == nil {
		t.Fatalf("POST /v1/projects returned double-wrapped or missing project: %s", string(body))
	}

	// 2. Seed an MCP server with secret env, headers, and timeoutSeconds, then run online `mcp update`!
	mcpCfgPath := filepath.Join(env.rootDir, "mcp_config.json")
	seedMCP := map[string]any{
		"mcpServers": map[string]any{
			"docs_http": map[string]any{
				"serverUrl":      "https://user:secretpass@mcp.example.com/mcp?api_key=urlsecret",
				"headers":        map[string]string{"Authorization": "Bearer super-secret-hdr-999", "X-Keep": "yes"},
				"env":            map[string]string{"API_TOKEN": "secret-env-val-777", "KEEP_ENV": "alive"},
				"timeoutSeconds": 45,
			},
		},
	}
	seedBytes, _ := json.MarshalIndent(seedMCP, "", "  ")
	if err := os.WriteFile(mcpCfgPath, seedBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = env.server.sendPluginsCall(pluginsRefreshMsg{Notify: false}, 5*time.Second)

	// Online `mcp add` with existing name MUST fail (createOnly: true -> 409 already_exists).
	_, code, out, _ := runTestCLI(t, "--data-dir", env.rootDir, "--json", "mcp", "add", "docs_http", "--url", "https://other.example.com/mcp")
	if code == 0 || !strings.Contains(out, "already_exists") {
		t.Fatalf("expected online mcp add duplicate to fail with already_exists, got code=%d out=%s", code, out)
	}

	// PATCH on missing server returns 404 not_found.
	resp, _ = doReq("PATCH", "/v1/mcps/does_not_exist", map[string]any{"config": map[string]any{"timeoutSeconds": 10}})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected PATCH missing MCP server to return 404, got %d", resp.StatusCode)
	}

	// Online `mcp update` adding one header MUST use PATCH and preserve existing env, headers, URL, and timeoutSeconds WITHOUT writing [REDACTED]!
	_, code, out, errOut := runTestCLI(t, "--data-dir", env.rootDir, "--json", "mcp", "update", "docs_http", "--header", "X-Added=new-val")
	if code != 0 {
		t.Fatalf("online mcp update failed: code=%d out=%s err=%s", code, out, errOut)
	}
	afterRaw, err := os.ReadFile(mcpCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	afterStr := string(afterRaw)
	if strings.Contains(afterStr, "[REDACTED]") || strings.Contains(afterStr, "***@") {
		t.Fatalf("CRITICAL BUG: online mcp update wrote redacted placeholder to mcp_config.json:\n%s", afterStr)
	}
	parsedAfter, _ := plugins.ParseMCPConfig(afterRaw, "mcp_config.json", false)
	if parsedAfter == nil {
		t.Fatalf("failed to parse updated mcp_config.json:\n%s", afterStr)
	}
	srv := parsedAfter.MCPServers["docs_http"]
	if srv.TimeoutSeconds != 45 {
		t.Fatalf("expected timeoutSeconds=45 preserved, got %d", srv.TimeoutSeconds)
	}
	if srv.Env["API_TOKEN"] != "secret-env-val-777" || srv.Env["KEEP_ENV"] != "alive" {
		t.Fatalf("expected existing env preserved, got %+v", srv.Env)
	}
	if srv.Headers["Authorization"] != "Bearer super-secret-hdr-999" || srv.Headers["X-Keep"] != "yes" || srv.Headers["X-Added"] != "new-val" {
		t.Fatalf("expected existing headers preserved + X-Added merged, got %+v", srv.Headers)
	}
	if srv.ServerURL != "https://user:secretpass@mcp.example.com/mcp?api_key=urlsecret" {
		t.Fatalf("expected original serverUrl preserved, got %q", srv.ServerURL)
	}

	// 3. Online `plugins install` on invalid plugin surfaces structured Findings in CLI --json!
	badPlugDir := filepath.Join(t.TempDir(), "bad-plug")
	if err := os.MkdirAll(badPlugDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badPlugDir, "plugin.json"), []byte(`{"name": "INVALID NAME WITH SPACES"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", env.rootDir, "plugins", "install", badPlugDir, "--json")
	if code == 0 {
		t.Fatalf("expected invalid plugin install to fail, got code=0 out=%s", out)
	}
	var badPlugErr adminIPCError
	if err := json.Unmarshal([]byte(out), &badPlugErr); err != nil || len(badPlugErr.Findings) == 0 {
		t.Fatalf("expected structured findings on online plugin install failure, got: %s", out)
	}

	// 4. Online GET /v1/sessions query params (?status=&all=&limit=) and GET /v1/sessions/{id}?limit=1!
	st := newDiskStore(env.dataDir)
	now := time.Now().UnixMilli()
	_ = st.checkpointRecordV2(&SessionRecord{
		ID: "sess_q_main", Title: "Main Idle", CWD: env.rootDir, Status: "idle",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now, UpdatedAt: now + 100,
		Messages: []provider.Message{
			{ID: "m1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "first"}}},
			{ID: "m2", Role: provider.RoleAssistant, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "second"}}},
		},
	})
	_ = st.checkpointRecordV2(&SessionRecord{
		ID: "sess_q_child", Title: "Child Sub", CWD: env.rootDir, Status: "running",
		SessionKind: SessionKindSubagent,
		Options:     SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt:   now, UpdatedAt: now + 200,
	})
	resp, body = doReq("GET", "/v1/sessions?status=running&all=true&limit=1", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "sess_q_child") || strings.Contains(string(body), "sess_q_main") {
		t.Fatalf("unexpected GET /v1/sessions?status=running&all=true&limit=1 response: %d %s", resp.StatusCode, string(body))
	}
	resp, body = doReq("GET", "/v1/sessions/sess_q_main?limit=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/sessions/sess_q_main?limit=1 failed: %d %s", resp.StatusCode, string(body))
	}
	var showResp struct {
		OK           bool             `json:"ok"`
		TotalMsgs    int              `json:"totalMsgs"`
		ShownFromIdx int              `json:"shownFromIdx"`
		Messages     []cliSafeMessage `json:"messages"`
	}
	if err := json.Unmarshal(body, &showResp); err != nil || !showResp.OK || showResp.TotalMsgs != 2 || showResp.ShownFromIdx != 1 || len(showResp.Messages) != 1 || showResp.Messages[0].ID != "m2" {
		t.Fatalf("unexpected paginated GET /v1/sessions/{id}?limit=1 response: %+v raw=%s", showResp, string(body))
	}
}

func TestCLIRepairDanglingToolPlacementCompactionAndInteriorWAL(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)
	st := newDiskStore(root)
	now := time.Now().UnixMilli()

	// 1. Dangling tool call before compaction boundary is ignored; dangling call
	//    after compaction boundary gets synthetic RoleTool inserted IMMEDIATELY
	//    after its originating assistant message (NOT at the end of Messages)!
	sid := "sess_place01"
	rec := &SessionRecord{
		ID:        sid,
		Title:     "Placement Session",
		CWD:       root,
		Status:    "idle",
		Model:     "claude-sonnet-4",
		Options:   SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now,
		UpdatedAt: now,
		TurnSeq:   2,
		Compaction: &core.CompactionState{
			PreviousSummary: "Summary of turn 1",
			KeepFrom:        2,
		},
		Messages: []provider.Message{
			{ID: "pre_u", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "old prompt"}}},
			{
				ID: "pre_a", Role: provider.RoleAssistant, TurnIndex: 1,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "call_pre_compaction", Name: "bash", Arguments: json.RawMessage(`{}`)},
				},
			},
			{ID: "post_u1", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "run step"}}},
			{
				ID: "post_a1", Role: provider.RoleAssistant, TurnIndex: 2,
				Content: []provider.Content{
					provider.ToolCallBlock{ID: "call_post_mid", Name: "bash", Arguments: json.RawMessage(`{"command":"ls"}`)},
				},
			},
			{ID: "post_u2", Role: provider.RoleUser, TurnIndex: 2, Content: []provider.Content{provider.TextBlock{Text: "follow-up message"}}},
		},
	}
	if err := st.checkpointRecordV2(rec); err != nil {
		t.Fatalf("checkpointRecordV2: %v", err)
	}

	rep := inspectSessionOnDisk(root, root, sid, false)
	if len(rep.DanglingToolCalls) != 1 || !strings.Contains(rep.DanglingToolCalls[0], "call_post_mid") {
		t.Fatalf("expected ONLY post-compaction call_post_mid dangling, got %v", rep.DanglingToolCalls)
	}

	fixRes := repairSessionOnDisk(root, root, sid, false, sessionRepairRequest{CloseDanglingTools: true})
	if !fixRes.OK || !fixRes.Changed {
		t.Fatalf("repairSessionOnDisk failed: %+v", fixRes)
	}
	loaded, err := st.loadSession(sid)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Messages) != 6 {
		t.Fatalf("expected 6 messages after inserting 1 synthetic RoleTool, got %d", len(loaded.Messages))
	}
	// Index 3 is post_a1; index 4 MUST be our synthetic RoleTool for call_post_mid; index 5 MUST be post_u2!
	if loaded.Messages[3].ID != "post_a1" {
		t.Fatalf("expected index 3 = post_a1, got %s", loaded.Messages[3].ID)
	}
	if loaded.Messages[4].Role != provider.RoleTool {
		t.Fatalf("expected index 4 to be synthetic RoleTool immediately after post_a1, got role=%s id=%s", loaded.Messages[4].Role, loaded.Messages[4].ID)
	}
	if loaded.Messages[5].ID != "post_u2" {
		t.Fatalf("expected index 5 = post_u2 (after synthetic RoleTool), got %s", loaded.Messages[5].ID)
	}
	matchedMid := false
	for _, blk := range loaded.Messages[4].Content {
		if tr, ok := blk.(provider.ToolResultBlock); ok && tr.CallID == "call_post_mid" {
			matchedMid = true
		}
	}
	if !matchedMid {
		t.Fatalf("synthetic RoleTool at index 4 did not close call_post_mid: %+v", loaded.Messages[4].Content)
	}

	// 2. Interior corrupt WAL line MUST be refused cleanly (never silently dropped)!
	sidInt := "sess_wal_int01"
	if err := st.checkpointRecordV2(&SessionRecord{
		ID: sidInt, Title: "Interior WAL", CWD: root, Status: "running",
		Options: SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now, UpdatedAt: now, TurnSeq: 1,
	}); err != nil {
		t.Fatal(err)
	}
	hdrBytes, _ := json.Marshal(walEvent{V: walVersion, Type: walTypeHeader, Header: &walHeader{TurnIndex: 1, StartedAt: now}})
	titleBytes, _ := json.Marshal(walEvent{V: walVersion, Type: walTypeTitle, Title: "Later Event"})
	interiorWAL := bytes.Join([][]byte{hdrBytes, []byte(`{"v":1,"type":"msg",CORRUPT_INTERIOR`), titleBytes}, []byte("\n"))
	interiorWAL = append(interiorWAL, '\n')
	walPath := st.walPath(sidInt)
	if err := os.WriteFile(walPath, interiorWAL, 0o600); err != nil {
		t.Fatal(err)
	}

	intRep := inspectSessionOnDisk(root, root, sidInt, false)
	if intRep.WALCorruptLines != 1 || intRep.WALTornTail {
		t.Fatalf("expected 1 interior corrupt WAL line with WALTornTail=false, got %+v", intRep)
	}
	intFix := repairSessionOnDisk(root, root, sidInt, false, sessionRepairRequest{DropCorruptTail: true})
	if intFix.OK || intFix.Code != "wal_interior_corrupt" {
		t.Fatalf("expected interior WAL repair to be refused with wal_interior_corrupt, got %+v", intFix)
	}
	afterWAL, err := os.ReadFile(walPath)
	if err != nil || !bytes.Equal(afterWAL, interiorWAL) {
		t.Fatalf("refused interior WAL repair must leave WAL untouched on disk")
	}
}

func TestCLIDoctorNoAdminIPCBackupLegacyRunnerAndOfflineLock(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)
	now := time.Now().UnixMilli()

	// 1. Seed stale admin-ipc.json (dead PID + secret bearer token).
	staleIPC := adminIPCDescriptor{
		Version: adminIPCVersion,
		PID:     999999996,
		OwnerID: "dead-owner",
		DataDir: root,
		RootDir: root,
		Addr:    "127.0.0.1:49999",
		Token:   "ipc-bearer-token-must-never-be-backed-up",
	}
	rawIPC, _ := json.Marshal(staleIPC)
	ipcPath := filepath.Join(root, adminIPCFileName)
	if err := os.WriteFile(ipcPath, rawIPC, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Seed stale cli-offline.lock (dead PID).
	staleLock, _ := json.Marshal(offlineLockPayload{PID: 999999995, Nonce: "deadnonce", CreatedAt: now})
	lockPath := filepath.Join(root, adminIPCOfflineLockName)
	if err := os.WriteFile(lockPath, staleLock, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Seed a LIVE legacy runner state file WITHOUT ProcessIdentity (current PID!).
	liveLegacyRunner := &runner.State{
		JobID:           "job_live_legacy",
		SessionID:       "sess_legacy",
		Kind:            "bash",
		Label:           "live legacy",
		PID:             os.Getpid(),
		ProcessIdentity: "", // legacy state file without ProcessIdentity
		StartedAt:       now,
		Status:          runner.StatusRunning,
		LogPath:         filepath.Join(runner.OutDir(root), "sess_legacy__job_live_legacy__1.log"),
	}
	if err := runner.WriteState(root, liveLegacyRunner); err != nil {
		t.Fatal(err)
	}

	// Run doctor --fix --json.
	_, _, fixOut, _ := runTestCLI(t, "--data-dir", root, "doctor", "--fix", "--json")
	var fixRep doctorReport
	if err := json.Unmarshal([]byte(fixOut), &fixRep); err != nil {
		t.Fatalf("unmarshal doctor --fix report: %v out=%s", err, fixOut)
	}

	// admin-ipc.json MUST be removed AND MUST NEVER be copied into backups/!
	if _, err := os.Stat(ipcPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale admin-ipc.json to be removed, stat err=%v", err)
	}
	backupsRoot := filepath.Join(root, "backups")
	if _, err := os.Stat(backupsRoot); err == nil {
		_ = filepath.Walk(backupsRoot, func(p string, info os.FileInfo, werr error) error {
			if werr == nil && !info.IsDir() && info.Name() == adminIPCFileName {
				t.Fatalf("SECURITY VIOLATION: doctor --fix copied admin-ipc.json into backups at %s!", p)
			}
			return nil
		})
	}

	// Live legacy runner (empty ProcessIdentity, alive PID) MUST be preserved!
	if _, err := os.Stat(runner.StatePath(root, "job_live_legacy")); err != nil {
		t.Fatalf("doctor --fix erroneously deleted live legacy runner state without ProcessIdentity: %v", err)
	}

	// Stale cli-offline.lock MUST be reaped!
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("expected stale cli-offline.lock to be removed after doctor --fix")
	}

	// 4. ProcessIdentity mismatch on live PID MUST prevent dialing decoy server!
	var decoyHits atomic.Int32
	decoy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoyHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer decoy.Close()
	mismatchDesc := adminIPCDescriptor{
		Version:         adminIPCVersion,
		PID:             os.Getpid(),
		ProcessIdentity: "wrong-process-identity-from-recycled-pid",
		OwnerID:         "mismatched",
		DataDir:         root,
		RootDir:         root,
		Addr:            strings.TrimPrefix(decoy.URL, "http://"),
		Token:           "must-not-be-sent",
	}
	rawMis, _ := json.Marshal(mismatchDesc)
	_ = os.WriteFile(ipcPath, rawMis, 0o600)
	if cl, _, derr := discoverAdminIPC(cliResolvedPaths{RootDir: root, DataDir: root}, false); derr == nil || cl != nil {
		t.Fatalf("expected discoverAdminIPC to reject mismatched ProcessIdentity")
	}
	if decoyHits.Load() != 0 {
		t.Fatalf("SECURITY VIOLATION: dialed decoy despite ProcessIdentity mismatch")
	}
	_ = os.Remove(ipcPath)

	// 5. Stale INDIRECT_ADMIN_IPC_ADDR env var pointing at a closed port MUST NOT deadlock offline writes!
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	t.Setenv(envAdminIPCAddr, closedAddr)
	t.Setenv(envAdminIPCToken, "stale-env-token")
	t.Setenv(envIndirectRootDir, root)
	t.Setenv(envIndirectDataDir, root)
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "config", "set", "settings.reasoning", "low", "--json")
	if code != 0 || !strings.Contains(out, `"mode": "offline"`) {
		t.Fatalf("expected offline fallback to succeed despite stale env IPC addr, got code=%d out=%s", code, out)
	}
}

func TestCLIConfigValidateJSONExitCode(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)

	// Valid config -> exit 0.
	_, code, out, _ := runTestCLI(t, "--data-dir", root, "config", "validate", "--json")
	if code != 0 || !strings.Contains(out, `"valid": true`) {
		t.Fatalf("expected valid config validate --json to exit 0, got code=%d out=%s", code, out)
	}

	// Invalid settings -> exit 1!
	badCfg := defaultConfig()
	badCfg.Settings.AutoCompactThreshold = 999
	if err := saveDaemonConfig(root, badCfg); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "config", "validate", "--json")
	if code != 1 || !strings.Contains(out, `"valid": false`) || !strings.Contains(out, `"ok": false`) {
		t.Fatalf("expected invalid config validate --json to exit 1, got code=%d out=%s", code, out)
	}

	// Corrupt JSON -> exit 1!
	if err := os.WriteFile(configFile(root), []byte(`{"name": `), 0o600); err != nil {
		t.Fatal(err)
	}
	_, code, out, _ = runTestCLI(t, "--data-dir", root, "config", "validate", "--json")
	if code != 1 || !strings.Contains(out, `"valid": false`) {
		t.Fatalf("expected corrupt config validate --json to exit 1, got code=%d out=%s", code, out)
	}
}

func TestCLISessionsShowAndExportSkipModelSwitchAndHiddenMessages(t *testing.T) {
	root := t.TempDir()
	seedTestConfig(t, root)
	st := newDiskStore(root)
	now := time.Now().UnixMilli()

	sid := "sess_ms_cli_01"
	rec := &SessionRecord{
		ID:        sid,
		Title:     "Model Switch CLI Filter",
		CWD:       root,
		Status:    "idle",
		Model:     "model-b",
		Options:   SessionOptions{Mode: "agentic", Access: "auto"},
		CreatedAt: now,
		UpdatedAt: now,
		TurnSeq:   2,
		Messages: []provider.Message{
			{ID: "u1", Role: provider.RoleUser, TurnIndex: 1, Content: []provider.Content{provider.TextBlock{Text: "Visible user prompt 1"}}},
			{ID: "a1", Role: provider.RoleAssistant, TurnIndex: 1, Meta: map[string]string{"model": "model-a"}, Content: []provider.Content{provider.TextBlock{Text: "Visible assistant reply 1"}}},
			{ID: "ms1", Role: provider.RoleUser, TurnIndex: 2, Meta: map[string]string{"model_switch": "true", "from_model": "model-a", "to_model": "model-b"}, Content: []provider.Content{provider.TextBlock{Text: "<system-reminder><model_switch>SYNTHETIC_HANDOFF_MUST_HIDE</model_switch></system-reminder>"}}},
			{ID: "hid1", Role: provider.RoleUser, TurnIndex: 2, Meta: map[string]string{"hidden": "true"}, Content: []provider.Content{provider.TextBlock{Text: "SYNTHETIC_HIDDEN_MUST_HIDE"}}},
			{ID: "a2", Role: provider.RoleAssistant, TurnIndex: 2, Meta: map[string]string{"model": "model-b"}, Content: []provider.Content{provider.TextBlock{Text: "Visible assistant reply 2"}}},
		},
	}
	if err := st.checkpointRecordV2(rec); err != nil {
		t.Fatalf("checkpointRecordV2: %v", err)
	}

	// 1. Offline `sessions show` (text + json) omits model_switch and hidden messages.
	_, code, showTxt, _ := runTestCLI(t, "--data-dir", root, "sessions", "show", sid)
	if code != 0 {
		t.Fatalf("sessions show text failed: code=%d out=%q", code, showTxt)
	}
	for _, want := range []string{"Visible user prompt 1", "Visible assistant reply 1", "Visible assistant reply 2"} {
		if !strings.Contains(showTxt, want) {
			t.Fatalf("sessions show text missing %q:\n%s", want, showTxt)
		}
	}
	for _, forbidden := range []string{"SYNTHETIC_HANDOFF_MUST_HIDE", "SYNTHETIC_HIDDEN_MUST_HIDE"} {
		if strings.Contains(showTxt, forbidden) {
			t.Fatalf("sessions show text leaked synthetic message %q:\n%s", forbidden, showTxt)
		}
	}

	_, code, showJSON, _ := runTestCLI(t, "--data-dir", root, "sessions", "show", sid, "--json")
	if code != 0 {
		t.Fatalf("sessions show json failed: code=%d out=%q", code, showJSON)
	}
	var parsedShow struct {
		TotalMsgs int              `json:"totalMsgs"`
		Messages  []cliSafeMessage `json:"messages"`
	}
	if err := json.Unmarshal([]byte(showJSON), &parsedShow); err != nil {
		t.Fatalf("unmarshal sessions show json: %v\n%s", err, showJSON)
	}
	if parsedShow.TotalMsgs != 3 || len(parsedShow.Messages) != 3 {
		t.Fatalf("expected 3 visible messages in sessions show json, got total=%d len=%d (%+v)", parsedShow.TotalMsgs, len(parsedShow.Messages), parsedShow.Messages)
	}

	// 2. `sessions export` (json + markdown) omits model_switch and hidden messages.
	for _, format := range []string{"json", "markdown"} {
		_, code, expOut, _ := runTestCLI(t, "--data-dir", root, "sessions", "export", sid, "--format", format)
		if code != 0 {
			t.Fatalf("sessions export --format %s failed: code=%d out=%q", format, code, expOut)
		}
		for _, want := range []string{"Visible user prompt 1", "Visible assistant reply 2"} {
			if !strings.Contains(expOut, want) {
				t.Fatalf("sessions export (%s) missing %q:\n%s", format, want, expOut)
			}
		}
		for _, forbidden := range []string{"SYNTHETIC_HANDOFF_MUST_HIDE", "SYNTHETIC_HIDDEN_MUST_HIDE"} {
			if strings.Contains(expOut, forbidden) {
				t.Fatalf("sessions export (%s) leaked synthetic message %q:\n%s", format, forbidden, expOut)
			}
		}
	}

	// 3. Verify background_delivery normalization in firstUserText (non-empty jobID skipped).
	bgRec := &SessionRecord{
		Messages: []provider.Message{
			{Role: provider.RoleUser, Meta: map[string]string{"background_delivery": "job_bg_99"}, Content: []provider.Content{provider.TextBlock{Text: "bg notice"}}},
			{Role: provider.RoleUser, Content: []provider.Content{provider.TextBlock{Text: "Actual first user prompt"}}},
		},
	}
	if got := firstUserText(bgRec); got != "Actual first user prompt" {
		t.Fatalf("firstUserText skipped background_delivery jobID failed: got %q", got)
	}
}
