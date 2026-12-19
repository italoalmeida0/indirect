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
